// file: internal/auth/box_activation.go
// 文件概述：零输入一次性激活票据（签发/查询/消费/吊销）与测试时钟注入。
// 为什么单独成文件：auth.go 已被代码规模门禁冻结在 2000 行以下，激活票据是独立职责，
// 拆出后保持 auth.go 既有体量；所有导出符号与 Manager 方法语义不变。
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ── §405 FRIEND-BOX-ACTIVATE 一次性激活票据与短期会话 ────────────────────────

// BoxActivation 一次性激活票据记录（落盘只存 sha256 与绑定元数据，不存票据原文）。
// 字段与 JSON 键固定，便于旧 auth.json 兼容与门禁字面锁定。
type BoxActivation struct {
	// 票据唯一 ID（审计/吊销用，不含票据原文）
	TicketID string `json:"ticket_id"`
	// 票据原文的 SHA-256（hex，常量时间比对；绝不落原文）
	TicketSHA256 string `json:"ticket_sha256"`
	// 绑定的账号 ID（来自签发管理员指定的用户）
	UserID string `json:"user_id"`
	// 券商账号的 SHA-256（绑定校验用，避免日志/库中扩散全号）
	AccountSHA256 string `json:"account_sha256"`
	// 券商账号尾 4 位（仅审计）
	AccountTail4 string `json:"account_tail4,omitempty"`
	// 绑定的 overlay IP（逐字比较）
	OverlayIP string `json:"overlay_ip"`
	// 可选实例名（仅元数据/审计）
	InstanceName string `json:"instance_name,omitempty"`
	// 签发时间（Unix 秒）
	CreatedAt int64 `json:"created_at"`
	// 过期时间（Unix 秒，默认 24h、上限 72h）
	ExpiresAt int64 `json:"expires_at"`
	// 签发管理员 ID
	CreatedBy string `json:"created_by,omitempty"`
	// 吊销时间（0=未吊销）
	RevokedAt int64 `json:"revoked_at,omitempty"`
	// 吊销管理员 ID
	RevokedBy string `json:"revoked_by,omitempty"`
	// 使用时间（0=未使用；单次消费后置位）
	UsedAt int64 `json:"used_at,omitempty"`
	// 使用来源 IP（单次消费时记录）
	UsedByIP string `json:"used_by_ip,omitempty"`
}

// 激活票据/会话相关的固定常量与哨兵错误。
const (
	// BoxActivationDefaultTTL 管理员签发缺省有效期 24h。
	BoxActivationDefaultTTL = 24 * time.Hour
	// BoxActivationMaxTTL 管理员签发票据上限 72h（超过即拒绝，不静默截断）。
	BoxActivationMaxTTL = 72 * time.Hour
	// BoxActivationSessionTTL 激活换取的短期会话 TTL（≤10 分钟，仅用于装填自证）。
	BoxActivationSessionTTL = 10 * time.Minute
	// BoxActivationTicketMaxLen 票据原文最大长度（base64url 32B 为 43 字符，留余量）。
	BoxActivationTicketMaxLen = 512
)

var (
	// ErrBoxActivationInvalid 统一表示票据不存在/已用/过期/吊销/绑定不符（不泄露差异）。
	ErrBoxActivationInvalid = errors.New("invalid_or_expired_ticket")
	// ErrBoxActivationNoPerm 票据有效但目标账号无实盘读权限（quant_trade|trading_admin）。
	ErrBoxActivationNoPerm = errors.New("no_live_perm")
	// ErrBoxActivationStore auth.json 读盘失败或状态不可用（fail-closed）。
	ErrBoxActivationStore = errors.New("box_activation_store_unavailable")
	// ErrBoxActivationPersist 激活落盘失败（内存已回滚，票据未消费）。
	ErrBoxActivationPersist = errors.New("box_activation_persist_failed")
	// ErrBoxActivationTTL 签发 TTL 非法（<=0 或 >72h）。
	ErrBoxActivationTTL = errors.New("invalid ttl_sec")
)

