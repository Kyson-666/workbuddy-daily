package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

/* ================================================================== */
/* 百度搭子（DuMate）/ 百度智能云控制台「每日登录奖励」                     */
/*                                                                    */
/* 参考实现：Ayanguser/SigninHub（DumateCheckin.kt，纯 HTTP + 整串 Cookie）*/
/* 叠加本仓库 2026-11-13 真机实测（testdata/dumate-stage0-findings.md）。  */
/*                                                                    */
/* ## 接口（都在 console.bce.baidu.com 上，Cookie 认证）                  */
/*   GET  /api/dumate/points/loginBonusInfo   状态：result.hasIssued /    */
/*                                            totalPoints / signInDays   */
/*   POST /api/dumate/points/loginBonus       领取（幂等：重复领会被拒）   */
/*                                                                    */
/* ## 鉴权：Cookie + csrftoken 头，缺一不可（SigninHub 实测口径）         */
/*   · Cookie 整串，关键两条：BDUSS（登录票据）+ bce-user-info（身份）      */
/*   · csrftoken: bce-user-info 的值（去掉外层引号）—— 少了会被网关打回    */
/*     登录页，这正是「看起来掉线」的常见原因之一                          */
/*   · X-Requested-With: XMLHttpRequest + Origin/Referer 必须是控制台域名  */
/*                                                                    */
/* ## 未认证有三种表现，都不能只看状态码                                  */
/*   1) HTTP 200 + 登录页 HTML                                          */
/*   2) HTTP 200 + {"success":false,"message":{"redirect":"…login.bce…"}} */
/*   3) HTTP 200 但响应不是 JSON                                         */
/*   非 2xx 是网关/服务端错误，不算登录态问题                              */
/*                                                                    */
/* ## 保持账号在线（本渠道的核心，改动前先读）                            */
/*   · 服务端**不做**任何 token 轮换、不换 app token：这家的会话就是 Cookie，*/
/*     换取 token 与签到无关，反而多一条会失败的链路                       */
/*   · 每天签到前先 GET 一次状态（签到判定本身），这也是一次会话使用        */
/*   · 独立会话保活 DUMATE_KEEPALIVE_SLOTS 默认每 4 小时 GET 一次状态：     */
/*     只读、绝不 POST，把 24h 内最大空闲压到 4 小时                        */
/*   · 只在 hasIssued=false 时才 POST，减少写请求（降低风控概率）           */
/*   · 上游改版只改本文件顶部常量与解析函数                                */
/* ================================================================== */

const (
	dumateConsoleBase = "https://console.bce.baidu.com"

	epDumateLoginBonusInfo = "/api/dumate/points/loginBonusInfo"
	epDumateLoginBonus     = "/api/dumate/points/loginBonus"

	dumateUA       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"
	dumateLoginTTL = 30 * time.Minute
	dumateTimeout  = 20 * time.Second

	// 签到奖励固定 500 积分/次（前端 totalPoints += 500 实测口径）；上游没给数额时用它
	dumateBonusPoints = 500.0

	// 关键 cookie：缺任一条都进不了控制台会话（游客态两条都没有）
	cookieBDUSS     = "BDUSS"
	cookieUserInfo  = "bce-user-info"
	cookieAccountID = "bce-login-accountid"
	cookieDispName  = "bce-login-display-name"

	// 领取请求 riskContext 里的 banti 风控 SDK 固定 sak 常量（官方客户端里 let c="500d9b9f70"）。
	dumateRiskJT = "500d9b9f70"

	// 风控上下文可选的百度设备标识 cookie（有值才填入 riskContext.baiduid）。
	cookieBaiduID      = "BAIDUID"
	cookieBaiduIDBFESS = "BAIDUID_BFESS"
)

// dumateConsole 供单测指向假服务
var dumateConsole = dumateConsoleBase

// dumateCookie 是控制台 cookie，格式与「Copy as cURL / cookie JSON」导出兼容。
type dumateCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
}

// dumateBonusInfo 对应 loginBonusInfo.result
type dumateBonusInfo struct {
	TotalTimes  int      `json:"totalTimes"`
	TotalPoints float64  `json:"totalPoints"`
	HasIssued   bool     `json:"hasIssued"`
	SignInDays  []string `json:"signInDays"`
}

/* ------------------------------------------------------------------ */
/* cookie 与请求辅助                                                    */
/* ------------------------------------------------------------------ */

// curlCookieHeaderRe / curlCookieFlagRe 用于从 DevTools「Copy as cURL」文本里抠出 Cookie。
// 两种形态都会出现：`-H 'Cookie: a=1; b=2'` 与 `-b 'a=1; b=2'`。
var (
	curlCookieHeaderRe = regexp.MustCompile(`(?i)\bcookie:\s*([^\r\n'"]+)`)
	curlCookieFlagRe   = regexp.MustCompile(`(?i)(?:^|\s)(?:-b|--cookie)\s*(?:'([^']*)'|"([^"]*)")`)
)

