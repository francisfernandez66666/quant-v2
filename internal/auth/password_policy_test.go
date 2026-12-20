package auth

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestValidatePasswordPolicy 表驱动锁 §S01 密码三底线：非空/非全空白、≥8 字符（rune）、≤72 字节。
func TestValidatePasswordPolicy(t *testing.T) {
	cases := []struct {
		name string
		pw   string
		weak bool
	}{
		{"empty", "", true},
		{"blank", "        ", true},
		{"tabs_newlines", "\t\n\r ", true},
		{"7_chars", "1234567", true},
		{"8_chars", "12345678", false},
		{"72_bytes", strings.Repeat("a", 72), false},
		{"73_bytes", strings.Repeat("a", 73), true},
		{"8_chinese_runes", "八个汉字密码够位", false},
		{"7_chinese_runes", "七个汉字密码位", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePassword(tc.pw)
			if tc.weak {
				if !errors.Is(err, ErrWeakPassword) {
					t.Fatalf("弱口令 %q 应返回 ErrWeakPassword，实得 %v", tc.pw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("合规口令 %q 不应被拒：%v", tc.pw, err)
			}
		})
	}
}

// TestRegisterWeakPasswordDoesNotConsumeInvite 弱口令注册必须在烧邀请码之前被拒：
// 同一个邀请码换合规口令必须还能注册成功（顺序锁 §371）。
func TestRegisterWeakPasswordDoesNotConsumeInvite(t *testing.T) {
	m := newTestMgr(t)
	code, err := m.CreateInvite()
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	if _, err := m.Register("weakreg", "1234567", code); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("弱口令注册应 ErrWeakPassword，实得 %v", err)
	}
	if _, err := m.Register("weakreg", testPW, code); err != nil {
		t.Fatalf("强口令复用同一邀请码应成功（邀请码不得被弱口令烧掉）：%v", err)
	}
}

// TestSetupInitialAdminWeakPasswordRejected 空库弱口令初始化拒绝且不写 initialized；
// 已初始化后再传弱口令优先返回 already initialized（不因校验顺序变化被探成 400）。
func TestSetupInitialAdminWeakPasswordRejected(t *testing.T) {
	m := newTestMgr(t)
	if _, err := m.SetupInitialAdmin("root", "1234567"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("空库弱口令应 ErrWeakPassword，实得 %v", err)
	}
	if m.IsInitialized() {
		t.Fatal("弱口令初始化失败不应写 initialized")
	}
	if _, err := m.SetupInitialAdmin("root", testPW); err != nil {
		t.Fatalf("合规口令首次初始化应成功：%v", err)
	}
	if _, err := m.SetupInitialAdmin("root2", "1234567"); err == nil || !strings.Contains(err.Error(), "already initialized") {
		t.Fatalf("已初始化后弱口令应返回 already initialized，实得 %v", err)
	}
}

// TestChangePasswordWeakRejectedKeepsOld 弱口令改密拒绝后旧口令仍可登录、现有会话不被吊销。
func TestChangePasswordWeakRejectedKeepsOld(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("chg", testPW, RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := m.ChangePassword(u.ID, "1234567"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("弱口令改密应 ErrWeakPassword，实得 %v", err)
	}
	if _, err := m.Login("chg", testPW); err != nil {
		t.Fatalf("旧口令应仍可登录：%v", err)
	}
	m.mu.RLock()
	sessCount := 0
	for i := range m.db.Users {
		if m.db.Users[i].ID == u.ID {
			sessCount = len(m.db.Users[i].Sessions)
		}
	}
	m.mu.RUnlock()
	if sessCount == 0 {
		t.Fatalf("弱口令改密拒绝后现有会话不得被吊销：sessions=%d", sessCount)
	}
}

// TestCreateUserInTenantWeakRejected 弱口令开户拒绝且用户数不变、租户配额不被消耗。
func TestCreateUserInTenantWeakRejected(t *testing.T) {
	m := newTestMgr(t)
	tt, err := m.CreateTenant("弱口令租户", TenantQuota{MaxUsers: 1})
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	before := len(m.ListUsers())
	if _, err := m.CreateUserInTenant(tt.ID, "weakuser", "123", RoleUser, nil, 0); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("弱口令开户应 ErrWeakPassword，实得 %v", err)
	}
	if got := len(m.ListUsers()); got != before {
		t.Fatalf("弱口令开户不应创建用户：before=%d after=%d", before, got)
	}
	// 配额未被消耗：合规口令仍能在 MaxUsers=1 的租户内建号。
	if _, err := m.CreateUserInTenant(tt.ID, "weakuser", testPW, RoleUser, nil, 0); err != nil {
		t.Fatalf("弱口令不应消耗租户配额：%v", err)
	}
}

// TestLoginAllowsLegacyShortPassword Login 不走密码策略：存量短口令账号必须仍能登录。
func TestLoginAllowsLegacyShortPassword(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("legacy", testPW, RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("old"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	if err := m.updateUser(u.ID, func(x *User) error {
		x.PasswordHash = string(hash)
		return nil
	}); err != nil {
		t.Fatalf("updateUser: %v", err)
	}
	if _, err := m.Login("legacy", "old"); err != nil {
		t.Fatalf("存量短口令账号应仍可登录：%v", err)
	}
}
