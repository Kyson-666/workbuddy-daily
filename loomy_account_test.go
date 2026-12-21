package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

/* ================================================================== */
/* 讯飞账号服务协议层单测：全部本地计算 + httptest 假上游，不联网          */
/* ================================================================== */

const (
	// 交叉验证基准向量（Node 参考实现 wb-proxy/loomy-proxy/protocol.mjs 的原始输出）
	loomyAcctVecDate  = "Mon, 21 Dec 2026 03:00:00 GMT"
	loomyAcctVecNonce = "11111111-2222-3333-4444-555555555555"
)

// Node 侧原始输出（`node --input-type=module -e ...` 直接打印，2026-12-21 生成）。
var loomyAcctNodeVectors = []struct {
	name   string
	secret string
	args   loomyAcctSignArgs
	sts    string
	sig    string
}{
	{
		name:   "base",
		secret: "S",
		args: loomyAcctSignArgs{
			Method: "POST", Path: "/login/account/byPwd", Query: nil,
			Body: `{"base":{}}`, ContentType: "application/json",
			Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
		},
		sts: "POST\n/login/account/byPwd\n\nTBnug2jaLR2k7oAQDMDyMw==\napplication/json\n" +
			loomyAcctVecDate + "\n" + loomyAcctVecNonce + "\n\n",
		sig: "1zCDkzNDUsjBZSZBXktdbR6Miuk=",
	},
	{
		name:   "special",
		secret: "S",
		args: loomyAcctSignArgs{
			Method: "post", Path: "/login/a b/!'()*中文/seg",
			Query: []loomyAcctKV{
				{K: "k!*()", V: "v!'()*中文"},
				{K: "b", V: "a/b=c&d e"},
				{K: "empty", V: nil},
			},
			Body: `{"a":"中文"}`, ContentType: "application/json",
			Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
		},
		sts: "POST\n/login/a%20b/%21%27%28%29%2A%E4%B8%AD%E6%96%87/seg\n" +
			"k%21%2A%28%29=v%21%27%28%29%2A%E4%B8%AD%E6%96%87&b=a%2Fb%3Dc%26d%20e&empty=\n" +
			"qLO3X49XwGeKJhdX6gHcCA==\napplication/json\n" +
			loomyAcctVecDate + "\n" + loomyAcctVecNonce + "\n\n",
		sig: "CKiC6EDhFX44IkqQqWFBoKm7OL4=",
	},
	{
		name:   "trail",
		secret: "sec",
		args: loomyAcctSignArgs{
			Method: "GET", Path: "/login/account/getPuKey/", Query: []loomyAcctKV{},
			Body: "", ContentType: "application/json",
			Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
		},
		sts: "GET\n/login/account/getPuKey\n\n\napplication/json\n" +
			loomyAcctVecDate + "\n" + loomyAcctVecNonce + "\n\n",
		sig: "U3kNZhEAHbJWLnK6whSRFYwztjw=",
	},
	{
		name:   "noslash",
		secret: "sec",
		args: loomyAcctSignArgs{
			Method: "POST", Path: "login/account/byPwd", Query: nil,
			Body: "", ContentType: "application/json",
			Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
		},
		sts: "POST\n/login/account/byPwd\n\n\napplication/json\n" +
			loomyAcctVecDate + "\n" + loomyAcctVecNonce + "\n\n",
		sig: "YWSOnN10PdDkPltZBocjWZhNfyA=",
	},
	{
		name:   "root",
		secret: "sec",
		args: loomyAcctSignArgs{
			Method: "POST", Path: "/", Query: nil,
			Body: "x", ContentType: "application/json",
			Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
		},
		sts: "POST\n/\n\nndTkYSaMgDT1yFZOFVxnpg==\napplication/json\n" +
			loomyAcctVecDate + "\n" + loomyAcctVecNonce + "\n\n",
		sig: "6rFPrvQTEmXQQNFcaHuZjzqDoio=",
	},
}

