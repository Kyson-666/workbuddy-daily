package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

/* ================================================================== */
/* 讯飞 Loomy 签到平台（R1-R5 实测修订：签到 / 余额 / 会话校验统一走 v2）  */
/*                                                                    */
/* · 登录：旧账号服务 getPuKey → RSA-PKCS1v15 → byPwd 换 session；      */
/*   该 session 打 workspace API 直接可用（请求头 `token: <session>`）。 */
/* · 签到：GET auth/points-summary 幂等 → 未签才 POST daily-check-in。    */
/* · 认证方式：token（密码 / 粘贴 session）或 Cookie（粘贴 Cookie）。    */
/* · 旧 v1 `/api/v1/points/*` 调用已全部移除；v1 短信链路已删除。         */
/* ================================================================== */

const loomyLoginTTL = 30 * time.Minute

// errLoomyTokenDead 标记登录态失效。
var errLoomyTokenDead = errors.New("loomy: 登录态已失效，请重新登录")

func isLoomyTokenDead(err error) bool { return errors.Is(err, errLoomyTokenDead) }

// loomyMask 脱敏：只保留前 4 后 4，绝不让完整凭据进日志/文案。
func loomyMask(s string) string {
	if s == "" {
		return "空"
	}
	if len(s) <= 8 {
		return fmt.Sprintf("长度 %d", len(s))
	}
	return fmt.Sprintf("%s…%s（长度 %d）", s[:4], s[len(s)-4:], len(s))
}

/* ------------------------------------------------------------------ */
/* 会话与账号存取（走通用层，前缀 loomy:）                               */
/* ------------------------------------------------------------------ */

func (a *App) loomySessionOf(acct *Account) string {
	if acct == nil {
		return ""
	}
	s, _ := acct.Ext["session"].(string)
	return strings.TrimSpace(s)
}

func (a *App) loomySaveSession(acct *Account, session string) {
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["session"] = session
}

// loomyIdentityOf 账号身份：优先 userId，兜底 session 前缀（存量账号不重复建号）。
func loomyIdentityOf(session, userID string) string {
	if userID != "" {
		return userID
	}
	if len(session) > 24 {
		return session[:24]
	}
	return session
}

func (a *App) loomyGet(id string) (*Account, error) { return a.storeOf("loomy").Get(id) }
func (a *App) loomyPut(acct *Account) error         { return a.storeOf("loomy").Put(acct) }
func (a *App) loomyAppend(acct *Account) error      { return a.storeOf("loomy").Append(acct) }

/* ------------------------------------------------------------------ */
/* 敏感串脱敏：按上下文擦除键名/头名附近的凭据值 + 具名 token；           */
/* 显式传入的密码 / session / cookie / akSecret 一律整段替换。           */
/* ------------------------------------------------------------------ */

var loomySecretFieldRe = regexp.MustCompile(`(?i)(claimToken|challengeId|messageId|pageToken|verificationId|deviceToken|session|secret|akSecret|password)\s*[:=]\s*"?([^",;&\s}]+)"?`)
var loomySecretHeaderRe = regexp.MustCompile(`(?i)(authorization|cookie|token)\s*[:=]\s*[^\s;,}]+`)

// loomyRedact 把已知敏感串从文案里抹掉（*** 替换）。
func loomyRedact(s string, secrets ...string) string {
	out := s
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if sec == "" {
			continue
		}
		out = strings.ReplaceAll(out, sec, "***")
	}
	if k := strings.TrimSpace(loomyAccountAKSecret); k != "" {
		out = strings.ReplaceAll(out, k, "***")
	}
	out = loomySecretFieldRe.ReplaceAllString(out, `$1: ***`)
	out = loomySecretHeaderRe.ReplaceAllString(out, `$1: ***`)
	return out
}

// loomyRedactErr 返回擦除敏感串后的错误；errLoomyTokenDead 语义必须保住，
// 所以命中它时用 %w 重新包一层，errors.Is 依旧成立。
func loomyRedactErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := loomyRedact(err.Error(), secrets...)
	if msg == err.Error() {
		return err
	}
	if errors.Is(err, errLoomyTokenDead) {
		return fmt.Errorf("%w（%s）", errLoomyTokenDead, msg)
	}
	return errors.New(msg)
}

