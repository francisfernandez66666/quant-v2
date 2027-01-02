// Package store — store_research_intent.go §500 §APPROVAL-INTENT-OUTBOX（2027-01-02）。
//
// 审批决策的 append-only 意图账（outbox）：任何文件副作用发生前，库里必须先有
// state∈{pending,executing} 的 intent 行；任一步失败落 failed+fail_reason，成功落 done。
// 幂等键 = 同 candidate 同 action 存在 pending/executing intent 时复用不再新建（重试
// 从副作用步幂等续跑，不产生第二份 applied 产物、不重复写审计）。
// English: §500 — append-only decision-intent outbox; written BEFORE any side effect,
// advanced through pending/executing → done/failed, idempotently reused on retry.
package store

import (
	"database/sql"
	"errors"
)

// ResearchDecisionIntent 审批决策意图行（append-only，状态只前进）。
type ResearchDecisionIntent struct {
	ID            int64
	CandidateID   int64
	Action        string
	Source        string
	RuleArm       string
	State         string // pending | executing | done | failed
	Attempt       int
	SideEffectLog string
	FailReason    string
}

// 研究决策意图的状态字面量（与 CHECK 约束一致）。
const (
	ResearchIntentPending   = "pending"
	ResearchIntentExecuting = "executing"
	ResearchIntentDone      = "done"
	ResearchIntentFailed    = "failed"
)

// ensureResearchDecisionIntentsSchema 幂等建表 + (candidate_id, state) 索引（惰性 DDL）。
func (d *DB) ensureResearchDecisionIntentsSchema() error {
	_, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS research_decision_intents (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		candidate_id INTEGER NOT NULL,
		action TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT 'manual',
		rule_arm TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','executing','done','failed')),
		attempt INTEGER NOT NULL DEFAULT 0,
		side_effect_log TEXT NOT NULL DEFAULT '',
		fail_reason TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`)
	if err != nil {
		return err
	}
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_research_intent_candidate_state
		ON research_decision_intents(candidate_id, state)`)
	return err
}

// UpsertResearchDecisionIntent §500 S1：写 pending intent；同 candidate+action 已有
// pending/executing 行时**复用**（attempt+1，不新建）——重试从副作用步幂等续跑。
// 返回 (intentID, reused, error)。
func (d *DB) UpsertResearchDecisionIntent(in ResearchDecisionIntent) (int64, bool, error) {
	if in.CandidateID <= 0 || in.Action == "" {
		return 0, false, errors.New("store: bad research decision intent")
	}
	var existing int64
	// §500 A2：同 candidate+action 存在 pending/executing/**failed** 行时复用（failed 行
	// 被重试激活回 pending→executing，attempt+1）——重试绝不另开新意图行；done 行不复用
	// （同键的后续新决策是新一次意图，正常新建）。
	err := d.db.QueryRow(`SELECT id FROM research_decision_intents
		WHERE candidate_id=? AND action=? AND state IN ('pending','executing','failed')
		ORDER BY id DESC LIMIT 1`, in.CandidateID, in.Action).Scan(&existing)
	if err == nil {
		if _, uerr := d.db.Exec(`UPDATE research_decision_intents
			SET attempt=attempt+1, fail_reason='', updated_at=strftime('%Y-%m-%dT%H:%M:%S+08:00','now')
			WHERE id=?`, existing); uerr != nil {
			return 0, false, uerr
		}
		return existing, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	res, ierr := d.db.Exec(`INSERT INTO research_decision_intents
		(candidate_id, action, source, rule_arm, state, attempt, created_at, updated_at)
		VALUES (?,?,?,?,?,0,strftime('%Y-%m-%dT%H:%M:%S+08:00','now'),strftime('%Y-%m-%dT%H:%M:%S+08:00','now'))`,
		in.CandidateID, in.Action, in.Source, in.RuleArm, ResearchIntentPending)
	if ierr != nil {
		return 0, false, ierr
	}
	id, ierr := res.LastInsertId()
	return id, false, ierr
}

// UpdateResearchDecisionIntent §500 状态推进（executing/done/failed）与失败原因/产物指纹账。
func (d *DB) UpdateResearchDecisionIntent(id int64, state, failReason, sideEffectLog string) error {
	_, err := d.db.Exec(`UPDATE research_decision_intents
		SET state=?, fail_reason=?, side_effect_log=?,
		    updated_at=strftime('%Y-%m-%dT%H:%M:%S+08:00','now')
		WHERE id=?`, state, failReason, sideEffectLog, id)
	return err
}

// QueryResearchDecisionIntents 按 candidate+action 读意图行（升序；审计/测试用）。
func (d *DB) QueryResearchDecisionIntents(candidateID int64, action string) ([]ResearchDecisionIntent, error) {
	rows, err := d.db.Query(`SELECT id, candidate_id, action, source, rule_arm, state, attempt,
		side_effect_log, fail_reason FROM research_decision_intents
		WHERE candidate_id=? AND action=? ORDER BY id ASC`, candidateID, action)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ResearchDecisionIntent
	for rows.Next() {
		var r ResearchDecisionIntent
		if err := rows.Scan(&r.ID, &r.CandidateID, &r.Action, &r.Source, &r.RuleArm,
			&r.State, &r.Attempt, &r.SideEffectLog, &r.FailReason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
