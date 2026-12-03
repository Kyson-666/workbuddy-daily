package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

/* ================================================================== */
/* 成长中心测试：全部走 httptest，不访问真实账号                         */
/* ================================================================== */

type growthCall struct {
	Method string
	Path   string
	Query  string
	Body   string
	Header http.Header
}

type growthMock struct {
	mu     sync.Mutex
	calls  []growthCall
	routes map[string]func(w http.ResponseWriter, r *http.Request, body string)
}

func newGrowthMock(t *testing.T) *growthMock {
	t.Helper()
	m := &growthMock{routes: map[string]func(w http.ResponseWriter, r *http.Request, body string){}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := growthCall{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Body:   string(raw),
			Header: r.Header.Clone(),
		}
		m.mu.Lock()
		m.calls = append(m.calls, call)
		h := m.routes[r.Method+" "+r.URL.Path]
		m.mu.Unlock()
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h(w, r, string(raw))
	}))
	t.Cleanup(srv.Close)
	old := wbAPIBase
	wbAPIBase = srv.URL
	t.Cleanup(func() { wbAPIBase = old })
	return m
}

func (m *growthMock) on(method, path string, fn func(w http.ResponseWriter, r *http.Request, body string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routes[method+" "+path] = fn
}

func (m *growthMock) count(method, path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c.Method == method && c.Path == path {
			n++
		}
	}
	return n
}

func (m *growthMock) total() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *growthMock) last(method, path string) (growthCall, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.calls) - 1; i >= 0; i-- {
		if m.calls[i].Method == method && m.calls[i].Path == path {
			return m.calls[i], true
		}
	}
	return growthCall{}, false
}

func (m *growthMock) paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.calls))
	for _, c := range m.calls {
		out = append(out, c.Method+" "+c.Path)
	}
	return out
}

/* ---------- 响应与基准路由 ---------- */

func growthJSON(w http.ResponseWriter, data any) {
	writeTestJSON(w, map[string]any{"code": 0, "data": data})
}

func growthErr(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	writeTestJSON(w, map[string]any{"code": status * 100, "msg": msg})
}

// signinRoutes 让 wbSigninOne 能完成一次正常签到。
func signinRoutes(m *growthMock) {
	m.on("POST", "/v2/plugin/auth/token/refresh", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"accessToken": "WAT", "refreshToken": "WRT-NEW"})
	})
	m.on("POST", "/v2/billing/meter/daily-checkin", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit": 100})
	})
	m.on("POST", "/v2/billing/meter/checkin-activity-status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"streak_days": 5, "total_credits": 600, "checked_in_today": true})
	})
}

// growthBaseRoutes 让一轮成长中心在「无奖励」情况下干净跑完：
// 旅行在途、任务为空、礼包不活跃、抽奖 0 次、无可兑换档位。
func growthBaseRoutes(m *growthMock) {
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "traveling", "location": map[string]any{"name": "杭州"}})
	})
	m.on("GET", "/v2/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"tasks": []any{}})
	})
	m.on("GET", "/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusNotFound)
	})
	m.on("POST", "/billing/meter/check-gift-claimed", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"active": false})
	})
	m.on("POST", "/billing/meter/compensation-status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"active": false})
	})
	m.on("GET", "/v2/activity/workbuddy/banner", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"activity_id": ""})
	})
	m.on("GET", "/v2/activity/growth/redeem/summary", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{})
	})
	m.on("GET", "/v2/activity/growth/lottery/chances", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"balance": 0})
	})
	m.on("GET", "/v2/activity/growth/energy", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"balance": 12})
	})
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"streak": map[string]any{"days": 5}})
	})
	m.on("POST", "/billing/meter/get-user-resource-summary", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"TotalCredits": 1234})
	})
}

func growthTestApp(t *testing.T) *App {
	t.Helper()
	app := newTestApp(t)
	app.cfg.GrowthEnabled = true
	app.cfg.GrowthBudgetSec = 60
	return app
}

func growthTestAccount() *WBAccount {
	acct := wbTestAccount()
	acct.UID = "U1"
	return acct
}

func todayOf(app *App) string { return bjDay(time.Now().UnixMilli(), app.cfg.Loc) }

/* ================================================================== */
/* 开关与幂等                                                          */
/* ================================================================== */

func TestGrowthDisabledKeepsSkipBehavior(t *testing.T) {
	app := newTestApp(t) // 默认关闭
	acct := growthTestAccount()
	acct.LastOkDate = todayOf(app)
	acct.LastState = "checked"
	m := newGrowthMock(t)

	res := app.wbSigninOne(context.Background(), acct, false)
	if res.State != "skipped" {
		t.Fatalf("应为 skipped，实际 %s", res.State)
	}
	if m.total() != 0 {
		t.Fatalf("关闭成长中心时不应有任何请求，实际 %v", m.paths())
	}
}

func TestGrowthSkipsWhenDoneToday(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.LastOkDate = todayOf(app)
	acct.LastState = "checked"
	acct.GrowthDate = todayOf(app)
	acct.GrowthOK = true
	m := newGrowthMock(t)

	app.wbSigninOne(context.Background(), acct, false)
	if m.total() != 0 {
		t.Fatalf("当天已成功时不应有请求，实际 %v", m.paths())
	}
}

func TestGrowthRunsAfterSigninAndReusesSingleRefresh(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)

	res := app.wbSigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("签到应为 checked，实际 %s（%s）", res.State, res.Msg)
	}
	if n := m.count("POST", "/v2/plugin/auth/token/refresh"); n != 1 {
		t.Fatalf("令牌刷新应只有 1 次，实际 %d", n)
	}
	if n := m.count("GET", "/v2/activity/growth/buddy/travel/status"); n != 1 {
		t.Fatalf("成长中心应执行 1 次，实际 %d", n)
	}
	if acct.GrowthDate != todayOf(app) {
		t.Fatalf("GrowthDate 未写入: %q", acct.GrowthDate)
	}
	if acct.GrowthMsg == "" {
		t.Fatal("GrowthMsg 不应为空")
	}
	if acct.LastOkDate != todayOf(app) || acct.LastState != "checked" {
		t.Fatalf("签到字段被污染: %+v", acct)
	}
}

