package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

/* ================================================================== */
/* 模块三（可选）：WorkBuddy 成长中心自动领取                            */
/*                                                                    */
/* 设计约束：                                                          */
/*   1. 复用签到那一次 token/refresh 换来的 accessToken，不额外刷新；     */
/*   2. 只在 WB_GROWTH_ENABLED=on 时执行，默认关闭；                     */
/*   3. 任何失败都不修改签到的 LastState/LastMsg/LastOkDate；            */
/*   4. 查询可重试（网络/5xx），写操作绝不重试。                          */
/* ================================================================== */

const (
	wbGrowthUA             = "WorkBuddy"
	wbGrowthRequestTimeout = 15 * time.Second
	wbGrowthMaxAcceptBatch = 20
	wbGrowthMakeupPerRun   = 1
	wbGrowthCampaignCode   = "campaign_reporter_2026"
	wbGrowthLaunchDate     = "2026-06-17"
	wbGrowthDefaultBudget  = 120
)

var errGrowthBudget = errors.New("成长中心时间预算耗尽")

/* ------------------------------------------------------------------ */
/* 请求与响应                                                          */
/* ------------------------------------------------------------------ */

type growthResp struct {
	Code int
	Body map[string]any
	Err  error
}

func (r growthResp) ok() bool {
	if r.Err != nil || r.Body == nil {
		return false
	}
	if r.Code < 200 || r.Code >= 300 {
		return false
	}
	if code, has := asFloat(jget(r.Body, "code")); has && code != 0 {
		return false
	}
	return true
}

func (r growthResp) msg() string {
	if r.Body == nil {
		return ""
	}
	return strings.TrimSpace(asString(jget(r.Body, "msg")))
}

// authRejected 只把「非业务」的 401/403 视为认证/权限拒绝。
// 兑换未解锁（天数不足等「不足」类文案）与未领养 Buddy 是明确业务态，不能当认证失败终止整轮。
// 注意：先看 HTTP 状态再看 Err —— 网关返回 401/403 + 非 JSON body（登录页 HTML）时
// Err 非空但 Code 仍是 401/403，必须照样终止，不能拿失效 token 打完整轮。
func (r growthResp) authRejected() bool {
	if r.Code == http.StatusUnauthorized {
		return true
	}
	if r.Code == http.StatusForbidden {
		msg := strings.ToLower(r.msg())
		if strings.Contains(msg, "不足") || strings.Contains(msg, "no active buddy") {
			return false
		}
		return true
	}
	return false
}

func (r growthResp) hardFailure() bool {
	if r.Err != nil {
		return true
	}
	return r.Code >= 500 || r.Code == 0
}

func (r growthResp) noChance() bool {
	msg := strings.ToLower(r.msg())
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "insufficient") || strings.Contains(msg, "not enough") {
		return strings.Contains(msg, "chance") || strings.Contains(msg, "balance")
	}
	return strings.Contains(msg, "no chance")
}

func (r growthResp) makeupNotNeeded() bool {
	if r.Code != http.StatusBadRequest {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.msg()), "date is not broken, no makeup needed")
}

func (r growthResp) describe() string {
	if r.Err != nil {
		if r.Code > 0 {
			return fmt.Sprintf("HTTP %d：%s", r.Code, r.Err.Error())
		}
		return r.Err.Error()
	}
	msg := r.msg()
	// 带上业务 code：灰度期需要原始 code/msg 来确认信封语义（HTTP 200 + code≠0 的失败）
	biz := ""
	if code, has := asFloat(jget(r.Body, "code")); has && code != 0 {
		biz = " code=" + fmtNum(code)
	}
	if msg != "" {
		return fmt.Sprintf("HTTP %d%s（%s）", r.Code, biz, msg)
	}
	return fmt.Sprintf("HTTP %d%s", r.Code, biz)
}

func growthHeaders(token, uid string, mini bool) map[string]string {
	h := map[string]string{
		"Accept":        "application/json",
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + token,
		"User-Agent":    wbGrowthUA,
	}
	if uid != "" {
		h["X-User-Id"] = uid
	}
	if mini {
		h["X-Client-Platform"] = "miniprogram"
	}
	return h
}

// growthData 兼容 data / result / resp / response 四种信封。
func growthData(r growthResp) map[string]any {
	if r.Body == nil {
		return nil
	}
	for _, k := range []string{"data", "result", "resp", "response"} {
		if m := asMap(jget(r.Body, k)); m != nil {
			return m
		}
	}
	return r.Body
}

// growthDig 在信封内外各找一次，兼容 data 包裹与顶层直出两种形态。
func growthDig(r growthResp, key string) any {
	if v := jget(growthData(r), key); v != nil {
		return v
	}
	return jget(r.Body, key)
}

func growthFloat(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	return asFloat(v)
}

// growthIDValue 保留上游标识符的原始 JSON 类型。
// 上游对 location_id / record_id 不做字符串化：它们是数字时必须原样传数字，
// 强制转成字符串会序列化为 "123"，服务端按类型校验直接返回 400 invalid request。
func growthIDValue(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil, false
		}
		return s, true
	case json.Number:
		if strings.TrimSpace(x.String()) == "" {
			return nil, false
		}
		return x, true
	default:
		if f, ok := asFloat(v); ok {
			return f, true
		}
		return nil, false
	}
}

