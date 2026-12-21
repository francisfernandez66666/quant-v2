package auth

// mfa_config.go — §EVAL07-20261220 MFA/TOTP 配置键（默认关闭）。
//
// 设计边界：本轮不实装 TOTP 校验流程，只提供真实持久化开关 `mfa_enabled`，
// 缺省 false（老库无该键时读取为 false，逐字节保持现有登录行为）。若被显式打开而
// TOTP 尚未实装，Login 必须 fail-closed（拒绝登录并给出明确错误），避免"以为开了 MFA
// 实际没开"的假安全。TOTP 种子/恢复码绝不写入 auth.json 明文或日志。

// MFAEnabled 返回是否启用 MFA（缺省 false）。
func (m *Manager) MFAEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db != nil && m.db.MFAEnabled
}

// SetMFAEnabled 设置 MFA 开关并原子落盘。TOTP 实装前只允许关闭（false）。
func (m *Manager) SetMFAEnabled(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return errMFANotInitialized
	}
	if enabled {
		return errMFANotImplemented
	}
	m.db.MFAEnabled = enabled
	return m.save()
}
