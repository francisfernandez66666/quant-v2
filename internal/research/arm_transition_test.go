// arm_transition_test.go §SHADOW-ARM-TRANSITION（§460）行为锁。
// 覆盖：legacy live 条目原地转 shadow 保留运行统计、旧口径/非 factor/非法 arm 拒绝、幂等不新增条目。
package research

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// seedLegacyAppliedFactor 写入一条 legacy live 因子条目（无 shadow/rule_arm 字段）。
func seedLegacyAppliedFactor(t *testing.T, dir string, basis AdjBasis) {
	t.Helper()
	entries := []AppliedFactorEntry{{
		ID: "fac_194", Name: "legacy-live", Enabled: true, CandID: 194,
		AppliedAt:    "2026-12-27 20:51:18",
		Factors:      []string{"FlowCapToday", "VSTD20", "VMIN10"},
		Weights:      map[string]float64{"FlowCapToday": 0.4, "VSTD20": 0.3, "VMIN10": 0.3},
		Directions:   map[string]int{"FlowCapToday": 1, "VSTD20": 1, "VMIN10": 1},
		BuyThreshold: 70, Horizon: 5, IR: 0.42, Excess: 0.08,
		SignalCount: 17, Win: 11, Loss: 6, CumReturn: 0.031,
		AdjBasis: basis.Tag,
	}}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "applied_factors.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestTransitionFactorArmLegacyLiveToShadow 验证原地更新保留统计与 applied_at、写前备份且排载体同步。
func TestTransitionFactorArmLegacyLiveToShadow(t *testing.T) {
	basis := configureTestAdjBasis(t)
	dir := t.TempDir()
	seedLegacyAppliedFactor(t, dir, basis)
	c := &store.Candidate{ID: 194, Kind: "factor"}

	if err := TransitionFactorArm(nil, dir, c, basis, "shadow", "admin_u1"); err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	entries, err := ListAppliedFactorRules(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("原地更新不得新增条目，got %d", len(entries))
	}
	e := entries[0]
	if !e.Shadow || e.RuleArm != "shadow" || e.AdjBasis != basis.Tag {
		t.Fatalf("条目 arm/口径字段不符: %+v", e)
	}
	if e.SignalCount != 17 || e.Win != 11 || e.Loss != 6 || e.CumReturn != 0.031 || e.AppliedAt != "2026-12-27 20:51:18" {
		t.Fatalf("运行统计/applied_at 未保留: %+v", e)
	}
	// 写前备份存在（config_history/strategies 下应能看到快照产物）。
	backupFound := false
	snapDir := snapshotsDir(dir)
	ents, derr := os.ReadDir(snapDir)
	if derr == nil {
		for _, ent := range ents {
			if !ent.IsDir() && filepath.Ext(ent.Name()) == ".json" {
				backupFound = true
			}
		}
	}
	if !backupFound {
		t.Fatalf("写前备份缺失 dir=%s err=%v", snapDir, derr)
	}
	// 载体同步队列已写（白名单账号）。
	if len(SwitchSyncUIDs) > 0 {
		q := switchSyncQueuePath(dir, SwitchSyncUIDs[0])
		raw, err := os.ReadFile(q)
		if err != nil || len(raw) == 0 {
			t.Fatalf("载体同步队列未写入 uid=%s err=%v", SwitchSyncUIDs[0], err)
		}
	}
}

// TestTransitionFactorArmRejectsStaleBasisAndArmMismatch 五道硬校验逐条拒绝。
func TestTransitionFactorArmRejectsStaleBasisAndArmMismatch(t *testing.T) {
	basis := configureTestAdjBasis(t)
	dir := t.TempDir()
	seedLegacyAppliedFactor(t, dir, basis)
	c := &store.Candidate{ID: 194, Kind: "factor"}

	// manual-only：actor 空。
	if err := TransitionFactorArm(nil, dir, c, basis, "shadow", "  "); !errors.Is(err, ErrRuleArmManualOnly) {
		t.Fatalf("空 actor 应 ErrRuleArmManualOnly，got %v", err)
	}
	// targetArm 非 shadow。
	if err := TransitionFactorArm(nil, dir, c, basis, "live", "admin_u1"); err == nil {
		t.Fatalf("targetArm=live 应拒绝")
	}
	// 非 factor。
	if err := TransitionFactorArm(nil, dir, &store.Candidate{ID: 194, Kind: "pattern"}, basis, "shadow", "admin_u1"); !errors.Is(err, ErrRuleArmFactorOnly) {
		t.Fatalf("非 factor 应 ErrRuleArmFactorOnly，got %v", err)
	}
	// 旧口径（existing.adj_basis != basis.Tag）fail-closed。
	stale := basis
	stale.Tag = "hfq-forward-fill-2:dv=old:ev=old"
	if err := TransitionFactorArm(nil, dir, c, stale, "shadow", "admin_u1"); !errors.Is(err, ErrRuleArmConflict) {
		t.Fatalf("旧口径应 ErrRuleArmConflict，got %v", err)
	}
	// 同 CandID 校验：候选 ID 不匹配。
	if err := TransitionFactorArm(nil, dir, &store.Candidate{ID: 999, Kind: "factor"}, basis, "shadow", "admin_u1"); !errors.Is(err, ErrRuleArmConflict) {
		t.Fatalf("CandID 不匹配应 ErrRuleArmConflict，got %v", err)
	}
	// 拒绝后条目仍是 legacy live。
	entries, _ := ListAppliedFactorRules(dir)
	if len(entries) != 1 || entries[0].Shadow || entries[0].RuleArm != "" {
		t.Fatalf("拒绝路径不得改条目: %+v", entries)
	}
}

// TestTransitionFactorArmIdempotent 重复转换幂等：条数与统计不变，队列不重复。
func TestTransitionFactorArmIdempotent(t *testing.T) {
	basis := configureTestAdjBasis(t)
	dir := t.TempDir()
	seedLegacyAppliedFactor(t, dir, basis)
	c := &store.Candidate{ID: 194, Kind: "factor"}
	if err := TransitionFactorArm(nil, dir, c, basis, "shadow", "admin_u1"); err != nil {
		t.Fatalf("首次转换失败: %v", err)
	}
	before, _ := ListAppliedFactorRules(dir)
	if err := TransitionFactorArm(nil, dir, c, basis, "shadow", "admin_u1"); err != nil {
		t.Fatalf("二次转换应幂等成功: %v", err)
	}
	after, _ := ListAppliedFactorRules(dir)
	if len(after) != 1 || len(before) != 1 {
		t.Fatalf("条目数漂移: before=%d after=%d", len(before), len(after))
	}
	if after[0].SignalCount != before[0].SignalCount || after[0].AppliedAt != before[0].AppliedAt ||
		after[0].Win != before[0].Win || after[0].Loss != before[0].Loss || after[0].CumReturn != before[0].CumReturn {
		t.Fatalf("幂等路径改动了统计: before=%+v after=%+v", before[0], after[0])
	}
	if len(SwitchSyncUIDs) > 0 {
		raw, err := os.ReadFile(switchSyncQueuePath(dir, SwitchSyncUIDs[0]))
		if err != nil {
			t.Fatal(err)
		}
		var q []map[string]any
		if err := json.Unmarshal(raw, &q); err != nil {
			t.Fatal(err)
		}
		if len(q) != 1 {
			t.Fatalf("同步队列应去重仅 1 条，got %d", len(q))
		}
	}
}

// TestTransitionFactorArmAuditFailureSurfaces §500 A6：审计写失败必须显式报错（不再 `_ =` 吞）。
func TestTransitionFactorArmAuditFailureSurfaces(t *testing.T) {
	basis := configureTestAdjBasis(t)
	dir := t.TempDir()
	seedLegacyAppliedFactor(t, dir, basis)
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.SaveCandidate(&store.Candidate{ID: 194, Kind: "factor"}); err != nil && err.Error() != "UNIQUE" {
		t.Log(err) // SaveCandidate 可能因 ID 固定冲突失败；audit 目标行不存在同样触发失败路径
	}
	auditPersistHook = func(*store.DB, store.CandidateDecisionAudit) error {
		return errors.New("audit closed")
	}
	t.Cleanup(func() { auditPersistHook = nil })
	c := &store.Candidate{ID: 194, Kind: "factor"}
	if err := TransitionFactorArm(db, dir, c, basis, "shadow", "admin_u1"); err == nil ||
		!strings.Contains(err.Error(), "audit") {
		t.Fatalf("审计写失败应显式报错, got %v", err)
	}
}
