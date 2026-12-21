package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

/* ================================================================== */
/* Loomy 登录链路测试（v2 协议；账号服务 getPuKey/byPwd 保留为登录与续期） */
/* ================================================================== */

// TestLoomyPasswordLoginPersists 密码登录入库：api=v2/session/userId/phone/loginMode=password。
func TestLoomyPasswordLoginPersists(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case wsPath("/auth/me"):
				if r.Header.Get("token") != "SESS-PWD" {
					w.WriteHeader(401)
					return
				}
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"userId": "U-PWD-1", "maskedPhone": "138****0000", "nickname": "昵称",
				}})
			default:
				w.WriteHeader(404)
			}
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "R"}})
			case "/login/account/byPwd":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{
					"session": "SESS-PWD", "userid": "U-PWD-1", "phone": loomyV2TestPhone, "nickname": "昵称",
				}})
			default:
				w.WriteHeader(404)
			}
		})

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyV2TestPhone, "password": "PWD-123",
		}),
	})
	if err != nil {
		t.Fatalf("密码登录应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if asString(stored.Ext["api"]) != "v2" {
		t.Errorf("api 应为 v2，实际 %q", stored.Ext["api"])
	}
	if asString(stored.Ext["session"]) != "SESS-PWD" {
		t.Errorf("session 不对: %q", stored.Ext["session"])
	}
	if asString(stored.Ext["userId"]) != "U-PWD-1" {
		t.Errorf("userId 不对: %q", stored.Ext["userId"])
	}
	if asString(stored.Ext["phone"]) != loomyV2TestPhone {
		t.Errorf("phone 不对: %q", stored.Ext["phone"])
	}
	if asString(stored.Ext["loginMode"]) != "password" {
		t.Errorf("loginMode 不对: %q", stored.Ext["loginMode"])
	}
	if asString(stored.Ext["password"]) != "PWD-123" {
		t.Error("密码必须落库（自动续期用）")
	}
}

// TestLoomyAutoReloginOnTokenDead 401 时用存的密码重新 byPwd 换新 session 并回写。
func TestLoomyAutoReloginOnTokenDead(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	var byPwdCalls, summaryCalls int32
	var secondToken string
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case wsPath("/auth/points-summary"):
				n := atomic.AddInt32(&summaryCalls, 1)
				if n == 1 {
					w.WriteHeader(401)
					loomyV2WriteJSON(w, map[string]any{"success": false, "code": "UNAUTHENTICATED"})
					return
				}
				secondToken = r.Header.Get("token")
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"permanent": 100, "daily": 20,
					"dailyCheckIn": map[string]any{"status": "available", "businessDate": loomyV2Today()},
				}})
			case wsPath("/points/daily-check-in"):
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"dailyCheckIn": map[string]any{"status": "claimed", "amount": 5000, "businessDate": loomyV2Today()},
				}})
			default:
				w.WriteHeader(404)
			}
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "R"}})
			case "/login/account/byPwd":
				atomic.AddInt32(&byPwdCalls, 1)
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{
					"session": "SESS-NEW", "userid": "U-100", "phone": loomyV2TestPhone,
				}})
			default:
				w.WriteHeader(404)
			}
		})

	acct := &Account{
		ID: "lv-relogin", Label: "Loomy",
		Ext: map[string]any{"session": "SESS-OLD", "password": "PWD-123", "phone": loomyV2TestPhone},
	}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}

	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("续期后应签到成功，实际 %s（%s）", res.State, res.Msg)
	}
	if byPwdCalls != 1 {
		t.Fatalf("byPwd 应只续期 1 次，实际 %d", byPwdCalls)
	}
	if asString(acct.Ext["session"]) != "SESS-NEW" {
		t.Errorf("session 应回写为新值: %q", acct.Ext["session"])
	}
	if secondToken != "SESS-NEW" {
		t.Errorf("续期后请求应带新 token: %q", secondToken)
	}
}

// TestLoomyPasteStillWorks 粘贴 session：auth/me（token 头）校验通过才入库。
func TestLoomyPasteStillWorks(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath("/auth/me") {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("token") != "SESS-PASTE" {
			w.WriteHeader(401)
			return
		}
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
			"userId": "U-PASTE", "maskedPhone": "138****0000",
		}})
	})

	// 纯字符串粘贴（老行为）
	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: "SESS-PASTE"})
	if err != nil {
		t.Fatalf("粘贴 session 应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if asString(stored.Ext["session"]) != "SESS-PASTE" {
		t.Errorf("session 不对: %q", stored.Ext["session"])
	}
	if asString(stored.Ext["userId"]) != "U-PASTE" {
		t.Errorf("userId 不对: %q", stored.Ext["userId"])
	}
	if asString(stored.Ext["loginMode"]) != "session" {
		t.Errorf("loginMode 不对: %q", stored.Ext["loginMode"])
	}
}