// growthDurationText 对齐上游 Python 的 `a or b or "?"` 语义：
// 上游 duration_hours 可能返回 0（占位），Python 里 0 是 falsy、会继续取下一个；
// 这里若把 "0" 当有效值，界面就会显示「0 小时后回」。空串与 0 一律视为没有值。
func growthDurationText(vals ...any) string {
	for _, v := range vals {
		if v == nil {
			continue
		}
		if f, ok := asFloat(v); ok {
			if f > 0 {
				return fmtNum(round2(f))
			}
			continue
		}
		s := strings.TrimSpace(asString(v))
		if s == "" {
			continue
		}
		if f, ok := asFloat(s); ok && f <= 0 {
			continue
		}
		return s
	}
	return "?"
}

// growthEtaHours 用服务端时间戳兜底估算行程小时数（arrive_at - server_now）。
func growthEtaHours(arriveAt, serverNow any) any {
	a, ok1 := asFloat(arriveAt)
	b, ok2 := asFloat(serverNow)
	if !ok1 || !ok2 || a <= b {
		return nil
	}
	d := a - b
	// 按时间戳本身的量级判断单位：毫秒级 ≈1e12，秒级 ≈1e9。
	// 不能用差值判断——4 小时的毫秒差只有 1.44e7，会被误当成秒。
	if a > 1e11 {
		d /= 1000
	}
	h := round2(d / 3600)
	if h <= 0 {
		return nil
	}
	return h
}

// growthKeys 返回有序键名，仅用于诊断日志（不含字段值）。
func growthKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// truthy 兼容 bool 与 0/1 两种布尔表达。
func truthy(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if f, ok := asFloat(v); ok {
		return f != 0
	}
	return false
}

/* ------------------------------------------------------------------ */
/* 一轮执行的累积状态                                                  */
/* ------------------------------------------------------------------ */

type growthRun struct {
	token    string
	uid      string
	deadline time.Time

	parts   []string
	hard    int
	ok      int
	credit  float64
	aborted bool
	reason  string

	travel     string
	dailyLimit bool
	energy     *float64
	streak     *float64
	balance    *float64
}

type growthResult struct {
	Msg     string
	Hard    int
	OK      int
	Credit  float64
	Energy  *float64
	Streak  *float64
	Balance *float64
}

func (g *growthRun) note(format string, args ...any) {
	g.parts = append(g.parts, fmt.Sprintf(format, args...))
}

func (g *growthRun) fail(format string, args ...any) {
	g.hard++
	g.note(format, args...)
}

func (g *growthRun) outOfBudget() bool {
	return time.Now().After(g.deadline)
}

// noteHTTP 记录前置查询失败；required=true 时 4xx 也算硬失败（不能把未知状态当安全）。
func (g *growthRun) noteHTTP(r growthResp, label string, required bool) bool {
	if r.ok() {
		return true
	}
	g.note("%s失败：%s", label, r.describe())
	if required || r.hardFailure() {
		g.hard++
	}
	return false
}

// abortIfAuth 遇到认证/权限拒绝就终止本轮（仍保留已领到的奖励）。
func (g *growthRun) abortIfAuth(r growthResp) bool {
	if !r.authRejected() {
		return false
	}
	g.aborted = true
	g.reason = r.describe()
	return true
}

// req 发一次请求；retry 只允许查询类使用（写操作重复提交会重复领取）。
// 单次请求超时与重试等待都被 deadline 截断：预算耗尽后不再发起任何网络 IO。
func (g *growthRun) req(ctx context.Context, method, path string, payload any, mini, retry bool) growthResp {
	if g.outOfBudget() {
		return growthResp{Err: errGrowthBudget}
	}
	var res httpResult
	var err error
	attempts := 1
	if retry {
		attempts = 2
	}
	for i := 0; i < attempts; i++ {
		timeout := wbGrowthRequestTimeout
		if left := time.Until(g.deadline); left < timeout {
			if left <= 0 {
				return growthResp{Err: errGrowthBudget}
			}
			timeout = left
		}
		res, err = doJSON(ctx, method, wbAPIBase+path, growthHeaders(g.token, g.uid, mini), payload, timeout)
		if err == nil && res.Status < 500 {
			break
		}
		if i+1 < attempts {
			wait := 2 * time.Second
			if left := time.Until(g.deadline); left < wait {
				if left <= 0 {
					break
				}
				wait = left
			}
			select {
			case <-ctx.Done():
				return growthResp{Err: ctx.Err()}
			case <-time.After(wait):
			}
		}
	}
	if err != nil {
		return growthResp{Code: res.Status, Err: err}
	}
	body := asMap(res.JSON)
	if body == nil {
		return growthResp{Code: res.Status, Err: fmt.Errorf("响应不是 JSON (HTTP %d): %s", res.Status, truncate(res.Text, 120))}
	}
	return growthResp{Code: res.Status, Body: body}
}

func (g *growthRun) get(ctx context.Context, path string, mini bool) growthResp {
	return g.req(ctx, http.MethodGet, path, nil, mini, true)
}

func (g *growthRun) post(ctx context.Context, path string, payload any, mini bool) growthResp {
	if payload == nil {
		payload = map[string]any{}
	}
	return g.req(ctx, http.MethodPost, path, payload, mini, false)
}

/* ------------------------------------------------------------------ */
/* uid：成长中心必须带 X-User-Id，本项目账号默认没存                      */
/* ------------------------------------------------------------------ */

