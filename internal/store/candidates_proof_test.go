// candidates_proof_test.go §5.17.2 B4 证明字段写回与自动裁决留档幂等测试。
// English: tests for candidate B4 proof write-back and idempotent auto-decision ledger.
package store

import "testing"

// TestCandidateBacktestProofAndAutoDecision 验证证明字段单事务写回不碰人工状态，
// 自动裁决留档按 (batch, candidate, basis, data_version) 幂等且允许失败行重试。
func TestCandidateBacktestProofAndAutoDecision(t *testing.T) {
	db := openTestDB(t)
	cid, err := db.SaveCandidate(&Candidate{
		Kind: "factor", Status: CandProposed, AvgExcess: 0.01,
		Horizon: 5, Reason: "旧原因", Factors: `["EP"]`,
	})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	// B4 证明写回：更新 avg_excess/reason 与 b4_*/adj_basis/rerun_batch_id，不改变 status。
	proof := CandidateBacktestProof{
		CandidateID: cid, AvgExcess: 0.0234,
		Reason:   "旧原因 | 反推坏复权股=0 反推未验证行=0",
		AdjBasis: "hfq-forward-fill-2:dv=dv-1:ev=01234567", B4DataVersion: "dv-1",
		B4AuditRunID: "audit-1", B4Status: "ok",
		B4BadAdjStocks: 0, B4SkippedEventsBadAdj: 0, B4Horizon: 5,
		B4CompletedAt: "2026-12-26 12:00:00", RerunBatchID: "batch-A",
	}
	if err := db.UpdateCandidateBacktestProof(proof); err != nil {
		t.Fatalf("UpdateCandidateBacktestProof: %v", err)
	}
	c, err := db.CandidateByID(cid)
	if err != nil {
		t.Fatalf("CandidateByID: %v", err)
	}
	if c.Status != CandProposed || c.AvgExcess != 0.0234 || c.AdjBasis != proof.AdjBasis ||
		c.B4DataVersion != "dv-1" || c.B4AuditRunID != "audit-1" || c.B4Status != "ok" ||
		c.B4Horizon != 5 || c.RerunBatchID != "batch-A" || c.B4CompletedAt != proof.B4CompletedAt {
		t.Fatalf("B4 证明字段未正确写回或污染了人工状态: %+v", c)
	}
	if c.Reason != proof.Reason {
		t.Fatalf("reason=%q 期望 %q", c.Reason, proof.Reason)
	}
	// 空 reason 保留旧原因；未知候选报错。
	if err := db.UpdateCandidateBacktestProof(CandidateBacktestProof{CandidateID: cid, AvgExcess: 0.02, AdjBasis: "x", B4Status: "failed"}); err != nil {
		t.Fatalf("UpdateCandidateBacktestProof 空 reason: %v", err)
	}
	c2, _ := db.CandidateByID(cid)
	if c2.Reason != proof.Reason {
		t.Fatalf("空 reason 不应清空旧原因: %q", c2.Reason)
	}
	if err := db.UpdateCandidateBacktestProof(CandidateBacktestProof{CandidateID: 999999}); err == nil {
		t.Fatal("不存在的候选应报错")
	}
	// 自动裁决审计写回。
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: cid, DecisionSource: "auto", AutoDecision: CandAutoApproved, AutoDecidedAt: "2026-12-26 12:05:00",
	}); err != nil {
		t.Fatalf("UpdateCandidateDecisionAudit: %v", err)
	}
	c3, _ := db.CandidateByID(cid)
	if c3.DecisionSource != "auto" || c3.AutoDecision != CandAutoApproved || c3.AutoDecidedAt == "" || c3.ManualDecidedAt != "" {
		t.Fatalf("自动裁决审计字段不符: %+v", c3)
	}
	// 留档幂等：成功后同元组再次写入任何动作都不改变原行。
	dec := CandidateAutoDecision{
		BatchID: "batch-A", CandidateID: cid, AdjBasis: proof.AdjBasis, DataVersion: "dv-1",
		AuditRunID: "audit-1", Horizon: 5, AvgExcess: 0.0234, Action: AutoActApplied,
		OldStatus: CandProposed, NewStatus: CandApplied, AppliedKind: "factor", CreatedAt: "2026-12-26 12:06:00",
	}
	inserted, err := db.RecordAutoDecision(dec)
	if err != nil || !inserted {
		t.Fatalf("首次留档 inserted=%v err=%v", inserted, err)
	}
	ok, err := db.HasSuccessfulAutoDecision("batch-A", cid, proof.AdjBasis, "dv-1")
	if err != nil || !ok {
		t.Fatalf("HasSuccessfulAutoDecision=%v err=%v", ok, err)
	}
	dec2 := dec
	dec2.Action = AutoActRejected
	dec2.NewStatus = CandRejected
	inserted2, err := db.RecordAutoDecision(dec2)
	if err != nil || inserted2 {
		t.Fatalf("重复留档应 inserted=false: inserted=%v err=%v", inserted2, err)
	}
	row, err := db.AutoDecisionRow("batch-A", cid, proof.AdjBasis, "dv-1")
	if err != nil || row == nil || row.Action != AutoActApplied || row.NewStatus != CandApplied {
		t.Fatalf("成功后原行被改写: %+v err=%v", row, err)
	}
	// 失败记录允许同元组重试更新为成功。
	cid2, _ := db.SaveCandidate(&Candidate{Kind: "factor", Status: CandProposed, AvgExcess: 0.01})
	fail := CandidateAutoDecision{
		BatchID: "batch-A", CandidateID: cid2, AdjBasis: proof.AdjBasis, DataVersion: "dv-1",
		AuditRunID: "audit-1", Horizon: 5, AvgExcess: 0.01, Action: AutoActSkipped,
		SkipReason: "decision_failed", OldStatus: CandProposed, NewStatus: CandProposed,
		CreatedAt: "2026-12-26 12:07:00", Status: "error", Error: "boom",
	}
	if inserted, err := db.RecordAutoDecision(fail); err != nil || !inserted {
		t.Fatalf("失败留档 inserted=%v err=%v", inserted, err)
	}
	if ok, _ := db.HasSuccessfulAutoDecision("batch-A", cid2, proof.AdjBasis, "dv-1"); ok {
		t.Fatal("失败行不应被视为成功幂等")
	}
	rowF, _ := db.AutoDecisionRow("batch-A", cid2, proof.AdjBasis, "dv-1")
	if rowF == nil || rowF.Status != "error" || rowF.Error != "boom" {
		t.Fatalf("失败行字段不符: %+v", rowF)
	}
	succ := fail
	succ.Status = "ok"
	succ.Error = ""
	succ.Action = AutoActApproved
	succ.NewStatus = CandApproved
	if inserted, err := db.RecordAutoDecision(succ); err != nil || !inserted {
		t.Fatalf("失败后重试应更新 inserted=%v err=%v", inserted, err)
	}
	rowS, _ := db.AutoDecisionRow("batch-A", cid2, proof.AdjBasis, "dv-1")
	if rowS == nil || rowS.Status != "ok" || rowS.Action != AutoActApproved || rowS.NewStatus != CandApproved {
		t.Fatalf("重试成功行不符: %+v", rowS)
	}
	// 非法 action 拒绝。
	if _, err := db.RecordAutoDecision(CandidateAutoDecision{
		BatchID: "b", CandidateID: cid2, AdjBasis: "a", DataVersion: "d", Action: "bogus",
	}); err == nil {
		t.Fatal("非法 action 应报错")
	}
	// 列表按 batch 过滤。
	list, err := db.ListAutoDecisions("batch-A")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAutoDecisions batch-A len=%d err=%v", len(list), err)
	}
	other, err := db.ListAutoDecisions("batch-none")
	if err != nil || len(other) != 0 {
		t.Fatalf("ListAutoDecisions 空 batch len=%d err=%v", len(other), err)
	}
}
