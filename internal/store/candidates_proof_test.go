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

// TestCandidateBacktestProofClearsStaleAutoDecision 验证 B4 证明实质变化时清理陈旧自动裁决，
// 同口径幂等写回不误清，人工锁定（decision_source=manual 或 manual_decided_at 非空）永久保护。
func TestCandidateBacktestProofClearsStaleAutoDecision(t *testing.T) {
	db := openTestDB(t)
	cid, err := db.SaveCandidate(&Candidate{Kind: "factor", Status: CandProposed, AvgExcess: 0.01})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	base := CandidateBacktestProof{
		CandidateID: cid, AvgExcess: 0.02, AdjBasis: "basis-A", B4DataVersion: "dv-1",
		B4AuditRunID: "audit-1", B4Status: "ok", B4Horizon: 5,
		B4CompletedAt: "2026-12-27 10:00:00", RerunBatchID: "batch-1",
	}
	if err := db.UpdateCandidateBacktestProof(base); err != nil {
		t.Fatalf("初始证明写回: %v", err)
	}
	// 先建立有效的自动裁决与细因。
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: cid, AutoDecision: CandAutoApproved, AutoDecisionReason: "auto_ok",
		AutoDecidedAt: "2026-12-27 10:01:00",
	}); err != nil {
		t.Fatalf("写自动裁决: %v", err)
	}
	// 同口径/版本/审计/批次/状态不变的重复写回不得清掉有效裁决。
	same := base
	same.AvgExcess = 0.025
	if err := db.UpdateCandidateBacktestProof(same); err != nil {
		t.Fatalf("同口径写回: %v", err)
	}
	c, _ := db.CandidateByID(cid)
	if c.AutoDecision != CandAutoApproved || c.AutoDecidedAt == "" || c.AutoDecisionReason != "auto_ok" {
		t.Fatalf("同口径写回误清自动裁决: %+v", c)
	}
	// 口径变化 → 清空自动裁决三列。
	changed := base
	changed.AdjBasis = "basis-B"
	if err := db.UpdateCandidateBacktestProof(changed); err != nil {
		t.Fatalf("口径变化写回: %v", err)
	}
	c, _ = db.CandidateByID(cid)
	if c.AutoDecision != "" || c.AutoDecidedAt != "" || c.AutoDecisionReason != "" {
		t.Fatalf("口径变化未清旧自动裁决: %+v", c)
	}
	// 数据版本变化（先恢复自动裁决）→ 清空。
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: cid, AutoDecision: CandAutoApproved, AutoDecisionReason: "r2", AutoDecidedAt: "t2",
	}); err != nil {
		t.Fatalf("恢复自动裁决: %v", err)
	}
	dvChanged := changed
	dvChanged.B4DataVersion = "dv-2"
	if err := db.UpdateCandidateBacktestProof(dvChanged); err != nil {
		t.Fatalf("数据版本变化写回: %v", err)
	}
	c, _ = db.CandidateByID(cid)
	if c.AutoDecision != "" || c.AutoDecisionReason != "" {
		t.Fatalf("数据版本变化未清旧自动裁决: %+v", c)
	}
	// b4_status 非 ok → ok 也要清空。
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: cid, AutoDecision: CandAutoRejected, AutoDecisionReason: "r3", AutoDecidedAt: "t3",
	}); err != nil {
		t.Fatalf("恢复自动裁决 2: %v", err)
	}
	failed := dvChanged
	failed.B4Status = "failed"
	if err := db.UpdateCandidateBacktestProof(failed); err != nil {
		t.Fatalf("状态失败写回: %v", err)
	}
	dvChanged.B4Status = "ok"
	if err := db.UpdateCandidateBacktestProof(dvChanged); err != nil {
		t.Fatalf("状态恢复写回: %v", err)
	}
	c, _ = db.CandidateByID(cid)
	if c.AutoDecision != "" || c.AutoDecisionReason != "" || c.AutoDecidedAt != "" {
		t.Fatalf("b4_status 由非 ok 变 ok 未清旧自动裁决: %+v", c)
	}

	// 人工锁（decision_source=manual）不被证明写回清除。
	manualID, _ := db.SaveCandidate(&Candidate{Kind: "factor", Status: CandProposed, AvgExcess: 0.01})
	mp := base
	mp.CandidateID = manualID
	if err := db.UpdateCandidateBacktestProof(mp); err != nil {
		t.Fatalf("人工锁初始证明: %v", err)
	}
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: manualID, DecisionSource: "manual", ManualDecidedAt: "2026-12-27 10:02:00",
		AutoDecision: CandAutoApproved, AutoDecisionReason: "manual_keep", AutoDecidedAt: "2026-12-27 10:02:00",
	}); err != nil {
		t.Fatalf("人工锁写回: %v", err)
	}
	mp2 := mp
	mp2.AdjBasis = "basis-manual-changed"
	if err := db.UpdateCandidateBacktestProof(mp2); err != nil {
		t.Fatalf("人工锁证明变化: %v", err)
	}
	mc, _ := db.CandidateByID(manualID)
	if mc.AutoDecision != CandAutoApproved || mc.AutoDecisionReason != "manual_keep" || mc.AutoDecidedAt == "" {
		t.Fatalf("decision_source=manual 的人工锁被误清: %+v", mc)
	}
	// 仅 manual_decided_at 非空（decision_source 为空）同样受保护。
	manual2, _ := db.SaveCandidate(&Candidate{Kind: "factor", Status: CandProposed, AvgExcess: 0.01})
	mp.CandidateID = manual2
	if err := db.UpdateCandidateBacktestProof(mp); err != nil {
		t.Fatalf("manual_decided_at 初始证明: %v", err)
	}
	if err := db.UpdateCandidateDecisionAudit(CandidateDecisionAudit{
		CandidateID: manual2, ManualDecidedAt: "2026-12-27 10:03:00",
		AutoDecision: CandAutoRejected, AutoDecisionReason: "manual_time_keep", AutoDecidedAt: "2026-12-27 10:03:00",
	}); err != nil {
		t.Fatalf("manual_decided_at 写回: %v", err)
	}
	mp2.CandidateID = manual2
	if err := db.UpdateCandidateBacktestProof(mp2); err != nil {
		t.Fatalf("manual_decided_at 证明变化: %v", err)
	}
	mc2, _ := db.CandidateByID(manual2)
	if mc2.AutoDecision != CandAutoRejected || mc2.AutoDecisionReason != "manual_time_keep" {
		t.Fatalf("manual_decided_at 人工锁被误清: %+v", mc2)
	}
}

