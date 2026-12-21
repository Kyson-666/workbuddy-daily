package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

/* ================================================================== */
/* Loomy v2（workspace 协议）测试：httptest 假上游，不联网。              */
/* 短信挑战（sms2）相关用例对应保留实现，**未经真实账号端到端实测**。     */
/* ================================================================== */

const loomyV2TestPhone = "13800000000"

// wsPath 拼出 workspace 完整路径（客户端固定带 /api/workspace/ 前缀）。
func wsPath(p string) string { return "/api/workspace" + p }

func loomyV2StartChallengeJSON() map[string]any {
	return map[string]any{"success": true, "data": map[string]any{
		"challengeId":    "CH-1",
		"claimToken":     "CT-1",
		"verificationUrl": "/api/workspace/auth/sms-verification#challengeId=CH-1&pageToken=PT-1",
	}}
}

var loomyV2KeyOnce sync.Once
var loomyV2Priv *rsa.PrivateKey
var loomyV2PubB64 string

func loomyV2TestKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	loomyV2KeyOnce.Do(func() {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		loomyV2Priv = priv
		loomyV2PubB64 = base64.StdEncoding.EncodeToString(der)
	})
	return loomyV2Priv, loomyV2PubB64
}

func loomyV2ClaimJSON(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// withLoomyWS 起假 workspace 服务并把 loomyV2API 指向它。
func withLoomyWS(t *testing.T, h http.HandlerFunc) *App {
	t.Helper()
	app := newTestApp(t)
	srv := httptest.NewServer(h)
	old := loomyV2API
	loomyV2API = srv.URL
	t.Cleanup(func() { loomyV2API = old; srv.Close() })
	return app
}

// withLoomyAcctSrv 起假旧账号服务（getPuKey/byPwd）。
func withLoomyAcctSrv(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	oldB, oldID, oldSec, oldApp := loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID
	loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID = srv.URL, "test-ak", "test-secret", "GM3LOOMY"
	t.Cleanup(func() {
		loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID = oldB, oldID, oldSec, oldApp
		srv.Close()
	})
}

// withLoomyPasswordApp 同时起 workspace + 账号服务，供密码登录 + 签到全链路用例。
func withLoomyPasswordApp(t *testing.T, wsH, acctH http.HandlerFunc) *App {
	t.Helper()
	app := newTestApp(t)
	if wsH != nil {
		srv := httptest.NewServer(wsH)
		old := loomyV2API
		loomyV2API = srv.URL
		t.Cleanup(func() { loomyV2API = old; srv.Close() })
	}
	if acctH != nil {
		withLoomyAcctSrv(t, acctH)
	}
	return app
}

func loomyV2WriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func loomyV2Today() string {
	return bjDay(time.Now().UnixMilli(), time.FixedZone("CST", 8*3600))
}

/* ------------------------------------------------------------------ */
/* R4：密码登录 → 签到全链路（写操作只发一次；v2 头带 token，不带旧头）    */
/* ------------------------------------------------------------------ */

func TestLoomyV2PasswordLoginThenSignin(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	var summaryCalls, checkInCalls, meCalls int32
	var sawToken, sawAuth, sawVersion, sawUA string

	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case wsPath("/auth/me"):
				atomic.AddInt32(&meCalls, 1)
				sawToken = r.Header.Get("token")
				sawAuth = r.Header.Get("Authorization")
				sawVersion = r.Header.Get("loomy-version")
				sawUA = r.Header.Get("User-Agent")
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"userId": "U-PWD-100", "maskedPhone": "138****0000", "nickname": "昵称",
				}})
			case wsPath("/auth/points-summary"):
				n := atomic.AddInt32(&summaryCalls, 1)
				// 第一次未签；第二次已签（幂等空操作）
				status := "available"
				if n >= 2 {
					status = "claimed"
				}
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"permanent": 26306, "daily": 3815,
					"dailyCheckIn": map[string]any{
						"status": status, "amount": 5000, "businessDate": loomyV2Today(),
					},
				}})
			case wsPath("/points/daily-check-in"):
				atomic.AddInt32(&checkInCalls, 1)
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
					"dailyCheckIn": map[string]any{
						"status": "claimed", "amount": 5000, "businessDate": loomyV2Today(),
					},
				}})
			case wsPath("/points/first-login"):
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"alreadyProcessed": true}})
			default:
				w.WriteHeader(404)
			}
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"}})
			case "/login/account/byPwd":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{
					"session": "SESS-V2-PWD", "userid": "U-PWD-100", "phone": loomyV2TestPhone, "nickname": "昵称",
				}})
			default:
				w.WriteHeader(404)
			}
		})

	// 1) 密码登录入库
	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyV2TestPhone, "password": "S3cret!密码",
		}),
	})
	if err != nil {
		t.Fatalf("密码登录应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if got := asString(stored.Ext["api"]); got != "v2" {
		t.Errorf("api 应为 v2，实际 %q", got)
	}
	if got := asString(stored.Ext["session"]); got != "SESS-V2-PWD" {
		t.Errorf("session 没落库: %q", got)
	}
	if got := asString(stored.Ext["userId"]); got != "U-PWD-100" {
		t.Errorf("userId 不对: %q", got)
	}
	if got := asString(stored.Ext["loginMode"]); got != "password" {
		t.Errorf("loginMode 不对: %q", got)
	}
	if _, ok := stored.Ext["password"]; !ok {
		t.Error("密码必须存 Ext（自动续期用）")
	}

	// 2) 首次签到：未签 → 发 daily-check-in
	res := app.loomySigninV2(context.Background(), stored, false)
	if res.State != "checked" {
		t.Fatalf("首次签到应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if stored.Credits == nil || *stored.Credits != 30121 {
		t.Errorf("余额应为 permanent+daily=30121，实际 %v", stored.Credits)
	}
	if checkInCalls != 1 {
		t.Fatalf("daily-check-in 首次应只发 1 次，实际 %d", checkInCalls)
	}

	// 3) 第二次签到：summary 已签 → already，写操作不得再发（force 跳过今日已签的早退分支）
	res2 := app.loomySigninV2(context.Background(), stored, true)
	if res2.State != "already" {
		t.Fatalf("第二次应为 already，实际 %s（%s）", res2.State, res2.Msg)
	}
	if checkInCalls != 1 {
		t.Fatalf("幂等场景下 daily-check-in 全程只发 1 次，实际 %d", checkInCalls)
	}

	// 4) v2 请求头：带 token，不带 Authorization / loomy-version / macOS UA
	if sawToken != "SESS-V2-PWD" {
		t.Errorf("token 头不对: %q", sawToken)
	}
	if sawAuth != "" {
		t.Errorf("不应带 Authorization 头: %q", sawAuth)
	}
	if sawVersion != "" {
		t.Errorf("不应带 loomy-version 头: %q", sawVersion)
	}
	if strings.Contains(sawUA, "macOS") {
		t.Errorf("不应伪装 macOS UA: %q", sawUA)
	}
}

/* ------------------------------------------------------------------ */
/* §5 7) summary 已签 → already，不发写请求                              */
/* ------------------------------------------------------------------ */

func TestLoomyV2SigninAlready(t *testing.T) {
	var checkInCalls int32
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/points-summary"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"permanent": 100, "daily": 20,
				"dailyCheckIn": map[string]any{
					"status": "claimed", "amount": 5000, "businessDate": loomyV2Today(),
				},
			}})
		case wsPath("/points/daily-check-in"):
			atomic.AddInt32(&checkInCalls, 1)
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
		}
	})
	acct := &Account{ID: "lv-already", Label: "Loomy", Ext: map[string]any{"session": "SESS-ALREADY"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "already" {
		t.Fatalf("应为 already，实际 %s（%s）", res.State, res.Msg)
	}
	if checkInCalls != 0 {
		t.Fatalf("已签不应发 daily-check-in，实际 %d 次", checkInCalls)
	}
	if acct.LastOkDate != loomyV2Today() {
		t.Errorf("LastOkDate 未写今天: %s", acct.LastOkDate)
	}
}

/* ------------------------------------------------------------------ */
/* §5 8) 未签 → daily-check-in，body businessDate，token 头，checked 余额 */
/* ------------------------------------------------------------------ */

func TestLoomyV2SigninChecked(t *testing.T) {
	var checkInCalls int32
	var sawToken, sawBody string
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/points-summary"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"permanent": 26306, "daily": 3815,
				"dailyCheckIn": map[string]any{"status": "available", "amount": 0, "businessDate": loomyV2Today()},
			}})
		case wsPath("/points/daily-check-in"):
			atomic.AddInt32(&checkInCalls, 1)
			sawToken = r.Header.Get("token")
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			sawBody = string(buf[:n])
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"dailyCheckIn": map[string]any{"status": "claimed", "amount": 5000, "businessDate": loomyV2Today()},
			}})
		case wsPath("/points/first-login"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"alreadyProcessed": true}})
		default:
			w.WriteHeader(404)
		}
	})
	acct := &Account{ID: "lv-checked", Label: "Loomy", Ext: map[string]any{"session": "SESS-CHECK"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if checkInCalls != 1 {
		t.Fatalf("daily-check-in 应发 1 次，实际 %d", checkInCalls)
	}
	if sawToken != "SESS-CHECK" {
		t.Errorf("token 头不对: %q", sawToken)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(sawBody), &body); err != nil {
		t.Fatalf("check-in body 不是 JSON: %s", sawBody)
	}
	if asString(body["businessDate"]) != loomyV2Today() {
		t.Errorf("businessDate 不对: %q", body["businessDate"])
	}
	if acct.Credits == nil || *acct.Credits != 30121 {
		t.Errorf("余额应为 30121，实际 %v", acct.Credits)
	}
}

/* ------------------------------------------------------------------ */
/* §5 9) 409 需安全验证 → error，不判 token_dead，不写 LastOkDate         */
/* ------------------------------------------------------------------ */

func TestLoomyV2SigninVerificationRequired(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/points-summary"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"permanent": 100, "daily": 20,
				"dailyCheckIn": map[string]any{"status": "available", "businessDate": loomyV2Today()},
			}})
		case wsPath("/points/daily-check-in"):
			w.WriteHeader(409)
			loomyV2WriteJSON(w, map[string]any{"success": false, "code": "FREE_REWARD_VERIFICATION_REQUIRED", "error": "需要安全验证"})
		default:
			w.WriteHeader(404)
		}
	})
	acct := &Account{ID: "lv-409", Label: "Loomy", Ext: map[string]any{"session": "SESS-409"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "error" {
		t.Fatalf("应为 error，实际 %s（%s）", res.State, res.Msg)
	}
	if acct.LastState == "token_dead" {
		t.Fatal("409 需验证不得判 token_dead")
	}
	if acct.LastOkDate != "" {
		t.Fatal("需验证失败不得写 LastOkDate")
	}
	if !strings.Contains(res.Msg, "安全验证") {
		t.Errorf("错误文案应提示安全验证: %s", res.Msg)
	}
}

/* ------------------------------------------------------------------ */
/* §5 10) 401 → token_dead                                              */
/* ------------------------------------------------------------------ */

func TestLoomyV2SigninUnauthorized(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		loomyV2WriteJSON(w, map[string]any{"success": false, "code": "UNAUTHENTICATED", "error": "请先登录"})
	})
	acct := &Account{ID: "lv-401", Label: "Loomy", Ext: map[string]any{"session": "SESS-401"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninV2(context.Background(), acct, false)
	if res.State != "token_dead" {
		t.Fatalf("应为 token_dead，实际 %s（%s）", res.State, res.Msg)
	}
	if acct.LastState != "token_dead" {
		t.Fatalf("账号状态没落 token_dead: %s", acct.LastState)
	}
}

/* ------------------------------------------------------------------ */
/* §5 11) 写操作 5xx 不重试；只读 5xx 可重试一次                          */
/* ------------------------------------------------------------------ */

func TestLoomyV2SigninNoRetryOn5xx(t *testing.T) {
	var summaryCalls, checkInCalls int32
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/points-summary"):
			n := atomic.AddInt32(&summaryCalls, 1)
			if n == 1 {
				w.WriteHeader(500)
				return
			}
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"permanent": 100, "daily": 20,
				"dailyCheckIn": map[string]any{"status": "available", "businessDate": loomyV2Today()},
			}})
		case wsPath("/points/daily-check-in"):
			atomic.AddInt32(&checkInCalls, 1)
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
		}
	})
	acct := &Account{ID: "lv-5xx", Label: "Loomy", Ext: map[string]any{"session": "SESS-5XX"}}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	_ = app.loomySigninV2(context.Background(), acct, false)
	if summaryCalls != 2 {
		t.Fatalf("只读 summary 5xx 应重试一次（共 2 次），实际 %d", summaryCalls)
	}
	if checkInCalls != 1 {
		t.Fatalf("写操作 check-in 5xx 不得重试，应只发 1 次，实际 %d", checkInCalls)
	}
}

