// 用户/账号管理与管理员代配他人账号配置端点（仅 admin 角色可调用）。
// English: user/account management plus admin-side per-account configuration endpoints (admin role only).
// Package server: admin-only user management and per-account config endpoints.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
)

// handleAuthMe 处理 GET /api/auth/me：返回当前登录用户的公开信息（角色/权限位），
// 前端据此渲染管理员菜单与功能按钮。
// English: handles GET /api/auth/me — returns the current user's public info (role/perms), which the
// frontend uses to render the admin menu and action buttons.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	// §F-6（2026-11-01）：effective_perms 是**该账号实际持有**的权限位——与 perms 同值，
	// 但语义被写死成契约：`role=admin` 不再隐式授予任何能力（HasExplicitPerm 只认 perms 数组）。
	// 为什么要多一个同值字段：`role=admin` + 零权限位是一个**真实存在的状态**（迁移只给首个 admin
	// 发五权限位），运维看到 role=admin 极易误读成"能看一切"，实际敏感端点全部 403。
	// 前端据此渲染"此账号无管理权限"，而不是照常显示管理入口。
	// English: effective_perms documents the contract that `role=admin` grants nothing implicitly —
	// it equals perms, and exists so the UI can stop treating the role as a capability.
	writeJSON(w, 200, map[string]interface{}{
		"id":              user.ID,
		"username":        user.Username,
		"role":            user.Role,
		"perms":           user.Perms,
		"effective_perms": user.Perms,
		"enabled":         user.Enabled,
		"expires_at":      user.ExpiresAt,
		"tenant_id":       s.auth.TenantOf(user.ID), // §MT 所属租户
		"tenant_name":     s.auth.TenantName(s.auth.TenantOf(user.ID)),
	})
}

// handleListUsers 处理 GET /api/admin/users：列出可见用户（公开视图，不含密码/令牌）。
// §MT 作用域：平台运营者=全部；租户 admin=仅本租户成员。附 tenant_name 便于前端展示。
// English: §MT — platform admins list everyone; tenant admins list only their own members.
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users := s.scopedUsers(r)
	names := map[string]string{}
	for _, t := range s.auth.ListTenants() {
		names[t.ID] = t.Name
	}
	platform := s.isPlatformAdmin(r)
	writeJSON(w, 200, map[string]interface{}{
		"users":        users,
		"perms":        auth.AllPerms(),
		"tenant_names": names,
		"platform":     platform, // §MT 前端据此决定是否渲染租户管理区块
	})
}

