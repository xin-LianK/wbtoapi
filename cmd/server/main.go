// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// main.go workbuddy2api 入口：加载配置、构建 pool、起调度器与 HTTP 服务。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	wb2api "github.com/linguo2625469/workbuddy2api-panel"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apikeys"
	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/backup"
	"github.com/linguo2625469/workbuddy2api-panel/internal/credithist"
	"github.com/linguo2625469/workbuddy2api-panel/internal/livecfg"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logarchive"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logfmt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/notify"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pace"
	"github.com/linguo2625469/workbuddy2api-panel/internal/panel"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/proxies"
	"github.com/linguo2625469/workbuddy2api-panel/internal/redisstore"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/scheduler"
	"github.com/linguo2625469/workbuddy2api-panel/internal/selfupdate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/server"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/update"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

// appVersion 网关版本（fork 版：面板 + 任务体系），透出到 /panel/api/overview。
// 1.28.2-panel：刷新拿到的新令牌立即落盘（取账号失败不再丢弃）、刷新请求发包后不重放；
// 国际版出站身份对齐 5.12.3；账号列表显示疑似登录失效。
const appVersion = "1.31.1-panel"

// usagePathFor 由 state 文件路径推出用量文件路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不需要额外配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
// usage.json（用量记录）与 output_probes.json（模型上限探测）共用本规则。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

// 测试可替换的进程级入口：默认值就是原来的调用，行为不变。
var (
	exitFunc      = os.Exit
	launchUpdater = selfupdate.Launch
	notifyContext = signal.NotifyContext
	newUpstream   = upstream.New
	reexec        = (*selfupdate.Updater).Reexec
)

// fatalf 打印后以 1 退出（等价 log.Fatalf；退出函数换成变量便于测试）。
func fatalf(format string, args ...any) {
	log.Printf(format, args...)
	exitFunc(1)
}

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径（默认当前目录 config.json；不存在时自动生成推荐配置）")
	showVersion := flag.Bool("version", false, "打印版本号后退出（一键更新用它试运行新程序）")
	flag.Parse()
	if *showVersion {
		fmt.Println(appVersion)
		exitFunc(0)
		return
	}
	cfg, err := loadOrInitConfig(*cfgPath)
	if err != nil {
		fatalf("load config: %v", err)
	}
	// 出站 DNS：没有 /etc/resolv.conf 的环境里 Go 的解析器会退回问本机 53 端口，查什么都失败。
	// 配了 dns_servers / WB2A_DNS 就让整个进程只问它们；发出任何请求之前换。
	if len(cfg.DNSServers) > 0 {
		upstream.UseDNSServers(cfg.DNSServers)
		log.Printf("DNS: 出站解析只问 %v（不走系统解析器）", cfg.DNSServers)
	}
	// 数据目录里有面板装好的新版就 exec 过去（不返回）：放在读取账号、恢复状态之前，什么都还没动。
	upd := launchUpdater(filepath.Dir(cfg.StateFile), appVersion)
	sigCtx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	restart, err := run(sigCtx, cfg, *cfgPath, upd, newUpstream(), nil)
	stop()
	if err != nil {
		fatalf("%v", err)
	}
	// 面板一键更新：run 优雅停机返回后原地换成自带程序（它再决定是否切到数据目录里的新版），
	// 放在 run 之外，让 run 里的 defer（池状态落盘、用量与请求日志收尾）先跑完。
	if restart {
		log.Printf("重启中……")
		if err := reexec(upd); err != nil {
			fatalf("重启失败：%v", err)
		}
	}
}

