package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

/* ================================================================== */
/* 讯飞 Loomy workspace 协议（v2，R1-R5 实测修订后统一走此协议）           */
/*                                                                    */
/* · 基址 LOOMY_API_BASE（默认 https://loomy.xunfei.cn），前缀 /api/workspace/ */
/* · 认证两种方式：                                                     */
/*     - token 模式：请求头 `token: <session>`（密码登录 / 粘贴 session） */
/*     - cookie 模式：请求头 `Cookie: <jar>`（粘贴 Cookie）               */
/* · v2 请求头只带：token / Cookie、X-Loomy-Client、Accept；有 body 加    */
/*   Content-Type，非 GET/HEAD 加 Origin；**不带** Authorization /        */
/*   loomy-version / macOS UA。                                          */
/* · 统一信封 {"success":bool,"data":{...},"code":"...","error":"..."} */
/* · 写操作（sms-challenges / sms-code / login / daily-check-in /       */
/*   first-login / cancel）一律不重试；只读最多重试一次                   */
/* · claimToken / challengeId / messageId 只存服务端会话，绝不回前端、   */
/*   绝不进日志与错误文案。                                              */
/*                                                                    */
/* 注意：短信挑战（sms2）流程前端已按 §3.4 契约接线，后端保留实现；        */
/* **该流程未经真实账号端到端实测**（需人机验证页交互），见最终报告限制。  */
/* ================================================================== */

const (
	loomyV2Prefix       = "/api/workspace/"
	loomyV2Timeout      = 20 * time.Second
	loomyV2PollMS       = 2000
	loomyV2ChallengeTTL = 10 * time.Minute
	loomyV2StatusPath   = "/api/workspace/auth/sms-verification"
)

// 测试可直接覆盖这两个包变量指向 httptest。
var (
	loomyV2API      = envOr("LOOMY_API_BASE", "https://loomy.xunfei.cn")
	loomyV2Identity = envOr("LOOMY_CLIENT_IDENTITY", "loomy-desktop/2.0.2")
)

var (
	loomyV2PhoneRe = regexp.MustCompile(`^1[3-9]\d{9}$`)
	loomyV2CodeRe  = regexp.MustCompile(`^\d{6}$`)
)

/* ------------------------------------------------------------------ */
/* Cookie 罐                                                            */
/* ------------------------------------------------------------------ */

type loomyV2Jar struct {
	cookies map[string]string
}

func newLoomyV2Jar(serialized string) *loomyV2Jar {
	j := &loomyV2Jar{cookies: map[string]string{}}
	for _, part := range strings.Split(serialized, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.Index(part, "="); i > 0 {
			j.cookies[strings.TrimSpace(part[:i])] = strings.TrimSpace(part[i+1:])
		}
	}
	return j
}

// addFromResponse 解析响应里全部 Set-Cookie：Max-Age=0 或 Expires 已过期 → 删除，否则覆盖。
func (j *loomyV2Jar) addFromResponse(resp *http.Response) {
	if resp == nil {
		return
	}
	for _, sc := range resp.Header.Values("Set-Cookie") {
		seg := strings.SplitN(sc, ";", 2)[0]
		eq := strings.Index(seg, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(seg[:eq])
		val := strings.TrimSpace(seg[eq+1:])
		lower := strings.ToLower(sc)
		if strings.Contains(lower, "max-age=0") {
			delete(j.cookies, name)
			continue
		}
		if exp, ok := loomyV2CookieExpires(sc); ok && time.Now().After(exp) {
			delete(j.cookies, name)
			continue
		}
		j.cookies[name] = val
	}
}

// String 按 name 升序序列化为 Cookie 请求头值。
func (j *loomyV2Jar) String() string {
	names := make([]string, 0, len(j.cookies))
	for k := range j.cookies {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+"="+j.cookies[k])
	}
	return strings.Join(parts, "; ")
}

