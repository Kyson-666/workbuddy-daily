package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/* ---------------- Loomy（讯飞）签到平台测试：httptest 假上游，不联网 ---------------- */

const (
	loomyTestSession = "sess-0123456789abcdef0123456789abcdef-end"
	loomyTestUA      = "Loomy|Desktop|Electron|macOS"

	// 线上契约字面量：测试用它们固定 wire contract，
	// 不引用实现常量，实现常量被改错时测试必须能抓到。
	loomyTestRecordsPath    = "/points/records"
	loomyTestFirstLoginPath = "/points/first-login"
	loomyTestCheckInPath    = "/points/daily-check-in"
	loomyTestVersion        = "0.9.39"
)

// traceparent 格式：00-<32hex>-<16hex>-01
var loomyTraceparentRe = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)

// withLoomyServer 起一个假上游并把 loomyAPI 指向它，测试结束自动还原。
func withLoomyServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	old := loomyAPI
	loomyAPI = srv.URL
	t.Cleanup(func() { loomyAPI = old })
	t.Cleanup(srv.Close)
}

func loomyTestAccount() *Account {
	return &Account{
		ID:    "l1",
		Label: "Loomy 号",
		Ext:   map[string]any{"session": loomyTestSession},
	}
}

func writeLoomyJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// 1) 请求头 + 2) 路径与 method：points/records（GET）/ first-login（POST）
func TestLoomySigninRequestHeadersAndPaths(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()

	var (
		recordsCalls    int32
		firstLoginCalls int32
		sawAuth         string
		sawToken        string
		sawVersion      string
		sawTrace        string
		sawUA           string
		sawAccept       string
	)
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			if r.Method != http.MethodGet {
				t.Errorf("points/records 应为 GET，实际 %s", r.Method)
			}
			atomic.AddInt32(&recordsCalls, 1)
			sawAuth = r.Header.Get("Authorization")
			sawToken = r.Header.Get("token")
			sawVersion = r.Header.Get("loomy-version")
			sawTrace = r.Header.Get("traceparent")
			sawUA = r.Header.Get("User-Agent")
			sawAccept = r.Header.Get("Accept")
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{"balance": 12345}})
		case loomyTestFirstLoginPath:
			if r.Method != http.MethodPost {
				t.Errorf("first-login 应为 POST，实际 %s", r.Method)
			}
			atomic.AddInt32(&firstLoginCalls, 1)
			writeLoomyJSON(w, map[string]any{"code": "000000", "desc": "ok", "data": map[string]any{}})
		case loomyTestCheckInPath:
			writeLoomyJSON(w, map[string]any{"code": "100001", "desc": "资源不存在"})
		default:
			w.WriteHeader(404)
		}
	})

	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if sawAuth != "Bearer "+loomyTestSession {
		t.Fatalf("Authorization 头不对: %q", sawAuth)
	}
	if sawToken != loomyTestSession {
		t.Fatalf("token 头不对: %q", sawToken)
	}
	if sawVersion != loomyTestVersion {
		t.Fatalf("loomy-version 头不对: %q（应为 %s）", sawVersion, loomyTestVersion)
	}
	if !loomyTraceparentRe.MatchString(sawTrace) {
		t.Fatalf("traceparent 格式不对: %q", sawTrace)
	}
	if sawUA != loomyTestUA {
		t.Fatalf("User-Agent 不对: %q", sawUA)
	}
	if sawAccept != "application/json" {
		t.Fatalf("Accept 头不对: %q", sawAccept)
	}
	if recordsCalls != 1 || firstLoginCalls != 1 {
		t.Fatalf("请求次数不对: records=%d first-login=%d", recordsCalls, firstLoginCalls)
	}
	// 4) 成功签到：LastOkDate 写入今天、余额落账号
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	if acct.LastOkDate != today {
		t.Fatalf("lastOkDate 未写入今天: %s", acct.LastOkDate)
	}
	if acct.Credits == nil || *acct.Credits != 12345 {
		t.Fatalf("余额没落账号: %v", acct.Credits)
	}
	if acct.TotalSigned != 1 {
		t.Fatalf("累计签到数不对: %d", acct.TotalSigned)
	}
}

