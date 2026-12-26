// approval_test.go §5.17 统一审批服务与唯一符号判据测试。
// English: tests for the unified approval service and the single excess-sign decision rule.
package research

import (
	"errors"
	"math"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

func openApprovalTestDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, dir
}

// TestAutoDecisionForExcess 唯一符号判据：>0 通过、<0 驳回、==0/-0 跳过、NaN/Inf 跳过无指标。
func TestAutoDecisionForExcess(t *testing.T) {
	cases := []struct {
		v      float64
		action string
		reason string
	}{
		{0.001, "approve", ""},
		{1.5, "approve", ""},
		{-0.001, "reject", ""},
		{-2.0, "reject", ""},
		{0, "skip", "skipped_zero"},
		{math.Copysign(0, -1), "skip", "skipped_zero"},
		{math.NaN(), "skip", "skipped_no_metric"},
		{math.Inf(1), "skip", "skipped_no_metric"},
		{math.Inf(-1), "skip", "skipped_no_metric"},
	}
	for _, tc := range cases {
		act, reason := AutoDecisionForExcess(tc.v)
		if act != tc.action || reason != tc.reason {
			t.Fatalf("AutoDecisionForExcess(%v)=(%q,%q) 期望 (%q,%q)", tc.v, act, reason, tc.action, tc.reason)
		}
	}
}

