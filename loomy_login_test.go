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
)

/* ================================================================== */
/* Loomy 手机号+密码 / 手机号+短信验证码 登录测试（httptest，不联网）      */
/* ================================================================== */

const (
	loomyLoginTestPhone    = "13800000000"
	loomyLoginTestPassword = "S3cret!密码"
	loomyLoginTestSession  = "SESS-LOGIN-0123456789abcdef0123456789"
)

// 测试用 RSA 密钥对（byPwd 的密码要能被假服务端解密），全局只生成一次。
var (
	loomyLoginKeyOnce sync.Once
	loomyLoginPriv    *rsa.PrivateKey
	loomyLoginPubB64  string
)

func loomyLoginTestKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	loomyLoginKeyOnce.Do(func() {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		if err != nil {
			panic(err)
		}
		loomyLoginPriv = priv
		loomyLoginPubB64 = base64.StdEncoding.EncodeToString(der)
	})
	return loomyLoginPriv, loomyLoginPubB64
}

// withLoomyLoginServers 同时起「签到上游」与「账号服务」两个假服务。
func withLoomyLoginServers(t *testing.T, loomyH, acctH http.HandlerFunc) *App {
	t.Helper()
	app := newTestApp(t)

	if loomyH != nil {
		srv := httptest.NewServer(loomyH)
		old := loomyAPI
		loomyAPI = srv.URL
		t.Cleanup(func() { loomyAPI = old; srv.Close() })
	}
	if acctH != nil {
		srv := httptest.NewServer(acctH)
		oldBase, oldID, oldSec, oldApp := loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID
		loomyAccountBase = srv.URL
		loomyAccountAKID = "test-ak"
		loomyAccountAKSecret = "test-secret-zzz"
		loomyAccountAppID = "GM3LOOMY"
		t.Cleanup(func() {
			loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID = oldBase, oldID, oldSec, oldApp
			srv.Close()
		})
	}
	return app
}

func loomyLoginOKRecords(w http.ResponseWriter) {
	writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{"balance": 4321}})
}

func loomyClaimJSON(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func loomyAccountCount(t *testing.T, app *App) int {
	t.Helper()
	list, err := app.storeOf("loomy").ListMeta()
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

/* ---------------- 1) 密码登录成功 → 入库且 session 有效 ---------------- */

func TestLoomyPasswordLoginPersists(t *testing.T) {
	_, pub := loomyLoginTestKey(t)

	var byPwdCalls int32
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != loomyTestRecordsPath {
				w.WriteHeader(404)
				return
			}
			if got := r.Header.Get("token"); got != loomyLoginTestSession {
				t.Errorf("records 用错了 session：%q", got)
			}
			loomyLoginOKRecords(w)
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			case "/login/account/byPwd":
				atomic.AddInt32(&byPwdCalls, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userid": "U-PWD", "phone": loomyLoginTestPhone},
				})
			default:
				t.Errorf("意外路径 %s", r.URL.Path)
				w.WriteHeader(404)
			}
		})

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		}),
	})
	if err != nil {
		t.Fatalf("密码登录应成功: %v", err)
	}
	if out == nil || out.Via != "password" {
		t.Fatalf("绑定结果不对: %+v", out)
	}
	if byPwdCalls != 1 {
		t.Fatalf("byPwd 应被调用 1 次，实际 %d", byPwdCalls)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if got, _ := stored.Ext["session"].(string); got != loomyLoginTestSession {
		t.Fatalf("session 没落 Ext: %q", got)
	}
	if got, _ := stored.Ext["password"].(string); got != loomyLoginTestPassword {
		t.Fatalf("密码没落 Ext（自动续期要用）: %q", got)
	}
	if got, _ := stored.Ext["loginMode"].(string); got != "password" {
		t.Fatalf("loginMode 不对: %q", got)
	}
	if got, _ := stored.Ext["phone"].(string); got != loomyLoginTestPhone {
		t.Fatalf("phone 不对: %q", got)
	}
	if stored.Credits == nil || *stored.Credits != 4321 {
		t.Fatalf("余额没落账号: %v", stored.Credits)
	}
	if loomyAccountCount(t, app) != 1 {
		t.Fatalf("应只入库 1 个账号，实际 %d", loomyAccountCount(t, app))
	}
}

