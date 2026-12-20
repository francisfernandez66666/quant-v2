// auth 包测试：注册/登录/令牌校验、临时账户、用户级配置、系统初始化标记与磁盘持久化。
package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestMgr 创建临时目录中的测试认证管理器（独立 auth.json，互不污染）。
func newTestMgr(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(t.TempDir())
	if err := m.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return m
}

// TestRegisterLoginValidate ... 注册→登录→令牌校验闭环 + 密码非明文。
func TestRegisterLoginValidate(t *testing.T) {
	m := newTestMgr(t)
	code, _ := m.CreateInvite()
	u, err := m.Register("tester", "secret123", code)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if u.PasswordHash == "" || u.PasswordHash == "secret123" {
		t.Error("密码应以 bcrypt 存储，不应为明文")
	}
	if len(u.Token) != 64 {
		t.Errorf("令牌应为 32 字节 hex(64字符), got len=%d", len(u.Token))
	}

	// 正确密码登录
	lu, err := m.Login("tester", "secret123")
	if err != nil || lu == nil {
		t.Fatalf("Login(正确) 应成功: %v", err)
	}
	// 错误密码登录拒绝
	if _, err := m.Login("tester", "wrong"); err == nil {
		t.Error("Login(错误密码) 应失败")
	}

	// 令牌校验（§多会话：登录签发新会话，不再轮换失效旧令牌——多设备同时在线）
	if got := m.ValidateToken(lu.Token); got == nil || got.Username != "tester" {
		t.Error("ValidateToken 应返回对应用户(登录后的新令牌)")
	}
	if got := m.ValidateToken(u.Token); got == nil {
		t.Error("注册会话令牌应仍有效（多会话共存，不互踢）")
	}
	if got := m.ValidateToken("bogus"); got != nil {
		t.Error("ValidateToken(bogus) 应返回 nil")
	}
	// UserToken 查询（内存缓存 = 最近一次签发的原始令牌）
	if m.UserToken("tester") != lu.Token {
		t.Error("UserToken 应返回最近签发令牌")
	}
}

// TestRegisterDuplicate 重名注册应报错。
func TestRegisterDuplicate(t *testing.T) {
	m := newTestMgr(t)
	code, _ := m.CreateInvite()
	if _, err := m.Register("dup", testPW, code); err != nil {
		t.Fatalf("首次注册: %v", err)
	}
	if _, err := m.Register("dup", testPW2, code); err == nil {
		// 注意：同码第二次会因用户名冲突在消费前被拒？——实现顺序为"先验码后查重名"，
		// 因此这里若报重名错误，说明第一次已把码消费掉；无论哪种错误都应失败。
		t.Error("重复用户名注册应失败")
	}
}

// TestCreateTemp 临时账户：无密码不可登录、令牌可用、过期后失效。
func TestCreateTemp(t *testing.T) {
	m := newTestMgr(t)
	tcode, _ := m.CreateInvite()
	u, err := m.CreateTemp(2*time.Second, tcode)
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	if m.ValidateToken(u.Token) == nil {
		t.Error("临时令牌应有效")
	}
	// 临时账户不可密码登录（应被拒绝）
	if _, err := m.Login(u.Username, "x"); err == nil {
		t.Error("临时账户不应允许密码登录")
	}
	// 过期后令牌失效：手动把会话（及旧兼容槽位）过期时间改到过去
	m.mu.Lock()
	for i := range m.db.Users {
		if m.db.Users[i].Username == u.Username {
			m.db.Users[i].TokenExp = time.Now().Add(-time.Second).Unix()
			for j := range m.db.Users[i].Sessions {
				m.db.Users[i].Sessions[j].Exp = time.Now().Add(-time.Second).Unix()
			}
		}
	}
	m.mu.Unlock()
	if m.ValidateToken(u.Token) != nil {
		t.Error("过期临时令牌应失效")
	}
}

