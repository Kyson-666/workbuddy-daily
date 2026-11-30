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
/* DuMate（百度搭子）—— 浏览器扩展回传 cookie / 签到 / 积分               */
/*                                                                    */
/* 签到接口已实际拆解本地客户端确认（见 testdata/dumate-stage0-findings.md）： */
/*   - 签到与积分都走 console.bce.baidu.com，Cookie 认证，不需要 app token */
/*   - 签到 = POST /api/dumate/points/loginBonus（每日 +500）            */
/*   - 状态 = GET  /api/dumate/points/loginBonusInfo                    */
/* 上游接口变了只改这个文件顶部的常量块与解析函数。                        */
/* ================================================================== */

const (
	dumateConsoleBase = "https://console.bce.baidu.com"

	epDumateLoginBonus     = "/api/dumate/points/loginBonus"
	epDumateLoginBonusInfo = "/api/dumate/points/loginBonusInfo"
	epDumateTokenGet       = "/api/dumate/app/token/get"
	epDumateQuotaOverview  = "/api/dumate/points/quotaOverview"

	dumateUA       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"
	dumateReferer  = "https://console.bce.baidu.com/dumate/"
	dumateTimeout  = 20 * time.Second
	dumateLoginTTL = 30 * time.Minute

	// 签到奖励固定 500 积分/次（前端 totalPoints += 500 实测口径）
	dumateBonusPoints = 500.0

	// cookie 最小集：缺失时视为登录态不完整
	cookieSession     = "bce-session"
	cookieSessionID   = "bce-sessionid"
	cookieAccountID   = "bce-login-accountid"
	cookieDisplayName = "bce-login-display-name"
)

// dumateConsole 供单测指向假服务
var dumateConsole = dumateConsoleBase

// dumateCookie 是扩展回传的 cookie 数组元素，格式与 dumate-proxy 导出兼容。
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

// parseDumateCookies 宽松解析扩展回传 / 手动粘贴的 cookie。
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

func (a *App) dumateHeaders(cookies []dumateCookie) map[string]string {
	return map[string]string{
		"Cookie":     cookieHeaderOf(cookies),
		"Accept":     "application/json, text/plain, */*",
		"User-Agent": dumateUA,
		"Referer":    dumateReferer,
	}
}

func dumateErrText(res httpResult, prefix string) string {
	// code 可能是数字（0）或字符串（InternalServerError），宽松处理
	code := asString(jget(res.JSON, "code"))
	msg := ""
	if m := jget(res.JSON, "message"); m != nil {
		if s := asString(m); s != "" {
			msg = s
		} else if g := asString(jget(m, "global")); g != "" {
			msg = g
		}
	}
	if msg == "" {
		msg = firstNonEmpty(asString(jget(res.JSON, "msg")), asString(jget(res.JSON, "error")))
	}
	if msg == "" {
		msg = truncate(res.Text, 120)
	}
	return fmt.Sprintf("%s HTTP %d code=%s %s", prefix, res.Status, code, msg)
}

/* ------------------------------------------------------------------ */
/* 上游调用                                                             */
/* ------------------------------------------------------------------ */