// cookieHeaderFromCurl 从 cURL 命令里抽取 Cookie 值；不是 cURL 就返回空串。
func cookieHeaderFromCurl(text string) string {
	if !strings.Contains(text, "curl") {
		return ""
	}
	if m := curlCookieHeaderRe.FindStringSubmatch(text); m != nil {
		return strings.TrimSpace(m[1])
	}
	if m := curlCookieFlagRe.FindStringSubmatch(text); m != nil {
		if m[1] != "" {
			return strings.TrimSpace(m[1])
		}
		return strings.TrimSpace(m[2])
	}
	return ""
}

// parseDumateCookies 宽松解析粘贴的 cookie。
// 依次尝试：Copy as cURL 文本 → 剥掉 `Cookie:` 表头 → JSON 数组 → {"cookies":[…]} → "k=v; k2=v2"。
func parseDumateCookies(text string) []dumateCookie {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	// 用户常直接把 cURL 或带表头的一整行贴进来，先归一化
	if curl := cookieHeaderFromCurl(text); curl != "" {
		text = curl
	}
	if strings.HasPrefix(strings.ToLower(text), "cookie:") {
		text = strings.TrimSpace(text[len("cookie:"):])
	}
	// 直接是数组
	var arr []dumateCookie
	if err := json.Unmarshal([]byte(text), &arr); err == nil && len(arr) > 0 {
		return arr
	}
	// dumate-proxy 风格：{"cookies": [...]}
	var wrap struct {
		Cookies []dumateCookie `json:"cookies"`
	}
	if err := json.Unmarshal([]byte(text), &wrap); err == nil && len(wrap.Cookies) > 0 {
		return wrap.Cookies
	}
	// 逗号分隔的 "k=v; k2=v2" 头格式兜底
	if strings.Contains(text, "=") && !strings.HasPrefix(text, "[") {
		var out []dumateCookie
		for _, part := range strings.Split(text, ";") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 2 && kv[0] != "" && kv[1] != "" {
				out = append(out, dumateCookie{Name: strings.TrimSpace(kv[0]), Value: strings.TrimSpace(kv[1])})
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func cookieHeaderOf(cookies []dumateCookie) string {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Name == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func cookieHas(cookies []dumateCookie, name string) bool {
	for _, c := range cookies {
		if c.Name == name {
			return true
		}
	}
	return false
}

func cookieValueOf(cookies []dumateCookie, name string) string {
	for _, c := range cookies {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// dumateCSRFOf 取 CSRF 令牌：bce-user-info 的值，去掉外层成对引号。
// SigninHub 实测：缺这个头请求会被网关打回登录页（表现为「莫名掉线」）。
func dumateCSRFOf(cookies []dumateCookie) string {
	return strings.Trim(cookieValueOf(cookies, cookieUserInfo), `"`)
}

// dumateHeaders 控制台接口要求的完整请求头（缺 csrftoken 会 302 到登录页）。
//
// 版本头（dumate-version / X-Dumate-Client-Type）对所有 DuMate 请求生效：
// 上游在签到接口上新增了客户端版本校验（缺版本或版本过旧返回 code=410105），
// 带上版本头与 Electron 客户端行为一致（只读接口不做版本校验，带无害）。
func (a *App) dumateHeaders(cookies []dumateCookie) map[string]string {
	return map[string]string{
		"Cookie":               cookieHeaderOf(cookies),
		"Accept":               "application/json, text/plain, */*",
		"Content-Type":         "application/json",
		"X-Requested-With":     "XMLHttpRequest",
		"Origin":               dumateConsoleBase,
		"Referer":              dumateConsoleBase + "/",
		"User-Agent":           dumateUA,
		"csrftoken":            dumateCSRFOf(cookies),
		"dumate-version":       dumateCurrentVersion(),
		"X-Dumate-Client-Type": "desktop",
	}
}

// dumateRiskContextBody 构造领取（POST loginBonus）请求体。
//
// 上游 410105 的真门槛不是版本号新旧，而是请求体是否带 riskContext 字段：
// 不带该字段时上游只放行 1.0.98~1.0.103 版本白名单；带上该字段（哪怕空对象）后
// 放行 1.0.98 以上的任意合法版本。结构对齐官方客户端（主进程反编译得到的真实结构）：
//
//	{app: "universe", js_env: "h5", jt: "500d9b9f70", z: "", oz: "", ver: <版本>, ua: <UA>, c?: <设备>, baiduid?: <BAIDUID>}
//
// 其中 z/oz 是 banti 风控 token，保持空字符串即可（实测空值能过闸门）；
// c（设备 ID）与 baiduid 为可选字段，拿不到就整个省略，不填空字符串或 null，
// 避免上游未来把空值判成异常。ver 与 dumate-version 头取同一来源（dumateCurrentVersion）。
func dumateRiskContextBody(cookies []dumateCookie) map[string]any {
	rc := map[string]any{
		"app":    "universe",
		"js_env": "h5",
		"jt":     dumateRiskJT,
		"z":      "",
		"oz":     "",
		"ver":    dumateCurrentVersion(),
		"ua":     dumateUA,
	}
	if baiduid := firstNonEmpty(cookieValueOf(cookies, cookieBaiduID), cookieValueOf(cookies, cookieBaiduIDBFESS)); baiduid != "" && len(baiduid) <= 256 {
		rc["baiduid"] = baiduid
	}
	return map[string]any{"riskContext": rc}
}

// dumateHasSession 登录判据：BDUSS 存在且 bce-user-info 存在。
// 游客态两条都没有（实测 12~14 条 cookie，但缺这两条），所以不会把游客认成已登录。
func dumateHasSession(cookies []dumateCookie) bool {
	return cookieValueOf(cookies, cookieBDUSS) != "" && cookieValueOf(cookies, cookieUserInfo) != ""
}

// dumateIdentityOf 账号身份：优先 bce-user-info（即 CSRF），兜底 BDUSS 前缀。
// 用于「同一账号重复绑定只更新不新建」。
func dumateIdentityOf(cookies []dumateCookie) string {
	if v := dumateCSRFOf(cookies); v != "" {
		return v
	}
	bd := cookieValueOf(cookies, cookieBDUSS)
	if len(bd) > 24 {
		return bd[:24]
	}
	return bd
}

func dumateErrText(res httpResult, prefix string) string {
	msg := ""
	if m := jget(res.JSON, "message"); m != nil {
		if s := asString(m); s != "" {
			msg = s
		} else if g := asString(jget(m, "msg")); g != "" {
			msg = g
		}
	}
	if msg == "" {
		msg = firstNonEmpty(asString(jget(res.JSON, "msg")), asString(jget(res.JSON, "error")))
	}
	if msg == "" {
		msg = truncate(res.Text, 120)
	}
	return fmt.Sprintf("%s HTTP %d %s", prefix, res.Status, msg)
}

/* ------------------------------------------------------------------ */
/* 鉴权失效判定（按结构，不靠关键词）                                     */
/* ------------------------------------------------------------------ */

// errDumateTokenDead 标记登录态失效。
var errDumateTokenDead = errors.New("dumate: 登录态已失效，请重新登录")

// errDumateVersionRejected 标记上游以 code=410105（客户端版本校验拒绝）失败。
// 这是版本问题不是登录态问题：绝不判 token_dead，只触发版本刷新 + 重试一次。
var errDumateVersionRejected = errors.New("dumate: 上游以 410105 拒绝（客户端版本校验）")

func isDumateTokenDead(err error) bool { return errors.Is(err, errDumateTokenDead) }

// isDumateVersionRejected 判断错误是否由上游 410105（客户端版本校验拒绝）引起。
func isDumateVersionRejected(err error) bool { return errors.Is(err, errDumateVersionRejected) }

// dumateResCode 从响应 JSON 里取业务 code（数字），没有则返回 0。
func dumateResCode(doc any) int {
	if f, ok := asFloat(jget(doc, "code")); ok {
		return int(f)
	}
	return 0
}

// dumateClassifyAuth 判断这次响应是否代表「登录态失效」。
//
// 返回 (是否鉴权失败, 人类可读原因)。判定完全按响应结构：
//   - 200 + HTML            → 被重定向到登录页（真失效）
//   - 非 JSON 的 200         → 多半被重定向（真失效）
//   - message.redirect 非空  → 上游明确要求重新登录（真失效）
//   - 非 2xx                → 网关/服务端错误，**不算**登录问题
func dumateClassifyAuth(res httpResult) (bool, string) {
	if res.Status == 401 || res.Status == 403 {
		return true, fmt.Sprintf("登录态已失效（HTTP %d）：请重新登录百度智能云", res.Status)
	}
	text := strings.TrimSpace(res.Text)
	if strings.HasPrefix(text, "<") {
		if res.Status == 200 {
			return true, "登录态已失效（上游返回登录页）：请重新登录百度智能云"
		}
		return false, fmt.Sprintf("HTTP %d：上游返回网页", res.Status)
	}
	if res.JSON == nil {
		if res.Status == 200 {
			return true, "HTTP 200 但响应不是 JSON（" + truncate(text, 100) + "）"
		}
		return false, fmt.Sprintf("HTTP %d：响应非 JSON（%s）", res.Status, truncate(text, 100))
	}
	if msg := jget(res.JSON, "message"); msg != nil {
		if redirect := asString(jget(msg, "redirect")); redirect != "" {
			return true, "登录态已失效：上游要求重新登录百度智能云"
		}
		if s := asString(msg); s != "" {
			low := strings.ToLower(s)
			if strings.Contains(low, "login") && strings.Contains(low, "bce") {
				return true, "登录态已失效：上游要求重新登录百度智能云"
			}
		}
	}
	return false, ""
}

// dumateJSONOf 返回 200 的 JSON 响应，或把「登录页/非 JSON」翻译成明确错误。
func dumateJSONOf(res httpResult) (any, error) {
	if failed, why := dumateClassifyAuth(res); failed {
		return nil, fmt.Errorf("%w（%s）", errDumateTokenDead, why)
	}
	if res.Status != 200 || res.JSON == nil {
		_, why := dumateClassifyAuth(res)
		if why == "" {
			why = dumateErrText(res, "请求失败")
		}
		return nil, errors.New(why)
	}
	return res.JSON, nil
}

/* ------------------------------------------------------------------ */
/* 上游调用                                                             */
/* ------------------------------------------------------------------ */

// dumateGetBonusInfo 查签到状态（只读）。
func (a *App) dumateGetBonusInfo(ctx context.Context, cookies []dumateCookie) (*dumateBonusInfo, error) {
	res, err := doJSON(ctx, http.MethodGet, dumateConsole+epDumateLoginBonusInfo, a.dumateHeaders(cookies), nil, dumateTimeout)
	if err != nil {
		return nil, err
	}
	doc, err := dumateJSONOf(res)
	if err != nil {
		return nil, err
	}
	root := jget(doc, "result")
	if root == nil {
		root = jget(doc, "data")
	}
	if root == nil {
		return nil, fmt.Errorf("签到状态响应缺少 result 字段：%s", truncate(res.Text, 160))
	}
	info := &dumateBonusInfo{}
	if v, ok := asFloat(jget(root, "totalTimes")); ok {
		info.TotalTimes = int(v)
	}
	if v, ok := asFloat(jget(root, "totalPoints")); ok {
		info.TotalPoints = v
	}
	info.HasIssued = asBool(jget(root, "hasIssued"))
	for _, d := range asSlice(jget(root, "signInDays")) {
		if s := asString(d); s != "" {
			info.SignInDays = append(info.SignInDays, s)
		}
	}
	return info, nil
}

// dumateClaimBonus 提交签到。返回本次获得的积分（未知返回 0）。
//
// 上游对「重复签到」会返回失败文案（不同版本文案不一样），由调用方复读状态兜底。
//
// 410105（「您当前版本无法参加此活动」）：上游版本/风控上下文校验拒绝，不是 Cookie 失效。
// 命中后强制刷新客户端版本号（忽略缓存 TTL）并用新版本重发一次（仅重试一次，
// 避免循环）；重试仍失败时返回明确指出成因的错误，且不标记 token_dead
// （由调用方按普通 error 处理）。
func (a *App) dumateClaimBonus(ctx context.Context, cookies []dumateCookie) (float64, error) {
	gained, err := a.dumateClaimBonusOnce(ctx, cookies)
	if err == nil || !isDumateVersionRejected(err) {
		return gained, err
	}
	// 410105：上游要求客户端版本。强制刷新版本号后重试一次。
	dumateForceRefreshVersion()
	gained, retryErr := a.dumateClaimBonusOnce(ctx, cookies)
	if retryErr == nil {
		return gained, nil
	}
	if isDumateVersionRejected(retryErr) {
		// 重试仍被 410105 拒绝：成因可能是客户端版本，也可能是风控上下文校验
		return 0, fmt.Errorf("领取未成功：上游以 410105 拒绝（客户端版本或风控上下文校验未通过，已刷新版本号重试一次仍失败）：%s", retryErr.Error())
	}
	return gained, retryErr
}

// dumateClaimBonusOnce 执行一次签到 POST。请求体带 riskContext（上游 410105 的
// 真门槛，见 dumateRiskContextBody）；返回的 error 若命中版本拒绝，
// 会以 errDumateVersionRejected 包装，供上层识别并触发刷新重试。
func (a *App) dumateClaimBonusOnce(ctx context.Context, cookies []dumateCookie) (float64, error) {
	res, err := doJSON(ctx, http.MethodPost, dumateConsole+epDumateLoginBonus, a.dumateHeaders(cookies), dumateRiskContextBody(cookies), dumateTimeout)
	if err != nil {
		return 0, err
	}
	doc, err := dumateJSONOf(res)
	if err != nil {
		return 0, err
	}
	if !asBool(jget(doc, "success")) {
		msg := ""
		if m := jget(doc, "message"); m != nil {
			msg = firstNonEmpty(asString(m), asString(jget(m, "msg")))
			if msg == "" {
				msg = truncate(string(mustJSON(m)), 120)
			}
		}
		if msg == "" {
			msg = truncate(res.Text, 120)
		}
		if code := dumateResCode(doc); code == 410105 {
			return 0, fmt.Errorf("%w：%s", errDumateVersionRejected, msg)
		}
		return 0, fmt.Errorf("领取未成功：%s", msg)
	}
	// result 可能是 true（已发奖但没数额）、数字、或对象 —— true 绝不能当数字 1
	switch v := jget(doc, "result").(type) {
	case bool:
		return 0, nil
	case float64:
		if v > 0 {
			return v, nil
		}
	case json.Number:
		if f, ok := asFloat(v); ok && f > 0 {
			return f, nil
		}
	case map[string]any:
		for _, k := range []string{"points", "score", "amount", "totalPoints"} {
			if f, ok := asFloat(jget(v, k)); ok && f > 0 {
				return f, nil
			}
		}
	}
	return 0, nil
}

/* ------------------------------------------------------------------ */
/* 单账号签到流程                                                       */
/* ------------------------------------------------------------------ */

func (a *App) dumateCookiesOf(acct *Account) []dumateCookie {
	raw, _ := acct.Ext["cookies"].([]any)
	out := make([]dumateCookie, 0, len(raw))
	for _, item := range raw {
		m := asMap(item)
		if m == nil {
			continue
		}
		out = append(out, dumateCookie{
			Name:   asString(jget(m, "name")),
			Value:  asString(jget(m, "value")),
			Domain: asString(jget(m, "domain")),
			Path:   asString(jget(m, "path")),
		})
	}
	return out
}

func (a *App) dumateSaveCookies(acct *Account, cookies []dumateCookie) {
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["cookies"] = cookiesToAny(cookies)
}

// cookiesToAny 把 cookie 转成通用 map 形态，保持 JSON 往返稳定。
func cookiesToAny(cookies []dumateCookie) []any {
	arr := make([]any, 0, len(cookies))
	for _, c := range cookies {
		m := map[string]any{"name": c.Name, "value": c.Value}
		if c.Domain != "" {
			m["domain"] = c.Domain
		}
		if c.Path != "" {
			m["path"] = c.Path
		}
		arr = append(arr, m)
	}
	return arr
}

func (a *App) dumateSigninOne(ctx context.Context, acct *Account, force bool) signinResult {
	now := time.Now().UnixMilli()
	today := bjDay(now, a.cfg.Loc)
	base := signinResult{ID: acct.ID, Label: acct.Label}

	// 1) 防重复
	if !force && acct.LastOkDate == today {
		return signinResult{ID: base.ID, Label: base.Label, State: "skipped", Msg: "今日已完成"}
	}

	cookies := a.dumateCookiesOf(acct)
	if !dumateHasSession(cookies) {
		acct.LastState = "token_dead"
		acct.LastMsg = "缺少登录 cookie（" + cookieBDUSS + " / " + cookieUserInfo + "），请重新绑定"
		acct.LastRun = now
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "token_dead", Msg: acct.LastMsg}
	}

	// 2) 查状态（只读；已签则不写）
	info, err := a.dumateGetBonusInfo(ctx, cookies)
	acct.LastRun = now
	if err != nil {
		state := "error"
		if isDumateTokenDead(err) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = err.Error()
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: err.Error()}
	}

	if info.HasIssued {
		acct.LastState = "already"
		acct.LastMsg = "今日已签"
		acct.LastOkDate = today
		acct.Credits = &info.TotalPoints
		if acct.Ext == nil {
			acct.Ext = map[string]any{}
		}
		acct.Ext["signedDate"] = today
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "already", Msg: "今日已签",
			Total: &info.TotalPoints}
	}

	// 3) 提交签到
	gained, claimErr := a.dumateClaimBonus(ctx, cookies)

	// 4) 复读状态：claim 报错时用它区分「被客户端抢先」与真失败
	info2, verr := a.dumateGetBonusInfo(ctx, cookies)
	if verr != nil {
		if claimErr == nil {
			// 提交成功但复读失败：按提交成功计（+500 口径）
			a.dumateMarkChecked(acct, today, &dumateBonusInfo{TotalPoints: info.TotalPoints}, dumateBonusPoints)
			p := dumateBonusPoints
			return signinResult{ID: base.ID, Label: base.Label, State: "checked",
				Msg: "+" + fmtNum(dumateBonusPoints) + " 积分（回查失败，按提交成功计）", Points: &p}
		}
		state := "error"
		if isDumateTokenDead(verr) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = verr.Error()
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: verr.Error()}
	}

	confirmed := info2.HasIssued || containsDay(info2.SignInDays, today)
	if claimErr != nil && !confirmed {
		state := "error"
		if isDumateTokenDead(claimErr) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = claimErr.Error()
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: claimErr.Error()}
	}

	if claimErr != nil && confirmed {
		// 被客户端 / 别的设备抢先签了：不记 +500（不知是否本轮发放）
		acct.LastState = "already"
		acct.LastMsg = "今日已签（其他地方已完成，已确认）"
		acct.LastOkDate = today
		acct.Credits = &info2.TotalPoints
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "already",
			Msg: acct.LastMsg, Total: &info2.TotalPoints}
	}

	// 5) 确认成功：本次数额优先用 claim 返回值，其次按余额差，最后按 500 口径
	gain := gained
	if gain <= 0 {
		if diff := info2.TotalPoints - info.TotalPoints; diff > 0 {
			gain = diff
		} else {
			gain = dumateBonusPoints
		}
	}
	a.dumateMarkChecked(acct, today, info2, gain)
	p := gain
	return signinResult{ID: base.ID, Label: base.Label, State: "checked",
		Msg: "+" + fmtNum(gain) + " 积分", Points: &p, Total: &info2.TotalPoints}
}