func loomyV2CookieExpires(sc string) (time.Time, bool) {
	for _, part := range strings.Split(sc, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "expires=") {
			t, err := http.ParseTime(strings.TrimSpace(part[8:]))
			if err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

/* ------------------------------------------------------------------ */
/* 客户端（token / cookie 双认证）                                        */
/* ------------------------------------------------------------------ */

type loomyV2Result struct {
	Status     int
	JSON       any
	Text       string
	SetCookies []string
}

type loomyV2Client struct {
	base     string
	identity string
	authKind string // token | cookie
	token    string
	jar      *loomyV2Jar
	timeout  time.Duration
}

func newLoomyV2TokenClient(session string) *loomyV2Client {
	return &loomyV2Client{
		base:     strings.TrimRight(loomyV2API, "/"),
		identity: loomyV2Identity,
		authKind: "token",
		token:    strings.TrimSpace(session),
		jar:      newLoomyV2Jar(""),
		timeout:  loomyV2Timeout,
	}
}

func newLoomyV2CookieClient(cookie string) *loomyV2Client {
	return &loomyV2Client{
		base:     strings.TrimRight(loomyV2API, "/"),
		identity: loomyV2Identity,
		authKind: "cookie",
		jar:      newLoomyV2Jar(cookie),
		timeout:  loomyV2Timeout,
	}
}

func (c *loomyV2Client) origin() string {
	u, err := url.Parse(c.base)
	if err != nil || u.Scheme == "" {
		return c.base
	}
	return u.Scheme + "://" + u.Host
}

func (c *loomyV2Client) do(ctx context.Context, method, path string, body any, retryable bool) (loomyV2Result, error) {
	var raw []byte
	if body != nil && method != http.MethodGet {
		b, err := json.Marshal(body)
		if err != nil {
			return loomyV2Result{}, err
		}
		raw = b
	}
	urlStr := c.base + loomyV2Prefix + strings.TrimPrefix(path, "/")

	for attempt := 0; attempt <= 1; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, urlStr, bytes.NewReader(raw))
		if err != nil {
			return loomyV2Result{}, err
		}
		if raw != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Loomy-Client", c.identity)
		switch c.authKind {
		case "token":
			if c.token != "" {
				req.Header.Set("token", c.token)
			}
		case "cookie":
			if ck := c.jar.String(); ck != "" {
				req.Header.Set("Cookie", ck)
			}
		}
		if method != http.MethodGet && method != http.MethodHead {
			req.Header.Set("Origin", c.origin())
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			if retryable && attempt == 0 {
				continue
			}
			return loomyV2Result{}, &loomyV2Error{Kind: "error", Msg: "连接 Loomy 服务失败：请稍后重试", Code: "NETWORK"}
		}
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		c.jar.addFromResponse(resp)

		res := loomyV2Result{Status: resp.StatusCode, Text: string(rawBody), SetCookies: resp.Header.Values("Set-Cookie")}
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil {
			res.JSON = v
		}
		if res.Status >= 500 && retryable && attempt == 0 {
			continue
		}
		return res, nil
	}
	return loomyV2Result{}, &loomyV2Error{Kind: "error", Msg: "连接 Loomy 服务失败：请稍后重试", Code: "NETWORK"}
}

/* ------------------------------------------------------------------ */
/* 信封与错误分类                                                        */
/* ------------------------------------------------------------------ */

type loomyV2Envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Code    string          `json:"code"`
	Error   string          `json:"error"`
	Domain  string          `json:"domain"`
}

type loomyV2Error struct {
	Msg  string
	Code string
	Kind string // token_dead / error
	Err  error
}

func (e *loomyV2Error) Error() string { return e.Msg }
func (e *loomyV2Error) Unwrap() error { return e.Err }

func isLoomyV2TokenDead(err error) bool {
	var e *loomyV2Error
	return errors.As(err, &e) && e.Kind == "token_dead"
}

func (c *loomyV2Client) classify(res loomyV2Result) (*loomyV2Envelope, error) {
	env := &loomyV2Envelope{}
	if res.JSON != nil {
		if b, err := json.Marshal(res.JSON); err == nil {
			_ = json.Unmarshal(b, env)
		}
	}

	switch {
	case res.Status == 401 || env.Code == "UNAUTHENTICATED":
		return env, &loomyV2Error{Kind: "token_dead", Msg: "登录态已失效，请重新绑定 Loomy 会话", Code: env.Code}
	case res.Status == 409 && env.Code == "FREE_REWARD_VERIFICATION_REQUIRED":
		return env, &loomyV2Error{Kind: "error", Msg: "签到需要完成安全验证（人机验证/设备取证），请在 Loomy 客户端完成一次验证后重试", Code: env.Code}
	case env.Code == "FREE_REWARD_REJECTED":
		return env, &loomyV2Error{Kind: "error", Msg: "账号暂不满足领取条件", Code: env.Code}
	case res.Status == 429:
		return env, &loomyV2Error{Kind: "error", Msg: "接口限流，请稍后再试", Code: env.Code}
	}

	if env.Success {
		return env, nil
	}
	msg := firstNonEmpty(env.Error, truncate(res.Text, 120))
	if msg == "" {
		msg = "上游返回异常"
	}
	msg = loomyRedact(msg)
	if env.Code != "" {
		msg = fmt.Sprintf("%s（code=%s）", msg, env.Code)
	}
	return env, &loomyV2Error{Kind: "error", Msg: msg, Code: env.Code}
}