func (a *App) wbEnsureUID(ctx context.Context, acct *Account, accessToken string) string {
	if s := strings.TrimSpace(acct.UID); s != "" {
		return s
	}
	res, err := doJSON(ctx, http.MethodGet, wbAPIBase+"/v2/accounts", map[string]string{
		"Accept":        "application/json",
		"Authorization": "Bearer " + accessToken,
		"User-Agent":    wbGrowthUA,
	}, nil, wbGrowthRequestTimeout)
	if err != nil {
		logf("[growth] 取 uid 失败: %v", err)
		return ""
	}
	body := asMap(res.JSON)
	if body == nil {
		logf("[growth] 取 uid 失败：/v2/accounts 非 JSON（HTTP %d）", res.Status)
		return ""
	}
	list := asSlice(jget(jget(body, "data"), "accounts"))
	if list == nil {
		list = asSlice(jget(body, "accounts"))
	}
	uid := ""
	for _, item := range list {
		m := asMap(item)
		if m == nil {
			continue
		}
		uid = firstNonEmpty(
			strings.TrimSpace(asString(jget(m, "uid"))),
			strings.TrimSpace(asString(jget(m, "userId"))),
			strings.TrimSpace(asString(jget(m, "user_id"))),
			strings.TrimSpace(asString(jget(m, "accountId"))),
		)
		if uid != "" {
			break
		}
	}
	if uid == "" {
		// 结构变化时再深挖一次，仍取不到就按缺失处理（不猜）。
		uid = deepFindString(list, []string{"uid", "userId", "accountId"}, 3)
	}
	if uid != "" {
		// 懒加载落库：只在首次取到时写 UID，之后每轮复用，不再多打 /v2/accounts。
		// 磁盘持久化由外层签到流程的 wbPut 统一完成。
		acct.UID = uid
	}
	return uid
}

/* ------------------------------------------------------------------ */
/* client_token：抽奖/兑换/开盒的幂等令牌（服务端只做去重，不校验格式） */
/* ------------------------------------------------------------------ */