// dumateMarkChecked 写签到成功状态。
func (a *App) dumateMarkChecked(acct *Account, today string, info *dumateBonusInfo, gain float64) {
	acct.LastState = "checked"
	acct.LastMsg = "+" + fmtNum(gain) + " 积分"
	acct.LastOkDate = today
	credit := gain
	acct.LastCredit = &credit
	acct.TotalCredit += gain
	acct.TotalSigned++
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["signedDate"] = today
	if info != nil {
		acct.Credits = &info.TotalPoints
	}
	_ = a.dumatePut(acct)
}

func containsDay(days []string, today string) bool {
	for _, d := range days {
		if d == today {
			return true
		}
	}
	return false
}

/* ------------------------------------------------------------------ */
/* 存取（走通用层，前缀 dumate:）                                        */
/* ------------------------------------------------------------------ */

func (a *App) dumateGet(id string) (*Account, error) { return a.storeOf("dumate").Get(id) }
func (a *App) dumatePut(acct *Account) error         { return a.storeOf("dumate").Put(acct) }
func (a *App) dumateAppend(acct *Account) error      { return a.storeOf("dumate").Append(acct) }

/* ------------------------------------------------------------------ */
/* 登录：控制台粘贴 cookie → 只读验证 → 入库                             */
/* ------------------------------------------------------------------ */