// handleCleanupUsers 处理 POST /api/admin/users/cleanup（§U-5 2026-09-14 像素级 UAT）：
// 批量清理"脏账号"——临时账号体系（CreateTemp，用户名 temp_ 前缀）到期后从不回收，
// 长期部署 auth.json 积累数十条废行（UAT 副本实录 60 条 temp_* + 15 条测试号），
// 拖慢列表分页、放大备份、混淆审计。temp 账号无密码、其可用性完全由会话到期决定，
// 故过期判定用 HasActiveSession（全部会话过期=再也无法被使用），绝不按创建时间误伤在用号。
// 删除口径（保守，可 dry_run 预览）：
//   - 非 admin 且 已过账号级有效期（expires_at>0 且已过期，CreateUser 带 expires_days 的正式号）；
//   - 非 admin 且 temp_ 前缀 且（会话全部过期 或 已禁用）。
//
// 请求体 {"dry_run":true} 仅返回将被清理的清单不落删除；响应 {"deleted":[...],"count":n,"dry_run":bool}。
// 全过程 opslog 审计留痕。admin 自身与其他在用账号绝无删除路径。
// English: §U-5 — bulk cleanup of stale accounts. Temp accounts (temp_ prefix from CreateTemp)
// were never reaped, leaving dozens of dead rows (UAT copy: 60 temp_* + 15 test accounts) that
// bloat the list page and backups. Password-less temps live only while a session is valid, so
// expiry is judged by HasActiveSession (all sessions lapsed ⇒ unusable), never by creation time.
// Targets: expired non-admin accounts, plus temp_ accounts with no live session or disabled.
// dry_run previews without deleting. Admin and in-use accounts are never touched.
// §F2-20261114（owner 裁决路 B）：dry_run 必须显式携带（*bool，空体 400）——堵"不带参数
// 触发真删"的缺省通道，字段本义不变。
// English: §F2-20261114 — dry_run must be explicitly provided (*bool; empty body ⇒ 400).
func (s *Server) handleCleanupUsers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		// §F2-20261114（owner 裁决路 B）：`*bool` + nil 判空——空体（dry_run 缺省）从
		// "真删"改成 400。字段本义不变：false 仍然=真删、true 仍然=预览，不改语义只堵缺省。
		// 前端 cleanupUsers(dryRun) 恒发 {dry_run:!!dryRun} ⇒ 零影响；外部脚本若依赖
		// "不带 body 就真删"会从删变成 400（响亮失败，不是静默不删）。
		DryRun *bool `json:"dry_run"`
	}
	// §0926E2E-W1D：旧写法 `_ = Decode(&req)` 把畸形 JSON 解析成零值继续**删号**——
	// 想带 dry_run:true 预览的调用只要请求体坏一个括号，就静默变成真实批量删除。
	// §F2-20261114：空体不再合法（旧口径"空体=真删"作废）；非法 JSON→400 中止。
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	if req.DryRun == nil {
		writeError(w, 400, "missing dry_run (must be explicitly true=preview or false=delete)")
		return
	}
	dryRun := *req.DryRun
	now := time.Now().Unix()
	type cleaned struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Reason   string `json:"reason"`
	}
	var out []cleaned
	// §MT 清理同样受租户作用域约束：租户 admin 只清本租户僵尸号。
	for _, u := range s.scopedUsers(r) {
		if u.Role == auth.RoleAdmin {
			continue // 管理员账号绝无清理路径
		}
		// 清理口径三分支：账号级过期 / temp 会话全过期（僵尸） / temp 已禁用
		reason := ""
		switch {
		case u.ExpiresAt > 0 && now > u.ExpiresAt:
			reason = "expired"
		case strings.HasPrefix(u.Username, "temp_") && !s.auth.HasActiveSession(u.ID):
			reason = "temp_session_expired"
		case strings.HasPrefix(u.Username, "temp_") && !u.Enabled:
			reason = "temp_disabled"
		}
		if reason == "" {
			continue
		}
		if !dryRun {
			if err := s.auth.DeleteUser(u.ID); err != nil {
				log.Printf("[admin] cleanup 删除 %s(%s) 失败: %v", u.Username, u.ID, err)
				continue // 单个失败不阻断整批
			}
		}
		out = append(out, cleaned{ID: u.ID, Username: u.Username, Reason: reason})
	}
	opslog.Audit("user_cleanup", auditActorID(r), "users", fmt.Sprintf("dry_run=%v count=%d", dryRun, len(out))) // §0926E2E-W1D：nil-safe 取主体
	writeJSON(w, 200, map[string]interface{}{"deleted": out, "count": len(out), "dry_run": dryRun})
}

// createUserReq 管理员开户请求体。
// English: createUserReq is the admin account-creation request body.
type createUserReq struct {
	Username string `json:"username"` // 用户名
	Password string `json:"password"` // 密码
	Role     string `json:"role"`     // 可选，缺省 user
	// English: optional, defaults to user.
	Perms []string `json:"perms"` // 可选，权限位列表
	// English: optional, list of permission bits.
	ExpiresDays int `json:"expires_days"` // 可选，账号有效期天数（0=永久）
	// English: optional, account validity in days (0 = permanent).
	// §MT 目标租户：仅平台运营者可指定；租户 admin 建号恒落本租户。
	TenantID string `json:"tenant_id"`
}