func TestGrowthCatchUpOnlyRefreshesOnce(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.LastOkDate = todayOf(app)
	acct.LastState = "checked"
	acct.GrowthDate = todayOf(app)
	acct.GrowthOK = false // 上次失败 → 今天需要补跑
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)

	res := app.wbSigninOne(context.Background(), acct, false)
	if res.State != "skipped" {
		t.Fatalf("签到应保持 skipped，实际 %s", res.State)
	}
	if n := m.count("POST", "/v2/plugin/auth/token/refresh"); n != 1 {
		t.Fatalf("补跑应只刷新 1 次，实际 %d", n)
	}
	if n := m.count("POST", "/v2/billing/meter/daily-checkin"); n != 0 {
		t.Fatalf("补跑不应重复签到，实际调用了 %d 次", n)
	}
	if n := m.count("GET", "/v2/activity/growth/buddy/travel/status"); n != 1 {
		t.Fatalf("补跑应执行成长中心 1 次，实际 %d", n)
	}
}

/* ================================================================== */
/* uid                                                                 */
/* ================================================================== */

func TestGrowthUIDFromAccounts(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.UID = ""
	m := newGrowthMock(t)
	m.on("GET", "/v2/accounts", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"accounts": []any{
			map[string]any{"userId": "U9", "nickname": "测试昵称"},
		}})
	})
	growthBaseRoutes(m)

	if res := app.runWBGrowth(context.Background(), acct, "WAT"); res.Hard != 0 {
		t.Fatalf("不应有硬失败: %+v", res)
	}
	last, ok := m.last("GET", "/v2/activity/growth/buddy/travel/status")
	if !ok {
		t.Fatal("travel/status 未调用")
	}
	if got := last.Header.Get("X-User-Id"); got != "U9" {
		t.Fatalf("X-User-Id 应为 U9，实际 %q", got)
	}
}

func TestGrowthUsesStoredUIDWithoutLookup(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount() // UID=U1
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("GET", "/v2/accounts"); n != 0 {
		t.Fatalf("已有 uid 时不应再查 /v2/accounts，实际 %d", n)
	}
}

func TestGrowthUIDMissingSkipsAllRequests(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.UID = ""
	m := newGrowthMock(t)
	m.on("GET", "/v2/accounts", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"accounts": []any{}})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("缺 uid 应记为失败")
	}
	if !strings.Contains(res.Msg, "uid") {
		t.Fatalf("摘要应说明缺 uid: %s", res.Msg)
	}
	if n := m.count("GET", "/v2/activity/growth/buddy/travel/status"); n != 0 {
		t.Fatalf("缺 uid 时不应继续请求，实际 %d", n)
	}
}

func TestGrowthHeaders(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	app.runWBGrowth(context.Background(), acct, "WAT")
	call, ok := m.last("GET", "/v2/activity/growth/buddy/travel/status")
	if !ok {
		t.Fatal("travel/status 未调用")
	}
	if got := call.Header.Get("Authorization"); got != "Bearer WAT" {
		t.Fatalf("Authorization 不对: %q", got)
	}
	if got := call.Header.Get("X-User-Id"); got != "U1" {
		t.Fatalf("X-User-Id 不对: %q", got)
	}
	if got := call.Header.Get("User-Agent"); got != wbGrowthUA {
		t.Fatalf("User-Agent 不对: %q", got)
	}
}

/* ================================================================== */
/* 旅行                                                                */
/* ================================================================== */

func TestGrowthTravelClaim(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "arrived", "record_id": "r-1"})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"reward_credit": 50})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": "loc-1"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "杭州"}, "duration_hours": 4})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	call, _ := m.last("POST", "/v2/activity/growth/buddy/travel/claim")
	if !strings.Contains(call.Body, "r-1") {
		t.Fatalf("claim 未带 record_id: %s", call.Body)
	}
	if res.Credit != 50 {
		t.Fatalf("应累计 50 积分，实际 %v", res.Credit)
	}
	// 领取成功后转为 idle，应允许派出
	if n := m.count("POST", "/v2/activity/growth/buddy/travel/depart"); n != 1 {
		t.Fatalf("领取成功后应派出 1 次，实际 %d", n)
	}
}

func TestGrowthTravelDailyLimitSkipsDepart(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle", "daily_limit_reached": true})
	})

	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	// 开 Buddy 消耗能量，与旅行名额无关（对齐上游）；名额上限只挡「派出」。
	if n := m.count("GET", "/v2/activity/growth/buddy/quota"); n != 1 {
		t.Fatalf("名额用完仍应查能量配额，实际 %d", n)
	}
	if n := m.count("POST", "/v2/activity/growth/buddy/travel/depart"); n != 0 {
		t.Fatalf("名额用完不应派出，实际 %d", n)
	}
}

func TestGrowthTravelUnknownStateIsHardFailure(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "weird"})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("未知旅行状态应记为硬失败")
	}
	if n := m.count("POST", "/v2/activity/growth/buddy/travel/depart"); n != 0 {
		t.Fatalf("状态未知不应派出，实际 %d", n)
	}
}

/* ================================================================== */
/* 任务                                                                */
/* ================================================================== */

