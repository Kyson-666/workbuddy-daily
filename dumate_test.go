package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

/* ------------------------------------------------------------------ */
/* 测试辅助                                                             */
/* ------------------------------------------------------------------ */

func dumateTestCookies() []dumateCookie {
	return []dumateCookie{
		{Name: cookieBDUSS, Value: "bduss-v", Domain: ".bce.baidu.com", Path: "/"},
		{Name: cookieUserInfo, Value: `"user-info-v"`, Domain: ".bce.baidu.com", Path: "/"},
		{Name: cookieAccountID, Value: "acct-1", Domain: ".bce.baidu.com", Path: "/"},
		{Name: cookieDispName, Value: "%E6%B5%8B%E8%AF%95%E5%8F%B7", Domain: ".bce.baidu.com", Path: "/"},
		{Name: "BAIDUID", Value: "baiduid-v", Domain: ".baidu.com", Path: "/"},
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
}

func dumateTestAccount() *Account {
	a := &Account{ID: "d1", Label: "DuMate 测试号"}
	a.Ext = map[string]any{"cookies": cookiesToAny(dumateTestCookies()), "accountId": "user-info-v"}
	return a
}

// dumateUpstream 假上游：GET 状态 + POST 领取。
// mode 控制异常形态："" 正常 / "html" 返回登录页 / "redirect" 返回 redirect 消息。
type dumateUpstream struct {
	issued      bool
	totalTimes  int
	totalPoints float64

	infoCalls   int
	claimCalls  int
	claimStatus int
	claimBody   map[string]any
	infoStatus  int    // 非 0 时按该状态码回状态接口
	mode        string // "" / "html" / "redirect"

	markIssuedOnClaim bool // 领取调用时把 issued 翻 true（模拟别的设备抢先签了）
	lastCSRF    string
	lastXRW     string
	lastOrigin  string
	lastReferer string
}

func (u *dumateUpstream) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case epDumateLoginBonusInfo:
			u.infoCalls++
			if r.Method != http.MethodGet {
				t.Errorf("loginBonusInfo 应为 GET，收到 %s", r.Method)
			}
			if r.Header.Get("Cookie") == "" {
				t.Errorf("loginBonusInfo 缺 Cookie 头")
			}
			u.lastCSRF = r.Header.Get("csrftoken")
			u.lastXRW = r.Header.Get("X-Requested-With")
			u.lastOrigin = r.Header.Get("Origin")
			u.lastReferer = r.Header.Get("Referer")
			if u.infoStatus != 0 && u.infoStatus != 200 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(u.infoStatus)
				writeTestJSON(w, map[string]any{"code": u.infoStatus, "message": "upstream error"})
				return
			}
			switch u.mode {
			case "html":
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>百度智能云登录</body></html>")
				return
			case "redirect":
				writeTestJSON(w, map[string]any{
					"success": false,
					"message": map[string]any{"redirect": "https://login.bce.baidu.com/?redirect=x"},
				})
				return
			}
			days := []string{"2026-11-20"}
			if u.issued {
				days = append(days, bjDay(time.Now().UnixMilli(), time.FixedZone("CST", 8*3600)))
			}
			writeTestJSON(w, map[string]any{
				"success": true,
				"result": map[string]any{
					"totalTimes":  u.totalTimes,
					"totalPoints": u.totalPoints,
					"hasIssued":   u.issued,
					"signInDays":  days,
				},
			})
		case epDumateLoginBonus:
			u.claimCalls++
			if r.Method != http.MethodPost {
				t.Errorf("loginBonus 应为 POST，收到 %s", r.Method)
			}
			if r.Header.Get("csrftoken") == "" {
				t.Errorf("领取请求缺 csrftoken 头")
			}
			if u.claimStatus != 0 && u.claimStatus != 200 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(u.claimStatus)
				writeTestJSON(w, map[string]any{"code": u.claimStatus, "message": "too many"})
				return
			}
			if u.claimBody != nil {
				if u.markIssuedOnClaim {
					u.issued = true
				}
				writeTestJSON(w, u.claimBody)
				return
			}
			u.issued = true
			u.totalTimes++
			u.totalPoints += 500
			writeTestJSON(w, map[string]any{"success": true, "result": true})
		default:
			t.Errorf("未知路径 %s", r.URL.Path)
			writeTestJSON(w, map[string]any{"code": 404})
		}
	}
}

