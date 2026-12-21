package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

/* ================================================================== */
/* 讯飞 Loomy 签到平台（每日登录赠送积分）                                */
/*                                                                    */
/* 参考实现：Ayanguser/SigninHub —— 「讯飞 Loomy」每日签到走             */
/*   POST /api/v1/points/first-login（body {}），用户反馈每日送 5000   */
/*   积分；绑定时只需粘贴客户端 session 字符串（有效期 14 天）。          */
/*                                                                    */
/* ## 接口（API 根 https://loomy.xunfei.cn/api/v1，实测确认路由存在）    */
/*   GET  /api/v1/points/records      只读：取积分余额 + 会话有效性判据  */
/*   POST /api/v1/points/first-login   签到（body {}，每日领取）         */
/*   POST /api/v1/points/daily-check-in 实测返回 100001「资源不存在」，    */
/*                                     当前未开放 —— 只做可选尝试，      */
/*                                     失败静默忽略，绝不影响主流程      */
/*                                                                    */
/* ## 鉴权请求头（客户端与参考实现一致）                                 */
/*   Authorization: Bearer <session> 与 token: <session> 双头都带；      */
/*   loomy-version / traceparent（每次请求用 crypto/rand 随机生成）      */
/*                                                                    */
/* ## 响应信封（讯飞风格）                                               */
/*   {"code":"100002","desc":"登录已失效，请重新登录","data":{}}          */
/*   成功码兼容 "000000" 与数字 0；100002=登录失效；100001=资源不存在     */
/*   （业务错误，**不能**判成 token_dead）                               */
/*                                                                    */
/* ## 幂等与安全                                                        */
/*   · first-login 是写操作：**不重试**（超时重试可能重复领取）           */
/*   · 只读 points/records 可重试一次（网络错误/5xx）                    */
/*   · session 绝不出现在日志 / 错误文案 / 响应里（只显示长度或前 4 后 4） */
/*   · 本次不做密码登录（账号服务 HMAC+RSA 链路留待后续，结构上预留注释） */
/* ================================================================== */

const (
	loomyAPIBase = "https://loomy.xunfei.cn/api/v1"

	epLoomyPointsRecords    = "/points/records"
	epLoomyPointsFirstLogin = "/points/first-login"
	epLoomyDailyCheckIn     = "/points/daily-check-in"

	loomyVersion = "0.9.39"
	loomyUA       = "Loomy|Desktop|Electron|macOS"
	loomyTimeout  = 20 * time.Second
	loomyLoginTTL = 30 * time.Minute

	// 讯飞信封业务码
	loomyCodeOK       = "000000" // 成功（字符串形态）
	loomyCodeAuthDead = "100002" // 登录已失效
	loomyCodeNotFound = "100001" // 资源不存在（上游未开放，非登录问题）

	// 余额字段的候选键（结构未实测确认，解析必须容错）
)

// loomyBalanceKeys 是余额字段的候选键（结构未实测确认，解析必须容错）。
var loomyBalanceKeys = []string{"balance", "dailyBalance", "availableBalance"}

// loomyAPI 供单测指向假服务
var loomyAPI = loomyAPIBase

// errLoomyTokenDead 标记登录态失效。
var errLoomyTokenDead = errors.New("loomy: 登录态已失效，请重新登录")

func isLoomyTokenDead(err error) bool { return errors.Is(err, errLoomyTokenDead) }

// loomyTraceparent 生成 W3C traceparent：00-<32hex>-<16hex>-01，每次随机。
func loomyTraceparent() string {
	a := make([]byte, 16)
	b := make([]byte, 8)
	if _, err := rand.Read(a); err != nil {
		return "00-00000000000000000000000000000000-0000000000000000-01"
	}
	if _, err := rand.Read(b); err != nil {
		return "00-" + hex.EncodeToString(a) + "-0000000000000000-01"
	}
	return "00-" + hex.EncodeToString(a) + "-" + hex.EncodeToString(b) + "-01"
}

