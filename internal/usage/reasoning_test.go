// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

package usage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestReasoningTokensAccumulateAndRollup(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	r := New(path)
	old := now.Add(-hourlyKeep - 2*time.Hour)

	r.Add(now, "cn", "u1", "m", Delta{TotalTokens: 1000, HasTotal: true, HasReasoning: true, ReasoningTokens: 120}, true)
	// 没回 reasoning 的请求不能拿另一个 Delta 的值凑数
	r.Add(now, "cn", "u1", "m", Delta{TotalTokens: 500, HasTotal: true, ReasoningTokens: 999}, true)
	// 另一个倍率桶 + 超时折叠成日桶
	r.Add(old, "cn", "u1", "m", Delta{ModelRate: "0.5", TotalTokens: 200, HasTotal: true, HasReasoning: true, ReasoningTokens: 30}, true)
	r.Rollup(now)

	snap := r.Snapshot(0, nil)
	if snap.Totals.ReasoningTokens != 150 {
		t.Fatalf("totals reasoning = %d, want 150", snap.Totals.ReasoningTokens)
	}
	if len(snap.ByModel) != 1 || snap.ByModel[0].ReasoningTokens != 150 {
		t.Fatalf("by_model reasoning = %+v, want 150", snap.ByModel)
	}
	// 跨重启落盘加载后仍在
	r.Save()
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals.ReasoningTokens; got != 150 {
		t.Fatalf("reload reasoning = %d, want 150", got)
	}
}
