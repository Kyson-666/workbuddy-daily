package main

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

/* ================================================================== */
/* Loomy 平台适配器测试：注册 / 列表判定 / 脱敏 / 跳过 / v2 探活。        */
/* 协议链路与签到结论见 loomy_v2_test.go。                                */
/* ================================================================== */

// TestLoomyPlatformRegistered 平台注册、flow、指标声明。
func TestLoomyPlatformRegistered(t *testing.T) {
	app := newTestApp(t)
	p := app.byKey("loomy")
	if p == nil {
		t.Fatal("loomy 平台没注册")
	}
	if p.Key() != "loomy" || p.Label() != "Loomy" || p.Flow() != FlowPaste {
		t.Fatalf("平台基本信息不对: %s %s %s", p.Key(), p.Label(), p.Flow())
	}
	if p.Caps().Local {
		t.Fatal("Loomy 不依赖 127.0.0.1 回调，不该带 local")
	}
	ms := p.Metrics()
	if len(ms) == 0 || ms[0].K != "credits" {
		t.Fatalf("指标列不对: %+v", ms)
	}
}

// TestLoomyDescribeStates 列表行判定：已签 / 失效 / 失败 / 限流 / 未签。
func TestLoomyDescribeStates(t *testing.T) {
	p := &loomyPlatform{}

	cases := []struct {
		name       string
		acct       *Account
		v          viewCtx
		wantTag    string
		wantTone   string
	}{
		{"checked", &Account{LastState: "checked", LastMsg: "已完成"}, viewCtx{SignedToday: true}, "已签", "ok"},
		{"signed-not-checked", &Account{LastState: ""}, viewCtx{SignedToday: true}, "已签", "ok"},
		{"token-dead", &Account{LastState: "token_dead", LastMsg: "登录态失效"}, viewCtx{}, "登录态失效", "bad"},
		{"error", &Account{LastState: "error", LastMsg: "签到失败"}, viewCtx{RanToday: true}, "签到失败", "bad"},
		{"rate", &Account{LastState: "rate"}, viewCtx{}, "限流冷却", "warn"},
		{"idle", &Account{LastState: ""}, viewCtx{}, "今日未签", "idle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, tone, _ := p.Describe(tc.acct, tc.v)
			if tag != tc.wantTag || tone != tc.wantTone {
				t.Errorf("判定不对: tag=%q tone=%q，期望 %q/%q", tag, tone, tc.wantTag, tc.wantTone)
			}
		})
	}
}

// TestLoomyMask 脱敏只保留前 4 后 4。
func TestLoomyMask(t *testing.T) {
	if got := loomyMask("SESS-ABCDEFGHIJKLMNOP"); !strings.Contains(got, "SESS") || !strings.Contains(got, "MNOP") {
		t.Errorf("脱敏结果不对: %q", got)
	}
	if got := loomyMask("12345"); got != "长度 5" {
		t.Errorf("短串脱敏不对: %q", got)
	}
	if got := loomyMask(""); got != "空" {
		t.Errorf("空串脱敏不对: %q", got)
	}
}

// TestLoomySigninSkippedZeroRequests 今日已签 → skipped，不发任何请求。
func TestLoomySigninSkippedZeroRequests(t *testing.T) {
	var anyCalls int32
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&anyCalls, 1)
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{}})
	})
	acct := &Account{ID: "lv-skip", Label: "Loomy", Ext: map[string]any{"session": "SESS-SKIP"}}
	acct.LastOkDate = loomyV2Today()
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "skipped" {
		t.Fatalf("应为 skipped，实际 %s（%s）", res.State, res.Msg)
	}
	if anyCalls != 0 {
		t.Fatalf("skipped 时不该有任何请求，实际 %d 次", anyCalls)
	}
}

// TestLoomyKeepaliveV2 v2 只读探活：200 成功；401 落 token_dead。
func TestLoomyKeepaliveV2(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath("/auth/me") {
			w.WriteHeader(404)
			return
		}
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U-1"}})
	})
	acct := &Account{ID: "lv-keep", Label: "Loomy", Ext: map[string]any{"session": "SESS-KEEP"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	if err := (&loomyPlatform{}).Keepalive(context.Background(), app, acct); err != nil {
		t.Fatalf("探活应成功: %v", err)
	}

	app2 := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		loomyV2WriteJSON(w, map[string]any{"success": false, "code": "UNAUTHENTICATED"})
	})
	acct2 := &Account{ID: "lv-keep2", Label: "Loomy", Ext: map[string]any{"session": "SESS-DEAD"}}
	if err := app2.loomyAppend(acct2); err != nil {
		t.Fatal(err)
	}
	err := (&loomyPlatform{}).Keepalive(context.Background(), app2, acct2)
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if acct2.LastState != "token_dead" {
		t.Fatalf("探活应落 token_dead: %s", acct2.LastState)
	}
}