func loomyV2DataMap(env *loomyV2Envelope) map[string]any {
	if env == nil || len(env.Data) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(env.Data, &m) != nil {
		return nil
	}
	return m
}

/* ------------------------------------------------------------------ */
/* 上游接口（只读 retryable=true，写操作 retryable=false）               */
/* ------------------------------------------------------------------ */

func (c *loomyV2Client) me(ctx context.Context) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodGet, "auth/me", nil, true)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) pointsSummary(ctx context.Context) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodGet, "auth/points-summary", nil, true)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) dailyCheckIn(ctx context.Context, today string) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodPost, "points/daily-check-in", map[string]any{"businessDate": today}, false)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) firstLogin(ctx context.Context) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodPost, "points/first-login", map[string]any{}, false)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) startChallenge(ctx context.Context, phone string) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodPost, "auth/sms-challenges",
		map[string]any{"phone": phone, "purpose": "sms_login"}, false)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) challengeStatus(ctx context.Context, challengeID, claimToken string) (map[string]any, error) {
	path := "auth/sms-challenges/" + challengeID + "/status"
	res, err := c.do(ctx, http.MethodPost, path, map[string]any{"claimToken": claimToken}, true)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) sendSmsCode(ctx context.Context, phone, challengeID, claimToken string) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodPost, "auth/sms-code",
		map[string]any{"phone": phone, "challengeId": challengeID, "claimToken": claimToken}, false)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

func (c *loomyV2Client) login(ctx context.Context, phone, code, messageID string) (map[string]any, error) {
	res, err := c.do(ctx, http.MethodPost, "auth/login",
		map[string]any{"phone": phone, "code": code, "messageId": messageID}, false)
	if err != nil {
		return nil, err
	}
	env, err := c.classify(res)
	if err != nil {
		return nil, err
	}
	return loomyV2DataMap(env), nil
}

/* ------------------------------------------------------------------ */
/* 小工具                                                                */
/* ------------------------------------------------------------------ */

func loomyV2Int64(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		n, _ := x.Int64()
		return n
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return int64(f)
	}
	return 0
}

// loomyV2NormalizeTimeMs 把上游时间戳归一为毫秒（小于 1e12 视为秒）。
func loomyV2NormalizeTimeMs(v any) int64 {
	n := loomyV2Int64(v)
	if n > 0 && n < 1_000_000_000_000 {
		return n * 1000
	}
	return n
}

// loomyV2ValidateVerificationURL 校验验证页链接：同源相对路径、path 恰为短信验证页、
// hash 同时含 challengeId 与 pageToken。返回给前端的是 <base><verificationUrl> 绝对地址。
func loomyV2ValidateVerificationURL(base, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("挑战发起失败：上游未返回验证链接")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("验证链接格式不正确")
	}
	if u.Scheme != "" || u.Host != "" {
		return "", errors.New("验证链接必须为站内相对路径")
	}
	if u.Path != loomyV2StatusPath {
		return "", errors.New("验证链接路径非法")
	}
	if !strings.Contains(u.Fragment, "challengeId=") || !strings.Contains(u.Fragment, "pageToken=") {
		return "", errors.New("验证链接缺少必要参数")
	}
	return strings.TrimRight(base, "/") + raw, nil
}

