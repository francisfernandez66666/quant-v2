package auth

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrWeakPassword 是密码策略拒绝的哨兵错误；上层（server handler）用
// errors.Is(err, auth.ErrWeakPassword) 把弱口令映射为 400，而不是 409/500。
var ErrWeakPassword = errors.New("密码不符合要求")

const (
	// minPasswordRunes 口令最少字符数（按 Unicode 码点计，8 个汉字也算 8 位）。
	minPasswordRunes = 8
	// maxPasswordBytes bcrypt 只使用前 72 字节，超出部分静默忽略，必须显式拒绝。
	maxPasswordBytes = 72
)

// ValidatePassword 统一密码策略（§S01-20261220）：
//   - 非空、非全空白；
//   - 至少 8 个字符（按 rune 计）；
//   - UTF-8 字节数 ≤ 72（bcrypt 上限）。
//
// 为什么只做这三条而不做强制复杂度：本工具是朋友间小范围自用，强复杂度会误伤
// 好记的长口令；按 D5 拍板取「8 字符 + ≤72 字节 + 非空白」。
// 只用于"设置/创建/重置口令"路径；Login 不调用（存量短口令账号登录行为不变）。
func ValidatePassword(password string) error {
	if password == "" {
		return fmt.Errorf("%w：密码不能为空", ErrWeakPassword)
	}
	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("%w：密码不能全为空白", ErrWeakPassword)
	}
	if utf8.RuneCountInString(password) < minPasswordRunes {
		return fmt.Errorf("%w：至少 8 位", ErrWeakPassword)
	}
	if len(password) > maxPasswordBytes {
		return fmt.Errorf("%w：长度不得超过 72 字节", ErrWeakPassword)
	}
	return nil
}

// validatePassword 是包内旧名别名，供 auth.go 四处调用点共用同一实现。
func validatePassword(password string) error { return ValidatePassword(password) }