// loomyMask 脱敏：只保留前 4 后 4，绝不让完整 session 进日志/文案。
func loomyMask(s string) string {
	if s == "" {
		return "空"
	}
	if len(s) <= 8 {
		return fmt.Sprintf("长度 %d", len(s))
	}
	return fmt.Sprintf("%s…%s（长度 %d）", s[:4], s[len(s)-4:], len(s))
}

// loomyHeaders 组装鉴权请求头（不含 session 本身，session 由调用方填入）。
func (a *App) loomyHeaders(session string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + session,
		"token":         session,
		"loomy-version": loomyVersion,
		"traceparent":   loomyTraceparent(),
		"Accept":        "application/json",
		"Content-Type":  "application/json",
		"User-Agent":    loomyUA,
	}
}

// loomyEnvelopeCode 从响应 JSON 里取业务 code 的字符串形态（兼容数字与字符串）。
func loomyEnvelopeCode(doc any) string {
	v := jget(doc, "code")
	if s := asString(v); s != "" {
		return s
	}
	return ""
}

// loomyIsSuccessCode 判定信封 code 是否为成功码："000000" 或数字 0。
func loomyIsSuccessCode(code string) bool {
	return code == loomyCodeOK || code == "0"
}

// loomyClassify 按信封 + HTTP 状态给这次响应定性：
//   - ("token_dead", 原因)  登录失效：100002 或 HTTP 401/403
//   - ("", 原因)            其它情况；原因为空表示成功
func loomyClassify(res httpResult) (state, why string) {
	if res.Status == 401 || res.Status == 403 {
		return "token_dead", fmt.Sprintf("登录态已失效（HTTP %d）：请重新绑定 Loomy 会话", res.Status)
	}
	if res.JSON == nil {
		if res.Status >= 500 {
			return "", fmt.Sprintf("上游返回 HTTP %d", res.Status)
		}
		if res.Status >= 400 {
			return "", fmt.Sprintf("上游返回 HTTP %d（%s）", res.Status, truncate(res.Text, 100))
		}
		return "", fmt.Sprintf("响应不是 JSON（%s）", truncate(res.Text, 100))
	}
	code := loomyEnvelopeCode(res.JSON)
	switch code {
	case loomyCodeAuthDead:
		return "token_dead", fmt.Sprintf("登录态已失效（code=%s）：请重新绑定 Loomy 会话", loomyCodeAuthDead)
	case loomyCodeNotFound:
		return "", fmt.Sprintf("上游返回 code=%s（资源不存在）", loomyCodeNotFound)
	}
	if loomyIsSuccessCode(code) {
		if res.Status >= 400 {
			return "", fmt.Sprintf("上游返回 HTTP %d", res.Status)
		}
		return "", ""
	}
	desc := firstNonEmpty(asString(jget(res.JSON, "desc")), asString(jget(res.JSON, "msg")), asString(jget(res.JSON, "message")))
	if desc == "" {
		desc = truncate(res.Text, 120)
	}
	if code == "" {
		return "", fmt.Sprintf("上游响应缺少 code 字段：%s", desc)
	}
	return "", fmt.Sprintf("上游返回 code=%s：%s", code, desc)
}

// loomyCall 发起一次请求并把「登录失效」翻译成 errLoomyTokenDead，其余翻译为普通错误。
// 返回 (响应, 是否成功, 错误)。错误文案里绝不含 session（只含脱敏信息）。
func (a *App) loomyCall(ctx context.Context, method, path string, session string, body any) (httpResult, bool, error) {
	res, err := doJSON(ctx, method, loomyAPI+path, a.loomyHeaders(session), body, loomyTimeout)
	if err != nil {
		// 网络层错误不含 session（doJSON 不打印请求头），直接返回
		return httpResult{}, false, fmt.Errorf("请求 %s 失败：%w", path, err)
	}
	state, why := loomyClassify(res)
	if state == "token_dead" {
		return res, false, fmt.Errorf("%w（%s）", errLoomyTokenDead, why)
	}
	if why != "" {
		return res, false, errors.New(why)
	}
	return res, true, nil
}

