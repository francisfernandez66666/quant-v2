package auth

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// RFC 6238 / RFC 4226 SHA-1 测试向量（种子 ASCII "12345678901234567890"，8 位）。
func TestTOTPRFC6238Vectors(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // base32("12345678901234567890")
	// 解码测试种子必须严格还原 RFC 6238 规定的 ASCII 20 字节原始密钥。
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	if string(key) != "12345678901234567890" {
		t.Fatalf("decoded key = %q", key)
	}
	cases := []struct {
		unix int64
		code string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
		{20000000000, "65353130"},
	}
	for _, c := range cases {
		step := c.unix / 30
		if got := hotpSHA1(key, uint64(step), 8); got != c.code {
			t.Fatalf("t=%d got %s want %s", c.unix, got, c.code)
		}
	}
}

// 随机种子长度需为 20 字节 Base32 无填充；当前码与 ±1 步应接受，±2 步必须拒绝。
func TestTOTPGenerateAndVerifySkew(t *testing.T) {
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) != 32 || strings.Contains(secret, "=") {
		t.Fatalf("secret must be 20-byte base32 no padding, got %q", secret)
	}
	at := time.Unix(1700000000, 0)
	step := at.Unix() / 30
	cur, err := TOTPCodeAt(secret, at)
	if err != nil || len(cur) != 6 {
		t.Fatalf("TOTPCodeAt cur=%q err=%v", cur, err)
	}
	if s, ok := VerifyTOTPCode(secret, cur, at); !ok || s != step {
		t.Fatalf("current code should verify step=%d got step=%d ok=%v", step, s, ok)
	}
	prev, _ := totpCodeAtStep(secret, step-1)
	if _, ok := VerifyTOTPCode(secret, prev, at); !ok {
		t.Fatal("previous step should be accepted within ±1 skew")
	}
	next, _ := totpCodeAtStep(secret, step+1)
	if _, ok := VerifyTOTPCode(secret, next, at); !ok {
		t.Fatal("next step should be accepted within ±1 skew")
	}
	far, _ := totpCodeAtStep(secret, step+2)
	if _, ok := VerifyTOTPCode(secret, far, at); ok {
		t.Fatal("step+2 must be rejected (outside ±1 skew)")
	}
	farPrev, _ := totpCodeAtStep(secret, step-2)
	if _, ok := VerifyTOTPCode(secret, farPrev, at); ok {
		t.Fatal("step-2 must be rejected")
	}
	// 错误格式/长度/非数字一律拒绝。
	for _, bad := range []string{"", "12345", "1234567", "abcdef", "12 34 56"} {
		if _, ok := VerifyTOTPCode(secret, bad, at); ok {
			t.Fatalf("bad code %q must be rejected", bad)
		}
	}
	// otpauth URI 格式
	uri := BuildOTPAuthURI("alice", secret)
	if !strings.HasPrefix(uri, "otpauth://totp/Quant:alice?secret="+secret+"&issuer=Quant") {
		t.Fatalf("unexpected otpauth uri: %s", uri)
	}
}

