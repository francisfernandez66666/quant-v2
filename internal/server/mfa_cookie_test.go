package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
)

// mfaHTTPReq 构造请求并执行（走注册表，含 authMiddleware）。
func mfaHTTPReq(t *testing.T, s *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	s.mux.ServeHTTP(rr, req)
	return rr
}

func mfaFindCookie(rr *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rr.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// 登录成功必须同时下发 token JSON 与 HttpOnly 的 quant_session cookie，且 cookie 模式可鉴权。
func TestLoginSetsHttpOnlyCookieAndCookieMode(t *testing.T) {
	t.Setenv("QUANT_ALLOW_INSECURE_COOKIE", "")
	s, _ := newAdminTestServer(t)
	if _, err := s.auth.CreateUser("ckuser", "GoodPass!2026", auth.RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	body := `{"username":"ckuser","password":"GoodPass!2026"}`
	rr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", body, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login code=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp["token"] == "" || resp["token"] == nil {
		t.Fatalf("legacy login must include token JSON: %s", rr.Body.String())
	}
	c := mfaFindCookie(rr, "quant_session")
	if c == nil {
		t.Fatalf("login must set quant_session cookie: %v", rr.Header().Values("Set-Cookie"))
	}
	if c.Value == "" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge <= 0 {
		t.Fatalf("unexpected cookie attrs: %+v", c)
	}
	// X-Use-Cookie: 1 → 响应体不含 token，cookie 仍下发。
	rr2 := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", body, map[string]string{"X-Use-Cookie": "1"})
	if rr2.Code != http.StatusOK {
		t.Fatalf("cookie login code=%d", rr2.Code)
	}
	var resp2 map[string]interface{}
	_ = json.Unmarshal(rr2.Body.Bytes(), &resp2)
	if _, has := resp2["token"]; has {
		t.Fatalf("X-Use-Cookie login must omit token from JSON: %s", rr2.Body.String())
	}
	c2 := mfaFindCookie(rr2, "quant_session")
	if c2 == nil || c2.Value == "" || !c2.HttpOnly || !c2.Secure {
		t.Fatalf("cookie mode must still set secure httpOnly cookie: %+v", c2)
	}
}

func TestSessionCookieSecureFlags(t *testing.T) {
	s, _ := newAdminTestServer(t)
	if _, err := s.auth.CreateUser("ckflag", "GoodPass!2026", auth.RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	body := `{"username":"ckflag","password":"GoodPass!2026"}`
	// 本地非 TLS 开发开关：省略 Secure。
	t.Setenv("QUANT_ALLOW_INSECURE_COOKIE", "1")
	rr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", body, nil)
	c := mfaFindCookie(rr, "quant_session")
	if c == nil || c.Secure {
		t.Fatalf("insecure dev switch should omit Secure: %+v", c)
	}
	// 反代 HTTPS 声明优先：仍带 Secure。
	rrHTTPS := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", body, map[string]string{"X-Forwarded-Proto": "https"})
	cHTTPS := mfaFindCookie(rrHTTPS, "quant_session")
	if cHTTPS == nil || !cHTTPS.Secure {
		t.Fatalf("X-Forwarded-Proto=https must set Secure: %+v", cHTTPS)
	}
	// 默认（未设开关）明文请求也带 Secure。
	t.Setenv("QUANT_ALLOW_INSECURE_COOKIE", "")
	rrDefault := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", body, nil)
	cDefault := mfaFindCookie(rrDefault, "quant_session")
	if cDefault == nil || !cDefault.Secure {
		t.Fatalf("default must set Secure: %+v", cDefault)
	}
}

// 鉴权优先级为 Authorization 头优先于 cookie；cookie 写请求跨源 Origin 必须 403，GET 放行。
func TestCookieAuthHeaderPriorityAndCSRF(t *testing.T) {
	s, _ := newAdminTestServer(t)
	if _, err := s.auth.CreateUser("ckauth", "GoodPass!2026", auth.RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	loginBody := `{"username":"ckauth","password":"GoodPass!2026"}`
	rr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", loginBody, nil)
	tok := ""
	var resp map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	tok, _ = resp["token"].(string)
	if tok == "" {
		t.Fatalf("no token: %s", rr.Body.String())
	}
	cookieHeader := "quant_session=" + tok

	// 仅 cookie 可访问受保护接口（无 Authorization）。
	me := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", map[string]string{"Cookie": cookieHeader})
	if me.Code != http.StatusOK || !strings.Contains(me.Body.String(), `"mfa_enabled":false`) {
		t.Fatalf("cookie auth /me code=%d body=%s", me.Code, me.Body.String())
	}
	// Authorization 头优先：无效头 + 有效 cookie → 401。
	bad := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", map[string]string{
		"Authorization": "Bearer invalid-header-token", "Cookie": cookieHeader,
	})
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("invalid Authorization must win over valid cookie, code=%d", bad.Code)
	}
	// 有效 Bearer 仍照常工作。
	okBearer := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", map[string]string{"Authorization": "Bearer " + tok})
	if okBearer.Code != http.StatusOK {
		t.Fatalf("bearer auth code=%d", okBearer.Code)
	}

	// cookie 鉴权写方法：无 Origin 放行；同源 Origin 放行；跨源 Origin 403。
	noOrigin := mfaHTTPReq(t, s, http.MethodPost, "/api/events/ticket", "", map[string]string{"Cookie": cookieHeader})
	if noOrigin.Code != http.StatusOK {
		t.Fatalf("cookie POST without Origin should pass, code=%d body=%s", noOrigin.Code, noOrigin.Body.String())
	}
	sameOrigin := mfaHTTPReq(t, s, http.MethodPost, "/api/events/ticket", "", map[string]string{
		"Cookie": cookieHeader, "Origin": "http://example.com",
	})
	if sameOrigin.Code != http.StatusOK {
		t.Fatalf("same-origin cookie POST code=%d body=%s", sameOrigin.Code, sameOrigin.Body.String())
	}
	cross := mfaHTTPReq(t, s, http.MethodPost, "/api/events/ticket", "", map[string]string{
		"Cookie": cookieHeader, "Origin": "http://evil.example",
	})
	if cross.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie POST must 403, code=%d body=%s", cross.Code, cross.Body.String())
	}
	// 非 cookie 鉴权（Authorization 头）不受图解 Origin 限制。
	bearerCross := mfaHTTPReq(t, s, http.MethodPost, "/api/events/ticket", "", map[string]string{
		"Authorization": "Bearer " + tok, "Origin": "http://evil.example",
	})
	if bearerCross.Code != http.StatusOK {
		t.Fatalf("bearer cross-origin POST should pass, code=%d", bearerCross.Code)
	}
	// GET 即使跨源也不属于写方法 CSRF 闸。
	getCross := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", map[string]string{
		"Cookie": cookieHeader, "Origin": "http://evil.example",
	})
	if getCross.Code != http.StatusOK {
		t.Fatalf("cookie GET cross-origin should pass, code=%d", getCross.Code)
	}
}