type dumateLoginSession struct {
	Status    string `json:"status"`
	Label     string `json:"label"`
	AccountID string `json:"accountId"`
	Error     string `json:"error"`
	CreatedAt int64  `json:"createdAt"`
}

// dumateCheckCookieSet 绑定前的本地自检：把「缺哪条、实际解析到哪几条」讲清楚。
func dumateCheckCookieSet(cookies []dumateCookie) error {
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return errors.New("没有从粘贴内容里解析出任何 cookie：请复制 console.bce.baidu.com 请求头里的整行 Cookie" +
			"（形如 BDUSS=…; bce-user-info=…），或 DevTools 的「Copy as cURL」整段粘贴")
	}
	if !dumateHasSession(cookies) {
		var missing []string
		if cookieValueOf(cookies, cookieBDUSS) == "" {
			missing = append(missing, cookieBDUSS)
		}
		if cookieValueOf(cookies, cookieUserInfo) == "" {
			missing = append(missing, cookieUserInfo)
		}
		return fmt.Errorf("粘贴内容里缺 %s —— 这是百度智能云控制台登录态的关键 cookie（游客态没有这两条）。"+
			"本次只解析到 %d 条：%s", strings.Join(missing, " / "), len(names), strings.Join(names, ", "))
	}
	return nil
}