// loomyNormalizePhone 归一化手机号：去空白与分隔符，剥掉 +86 / 86 前缀。
func loomyNormalizePhone(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 11 && strings.HasPrefix(out, "86") {
		out = out[2:]
	}
	return out
}

/* ------------------------------------------------------------------ */
/* 账号里存的续期凭据（密码随账号密文 AES-256-GCM 落盘）                  */
/* ------------------------------------------------------------------ */

func (a *App) loomyStoredPassword(acct *Account) string {
	if acct == nil {
		return ""
	}
	s, _ := acct.Ext["password"].(string)
	return s
}

func (a *App) loomyStoredPhone(acct *Account) string {
	if acct == nil {
		return ""
	}
	s, _ := acct.Ext["phone"].(string)
	return strings.TrimSpace(s)
}

func (a *App) loomyLoginMode(acct *Account) string {
	if acct == nil {
		return ""
	}
	s, _ := acct.Ext["loginMode"].(string)
	return s
}

// loomyModeNote 列表备注：密码账号可自动续期；其余 v2 会话失效后需人工重登。
func loomyModeNote(acct *Account) string {
	if acct == nil || acct.Ext == nil {
		return ""
	}
	switch asString(acct.Ext["loginMode"]) {
	case "password":
		return ""
	case "sms2", "cookie", "session":
		return "v2 会话无法自动续期，过期后需重新登录"
	}
	return ""
}

// loomyV2Relogin 用账号里存的密码重新 byPwd 换新 session，成功后落盘并返回 v2 客户端。
func (a *App) loomyV2Relogin(ctx context.Context, acct *Account) (*loomyV2Client, error) {
	pwd := a.loomyStoredPassword(acct)
	phone := a.loomyStoredPhone(acct)
	if pwd == "" || phone == "" {
		return nil, errors.New("账号未保存密码，无法自动续期")
	}
	session, userid, phoneOut, err := a.loomyLoginByPassword(ctx, phone, pwd)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("密码自动续期失败：%w", err), pwd)
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return nil, errors.New("密码自动续期失败：账号服务未返回 session")
	}
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["session"] = session
	delete(acct.Ext, "cookie") // 续期走 token 会话，清掉旧 cookie 避免遮蔽
	if userid != "" {
		acct.Ext["userId"] = userid
		acct.Ext["accountId"] = userid
	}
	if phoneOut != "" {
		acct.Ext["phone"] = phoneOut
	}
	acct.Ext["reloginAt"] = time.Now().UnixMilli()
	if err := a.loomyPut(acct); err != nil {
		return nil, err
	}
	logf("   · Loomy %s 会话失效，已用密码自动续期", loomyMask(session))
	return newLoomyV2TokenClient(session), nil
}

/* ================================================================== */
/* 适配器                                                              */
/* ================================================================== */

type loomyPlatform struct{}

func (p *loomyPlatform) Key() string     { return "loomy" }
func (p *loomyPlatform) Label() string   { return "Loomy" }
func (p *loomyPlatform) Flow() LoginFlow { return FlowPaste }

func (p *loomyPlatform) Caps() Caps { return Caps{} }

// Metrics 只用现有 metricGetters 里的 credits 指标，不改 platform.go。
func (p *loomyPlatform) Metrics() []Metric {
	return []Metric{{K: "credits", Label: "积分"}}
}

func (p *loomyPlatform) Describe(acct *Account, v viewCtx) (string, string, string) {
	tag, tone, msg := p.describeBase(acct, v)
	if note := loomyModeNote(acct); note != "" {
		if msg == "" {
			msg = note
		} else {
			msg = msg + "（" + note + "）"
		}
	}
	return tag, tone, msg
}

