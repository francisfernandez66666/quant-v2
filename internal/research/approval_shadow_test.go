// approval_shadow_test.go §FUYAO-S3-SHADOW-APPROVAL（§436）：显式 shadow/live arm 审批行为锁。
// 覆盖：显式 arm 落盘、live 覆盖候选自带 shadow、非法 arm 字节级不变、冲突 fail-closed、
// 自动路径禁止 shadow、非 factor 禁止显式 arm、legacy 空 arm 行为与旧路径等价。
package research

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

func shadowArmTestCandidate(id int64, params string) *store.Candidate {
	return &store.Candidate{
		ID:      id,
		Kind:    "factor",
		Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  params,
		Horizon: 5,
		IR:      0.3,
	}
}

// TestApplyFactorRuleWithBasisAndArmShadow 显式 shadow 落盘 Shadow=true/RuleArm=shadow 且不进启用列表。
func TestApplyFactorRuleWithBasisAndArmShadow(t *testing.T) {
	configureTestAdjBasis(t)
	basis, ok := CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	dir := t.TempDir()
	c := shadowArmTestCandidate(101, `{}`)
	if err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "shadow"); err != nil {
		t.Fatalf("显式 shadow 审批失败: %v", err)
	}
	entries, err := ListAppliedFactorRules(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("读回条目失败: %v / %d", err, len(entries))
	}
	e := entries[0]
	if !e.Shadow || e.RuleArm != "shadow" || e.CandID != 101 || !e.Enabled || e.ID != "fac_101" {
		t.Fatalf("shadow 条目字段不符: %+v", e)
	}
	if c.Params != `{}` {
		t.Fatalf("显式 arm 不得改写调用方候选原始 Params: %s", c.Params)
	}
	active, err := LoadEnabledFactorRules(dir)
	if err != nil {
		t.Fatalf("加载启用规则失败: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("shadow 条目不得进入启用列表，实得 %d", len(active))
	}
}

// TestApplyFactorRuleWithBasisAndArmLiveOverridesCandidateShadow 显式 live 覆盖候选自带 shadow。
func TestApplyFactorRuleWithBasisAndArmLiveOverridesCandidateShadow(t *testing.T) {
	configureTestAdjBasis(t)
	basis, ok := CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	dir := t.TempDir()
	c := shadowArmTestCandidate(102, `{"shadow":true,"rule_arm":"shadow","note":"keep"}`)
	if err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "live"); err != nil {
		t.Fatalf("显式 live 审批失败: %v", err)
	}
	entries, err := ListAppliedFactorRules(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("读回条目失败: %v / %d", err, len(entries))
	}
	if entries[0].Shadow || entries[0].RuleArm != "live" {
		t.Fatalf("live 应覆盖候选 shadow 意图: %+v", entries[0])
	}
	active, err := LoadEnabledFactorRules(dir)
	if err != nil || len(active) != 1 || active[0].ID != "fac_102" {
		t.Fatalf("live 条目应进入启用列表: err=%v active=%+v", err, active)
	}
}