func TestGrowthTasksBatchAndClaim(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	tasks := make([]any, 0, 27)
	for i := 0; i < 25; i++ {
		tasks = append(tasks, map[string]any{
			"task_code":     "task" + string(rune('A'+i)),
			"title":         "任务",
			"accept_status": "not_accepted",
		})
	}
	// 再放两个已完成任务
	tasks = append(tasks,
		map[string]any{"task_code": "done1", "title": "已完成1", "accept_status": "completed"},
		map[string]any{"task_code": "done2", "title": "已完成2", "accept_status": "not_accepted",
			"progress": map[string]any{"target": 3, "current": 3}},
	)

	m.on("GET", "/v2/activity/growth/tasks", func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.Header.Get("X-Client-Platform") == "miniprogram" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		growthJSON(w, map[string]any{"tasks": tasks})
	})
	var batches []int
	m.on("POST", "/v2/activity/growth/tasks/accept", func(w http.ResponseWriter, _ *http.Request, body string) {
		var payload struct {
			TaskCodes []string `json:"task_codes"`
		}
		_ = json.Unmarshal([]byte(body), &payload)
		batches = append(batches, len(payload.TaskCodes))
		growthJSON(w, map[string]any{"results": []any{}})
	})
	m.on("POST", "/v2/activity/growth/tasks/done1/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit": 10})
	})
	m.on("POST", "/v2/activity/growth/tasks/done2/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit": 20})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	// 26 个待接单（25 个新任务 + done2 进度已达标但尚未接单）→ 20 + 6。
	if len(batches) != 2 || batches[0] != 20 || batches[1] != 6 {
		t.Fatalf("接单批次应为 [20 6]，实际 %v", batches)
	}
	if n := m.count("POST", "/v2/activity/growth/tasks/done1/claim"); n != 1 {
		t.Fatalf("done1 应领取 1 次，实际 %d", n)
	}
	if n := m.count("POST", "/v2/activity/growth/tasks/done2/claim"); n != 1 {
		t.Fatalf("done2 应领取 1 次，实际 %d", n)
	}
	if res.Credit != 30 {
		t.Fatalf("应累计 30 积分，实际 %v", res.Credit)
	}
	if res.Hard != 0 {
		t.Fatalf("小程序 403 不应算失败: %+v", res)
	}
}

func TestGrowthTasksSkipLockedAndClaimed(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"tasks": []any{
			map[string]any{"task_code": "locked1", "locked": true, "accept_status": "not_accepted"},
			map[string]any{"task_code": "claimed1", "claimed": true, "accept_status": "completed"},
			map[string]any{"task_code": "claimed2", "accept_status": "claimed"},
		}})
	})
	m.on("POST", "/v2/activity/growth/tasks/accept", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("锁定/已领任务不应接单")
		growthJSON(w, map[string]any{})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/v2/activity/growth/tasks/accept"); n != 0 {
		t.Fatalf("不应接单，实际 %d", n)
	}
	if n := m.count("POST", "/v2/activity/growth/tasks/claimed1/claim"); n != 0 {
		t.Fatalf("不应重复领取，实际 %d", n)
	}
}

func TestGrowthLevelTasksMissingIsSilent(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard != 0 {
		t.Fatalf("等级任务 404 不应算失败: %+v", res)
	}
}

/* ================================================================== */
/* 礼包 / 补偿                                                          */
/* ================================================================== */

func TestGrowthGiftInactiveOrClaimedSkipsClaim(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("POST", "/billing/meter/check-gift-claimed", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"active": true, "claimed": true, "credit_num": 100})
	})
	m.on("POST", "/billing/meter/compensation-status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"active": false, "credit_num": 0})
	})
	m.on("POST", "/billing/meter/claim-gift", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("已领的礼包不应再次领取")
	})
	m.on("POST", "/billing/meter/claim-compensation", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("未激活的补偿不应领取")
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
}

func TestGrowthGiftClaimed(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("POST", "/billing/meter/check-gift-claimed", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"active": true, "claimed": false, "credit_num": 30})
	})
	m.on("POST", "/billing/meter/claim-gift", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit": 30})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/billing/meter/claim-gift"); n != 1 {
		t.Fatalf("礼包应领取 1 次，实际 %d", n)
	}
	if res.Credit != 30 {
		t.Fatalf("应累计 30 积分，实际 %v", res.Credit)
	}
}

/* ================================================================== */
/* 活动页                                                              */
/* ================================================================== */

func TestGrowthActivityClaim(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/workbuddy/banner", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"activity_id": "camp1",
			"action":      map[string]any{"url": "https://x.test/a?activity_code=camp1"},
		})
	})
	m.on("GET", "/portal/activity/tasks", func(w http.ResponseWriter, r *http.Request, _ string) {
		// 除 camp1 外的活动码（含内置默认码）返回空任务，避免重复领同一 task_code。
		if !strings.Contains(r.URL.RawQuery, "activity_code=camp1") {
			growthJSON(w, map[string]any{"tasks": []any{}, "progress": []any{}})
			return
		}
		growthJSON(w, map[string]any{
			"tasks": []any{
				map[string]any{"task_code": "t1", "title": "活动任务", "target_count": 1, "reward_credit": 20},
				map[string]any{"task_code": "t2", "title": "已领任务", "target_count": 1},
				map[string]any{"task_code": "t3", "title": "未完成", "target_count": 5},
			},
			"progress": []any{
				map[string]any{"task_code": "t1", "progress": 1},
				map[string]any{"task_code": "t2", "progress": 1, "claimed_at": "2026-12-01T10:00:00Z"},
				map[string]any{"task_code": "t3", "progress": 1},
			},
		})
	})
	m.on("POST", "/portal/activity/tasks/t1/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit": 20})
	})
	m.on("POST", "/portal/activity/tasks/t2/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("已领任务不应再次领取")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/portal/activity/tasks/t1/claim"); n != 1 {
		t.Fatalf("t1 应领取 1 次，实际 %d", n)
	}
	call, _ := m.last("POST", "/portal/activity/tasks/t1/claim")
	if !strings.Contains(call.Query, "activity_code=camp1") {
		t.Fatalf("领奖未带 activity_code: %q", call.Query)
	}
	if res.Credit != 20 {
		t.Fatalf("应累计 20 积分，实际 %v", res.Credit)
	}
}

/* ================================================================== */
/* 补登                                                                */
/* ================================================================== */

func TestGrowthMakeupOffDoesNotTouchHeatmap(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("GET", "/v2/activity/growth/heatmap"); n != 0 {
		t.Fatalf("补登关闭时不应查日历，实际 %d", n)
	}
	if n := m.count("GET", "/v2/activity/growth/streak"); n != 1 {
		t.Fatalf("streak 只应由展示步骤调用 1 次，实际 %d", n)
	}
}