/* ------------------------------------------------------------------ */
/* §5 6) 粘贴 Cookie：容忍前缀/空白；401 不落库且文案不含 cookie 值        */
/* ------------------------------------------------------------------ */

func TestLoomyV2CookiePaste(t *testing.T) {
	const secretCookie = "loomy_web_session=CK-SECRET-VALUE; other=1"
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath("/auth/me") {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Cookie") == "" {
			w.WriteHeader(401)
			return
		}
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U-CK-1", "maskedPhone": "138****0000"}})
	})

	// 容忍 "Cookie: " 前缀与多余空白
	out, err := app.loomyClaimCookie(context.Background(), "Cookie: "+secretCookie+"  ;  other=1")
	if err != nil {
		t.Fatalf("Cookie 粘贴应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if asString(stored.Ext["loginMode"]) != "cookie" {
		t.Errorf("loginMode 不对: %q", stored.Ext["loginMode"])
	}
	if asString(stored.Ext["userId"]) != "U-CK-1" {
		t.Errorf("userId 不对: %q", stored.Ext["userId"])
	}

	// 401：不落库，错误文案不含 cookie 值
	app2 := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		loomyV2WriteJSON(w, map[string]any{"success": false, "code": "UNAUTHENTICATED"})
	})
	_, err = app2.loomyClaimCookie(context.Background(), secretCookie)
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if strings.Contains(err.Error(), "CK-SECRET-VALUE") {
		t.Fatalf("错误文案泄漏 cookie 值: %s", err.Error())
	}
	if n := loomyAccountCount(t, app2); n != 0 {
		t.Fatalf("失败绝不能入库，实际 %d 个账号", n)
	}
}