/* ------------------------------------------------------------------ */
/* 只读：积分记录（余额 + 会话有效性判据）                                */
/* ------------------------------------------------------------------ */

// loomyPointsRecords GET /points/records。网络错误/5xx 时重试一次（只读安全）。
// 返回余额（拿不到返回 nil，不编造），错误若命中登录失效会带 errLoomyTokenDead。
func (a *App) loomyPointsRecords(ctx context.Context, session string) (*float64, error) {
	res, ok, err := a.loomyCall(ctx, http.MethodGet, epLoomyPointsRecords, session, nil)
	if err != nil && !isLoomyTokenDead(err) && isLoomyRetryableErr(err) {
		// 只读：网络错误/5xx 重试一次
		res2, ok2, err2 := a.loomyCall(ctx, http.MethodGet, epLoomyPointsRecords, session, nil)
		if err2 == nil && ok2 {
			res, ok, err = res2, ok2, err2
		} else {
			err = err2
		}
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("积分记录响应异常")
	}
	return loomyBalanceOf(res.JSON), nil
}

// isLoomyRetryableErr 判定错误是否值得用只读接口重试一次（网络层/5xx 类）。
// 登录失效与 100001（业务错误）不重试。
func isLoomyRetryableErr(err error) bool {
	return !isLoomyTokenDead(err) && !strings.Contains(err.Error(), "code=100001")
}

// loomyBalanceOf 从 points/records 的响应里容错提取余额。
// 候选位置：data.balance / data.dailyBalance / data.availableBalance / 顶层同名键。
// 结构未实测确认，拿不到就返回 nil，绝不 panic、绝不编造。
func loomyBalanceOf(doc any) *float64 {
	candidates := []any{doc}
	if d := jget(doc, "data"); d != nil {
		candidates = append(candidates, d)
	}
	for _, c := range candidates {
		for _, k := range loomyBalanceKeys {
			if f, ok := asFloat(jget(c, k)); ok && f >= 0 {
				v := f
				return &v
			}
		}
	}
	return nil
}

/* ------------------------------------------------------------------ */
/* 写操作：每日签到                                                     */
/* ------------------------------------------------------------------ */

// loomyFirstLoginState 描述 POST /points/first-login 的结果分类。
type loomyFirstLoginState int

const (
	loomyFirstLoginOK      loomyFirstLoginState = iota // 领取成功
	loomyFirstLoginAlready                             // 上游明确「已领取/重复」
	loomyFirstLoginFail                                // 其它失败
)

// loomyFirstLogin POST /points/first-login，body {}。**写操作，绝不重试。**
func (a *App) loomyFirstLogin(ctx context.Context, session string) (loomyFirstLoginState, error) {
	res, ok, err := a.loomyCall(ctx, http.MethodPost, epLoomyPointsFirstLogin, session, map[string]any{})
	if err != nil {
		if isLoomyTokenDead(err) {
			return loomyFirstLoginFail, err
		}
		if strings.Contains(err.Error(), loomyCodeNotFound) {
			// 资源不存在：上游接口不存在或未开放，业务错误，绝不判 token_dead
			return loomyFirstLoginFail, errors.New("签到未成功：上游接口不存在或未开放（code=100001）")
		}
		// 错误信封里带「已领取/重复」语义时按已领处理，不算失败
		if isLoomyAlreadyText(err.Error()) {
			return loomyFirstLoginAlready, nil
		}
		return loomyFirstLoginFail, err
	}
	if !ok {
		return loomyFirstLoginFail, errors.New("签到响应异常")
	}
	code := loomyEnvelopeCode(res.JSON)
	desc := firstNonEmpty(asString(jget(res.JSON, "desc")), asString(jget(res.JSON, "msg")), asString(jget(res.JSON, "message")))
	if loomyIsSuccessCode(code) {
		return loomyFirstLoginOK, nil
	}
	// 上游「已领取/重复」语义：按已领处理，不算失败
	if isLoomyAlreadyText(desc) {
		return loomyFirstLoginAlready, nil
	}
	return loomyFirstLoginFail, fmt.Errorf("签到未成功（code=%s）：%s", code, desc)
}