// dumatePersist 用验证过的 cookie 建号入库。同一身份（bce-user-info）重复绑定时只更新。
func (a *App) dumatePersist(ctx context.Context, cookies []dumateCookie) (*Account, error) {
	if err := dumateCheckCookieSet(cookies); err != nil {
		return nil, err
	}
	// 只读验证：状态接口能过登录关，cookie 才算有效
	info, err := a.dumateGetBonusInfo(ctx, cookies)
	if err != nil {
		return nil, fmt.Errorf("cookie 验证失败: %w", err)
	}
	displayName := strings.TrimSpace(cookieValueOf(cookies, cookieDispName))
	// display-name cookie 的值是 URL 编码的中文（如 %E5%AF%92%E6%9C%88），解码为可读备注
	if displayName != "" {
		if dec, derr := url.QueryUnescape(displayName); derr == nil {
			displayName = strings.TrimSpace(dec)
		}
	}
	identity := dumateIdentityOf(cookies)
	now := time.Now().UnixMilli()

	// 同账号幂等：身份相同则更新既有账号（重复粘贴同一账号的 cookie）
	if identity != "" {
		st := a.storeOf("dumate")
		if list, lerr := st.ListMeta(); lerr == nil {
			for _, meta := range list {
				existing, gerr := st.Get(meta.ID)
				if gerr != nil || existing == nil {
					continue
				}
				if asString(existing.Ext["accountId"]) == identity {
					a.dumateSaveCookies(existing, cookies)
					existing.LastState = "new"
					existing.LastMsg = "cookie 已更新"
					if displayName != "" {
						existing.Label = displayName
					}
					_ = st.Put(existing)
					return existing, nil
				}
			}
		}
	}

	id := randToken(9)
	label := displayName
	if label == "" {
		label = "DuMate-" + truncate(id, 4)
	}
	acct := &Account{
		ID:        id,
		Label:     label,
		CreatedAt: now,
		LastState: "new",
		LastMsg:   "cookie 已绑定，尚未运行",
		Ext: map[string]any{
			"cookies":   cookiesToAny(cookies),
			"accountId": identity,
		},
	}
	// 绑定即把当前状态落一份，控制台立刻有数看
	acct.Credits = &info.TotalPoints
	if info.HasIssued {
		acct.LastOkDate = bjDay(now, a.cfg.Loc)
		acct.LastState = "already"
		acct.LastMsg = "今日已签"
	}
	if err := a.dumateAppend(acct); err != nil {
		return nil, err
	}
	return acct, nil
}

