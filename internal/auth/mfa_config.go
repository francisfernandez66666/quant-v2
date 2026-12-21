package auth

// mfa_config.go — §EVAL07-20261220 MFA/TOTP 配置键（默认关闭）。
//
// 全局策略开关 `mfa_enabled`（auth.DB.MFAEnabled）缺省 false：
//   - false：老库/未绑定账号登录行为逐字节不变；仅自行完成 TOTP 绑定的账号登录要求第二因子；
//   - true ：全局强制 MFA，未绑定账号一律 fail-closed（ErrMFANotEnrolled），绝不放行。
//
// 账号级 TOTP 状态在 User 字段中（mfa_enabled / 加密种子 / 恢复码哈希，全部 omitempty）。
// 种子/恢复码明文绝不写入 auth.json 或日志。

// MFAEnabled 返回全局 MFA 强制策略是否开启（缺省 false）。
func (m *Manager) MFAEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db != nil && m.db.MFAEnabled
}

// SetMFAEnabled 设置全局 MFA 强制策略并原子落盘（默认 false，可开可关）。
func (m *Manager) SetMFAEnabled(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return ErrMFANotInitialized
	}
	m.db.MFAEnabled = enabled
	return m.save()
}