// TestLoomySecretsNeverLeak 错误文案不得含密码 / session / akSecret。
func TestLoomySecretsNeverLeak(t *testing.T) {
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			loomyV2WriteJSON(w, map[string]any{"code": "500", "message": "内部错误 " + loomyAccountAKSecret})
		})

	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyV2TestPhone, "password": "PWD-SECRET",
		}),
	})
	if err == nil {
		t.Fatal("应报错")
	}
	for _, sec := range []string{"PWD-SECRET", loomyAccountAKSecret} {
		if sec == "" {
			continue
		}
		if strings.Contains(err.Error(), sec) {
			t.Fatalf("错误文案泄漏凭据 %q: %s", sec, err.Error())
		}
	}

	// 签到失败文案不得含 session
	app2 := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	acct := &Account{ID: "lv-leak2", Label: "Loomy", Ext: map[string]any{"session": "SESS-LEAK2"}}
	_ = app2.loomyAppend(acct)
	res := app2.loomySigninV2(context.Background(), acct, false)
	if strings.Contains(res.Msg, "SESS-LEAK2") || strings.Contains(acct.LastMsg, "SESS-LEAK2") {
		t.Fatalf("签到文案泄漏 session: %s / %s", res.Msg, acct.LastMsg)
	}
}

// TestLoomyClaimBadInput 缺字段 / 未知模式 → 报错，不落库。
func TestLoomyClaimBadInput(t *testing.T) {
	app := newTestApp(t)
	cases := []struct {
		name string
		text string
	}{
		{"empty", ""},
		{"unknown-mode", `{"mode":"magic"}`},
		{"password-no-phone", `{"mode":"password","password":"p"}`},
		{"password-no-pwd", `{"mode":"password","phone":"13800000000"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: tc.text})
			if err == nil {
				t.Fatal("应报错")
			}
		})
	}
	if n := loomyAccountCount(t, app); n != 0 {
		t.Fatalf("失败绝不能入库，实际 %d", n)
	}
}

// TestLoomyAccountServiceBusinessErrorNotPersisted 账号服务业务错误不落库。
func TestLoomyAccountServiceBusinessErrorNotPersisted(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) },
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{"pukey": pub}})
			case "/login/account/byPwd":
				loomyV2WriteJSON(w, map[string]any{"errorCode": "200001", "message": "账号或密码错误"})
			default:
				w.WriteHeader(404)
			}
		})

	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{"mode": "password", "phone": loomyV2TestPhone, "password": "bad"}),
	})
	if err == nil {
		t.Fatal("业务错误应报错")
	}
	if !strings.Contains(err.Error(), "账号或密码错误") {
		t.Errorf("错误文案应含上游 message: %v", err)
	}
	if n := loomyAccountCount(t, app); n != 0 {
		t.Fatalf("业务错误绝不能入库，实际 %d", n)
	}
}

// TestLoomyLoginSMSRoute /loomy/api/login/sms 走 v2 挑战发起；其它平台 404。
func TestLoomyLoginSMSRoute(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath("/auth/sms-challenges") {
			w.WriteHeader(404)
			return
		}
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
			"challengeId": "CH-1", "claimToken": "CT-1",
			"verificationUrl": "/api/workspace/auth/sms-verification#challengeId=CH-1&pageToken=PT-1",
		}})
	})

	body := `{"phone":"13800000000"}`
	req := httptest.NewRequest(http.MethodPost, "/loomy/api/login/sms", strings.NewReader(body))
	req.Header.Set("X-Admin-Token", "test-token")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out["handle"] == "" || out["verificationUrl"] == nil || out["pollMs"] == nil {
		t.Fatalf("响应缺字段: %+v", out)
	}

	// 其它平台无此路由
	req2 := httptest.NewRequest(http.MethodPost, "/workbuddy/api/login/sms", strings.NewReader(body))
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("其它平台应为 404，实际 %d", rec2.Code)
	}
}

// TestLoomyFlowAndCaps 流程与指标声明。
func TestLoomyFlowAndCaps(t *testing.T) {
	p := &loomyPlatform{}
	if p.Key() != "loomy" || p.Label() != "Loomy" || p.Flow() != FlowPaste {
		t.Errorf("基础声明不对: %s/%s/%s", p.Key(), p.Label(), p.Flow())
	}
	if len(p.Metrics()) == 0 {
		t.Error("应有 credits 指标")
	}
}
