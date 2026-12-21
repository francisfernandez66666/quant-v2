package auth

import (
	"crypto/subtle"

	"quant-trading-v2/internal/cntime"
)

// mfa.go — §EVAL07-20261220 TOTP/MFA 账号级生命周期与校验。
//
// 状态机：
//   - BeginTOTPEnrollment  : 生成种子，加密后写入 mfa_pending_secret_enc（不启用登录 MFA）；
//   - ConfirmTOTPEnrollment: 校验待确认种子的动态码，转正为 mfa_secret_enc + mfa_enabled=true，
//     并一次性返回 8 枚恢复码（auth.json 只落恢复码 SHA-256 哈希）；
//   - DisableTOTP          : 校验有效 TOTP 或恢复码后清空全部 MFA 状态；
//   - VerifyTOTP / VerifyTOTPOrRecovery: 账号已启用时校验动态码/恢复码；
//   - LoginWithTOTP        : 口令校验之后再校验第二因子，通过才签发会话。
//
// 重放保护：每个用户记录 mfa_last_step（成功使用过的最大 30s 步长），同一/更早步长
// 的动态码一律拒绝；恢复码命中即从哈希表删除（一次性）。
//
// English: per-user TOTP enrollment/confirm/disable, replay-protected verification, and
// one-time hashed recovery codes. Secrets are encrypted at rest (mfa_crypto.go).
type MFAStatusInfo struct {
	Enabled                bool
	Pending                bool
	RecoveryCodesRemaining int
}

// MFAStatus 返回指定用户的 MFA 状态（不泄露密文/哈希）。
func (m *Manager) MFAStatus(userID string) (MFAStatusInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return MFAStatusInfo{}, ErrMFANotInitialized
	}
	for i := range m.db.Users {
		u := &m.db.Users[i]
		if u.ID == userID {
			return MFAStatusInfo{
				Enabled:                u.MFAEnabled,
				Pending:                u.MFAPendingSecretEnc != "",
				RecoveryCodesRemaining: len(u.MFARecoveryHashes),
			}, nil
		}
	}
	return MFAStatusInfo{}, ErrMFAUserNotFound
}

// findUserLocked 按用户 ID 定位（调用方须持锁）。
func (m *Manager) findUserLocked(userID string) *User {
	if m.db == nil {
		return nil
	}
	for i := range m.db.Users {
		if m.db.Users[i].ID == userID {
			return &m.db.Users[i]
		}
	}
	return nil
}

// BeginTOTPEnrollment 开始 TOTP 绑定：生成新种子并加密写入待确认槽位。
// 返回明文种子与 otpauth URI（仅本次响应可见，绝不落盘/写日志）。
func (m *Manager) BeginTOTPEnrollment(userID string) (secret string, otpauthURI string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return "", "", ErrMFANotInitialized
	}
	u := m.findUserLocked(userID)
	if u == nil {
		return "", "", ErrMFAUserNotFound
	}
	if u.MFAEnabled {
		return "", "", ErrMFAAlreadyEnabled
	}
	secret, err = GenerateTOTPSecret()
	if err != nil {
		return "", "", err
	}
	enc, err := m.encryptSecretLocked(secret, u.ID)
	if err != nil {
		return "", "", err
	}
	u.MFAPendingSecretEnc = enc
	if err := m.save(); err != nil {
		return "", "", err
	}
	return secret, BuildOTPAuthURI(u.Username, secret), nil
}

// ConfirmTOTPEnrollment 用待确认种子校验动态码；通过后启用 MFA 并一次性返回恢复码。
func (m *Manager) ConfirmTOTPEnrollment(userID, code string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return nil, ErrMFANotInitialized
	}
	u := m.findUserLocked(userID)
	if u == nil {
		return nil, ErrMFAUserNotFound
	}
	if u.MFAEnabled {
		return nil, ErrMFAAlreadyEnabled
	}
	if u.MFAPendingSecretEnc == "" {
		return nil, ErrMFAPendingMissing
	}
	secret, err := m.decryptSecretLocked(u.MFAPendingSecretEnc, u.ID)
	if err != nil {
		return nil, ErrMFAInvalidCode
	}
	_, ok := VerifyTOTPCode(secret, code, cntime.Now())
	if !ok {
		return nil, ErrMFAInvalidCode
	}
	codes, hashes, err := generateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	u.MFASecretEnc = u.MFAPendingSecretEnc
	u.MFAPendingSecretEnc = ""
	u.MFAEnabled = true
	u.MFARecoveryHashes = hashes
	u.MFALastStep = 0
	if err := m.save(); err != nil {
		return nil, err
	}
	return codes, nil
}