// isLoomyAlreadyText 判断文案是否表达「已领取/重复」语义。
func isLoomyAlreadyText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "已领") || strings.Contains(low, "重复") ||
		strings.Contains(low, "already") || strings.Contains(low, "duplicate")
}

// loomyDailyCheckIn 可选尝试 POST /points/daily-check-in。
// 该路由实测当前不存在（100001），失败只记日志，**绝不**影响主签到结论。
func (a *App) loomyDailyCheckIn(ctx context.Context, session string, today string) (bool, error) {
	_, ok, err := a.loomyCall(ctx, http.MethodPost, epLoomyDailyCheckIn, session,
		map[string]any{"businessDate": today})
	if err != nil {
		logf("   ! Loomy %s daily-check-in 未成功（忽略，不影响签到结论）: %s", loomyMask(session), err.Error())
		return false, err
	}
	if !ok {
		logf("   ! Loomy %s daily-check-in 返回非成功码（忽略，不影响签到结论）", loomyMask(session))
		return false, nil
	}
	return true, nil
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

// loomyIdentityOf 账号身份：优先上游返回的 userid，兜底 session 前缀。
// 与 dumateIdentityOf 同构，用于「同一账号重复绑定只更新不新建」。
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
/* 敏感串脱敏：密码 / session / akSecret 绝不进日志、错误文案与接口响应     */
/* ------------------------------------------------------------------ */

// loomyOpaqueRunRe 匹配「长得像凭据」的连续串（≥20 位字母数字下划线连字符）。
// 账号服务报错里若回显了 session / 签名之类，我们并不知道它的具体值，
// 只能按形态整段抹掉，宁可误伤也不外泄。
var loomyOpaqueRunRe = regexp.MustCompile(`[A-Za-z0-9_\-]{20,}`)

// loomyRedact 把已知敏感串从文案里抹掉（*** 替换），再把长串凭据形态一并擦掉。
// akSecret 一律参与擦除：账号服务层的错误文案理论上不该带它，这里兜死。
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
	return loomyOpaqueRunRe.ReplaceAllString(out, "***")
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

// loomyModeNote 短信登录的账号存不了密码，失效后只能人工重登，列表里必须写明。
func loomyModeNote(acct *Account) string {
	if acct != nil && acct.Ext != nil {
		if s, _ := acct.Ext["loginMode"].(string); s == "sms" {
			return "短信登录账号：无法自动续期，约 14 天后需重新登录"
		}
	}
	return ""
}

// loomyTryRelogin 用账号里存的密码重新登录换新 session，成功后落盘。
// 账号没存密码（短信 / 粘贴 session）时直接返回错误，绝不编造。
func (a *App) loomyTryRelogin(ctx context.Context, acct *Account) (string, error) {
	pwd := a.loomyStoredPassword(acct)
	phone := a.loomyStoredPhone(acct)
	if pwd == "" || phone == "" {
		return "", errors.New("账号未保存密码，无法自动续期")
	}
	session, userid, phoneOut, err := a.loomyLoginByPassword(ctx, phone, pwd)
	if err != nil {
		return "", loomyRedactErr(fmt.Errorf("密码自动续期失败：%w", err), pwd)
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return "", errors.New("密码自动续期失败：账号服务未返回 session")
	}
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	a.loomySaveSession(acct, session)
	if userid != "" {
		acct.Ext["accountId"] = userid
	}
	if phoneOut != "" {
		acct.Ext["phone"] = phoneOut
	}
	acct.Ext["reloginAt"] = time.Now().UnixMilli()
	if err := a.loomyPut(acct); err != nil {
		return "", err
	}
	logf("   · Loomy %s 会话失效，已用密码自动续期", loomyMask(session))
	return session, nil
}

/* ------------------------------------------------------------------ */
/* 单账号签到流程                                                       */
/* ------------------------------------------------------------------ */

func (a *App) loomySigninOne(ctx context.Context, acct *Account, force bool) signinResult {
	now := time.Now().UnixMilli()
	today := bjDay(now, a.cfg.Loc)
	base := signinResult{ID: acct.ID, Label: acct.Label}

	// 1) 防重复：今天已成功且非 force → skipped
	if !force && acct.LastOkDate == today {
		return signinResult{ID: base.ID, Label: base.Label, State: "skipped", Msg: "今日已完成"}
	}

	session := a.loomySessionOf(acct)

	// 2) 缺 session → token_dead，提示重新绑定
	if session == "" {
		acct.LastState = "token_dead"
		acct.LastMsg = "缺少 Loomy 会话，请重新绑定"
		acct.LastRun = now
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "token_dead", Msg: acct.LastMsg}
	}

	// 3) GET points/records（只读）：既取余额，也作为会话有效性判据。
	//    登录失效且账号存有密码 → 先自动重登换新 session，再继续原流程。
	balance, err := a.loomyPointsRecords(ctx, session)
	if err != nil && isLoomyTokenDead(err) && a.loomyStoredPassword(acct) != "" {
		if newSess, rerr := a.loomyTryRelogin(ctx, acct); rerr == nil {
			session = newSess
			balance, err = a.loomyPointsRecords(ctx, session)
		} else {
			logf("   ! Loomy %s 自动续期未成功: %s", loomyMask(session), rerr.Error())
		}
	}
	acct.LastRun = now
	if err != nil {
		state := "error"
		if isLoomyTokenDead(err) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = err.Error()
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: err.Error()}
	}
	if balance != nil {
		acct.Credits = balance
	}

	// 4) POST points/first-login（写操作，不重试；仅在登录失效时先重登再试一次）
	flState, flErr := a.loomyFirstLogin(ctx, session)
	if flErr != nil && isLoomyTokenDead(flErr) && a.loomyStoredPassword(acct) != "" {
		if newSess, rerr := a.loomyTryRelogin(ctx, acct); rerr == nil {
			session = newSess
			flState, flErr = a.loomyFirstLogin(ctx, session)
		} else {
			logf("   ! Loomy %s 自动续期未成功: %s", loomyMask(session), rerr.Error())
		}
	}
	if flErr != nil {
		state := "error"
		if isLoomyTokenDead(flErr) {
			state = "token_dead"
		}
		acct.LastState = state
		acct.LastMsg = flErr.Error()
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: state, Msg: flErr.Error()}
	}

	// 5) 可选：daily-check-in 失败静默忽略，不影响上面结论
	extra := ""
	if ok, _ := a.loomyDailyCheckIn(ctx, session, today); ok {
		extra = "（daily-check-in 亦确认）"
	}

	// 6) 落盘
	if flState == loomyFirstLoginAlready {
		acct.LastState = "already"
		acct.LastMsg = "今日已领"
		acct.LastOkDate = today
		_ = a.loomyPut(acct)
		return signinResult{ID: base.ID, Label: base.Label, State: "already", Msg: acct.LastMsg + extra}
	}

	// 领取成功。积分增量上游未给明确数字，不编造，文案写「已领取」。
	acct.LastState = "checked"
	acct.LastMsg = "已领取每日签到积分" + extra
	acct.LastOkDate = today
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["signedDate"] = today
	acct.TotalSigned++
	_ = a.loomyPut(acct)
	return signinResult{ID: base.ID, Label: base.Label, State: "checked", Msg: acct.LastMsg}
}