/* ================================================================== */
/* 适配器                                                              */
/* ================================================================== */

type dumatePlatform struct{}

func (p *dumatePlatform) Key() string     { return "dumate" }
func (p *dumatePlatform) Label() string   { return "DuMate" }
func (p *dumatePlatform) Flow() LoginFlow { return FlowPaste }

func (p *dumatePlatform) Caps() Caps { return Caps{} }

func (p *dumatePlatform) Metrics() []Metric {
	return []Metric{{K: "totalCredit", Label: "累计积分"}, {K: "credits", Label: "签到积分"}}
}

func (p *dumatePlatform) Describe(acct *Account, v viewCtx) (string, string, string) {
	switch {
	case v.SignedToday:
		if acct.LastState == "checked" {
			return "已签", "ok", acct.LastMsg
		}
		return "已签", "ok", ""
	case acct.LastState == "token_dead":
		return "登录态失效", "bad", acct.LastMsg
	case acct.LastState == "error" && v.RanToday:
		return "签到失败", "bad", acct.LastMsg
	case acct.LastState == "rate":
		return "限流冷却", "warn", ""
	}
	return "今日未签", "idle", ""
}

func (p *dumatePlatform) StartLogin(ctx context.Context, a *App) (LoginHandle, error) {
	id := randToken(12)
	sess := &dumateLoginSession{Status: "pending", CreatedAt: time.Now().UnixMilli()}
	st := a.storeOf("dumate")
	if err := st.PutSession(id, sess, dumateLoginTTL); err != nil {
		return LoginHandle{}, err
	}
	// 记下最近一次登录会话：控制台粘贴绑定不带 id 时用「最近一次」兜底
	st.SetLatest(id, dumateLoginTTL)
	return LoginHandle{
		ID:        id,
		ExpiresAt: sess.CreatedAt + int64(dumateLoginTTL/time.Millisecond),
	}, nil
}