func growthClientToken() string {
	b := randomBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant
	return fmt.Sprintf("u-%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

/* ------------------------------------------------------------------ */
/* 主流程                                                             */
/* ------------------------------------------------------------------ */

// runWBGrowth 执行一轮成长中心。所有异常在此收口，绝不影响签到结果。
func (a *App) runWBGrowth(ctx context.Context, acct *Account, accessToken string) (out growthResult) {
	defer func() {
		if rec := recover(); rec != nil {
			out.Hard++
			out.Msg = joinNonEmpty(out.Msg, fmt.Sprintf("内部异常：%v", rec))
			logf("[growth] %s 内部异常已恢复: %v", acct.Label, rec)
		}
	}()

	uid := a.wbEnsureUID(ctx, acct, accessToken)
	if uid == "" {
		return growthResult{Hard: 1, Msg: "跳过：无法获取 uid（/v2/accounts 未返回）"}
	}

	budget := a.cfg.GrowthBudgetSec
	if budget <= 0 {
		budget = wbGrowthDefaultBudget
	}
	g := &growthRun{
		token:    accessToken,
		uid:      uid,
		deadline: time.Now().Add(time.Duration(budget) * time.Second),
	}

	g.stepTravel(ctx)
	if !g.aborted {
		g.stepTasks(ctx)
	}
	if !g.aborted {
		g.stepLevelTasks(ctx)
	}
	if !g.aborted {
		g.stepGifts(ctx)
	}
	if !g.aborted {
		g.stepActivities(ctx)
	}
	if !g.aborted && a.cfg.GrowthMakeup {
		g.stepMakeup(ctx)
	}
	if !g.aborted {
		g.stepRedeem(ctx)
	}
	if !g.aborted {
		g.stepLottery(ctx)
	}
	if !g.aborted {
		g.stepBuddyOpen(ctx)
	}
	if !g.aborted {
		g.stepDepart(ctx)
	}
	if !g.aborted {
		g.stepDisplay(ctx)
	}

	out = growthResult{
		Msg:     g.summary(),
		Hard:    g.hard,
		OK:      g.ok,
		Credit:  g.credit,
		Energy:  g.energy,
		Streak:  g.streak,
		Balance: g.balance,
	}
	if g.aborted {
		out.Hard++
		out.Msg = joinNonEmpty(out.Msg, "本轮中止："+g.reason)
	}
	return out
}

func (g *growthRun) summary() string {
	parts := append([]string{}, g.parts...)
	if len(parts) == 0 {
		parts = append(parts, "无可领取项")
	}
	msg := strings.Join(parts, "；")
	tail := make([]string, 0, 3)
	if g.energy != nil {
		tail = append(tail, "能量 "+fmtNum(*g.energy))
	}
	if g.streak != nil {
		tail = append(tail, "连签 "+fmtNum(*g.streak)+" 天")
	}
	if g.balance != nil {
		tail = append(tail, "余额 "+fmtNum(*g.balance)+" 积分")
	}
	if len(tail) > 0 {
		msg += "（" + strings.Join(tail, "，") + "）"
	}
	return truncate(msg, 240)
}

/* ------------------------------------------------------------------ */
/* 1. Buddy 旅行：先领已到达的礼物；状态未知时禁用开盒/派出               */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepTravel(ctx context.Context) {
	res := g.get(ctx, "/v2/activity/growth/buddy/travel/status", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查旅行状态", true) {
		return
	}
	state := strings.TrimSpace(asString(growthDig(res, "state")))
	switch state {
	case "idle", "traveling", "arrived":
		g.travel = state
		g.dailyLimit = truthy(growthDig(res, "daily_limit_reached"))
	default:
		g.fail("旅行状态无法识别（%q），跳过开 Buddy 与派出", state)
		return
	}

	if state == "arrived" {
		recordID, ok := growthIDValue(growthDig(res, "record_id"))
		if !ok {
			g.note("领旅行礼物跳过：缺少 record_id")
			return
		}
		cr := g.post(ctx, "/v2/activity/growth/buddy/travel/claim", map[string]any{"record_id": recordID}, false)
		if g.abortIfAuth(cr) {
			return
		}
		if cr.ok() {
			if got, has := growthFloat(growthDig(cr, "reward_credit")); has {
				g.credit += got
				g.note("领旅行礼物 +%s 积分", fmtNum(got))
			} else {
				g.note("领旅行礼物成功")
			}
			g.ok++
			g.travel = "idle" // 只有确认领取成功，才允许开盒/派出
		} else {
			g.fail("领旅行礼物失败：%s", cr.describe())
		}
	}
	if g.travel == "idle" && g.dailyLimit {
		g.note("今日旅行名额已用完")
	}
}

/* ------------------------------------------------------------------ */
/* 2. 任务：桌面 + 小程序双通道，按 task_code 跨通道去重                  */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepTasks(ctx context.Context) {
	attemptedAccept := map[string]bool{}
	attemptedClaim := map[string]bool{}

	channels := []struct {
		label string
		mini  bool
		opt   bool
	}{
		{"桌面", false, false},
		{"小程序", true, true},
	}
	for _, ch := range channels {
		if g.outOfBudget() {
			g.note("时间预算耗尽，任务领奖跳过")
			break
		}
		res := g.get(ctx, "/v2/activity/growth/tasks", ch.mini)
		if ch.opt && (res.Code == http.StatusBadRequest || res.Code == http.StatusForbidden || res.Code == http.StatusNotFound) {
			continue // 小程序通道不可用是常态
		}
		if g.abortIfAuth(res) {
			return
		}
		if !g.noteHTTP(res, "查"+ch.label+"任务列表", false) {
			continue
		}
		tasks := asSlice(growthDig(res, "tasks"))
		titleOf := map[string]string{}
		var pending []string
		for _, item := range tasks {
			t := asMap(item)
			if t == nil {
				continue
			}
			code := strings.TrimSpace(asString(jget(t, "task_code")))
			if !growthRouteToken(code) {
				continue
			}
			if title := strings.TrimSpace(asString(jget(t, "title"))); title != "" {
				titleOf[code] = title
			}
			if attemptedAccept[code] || truthy(jget(t, "locked")) {
				continue
			}
			if strings.EqualFold(asString(jget(t, "accept_status")), "not_accepted") {
				pending = append(pending, code)
			}
		}

		permissionDenied := false
		for i := 0; i < len(pending); i += wbGrowthMaxAcceptBatch {
			if g.outOfBudget() {
				g.note("时间预算耗尽，剩余任务下次再接单")
				break
			}
			end := i + wbGrowthMaxAcceptBatch
			if end > len(pending) {
				end = len(pending)
			}
			batch := pending[i:end]
			for _, c := range batch {
				attemptedAccept[c] = true
			}
			ar := g.post(ctx, "/v2/activity/growth/tasks/accept", map[string]any{"task_codes": batch}, ch.mini)
			if ch.opt && ar.Code == http.StatusForbidden {
				permissionDenied = true
				break // 小程序通道无权限，整段跳过
			}
			if g.abortIfAuth(ar) {
				return
			}
			if !ar.ok() {
				// 批量写只记一次失败：按条数放大失败数会淹没真正的故障
				g.fail("批量接单失败（%d 个）：%s", len(batch), ar.describe())
				continue
			}
			for _, c := range batch {
				title := titleOf[c]
				if title == "" {
					title = c
				}
				g.note("领取任务「%s」（进度开始计）", title)
				g.ok++
			}
		}
		if permissionDenied {
			continue
		}

		for _, item := range tasks {
			if g.outOfBudget() {
				g.note("时间预算耗尽，剩余任务奖下次再领")
				break
			}
			t := asMap(item)
			if t == nil {
				continue
			}
			code := strings.TrimSpace(asString(jget(t, "task_code")))
			if !growthRouteToken(code) || attemptedClaim[code] {
				continue
			}
			if truthy(jget(t, "locked")) || truthy(jget(t, "claimed")) {
				continue
			}
			if strings.EqualFold(asString(jget(t, "accept_status")), "claimed") {
				continue
			}
			if !growthTaskClaimable(t) {
				continue
			}
			attemptedClaim[code] = true
			title := titleOf[code]
			if title == "" {
				title = code
			}
			cr := g.post(ctx, "/v2/activity/growth/tasks/"+url.PathEscape(code)+"/claim", map[string]any{}, ch.mini)
			if ch.opt && cr.Code == http.StatusForbidden {
				break
			}
			if g.abortIfAuth(cr) {
				return
			}
			if !cr.ok() {
				g.fail("领任务奖「%s」失败：%s", title, cr.describe())
				continue
			}
			if truthy(growthDig(cr, "already_claimed")) {
				g.note("任务奖「%s」已领过", title)
				continue
			}
			got, _ := growthFloat(growthDig(cr, "credit"))
			energy, _ := growthFloat(growthDig(cr, "energy"))
			g.credit += got
			if got > 0 || energy > 0 {
				g.note("领任务奖「%s」+%s 积分 +%s 能量", title, fmtNum(got), fmtNum(energy))
			} else {
				g.note("领任务奖「%s」", title)
			}
			g.ok++
		}
		if ch.opt {
			continue
		}
	}
}

func growthTaskClaimable(t map[string]any) bool {
	if strings.EqualFold(asString(jget(t, "accept_status")), "completed") {
		return true
	}
	prog := asMap(jget(t, "progress"))
	if prog == nil {
		return false
	}
	target, hasTarget := growthFloat(jget(prog, "target"))
	current, hasCurrent := growthFloat(jget(prog, "current"))
	return hasTarget && hasCurrent && target > 0 && current >= target
}

func growthRouteToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

/* ------------------------------------------------------------------ */
/* 2b. 等级任务（注意：无 /v2 前缀）                                    */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepLevelTasks(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	res := g.get(ctx, "/activity/growth/tasks", false)
	if res.Code == http.StatusBadRequest || res.Code == http.StatusNotFound {
		return // 该接口在部分账号/版本不存在，静默跳过
	}
	if g.abortIfAuth(res) {
		return
	}
	if !res.ok() {
		if res.hardFailure() {
			g.fail("查等级任务失败：%s", res.describe())
		}
		return
	}
	for _, item := range asSlice(growthDig(res, "tasks")) {
		if g.outOfBudget() {
			return
		}
		t := asMap(item)
		if t == nil {
			continue
		}
		code := firstNonEmpty(strings.TrimSpace(asString(jget(t, "code"))), strings.TrimSpace(asString(jget(t, "task_code"))))
		if !growthRouteToken(code) {
			continue
		}
		status := strings.ToLower(firstNonEmpty(asString(jget(t, "status")), asString(jget(t, "accept_status"))))
		if status == "claimed" || status == "locked" || truthy(jget(t, "locked")) || truthy(jget(t, "claimed")) {
			continue
		}
		if status != "completed" && !growthTaskClaimable(t) {
			continue
		}
		cr := g.post(ctx, "/activity/growth/tasks/"+url.PathEscape(code)+"/claim", map[string]any{}, false)
		if g.abortIfAuth(cr) {
			return
		}
		if !cr.ok() {
			// 与每日任务同口径：5xx/网络错误计硬失败（当天可重试），业务拒绝（400/403/404）静默。
			if cr.Code != http.StatusBadRequest && cr.Code != http.StatusForbidden && cr.Code != http.StatusNotFound {
				g.fail("领等级任务「%s」失败：%s", firstNonEmpty(asString(jget(t, "title")), code), cr.describe())
			}
			continue
		}
		if !truthy(growthDig(cr, "already_claimed")) {
			got, _ := growthFloat(growthDig(cr, "credit"))
			g.credit += got
			g.note("领等级任务「%s」+%s 积分", firstNonEmpty(asString(jget(t, "title")), code), fmtNum(got))
			g.ok++
		}
	}
}

/* ------------------------------------------------------------------ */
/* 2c. 新手礼包 / 补偿积分（注意：无 /v2 前缀）                          */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepGifts(ctx context.Context) {
	pairs := []struct {
		label  string
		status string
		claim  string
	}{
		{"新手礼包", "/billing/meter/check-gift-claimed", "/billing/meter/claim-gift"},
		{"补偿积分", "/billing/meter/compensation-status", "/billing/meter/claim-compensation"},
	}
	for _, p := range pairs {
		if g.outOfBudget() {
			return
		}
		res := g.post(ctx, p.status, map[string]any{}, false)
		if g.abortIfAuth(res) {
			return
		}
		if !res.ok() {
			// 状态查询 5xx/网络错误也是硬失败（设计 §8），不能静默漏掉可领的礼包；
			// 400/403/404 多为企业号不支持，静默跳过。
			if res.hardFailure() {
				g.fail("查%s状态失败：%s", p.label, res.describe())
			}
			continue
		}
		if !truthy(growthDig(res, "active")) || truthy(growthDig(res, "claimed")) {
			continue
		}
		creditNum, _ := growthFloat(growthDig(res, "credit_num"))
		if creditNum <= 0 {
			continue
		}
		cr := g.post(ctx, p.claim, map[string]any{}, false)
		if g.abortIfAuth(cr) {
			return
		}
		if !cr.ok() {
			if cr.Code != http.StatusBadRequest && cr.Code != http.StatusForbidden && cr.Code != http.StatusNotFound {
				g.fail("领%s失败：%s", p.label, cr.describe())
			}
			continue
		}
		got, has := growthFloat(growthDig(cr, "credit"))
		if !has {
			got = creditNum
		}
		g.credit += got
		g.note("领%s +%s 积分", p.label, fmtNum(got))
		g.ok++
	}
}

/* ------------------------------------------------------------------ */
/* 2d. 活动页任务：活动码来自 banner，仅领已完成且未入账的任务             */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepActivities(ctx context.Context) {
	for _, code := range g.campaignCodes(ctx) {
		if g.outOfBudget() {
			return
		}
		q := "/portal/activity/tasks?activity_code=" + url.QueryEscape(code)
		res := g.get(ctx, q, true)
		if g.abortIfAuth(res) {
			return
		}
		if !res.ok() {
			continue
		}
		progress := map[string]map[string]any{}
		for _, item := range asSlice(growthDig(res, "progress")) {
			p := asMap(item)
			if p == nil {
				continue
			}
			pc := strings.TrimSpace(asString(jget(p, "task_code")))
			if pc != "" {
				progress[pc] = p
			}
		}
		for _, item := range asSlice(growthDig(res, "tasks")) {
			if g.outOfBudget() {
				return
			}
			t := asMap(item)
			if t == nil || !truthyDefault(jget(t, "enabled"), true) {
				continue
			}
			tcode := strings.TrimSpace(asString(jget(t, "task_code")))
			if !growthRouteToken(tcode) {
				continue
			}
			p := progress[tcode]
			if p != nil && strings.TrimSpace(asString(jget(p, "claimed_at"))) != "" {
				continue
			}
			if !growthActivityDone(t, p) {
				continue
			}
			claimURL := "/portal/activity/tasks/" + url.PathEscape(tcode) + "/claim?activity_code=" + url.QueryEscape(code)
			cr := g.post(ctx, claimURL, map[string]any{}, true)
			if g.abortIfAuth(cr) {
				return
			}
			if !cr.ok() {
				// 5xx/网络错误计硬失败（当天可重试），业务拒绝（400/403/404）静默。
				if cr.Code != http.StatusBadRequest && cr.Code != http.StatusForbidden && cr.Code != http.StatusNotFound {
					g.fail("领活动「%s」失败：%s", firstNonEmpty(asString(jget(t, "title")), tcode), cr.describe())
				}
				continue
			}
			got, _ := growthFloat(growthDig(cr, "credit"))
			g.credit += got
			g.note("领活动「%s」+%s 积分", firstNonEmpty(asString(jget(t, "title")), tcode), fmtNum(got))
			g.ok++
		}
	}
}

// truthyDefault 字段缺省时返回 def（活动任务 enabled 缺省视为开启）。
func truthyDefault(v any, def bool) bool {
	if v == nil {
		return def
	}
	return truthy(v)
}

func growthActivityDone(t, p map[string]any) bool {
	if p != nil && strings.TrimSpace(asString(jget(p, "completed_at"))) != "" {
		return true
	}
	target, hasTarget := growthFloat(jget(t, "target_count"))
	current := 0.0
	if p != nil {
		if v, ok := growthFloat(jget(p, "progress")); ok {
			current = v
		}
	}
	return hasTarget && target > 0 && current >= target
}

func (g *growthRun) campaignCodes(ctx context.Context) []string {
	seen := map[string]bool{}
	out := make([]string, 0, 3)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if !growthRouteToken(s) || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	if res := g.get(ctx, "/v2/activity/workbuddy/banner", false); res.ok() {
		add(asString(growthDig(res, "activity_id")))
		action := asMap(growthDig(res, "action"))
		for _, key := range []string{"url", "fallback_url"} {
			link := asString(jget(action, key))
			if !strings.Contains(link, "activity_code=") {
				continue
			}
			if u, err := url.Parse(link); err == nil {
				for _, v := range u.Query()["activity_code"] {
					add(v)
				}
			}
		}
	}
	add(wbGrowthCampaignCode)
	return out
}

/* ------------------------------------------------------------------ */
/* 3. 补登卡（默认关闭）：只认当月、今天之前、score==0 的断点             */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepMakeup(ctx context.Context) {
	if g.outOfBudget() {
		g.note("时间预算耗尽，补登跳过")
		return
	}
	res := g.get(ctx, "/v2/activity/growth/streak", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查连登状态", true) {
		return
	}
	streakData := growthData(res)
	// 这次查询的结果给展示步骤复用，避免一轮打两次 streak；
	// 补登成功后连登天数已变化，会置空缓存让展示步骤重查。
	if streakObj := asMap(jget(streakData, "streak")); streakObj != nil {
		if v, has := growthFloat(jget(streakObj, "days")); has {
			g.streak = &v
		}
	}
	cards := growthMakeupCards(streakData)
	if cards <= 0 {
		return
	}
	hres := g.get(ctx, "/v2/activity/growth/heatmap", false)
	if g.abortIfAuth(hres) {
		return
	}
	if !g.noteHTTP(hres, "查补登日历", true) {
		return
	}
	dates, err := growthMakeupCandidates(streakData, growthData(hres))
	if err != nil {
		g.fail("补登跳过：%v", err)
		return
	}
	if len(dates) == 0 {
		return
	}
	limit := cards
	if limit > wbGrowthMakeupPerRun {
		limit = wbGrowthMakeupPerRun
	}
	for i := 0; i < len(dates) && i < limit; i++ {
		if g.outOfBudget() {
			g.note("时间预算耗尽，剩余补登下次再做")
			return
		}
		cr := g.post(ctx, "/v2/activity/growth/makeup-cards/use", map[string]any{"target_date": dates[i]}, false)
		if g.abortIfAuth(cr) {
			return
		}
		if cr.ok() {
			cards--
			g.streak = nil // 补登改变了连登天数，展示步骤必须重查
			g.note("补登 %s（剩 %d 张卡）", dates[i], cards)
			g.ok++
			continue
		}
		if cr.makeupNotNeeded() {
			g.note("%s 已活跃或已补登，无需再次补登", dates[i])
			break
		}
		g.fail("补登 %s 失败：%s", dates[i], cr.describe())
		break
	}
}

func growthMakeupCards(d map[string]any) int {
	v := jget(d, "makeup_cards")
	if m := asMap(v); m != nil {
		if n, ok := growthFloat(jget(m, "balance")); ok {
			return int(n)
		}
		return 0
	}
	if n, ok := growthFloat(v); ok {
		return int(n)
	}
	return 0
}

func growthMakeupCandidates(streakData, heatData map[string]any) ([]string, error) {
	todayObj := asMap(jget(heatData, "today"))
	todayStr := strings.TrimSpace(asString(jget(todayObj, "date")))
	today, ok := parseGrowthDate(todayStr)
	if !ok {
		return nil, errors.New("活跃日历缺少服务端日期")
	}
	launch, ok := parseGrowthDate(strings.TrimSpace(asString(jget(streakData, "launch_date"))))
	if !ok {
		return nil, errors.New("连登状态缺少上线日期")
	}
	minLaunch, _ := parseGrowthDate(wbGrowthLaunchDate)
	start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	if launch.After(start) {
		start = launch
	}
	if minLaunch.After(start) {
		start = minLaunch
	}

	streakObj := asMap(jget(streakData, "streak"))
	if streakObj == nil {
		return nil, errors.New("连登状态格式无效")
	}
	madeUp := map[string]bool{}
	for _, v := range asSlice(jget(streakObj, "makeup_dates")) {
		s := strings.TrimSpace(asString(v))
		if _, ok := parseGrowthDate(s); !ok {
			return nil, errors.New("已补登记录格式无效")
		}
		madeUp[s] = true
	}

	cells := asSlice(jget(heatData, "cells"))
	if cells == nil {
		return nil, errors.New("活跃日历缺少日期列表")
	}
	scores := map[string]float64{}
	for _, item := range cells {
		c := asMap(item)
		if c == nil {
			return nil, errors.New("活跃日历记录格式无效")
		}
		ds := strings.TrimSpace(asString(jget(c, "date")))
		if _, ok := parseGrowthDate(ds); !ok {
			return nil, errors.New("活跃日历日期格式无效")
		}
		score, ok := growthFloat(jget(c, "score"))
		if !ok || score < 0 || math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, errors.New("活跃日历分数无效")
		}
		if old, exists := scores[ds]; exists && old != score {
			return nil, errors.New("活跃日历同一日期记录冲突")
		}
		scores[ds] = score
	}

	out := make([]string, 0, 4)
	for ds, score := range scores {
		d, _ := parseGrowthDate(ds)
		if score != 0 || d.Before(start) || !d.Before(today) || madeUp[ds] {
			continue
		}
		out = append(out, ds)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out))) // 最近的断点优先
	return out, nil
}