// 3a) code=100002 → token_dead（且不发写请求）
func TestLoomySigninTokenDead(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp func(w http.ResponseWriter)
	}{
		{"envelope", func(w http.ResponseWriter) {
			writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录", "data": map[string]any{}})
		}},
		{"http401", func(w http.ResponseWriter) { w.WriteHeader(401) }},
		{"http403", func(w http.ResponseWriter) { w.WriteHeader(403) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(t)
			acct := loomyTestAccount()
			var firstLoginCalls int32
			withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case loomyTestRecordsPath:
					tc.resp(w)
				case loomyTestFirstLoginPath:
					atomic.AddInt32(&firstLoginCalls, 1)
					writeLoomyJSON(w, map[string]any{"code": "000000"})
				default:
					w.WriteHeader(404)
				}
			})
			res := app.loomySigninOne(context.Background(), acct, false)
			if res.State != "token_dead" {
				t.Fatalf("应为 token_dead，实际 %s（%s）", res.State, res.Msg)
			}
			if acct.LastState != "token_dead" {
				t.Fatalf("账号状态没落 token_dead: %s", acct.LastState)
			}
			if firstLoginCalls != 0 {
				t.Fatalf("会话失效后不该发写请求，first-login 被调用 %d 次", firstLoginCalls)
			}
		})
	}
}

// 3b) code=100001（资源不存在）→ error 且不是 token_dead
func TestLoomySigninCodeNotFoundIsErrorNotTokenDead(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	var firstLoginCalls int32
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": "100001", "desc": "资源不存在"})
		case loomyTestFirstLoginPath:
			atomic.AddInt32(&firstLoginCalls, 1)
			writeLoomyJSON(w, map[string]any{"code": "000000"})
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "error" {
		t.Fatalf("100001 应为 error，实际 %s（%s）", res.State, res.Msg)
	}
	if acct.LastState == "token_dead" {
		t.Fatal("100001 不能判成 token_dead")
	}
	if firstLoginCalls != 0 {
		t.Fatalf("只读判失败后不该发写请求，first-login 被调用 %d 次", firstLoginCalls)
	}

	// first-login 返回 100001：error，文案注明上游未开放，不是 token_dead
	app2 := newTestApp(t)
	acct2 := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": "100001", "desc": "资源不存在"})
		default:
			w.WriteHeader(404)
		}
	})
	res2 := app2.loomySigninOne(context.Background(), acct2, false)
	if res2.State != "error" {
		t.Fatalf("first-login 100001 应为 error，实际 %s（%s）", res2.State, res2.Msg)
	}
	if acct2.LastState == "token_dead" {
		t.Fatal("first-login 100001 不能判成 token_dead")
	}
	if !strings.Contains(res2.Msg, "上游接口不存在或未开放") {
		t.Fatalf("错误文案应注明上游未开放: %s", res2.Msg)
	}
}

// 4) 成功签到 → checked，LastOkDate 写入今天（数字 0 成功码兼容）
func TestLoomySigninCheckedNumericCode(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": 0, "data": map[string]any{"dailyBalance": 5000}})
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": 0})
		case loomyTestCheckInPath:
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("数字 0 成功码应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	if acct.LastOkDate != today {
		t.Fatalf("lastOkDate 未写入今天: %s", acct.LastOkDate)
	}
	if acct.Credits == nil || *acct.Credits != 5000 {
		t.Fatalf("dailyBalance 没解析出来: %v", acct.Credits)
	}
}

// 5) 当天已成功 + 非 force → skipped，零请求
func TestLoomySigninSkippedZeroRequests(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	acct.LastOkDate = today

	var anyCalls int32
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&anyCalls, 1)
		writeLoomyJSON(w, map[string]any{"code": "000000"})
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "skipped" {
		t.Fatalf("应为 skipped，实际 %s", res.State)
	}
	if anyCalls != 0 {
		t.Fatalf("skipped 时不该有任何请求，实际 %d 次", anyCalls)
	}
}

