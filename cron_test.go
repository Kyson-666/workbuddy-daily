package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/* ================================================================== */
/* 审查修复回归（2026-12-03）：调度互斥 / panic 隔离 / 日志脱敏 / KV     */
/* ================================================================== */

// 手动触发与定时任务共用运行锁：已有任务在跑时手动入口返回 409，释放后恢复。
func TestManualRunReturns409WhenBusy(t *testing.T) {
	app := newTestApp(t)
	mux := httptest.NewServer(app)
	defer mux.Close()

	if !app.waitRun(context.Background()) {
		t.Fatal("初始应能拿到运行锁")
	}

	post := func(path string) int {
		req, _ := http.NewRequest("POST", mux.URL+path, nil)
		req.Header.Set("X-Admin-Token", "test-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if st := post("/api/run-all"); st != http.StatusConflict {
		t.Fatalf("占用期间 /api/run-all 应 409，实际 %d", st)
	}
	if st := post("/wb/api/run"); st != http.StatusConflict {
		t.Fatalf("占用期间 /wb/api/run 应 409，实际 %d", st)
	}
	resp, err := http.Get(mux.URL + "/cron?key=test-token")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("占用期间 /cron 应 409，实际 %d", resp.StatusCode)
	}

	app.doneRun()
	if st := post("/api/run-all"); st != http.StatusOK {
		t.Fatalf("释放后 /api/run-all 应 200，实际 %d", st)
	}
}

// 定时槽位拿不到运行锁时排队等待（而不是跳过），释放后照常执行——
// 这是「08:05 保活跑太久也不会漏掉 08:10 签到」的保证。
func TestRunScheduledWaitsForRunLock(t *testing.T) {
	app := newTestApp(t)
	app.cfg.DuMateKeepaliveSlots = []string{"04:05"}
	if err := app.dumateAppend(dumateTestAccount()); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	p := &keepaliveProbe{}
	defer withProbe(t, p)()

	if !app.waitRun(context.Background()) {
		t.Fatal("初始应能拿到运行锁")
	}
	go app.runScheduled("04:05")

	time.Sleep(120 * time.Millisecond)
	if got := atomic.LoadInt32(&p.infoGET); got != 0 {
		t.Fatalf("锁被占用时不应执行，实际已发 %d 次请求", got)
	}
	app.doneRun()

	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&p.infoGET) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&p.infoGET); got != 1 {
		t.Fatalf("释放锁后应恰好执行 1 次，实际 %d", got)
	}
}

// panicPlatform 用来验证单账号 panic 隔离。
type panicPlatform struct{}

func (p *panicPlatform) Key() string     { return "panic" }
func (p *panicPlatform) Label() string   { return "Panic" }
func (p *panicPlatform) Flow() LoginFlow { return FlowLink }
func (p *panicPlatform) Caps() Caps      { return Caps{} }
func (p *panicPlatform) Metrics() []Metric { return nil }
func (p *panicPlatform) Describe(*Account, viewCtx) (string, string, string) {
	return "今日未签", "idle", ""
}
func (p *panicPlatform) StartLogin(context.Context, *App) (LoginHandle, error) {
	return LoginHandle{}, nil
}
func (p *panicPlatform) PollLogin(context.Context, *App, string) (LoginPoll, error) {
	return LoginPoll{}, nil
}
func (p *panicPlatform) CompleteLogin(context.Context, *App, string, LoginInput) (*LoginOutcome, error) {
	return nil, nil
}
func (p *panicPlatform) Signin(context.Context, *App, *Account, bool) signinResult {
	panic("模拟内部异常")
}

// 单账号 panic 不能掀掉整轮：记为 error，其余账号照常。
func TestSigninSafeRecoversPanic(t *testing.T) {
	app := newTestApp(t)
	app.registerPlatform(&panicPlatform{})
	if err := app.storeOf("panic").Append(&Account{ID: "p1", Label: "炸号"}); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	if err := app.storeOf("panic").Append(&Account{ID: "p2", Label: "陪跑"}); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}

	sum := app.runPlatform(context.Background(), &panicPlatform{}, false)
	if sum.Accounts != 2 {
		t.Fatalf("两个账号都应跑到，实际 %d", sum.Accounts)
	}
	for _, r := range sum.Results {
		if r.State != "error" || !strings.Contains(r.Msg, "内部异常") {
			t.Fatalf("panic 应被隔离为 error: %+v", r)
		}
	}
}

// 成长中心当日统计：只数今天跑过的，GrowthOK 二分。
func TestWBGrowthDayStats(t *testing.T) {
	app := newTestApp(t)
	today := bjDay(time.Now().UnixMilli(), app.cfg.Loc)
	must := func(acct *Account) {
		if err := app.wbAppend(acct); err != nil {
			t.Fatalf("落盘失败: %v", err)
		}
	}
	must(&Account{ID: "w1", Label: "成功", RefreshToken: "rt", GrowthDate: today, GrowthOK: true})
	must(&Account{ID: "w2", Label: "失败", RefreshToken: "rt", GrowthDate: today, GrowthOK: false})
	must(&Account{ID: "w3", Label: "昨天", RefreshToken: "rt", GrowthDate: "2026-12-02", GrowthOK: true})
	must(&Account{ID: "w4", Label: "没跑", RefreshToken: "rt"})

	ok, fail := app.wbGrowthDayStats(today)
	if ok != 1 || fail != 1 {
		t.Fatalf("应为 成功1/失败1，实际 %d/%d", ok, fail)
	}
}

// 访问日志脱敏：token/key 走 URL query 时绝不能明文进日志。
func TestRedactRequestURI(t *testing.T) {
	cases := []struct{ in, secret string }{
		{"/cron?key=super-secret", "super-secret"},
		{"/api/ping?token=abc123&x=1", "abc123"},
		{"/wb/api/run?force=1&token=t0p", "t0p"},
	}
	for _, c := range cases {
		got := redactRequestURI(c.in)
		if strings.Contains(got, c.secret) {
			t.Fatalf("%q 脱敏后仍含口令: %q", c.in, got)
		}
	}
	if got := redactRequestURI("/trae/api/list"); got != "/trae/api/list" {
		t.Fatalf("无口令路径不应改动: %q", got)
	}
}

// KV 过期删除不得误删刚续期的记录（删除前持写锁重读校验）。
func TestKVExpiredDeleteKeepsRenewed(t *testing.T) {
	app := newTestApp(t)
	if err := app.kv.Put("sess:x", "old", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	// 过期后立刻续期：Get 应返回新值，而不是把新记录删掉
	if err := app.kv.Put("sess:x", "new", 0); err != nil {
		t.Fatal(err)
	}
	v, ok := app.kv.Get("sess:x")
	if !ok || v != "new" {
		t.Fatalf("续期后的记录应可读: ok=%v v=%q", ok, v)
	}
	// 真正过期且未续期的记录仍应被清掉
	if err := app.kv.Put("sess:y", "gone", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, ok := app.kv.Get("sess:y"); ok {
		t.Fatal("过期记录应不可读")
	}
}