func withDumateUpstream(t *testing.T, u *dumateUpstream) func() {
	t.Helper()
	srv := httptest.NewServer(u.handler(t))
	old := dumateConsole
	dumateConsole = srv.URL
	return func() { dumateConsole = old; srv.Close() }
}

/* ------------------------------------------------------------------ */
/* cookie 解析与请求头                                                   */
/* ------------------------------------------------------------------ */

func TestDumateParseCookiesArray(t *testing.T) {
	got := parseDumateCookies(`[{"name":"BDUSS","value":"v1"},{"name":"bce-user-info","value":"v2"}]`)
	if len(got) != 2 || got[0].Name != "BDUSS" || got[0].Value != "v1" {
		t.Fatalf("数组解析失败: %+v", got)
	}
}

func TestDumateParseCookiesWrapper(t *testing.T) {
	got := parseDumateCookies(`{"cookies":[{"name":"BDUSS","value":"x"}],"accountId":"a1"}`)
	if len(got) != 1 || got[0].Name != "BDUSS" {
		t.Fatalf("wrapper 解析失败: %+v", got)
	}
}

func TestDumateParseCookiesHeader(t *testing.T) {
	got := parseDumateCookies(`BDUSS=v1; bce-user-info=v2`)
	if len(got) != 2 || got[0].Value != "v1" {
		t.Fatalf("头格式解析失败: %+v", got)
	}
}

func TestDumateParseCookiesCurl(t *testing.T) {
	curl := `curl 'https://console.bce.baidu.com/api/dumate/points/loginBonusInfo' -H 'Cookie: BDUSS=abc; bce-user-info=def'`
	got := parseDumateCookies(curl)
	if len(got) != 2 || got[0].Name != "BDUSS" || got[1].Name != "bce-user-info" {
		t.Fatalf("cURL 解析失败: %+v", got)
	}
}

func TestDumateParseCookiesEmpty(t *testing.T) {
	if got := parseDumateCookies(``); got != nil {
		t.Fatalf("空输入应返回 nil: %+v", got)
	}
	if got := parseDumateCookies(`not json at all`); got != nil {
		t.Fatalf("非法输入应返回 nil: %+v", got)
	}
}

// 关键头：csrftoken 必须等于 bce-user-info 去掉外层引号，且带 XMLHttpRequest/Origin。
func TestDumateHeadersCSRFAndOrigin(t *testing.T) {
	app := newTestApp(t)
	h := app.dumateHeaders(dumateTestCookies())
	if h["csrftoken"] != "user-info-v" {
		t.Fatalf("csrftoken 应去掉外层引号，得到 %q", h["csrftoken"])
	}
	if h["X-Requested-With"] != "XMLHttpRequest" {
		t.Fatalf("缺 X-Requested-With: %q", h["X-Requested-With"])
	}
	if h["Origin"] != dumateConsoleBase || h["Referer"] != dumateConsoleBase+"/" {
		t.Fatalf("Origin/Referer 不对: %q %q", h["Origin"], h["Referer"])
	}
	if !strings.Contains(h["Cookie"], "BDUSS=bduss-v") {
		t.Fatalf("Cookie 头应含 BDUSS: %q", h["Cookie"])
	}
}

/* ------------------------------------------------------------------ */
/* 鉴权失效判定矩阵                                                      */
/* ------------------------------------------------------------------ */

func TestDumateAuthClassify(t *testing.T) {
	// 200 + HTML → 真失效
	if failed, _ := dumateClassifyAuth(httpResult{Status: 200, Text: "<!DOCTYPE html><html>"}); !failed {
		t.Fatal("200 + HTML 应判登录失效")
	}
	// 200 + 非 JSON → 真失效
	if failed, _ := dumateClassifyAuth(httpResult{Status: 200, Text: "not json"}); !failed {
		t.Fatal("200 + 非 JSON 应判登录失效")
	}
	// redirect 消息 → 真失效
	res := httpResult{Status: 200, JSON: map[string]any{
		"success": false, "message": map[string]any{"redirect": "https://login.bce.baidu.com/x"},
	}}
	if failed, _ := dumateClassifyAuth(res); !failed {
		t.Fatal("redirect 消息应判登录失效")
	}
	// 401/403 → 真失效
	if failed, _ := dumateClassifyAuth(httpResult{Status: 401}); !failed {
		t.Fatal("401 应判登录失效")
	}
	// 5xx → 不是登录问题
	res = httpResult{Status: 500, JSON: map[string]any{"code": 500, "message": "boom"}}
	if failed, why := dumateClassifyAuth(res); failed {
		t.Fatalf("5xx 不应判登录失效: %s", why)
	}
	// 正常 JSON → 不是
	res = httpResult{Status: 200, JSON: map[string]any{"success": true, "result": map[string]any{}}}
	if failed, _ := dumateClassifyAuth(res); failed {
		t.Fatal("正常响应不应判登录失效")
	}
}

