// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// TestShouldRetryChat401 401 刷新重发的判定边界：
//   - 401 且非 12153 → 值得先刷新再原位重发一次（APISIX 提前吊销 accessToken 的典型形态）；
//   - 12153 会话终态、有 refreshToken 才有得刷，否则只能禁用换号；
//   - 403/429 与号本身无关的刷新救不回来。
func TestShouldRetryChat401(t *testing.T) {
	acct := &auth.Auth{UID: "u-1", RefreshToken: "rt-1"}
	noRT := &auth.Auth{UID: "u-2"}
	apisix401 := `<html><head><title>401 Authorization Required</title></head><body>openresty</body></html>`

	cases := []struct {
		name   string
		status int
		body   string
		err    error
		acct   *auth.Auth
		want   bool
	}{
		{"401 HTML 可刷新", 401, apisix401, nil, acct, true},
		{"401 空体也可刷新", 401, "", nil, acct, true},
		{"401 + 12153 会话终态不刷新", 401, `{"code":12153,"msg":"invalid refresh token"}`, nil, acct, false},
		{"无 refreshToken 不刷新", 401, apisix401, nil, noRT, false},
		{"403 不刷新", 403, `{"msg":"forbidden"}`, nil, acct, false},
		{"429 不刷新", 429, `{"code":6020}`, nil, acct, false},
		{"已分类的 401 错误", 0, "", &upstream.Error{Kind: upstream.ErrWafBlock, Status: 401}, acct, true},
		{"已分类的 12153 错误", 0, "", &upstream.Error{Kind: upstream.ErrSessionDead, Status: 401}, acct, false},
	}
	for _, tc := range cases {
		if got := shouldRetryChat401(tc.status, []byte(tc.body), tc.err, tc.acct); got != tc.want {
			t.Errorf("%s: shouldRetryChat401 = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestChatStaleRefresh12153DoesNotDisableReloggedAccount 验证在途请求用旧凭证触发 12153 刷新失败时，
// 若并发重新登录已经替换为新凭证，旧请求的错误处理不得把新凭证再次禁用。
func TestChatStaleRefresh12153DoesNotDisableReloggedAccount(t *testing.T) {
	old := rotateBackoffBase
	rotateBackoffBase = 0
	t.Cleanup(func() { rotateBackoffBase = old })

	fp := t.TempDir() + "/workbuddy-u-relog.json"
	oldAcct := &auth.Auth{
		UID:          "u-relog",
		Nickname:     "老号",
		AccessToken:  "at-old",
		RefreshToken: "rt-old",
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
		FilePath:     fp,
	}
	if err := oldAcct.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p := testPoolWith(oldAcct)

	var swapped atomic.Bool
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v2/plugin/auth/token/refresh":
				// 模拟旧刷新在途期间，用户完成了重新登录并替换池内凭证。
				if swapped.CompareAndSwap(false, true) {
					nextAcct := &auth.Auth{
						UID:          "u-relog",
						Nickname:     "老号",
						AccessToken:  "at-fresh",
						RefreshToken: "rt-fresh",
						ExpiresAt:    time.Now().Add(time.Hour).Unix(),
					}
					if err := p.ReplaceLogin(oldAcct, nextAcct); err != nil {
						t.Errorf("ReplaceLogin failed: %v", err)
					}
				}
				return textResp(http.StatusUnauthorized, "application/json", `{"code":12153,"msg":"session dead"}`), nil
			case "/v2/chat/completions":
				if r.Header.Get("Authorization") == "Bearer at-fresh" {
					return textResp(http.StatusOK, "text/event-stream",
						"data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"), nil
				}
				return textResp(http.StatusUnauthorized, "application/json", `{"code":12153,"msg":"session dead"}`), nil
			default:
				return textResp(http.StatusNotFound, "application/json", `{"code":404}`), nil
			}
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}

	h := NewHandler(Config{Pool: p, Upstream: up, SoftCooldown: time.Minute, RefreshSkew: 5 * time.Minute, MaxRotate: 2})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	st, ok := p.Status("u-relog")
	if !ok || st.Disabled {
		t.Fatalf("重登后的新凭证不应被旧刷新 12153 禁用: ok=%v st=%+v", ok, st)
	}
	if cur := p.AuthByUID("u-relog"); cur == nil || cur.AccessTokenValue() != "at-fresh" {
		t.Fatalf("池中应保留重登后的新凭证，got %+v", cur)
	}
}