func TestGrowthMakeupNoCardsSkipsHeatmap(t *testing.T) {
	app := growthTestApp(t)
	app.cfg.GrowthMakeup = true
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"streak": map[string]any{"days": 5}, "makeup_cards": 0})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("GET", "/v2/activity/growth/heatmap"); n != 0 {
		t.Fatalf("没有补登卡不应查日历，实际 %d", n)
	}
}

func TestGrowthMakeupCandidates(t *testing.T) {
	streak := map[string]any{
		"launch_date": "2026-11-01",
		"streak":      map[string]any{"makeup_dates": []any{"2026-12-01"}},
	}
	heat := map[string]any{
		"today": map[string]any{"date": "2026-12-03"},
		"cells": []any{
			map[string]any{"date": "2026-12-01", "score": 0},
			map[string]any{"date": "2026-12-02", "score": 0},
			map[string]any{"date": "2026-11-30", "score": 0}, // 上月，排除
			map[string]any{"date": "2026-12-03", "score": 0}, // 今天，排除
			map[string]any{"date": "2026-11-29", "score": 3}, // 有活跃，排除
		},
	}
	got, err := growthMakeupCandidates(streak, heat)
	if err != nil {
		t.Fatalf("计算候选失败: %v", err)
	}
	want := []string{"2026-12-02"} // 12-01 已补登、11-30 是上月
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("候选应为 %v，实际 %v", want, got)
	}
}

func TestGrowthMakeupNotNeededIsNotFailure(t *testing.T) {
	app := growthTestApp(t)
	app.cfg.GrowthMakeup = true
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"streak":       map[string]any{"days": 3, "makeup_dates": []any{}},
			"launch_date":  "2026-11-01",
			"makeup_cards": map[string]any{"balance": 1},
		})
	})
	m.on("GET", "/v2/activity/growth/heatmap", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"today": map[string]any{"date": "2026-12-03"},
			"cells": []any{
				map[string]any{"date": "2026-12-02", "score": 0},
			},
		})
	})
	m.on("POST", "/v2/activity/growth/makeup-cards/use", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthErr(w, http.StatusBadRequest, "date is not broken, no makeup needed")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard != 0 {
		t.Fatalf("日期无需补登不应算失败: %+v", res)
	}
	if !strings.Contains(res.Msg, "无需") {
		t.Fatalf("摘要应说明无需补登: %s", res.Msg)
	}
}

func TestGrowthMakeupInvalidCalendarIsHardFailure(t *testing.T) {
	app := growthTestApp(t)
	app.cfg.GrowthMakeup = true
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"streak":       map[string]any{"days": 3},
			"launch_date":  "2026-11-01",
			"makeup_cards": 2,
		})
	})
	m.on("GET", "/v2/activity/growth/heatmap", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"cells": []any{}}) // 缺 today
	})
	m.on("POST", "/v2/activity/growth/makeup-cards/use", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("日历异常时绝不能消耗补登卡")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("日历结构异常应记为硬失败")
	}
}

/* ================================================================== */
/* 兑换 / 抽奖 / Buddy                                                 */
/* ================================================================== */

func TestGrowthRedeemTierAndToken(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/redeem/summary", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"starter_status":   "available",
			"advanced_status":  "locked",
			"legendary_status": "claimed",
		})
	})
	m.on("POST", "/v2/activity/growth/redeem", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"credit_granted": 100})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/v2/activity/growth/redeem"); n != 1 {
		t.Fatalf("应只兑换 1 档，实际 %d", n)
	}
	call, _ := m.last("POST", "/v2/activity/growth/redeem")
	var payload map[string]any
	_ = json.Unmarshal([]byte(call.Body), &payload)
	if payload["tier"] != "7d" {
		t.Fatalf("tier 应为 7d，实际 %v", payload["tier"])
	}
	token, _ := payload["client_token"].(string)
	if !strings.HasPrefix(token, "u-") || len(token) < 10 {
		t.Fatalf("client_token 格式不对: %q", token)
	}
	if res.Credit != 100 {
		t.Fatalf("应累计 100 积分，实际 %v", res.Credit)
	}
}

func TestGrowthRedeemLocked403DoesNotAbort(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/redeem/summary", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"starter_status": "available", "advanced_status": "available"})
	})
	var calls int
	m.on("POST", "/v2/activity/growth/redeem", func(w http.ResponseWriter, _ *http.Request, _ string) {
		calls++
		if calls == 1 {
			growthErr(w, http.StatusForbidden, "连登天数不足")
			return
		}
		growthJSON(w, map[string]any{"credit_granted": 50})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if calls != 2 {
		t.Fatalf("两档都应尝试，实际 %d", calls)
	}
	if res.Hard != 0 {
		t.Fatalf("天数不足不应算失败: %+v", res)
	}
	if n := m.count("GET", "/v2/activity/growth/energy"); n == 0 {
		t.Fatal("403 后不应终止整轮（展示步骤仍应执行）")
	}
}

func TestGrowthLotteryDrawOnce(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/lottery/chances", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"balance": 3})
	})
	m.on("POST", "/v2/activity/growth/lottery/draw", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"prize_name": "冰箱贴", "need_address": true})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/v2/activity/growth/lottery/draw"); n != 1 {
		t.Fatalf("一轮只应抽 1 次，实际 %d", n)
	}
	if !strings.Contains(res.Msg, "收件信息") {
		t.Fatalf("实物奖应提示填地址: %s", res.Msg)
	}
}

func TestGrowthLotteryNoChanceSkipsDraw(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/lottery/chances", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"balance": 0})
	})
	m.on("POST", "/v2/activity/growth/lottery/draw", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("没有机会不应抽奖")
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
}