/* ------------------------------------------------------------------ */
/* 签到状态机矩阵                                                       */
/* ------------------------------------------------------------------ */

// A 首次签到成功（+500），并且请求带齐 csrftoken / XMLHttpRequest / Origin
func TestDumateSigninChecked(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{issued: false, totalTimes: 1, totalPoints: 500}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("期望 checked，得到 %s（%s）", res.State, res.Msg)
	}
	if res.Points == nil || *res.Points != 500 {
		t.Fatalf("期望 +500，得到 %v", res.Points)
	}
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	if acct.LastOkDate != today || acct.TotalSigned != 1 || acct.TotalCredit != 500 {
		t.Fatalf("状态落盘不对: okDate=%q signed=%d credit=%v", acct.LastOkDate, acct.TotalSigned, acct.TotalCredit)
	}
	if u.claimCalls != 1 || u.infoCalls != 2 {
		t.Fatalf("应 1 次领取 + 2 次状态（签前/签后），实际 %d/%d", u.claimCalls, u.infoCalls)
	}
	if u.lastCSRF != "user-info-v" || u.lastXRW != "XMLHttpRequest" || u.lastOrigin != dumateConsoleBase {
		t.Fatalf("请求头不完整: csrf=%q xrw=%q origin=%q", u.lastCSRF, u.lastXRW, u.lastOrigin)
	}
}

// B 今日已签 → already，**不发写请求**
func TestDumateSigninAlreadyIssued(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{issued: true, totalTimes: 3, totalPoints: 1500}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "already" {
		t.Fatalf("期望 already，得到 %s（%s）", res.State, res.Msg)
	}
	if u.claimCalls != 0 {
		t.Fatalf("已签不应发 POST，实际 %d 次", u.claimCalls)
	}
	if acct.LastOkDate == "" || acct.TotalSigned != 0 {
		t.Fatalf("already 应记 LastOkDate 但不计积分: okDate=%q signed=%d", acct.LastOkDate, acct.TotalSigned)
	}
	if acct.Credits == nil || *acct.Credits != 1500 {
		t.Fatalf("应记录累计积分: %v", acct.Credits)
	}
}

// C 本地已记录今日完成 → skipped，零请求
func TestDumateSigninSkippedToday(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	acct.LastOkDate = bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "skipped" {
		t.Fatalf("期望 skipped，得到 %s", res.State)
	}
	if u.infoCalls != 0 || u.claimCalls != 0 {
		t.Fatalf("skipped 不应发任何请求: info=%d claim=%d", u.infoCalls, u.claimCalls)
	}
}

// D 领取报错但复读显示已签（被客户端抢先）→ already，不虚报 +500
func TestDumateSigninPreempted(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	// 领取报错，但复读时上游已显示已签（别的设备抢先签完）
	u := &dumateUpstream{
		issued: false, totalPoints: 500, markIssuedOnClaim: true,
		claimBody: map[string]any{"success": false, "message": "今天已领取过啦"},
	}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "already" {
		t.Fatalf("期望 already，得到 %s（%s）", res.State, res.Msg)
	}
	if acct.TotalCredit != 0 {
		t.Fatalf("被抢先不应计 +500，实际 %v", acct.TotalCredit)
	}
}

// E 领取失败且确实没签上 → error，保留上游原文
func TestDumateSigninClaimFailed(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{
		issued: false, totalPoints: 500,
		claimBody: map[string]any{"success": false, "message": "活动太火爆，请稍后再试"},
	}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "error" {
		t.Fatalf("期望 error，得到 %s（%s）", res.State, res.Msg)
	}
	if !strings.Contains(res.Msg, "活动太火爆") {
		t.Fatalf("错误应保留上游原文: %s", res.Msg)
	}
	if acct.LastOkDate != "" {
		t.Fatalf("失败不应记 LastOkDate: %q", acct.LastOkDate)
	}
}

