// shadow_whitelist_test.go — §FUYAO-STAGE3（§436）shadow 白名单维护入口测试。
// 锁定：仅接受 enabled+shadow+rule_arm=shadow 规则、dry-run 不写、账号级追加去重、
// 继承 token 擦除、写入走 snapshot/audit、carrier 脏表入队且幂等。
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/research"
)

// writeShadowWhitelistFixture 构造最小双账号数据目录与 shadow 因子规则样例，供本批测试复用。
func writeShadowWhitelistFixture(t *testing.T, dataDir string) (adminID, facaiID string, authMgr *auth.Manager, cfgMgr *config.Manager) {
	t.Helper()
	authMgr = auth.NewManager(dataDir)
	if err := authMgr.Init(); err != nil {
		t.Fatalf("auth Init: %v", err)
	}
	admin, err := authMgr.SetupInitialAdmin("admin", "AdminPass123!")
	if err != nil {
		t.Fatalf("SetupInitialAdmin: %v", err)
	}
	facai, err := authMgr.CreateUser("facai", "FacaiPass123!", auth.RoleUser, nil, 0)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	cfgMgr = config.NewManager(filepath.Join(dataDir, "config.json"))
	cfgMgr.SetStore(authMgr)
	cfgMgr.SetOperatorID(admin.ID)
	opslog.Init(filepath.Join(dataDir, "opslog"), 0)
	if err := cfgMgr.SetQMTConfigFor(admin.ID, &config.QMTConfig{
		Enabled:    true,
		Token:      "admin-own-token",
		Strategies: []string{"dragon"},
	}); err != nil {
		t.Fatalf("SetQMTConfigFor admin: %v", err)
	}
	for _, uid := range []string{admin.ID, facai.ID} {
		dir := filepath.Join(dataDir, "accounts", uid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir accounts/%s: %v", uid, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "box_key.json"), []byte(`{"key":"test"}`), 0o600); err != nil {
			t.Fatalf("write box_key: %v", err)
		}
	}
	entries := []research.AppliedFactorEntry{
		{
			ID: "fac_101", Name: "因子战法#101", Enabled: true, CandID: 101,
			AppliedAt: "2026-12-28 15:30:00", Factors: []string{"RDRatio"},
			Weights: map[string]float64{"RDRatio": 1}, Directions: map[string]int{"RDRatio": 1},
			BuyThreshold: 70, Horizon: 5, Shadow: true, RuleArm: "shadow", AdjBasis: "basis-test",
		},
		{
			ID: "fac_202", Name: "因子战法#202", Enabled: true, CandID: 202,
			AppliedAt: "2026-12-28 15:30:00", Factors: []string{"FCF"},
			Weights: map[string]float64{"FCF": 1}, Directions: map[string]int{"FCF": 1},
			BuyThreshold: 70, Horizon: 5, AdjBasis: "basis-test",
		},
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal applied factors: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "applied_factors.json"), raw, 0o600); err != nil {
		t.Fatalf("write applied_factors.json: %v", err)
	}
	return admin.ID, facai.ID, authMgr, cfgMgr
}

// TestResolveShadowRuleIDsOnlyShadow 只接受 shadow 规则，拒绝 live/未知，支持按因子名或 ID。
func TestResolveShadowRuleIDsOnlyShadow(t *testing.T) {
	dir := t.TempDir()
	writeShadowWhitelistFixture(t, dir)
	ids, err := resolveShadowRuleIDs(dir, []string{"RDRatio"}, nil)
	if err != nil || len(ids) != 1 || ids[0] != "fac_101" {
		t.Fatalf("按因子解析失败: ids=%v err=%v", ids, err)
	}
	ids, err = resolveShadowRuleIDs(dir, nil, []string{"fac_101"})
	if err != nil || len(ids) != 1 || ids[0] != "fac_101" {
		t.Fatalf("按 ID 解析失败: ids=%v err=%v", ids, err)
	}
	if _, err := resolveShadowRuleIDs(dir, []string{"FCF"}, nil); err == nil {
		t.Fatal("非 shadow 因子应被拒绝")
	}
	if _, err := resolveShadowRuleIDs(dir, nil, []string{"fac_202"}); err == nil {
		t.Fatal("非 shadow 规则 ID 应被拒绝")
	}
	if _, err := resolveShadowRuleIDs(dir, []string{"RDRatio"}, []string{"fac_101"}); err == nil {
		t.Fatal("--factors 与 --ids 同时提供应报错")
	}
	if _, err := resolveShadowRuleIDs(dir, []string{"NoSuchFactor"}, nil); err == nil {
		t.Fatal("未知因子应报错")
	}
}