// TestConfigKV 用户级键值配置：写入/覆盖/读取/缺失。
func TestConfigKV(t *testing.T) {
	m := newTestMgr(t)
	if _, ok := m.GetConfig("u1", "theme"); ok {
		t.Error("初始不应存在 theme")
	}
	if err := m.SetConfig("u1", "theme", "dark"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if v, ok := m.GetConfig("u1", "theme"); !ok || v != "dark" {
		t.Errorf("读取 theme 应=dark, got %q ok=%v", v, ok)
	}
	// 覆盖
	if err := m.SetConfig("u1", "theme", "light"); err != nil {
		t.Fatalf("覆盖: %v", err)
	}
	if v, _ := m.GetConfig("u1", "theme"); v != "light" {
		t.Errorf("覆盖后 theme 应=light, got %q", v)
	}
	// 不同用户隔离
	if _, ok := m.GetConfig("u2", "theme"); ok {
		t.Error("不同用户应隔离")
	}
}

// TestInitializedFlow 系统初始化标记 + 落盘持久化。
func TestInitializedFlow(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	_ = m.Init()

	if m.IsInitialized() {
		t.Error("空库未初始化时 IsInitialized 应=false")
	}
	if k, _ := m.GetConfig("system", "initialized"); k != "" {
		t.Error("未 MarkInitialized 前不应有 inicializado 标记")
	}
	if err := m.MarkInitialized(); err != nil {
		t.Fatalf("MarkInitialized: %v", err)
	}
	if !m.IsInitialized() {
		t.Error("MarkInitialized 后 IsInitialized 应=true")
	}

	// 重新加载同一目录，验证已持久化 + 用户留存
	m2 := NewManager(dir)
	if err := m2.Init(); err != nil {
		t.Fatalf("re-Init: %v", err)
	}
	if !m2.IsInitialized() {
		t.Error("重载后 IsInitialized 应保持 true")
	}
}

// TestCorruptDB §A6 损坏的 auth.json：坏文件改名保留 + Init 报错拒绝启动
// （fail-closed——静默清空会让 /setup 重新敞开被抢占接管）。
func TestCorruptDB(t *testing.T) {
	dir := t.TempDir()
	target := &Manager{dataDir: dir, dbPath: dir + "/auth.json"}
	_ = target.Init()
	write := []byte("{not-valid-json")
	_ = os.WriteFile(target.dbPath, write, 0644)

	m := NewManager(dir)
	err := m.Init()
	if err == nil {
		t.Fatal("损坏库 Init 应报错（fail-closed）")
	}
	if !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("错误信息应说明备份位置, got %v", err)
	}
	// 坏文件已改名保留，可人工恢复
	if _, statErr := os.Stat(dir + "/auth.json"); statErr == nil {
		t.Fatal("损坏文件应已改名移走")
	}
	matches, _ := filepath.Glob(dir + "/auth.json.corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("应保留一份 corrupt 备份, got %v", matches)
	}
}

// TestAdminCreateUserAndPerms 管理员开户：角色/权限位/启用状态 + 权限判定。
func TestAdminCreateUserAndPerms(t *testing.T) {
	m := newTestMgr(t)

	u, err := m.CreateUser("alice", testPW, RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	if !m.IsAdmin(u.ID) {
		t.Error("创建的管理员 IsAdmin 应为 true")
	}
	if !m.HasPerm(u.ID, PermResearchApprove) {
		t.Error("管理员应隐式拥有全部权限位")
	}

	bob, err := m.CreateUser("bob", testPW, "", []string{PermResearchApprove}, 0)
	if err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}
	if m.IsAdmin(bob.ID) {
		t.Error("普通用户 IsAdmin 应为 false")
	}
	if !m.HasPerm(bob.ID, PermResearchApprove) {
		t.Error("bob 应拥有 research_approve 权限")
	}
	if m.HasPerm(bob.ID, "some_other_perm") {
		t.Error("bob 不应拥有未授予的权限位")
	}

	// 撤销权限
	if err := m.RevokePerm(bob.ID, PermResearchApprove); err != nil {
		t.Fatalf("RevokePerm: %v", err)
	}
	if m.HasPerm(bob.ID, PermResearchApprove) {
		t.Error("撤销后 bob 不应再拥有 research_approve")
	}

	// 列表不泄露密码/令牌
	users := m.ListUsers()
	foundBob := false
	for _, uu := range users {
		if uu.Username == "bob" {
			foundBob = true
			if uu.PasswordHash != "" || uu.Token != "" {
				t.Error("ListUsers 不应泄露密码哈希或令牌")
			}
		}
	}
	if !foundBob {
		t.Error("ListUsers 应包含 bob")
	}
}

