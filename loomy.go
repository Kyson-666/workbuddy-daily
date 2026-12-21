package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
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

	// 3) GET points/records（只读）：既取余额，也作为会话有效性判据
	balance, err := a.loomyPointsRecords(ctx, session)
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

	// 4) POST points/first-login（写操作，不重试）
	flState, flErr := a.loomyFirstLogin(ctx, session)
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

// loomyPersist 用验证过的 session 建号入库。同一身份重复绑定只更新。
func (a *App) loomyPersist(ctx context.Context, session, userID string) (*Account, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		return nil, errors.New("Loomy 会话为空：请粘贴从 Loomy 客户端或抓包获得的 session 字符串")
	}
	// 只读验证：points/records 能过登录关，session 才算有效；验证失败不入库
	balance, err := a.loomyPointsRecords(ctx, session)
	if err != nil {
		return nil, fmt.Errorf("会话验证失败: %w", err)
	}
	identity := loomyIdentityOf(session, userID)
	now := time.Now().UnixMilli()

	// 同账号幂等：身份相同则更新既有账号（重复粘贴同一账号的 session）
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
					existing.LastMsg = "会话已更新"
					if balance != nil {
						existing.Credits = balance
					}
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
		LastMsg:   "会话已绑定，尚未运行",
		Ext: map[string]any{
			"session":   session,
			"accountId": identity,
		},
	}
	if balance != nil {
		acct.Credits = balance
	}
	if err := a.loomyAppend(acct); err != nil {
		return nil, err
	}
	return acct, nil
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

// CompleteLogin 控制台粘贴绑定落点：LoginInput.Text 是 session 字符串。
// 先只读验证，验证失败则不入库；成功/失败都写回会话，控制台轮询立刻可见。
func (p *loomyPlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) {
	session := strings.TrimSpace(firstNonEmpty(in.Text, in.URL))
	if session == "" {
		err := errors.New("Loomy 会话为空：请粘贴 Loomy 客户端的 session 字符串")
		a.markLoomyLoginError(id, err)
		return nil, err
	}
	acct, err := a.loomyPersist(ctx, session, "")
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
	return &LoginOutcome{ID: acct.ID, Label: acct.Label, Via: "paste"}, nil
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
func (p *loomyPlatform) Keepalive(ctx context.Context, a *App, acct *Account) error {
	session := a.loomySessionOf(acct)
	if session == "" {
		return errLoomyTokenDead
	}
	if _, err := a.loomyPointsRecords(ctx, session); err != nil {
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
