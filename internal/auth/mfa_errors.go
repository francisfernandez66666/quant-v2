package auth

import "errors"

// §EVAL07-20261220 MFA/TOTP 哨兵错误：HTTP 层据此映射 mfa_required / mfa_invalid 等分码，
// 不把内部细节（密钥文件/密文）暴露给客户端。
var (
	ErrMFANotInitialized = errors.New("mfa config not initialized")
	ErrMFARequired       = errors.New("mfa required")
	ErrMFAInvalidCode    = errors.New("mfa invalid code")
	ErrMFANotEnrolled    = errors.New("mfa required but not enrolled")
	ErrMFAAlreadyEnabled = errors.New("mfa already enabled")
	ErrMFAPendingMissing = errors.New("mfa enrollment not started")
	ErrMFANotEnabled     = errors.New("mfa not enabled")
	ErrMFAUserNotFound   = errors.New("user not found")
	errMFANotInitialized = ErrMFANotInitialized // 兼容旧引用
	errMFANotImplemented = errors.New("mfa/totp not implemented; keep mfa_enabled=false")
)
