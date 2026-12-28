// shadow_seed_test.go — §FUYAO-STAGE3（§436）条目级 shadow 候选补齐与人工审批 CLI 测试。
// 锁定：候选零回测证据字段、params 显式 shadow 守卫、幂等补齐、manual+shadow 落盘
// （shadow/rule_arm/AdjBasis）、不进 LoadEnabledFactorRules、重复审批幂等不重置统计。
package main

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// TestParseShadowSeedFactors 解析逗号列表，去空白/去重，空输入报错。
func TestParseShadowSeedFactors(t *testing.T) {
	got, err := parseShadowSeedFactors(" RDRatio, FCF ,RDRatio,, NetMarginQ ")
	if err != nil {
		t.Fatalf("parseShadowSeedFactors: %v", err)
	}
	want := []string{"RDRatio", "FCF", "NetMarginQ"}
	if len(got) != len(want) {
		t.Fatalf("解析结果=%v 期望=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("解析结果=%v 期望=%v", got, want)
		}
	}
	if _, err := parseShadowSeedFactors(" , "); err == nil {
		t.Fatal("空因子列表应报错")
	}
}

// TestBuildShadowSeedCandidate 候选形状与零值证据：不得编造 metric/IC/IR/超额，params 预置 shadow 守卫。
func TestBuildShadowSeedCandidate(t *testing.T) {
	c, err := buildShadowSeedCandidate("RDRatio", 70, 5)
	if err != nil {
		t.Fatalf("buildShadowSeedCandidate: %v", err)
	}
	if c.Kind != "factor" || c.Status != store.CandProposed || c.Horizon != 5 {
		t.Fatalf("候选基础字段不符: %+v", c)
	}
	if c.Metric != 0 || c.ICMean != 0 || c.IR != 0 || c.AvgExcess != 0 {
		t.Fatalf("shadow 候选不得伪造回测/统计指标: %+v", c)
	}
	var factors []string
	if err := json.Unmarshal([]byte(c.Factors), &factors); err != nil || len(factors) != 1 || factors[0] != "RDRatio" {
		t.Fatalf("factors JSON 不符: %s err=%v", c.Factors, err)
	}
	var w shadowSeedCandidatePayload
	if err := json.Unmarshal([]byte(c.Weights), &w); err != nil {
		t.Fatalf("weights JSON 非法: %s err=%v", c.Weights, err)
	}
	if w.Weights["RDRatio"] != 1 || w.Directions["RDRatio"] != 1 || w.BuyThreshold != 70 {
		t.Fatalf("weights/directions/threshold 不符: %+v", w)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(c.Params), &p); err != nil {
		t.Fatalf("params JSON 非法: %s err=%v", c.Params, err)
	}
	if p["origin"] != shadowSeedOrigin || p["rule_arm"] != "shadow" || p["shadow"] != true || p["backtest_evidence"] != "none" {
		t.Fatalf("params 标记不符: %+v", p)
	}
	if c.Fidelity == store.FidelityDailyKApprox {
		t.Fatal("shadow 候选不得冒充日K回放保真度")
	}
	if _, err := buildShadowSeedCandidate("RDRatio", 0, 5); err == nil {
		t.Fatal("threshold<=0 应报错")
	}
	if _, err := buildShadowSeedCandidate("RDRatio", 70, 0); err == nil {
		t.Fatal("horizon<=0 应报错")
	}
}

