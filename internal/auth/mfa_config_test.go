package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// §EVAL07：mfa_enabled 全局策略键真实可读写且默认 false；
// 默认库/用户记录不写出 mfa 键（omitempty 兼容旧库），未绑定账号登录行为不变。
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
	// 默认不写 mfa_enabled 键（omitempty）且未创建 mfa.key。
	raw, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mfa_enabled") || strings.Contains(string(raw), "mfa_secret") {
		t.Fatalf("default auth.json must not contain mfa keys: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(dir, "mfa.key")); !os.IsNotExist(err) {
		t.Fatalf("mfa.key must not be created before enrollment, err=%v", err)
	}
	// 全局策略开/关均可真实持久化。
	if err := m.SetMFAEnabled(true); err != nil {
		t.Fatal(err)
	}
	if !m.MFAEnabled() {
		t.Fatal("mfa_enabled should be true after SetMFAEnabled(true)")
	}
	m2 := NewManager(dir)
	if err := m2.Init(); err != nil {
		t.Fatal(err)
	}
	if !m2.MFAEnabled() {
		t.Fatal("reloaded mfa_enabled should remain true")
	}
	if err := m.SetMFAEnabled(false); err != nil {
		t.Fatal(err)
	}
	m3 := NewManager(dir)
	if err := m3.Init(); err != nil {
		t.Fatal(err)
	}
	if m3.MFAEnabled() {
		t.Fatal("reloaded mfa_enabled should remain false")
	}
}
