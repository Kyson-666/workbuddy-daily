package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

/* ------------------------------------------------------------------ */
/* 绑定 DuMate 时的诊断质量：粘贴容错 + 自检 + 错误信息可定位              */
/* ------------------------------------------------------------------ */

// 用户直接贴「Cookie: …」一整行的常见形态
func TestParseDumateCookiesToleratesCookieHeaderPrefix(t *testing.T) {
	got := parseDumateCookies("Cookie: BDUSS=SESS; bce-user-info=SID; bce-login-accountid=ACCT")
	if len(got) != 3 {
		t.Fatalf("应解析出 3 条，实际 %d：%+v", len(got), got)
	}
	if got[0].Name != cookieBDUSS {
		t.Fatalf("表头前缀没被剥掉，首条 name=%q", got[0].Name)
	}
	if !cookieHas(got, cookieUserInfo) || !cookieHas(got, cookieAccountID) {
		t.Fatalf("关键 cookie 解析不全：%+v", got)
	}
}

// 登录会话回调链：坏 cookie → 会话立刻可见 error；同会话重试好 cookie → ok
func TestDuMateLoginSessionCallbackChain(t *testing.T) {
	app := newTestApp(t)
	p := &dumatePlatform{}
	ctx := context.Background()

	h, err := p.StartLogin(ctx, app)
	mustNoErr(t, err)
	if got := app.currentDumateLoginID(); got != h.ID {
		t.Fatalf("current 应指向刚创建的会话：want %s got %s", h.ID, got)
	}

	u := &dumateUpstream{mode: "html"} // 坏 cookie：上游返回登录页 → 绑定必失败
	defer withDumateUpstream(t, u)()

	// ① 回传坏 cookie：CompleteLogin 报错，且失败原因写回会话
	_, err = p.CompleteLogin(ctx, app, h.ID, LoginInput{Text: `[{"name":"HMACCOUNT","value":"x"}]`})
	if err == nil {
		t.Fatal("缺 BDUSS 的 cookie 应绑定失败")
	}
	var sess dumateLoginSession
	if !app.storeOf("dumate").GetSession(h.ID, &sess) {
		t.Fatal("会话应仍在（错误状态）")
	}
	if sess.Status != "error" || sess.Error == "" {
		t.Fatalf("失败应写回会话：%+v", sess)
	}

	poll, err := p.PollLogin(ctx, app, h.ID)
	mustNoErr(t, err)
	if poll.Status != "error" || poll.Error == "" {
		t.Fatalf("PollLogin 应返回 error：%+v", poll)
	}

	// ② 同一会话重试：好 cookie → ok，账号落库
	u.mode = ""
	good, mErr := json.Marshal(cookiesToAny(dumateTestCookies()))
	mustNoErr(t, mErr)
	out, err := p.CompleteLogin(ctx, app, h.ID, LoginInput{Text: string(good)})
	mustNoErr(t, err)
	if out.Label != "测试号" {
		t.Fatalf("账号备注应从 display-name cookie 解出：%q", out.Label)
	}
	if !app.storeOf("dumate").GetSession(h.ID, &sess) {
		t.Fatal("会话应仍在（成功状态）")
	}
	if sess.Status != "ok" || sess.Label != "测试号" || sess.AccountID != out.ID {
		t.Fatalf("成功应写回会话：%+v", sess)
	}
	poll, err = p.PollLogin(ctx, app, h.ID)
	mustNoErr(t, err)
	if poll.Status != "ok" || poll.Label != "测试号" {
		t.Fatalf("PollLogin 应返回 ok：%+v", poll)
	}
}

// 没有进行中的会话时 /login/current 返回空 id（控制台粘贴绑定照常工作）
func TestDumateLoginCurrentEmptyWithoutSession(t *testing.T) {
	app := newTestApp(t)
	req := httptest.NewRequest(http.MethodGet, "/dumate/api/login/current", nil)
	req.Header.Set("X-Admin-Token", "test-token")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d", rec.Code)
	}
	var out map[string]any
	mustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &out))
	if out["id"] != "" {
		t.Fatalf("无会话时应返回空 id：%v", out["id"])
	}
}

// 回传不带 id：服务端用「最近一次会话」兜底，成功状态要能写回
func TestDumateCompleteLoginWithoutSessionID(t *testing.T) {
	app := newTestApp(t)
	p := &dumatePlatform{}
	ctx := context.Background()

	h, _ := p.StartLogin(ctx, app)
	u := &dumateUpstream{issued: false}
	defer withDumateUpstream(t, u)()

	body, _ := json.Marshal(map[string]any{"text": "BDUSS=b; bce-user-info=u"})
	req := httptest.NewRequest(http.MethodPost, "/dumate/api/login/claim", strings.NewReader(string(body)))
	req.Header.Set("X-Admin-Token", "test-token")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim 应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}

	var sess dumateLoginSession
	if !app.storeOf("dumate").GetSession(h.ID, &sess) {
		t.Fatal("会话应仍在")
	}
	if sess.Status != "ok" || sess.AccountID == "" {
		t.Fatalf("最近一次会话应被兜底写回：%+v", sess)
	}
}