// TestSetRoleChangePasswordEnabled 角色变更/改密/禁用流转。
func TestSetRoleChangePasswordEnabled(t *testing.T) {
	m := newTestMgr(t)
	u, _ := m.CreateUser("carol", testPW, "", nil, 0)

	// 角色变更
	if err := m.SetRole(u.ID, RoleAdmin); err != nil {
		t.Fatalf("SetRole(admin): %v", err)
	}
	if !m.IsAdmin(u.ID) {
		t.Error("SetRole 后应为管理员")
	}
	if err := m.SetRole(u.ID, "bogus"); err == nil {
		t.Error("非法角色应报错")
	}

	// 改密：旧密码登录失败，新密码成功，且旧 token 失效
	if err := m.ChangePassword(u.ID, testPW2); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := m.Login("carol", testPW); err == nil {
		t.Error("改密后旧密码不应能登录")
	}
	nu, err := m.Login("carol", testPW2)
	if err != nil {
		t.Fatalf("改密后新密码应能登录: %v", err)
	}
	if m.ValidateToken(u.Token) != nil {
		t.Error("改密后旧 token 应失效")
	}
	if m.ValidateToken(nu.Token) == nil {
		t.Error("改密后新 token 应有效")
	}

	// 禁用：登录/令牌失效，管理员不可禁用
	// §MT：先补一名平台 admin（t_default），否则"最后一名平台 admin 禁止降级"护栏会拦截本步
	if _, err := m.CreateUser("root1", testPW, RoleAdmin, nil, 0); err != nil {
		t.Fatalf("create second platform admin: %v", err)
	}
	if err := m.SetRole(u.ID, RoleUser); err != nil {
		t.Fatalf("SetRole(user): %v", err)
	}
	nu, err = m.Login("carol", testPW2)
	if err != nil {
		t.Fatalf("角色改回 user 后新密码应能登录: %v", err)
	}
	if err := m.SetEnabled(u.ID, false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	if _, err := m.Login("carol", testPW2); err == nil {
		t.Error("禁用账号不应能登录")
	}
	if m.ValidateToken(nu.Token) != nil {
		t.Error("禁用账号令牌应失效")
	}
	admin, _ := m.CreateUser("root2", testPW, RoleAdmin, nil, 0)
	if err := m.SetEnabled(admin.ID, false); err == nil {
		t.Error("不应允许禁用管理员账号")
	}
}

// TestInitMigrationPromotesAdmin 老库迁移：未标记 admin 的库应自动提升首个用户。
func TestInitMigrationPromotesAdmin(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	_ = m.Init()
	// 手工构造老库 JSON（无 role/enabled 字段）
	raw := []byte(`{"users":[{"id":"u_1","username":"bob","password_hash":"x","token":"t1","created_at":1}],"configs":[]}`)
	_ = os.WriteFile(m.dbPath, raw, 0644)

	m2 := NewManager(dir)
	if err := m2.Init(); err != nil {
		t.Fatalf("migrate Init: %v", err)
	}
	bob := m2.UserByID("u_1")
	if bob == nil {
		t.Fatal("迁移后应能找到 bob")
	}
	if bob.Role != RoleAdmin {
		t.Errorf("迁移后首个非临时用户应提升为 admin, got %q", bob.Role)
	}
	if !bob.Enabled {
		t.Error("迁移后 bob 应默认启用")
	}
}

// TestUserExpiry 验证账号有效期：有限天数到期后登录/令牌校验失效，永久账号不过期，
// 重新设置天数可续期，设 0 恢复永久。
func TestUserExpiry(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("alice_exp", testPW, RoleUser, nil, 30)
	if err != nil {
		t.Fatalf("CreateUser with 30d expiry: %v", err)
	}
	if u.ExpiresAt <= 0 {
		t.Fatal("有限有效期账号 ExpiresAt 应 >0")
	}
	// 未到期：登录与令牌校验均应通过
	lu, err := m.Login("alice_exp", testPW)
	if err != nil || lu == nil {
		t.Fatalf("未到期应可登录: %v", err)
	}
	if v := m.ValidateToken(lu.Token); v == nil {
		t.Fatal("未到期令牌应有效")
	}

	// 模拟过期：直接把 ExpiresAt 改到过去
	if err := m.updateUser(u.ID, func(x *User) error {
		x.ExpiresAt = time.Now().Add(-time.Hour).Unix()
		return nil
	}); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := m.Login("alice_exp", testPW); err == nil {
		t.Fatal("过期账号不应允许登录")
	}
	if v := m.ValidateToken(lu.Token); v != nil {
		t.Fatal("过期账号令牌应失效")
	}

	// 续期 30 天 → 恢复
	if err := m.SetExpiry(u.ID, 30); err != nil {
		t.Fatalf("SetExpiry(30): %v", err)
	}
	if v := m.ValidateToken(lu.Token); v == nil {
		t.Fatal("续期后令牌应恢复有效")
	}
	// 设 0 → 永久
	if err := m.SetExpiry(u.ID, 0); err != nil {
		t.Fatalf("SetExpiry(0): %v", err)
	}
	if got := m.UserByID(u.ID); got == nil || got.ExpiresAt != 0 {
		t.Fatal("设 0 后应永久有效(ExpiresAt=0)")
	}

	// 管理员不可设有限有效期
	adm, err := m.CreateUser("root_exp", testPW, RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	if err := m.SetExpiry(adm.ID, 30); err == nil {
		t.Fatal("管理员不应允许设置有限有效期")
	}
}

// TestDisabledAccountStaysDisabled §A1：管理员禁用的账号重启后必须保持禁用
// （旧迁移每次启动强制 Enabled=true，封禁形同虚设）。
func TestDisabledAccountStaysDisabled(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	u, err := m.CreateUser("bob", testPW, RoleUser, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetEnabled(u.ID, false); err != nil {
		t.Fatal(err)
	}

	m2 := NewManager(dir)
	if err := m2.Init(); err != nil {
		t.Fatal(err)
	}
	if got := m2.ValidateToken(u.Token); got != nil {
		t.Fatal("重启后禁用账号的令牌应仍失效")
	}
	for _, x := range m2.db.Users {
		if x.ID == u.ID && x.Enabled {
			t.Fatal("重启后禁用账号不得被迁移复活")
		}
	}
	// 禁用用户登录同样拒绝
	if _, err := m2.Login("bob", testPW); err == nil {
		t.Fatal("禁用账号登录应失败")
	}
}

// TestTokenExpiryAndSlidingRenewal §A3：新令牌默认 30 天；登录滑动续期。
func TestTokenExpiryAndSlidingRenewal(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	_ = m.Init()
	ccode, _ := m.CreateInvite()
	u, err := m.Register("carol", testPW, ccode)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(tokenTTL).Unix()
	if u.TokenExp == 0 || u.TokenExp < want-60 || u.TokenExp > want+60 {
		t.Fatalf("注册令牌应约 30 天过期, got %d (want≈%d)", u.TokenExp, want)
	}
	// 手动把剩余有效期压到 1 小时 → §GAP6.2 登录即轮换并签发全新 30 天令牌
	m.mu.Lock()
	u.TokenExp = time.Now().Add(time.Hour).Unix()
	m.mu.Unlock()
	lu, err := m.Login("carol", testPW)
	if err != nil {
		t.Fatal(err)
	}
	if lu.Token == "" || lu.Token == u.Token {
		t.Fatal("登录应轮换出全新原始令牌")
	}
	fresh := m.ValidateToken(lu.Token)
	if fresh == nil {
		t.Fatal("登录轮换后的令牌应有效")
	}
	got := fresh.TokenExp
	if got < want-60 || got > want+60 {
		t.Fatalf("登录后令牌应续满 30 天, got %d", got)
	}
}

// TestMultiSession 多会话核心行为：多设备同时在线互不顶踢；
// 超出上限淘汰最旧会话；改密/禁用吊销全部会话。
func TestMultiSession(t *testing.T) {
	m := newTestMgr(t)
	code, _ := m.CreateInvite()
	if _, err := m.Register("multi", testPW, code); err != nil {
		t.Fatal(err)
	}
	uid := ""
	// 模拟 3 个设备依次登录，全部令牌应同时有效（互不顶踢）
	toks := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		lu, err := m.Login("multi", testPW)
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, lu.Token)
		if m.ValidateToken(lu.Token) == nil {
			t.Fatalf("第 %d 个设备令牌应有效", i+1)
		}
	}
	for i, tk := range toks {
		if m.ValidateToken(tk) == nil {
			t.Errorf("设备 %d 令牌在新设备登录后应仍有效（不互踢）", i+1)
		}
	}
	// 连续登录至超出上限：最早的令牌被 FIFO 淘汰，最新的有效
	for i := 0; i < maxSessions; i++ {
		lu, err := m.Login("multi", testPW)
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, lu.Token)
	}
	// 淘汰后令牌总数不超过上限
	m.mu.Lock()
	n := 0
	for i := range m.db.Users {
		if m.db.Users[i].Username == "multi" {
			n = len(m.db.Users[i].Sessions)
		}
	}
	m.mu.Unlock()
	if n > maxSessions {
		t.Errorf("会话数应不超过 %d, got %d", maxSessions, n)
	}
	if m.ValidateToken(toks[0]) != nil {
		t.Error("最旧会话应被 FIFO 淘汰而失效")
	}
	if last := toks[len(toks)-1]; m.ValidateToken(last) == nil {
		t.Error("最新会话应有效")
	}
	// 改密吊销全部会话：所有设备均需重新登录（从用户列表取 ID）
	for _, uu := range m.ListUsers() {
		if uu.Username == "multi" {
			uid = uu.ID
		}
	}
	if err := m.ChangePassword(uid, testPW2); err != nil {
		t.Fatal(err)
	}
	for i, tk := range toks {
		if m.ValidateToken(tk) != nil {
			t.Errorf("改密后设备 %d 令牌应失效", i+1)
		}
	}
	if _, err := m.Login("multi", testPW2); err != nil {
		t.Errorf("新密码应可登录: %v", err)
	}
}

