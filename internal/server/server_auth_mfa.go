package server

// server_auth_mfa.go — §EVAL07-20261220 账号级 MFA/TOTP 端点与 httpOnly cookie 会话辅助。
//
// 端点（全部挂 authMiddleware）：
//   - GET  /api/auth/mfa/status   当前账号 MFA 绑定状态（不泄露种子/恢复码）；
//   - POST /api/auth/mfa/enroll   生成待确认种子，返回 secret + otpauth URI（仅此一次）；
//   - POST /api/auth/mfa/confirm  校验动态码，启用 MFA 并一次性返回恢复码；
//   - POST /api/auth/mfa/disable  校验有效 TOTP/恢复码后停用并清空密钥材料。
//
// Cookie 会话：登录成功同时下发 quant_session（HttpOnly/SameSite=Lax/Path=/，HTTPS 或
// X-Forwarded-Proto: https 时带 Secure；仅本地非 TLS 开发可设 QUANT_ALLOW_INSECURE_COOKIE=1
// 省略 Secure）。中间件优先 Authorization 头、无头时回落 cookie；cookie 鉴权的写方法
// （POST/PUT/DELETE/PATCH）若携带跨源 Origin 则 403（CSRF 防护）；登出/401 清 cookie。

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
)

const (
	sessionCookieName = "quant_session"
	// cookieInsecureEnv 本地非 TLS 开发开关（仅此开关可让非 HTTPS 请求省略 Secure）。
	cookieInsecureEnv = "QUANT_ALLOW_INSECURE_COOKIE"
)

// requestUsesHTTPS 判断请求是否来自 HTTPS 终端（直连 TLS 或反代 X-Forwarded-Proto: https）。
func requestUsesHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	xf := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(xf, ','); i >= 0 {
		xf = xf[:i]
	}
	return strings.EqualFold(strings.TrimSpace(xf), "https")
}

// sessionCookieSecure 返回会话 cookie 是否应带 Secure。
// 默认恒带（含明文请求也带，浏览器不会把它发到不安全连接）；仅在显式
// QUANT_ALLOW_INSECURE_COOKIE=1 且请求非 HTTPS 时省略（本地开发栈）。
func sessionCookieSecure(r *http.Request) bool {
	if requestUsesHTTPS(r) {
		return true
	}
	return os.Getenv(cookieInsecureEnv) != "1"
}

// setSessionCookie 下发 httpOnly 会话 cookie（属性见文件头）。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	if token == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   sessionCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl / time.Second),
		Expires:  cntime.Now().Add(ttl),
	})
}

// clearSessionCookie 清除会话 cookie（Max-Age=0 + 1970 过期）。
func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   sessionCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
}

// sessionTokenFromRequest 提取当前请求的原始会话令牌：Authorization 头优先，否则 cookie。
// 返回 fromCookie 表示凭证来自 cookie（用于 CSRF Origin 校验）。
func sessionTokenFromRequest(r *http.Request) (token string, fromCookie bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		return strings.TrimPrefix(h, "Bearer "), false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		return c.Value, true
	}
	return "", false
}

// isMutatingMethod 是否为需要 CSRF 防护的写方法。
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	}
	return false
}

// cookieOriginAllowed cookie 鉴权写方法的 Origin 检查：无 Origin（非浏览器/旧客户端）放行，
// 有 Origin 必须与请求 Host 同源（originMatchesHost；兼容反代场景）。
func cookieOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return originMatchesHost(r, origin)
}

// mfaCodeReq MFA 确认/停用请求体。
type mfaCodeReq struct {
	Code string `json:"code"`
}

func writeMFAError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// handleAuthMeMFA 处理 GET /api/auth/me：与旧 handleAuthMe 字段一致，额外回报
// 当前账号的 mfa_enabled / mfa_pending（不含任何种子/恢复码材料）。
func (s *Server) handleAuthMeMFA(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"id":              user.ID,
		"username":        user.Username,
		"role":            user.Role,
		"perms":           user.Perms,
		"effective_perms": user.Perms,
		"enabled":         user.Enabled,
		"expires_at":      user.ExpiresAt,
		"tenant_id":       s.auth.TenantOf(user.ID),
		"tenant_name":     s.auth.TenantName(s.auth.TenantOf(user.ID)),
		"mfa_enabled":     user.MFAEnabled,
		"mfa_pending":     user.MFAPending,
	})
}