// TestLoomyAcctSignCrossCheckNode 与 Node 参考实现逐字段比对 stringToSign 与 signature。
func TestLoomyAcctSignCrossCheckNode(t *testing.T) {
	for _, v := range loomyAcctNodeVectors {
		v := v
		t.Run(v.name, func(t *testing.T) {
			gotSTS := loomyAcctStringToSign(v.args)
			gotSig := loomyAcctSign(v.secret, v.args)
			t.Logf("Go   sts=%q sig=%q", gotSTS, gotSig)
			t.Logf("Node sts=%q sig=%q", v.sts, v.sig)
			if gotSTS != v.sts {
				t.Errorf("stringToSign 不一致\n--- got ---\n%q\n--- want (Node) ---\n%q", gotSTS, v.sts)
			}
			if gotSig != v.sig {
				t.Errorf("signature 不一致\n got = %q\nwant = %q (Node)", gotSig, v.sig)
			}
		})
	}
}

// TestLoomyAcctStringToSignNineLines 断言 9 行拼装与空行不能省略。
func TestLoomyAcctStringToSignNineLines(t *testing.T) {
	sts := loomyAcctStringToSign(loomyAcctSignArgs{
		Method: "post", Path: "/a/b", Body: "", Date: "D", Nonce: "N",
	})
	lines := strings.Split(sts, "\n")
	if len(lines) != 9 {
		t.Fatalf("stringToSign 必须是 9 行，实际 %d 行：%q", len(lines), lines)
	}
	want := []string{"POST", "/a/b", "", "", "application/json", "D", "N", "", ""}
	for i, w := range want {
		if lines[i] != w {
			t.Errorf("第 %d 行 = %q，期望 %q", i+1, lines[i], w)
		}
	}
	// 末尾两个空行 = signedHeaders / canonical，不能被裁掉
	if !strings.HasSuffix(sts, "\n\n") {
		t.Errorf("末尾必须保留两个空行，实际 %q", sts)
	}
	// 小写 method 必须升为大写
	if lines[0] != "POST" {
		t.Errorf("method 必须大写，实际 %q", lines[0])
	}
}