/* ------------------------------------------------------------------ */
/* §5 5) 旧版 mode=sms 必须明确报错且不落库                              */
/* ------------------------------------------------------------------ */

func TestLoomyV2LoginRejectsLegacySMS(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{"mode": "sms", "phone": loomyV2TestPhone, "code": "123456", "msgid": "M-1"}),
	})
	if err == nil {
		t.Fatal("旧版短信登录必须报错")
	}
	if !strings.Contains(err.Error(), "废弃") {
		t.Errorf("错误文案应说明已废弃: %s", err.Error())
	}
	if n := loomyAccountCount(t, app); n != 0 {
		t.Fatalf("失败绝不能入库，实际 %d 个账号", n)
	}
}

/* ------------------------------------------------------------------ */
/* §5 1) 短信挑战发起：method/path/body/头、cookie 入罐、URL 校验、不外泄 */
/* 【未实测】                                                            */
/* ------------------------------------------------------------------ */

func TestLoomyV2ChallengeStart(t *testing.T) {
	var sawMethod, sawPath, sawBody, sawClient, sawAuth string
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		sawMethod = r.Method
		sawPath = r.URL.Path
		sawClient = r.Header.Get("X-Loomy-Client")
		sawAuth = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		sawBody = string(buf[:n])
		w.Header().Set("Set-Cookie", "__Host-loomy_sms_owner=owner-1; Max-Age=600; HttpOnly; Secure; SameSite=Strict")
		loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
			"challengeId":    "CH-1",
			"claimToken":     "CT-SECRET",
			"verificationUrl": "/api/workspace/auth/sms-verification#challengeId=CH-1&pageToken=PT-1",
			"expiresAt":      1735000000000,
		}})
	})

	out, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"phone": loomyV2TestPhone})
	if err != nil {
		t.Fatalf("发起挑战应成功: %v", err)
	}
	if sawMethod != http.MethodPost {
		t.Errorf("method 应为 POST，实际 %s", sawMethod)
	}
	if sawPath != wsPath("/auth/sms-challenges") {
		t.Errorf("path 不对: %s", sawPath)
	}
	if sawClient == "" {
		t.Error("缺少 X-Loomy-Client 头")
	}
	if sawAuth != "" {
		t.Errorf("不应带 Authorization: %q", sawAuth)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(sawBody), &body); err != nil {
		t.Fatalf("body 不是 JSON: %s", sawBody)
	}
	if asString(body["phone"]) != loomyV2TestPhone || asString(body["purpose"]) != "sms_login" {
		t.Errorf("body 不对: %s", sawBody)
	}
	if out["handle"] == "" {
		t.Error("缺少 handle")
	}
	// 响应不得回传 claimToken（challengeId 按 §3.4 允许出现在 verificationUrl 片段里）
	outJSON, _ := json.Marshal(out)
	if strings.Contains(string(outJSON), "CT-SECRET") {
		t.Errorf("claimToken 泄漏到响应: %s", outJSON)
	}
	if !strings.HasPrefix(asString(out["verificationUrl"]), loomyV2API) {
		t.Errorf("verificationUrl 应为绝对地址: %q", out["verificationUrl"])
	}

	// 非法 verificationUrl → 报错
	for _, bad := range []string{
		"https://evil.com/x#challengeId=CH&pageToken=PT",
		"/api/workspace/auth/other#challengeId=CH&pageToken=PT",
		"/api/workspace/auth/sms-verification#challengeId=CH",
	} {
		appBad := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"challengeId": "CH-1", "claimToken": "CT-1", "verificationUrl": bad,
			}})
		})
		_, err := (&loomyPlatform{}).SendLoginCode(context.Background(), appBad, map[string]any{"phone": loomyV2TestPhone})
		if err == nil {
			t.Errorf("非法 URL %q 应报错", bad)
		}
	}
}