// TestSeedAndApproveShadowCandidate 幂等补齐 → 统一审批服务 manual+shadow 落盘 → 不进启用集合。
func TestSeedAndApproveShadowCandidate(t *testing.T) {
	basis, err := research.NewAdjBasis(research.AdjBaselineVersion, "dv-test-shadow", "0123456789abcdef")
	if err != nil {
		t.Fatalf("NewAdjBasis: %v", err)
	}
	research.ConfigureAdjBasis(basis)
	t.Cleanup(func() { research.ResetAdjBasis() })

	dataDir := t.TempDir()
	db, err := store.Open(filepath.Join(dataDir, "trading.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	c1, created, err := seedShadowCandidate(db, "RDRatio", 70, 5)
	if err != nil || !created || c1.ID <= 0 {
		t.Fatalf("首次补齐失败: c=%+v created=%v err=%v", c1, created, err)
	}
	c2, created2, err := seedShadowCandidate(db, "RDRatio", 70, 5)
	if err != nil || created2 || c2.ID != c1.ID {
		t.Fatalf("重复补齐应幂等复用 #%d: c=%+v created=%v err=%v", c1.ID, c2, created2, err)
	}
	if cands, _ := db.ListCandidates(""); len(cands) != 1 {
		t.Fatalf("重复补齐不应新增候选行，实得 %d", len(cands))
	}

	res, err := approveShadowCandidate(db, dataDir, c1.ID)
	if err != nil {
		t.Fatalf("approveShadowCandidate: %v", err)
	}
	if res.CandidateID != c1.ID || res.NewStatus != store.CandApplied || res.AppliedKind != "factor" || res.RuleArm != "shadow" {
		t.Fatalf("审批结果不符: %+v", res)
	}
	entries, err := research.ListAppliedFactorRules(dataDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("applied_factors 条目数不符: %d err=%v", len(entries), err)
	}
	e := entries[0]
	if e.ID != "fac_"+strconv.FormatInt(c1.ID, 10) {
		t.Fatalf("条目 ID 不符: %s", e.ID)
	}
	if !e.Shadow || e.RuleArm != "shadow" || e.AdjBasis != basis.Tag || !e.Enabled {
		t.Fatalf("shadow 条目字段不符: %+v", e)
	}
	if len(e.Factors) != 1 || e.Factors[0] != "RDRatio" || e.Weights["RDRatio"] != 1 || e.Directions["RDRatio"] != 1 || e.BuyThreshold != 70 {
		t.Fatalf("shadow 条目规则内容不符: %+v", e)
	}
	active, err := research.LoadEnabledFactorRules(dataDir)
	if err != nil || len(active) != 0 {
		t.Fatalf("shadow 条目不得进入启用集合: len=%d err=%v", len(active), err)
	}
	cand, err := db.CandidateByID(c1.ID)
	if err != nil {
		t.Fatalf("CandidateByID: %v", err)
	}
	if cand.Status != store.CandApplied || cand.DecisionSource != "manual" || cand.ManualDecidedAt == "" {
		t.Fatalf("候选人工锁字段不符: %+v", cand)
	}
	// 重复审批：幂等不新增条目、不重置 AppliedAt/统计。
	appliedAt := e.AppliedAt
	res2, err := approveShadowCandidate(db, dataDir, c1.ID)
	if err != nil || res2.NewStatus != store.CandApplied {
		t.Fatalf("重复审批应幂等成功: res=%+v err=%v", res2, err)
	}
	entriesAfter, _ := research.ListAppliedFactorRules(dataDir)
	if len(entriesAfter) != 1 || entriesAfter[0].AppliedAt != appliedAt {
		t.Fatalf("重复审批改变了条目/时间戳: %+v", entriesAfter)
	}
	// 已应用的候选再次 seed 仍复用同一条，不新增 proposed 行。
	c3, created3, err := seedShadowCandidate(db, "RDRatio", 70, 5)
	if err != nil || created3 || c3.ID != c1.ID {
		t.Fatalf("已应用后 seed 仍应复用: c=%+v created=%v err=%v", c3, created3, err)
	}
}

// TestSeedShadowCandidateRejectedNoRebuild 已驳回候选不自动重建。
func TestSeedShadowCandidateRejectedNoRebuild(t *testing.T) {
	db := openTestDB(t)
	c, _, err := seedShadowCandidate(db, "FCF", 70, 5)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.UpdateCandidateStatus(c.ID, store.CandRejected); err != nil {
		t.Fatalf("UpdateCandidateStatus: %v", err)
	}
	if _, _, err := seedShadowCandidate(db, "FCF", 70, 5); err == nil {
		t.Fatal("已驳回候选不应自动重建")
	}
}