func TestGrowthBuddyOpenCount(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 2, "max_open_count": 3})
	})
	m.on("POST", "/v2/activity/growth/buddy/open", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"name": "小Buddy"})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": "loc-1"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "杭州"}, "duration_hours": 4})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	call, _ := m.last("POST", "/v2/activity/growth/buddy/open")
	var payload map[string]any
	_ = json.Unmarshal([]byte(call.Body), &payload)
	if payload["count"] != float64(2) {
		t.Fatalf("count 应为 2，实际 %v", payload["count"])
	}
}

// 线上缺陷回归：上游的 location_id / record_id 是数字，
// 早期实现用 asString 强转，序列化成 "42" 后被服务端按类型校验拒绝（400 invalid request）。
func TestGrowthDepartSendsNumericLocationID(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": 42, "name": "杭州"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "杭州"}, "duration_hours": 4})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	call, ok := m.last("POST", "/v2/activity/growth/buddy/travel/depart")
	if !ok {
		t.Fatal("depart 未调用")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(call.Body), &payload); err != nil {
		t.Fatalf("请求体解析失败: %v（%s）", err, call.Body)
	}
	num, isNum := payload["location_id"].(float64)
	if !isNum {
		t.Fatalf("location_id 应为数字，实际 %T（%s）", payload["location_id"], call.Body)
	}
	if num != 42 {
		t.Fatalf("location_id 应为 42，实际 %v", num)
	}
}

func TestGrowthClaimSendsNumericRecordID(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "arrived", "record_id": 88})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"reward_credit": 30})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": 42}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "杭州"}, "duration_hours": 4})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	call, ok := m.last("POST", "/v2/activity/growth/buddy/travel/claim")
	if !ok {
		t.Fatal("claim 未调用")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(call.Body), &payload); err != nil {
		t.Fatalf("请求体解析失败: %v", err)
	}
	num, isNum := payload["record_id"].(float64)
	if !isNum || num != 88 {
		t.Fatalf("record_id 应为数字 88，实际 %T %v（%s）", payload["record_id"], payload["record_id"], call.Body)
	}
}

// 线上缺陷回归：上游 duration_hours 返回 0（占位），Python 的 `or` 会继续 fallback，
// 早期 Go 实现把 "0" 当有效值，界面显示「0 小时后回」。
func TestGrowthDurationText(t *testing.T) {
	cases := []struct {
		name string
		vals []any
		want string
	}{
		{"顶层0回退到地点", []any{json.Number("0"), json.Number("4")}, "4"},
		{"全部为0", []any{json.Number("0"), json.Number("0")}, "?"},
		{"字符串时长", []any{"6"}, "6"},
		{"空值跳过", []any{nil, ""}, "?"},
		{"小数", []any{json.Number("2.5")}, "2.5"},
	}
	for _, c := range cases {
		if got := growthDurationText(c.vals...); got != c.want {
			t.Fatalf("%s: 期望 %q，实际 %q", c.name, c.want, got)
		}
	}
}

func TestGrowthEtaHours(t *testing.T) {
	if got := growthEtaHours(float64(1700000000+14400), float64(1700000000)); got == nil || got.(float64) != 4 {
		t.Fatalf("秒级时间戳应算出 4 小时，实际 %v", got)
	}
	if got := growthEtaHours(float64(1700000000000+14400000), float64(1700000000000)); got == nil || got.(float64) != 4 {
		t.Fatalf("毫秒级时间戳应算出 4 小时，实际 %v", got)
	}
	if got := growthEtaHours(nil, nil); got != nil {
		t.Fatalf("缺字段应返回 nil，实际 %v", got)
	}
}

func TestGrowthDepartDurationFallback(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": 5, "name": "异人之下"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"duration_hours": 0, // 上游占位值，应被跳过
			"location":       map[string]any{"name": "异人之下", "duration_hours": 3},
		})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if !strings.Contains(res.Msg, "3 小时后回") {
		t.Fatalf("应回退到地点时长 3 小时，实际: %s", res.Msg)
	}
	if strings.Contains(res.Msg, "0 小时后回") {
		t.Fatalf("不应显示 0 小时后回: %s", res.Msg)
	}
}

func TestGrowthDepartNoDurationOmitsSuffix(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": 5}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "异人之下"}})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if !strings.Contains(res.Msg, "派 Buddy 去异人之下") {
		t.Fatalf("应显示目的地: %s", res.Msg)
	}
	if strings.Contains(res.Msg, "小时后回") {
		t.Fatalf("缺时长时不应拼接小时数: %s", res.Msg)
	}
}

func TestGrowthDepartNoBuddyIsNotFailure(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 0})
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": "loc-1"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthErr(w, http.StatusForbidden, "no active buddy")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard != 0 {
		t.Fatalf("未领养 Buddy 不应算失败: %+v", res)
	}
}

/* ================================================================== */
/* 失败、重试与隔离                                                     */
/* ================================================================== */

func TestGrowthWriteNotRetried(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"tasks": []any{
			map[string]any{"task_code": "t1", "accept_status": "not_accepted"},
		}})
	})
	m.on("POST", "/v2/activity/growth/tasks/accept", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/v2/activity/growth/tasks/accept"); n != 1 {
		t.Fatalf("写操作绝不能重试，实际调用 %d 次", n)
	}
	if res.Hard == 0 {
		t.Fatal("500 应记为硬失败")
	}
}

func TestGrowthAuthAbortStopsRest(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthErr(w, http.StatusUnauthorized, "unauthorized")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("401 应记为失败")
	}
	if n := m.count("GET", "/v2/activity/growth/tasks"); n != 0 {
		t.Fatalf("认证失败后不应继续，实际调用了任务列表 %d 次", n)
	}
	if n := m.count("GET", "/v2/activity/growth/redeem/summary"); n != 0 {
		t.Fatalf("认证失败后不应继续，实际调用了兑换 %d 次", n)
	}
}