/* ------------------------------------------------------------------ */
/* §5 2) 轮询：pending → verified → 只发一次 sms-code；重复轮询不重发      */
/* 【未实测】                                                            */
/* ------------------------------------------------------------------ */

func TestLoomyV2ChallengePoll(t *testing.T) {
	var statusCalls, codeCalls int32
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/sms-challenges"):
			loomyV2WriteJSON(w, loomyV2StartChallengeJSON())
		case wsPath("/auth/sms-challenges/CH-1/status"):
			n := atomic.AddInt32(&statusCalls, 1)
			st := "pending"
			if n >= 2 {
				st = "verified"
			}
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{
				"status": st,
			}})
		case wsPath("/auth/sms-code"):
			atomic.AddInt32(&codeCalls, 1)
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"messageId": "MID-1", "expiresIn": 300}})
		default:
			w.WriteHeader(404)
		}
	})

	start, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"phone": loomyV2TestPhone})
	if err != nil {
		t.Fatal(err)
	}
	handle := asString(start["handle"])

	// 第一次轮询：pending
	p1, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle})
	if err != nil {
		t.Fatal(err)
	}
	if asString(p1["status"]) != "pending" {
		t.Fatalf("应为 pending，实际 %+v", p1)
	}

	// 第二次轮询：verified → 发一次 sms-code
	p2, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle})
	if err != nil {
		t.Fatal(err)
	}
	if asString(p2["status"]) != "code_sent" {
		t.Fatalf("应为 code_sent，实际 %+v", p2)
	}
	if codeCalls != 1 {
		t.Fatalf("sms-code 应只发 1 次，实际 %d", codeCalls)
	}

	// 第三次轮询：幂等，不再发码
	p3, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle})
	if err != nil {
		t.Fatal(err)
	}
	if asString(p3["status"]) != "code_sent" {
		t.Fatalf("应为 code_sent，实际 %+v", p3)
	}
	if codeCalls != 1 {
		t.Fatalf("重复轮询不得重复发码，实际 %d", codeCalls)
	}
}