// TestMFAEnrollmentEncryptedAtRest：录入→确认→恢复码只返回一次，auth.json 无明文。
func TestMFAEnrollmentEncryptedAtRest(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	u, err := m.CreateUser("mfa_user", "GoodPass!2026", RoleUser, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := m.MFAStatus(u.ID); err != nil || st.Enabled || st.Pending {
		t.Fatalf("initial status = %+v err=%v", st, err)
	}
	secret, uri, err := m.BeginTOTPEnrollment(u.ID)
	if err != nil {
		t.Fatalf("BeginTOTPEnrollment: %v", err)
	}
	if !strings.Contains(uri, secret) || !strings.Contains(uri, "otpauth://totp/Quant:mfa_user") {
		t.Fatalf("bad uri=%s", uri)
	}
	if st, _ := m.MFAStatus(u.ID); st.Enabled || !st.Pending {
		t.Fatalf("after begin status=%+v", st)
	}
	// 密钥文件已创建且权限 0600；auth.json 无种子明文。
	keyInfo, err := os.Stat(filepath.Join(dir, "mfa.key"))
	if err != nil {
		t.Fatalf("mfa.key missing: %v", err)
	}
	if runtime.GOOS != "windows" && keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("mfa.key perm = %o want 600", keyInfo.Mode().Perm())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "auth.json"))
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("auth.json must not contain plaintext TOTP secret")
	}
	// 未确认时登录仍不需要 MFA；确认用错误码失败。
	if _, err := m.Login("mfa_user", "GoodPass!2026"); err != nil {
		t.Fatalf("login before confirm should not require MFA: %v", err)
	}
	badCode := "000000"
	if c, _ := TOTPCodeAt(secret, time.Now()); c == badCode {
		badCode = "111111"
	}
	if _, err := m.ConfirmTOTPEnrollment(u.ID, badCode); err != ErrMFAInvalidCode {
		t.Fatalf("confirm bad code err=%v", err)
	}
	cur, _ := TOTPCodeAt(secret, time.Now())
	recovery, err := m.ConfirmTOTPEnrollment(u.ID, cur)
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}
	if len(recovery) != recoveryCodeCount {
		t.Fatalf("recovery codes = %d want %d", len(recovery), recoveryCodeCount)
	}
	st, _ := m.MFAStatus(u.ID)
	if !st.Enabled || st.Pending || st.RecoveryCodesRemaining != recoveryCodeCount {
		t.Fatalf("after confirm status=%+v", st)
	}
	// auth.json 无种子明文、无恢复码明文、无哈希泄露到公开视图。
	raw, _ = os.ReadFile(filepath.Join(dir, "auth.json"))
	text := string(raw)
	if strings.Contains(text, secret) {
		t.Fatal("auth.json leaked plaintext TOTP secret")
	}
	for _, rc := range recovery {
		if strings.Contains(text, rc) {
			t.Fatalf("auth.json leaked plaintext recovery code")
		}
		if strings.Contains(text, normalizeRecoveryCode(rc)) {
			t.Fatalf("auth.json leaked normalized recovery code")
		}
	}
	var diskDB DB
	if err := json.Unmarshal(raw, &diskDB); err != nil {
		t.Fatal(err)
	}
	for _, du := range diskDB.Users {
		if du.ID != u.ID {
			continue
		}
		if du.MFASecretEnc == "" || !strings.HasPrefix(du.MFASecretEnc, "v1:") {
			t.Fatalf("secret must be encrypted v1 ciphertext, got %q", du.MFASecretEnc)
		}
		if du.MFAPendingSecretEnc != "" {
			t.Fatal("pending secret should be cleared after confirm")
		}
		if len(du.MFARecoveryHashes) != recoveryCodeCount {
			t.Fatalf("recovery hashes=%d", len(du.MFARecoveryHashes))
		}
		for _, h := range du.MFARecoveryHashes {
			if len(h) != 64 {
				t.Fatalf("recovery hash not sha256 hex: %q", h)
			}
		}
	}
	// 公开视图不含 MFA 密文/恢复码哈希。
	pub := m.UserByID(u.ID)
	if pub == nil || !pub.MFAEnabled || pub.MFASecretEnc != "" || pub.MFAPendingSecretEnc != "" || len(pub.MFARecoveryHashes) != 0 {
		t.Fatalf("public view leaked MFA secrets: %+v", pub)
	}
	b, _ := json.Marshal(pub)
	if strings.Contains(string(b), "mfa_secret") || strings.Contains(string(b), "mfa_recovery") {
		t.Fatalf("public JSON leaked MFA secret fields: %s", b)
	}
}