/* ------------------------------------------------------------------ */
/* 登录：控制台粘贴 session → 只读验证 → 入库                            */
/* ------------------------------------------------------------------ */

type loomyLoginSession struct {
	Status    string `json:"status"`
	Label     string `json:"label"`
	AccountID string `json:"accountId"`
	Error     string `json:"error"`
	CreatedAt int64  `json:"createdAt"`
}

// loomyCred 描述这次登录带来的续期凭据。
// 密码只有密码登录才有；短信 / 粘贴 session 的账号 password 为空，永远无法自动续期。
type loomyCred struct {
	Mode     string // password / sms / paste
	Phone    string
	Password string
}

// loomyPersist 用验证过的 session 建号入库。同一身份重复绑定只更新（粘贴 session 老行为）。
func (a *App) loomyPersist(ctx context.Context, session, userID string) (*Account, error) {
	return a.loomyPersistWith(ctx, session, userID, loomyCred{Mode: "paste"})
}

// loomyPersistWith 先只读验证 session，再按身份幂等入库/更新。
// 验证失败一律不入库；密码只写进 Account.Ext（随账号密文落盘），绝不进日志与响应。
func (a *App) loomyPersistWith(ctx context.Context, session, userID string, cred loomyCred) (*Account, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		return nil, errors.New("Loomy 会话为空：请粘贴从 Loomy 客户端或抓包获得的 session 字符串")
	}
	// 只读验证：points/records 能过登录关，session 才算有效；验证失败不入库
	balance, err := a.loomyPointsRecords(ctx, session)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("会话验证失败: %w", err), session, cred.Password)
	}
	identity := loomyIdentityOf(session, userID)
	now := time.Now().UnixMilli()

	// 同账号幂等：身份相同则更新既有账号（重复绑定同一账号）
	if identity != "" {
		st := a.storeOf("loomy")
		if list, lerr := st.ListMeta(); lerr == nil {
			for _, meta := range list {
				existing, gerr := st.Get(meta.ID)
				if gerr != nil || existing == nil {
					continue
				}
				if asString(existing.Ext["accountId"]) == identity {
					a.loomySaveSession(existing, session)
					existing.LastState = "new"
					existing.LastMsg = loomyUpdateMsg(cred)
					if balance != nil {
						existing.Credits = balance
					}
					loomyApplyCred(existing, cred)
					_ = st.Put(existing)
					return existing, nil
				}
			}
		}
	}

	id := randToken(9)
	label := "Loomy-" + truncate(id, 4)
	acct := &Account{
		ID:        id,
		Label:     label,
		CreatedAt: now,
		LastState: "new",
		LastMsg:   loomyBindMsg(cred),
		Ext: map[string]any{
			"session":   session,
			"accountId": identity,
		},
	}
	if balance != nil {
		acct.Credits = balance
	}
	loomyApplyCred(acct, cred)
	if err := a.loomyAppend(acct); err != nil {
		return nil, err
	}
	return acct, nil
}