/* ------------------------------------------------------------------ */
/* §5 3) 过期 / 失败：删 KV 并返回对应状态                               */
/* 【未实测】                                                            */
/* ------------------------------------------------------------------ */

func TestLoomyV2ChallengeExpiredFailed(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wsPath("/auth/sms-challenges") {
			loomyV2WriteJSON(w, loomyV2StartChallengeJSON())
			return
		}
		if r.URL.Path == wsPath("/auth/sms-challenges/CH-1/status") {
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"status": "failed"}})
			return
		}
		w.WriteHeader(404)
	})
	start, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"phone": loomyV2TestPhone})
	if err != nil {
		t.Fatal(err)
	}
	handle := asString(start["handle"])

	p1, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle})
	if err != nil {
		t.Fatal(err)
	}
	if asString(p1["status"]) != "failed" || p1["ok"] != false {
		t.Fatalf("应为 failed/ok:false，实际 %+v", p1)
	}
	// 状态已删：再轮询 → expired
	p2, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle})
	if err != nil {
		t.Fatal(err)
	}
	if asString(p2["status"]) != "expired" {
		t.Fatalf("应为 expired，实际 %+v", p2)
	}
}

/* ------------------------------------------------------------------ */
/* §5 4) sms2 登录落库：api=v2/cookie/userId/loginMode，KV 清理          */
/* 【未实测】                                                            */
/* ------------------------------------------------------------------ */