func (p *dumatePlatform) PollLogin(ctx context.Context, a *App, id string) (LoginPoll, error) {
	var sess dumateLoginSession
	if !a.storeOf("dumate").GetSession(id, &sess) {
		return LoginPoll{Status: "expired"}, nil
	}
	return LoginPoll{Status: orDefault(sess.Status, "pending"), ID: sess.AccountID, Label: sess.Label, Error: sess.Error}, nil
}

// CompleteLogin 控制台粘贴绑定落点：LoginInput.Text 是 cookie（整行 / cURL / JSON 均可）。
// 成功/失败都写回会话，控制台轮询立刻可见。
func (p *dumatePlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) {
	cookies := parseDumateCookies(firstNonEmpty(in.Text, in.URL))
	if len(cookies) == 0 {
		err := errors.New("没有解析到 cookie：请粘贴 console.bce.baidu.com 的整行 Cookie、cURL 命令或 cookie JSON")
		a.markDumateLoginError(id, err)
		return nil, err
	}
	acct, err := a.dumatePersist(ctx, cookies)
	if err != nil {
		a.markDumateLoginError(id, err)
		return nil, err
	}
	if id != "" {
		var sess dumateLoginSession
		if a.storeOf("dumate").GetSession(id, &sess) {
			sess.Status = "ok"
			sess.Label = acct.Label
			sess.AccountID = acct.ID
			sess.Error = ""
			_ = a.storeOf("dumate").PutSession(id, &sess, time.Minute)
		}
	}
	return &LoginOutcome{ID: acct.ID, Label: acct.Label, Via: "paste"}, nil
}

