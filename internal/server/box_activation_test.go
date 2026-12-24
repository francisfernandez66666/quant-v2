// 文件概述（internal/server/box_activation_test.go）
// §405 零输入激活路由的单测（10 个必需 TestBoxActivation* 命名用例）：
//  1) 正常激活 → 返回账号自有网关 token + ≤10 分钟短期会话，/api/qmt/state 可过且 10 分钟后 401；
//  2) 缺票/错票/绑定不符/已用/过期/吊销统一 invalid_or_expired_ticket 且失败不消费；
//  3) 并发同票只有一次成功（配合 -race）；
//  4) 无实盘权限账号 no_live_perm 不消费，补权限后可重试；
//  5) 无自有 token → token_not_provisioned，不消费且不自动写 rules.qmt；
//  6) 请求体里的 user_id 一律忽略（归属只来自票据）；
//  7) 匿名激活响应绝不含平台口令/password 字段；
//  8) 管理签发/吊销要求 user_admin+trading_admin，跨租户拒绝；
//  9) 日志/审计不落 ticket/gateway_token/session_token/口令原文；
// 10) auth.json 损坏时激活/管理接口 fail-closed（不把坏档当空库）。
//
// 时间一律通过 auth.Manager.SetNowFunc 注入（基准取 time.Now().UTC()，不读 time.Local）；
// 测试数据全部使用假值，不碰真实账号/令牌。

package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
)

const boxTestPassword = "test-only-pw"

// newBoxActivationServer 构造独立数据目录的测试 Server（auth + config + 路由）。
// 返回 dir 供测试直接检查 auth.json 落盘内容。
func newBoxActivationServer(t *testing.T) (*Server, *auth.User, string) {
	t.Helper()
	dir := t.TempDir()
	mgr := auth.NewManager(dir)
	if err := mgr.Init(); err != nil {
		t.Fatalf("auth init: %v", err)
	}
	admin, err := mgr.CreateUser("boxadmin", boxTestPassword, auth.RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	cfgMgr := config.NewManager(dir + "/config.json")
	cfgMgr.SetStore(mgr)
	s := &Server{auth: mgr, cfg: cfgMgr, mux: http.NewServeMux()}
	s.registerRoutes()
	return s, admin, dir
}

// boxNewUser 创建测试用账号；token 非空时写入该账号自己的 QMT 配置（StoredQMTConfigFor 可见）。
func boxNewUser(t *testing.T, s *Server, name string, perms []string, token string, overlayIP string) *auth.User {
	t.Helper()
	u, err := s.auth.CreateUser(name, boxTestPassword, auth.RoleUser, perms, 0)
	if err != nil {
		t.Fatalf("create user %s: %v", name, err)
	}
	if token != "" {
		if err := s.cfg.SetQMTConfigFor(u.ID, &config.QMTConfig{
			Enabled:    true,
			Token:      token,
			GatewayURL: "http://" + overlayIP + ":8789",
		}); err != nil {
			t.Fatalf("set qmt config: %v", err)
		}
	}
	return u
}

// boxTestClock 绑定假时钟并返回推进函数（闭包持有可变 now）。
func boxTestClock(s *Server) (now *time.Time, advance func(time.Duration)) {
	t := time.Now().UTC()
	s.auth.SetNowFunc(func() time.Time { return t })
	return &t, func(d time.Duration) { t = t.Add(d) }
}

// boxJSONBody 把 map 序列化为 JSON 请求体。
func boxJSONBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(b)
}

