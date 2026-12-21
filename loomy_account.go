package main

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

/* ================================================================== */
/* 讯飞账号服务协议层（Loomy 登录用）                                    */
/*                                                                    */
/* 与 wb-proxy/loomy-proxy/protocol.mjs 逐字节对齐：                     */
/*   · HMAC-SHA1 9 行 stringToSign（空行不能省略）                       */
/*   · RFC3986 逐段转义 = encodeURIComponent + 额外转义 !'()*            */
/*   · base64(md5(body))，空体返回空串                                  */
/*   · RSA-PKCS1v15 加密密码（服务端下发 DER SPKI 公钥）                  */
/*                                                                    */
/* 密钥安全：akSecret 只参与 HMAC 计算，绝不进入任何日志 / 错误文案。      */
/* ================================================================== */

const (
	loomyAcctPathPuKey     = "/login/account/getPuKey"
	loomyAcctPathByPwd     = "/login/account/byPwd"
	loomyAcctPathSendCode  = "/login/phone/sendMsgCode"
	loomyAcctPathCheckCode = "/login/phone/checkCode"

	loomyAcctCodeOK        = "000000"
	loomyAcctContentType   = "application/json"
	loomyAcctModelID       = "Web"
	loomyAcctVersion       = "1.0.0"
	loomyAcctDevID         = "web"
	loomyAcctUA            = "Loomy|Desktop|Electron|macOS"
	loomyAcctCountryCode   = "86"
	loomyAcctSessionExpire = 14 * 24 * 3600 // 1209600
	loomyAcctCodeExpire    = 300
	loomyAcctTimeout       = 20 * time.Second
	loomyAcctClipLen       = 200
)

// 默认凭据，可用环境变量覆盖；测试直接改这些变量即可指向 httptest。
var (
	loomyAccountBase     = envOr("LOOMY_ACCOUNT_BASE", "https://account.xfinfr.com")
	loomyAccountAKID     = envOr("LOOMY_AK_ID", "2thryby66wxi53sk")
	loomyAccountAKSecret = envOr("LOOMY_AK_SECRET", "zsak6eadrbawz683wf5r3m2snrwj868r")
	loomyAccountAppID    = envOr("LOOMY_APPID", "GM3LOOMY")
)

/* ---------------- 纯函数：转义 / MD5 / 签名 ---------------- */

const loomyAcctUpperHex = "0123456789ABCDEF"

// loomyRFC3986Escape 等价于 JS：
//
//	encodeURIComponent(s).replace(/[!'()*]/g, c => '%' + c.charCodeAt(0).toString(16).toUpperCase())
//
// 未保留集合 = A-Za-z0-9 - _ . ~（!'()* 已被额外转义）。
// 不能用 url.QueryEscape（空格变 +）或 url.PathEscape（不转义 !'()*）。
func loomyRFC3986Escape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(loomyAcctUpperHex[c>>4])
		b.WriteByte(loomyAcctUpperHex[c&0x0f])
	}
	return b.String()
}

// loomyAcctContentMD5 = base64(md5(body))；body 为空串时返回空串。
func loomyAcctContentMD5(body string) string {
	if body == "" {
		return ""
	}
	sum := md5.Sum([]byte(body))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// loomyAcctKV 是有序 query 键值对（JS 对象按插入序，Go map 无序，必须显式有序）。
type loomyAcctKV struct {
	K string
	V any // nil → 空串
}

// loomyAcctSignArgs 是 stringToSign 的入参。
type loomyAcctSignArgs struct {
	Method      string
	Path        string
	Query       []loomyAcctKV
	Body        string
	ContentType string
	Date        string
	Nonce       string
}

func loomyAcctQueryValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// loomyAcctEscapedPath：补前导 /、剥尾部斜杠（长度 > 1 时）、逐段转义后用 / 拼回。
func loomyAcctEscapedPath(p string) string {
	if p != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = loomyRFC3986Escape(s)
	}
	return strings.Join(segs, "/")
}