// TestHasExplicitPerm 显式权限位与 admin 隐式全量必须分开：
// 五个敏感位只认 Perms；research_approve 继续保留 admin 隐式兼容。
func TestHasExplicitPerm(t *testing.T) {
	m := newTestMgr(t)
	owner, err := m.CreateUser("owner", testPW, RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser(owner): %v", err)
	}
	second, err := m.CreateUser("second", testPW, RoleAdmin, []string{PermResearchApprove}, 0)
	if err != nil {
		t.Fatalf("CreateUser(second): %v", err)
	}
	for _, p := range []string{PermFundsAdmin, PermTradingAdmin, PermUserAdmin, PermConfigAdmin, PermOpsAdmin} {
		if !m.HasExplicitPerm(owner.ID, p) {
			t.Errorf("首个 admin 应有显式权限位 %s", p)
		}
		if m.HasExplicitPerm(second.ID, p) {
			t.Errorf("第二个 admin 不应有显式权限位 %s", p)
		}
	}
	if !m.HasExplicitPerm(second.ID, PermResearchApprove) {
		t.Error("第二个 admin 应保留 research_approve")
	}
	if !m.HasPerm(second.ID, PermFundsAdmin) {
		t.Error("HasPerm 对 admin 仍应隐式放行（兼容旧接入口径）")
	}
}