// TestApplyShadowWhitelistLifecycle dry-run 不写、confirm 追加并擦除继承 token、carrier 入队幂等。
func TestApplyShadowWhitelistLifecycle(t *testing.T) {
	dir := t.TempDir()
	adminID, facaiID, authMgr, cfgMgr := writeShadowWhitelistFixture(t, dir)
	ids := []string{"fac_101"}

	// dry-run：facai 仍无自己的账号级配置，admin 白名单不变，不产生 carrier_urgent。
	dry, err := applyShadowWhitelist(dir, "test-actor", facaiID, ids, cfgMgr, authMgr, false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !dry.DryRun || !dry.OK || len(dry.Added) != 1 || dry.Reason != "dry_run" {
		t.Fatalf("dry-run 结果不符: %+v", dry)
	}
	if _, own := cfgMgr.StoredQMTConfigFor(facaiID); own {
		t.Fatal("dry-run 不应写入账号级配置")
	}
	if _, err := os.Stat(filepath.Join(dir, "carrier_urgent.json")); err == nil {
		t.Fatal("dry-run 不应写 carrier_urgent.json")
	}

	// confirm：facai 继承 admin 配置（含 token），写入时须擦除继承 token 并保留既有白名单。
	res, err := applyShadowWhitelist(dir, "test-actor", facaiID, ids, cfgMgr, authMgr, true)
	if err != nil {
		t.Fatalf("confirm facai: %v", err)
	}
	if !res.OK || res.Reason != "updated" || len(res.Added) != 1 || res.Added[0] != "fac_101" {
		t.Fatalf("facai 结果不符: %+v", res)
	}
	if res.CarrierDelivery == nil || res.CarrierDelivery["queued"] != true {
		t.Fatalf("facai carrier 入队失败: %+v", res.CarrierDelivery)
	}
	ownFacai, ok := cfgMgr.StoredQMTConfigFor(facaiID)
	if !ok {
		t.Fatal("facai 应已有账号级配置")
	}
	if ownFacai.Token != "" {
		t.Fatalf("继承 token 未擦除: %q", ownFacai.Token)
	}
	if len(ownFacai.Strategies) != 2 || ownFacai.Strategies[0] != "dragon" || ownFacai.Strategies[1] != "fac_101" {
		t.Fatalf("facai 白名单不符: %v", ownFacai.Strategies)
	}
	// 写前快照与审计落盘。
	matches, _ := filepath.Glob(filepath.Join(dir, "config_history", "accounts", "*", "*.json"))
	if len(matches) == 0 {
		t.Fatal("未产生账号级配置写前快照")
	}
	auditMatches, _ := filepath.Glob(filepath.Join(dir, "opslog", "audit-*.log"))
	if len(auditMatches) == 0 {
		t.Fatal("未产生 config_change 审计文件")
	}
	// 再次 confirm：幂等不重复追加，carrier 返回 already_pending/unchanged 而非再入队。
	res2, err := applyShadowWhitelist(dir, "test-actor", facaiID, ids, cfgMgr, authMgr, true)
	if err != nil {
		t.Fatalf("repeat facai: %v", err)
	}
	if len(res2.Added) != 0 || res2.Reason != "already_present" {
		t.Fatalf("重复执行应幂等: %+v", res2)
	}
	if len(res2.CarrierDelivery) == 0 || res2.CarrierDelivery["queued"] != false {
		t.Fatalf("重复执行不应再次入队: %+v", res2.CarrierDelivery)
	}
	// admin 自身账户级配置保留自己的 token，且追加成功。
	resAdmin, err := applyShadowWhitelist(dir, "test-actor", adminID, ids, cfgMgr, authMgr, true)
	if err != nil {
		t.Fatalf("confirm admin: %v", err)
	}
	if resAdmin.CarrierDelivery == nil || resAdmin.CarrierDelivery["queued"] != true {
		t.Fatalf("admin carrier 入队失败: %+v", resAdmin.CarrierDelivery)
	}
	ownAdmin, _ := cfgMgr.StoredQMTConfigFor(adminID)
	if ownAdmin.Token != "admin-own-token" {
		t.Fatalf("admin 自有 token 被误改: %q", ownAdmin.Token)
	}
	if len(ownAdmin.Strategies) != 2 || ownAdmin.Strategies[1] != "fac_101" {
		t.Fatalf("admin 白名单不符: %v", ownAdmin.Strategies)
	}
}