// F 缺关键 cookie → token_dead（本地判定，零请求）
func TestDumateSigninNoCookie(t *testing.T) {
	app := newTestApp(t)
	acct := &Account{ID: "d2", Label: "缺 cookie"}
	acct.Ext = map[string]any{"cookies": cookiesToAny([]dumateCookie{{Name: "BAIDUID", Value: "x"}})}
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "token_dead" || !strings.Contains(res.Msg, "BDUSS") {
		t.Fatalf("期望 token_dead 且提示缺 BDUSS，得到 %s（%s）", res.State, res.Msg)
	}
	if u.infoCalls != 0 {
		t.Fatal("缺 cookie 不应发请求")
	}
}

// G 上游返回登录页 HTML → token_dead（这就是「看起来掉线」的真实形态）
func TestDumateSigninLoginPage(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{mode: "html"}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "token_dead" {
		t.Fatalf("期望 token_dead，得到 %s（%s）", res.State, res.Msg)
	}
	if u.claimCalls != 0 {
		t.Fatal("登录失效不应再发领取请求")
	}
}

// H 上游 5xx → error（不是登录失效，不冤枉账号）
func TestDumateSigninServerError(t *testing.T) {
	app := newTestApp(t)
	acct := dumateTestAccount()
	mustNoErr(t, app.dumateAppend(acct))

	u := &dumateUpstream{infoStatus: 502}
	defer withDumateUpstream(t, u)()

	res := app.dumateSigninOne(context.Background(), acct, false)
	if res.State != "error" {
		t.Fatalf("期望 error，得到 %s（%s）", res.State, res.Msg)
	}
	if acct.LastState != "error" {
		t.Fatalf("LastState 应为 error: %q", acct.LastState)
	}
}

// I 多账号互不影响
func TestDumateMultiAccountIsolation(t *testing.T) {
	app := newTestApp(t)
	a1 := dumateTestAccount()
	a2 := dumateTestAccount()
	a2.ID, a2.Label = "d3", "第二账号"
	mustNoErr(t, app.dumateAppend(a1))
	mustNoErr(t, app.dumateAppend(a2))

	// 只让 d1 打上游成功，d3 的 cookie 不完整 → 本地判死
	a2.Ext = map[string]any{"cookies": cookiesToAny([]dumateCookie{{Name: cookieBDUSS, Value: "x"}})}
	mustNoErr(t, app.dumatePut(a2))

	u := &dumateUpstream{issued: false, totalPoints: 0}
	defer withDumateUpstream(t, u)()

	r1 := app.dumateSigninOne(context.Background(), a1, false)
	r2 := app.dumateSigninOne(context.Background(), a2, false)
	if r1.State != "checked" {
		t.Fatalf("d1 应成功，得到 %s（%s）", r1.State, r1.Msg)
	}
	if r2.State != "token_dead" {
		t.Fatalf("d3 应 token_dead，得到 %s", r2.State)
	}
	if u.claimCalls != 1 {
		t.Fatalf("只有 d1 应领取，实际 %d 次", u.claimCalls)
	}
}

// J 同一身份重复绑定 → 只更新不新建，标签优先取 display-name
func TestDumatePersistIdempotent(t *testing.T) {
	app := newTestApp(t)
	u := &dumateUpstream{issued: true, totalPoints: 500}
	defer withDumateUpstream(t, u)()

	first, err := app.dumatePersist(context.Background(), dumateTestCookies())
	mustNoErr(t, err)
	if first.Label != "测试号" {
		t.Fatalf("备注应取 display-name 解码值，得到 %q", first.Label)
	}
	second, err := app.dumatePersist(context.Background(), dumateTestCookies())
	mustNoErr(t, err)
	if second.ID != first.ID {
		t.Fatalf("同身份应复用账号: %s vs %s", second.ID, first.ID)
	}
	list, err := app.storeOf("dumate").ListMeta()
	mustNoErr(t, err)
	if len(list) != 1 {
		t.Fatalf("不应新建重复账号，实际 %d 条", len(list))
	}
}

/* ------------------------------------------------------------------ */
/* 登录链路 / 平台元数据 / claim 路由                                     */
/* ------------------------------------------------------------------ */