// boxIssueTicket 通过管理接口签发票据，返回 ticket_id/ticket/expires_at。
func boxIssueTicket(t *testing.T, s *Server, admin *auth.User, targetID, account, overlayIP string, ttlSec *int64) (string, string, int64) {
	t.Helper()
	body := map[string]any{
		"action":     "issue",
		"account":    account,
		"overlay_ip": overlayIP,
	}
	if ttlSec != nil {
		body["ttl_sec"] = *ttlSec
	}
	rr := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+targetID+"/box-activation", boxJSONBody(t, body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("issue ticket expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var out struct {
		TicketID  string `json:"ticket_id"`
		Ticket    string `json:"ticket"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode issue response: %v body=%s", err, rr.Body.String())
	}
	if out.TicketID == "" || out.Ticket == "" || out.ExpiresAt <= 0 {
		t.Fatalf("issue response missing fields: %+v", out)
	}
	return out.TicketID, out.Ticket, out.ExpiresAt
}

// boxRevokeTicket 通过管理接口吊销指定 ticket_id。
func boxRevokeTicket(t *testing.T, s *Server, admin *auth.User, targetID, ticketID string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"action": "revoke"}
	if ticketID != "" {
		body["ticket_id"] = ticketID
	}
	return adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+targetID+"/box-activation", boxJSONBody(t, body)))
}

// boxActivate 发送匿名激活请求（独立来源 IP，避免测试间触碰限流窗口）。
func boxActivate(t *testing.T, s *Server, ip string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/qmt/box-activate", strings.NewReader(boxJSONBody(t, body)))
	req.RemoteAddr = ip + ":41234"
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.mux.ServeHTTP(rr, req)
	return rr
}

// boxActivateWithToken 用给定会话 token 调 GET /api/qmt/state。
func boxStateWithToken(s *Server, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/qmt/state", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	s.mux.ServeHTTP(rr, req)
	return rr
}

// boxErrMsg 读取错误响应里的 error 字段。
func boxErrMsg(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode error body: %v body=%s", err, rr.Body.String())
	}
	return out.Error
}

// boxSHA256Hex 计算测试票据哈希（与 auth 层存储口径一致）。
func boxSHA256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// boxLoadActivations 直接读取 auth.json 的 box_activations 数组。
func boxLoadActivations(t *testing.T, dir string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	var doc struct {
		BoxActivations []map[string]any `json:"box_activations"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse auth.json: %v", err)
	}
	return doc.BoxActivations
}

// boxFindActivation 按票据哈希查找落盘记录（无则失败）。
func boxFindActivation(t *testing.T, dir, ticket string) map[string]any {
	t.Helper()
	want := boxSHA256Hex(ticket)
	for _, rec := range boxLoadActivations(t, dir) {
		if rec["ticket_sha256"] == want {
			return rec
		}
	}
	t.Fatalf("activation record for ticket hash %s not found", want)
	return nil
}

// boxUsedAt 读取记录 used_at（omitempty 缺失按 0）。
func boxUsedAt(rec map[string]any) float64 {
	if v, ok := rec["used_at"].(float64); ok {
		return v
	}
	return 0
}

// TestBoxActivation01NormalAndSessionExpiry 正常票据激活返回自有 token + 短期会话，
// /api/qmt/state 可过，过期后 401；落盘只存 hash 且票据不可重放。
func TestBoxActivation01NormalAndSessionExpiry(t *testing.T) {
	s, admin, dir := newBoxActivationServer(t)
	_, advance := boxTestClock(s)
	target := boxNewUser(t, s, "boxuser01", []string{auth.PermQuantTrade}, "fake-gateway-token-0001", "10.77.0.20")

	const account = "fakeacct0001"
	const overlay = "10.77.0.20"
	_, ticket, expiresAt := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)

	// 签发落盘只存 sha256，不含票据原文。
	rawAuth, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	if strings.Contains(string(rawAuth), ticket) {
		t.Fatal("auth.json 不得存储票据原文")
	}
	if !strings.Contains(string(rawAuth), boxSHA256Hex(ticket)) {
		t.Fatal("auth.json 应存储票据 sha256")
	}

	rr := boxActivate(t, s, "198.51.100.11", map[string]any{
		"ticket":     ticket,
		"account":    account,
		"overlay_ip": overlay,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("activate expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control 应含 no-store, got %q", cc)
	}
	var resp struct {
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
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode activate response: %v", err)
	}
	if resp.UserID != target.ID || resp.Username != "boxuser01" {
		t.Fatalf("激活归属错误: %+v", resp)
	}
	if resp.Account != account || resp.OverlayIP != overlay {
		t.Fatalf("绑定字段错误: %+v", resp)
	}
	if resp.GatewayToken != "fake-gateway-token-0001" {
		t.Fatalf("应返回账号自有网关 token, got %q", resp.GatewayToken)
	}
	if resp.SessionToken == "" || resp.SessionTTLSec != int64((10*time.Minute).Seconds()) {
		t.Fatalf("短期会话形态错误: ttl=%d tokenEmpty=%v", resp.SessionTTLSec, resp.SessionToken == "")
	}
	if resp.ExpiresAt != expiresAt {
		t.Fatalf("expires_at mismatch: got %d want %d", resp.ExpiresAt, expiresAt)
	}
	foundPerm := false
	for _, p := range resp.Perms {
		if p == auth.PermQuantTrade {
			foundPerm = true
		}
	}
	if !foundPerm {
		t.Fatalf("perms 应含 %s, got %v", auth.PermQuantTrade, resp.Perms)
	}

	// 落盘记录 used_at 已置位（单次消费）。
	if rec := boxFindActivation(t, dir, ticket); boxUsedAt(rec) == 0 {
		t.Fatal("消费后 used_at 应非 0")
	}

	// 短期会话可过 /api/qmt/state。
	stateRR := boxStateWithToken(s, resp.SessionToken)
	if stateRR.Code != http.StatusOK {
		t.Fatalf("短期会话访问 /api/qmt/state 应 200, got %d body=%s", stateRR.Code, stateRR.Body.String())
	}

	// 10 分钟后会话失效（TTL≤10 分钟）。
	advance(10*time.Minute + time.Second)
	if stateRR := boxStateWithToken(s, resp.SessionToken); stateRR.Code != http.StatusUnauthorized {
		t.Fatalf("短期会话过期后应 401, got %d body=%s", stateRR.Code, stateRR.Body.String())
	}

	// 已用票不能重放。
	again := boxActivate(t, s, "198.51.100.12", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if again.Code != http.StatusUnauthorized || boxErrMsg(t, again) != "invalid_or_expired_ticket" {
		t.Fatalf("重放应 401 invalid_or_expired_ticket, got %d %s", again.Code, again.Body.String())
	}
}

// TestBoxActivation02InvalidTicketNoConsume 缺票/错票/绑定不符/已用/过期/吊销统一失败且不消费。
func TestBoxActivation02InvalidTicketNoConsume(t *testing.T) {
	s, admin, dir := newBoxActivationServer(t)
	_, advance := boxTestClock(s)
	target := boxNewUser(t, s, "boxuser02", []string{auth.PermQuantTrade}, "fake-gateway-token-0002", "10.77.0.21")

	const account = "fakeacct0002"
	const overlay = "10.77.0.21"
	_, ticket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)

	// 缺票 / 字符集非法 / 形态合法但不存在 → 统一 401。
	for i, body := range []map[string]any{
		{"account": account, "overlay_ip": overlay},
		{"ticket": "bad ticket!", "account": account, "overlay_ip": overlay},
		{"ticket": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "account": account, "overlay_ip": overlay},
	} {
		rr := boxActivate(t, s, fmt.Sprintf("198.51.100.%d", 20+i), body)
		if rr.Code != http.StatusUnauthorized || boxErrMsg(t, rr) != "invalid_or_expired_ticket" {
			t.Fatalf("case %d 应 401 invalid_or_expired_ticket, got %d %s", i, rr.Code, rr.Body.String())
		}
	}

	// 绑定不符：错账号、错 overlay IP → 401 且不消费。
	badAcct := boxActivate(t, s, "198.51.100.30", map[string]any{
		"ticket": ticket, "account": "fakeacct-wrong", "overlay_ip": overlay,
	})
	if badAcct.Code != http.StatusUnauthorized || boxErrMsg(t, badAcct) != "invalid_or_expired_ticket" {
		t.Fatalf("错账号应 401, got %d %s", badAcct.Code, badAcct.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) != 0 {
		t.Fatal("错账号失败不得消费票据")
	}
	badIP := boxActivate(t, s, "198.51.100.31", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": "10.77.0.99",
	})
	if badIP.Code != http.StatusUnauthorized || boxErrMsg(t, badIP) != "invalid_or_expired_ticket" {
		t.Fatalf("错 overlay_ip 应 401, got %d %s", badIP.Code, badIP.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) != 0 {
		t.Fatal("错 overlay_ip 失败不得消费票据")
	}
	// 绑定修正后同票仍可成功（证明失败未消费）。
	okRR := boxActivate(t, s, "198.51.100.32", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if okRR.Code != http.StatusOK {
		t.Fatalf("绑定修正后应 200, got %d %s", okRR.Code, okRR.Body.String())
	}

	// 过期票据：签发 60s，推进 61s 后统一 401 且 used_at=0。
	ttl60 := int64(60)
	_, expiredTicket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, &ttl60)
	advance(61 * time.Second)
	expiredRR := boxActivate(t, s, "198.51.100.33", map[string]any{
		"ticket": expiredTicket, "account": account, "overlay_ip": overlay,
	})
	if expiredRR.Code != http.StatusUnauthorized || boxErrMsg(t, expiredRR) != "invalid_or_expired_ticket" {
		t.Fatalf("过期票应 401, got %d %s", expiredRR.Code, expiredRR.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, expiredTicket)) != 0 {
		t.Fatal("过期票失败不得写 used_at")
	}

	// 吊销票据：吊销后统一 401，used_at 仍 0（未消费）。
	revokedID, revokedTicket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)
	revRR := boxRevokeTicket(t, s, admin, target.ID, revokedID)
	if revRR.Code != http.StatusOK {
		t.Fatalf("revoke expected 200, got %d %s", revRR.Code, revRR.Body.String())
	}
	var revBody map[string]any
	if err := json.Unmarshal(revRR.Body.Bytes(), &revBody); err != nil {
		t.Fatalf("decode revoke body: %v", err)
	}
	if revBody["ticket_id"] != revokedID || revBody["revoked_at"] == nil {
		t.Fatalf("revoke 响应应含 ticket_id/revoked_at: %v", revBody)
	}
	revAct := boxActivate(t, s, "198.51.100.34", map[string]any{
		"ticket": revokedTicket, "account": account, "overlay_ip": overlay,
	})
	if revAct.Code != http.StatusUnauthorized || boxErrMsg(t, revAct) != "invalid_or_expired_ticket" {
		t.Fatalf("吊销票应 401, got %d %s", revAct.Code, revAct.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, revokedTicket)) != 0 {
		t.Fatal("吊销票失败不得写 used_at")
	}
}

// TestBoxActivation03ConcurrentSingleUse 并发同票只一成功（-race 下验证）。
func TestBoxActivation03ConcurrentSingleUse(t *testing.T) {
	s, admin, dir := newBoxActivationServer(t)
	boxTestClock(s)
	target := boxNewUser(t, s, "boxuser03", []string{auth.PermQuantTrade}, "fake-gateway-token-0003", "10.77.0.22")

	const account = "fakeacct0003"
	const overlay = "10.77.0.22"
	_, ticket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)

	// 本用例账号权限列表的期望长度（10 个必需命名用例中的元素断言使用）。
	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rr := boxActivate(t, s, fmt.Sprintf("198.51.100.%d", 40+idx), map[string]any{
				"ticket": ticket, "account": account, "overlay_ip": overlay,
			})
			codes[idx] = rr.Code
		}(i)
	}
	wg.Wait()
	okCount, unauthCount := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusUnauthorized:
			unauthCount++
		default:
			t.Fatalf("并发激活出现非预期状态码 %d（应为 200 或 401）: %v", c, codes)
		}
	}
	if okCount != 1 || unauthCount != n-1 {
		t.Fatalf("并发同票应仅 1 成功 %d 失败, got 200=%d 401=%d (%v)", n-1, okCount, unauthCount, codes)
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) == 0 {
		t.Fatal("成功消费后 used_at 应非 0")
	}
}