// TestMFALoginFlows：无码/错码/有效码/重放/恢复码/停用。
func TestMFALoginFlows(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("mfalogin", "GoodPass!2026", RoleUser, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// MFA 关闭时 Login/LoginWithTOTP 行为一致且不需要 code。
	if lu, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", ""); err != nil || lu.Token == "" {
		t.Fatalf("login without MFA should succeed: %v", err)
	}
	secret, _, err := m.BeginTOTPEnrollment(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := TOTPCodeAt(secret, time.Now())
	recovery, err := m.ConfirmTOTPEnrollment(u.ID, cur)
	if err != nil {
		t.Fatal(err)
	}

	// 错口令仍然 generic "wrong password"（不得因 MFA 暴露状态）。
	if _, err := m.Login("mfalogin", "badpass"); err == nil || err.Error() != "wrong password" {
		t.Fatalf("wrong password err=%v", err)
	}
	if _, err := m.LoginWithTOTP("mfalogin", "badpass", cur); err == nil || err.Error() != "wrong password" {
		t.Fatalf("wrong password with code err=%v", err)
	}
	// 正确口令无码 → ErrMFARequired 且不签发新会话。
	if _, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", ""); err != ErrMFARequired {
		t.Fatalf("missing code err=%v want ErrMFARequired", err)
	}
	if _, err := m.Login("mfalogin", "GoodPass!2026"); err != ErrMFARequired {
		t.Fatalf("Login with MFA err=%v want ErrMFARequired", err)
	}
	m.mu.RLock()
	var sessionsBefore int
	for _, x := range m.db.Users {
		if x.ID == u.ID {
			sessionsBefore = len(x.Sessions)
		}
	}
	m.mu.RUnlock()
	// 错码
	if _, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", "000000"); err != ErrMFAInvalidCode {
		t.Fatalf("bad code err=%v", err)
	}
	// 有效当前码（confirm 不推进 lastStep）→ 成功
	cur, _ = TOTPCodeAt(secret, time.Now())
	lu, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", cur)
	if err != nil || lu.Token == "" {
		t.Fatalf("valid code login failed: %v", err)
	}
	if m.ValidateToken(lu.Token) == nil {
		t.Fatal("new token should validate")
	}
	// 同一码重放必须拒绝
	if _, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", cur); err != ErrMFAInvalidCode {
		t.Fatalf("replayed code err=%v want ErrMFAInvalidCode", err)
	}
	// 恢复码登录（容忍小写/去连字符）成功一次，再用同码失败。
	rcInput := strings.ToLower(strings.ReplaceAll(recovery[0], "-", " "))
	luRec, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", rcInput)
	if err != nil || luRec.Token == "" {
		t.Fatalf("recovery code login failed: %v", err)
	}
	st, _ := m.MFAStatus(u.ID)
	if st.RecoveryCodesRemaining != recoveryCodeCount-1 {
		t.Fatalf("recovery remaining=%d want %d", st.RecoveryCodesRemaining, recoveryCodeCount-1)
	}
	if _, err := m.LoginWithTOTP("mfalogin", "GoodPass!2026", recovery[0]); err != ErrMFAInvalidCode {
		t.Fatalf("reused recovery code err=%v", err)
	}
	m.mu.RLock()
	var sessionsAfter int
	for _, x := range m.db.Users {
		if x.ID == u.ID {
			sessionsAfter = len(x.Sessions)
		}
	}
	m.mu.RUnlock()
	if sessionsAfter != sessionsBefore+2 { // one valid TOTP + one recovery; no tokens minted on failures
		t.Fatalf("sessions=%d want %d (failures must not issue sessions)", sessionsAfter, sessionsBefore+2)
	}
}

