// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// device_token.go X-Device-Token 的实时文件 / 按号目录热读缓存（支持外部 Turing 供票器定期原子更新）。
//
// 支持两种形态：
//  1. 普通文件路径：全局共享实时文件（5 秒缓存，上限 4096 字节，兼容真实 ~1106 字节 v3: 令牌）；
//  2. 目录路径：按号隔离外部供票目录，按 <dir>/<uid>.txt（兼容无后缀 <dir>/<uid>）逐号热读，
//     不跨号混用。
package upstream

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var errDeviceTokenTooLarge = errors.New("device token file too large")

// deviceTokenFileTTL 外部文件读取缓存 TTL：5 秒内复用内存值，到期重读。
var deviceTokenFileTTL = 5 * time.Second

// deviceTokenFileMaxLen token 文件最大字节数。真实 v3: 令牌实测约 1038~1106 字节，放宽至 4KB，
// 超过视为异常文件（忽略不注入）。
const deviceTokenFileMaxLen = 4096

type dtFileEntry struct {
	token   string
	modTime time.Time
	readAt  time.Time
	lastErr error
}

// deviceTokenFileCache 按文件路径缓存读取结果（兼容单文件与按号目录多文件）。
type deviceTokenFileCache struct {
	mu      sync.Mutex
	entries map[string]*dtFileEntry
}

var dtFileCache = &deviceTokenFileCache{entries: make(map[string]*dtFileEntry)}

// invalidateDeviceTokenFileCache 立即失效全部文件读取缓存（供单测调用）。
func invalidateDeviceTokenFileCache() {
	dtFileCache.mu.Lock()
	clear(dtFileCache.entries)
	dtFileCache.mu.Unlock()
}

// sanitizeProfileKey 只允许账号 UID 用作目录文件名的安全字符。
func sanitizeProfileKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 80 {
		return ""
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return ""
	}
	return key
}

// isDeviceTokenDir 报告 path 是否是一个已存在的目录（启用按号外部供票目录模式）。
func isDeviceTokenDir(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// readDeviceTokenFile 读取并缓存单个 device token 文件；5 秒内复用上次结果，到期自动重读。
func readDeviceTokenFile(path string) string {
	tok, _ := readDeviceTokenFileWithInfo(path)
	return tok
}

// readDeviceTokenSource 按 path 是文件还是目录解析设备令牌：
//   - 目录：非空 uid 优先读 <dir>/<uid>.txt，其次 <dir>/<uid>，对应文件缺失即返回空串、绝不跨号兜底；
//     仅当 uid 为空（如未绑定账号的只读探测）时读取显式 default.txt；
//   - 普通文件：直接热读该文件。
func readDeviceTokenSource(path, uid string) (string, time.Time) {
	if path == "" {
		return "", time.Time{}
	}
	if !isDeviceTokenDir(path) {
		return readDeviceTokenFileWithInfo(path)
	}
	if strings.TrimSpace(uid) != "" {
		safe := sanitizeProfileKey(uid)
		if safe == "" {
			return "", time.Time{}
		}
		for _, name := range []string{safe + ".txt", safe} {
			if tok, mt := readDeviceTokenFileWithInfo(filepath.Join(path, name)); tok != "" {
				return tok, mt
			}
		}
		return "", time.Time{}
	}
	return readDeviceTokenFileWithInfo(filepath.Join(path, "default.txt"))
}

func readDeviceTokenFileWithInfo(path string) (string, time.Time) {
	if path == "" {
		return "", time.Time{}
	}
	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	now := time.Now()
	if ent, ok := dtFileCache.entries[path]; ok && !ent.readAt.IsZero() && now.Sub(ent.readAt) < deviceTokenFileTTL {
		return ent.token, ent.modTime
	}
	// 优先仅淘汰已过期条目，避免大号池按号目录模式突破 512 条时误清全表引发磁盘风暴。
	if len(dtFileCache.entries) > 512 {
		for k, e := range dtFileCache.entries {
			if now.Sub(e.readAt) >= deviceTokenFileTTL {
				delete(dtFileCache.entries, k)
			}
		}
		if len(dtFileCache.entries) > 2048 {
			clear(dtFileCache.entries)
		}
	}
	tok, modTime, err := readTrimmedFileWithModTime(path, deviceTokenFileMaxLen)
	ent := &dtFileEntry{readAt: now}
	if err != nil {
		ent.lastErr = err
		dtFileCache.entries[path] = ent
		return "", time.Time{}
	}
	ent.token = tok
	ent.modTime = modTime
	dtFileCache.entries[path] = ent
	return tok, modTime
}

// readTrimmedFile 读文件并 trim 首尾空白，超过 maxLen 返回错误（拒绝过长内容）。
func readTrimmedFile(path string, maxLen int) (string, error) {
	tok, _, err := readTrimmedFileWithModTime(path, maxLen)
	return tok, err
}

func readTrimmedFileWithModTime(path string, maxLen int) (string, time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, err
	}
	if info.IsDir() {
		return "", time.Time{}, os.ErrInvalid
	}
	if info.Size() > int64(maxLen) {
		return "", time.Time{}, errDeviceTokenTooLarge
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimSpace(string(raw)), info.ModTime(), nil
}