func TestLoomyV2LoginPersists(t *testing.T) {
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wsPath("/auth/sms-challenges"):
			loomyV2WriteJSON(w, loomyV2StartChallengeJSON())
		case wsPath("/auth/sms-challenges/CH-1/status"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"status": "verified"}})
		case wsPath("/auth/sms-code"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"messageId": "MID-9", "expiresIn": 300}})
		case wsPath("/auth/login"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U-SMS2"}})
		case wsPath("/auth/me"):
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U-SMS2", "maskedPhone": "138****0000"}})
		default:
			w.WriteHeader(404)
		}
	})

	start, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"phone": loomyV2TestPhone})
	if err != nil {
		t.Fatal(err)
	}
	handle := asString(start["handle"])
	if _, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"handle": handle}); err != nil {
		t.Fatal(err)
	}

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{"mode": "sms2", "handle": handle, "code": "123456"}),
	})
	if err != nil {
		t.Fatalf("sms2 登录应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if asString(stored.Ext["api"]) != "v2" {
		t.Errorf("api 应为 v2，实际 %q", stored.Ext["api"])
	}
	if asString(stored.Ext["userId"]) != "U-SMS2" {
		t.Errorf("userId 不对: %q", stored.Ext["userId"])
	}
	if asString(stored.Ext["loginMode"]) != "sms2" {
		t.Errorf("loginMode 不对: %q", stored.Ext["loginMode"])
	}
	// 挑战 KV 已清理
	var leftover loomyV2ChallengeState
	if app.storeOf("loomy").GetSession("sms2:"+handle, &leftover) {
		t.Error("挑战状态 KV 未清理")
	}
}

/* ------------------------------------------------------------------ */
/* §5 12) 错误文案 / 会话状态不得泄漏凭据                                 */
/* ------------------------------------------------------------------ */

func TestLoomyV2SecretsNeverLeak(t *testing.T) {
	secrets := []string{"CK-SECRET-VALUE", "CT-SECRET", "CH-1", "MID-9", "SESS-LEAK", loomyAccountAKSecret}
	app := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		loomyV2WriteJSON(w, map[string]any{"success": false, "code": "BOOM", "error": "boom claimToken=CT-SECRET"})
	})

	// 签到失败文案
	acct := &Account{ID: "lv-leak", Label: "Loomy", Ext: map[string]any{"session": "SESS-LEAK"}}
	_ = app.loomyAppend(acct)
	res := app.loomySigninV2(context.Background(), acct, false)
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(res.Msg, sec) || strings.Contains(acct.LastMsg, sec) {
			t.Fatalf("文案泄漏凭据 %q: %s / %s", sec, res.Msg, acct.LastMsg)
		}
	}

	// Cookie 粘贴失败文案
	app2 := withLoomyWS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	})
	_, err := app2.loomyClaimCookie(context.Background(), "loomy_web_session=CK-SECRET-VALUE")
	if err == nil {
		t.Fatal("应报错")
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(err.Error(), sec) {
			t.Fatalf("错误文案泄漏凭据 %q: %s", sec, err.Error())
		}
	}
}