func parseGrowthDate(s string) (time.Time, bool) {
	if len(s) != 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

/* ------------------------------------------------------------------ */
/* 4. 连登兑换：tier 必须是档位标识（7d/14d/28d），不是天数              */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepRedeem(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	res := g.get(ctx, "/v2/activity/growth/redeem/summary", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查连登兑换", false) {
		return
	}
	tiers := []struct {
		tier   string
		status string
		label  string
	}{
		{"7d", "starter_status", "入门"},
		{"14d", "advanced_status", "进阶"},
		{"28d", "legendary_status", "巅峰"},
	}
	for _, t := range tiers {
		if g.outOfBudget() {
			g.note("时间预算耗尽，剩余连登兑换下次再领")
			return
		}
		status := strings.ToLower(strings.TrimSpace(asString(growthDig(res, t.status))))
		if status == "" || status == "claimed" || status == "locked" {
			continue
		}
		cr := g.post(ctx, "/v2/activity/growth/redeem", map[string]any{
			"tier":         t.tier,
			"client_token": growthClientToken(),
		}, false)
		if cr.authRejected() {
			g.abortIfAuth(cr)
			return
		}
		if cr.Code == http.StatusForbidden {
			g.note("连登兑换「%s」未解锁（连登天数不足）", t.label)
			continue
		}
		if !cr.ok() {
			g.fail("连登兑换「%s」失败：%s", t.label, cr.describe())
			continue
		}
		got, _ := growthFloat(growthDig(cr, "credit_granted"))
		g.credit += got
		g.note("连登兑换「%s」+%s 积分", t.label, fmtNum(got))
		g.ok++
	}
}

/* ------------------------------------------------------------------ */
/* 5. 盲盒：一轮只抽一次（写路径不可逆，剩余机会留给下一轮）             */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepLottery(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	res := g.get(ctx, "/v2/activity/growth/lottery/chances", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查抽奖机会", false) {
		return
	}
	balance, _ := growthFloat(growthDig(res, "balance"))
	if balance <= 0 {
		return
	}
	cr := g.post(ctx, "/v2/activity/growth/lottery/draw", map[string]any{"client_token": growthClientToken()}, false)
	if g.abortIfAuth(cr) {
		return
	}
	if cr.ok() {
		prize := firstNonEmpty(asString(growthDig(cr, "prize_name")), asString(growthDig(cr, "prize")), "未知奖品")
		if truthy(growthDig(cr, "need_address")) || truthy(growthDig(cr, "require_address")) {
			prize += "（实物奖，需到成长中心填写收件信息）"
		}
		g.note("开盲盒获得：%s", prize)
		g.ok++
		if balance > 1 {
			g.note("还剩 %s 次抽奖机会，下轮继续", fmtNum(balance-1))
		}
		return
	}
	if cr.noChance() {
		g.note("开盲盒：无抽奖机会")
		return
	}
	g.fail("开盲盒失败：%s", cr.describe())
}

/* ------------------------------------------------------------------ */
/* 6. 能量开 Buddy：只在旅行状态明确 idle 时执行                        */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepBuddyOpen(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	if g.travel != "idle" {
		if g.travel != "" {
			g.note("Buddy 盲盒跳过：旅行尚未结束或状态未知")
		}
		return
	}
	res := g.get(ctx, "/v2/activity/growth/buddy/quota", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查 Buddy 能量", false) {
		return
	}
	affordable, _ := growthFloat(growthDig(res, "affordable"))
	if affordable <= 0 {
		return
	}
	maxOpen, hasMax := growthFloat(growthDig(res, "max_open_count"))
	if hasMax && maxOpen < 1 {
		// 服务端明确说本轮不能开：尊重配额，不发注定失败的写请求。
		g.note("Buddy 盲盒跳过：服务端开盒配额为 0")
		return
	}
	if !hasMax {
		maxOpen = 1 // 字段缺失时保守只开 1 个
	}
	count := int(math.Min(affordable, maxOpen))
	if count < 1 {
		count = 1
	}
	cr := g.post(ctx, "/v2/activity/growth/buddy/open", map[string]any{
		"count":        count,
		"client_token": growthClientToken(),
	}, false)
	if g.abortIfAuth(cr) {
		return
	}
	if cr.ok() {
		name := firstNonEmpty(asString(growthDig(cr, "buddy")), asString(growthDig(cr, "name")), "新 Buddy")
		g.note("开 Buddy 盲盒 ×%d（%s）", count, name)
		g.ok++
		return
	}
	g.fail("开 Buddy 盲盒失败：%s", cr.describe())
}

/* ------------------------------------------------------------------ */
/* 6b. 最后派出：不覆盖在途礼物，也让每天只跑一次的用户有机会开盒         */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepDepart(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	if g.travel != "idle" || g.dailyLimit {
		return
	}
	res := g.get(ctx, "/v2/activity/growth/buddy/travel/config", false)
	if g.abortIfAuth(res) {
		return
	}
	if !g.noteHTTP(res, "查旅行配置", true) {
		return
	}
	locs := asSlice(growthDig(res, "locations"))
	if len(locs) == 0 {
		return
	}
	first := asMap(locs[0])
	if first == nil {
		return
	}
	locationID, ok := growthIDValue(jget(first, "id"))
	if !ok {
		return
	}
	logf("[growth] 派 Buddy：location_id=%v（%T）", locationID, locationID)
	cr := g.post(ctx, "/v2/activity/growth/buddy/travel/depart", map[string]any{"location_id": locationID}, false)
	if cr.Code == http.StatusForbidden && strings.EqualFold(strings.TrimSpace(cr.msg()), "no active buddy") {
		g.note("派 Buddy 跳过：尚未领养 Buddy")
		return
	}
	if g.abortIfAuth(cr) {
		return
	}
	if cr.ok() {
		loc := asMap(growthDig(cr, "location"))
		name := firstNonEmpty(asString(jget(loc, "name")), "目的地")
		dur := growthDurationText(
			growthDig(cr, "duration_hours"),
			jget(loc, "duration_hours"),
			growthDig(cr, "duration"),
			jget(loc, "duration"),
			growthEtaHours(growthDig(cr, "arrive_at"), growthDig(cr, "server_now")),
		)
		if dur == "?" {
			// 结构变了时留下键名，便于下一版按真实字段修正（不含任何敏感值）。
			logf("[growth] 派 Buddy 响应未含时长：data keys=%v，location keys=%v",
				growthKeys(growthData(cr)), growthKeys(loc))
			g.note("派 Buddy 去%s", name)
		} else {
			g.note("派 Buddy 去%s（%s 小时后回）", name, dur)
		}
		g.ok++
		return
	}
	g.fail("派 Buddy 失败：%s", cr.describe())
}

/* ------------------------------------------------------------------ */
/* 7. 展示值：能量 / 连签 / 余额（失败不影响本轮判定）                   */
/* ------------------------------------------------------------------ */

func (g *growthRun) stepDisplay(ctx context.Context) {
	if g.outOfBudget() {
		return
	}
	if res := g.get(ctx, "/v2/activity/growth/energy", false); res.ok() {
		if v, has := growthFloat(growthDig(res, "balance")); has {
			g.energy = &v
		}
	}
	if g.streak == nil { // 补登步骤已查过且未发生变化时直接复用
		if res := g.get(ctx, "/v2/activity/growth/streak", false); res.ok() {
			streakObj := asMap(growthDig(res, "streak"))
			if v, has := growthFloat(jget(streakObj, "days")); has {
				g.streak = &v
			}
		}
	}
	if res := g.post(ctx, "/billing/meter/get-user-resource-summary", map[string]any{}, false); res.ok() {
		if v, has := growthFloat(growthDig(res, "TotalCredits")); has {
			g.balance = &v
		}
	}
}

/* ------------------------------------------------------------------ */
/* 与签到流程的桥接                                                    */
/* ------------------------------------------------------------------ */

// wbGrowOne 跑一轮成长中心并把结果写回账号；绝不修改签到字段。
func (a *App) wbGrowOne(ctx context.Context, acct *Account, accessToken, today string) {
	defer func() {
		if rec := recover(); rec != nil {
			logf("[growth] %s 桥接层异常已恢复: %v", acct.Label, rec)
		}
	}()
	res := a.runWBGrowth(ctx, acct, accessToken)
	acct.GrowthDate = today
	acct.GrowthOK = res.Hard == 0
	acct.GrowthMsg = res.Msg
	if res.Credit > 0 {
		v := res.Credit
		acct.GrowthCredit = &v
	} else {
		acct.GrowthCredit = nil // 本轮无成长收益：清掉旧值，避免控制台展示上一轮数据
	}
	if res.Energy != nil {
		acct.GrowthEnergy = res.Energy
	}
	if res.Streak != nil {
		acct.GrowthStreak = res.Streak
	}
	if res.Balance != nil {
		acct.GrowthBalance = res.Balance
	}
	if res.Hard > 0 {
		logf("[growth] %s 完成（有失败 %d 项）：%s", acct.Label, res.Hard, res.Msg)
	} else {
		logf("[growth] %s 完成：%s", acct.Label, res.Msg)
	}
}

// joinNonEmpty 用「；」拼接非空片段，避免出现前导分隔符。
func joinNonEmpty(vals ...string) string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, "；")
}