func (p *loomyPlatform) describeBase(acct *Account, v viewCtx) (string, string, string) {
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

/* ------------------------------------------------------------------ */
/* 登录会话（StartLogin / PollLogin 通用层）                            */
/* ------------------------------------------------------------------ */

type loomyLoginSession struct {
	Status    string `json:"status"`
	Label     string `json:"label"`
	AccountID string `json:"accountId"`
	Error     string `json:"error"`
	CreatedAt int64  `json:"createdAt"`
}

func (p *loomyPlatform) StartLogin(ctx context.Context, a *App) (LoginHandle, error) {
	id := randToken(12)
	sess := &loomyLoginSession{Status: "pending", CreatedAt: time.Now().UnixMilli()}
	st := a.storeOf("loomy")
	if err := st.PutSession(id, sess, loomyLoginTTL); err != nil {
		return LoginHandle{}, err
	}
	st.SetLatest(id, loomyLoginTTL)
	return LoginHandle{
		ID:        id,
		ExpiresAt: sess.CreatedAt + int64(loomyLoginTTL/time.Millisecond),
	}, nil
}

func (p *loomyPlatform) PollLogin(ctx context.Context, a *App, id string) (LoginPoll, error) {
	var sess loomyLoginSession
	if !a.storeOf("loomy").GetSession(id, &sess) {
		return LoginPoll{Status: "expired"}, nil
	}
	return LoginPoll{Status: orDefault(sess.Status, "pending"), ID: sess.AccountID, Label: sess.Label, Error: sess.Error}, nil
}

// loomyClaim 是 /login/claim 的 text 字段承载的 JSON（前端提交）。
// mode 缺省且文本不是 JSON 时，按老行为当作粘贴的 session 字符串。
type loomyClaim struct {
	Mode     string `json:"mode"`
	Phone    string `json:"phone"`
	Password string `json:"password"`
	Code     string `json:"code"`
	Handle   string `json:"handle"`
	Cookie   string `json:"cookie"`
	Session  string `json:"session"`
}

// loomyParseClaim 解析 claim 文本。返回 (claim, 是否按 JSON 解析成功)。
// 非 JSON 文本一律退化成「粘贴 session」，老行为完全不变。
func loomyParseClaim(text string) (loomyClaim, bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "{") {
		return loomyClaim{Mode: "session", Session: t}, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(t), &m); err != nil {
		return loomyClaim{Mode: "session", Session: t}, false
	}
	c := loomyClaim{
		Mode:     strings.ToLower(strings.TrimSpace(asString(jget(m, "mode")))),
		Phone:    strings.TrimSpace(asString(jget(m, "phone"))),
		Password: asString(jget(m, "password")),
		Code:     strings.TrimSpace(asString(jget(m, "code"))),
		Handle:   strings.TrimSpace(asString(jget(m, "handle"))),
		Cookie:   strings.TrimSpace(asString(jget(m, "cookie"))),
		Session:  strings.TrimSpace(asString(jget(m, "session"))),
	}
	if c.Mode == "" {
		c.Mode = "session"
	}
	return c, true
}

// CompleteLogin 登录落点，支持模式：
//   - {"mode":"password","phone":"…","password":"…"}  旧账号服务 byPwd → v2 校验入库
//   - {"mode":"sms2","handle":"…","code":"…"}          短信挑战登录【未实测，保留实现】
//   - {"mode":"cookie","cookie":"…"}                   粘贴 Cookie，auth/me 校验入库
//   - {"mode":"session","session":"…"} 或直接粘贴 session 字符串（老行为）
//   - {"mode":"sms"}                                   旧版短信链路，已废弃，明确报错不落库
//
// 任何一步失败都不入库；密码绝不出现在错误文案里。
func (p *loomyPlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) {
	text := strings.TrimSpace(firstNonEmpty(in.Text, in.URL))
	if text == "" {
		err := errors.New("Loomy 会话为空：请粘贴 Loomy 客户端的 session 字符串或 Cookie")
		a.markLoomyLoginError(id, err)
		return nil, err
	}
	claim, _ := loomyParseClaim(text)

	var (
		acct *Account
		err  error
		via  string
	)
	switch claim.Mode {
	case "password":
		via = "password"
		acct, err = a.loomyClaimByPassword(ctx, claim)
	case "sms2":
		via = "sms2"
		acct, err = a.loomyV2ClaimSMS2(ctx, claim.Handle, claim.Code)
	case "cookie":
		via = "cookie"
		acct, err = a.loomyClaimCookie(ctx, claim.Cookie)
	case "session":
		via = "paste"
		acct, err = a.loomyClaimBySession(ctx, claim.Session)
	case "sms":
		err = errors.New("旧版短信登录已废弃：该账号服务链路已失效，请改用密码登录或粘贴 Cookie / session")
	default:
		err = fmt.Errorf("不支持的登录方式：%s", claim.Mode)
	}
	if err != nil {
		a.markLoomyLoginError(id, err)
		return nil, err
	}
	if id != "" {
		var sess loomyLoginSession
		if a.storeOf("loomy").GetSession(id, &sess) {
			sess.Status = "ok"
			sess.Label = acct.Label
			sess.AccountID = acct.ID
			sess.Error = ""
			_ = a.storeOf("loomy").PutSession(id, &sess, time.Minute)
		}
	}
	return &LoginOutcome{ID: acct.ID, Label: acct.Label, Via: via}, nil
}