// loomyBindMsg 绑定成功后的状态文案：短信账号必须写明无法自动续期。
func loomyBindMsg(cred loomyCred) string {
	switch cred.Mode {
	case "password":
		return "密码登录已绑定，尚未运行（会话失效会自动续期）"
	case "sms":
		return "短信登录已绑定，尚未运行（无法自动续期，约 14 天后需重新登录）"
	default:
		return "会话已绑定，尚未运行"
	}
}

// loomyUpdateMsg 重复绑定（同一身份）时的文案；粘贴 session 保持原有「会话已更新」。
func loomyUpdateMsg(cred loomyCred) string {
	switch cred.Mode {
	case "password":
		return "密码登录已更新（会话失效会自动续期）"
	case "sms":
		return "短信登录已更新（无法自动续期，约 14 天后需重新登录）"
	default:
		return "会话已更新"
	}
}

// loomyApplyCred 把登录方式与续期凭据写进 Ext。
// 粘贴 session（Mode=="paste"）保持既有行为，一个键都不动。
func loomyApplyCred(acct *Account, cred loomyCred) {
	if acct == nil || cred.Mode == "" || cred.Mode == "paste" {
		return
	}
	if acct.Ext == nil {
		acct.Ext = map[string]any{}
	}
	acct.Ext["loginMode"] = cred.Mode
	if cred.Phone != "" {
		acct.Ext["phone"] = cred.Phone
	}
	if cred.Mode == "password" && cred.Password != "" {
		acct.Ext["password"] = cred.Password
	} else {
		// 短信登录：绝不存密码（也无法自动续期）
		delete(acct.Ext, "password")
	}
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
	MsgID    string `json:"msgid"`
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
		MsgID:    strings.TrimSpace(firstNonEmpty(asString(jget(m, "msgid")), asString(jget(m, "msgId")))),
		Session:  strings.TrimSpace(asString(jget(m, "session"))),
	}
	if c.Mode == "" {
		c.Mode = "session"
	}
	return c, true
}