// handleCreateUser 处理 POST /api/admin/users：管理员创建正式用户并返回其公开视图。
// English: handles POST /api/admin/users — the admin creates a real user and returns its public view.
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if req.Username == "" || req.Password == "" {
		writeError(w, 400, "username and password required")
		return
	}
	if req.ExpiresDays < 0 {
		writeError(w, 400, "expires_days must be >= 0")
		return
	}
	// §MT 租户归属判定：租户 admin 强制本租户；平台运营者可指定 tenant_id（须存在）。
	tenantID := s.actorTenant(r)
	if req.TenantID != "" && req.TenantID != tenantID {
		if !s.isPlatformAdmin(r) {
			writeError(w, 403, "无权限：仅平台运营者可指定其他租户")
			return
		}
		if s.auth.TenantByID(req.TenantID) == nil {
			writeError(w, 400, "tenant not found")
			return
		}
		tenantID = req.TenantID
	}
	// §MT 跨租户开户护栏：非平台运营者不得直接在他租户建 admin。
	if req.Role == auth.RoleAdmin && !s.isPlatformAdmin(r) && tenantID != s.actorTenant(r) {
		writeError(w, 403, "无权限：仅平台运营者可在其他租户创建管理员")
		return
	}
	user, err := s.auth.CreateUserInTenant(tenantID, req.Username, req.Password, req.Role, req.Perms, req.ExpiresDays)
	if err != nil {
		// §S01：弱口令是客户端输入问题，映射 400；其余（重名/租户满额/停用）保持 409。
		if errors.Is(err, auth.ErrWeakPassword) {
			writeError(w, 400, err.Error())
			return
		}
		// §MT 开户失败统一 409：用户名撞车/租户满额(ErrTenantQuota)/租户停用(ErrTenantDisabled)等
		writeError(w, 409, err.Error())
		return
	}
	opslog.Audit("user_create", userIDFor(r), user.ID, "tenant="+tenantID)
	log.Printf("[admin] 创建用户 %s (role=%s perms=%v expires_days=%d tenant=%s)", req.Username, user.Role, req.Perms, req.ExpiresDays, tenantID)
	writeJSON(w, 201, map[string]interface{}{"user": user.PublicUser()})
}

// setUserRoleReq 设置角色请求体。
// English: setUserRoleReq is the set-role request body.
type setUserRoleReq struct {
	Role string `json:"role"` // 目标角色
}