func loomyV2NormalizeCookie(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToLower(s), "cookie:") {
		s = strings.TrimSpace(s[len("cookie:"):])
	}
	parts := strings.Split(s, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

// loomyV2MaskedPhone 138****0000 形式脱敏手机号。
func loomyV2MaskedPhone(phone string) string {
	p := loomyNormalizePhone(phone)
	if len(p) != 11 {
		return "Loomy 账号"
	}
	return p[:3] + "****" + p[7:]
}

/* ------------------------------------------------------------------ */
/* 短信挑战服务端状态（存加密会话 KV，key = sms2:<handle>）                */
/* 【未实测】流程保留实现，见文件头注释与最终报告限制。                     */
/* ------------------------------------------------------------------ */

type loomyV2ChallengeState struct {
	Phone        string `json:"phone"`
	ChallengeID  string `json:"challengeId"`
	ClaimToken   string `json:"claimToken"`
	Cookie       string `json:"cookie"`
	MessageID    string `json:"messageId"`
	Stage        string `json:"stage"` // pending / code_sent
	ExpiresAtMS  int64  `json:"expiresAtMs"`
	ExpiresInSec int64  `json:"expiresInSec"`
}

func (a *App) loomyV2PutChallenge(handle string, st *loomyV2ChallengeState) error {
	return a.storeOf("loomy").PutSession("sms2:"+handle, st, loomyV2ChallengeTTL)
}

func (a *App) loomyV2GetChallenge(handle string) (*loomyV2ChallengeState, bool) {
	var st loomyV2ChallengeState
	if !a.storeOf("loomy").GetSession("sms2:"+handle, &st) {
		return nil, false
	}
	return &st, true
}

func (a *App) loomyV2DelChallenge(handle string) {
	a.storeOf("loomy").DeleteSession("sms2:" + handle)
}

// loomyV2StartChallenge 发起短信挑战。返回 map（ok/handle/verificationUrl/expiresAt/pollMs）。
func (a *App) loomyV2StartChallenge(ctx context.Context, phone string) (map[string]any, error) {
	if !loomyV2PhoneRe.MatchString(phone) {
		return nil, errors.New("手机号格式不正确，请填写 11 位手机号")
	}
	client := newLoomyV2CookieClient("")
	data, err := client.startChallenge(ctx, phone)
	if err != nil {
		return nil, loomyRedactErr(err)
	}
	challengeID := strings.TrimSpace(asString(jget(data, "challengeId")))
	claimToken := strings.TrimSpace(asString(jget(data, "claimToken")))
	if challengeID == "" || claimToken == "" {
		return nil, errors.New("挑战发起失败：上游缺少必要参数")
	}
	absURL, err := loomyV2ValidateVerificationURL(loomyV2API, asString(jget(data, "verificationUrl")))
	if err != nil {
		return nil, err
	}
	handle := randToken(12)
	st := &loomyV2ChallengeState{
		Phone:       phone,
		ChallengeID: challengeID,
		ClaimToken:  claimToken,
		Cookie:      client.jar.String(),
		ExpiresAtMS: loomyV2NormalizeTimeMs(jget(data, "expiresAt")),
	}
	if err := a.loomyV2PutChallenge(handle, st); err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":              true,
		"handle":          handle,
		"verificationUrl": absURL,
		"expiresAt":       st.ExpiresAtMS,
		"pollMs":          loomyV2PollMS,
	}, nil
}

// loomyV2PollChallenge 轮询挑战状态。pending/code_sent 以 map+nil error 返回；
// failed/cancelled/expired 同样以 map+nil error 返回，只有参数/上游错误才返回 error。
func (a *App) loomyV2PollChallenge(ctx context.Context, handle string) (map[string]any, error) {
	st, ok := a.loomyV2GetChallenge(handle)
	if !ok {
		return map[string]any{"ok": false, "status": "expired", "error": "验证已过期，请重新发起"}, nil
	}
	client := newLoomyV2CookieClient(st.Cookie)
	data, err := client.challengeStatus(ctx, st.ChallengeID, st.ClaimToken)
	if err != nil {
		return nil, loomyRedactErr(err)
	}
	status := asString(jget(data, "status"))
	expiresAt := loomyV2NormalizeTimeMs(jget(data, "expiresAt"))
	if expiresAt == 0 {
		expiresAt = st.ExpiresAtMS
	}

	switch status {
	case "pending", "verifying":
		if expiresAt > 0 && time.Now().UnixMilli() > expiresAt {
			a.loomyV2DelChallenge(handle)
			return map[string]any{"ok": false, "status": "expired", "error": "验证已过期，请重新发起"}, nil
		}
		return map[string]any{"ok": true, "status": "pending", "expiresAt": expiresAt}, nil

	case "verified":
		if st.Stage != "code_sent" {
			sd, err := client.sendSmsCode(ctx, st.Phone, st.ChallengeID, st.ClaimToken)
			if err != nil {
				return nil, loomyRedactErr(err)
			}
			st.MessageID = strings.TrimSpace(asString(jget(sd, "messageId")))
			st.ExpiresInSec = loomyV2Int64(jget(sd, "expiresIn"))
			st.Stage = "code_sent"
			st.Cookie = client.jar.String()
			if err := a.loomyV2PutChallenge(handle, st); err != nil {
				return nil, err
			}
		}
		return map[string]any{"ok": true, "status": "code_sent", "expiresIn": st.ExpiresInSec}, nil

	case "failed", "cancelled", "expired":
		a.loomyV2DelChallenge(handle)
		return map[string]any{"ok": false, "status": status, "error": loomyV2StatusText(status)}, nil
	}
	return map[string]any{"ok": false, "status": status, "error": "验证状态异常，请重新发起"}, nil
}