// TestSetPermsWhitelist SetPerms 只接受登记过的权限位，未知字符串必须报错。
func TestSetPermsWhitelist(t *testing.T) {
	m := newTestMgr(t)
	u, err := m.CreateUser("member", testPW, RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := m.SetPerms(u.ID, []string{PermFundsAdmin}); err != nil {
		t.Fatalf("白名单内权限应保存成功: %v", err)
	}
	if !m.HasExplicitPerm(u.ID, PermFundsAdmin) {
		t.Error("设置后应持有 funds_admin")
	}
	if err := m.SetPerms(u.ID, []string{"root_everything"}); err == nil {
		t.Error("未知权限位应被拒绝")
	}
}

// TestSetupInitialAdminGetsPerms /setup 首次初始化不走 schema 迁移，必须显式授予五个敏感位。
func TestSetupInitialAdminGetsPerms(t *testing.T) {
	m := NewManager(t.TempDir())
	if err := m.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	u, err := m.SetupInitialAdmin("admin", testPW)
	if err != nil {
		t.Fatalf("SetupInitialAdmin: %v", err)
	}
	for _, p := range []string{PermFundsAdmin, PermTradingAdmin, PermUserAdmin, PermConfigAdmin, PermOpsAdmin} {
		if !u.HasExplicitPerm(p) {
			t.Errorf("/setup 首个 admin 应有显式权限位 %s", p)
		}
	}
	second, err := m.CreateUser("second", testPW, RoleAdmin, []string{PermResearchApprove}, 0)
	if err != nil {
		t.Fatalf("CreateUser(second): %v", err)
	}
	if second.HasExplicitPerm(PermFundsAdmin) {
		t.Error("第二个 admin 不应获得 funds_admin")
	}
}

// TestCreateFirstAdminGetsPerms 管理端建号路径的首个 admin 同样要授予五个敏感位。
func TestCreateFirstAdminGetsPerms(t *testing.T) {
	m := newTestMgr(t)
	first, err := m.CreateUser("first", testPW, RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser(first): %v", err)
	}
	for _, p := range []string{PermFundsAdmin, PermTradingAdmin, PermUserAdmin, PermConfigAdmin, PermOpsAdmin} {
		if !first.HasExplicitPerm(p) {
			t.Errorf("首个 admin 应有显式权限位 %s", p)
		}
	}
	second, err := m.CreateUser("second", testPW, RoleAdmin, []string{PermResearchApprove}, 0)
	if err != nil {
		t.Fatalf("CreateUser(second): %v", err)
	}
	if second.HasExplicitPerm(PermFundsAdmin) {
		t.Error("第二个 admin 不应获得 funds_admin")
	}
}

// TestAdminPermsMigration 老库 version=2 升级到 3：给首个 admin 补五组权限位，
// 第二个 admin/test01 不变；迁移前备份必须落盘；再次 Init 幂等。
func TestAdminPermsMigration(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	if err := m.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	owner, err := m.CreateUser("admin", testPW, RoleAdmin, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser(owner): %v", err)
	}
	second, err := m.CreateUser("test01", testPW, RoleAdmin, []string{PermResearchApprove}, 0)
	if err != nil {
		t.Fatalf("CreateUser(second): %v", err)
	}
	for _, p := range []string{PermFundsAdmin, PermTradingAdmin, PermUserAdmin, PermConfigAdmin, PermOpsAdmin} {
		if err := m.RevokePerm(owner.ID, p); err != nil {
			t.Fatalf("RevokePerm(%s): %v", p, err)
		}
	}
	m.mu.Lock()
	m.db.SchemaVersion = 2
	err = m.save()
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("save version=2: %v", err)
	}
	if err := m.Init(); err != nil {
		t.Fatalf("re-Init: %v", err)
	}
	if got := m.SchemaVersion(); got != 3 {
		t.Fatalf("迁移后 schema 应为 3, got %d", got)
	}
	for _, p := range []string{PermFundsAdmin, PermTradingAdmin, PermUserAdmin, PermConfigAdmin, PermOpsAdmin} {
		if !m.HasExplicitPerm(owner.ID, p) {
			t.Errorf("迁移后首个 admin 应有 %s", p)
		}
		if m.HasExplicitPerm(second.ID, p) {
			t.Errorf("迁移后 test01 不应有 %s", p)
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "auth.json.pre-migrate-*"))
	if len(matches) == 0 {
		t.Fatal("迁移前备份 auth.json.pre-migrate-* 未落盘")
	}
}