// markDumateLoginError 把失败原因写回登录会话（控制台轮询立刻可见）。
func (a *App) markDumateLoginError(id string, err error) {
	if id == "" || err == nil {
		return
	}
	var sess dumateLoginSession
	if !a.storeOf("dumate").GetSession(id, &sess) {
		return
	}
	sess.Status = "error"
	sess.Error = err.Error()
	_ = a.storeOf("dumate").PutSession(id, &sess, time.Minute)
}

// currentDumateLoginID 返回最近一次未过期的 DuMate 登录会话 id（没有则空串）。
func (a *App) currentDumateLoginID() string {
	st := a.storeOf("dumate")
	id := st.Latest()
	if id == "" || !st.HasSession(id) {
		return ""
	}
	return id
}

func (p *dumatePlatform) Signin(ctx context.Context, a *App, acct *Account, force bool) signinResult {
	return a.dumateSigninOne(ctx, acct, force)
}

// Keepalive 只读探活：GET 一次签到状态，登录态过得了就算活着。
// cookie 不轮换、也不换 app token —— 这家没有可续期的 token，硬刷只会多一条失败链路。
func (p *dumatePlatform) Keepalive(ctx context.Context, a *App, acct *Account) error {
	cookies := a.dumateCookiesOf(acct)
	if !dumateHasSession(cookies) {
		return errDumateTokenDead
	}
	if _, err := a.dumateGetBonusInfo(ctx, cookies); err != nil {
		if isDumateTokenDead(err) {
			acct.LastState = "token_dead"
			acct.LastMsg = err.Error()
			acct.LastRun = time.Now().UnixMilli()
			_ = a.dumatePut(acct)
		}
		return err
	}
	return nil
}

/* ------------------------------------------------------------------ */
/* DuMate 专属：独立会话保活（只读，每 4 小时一次）                        */
/* ------------------------------------------------------------------ */

// runDuMateSessionKeepalive 是 DuMate 的「独立会话保活」：默认每 4 小时用 cookie
// GET 一次 loginBonusInfo，把 24 小时内的最大空闲间隔压到 4 小时。
//
// 设计约束（改动前先读）：
//  1. **只读、幂等、无副作用**：绝不发 POST /loginBonus（不签到），不写积分 /
//     cookie / 签到日期，也不碰 LastOkDate —— 对上游、对本地都是纯读；
//  2. **不换 app token**：这家的会话就是 Cookie，token 与签到无关。旧实现每次保活
//     都去 /app/token/get 换 token，多一条会失败的链路，已删除（对齐 SigninHub）；
//  3. 只遍历 dumate 平台自己的账号存储，绝不给 Trae / WorkBuddy / Qoder 发任何请求；
//  4. 唯一写操作：cookie 已失效（登录页 / redirect）时标 token_dead，提示重新绑定。
func (a *App) runDuMateSessionKeepalive(ctx context.Context) {
	logf("🔁 DuMate 会话保活开始（只读 loginBonusInfo，每 %d 小时一次）", a.cfg.duMateKeepaliveIntervalHours())
	started := time.Now()

	st := a.storeOf("dumate")
	list, err := st.ListMeta()
	if err != nil {
		logf("   ! dumate 读取账号列表失败: %s", err.Error())
		return
	}

	alive, dead, failed, skipped := 0, 0, 0, 0
	for _, meta := range list {
		acct, gerr := st.Get(meta.ID)
		if gerr != nil || acct == nil {
			continue
		}
		cookies := a.dumateCookiesOf(acct)
		if !dumateHasSession(cookies) {
			// 登录态不完整：保持只读，一个字节都不写（是否标 token_dead 交给签到流程判断）
			skipped++
			continue
		}
		if _, kerr := a.dumateGetBonusInfo(ctx, cookies); kerr != nil {
			if isDumateTokenDead(kerr) {
				acct.LastState = "token_dead"
				acct.LastMsg = kerr.Error()
				acct.LastRun = time.Now().UnixMilli()
				_ = a.dumatePut(acct)
				dead++
				logf("   ! DuMate %s: %s", acct.Label, acct.LastMsg)
				continue
			}
			failed++
			logf("   ! DuMate %s: %s", acct.Label, kerr.Error())
			continue
		}
		alive++
	}

	logf("🔁 DuMate 会话保活结束：存活 %d · 失效 %d · 失败 %d · 跳过 %d，用时 %.1fs",
		alive, dead, failed, skipped, time.Since(started).Seconds())
}
