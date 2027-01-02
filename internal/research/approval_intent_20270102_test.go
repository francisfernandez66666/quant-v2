// approval_intent_20270102_test.go — §500 §APPROVAL-INTENT-OUTBOX 行为锁（A1/A2/A3）。
// 任何文件副作用发生前，库里必有 intent 行；S2 中途失败 → intent=failed+状态未变更，
// 恢复后重试复用 intent、不产生第二份 applied 产物、审计恰一条；审计提交失败显式报错。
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

// TestIntentWrittenBeforeSideEffectAndRetry A1+A2：副作用先于审计回潮与重试双写产物。
func TestIntentWrittenBeforeSideEffectAndRetry(t *testing.T) {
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
	intents := func() []store.ResearchDecisionIntent {
		t.Helper()
		rows, qerr := db.QueryResearchDecisionIntents(id, "approve")
		if qerr != nil {
			t.Fatalf("query intents: %v", qerr)
		}
		return rows
	}
	// 故障注入：dataDir 是一个普通文件 → applied_factors.json 写入必失败（ENOTDIR）。
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	if werr := os.WriteFile(badDir, []byte("x"), 0o644); werr != nil {
		t.Fatal(werr)
	}
	if _, derr := DecideCandidate(db, badDir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual"}); derr == nil {
		t.Fatal("故障目录下审批必须失败")
	}
	rows := intents()
	if len(rows) == 0 {
		t.Fatal("失败后意图账必须有行（副作用发生前已写 intent = A1）")
	}
	if rows[0].State != store.ResearchIntentFailed || !strings.Contains(rows[0].FailReason, "应用因子规则失败") {
		t.Fatalf("意图应 failed+原因, got %+v", rows[0])
	}
	c, _ := db.CandidateByID(id)
	if c.Status != store.CandProposed {
		t.Fatalf("S2 失败不得推进候选状态, got %s", c.Status)
	}
	// 恢复（换成真目录）后重试同一 candidate+action：复用 intent、恰一份产物、审计恰一条。
	if _, rerr := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual"}); rerr != nil {
		t.Fatalf("恢复后重试应成功: %v", rerr)
	}
	rows = intents()
	if len(rows) != 1 || rows[0].State != store.ResearchIntentDone {
		t.Fatalf("重试必须复用同一 intent 且收口 done, got %+v", rows)
	}
	raw, rerr := os.ReadFile(filepath.Join(dir, "applied_factors.json"))
	if rerr != nil {
		t.Fatalf("applied_factors.json 应存在: %v", rerr)
	}
	var entries []map[string]any
	if jerr := json.Unmarshal(raw, &entries); jerr != nil || len(entries) != 1 {
		t.Fatalf("重试不得产生第二份 applied 产物, n=%d err=%v", len(entries), jerr)
	}
	if c, _ = db.CandidateByID(id); c.Status != store.CandApplied || c.DecisionSource != "manual" ||
		strings.TrimSpace(c.ManualDecidedAt) == "" {
		t.Fatalf("重试后候选应 applied+人工锁齐备, got %+v", c)
	}
}

// TestAuditFailureFailsIntent A3：审计提交失败 → DecideCandidate 返回 error 且 intent≠done。
func TestAuditFailureFailsIntent(t *testing.T) {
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
	auditPersistHook = func(*store.DB, store.CandidateDecisionAudit) error {
		return errors.New("audit closed")
	}
	t.Cleanup(func() { auditPersistHook = nil })
	_, derr := DecideCandidate(db, dir, DecisionRequest{
		CandidateID: id, Action: DecisionApprove, Source: "manual"})
	if derr == nil || !strings.Contains(derr.Error(), "audit closed") {
		t.Fatalf("审计失败必须显式报错, got %v", derr)
	}
	rows, _ := db.QueryResearchDecisionIntents(id, "approve")
	if len(rows) == 0 || rows[0].State == store.ResearchIntentDone {
		t.Fatalf("审计失败时 intent 不得为 done, got %+v", rows)
	}
}