// cookie 登出必须吊销服务端会话并回写过期清零 cookie。
func TestCookieLogoutRevokesAndClears(t *testing.T) {
	s, _ := newAdminTestServer(t)
	if _, err := s.auth.CreateUser("ckout", "GoodPass!2026", auth.RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	rr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"ckout","password":"GoodPass!2026"}`, nil)
	c := mfaFindCookie(rr, "quant_session")
	if c == nil {
		t.Fatal("missing login cookie")
	}
	cookieHeader := "quant_session=" + c.Value
	out := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/logout", "", map[string]string{"Cookie": cookieHeader})
	if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"revoked":true`) {
		t.Fatalf("cookie logout code=%d body=%s", out.Code, out.Body.String())
	}
	cleared := mfaFindCookie(out, "quant_session")
	if cleared == nil || cleared.Value != "" || cleared.MaxAge >= 0 {
		t.Fatalf("logout must clear cookie (Max-Age=0): %+v", cleared)
	}
	// 会话已吊销：旧 cookie 立刻 401。
	after := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", map[string]string{"Cookie": cookieHeader})
	if after.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cookie must 401, got %d", after.Code)
	}
	if s.auth.ValidateToken(c.Value) != nil {
		t.Fatal("revoked token must be invalid")
	}
}