func TestGrowthFailureDoesNotAffectSignin(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	res := app.wbSigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("签到结果不应被成长中心影响，实际 %s", res.State)
	}
	if acct.LastOkDate != todayOf(app) {
		t.Fatalf("签到成功日期被污染: %q", acct.LastOkDate)
	}
	if acct.LastMsg != "+100 积分" {
		t.Fatalf("签到文案被污染: %q", acct.LastMsg)
	}
	if acct.GrowthOK {
		t.Fatal("成长中心失败时 GrowthOK 应为 false")
	}
}

func TestGrowthServerErrorRetriesNextRun(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.LastOkDate = todayOf(app)
	acct.LastState = "checked"
	acct.GrowthDate = todayOf(app)
	acct.GrowthOK = false
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)

	app.wbSigninOne(context.Background(), acct, false)
	if n := m.count("GET", "/v2/activity/growth/buddy/travel/status"); n != 1 {
		t.Fatalf("失败后同日应允许重试，实际 %d", n)
	}
}

func TestGrowthBudgetExhausted(t *testing.T) {
	g := &growthRun{token: "WAT", uid: "U1", deadline: time.Now().Add(-time.Second)}
	res := g.get(context.Background(), "/v2/activity/growth/buddy/travel/status", false)
	if res.Err != errGrowthBudget {
		t.Fatalf("预算耗尽应返回 errGrowthBudget，实际 %v", res.Err)
	}
}

func TestGrowthClientTokenFormat(t *testing.T) {
	tok := growthClientToken()
	if !strings.HasPrefix(tok, "u-") {
		t.Fatalf("前缀应为 u-: %q", tok)
	}
	parts := strings.Split(strings.TrimPrefix(tok, "u-"), "-")
	if len(parts) != 5 {
		t.Fatalf("UUID 应为 5 段，实际 %d 段: %q", len(parts), tok)
	}
	if growthClientToken() == tok {
		t.Fatal("client_token 不应重复")
	}
}

func TestWBDescribeAppendsGrowthMsg(t *testing.T) {
	p := &wbPlatform{}
	acct := growthTestAccount()
	acct.LastState = "checked"
	acct.LastMsg = "+100 积分"
	acct.GrowthMsg = "领旅行礼物 +50 积分"
	tag, tone, msg := p.Describe(acct, viewCtx{SignedToday: true, RanToday: true})
	if tag != "已签" || tone != "ok" {
		t.Fatalf("标签/色调被改变: %s %s", tag, tone)
	}
	if !strings.Contains(msg, "+100 积分") || !strings.Contains(msg, "成长中心") {
		t.Fatalf("摘要应同时包含签到与成长中心: %q", msg)
	}
}

func TestGrowthConfigParsing(t *testing.T) {
	// loadConfig 会创建数据目录并生成密钥，必须指向临时目录，绝不能碰默认 /data。
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("CRON_SCHEDULE", "off")
	t.Setenv("DUMATE_KEEPALIVE_SLOTS", "off")
	t.Setenv("LOG_FILE", "off")
	t.Setenv("WB_GROWTH_ENABLED", "on")
	t.Setenv("WB_GROWTH_MAKEUP", "off")
	t.Setenv("WB_GROWTH_BUDGET_SECONDS", "90")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("配置加载失败: %v", err)
	}
	if !cfg.GrowthEnabled {
		t.Fatal("WB_GROWTH_ENABLED=on 应开启")
	}
	if cfg.GrowthMakeup {
		t.Fatal("WB_GROWTH_MAKEUP=off 应关闭")
	}
	if cfg.GrowthBudgetSec != 90 {
		t.Fatalf("预算应为 90，实际 %d", cfg.GrowthBudgetSec)
	}

	t.Setenv("WB_GROWTH_BUDGET_SECONDS", "5")
	if _, err := loadConfig(); err == nil {
		t.Fatal("非法预算应报错")
	}
}

/* ================================================================== */
/* 不干扰既有功能：开关关闭时的请求集合与旧密文兼容性                    */
/* ================================================================== */

func TestGrowthOffKeepsSigninRequestSet(t *testing.T) {
	app := newTestApp(t) // GrowthEnabled=false
	acct := growthTestAccount()
	m := newGrowthMock(t)
	signinRoutes(m)

	res := app.wbSigninOne(context.Background(), acct, false)
	if res.State != "checked" {
		t.Fatalf("签到应为 checked，实际 %s", res.State)
	}
	want := []string{
		"POST /v2/plugin/auth/token/refresh",
		"POST /v2/billing/meter/daily-checkin",
		"POST /v2/billing/meter/checkin-activity-status",
	}
	got := m.paths()
	if len(got) != len(want) {
		t.Fatalf("关闭成长中心时请求集合应与 v1.0.8 完全一致，期望 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个请求不对，期望 %v，实际 %v", i, want, got)
		}
	}
}

func TestLegacyAccountRecordStillOpens(t *testing.T) {
	master := randomBytes(32)
	const info = "wb-signin/v1/account"
	// v1.0.8 之前的记录只有这些字段，没有任何 Growth*/UID 键。
	legacy := map[string]any{
		"id":           "w-legacy",
		"label":        "老账号",
		"refreshToken": "RT-OLD",
		"lastState":    "checked",
		"lastOkDate":   "2026-12-01",
		"totalSigned":  3,
	}
	sealed, err := sealRecord(master, info, legacy)
	if err != nil {
		t.Fatalf("旧记录加密失败: %v", err)
	}
	var acct Account
	if err := openRecord(master, info, sealed, &acct); err != nil {
		t.Fatalf("旧记录解密失败（兼容性被破坏）: %v", err)
	}
	if acct.ID != "w-legacy" || acct.RefreshToken != "RT-OLD" {
		t.Fatalf("旧字段读取不对: %+v", acct)
	}
	if acct.UID != "" || acct.GrowthOK || acct.GrowthDate != "" {
		t.Fatalf("新增字段应为零值: %+v", acct)
	}
}

/* ================================================================== */
/* 审查修复回归（2026-12-03）                                          */
/* ================================================================== */