// TestApplyFactorRuleWithBasisAndArmInvalid 非法 arm 拒绝且落盘文件字节级不变。
func TestApplyFactorRuleWithBasisAndArmInvalid(t *testing.T) {
	configureTestAdjBasis(t)
	basis, ok := CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	dir := t.TempDir()
	c := shadowArmTestCandidate(103, `{}`)
	if err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "shadow"); err != nil {
		t.Fatalf("前置 shadow 写入失败: %v", err)
	}
	path := filepath.Join(dir, "applied_factors.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读盘失败: %v", err)
	}
	for _, arm := range []string{"", "off", "SHADOW", "live ", "live\n"} {
		err := ApplyFactorRuleWithBasisAndArm(dir, shadowArmTestCandidate(104, `{}`), basis, arm)
		if !errors.Is(err, ErrRuleArmInvalid) {
			t.Fatalf("arm=%q 应返回 ErrRuleArmInvalid，实得 %v", arm, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("复读盘失败: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("非法 arm 不得改写 applied_factors.json")
	}
}

// TestApplyFactorRuleWithBasisAndArmConflict 冲突 fail-closed；同 CandID 同 arm 幂等跳过。
func TestApplyFactorRuleWithBasisAndArmConflict(t *testing.T) {
	configureTestAdjBasis(t)
	basis, ok := CurrentAdjBasis()
	if !ok {
		t.Fatal("测试复权口径不可用")
	}
	dir := t.TempDir()
	c := shadowArmTestCandidate(105, `{}`)
	if err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "shadow"); err != nil {
		t.Fatalf("前置 shadow 写入失败: %v", err)
	}
	// 同 ID 但有效 arm 不同 → 冲突（不允许把 shadow 静默改 live）
	err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "live")
	if !errors.Is(err, ErrRuleArmConflict) {
		t.Fatalf("shadow→live 应冲突 ErrRuleArmConflict，实得 %v", err)
	}
	entries, _ := ListAppliedFactorRules(dir)
	if len(entries) != 1 || entries[0].RuleArm != "shadow" || entries[0].CandID != 105 {
		t.Fatalf("冲突后原条目应保留: %+v", entries)
	}
	// 直接构造同 ID 不同 CandID 的条目再审批 → 冲突
	dir2 := t.TempDir()
	if err := appendAppliedFactor(dir2, AppliedFactorEntry{
		ID: "fac_106", Name: "x", Enabled: true, CandID: 888,
		Factors: []string{"RDRatio"}, Weights: map[string]float64{"RDRatio": 1},
		Directions: map[string]int{"RDRatio": 1}, BuyThreshold: 70, AdjBasis: basis.Tag,
		Shadow: true, RuleArm: "shadow",
	}); err != nil {
		t.Fatalf("构造旧条目失败: %v", err)
	}
	err = ApplyFactorRuleWithBasisAndArm(dir2, shadowArmTestCandidate(106, `{}`), basis, "shadow")
	if !errors.Is(err, ErrRuleArmConflict) {
		t.Fatalf("同 ID 不同 CandID 应冲突，实得 %v", err)
	}
	// 同 CandID 同 arm 幂等跳过：运行统计不重置、AppliedAt 不变
	entries[0].SignalCount = 7
	if err := saveAppliedFactors(dir, entries); err != nil {
		t.Fatalf("预留统计失败: %v", err)
	}
	before, _ := ListAppliedFactorRules(dir)
	appliedAt := before[0].AppliedAt
	if err := ApplyFactorRuleWithBasisAndArm(dir, c, basis, "shadow"); err != nil {
		t.Fatalf("幂等重复审批应成功: %v", err)
	}
	after, _ := ListAppliedFactorRules(dir)
	if len(after) != 1 || after[0].SignalCount != 7 || after[0].AppliedAt != appliedAt {
		t.Fatalf("幂等重复审批不应重置统计/时间戳: %+v", after)
	}
}

// TestDecideCandidateShadowArmManualOnly 自动路径禁止创建 shadow，且不写库/文件/审计。
func TestDecideCandidateShadowArmManualOnly(t *testing.T) {
	configureTestAdjBasis(t)
	db, dir := openApprovalTestDB(t)
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: store.CandProposed, Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  `{}`, Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	_, err = DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "auto", RuleArm: "shadow",
	})
	if !errors.Is(err, ErrRuleArmManualOnly) {
		t.Fatalf("auto+shadow 应返回 ErrRuleArmManualOnly，实得 %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "applied_factors.json")); serr == nil {
		t.Fatalf("auto+shadow 不得写 applied_factors.json")
	}
	c, _ := db.CandidateByID(id)
	if c.Status != store.CandProposed || c.ManualDecidedAt != "" || c.DecisionSource != "" {
		t.Fatalf("auto+shadow 不得推进候选状态/审计: %+v", c)
	}
	// 人工路径成功并写 ManualDecidedAt/decision_source=manual
	res, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual", RuleArm: "shadow",
	})
	if err != nil {
		t.Fatalf("manual+shadow 应成功: %v", err)
	}
	if res.RuleArm != "shadow" || res.NewStatus != store.CandApplied {
		t.Fatalf("manual+shadow 结果不符: %+v", res)
	}
	c, _ = db.CandidateByID(id)
	if c.DecisionSource != "manual" || c.ManualDecidedAt == "" {
		t.Fatalf("人工锁定字段不符: %+v", c)
	}
	entries, _ := ListAppliedFactorRules(dir)
	if len(entries) != 1 || entries[0].RuleArm != "shadow" || !entries[0].Shadow {
		t.Fatalf("落盘 shadow 条目不符: %+v", entries)
	}
}