// handleSetUserRole 处理 POST /api/admin/users/{id}/role：设置用户角色。
// English: handles POST /api/admin/users/{id}/role — sets a user's role.
func (s *Server) handleSetUserRole(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	var req setUserRoleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := s.auth.SetRole(id, req.Role); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §0925EVE-W3-F（⑲/D4 特权变更审计补洞）：角色变更是最高危的特权操作之一，
	// 与 user_create/password_reset 同体例落 opslog 审计行（event=事件名 actor=操作者 target=被改用户 result=变更内容）。
	opslog.Audit("user_role", userIDFor(r), id, "role="+req.Role)
	log.Printf("[admin] 用户 %s 角色 → %s", id, req.Role)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// setUserPermsReq 设置权限位请求体。
// English: setUserPermsReq is the set-perms request body.
type setUserPermsReq struct {
	Perms []string `json:"perms"` // 权限位列表（整体覆盖）
}

// handleSetUserPerms 处理 POST /api/admin/users/{id}/perms：整体覆盖用户权限位列表。
// English: handles POST /api/admin/users/{id}/perms — overwrites a user's whole permission-bit list.
func (s *Server) handleSetUserPerms(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	var req setUserPermsReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := s.auth.SetPerms(id, req.Perms); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §0925EVE-W3-F（⑲/D4）：权限位整体覆盖同属特权变更，补审计行（perms 为枚举白名单值，无敏感载荷）。
	opslog.Audit("user_perms", userIDFor(r), id, fmt.Sprintf("perms=%v", req.Perms))
	log.Printf("[admin] 用户 %s 权限 → %v", id, req.Perms)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// setUserPasswordReq 重置密码请求体。
// English: setUserPasswordReq is the password-reset request body.
type setUserPasswordReq struct {
	Password string `json:"password"` // 新密码
}

// handleSetUserPassword 处理 POST /api/admin/users/{id}/password：重置用户密码并重签令牌。
// English: handles POST /api/admin/users/{id}/password — resets a user's password and re-issues the token.
func (s *Server) handleSetUserPassword(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	var req setUserPasswordReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := s.auth.ChangePassword(id, req.Password); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §0925EVE-W3-F（⑲）：此行为既有体例参照——审计行只记「谁对谁做了什么、结果如何」，不落新密码。
	opslog.Audit("password_reset", userIDFor(r), id, "ok")
	log.Printf("[admin] 用户 %s 已重置密码", id)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// setUserEnabledReq 启/禁用请求体。
// English: setUserEnabledReq is the enable/disable request body.
type setUserEnabledReq struct {
	Enabled bool `json:"enabled"` // 是否启用
}

// setUserExpiryReq 设置有效期请求体。
// English: setUserExpiryReq is the set-expiry request body.
type setUserExpiryReq struct {
	ExpiresDays int `json:"expires_days"` // 有效期天数（0=永久）
	// English: validity days (0 = permanent).
}

// handleSetUserExpiry 处理 POST /api/admin/users/{id}/expiry：设置账号有效期天数（0=永久）。
// English: handles POST /api/admin/users/{id}/expiry — sets an account's validity in days (0 = permanent).
func (s *Server) handleSetUserExpiry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	var req setUserExpiryReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := s.auth.SetExpiry(id, req.ExpiresDays); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §0925EVE-W3-F（⑲/D4）：到期时间改动等价于「未来某刻账号失效」，纳入特权变更审计。
	opslog.Audit("user_expiry", userIDFor(r), id, fmt.Sprintf("expires_days=%d", req.ExpiresDays))
	log.Printf("[admin] 用户 %s 有效期天数 → %d", id, req.ExpiresDays)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSetUserEnabled 处理 POST /api/admin/users/{id}/enabled：启用/禁用账号。
// English: handles POST /api/admin/users/{id}/enabled — enables/disables an account.
func (s *Server) handleSetUserEnabled(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	var req setUserEnabledReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := s.auth.SetEnabled(id, req.Enabled); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §0925EVE-W3-F（⑲/D4）：启用/禁用直接决定账号可用性，补审计行（result 记录终态）。
	opslog.Audit("user_enabled", userIDFor(r), id, fmt.Sprintf("enabled=%v", req.Enabled))
	log.Printf("[admin] 用户 %s enabled=%v", id, req.Enabled)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleDeleteUser 处理 DELETE /api/admin/users/{id}：删除用户（管理员不可删）。
// English: handles DELETE /api/admin/users/{id} — deletes a user (admins cannot be deleted).
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §F-15：空 ID 绝不进入删除链——它会打到平台级/遗留数据（auth 与 watchlist 两处都再拒一次）
	if strings.TrimSpace(id) == "" {
		writeError(w, 400, "user id required")
		return
	}
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if err := s.auth.DeleteUser(id); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// §F-15（D4 第二档）：账号删除后必须清理账号级数据，且清理结果进入审计（旧实现恒写 "ok"）。
	cfgN, cfgErr := s.auth.DeleteConfigs(id)
	wlState := "missing"
	var wlErr error
	if s.watchlist != nil {
		removed, backup, err := s.watchlist.Delete(id)
		wlErr = err
		if removed {
			wlState = "removed"
			log.Printf("[admin] 删号自选已备份并清理 user=%s backup=%s", id, backup)
		}
	}
	// §FIX-20261028-F18（2026-10-29）：追加"账号私有数据"清理。
	//   · 删：accounts/<uid>/ 目录（纸面账 paper.json、T 账本等私有状态）——先挪到备份区，
	//     挪成功才算删；signal_decisions 按 uid（当日解释快照，非凭证）。
	//   · **保留**：orders/fills/trades/结算等资金流水（审计与对账证据链），删号不清。
	// 资金流水不可删是硬底线：账本里"每笔钱属于谁、什么时候动过"不能被一次删号抹掉。
	accState, accErr := s.purgeAccountDir(id)
	decN, decErr := int64(0), error(nil)
	if db := s.realDB(); db != nil {
		decN, decErr = db.DeleteSignalDecisionsForUser(id)
	}
	// watchlist 为 nil 的测试/精简装配：没有自选管理器就没有该账号的自选文件可清，
	// 按 missing 记账而不是把整次删号判成失败。
	result := fmt.Sprintf("configs=%d wl=%s accounts=%s decisions=%d audit_kept=true", cfgN, wlState, accState, decN)
	if cfgErr != nil || wlErr != nil || accErr != nil || decErr != nil {
		result = fmt.Sprintf("configs=%d wl=%s accounts=%s decisions=%d audit_kept=true cfg_err=%v wl_err=%v acc_err=%v dec_err=%v",
			cfgN, wlState, accState, decN, cfgErr, wlErr, accErr, decErr)
		opslog.Audit("user_delete", userIDFor(r), id, result)
		log.Printf("[admin] 用户 %s 已删除，但账号级数据清理不完整：%s", id, result)
		writeError(w, 500, "user deleted but data cleanup incomplete: "+result)
		return
	}
	// §0925EVE-W3-F（⑲/D4）：删除是不可逆特权变更（user_cleanup 批量通道本有审计，
	// 单删通道此前反而无痕），补齐；被删用户名留作事后取证线索。
	opslog.Audit("user_delete", userIDFor(r), id, result)
	log.Printf("[admin] 已删除用户 %s（%s）", id, result)
	// §FIX-20261028-F18：响应把"清了什么、留了什么"一并回给调用方——
	// audit_kept=true 是给操作者的明确承诺（资金流水按设计保留），不是装饰。
	writeJSON(w, 200, map[string]interface{}{
		"status":     "ok",
		"configs":    cfgN,
		"watchlist":  wlState,
		"accounts":   accState,
		"decisions":  decN,
		"audit_kept": true,
		"result":     result,
	})
}

// ── 管理员代配他人账号配置 ──
// English: --- admin-side provisioning of other accounts' configuration ---

// handleAdminGetStrategyConfig 处理 GET /api/admin/users/{id}/config/strategy：
// 读取指定账号的战法参数（账号级覆盖优先，否则全局）。
// English: handles GET /api/admin/users/{id}/config/strategy — reads the account's strategy params
// (account-level override wins, otherwise the global config).
func (s *Server) handleAdminGetStrategyConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	writeJSON(w, 200, s.cfg.GetStrategyConfigFor(id))
}

// handleAdminSetStrategyConfig 处理 POST /api/admin/users/{id}/config/strategy：
// 保存指定账号的战法参数覆盖。
// English: handles POST /api/admin/users/{id}/config/strategy — saves the account's strategy param overrides.
func (s *Server) handleAdminSetStrategyConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	var cfg config.StrategyConfig
	if _, ok := decodeStrictB(w, r, &cfg); !ok {
		return
	}
	// §0929CFG-HIST：管理员代配战法参数落的是**该账号归属运营者的配置文档**，此前既无写前快照
	// 也无字段级审计——代配比本人修改更需要留痕（操作者≠账号本人，actor 与 uid 必须分开记）。
	trace := s.snapshotConfigWrite(userIDFor(r), id, "strategy")
	// §0926E2E-W1B：持久化失败（含写后复读不匹配）如实回 500，不再"只 log 照回 200"。
	if err := s.cfg.SetStrategyConfigFor(id, &cfg); err != nil {
		log.Printf("[admin] 用户 %s 战法参数保存失败: %v", id, err)
		writeError(w, 500, "配置保存失败（未落盘，本次修改不会在重启后保留）: "+err.Error())
		return
	}
	trace.audit(s)
	log.Printf("[admin] 用户 %s 战法参数已保存", id)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleAdminGetD1Config 处理 GET /api/admin/users/{id}/config/d1。
// English: handles GET /api/admin/users/{id}/config/d1.
func (s *Server) handleAdminGetD1Config(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	// §0929CFG-D1：回显"这份值到底从哪本账来"。has_override=true 意味着该归属账号有独立 D1
	// 副本、设置页改全局对它不再生效——这个状态过去只存在于 auth.json 的一个键里，界面读不到，
	// 于是"改了不生效"只能靠人猜。原有字段一个不动，只在顶层加这一个布尔。
	view := map[string]interface{}{}
	if b, err := json.Marshal(s.cfg.GetD1ConfigFor(id)); err == nil {
		_ = json.Unmarshal(b, &view)
	}
	view["has_override"] = s.cfg.HasD1Override(id)
	writeJSON(w, 200, view)
}

// handleAdminSetD1Config 处理 POST /api/admin/users/{id}/config/d1。
//
// §0929CFG-D1（P1-1 的同族第二条现场）：旧实现与设置页那条通道一样，把 body 解成强类型
// config.D1Config 后整份替换该账号的 D1 覆盖 ⇒ 一个未知键（或前端漏传一个键）就把该账号的
// 规则与权重清零落库。现改为**指名账号的稀疏 merge**（没传=保留旧值，未知键只回报不合并），
// 并补上写前快照 + 字段级 diff 审计。
// 这条通道还有一个别处没有的副作用：**它会为该账号建立 D1 覆盖**，而运行时读侧
// GetD1ConfigFor 的优先级是"账号覆盖 → 全局"——覆盖一旦存在，设置页改的全局值就被永久遮住。
// 现在写侧跟着读侧落点走（见 handleSetD1Config 的 MergeD1ConfigScoped），两侧不再分叉；
// 本函数额外回报 created_override，让调用方知道"从此这个账号有独立副本、全局改动影响不到它"。
// English: §0929CFG-D1 — sparse merge for a named account's D1 override, with a pre-write
// snapshot and field-level audit; reports whether this call created the override that shadows
// the global value, because that is exactly the state that used to silently desynchronize the
// settings page from the engine.
func (s *Server) handleAdminSetD1Config(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	// 解成「顶层键→原始 JSON」：typed 解码会把缺失键折叠成零值，正是本缺陷的成因。
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	actor := userIDFor(r)
	key := config.KVKeyD1()
	// 快照/diff 的落点必须与写入落点是**同一本账**：运营配置系统级共享，所以这里取
	// ConfigOwnerID(id)（归属账号）而不是原始 id——按 id 记历史会给出一本没人读的假账。
	oid := s.cfg.ConfigOwnerID(id)
	// 写前快照（账号账，落点就是本通道要写的键）+ 取 diff 的"旧的一侧"。
	snapName, snapErr := config.SnapshotAccountKey(s.cfg, oid, key)
	if snapErr != nil {
		log.Printf("[P1][config] 代配 D1 写前快照失败（归属账号 %s 本次变更不可回滚，写入照常执行）: %v", oid, snapErr)
		opslog.Audit("config_snapshot_failed", actor, "d1:"+oid, snapErr.Error())
	}
	beforeBytes, _ := config.EffectiveAccountDoc(s.cfg, oid, key)
	merged, ignored, created, err := s.cfg.MergeD1ConfigForAccount(id, body)
	if err != nil {
		// 未落盘：如实回告，绝不"报错也照回 200"（§ROBUST 降级报成功族）。
		writeError(w, 400, err.Error())
		return
	}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	opslog.Audit("config_d1_merge", actor, "d1(account:"+oid+")",
		fmt.Sprintf("keys=%v ignored=%v snapshot=%s created_override=%v rules=%d target_account=%s", keys, ignored, snapName, created, len(merged.Rules), id))
	config.AuditAccountWrite(s.cfg, actor, oid, key, beforeBytes)
	log.Printf("[admin] 用户 %s D1 规则已保存（代配者=%s，落点归属=%s，新建覆盖=%v）", id, actor, oid, created)
	writeJSON(w, 200, map[string]interface{}{
		"status":           "ok",
		"ignored_keys":     ignored,
		"created_override": created,
		"rules_count":      len(merged.Rules),
	})
}

// handleAdminGetLongShortConfig 处理 GET /api/admin/users/{id}/config/longshort。
// English: handles GET /api/admin/users/{id}/config/longshort.
func (s *Server) handleAdminGetLongShortConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	writeJSON(w, 200, s.cfg.GetLongShortConfigFor(id))
}

// handleAdminSetLongShortConfig 处理 POST /api/admin/users/{id}/config/longshort。
// English: handles POST /api/admin/users/{id}/config/longshort.
func (s *Server) handleAdminSetLongShortConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	var cfg config.LongShortConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// §0929CFG-HIST：多空开关落独立 KV 键（account:longshort 这本账），代配同样要快照+审计。
	trace := s.snapshotConfigWrite(userIDFor(r), id, "longshort")
	// §0926E2E-W1B：持久化失败（含写后复读不匹配）如实回 500。
	if err := s.cfg.SetLongShortConfigFor(id, cfg); err != nil {
		log.Printf("[admin] 用户 %s 做多/做空开关保存失败: %v", id, err)
		writeError(w, 500, "配置保存失败（未落盘，本次修改不会在重启后保留）: "+err.Error())
		return
	}
	trace.audit(s)
	log.Printf("[admin] 用户 %s 做多/做空开关已保存", id)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleAdminGetLLMConfig 处理 GET /api/admin/users/{id}/config/llm：
// 读取指定账号的 LLM 配置（含多 key）。
// English: handles GET /api/admin/users/{id}/config/llm — reads the account's LLM config (incl. multiple keys).
func (s *Server) handleAdminGetLLMConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	// 读取账号级 LLM 配置，多 key 优先（兼容旧单 key 配置）。
	cfg := s.cfg.GetLLMConfigFor(id)
	var apiKeys []string
	if v, ok := s.auth.GetConfig(id, "llm_api_keys"); ok && v != "" {
		apiKeys = splitLLMKeys(v)
	}
	if len(apiKeys) == 0 {
		if v, ok := s.auth.GetConfig(id, "llm_api_key"); ok && v != "" {
			apiKeys = []string{v}
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"api_url":           cfg.APIURL,
		"api_keys":          apiKeys,
		"model":             cfg.Model,
		"stream":            cfg.StreamingEnabled(),
		"timeout_sec":       cfg.TimeoutSec,
		"batch_concurrency": cfg.BatchConcurrency,
		"classifier_model":  cfg.ClassifierModel,
	})
}