// nowTime 返回注入时钟或真实当前时间；激活/令牌校验不直接读宿主机本地时区。
func (m *Manager) nowTime() time.Time {
	if m != nil && m.nowFn != nil {
		return m.nowFn()
	}
	return cntime.Now()
}

// SetNowFunc 设置测试时钟（生产不调，nil 恢复真实时间）。
// English: test-only clock injection; production leaves it nil.
func (m *Manager) SetNowFunc(fn func() time.Time) {
	m.mu.Lock()
	m.nowFn = fn
	m.mu.Unlock()
}

// Now 返回管理器当前时钟（供 HTTP 处理器与票据/会话判定共享同一 fake clock）。
func (m *Manager) Now() time.Time {
	m.mu.RLock()
	fn := m.nowFn
	m.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return cntime.Now()
}

// boxActivationStoreReadyLocked 确认内存库已成功加载；坏档/未初始化一律 fail-closed。
func (m *Manager) boxActivationStoreReadyLocked() error {
	if m.dbLoadErr != nil || m.db == nil {
		return ErrBoxActivationStore
	}
	return nil
}

// BoxActivationAccountHash 计算券商账号的绑定哈希（与 Consume 同口径）。
func BoxActivationAccountHash(account string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(account)))
	return hex.EncodeToString(sum[:])
}

// BoxActivationAccountTail4 返回账号尾 4 位（审计用，不返回全号）。
func BoxActivationAccountTail4(account string) string {
	a := strings.TrimSpace(account)
	if len(a) <= 4 {
		return a
	}
	return a[len(a)-4:]
}

// BoxActivationHashForAudit 返回票据哈希（供审计取前 8 位；不暴露原文）。
func BoxActivationHashForAudit(ticket string) string { return boxActivationTicketHash(ticket) }

// boxActivationTicketHash 计算票据原文的 sha256 hex。
func boxActivationTicketHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

// boxActivationUserAllowedLocked 复用登录口径校验账号启用/未过期/有实盘读权限。
// 返回值：nil=通过；ErrBoxActivationNoPerm=账号正常但缺权限；ErrBoxActivationInvalid=账号不可用。
func boxActivationUserAllowedLocked(u *User, now time.Time) error {
	if u == nil || !u.Enabled || u.expiredAt(now.Unix()) {
		return ErrBoxActivationInvalid
	}
	if !u.HasExplicitPerm(PermQuantTrade) && !u.HasExplicitPerm(PermTradingAdmin) {
		return ErrBoxActivationNoPerm
	}
	return nil
}

// BoxActivationStoreError 暴露激活存储是否可用（Init 读盘失败/未加载时返回错误），
// 供管理签发/吊销路由在调用其它读库方法前先 fail-closed 成 503，避免坏档时 panic。
func (m *Manager) BoxActivationStoreError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.boxActivationStoreReadyLocked()
}

// ValidateBoxActivationUser 只读校验票据绑定账号当前是否可用（不改任何状态）。
func (m *Manager) ValidateBoxActivationUser(userID string, now time.Time) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := m.boxActivationStoreReadyLocked(); err != nil {
		return err
	}
	for i := range m.db.Users {
		if m.db.Users[i].ID == userID {
			return boxActivationUserAllowedLocked(&m.db.Users[i], now)
		}
	}
	return ErrBoxActivationInvalid
}

// LookupBoxActivation 只读查找票据并校验未用/未过期/未吊销（不校验绑定、不消费）。
// 票据不存在/已用/过期/吊销统一返回 ErrBoxActivationInvalid（不泄露差异）。
func (m *Manager) LookupBoxActivation(ticket string, now time.Time) (BoxActivation, error) {
	if ticket == "" || len(ticket) > BoxActivationTicketMaxLen {
		return BoxActivation{}, ErrBoxActivationInvalid
	}
	presented := boxActivationTicketHash(ticket)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := m.boxActivationStoreReadyLocked(); err != nil {
		return BoxActivation{}, err
	}
	for i := range m.db.BoxActivations {
		a := &m.db.BoxActivations[i]
		// 常量时间比对哈希，避免按前缀/时序推测票据。
		if subtle.ConstantTimeCompare([]byte(a.TicketSHA256), []byte(presented)) != 1 {
			continue
		}
		if a.UsedAt != 0 || a.RevokedAt != 0 || now.Unix() > a.ExpiresAt {
			return BoxActivation{}, ErrBoxActivationInvalid
		}
		return *a, nil
	}
	return BoxActivation{}, ErrBoxActivationInvalid
}

