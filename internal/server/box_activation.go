// 文件概述（internal/server/box_activation.go）
// §405 零输入形态的两条激活路由（2026-12-24）：
//  1) POST /api/qmt/box-activate：匿名可达，只靠一次性票据换“该账号自己落盘的
//     网关 token + 短期会话（≤10 分钟）”；绝不返回平台口令、不自动生成/写 token。
//  2) POST /api/admin/users/{id}/box-activation：管理员签发/吊销一次性票据，
//     挂 user_admin + trading_admin 严格权限位并复用租户归属校验。
//
// 安全边界（与计划 §4.5.3 对齐，任何改动先读再动）：
//  - 票据原文只在签发响应用户可见一次；auth.json 只存 sha256，日志/审计只留
//    ticket_hash 前缀 8 位、账号尾 4 位、overlay_ip、来源 IP；
//  - 校验失败统一 invalid_or_expired_ticket（不区分不存在/已用/过期/吊销/绑定不符），
//    且这些失败都不消费票据；
//  - 匿名路由只读 StoredQMTConfigFor（账号自己的落盘配置），绝不调用
//    GetQMTConfigFor/SetQMTConfigFor，也不改 gateway_url/flow_collector/box_key；
//  - 响应结构不含 password 字段；短期会话沿用既有 issueSession 口径（FIFO/到期拒绝）。

package server

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
)

// 激活接口的固定常量与形态校验规则。
const (
	boxActivateRateWindow = time.Minute
	boxActivateRateMax    = 10
	boxTicketMaxLen       = auth.BoxActivationTicketMaxLen
	boxMaxMetadataLen     = 128
)