// dumateGetBonusInfo 查签到状态；code==0 视为成功。
func (a *App) dumateGetBonusInfo(ctx context.Context, cookies []dumateCookie) (*dumateBonusInfo, error) {
	res, err := doJSON(ctx, http.MethodGet, dumateConsole+epDumateLoginBonusInfo, a.dumateHeaders(cookies), nil, dumateTimeout)
	if err != nil {
		return nil, err
	}
	if res.Status == 401 || res.Status == 403 {
		return nil, errDumateTokenDead
	}
	if dumateLooksLikeLoginPage(res) {
		return nil, dumateLoginRedirectErr()
	}
	if res.Status != 200 || asFloat0(jget(res.JSON, "code")) != 0 {
		return nil, errors.New(dumateErrText(res, "查询签到状态失败"))
	}
	root := jget(res.JSON, "result")
	if root == nil {
		return nil, errors.New("签到状态响应缺少 result")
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

// dumateLooksLikeLoginPage 判断这次上游响应是不是「无效登录态 → 被重定向到百度登录页」。
//
// 实测（2026-11-17）：无有效 cookie 时，console.bce.baidu.com 的 /api/dumate/** 一律
// 返回 302 → https://login.bce.baidu.com?redirect=…；Go 的 http 客户端默认跟随跳转，
// 最终拿到 **200 + text/html 登录页**。此时既没有 code 字段（被当成 0），也没有 result，
// 若按「成功但缺字段」处理，用户只会看到「缺少 token 字段」这种毫无指向的报错。
func dumateLooksLikeLoginPage(res httpResult) bool {
	if res.JSON != nil || res.Status != 200 {
		return false
	}
	t := strings.ToLower(res.Text)
	return strings.Contains(t, "<html") || strings.Contains(t, "login.bce.baidu.com")
}

// dumateLoginRedirectErr 把「被重定向到登录页」归一到既有的 token_dead 语义：
// 控制台会显示「登录态失效」、签到会走重新登录提示，而不是抛一个含糊错误。
func dumateLoginRedirectErr() error {
	return fmt.Errorf("%w（上游把请求重定向到了百度登录页，返回的不是 JSON）", errDumateTokenDead)
}

// dumateClaimBonus 提交签到。返回 code 与错误；上游对重复签到给字符串 code，
// 由调用方复读 loginBonusInfo 兜底判定。
func (a *App) dumateClaimBonus(ctx context.Context, cookies []dumateCookie) (int, error) {
	res, err := doJSON(ctx, http.MethodPost, dumateConsole+epDumateLoginBonus, a.dumateHeaders(cookies), map[string]any{}, dumateTimeout)
	if err != nil {
		return -1, err
	}
	if res.Status == 401 || res.Status == 403 {
		return -1, errDumateTokenDead
	}
	if dumateLooksLikeLoginPage(res) {
		return -1, dumateLoginRedirectErr()
	}
	if res.Status != 200 {
		return -1, errors.New(dumateErrText(res, "签到请求失败"))
	}
	codeF, hasCode := asFloat(jget(res.JSON, "code"))
	success := asBool(jget(res.JSON, "success"))
	switch {
	case hasCode && codeF == 0 && success:
		return 0, nil
	case hasCode && codeF == 0 && res.JSON != nil && !hasKey(res.JSON, "success"):
		// 有的版本没有 success 字段，code==0 即成功
		return 0, nil
	default:
		return -1, errors.New(dumateErrText(res, "签到未成功"))
	}
}

// dumateFetchAppToken 用 cookie 换 app token（登录验证 + Keepalive 用）。
func (a *App) dumateFetchAppToken(ctx context.Context, cookies []dumateCookie) (token string, expiredAt int64, accountID string, err error) {
	res, err := doJSON(ctx, http.MethodGet, dumateConsole+epDumateTokenGet, a.dumateHeaders(cookies), nil, dumateTimeout)
	if err != nil {
		return "", 0, "", err
	}
	if res.Status == 401 || res.Status == 403 {
		return "", 0, "", errDumateTokenDead
	}
	if dumateLooksLikeLoginPage(res) {
		return "", 0, "", dumateLoginRedirectErr()
	}
	if res.Status != 200 || asFloat0(jget(res.JSON, "code")) != 0 {
		return "", 0, "", errors.New(dumateErrText(res, "换取 token 失败"))
	}
	result := jget(res.JSON, "result")
	token = asString(jget(result, "token"))
	if token == "" {
		// 上游 200 + code=0 却不给 token：基本只有一种解释 —— cookie 不是有效的控制台登录态。
		// 把上游原文一起抛出来，别让用户对着「缺少 token 字段」猜。
		return "", 0, "", fmt.Errorf(
			"上游没有下发 token（HTTP %d，code=%s），说明这组 cookie 不被百度控制台认作登录态。"+
				"常见原因：① 没在 console.bce.baidu.com 真正登录（缺 bce-session）；"+
				"② Cookie 来自别的域名（login./passport./hm.baidu.com）；③ 账号类型不符。"+
				"上游原文：%s",
			res.Status, asString(jget(res.JSON, "code")), truncate(res.Text, 200))
	}
	// expired_at 是 ISO 字符串，解析失败则默认 8h
	if s := asString(jget(result, "expired_at")); s != "" {
		if t, perr := time.Parse(time.RFC3339, s); perr == nil {
			expiredAt = t.Unix()
		}
	}
	if expiredAt == 0 {
		expiredAt = time.Now().Unix() + 8*3600
	}
	accountID = cookieValueOf(cookies, cookieAccountID)
	return token, expiredAt, accountID, nil
}

// hasKey 判断 JSON 对象是否含有某键（code==0 且无 success 字段时的成功判定兜底）。
func hasKey(v any, key string) bool {
	m := asMap(v)
	if m == nil {
		return false
	}
	if _, ok := m[key]; ok {
		return true
	}
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// errDumateTokenDead 标记登录态失效。
var errDumateTokenDead = errors.New("dumate: 登录态已失效，请重新登录")

func isDumateTokenDead(err error) bool { return errors.Is(err, errDumateTokenDead) }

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
	// 存回 Ext 时用通用 map 形态，保持 JSON 往返稳定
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
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["cookies"] = arr
}

func (a *App) dumateRefreshToken(ctx context.Context, acct *Account) error {
	cookies := a.dumateCookiesOf(acct)
	if !cookieHas(cookies, cookieSession) && !cookieHas(cookies, cookieSessionID) {
		return errDumateTokenDead
	}
	token, expiredAt, accountID, err := a.dumateFetchAppToken(ctx, cookies)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	acct.AccessToken = token
	acct.AccessExp = expiredAt
	acct.TokenRefreshedAt = now
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["tokenExpiresAt"] = expiredAt * 1000
	if accountID != "" {
		acct.Ext["accountId"] = accountID
	}
	// 令牌链不能断：更新立即落盘
	return a.dumatePut(acct)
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
	if !cookieHas(cookies, cookieSession) && !cookieHas(cookies, cookieSessionID) {
		acct.LastState = "token_dead"
		acct.LastMsg = "缺少登录 cookie（bce-session / bce-sessionid），请重新登录"
		acct.LastRun = now
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "token_dead", Msg: acct.LastMsg}
	}

	// 2) 查签到状态
	info, err := a.dumateGetBonusInfo(ctx, cookies)
	if err != nil {
		state := "error"
		if isDumateTokenDead(err) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = err.Error()
		acct.LastRun = now
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: err.Error()}
	}
	acct.LastRun = now

	// 3) 今日已签（硬规则：hasIssued==true 不调 POST）
	if info.HasIssued {
		acct.LastState = "already"
		acct.LastMsg = "今日已签"
		acct.LastOkDate = today
		if acct.Ext == nil {
			acct.Ext = map[string]any{}
		}
		acct.Ext["signedDate"] = today
		acct.Credits = &info.TotalPoints
		_ = a.dumatePut(acct)
		bonus := dumateBonusPoints
		return signinResult{ID: base.ID, Label: base.Label, State: "already", Msg: "今日已签",
			Points: &bonus, Total: &info.TotalPoints}
	}

	// 4) 提交签到（非 429 错误重试 2 次）
	var claimErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}
		_, claimErr = a.dumateClaimBonus(ctx, cookies)
		if claimErr == nil {
			break
		}
		// 429 不重试，直接冷却
		if strings.Contains(claimErr.Error(), "HTTP 429") {
			mins := 55
			acct.CooldownUntil = now + int64(mins)*60000
			acct.LastState = "rate"
			acct.LastMsg = "签到限流，冷却约 " + fmtNum(float64(mins)) + " 分钟"
			_ = a.dumatePut(acct)
			return signinResult{ID: base.ID, Label: base.Label, State: "rate", Msg: acct.LastMsg}
		}
	}

	// 5) 复读验证：POST 报错时先确认是否「已被抢先签到」（上游对重复签到报 InternalServerError）
	info2, verr := a.dumateGetBonusInfo(ctx, cookies)
	if verr != nil {
		// 复读失败但 claim 成功：按成功记，积分按 +500
		if claimErr == nil {
			a.dumateMarkChecked(acct, today, info, dumateBonusPoints)
			bonus := dumateBonusPoints
			return signinResult{ID: base.ID, Label: base.Label, State: "checked",
				Msg: "+" + fmtNum(dumateBonusPoints) + " 积分（回查失败，按提交成功计）", Points: &bonus}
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

	todayStr := today
	confirmed := info2.HasIssued || containsDay(info2.SignInDays, todayStr)
	if claimErr != nil && !confirmed {
		// POST 失败且复读确认未签 → error（重试耗尽）
		acct.LastState = "error"
		acct.LastMsg = claimErr.Error()
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "error", Msg: acct.LastMsg}
	}

	// 6) 已确认签上（POST 成功，或 POST 报错但复读确认已签=被客户端抢先）
	if claimErr != nil && confirmed {
		// 被抢先：不记 +500（不知是否本轮发放），按 already
		acct.LastState = "already"
		acct.LastMsg = "今日已签（客户端抢先完成，已确认）"
		acct.LastOkDate = today
		if acct.Ext == nil {
			acct.Ext = map[string]any{}
		}
		acct.Ext["signedDate"] = today
		acct.Credits = &info2.TotalPoints
		_ = a.dumatePut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "already", Msg: acct.LastMsg, Total: &info2.TotalPoints}
	}

	gain := info2.TotalPoints - info.TotalPoints
	if gain <= 0 {
		gain = dumateBonusPoints
	}
	a.dumateMarkChecked(acct, today, info2, gain)
	msg := "+" + fmtNum(gain) + " 积分"
	return signinResult{ID: base.ID, Label: base.Label, State: "checked", Msg: msg, Points: &gain, Total: &info2.TotalPoints}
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
	acct.Credits = &info.TotalPoints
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
/* 登录：扩展回传 cookie → 换 token 验证 → 入库                          */
/* ------------------------------------------------------------------ */

