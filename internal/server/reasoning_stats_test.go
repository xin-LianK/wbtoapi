// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

package server

import "testing"

func TestStreamUsageCarriesReasoningTokens(t *testing.T) {
	s := &chatStatsReader{}
	s.parseSSELine(`data: {"usage":{"prompt_tokens":8000,"completion_tokens":500,"total_tokens":8500,"completion_tokens_details":{"reasoning_tokens":120}}}`)
	d := s.Usage()
	if !d.HasReasoningTokens || d.ReasoningTokens != 120 {
		t.Fatalf("stream reasoning = (%d, %v), want (120, true)", d.ReasoningTokens, d.HasReasoningTokens)
	}

	empty := &chatStatsReader{}
	empty.parseSSELine(`data: {"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
	if ed := empty.Usage(); ed.HasReasoningTokens {
		t.Fatal("上游未给 reasoning_tokens 时 HasReasoningTokens 应为 false")
	}
}

func TestNonStreamUsageCarriesReasoningTokens(t *testing.T) {
	resp := map[string]any{"usage": map[string]any{
		"prompt_tokens": float64(100), "completion_tokens": float64(50),
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(30)},
	}}
	d := usageDeltaFromResponse(resp)
	if !d.HasReasoningTokens || d.ReasoningTokens != 30 {
		t.Fatalf("non-stream reasoning = (%d, %v), want (30, true)", d.ReasoningTokens, d.HasReasoningTokens)
	}
}