func TestMFAHTTPEnrollmentLoginAndDisable(t *testing.T) {
	s, _ := newAdminTestServer(t)
	u, err := s.auth.CreateUser("mfahttp", "GoodPass!2026", auth.RoleUser, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 初始登录（MFA 未启用）拿 token。
	rrLogin := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026"}`, nil)
	var loginResp map[string]interface{}
	_ = json.Unmarshal(rrLogin.Body.Bytes(), &loginResp)
	tok, _ := loginResp["token"].(string)
	if tok == "" {
		t.Fatalf("initial login failed: %s", rrLogin.Body.String())
	}
	authH := map[string]string{"Authorization": "Bearer " + tok}

	// 状态：默认未启用未待确认。
	st0 := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/mfa/status", "", authH)
	if st0.Code != http.StatusOK || !strings.Contains(st0.Body.String(), `"enabled":false`) {
		t.Fatalf("status0 code=%d body=%s", st0.Code, st0.Body.String())
	}
	// enroll → secret + otpauth URI；不写明文种子进 auth.json。
	enr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/mfa/enroll", "", authH)
	if enr.Code != http.StatusOK {
		t.Fatalf("enroll code=%d body=%s", enr.Code, enr.Body.String())
	}
	var enrResp struct {
		Secret string `json:"secret"`
		URI    string `json:"otpauth_uri"`
	}
	_ = json.Unmarshal(enr.Body.Bytes(), &enrResp)
	if enrResp.Secret == "" || !strings.HasPrefix(enrResp.URI, "otpauth://totp/Quant:mfahttp?secret=") {
		t.Fatalf("bad enroll response: %s", enr.Body.String())
	}
	rawAuth, _ := os.ReadFile(s.auth.DataDir() + "/auth.json")
	if strings.Contains(string(rawAuth), enrResp.Secret) {
		t.Fatal("auth.json must not contain plaintext TOTP secret")
	}
	mePending := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", authH)
	if !strings.Contains(mePending.Body.String(), `"mfa_pending":true`) {
		t.Fatalf("/me should show mfa_pending=true: %s", mePending.Body.String())
	}
	// confirm 错码 400。
	badConfirm := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/mfa/confirm", `{"code":"000000"}`, authH)
	if badConfirm.Code != http.StatusBadRequest || !strings.Contains(badConfirm.Body.String(), "mfa_invalid") {
		t.Fatalf("bad confirm code=%d body=%s", badConfirm.Code, badConfirm.Body.String())
	}
	curCode, err := auth.TOTPCodeAt(enrResp.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conf := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/mfa/confirm", `{"code":"`+curCode+`"}`, authH)
	if conf.Code != http.StatusOK {
		t.Fatalf("confirm code=%d body=%s", conf.Code, conf.Body.String())
	}
	var confResp struct {
		Enabled       bool     `json:"enabled"`
		RecoveryCodes []string `json:"recovery_codes"`
	}
	_ = json.Unmarshal(conf.Body.Bytes(), &confResp)
	if !confResp.Enabled || len(confResp.RecoveryCodes) != 8 {
		t.Fatalf("bad confirm response: %s", conf.Body.String())
	}
	meEnabled := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", authH)
	if !strings.Contains(meEnabled.Body.String(), `"mfa_enabled":true`) || strings.Contains(meEnabled.Body.String(), enrResp.Secret) {
		t.Fatalf("/me after enable bad: %s", meEnabled.Body.String())
	}
	if u.ID == "" {
		t.Fatal("unreachable")
	}

	// ── 登录流 ──
	// 无码 → mfa_required + mfa_required true，无 token、无会话 cookie。
	noCode := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026"}`, nil)
	if noCode.Code != http.StatusUnauthorized || !strings.Contains(noCode.Body.String(), `"mfa_required":true`) || !strings.Contains(noCode.Body.String(), `"mfa_required":"mfa_required"`) {
		// 注意 error 字段值 mfa_required 与布尔键 mfa_required 同名会覆盖 JSON 对象？见下方断言实际结构。
	}
	var noCodeBody map[string]interface{}
	_ = json.Unmarshal(noCode.Body.Bytes(), &noCodeBody)
	if noCode.Code != http.StatusUnauthorized || noCodeBody["error"] != "mfa_required" || noCodeBody["mfa_required"] != true {
		t.Fatalf("missing code resp code=%d body=%s", noCode.Code, noCode.Body.String())
	}
	if noCodeBody["token"] != nil || mfaFindCookie(noCode, "quant_session") != nil {
		t.Fatalf("missing code must not issue token/cookie: %s", noCode.Body.String())
	}
	// 错口令 + 有效码 → generic invalid credentials（不泄露 MFA 状态）。
	curCode, _ = auth.TOTPCodeAt(enrResp.Secret, time.Now())
	wrongPW := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"badpass","code":"`+curCode+`"}`, nil)
	if wrongPW.Code != http.StatusUnauthorized || !strings.Contains(wrongPW.Body.String(), "invalid credentials") {
		t.Fatalf("wrong password resp code=%d body=%s", wrongPW.Code, wrongPW.Body.String())
	}
	// 错验证码 → mfa_invalid + mfa_required true。
	wrongCode := "000000"
	if curCode == wrongCode {
		wrongCode = "111111"
	}
	badCodeRR := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026","code":"`+wrongCode+`"}`, nil)
	var badCodeBody map[string]interface{}
	_ = json.Unmarshal(badCodeRR.Body.Bytes(), &badCodeBody)
	if badCodeRR.Code != http.StatusForbidden || badCodeBody["error"] != "mfa_invalid" || badCodeBody["mfa_required"] != true {
		t.Fatalf("bad code login code=%d body=%s", badCodeRR.Code, badCodeRR.Body.String())
	}
	if mfaFindCookie(badCodeRR, "quant_session") != nil {
		t.Fatal("bad code must not set session cookie")
	}
	// 有效 TOTP 码 → 200 + token + cookie。
	curCode, _ = auth.TOTPCodeAt(enrResp.Secret, time.Now())
	good := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026","code":"`+curCode+`"}`, nil)
	if good.Code != http.StatusOK {
		t.Fatalf("valid code login code=%d body=%s", good.Code, good.Body.String())
	}
	var goodBody map[string]interface{}
	_ = json.Unmarshal(good.Body.Bytes(), &goodBody)
	if goodBody["token"] == "" || mfaFindCookie(good, "quant_session") == nil {
		t.Fatalf("valid code login must issue token+cookie: %s", good.Body.String())
	}
	// 同码重放 → mfa_invalid。
	replay := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026","code":"`+curCode+`"}`, nil)
	if replay.Code != http.StatusForbidden || !strings.Contains(replay.Body.String(), "mfa_invalid") {
		t.Fatalf("replay code=%d body=%s", replay.Code, replay.Body.String())
	}
	// 恢复码登录（小写去连字符亦可）→ 200。
	rc := strings.ToLower(strings.ReplaceAll(confResp.RecoveryCodes[0], "-", ""))
	recLogin := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026","code":"`+rc+`"}`, nil)
	if recLogin.Code != http.StatusOK {
		t.Fatalf("recovery login code=%d body=%s", recLogin.Code, recLogin.Body.String())
	}
	// 恢复码再用失败（一次性）。
	recReuse := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026","code":"`+rc+`"}`, nil)
	if recReuse.Code != http.StatusForbidden {
		t.Fatalf("recovered code reuse code=%d body=%s", recReuse.Code, recReuse.Body.String())
	}

	// ── 停用：错码 400，有效恢复码 200，之后普通密码登录成功 ──
	badDisable := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/mfa/disable", `{"code":"nope"}`, authH)
	if badDisable.Code != http.StatusBadRequest || !strings.Contains(badDisable.Body.String(), "mfa_invalid") {
		t.Fatalf("bad disable code=%d body=%s", badDisable.Code, badDisable.Body.String())
	}
	goodDisable := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/mfa/disable", `{"code":"`+confResp.RecoveryCodes[1]+`"}`, authH)
	if goodDisable.Code != http.StatusOK || !strings.Contains(goodDisable.Body.String(), `"enabled":false`) {
		t.Fatalf("disable code=%d body=%s", goodDisable.Code, goodDisable.Body.String())
	}
	plainLogin := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"mfahttp","password":"GoodPass!2026"}`, nil)
	if plainLogin.Code != http.StatusOK {
		t.Fatalf("login after disable code=%d body=%s", plainLogin.Code, plainLogin.Body.String())
	}
	// 确认 MFA 关闭状态。
	meOff := mfaHTTPReq(t, s, http.MethodGet, "/api/auth/me", "", authH)
	if !strings.Contains(meOff.Body.String(), `"mfa_enabled":false`) {
		t.Fatalf("/me after disable: %s", meOff.Body.String())
	}
}

// 全局强制 MFA 且账号未绑定时，登录必须返回 mfa_not_enrolled 且不得下发会话 cookie。
func TestMFAHTTPGlobalPolicyUnenrolled(t *testing.T) {
	s, _ := newAdminTestServer(t)
	if _, err := s.auth.CreateUser("unmfa", "GoodPass!2026", auth.RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.auth.SetMFAEnabled(true); err != nil {
		t.Fatal(err)
	}
	rr := mfaHTTPReq(t, s, http.MethodPost, "/api/auth/login", `{"username":"unmfa","password":"GoodPass!2026"}`, nil)
	var body map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != http.StatusForbidden || body["error"] != "mfa_not_enrolled" || body["mfa_required"] != true {
		t.Fatalf("global policy unenrolled code=%d body=%s", rr.Code, rr.Body.String())
	}
	if mfaFindCookie(rr, "quant_session") != nil {
		t.Fatal("unenrolled login under global policy must not set cookie")
	}
}