type dumateLoginSession struct {
	Status    string `json:"status"`
	Label     string `json:"label"`
	AccountID string `json:"accountId"`
	Error     string `json:"error"`
	CreatedAt int64  `json:"createdAt"`
}

// dumateCheckCookieSet 绑定前的本地自检：先把「缺哪条、实际解析到哪几条」讲清楚，
// 而不是把上游含糊的「没有 token」直接甩给用户。
func dumateCheckCookieSet(cookies []dumateCookie) error {
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return errors.New("没有从粘贴内容里解析出任何 cookie：请复制 console.bce.baidu.com 请求头里的整行 Cookie" +
			"（形如 bce-session=…; bce-sessionid=…），或直接用 DevTools 的「Copy as cURL」整段粘贴")
	}
	if !cookieHas(cookies, cookieSession) && !cookieHas(cookies, cookieSessionID) {
		return fmt.Errorf("粘贴内容里缺 %s / %s —— 这是百度控制台登录态的关键 cookie，缺了必然换不到 token。"+
			"本次只解析到 %d 条：%s",
			cookieSession, cookieSessionID, len(names), strings.Join(names, ", "))
	}
	return nil
}

// dumatePersist 用验证过的 cookie 建号入库。重复 accountId 时更新既有账号的 cookie。
func (a *App) dumatePersist(ctx context.Context, cookies []dumateCookie) (*Account, error) {
	if err := dumateCheckCookieSet(cookies); err != nil {
		return nil, err
	}
	token, expiredAt, accountID, err := a.dumateFetchAppToken(ctx, cookies)
	if err != nil {
		return nil, fmt.Errorf("cookie 验证失败: %w", err)
	}
	displayName := strings.TrimSpace(cookieValueOf(cookies, cookieDisplayName))
	// display-name cookie 的值是 URL 编码的中文（如 %E5%AF%92%E6%9C%88），解码为可读备注
	if displayName != "" {
		if dec, derr := url.QueryUnescape(displayName); derr == nil {
			displayName = strings.TrimSpace(dec)
		}
	}
	now := time.Now().UnixMilli()

	// 同账号幂等：accountId 相同则更新既有账号（扩展重复登录同一账号）
	if accountID != "" {
		st := a.storeOf("dumate")
		if list, lerr := st.ListMeta(); lerr == nil {
			for _, meta := range list {
				existing, gerr := st.Get(meta.ID)
				if gerr != nil || existing == nil {
					continue
				}
				if asString(jget(map[string]any{"v": existing.Ext["accountId"]}, "v")) == accountID {
					a.dumateSaveCookies(existing, cookies)
					existing.AccessToken = token
					existing.AccessExp = expiredAt
					existing.TokenRefreshedAt = now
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
		ID:               id,
		Label:            label,
		AccessToken:      token,
		AccessExp:        expiredAt,
		TokenRefreshedAt: now,
		CreatedAt:        now,
		LastState:        "new",
		LastMsg:          "扩展登录，尚未运行",
		Ext: map[string]any{
			"cookies":        cookiesToAny(cookies),
			"accountId":      accountID,
			"displayName":    displayName,
			"tokenExpiresAt": expiredAt * 1000,
		},
	}
	if err := a.dumateAppend(acct); err != nil {
		return nil, err
	}
	return acct, nil
}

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

/* ================================================================== */
/* 适配器                                                              */
/* ================================================================== */

type dumatePlatform struct{}

func (p *dumatePlatform) Key() string     { return "dumate" }
func (p *dumatePlatform) Label() string   { return "DuMate" }
func (p *dumatePlatform) Flow() LoginFlow { return FlowExt }

func (p *dumatePlatform) Caps() Caps { return Caps{Credits: true} }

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
	// 记下最近一次登录会话：扩展回传时若没带 id（旧版扩展），服务端用「最近一次」兜底，
	// 控制台的 /login/poll 轮询才能拿到回调；另开放 GET /login/current 供扩展显式取。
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

// CompleteLogin 扩展回传落点：LoginInput.Text 是 cookie JSON（数组或 {cookies:[...]}）。
//
// id 是控制台「添加账号」创建的登录会话（扩展回传时通过 body.id 带入；旧版扩展不带时
// 由 handleLoginClaim 用「最近一次会话」兜底）。带上 id 时，成功/失败都会写回该会话，
// 控制台的 /login/poll 轮询立刻有回调——不再出现「登录失败了但页面干等 30 分钟」。
func (p *dumatePlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) {
	cookies := parseDumateCookies(firstNonEmpty(in.Text, in.URL))
	if len(cookies) == 0 {
		a.markDumateLoginError(id, errors.New("没有解析到 cookie，请通过 DuMate 登录扩展登录，或粘贴 cookie JSON"))
		return nil, errors.New("没有解析到 cookie，请通过 DuMate 登录扩展登录，或粘贴 cookie JSON")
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
	return &LoginOutcome{ID: acct.ID, Label: acct.Label, Via: "extension"}, nil
}

// markDumateLoginError 把失败原因写回登录会话（控制台轮询立刻可见）。
// 没有 id 或会话已过期时静默跳过——不影响回传本身的错误返回。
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

// Keepalive 只刷 app token（cookie 不轮换，不会导致客户端掉线）。
func (p *dumatePlatform) Keepalive(ctx context.Context, a *App, acct *Account) error {
	return a.dumatePlatformKeepalive(acct)
}

// dumatePlatformKeepalive 便捷入口（单测与接口共用）。
func (a *App) dumatePlatformKeepalive(acct *Account) error {
	now := time.Now().UnixMilli()
	if acct.AccessToken != "" && acct.AccessExp > 0 && acct.AccessExp*1000-now > keepaliveMarginMS {
		return nil
	}
	return a.dumateRefreshToken(context.Background(), acct)
}

/* ------------------------------------------------------------------ */
/* DuMate 专属：独立会话保活（只读）                                      */
/* ------------------------------------------------------------------ */

// runDuMateSessionKeepalive 是 DuMate 的「独立会话保活」：固定每 4 小时（每天 6 次）
// 用 cookie 打一次 GET /api/dumate/points/loginBonusInfo，把 24 小时内的最大间隔压到 4 小时。
//
// 设计约束（改动前先读这里）：
//  1. 只读、幂等、无副作用：绝不发 POST /loginBonus（不签到），不写积分 / cookie /
//     签到日期，也不碰 LastOkDate —— 它对上游和对本地下游都是纯读；
//  2. 默认顺带用 cookie 换一次 app token（DUMATE_KEEPALIVE_REFRESH_TOKEN，可关）。
//     这是 2026-11-17 对齐 buddy-proxy 的关键改动：buddy-proxy 的 DuMate 账号「不掉线」
//     的机制正是「token 只是缓存，临期就用 cookie 重换」（其 5 分钟巡检 + 请求前防线）。
//     换 token 走 GET app/token/get，上游无任何写操作，与只读约束不冲突；
//     它顺手解决两件事：① app token 8 小时过期后不再是死档（登录时换一次就再也不换）；
//     ② console 会话持续被使用，不会因空闲窗口悄悄失效。
//  3. 只遍历 dumate 平台自己的账号存储，绝不给 Trae / WorkBuddy / Qoder 发任何请求
//     —— 那三个平台的令牌是轮换制，多发一次就可能把它们带进限流；
//  4. 唯一例外：cookie 已失效（上游 401/403 或 302 跳登录页）时按现状标 token_dead，
//     提示「请重新登录」，只写 LastState / LastMsg / LastRun 三个字段，不触发登出。
//  5. 换 token 若失败但**不是**登录态失效（上游抽风、限流等），不标 token_dead：
//     活性判定以只读 bonusInfo 为准，token 失败只记日志，绝不冤枉账号。
func (a *App) runDuMateSessionKeepalive(ctx context.Context) {
	logf("🔁 DuMate 会话保活开始（%s，每 %d 小时一次）",
		map[bool]string{true: "换 token + 只读 loginBonusInfo", false: "只读 loginBonusInfo"}[a.cfg.DuMateKeepaliveRefreshToken],
		a.cfg.duMateKeepaliveIntervalHours())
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
		if !cookieHas(cookies, cookieSession) && !cookieHas(cookies, cookieSessionID) {
			// 登录态不完整：保持只读，一个字节都不写（是否标 token_dead 交给签到流程判断）
			skipped++
			continue
		}

		// 1) 换 app token（对齐 buddy-proxy 巡检；可用 env 关闭）
		if a.cfg.DuMateKeepaliveRefreshToken {
			if terr := a.dumateRefreshToken(ctx, acct); terr != nil {
				if isDumateTokenDead(terr) {
					acct.LastState = "token_dead"
					acct.LastMsg = terr.Error()
					acct.LastRun = time.Now().UnixMilli()
					_ = a.dumatePut(acct)
					dead++
					logf("   ! DuMate %s: %s", acct.Label, acct.LastMsg)
					continue
				}
				// 非登录态类失败：不标死，继续用只读 bonusInfo 判定活性
				failed++
				logf("   ! DuMate %s 换取 token 失败（不影响活性判定）：%s", acct.Label, terr.Error())
			}
		}

		// 2) 只读探活（主判据）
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