func loomyV2StatusText(status string) string {
	switch status {
	case "failed":
		return "验证未通过，请重新发起"
	case "cancelled":
		return "验证已取消，请重新发起"
	case "expired":
		return "验证已过期，请重新发起"
	}
	return "验证状态异常"
}

// loomyV2ClaimSMS2 凭 handle + 6 位验证码登录，校验通过后入库并清理挑战状态。【未实测】
func (a *App) loomyV2ClaimSMS2(ctx context.Context, handle, code string) (*Account, error) {
	st, ok := a.loomyV2GetChallenge(handle)
	if !ok {
		return nil, errors.New("登录会话已过期，请重新发起短信验证")
	}
	if !loomyV2CodeRe.MatchString(code) {
		return nil, errors.New("请填写 6 位数字短信验证码")
	}
	client := newLoomyV2CookieClient(st.Cookie)
	loginData, err := client.login(ctx, st.Phone, code, st.MessageID)
	if err != nil {
		return nil, loomyRedactErr(err)
	}
	me, err := client.me(ctx)
	if err != nil {
		return nil, loomyRedactErr(err)
	}
	userID := firstNonEmpty(asString(jget(me, "userId")), asString(jget(loginData, "userId")))
	if userID == "" {
		return nil, errors.New("登录成功但未返回用户身份")
	}
	label := firstNonEmpty(asString(jget(me, "nickname")), loomyV2MaskedPhone(st.Phone))
	acct, err := a.loomyPersistV2(loomyV2Persist{
		Cookie:    client.jar.String(),
		UserID:    userID,
		Phone:     st.Phone,
		LoginMode: "sms2",
		Label:     label,
	})
	if err != nil {
		return nil, err
	}
	a.loomyV2DelChallenge(handle)
	return acct, nil
}

// loomyClaimCookie 粘贴 Cookie 登录：auth/me 校验通过才落库，失败不落库且文案不含 cookie 值。
func (a *App) loomyClaimCookie(ctx context.Context, cookieText string) (*Account, error) {
	cookie := loomyV2NormalizeCookie(cookieText)
	if cookie == "" {
		return nil, errors.New("请粘贴浏览器里任一 /api/workspace/ 请求的 Cookie 请求头")
	}
	client := newLoomyV2CookieClient(cookie)
	me, err := client.me(ctx)
	if err != nil {
		if isLoomyV2TokenDead(err) {
			return nil, errors.New("Cookie 无效或已过期，请在浏览器登录后重新复制")
		}
		return nil, loomyRedactErr(err)
	}
	userID := asString(jget(me, "userId"))
	label := firstNonEmpty(asString(jget(me, "nickname")), loomyV2MaskedPhone(asString(jget(me, "maskedPhone"))))
	return a.loomyPersistV2(loomyV2Persist{
		Cookie:    cookie,
		UserID:    userID,
		LoginMode: "cookie",
		Label:     label,
	})
}

/* ------------------------------------------------------------------ */
/* v2 账号落库（密码 / session / cookie / sms2 统一入口）                  */
/* ------------------------------------------------------------------ */

type loomyV2Persist struct {
	Session   string
	Cookie    string
	UserID    string
	Phone     string
	LoginMode string
	Password  string
	Label     string
}