// 6) 写操作不重试：first-login 返回 500 时只调用 1 次
func TestLoomyFirstLoginNoRetryOn500(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	var firstLoginCalls int32
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
		case loomyTestFirstLoginPath:
			atomic.AddInt32(&firstLoginCalls, 1)
			w.WriteHeader(500)
		case loomyTestCheckInPath:
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "error" {
		t.Fatalf("first-login 500 应为 error，实际 %s（%s）", res.State, res.Msg)
	}
	if firstLoginCalls != 1 {
		t.Fatalf("写操作绝不重试，first-login 应只调用 1 次，实际 %d 次", firstLoginCalls)
	}
}

// 7) 只读可重试：points/records 返回 500 时最多 2 次
func TestLoomyRecordsRetryOnceOn500(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	var recordsCalls int32
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			n := atomic.AddInt32(&recordsCalls, 1)
			if n == 1 {
				w.WriteHeader(500)
				return
			}
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": "000000"})
		case loomyTestCheckInPath:
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("重试成功后应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if recordsCalls != 2 {
		t.Fatalf("只读最多重试一次，应调用 2 次，实际 %d 次", recordsCalls)
	}

	// 一直 500：也只调用 2 次，最终 error
	app2 := newTestApp(t)
	acct2 := loomyTestAccount()
	var recordsCalls2 int32
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			atomic.AddInt32(&recordsCalls2, 1)
			w.WriteHeader(500)
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": "000000"})
		default:
			w.WriteHeader(404)
		}
	})
	res2 := app2.loomySigninOne(context.Background(), acct2, false)
	if res2.State != "error" {
		t.Fatalf("两次 500 后应为 error，实际 %s", res2.State)
	}
	if recordsCalls2 != 2 {
		t.Fatalf("持续 500 也只重试一次，应调用 2 次，实际 %d 次", recordsCalls2)
	}
}

// 8) daily-check-in 返回 100001 时不影响签到结论
func TestLoomyDailyCheckInNotFoundIgnored(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": "000000"})
		case loomyTestCheckInPath:
			writeLoomyJSON(w, map[string]any{"code": "100001", "desc": "资源不存在"})
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("daily-check-in 100001 不应影响结论，应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if acct.LastOkDate != bjDay(time.Now().UnixMilli(), app.cfg.Loc) {
		t.Fatalf("签到状态没落盘: %s", acct.LastOkDate)
	}
}

// 上游明确「已领取/重复」→ already，不算失败
func TestLoomyFirstLoginAlready(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loomyTestRecordsPath:
			writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
		case loomyTestFirstLoginPath:
			writeLoomyJSON(w, map[string]any{"code": "100100", "desc": "今日已领取，请勿重复领取"})
		case loomyTestCheckInPath:
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if res.State != "already" {
		t.Fatalf("「已领取」语义应为 already，实际 %s（%s）", res.State, res.Msg)
	}
	if acct.LastOkDate != bjDay(time.Now().UnixMilli(), app.cfg.Loc) {
		t.Fatalf("already 也应记今日已签: %s", acct.LastOkDate)
	}
}