// TestLoomyAcctEscapedPath 路径边界：补前导斜杠、剥尾部斜杠、逐段转义。
func TestLoomyAcctEscapedPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/login/account/byPwd", "/login/account/byPwd"},
		{"login/account/byPwd", "/login/account/byPwd"},
		{"/login/account/getPuKey/", "/login/account/getPuKey"},
		{"/", "/"},
		{"", ""},
		{"/a b/c", "/a%20b/c"},
		{"/!'()*", "/%21%27%28%29%2A"},
		{"/中文", "/%E4%B8%AD%E6%96%87"},
		{"/a//b", "/a//b"},
	}
	for _, c := range cases {
		if got := loomyAcctEscapedPath(c.in); got != c.want {
			t.Errorf("loomyAcctEscapedPath(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestLoomyAcctRFC3986Escape 转义边界：!'()*、空格、中文、/、=、&、~。
func TestLoomyAcctRFC3986Escape(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"abcXYZ019", "abcXYZ019"},
		{"-_.~", "-_.~"},                   // 未保留集合
		{"!'()*", "%21%27%28%29%2A"},       // 必须额外转义
		{"a b", "a%20b"},                   // 空格是 %20，绝不是 +
		{"中文", "%E4%B8%AD%E6%96%87"},       // UTF-8 逐字节大写 hex
		{"/", "%2F"},
		{"=", "%3D"},
		{"&", "%26"},
		{"?", "%3F"},
		{"+", "%2B"},
		{"%", "%25"},
		{"a/b=c&d e", "a%2Fb%3Dc%26d%20e"},
		{"v!'()*中文", "v%21%27%28%29%2A%E4%B8%AD%E6%96%87"},
	}
	for _, c := range cases {
		if got := loomyRFC3986Escape(c.in); got != c.want {
			t.Errorf("loomyRFC3986Escape(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestLoomyAcctEscapedQuery 有序、nil → 空串。
func TestLoomyAcctEscapedQuery(t *testing.T) {
	if got := loomyAcctEscapedQuery(nil); got != "" {
		t.Errorf("nil query = %q，期望空串", got)
	}
	if got := loomyAcctEscapedQuery([]loomyAcctKV{}); got != "" {
		t.Errorf("空 query = %q，期望空串", got)
	}
	got := loomyAcctEscapedQuery([]loomyAcctKV{
		{K: "k!*()", V: "v!'()*中文"},
		{K: "b", V: "a/b=c&d e"},
		{K: "empty", V: nil},
	})
	want := "k%21%2A%28%29=v%21%27%28%29%2A%E4%B8%AD%E6%96%87&b=a%2Fb%3Dc%26d%20e&empty="
	if got != want {
		t.Errorf("query = %q，期望 %q", got, want)
	}
}

// TestLoomyAcctContentMD5 空体返回空串；非空为 base64(md5)。
func TestLoomyAcctContentMD5(t *testing.T) {
	if got := loomyAcctContentMD5(""); got != "" {
		t.Errorf("空 body 的 md5 = %q，期望空串", got)
	}
	if got := loomyAcctContentMD5(`{"base":{}}`); got != "TBnug2jaLR2k7oAQDMDyMw==" {
		t.Errorf("md5 = %q，期望 TBnug2jaLR2k7oAQDMDyMw==", got)
	}
	if got := loomyAcctContentMD5("x"); got != "ndTkYSaMgDT1yFZOFVxnpg==" {
		t.Errorf("md5 = %q，期望 ndTkYSaMgDT1yFZOFVxnpg==", got)
	}
}

// TestLoomyAcctHeaders 5 个头齐全；Content-MD5 仅 body 非空时出现；签名可复算。
func TestLoomyAcctHeaders(t *testing.T) {
	h := loomyAcctHeaders("AK", "SK", "POST", "/login/account/byPwd",
		`{"base":{}}`, loomyAcctVecDate, loomyAcctVecNonce)
	for _, k := range []string{"Authorization", "Date", "Nonce", "Content-Type"} {
		if h[k] == "" {
			t.Errorf("缺少请求头 %s", k)
		}
	}
	if h["Content-MD5"] != "TBnug2jaLR2k7oAQDMDyMw==" {
		t.Errorf("Content-MD5 = %q", h["Content-MD5"])
	}
	if h["Content-Type"] != "application/json" {
		t.Errorf("Content-Type = %q", h["Content-Type"])
	}
	if h["Date"] != loomyAcctVecDate || h["Nonce"] != loomyAcctVecNonce {
		t.Errorf("Date/Nonce 未透传：%q / %q", h["Date"], h["Nonce"])
	}
	wantSig := loomyAcctSign("SK", loomyAcctSignArgs{
		Method: "POST", Path: "/login/account/byPwd", Body: `{"base":{}}`,
		ContentType: "application/json", Date: loomyAcctVecDate, Nonce: loomyAcctVecNonce,
	})
	if h["Authorization"] != "account AK:"+wantSig {
		t.Errorf("Authorization = %q，期望 %q", h["Authorization"], "account AK:"+wantSig)
	}
	if strings.Contains(h["Authorization"], "SK") {
		t.Error("akSecret 泄漏进了 Authorization")
	}

	// 空 body → 没有 Content-MD5
	h2 := loomyAcctHeaders("AK", "SK", "POST", "/x", "", loomyAcctVecDate, loomyAcctVecNonce)
	if _, ok := h2["Content-MD5"]; ok {
		t.Error("body 为空时不应出现 Content-MD5")
	}
}

var loomyAcctUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestLoomyAcctNonceAndTraceID nonce 为 UUID v4，traceid 为 32 位 hex，且每次不同。
func TestLoomyAcctNonceAndTraceID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		n := loomyAcctNonce()
		if !loomyAcctUUIDRe.MatchString(n) {
			t.Fatalf("nonce 不是 UUID v4：%q", n)
		}
		if seen[n] {
			t.Fatalf("nonce 重复：%q", n)
		}
		seen[n] = true

		tr := loomyAcctTraceID()
		if len(tr) != 32 || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(tr) {
			t.Fatalf("traceid 不是 32 位 hex：%q", tr)
		}
	}
}

// TestLoomyAcctBuildBody base 字段正确；param 为 nil 时只发 base。
func TestLoomyAcctBuildBody(t *testing.T) {
	b, err := loomyAcctBuildBody("GM3LOOMY", nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["param"]; ok {
		t.Errorf("param 为 nil 时不应出现 param 字段：%s", b)
	}
	base := asMap(m["base"])
	if base == nil {
		t.Fatalf("缺少 base：%s", b)
	}
	for k, want := range map[string]string{
		"appid":   "GM3LOOMY",
		"modelid": "Web",
		"version": "1.0.0",
		"devid":   "web",
		"ua":      "Loomy|Desktop|Electron|macOS",
	} {
		if got := asString(base[k]); got != want {
			t.Errorf("base.%s = %q，期望 %q", k, got, want)
		}
	}
	tr := asString(base["traceid"])
	if len(tr) != 32 || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(tr) {
		t.Errorf("base.traceid 不是 32 位 hex：%q", tr)
	}

	b2, err := loomyAcctBuildBody("GM3LOOMY", map[string]any{"phone": "13800000000"})
	if err != nil {
		t.Fatal(err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(b2, &m2); err != nil {
		t.Fatal(err)
	}
	p := asMap(m2["param"])
	if p == nil || asString(p["phone"]) != "13800000000" {
		t.Errorf("param 未正确序列化：%s", b2)
	}
}

// TestLoomyAcctRSA 现场生成密钥对 → MarshalPKIXPublicKey → base64 → 加密 → 私钥解密还原。
func TestLoomyAcctRSA(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(der)

	plain := "P@ssw0rd!中文"
	encB64, err := loomyRSAEncryptPassword(plain, pubB64)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := base64.StdEncoding.DecodeString(encB64)
	if err != nil {
		t.Fatal(err)
	}
	got, err := rsa.DecryptPKCS1v15(rand.Reader, priv, ct)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != plain {
		t.Errorf("解密结果 = %q，期望 %q", got, plain)
	}

	// 两次加密密文必须不同（PKCS1v15 随机填充）
	enc2, err := loomyRSAEncryptPassword(plain, pubB64)
	if err != nil {
		t.Fatal(err)
	}
	if enc2 == encB64 {
		t.Error("PKCS1v15 密文不应相同（缺少随机填充）")
	}

	// 非法公钥必须报错
	if _, err := loomyRSAEncryptPassword("x", "!!!not-base64!!!"); err == nil {
		t.Error("非法 base64 公钥应报错")
	}
	if _, err := loomyRSAEncryptPassword("x", base64.StdEncoding.EncodeToString([]byte("garbage"))); err == nil {
		t.Error("非 DER SPKI 公钥应报错")
	}
}

/* ---------------- httptest 假上游 ---------------- */

// withLoomyAcctServer 起假账号服务，并把 base / 凭据指向它（结束自动还原）。
func withLoomyAcctServer(t *testing.T, h http.HandlerFunc) *App {
	t.Helper()
	srv := httptest.NewServer(h)
	oldBase, oldID, oldSec, oldApp := loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID
	loomyAccountBase = srv.URL
	loomyAccountAKID = "test-ak"
	loomyAccountAKSecret = "test-secret"
	loomyAccountAppID = "GM3LOOMY"
	t.Cleanup(func() {
		loomyAccountBase, loomyAccountAKID, loomyAccountAKSecret, loomyAccountAppID = oldBase, oldID, oldSec, oldApp
		srv.Close()
	})
	return &App{}
}

func loomyAcctWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// loomyAcctVerifySignedRequest 在假上游里复算签名，断言 5 个头与信封都对。
func loomyAcctVerifySignedRequest(t *testing.T, r *http.Request, wantPath string, wantParam bool) map[string]any {
	t.Helper()
	if r.Method != http.MethodPost {
		t.Errorf("method = %s，期望 POST", r.Method)
	}
	if r.URL.Path != wantPath {
		t.Errorf("path = %s，期望 %s", r.URL.Path, wantPath)
	}
	for _, k := range []string{"Authorization", "Date", "Nonce", "Content-Type", "Content-MD5"} {
		if r.Header.Get(k) == "" {
			t.Errorf("缺少请求头 %s", k)
		}
	}
	var raw strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		raw.Write(buf[:n])
		if err != nil {
			break
		}
	}
	body := raw.String()

	wantSig := loomyAcctSign(loomyAccountAKSecret, loomyAcctSignArgs{
		Method: http.MethodPost, Path: wantPath, Body: body,
		ContentType: "application/json", Date: r.Header.Get("Date"), Nonce: r.Header.Get("Nonce"),
	})
	wantAuth := "account " + loomyAccountAKID + ":" + wantSig
	if r.Header.Get("Authorization") != wantAuth {
		t.Errorf("Authorization = %q，期望 %q", r.Header.Get("Authorization"), wantAuth)
	}
	if r.Header.Get("Content-MD5") != loomyAcctContentMD5(body) {
		t.Errorf("Content-MD5 = %q，期望 %q", r.Header.Get("Content-MD5"), loomyAcctContentMD5(body))
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("请求体不是 JSON：%s", body)
	}
	if asMap(m["base"]) == nil {
		t.Errorf("请求体缺少 base：%s", body)
	}
	_, hasParam := m["param"]
	if hasParam != wantParam {
		t.Errorf("param 存在性 = %v，期望 %v：%s", hasParam, wantParam, body)
	}
	return m
}

// TestLoomyAcctGetPuKeyChain getPuKey：只发 base，返回 pukey + rcode。
func TestLoomyAcctGetPuKeyChain(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctVerifySignedRequest(t, r, "/login/account/getPuKey", false)
		loomyAcctWriteJSON(w, 200, map[string]any{
			"code": "000000",
			"data": map[string]any{"pukey": "PUBKEY-B64", "rcode": "RC-1"},
		})
	})
	pukey, rcode, err := app.loomyGetPuKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pukey != "PUBKEY-B64" || rcode != "RC-1" {
		t.Errorf("pukey/rcode = %q/%q", pukey, rcode)
	}
}

// TestLoomyAcctGetPuKeyPublicKeyAlias 兼容 publicKey 字段名。
func TestLoomyAcctGetPuKeyPublicKeyAlias(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{
			"code": "000000", "publicKey": "PK", "rcode": "R",
		})
	})
	pukey, rcode, err := app.loomyGetPuKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pukey != "PK" || rcode != "R" {
		t.Errorf("pukey/rcode = %q/%q", pukey, rcode)
	}
}