// loadOrInitConfig 读取配置；文件不存在时先落一份推荐配置（含随机 api_key）再读，
// 生成失败（目录只读等）退回纯默认 + env，不阻塞启动。错误交给 main 打印。
func loadOrInitConfig(path string) (*Config, error) {
	cfg, err := Load(path)
	if err != nil {
		// errors.Is 才能看穿 Load 里 fmt.Errorf("%w") 的包装；os.IsNotExist 不行。
		if errors.Is(err, fs.ErrNotExist) {
			// 首次运行：目录下没有配置 → 自动落一份推荐配置（含随机 api_key）再加载。
			// 双击 exe / 裸跑 docker 即开，无需先手工复制样例。
			if key, werr := WriteDefault(path); werr == nil {
				log.Printf("config %s 不存在，已生成推荐配置（api_key=%s，记录在该文件里，可自行修改）", path, key)
				cfg, err = Load(path)
			}
			if err != nil {
				// 生成失败（目录只读等）：退回纯默认 + env（旧行为兜底），不阻塞启动。
				log.Printf("config %s not found (auto-generate failed), using defaults+env: %v", path, err)
				cfg, err = Load("")
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func run(ctx context.Context, cfg *Config, cfgPath string, upd *selfupdate.Updater, up *upstream.Client, ln net.Listener) (restart bool, err error) {
	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		return false, fmt.Errorf("load auths: %w", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	// redisstore：未配置/连接失败 → Noop（纯内存模式，一切功能照常）。
	store := redisstore.New(cfg.Upstash.URL, cfg.Upstash.Token)

	p := pool.New(cfg.StateFile)
	// 停机序：先 pool.Close()（最后一次 Flush → SaveState 已提交到 store），
	// 再 store.Close() 排空在途异步写（最后一笔 Redis 镜像必须写完才关连接）。
	defer func() {
		p.Close()
		_ = store.Close()
	}()
	p.SetStore(store)
	p.RestoreFromSnapshot() // 择新恢复：Redis 快照比本地新才采用，否则本地优先
	p.SyncToDir(auths)      // 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）

	// 熔断器 + 在途上限（含 global 分档）+ 连败降权 + 闲置补偿调优（从 config 注入，
	// 非正值回退默认）。
	p.SetBreaker(cfg.Pool.BreakerThreshold, cfg.BreakerCooldownDur, cfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(cfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(cfg.Pool.MaxInFlightGlobal) // global 域 WAF 风控分档（P1-1）
	p.SetInFlightWait(cfg.InFlightWaitDur)             // 号都在途占满时排队等空位（默认 30s；0 不等）
	p.SetMaxRPM(cfg.Pool.MaxRPM)                       // 每号每分钟请求数上限（0 不限），超了同在途满
	p.SetMaxRPMGlobal(cfg.Pool.MaxRPMGlobal)
	p.SetMaxTPM(cfg.Pool.MaxTPM) // 每号每分钟 Token 数上限（0 不限），超了同在途满
	p.SetMaxTPMGlobal(cfg.Pool.MaxTPMGlobal)
	p.SetDegrade(cfg.Pool.DegradeThreshold, cfg.DegradeCooldownDur, cfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(cfg.SoftRateMaxDur)                 // 软冷却指数退避封顶（soft_rate_max，默认 2h）
	p.SetCostExploreInterval(cfg.CostExploreIntervalDur) // costTier 探索窗口（issue #136，默认 30m；0 关停）
	p.SetCreditFloor(cfg.Pool.CreditFloor)               // 积分保底（默认 0 = 关闭）
	p.SetRestrictionWave(cfg.Pool.RestrictionWaveThreshold, cfg.RestrictionWaveWindowDur, cfg.RestrictionWavePauseDur)
	p.SetWeights(cfg.Pool.IdleWeightPerHour, cfg.Pool.IdleWeightMax)
	p.SetPreferExpiring(cfg.Pool.PreferExpiring)
	p.SetExpiringFirst(cfg.Pool.ExpiringFirst) // 快过期硬分层（默认开）
	p.SetUrgency(cfg.Pool.UrgencyBaseline, cfg.Pool.UrgencyMaxBoost, cfg.Pool.UrgencyMinCredits)
	p.SetExpiringWindow(cfg.ExpiringSoonDur)               // 紧迫度窗口（与调度器「快过期」同口径）
	p.SetCrossDomainFallback(cfg.Pool.CrossDomainFallback) // 裸名跨域回退（issue #135，默认关闭）
	_ = p.SetScheduling(cfg.Pool.Strategy, cfg.Pool.AccountOrder)

	// 会话粘性路由（可配关闭）。
	var sessRouter *session.Router
	redisMode := "noop"
	if _, ok := store.(redisstore.Noop); !ok {
		redisMode = "upstash"
	}
	if cfg.SessionSticky.Enabled {
		sessRouter = session.New(sessionConfig(cfg.SessionTTL, cfg.SessionGCInterval, store, p, cfg.SessionSticky.OneShotShards))
		sessRouter.LoadFromStore() // 启动时从 Redis 恢复粘性（读操作仅此处）
		sessRouter.StartGC()
		defer sessRouter.StopGC()
	}
	// 会话记录（出站会话 id、每段对话用过的号）：与 state 文件同目录，配置了 Redis 时再镜像一份，
	// 重启后同一段对话照旧回到原来的号、用原来的会话 id（issue #2）。defer 排在 store.Close 之后
	// 注册、先于它执行：最后一份快照提交到 Redis 后才排空关连接。
	sessPersist := session.NewPersist(stateSibling(cfg.StateFile, "sessions.json"), sessRouter, store)
	sessPersist.Load()
	sessPersist.Start()
	defer sessPersist.Stop()
	sessCount := func() int {
		if sessRouter != nil {
			return sessRouter.Count()
		}
		return 0
	}

	wireModelCatalog(p, up) // 位于 up 装配之后：倍率表与目录由探测下发，选号时读实时快照

	// 短 RPC 总时长上限（refresh/checkin/balance/FetchModels），语义不变。
	up.HTTP.Timeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	// 聊天 SSE 首字节前（响应头）上限：cfg 已 normalize（缺省回落 timeout_seconds）。
	up.SetHeaderTimeout(time.Duration(cfg.Upstream.HeaderTimeoutSeconds) * time.Second)
	// 聊天 SSE 流中空闲上限（S3 空闲监控读取）。
	up.IdleTimeout = time.Duration(cfg.Upstream.IdleTimeoutSeconds) * time.Second
	up.SanitizeFingerprints.Store(cfg.Features.SanitizeBlacklistFingerprints)
	// 出站 UA 与归属头（issue #42 + 上游同步）：
	// UserAgent 非空则完全覆盖；ClientVersion/CliVersion 缺省对齐官方形态；
	// ClientName 非空时 chat 路径注入 X-IDE-* 四头（用量归因对齐官方桌面端）。
	up.UserAgent = cfg.Upstream.UserAgent
	up.ClientVersion = cfg.Upstream.ClientVersion
	up.CliVersion = cfg.Upstream.CliVersion
	up.ClientName = cfg.Upstream.ClientName
	// 出站头形态：缺省 desktop（本机 app.asar 实测的 37.x 真实形态）；
	// "legacy" 回到停更前的 CodeBuddy IDE 5.x 形态，便于对照排查。
	up.Profile = cfg.Upstream.Profile
	up.IDEVersion = cfg.Upstream.IDEVersion
	up.Product = cfg.Upstream.Product
	// 出站身份 VSCode 扩展形态的两个版本段（见 upstream/identity.go）。和 ClientVersion / CliVersion
	// 一样只在启动期写进出站 client，改完要重启。
	up.VSCodeIDEVersion = cfg.Upstream.VSCodeIDEVersion
	up.VSCodeProductVersion = cfg.Upstream.VSCodeProductVersion
	up.DeviceToken = cfg.Upstream.DeviceToken
	// 出站 TLS 指纹伪装（默认开）：关掉回落标准库 TLS。改这项要重启。
	upstream.SetTLSMimic(cfg.Upstream.TLSFingerprint)
	up.DeviceTokenFile = cfg.Upstream.DeviceTokenFile
	up.ChatDeviceToken = cfg.Upstream.ChatDeviceToken
	up.PassthroughIP = cfg.Upstream.PassthroughIP
	up.ModelOptimization.Store(cfg.Upstream.ModelOptimization)
	applyCacheRetention(up, cfg.Upstream.CacheRetention, cfg.Upstream.CacheRetentionModels)
	// 出站强制 reasoning_effort（配置 upstream.effort_overrides）：空表 = 关闭覆写。
	up.SetEffortOverrides(cfg.Upstream.EffortOverrides)
	// global realm 路由（config global 段）：上游侧开关（第一道闸）+ base 覆盖；
	// auth 侧开关（auth.SetGlobalEnabled）是第二道闸，两者同 config global.enabled。
	up.GlobalEnabled = cfg.Global.Enabled
	up.ChatBaseGlobal = cfg.Global.ChatBase
	up.BillingBaseGlobal = cfg.Global.BillingBase
	applyCNChatBase(up, cfg)
	auth.SetGlobalEnabled(cfg.Global.Enabled)
	// DNS：Android 没有 /etc/resolv.conf，Go 的纯 Go 解析器会退回 127.0.0.1/::1，
	// 于是查任何域名都变成"连本机 53 端口"（dial tcp: lookup copilot.tencent.com
	// on [::1]:53: connection refused）。配了 dns_servers / WB2A_DNS 就显式指定。
	if len(cfg.DNSServers) > 0 {
		// 全局解析器：连 http.DefaultTransport（推送 webhook / Upstash 镜像）一起换掉，
		// 不只是网关自己的出站连接。
		upstream.UseDNSServers(cfg.DNSServers)
		log.Printf("DNS: 出站解析只问 %v（不走系统解析器）", cfg.DNSServers)
	}
	// model.json 本地缓存接线（context_length/max_output_tokens 四级查找链第 3 级）：
	// 数据目录与 state.json 同风格（Docker volume 持久化路径）。首次缺失/损坏自动
	// 回落仓库内嵌种子；models.dev 按需拉取成功后原子写回。
	upstream.SetModelCatalogPath(stateSibling(cfg.StateFile, "model.json"))

	// 代理池（按号代理）：与 state 文件同目录。读不了就不启动——当成没有代理会让本该走代理的号从服务器
	// IP 直接出去。在调度器和面板发出第一个号的请求之前接好。
	proxyReg, err := proxies.Open(stateSibling(cfg.StateFile, "proxies.json"))
	if err != nil {
		return false, err
	}
	wireProxies(proxyReg, p, up, auths)
	if v := proxyReg.View(); len(v.Proxies) > 0 {
		log.Printf("[proxy] 代理池已载入：%d 个池、%d 个代理", len(v.Pools), len(v.Proxies))
	}

	sch := scheduler.New(scheduler.Config{
		Pool:           p,
		Upstream:       up,
		CheckinHours:   cfg.Schedule.CheckinHours,
		TravelHours:    cfg.Schedule.TravelHours,
		ActivityHours:  cfg.Schedule.ActivityHours,
		KeepaliveHours: cfg.Schedule.KeepaliveHours,
		BlackcatHours:  cfg.Schedule.BlackcatHours,
		GrowthHours:    cfg.Schedule.GrowthHours,
		ReportHours:    cfg.Schedule.ReportHours,
		// 快过期积分优先消耗：签到/余额刷新按此窗口分桶（issue:积分过期）。
		ExpiringSoonWindow: cfg.ExpiringSoonDur,
		CheckinDisabled:    !cfg.Schedule.CheckinEnabled,
		TravelDisabled:     !cfg.Schedule.TravelEnabled,
		ActivityDisabled:   !cfg.Schedule.ActivityEnabled,
		KeepaliveDisabled:  !cfg.Schedule.KeepaliveEnabled,
		BlackcatDisabled:   !cfg.Schedule.BlackcatEnabled,
		GrowthDisabled:     !cfg.Schedule.GrowthEnabled,
		ReportDisabled:     !cfg.Schedule.ReportEnabled,
		// 保号类四任务是否覆盖禁用账号（缺省 false = 禁用即跳过，保持既有行为）。
		IncludeDisabledInTasks: cfg.Schedule.IncludeDisabledInTasks,
		// 签到/保活里号与号之间错开 1.5 秒：上游对同一出口的维护类接口有频率限制，
		// 整点把整池号连着打会让排在前面的号吃 429（实测 6 个号 7 秒内连打，第 2 个
		// 就被拒）。串行加一点间隔即可，池子大时整轮会相应变长（每号 1.5s）。
		AccountGap: 1500 * time.Millisecond,
	})
	// 本地积分估算跌破账号积分保底时，让调度器立刻向云端查一次真实余额。
	p.SetCreditLowHook(sch.RefreshBalanceAsync)
	switch {
	case !cfg.Schedule.CheckinEnabled:
		log.Printf("签到已禁用（schedule.checkin_enabled=false）")
	default:
		log.Printf("签到已启用：%v 点（签到 + 余额查询解冻）", cfg.Schedule.CheckinHours)
	}
	switch {
	case !cfg.Schedule.TravelEnabled:
		log.Printf("猫猫旅行已禁用（schedule.travel_enabled=false）")
	default:
		log.Printf("猫猫旅行已启用：%v 点（独立排程：领养 / 派出 / 领奖）", cfg.Schedule.TravelHours)
	}
	switch {
	case !cfg.Schedule.ActivityEnabled:
		log.Printf("活跃上报已禁用（schedule.activity_enabled=false）")
	default:
		log.Printf("活跃上报已启用：%v 点（每日 1 次，点亮连登 + 解锁 first_buddy）", cfg.Schedule.ActivityHours)
	}
	if !cfg.Schedule.KeepaliveEnabled {
		log.Printf("token 保活已禁用（schedule.keepalive_enabled=false）")
	} else {
		log.Printf("token 保活已启用：%v 点", cfg.Schedule.KeepaliveHours)
	}
	switch {
	case !cfg.Schedule.BlackcatEnabled:
		log.Printf("夜猫子已禁用（schedule.blackcat_enabled=false）")
	default:
		log.Printf("夜猫子已启用：%v 点（23:00–08:00 窗口 glm-5.2 对话补足）", cfg.Schedule.BlackcatHours)
	}
	switch {
	case !cfg.Schedule.ReportEnabled:
		log.Printf("积分到期日报已禁用（schedule.report_enabled=false）")
	default:
		log.Printf("积分到期日报已启用：%v 点（每天早上一条通知：每个号最近到期的积分）", cfg.Schedule.ReportHours)
	}
	switch {
	case !cfg.Schedule.BalanceRefreshEnabled:
		log.Printf("余额后台刷新已禁用（schedule.balance_refresh_enabled=false）")
	case cfg.BalanceRefreshInterval > 0:
		log.Printf("余额后台刷新：每 %s（签到时点照常额外刷新）", cfg.BalanceRefreshInterval)
	}
	switch {
	case !cfg.Schedule.TaskSweepEnabled:
		log.Printf("任务补领清扫已禁用（schedule.task_sweep_enabled=false）")
	case cfg.TaskSweepInterval > 0:
		log.Printf("任务补领清扫：每 %s（补领已达标未领的成长任务奖励）", cfg.TaskSweepInterval)
	}
	if cfg.Schedule.TaskDiscoverAutoRun {
		log.Printf("任务发现：随补领清扫进行（复用其列表，零额外请求）；事件链族内新码自动进队列")
	} else {
		log.Printf("任务发现：随补领清扫进行（复用其列表，零额外请求）；只记录不执行（task_discover_autorun=false）")
	}
	if !cfg.Schedule.LivenessEnabled {
		log.Printf("定时测活已禁用（schedule.liveness_enabled=false）")
	}
	switch {
	case !cfg.Schedule.SessionHeartbeatEnabled:
		log.Printf("桌面端会话心跳已禁用（schedule.session_heartbeat_enabled=false）")
	case cfg.SessionHeartbeatInterval > 0:
		log.Printf("桌面端会话心跳：每 %s（遵循上游 next_heartbeat_seconds，登录后自动上报）", cfg.SessionHeartbeatInterval)
	}
	switch cfg.Pool.CrossRealm {
	case livecfg.CrossRealmMerge:
		log.Printf("跨域负载均衡：合池（pool.cross_realm=merge），不带前缀的模型名在国内版 + 国际版合池选号")
	case livecfg.CrossRealmCNFirst:
		log.Printf("跨域负载均衡：国内版优先（pool.cross_realm=cn_first），国内版此刻没有能接的号时不带前缀的模型名才用国际版")
	}
	if cfg.Schedule.IncludeDisabledInTasks {
		log.Printf("保号任务覆盖禁用账号（schedule.include_disabled_in_tasks=true）：禁用号仍签到 / 活跃 / 保活 / 刷新余额，但不参与选号")
	}

	// 管理面板日志镜像：标准 log（stderr）与 chat 表格日志（stdout）双路复制进
	// 面板环形缓冲，供 /panel/api/logs 读取；控制台输出行为完全不变。
	// live 承载可热改字段（api_key/soft_rate/脱敏开关），面板保存配置时在线替换。
	live := livecfg.New(livecfg.Snapshot{
		APIKey:               cfg.APIKey,
		SoftCooldown:         cfg.SoftRateDur,
		SanitizeFingerprints: cfg.Features.SanitizeBlacklistFingerprints,
		RecordClientInfo:     cfg.Logging.RequestClientInfo,
		CrossRealm:           string(cfg.Pool.CrossRealm),
		UpdateCheck:          cfg.Panel.UpdateCheck,
		Announcements:        cfg.Panel.Announcements,
		CheckinOnAdd:         cfg.Schedule.CheckinOnAdd,
		ModelRoutes:          cfg.ModelRoutes,
		HiddenModels:         livecfg.NormalizeHiddenModels(cfg.Models.Hidden),
	})
	// 用量记录器：与 state 文件同目录，随 state_file 配置一起搬移。
	// datapath 由 state 文件路径推出，避免再加一个配置项。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.SetRetentionDays(cfg.Logging.UsageRetentionDays)
	rec.Start()
	defer rec.Stop()
	log.Printf("[usage] 逐请求用量记录已启用: %s (%s，%s)", usagePath, rec.Describe(), retentionText(cfg.Logging.UsageRetentionDays))

	// 客户端密钥（面板里建、发给别人调 /v1/* 的密钥）：与 state 文件同目录。读不了就不启动——
	// 当成没有密钥会让「建过密钥就必须带」的规则悄悄失效，接口变成谁都能调。
	keys, err := apikeys.Open(stateSibling(cfg.StateFile, "api_keys.json"))
	if err != nil {
		return false, err
	}
	keys.Start()
	defer keys.Stop()
	if n := len(keys.List(time.Now())); n > 0 {
		log.Printf("[apikeys] 已载入 %d 个客户端密钥：/v1/* 必须带有效密钥", n)
	}

	// 请求指标始终启用；JSONL 归档只写脱敏元数据，写盘失败不影响聊天请求。
	requestLog := reqlog.New(reqlog.Config{
		Dir:           stateSibling(cfg.StateFile, "request-logs"),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer requestLog.Close()
	rs := requestLog.ArchiveStats()
	if rs.Enabled {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档 %s（%s，上限 %d MiB）",
			rs.Dir, retentionText(cfg.Logging.RequestRetentionDays), cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档已关闭")
	}

	// 出站节奏限制器（账号维度速率控制：在途租约管并发数，管不住速率）。
	// 在 panel 之前构造：面板保存配置时要热改同一实例（节奏状态需延续，
	// 重建实例会让所有账号的 nextAt 归零、瞬间放行一波突发）。
	pacer := pace.New(cfg.PacingCfg)
	log.Printf("[pace] 出站节奏：间隔 %dms + 抖动 %dms，单号每分钟上限 %d（0=不限）",
		cfg.Pacing.MinIntervalMS, cfg.Pacing.JitterMS, cfg.Pacing.PerMinute)

	// 积分历史：把每次真实查到的余额与上一次比对，变动即留痕（新账号首次只建
	// 基线）。挂载在余额查询路径上（upstream 的余额观察者），签到 / 活跃上报 /
	// 旅行 / 保活 / 面板手动刷新全覆盖——上游只在少数渠道落金额日志，比对余额
	// 是唯一可靠的口径。与 state/usage/request-logs 同目录，随 state_file 搬移。
	creditHist := credithist.New(stateSibling(cfg.StateFile, "credit-history.json"), 2000)
	up.SetCreditObserver(creditHist.Observe)
	log.Printf("[credithist] 积分历史已启用: %s", stateSibling(cfg.StateFile, "credit-history.json"))

	// 告警出口（见 internal/notify）。未配置时 New 返回 nil，所有调用点零成本。
	notifier := notify.New(notify.Config{
		Enabled:     cfg.Notify.Enabled,
		URL:         cfg.Notify.URL,
		Format:      cfg.Notify.Format,
		Token:       cfg.Notify.Token,
		ChatID:      cfg.Notify.ChatID,
		MinInterval: time.Duration(cfg.Notify.MinIntervalMinutes) * time.Minute,
	})
	if notifier.Enabled() {
		log.Printf("[notify] 告警通道已启用：%s", notifier.Format())
	}

	// 状态类阈值巡检（可用号 / 全池积分 / 密钥用量 / 代理到期）。见 internal/alerts。
	// 各项阈值 <=0 时不检查，默认配置不会产生任何消息。
	alertChecker := newAlertChecker(cfg, p, keys, proxyReg, notifier)

	// 本地备份（见 internal/backup）。只收凭证、状态 JSON 与配置；
	// request-logs 的 JSONL 归档不进包（体积远大于其余全部数据且可再生）。
	backupDir := cfg.Backup.Dir
	if strings.TrimSpace(backupDir) == "" {
		backupDir = filepath.Join(filepath.Dir(cfg.StateFile), "backups")
	}
	var backups *backup.Manager
	if cfg.Backup.Enabled {
		backups = backup.New(backup.Config{
			Dir: backupDir,
			Sources: []backup.Source{
				{Path: cfgPath, Optional: true},
				{Path: cfg.AuthDir, Exts: []string{".json"}, Optional: true},
				{Path: filepath.Dir(cfg.StateFile), Exts: []string{".json"}, Optional: true},
			},
			Keep: cfg.Backup.Keep,
		})
		log.Printf("[backup] 本地备份已启用：%s（保留 %d 份，间隔 %dh）", backupDir, cfg.Backup.Keep, cfg.Backup.IntervalHours)
	}

	// 版本更新检查（只提示，不自动升级）。默认启用但只在后台每天查一次；
	// 关掉时面板不显示更新卡片。
	var updater *update.Checker
	if cfg.Update.Enabled {
		updater = update.New(cfg.Update.Repo, appVersion, time.Duration(cfg.Update.CheckHours)*time.Hour)
	}

	// 运行日志的任务、系统两个频道落盘留存（data/runtime-logs/task-<日期>.jsonl、system-<日期>.jsonl），
	// 面板按时间范围查历史。没开留存也建：要按天数清掉以前留下的文件，运行中打开时接着写。
	runtimeLogDir := stateSibling(cfg.StateFile, "runtime-logs")
	taskLog := logarchive.New(logarchive.Config{
		Dir: runtimeLogDir, Prefix: "task", Enabled: cfg.Logging.TaskLogEnabled,
		RetentionDays: cfg.Logging.TaskLogRetentionDays, MaxBytes: int64(cfg.Logging.TaskLogMaxMB) << 20,
	})
	defer taskLog.Close()
	systemLog := logarchive.New(logarchive.Config{
		Dir: runtimeLogDir, Prefix: "system", Enabled: cfg.Logging.SystemLogEnabled,
		RetentionDays: cfg.Logging.SystemLogRetentionDays, MaxBytes: int64(cfg.Logging.SystemLogMaxMB) << 20,
	})
	defer systemLog.Close()
	log.Printf("[logs] 运行日志留存 %s：任务日志%s，系统日志%s", runtimeLogDir,
		runtimeLogText(cfg.Logging.TaskLogEnabled, cfg.Logging.TaskLogRetentionDays, cfg.Logging.TaskLogMaxMB),
		runtimeLogText(cfg.Logging.SystemLogEnabled, cfg.Logging.SystemLogRetentionDays, cfg.Logging.SystemLogMaxMB))
	// 积分获取流水（data/credit-logs/credit-<日期>.jsonl）：上游客户端每领到一笔积分记一行，面板「积分获取」
	// 按时间范围查。挂在 up 上，要在调度器和面板发出第一个请求之前设好。
	creditLog := logarchive.New(logarchive.Config{
		Dir: stateSibling(cfg.StateFile, "credit-logs"), Prefix: "credit", Enabled: cfg.Logging.CreditLogEnabled,
		RetentionDays: cfg.Logging.CreditLogRetentionDays, MaxBytes: int64(cfg.Logging.CreditLogMaxMB) << 20,
	})
	defer creditLog.Close()
	up.OnEarning = func(e upstream.Earning) { creditLog.Append(e.Time, e) }
	log.Printf("[logs] 积分获取流水 %s：%s", stateSibling(cfg.StateFile, "credit-logs"),
		runtimeLogText(cfg.Logging.CreditLogEnabled, cfg.Logging.CreditLogRetentionDays, cfg.Logging.CreditLogMaxMB))
	logs := logStores{requests: requestLog, task: taskLog, system: systemLog, credit: creditLog, usage: rec}

	pn := panel.New(panel.Config{
		Pool:             p,
		Usage:            rec,
		Keys:             keys,
		RequestLog:       requestLog,
		TaskLog:          taskLog,
		SystemLog:        systemLog,
		CreditLog:        creditLog,
		Upstream:         up,
		Scheduler:        sch,
		AuthDir:          cfg.AuthDir,
		APIKey:           cfg.APIKey,
		RedisMode:        redisMode,
		StickyCount:      sessCount,
		Version:          appVersion,
		Changelog:        wb2api.Changelog,
		SelfUpdater:      upd,
		Live:             live,
		NotifyConfigured: cfg.Notify.Enabled,
		// 模型上限探测数据（scripts/probe_max_tokens.py --panel-out 写入）：
		// 与 state 文件同目录，缺省 data/output_probes.json。
		ProbeFile:  stateSibling(cfg.StateFile, "output_probes.json"),
		Proxies:    proxyReg,
		ConfigPath: cfgPath,
		LoadConfig: func() (any, error) {
			return Load(cfgPath)
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			restart, err := saveConfig(raw, cfgPath, live, p, up, sch, pacer, logs)
			if err == nil {
				// 阈值告警跟着配置热生效：改完阈值不用重启就能验到效果。
				reloadAlertConfig(alertChecker, cfgPath)
			}
			return restart, err
		},
		// 积分历史账本（只读展示；写入由上面的余额观察者完成）。
		CreditHistory: creditHist,
		Notify:        notifier,
		Backup:        backups,
		Updater:       updater,
	})
	// 成长任务队列每日自动执行（与「执行全部待办」同管线）：Sequential 族零点解锁后
	// 无需手动扫描；hook 返回即启动（异步执行），已在跑时内部跳过。
	sch.SetGrowthHook(pn.RunGrowthQueueOnce)
	// 清扫回调返回统计汇总（测试/日志可观测），调度器 hook 只要求 func()：
	// 这里收掉返回值——汇总已由 panel 侧内部日志输出。
	sch.SetTaskSweepHook(func() { pn.RunTaskSweepOnce() })
	// 任务发现：把「上游有、本地没实现」的任务码记进 data/task-discover.json 并打
	// 日志，替代此前人工跑 ./deploy.sh tasks 做差集的做法。发现本身复用补领清扫
	// 已拉到的列表（零额外上游请求），这里只决定族内新码是否允许自动执行——
	// false 则 autoActionFor 完全退回逐码白名单。
	panel.InitTaskDiscover(stateSibling(cfg.StateFile, "task-discover.json"), cfg.Schedule.TaskDiscoverAutoRun)
	// 对话请求的表格流水行只打 stdout，不进面板的运行日志（面板看「请求记录」）。
	log.SetOutput(io.MultiWriter(os.Stderr, pn.Logs()))

	h := server.NewHandler(server.Config{
		Pool:          p,
		Upstream:      up,
		APIKey:        cfg.APIKey,
		Keys:          keys,
		Session:       sessRouter,
		StickyCount:   sessCount,
		ProxyName:     proxyReg.ProxyName,
		RedisMode:     redisMode,
		SoftCooldown:  cfg.SoftRateDur,
		Panel:         pn,
		Live:          live,
		Usage:         rec,
		RequestLog:    requestLog,
		PromptMode:    cfg.Prompt.Mode,
		PromptText:    cfg.PromptText,
		Pacer:         pacer,
		OnSessionDead: sch.ProbeSessionStatusAsync,
		// 来源记录开关经 livecfg 热生效；此处同时填静态字段，供 Live 为 nil 的
		// 裸用/测试路径拿到同一缺省值。
		RecordClientInfo: cfg.Logging.RequestClientInfo,
		// handler 侧第三道闸（global realm）：false（显式逃生门）时不列 global: 模型名。
		GlobalEnabled: cfg.Global.Enabled,
		// 模型黑名单原始条目；运行期以 livecfg 快照为准（热生效），此处供
		// Live 为 nil 的裸用/测试路径。
		ModelsHidden: cfg.Models.Hidden,
		// 模型别名（客户端硬编码的模型名 → 实际模型）。三个入站协议共用。
		ModelAlias: cfg.Models.Alias,
		// 告警出口：账号被终态禁用时推送（其余失败点由调度器各自触发）。
		Notify: notifier,
		// 封号 fail-fast：账号被上游禁用/封禁（disabled/banned/封禁 等字段，或 11140
		// 账号限制）时立即终止本次请求的轮转，不再换号重试——同一份请求换号会连坐
		// 把余下健康号逐个打成封禁。缺省 true（config pool.stop_on_ban）。
		StopOnBan: cfg.Pool.StopOnBan,
		Version:   appVersion,
	})
	// 面板聊天测试台：把真实 chat 流水线注入面板（panel 先于 handler 构造，
	// 只能用 setter 补这一步）。
	pn.SetChatEndpoint(h.ChatEndpoint())
	// 面板「请求记录 → 复测」：用记录的模型走一次真实 chat 流水线（正常选号、
	// 计入用量与请求记录），让运维不必回客户端就能判断"现在这个模型还通不通"。
	pn.SetReplay(func(ctx context.Context, model string) (panel.ReplayResult, error) {
		out, err := h.ReplayModel(ctx, model)
		if err != nil {
			return panel.ReplayResult{}, err
		}
		return panel.ReplayResult{
			OK: out.OK, Status: out.Status, Model: out.Model, Reply: out.Reply,
			Error: out.Error, Account: out.Account, TTFBMs: out.TTFBMs,
			DurationMs: out.DurationMs, Credit: out.Credit,
			At: out.At.Format(time.RFC3339),
		}, nil
	})
	// 测活走 handler 的对话链路（面板单测、全部测活、定时测活都经 scheduler 调它）。
	sch.SetLiveness(h.TestAccount)

	// 先占端口再起后台任务和停机协程：端口被占时直接返回，不先跑调度、不打停机日志。
	if ln == nil {
		ln, err = net.Listen("tcp", cfg.Listen)
		if err != nil {
			return false, fmt.Errorf("http: %w", err)
		}
	}

	// 面板一键更新 / 退回走和停止信号同一条优雅停机路径，停完由 main 原地重启。
	ctx, requestRestart := context.WithCancel(ctx)
	defer requestRestart()
	var restarting atomic.Bool
	upd.Restart = func() {
		restarting.Store(true)
		requestRestart()
	}
	go sch.Run(ctx)
	sch.SetNotifier(notifier)
	// 阈值告警巡检：启动后第一轮立即体检，之后按 notify.alerts.interval_minutes。
	go alertChecker.Run(ctx)
	// 定时备份（interval<=0 或未启用时 Start 立即返回，不起 goroutine）。
	backups.Start(ctx, time.Duration(cfg.Backup.IntervalHours)*time.Hour)
	// 后台版本检查（首次立即查一次，之后按 update.check_hours 周期）。
	updater.Start(ctx)
	go proxyReg.Run(ctx)
	sch.StartBalanceRefresh(ctx, cfg.BalanceRefreshInterval)
	sch.StartTaskSweep(ctx, cfg.TaskSweepInterval)
	sch.StartLiveness(ctx, cfg.LivenessInterval)
	sch.StartSessionHeartbeat(ctx, cfg.SessionHeartbeatInterval)
	pn.StartUpdateCheck(ctx)
	pn.StartAnnouncementCheck(ctx)

	// 两个域的模型目录（含积分倍率表）启动先拉一遍，之后定时补拉、刷新（见 refreshModelCatalogs）。
	// 异步执行：不阻塞监听启动。
	go refreshModelCatalogsWithHook(ctx, up, p, sch.ProbeSessionStatusAsync)
	go refreshEnterpriseCatalogsWithHook(ctx, up, p, sch.ProbeSessionStatusAsync)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout 覆盖整个请求读取（含 body 上传）：防慢速 body 拖死连接。
		// 请求体已无网关侧上限（max_body_mb 移除）。缺省 300s（issue #100：旧固定
		// 60s 会掐掉大上下文/文件块经反代链的慢速上传，客户端收到
		// 400 "read body: ... i/o timeout"）；server.read_timeout="0" 显式关闭。
		// 改动需重启进程。
		ReadTimeout: cfg.ServerReadTimeoutDur,
		// IdleTimeout keep-alive 空闲连接回收：配合 chat 出站 ctx 传播防连接泄漏堆积。
		// 注意：SSE 流式响应期间连接非空闲，不受此项掐断；不设全局 WriteTimeout
		// （长流式生成合法时长可达数分钟，全局 WriteTimeout 会误杀在途 SSE）。
		IdleTimeout: 120 * time.Second,
	}
	grace, graceErr := shutdownGrace(os.Getenv("WB2A_SHUTDOWN_TIMEOUT"))
	if graceErr != nil {
		log.Printf("WB2A_SHUTDOWN_TIMEOUT 无效（%v），优雅停机沿用默认 %s", graceErr, grace)
	}
	upd.Grace = grace
	// 优雅停机：收到 SIGTERM/SIGINT 后 /readyz 立刻转 503（编排系统据此摘流量），
	// 先落盘，再 Shutdown——停止接新连接，等在途请求（含流式对话）结束，最多等 grace。
	shutdownDone := make(chan struct{})
	var listenFailed atomic.Bool
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		server.SetDraining()
		p.Flush() // 信号触发：先落盘再做优雅停机
		sessPersist.Flush()
		switch {
		case restarting.Load():
			log.Printf("准备重启：/readyz 已转 503，停止接新连接，最多等 %s 让在途请求结束", grace)
		case listenFailed.Load():
			log.Printf("监听出错，停止服务：/readyz 已转 503，最多等 %s 让在途请求结束", grace)
		default:
			log.Printf("收到停止信号：/readyz 已转 503，停止接新连接，最多等 %s 让在途请求结束", grace)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("等待 %s 后仍有请求未结束，强制退出：%v", grace, err)
		}
	}()

	// 面板装的新版稳定跑满 30 秒（或走完优雅停机）才算成功；没做到就退出的，连续 3 次后自带程序不再切过去。
	stable := time.AfterFunc(selfupdate.StableAfter, upd.MarkStable)
	defer stable.Stop()

	log.Printf("workbuddy2api listening on %s (api_key=%v)，管理面板 http://127.0.0.1%s/panel/", cfg.Listen, cfg.APIKey != "", panelListenPath(cfg.Listen))
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		// 监听出错也走一遍停机，等最后一次落盘和在途请求做完再返回：直接返回的话，
		// 停机协程会在进程退出、后面的 defer 收尾时还在写数据目录
		listenFailed.Store(true)
		requestRestart()
		<-shutdownDone
		return false, fmt.Errorf("http: %w", err)
	}
	// Shutdown 一开始 ListenAndServe 就会返回 ErrServerClosed，此时在途请求还没结束：
	// 必须等 Shutdown 返回再退出 main，否则进程立刻结束，等待时间形同虚设，
	// 后面的 defer（池状态最后一次落盘、用量与请求日志收尾）也会和在途请求抢跑。
	<-shutdownDone
	// 能走完优雅停机说明这一版能正常运行：没跑满 30 秒就被正常停掉（如重建容器）不算启动失败
	upd.MarkStable()
	if restarting.Load() {
		return true, nil
	}
	log.Printf("bye")
	return false, nil
}

// defaultShutdownGrace 优雅停机默认最长等待（未设置 WB2A_SHUTDOWN_TIMEOUT 时，与历史行为一致）。
const defaultShutdownGrace = 5 * time.Second

// shutdownGrace 解析 WB2A_SHUTDOWN_TIMEOUT（Go 时长，如 570s、10m）。未设置返回默认 5 秒；
// 格式不对或不是正数也回落默认，并返回错误供启动日志提示。
func shutdownGrace(v string) (time.Duration, error) {
	if v == "" {
		return defaultShutdownGrace, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return defaultShutdownGrace, err
	}
	if d <= 0 {
		return defaultShutdownGrace, fmt.Errorf("%q 不是正数", v)
	}
	return d, nil
}

// 两个域的模型目录（域目录 + 积分倍率表）的刷新节奏：启动先拉一遍，之后每 catalogTick 看一次，没拉到过的域
// （启动时没有可用的号、上游出错）接着补拉，拉到过的超过 catalogMaxAge 重拉。
//
// 为什么要定时：目录只在这里和 /v1/models、面板模型页被访问时才拉，对话请求只在配了模型路由时顺带拉。
// 启动那一次没拉到、之后又没人调 /v1/models，就一直没有目录：开着跨域负载均衡时不带前缀的模型名全落到
// 国内版（没有国内版号就一直 503）；积分保底的目录倍率兜底也判不出收费，触底号会被当成「收费未知」放行
// 并打穿（实测：重启后 2 分钟，97 分的账号打收费模型归零）。tick 是变量，测试调短以验证第二轮。
var catalogTick = time.Minute

const catalogMaxAge = 30 * time.Minute

// catalogAccountCooldown 单个账号拉取模型目录失败（非 12153）后的退避时长：
// 退避期内优先轮换池里其他未失败过的健康账号，避免单个故障号卡死整个域的模型目录刷新。
var catalogAccountCooldown = 5 * time.Minute

// catalogMaxAttemptsPerTick 单次周期触发对同一域最多轮换尝试的账号数上限，
// 既能在个别号失效/线路不通时当轮立即切到健康号恢复目录，又避免上游整体异常时放大请求。
const catalogMaxAttemptsPerTick = 3

func refreshModelCatalogs(ctx context.Context, up *upstream.Client, p *pool.Pool) {
	refreshModelCatalogsWithHook(ctx, up, p, nil)
}

func refreshModelCatalogsWithHook(ctx context.Context, up *upstream.Client, p *pool.Pool, onSessionDead func(*auth.Auth)) {
	t := time.NewTicker(catalogTick)
	defer t.Stop()
	st := newCatalogRefresh()
	st.onSessionDead = onSessionDead
	for {
		st.once(ctx, up, p, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// catalogRefresh 各域上次拉成功的时刻（没有 = 还没拉到过），以及上次是不是拉失败了：失败日志只在第一次
// 失败、由好转坏时记，免得每分钟一条。acctFailUntil 记录单号拉取失败后的短退避截止时刻，
// 用于在下次重试时优先轮换其他健康账号。
type catalogRefresh struct {
	last          map[string]time.Time
	failing       map[string]bool
	acctFailUntil map[string]time.Time
	onSessionDead func(*auth.Auth)
}

func newCatalogRefresh() *catalogRefresh {
	return &catalogRefresh{
		last:          map[string]time.Time{},
		failing:       map[string]bool{},
		acctFailUntil: map[string]time.Time{},
	}
}

// orderedCatalogUIDs 对候选账号重排：未在退避期内的保持原优先级（个人号优先、UID 升序）排前；
// 仍在退避期内的排后并按最早到期排序（全池均在退避期时仍保留最先过期的账号用于探活）。
func (st *catalogRefresh) orderedCatalogUIDs(uids []string, now time.Time) []string {
	if len(uids) <= 1 || len(st.acctFailUntil) == 0 {
		return uids
	}
	fresh := make([]string, 0, len(uids))
	cooled := make([]string, 0)
	for _, uid := range uids {
		until, ok := st.acctFailUntil[uid]
		if !ok || !now.Before(until) {
			if ok {
				delete(st.acctFailUntil, uid)
			}
			fresh = append(fresh, uid)
			continue
		}
		cooled = append(cooled, uid)
	}
	if len(cooled) == 0 {
		return fresh
	}
	sort.SliceStable(cooled, func(i, j int) bool {
		return st.acctFailUntil[cooled[i]].Before(st.acctFailUntil[cooled[j]])
	})
	return append(fresh, cooled...)
}

// isCatalogPerAccountError 报告目录拉取错误是否明显归因于单个账号（而非上游整站故障），
// 命中时允许当轮直接切到下一个候选账号重试。
func isCatalogPerAccountError(err error) bool {
	if err == nil {
		return false
	}
	if upstream.IsRouteError(err) {
		return true
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return ue.Kind == upstream.ErrAccountFault || ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden
	}
	msg := err.Error()
	return strings.Contains(msg, "status 401") || strings.Contains(msg, "status 403")
}

func (st *catalogRefresh) handleSessionDead(realm string, p *pool.Pool, a *auth.Auth) {
	if p.DisableAuth(a, "refresh session dead") {
		log.Printf("WARN: [upstream] model catalog (%s) %s: 刷新返回 12153，已禁用账号并切换其他账号重试", realm, logfmt.Label(a.UID, a.Nickname))
		if st.onSessionDead != nil {
			st.onSessionDead(a)
		}
	}
	delete(st.acctFailUntil, a.UID)
}

func (st *catalogRefresh) refreshRealm(ctx context.Context, p *pool.Pool, realm string, now time.Time, fetch func(*auth.Auth) error) {
	uids := st.orderedCatalogUIDs(p.CatalogUIDsForRealm(realm), now)
	if len(uids) == 0 {
		return
	}
	var lastErr error
	attempts := 0
	for _, uid := range uids {
		if ctx.Err() != nil || attempts >= catalogMaxAttemptsPerTick {
			break
		}
		a := p.AuthByUID(uid)
		if a == nil {
			continue
		}
		attempts++
		err := fetch(a)
		if err == nil {
			p.ClearSessionDead(uid)
			delete(st.acctFailUntil, uid)
			st.note(realm, now, nil)
			return
		}
		lastErr = err
		if upstream.IsSessionDead(err) {
			st.handleSessionDead(realm, p, a)
			continue
		}
		if catalogAccountCooldown > 0 {
			st.acctFailUntil[uid] = now.Add(catalogAccountCooldown)
		}
		if isCatalogPerAccountError(err) {
			continue
		}
		break
	}
	if attempts > 0 && lastErr != nil {
		st.note(realm, now, lastErr)
	}
}

// once 拉一遍到点的域。该域此刻没有可用的号时跳过，不算失败，下一轮再看。
func (st *catalogRefresh) once(ctx context.Context, up *upstream.Client, p *pool.Pool, now time.Time) {
	// 不得拖住进程退出：ctx 取消（SIGINT/SIGTERM）时立刻放弃剩余域。
	if ctx.Err() == nil && st.due("cn", now) {
		// CN：有可用 CN 账号才拉（与面板 models 同口径，避免无谓上游调用）；优先用个人号，
		// 单号 12153 时立即隔离并当轮切到其他正常账号完成目录刷新。
		st.refreshRealm(ctx, p, "cn", now, func(a *auth.Auth) error {
			_, err := up.FetchModels(a)
			return err
		})
	}
	// global：独立目录端点（workbuddy.ai），倍率按 "global" 域键存储；只在国际版开着时拉。
	if up.GlobalEnabled && ctx.Err() == nil && st.due("global", now) {
		st.refreshRealm(ctx, p, "global", now, func(a *auth.Auth) error {
			infos, err := up.FetchGlobalModelInfosWithErr(a)
			if err != nil {
				return err
			}
			if len(infos) == 0 {
				return errors.New("empty model list")
			}
			return nil
		})
	}
}

// due 该域到没到拉的时候：没拉到过，或者上次拉到已超过 catalogMaxAge。
func (st *catalogRefresh) due(realm string, now time.Time) bool {
	last, ok := st.last[realm]
	return !ok || now.Sub(last) >= catalogMaxAge
}

// note 记下这次拉的结果。失败时不动上次成功的时刻（上游那边沿用上次的目录），下一轮接着补拉。
func (st *catalogRefresh) note(realm string, now time.Time, err error) {
	if err != nil {
		if !st.failing[realm] {
			log.Printf("WARN: [upstream] model catalog (%s): %v，每 %s 重试", realm, err, catalogTick)
		}
		st.failing[realm] = true
		return
	}
	if _, ok := st.last[realm]; !ok || st.failing[realm] {
		log.Printf("[upstream] model catalog: %s ok", realm)
	}
	st.last[realm] = now
	st.failing[realm] = false
}

// 企业号目录的刷新节奏：每 enterpriseCatalogTick 检查一次，目录缺失或超过
// enterpriseCatalogMaxAge 的号重拉。新加的企业号最迟一个 tick 内拉到目录；拉到之前它照常接请求。
// tick 是变量，测试调短以验证第二轮刷新。
var enterpriseCatalogTick = 5 * time.Minute

const enterpriseCatalogMaxAge = 30 * time.Minute

// refreshEnterpriseCatalogs 定时给国内版企业号各拉一份自己的模型目录（启动时先跑一轮），
// 并清掉已移除、已禁用账号的目录。单号遇 12153 时立即按 refresh session dead 隔离并清理目录；
// 其他失败只记 WARN 保留它上次的目录；被代理池拦着的号不拉，也保留。
func refreshEnterpriseCatalogs(ctx context.Context, up *upstream.Client, p *pool.Pool) {
	refreshEnterpriseCatalogsWithHook(ctx, up, p, nil)
}

func refreshEnterpriseCatalogsWithHook(ctx context.Context, up *upstream.Client, p *pool.Pool, onSessionDead func(*auth.Auth)) {
	t := time.NewTicker(enterpriseCatalogTick)
	defer t.Stop()
	for {
		refreshEnterpriseCatalogsOnceWithHook(ctx, up, p, time.Now(), onSessionDead)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func refreshEnterpriseCatalogsOnce(ctx context.Context, up *upstream.Client, p *pool.Pool, now time.Time) {
	refreshEnterpriseCatalogsOnceWithHook(ctx, up, p, now, nil)
}

func refreshEnterpriseCatalogsOnceWithHook(ctx context.Context, up *upstream.Client, p *pool.Pool, now time.Time, onSessionDead func(*auth.Auth)) {
	uids := p.EnterpriseUIDs("cn")
	keep := make(map[string]bool, len(uids))
	for _, uid := range uids {
		keep[uid] = true
		if ctx.Err() != nil {
			return
		}
		if at, ok := up.AccountCatalogFetched(uid); ok && now.Sub(at) < enterpriseCatalogMaxAge {
			continue
		}
		a := p.AuthByUID(uid)
		if a == nil {
			continue
		}
		if st, _ := p.Status(uid); st.ProxyBlocked != "" {
			continue // 代理池拦着（请求出不去）：留着上次的目录，放开后下一轮再拉
		}
		if infos, err := up.FetchAccountCatalog(a); err != nil {
			if upstream.IsSessionDead(err) {
				if p.DisableAuth(a, "refresh session dead") {
					log.Printf("WARN: [upstream] enterprise catalog %s: 刷新返回 12153，已禁用账号", logfmt.Label(a.UID, a.Nickname))
					if onSessionDead != nil {
						onSessionDead(a)
					}
				}
				delete(keep, uid)
				continue
			}
			log.Printf("WARN: [upstream] enterprise catalog %s: %v", logfmt.Label(a.UID, a.Nickname), err)
		} else {
			p.ClearSessionDead(uid)
			log.Printf("[upstream] enterprise catalog %s: %d models", logfmt.Label(a.UID, a.Nickname), len(infos))
		}
	}
	up.PruneAccountCatalogs(keep)
}

// panelListenPath 从 listen 地址提取 ":port" 形式，用于启动日志拼面板 URL
// （":7863" 或 "0.0.0.0:7863" → ":7863"；异常输入原样返回）。
func panelListenPath(listen string) string {
	for i := len(listen) - 1; i >= 0; i-- {
		if listen[i] == ':' {
			return listen[i:]
		}
	}
	return listen
}

// renameConfig 是 saveConfig 落盘用的 rename；测试换成返回 EBUSY 的假函数，模拟单文件 bind mount。
var renameConfig = os.Rename

// writeConfigTmp 建临时文件；测试换成返回 EACCES 的假函数，模拟配置目录不可写。
var writeConfigTmp = os.WriteFile

// writeConfigInPlace 直接覆盖配置文件。先写 tmp 再 rename 的原子路径有两种部署形态
// 用不了：单文件 bind mount（rename 报 EBUSY），以及配置目录不可写（容器 uid 与 /app
// 属主不同时 tmp 根本建不出来，但挂进来的 config.json 本身可写）。tmp 为空表示没建出
// 临时文件，此时写失败没有可恢复的副本，只能报错。
func writeConfigInPlace(path string, out []byte, tmp string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
		return fmt.Errorf("replace config (bind mount fallback): %w", err)
	}
	_, writeErr := configFileWrite(f, out)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := configFileClose(f)
	// 写失败时保留 tmp（挂载文件已被 O_TRUNC 破坏，tmp 里是完整新内容，
	// 可手工恢复）；写成功才清理。
	if writeErr != nil {
		if tmp != "" {
			return fmt.Errorf("replace config (bind mount fallback, 完整新内容保留在 %s): %w", tmp, writeErr)
		}
		return fmt.Errorf("replace config (bind mount fallback): %w", writeErr)
	}
	if tmp != "" {
		_ = os.Remove(tmp)
	}
	if closeErr != nil {
		return fmt.Errorf("replace config (bind mount fallback): %w", closeErr)
	}
	return nil
}

// saveConfig 面板保存配置：校验 → 落盘 → 热应用 → 返回需重启的字段列表。
//
// 热生效范围（设计取舍）：
//   - api_key / cooldown.soft_rate / features.sanitize_blacklist_fingerprints / pool.cross_realm / panel.update_check / panel.announcements / model_routes / models.hidden → livecfg 快照
//   - features.sanitize_blacklist_fingerprints / upstream.model_optimization → upstream.Client 的 atomic 开关
//   - pool.* → pool.SetBreaker/SetMaxInFlight/SetMaxRPM/SetMaxTPM/SetSoftRateMax/SetWeights/SetCostExploreInterval/SetPreferExpiring/SetCreditFloor/SetRestrictionWave
//   - schedule.* → scheduler.Reconfigure/SetBalanceInterval/SetExpiringSoonWindow
//   - logging.*（日志留存的开关、保留天数、容量上限）→ logStores.apply
//
// 需重启（涉及监听地址、HTTP client 超时、auth_dir 等装配期依赖）：
//   - listen / auth_dir / state_file / upstream.* / upstash.* / session_sticky.*（TTL 类）
//
// 落盘用"先写 tmp 再 rename"原子替换，且优先保留磁盘上的原始 JSON 结构（只改
// 面板表单覆盖到的键），避免把用户手写的注释性字段/未知键洗掉——这里直接整体
// 序列化校验后的配置，未知键在 json.Unmarshal 时已丢失，故先合并原始 map。
// 单文件 bind mount（rename 报 EBUSY）与配置目录不可写（tmp 建不出来）时退化为
// 原地覆盖，此时不原子：写一半崩掉会留下残缺文件。
func saveConfig(raw []byte, path string, live *livecfg.Holder, p *pool.Pool, up *upstream.Client, sch *scheduler.Scheduler, pacer *pace.Limiter, logs logStores) ([]string, error) {
	// 1) 解析原始 JSON 为 map（保留用户手写的未知键），再叠加面板提交的键。
	oldRaw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read current config: %w", err)
	}
	var cur, incoming map[string]any
	if err := json.Unmarshal(oldRaw, &cur); err != nil {
		cur = map[string]any{}
	}
	if err := json.Unmarshal(raw, &incoming); err != nil {
		return nil, fmt.Errorf("parse submitted config: %w", err)
	}
	merged := mergeConfigMaps(cur, incoming)

	// 2) 校验（与启动同一套 Default+normalize），失败直接返回、不落盘。
	newCfg, err := ParseConfig(mergedJSON(merged))
	if err != nil {
		return nil, err
	}

	// 3) 落盘（原子替换）。
	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	tmpErr := writeConfigTmp(tmp, out, 0o600)
	switch {
	case tmpErr == nil:
		if err := renameConfig(tmp, path); err != nil {
			// A single-file Docker bind mount cannot be renamed over its mount
			// target (Linux returns EBUSY / "device or resource busy").
			if !errors.Is(err, syscall.EBUSY) {
				return nil, fmt.Errorf("replace config: %w", err)
			}
			if err := writeConfigInPlace(path, out, tmp); err != nil {
				return nil, err
			}
		}
	case errors.Is(tmpErr, fs.ErrPermission), errors.Is(tmpErr, syscall.EROFS):
		// 目录不可写 / 只读（容器以非 10001 的 uid 运行，/app 属主仍是 app），
		// 但单文件挂进来的 config.json 本身可写：退化为原地覆盖。
		if err := writeConfigInPlace(path, out, ""); err != nil {
			return nil, fmt.Errorf("%w（临时文件 %s 也没建成：%v）", err, tmp, tmpErr)
		}
	default:
		return nil, fmt.Errorf("write config: %w", tmpErr)
	}

	// 4) 热应用：能立即生效的字段全部应用，并列出仍需重启的字段。
	live.Store(livecfg.Snapshot{
		APIKey:               newCfg.APIKey,
		SoftCooldown:         newCfg.SoftRateDur,
		SanitizeFingerprints: newCfg.Features.SanitizeBlacklistFingerprints,
		RecordClientInfo:     newCfg.Logging.RequestClientInfo,
		CrossRealm:           string(newCfg.Pool.CrossRealm),
		UpdateCheck:          newCfg.Panel.UpdateCheck,
		Announcements:        newCfg.Panel.Announcements,
		CheckinOnAdd:         newCfg.Schedule.CheckinOnAdd,
		ModelRoutes:          newCfg.ModelRoutes,
		HiddenModels:         livecfg.NormalizeHiddenModels(newCfg.Models.Hidden),
	})
	up.SanitizeFingerprints.Store(newCfg.Features.SanitizeBlacklistFingerprints)
	up.ModelOptimization.Store(newCfg.Upstream.ModelOptimization)
	up.SetDeviceTokenFile(newCfg.Upstream.DeviceTokenFile) // 外部设备令牌路径热生效，保存即清缓存重读
	applyCacheRetention(up, newCfg.Upstream.CacheRetention, newCfg.Upstream.CacheRetentionModels)
	up.SetEffortOverrides(newCfg.Upstream.EffortOverrides) // 出站强制档位热生效（空表 = 关闭）
	upstream.SetTLSMimic(newCfg.Upstream.TLSFingerprint)   // TLS 指纹伪装开关（atomic，新建连接起用）
	p.SetBreaker(newCfg.Pool.BreakerThreshold, newCfg.BreakerCooldownDur, newCfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(newCfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(newCfg.Pool.MaxInFlightGlobal)
	p.SetInFlightWait(newCfg.InFlightWaitDur)
	p.SetMaxRPM(newCfg.Pool.MaxRPM)
	p.SetMaxRPMGlobal(newCfg.Pool.MaxRPMGlobal)
	p.SetMaxTPM(newCfg.Pool.MaxTPM)
	p.SetMaxTPMGlobal(newCfg.Pool.MaxTPMGlobal)
	p.SetDegrade(newCfg.Pool.DegradeThreshold, newCfg.DegradeCooldownDur, newCfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(newCfg.SoftRateMaxDur)
	p.SetCostExploreInterval(newCfg.CostExploreIntervalDur) // costTier 探索窗口热生效（0 关停）
	p.SetCreditFloor(newCfg.Pool.CreditFloor)               // 积分保底热生效（0 = 关闭）
	p.SetRestrictionWave(newCfg.Pool.RestrictionWaveThreshold, newCfg.RestrictionWaveWindowDur, newCfg.RestrictionWavePauseDur)
	p.SetWeights(newCfg.Pool.IdleWeightPerHour, newCfg.Pool.IdleWeightMax)
	p.SetPreferExpiring(newCfg.Pool.PreferExpiring)
	p.SetExpiringFirst(newCfg.Pool.ExpiringFirst) // 快过期硬分层热生效
	p.SetUrgency(newCfg.Pool.UrgencyBaseline, newCfg.Pool.UrgencyMaxBoost, newCfg.Pool.UrgencyMinCredits)
	p.SetExpiringWindow(newCfg.ExpiringSoonDur)               // 紧迫度窗口热生效（与调度器同口径）
	p.SetCrossDomainFallback(newCfg.Pool.CrossDomainFallback) // 裸名跨域回退热生效（issue #135）
	// 出站节奏热生效：只换参数、不重建实例——重建会让所有账号的 nextAt 归零，
	// 等于瞬间放行一波突发，恰好是这一层要防的事。pacer 为 nil（裸用/测试）时
	// 是 nil receiver，SetConfig 内部静默跳过。
	pacer.SetConfig(newCfg.PacingCfg)
	_ = p.SetScheduling(newCfg.Pool.Strategy, newCfg.Pool.AccountOrder)
	sch.SetExpiringSoonWindow(newCfg.ExpiringSoonDur)
	sch.Reconfigure(
		newCfg.Schedule.CheckinHours, newCfg.Schedule.TravelHours,
		newCfg.Schedule.ActivityHours, newCfg.Schedule.KeepaliveHours, newCfg.Schedule.BlackcatHours,
		newCfg.Schedule.GrowthHours,
		!newCfg.Schedule.CheckinEnabled, !newCfg.Schedule.TravelEnabled,
		!newCfg.Schedule.ActivityEnabled, !newCfg.Schedule.KeepaliveEnabled, !newCfg.Schedule.BlackcatEnabled,
		!newCfg.Schedule.GrowthEnabled)
	sch.SetBalanceInterval(newCfg.BalanceRefreshInterval)
	sch.SetReportSchedule(newCfg.Schedule.ReportHours, !newCfg.Schedule.ReportEnabled)
	sch.SetTaskSweepInterval(newCfg.TaskSweepInterval)
	// 自动跑开关立即生效（发现间隔本身要重启，见 scheduler.StartTaskDiscover 注释）。
	panel.SetTaskDiscoverAutoRun(newCfg.Schedule.TaskDiscoverAutoRun)
	sch.SetLivenessInterval(newCfg.LivenessInterval)
	sch.SetSessionHeartbeatInterval(newCfg.SessionHeartbeatInterval)
	sch.SetIncludeDisabledInTasks(newCfg.Schedule.IncludeDisabledInTasks)
	logs.apply(newCfg)

	return restartRequiredFields(newCfg), nil
}

// applyCNChatBase 把 config cn.chat_base 装配进上游 client；空则保留内置默认，
// 老配置（无 cn 段）行为不变。
func applyCNChatBase(up *upstream.Client, cfg *Config) {
	if cfg.CN.ChatBase != "" {
		up.ChatBaseCN = cfg.CN.ChatBase
	}
}

// applyCacheRetention 把 upstream.cache_retention / cache_retention_models 装到出站 client 上（面板保存
// 热生效）。值写错不算致命：记一行日志、这次按「不补」处理，别把整个网关拦在启动上。
func applyCacheRetention(up *upstream.Client, retention, models string) {
	pol, err := upstream.ParseCacheRetentionPolicy(retention, models)
	if err != nil {
		log.Printf("配置 WARN %v，这次按不补 cache_retention 处理", err)
	}
	if pol.Retention == "" {
		up.CacheRetention.Store(nil)
		return
	}
	up.CacheRetention.Store(&pol)
}

// logStores 日志留存要热改的几样：请求记录归档、任务日志、系统日志、积分获取流水、用量统计。零值什么都不改。
type logStores struct {
	requests *reqlog.Recorder
	task     *logarchive.Store
	system   *logarchive.Store
	credit   *logarchive.Store
	usage    *usage.Recorder
}

// apply 把配置里的开关、保留天数、容量上限交给各自的归档，马上按新规则清理一次。
func (l logStores) apply(c *Config) {
	l.requests.SetArchive(c.Logging.RequestArchiveEnabled, c.Logging.RequestRetentionDays, int64(c.Logging.RequestArchiveMaxMB)<<20)
	l.task.Reconfigure(c.Logging.TaskLogEnabled, c.Logging.TaskLogRetentionDays, int64(c.Logging.TaskLogMaxMB)<<20)
	l.system.Reconfigure(c.Logging.SystemLogEnabled, c.Logging.SystemLogRetentionDays, int64(c.Logging.SystemLogMaxMB)<<20)
	l.credit.Reconfigure(c.Logging.CreditLogEnabled, c.Logging.CreditLogRetentionDays, int64(c.Logging.CreditLogMaxMB)<<20)
	l.usage.SetRetentionDays(c.Logging.UsageRetentionDays)
}

// retentionText 保留天数的说法：「保留 7 天」或「永久保留」。
func retentionText(days int) string {
	if days <= 0 {
		return "永久保留"
	}
	return fmt.Sprintf("保留 %d 天", days)
}

// runtimeLogText 一类运行日志的留存设置：「已关闭」或「保留 30 天、上限 20 MiB」。
func runtimeLogText(enabled bool, days, maxMB int) string {
	if !enabled {
		return "已关闭"
	}
	return fmt.Sprintf("%s、上限 %d MiB", retentionText(days), maxMB)
}

// restartRequiredFields 返回本次改动中无法热生效、需要重启进程的字段名。
// 恒返回完整清单中的"与当前进程装配期依赖相关"的项——面板据此提示用户。
func restartRequiredFields(c *Config) []string {
	var out []string
	// 这些字段在进程内被监听地址/HTTP client/目录句柄等装配期对象捕获。
	if c.Listen != "" {
		out = append(out, "listen")
	}
	if c.AuthDir != "" {
		out = append(out, "auth_dir")
	}
	if c.StateFile != "" {
		out = append(out, "state_file")
	}
	out = append(out, "upstream.timeout_seconds", "upstream.header_timeout_seconds", "upstream.idle_timeout_seconds")
	// upstream.user_agent 在装配期被写进出站 client（main.go 的 up.UserAgent = ...），
	// 之后不再读取——不在 livecfg 热快照里，也无法热改。此前漏列，导致面板改完
	// 显示"已保存"却不提示需要重启，用户以为没生效（issue #102 附带发现 2）。
	out = append(out, "upstream.user_agent")
	// cn.chat_base 同样只在装配期写进 up.ChatBaseCN（请求路径并发读取，不做热改）。
	out = append(out, "cn.chat_base")
	if c.Upstash.URL != "" || c.Upstash.Token != "" {
		out = append(out, "upstash")
	}
	if len(c.DNSServers) > 0 {
		out = append(out, "dns_servers")
	}
	out = append(out, "session_sticky.ttl", "session_sticky.gc_interval")
	out = append(out, "server.read_timeout")
	return out
}

// mergeConfigMaps 把 incoming 深合并进 cur（原地），返回 cur。
// 对嵌套对象逐键覆盖而不是整体替换：面板表单只提交它管理的键，
// 未提交的兄弟键（含用户手写的未知键）保持原样。
func mergeConfigMaps(cur, incoming map[string]any) map[string]any {
	for k, v := range incoming {
		if inMap, ok := v.(map[string]any); ok {
			if curMap, ok := cur[k].(map[string]any); ok {
				cur[k] = mergeConfigMaps(curMap, inMap)
				continue
			}
		}
		cur[k] = v
	}
	return cur
}

// mergedJSON 把合并后的 map 序列化回 JSON（供 ParseConfig 校验）。
func mergedJSON(m map[string]any) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}