/* ---------------- 2) 短信：发码 → checkCode → 入库 ---------------- */

func TestLoomySMSLoginPersists(t *testing.T) {
	var sendCalls, checkCalls int32
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) { loomyLoginOKRecords(w) },
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/phone/sendMsgCode":
				atomic.AddInt32(&sendCalls, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"msgid": "MID-77"}})
			case "/login/phone/checkCode":
				atomic.AddInt32(&checkCalls, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userId": "U-SMS", "loginid": loomyLoginTestPhone},
				})
			default:
				t.Errorf("意外路径 %s", r.URL.Path)
				w.WriteHeader(404)
			}
		})

	// 先发码：返回 msgid，服务端不存
	res, err := (&loomyPlatform{}).SendLoginCode(context.Background(), app, map[string]any{"phone": loomyLoginTestPhone})
	if err != nil {
		t.Fatalf("发码失败: %v", err)
	}
	msgid, _ := res["msgid"].(string)
	if msgid != "MID-77" || res["ok"] != true {
		t.Fatalf("发码返回不对: %+v", res)
	}

	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "sms", "phone": loomyLoginTestPhone, "code": "123456", "msgid": msgid,
		}),
	})
	if err != nil {
		t.Fatalf("短信登录应成功: %v", err)
	}
	if out.Via != "sms" {
		t.Fatalf("via 不对: %+v", out)
	}
	if sendCalls != 1 || checkCalls != 1 {
		t.Fatalf("发码/验证次数不对: %d/%d", sendCalls, checkCalls)
	}
	stored, err := app.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if _, ok := stored.Ext["password"]; ok {
		t.Fatalf("短信账号绝不能存密码: %+v", stored.Ext)
	}
	if got, _ := stored.Ext["loginMode"].(string); got != "sms" {
		t.Fatalf("loginMode 不对: %q", got)
	}
	if !strings.Contains(stored.LastMsg, "无法自动续期") {
		t.Fatalf("短信账号文案必须写明无法自动续期: %s", stored.LastMsg)
	}
	// 列表文案同样要体现
	tag, _, msg := (&loomyPlatform{}).Describe(stored, viewCtx{})
	if !strings.Contains(msg, "无法自动续期") {
		t.Fatalf("Describe 应体现无法自动续期: %s / %s", tag, msg)
	}
}

/* ---------------- 3) 账号服务 code != 000000 → 失败且不入库 ---------------- */

func TestLoomyAccountServiceBusinessErrorNotPersisted(t *testing.T) {
	_, pub := loomyLoginTestKey(t)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"password", map[string]any{"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword}},
		{"sms", map[string]any{"mode": "sms", "phone": loomyLoginTestPhone, "code": "123456", "msgid": "MID-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := withLoomyLoginServers(t,
				func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("账号服务已失败，不该再打签到上游: %s", r.URL.Path)
					w.WriteHeader(500)
				},
				func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/login/account/getPuKey":
						loomyAcctWriteJSON(w, 200, map[string]any{
							"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
						})
					default:
						loomyAcctWriteJSON(w, 200, map[string]any{
							"code": "100003", "desc": "账号或密码错误",
						})
					}
				})

			_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
				Text: loomyClaimJSON(t, tc.body),
			})
			if err == nil {
				t.Fatal("账号服务业务码非 000000 应失败")
			}
			if !strings.Contains(err.Error(), "100003") {
				t.Fatalf("错误文案应带业务码: %s", err.Error())
			}
			if n := loomyAccountCount(t, app); n != 0 {
				t.Fatalf("失败绝不能入库，实际 %d 个账号", n)
			}
		})
	}
}