// UID 取到后必须落库复用：首轮查一次 /v2/accounts，之后（含同日补跑）不再查。
func TestGrowthUIDPersistedAndReused(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.UID = ""
	if err := app.wbAppend(acct); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)
	m.on("GET", "/v2/accounts", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"accounts": []any{
			map[string]any{"userId": "U9", "nickname": "测试昵称"},
		}})
	})

	app.wbSigninOne(context.Background(), acct, false)
	if acct.UID != "U9" {
		t.Fatalf("UID 应写回账号: %q", acct.UID)
	}
	stored, err := app.storeOf("wb").Get(acct.ID)
	if err != nil || stored == nil || stored.UID != "U9" {
		t.Fatalf("UID 未持久化: %+v (err=%v)", stored, err)
	}

	// 同日成长中心失败 → 补跑路径：uid 已落库，绝不能再查 /v2/accounts
	acct.GrowthOK = false
	app.wbSigninOne(context.Background(), acct, false)
	if n := m.count("GET", "/v2/accounts"); n != 1 {
		t.Fatalf("/v2/accounts 只应在首轮查 1 次，实际 %d", n)
	}
}

// 轮换后的 refreshToken 必须在成长中心执行「之前」就已落盘：
// 成长中心可能跑几分钟，期间进程崩溃也不能断令牌链。
func TestWBRotatedTokenPersistedBeforeGrowth(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	if err := app.wbAppend(acct); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)
	var rtDuringGrowth string
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		if stored, err := app.storeOf("wb").Get(acct.ID); err == nil && stored != nil {
			rtDuringGrowth = stored.RefreshToken
		}
		growthJSON(w, map[string]any{"state": "traveling"})
	})

	app.wbSigninOne(context.Background(), acct, false)
	if rtDuringGrowth != "WRT-NEW" {
		t.Fatalf("成长中心执行期间磁盘上仍是旧 refreshToken: %q", rtDuringGrowth)
	}
}

func TestWBCatchUpPersistsTokenBeforeGrowth(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	acct.LastOkDate = todayOf(app)
	acct.LastState = "checked"
	acct.GrowthDate = todayOf(app)
	acct.GrowthOK = false
	if err := app.wbAppend(acct); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	m := newGrowthMock(t)
	signinRoutes(m)
	growthBaseRoutes(m)
	var rtDuringGrowth string
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		if stored, err := app.storeOf("wb").Get(acct.ID); err == nil && stored != nil {
			rtDuringGrowth = stored.RefreshToken
		}
		growthJSON(w, map[string]any{"state": "traveling"})
	})

	app.wbSigninOne(context.Background(), acct, false)
	if rtDuringGrowth != "WRT-NEW" {
		t.Fatalf("补跑期间磁盘上仍是旧 refreshToken: %q", rtDuringGrowth)
	}
}

// 网关返回 401/403 + 非 JSON body（登录页 HTML）时也必须终止本轮，
// 不能拿失效 token 打完整轮剩余端点。
func TestGrowthAuthAbortOnNonJSONAuthError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		app := growthTestApp(t)
		acct := growthTestAccount()
		m := newGrowthMock(t)
		growthBaseRoutes(m)
		m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("<html>please login</html>"))
		})

		res := app.runWBGrowth(context.Background(), acct, "WAT")
		if res.Hard == 0 {
			t.Fatalf("HTTP %d 应记为失败", status)
		}
		if n := m.count("GET", "/v2/activity/growth/tasks"); n != 0 {
			t.Fatalf("HTTP %d 后不应继续请求任务列表，实际 %d", status, n)
		}
		if n := m.count("GET", "/v2/activity/growth/redeem/summary"); n != 0 {
			t.Fatalf("HTTP %d 后不应继续请求兑换，实际 %d", status, n)
		}
	}
}

// 等级任务领奖失败不能静默吞噬：5xx 计硬失败（当天可重试），401 终止本轮。
func TestGrowthLevelTaskClaimFailure(t *testing.T) {
	t.Run("500计硬失败", func(t *testing.T) {
		app := growthTestApp(t)
		acct := growthTestAccount()
		m := newGrowthMock(t)
		growthBaseRoutes(m)
		m.on("GET", "/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
			growthJSON(w, map[string]any{"tasks": []any{
				map[string]any{"code": "lv1", "status": "completed", "title": "等级任务"},
			}})
		})
		m.on("POST", "/activity/growth/tasks/lv1/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		res := app.runWBGrowth(context.Background(), acct, "WAT")
		if res.Hard == 0 {
			t.Fatal("等级任务领奖 500 应计硬失败")
		}
		if n := m.count("POST", "/activity/growth/tasks/lv1/claim"); n != 1 {
			t.Fatalf("写操作不得重试，实际 %d", n)
		}
	})
	t.Run("401终止本轮", func(t *testing.T) {
		app := growthTestApp(t)
		acct := growthTestAccount()
		m := newGrowthMock(t)
		growthBaseRoutes(m)
		m.on("GET", "/activity/growth/tasks", func(w http.ResponseWriter, _ *http.Request, _ string) {
			growthJSON(w, map[string]any{"tasks": []any{
				map[string]any{"code": "lv1", "status": "completed"},
			}})
		})
		m.on("POST", "/activity/growth/tasks/lv1/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
			growthErr(w, http.StatusUnauthorized, "unauthorized")
		})

		app.runWBGrowth(context.Background(), acct, "WAT")
		if n := m.count("GET", "/v2/activity/growth/redeem/summary"); n != 0 {
			t.Fatalf("领奖 401 后应终止本轮，实际仍请求兑换 %d 次", n)
		}
	})
}