// IssueBoxActivation 签发一次性票据：32B 随机→base64url 原文只返回本次；库里只存 sha256。
// ttl 必须 >0 且 ≤72h（越界拒绝，不静默截断）；落盘失败回滚内存追加。
func (m *Manager) IssueBoxActivation(userID, account, overlayIP, instanceName, createdBy string, ttl time.Duration, now time.Time) (ticketID, ticket string, expiresAt int64, err error) {
	if ttl <= 0 || ttl > BoxActivationMaxTTL {
		return "", "", 0, ErrBoxActivationTTL
	}
	userID = strings.TrimSpace(userID)
	account = strings.TrimSpace(account)
	overlayIP = strings.TrimSpace(overlayIP)
	if userID == "" || account == "" || overlayIP == "" {
		return "", "", 0, ErrBoxActivationInvalid
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", "", 0, fmt.Errorf("box activation random: %w", err)
	}
	ticket = base64.RawURLEncoding.EncodeToString(raw)
	idRaw := make([]byte, 16)
	if _, err = rand.Read(idRaw); err != nil {
		return "", "", 0, fmt.Errorf("box activation id random: %w", err)
	}
	ticketID = hex.EncodeToString(idRaw)
	ticketHash := boxActivationTicketHash(ticket)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.boxActivationStoreReadyLocked(); err != nil {
		return "", "", 0, err
	}
	// 只允许给库里存在且可用的账号签票（防止签发指向幽灵账号）。
	var target *User
	for i := range m.db.Users {
		if m.db.Users[i].ID == userID {
			target = &m.db.Users[i]
			break
		}
	}
	if target == nil || !target.Enabled || target.expiredAt(now.Unix()) {
		return "", "", 0, ErrBoxActivationInvalid
	}
	expiresAt = now.Add(ttl).Unix()
	rec := BoxActivation{
		TicketID:      ticketID,
		TicketSHA256:  ticketHash,
		UserID:        userID,
		AccountSHA256: BoxActivationAccountHash(account),
		AccountTail4:  BoxActivationAccountTail4(account),
		OverlayIP:     overlayIP,
		InstanceName:  strings.TrimSpace(instanceName),
		CreatedAt:     now.Unix(),
		ExpiresAt:     expiresAt,
		CreatedBy:     createdBy,
	}
	oldLen := len(m.db.BoxActivations)
	m.db.BoxActivations = append(m.db.BoxActivations, rec)
	if err = m.save(); err != nil {
		// 落盘失败回滚内存，保证响应失败时不留下"幽灵已签票据"。
		m.db.BoxActivations = m.db.BoxActivations[:oldLen]
		return "", "", 0, err
	}
	return ticketID, ticket, expiresAt, nil
}