// TestLoomyAcctLoginByPasswordChain 密码登录全链路：getPuKey → RSA → byPwd。
func TestLoomyAcctLoginByPasswordChain(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubB64 := base64.StdEncoding.EncodeToString(der)

	var sawByPwd bool
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/account/getPuKey":
			loomyAcctVerifySignedRequest(t, r, "/login/account/getPuKey", false)
			loomyAcctWriteJSON(w, 200, map[string]any{
				"code": "000000", "data": map[string]any{"pukey": pubB64, "rcode": "RC-9"},
			})
		case "/login/account/byPwd":
			sawByPwd = true
			m := loomyAcctVerifySignedRequest(t, r, "/login/account/byPwd", true)
			p := asMap(m["param"])
			if asString(p["loginid"]) != "user@example.com" {
				t.Errorf("param.loginid = %q", p["loginid"])
			}
			if asString(p["rcode"]) != "RC-9" {
				t.Errorf("param.rcode = %q", p["rcode"])
			}
			if asFloatOrZero(p["type"]) != 1 {
				t.Errorf("param.type = %v，期望 1", p["type"])
			}
			if asFloatOrZero(p["expire"]) != 1209600 {
				t.Errorf("param.expire = %v，期望 1209600", p["expire"])
			}
			ct, err := base64.StdEncoding.DecodeString(asString(p["password"]))
			if err != nil {
				t.Fatalf("password 不是 base64：%v", err)
			}
			plain, err := rsa.DecryptPKCS1v15(rand.Reader, priv, ct)
			if err != nil {
				t.Fatalf("服务端解密失败：%v", err)
			}
			if string(plain) != "s3cret!" {
				t.Errorf("解密出的密码 = %q，期望 s3cret!", plain)
			}
			loomyAcctWriteJSON(w, 200, map[string]any{
				"code": "000000",
				"data": map[string]any{"session": "SESS-XYZ", "userid": "U-1", "phone": "13800000000"},
			})
		default:
			t.Errorf("意外路径 %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})

	session, userid, phone, err := app.loomyLoginByPassword(context.Background(), "user@example.com", "s3cret!")
	if err != nil {
		t.Fatal(err)
	}
	if !sawByPwd {
		t.Error("byPwd 未被调用")
	}
	if session != "SESS-XYZ" || userid != "U-1" || phone != "13800000000" {
		t.Errorf("session/userid/phone = %q/%q/%q", session, userid, phone)
	}
}

func asFloatOrZero(v any) float64 {
	f, _ := asFloat(v)
	return f
}

// TestLoomyAcctSendMsgCodeChain 短信发码：ccode=86、expire=300，返回 msgid。
func TestLoomyAcctSendMsgCodeChain(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		m := loomyAcctVerifySignedRequest(t, r, "/login/phone/sendMsgCode", true)
		p := asMap(m["param"])
		if asString(p["ccode"]) != "86" {
			t.Errorf("param.ccode = %q，期望 86", p["ccode"])
		}
		if asString(p["phone"]) != "13800000000" {
			t.Errorf("param.phone = %q", p["phone"])
		}
		if asFloatOrZero(p["expire"]) != 300 {
			t.Errorf("param.expire = %v，期望 300", p["expire"])
		}
		loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"msgid": "MID-1"}})
	})
	msgid, err := app.loomySendMsgCode(context.Background(), "13800000000")
	if err != nil {
		t.Fatal(err)
	}
	if msgid != "MID-1" {
		t.Errorf("msgid = %q", msgid)
	}
}