// TestDecideCandidateShadowArmFactorOnly 非 factor 拒绝显式 arm；reject 携带 arm 非法。
func TestDecideCandidateShadowArmFactorOnly(t *testing.T) {
	db, dir := openApprovalTestDB(t)
	for _, kind := range []string{"pattern", "weights"} {
		id, _ := db.SaveCandidate(&store.Candidate{
			Kind: kind, Status: store.CandProposed, Factors: `["RDRatio"]`,
			Weights: `{"weights":{"RDRatio":1.0}}`, Params: `{}`, Horizon: 5,
		})
		_, err := DecideCandidate(db, dir, DecisionRequest{
			CandidateID: id, Action: DecisionApprove, Source: "manual", RuleArm: "shadow",
		})
		if !errors.Is(err, ErrRuleArmFactorOnly) {
			t.Fatalf("kind=%s + shadow 应返回 ErrRuleArmFactorOnly，实得 %v", kind, err)
		}
		c, _ := db.CandidateByID(id)
		if c.Status != store.CandProposed {
			t.Fatalf("kind=%s 被拒绝后状态不应推进: %+v", kind, c)
		}
	}
	id, _ := db.SaveCandidate(&store.Candidate{Kind: "d1rule", Status: store.CandProposed, Factors: "[]", Weights: "{}"})
	for _, arm := range []string{"shadow", "live"} {
		_, err := DecideCandidate(db, dir, DecisionRequest{
			CandidateID: id, Action: DecisionReject, Source: "manual", RuleArm: arm,
		})
		if !errors.Is(err, ErrRuleArmInvalid) {
			t.Fatalf("reject+arm=%s 应返回 ErrRuleArmInvalid，实得 %v", arm, err)
		}
	}
	_, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual", RuleArm: "off",
	})
	if !errors.Is(err, ErrRuleArmInvalid) {
		t.Fatalf("approve+off 应返回 ErrRuleArmInvalid，实得 %v", err)
	}
}

// TestDecideCandidateLegacyUnchanged RuleArm 为空时 approve 与旧直接 ApplyFactorRule 输出等价。
func TestDecideCandidateLegacyUnchanged(t *testing.T) {
	configureTestAdjBasis(t)
	db, dir := openApprovalTestDB(t)
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: "factor", Status: store.CandProposed, Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  `{"shadow":false}`, Horizon: 5,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	// 旧路径：直接 ApplyFactorRule 写独立目录
	oldDir := t.TempDir()
	cOld, _ := db.CandidateByID(id)
	if err := ApplyFactorRule(oldDir, cOld); err != nil {
		t.Fatalf("旧 ApplyFactorRule 失败: %v", err)
	}
	// 新路径：DecideCandidate 空 arm
	if _, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual",
	}); err != nil {
		t.Fatalf("legacy DecideCandidate 失败: %v", err)
	}
	normalize := func(p string) map[string]any {
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Fatalf("读盘失败 %s: %v", p, rerr)
		}
		var rows []map[string]any
		if jerr := json.Unmarshal(raw, &rows); jerr != nil {
			t.Fatalf("解析 %s 失败: %v", p, jerr)
		}
		if len(rows) != 1 {
			t.Fatalf("%s 条目数=%d 期望 1", p, len(rows))
		}
		rows[0]["applied_at"] = "*"
		return rows[0]
	}
	a := normalize(filepath.Join(oldDir, "applied_factors.json"))
	b := normalize(filepath.Join(dir, "applied_factors.json"))
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	if string(ab) != string(bb) {
		t.Fatalf("legacy 空 arm 与旧路径输出不一致:\nold=%s\nnew=%s", ab, bb)
	}
	if b["rule_arm"] != "live" {
		t.Fatalf("§446 新版 ApplyFactorRule 默认落盘 rule_arm=live: %s", bb)
	}
	if _, ok := b["shadow"]; ok {
		t.Fatalf("legacy shadow=false 应被 omitempty 省略: %s", bb)
	}
}
