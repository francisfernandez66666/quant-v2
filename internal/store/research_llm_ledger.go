// research_llm_ledger.go §TQ-LLM-GOV（2026-12-30）：研究专用 LLM 公开语料首见哈希账本。
//
// 只记录公开语料 hash/版本元数据（不存账户、身份、持仓）；只允许首次 INSERT，
// 相同 corpus_id+相同 hash 幂等，内容不同返回冲突；UPDATE/DELETE 由数据库触发器拒绝。
// English: immutable first-seen ledger for public research corpus metadata (INSERT-only).
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// ErrResearchCorpusConflict 同 corpus_id 内容不同或试图覆写首见值时的冲突错误。
var ErrResearchCorpusConflict = errors.New("store: research corpus ledger conflict")

// ResearchCorpusEntry 公开研究语料首见记录。
type ResearchCorpusEntry struct {
	CorpusID           string `json:"corpus_id"`
	FirstSeenAt        string `json:"first_seen_at"`
	SourceHash         string `json:"source_hash"`
	SourceSnapshotHash string `json:"source_snapshot_hash"`
	ModelID            string `json:"model_id"`
	PromptHash         string `json:"prompt_hash"`
	ParserVersion      string `json:"parser_version"`
	DeployDay          string `json:"deploy_day"`
}

// RecordResearchCorpusFirstSeen 记录语料首次出现；同 corpus_id 字段完全一致幂等返回 nil，
// 任一字段不同返回 ErrResearchCorpusConflict；禁止更新已落首见行。
// English: insert first-seen row; exact duplicate is idempotent, any mismatch conflicts.
func (d *DB) RecordResearchCorpusFirstSeen(e ResearchCorpusEntry) error {
	if e.CorpusID == "" || e.FirstSeenAt == "" || e.SourceHash == "" || e.SourceSnapshotHash == "" ||
		e.ModelID == "" || e.PromptHash == "" || e.ParserVersion == "" || e.DeployDay == "" {
		return fmt.Errorf("%w: missing required field", ErrResearchCorpusConflict)
	}
	_, err := d.db.Exec(`INSERT INTO research_llm_corpus_ledger
		(corpus_id, first_seen_at, source_hash, source_snapshot_hash, model_id, prompt_hash, parser_version, deploy_day)
		VALUES (?,?,?,?,?,?,?,?)`,
		e.CorpusID, e.FirstSeenAt, e.SourceHash, e.SourceSnapshotHash, e.ModelID, e.PromptHash, e.ParserVersion, e.DeployDay)
	if err == nil {
		return nil
	}
	existing, gerr := d.GetResearchCorpusEntry(e.CorpusID)
	if gerr != nil || existing == nil {
		return fmt.Errorf("record research corpus: %w", err)
	}
	if *existing == e {
		return nil
	}
	return ErrResearchCorpusConflict
}

// GetResearchCorpusEntry 读取语料首见记录（不存在返回 nil,nil）。
func (d *DB) GetResearchCorpusEntry(corpusID string) (*ResearchCorpusEntry, error) {
	row := d.db.QueryRow(`SELECT corpus_id, first_seen_at, source_hash, source_snapshot_hash,
		model_id, prompt_hash, parser_version, deploy_day
		FROM research_llm_corpus_ledger WHERE corpus_id=?`, corpusID)
	var e ResearchCorpusEntry
	if err := row.Scan(&e.CorpusID, &e.FirstSeenAt, &e.SourceHash, &e.SourceSnapshotHash,
		&e.ModelID, &e.PromptHash, &e.ParserVersion, &e.DeployDay); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}