// DisableTOTP 停用 MFA：必须提供当前有效 TOTP 或未使用的恢复码。
func (m *Manager) DisableTOTP(userID, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return ErrMFANotInitialized
	}
	u := m.findUserLocked(userID)
	if u == nil {
		return ErrMFAUserNotFound
	}
	if !u.MFAEnabled || u.MFASecretEnc == "" {
		return ErrMFANotEnabled
	}
	if code == "" {
		return ErrMFAInvalidCode
	}
	if err := m.verifyTOTPOrRecoveryLocked(u, code); err != nil {
		return ErrMFAInvalidCode
	}
	u.MFAEnabled = false
	u.MFASecretEnc = ""
	u.MFAPendingSecretEnc = ""
	u.MFARecoveryHashes = nil
	u.MFALastStep = 0
	return m.save()
}

// VerifyTOTP 校验指定用户当前 TOTP（含重放保护）；成功推进 mfa_last_step。
func (m *Manager) VerifyTOTP(userID, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return ErrMFANotInitialized
	}
	u := m.findUserLocked(userID)
	if u == nil {
		return ErrMFAUserNotFound
	}
	if !u.MFAEnabled || u.MFASecretEnc == "" {
		return ErrMFANotEnabled
	}
	if !m.verifyTOTPLocked(u, code) {
		return ErrMFAInvalidCode
	}
	return m.save()
}

// VerifyTOTPOrRecovery 校验 TOTP 或一次性恢复码（恢复码命中即消费）。
func (m *Manager) VerifyTOTPOrRecovery(userID, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return ErrMFANotInitialized
	}
	u := m.findUserLocked(userID)
	if u == nil {
		return ErrMFAUserNotFound
	}
	if !u.MFAEnabled || u.MFASecretEnc == "" {
		return ErrMFANotEnabled
	}
	if code == "" {
		return ErrMFAInvalidCode
	}
	if err := m.verifyTOTPOrRecoveryLocked(u, code); err != nil {
		return ErrMFAInvalidCode
	}
	return m.save()
}

// verifyTOTPLocked 校验 TOTP 并检查步长严格递增（重放拒绝）；调用方须持写锁。
func (m *Manager) verifyTOTPLocked(u *User, code string) bool {
	if u == nil || u.MFASecretEnc == "" {
		return false
	}
	secret, err := m.decryptSecretLocked(u.MFASecretEnc, u.ID)
	if err != nil {
		return false
	}
	step, ok := VerifyTOTPCode(secret, code, cntime.Now())
	if !ok {
		return false
	}
	if step <= u.MFALastStep {
		return false
	}
	u.MFALastStep = step
	return true
}

// consumeRecoveryLocked 在恢复码哈希表中做常量时间匹配；命中即删除（一次性）。
func consumeRecoveryLocked(u *User, code string) bool {
	if u == nil || len(u.MFARecoveryHashes) == 0 {
		return false
	}
	norm := normalizeRecoveryCode(code)
	if norm == "" {
		return false
	}
	want := hashRecoveryCode(norm)
	matched := -1
	for i, h := range u.MFARecoveryHashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 && matched < 0 {
			matched = i
		}
	}
	if matched < 0 {
		return false
	}
	u.MFARecoveryHashes = append(u.MFARecoveryHashes[:matched], u.MFARecoveryHashes[matched+1:]...)
	return true
}

// verifyTOTPOrRecoveryLocked 先试 TOTP，再试恢复码；任一命中即成功且已更新用户状态。
func (m *Manager) verifyTOTPOrRecoveryLocked(u *User, code string) error {
	if m.verifyTOTPLocked(u, code) {
		return nil
	}
	if consumeRecoveryLocked(u, code) {
		return nil
	}
	return ErrMFAInvalidCode
}