// loomyAcctEscapedQuery：按 k=v 拼、& 连接，k 与 v 都转义。
func loomyAcctEscapedQuery(query []loomyAcctKV) string {
	if len(query) == 0 {
		return ""
	}
	parts := make([]string, 0, len(query))
	for _, kv := range query {
		parts = append(parts, loomyRFC3986Escape(kv.K)+"="+loomyRFC3986Escape(loomyAcctQueryValue(kv.V)))
	}
	return strings.Join(parts, "&")
}

// loomyAcctStringToSign 拼 9 行（METHOD / path / query / md5 / contentType / date / nonce /
// signedHeaders / canonical）。本任务不使用 x-* 自定义头，最后两行是空串但**不能省略**。
func loomyAcctStringToSign(a loomyAcctSignArgs) string {
	ct := a.ContentType
	if ct == "" {
		ct = loomyAcctContentType
	}
	return strings.Join([]string{
		strings.ToUpper(a.Method),
		loomyAcctEscapedPath(a.Path),
		loomyAcctEscapedQuery(a.Query),
		loomyAcctContentMD5(a.Body),
		ct,
		a.Date,
		a.Nonce,
		"", // signedHeaders
		"", // canonical
	}, "\n")
}

// loomyAcctSign = base64(HMAC-SHA1(secret, stringToSign))。
func loomyAcctSign(secret string, a loomyAcctSignArgs) string {
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(loomyAcctStringToSign(a)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// loomyAcctNonce 生成 UUID v4（8-4-4-4-12），crypto/rand。
func loomyAcctNonce() string {
	b := randomBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// loomyAcctTraceID = 16 字节随机 hex（32 位）。
func loomyAcctTraceID() string { return randomHex(16) }

// loomyAcctHeaders 组装 5 个签名头；Content-MD5 仅 body 非空时出现。
func loomyAcctHeaders(akID, akSecret, method, path, body, date, nonce string) map[string]string {
	sig := loomyAcctSign(akSecret, loomyAcctSignArgs{
		Method: method, Path: path, Body: body,
		ContentType: loomyAcctContentType, Date: date, Nonce: nonce,
	})
	h := map[string]string{
		"Authorization": "account " + akID + ":" + sig,
		"Date":          date,
		"Nonce":         nonce,
		"Content-Type":  loomyAcctContentType,
	}
	if md5s := loomyAcctContentMD5(body); md5s != "" {
		h["Content-MD5"] = md5s
	}
	return h
}

/* ---------------- RSA ---------------- */

// loomyRSAEncryptPassword：base64 DER SPKI 公钥 → PKCS1v15 加密 → base64。
func loomyRSAEncryptPassword(plain, derBase64 string) (string, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(derBase64))
	if err != nil {
		return "", fmt.Errorf("公钥 base64 解码失败：%w", err)
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", fmt.Errorf("公钥解析失败（非 DER SPKI）：%w", err)
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("下发的公钥不是 RSA 公钥")
	}
	ct, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(plain))
	if err != nil {
		return "", fmt.Errorf("RSA 加密失败：%w", err)
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

/* ---------------- 错误 ---------------- */

type loomyAccountError struct {
	Msg    string
	Code   string
	Status int
}

func (e *loomyAccountError) Error() string { return e.Msg }

/* ---------------- 响应处理 ---------------- */

// loomyAcctCode 取业务码：优先 code，其次 errorCode。
func loomyAcctCode(payload map[string]any) string {
	if s := asString(jget(payload, "code")); s != "" {
		return s
	}
	return asString(jget(payload, "errorCode"))
}

// loomyAcctAssertOK：code 存在且 != "000000" 即失败，文案取 desc 或 message。
func loomyAcctAssertOK(payload map[string]any) error {
	code := loomyAcctCode(payload)
	if code == "" || code == loomyAcctCodeOK {
		return nil
	}
	desc := firstNonEmpty(asString(jget(payload, "desc")), asString(jget(payload, "message")))
	if desc == "" {
		desc = code
	}
	return &loomyAccountError{Msg: "账号服务返回 code=" + code + "：" + desc, Code: code}
}

// loomyAcctDataNode：优先取 data 节点，否则用平铺 payload。
func loomyAcctDataNode(payload map[string]any) map[string]any {
	if d := asMap(payload["data"]); d != nil {
		return d
	}
	return payload
}

// loomyAcctExtractSession：session 必填；userid/userId；phone/loginid。
func loomyAcctExtractSession(node map[string]any, payload any) (session, userid, phone string, err error) {
	session = strings.TrimSpace(asString(jget(node, "session")))
	if session == "" {
		return "", "", "", &loomyAccountError{
			Msg:  "登录成功但未返回 session：" + truncate(string(mustJSON(payload)), loomyAcctClipLen),
			Code: "NO_SESSION",
		}
	}
	userid = firstNonEmpty(asString(jget(node, "userid")), asString(jget(node, "userId")))
	phone = firstNonEmpty(asString(jget(node, "phone")), asString(jget(node, "loginid")))
	return session, userid, phone, nil
}

/* ---------------- 请求 ---------------- */

type loomyAcctBase struct {
	AppID   string `json:"appid"`
	ModelID string `json:"modelid"`
	Version string `json:"version"`
	DevID   string `json:"devid"`
	UA      string `json:"ua"`
	TraceID string `json:"traceid"`
}

// loomyAcctBuildBody 组请求体信封；param 为 nil 时**只发 base**。
func loomyAcctBuildBody(appid string, param any) ([]byte, error) {
	base := loomyAcctBase{
		AppID:   appid,
		ModelID: loomyAcctModelID,
		Version: loomyAcctVersion,
		DevID:   loomyAcctDevID,
		UA:      loomyAcctUA,
		TraceID: loomyAcctTraceID(),
	}
	env := map[string]any{"base": base}
	if param != nil {
		env["param"] = param
	}
	return json.Marshal(env)
}

// loomyAcctCallRaw 发一次带签名的 POST，返回已过业务码校验的原始 payload。
func (a *App) loomyAcctCallRaw(ctx context.Context, path string, param any) (map[string]any, error) {
	body, err := loomyAcctBuildBody(loomyAccountAppID, param)
	if err != nil {
		return nil, fmt.Errorf("账号服务请求体序列化失败：%w", err)
	}
	bodyStr := string(body)
	date := time.Now().UTC().Format(http.TimeFormat)
	nonce := loomyAcctNonce()
	headers := loomyAcctHeaders(loomyAccountAKID, loomyAccountAKSecret, http.MethodPost, path, bodyStr, date, nonce)

	url := strings.TrimRight(loomyAccountBase, "/") + path

	cctx, cancel := context.WithTimeout(ctx, loomyAcctTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodPost, url, strings.NewReader(bodyStr))
	if err != nil {
		return nil, fmt.Errorf("账号服务请求构造失败：%w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		// 不带 URL 之外的可疑信息；akSecret 不会出现在这里
		return nil, &loomyAccountError{Msg: "账号服务连接失败：" + err.Error(), Code: "NETWORK"}
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("账号服务响应读取失败：%w", err)
	}
	text := string(raw)

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, &loomyAccountError{
			Msg:    fmt.Sprintf("账号服务 HTTP %d：%s", res.StatusCode, truncate(text, loomyAcctClipLen)),
			Code:   fmt.Sprintf("HTTP_%d", res.StatusCode),
			Status: res.StatusCode,
		}
	}

	var doc any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, &loomyAccountError{
			Msg:    fmt.Sprintf("账号服务 HTTP %d：%s", res.StatusCode, truncate(text, loomyAcctClipLen)),
			Code:   fmt.Sprintf("HTTP_%d", res.StatusCode),
			Status: res.StatusCode,
		}
	}
	payload := asMap(doc)
	if payload == nil {
		return nil, &loomyAccountError{
			Msg:    fmt.Sprintf("账号服务 HTTP %d：%s", res.StatusCode, truncate(text, loomyAcctClipLen)),
			Code:   fmt.Sprintf("HTTP_%d", res.StatusCode),
			Status: res.StatusCode,
		}
	}
	if err := loomyAcctAssertOK(payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// loomyAccountCall 发一次带签名的 POST，返回 data 节点（无 data 时返回平铺 payload）。
func (a *App) loomyAccountCall(ctx context.Context, path string, param any) (map[string]any, error) {
	payload, err := a.loomyAcctCallRaw(ctx, path, param)
	if err != nil {
		return nil, err
	}
	return loomyAcctDataNode(payload), nil
}

/* ---------------- 四个接口 ---------------- */

// loomyGetPuKey 取公钥：param 为 nil（只发 base）。返回 (pukey, rcode)。
func (a *App) loomyGetPuKey(ctx context.Context) (pukey, rcode string, err error) {
	payload, err := a.loomyAcctCallRaw(ctx, loomyAcctPathPuKey, nil)
	if err != nil {
		return "", "", err
	}
	node := loomyAcctDataNode(payload)
	pukey = firstNonEmpty(asString(jget(node, "pukey")), asString(jget(node, "publicKey")))
	rcode = asString(jget(node, "rcode"))
	if pukey == "" {
		return "", "", &loomyAccountError{
			Msg:  "getPuKey 未返回公钥：" + truncate(string(mustJSON(payload)), loomyAcctClipLen),
			Code: "NO_PUKEY",
		}
	}
	return pukey, rcode, nil
}

// loomyLoginByPassword：getPuKey → RSA → byPwd → (session, userid, phone)。
func (a *App) loomyLoginByPassword(ctx context.Context, loginid, password string) (session, userid, phone string, err error) {
	pukey, rcode, err := a.loomyGetPuKey(ctx)
	if err != nil {
		return "", "", "", err
	}
	enc, err := loomyRSAEncryptPassword(password, pukey)
	if err != nil {
		return "", "", "", err
	}
	payload, err := a.loomyAcctCallRaw(ctx, loomyAcctPathByPwd, map[string]any{
		"loginid":  loginid,
		"password": enc,
		"rcode":    rcode,
		"type":     1,
		"expire":   loomyAcctSessionExpire,
	})
	if err != nil {
		return "", "", "", err
	}
	return loomyAcctExtractSession(loomyAcctDataNode(payload), payload)
}

// loomySendMsgCode 短信发码 → msgid。
func (a *App) loomySendMsgCode(ctx context.Context, phone string) (msgid string, err error) {
	payload, err := a.loomyAcctCallRaw(ctx, loomyAcctPathSendCode, map[string]any{
		"ccode":  loomyAcctCountryCode,
		"phone":  phone,
		"expire": loomyAcctCodeExpire,
	})
	if err != nil {
		return "", err
	}
	node := loomyAcctDataNode(payload)
	msgid = strings.TrimSpace(asString(jget(node, "msgid")))
	if msgid == "" {
		return "", &loomyAccountError{
			Msg:  "sendMsgCode 未返回 msgid：" + truncate(string(mustJSON(payload)), loomyAcctClipLen),
			Code: "NO_MSGID",
		}
	}
	return msgid, nil
}

// loomyCheckCode 短信验证 → (session, userid, phone)。
func (a *App) loomyCheckCode(ctx context.Context, phone, code, msgid string) (session, userid, phoneOut string, err error) {
	payload, err := a.loomyAcctCallRaw(ctx, loomyAcctPathCheckCode, map[string]any{
		"ccode":  loomyAcctCountryCode,
		"phone":  phone,
		"mcode":  code,
		"msgid":  msgid,
		"expire": loomyAcctSessionExpire,
	})
	if err != nil {
		return "", "", "", err
	}
	return loomyAcctExtractSession(loomyAcctDataNode(payload), payload)
}