func (a *App) loomyV2ApplyExt(acct *Account, p loomyV2Persist) {
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["api"] = "v2"
	// 两套凭据互斥：本次用 session（token）就清掉旧 cookie；本次用 cookie 就清掉旧 session，
	// 避免新凭据被旧凭据遮蔽（旧 cookie 过期导致反复 401 + 重复续期）。
	if p.Session != "" {
		acct.Ext["session"] = p.Session
		delete(acct.Ext, "cookie")
	}
	if p.Cookie != "" {
		acct.Ext["cookie"] = p.Cookie
		delete(acct.Ext, "session")
	}
	if p.UserID != "" {
		acct.Ext["userId"] = p.UserID
		// 兼容存量账号：身份同时写老键 accountId，去重两边都能对上。
		acct.Ext["accountId"] = p.UserID
	}
	if p.Phone != "" {
		acct.Ext["phone"] = p.Phone
	}
	if p.LoginMode != "" {
		acct.Ext["loginMode"] = p.LoginMode
	}
	if p.Password != "" {
		acct.Ext["password"] = p.Password
	} else if p.LoginMode != "password" {
		delete(acct.Ext, "password")
	}
	if p.Label != "" {
		acct.Label = p.Label
	}
}

func (a *App) loomyPersistV2(p loomyV2Persist) (*Account, error) {
	st := a.storeOf("loomy")
	// 身份去重：优先 userId；存量账号没有 userId 时用 session 前缀兜底，避免重复建号。
	identity := loomyIdentityOf(p.Session, p.UserID)
	if list, lerr := st.ListMeta(); lerr == nil {
		for _, meta := range list {
			existing, gerr := st.Get(meta.ID)
			if gerr != nil || existing == nil {
				continue
			}
			match := false
			if p.UserID != "" {
				// userId / accountId / 本次 UserID 任一相等即视为同一账号（accountId 是存量账号老键）。
				if asString(existing.Ext["userId"]) == p.UserID ||
					asString(existing.Ext["accountId"]) == p.UserID {
					match = true
				}
			}
			if !match && p.UserID == "" &&
				loomyIdentityOf(a.loomySessionOf(existing), asString(existing.Ext["userId"])) == identity {
				match = true
			}
			if match {
				a.loomyV2ApplyExt(existing, p)
				existing.LastState = "new"
				existing.LastMsg = loomyV2BindMsg(p.LoginMode)
				_ = st.Put(existing)
				return existing, nil
			}
		}
	}
	id := randToken(9)
	label := p.Label
	if label == "" {
		label = "Loomy-" + truncate(id, 4)
	}
	acct := &Account{
		ID:        id,
		Label:     label,
		CreatedAt: time.Now().UnixMilli(),
		LastState: "new",
		LastMsg:   loomyV2BindMsg(p.LoginMode),
		Ext:       map[string]any{},
	}
	a.loomyV2ApplyExt(acct, p)
	if err := a.loomyAppend(acct); err != nil {
		return nil, err
	}
	return acct, nil
}

func loomyV2BindMsg(mode string) string {
	switch mode {
	case "password":
		return "密码登录已绑定（会话失效会自动续期）"
	case "sms2":
		return "短信验证码登录已绑定（v2 会话无法自动续期，过期后需重新登录）"
	case "cookie":
		return "Cookie 已绑定（v2 会话无法自动续期，过期后需重新登录）"
	case "session":
		return "会话已绑定（v2 会话无法自动续期，过期后需重新登录）"
	}
	return "会话已绑定，尚未运行"
}

/* ------------------------------------------------------------------ */
/* 统一 v2 签到 / 探活（R5：所有账号签到 / 余额 / 会话校验统一走 v2）      */
/* ------------------------------------------------------------------ */

// loomyV2ClientOf 按账号凭据构造 v2 客户端：优先 cookie，其次 session。
func (a *App) loomyV2ClientOf(acct *Account) (*loomyV2Client, error) {
	if cookie := strings.TrimSpace(asString(acct.Ext["cookie"])); cookie != "" {
		return newLoomyV2CookieClient(cookie), nil
	}
	if session := strings.TrimSpace(asString(acct.Ext["session"])); session != "" {
		return newLoomyV2TokenClient(session), nil
	}
	return nil, errLoomyTokenDead
}

