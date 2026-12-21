package auth

import "errors"

var (
	errMFANotInitialized = errors.New("mfa config not initialized")
	errMFANotImplemented = errors.New("mfa/totp not implemented; keep mfa_enabled=false")
)