/* ---------------- 4) 只读验证失败（session 无效）→ 不入库 ---------------- */

func TestLoomyLoginVerifyFailureNotPersisted(t *testing.T) {
	_, pub := loomyLoginTestKey(t)
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			default:
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userid": "U-1", "phone": loomyLoginTestPhone},
				})
			}
		})

	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		}),
	})
	if err == nil {
		t.Fatal("只读验证失败应返回错误")
	}
	if n := loomyAccountCount(t, app); n != 0 {
		t.Fatalf("验证失败绝不能入库，实际 %d 个账号", n)
	}
}

/* ---------------- 5) session 失效 + 存有密码 → 自动重登成功 ---------------- */

func TestLoomyAutoReloginOnTokenDead(t *testing.T) {
	_, pub := loomyLoginTestKey(t)

	var recordsCalls, byPwdCalls int32
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case loomyTestRecordsPath:
				n := atomic.AddInt32(&recordsCalls, 1)
				if n == 1 {
					// 第一次探活：旧 session 已失效
					writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
					return
				}
				if got := r.Header.Get("token"); got != loomyLoginTestSession {
					t.Errorf("续期后应使用新 session，实际 %q", got)
				}
				loomyLoginOKRecords(w)
			case loomyTestFirstLoginPath:
				writeLoomyJSON(w, map[string]any{"code": "000000"})
			case loomyTestCheckInPath:
				w.WriteHeader(404)
			default:
				w.WriteHeader(404)
			}
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			case "/login/account/byPwd":
				atomic.AddInt32(&byPwdCalls, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userid": "U-1", "phone": loomyLoginTestPhone},
				})
			default:
				w.WriteHeader(404)
			}
		})

	acct := &Account{
		ID:    "l-auto",
		Label: "Loomy 号",
		Ext: map[string]any{
			"session":   "OLD-SESSION-0000000000000000",
			"accountId": "U-1",
			"loginMode": "password",
			"phone":     loomyLoginTestPhone,
			"password":  loomyLoginTestPassword,
		},
	}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}

	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("自动续期后应签到成功，实际 %s（%s）", res.State, res.Msg)
	}
	if byPwdCalls != 1 {
		t.Fatalf("密码登录接口应被调用 1 次，实际 %d", byPwdCalls)
	}
	if recordsCalls < 2 {
		t.Fatalf("应先探活失败再重试，records 调用 %d 次", recordsCalls)
	}
	stored, err := app.storeOf("loomy").Get("l-auto")
	if err != nil || stored == nil {
		t.Fatalf("账号读取失败: %v", err)
	}
	if got, _ := stored.Ext["session"].(string); got != loomyLoginTestSession {
		t.Fatalf("新 session 没落盘: %q", got)
	}
	if stored.LastState != "checked" {
		t.Fatalf("账号状态不对: %s / %s", stored.LastState, stored.LastMsg)
	}

	// Keepalive 同样要能自动续期
	app2 := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			n := atomic.AddInt32(&recordsCalls, 1)
			if r.Header.Get("token") != loomyLoginTestSession {
				writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效"})
				return
			}
			_ = n
			loomyLoginOKRecords(w)
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			case "/login/account/byPwd":
				atomic.AddInt32(&byPwdCalls, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userid": "U-1", "phone": loomyLoginTestPhone},
				})
			default:
				w.WriteHeader(404)
			}
		})
	acct2 := &Account{
		ID:    "l-auto2",
		Label: "Loomy 号2",
		Ext: map[string]any{
			"session": "OLD-SESSION-1111111111111111", "accountId": "U-1",
			"loginMode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		},
	}
	if err := app2.loomyAppend(acct2); err != nil {
		t.Fatal(err)
	}
	if err := (&loomyPlatform{}).Keepalive(context.Background(), app2, acct2); err != nil {
		t.Fatalf("保活应靠自动续期成功: %v", err)
	}
	if acct2.LastState == "token_dead" {
		t.Fatalf("续期成功后不该落 token_dead: %s", acct2.LastMsg)
	}
}