// 活动页领奖 5xx 同样计硬失败，不能静默跳过。
func TestGrowthActivityClaimFailureCounts(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/workbuddy/banner", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"activity_id": "camp1"})
	})
	m.on("GET", "/portal/activity/tasks", func(w http.ResponseWriter, r *http.Request, _ string) {
		if !strings.Contains(r.URL.RawQuery, "activity_code=camp1") {
			growthJSON(w, map[string]any{"tasks": []any{}, "progress": []any{}})
			return
		}
		growthJSON(w, map[string]any{
			"tasks":    []any{map[string]any{"task_code": "t1", "title": "活动任务", "target_count": 1}},
			"progress": []any{map[string]any{"task_code": "t1", "progress": 1}},
		})
	})
	m.on("POST", "/portal/activity/tasks/t1/claim", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("活动领奖 500 应计硬失败")
	}
	if n := m.count("POST", "/portal/activity/tasks/t1/claim"); n != 1 {
		t.Fatalf("写操作不得重试，实际 %d", n)
	}
}

// 服务端明确 max_open_count=0 时尊重配额，不发注定失败的开盒请求。
func TestGrowthBuddyOpenZeroMaxSkips(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/buddy/travel/status", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"state": "idle"})
	})
	m.on("GET", "/v2/activity/growth/buddy/quota", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"affordable": 2, "max_open_count": 0})
	})
	m.on("POST", "/v2/activity/growth/buddy/open", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("配额为 0 时不应开盒")
	})
	m.on("GET", "/v2/activity/growth/buddy/travel/config", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"locations": []any{map[string]any{"id": "loc-1"}}})
	})
	m.on("POST", "/v2/activity/growth/buddy/travel/depart", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"location": map[string]any{"name": "杭州"}, "duration_hours": 4})
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard != 0 {
		t.Fatalf("配额为 0 跳过不应算失败: %+v", res)
	}
	if n := m.count("POST", "/v2/activity/growth/buddy/open"); n != 0 {
		t.Fatalf("不应开盒，实际 %d", n)
	}
}

// 礼包状态查询 5xx 也是硬失败（设计 §8），不能静默漏掉可领的礼包。
func TestGrowthGiftStatusServerErrorCounts(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("POST", "/billing/meter/check-gift-claimed", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard == 0 {
		t.Fatal("礼包状态查询 500 应计硬失败")
	}
}

// 本轮无成长收益时清掉旧的 GrowthCredit，避免控制台展示上一轮数据。
func TestGrowthCreditClearedWhenZero(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	old := 50.0
	acct.GrowthCredit = &old
	m := newGrowthMock(t)
	growthBaseRoutes(m)

	app.wbGrowOne(context.Background(), acct, "WAT", todayOf(app))
	if acct.GrowthCredit != nil {
		t.Fatalf("无收益时应清零，实际 %v", *acct.GrowthCredit)
	}
	if !acct.GrowthOK {
		t.Fatal("干净跑完应为成功")
	}
}

// 补登开启但未用卡时，streak 只查一次（补登步骤的结果给展示步骤复用）。
func TestGrowthMakeupReusesStreakForDisplay(t *testing.T) {
	app := growthTestApp(t)
	app.cfg.GrowthMakeup = true
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"streak":       map[string]any{"days": 5},
			"launch_date":  "2026-11-01",
			"makeup_cards": 1,
		})
	})
	m.on("GET", "/v2/activity/growth/heatmap", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"today": map[string]any{"date": "2026-12-03"},
			"cells": []any{map[string]any{"date": "2026-12-02", "score": 3}},
		})
	})
	m.on("POST", "/v2/activity/growth/makeup-cards/use", func(w http.ResponseWriter, _ *http.Request, _ string) {
		t.Error("没有断点不应使用补登卡")
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("GET", "/v2/activity/growth/streak"); n != 1 {
		t.Fatalf("未用卡时 streak 只应查 1 次，实际 %d", n)
	}
}

// 补登成功后连登天数已变化：展示步骤必须重查 streak。
func TestGrowthMakeupSuccessRequeriesStreak(t *testing.T) {
	app := growthTestApp(t)
	app.cfg.GrowthMakeup = true
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/streak", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"streak":       map[string]any{"days": 5},
			"launch_date":  "2026-11-01",
			"makeup_cards": 1,
		})
	})
	m.on("GET", "/v2/activity/growth/heatmap", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{
			"today": map[string]any{"date": "2026-12-03"},
			"cells": []any{map[string]any{"date": "2026-12-02", "score": 0}},
		})
	})
	m.on("POST", "/v2/activity/growth/makeup-cards/use", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{})
	})

	app.runWBGrowth(context.Background(), acct, "WAT")
	if n := m.count("POST", "/v2/activity/growth/makeup-cards/use"); n != 1 {
		t.Fatalf("应补登 1 次，实际 %d", n)
	}
	if n := m.count("GET", "/v2/activity/growth/streak"); n != 2 {
		t.Fatalf("补登成功后展示步骤应重查 streak（共 2 次），实际 %d", n)
	}
}

// 403 文案白名单放宽到「不足」：积分不足等业务态不应当成认证失败终止整轮。
func TestGrowthRedeem403InsufficientVariantNotAuth(t *testing.T) {
	app := growthTestApp(t)
	acct := growthTestAccount()
	m := newGrowthMock(t)
	growthBaseRoutes(m)
	m.on("GET", "/v2/activity/growth/redeem/summary", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthJSON(w, map[string]any{"starter_status": "available"})
	})
	m.on("POST", "/v2/activity/growth/redeem", func(w http.ResponseWriter, _ *http.Request, _ string) {
		growthErr(w, http.StatusForbidden, "积分不足")
	})

	res := app.runWBGrowth(context.Background(), acct, "WAT")
	if res.Hard != 0 {
		t.Fatalf("业务态 403 不应算失败: %+v", res)
	}
	if n := m.count("GET", "/v2/activity/growth/energy"); n == 0 {
		t.Fatal("业务态 403 后不应终止整轮")
	}
}

// 失败描述带上业务 code，灰度期用于确认信封语义。
func TestGrowthDescribeIncludesBizCode(t *testing.T) {
	r := growthResp{Code: 200, Body: map[string]any{"code": float64(40100), "msg": "token expired"}}
	if d := r.describe(); !strings.Contains(d, "code=40100") || !strings.Contains(d, "token expired") {
		t.Fatalf("描述应含业务 code 与 msg: %s", d)
	}
}