// TestLoomyV2LegacyAccountIdDedup 存量账号身份写在老键 accountId：密码登录同 userId 应更新原账号，不重复建号。
func TestLoomyV2LegacyAccountIdDedup(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != wsPath("/auth/me") {
				w.WriteHeader(404)
				return
			}
			if r.Header.Get("token") != "SESS-PWD" {
				w.WriteHeader(401)
				return
			}
			loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U1", "maskedPhone": "138****0000"}})
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "R"}})
			case "/login/account/byPwd":
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{
					"session": "SESS-PWD", "userid": "U1", "phone": loomyV2TestPhone,
				}})
			default:
				w.WriteHeader(404)
			}
		})

	// 存量账号：老键 accountId=U1 + 旧 session（没有 userId 键）
	legacy := &Account{
		ID:        "legacy-1",
		Label:     "Loomy",
		CreatedAt: time.Now().UnixMilli(),
		Ext:       map[string]any{"accountId": "U1", "session": "OLD-SESSION", "phone": loomyV2TestPhone},
	}
	if err := app.loomyAppend(legacy); err != nil {
		t.Fatal(err)
	}

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{"mode": "password", "phone": loomyV2TestPhone, "password": "PWD-123"}),
	})
	if err != nil {
		t.Fatalf("密码登录应成功: %v", err)
	}
	if out.ID != "legacy-1" {
		t.Errorf("应更新原账号 legacy-1，实际新建 %s", out.ID)
	}
	if n := loomyAccountCount(t, app); n != 1 {
		t.Errorf("不得新增账号，实际 %d 个", n)
	}
	stored, err := app.storeOf("loomy").Get("legacy-1")
	if err != nil || stored == nil {
		t.Fatalf("原账号没找到: %v", err)
	}
	if asString(stored.Ext["session"]) != "SESS-PWD" {
		t.Errorf("session 未回写: %q", stored.Ext["session"])
	}
	if asString(stored.Ext["userId"]) != "U1" || asString(stored.Ext["accountId"]) != "U1" {
		t.Errorf("身份键不对: userId=%q accountId=%q", stored.Ext["userId"], stored.Ext["accountId"])
	}
}

// TestLoomyV2PasswordLoginClearsOldCookie Cookie 账号改用密码登录后，签到请求带 token、不带 Cookie。
func TestLoomyV2PasswordLoginClearsOldCookie(t *testing.T) {
	_, pub := loomyV2TestKey(t)
	var sawToken, sawCookie string
	app := withLoomyPasswordApp(t,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case wsPath("/auth/me"):
				if r.Header.Get("token") != "SESS-PWD" {
					w.WriteHeader(401)
					return
				}
				loomyV2WriteJSON(w, map[string]any{"success": true, "data": map[string]any{"userId": "U1", "maskedPhone": "138****0000"}})
			case wsPath("/auth/points-summary"):
				sawToken = r.Header.Get("token")
				sawCookie = r.Header.Get("Cookie")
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
				loomyV2WriteJSON(w, map[string]any{"code": "000000", "data": map[string]any{
					"session": "SESS-PWD", "userid": "U1", "phone": loomyV2TestPhone,
				}})
			default:
				w.WriteHeader(404)
			}
		})

	// 存量 cookie 账号（同 userId U1）
	acct := &Account{
		ID:        "ck-to-pwd",
		Label:     "Loomy",
		CreatedAt: time.Now().UnixMilli(),
		Ext:       map[string]any{"cookie": "CK=OLD", "userId": "U1", "loginMode": "cookie"},
	}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyV2ClaimJSON(t, map[string]any{"mode": "password", "phone": loomyV2TestPhone, "password": "PWD-123"}),
	})
	if err != nil {
		t.Fatalf("密码登录应成功: %v", err)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没找到: %v", err)
	}
	if _, ok := stored.Ext["cookie"]; ok {
		t.Errorf("旧 cookie 应被清除: %v", stored.Ext["cookie"])
	}
	if asString(stored.Ext["session"]) != "SESS-PWD" {
		t.Errorf("session 未回写: %q", stored.Ext["session"])
	}

	res := app.loomySigninV2(context.Background(), stored, false)
	if res.State != "checked" {
		t.Fatalf("签到应成功，实际 %s（%s）", res.State, res.Msg)
	}
	if sawToken != "SESS-PWD" {
		t.Errorf("签到应带 token 头: %q", sawToken)
	}
	if sawCookie != "" {
		t.Errorf("不应带 Cookie 头: %q", sawCookie)
	}
}

// loomyAccountCount 测试辅助：统计某 app 的 loomy 账号数。
func loomyAccountCount(t *testing.T, app *App) int {
	t.Helper()
	list, err := app.storeOf("loomy").ListMeta()
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}