// RevokeBoxActivation 按 ticket_id 或 user_id 吊销未使用票据；返回被吊销条数。
// 已用票据不改（只能走既有网关钥匙轮换/吊销链）；不存在/已吊销不报错但计数不增。
func (m *Manager) RevokeBoxActivation(ticketID, userID, by string, now time.Time) (int, error) {
	ticketID = strings.TrimSpace(ticketID)
	userID = strings.TrimSpace(userID)
	if ticketID == "" && userID == "" {
		return 0, ErrBoxActivationInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.boxActivationStoreReadyLocked(); err != nil {
		return 0, err
	}
	type snap struct {
		idx int
		old BoxActivation
	}
	var changed []snap
	for i := range m.db.BoxActivations {
		a := &m.db.BoxActivations[i]
		if a.UsedAt != 0 || a.RevokedAt != 0 {
			continue
		}
		// 指定 ticket_id 时只吊销该票（且若同时给了 userID 必须归属一致）；
		// 未指定 ticket_id 时按 userID 吊销该账号全部未用票。
		match := false
		if ticketID != "" {
			match = a.TicketID == ticketID && (userID == "" || a.UserID == userID)
		} else {
			match = a.UserID == userID
		}
		if !match {
			continue
		}
		changed = append(changed, snap{idx: i, old: *a})
		a.RevokedAt = now.Unix()
		a.RevokedBy = by
	}
	if len(changed) == 0 {
		return 0, nil
	}
	if err := m.save(); err != nil {
		for _, s := range changed {
			m.db.BoxActivations[s.idx] = s.old
		}
		return 0, err
	}
	return len(changed), nil
}

// ConsumeBoxActivation 在同一把锁内完成：查表（sha256 常量时间）→ 再校验未用/未过期/未吊销/
// 绑定（账号哈希+overlay IP）→ 账号启用/权限 → 标记 used_at/used_by_ip →
// issueSession(短期 ≤10m) → 一次 save()。并发同票只一个成功；save 失败回滚全部内存改动。
// 返回的用户/票据均为副本，绝不含密码哈希等敏感字段。
func (m *Manager) ConsumeBoxActivation(ticket, account, overlayIP string, now time.Time) (*User, BoxActivation, string, error) {
	if ticket == "" || len(ticket) > BoxActivationTicketMaxLen {
		return nil, BoxActivation{}, "", ErrBoxActivationInvalid
	}
	presented := boxActivationTicketHash(ticket)
	account = strings.TrimSpace(account)
	overlayIP = strings.TrimSpace(overlayIP)
	if account == "" || overlayIP == "" {
		return nil, BoxActivation{}, "", ErrBoxActivationInvalid
	}
	accountHash := BoxActivationAccountHash(account)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.boxActivationStoreReadyLocked(); err != nil {
		return nil, BoxActivation{}, "", err
	}
	idx := -1
	for i := range m.db.BoxActivations {
		a := &m.db.BoxActivations[i]
		if subtle.ConstantTimeCompare([]byte(a.TicketSHA256), []byte(presented)) == 1 {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, BoxActivation{}, "", ErrBoxActivationInvalid
	}
	rec := &m.db.BoxActivations[idx]
	if rec.UsedAt != 0 || rec.RevokedAt != 0 || now.Unix() > rec.ExpiresAt {
		return nil, BoxActivation{}, "", ErrBoxActivationInvalid
	}
	if subtle.ConstantTimeCompare([]byte(rec.AccountSHA256), []byte(accountHash)) != 1 ||
		rec.OverlayIP != overlayIP {
		return nil, BoxActivation{}, "", ErrBoxActivationInvalid
	}
	var target *User
	for i := range m.db.Users {
		if m.db.Users[i].ID == rec.UserID {
			target = &m.db.Users[i]
			break
		}
	}
	if err := boxActivationUserAllowedLocked(target, now); err != nil {
		return nil, BoxActivation{}, "", err
	}
	// 记录回滚快照：用户会话/兼容槽位 + 票据消费字段。
	oldUsedAt, oldUsedByIP := rec.UsedAt, rec.UsedByIP
	oldToken, oldTokenExp := target.Token, target.TokenExp
	oldSessions := append([]Session(nil), target.Sessions...)
	rawSession, err := issueSessionAt(target, BoxActivationSessionTTL, now)
	if err != nil {
		return nil, BoxActivation{}, "", err
	}
	rec.UsedAt = now.Unix()
	rec.UsedByIP = overlayIP
	if err := m.save(); err != nil {
		rec.UsedAt, rec.UsedByIP = oldUsedAt, oldUsedByIP
		target.Token, target.TokenExp = oldToken, oldTokenExp
		target.Sessions = oldSessions
		return nil, BoxActivation{}, "", ErrBoxActivationPersist
	}
	// 副本用户剥离密码哈希与令牌哈希（调用方只需要 id/username/perms）。
	pu := target.PublicUser()
	return &pu, *rec, rawSession, nil
}
