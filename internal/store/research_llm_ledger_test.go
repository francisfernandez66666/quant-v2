// research_llm_ledger_test.go §TQ-LLM-GOV（2026-12-30）：语料首见账本只插不改。
package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestResearchCorpusLedgerFirstInsertImmutable 相同 hash 幂等；不同 hash 冲突；
// UPDATE/DELETE 被触发器拒绝，首见行保持原值。
func TestResearchCorpusLedgerFirstInsertImmutable(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	e := ResearchCorpusEntry{
		CorpusID: "pub-news-001", FirstSeenAt: "2026-12-30 09:00:00",
		SourceHash: "src-hash-a", SourceSnapshotHash: "snap-hash-a",
		ModelID: "model-x@1.2", PromptHash: "prompt-a", ParserVersion: "v3",
		DeployDay: "2026-12-30",
	}
	if err := db.RecordResearchCorpusFirstSeen(e); err != nil {
		t.Fatalf("首次记录失败: %v", err)
	}
	if err := db.RecordResearchCorpusFirstSeen(e); err != nil {
		t.Fatalf("同 hash 幂等应成功: %v", err)
	}
	diff := e
	diff.SourceHash = "src-hash-b"
	if err := db.RecordResearchCorpusFirstSeen(diff); !errors.Is(err, ErrResearchCorpusConflict) {
		t.Fatalf("不同 hash 应冲突: %v", err)
	}
	diff2 := e
	diff2.PromptHash = "prompt-b"
	if err := db.RecordResearchCorpusFirstSeen(diff2); !errors.Is(err, ErrResearchCorpusConflict) {
		t.Fatalf("不同 prompt hash 应冲突: %v", err)
	}
	for _, q := range []string{
		`UPDATE research_llm_corpus_ledger SET source_hash='hack' WHERE corpus_id='pub-news-001'`,
		`DELETE FROM research_llm_corpus_ledger WHERE corpus_id='pub-news-001'`,
	} {
		if _, err := db.db.Exec(q); err == nil || !strings.Contains(strings.ToLower(err.Error()), "immutable") {
			t.Fatalf("触发器未拒绝 %q: %v", q, err)
		}
	}
	got, err := db.GetResearchCorpusEntry("pub-news-001")
	if err != nil || got == nil || *got != e {
		t.Fatalf("首见行被修改: got=%+v err=%v want=%+v", got, err, e)
	}
	// 缺必填字段拒绝。
	bad := e
	bad.CorpusID = ""
	if err := db.RecordResearchCorpusFirstSeen(bad); err == nil {
		t.Fatal("缺 corpus_id 应拒绝")
	}
}