func TestDumateCompleteLogin(t *testing.T) {
	app := newTestApp(t)
	u := &dumateUpstream{issued: false, totalPoints: 1000}
	defer withDumateUpstream(t, u)()

	h, err := app.byKey("dumate").StartLogin(context.Background(), app)
	mustNoErr(t, err)
	if h.ID == "" {
		t.Fatal("会话 id 为空")
	}
	var sess dumateLoginSession
	if !app.storeOf("dumate").GetSession(h.ID, &sess) {
		t.Fatal("登录会话未落库")
	}

	out, err := app.byKey("dumate").CompleteLogin(context.Background(), app, h.ID,
		LoginInput{Text: "BDUSS=abc; bce-user-info=def; bce-login-display-name=test"})
	mustNoErr(t, err)
	if out.ID == "" || out.Label == "" {
		t.Fatalf("绑定产物不完整: %+v", out)
	}

	poll, err := app.byKey("dumate").PollLogin(context.Background(), app, h.ID)
	mustNoErr(t, err)
	if poll.Status != "ok" || poll.Label != out.Label {
		t.Fatalf("会话应回调 ok: %+v", poll)
	}

	// 过期会话 → expired
	poll, err = app.byKey("dumate").PollLogin(context.Background(), app, "no-such")
	mustNoErr(t, err)
	if poll.Status != "expired" {
		t.Fatalf("未知会话应 expired，得到 %s", poll.Status)
	}
}

// 绑定失败要写回会话（控制台轮询能立刻看到原因）
func TestDumateLoginErrorWriteback(t *testing.T) {
	app := newTestApp(t)
	u := &dumateUpstream{}
	defer withDumateUpstream(t, u)()

	h, _ := app.byKey("dumate").StartLogin(context.Background(), app)
	// 1) 缺关键 cookie
	_, err := app.byKey("dumate").CompleteLogin(context.Background(), app, h.ID, LoginInput{Text: "BAIDUID=x"})
	if err == nil || !strings.Contains(err.Error(), "BDUSS") {
		t.Fatalf("缺关键 cookie 应明确提示: %v", err)
	}
	poll, _ := app.byKey("dumate").PollLogin(context.Background(), app, h.ID)
	if poll.Status != "error" {
		t.Fatalf("会话应回调 error: %+v", poll)
	}

	// 2) cookie 全但上游不认
	u2 := &dumateUpstream{mode: "html"}
	defer withDumateUpstream(t, u2)()
	h2, _ := app.byKey("dumate").StartLogin(context.Background(), app)
	_, err = app.byKey("dumate").CompleteLogin(context.Background(), app, h2.ID,
		LoginInput{Text: "BDUSS=x; bce-user-info=y"})
	if err == nil || !isDumateTokenDead(err) || !strings.Contains(err.Error(), "cookie 验证失败") {
		t.Fatalf("无效 cookie 应验证失败: %v", err)
	}
	poll, _ = app.byKey("dumate").PollLogin(context.Background(), app, h2.ID)
	if poll.Status != "error" {
		t.Fatalf("会话应回调 error: %+v", poll)
	}
}

func TestDumatePlatformRegistry(t *testing.T) {
	app := newTestApp(t)
	p := app.byKey("dumate")
	if p == nil {
		t.Fatal("dumate 平台未注册")
	}
	if p.Key() != "dumate" || p.Label() != "DuMate" {
		t.Fatalf("平台元数据不对: %s/%s", p.Key(), p.Label())
	}
	if p.Flow() != FlowPaste {
		t.Fatalf("期望 FlowPaste，得到 %s", p.Flow())
	}
	if got := p.Metrics(); len(got) == 0 || got[0].K != "totalCredit" {
		t.Fatalf("指标列不对（应展示累计积分）: %+v", got)
	}
}

// handleLoginClaim 仍接受扩展时代的 {cookies:[...]} 体（向后兼容），也接受 {text}
func TestDumateClaimRouteWithCookiesBody(t *testing.T) {
	app := newTestApp(t)
	u := &dumateUpstream{issued: false}
	defer withDumateUpstream(t, u)()

	_, _ = app.byKey("dumate").StartLogin(context.Background(), app) // 建立「最近一次会话」

	body, _ := json.Marshal(map[string]any{
		"cookies": []map[string]string{
			{"name": "BDUSS", "value": "b1"},
			{"name": "bce-user-info", "value": "u1"},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/dumate/api/login/claim", strings.NewReader(string(body)))
	req.Header.Set("X-Admin-Token", "test-token")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("claim 应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK || out.ID == "" {
		t.Fatalf("claim 响应不对: %s", rec.Body.String())
	}
}