// TestSkippedRecordDoesNotBlockReAdjudication 验证 skipped 留档不会永久锁死同元组重裁，
// 且真正成功的 approved/applied/rejected 决策仍保持幂等不重复动作。
func TestSkippedRecordDoesNotBlockReAdjudication(t *testing.T) {
	db := openTestDB(t)
	cid, err := db.SaveCandidate(&Candidate{Kind: "factor", Status: CandProposed, AvgExcess: 0.01})
	if err != nil {
		t.Fatalf("SaveCandidate: %v", err)
	}
	sk := CandidateAutoDecision{
		BatchID: "b-skip", CandidateID: cid, AdjBasis: "basis", DataVersion: "dv",
		AuditRunID: "audit", Horizon: 5, AvgExcess: 0.01, Action: AutoActSkipped,
		SkipReason: SkipIneligible, OldStatus: CandProposed, NewStatus: CandProposed,
		CreatedAt: "2026-12-27 11:00:00", Status: "skipped", Reason: "batch_missing",
	}
	if ins, err := db.RecordAutoDecision(sk); err != nil || !ins {
		t.Fatalf("skipped 首次留档 ins=%v err=%v", ins, err)
	}
	if ok, err := db.HasSuccessfulAutoDecision("b-skip", cid, "basis", "dv"); err != nil || ok {
		t.Fatalf("skipped 不应视为成功决策: ok=%v err=%v", ok, err)
	}
	skRow, _ := db.AutoDecisionRow("b-skip", cid, "basis", "dv")
	if skRow == nil || skRow.Status != "skipped" || skRow.Reason != "batch_missing" {
		t.Fatalf("skipped 行字段不符: %+v", skRow)
	}
	// 证明补齐后同元组可重裁：覆盖 skipped 行为 applied 成功行。
	okRow := sk
	okRow.Action = AutoActApplied
	okRow.SkipReason = ""
	okRow.NewStatus = CandApplied
	okRow.Status = "ok"
	okRow.Reason = ""
	okRow.MetricKind = "b4"
	if ins, err := db.RecordAutoDecision(okRow); err != nil || !ins {
		t.Fatalf("skipped 后重裁应覆盖 ins=%v err=%v", ins, err)
	}
	if ok, err := db.HasSuccessfulAutoDecision("b-skip", cid, "basis", "dv"); err != nil || !ok {
		t.Fatalf("重裁成功后应命中幂等: ok=%v err=%v", ok, err)
	}
	row, _ := db.AutoDecisionRow("b-skip", cid, "basis", "dv")
	if row == nil || row.Action != AutoActApplied || row.NewStatus != CandApplied || row.Status != "ok" {
		t.Fatalf("重裁后行不符: %+v", row)
	}
	// 已成功决策（approved/applied/rejected）后同元组不允许再次覆盖。
	again := okRow
	again.Action = AutoActRejected
	again.NewStatus = CandRejected
	if ins, err := db.RecordAutoDecision(again); err != nil || ins {
		t.Fatalf("已决策行应幂等跳过 ins=%v err=%v", ins, err)
	}
	row2, _ := db.AutoDecisionRow("b-skip", cid, "basis", "dv")
	if row2 == nil || row2.Action != AutoActApplied {
		t.Fatalf("已决策行被覆盖: %+v", row2)
	}
}