/* ---------------- 6) 短信账号不可自动续期 ---------------- */

func TestLoomySMSAccountCannotAutoRenew(t *testing.T) {
	var byPwdCalls int32
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
		},
		func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&byPwdCalls, 1)
			w.WriteHeader(500)
		})

	acct := &Account{
		ID:    "l-sms",
		Label: "Loomy 短信号",
		Ext: map[string]any{
			"session": "SMS-SESSION-000000000000", "accountId": "U-SMS",
			"loginMode": "sms", "phone": loomyLoginTestPhone,
		},
	}
	if err := app.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "token_dead" {
		t.Fatalf("短信账号失效应为 token_dead，实际 %s（%s）", res.State, res.Msg)
	}
	if byPwdCalls != 0 {
		t.Fatalf("短信账号没有密码，绝不能调密码登录，实际 %d 次", byPwdCalls)
	}
	if _, ok := acct.Ext["password"]; ok {
		t.Fatal("短信账号不该出现 password")
	}
	if err := (&loomyPlatform{}).Keepalive(context.Background(), app, acct); !isLoomyTokenDead(err) {
		t.Fatalf("短信账号保活应返回 token_dead: %v", err)
	}
	if byPwdCalls != 0 {
		t.Fatalf("保活也不该调密码登录，实际 %d 次", byPwdCalls)
	}
}

/* ---------------- 7) 密码 / session / akSecret 不出现在任何错误文案 ---------------- */

func TestLoomySecretsNeverLeak(t *testing.T) {
	_, pub := loomyLoginTestKey(t)
	secrets := []string{loomyLoginTestPassword, loomyLoginTestSession, loomyAccountAKSecret}

	assertClean := func(t *testing.T, what, s string) {
		t.Helper()
		for _, sec := range secrets {
			if sec == "" {
				continue
			}
			if strings.Contains(s, sec) {
				t.Fatalf("%s 泄露了敏感串 %q：%s", what, sec, s)
			}
		}
	}

	// 密码登录失败（账号服务业务错误）+ 只读验证失败
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效"})
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			case "/login/account/byPwd":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{"session": loomyLoginTestSession, "userid": "U-1", "phone": loomyLoginTestPhone},
				})
			default:
				loomyAcctWriteJSON(w, 200, map[string]any{"code": "100003", "desc": "账号或密码错误"})
			}
		})

	handle, err := (&loomyPlatform{}).StartLogin(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&loomyPlatform{}).CompleteLogin(context.Background(), app, handle.ID, LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		}),
	})
	if err == nil {
		t.Fatal("应失败")
	}
	assertClean(t, "密码登录错误文案", err.Error())
	var sess loomyLoginSession
	if app.storeOf("loomy").GetSession(handle.ID, &sess) {
		assertClean(t, "登录会话 error 字段", sess.Error)
	}

	// 账号服务直接把密码/session 回显在错误里，也要被擦掉
	app2 := withLoomyLoginServers(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			default:
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code":    "100003",
					"desc":    "账号或密码错误: " + loomyLoginTestPassword,
					"message": "session=" + loomyLoginTestSession + " ak=" + loomyAccountAKSecret,
				})
			}
		})
	_, err = (&loomyPlatform{}).CompleteLogin(context.Background(), app2, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		}),
	})
	if err == nil {
		t.Fatal("应失败")
	}
	assertClean(t, "回显型错误文案", err.Error())

	// 短信登录失败文案同样不能带 session
	app3 := withLoomyLoginServers(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			loomyAcctWriteJSON(w, 200, map[string]any{
				"code": "100004", "desc": "验证码错误 " + loomyLoginTestSession,
			})
		})
	_, err = (&loomyPlatform{}).CompleteLogin(context.Background(), app3, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{
			"mode": "sms", "phone": loomyLoginTestPhone, "code": "000000", "msgid": "MID-1",
		}),
	})
	if err == nil {
		t.Fatal("应失败")
	}
	assertClean(t, "短信登录错误文案", err.Error())

	// 自动续期失败的文案也不带密码
	app4 := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效"})
		},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			default:
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "100003", "desc": "密码错误 " + loomyLoginTestPassword,
				})
			}
		})
	acct := &Account{
		ID: "l-leak", Label: "号",
		Ext: map[string]any{
			"session": "OLD-SESSION-2222222222222222", "accountId": "U-1",
			"loginMode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
		},
	}
	if err := app4.loomyAppend(acct); err != nil {
		t.Fatal(err)
	}
	res := app4.loomySigninOne(context.Background(), acct, false)
	assertClean(t, "续期失败的签到文案", res.Msg)
	assertClean(t, "续期失败的落盘文案", acct.LastMsg)
}