// TestDecideCandidateManualAndAuto 人工与自动共用同一服务：
// 人工决定写 manual_decided_at 锁定自动；自动决定写 auto_*，前置口径不符拒绝；
// 非法动作/未知候选报错；reject 复用同一移除路径。
func TestDecideCandidateManualAndAuto(t *testing.T) {
	db, dir := openApprovalTestDB(t)

	// 人工通过（d1rule 属不可直接落盘类型 → approved），并写入人工锁定。
	id1, _ := db.SaveCandidate(&store.Candidate{Kind: "d1rule", Status: store.CandProposed, Factors: "[]", Weights: "{}"})
	res, err := DecideCandidate(db, dir, DecisionRequest{CandidateID: id1, Action: DecisionApprove, Source: "manual"})
	if err != nil {
		t.Fatalf("人工通过失败: %v", err)
	}
	if res.OldStatus != store.CandProposed || res.NewStatus != store.CandApproved || res.Source != "manual" {
		t.Fatalf("人工通过结果不符: %+v", res)
	}
	c1, _ := db.CandidateByID(id1)
	if c1.Status != store.CandApproved || c1.DecisionSource != "manual" || c1.ManualDecidedAt == "" || c1.AutoDecision != "" {
		t.Fatalf("人工锁定字段不符: %+v", c1)
	}
	// 自动任务永不覆盖人工决定。
	res2, err := DecideCandidate(db, dir, DecisionRequest{CandidateID: id1, Action: DecisionReject, Source: "auto"})
	if !errors.Is(err, ErrManualDecisionLocksAuto) {
		t.Fatalf("人工锁定后自动决定应报 ErrManualDecisionLocksAuto: err=%v res=%+v", err, res2)
	}
	if res2.Reason != "manual_locked" || res2.NewStatus != store.CandApproved {
		t.Fatalf("锁定结果不符: %+v", res2)
	}
	c1b, _ := db.CandidateByID(id1)
	if c1b.Status != store.CandApproved || c1b.DecisionSource != "manual" || c1b.AutoDecision != "" {
		t.Fatalf("人工锁定被自动改写: %+v", c1b)
	}

	// 自动驳回（正收益≠；此处直接验证 reject 路径）。
	id2, _ := db.SaveCandidate(&store.Candidate{Kind: "d1rule", Status: store.CandProposed, Factors: "[]", Weights: "{}"})
	if err := db.UpdateCandidateBacktestProof(store.CandidateBacktestProof{
		CandidateID: id2, AdjBasis: "basis-1", B4DataVersion: "dv-1", B4Status: "ok",
	}); err != nil {
		t.Fatalf("UpdateCandidateBacktestProof(id2): %v", err)
	}
	res, err = DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id2, Action: DecisionReject, Source: "auto", BatchID: "b1",
		ExpectedBasis: "basis-1", ExpectedDataVersion: "dv-1",
	})
	if err != nil {
		t.Fatalf("自动驳回失败: %v", err)
	}
	if res.NewStatus != store.CandRejected || res.Source != "auto" {
		t.Fatalf("自动驳回结果不符: %+v", res)
	}
	c2, _ := db.CandidateByID(id2)
	if c2.Status != store.CandRejected || c2.DecisionSource != "auto" || c2.AutoDecision != store.CandAutoRejected ||
		c2.AutoDecidedAt == "" || c2.ManualDecidedAt != "" {
		t.Fatalf("自动驳回审计字段不符: %+v", c2)
	}

	// 自动通过但口径/数据版本前提不符 → 拒绝且状态不变。
	id3, _ := db.SaveCandidate(&store.Candidate{Kind: "d1rule", Status: store.CandProposed, Factors: "[]", Weights: "{}"})
	if err := db.UpdateCandidateBacktestProof(store.CandidateBacktestProof{
		CandidateID: id3, AdjBasis: "basis-old", B4DataVersion: "dv-old", B4Status: "ok",
	}); err != nil {
		t.Fatalf("UpdateCandidateBacktestProof: %v", err)
	}
	if _, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id3, Action: DecisionApprove, Source: "auto",
		ExpectedBasis: "basis-new", ExpectedDataVersion: "dv-new",
	}); err == nil {
		t.Fatal("口径不符的自动决定应报错")
	}
	c3, _ := db.CandidateByID(id3)
	if c3.Status != store.CandProposed || c3.DecisionSource != "" {
		t.Fatalf("前置失败不应推进状态: %+v", c3)
	}
	// 数据版本不符同样拒绝。
	if _, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id3, Action: DecisionApprove, Source: "auto",
		ExpectedBasis: "basis-old", ExpectedDataVersion: "dv-new",
	}); err == nil {
		t.Fatal("数据版本不符的自动决定应报错")
	}
	// 条件齐备后自动通过。
	res3, err := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id3, Action: DecisionApprove, Source: "auto",
		ExpectedBasis: "basis-old", ExpectedDataVersion: "dv-old",
	})
	if err != nil {
		t.Fatalf("自动通过失败: %v", err)
	}
	if res3.NewStatus != store.CandApproved {
		t.Fatalf("不可直接落盘类型自动通过终态应 approved: %+v", res3)
	}
	c3b, _ := db.CandidateByID(id3)
	if c3b.AutoDecision != store.CandAutoApproved || c3b.AutoDecidedAt == "" || c3b.DecisionSource != "auto" {
		t.Fatalf("自动通过审计字段不符: %+v", c3b)
	}

	// 非法动作 / 未知候选。
	if _, err := DecideCandidate(db, dir, DecisionRequest{CandidateID: id3, Action: "bogus"}); err == nil {
		t.Fatal("非法动作应报错")
	}
	if _, err := DecideCandidate(db, dir, DecisionRequest{CandidateID: 999999, Action: DecisionApprove}); err == nil {
		t.Fatal("未知候选应报错")
	}
	if _, err := DecideCandidate(nil, dir, DecisionRequest{CandidateID: id3, Action: DecisionApprove}); err == nil {
		t.Fatal("nil store 应报错")
	}

	// 可应用类型权重通过 → applied 且 applied_rules.json 落盘。
	id4, _ := db.SaveCandidate(&store.Candidate{
		Kind: "weights", Status: store.CandProposed, Factors: `["EP_ttm"]`,
		Weights: `{"EP_ttm":1.0}`, Horizon: 5,
	})
	res4, err := DecideCandidate(db, dir, DecisionRequest{CandidateID: id4, Action: DecisionApprove, Source: "manual"})
	if err != nil {
		t.Fatalf("权重通过失败: %v", err)
	}
	if res4.NewStatus != store.CandApplied || res4.AppliedKind != "weights" {
		t.Fatalf("权重通过终态不符: %+v", res4)
	}
	c4, _ := db.CandidateByID(id4)
	if c4.Status != store.CandApplied || c4.ManualDecidedAt == "" {
		t.Fatalf("权重人工通过字段不符: %+v", c4)
	}
}
