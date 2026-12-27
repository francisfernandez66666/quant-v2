// apply_shadow_test.go — §FUYAO-STAGE3-BANDS（§435）：条目级 shadow/rule_arm 透传与旧条目兼容。
package research

import (
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

func TestAppliedFactorShadowPassThrough(t *testing.T) {
	configureTestAdjBasis(t)
	basis, ok := CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	dir := t.TempDir()
	c := &store.Candidate{
		Kind: "factor", Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  `{"shadow":true,"rule_arm":"shadow"}`,
		Horizon: 5, IR: 0.3,
	}
	if err := ApplyFactorRuleWithBasis(dir, c, basis); err != nil {
		t.Fatalf("审批 shadow 条目失败: %v", err)
	}
	entries, err := ListAppliedFactorRules(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("读回条目失败: %v / %d", err, len(entries))
	}
	if !entries[0].Shadow || entries[0].RuleArm != "shadow" {
		t.Fatalf("shadow/rule_arm 未落盘: %+v", entries[0])
	}
	active, err := LoadEnabledFactorRules(dir)
	if err != nil {
		t.Fatalf("加载启用规则失败: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("shadow 条目不得注入云端实盘执行集合，实得 %d", len(active))
	}
	// 启用/停用切换不得绕过 shadow 闸
	if err := SetAppliedFactorEnabled(dir, entries[0].ID, true); err != nil {
		t.Fatalf("启用失败: %v", err)
	}
	active, _ = LoadEnabledFactorRules(dir)
	if len(active) != 0 {
		t.Fatal("shadow 条目启用后仍不得进入实盘执行集合")
	}
	// 非法 rule_arm 拒绝
	c.Params = `{"rule_arm":"bogus"}`
	if err := ApplyFactorRuleWithBasis(dir, c, basis); err == nil {
		t.Fatal("非法 rule_arm 应拒绝")
	}
	// 旧条目零值兼容 + appendAppliedFactor 幂等替换保留运行统计
	legacy := AppliedFactorEntry{
		ID: "fac_legacy_test", Name: "旧规则", Enabled: true,
		Factors: []string{"Mom20"}, Weights: map[string]float64{"Mom20": 1},
		Directions: map[string]int{"Mom20": 1}, BuyThreshold: 70, SignalCount: 7,
		AdjBasis: basis.Tag,
	}
	if err := appendAppliedFactor(dir, legacy); err != nil {
		t.Fatalf("追加旧条目失败: %v", err)
	}
	active, _ = LoadEnabledFactorRules(dir)
	if len(active) != 1 || active[0].ID != "fac_legacy_test" {
		t.Fatalf("旧条目零值行为应逐字节不变: %+v", active)
	}
	legacy.Shadow = true
	legacy.RuleArm = "shadow"
	if err := appendAppliedFactor(dir, legacy); err != nil {
		t.Fatalf("幂等替换失败: %v", err)
	}
	entries, _ = ListAppliedFactorRules(dir)
	for _, e := range entries {
		if e.ID == "fac_legacy_test" && (e.SignalCount != 7 || !e.Shadow || e.RuleArm != "shadow") {
			t.Fatalf("幂等替换应保留运行统计并更新 shadow/rule_arm: %+v", e)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "applied_factors.json"))
	if err != nil {
		t.Fatalf("读盘失败: %v", err)
	}
	_ = raw
}