// handleAdminSetLLMConfig 处理 POST /api/admin/users/{id}/config/llm：
// 管理员保存指定账号的 LLM 配置。
//
// §P0 2026-09-18 收口：本端点此前是**独立实现**（只落盘、不热生效，且不做脱敏哨兵解析、
// 不保留空值原义）——与设置页那条路径口径分叉，于是它同时继承了那两个老缺陷：
// 把回显的掩码当成真钥落库、把只改 Key 的提交里的空 api_url/model 写成空串。
// 现在统一走 applyLLM 这一份实现（探测 → 热切换 → 落库），口径与设置页完全一致。
//
// 是否热生效仍按归属判定：LLM 配置归属运营账号（ownerOf），因此**只有当被改账号的配置
// 归属到运营账号时**才动全局运行时客户端——这正是"改的到底是不是那一份全局配置"的判据。
// 多租户下改的是别家运营者的配置时，只落库、不动本进程的全局客户端（避免互相扰动）。
// English: unified with the settings-page path. It hot-applies only when the edited account's
// config resolves to this process's operator account (i.e. it IS the global runtime config).
func (s *Server) handleAdminSetLLMConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	// 解析请求体为 LLM 配置结构（非法 JSON 直接拒绝）。
	var req setLLMConfigReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// 归属判定：改为运营账号的配置 = 改全局运行时配置 → 与设置页同走「探测 → 切换 → 落库」。
	owner := s.cfg.ConfigOwnerID(id)
	hot := owner != "" && owner == s.operatorID() && s.llmRecreate != nil
	res, status, msg := s.runLLMApplyFor(id, req, hot)
	if msg != "" {
		writeError(w, status, msg)
		return
	}
	if !hot {
		log.Printf("[admin] 用户 %s 的 LLM 配置已保存（归属 %s，非本机运营账号 → 仅落库不热切换）", id, owner)
	}
	writeLLMApplyResult(w, status, res, res.Reason)
}