// TestLoomyAcctCheckCodeChain 短信验证：mcode/msgid 正确，userId/loginid 别名可用。
func TestLoomyAcctCheckCodeChain(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		m := loomyAcctVerifySignedRequest(t, r, "/login/phone/checkCode", true)
		p := asMap(m["param"])
		if asString(p["ccode"]) != "86" || asString(p["phone"]) != "13800000000" {
			t.Errorf("ccode/phone = %q/%q", p["ccode"], p["phone"])
		}
		if asString(p["mcode"]) != "123456" || asString(p["msgid"]) != "MID-1" {
			t.Errorf("mcode/msgid = %q/%q", p["mcode"], p["msgid"])
		}
		if asFloatOrZero(p["expire"]) != 1209600 {
			t.Errorf("param.expire = %v，期望 1209600", p["expire"])
		}
		loomyAcctWriteJSON(w, 200, map[string]any{
			"code": "000000",
			"data": map[string]any{"session": "SESS-2", "userId": "U-2", "loginid": "13900000000"},
		})
	})
	session, userid, phone, err := app.loomyCheckCode(context.Background(), "13800000000", "123456", "MID-1")
	if err != nil {
		t.Fatal(err)
	}
	if session != "SESS-2" || userid != "U-2" || phone != "13900000000" {
		t.Errorf("session/userid/phone = %q/%q/%q", session, userid, phone)
	}
}