// CompleteLogin 登录落点：claim 的 text 支持三种模式
//   - {"mode":"password","phone":"…","password":"…"}
//   - {"mode":"sms","phone":"…","code":"…","msgid":"…"}
//   - {"mode":"session","session":"…"} 或直接粘贴 session 字符串（老行为）
//
// 任何一步失败都不入库；密码绝不出现在错误文案里。
func (p *loomyPlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) {
	text := strings.TrimSpace(firstNonEmpty(in.Text, in.URL))
	if text == "" {
		err := errors.New("Loomy 会话为空：请粘贴 Loomy 客户端的 session 字符串")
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
	case "sms":
		via = "sms"
		acct, err = a.loomyClaimBySMS(ctx, claim)
	case "session":
		via = "paste"
		acct, err = a.loomyPersist(ctx, claim.Session, "")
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

// loomyClaimByPassword 密码登录：账号服务换 session → 只读验证 → 入库（密码存 Ext）。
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
	return a.loomyPersistWith(ctx, session, userid, loomyCred{
		Mode:     "password",
		Phone:    firstNonEmpty(strings.TrimSpace(phoneOut), phone),
		Password: c.Password,
	})
}

// loomyClaimBySMS 短信登录：checkCode 换 session → 只读验证 → 入库（不存密码）。
func (a *App) loomyClaimBySMS(ctx context.Context, c loomyClaim) (*Account, error) {
	phone := loomyNormalizePhone(c.Phone)
	if phone == "" {
		return nil, errors.New("请填写手机号")
	}
	if c.Code == "" {
		return nil, errors.New("请填写短信验证码")
	}
	if c.MsgID == "" {
		return nil, errors.New("缺少 msgid：请先点「发送验证码」")
	}
	session, userid, phoneOut, err := a.loomyCheckCode(ctx, phone, c.Code, c.MsgID)
	if err != nil {
		return nil, loomyRedactErr(fmt.Errorf("短信登录失败：%w", err), session)
	}
	return a.loomyPersistWith(ctx, session, userid, loomyCred{
		Mode:  "sms",
		Phone: firstNonEmpty(strings.TrimSpace(phoneOut), phone),
	})
}

// SendLoginCode 短信发码（POST /<key>/api/login/sms）。
// msgid 由前端持有、随 claim 一起提交，服务端不存。
func (p *loomyPlatform) SendLoginCode(ctx context.Context, a *App, body map[string]any) (map[string]any, error) {
	phone := loomyNormalizePhone(asString(body["phone"]))
	if phone == "" {
		return nil, errors.New("请填写手机号")
	}
	msgid, err := a.loomySendMsgCode(ctx, phone)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "msgid": msgid}, nil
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
	return a.loomySigninOne(ctx, acct, force)
}

// Keepalive 只读探活：GET 一次 points/records，登录态过得了就算活着。
// 会话失效且账号存有密码 → 自动用密码重登换新 session，再探一次。
func (p *loomyPlatform) Keepalive(ctx context.Context, a *App, acct *Account) error {
	session := a.loomySessionOf(acct)
	if session == "" {
		return errLoomyTokenDead
	}
	_, err := a.loomyPointsRecords(ctx, session)
	if err != nil && isLoomyTokenDead(err) && a.loomyStoredPassword(acct) != "" {
		newSess, rerr := a.loomyTryRelogin(ctx, acct)
		if rerr != nil {
			logf("   ! Loomy %s 自动续期未成功: %s", loomyMask(session), rerr.Error())
		} else {
			session = newSess
			_, err = a.loomyPointsRecords(ctx, session)
		}
	}
	if err != nil {
		if isLoomyTokenDead(err) {
			acct.LastState = "token_dead"
			acct.LastMsg = err.Error()
			acct.LastRun = time.Now().UnixMilli()
			_ = a.loomyPut(acct)
		}
		return err
	}
	return nil
}
