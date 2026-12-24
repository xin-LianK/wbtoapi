// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

package upstream

import "testing"

func TestUsageReasoningTokens(t *testing.T) {
	cases := []struct {
		name  string
		usage map[string]any
		want  float64
		ok    bool
	}{
		{"details 标准写法", map[string]any{"completion_tokens_details": map[string]any{"reasoning_tokens": float64(12000)}}, 12000, true},
		{"details 为 0 也算观测", map[string]any{"completion_tokens_details": map[string]any{"reasoning_tokens": 0.0}}, 0, true},
		{"顶层别名", map[string]any{"reasoning_tokens": int64(42)}, 42, true},
		{"output_tokens_details", map[string]any{"output_tokens_details": map[string]any{"reasoning_tokens": float64(7)}}, 7, true},
		{"嵌套缺失回退顶层", map[string]any{"completion_tokens_details": "bad", "reasoning_tokens": float64(9)}, 9, true},
		{"嵌套负数回退顶层", map[string]any{"completion_tokens_details": map[string]any{"reasoning_tokens": -1.0}, "reasoning_tokens": float64(3)}, 3, true},
		{"字段缺失", map[string]any{"completion_tokens": float64(100)}, 0, false},
		{"非数值", map[string]any{"reasoning_tokens": "12"}, 0, false},
		{"nil", nil, 0, false},
	}
	for _, tc := range cases {
		got, ok := UsageReasoningTokens(tc.usage)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