// TestLoomyAcctAccountCallReturnsDataNode loomyAccountCall 返回 data 节点。
func TestLoomyAcctAccountCallReturnsDataNode(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"k": "v"}})
	})
	node, err := app.loomyAccountCall(context.Background(), "/login/account/getPuKey", nil)
	if err != nil {
		t.Fatal(err)
	}
	if asString(node["k"]) != "v" {
		t.Errorf("data 节点 = %v", node)
	}
}

// TestLoomyAcctBusinessCodeError code != 000000 → 报错，文案含上游 desc。
func TestLoomyAcctBusinessCodeError(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{
			"code": "100010", "desc": "账号或密码错误",
		})
	})
	_, _, _, err := app.loomyLoginByPassword(context.Background(), "u", "p")
	if err == nil {
		t.Fatal("code != 000000 必须报错")
	}
	if !strings.Contains(err.Error(), "账号或密码错误") {
		t.Errorf("错误文案应含上游 desc，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "100010") {
		t.Errorf("错误文案应含业务码，实际：%v", err)
	}
}

// TestLoomyAcctBusinessCodeErrorCodeAlias errorCode 字段同样生效，message 兜底。
func TestLoomyAcctBusinessCodeErrorCodeAlias(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{
			"errorCode": "200001", "message": "验证码已过期",
		})
	})
	_, err := app.loomySendMsgCode(context.Background(), "13800000000")
	if err == nil {
		t.Fatal("errorCode != 000000 必须报错")
	}
	if !strings.Contains(err.Error(), "验证码已过期") {
		t.Errorf("错误文案应含 message，实际：%v", err)
	}
}