// loomySigninV2 按 §3.6 / R5：points-summary 幂等 → 未签才 daily-check-in；
// 只有 dailyCheckIn.status=="claimed" 且 businessDate==今天 才算签到完成。
func (a *App) loomySigninV2(ctx context.Context, acct *Account, force bool) signinResult {
	now := time.Now().UnixMilli()
	today := bjDay(now, a.cfg.Loc)
	base := signinResult{ID: acct.ID, Label: acct.Label}

	if !force && acct.LastOkDate == today {
		return signinResult{ID: base.ID, Label: base.Label, State: "skipped", Msg: "今日已完成"}
	}

	client, err := a.loomyV2ClientOf(acct)
	if err != nil {
		acct.LastState = "token_dead"
		acct.LastMsg = "缺少 Loomy 会话，请重新绑定"
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "token_dead", Msg: acct.LastMsg}
	}

	summary, err := client.pointsSummary(ctx)
	if err != nil && isLoomyV2TokenDead(err) && a.loomyStoredPassword(acct) != "" {
		if newClient, rerr := a.loomyV2Relogin(ctx, acct); rerr == nil {
			client = newClient
			summary, err = client.pointsSummary(ctx)
		} else {
			logf("   ! Loomy %s 自动续期未成功: %s", loomyMask(a.loomySessionOf(acct)), rerr.Error())
		}
	}
	if err != nil {
		state := "error"
		if isLoomyV2TokenDead(err) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = err.Error()
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: err.Error()}
	}

	// 余额 = permanent + daily（两者都是数字才写，否则留空）
	if p, ok1 := asFloat(jget(summary, "permanent")); ok1 {
		if d, ok2 := asFloat(jget(summary, "daily")); ok2 {
			v := round2(p + d)
			acct.Credits = &v
		}
	}

	ci := asMap(jget(summary, "dailyCheckIn"))
	if asString(jget(ci, "status")) == "claimed" && asString(jget(ci, "businessDate")) == today {
		acct.LastState = "already"
		acct.LastMsg = "今日已签到"
		acct.LastOkDate = today
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "already", Msg: acct.LastMsg}
	}

	res, err := client.dailyCheckIn(ctx, today)
	if err != nil {
		state := "error"
		if isLoomyV2TokenDead(err) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = err.Error()
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: err.Error()}
	}

	ci2 := asMap(jget(res, "dailyCheckIn"))
	if asString(jget(ci2, "status")) != "claimed" || asString(jget(ci2, "businessDate")) != today {
		acct.LastState = "error"
		acct.LastMsg = "签到未成功：上游未返回已领取状态"
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "error", Msg: acct.LastMsg}
	}
	amount, _ := asFloat(jget(ci2, "amount"))

	// 可选：登录奖励 first-login，每日最多一次，失败静默，绝不影响签到结论。
	if asString(acct.Ext["firstLoginDate"]) != today {
		_, _ = client.firstLogin(ctx)
		acct.Ext["firstLoginDate"] = today
	}

	acct.LastState = "checked"
	acct.LastMsg = "已完成每日签到"
	if amount > 0 {
		acct.LastMsg = fmt.Sprintf("已完成每日签到（+%.0f 积分）", amount)
	}
	acct.LastOkDate = today
	acct.Ext["signedDate"] = today
	acct.TotalSigned++
	_ = a.loomyPut(acct)
	return signinResult{ID: base.ID, Label: base.Label, State: "checked", Msg: acct.LastMsg}
}

// loomyV2Keepalive v2 只读探活：GET auth/me；密码账号失效后自动 byPwd 续期。
func (a *App) loomyV2Keepalive(ctx context.Context, acct *Account) error {
	client, err := a.loomyV2ClientOf(acct)
	if err != nil {
		acct.LastState = "token_dead"
		acct.LastMsg = "缺少 Loomy 会话，请重新绑定"
		acct.LastRun = time.Now().UnixMilli()
		_ = a.loomyPut(acct)
		return err
	}
	_, err = client.me(ctx)
	if err != nil && isLoomyV2TokenDead(err) && a.loomyStoredPassword(acct) != "" {
		if newClient, rerr := a.loomyV2Relogin(ctx, acct); rerr == nil {
			client = newClient
			_, err = client.me(ctx)
		}
	}
	if err != nil {
		if isLoomyV2TokenDead(err) {
			acct.LastState = "token_dead"
			acct.LastMsg = err.Error()
			acct.LastRun = time.Now().UnixMilli()
			_ = a.loomyPut(acct)
		}
		return err
	}
	return nil
}