/* ---------------- 8) /login/sms 路由：Loomy 返回 msgid，其它平台 404 ---------------- */

func TestLoomyLoginSMSRoute(t *testing.T) {
	app := withLoomyLoginServers(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/login/phone/sendMsgCode" {
				t.Errorf("意外路径 %s", r.URL.Path)
				w.WriteHeader(404)
				return
			}
			loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"msgid": "MID-ROUTE"}})
		})

	req := httptest.NewRequest(http.MethodPost, "/loomy/api/login/sms",
		strings.NewReader(`{"phone":"`+loomyLoginTestPhone+`"}`))
	req.Header.Set("X-Admin-Token", "test-token")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Loomy /login/sms 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("响应不是 JSON：%s", rec.Body.String())
	}
	if asString(doc["msgid"]) != "MID-ROUTE" || doc["ok"] != true {
		t.Fatalf("发码响应不对: %s", rec.Body.String())
	}

	// 未实现 loginCodeSender 的平台必须 404
	for _, key := range []string{"trae", "wb", "qoder", "dumate"} {
		req2 := httptest.NewRequest(http.MethodPost, "/"+key+"/api/login/sms",
			strings.NewReader(`{"phone":"`+loomyLoginTestPhone+`"}`))
		req2.Header.Set("X-Admin-Token", "test-token")
		rec2 := httptest.NewRecorder()
		app.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusNotFound {
			t.Fatalf("%s 未实现发码接口应 404，实际 %d：%s", key, rec2.Code, rec2.Body.String())
		}
	}

	// GET 不该命中
	req3 := httptest.NewRequest(http.MethodGet, "/loomy/api/login/sms", nil)
	req3.Header.Set("X-Admin-Token", "test-token")
	rec3 := httptest.NewRecorder()
	app.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("GET /login/sms 应 404，实际 %d", rec3.Code)
	}
}

/* ---------------- 9) 粘贴 session 老行为完全不受影响 ---------------- */

func TestLoomyPasteStillWorksWithNewModes(t *testing.T) {
	// 纯 session 字符串（老行为）
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) { loomyLoginOKRecords(w) }, nil)
	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: loomyTestSession})
	if err != nil {
		t.Fatalf("粘贴 session 应仍然可用: %v", err)
	}
	if out.Via != "paste" {
		t.Fatalf("via 应为 paste: %+v", out)
	}
	stored, _ := app.storeOf("loomy").Get(out.ID)
	if stored == nil {
		t.Fatal("账号没入库")
	}
	if _, ok := stored.Ext["password"]; ok {
		t.Fatal("粘贴 session 不该存密码")
	}
	if _, ok := stored.Ext["loginMode"]; ok {
		t.Fatal("粘贴 session 不该写 loginMode（老行为不变）")
	}
	if stored.LastMsg != "会话已绑定，尚未运行" {
		t.Fatalf("粘贴绑定文案变了: %s", stored.LastMsg)
	}

	// mode 缺省 + JSON 里的 session 字段
	app2 := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) { loomyLoginOKRecords(w) }, nil)
	out2, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app2, "", LoginInput{
		Text: loomyClaimJSON(t, map[string]any{"session": loomyTestSession}),
	})
	if err != nil {
		t.Fatalf("mode 缺省应按 session 处理: %v", err)
	}
	if out2.Via != "paste" {
		t.Fatalf("via 应为 paste: %+v", out2)
	}

	// 同账号重复绑定只更新，不新建
	app3 := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) { loomyLoginOKRecords(w) }, nil)
	first, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app3, "", LoginInput{Text: loomyTestSession})
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app3, "", LoginInput{Text: loomyTestSession})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("同账号重复绑定应只更新: %s vs %s", first.ID, second.ID)
	}
	if n := loomyAccountCount(t, app3); n != 1 {
		t.Fatalf("应只有 1 个账号，实际 %d", n)
	}
}