// TestLoomyAcctHTTP500 错误文案含状态码与截断片段。
func TestLoomyAcctHTTP500(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(strings.Repeat("E", 500)))
	})
	_, _, err := app.loomyGetPuKey(context.Background())
	if err == nil {
		t.Fatal("HTTP 500 必须报错")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("错误文案应含 HTTP 状态码，实际：%v", err)
	}
	// 响应片段必须被截断到 ≤200 字符
	if strings.Count(err.Error(), "E") > 200 {
		t.Errorf("响应片段未截断，长度 %d", strings.Count(err.Error(), "E"))
	}
}

// TestLoomyAcctNonJSON 响应非 JSON → 按错误处理，文案含状态码。
func TestLoomyAcctNonJSON(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("<html>gateway error</html>"))
	})
	_, _, err := app.loomyGetPuKey(context.Background())
	if err == nil {
		t.Fatal("非 JSON 响应必须报错")
	}
	if !strings.Contains(err.Error(), "200") {
		t.Errorf("错误文案应含 HTTP 状态码，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "gateway error") {
		t.Errorf("错误文案应含响应片段，实际：%v", err)
	}
}

// TestLoomyAcctNoSession 登录成功但缺 session → 明确报错。
func TestLoomyAcctNoSession(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubB64 := base64.StdEncoding.EncodeToString(der)

	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/account/getPuKey":
			loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"pukey": pubB64, "rcode": "R"}})
		default:
			loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"userid": "U"}})
		}
	})
	_, _, _, err = app.loomyLoginByPassword(context.Background(), "u", "p")
	if err == nil {
		t.Fatal("缺 session 必须报错")
	}
	if !strings.Contains(err.Error(), "session") {
		t.Errorf("错误文案应指明 session 缺失，实际：%v", err)
	}
}

// TestLoomyAcctNoPukey getPuKey 没返回公钥 → 明确报错。
func TestLoomyAcctNoPukey(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{"rcode": "R"}})
	})
	_, _, err := app.loomyGetPuKey(context.Background())
	if err == nil || !strings.Contains(err.Error(), "公钥") {
		t.Fatalf("缺公钥必须报错，实际：%v", err)
	}
}

// TestLoomyAcctNoMsgid 发码没返回 msgid → 明确报错。
func TestLoomyAcctNoMsgid(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "data": map[string]any{}})
	})
	_, err := app.loomySendMsgCode(context.Background(), "13800000000")
	if err == nil || !strings.Contains(err.Error(), "msgid") {
		t.Fatalf("缺 msgid 必须报错，实际：%v", err)
	}
}

// TestLoomyAcctSecretNeverLeaks 任何错误文案都不得含 akSecret。
func TestLoomyAcctSecretNeverLeaks(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"code":"999","desc":"boom"}`))
	})
	_, _, err := app.loomyGetPuKey(context.Background())
	if err == nil {
		t.Fatal("期望报错")
	}
	if strings.Contains(err.Error(), loomyAccountAKSecret) {
		t.Error("akSecret 泄漏进了错误文案")
	}
}

// TestLoomyAcctFlatPayload 无 data 节点时用平铺 payload。
func TestLoomyAcctFlatPayload(t *testing.T) {
	app := withLoomyAcctServer(t, func(w http.ResponseWriter, r *http.Request) {
		loomyAcctWriteJSON(w, 200, map[string]any{"code": "000000", "msgid": "MID-FLAT"})
	})
	msgid, err := app.loomySendMsgCode(context.Background(), "13800000000")
	if err != nil {
		t.Fatal(err)
	}
	if msgid != "MID-FLAT" {
		t.Errorf("msgid = %q，期望 MID-FLAT", msgid)
	}
}
