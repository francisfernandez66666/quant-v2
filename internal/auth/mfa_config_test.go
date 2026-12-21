package auth

import (
	"strings"
	"testing"
)

// §EVAL07：mfa_enabled 是真实配置键且默认 false；未实装 TOTP 前拒绝打开。
func TestMFAConfigDefaultOff(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if m.MFAEnabled() {
		t.Fatal("mfa_enabled must default to false")
	}
	if _, err := m.SetupInitialAdmin("admin", "GoodPass!2026"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetMFAEnabled(true); err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("enabling unimplemented MFA must fail closed, got %v", err)
	}
	if m.MFAEnabled() {
		t.Fatal("mfa_enabled must stay false after rejected enable")
	}
	if err := m.SetMFAEnabled(false); err != nil {
		t.Fatal(err)
	}
	// 重新加载：旧库缺 mfa_enabled 键时仍为 false。
	m2 := NewManager(dir)
	if err := m2.Init(); err != nil {
		t.Fatal(err)
	}
	if m2.MFAEnabled() {
		t.Fatal("reloaded mfa_enabled must remain false")
	}
}
