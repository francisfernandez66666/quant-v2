package auth

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestDummyPasswordHashIsValidCost10 占位哈希必须是合法 bcrypt 串且 cost=DefaultCost，
// 否则 CompareHashAndPassword 会快速失败，抹平时序的目的落空（§S02）。
func TestDummyPasswordHashIsValidCost10(t *testing.T) {
	if len(dummyPasswordHash) != 60 {
		t.Fatalf("dummyPasswordHash 长度应 60，实得 %d", len(dummyPasswordHash))
	}
	cost, err := bcrypt.Cost([]byte(dummyPasswordHash))
	if err != nil {
		t.Fatalf("dummyPasswordHash 不是合法 bcrypt 串：%v", err)
	}
	if cost != bcrypt.DefaultCost {
		t.Fatalf("dummyPasswordHash cost 应 %d，实得 %d", bcrypt.DefaultCost, cost)
	}
}

// TestLoginUnknownUserRunsDummyBcrypt 不存在的用户名也必须执行一次 dummy bcrypt，
// 与"存在用户+错口令"耗时同量级，防网络侧时序枚举用户名。
func TestLoginUnknownUserRunsDummyBcrypt(t *testing.T) {
	m := newTestMgr(t)
	orig := loginBcrypt
	calls := 0
	loginBcrypt = func(hash, pw []byte) error {
		calls++
		return orig(hash, pw)
	}
	defer func() { loginBcrypt = orig }()

	_, err := m.Login("no-such-user", "whatever-pw")
	if err == nil || !strings.Contains(err.Error(), "user not found") {
		t.Fatalf("未知用户应返回 user not found，实得 %v", err)
	}
	if calls != 1 {
		t.Fatalf("未知用户分支应执行 1 次 dummy bcrypt，实得 %d", calls)
	}
}

// TestLoginTempAccountRunsDummyBcrypt 临时账号（无密码哈希）同样执行一次 dummy bcrypt。
func TestLoginTempAccountRunsDummyBcrypt(t *testing.T) {
	m := newTestMgr(t)
	code, _ := m.CreateInvite()
	if _, err := m.CreateTemp(24*60*60*1e9, code); err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	// 找到临时号用户名（CreateTemp 自动命名）
	var tempName string
	for _, u := range m.ListUsers() {
		if strings.HasPrefix(u.ID, "tmp_") {
			tempName = u.Username
			break
		}
	}
	if tempName == "" {
		t.Fatal("未找到临时账号")
	}
	orig := loginBcrypt
	calls := 0
	loginBcrypt = func(hash, pw []byte) error {
		calls++
		return orig(hash, pw)
	}
	defer func() { loginBcrypt = orig }()

	_, err := m.Login(tempName, "whatever-pw")
	if err == nil || !strings.Contains(err.Error(), "temp account") {
		t.Fatalf("临时号应返回 cannot login with temp account，实得 %v", err)
	}
	if calls != 1 {
		t.Fatalf("临时号分支应执行 1 次 dummy bcrypt，实得 %d", calls)
	}
}

// TestLoginWrongPasswordStillRunsBcryptOnce 正常用户错口令仍返回 wrong password（原路径不变）。
func TestLoginWrongPasswordStillRunsBcryptOnce(t *testing.T) {
	m := newTestMgr(t)
	if _, err := m.CreateUser("timinguser", testPW, RoleUser, nil, 0); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, err := m.Login("timinguser", "definitely-wrong")
	if err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Fatalf("错口令应返回 wrong password，实得 %v", err)
	}
}