// handleAdminGetQMTConfig 处理 GET /api/admin/users/{id}/config/qmt（§2026-09-07 多账号实盘）：
// 管理员读取指定账号的 QMT 实盘配置（token 脱敏）。
// English: handles GET /api/admin/users/{id}/config/qmt — admin reads an account's QMT live config.
func (s *Server) handleAdminGetQMTConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	log.Printf("[diag-qmt] admin GET /api/admin/users/%s/config/qmt operator=%s", id, s.operatorID())
	writeJSON(w, 200, qmtConfigView(s.cfg.GetQMTConfigFor(id), s.knownStrategyList()))
}

// handleAdminSetQMTConfig 处理 POST /api/admin/users/{id}/config/qmt（§2026-09-07 多账号实盘）：
// 管理员为指定账号局部合并保存 QMT 实盘配置（逐账号独立 gateway/token/资金，落该账号规则快照，
// 引擎 syncAccountConfig 5s 热同步生效）。复用 applySetQMTConfig 与 /api/config/qmt 完全同口径
// （指针字段=本次要改的，nil=保持原值；token 脱敏哨兵/空串保持原值）。
// English: handles POST /api/admin/users/{id}/config/qmt — admin merges an account's QMT live config
// (per-account gateway/token/capital; hot-synced within 5s). Reuses applySetQMTConfig, identical
// validation/semantics to the operator endpoint.
func (s *Server) handleAdminSetQMTConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// §MT 租户作用域护栏：租户 admin 仅可操作本租户成员，平台运营者不限。
	if !s.denyOutOfScope(w, r, id) {
		return
	}
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	var req setQMTConfigReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	s.applySetQMTConfig(w, userIDFor(r), id, req)
}