// TestMFAVerifyAndDisable：VerifyTOTP/VerifyTOTPOrRecovery 重放与一次性，Disable 需要有效码。
func TestMFAVerifyAndDisable(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("mfaverify", "GoodPass!2026", RoleUser, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.VerifyTOTP(u.ID, "123456"); err != ErrMFANotEnabled {
		t.Fatalf("verify before enroll err=%v want ErrMFANotEnabled", err)
	}
	secret, _, err := m.BeginTOTPEnrollment(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := TOTPCodeAt(secret, time.Now())
	recovery, err := m.ConfirmTOTPEnrollment(u.ID, cur)
	if err != nil {
		t.Fatal(err)
	}
	// VerifyTOTP 生效 & 重放拒绝
	codeNow, _ := TOTPCodeAt(secret, time.Now())
	if err := m.VerifyTOTP(u.ID, codeNow); err != nil {
		t.Fatalf("VerifyTOTP: %v", err)
	}
	if err := m.VerifyTOTP(u.ID, codeNow); err != ErrMFAInvalidCode {
		t.Fatalf("VerifyTOTP replay err=%v", err)
	}
	// VerifyTOTPOrRecovery 用恢复码一次性
	if err := m.VerifyTOTPOrRecovery(u.ID, recovery[1]); err != nil {
		t.Fatalf("VerifyTOTPOrRecovery: %v", err)
	}
	if err := m.VerifyTOTPOrRecovery(u.ID, recovery[1]); err != ErrMFAInvalidCode {
		t.Fatalf("recovery reuse err=%v", err)
	}
	// Disable 需要有效 TOTP/恢复码
	if err := m.DisableTOTP(u.ID, "bad"); err != ErrMFAInvalidCode {
		t.Fatalf("disable bad code err=%v", err)
	}
	if st, _ := m.MFAStatus(u.ID); !st.Enabled {
		t.Fatal("failed disable must keep MFA enabled")
	}
	if err := m.DisableTOTP(u.ID, recovery[2]); err != nil {
		t.Fatalf("DisableTOTP: %v", err)
	}
	st, _ := m.MFAStatus(u.ID)
	if st.Enabled || st.Pending || st.RecoveryCodesRemaining != 0 {
		t.Fatalf("after disable status=%+v", st)
	}
	// 停用后登录不再要求 MFA。
	if lu, err := m.Login("mfaverify", "GoodPass!2026"); err != nil || lu.Token == "" {
		t.Fatalf("login after disable failed: %v", err)
	}
	// auth.json 清空后无密文字段/密钥残留。
	raw, _ := os.ReadFile(filepath.Join(m.dataDir, "auth.json"))
	if strings.Contains(string(raw), "mfa_secret_enc") || strings.Contains(string(raw), "mfa_recovery_hashes") {
		t.Fatalf("disabled user should not persist mfa secret/hashes: %s", raw)
	}
}

// TestMFAGlobalPolicyFailClosed：全局策略开启时未绑定账号拒绝登录（fail-closed）。
func TestMFAGlobalPolicyFailClosed(t *testing.T) {
	m := newTestMgr(t)
	if _, err := m.CreateUser("unenrolled", "GoodPass!2026", RoleUser, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.SetMFAEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Login("unenrolled", "GoodPass!2026"); err == nil {
		t.Fatal("global MFA policy must reject unenrolled login")
	}
	if _, err := m.LoginWithTOTP("unenrolled", "GoodPass!2026", "123456"); err != ErrMFANotEnrolled {
		t.Fatalf("unenrolled account err=%v want ErrMFANotEnrolled", err)
	}
	// 错口令仍是 wrong password（仍在 MFA 之前）
	if _, err := m.LoginWithTOTP("unenrolled", "bad", "123456"); err == nil || err.Error() != "wrong password" {
		t.Fatalf("wrong password with global policy err=%v", err)
	}
	// 绑定后全局策略下可用 TOTP 登录。
	var uid string
	for _, x := range m.ListUsers() {
		if x.Username == "unenrolled" {
			uid = x.ID
		}
	}
	secret, _, err := m.BeginTOTPEnrollment(uid)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := TOTPCodeAt(secret, time.Now())
	if _, err := m.ConfirmTOTPEnrollment(uid, cur); err != nil {
		t.Fatal(err)
	}
	cur, _ = TOTPCodeAt(secret, time.Now())
	if lu, err := m.LoginWithTOTP("unenrolled", "GoodPass!2026", cur); err != nil || lu.Token == "" {
		t.Fatalf("enrolled login under global policy failed: %v", err)
	}
}