/* ---------------- 10) 同 userid 重复登录只更新，不重复建号 ---------------- */

func TestLoomySameUserIDUpdatesNotDuplicates(t *testing.T) {
	_, pub := loomyLoginTestKey(t)
	var seq int32
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) { loomyLoginOKRecords(w) },
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login/account/getPuKey":
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000", "data": map[string]any{"pukey": pub, "rcode": "RC-1"},
				})
			default:
				n := atomic.AddInt32(&seq, 1)
				loomyAcctWriteJSON(w, 200, map[string]any{
					"code": "000000",
					"data": map[string]any{
						"session": loomyLoginTestSession + "-" + string(rune('a'+n-1)),
						"userid":  "U-SAME", "phone": loomyLoginTestPhone,
					},
				})
			}
		})

	claim := loomyClaimJSON(t, map[string]any{
		"mode": "password", "phone": loomyLoginTestPhone, "password": loomyLoginTestPassword,
	})
	first, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: claim})
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: claim})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("同 userid 应只更新: %s vs %s", first.ID, second.ID)
	}
	if n := loomyAccountCount(t, app); n != 1 {
		t.Fatalf("应只有 1 个账号，实际 %d", n)
	}
	stored, _ := app.storeOf("loomy").Get(first.ID)
	if stored == nil {
		t.Fatal("账号读取失败")
	}
	if got, _ := stored.Ext["session"].(string); got != loomyLoginTestSession+"-b" {
		t.Fatalf("session 应更新为最新: %q", got)
	}
}

/* ---------------- 11) 参数缺失 / 未知 mode 的兜底 ---------------- */

func TestLoomyClaimBadInput(t *testing.T) {
	app := withLoomyLoginServers(t,
		func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("参数不合法时不该打上游: %s", r.URL.Path)
			w.WriteHeader(500)
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("参数不合法时不该打账号服务: %s", r.URL.Path)
			w.WriteHeader(500)
		})

	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"no-phone", `{"mode":"password","password":"x"}`, "手机号"},
		{"no-password", `{"mode":"password","phone":"13800000000"}`, "密码"},
		{"no-code", `{"mode":"sms","phone":"13800000000","msgid":"M"}`, "验证码"},
		{"no-msgid", `{"mode":"sms","phone":"13800000000","code":"123456"}`, "msgid"},
		{"bad-mode", `{"mode":"wechat","phone":"13800000000"}`, "不支持的登录方式"},
		{"empty-session", `{"mode":"session","session":""}`, "会话为空"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{Text: tc.text})
			if err == nil {
				t.Fatal("应返回错误")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误文案应含 %q，实际 %s", tc.want, err.Error())
			}
			if n := loomyAccountCount(t, app); n != 0 {
				t.Fatalf("失败不入库，实际 %d", n)
			}
		})
	}

	// 空文本
	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "", LoginInput{})
	if err == nil {
		t.Fatal("空文本应返回错误")
	}
	if n := loomyAccountCount(t, app); n != 0 {
		t.Fatalf("失败不入库，实际 %d", n)
	}
}