// purgeAccountDir §FIX-20261028-F18：把 accounts/<uid>/ 挪进备份区（等同"先备份再删"）。
//
// 口径：
//   - uid 必须通过路径校验（与 watchlist.Delete 同族：拒空、拒分隔符、拒 ..）；
//   - 目录不存在 ⇒ "missing"（不是错误：从未产生过纸面账的账号本来就没有）；
//   - 挪到 <cacheDir>/deleted_accounts/<uid>-<时间戳>/ 后回验源目录已不存在 ⇒ "moved"；
//   - cacheDir 未接入（测试/精简装配）⇒ 不挪，返回 "skipped_no_datadir" 并**不**判失败，
//     因为此时根本没有账号目录可清（数据目录都没接）。
//
// 为什么用"挪"而不是 os.RemoveAll：删号不可逆，而"这个账号的钱怎么动过"是审计要回答的问题；
// 挪到备份区既能立刻从活动数据里消失，又留了一条人工可恢复的路。
func (s *Server) purgeAccountDir(uid string) (string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || strings.ContainsAny(uid, `/\`) || strings.Contains(uid, "..") {
		return "rejected_bad_uid", fmt.Errorf("invalid user id for account dir purge")
	}
	if strings.TrimSpace(s.cacheDir) == "" {
		return "skipped_no_datadir", nil
	}
	src := filepath.Join(s.cacheDir, "accounts", uid)
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return "missing", nil
		}
		return "stat_error", err
	}
	dstRoot := filepath.Join(s.cacheDir, "deleted_accounts")
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return "mkdir_error", err
	}
	dst := filepath.Join(dstRoot, uid+"-"+cntime.Now().Format("20060102-150405"))
	if err := os.Rename(src, dst); err != nil {
		return "move_error", err
	}
	// 回验：源目录必须真的不在了（否则"已清理"是假话）
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		return "verify_failed", fmt.Errorf("account dir still present after move: %s", src)
	}
	log.Printf("[admin] 删号私有目录已移入备份区 user=%s dst=%s", uid, dst)
	return "moved", nil
}

// handleAdminGetHithinkKey 处理 GET /api/admin/research/hithink-key：回显 key 是否已配置
// （只回尾 4 位脱敏），config_admin 权限。§PRECALC/研究库主源（2026-11-11 owner 需求）。
func (s *Server) handleAdminGetHithinkKey(w http.ResponseWriter, r *http.Request) {
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	key := s.cfg.GetSchedulerHithinkKey(userIDFor(r))
	tail := ""
	if len(key) >= 4 {
		tail = key[len(key)-4:]
	}
	writeJSON(w, 200, map[string]interface{}{"present": key != "", "tail": tail})
}

// handleAdminSetHithinkKey 处理 POST /api/admin/research/hithink-key：保存 key（写前快照
// + 审计留痕，与其它管理端配置同形态）。空串=清除。researchd 30s tick 重读 config.json 热生效。
func (s *Server) handleAdminSetHithinkKey(w http.ResponseWriter, r *http.Request) {
	if s.cfg == nil {
		writeError(w, 503, "配置未接入")
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	trace := s.snapshotConfigWrite(userIDFor(r), s.operatorID(), "hithink_key")
	if err := s.cfg.SetSchedulerHithinkKey(userIDFor(r), strings.TrimSpace(body.Key)); err != nil {
		log.Printf("[admin] hithink key 保存失败: %v", err)
		writeError(w, 500, "配置保存失败: "+err.Error())
		return
	}
	trace.audit(s)
	log.Printf("[admin] hithink key 已保存（tail=%s）", func() string {
		k := strings.TrimSpace(body.Key)
		if len(k) >= 4 {
			return k[len(k)-4:]
		}
		return k
	}())
	writeJSON(w, 200, map[string]string{"status": "ok"})
}