// TestBoxActivation04NoLivePermNoConsume 无 quant_trade/trading_admin 权限返回 no_live_perm 且不消费。
func TestBoxActivation04NoLivePermNoConsume(t *testing.T) {
	s, admin, dir := newBoxActivationServer(t)
	boxTestClock(s)
	target := boxNewUser(t, s, "boxuser04", nil, "fake-gateway-token-0004", "10.77.0.23")

	const account = "fakeacct0004"
	const overlay = "10.77.0.23"
	_, ticket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)

	rr := boxActivate(t, s, "198.51.100.50", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if rr.Code != http.StatusForbidden || boxErrMsg(t, rr) != "no_live_perm" {
		t.Fatalf("无权限应 403 no_live_perm, got %d %s", rr.Code, rr.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) != 0 {
		t.Fatal("no_live_perm 不得消费票据")
	}

	// 运营补权限后同一张票可重试成功。
	if err := s.auth.SetPerms(target.ID, []string{auth.PermQuantTrade}); err != nil {
		t.Fatalf("SetPerms: %v", err)
	}
	retry := boxActivate(t, s, "198.51.100.51", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if retry.Code != http.StatusOK {
		t.Fatalf("补权限后应 200, got %d %s", retry.Code, retry.Body.String())
	}
}

// TestBoxActivation05TokenNotProvisionedNoWrite 无自有 token 返回 token_not_provisioned，
// 不消费票据，也不自动写 rules.qmt（管理签发同样拒绝）。
func TestBoxActivation05TokenNotProvisionedNoWrite(t *testing.T) {
	s, admin, dir := newBoxActivationServer(t)
	now, _ := boxTestClock(s)
	target := boxNewUser(t, s, "boxuser05", []string{auth.PermQuantTrade}, "", "10.77.0.24")

	const account = "fakeacct0005"
	const overlay = "10.77.0.24"

	// 管理签发前只读校验自有 token：缺失 → 409 token_not_provisioned 且不落票。
	issueBody := map[string]any{"action": "issue", "account": account, "overlay_ip": overlay}
	rrIssue := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+target.ID+"/box-activation", boxJSONBody(t, issueBody)))
	if rrIssue.Code != http.StatusConflict || boxErrMsg(t, rrIssue) != "token_not_provisioned" {
		t.Fatalf("管理签发缺 token 应 409 token_not_provisioned, got %d %s", rrIssue.Code, rrIssue.Body.String())
	}
	if got := len(boxLoadActivations(t, dir)); got != 0 {
		t.Fatalf("token_not_provisioned 不得落票, got %d", got)
	}

	// 直接经 auth 层签票（绕过 admin 的 token 预检）验证匿名激活端同样 fail-closed。
	_, ticket, _, err := s.auth.IssueBoxActivation(target.ID, account, overlay, "", "unit-test", time.Hour, *now)
	if err != nil {
		t.Fatalf("IssueBoxActivation: %v", err)
	}
	rr := boxActivate(t, s, "198.51.100.52", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if rr.Code != http.StatusConflict || boxErrMsg(t, rr) != "token_not_provisioned" {
		t.Fatalf("匿名激活缺 token 应 409 token_not_provisioned, got %d %s", rr.Code, rr.Body.String())
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) != 0 {
		t.Fatal("token_not_provisioned 不得消费票据")
	}
	if _, stored := s.cfg.StoredQMTConfigFor(target.ID); stored {
		t.Fatal("匿名激活不得自动写入账号 rules.qmt")
	}

	// 已落盘但 token 为空白：同样 409 且值不被改写。
	if err := s.cfg.SetQMTConfigFor(target.ID, &config.QMTConfig{Enabled: true, Token: "   "}); err != nil {
		t.Fatalf("set blank token config: %v", err)
	}
	rr2 := boxActivate(t, s, "198.51.100.53", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if rr2.Code != http.StatusConflict || boxErrMsg(t, rr2) != "token_not_provisioned" {
		t.Fatalf("空白 token 应 409 token_not_provisioned, got %d %s", rr2.Code, rr2.Body.String())
	}
	cfg, stored := s.cfg.StoredQMTConfigFor(target.ID)
	if !stored || cfg.Token != "   " {
		t.Fatalf("激活接口不得改写 token: stored=%v token=%q", stored, cfg.Token)
	}
	if boxUsedAt(boxFindActivation(t, dir, ticket)) != 0 {
		t.Fatal("空白 token 失败不得消费票据")
	}
}

// TestBoxActivation06BodyUserIDIgnored 请求体里的 user_id 一律忽略，归属只来自票据。
func TestBoxActivation06BodyUserIDIgnored(t *testing.T) {
	s, admin, _ := newBoxActivationServer(t)
	boxTestClock(s)
	targetA := boxNewUser(t, s, "boxusera", []string{auth.PermQuantTrade}, "fake-gateway-token-0006a", "10.77.0.25")
	targetB := boxNewUser(t, s, "boxuserb", []string{auth.PermQuantTrade}, "fake-gateway-token-0006b", "10.77.0.26")

	const account = "fakeacct0006"
	const overlay = "10.77.0.25"
	_, ticket, _ := boxIssueTicket(t, s, admin, targetA.ID, account, overlay, nil)

	rr := boxActivate(t, s, "198.51.100.60", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
		"user_id": targetB.ID,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("带 user_id 请求应忽略该字段并 200, got %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		UserID       string `json:"user_id"`
		GatewayToken string `json:"gateway_token"`
		SessionToken string `json:"session_token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.UserID != targetA.ID {
		t.Fatalf("归属必须来自票据（%s），got %s", targetA.ID, resp.UserID)
	}
	if resp.GatewayToken != "fake-gateway-token-0006a" {
		t.Fatalf("不得返回请求体指向账号的 token, got %q", resp.GatewayToken)
	}
	if resp.SessionToken == "" {
		t.Fatal("缺少 session_token")
	}
	// 短期会话归属 A：用 /api/auth/me 验证是 A 而不是 B。
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+resp.SessionToken)
	meRR := httptest.NewRecorder()
	s.mux.ServeHTTP(meRR, req)
	if meRR.Code != http.StatusOK {
		t.Fatalf("/api/auth/me expected 200, got %d %s", meRR.Code, meRR.Body.String())
	}
	if !strings.Contains(meRR.Body.String(), targetA.ID) || strings.Contains(meRR.Body.String(), targetB.ID) {
		t.Fatalf("/api/auth/me 应归属 A 且不含 B: %s", meRR.Body.String())
	}
}

// TestBoxActivation07ResponseNoPassword 匿名激活响应绝不含平台口令/password 字段。
func TestBoxActivation07ResponseNoPassword(t *testing.T) {
	s, admin, _ := newBoxActivationServer(t)
	boxTestClock(s)
	target := boxNewUser(t, s, "boxuser07", []string{auth.PermQuantTrade}, "fake-gateway-token-0007", "10.77.0.27")

	const account = "fakeacct0007"
	const overlay = "10.77.0.27"
	_, ticket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)
	rr := boxActivate(t, s, "198.51.100.70", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("activate expected 200, got %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, boxTestPassword) {
		t.Fatal("响应体不得包含平台口令")
	}
	if strings.Contains(strings.ToLower(body), "password") {
		t.Fatalf("响应体不得出现 password 字段/字样: %s", body)
	}
	var raw map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	for _, bad := range []string{"password", "password_hash", "passwordHash"} {
		if _, ok := raw[bad]; ok {
			t.Fatalf("响应体不得含字段 %q", bad)
		}
	}
	// 管理签发响应同样只含 ticket_id/ticket/expires_at。
	issueRR := adminDo(s, adminReq(s, admin, http.MethodPost, "/api/admin/users/"+target.ID+"/box-activation",
		boxJSONBody(t, map[string]any{"action": "issue", "account": account, "overlay_ip": overlay})))
	if issueRR.Code != http.StatusOK {
		t.Fatalf("issue expected 200, got %d %s", issueRR.Code, issueRR.Body.String())
	}
	if strings.Contains(issueRR.Body.String(), boxTestPassword) || strings.Contains(strings.ToLower(issueRR.Body.String()), "password") {
		t.Fatalf("签发响应不得含口令/password: %s", issueRR.Body.String())
	}
}

// TestBoxActivation08AdminAuthAndTenantScope 管理接口要求 user_admin+trading_admin 且禁止跨租户。
func TestBoxActivation08AdminAuthAndTenantScope(t *testing.T) {
	s, platformAdmin, dir := newBoxActivationServer(t)
	boxTestClock(s)

	// 目标账号（默认租户，含自有 token）。
	defaultTarget := boxNewUser(t, s, "defaulttarget", []string{auth.PermQuantTrade}, "fake-gateway-token-0008a", "10.77.0.28")

	// 租户 B 及其成员/管理员。
	tb, err := s.auth.CreateTenant("租户B", auth.TenantQuota{MaxUsers: 5})
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	tbMember, err := s.auth.CreateUserInTenant(tb.ID, "tbmember", boxTestPassword, auth.RoleUser, []string{auth.PermQuantTrade}, 0)
	if err != nil {
		t.Fatalf("create tenant member: %v", err)
	}
	if err := s.cfg.SetQMTConfigFor(tbMember.ID, &config.QMTConfig{Enabled: true, Token: "fake-gateway-token-0008b", GatewayURL: "http://10.77.0.29:8789"}); err != nil {
		t.Fatalf("set tenant member config: %v", err)
	}
	tbAdminNoTrade, err := s.auth.CreateUserInTenant(tb.ID, "tbadminnotrade", boxTestPassword, auth.RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("create tenant admin: %v", err)
	}
	tbAdminBoth, err := s.auth.CreateUserInTenant(tb.ID, "tbadminboth", boxTestPassword, auth.RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("create tenant admin2: %v", err)
	}
	if err := s.auth.SetPerms(tbAdminBoth.ID, []string{auth.PermUserAdmin, auth.PermTradingAdmin}); err != nil {
		t.Fatalf("set perms: %v", err)
	}

	body := boxJSONBody(t, map[string]any{"action": "issue", "account": "fakeacct0008", "overlay_ip": "10.77.0.28"})

	// 普通用户（仅 quant_trade）→ 403。
	if rr := adminDo(s, adminReq(s, defaultTarget, http.MethodPost, "/api/admin/users/"+tbMember.ID+"/box-activation", body)); rr.Code != http.StatusForbidden {
		t.Fatalf("普通用户应 403, got %d %s", rr.Code, rr.Body.String())
	}
	// 租户 admin 仅 user_admin（缺 trading_admin）→ 403。
	if rr := adminDo(s, adminReq(s, tbAdminNoTrade, http.MethodPost, "/api/admin/users/"+tbMember.ID+"/box-activation", body)); rr.Code != http.StatusForbidden {
		t.Fatalf("缺 trading_admin 应 403, got %d %s", rr.Code, rr.Body.String())
	}
	// 两权限齐全的租户 admin：对默认租户目标跨租户 → 403。
	if rr := adminDo(s, adminReq(s, tbAdminBoth, http.MethodPost, "/api/admin/users/"+defaultTarget.ID+"/box-activation", body)); rr.Code != http.StatusForbidden {
		t.Fatalf("跨租户签发应 403, got %d %s", rr.Code, rr.Body.String())
	}
	if got := len(boxLoadActivations(t, dir)); got != 0 {
		t.Fatalf("被拒请求不得落票, got %d", got)
	}
	// 同租户目标 → 200。
	if rr := adminDo(s, adminReq(s, tbAdminBoth, http.MethodPost, "/api/admin/users/"+tbMember.ID+"/box-activation", body)); rr.Code != http.StatusOK {
		t.Fatalf("同租户签发应 200, got %d %s", rr.Code, rr.Body.String())
	}
	// 平台运营者可跨租户签发。
	if rr := adminDo(s, adminReq(s, platformAdmin, http.MethodPost, "/api/admin/users/"+tbMember.ID+"/box-activation", body)); rr.Code != http.StatusOK {
		t.Fatalf("平台运营者签发应 200, got %d %s", rr.Code, rr.Body.String())
	}
	// 跨租户吊销同样 403。
	revokeBody := boxJSONBody(t, map[string]any{"action": "revoke"})
	if rr := adminDo(s, adminReq(s, tbAdminBoth, http.MethodPost, "/api/admin/users/"+defaultTarget.ID+"/box-activation", revokeBody)); rr.Code != http.StatusForbidden {
		t.Fatalf("跨租户吊销应 403, got %d %s", rr.Code, rr.Body.String())
	}
}

// TestBoxActivation09LogsNoSecrets 日志/审计不落票据/token/口令原文。
func TestBoxActivation09LogsNoSecrets(t *testing.T) {
	s, admin, _ := newBoxActivationServer(t)
	boxTestClock(s)
	target := boxNewUser(t, s, "boxuser09", []string{auth.PermQuantTrade}, "fake-gateway-token-0009", "10.77.0.30")

	logDir := t.TempDir()
	opslog.Init(logDir, 0)
	// 同时截获标准 log 输出，确认无泄密行。
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	// 本用例固定测试券商账号（假值，仅用于验证日志/审计只出现尾号与哈希前缀）。
	const account = "acct9000123456789"
	const overlay = "10.77.0.30"
	_, ticket, _ := boxIssueTicket(t, s, admin, target.ID, account, overlay, nil)
	rr := boxActivate(t, s, "198.51.100.80", map[string]any{
		"ticket": ticket, "account": account, "overlay_ip": overlay,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("activate expected 200, got %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		GatewayToken string `json:"gateway_token"`
		SessionToken string `json:"session_token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	// 汇总标准日志与审计落盘文件内容，逐项断言不含票据/会话/网关钥匙原文。
	var all strings.Builder
	all.WriteString(logBuf.String())
	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("read log dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(logDir, e.Name()))
		if err != nil {
			t.Fatalf("read log file %s: %v", e.Name(), err)
		}
		all.Write(b)
	}
	text := all.String()
	for name, secret := range map[string]string{
		"ticket":        ticket,
		"gateway_token": resp.GatewayToken,
		"session_token": resp.SessionToken,
		"password":      boxTestPassword,
		"full_account":  account,
	} {
		if strings.Contains(text, secret) {
			t.Fatalf("日志/审计不得包含 %s 原文", name)
		}
	}
	if !strings.Contains(text, "ticket_hash8=") || !strings.Contains(text, "acct_tail4=") {
		t.Fatalf("审计应保留安全字段（ticket_hash8/acct_tail4）: %s", text)
	}
}

// TestBoxActivation10CorruptAuthFailClosed auth.json 读坏档时激活/管理接口 fail-closed。
func TestBoxActivation10CorruptAuthFailClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte("{not-valid-json"), 0o600); err != nil {
		t.Fatalf("write corrupt auth.json: %v", err)
	}
	mgr := auth.NewManager(dir)
	if err := mgr.Init(); err == nil {
		t.Fatal("损坏 auth.json Init 应报错（fail-closed）")
	}
	cfgMgr := config.NewManager(filepath.Join(dir, "config.json"))
	cfgMgr.SetStore(mgr)
	s := &Server{auth: mgr, cfg: cfgMgr, mux: http.NewServeMux()}
	s.registerRoutes()

	// 匿名激活必须 503（不把坏档当空表，不签会话）。
	rr := boxActivate(t, s, "198.51.100.90", map[string]any{
		"ticket":  "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"account": "fakeacct0010", "overlay_ip": "10.77.0.31",
	})
	if rr.Code != http.StatusServiceUnavailable || boxErrMsg(t, rr) != "box_activation_unavailable" {
		t.Fatalf("坏档激活应 503 box_activation_unavailable, got %d %s", rr.Code, rr.Body.String())
	}

	// 管理接口同样不得成功（中间件令牌校验 401 或控制器 503）。
	req := httptest.NewRequest(http.MethodPost, "/api/admin/users/u_fake/box-activation",
		strings.NewReader(boxJSONBody(t, map[string]any{"action": "revoke"})))
	req.Header.Set("Authorization", "Bearer fake-token")
	adminRR := httptest.NewRecorder()
	s.mux.ServeHTTP(adminRR, req)
	if adminRR.Code == http.StatusOK {
		t.Fatalf("坏档管理接口不得 200: %s", adminRR.Body.String())
	}
	if adminRR.Code != http.StatusUnauthorized && adminRR.Code != http.StatusServiceUnavailable {
		t.Fatalf("坏档管理接口应 401/503, got %d %s", adminRR.Code, adminRR.Body.String())
	}

	// auth 层签票也必须 fail-closed，且不产生新的 auth.json（坏档保持已备份状态）。
	if _, _, _, err := mgr.IssueBoxActivation("u_fake", "fakeacct0010", "10.77.0.31", "", "test", time.Hour, time.Now().UTC()); err == nil {
		t.Fatal("坏档 IssueBoxActivation 应报错")
	}
	if _, err := os.Stat(filepath.Join(dir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("坏档应保持已改名备份状态，不应新建 auth.json: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "auth.json.corrupt-*"))
	if len(matches) != 1 {
		t.Fatalf("应保留一份 corrupt 备份, got %v", matches)
	}
}
