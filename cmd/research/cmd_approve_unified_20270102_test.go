// cmd_approve_unified_20270102_test.go — §500 A5：CLI approve/reject/grayscale 全部经统一
// 审批服务（人工锁/意图账/审计齐备），输出契约保持原锚文案。
package main

import (
	"path/filepath"
	"strconv"
	"testing"

	"quant-trading-v2/internal/store"
)

func cliApprovalCandidate(t *testing.T, db *store.DB, kind string) int64 {
	t.Helper()
	id, err := db.SaveCandidate(&store.Candidate{
		Kind: kind, Status: store.CandProposed,
		Factors: `["RDRatio"]`,
		Weights: `{"weights":{"RDRatio":1.0},"directions":{"RDRatio":1},"buy_threshold":70}`,
		Params:  `{"shadow":false}`, Horizon: 5,
	})
	if err != nil || id <= 0 {
		t.Fatalf("SaveCandidate: id=%d err=%v", id, err)
	}
	return id
}

func TestCmdApproveUnifiedGrayscale(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id := cliApprovalCandidate(t, db, "pattern")
	// 成功路径不触发 log.Fatalf（log.Fatalf 会 os.Exit，失败路径由 DecideCandidate 的
	// 单元级用例覆盖；这里锁 CLI 成功路径的落账等价性 A5）。
	cmdApprove(db, []string{"--action", "grayscale", itoa(id)}, dir)
	c, err := db.CandidateByID(id)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	if c.Status != "grayscale" {
		t.Fatalf("CLI 灰度应落 grayscale, got %s", c.Status)
	}
	if c.DecisionSource != "manual" || c.ManualDecidedAt == "" {
		t.Fatalf("CLI 灰度必须带人工锁, got %+v", c)
	}
	rows, err := db.QueryResearchDecisionIntents(id, "grayscale")
	if err != nil || len(rows) == 0 || rows[0].State != store.ResearchIntentDone {
		t.Fatalf("CLI 灰度必须写意图账, rows=%+v err=%v", rows, err)
	}
}

func TestCmdApproveUnifiedReject(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id := cliApprovalCandidate(t, db, "factor")
	cmdApprove(db, []string{"--action", "reject", itoa(id)}, dir)
	c, _ := db.CandidateByID(id)
	if c.Status != "rejected" || c.DecisionSource != "manual" || c.ManualDecidedAt == "" {
		t.Fatalf("CLI 驳回应落 rejected+人工锁, got %+v", c)
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