// loomyClaimByPassword 密码登录：byPwd 换 session → auth/me 校验 → 入库（密码存 Ext）。
func (a *App) loomyClaimByPassword(ctx context.Context, c loomyClaim) (*Account, error) {
	phone := loomyNormalizePhone(c.Phone)
	if phone == "" {
		return nil, errors.New("请填写手机号")
	}
	if c.Password == "" {
		return nil, errors.New("请填写密码")
	}
	session, userid, phoneOut, err := a.loomyLoginByPassword(ctx, phone, c.Password)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("密码登录失败：%w", err), c.Password, session)
	}
	client := newLoomyV2TokenClient(session)
	me, err := client.me(ctx)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("会话验证失败：%w", err), c.Password, session)
	}
	userId := firstNonEmpty(asString(jget(me, "userId")), userid)
	phoneFinal := firstNonEmpty(strings.TrimSpace(phoneOut), phone)
	label := firstNonEmpty(asString(jget(me, "nickname")), loomyV2MaskedPhone(phoneFinal))
	return a.loomyPersistV2(loomyV2Persist{
		Session:   session,
		UserID:    userId,
		Phone:     phoneFinal,
		LoginMode: "password",
		Password:  c.Password,
		Label:     label,
	})
}

// loomyClaimBySession 粘贴 session：auth/me（token 头）校验通过才落库。
func (a *App) loomyClaimBySession(ctx context.Context, session string) (*Account, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		return nil, errors.New("Loomy 会话为空：请粘贴 Loomy 客户端的 session 字符串")
	}
	client := newLoomyV2TokenClient(session)
	me, err := client.me(ctx)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("会话验证失败：%w", err), session)
	}
	userId := asString(jget(me, "userId"))
	label := firstNonEmpty(asString(jget(me, "nickname")), loomyV2MaskedPhone(asString(jget(me, "maskedPhone"))))
	return a.loomyPersistV2(loomyV2Persist{
		Session:   session,
		UserID:    userId,
		LoginMode: "session",
		Label:     label,
	})
}

// SendLoginCode 短信挑战发起 / 轮询（POST /<key>/api/login/sms）。
// 状态结果（pending/code_sent/failed/...）以 map + nil error 返回；只有参数/上游错误才返回 error。
func (p *loomyPlatform) SendLoginCode(ctx context.Context, a *App, body map[string]any) (map[string]any, error) {
	handle := strings.TrimSpace(asString(body["handle"]))
	if handle != "" {
		return a.loomyV2PollChallenge(ctx, handle)
	}
	phone := loomyNormalizePhone(asString(body["phone"]))
	return a.loomyV2StartChallenge(ctx, phone)
}

// markLoomyLoginError 把失败原因写回登录会话（控制台轮询立刻可见）。
func (a *App) markLoomyLoginError(id string, err error) {
	if id == "" || err == nil {
		return
	}
	var sess loomyLoginSession
	if !a.storeOf("loomy").GetSession(id, &sess) {
		return
	}
	sess.Status = "error"
	sess.Error = err.Error()
	_ = a.storeOf("loomy").PutSession(id, &sess, time.Minute)
}

// currentLoomyLoginID 返回最近一次未过期的 Loomy 登录会话 id（没有则空串）。
func (a *App) currentLoomyLoginID() string {
	st := a.storeOf("loomy")
	id := st.Latest()
	if id == "" || !st.HasSession(id) {
		return ""
	}
	return id
}

func (p *loomyPlatform) Signin(ctx context.Context, a *App, acct *Account, force bool) signinResult {
	return a.loomySigninV2(ctx, acct, force)
}

// Keepalive 只读探活：auth/me；密码账号失效后自动 byPwd 续期。
func (p *loomyPlatform) Keepalive(ctx context.Context, a *App, acct *Account) error {
	return a.loomyV2Keepalive(ctx, acct)
}