// handleMFAStatus 处理 GET /api/auth/mfa/status。
func (s *Server) handleMFAStatus(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	st, err := s.auth.MFAStatus(user.ID)
	if err != nil {
		writeError(w, 500, "读取 MFA 状态失败")
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"enabled":                  st.Enabled,
		"pending":                  st.Pending,
		"recovery_codes_remaining": st.RecoveryCodesRemaining,
		"global_required":          s.auth.MFAEnabled(),
	})
}

// handleMFAEnroll 处理 POST /api/auth/mfa/enroll：返回新种子与 otpauth URI（仅一次）。
func (s *Server) handleMFAEnroll(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	secret, uri, err := s.auth.BeginTOTPEnrollment(user.ID)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrMFAAlreadyEnabled):
			writeMFAError(w, http.StatusConflict, "mfa_already_enabled", "当前账号已绑定两步验证；如需重绑请先停用")
		case errors.Is(err, auth.ErrMFAUserNotFound):
			writeError(w, 404, "用户不存在")
		default:
			log.Printf("[mfa] enroll failed uid=%s: %v", user.ID, err)
			writeError(w, 500, "开启两步验证失败")
		}
		return
	}
	opslog.Audit("mfa_enroll", user.ID, user.Username, "pending")
	writeJSON(w, 200, map[string]interface{}{
		"secret":      secret,
		"otpauth_uri": uri,
		"issuer":      auth.MFAIssuer,
		"account":     user.Username,
	})
}

// handleMFAConfirm 处理 POST /api/auth/mfa/confirm：校验动态码，启用 MFA 并返回恢复码。
func (s *Server) handleMFAConfirm(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	var req mfaCodeReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeMFAError(w, 400, "mfa_invalid", "请输入验证码")
		return
	}
	codes, err := s.auth.ConfirmTOTPEnrollment(user.ID, req.Code)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrMFAInvalidCode):
			opslog.Audit("mfa_confirm", user.ID, user.Username, "fail")
			writeMFAError(w, 400, "mfa_invalid", "验证码错误或已过期")
		case errors.Is(err, auth.ErrMFAAlreadyEnabled):
			writeMFAError(w, 409, "mfa_already_enabled", "当前账号已绑定两步验证")
		case errors.Is(err, auth.ErrMFAPendingMissing):
			writeMFAError(w, 409, "mfa_enroll_not_started", "请先发起两步验证绑定")
		default:
			log.Printf("[mfa] confirm failed uid=%s: %v", user.ID, err)
			writeError(w, 500, "确认两步验证失败")
		}
		return
	}
	opslog.Audit("mfa_confirm", user.ID, user.Username, "ok")
	writeJSON(w, 200, map[string]interface{}{
		"enabled":        true,
		"recovery_codes": codes,
	})
}

// handleMFADisable 处理 POST /api/auth/mfa/disable：需有效 TOTP 或恢复码。
func (s *Server) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	var req mfaCodeReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeMFAError(w, 400, "mfa_invalid", "请输入验证码或恢复码")
		return
	}
	if err := s.auth.DisableTOTP(user.ID, req.Code); err != nil {
		switch {
		case errors.Is(err, auth.ErrMFAInvalidCode):
			opslog.Audit("mfa_disable", user.ID, user.Username, "fail")
			writeMFAError(w, 400, "mfa_invalid", "验证码或恢复码错误")
		case errors.Is(err, auth.ErrMFANotEnabled):
			writeMFAError(w, 409, "mfa_not_enabled", "当前账号未启用两步验证")
		default:
			log.Printf("[mfa] disable failed uid=%s: %v", user.ID, err)
			writeError(w, 500, "停用两步验证失败")
		}
		return
	}
	opslog.Audit("mfa_disable", user.ID, user.Username, "ok")
	writeJSON(w, 200, map[string]interface{}{"enabled": false})
}