// 9) 粘贴 session：先只读验证，验证失败则不入库
func TestLoomyPasteVerifyBeforePersist(t *testing.T) {
	app := newTestApp(t)

	// 验证失败（100002）：不入库
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
	})
	handle, err := (&loomyPlatform{}).StartLogin(context.Background(), app)
	if err != nil {
		t.Fatalf("发起登录失败: %v", err)
	}
	_, err = (&loomyPlatform{}).CompleteLogin(context.Background(), app, handle.ID, LoginInput{Text: loomyTestSession})
	if err == nil {
		t.Fatal("会话验证失败应返回错误")
	}
	list, lerr := app.storeOf("loomy").ListMeta()
	if lerr != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("验证失败不该入库，实际 %d 个账号", len(list))
	}
	// 登录会话被标 error，控制台轮询可见
	var sess loomyLoginSession
	if !app.storeOf("loomy").GetSession(handle.ID, &sess) || sess.Status != "error" {
		t.Fatalf("登录会话没标 error: %+v", sess)
	}

	// 验证成功：入库，session 落 Ext
	app2 := newTestApp(t)
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{"balance": 8888}})
	})
	handle2, err := (&loomyPlatform{}).StartLogin(context.Background(), app2)
	if err != nil {
		t.Fatalf("发起登录失败: %v", err)
	}
	out, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app2, handle2.ID, LoginInput{Text: loomyTestSession})
	if err != nil {
		t.Fatalf("绑定失败: %v", err)
	}
	var sess2 loomyLoginSession
	if !app2.storeOf("loomy").GetSession(handle2.ID, &sess2) || sess2.Status != "ok" {
		t.Fatalf("登录会话没标 ok: %+v", sess2)
	}
	stored, err := app2.storeOf("loomy").Get(out.ID)
	if err != nil || stored == nil {
		t.Fatalf("账号没入库: %v", err)
	}
	if got, _ := stored.Ext["session"].(string); got != loomyTestSession {
		t.Fatalf("session 没落 Ext: %q", got)
	}
	if stored.Credits == nil || *stored.Credits != 8888 {
		t.Fatalf("余额没落账号: %v", stored.Credits)
	}
	if out.Via != "paste" || out.Label == "" {
		t.Fatalf("绑定结果不对: %+v", out)
	}
}

// 10) session 不出现在错误文案里
func TestLoomySessionNotLeakedInMessages(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
	})
	res := app.loomySigninOne(context.Background(), acct, false)
	if strings.Contains(res.Msg, loomyTestSession) {
		t.Fatalf("错误文案泄露了 session: %s", res.Msg)
	}
	if strings.Contains(acct.LastMsg, loomyTestSession) {
		t.Fatalf("落盘文案泄露了 session: %s", acct.LastMsg)
	}

	// 粘贴验证失败的错误文案同样不含 session
	_, err := (&loomyPlatform{}).CompleteLogin(context.Background(), app, "login-3", LoginInput{Text: loomyTestSession})
	if err == nil {
		t.Fatal("应返回错误")
	}
	if strings.Contains(err.Error(), loomyTestSession) {
		t.Fatalf("绑定错误文案泄露了 session: %s", err.Error())
	}
}

// 11) 平台注册：key/label/flow/caps/metrics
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
	// Describe：已签 → 已签/ok
	acct := loomyTestAccount()
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	acct.LastOkDate = today
	acct.LastState = "checked"
	tag, tone, _ := p.Describe(acct, viewCtx{Today: today, SignedToday: true})
	if tag != "已签" || tone != "ok" {
		t.Fatalf("已签行判定不对: %s %s", tag, tone)
	}
}

// 12) Keepalive 只读探活
func TestLoomyKeepalive(t *testing.T) {
	app := newTestApp(t)
	acct := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeLoomyJSON(w, map[string]any{"code": "000000", "data": map[string]any{}})
	})
	if err := (&loomyPlatform{}).Keepalive(context.Background(), app, acct); err != nil {
		t.Fatalf("保活应成功: %v", err)
	}

	app2 := newTestApp(t)
	acct2 := loomyTestAccount()
	withLoomyServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeLoomyJSON(w, map[string]any{"code": "100002", "desc": "登录已失效，请重新登录"})
	})
	err := (&loomyPlatform{}).Keepalive(context.Background(), app2, acct2)
	if !isLoomyTokenDead(err) {
		t.Fatalf("会话失效保活应返回 token_dead 错误: %v", err)
	}
	if acct2.LastState != "token_dead" {
		t.Fatalf("保活应落 token_dead: %s", acct2.LastState)
	}
}