var (
	// 票据原文只允许 base64url 字符集（32B 随机数编码后仅含 A-Za-z0-9_-）。
	boxTicketPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	// 券商账号：非空、无空白/控制字符、长度受限（测试与生产都用假值/真号均可）。
	boxAccountPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// 实例名/用户名/box_commit 只是审计元数据，限制为安全可打印字符。
	boxMetaPattern = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{0,128}$`)
)

// boxActivateReq 匿名激活请求体；刻意不定义 user_id 字段，请求体里的 user_id 一律忽略。
type boxActivateReq struct {
	Ticket       string `json:"ticket"`
	Account      string `json:"account"`
	OverlayIP    string `json:"overlay_ip"`
	Username     string `json:"username"`
	InstanceName string `json:"instance_name"`
	BoxCommit    string `json:"box_commit"`
}

// boxActivateResp 匿名激活成功响应；字段名与计划附录 A.1 逐字一致，绝不含 password。
type boxActivateResp struct {
	UserID        string   `json:"user_id"`
	Username      string   `json:"username"`
	Account       string   `json:"account"`
	OverlayIP     string   `json:"overlay_ip"`
	GatewayToken  string   `json:"gateway_token"`
	SessionToken  string   `json:"session_token"`
	SessionTTLSec int64    `json:"session_ttl_sec"`
	Perms         []string `json:"perms"`
	ExpiresAt     int64    `json:"expires_at"`
}

// adminBoxActivationReq 管理员签发/吊销请求体。
type adminBoxActivationReq struct {
	Action       string `json:"action"`
	TicketID     string `json:"ticket_id"`
	UserID       string `json:"user_id"`
	Account      string `json:"account"`
	OverlayIP    string `json:"overlay_ip"`
	TTLSec       *int64 `json:"ttl_sec"`
	InstanceName string `json:"instance_name"`
}

// boxActivationNow 返回与 auth.Manager 共享的当前时间（测试可经 SetNowFunc 注入假时钟）。
func (s *Server) boxActivationNow() time.Time {
	if s != nil && s.auth != nil {
		return s.auth.Now()
	}
	return cntime.Now()
}

// validBoxTicket 形态校验：非空、长度上限、仅 base64url 字符。
func validBoxTicket(t string) bool {
	return t != "" && len(t) <= boxTicketMaxLen && boxTicketPattern.MatchString(t)
}

// validBoxAccount 形态校验：非空、长度/字符集合法。
func validBoxAccount(a string) bool {
	return a != "" && boxAccountPattern.MatchString(a)
}

// validBoxOverlayIP 形态校验：必须是合法 IPv4 字面量，且不是未指定地址 0.0.0.0。
func validBoxOverlayIP(s string) bool {
	if s == "" || strings.TrimSpace(s) != s {
		return false
	}
	ip := net.ParseIP(s)
	if ip == nil || ip.To4() == nil {
		return false
	}
	return !ip.Equal(net.IPv4zero)
}

// validBoxMeta 校验可选审计元数据（空串允许）。
func validBoxMeta(s string) bool {
	return len(s) <= boxMaxMetadataLen && boxMetaPattern.MatchString(s)
}

// boxTicketHash8 返回票据哈希前缀 8 位（仅审计/日志用，不含原文）。
func boxTicketHash8(ticket string) string {
	h := auth.BoxActivationHashForAudit(ticket)
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// handleQMTBoxActivate 处理 POST /api/qmt/box-activate：
// 匿名只靠一次性票据，按计划 §4.5.3 的顺序校验；任何票面失败统一
// invalid_or_expired_ticket 且不消费票据；成功才原子消费并签发短期会话。
func (s *Server) handleQMTBoxActivate(w http.ResponseWriter, r *http.Request) {
	// 响应禁止缓存（响应体含一次性网关钥匙与短期会话）。
	w.Header().Set("Cache-Control", "no-store")
	client := clientIP(r)
	now := s.boxActivationNow()

	// 1) IP 频控：与登录口同窗口（10 次/分钟），超限 429 + Retry-After。
	if !s.limiter.allow("boxact|"+clientIP(r), boxActivateRateMax, boxActivateRateWindow) {
		opslog.Audit("box_activate", client, "rate_limit", "deny:rate_limited")
		rejectRateLimit(w, boxActivateRateWindow)
		return
	}
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
		return
	}

	// 2) strict decode + 形态校验（未知键忽略，user_id 不在结构体中）。
	var req boxActivateReq
	if _, err := decodeStrictJSON(r, &req); err != nil {
		opslog.Audit("box_activate", client, "malformed", "deny:bad_request")
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	ticket := strings.TrimSpace(req.Ticket)
	account := strings.TrimSpace(req.Account)
	overlayIP := strings.TrimSpace(req.OverlayIP)
	username := strings.TrimSpace(req.Username)
	instanceName := strings.TrimSpace(req.InstanceName)
	boxCommit := strings.TrimSpace(req.BoxCommit)
	tail4 := auth.BoxActivationAccountTail4(account)
	hash8 := ""
	if validBoxTicket(ticket) {
		hash8 = boxTicketHash8(ticket)
	}
	if !validBoxTicket(ticket) || !validBoxAccount(account) || !validBoxOverlayIP(overlayIP) ||
		!validBoxMeta(username) || !validBoxMeta(instanceName) || !validBoxMeta(boxCommit) {
		// 票据形态错也压成统一票据失败，避免用 400 区分“票错/字段错”。
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "deny:invalid_request ticket_hash8="+hash8)
		if !validBoxTicket(ticket) {
			writeError(w, http.StatusUnauthorized, "invalid_or_expired_ticket")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}

	// 3) 只读查票：不存在/已用/过期/吊销统一失败且不消费。
	rec, err := s.auth.LookupBoxActivation(ticket, now)
	if err != nil {
		s.writeBoxActivateLookupError(w, client, tail4, hash8, err)
		return
	}

	// 4) 绑定校验：account 只比哈希（常量时间），overlay_ip 逐字相等；不符不消费。
	wantAccountHash := auth.BoxActivationAccountHash(account)
	if subtle.ConstantTimeCompare([]byte(rec.AccountSHA256), []byte(wantAccountHash)) != 1 ||
		rec.OverlayIP != overlayIP {
		opslog.Audit("box_activate", client, "acct_tail4="+tail4,
			"deny:binding_mismatch ticket_hash8="+hash8+" uid="+rec.UserID)
		writeError(w, http.StatusUnauthorized, "invalid_or_expired_ticket")
		return
	}

	// 5) 账号可用性/权限位校验（只读，不消费）：无实盘读权限返回 no_live_perm。
	if err := s.auth.ValidateBoxActivationUser(rec.UserID, now); err != nil {
		s.writeBoxActivateUserError(w, client, rec, tail4, hash8, err)
		return
	}

	// 6) 网关 token 就绪检查（只读账号自己落过盘的配置；不生成、不写库）。
	if s.cfg == nil {
		opslog.Audit("box_activate", client, "acct_tail4="+tail4,
			"deny:token_not_provisioned ticket_hash8="+hash8+" uid="+rec.UserID)
		writeError(w, http.StatusConflict, "token_not_provisioned")
		return
	}
	ownCfg, stored := s.cfg.StoredQMTConfigFor(rec.UserID)
	if !stored || strings.TrimSpace(ownCfg.Token) == "" {
		opslog.Audit("box_activate", client, "acct_tail4="+tail4,
			"deny:token_not_provisioned ticket_hash8="+hash8+" uid="+rec.UserID)
		writeError(w, http.StatusConflict, "token_not_provisioned")
		return
	}

	// 7) 同一把锁内再次校验→消费→签发短期会话→一次 save；并发同票只一成功。
	user, consumed, sessionToken, err := s.auth.ConsumeBoxActivation(ticket, account, overlayIP, now)
	if err != nil {
		s.writeBoxActivateLookupError(w, client, tail4, hash8, err)
		return
	}

	// 8) 成功响应：不含平台口令；审计只留安全字段。
	opslog.Audit("box_activate", client, "acct_tail4="+tail4+" uid="+user.ID,
		"ok:ticket_hash8="+hash8+" overlay_ip="+overlayIP+" ticket_id="+consumed.TicketID+
			" box_commit="+boxCommit+" instance="+instanceName)
	writeJSON(w, http.StatusOK, boxActivateResp{
		UserID:        user.ID,
		Username:      user.Username,
		Account:       account,
		OverlayIP:     overlayIP,
		GatewayToken:  strings.TrimSpace(ownCfg.Token),
		SessionToken:  sessionToken,
		SessionTTLSec: int64(auth.BoxActivationSessionTTL.Seconds()),
		Perms:         append([]string(nil), user.Perms...),
		ExpiresAt:     consumed.ExpiresAt,
	})
}

// writeBoxActivateLookupError 把 auth 层错误映射为对外统一语义（不泄露票据状态差异）。
func (s *Server) writeBoxActivateLookupError(w http.ResponseWriter, client, tail4, hash8 string, err error) {
	switch {
	case errors.Is(err, auth.ErrBoxActivationNoPerm):
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "deny:no_live_perm ticket_hash8="+hash8)
		writeError(w, http.StatusForbidden, "no_live_perm")
	case errors.Is(err, auth.ErrBoxActivationPersist):
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "fail:persist ticket_hash8="+hash8)
		writeError(w, http.StatusInternalServerError, "box_activation_persist_failed")
	case errors.Is(err, auth.ErrBoxActivationStore):
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "fail:store ticket_hash8="+hash8)
		writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
	default:
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "deny:invalid ticket_hash8="+hash8)
		writeError(w, http.StatusUnauthorized, "invalid_or_expired_ticket")
	}
}

// writeBoxActivateUserError 映射账号可用性/权限检查错误。
func (s *Server) writeBoxActivateUserError(w http.ResponseWriter, client string, rec auth.BoxActivation, tail4, hash8 string, err error) {
	if errors.Is(err, auth.ErrBoxActivationNoPerm) {
		opslog.Audit("box_activate", client, "acct_tail4="+tail4,
			"deny:no_live_perm ticket_hash8="+hash8+" uid="+rec.UserID)
		writeError(w, http.StatusForbidden, "no_live_perm")
		return
	}
	if errors.Is(err, auth.ErrBoxActivationStore) {
		opslog.Audit("box_activate", client, "acct_tail4="+tail4, "fail:store ticket_hash8="+hash8)
		writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
		return
	}
	opslog.Audit("box_activate", client, "acct_tail4="+tail4, "deny:invalid_user ticket_hash8="+hash8)
	writeError(w, http.StatusUnauthorized, "invalid_or_expired_ticket")
}

// handleAdminBoxActivation 处理 POST /api/admin/users/{id}/box-activation：
// action=issue 签发一次性票据（只读校验目标账号已有自有网关 token）；action=revoke 吊销未用票。
func (s *Server) handleAdminBoxActivation(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "auth_unavailable")
		return
	}
	// 坏档/未加载 fail-closed：先于租户校验与 UserByID，绝不把坏 auth.json 当空库放行。
	if err := s.auth.BoxActivationStoreError(); err != nil {
		opslog.Audit("box_activation", userIDFor(r), "store", "fail:store_unavailable")
		writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
		return
	}
	id := r.PathValue("id")
	// 复用 /config/qmt 的租户/归属校验，禁止跨租户签发/吊销。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	user := s.auth.UserByID(id)
	if user == nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	var req adminBoxActivationReq
	if _, err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	now := s.boxActivationNow()
	actor := userIDFor(r)
	switch action {
	case "issue":
		s.handleAdminBoxActivationIssue(w, r, actor, id, req, now)
	case "revoke":
		s.handleAdminBoxActivationRevoke(w, r, actor, id, req, now)
	default:
		writeError(w, http.StatusBadRequest, "action must be issue or revoke")
	}
}

// handleAdminBoxActivationIssue 管理员签发分支。
func (s *Server) handleAdminBoxActivationIssue(w http.ResponseWriter, r *http.Request, actor, target string, req adminBoxActivationReq, now time.Time) {
	account := strings.TrimSpace(req.Account)
	overlayIP := strings.TrimSpace(req.OverlayIP)
	instanceName := strings.TrimSpace(req.InstanceName)
	if !validBoxAccount(account) || !validBoxOverlayIP(overlayIP) || !validBoxMeta(instanceName) {
		writeError(w, http.StatusBadRequest, "invalid account/overlay_ip/instance_name")
		return
	}
	// ttl_sec：缺省 24h；显式值必须 1..72h，越界/0/负数一律 400（不静默截断）。
	ttl := auth.BoxActivationDefaultTTL
	if req.TTLSec != nil {
		sec := *req.TTLSec
		if sec <= 0 || sec > int64(auth.BoxActivationMaxTTL/time.Second) {
			writeError(w, http.StatusBadRequest, "invalid ttl_sec")
			return
		}
		ttl = time.Duration(sec) * time.Second
	}
	// 签发前只读校验目标账号已有自己的非空网关 token（不生成/不写库）。
	if s.cfg == nil {
		writeError(w, http.StatusConflict, "token_not_provisioned")
		return
	}
	ownCfg, stored := s.cfg.StoredQMTConfigFor(target)
	if !stored || strings.TrimSpace(ownCfg.Token) == "" {
		opslog.Audit("box_activation_issue", actor, target,
			"deny:token_not_provisioned acct_tail4="+auth.BoxActivationAccountTail4(account))
		writeError(w, http.StatusConflict, "token_not_provisioned")
		return
	}
	ticketID, ticket, expiresAt, err := s.auth.IssueBoxActivation(target, account, overlayIP, instanceName, actor, ttl, now)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrBoxActivationTTL):
			writeError(w, http.StatusBadRequest, "invalid ttl_sec")
		case errors.Is(err, auth.ErrBoxActivationStore):
			writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
		case errors.Is(err, auth.ErrBoxActivationInvalid):
			writeError(w, http.StatusBadRequest, "invalid account/overlay_ip")
		default:
			writeError(w, http.StatusInternalServerError, "box_activation_issue_failed")
		}
		return
	}
	opslog.Audit("box_activation_issue", actor, target,
		"ok:ticket_id="+ticketID+" acct_tail4="+auth.BoxActivationAccountTail4(account)+
			" overlay_ip="+overlayIP+" expires_at="+strconvFormatInt(expiresAt)+" action=issue")
	// 票据原文只在此响应出现一次；不写日志/审计。
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ticket_id":  ticketID,
		"ticket":     ticket,
		"expires_at": expiresAt,
	})
}

// handleAdminBoxActivationRevoke 管理员吊销分支：按 ticket_id（同时限本路径账号）或 user_id 吊销未用票。
func (s *Server) handleAdminBoxActivationRevoke(w http.ResponseWriter, r *http.Request, actor, target string, req adminBoxActivationReq, now time.Time) {
	ticketID := strings.TrimSpace(req.TicketID)
	bodyUID := strings.TrimSpace(req.UserID)
	if bodyUID != "" && bodyUID != target {
		writeError(w, http.StatusBadRequest, "user_id mismatch")
		return
	}
	// 路径 {id} 是目标账号；按 ticket_id 吊销时同时约束归属目标账号，防跨账号误吊销。
	n, err := s.auth.RevokeBoxActivation(ticketID, target, actor, now)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrBoxActivationInvalid):
			writeError(w, http.StatusBadRequest, "ticket_id or user_id required")
		case errors.Is(err, auth.ErrBoxActivationStore):
			writeError(w, http.StatusServiceUnavailable, "box_activation_unavailable")
		default:
			writeError(w, http.StatusInternalServerError, "box_activation_revoke_failed")
		}
		return
	}
	opslog.Audit("box_activation_revoke", actor, target,
		"ok:ticket_id="+ticketID+" revoked="+strconvFormatInt(int64(n))+" action=revoke")
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ticket_id":  ticketID,
		"revoked_at": now.Unix(),
	})
}

// strconvFormatInt 局部包装，减少对上层格式工具的依赖（仅非负计数/时间戳）。
func strconvFormatInt(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
