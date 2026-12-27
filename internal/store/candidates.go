// 研究候选库（B5）：优化器产出的候选 → 人工审批 → 应用。
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"quant-trading-v2/internal/cntime"
	"sort"
	"strings"
	"sync"
)

// Candidate 一条研究候选（待审批的战法/因子参数改动）。
// （Candidate is one research candidate awaiting approval.）
type Candidate struct {
	ID        int64   `json:"id"`         // 自增 ID
	CreatedAt string  `json:"created_at"` // 创建时间
	Kind      string  `json:"kind"`       // weights | d1rule | factor | depth（候选类型）
	Status    string  `json:"status"`     // proposed | approved | rejected | applied | grayscale（待审/通过/拒绝/已应用/灰度）
	Factors   string  `json:"factors"`    // 因子 JSON 数组
	Weights   string  `json:"weights"`    // 权重 JSON 对象
	Metric    float64 `json:"metric"`     // 指标
	ICMean    float64 `json:"ic_mean"`    // IC均值
	IR        float64 `json:"ir"`         // ICIR（信息比率）
	AvgExcess float64 `json:"avg_excess"` // 平均超额收益
	Horizon   int     `json:"horizon"`    // 周期
	Reason    string  `json:"reason"`     // 原因
	// Guard §C2 护栏档位：strong/standard/weak/reject（前端分级色标；审批面随档位放行）。
	Guard string `json:"guard"`
	// Params §C4 参数快照：{start,end,h,variant,top_n,min_ir,min_days,…} JSON，精确复现审批时的战法。
	Params string `json:"params"`
	// Fidelity §0926E2E-12A 输入保真水印：该候选的评估输入与实盘口径的已知分叉（人读文案，
	// 生成端统一取 FidelityDailyKApprox 常量）。回放结论是审批依据，"近似"必须进数据结构
	// 随候选终身流转（列表/详情/云端推送），而不是躺在文档里等审批人自己去翻。
	// English: input-fidelity watermark — the known divergence between the replay input and
	// live semantics, shipped inside the candidate record instead of only in docs.
	Fidelity string `json:"fidelity"`

	// §5.17.2 B4 重跑证明：自动裁决只采信"当前完整动态 tag + 当前数据版本 + formal full ok 审计"
	// 下由 B4 实际跑完的主指标。旧口径/旧版本/失败 B4 的字段不满足资格，自动任务必须跳过。
	AdjBasis              string `json:"adj_basis"`
	B4DataVersion         string `json:"b4_data_version"`
	B4AuditRunID          string `json:"b4_audit_run_id"`
	B4Status              string `json:"b4_status"`
	B4BadAdjStocks        int    `json:"b4_bad_adj_stocks"`
	B4SkippedEventsBadAdj int    `json:"b4_skipped_events_bad_adj"`
	B4Horizon             int    `json:"b4_horizon"`
	B4CompletedAt         string `json:"b4_completed_at"`
	RerunBatchID          string `json:"rerun_batch_id"`
	// 裁决审计列：人工成功决定写 decision_source='manual' + manual_decided_at（锁定自动任务）；
	// 自动任务写 auto_decision/auto_decided_at（固定枚举 auto_approved/auto_rejected/skipped_*）。
	DecisionSource  string `json:"decision_source"`
	ManualDecidedAt string `json:"manual_decided_at"`
	AutoDecision    string `json:"auto_decision"`
	// AutoDecisionReason 自动裁决细因（仅入库可读原因；空串表示无）。
	AutoDecisionReason string `json:"auto_decision_reason"`
	AutoDecidedAt      string `json:"auto_decided_at"`
}

// FidelityDailyKApprox 标准水印文案（生成端唯一出处）。
// §0926E2E-12 二复核定性：genericReplayExit 与实盘共用同一出口，分叉在输入侧——
// 日K近似下 n_shape 尾盘 14:57 门控结构性无法触发（replay.go 注释自认），
// tradingMinutesElapsed 为回放侧本地副本。
const FidelityDailyKApprox = "近似输入：日K回放。尾盘 14:57 门控在日K口径下结构性无法触发；交易分钟数为回放侧本地近似。回放结论≠实盘预期，审批需人工核对边界。"

// 候选常见状态。
const (
	CandProposed  = "proposed"
	CandApproved  = "approved"
	CandRejected  = "rejected"
	CandApplied   = "applied"
	CandGrayscale = "grayscale"
)

// candidateCols 候选行的通用列（Guard/Params 追加在 reason 之后，与表结构一一对应）。
const candidateCols = `id, created_at, kind, status, factors, weights,
		COALESCE(metric,0), COALESCE(ic_mean,0), COALESCE(ir,0), COALESCE(avg_excess,0),
		COALESCE(horizon,0), COALESCE(reason,''), COALESCE(guard,''), COALESCE(params,''), COALESCE(fidelity,''),
		COALESCE(adj_basis,''), COALESCE(b4_data_version,''), COALESCE(b4_audit_run_id,''), COALESCE(b4_status,''),
		COALESCE(b4_bad_adj_stocks,0), COALESCE(b4_skipped_events_bad_adj,0), COALESCE(b4_horizon,0),
		COALESCE(b4_completed_at,''), COALESCE(rerun_batch_id,''), COALESCE(decision_source,''),
		COALESCE(manual_decided_at,''), COALESCE(auto_decision,''), COALESCE(auto_decision_reason,''), COALESCE(auto_decided_at,'')`

// scanCandidate 把候选行扫描进 Candidate（字段顺序与 candidateCols 严格一致）。
func scanCandidate(sc interface{ Scan(...any) error }) (*Candidate, error) {
	var c Candidate
	if err := sc.Scan(&c.ID, &c.CreatedAt, &c.Kind, &c.Status, &c.Factors, &c.Weights,
		&c.Metric, &c.ICMean, &c.IR, &c.AvgExcess, &c.Horizon, &c.Reason, &c.Guard, &c.Params, &c.Fidelity,
		&c.AdjBasis, &c.B4DataVersion, &c.B4AuditRunID, &c.B4Status,
		&c.B4BadAdjStocks, &c.B4SkippedEventsBadAdj, &c.B4Horizon,
		&c.B4CompletedAt, &c.RerunBatchID, &c.DecisionSource,
		&c.ManualDecidedAt, &c.AutoDecision, &c.AutoDecisionReason, &c.AutoDecidedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// §5.17.2 候选证明/自动裁决扩展列（幂等补列，与 store_migrate.go 的正式迁移同一条 SQL）。
// 说明：正式启动迁移由 store_migrate.go 承担；这里保留惰性自愈，保证尚未合并迁移的测试库/旧库
// 首次访问候选证明时也不会因为 no such column 失败。sqlite 的 ALTER 在并发下可能报 duplicate column，
// 按幂等忽略。
var candidateProofSchemaMu sync.Mutex

var candidateProofAlterCols = []struct {
	Name string
	DDL  string
}{
	{"adj_basis", "ALTER TABLE research_candidates ADD COLUMN adj_basis TEXT NOT NULL DEFAULT ''"},
	{"b4_data_version", "ALTER TABLE research_candidates ADD COLUMN b4_data_version TEXT NOT NULL DEFAULT ''"},
	{"b4_audit_run_id", "ALTER TABLE research_candidates ADD COLUMN b4_audit_run_id TEXT NOT NULL DEFAULT ''"},
	{"b4_status", "ALTER TABLE research_candidates ADD COLUMN b4_status TEXT NOT NULL DEFAULT ''"},
	{"b4_bad_adj_stocks", "ALTER TABLE research_candidates ADD COLUMN b4_bad_adj_stocks INTEGER NOT NULL DEFAULT 0"},
	{"b4_skipped_events_bad_adj", "ALTER TABLE research_candidates ADD COLUMN b4_skipped_events_bad_adj INTEGER NOT NULL DEFAULT 0"},
	{"b4_horizon", "ALTER TABLE research_candidates ADD COLUMN b4_horizon INTEGER NOT NULL DEFAULT 0"},
	{"b4_completed_at", "ALTER TABLE research_candidates ADD COLUMN b4_completed_at TEXT NOT NULL DEFAULT ''"},
	{"rerun_batch_id", "ALTER TABLE research_candidates ADD COLUMN rerun_batch_id TEXT NOT NULL DEFAULT ''"},
	{"decision_source", "ALTER TABLE research_candidates ADD COLUMN decision_source TEXT NOT NULL DEFAULT ''"},
	{"manual_decided_at", "ALTER TABLE research_candidates ADD COLUMN manual_decided_at TEXT NOT NULL DEFAULT ''"},
	{"auto_decision", "ALTER TABLE research_candidates ADD COLUMN auto_decision TEXT NOT NULL DEFAULT ''"},
	{"auto_decision_reason", "ALTER TABLE research_candidates ADD COLUMN auto_decision_reason TEXT NOT NULL DEFAULT ''"},
	{"auto_decided_at", "ALTER TABLE research_candidates ADD COLUMN auto_decided_at TEXT NOT NULL DEFAULT ''"},
}

const researchAutoDecisionsCreateSQL = `CREATE TABLE IF NOT EXISTS research_auto_decisions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	batch_id TEXT NOT NULL,
	candidate_id INTEGER NOT NULL,
	adj_basis TEXT NOT NULL,
	data_version TEXT NOT NULL,
	audit_run_id TEXT NOT NULL,
	horizon INTEGER,
	avg_excess REAL,
	action TEXT NOT NULL,
	skip_reason TEXT NOT NULL DEFAULT '',
	old_status TEXT,
	new_status TEXT,
	applied_kind TEXT,
	created_at TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'ok',
	error TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	metric_kind TEXT NOT NULL DEFAULT 'b4',
	UNIQUE(batch_id, candidate_id, adj_basis, data_version)
)`

// EnsureCandidateProofSchema 幂等补齐候选证明列与 research_auto_decisions 表。
// 正式 Open 迁移合并进 store_migrate.go 后仍可安全调用（sentinel 列存在即只跑 IF NOT EXISTS）。
func (d *DB) EnsureCandidateProofSchema() error {
	candidateProofSchemaMu.Lock()
	defer candidateProofSchemaMu.Unlock()
	// 逐列检查并补齐：不能靠 sentinel 列跳过，否则后续新增列在旧库上永远补不上。
	for _, col := range candidateProofAlterCols {
		has, err := d.hasColumn("research_candidates", col.Name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.Exec(col.DDL); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				continue
			}
			return fmt.Errorf("store: add research_candidates.%s: %w", col.Name, err)
		}
	}
	if _, err := d.db.Exec(researchAutoDecisionsCreateSQL); err != nil {
		return fmt.Errorf("store: create research_auto_decisions: %w", err)
	}
	// 旧库的 research_auto_decisions 表也要幂等补齐新增的细因与指标类别列。
	for _, col := range []struct{ name, ddl string }{
		{"reason", "ALTER TABLE research_auto_decisions ADD COLUMN reason TEXT NOT NULL DEFAULT ''"},
		{"metric_kind", "ALTER TABLE research_auto_decisions ADD COLUMN metric_kind TEXT NOT NULL DEFAULT 'b4'"},
	} {
		has, err := d.hasColumn("research_auto_decisions", col.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.Exec(col.ddl); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				continue
			}
			return fmt.Errorf("store: add research_auto_decisions.%s: %w", col.name, err)
		}
	}
	return nil
}

// CandidateBacktestProof §5.17.2 B4 重跑证明写回载荷。
// 单事务更新 avg_excess/reason + b4_*/adj_basis/rerun_batch_id；不触碰 status/decision_* 人工状态。
// Reason 非空才覆盖（既有追加入口 AppendCandidateReason 的语义；空串保留旧原因，避免误清空）。
type CandidateBacktestProof struct {
	CandidateID           int64
	AvgExcess             float64
	Reason                string
	AdjBasis              string
	B4DataVersion         string
	B4AuditRunID          string
	B4Status              string
	B4BadAdjStocks        int
	B4SkippedEventsBadAdj int
	B4Horizon             int
	B4CompletedAt         string
	RerunBatchID          string
}

// UpdateCandidateBacktestProof 单事务写回 B4 回测证明字段。
// 自动化审批只读这些证明字段；这里绝不更新 status/decision_source/manual_decided_at/auto_*。
func (d *DB) UpdateCandidateBacktestProof(p CandidateBacktestProof) error {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 先读旧证明与人工锁字段：只在新证明发生实质变化且非人工锁定时失效旧自动裁决。
	var oldAdjBasis, oldDV, oldAudit, oldStatus, oldBatch, oldDecisionSource, oldManualAt string
	err = tx.QueryRow(`SELECT COALESCE(adj_basis,''), COALESCE(b4_data_version,''), COALESCE(b4_audit_run_id,''),
		COALESCE(b4_status,''), COALESCE(rerun_batch_id,''), COALESCE(decision_source,''), COALESCE(manual_decided_at,'')
		FROM research_candidates WHERE id=?`, p.CandidateID).Scan(
		&oldAdjBasis, &oldDV, &oldAudit, &oldStatus, &oldBatch, &oldDecisionSource, &oldManualAt)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return ErrCandidateNotFound
		}
		return err
	}
	proofChanged := oldAdjBasis != p.AdjBasis || oldDV != p.B4DataVersion ||
		oldAudit != p.B4AuditRunID || oldBatch != p.RerunBatchID ||
		(oldStatus != "ok" && p.B4Status == "ok")
	clearAuto := proofChanged && oldDecisionSource != "manual" && oldManualAt == ""
	res, err := tx.Exec(`UPDATE research_candidates SET
		avg_excess=?,
		reason=CASE WHEN ?<>'' THEN ? ELSE COALESCE(reason,'') END,
		adj_basis=?, b4_data_version=?, b4_audit_run_id=?, b4_status=?,
		b4_bad_adj_stocks=?, b4_skipped_events_bad_adj=?, b4_horizon=?,
		b4_completed_at=?, rerun_batch_id=?,
		auto_decision=CASE WHEN ? THEN '' ELSE COALESCE(auto_decision,'') END,
		auto_decided_at=CASE WHEN ? THEN '' ELSE COALESCE(auto_decided_at,'') END,
		auto_decision_reason=CASE WHEN ? THEN '' ELSE COALESCE(auto_decision_reason,'') END
		WHERE id=?`,
		p.AvgExcess, p.Reason, p.Reason,
		p.AdjBasis, p.B4DataVersion, p.B4AuditRunID, p.B4Status,
		p.B4BadAdjStocks, p.B4SkippedEventsBadAdj, p.B4Horizon,
		p.B4CompletedAt, p.RerunBatchID,
		clearAuto, clearAuto, clearAuto, p.CandidateID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCandidateNotFound
	}
	return tx.Commit()
}

// CandidateDecisionAudit 裁决审计写回载荷；空串字段保持原值（只做正向记录，不做误清）。
type CandidateDecisionAudit struct {
	CandidateID     int64
	DecisionSource  string
	ManualDecidedAt string
	AutoDecision    string
	// AutoDecisionReason 写入自动裁决细因；空串保持原值（不误清）。
	AutoDecisionReason string
	AutoDecidedAt      string
}

// UpdateCandidateDecisionAudit 写 decision_source/manual_decided_at/auto_decision/auto_decided_at。
func (d *DB) UpdateCandidateDecisionAudit(a CandidateDecisionAudit) error {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE research_candidates SET
		decision_source=CASE WHEN ?<>'' THEN ? ELSE COALESCE(decision_source,'') END,
		manual_decided_at=CASE WHEN ?<>'' THEN ? ELSE COALESCE(manual_decided_at,'') END,
		auto_decision=CASE WHEN ?<>'' THEN ? ELSE COALESCE(auto_decision,'') END,
		auto_decision_reason=CASE WHEN ?<>'' THEN ? ELSE COALESCE(auto_decision_reason,'') END,
		auto_decided_at=CASE WHEN ?<>'' THEN ? ELSE COALESCE(auto_decided_at,'') END
		WHERE id=?`,
		a.DecisionSource, a.DecisionSource,
		a.ManualDecidedAt, a.ManualDecidedAt,
		a.AutoDecision, a.AutoDecision,
		a.AutoDecisionReason, a.AutoDecisionReason,
		a.AutoDecidedAt, a.AutoDecidedAt,
		a.CandidateID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrCandidateNotFound
	}
	return tx.Commit()
}

// research_auto_decisions.action 的固定枚举（与 candidate.auto_decision 列值不混写）。
const (
	AutoActApproved = "approved"
	AutoActApplied  = "applied"
	AutoActRejected = "rejected"
	AutoActSkipped  = "skipped"
)

// candidate.auto_decision 列的固定枚举。
const (
	CandAutoApproved = "auto_approved"
	CandAutoRejected = "auto_rejected"
	SkipReasonZero   = "skipped_zero"
	SkipNoMetric     = "skipped_no_metric"
	SkipIneligible   = "skipped_ineligible"
)

// CandidateAutoDecision research_auto_decisions 一行留档。
type CandidateAutoDecision struct {
	ID          int64
	BatchID     string
	CandidateID int64
	AdjBasis    string
	DataVersion string
	AuditRunID  string
	Horizon     int
	AvgExcess   float64
	Action      string
	SkipReason  string
	OldStatus   string
	NewStatus   string
	AppliedKind string
	CreatedAt   string
	// Status='ok' 表示成功记录（幂等判据）；'error' 记录 Apply/状态写失败，允许下次重试更新同一行。
	Status string
	Error  string
	// Reason 自动裁决细因（与候选列同源留档）。
	Reason string
	// MetricKind 核心指标类别（b4=因子 B4，其它按 kind 分派）。
	MetricKind string
}

// RecordAutoDecision 幂等写入自动裁决留档（唯一键 batch_id+candidate_id+adj_basis+data_version）。
// 已存在成功行（status='ok'）时保持原行不变并返回 inserted=false（重放不重复动作）；
// 仅当旧行是失败记录时才允许用新结果更新。inserted=true 表示本次真正写入/推进。
func (d *DB) RecordAutoDecision(dec CandidateAutoDecision) (inserted bool, err error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return false, err
	}
	switch dec.Action {
	case AutoActApproved, AutoActApplied, AutoActRejected, AutoActSkipped:
	default:
		return false, fmt.Errorf("store: invalid auto decision action %q", dec.Action)
	}
	if dec.Status == "" {
		dec.Status = "ok"
	}
	if dec.MetricKind == "" {
		dec.MetricKind = "b4"
	}
	if dec.CreatedAt == "" {
		dec.CreatedAt = cntime.Now().Format("2006-01-02 15:04:05")
	}
	res, err := d.db.Exec(`INSERT INTO research_auto_decisions
		(batch_id, candidate_id, adj_basis, data_version, audit_run_id, horizon, avg_excess,
		 action, skip_reason, old_status, new_status, applied_kind, created_at, status, error, reason, metric_kind)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(batch_id, candidate_id, adj_basis, data_version) DO UPDATE SET
			audit_run_id=excluded.audit_run_id, horizon=excluded.horizon, avg_excess=excluded.avg_excess,
			action=excluded.action, skip_reason=excluded.skip_reason, old_status=excluded.old_status,
			new_status=excluded.new_status, applied_kind=excluded.applied_kind,
			created_at=excluded.created_at, status=excluded.status, error=excluded.error,
			reason=excluded.reason, metric_kind=excluded.metric_kind
		WHERE research_auto_decisions.status <> 'ok' OR research_auto_decisions.action = 'skipped'`,
		dec.BatchID, dec.CandidateID, dec.AdjBasis, dec.DataVersion, dec.AuditRunID, dec.Horizon, dec.AvgExcess,
		dec.Action, dec.SkipReason, dec.OldStatus, dec.NewStatus, dec.AppliedKind, dec.CreatedAt, dec.Status, dec.Error,
		dec.Reason, dec.MetricKind)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// HasSuccessfulAutoDecision 是否存在成功的同元组自动裁决（用于幂等跳过，不再调用 DecideCandidate）。
func (d *DB) HasSuccessfulAutoDecision(batchID string, candidateID int64, adjBasis, dataVersion string) (bool, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return false, err
	}
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM research_auto_decisions
		WHERE batch_id=? AND candidate_id=? AND adj_basis=? AND data_version=? AND status='ok'
		AND action IN ('approved','applied','rejected')`,
		batchID, candidateID, adjBasis, dataVersion).Scan(&n)
	return n > 0, err
}

// AutoDecisionRow 取指定唯一键的自动裁决行（不存在返回 nil,nil）。
func (d *DB) AutoDecisionRow(batchID string, candidateID int64, adjBasis, dataVersion string) (*CandidateAutoDecision, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	row := d.db.QueryRow(`SELECT id, batch_id, candidate_id, adj_basis, data_version, audit_run_id,
		COALESCE(horizon,0), COALESCE(avg_excess,0), action, COALESCE(skip_reason,''),
		COALESCE(old_status,''), COALESCE(new_status,''), COALESCE(applied_kind,''),
		created_at, COALESCE(status,'ok'), COALESCE(error,''), COALESCE(reason,''), COALESCE(metric_kind,'b4')
		FROM research_auto_decisions
		WHERE batch_id=? AND candidate_id=? AND adj_basis=? AND data_version=?`,
		batchID, candidateID, adjBasis, dataVersion)
	var out CandidateAutoDecision
	if err := row.Scan(&out.ID, &out.BatchID, &out.CandidateID, &out.AdjBasis, &out.DataVersion,
		&out.AuditRunID, &out.Horizon, &out.AvgExcess, &out.Action, &out.SkipReason,
		&out.OldStatus, &out.NewStatus, &out.AppliedKind, &out.CreatedAt, &out.Status, &out.Error,
		&out.Reason, &out.MetricKind); err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// ListAutoDecisions 按 batch 取全部自动裁决留档（id 升序，便于汇总/测试）。
func (d *DB) ListAutoDecisions(batchID string) ([]CandidateAutoDecision, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	q := `SELECT id, batch_id, candidate_id, adj_basis, data_version, audit_run_id,
		COALESCE(horizon,0), COALESCE(avg_excess,0), action, COALESCE(skip_reason,''),
		COALESCE(old_status,''), COALESCE(new_status,''), COALESCE(applied_kind,''),
		created_at, COALESCE(status,'ok'), COALESCE(error,''), COALESCE(reason,''), COALESCE(metric_kind,'b4')
		FROM research_auto_decisions`
	args := []any{}
	if batchID != "" {
		q += ` WHERE batch_id=?`
		args = append(args, batchID)
	}
	q += ` ORDER BY id ASC`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CandidateAutoDecision
	for rows.Next() {
		var r CandidateAutoDecision
		if err := rows.Scan(&r.ID, &r.BatchID, &r.CandidateID, &r.AdjBasis, &r.DataVersion,
			&r.AuditRunID, &r.Horizon, &r.AvgExcess, &r.Action, &r.SkipReason,
			&r.OldStatus, &r.NewStatus, &r.AppliedKind, &r.CreatedAt, &r.Status, &r.Error,
			&r.Reason, &r.MetricKind); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RejectedFactorCombos §F4 取全部已驳回（status='rejected'）的因子战法候选的因子集合。
// 返回每个候选的 Factors JSON 原文，供调用方解析为因子 ID 组合做发现去重。
// English: §F4 returns every rejected kind="factor" candidate's raw Factors JSON, so discovery can
// de-duplicate against combinations that were already rejected.
func (d *DB) RejectedFactorCombos() ([]string, error) {
	rows, err := d.db.Query(
		`SELECT factors FROM research_candidates WHERE kind='factor' AND status='rejected' AND factors<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// LiveFactorCombos 取"已占用"因子候选（proposed/approved/applied/grayscale）的因子集合原始 JSON。
// §RESEARCH-ZERO-OUTPUT：这些组合已占审批/实盘面，搜索阶段就应排除，不能只在结果层被 §S2 丢掉。
// English: factor combos already live (proposed/approved/applied/grayscale) for search-time exclusion.
func (d *DB) LiveFactorCombos(statuses ...string) ([]string, error) {
	if len(statuses) == 0 {
		statuses = []string{CandProposed, CandApproved, CandApplied, CandGrayscale}
	}
	q := `SELECT factors FROM research_candidates WHERE kind='factor' AND factors<>'' AND status IN (` +
		placeholders(len(statuses)) + `) ORDER BY id`
	args := make([]any, 0, len(statuses))
	for _, s := range statuses {
		args = append(args, s)
	}
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SaveCandidate 写入一条候选。
// （SaveCandidate inserts a candidate.）
func (d *DB) SaveCandidate(c *Candidate) (int64, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return 0, err
	}
	if c.CreatedAt == "" {
		c.CreatedAt = cntime.Now().Format("2006-01-02 15:04:05")
	}
	if c.Status == "" {
		c.Status = CandProposed
	}
	if c.Guard == "" {
		c.Guard = "standard"
	}
	res, err := d.db.Exec(`INSERT INTO research_candidates
		(created_at, kind, status, factors, weights, metric, ic_mean, ir, avg_excess, horizon, reason, guard, params, fidelity,
		 adj_basis, b4_data_version, b4_audit_run_id, b4_status, b4_bad_adj_stocks, b4_skipped_events_bad_adj,
		 b4_horizon, b4_completed_at, rerun_batch_id, decision_source, manual_decided_at, auto_decision, auto_decision_reason, auto_decided_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.CreatedAt, c.Kind, c.Status, c.Factors, c.Weights,
		c.Metric, c.ICMean, c.IR, c.AvgExcess, c.Horizon, c.Reason, c.Guard, c.Params, c.Fidelity,
		c.AdjBasis, c.B4DataVersion, c.B4AuditRunID, c.B4Status, c.B4BadAdjStocks, c.B4SkippedEventsBadAdj,
		c.B4Horizon, c.B4CompletedAt, c.RerunBatchID, c.DecisionSource, c.ManualDecidedAt, c.AutoDecision, c.AutoDecisionReason, c.AutoDecidedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListCandidates 列出候选（status 为空则全量，按创建时间倒序）。
// （ListCandidates lists candidates, newest first.）
func (d *DB) ListCandidates(status string) ([]Candidate, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	query := `SELECT ` + candidateCols + ` FROM research_candidates`
	args := []any{}
	if status != "" {
		query += ` WHERE status=?`
		args = append(args, status)
	}
	query += ` ORDER BY id DESC`
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ErrCandidateNotFound 候选不存在（no rows）。统一哨兵错误：调用方只需判 err 即可，
// 不必再额外判 c == nil —— 此前返回 (nil, nil) 的反模式导致多处调用点 nil 解引用 panic（FIX-1）。
// English: ErrCandidateNotFound — sentinel returned when a candidate id does not exist; callers
// check err only, removing the (nil, nil) anti-pattern that caused nil-deref panics at call sites.
var ErrCandidateNotFound = errors.New("candidate not found")

// CandidateByID 按 ID 取候选。
// （CandidateByID fetches one candidate by ID.）
func (d *DB) CandidateByID(id int64) (*Candidate, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	row := d.db.QueryRow(`SELECT `+candidateCols+` FROM research_candidates WHERE id=?`, id)
	c, err := scanCandidate(row)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, ErrCandidateNotFound
		}
		return nil, err
	}
	return c, nil
}

// CandidateExistsPromotion §WS-H 维7：判断某灰度候选是否已有 [晋升候选] 记录且仍在生命周期内
// （proposed/approved/applied/grayscale）——按 Params.from_candidate 匹配，避免重复生成晋升候选。
// English: WS-H 维7 — reports whether a grayscale candidate already has an in-lifecycle promotion
// record (matched via Params.from_candidate), preventing duplicate promotion candidates.
func (d *DB) CandidateExistsPromotion(fromCandidate int64) (bool, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return false, err
	}
	rows, err := d.db.Query(`SELECT `+candidateCols+` FROM research_candidates
		WHERE status IN (?,?,?,?)`, CandProposed, CandApproved, CandApplied, CandGrayscale)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return false, err
		}
		if promotionFromCandidate(c.Params) == fromCandidate {
			return true, nil
		}
	}
	return false, rows.Err()
}

// promotionFromCandidate 解析 Params JSON 中的 from_candidate（0=无）。
func promotionFromCandidate(params string) int64 {
	var p struct {
		FromCandidate int64 `json:"from_candidate"`
	}
	if json.Unmarshal([]byte(params), &p) != nil {
		return 0
	}
	return p.FromCandidate
}

// UpdateCandidateStatus 更新候选状态。
// （UpdateCandidateStatus sets a candidate's status.）
func (d *DB) UpdateCandidateStatus(id int64, status string) error {
	_, err := d.db.Exec(`UPDATE research_candidates SET status=? WHERE id=?`, status, id)
	return err
}

// UpdateCandidateAvgExcess 更新候选的回测超额（B4 回测结果回填）。
// （UpdateCandidateAvgExcess backfills a candidate's backtest excess (B4 result).）
func (d *DB) UpdateCandidateAvgExcess(id int64, avgExcess float64) error {
	_, err := d.db.Exec(`UPDATE research_candidates SET avg_excess=? WHERE id=?`, avgExcess, id)
	return err
}

// AppendCandidateReason 在候选 reason 后追加后缀（以换行分隔，幂等：已含则不重复追加）。
// （AppendCandidateReason appends a suffix line to a candidate's reason, skipping when already present.）
func (d *DB) AppendCandidateReason(id int64, suffix string) error {
	c, err := d.CandidateByID(id)
	if err != nil || c == nil || suffix == "" {
		return err
	}
	if strings.Contains(c.Reason, suffix) {
		return nil
	}
	reason := c.Reason
	if reason != "" {
		reason += "\n"
	}
	reason += suffix
	_, err = d.db.Exec(`UPDATE research_candidates SET reason=? WHERE id=?`, reason, id)
	return err
}

// comboKey 规范化因子组合键：排序后以控制符连接（set equality，顺序无关）。
// English: canonical combo key — sorted factor IDs joined by a control sep (set equality).
func comboKey(combo []string) string {
	s := append([]string(nil), combo...)
	sort.Strings(s)
	return strings.Join(s, "\x1f")
}

// parseCombo 解析候选 Factors JSON 为因子 ID 切片（解析失败返回 nil）。
func parseCombo(raw string) []string {
	var out []string
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// ComboExistsLike §S2 精确重复：是否存在候选其规范化因子集合与 combo 相同且状态在 statuses 内。
// （ComboExistsLike reports whether any candidate's canonical factor set equals combo within statuses.）
func (d *DB) ComboExistsLike(combo []string, statuses ...string) (bool, error) {
	cands, err := d.listStatuses("", statuses)
	if err != nil {
		return false, err
	}
	key := comboKey(combo)
	for i := range cands {
		if comboKey(parseCombo(cands[i].Factors)) == key {
			return true, nil
		}
	}
	return false, nil
}

// ComboNearDup §S2 近似重复：是否存在候选与 combo 的 Jaccard（交/并）≥ threshold 且状态在 statuses 内。
// English: Jaccard(I∪)≥threshold against any candidate's factor set within statuses.
func (d *DB) ComboNearDup(combo []string, threshold float64, statuses ...string) (bool, error) {
	if threshold <= 0 || len(combo) == 0 {
		return false, nil
	}
	cands, err := d.listStatuses("", statuses)
	if err != nil {
		return false, err
	}
	my := map[string]bool{}
	for _, f := range combo {
		my[f] = true
	}
	for i := range cands {
		other := parseCombo(cands[i].Factors)
		if len(other) == 0 {
			continue
		}
		their := map[string]bool{}
		intersect := 0
		for _, f := range other {
			their[f] = true
			if my[f] {
				intersect++
			}
		}
		union := len(my) + len(their) - intersect
		if union == 0 {
			continue
		}
		if float64(intersect)/float64(union) >= threshold {
			return true, nil
		}
	}
	return false, nil
}

// LatestCandidate 按 kind+status 取最新一条候选（id 最大），无则返回 (nil,nil)。
// （LatestCandidate returns the newest candidate matching kind and any of statuses.）
func (d *DB) LatestCandidate(kind string, statuses ...string) (*Candidate, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	query := `SELECT ` + candidateCols + ` FROM research_candidates WHERE kind=?`
	args := []any{kind}
	if len(statuses) > 0 {
		query += ` AND status IN (` + placeholders(len(statuses)) + `)`
		for _, s := range statuses {
			args = append(args, s)
		}
	}
	query += ` ORDER BY id DESC LIMIT 1`
	row := d.db.QueryRow(query, args...)
	c, err := scanCandidate(row)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, nil
		}
		return nil, err
	}
	return c, nil
}

// ProposedFactorCandidatesSince 取自 since（YYYYMMDD 或 YYYY-MM-DD，含当日）以来创建的 proposed 因子候选（id 升序，回填顺序稳定）。
// English: proposed kind="factor" candidates created on/after since, oldest first for deterministic backfilling.
func (d *DB) ProposedFactorCandidatesSince(since string) ([]Candidate, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	if len(since) == 8 {
		since = since[0:4] + "-" + since[4:6] + "-" + since[6:8]
	}
	query := `SELECT ` + candidateCols + ` FROM research_candidates
		WHERE kind='factor' AND status='proposed' AND substr(created_at,1,10) >= ? ORDER BY id ASC`
	rows, err := d.db.Query(query, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// listStatuses 取全部候选并就地按 status 过滤（候选库体量小，走全量再过滤）。
func (d *DB) listStatuses(kind string, statuses []string) ([]Candidate, error) {
	if err := d.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	query := `SELECT ` + candidateCols + ` FROM research_candidates`
	args := []any{}
	conds := []string{}
	if kind != "" {
		conds = append(conds, `kind=?`)
		args = append(args, kind)
	}
	if len(statuses) > 0 {
		conds = append(conds, `status IN (`+placeholders(len(statuses))+`)`)
		for _, s := range statuses {
			args = append(args, s)
		}
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY id DESC`
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// placeholders 生成逗号分隔的 ? 占位符（个数 n）。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// FactorsSeenBefore §COMBO-SEARCH 2026-12-07：返回 cutoff（YYYYMMDD）**之前**创建的因子候选
// 用过的全部因子 ID，供 `--protect-new` 判定"哪些因子还是新的（从没被历史候选选上过）"。
//
// 为什么用"历史候选用过的因子"而不是因子的注册日期：factor.Def 没有注册时间字段
// （见 internal/factor/factor.go 的 Def），硬加一列会把"因子代码何时合并"与"因子何时
// 真正进过候选"混为一谈——后者才是"永远选不上"这个缺陷的判据。
// cutoff 为空 ⇒ 返回空集（调用方按"关闭保护位"处理，不在这里猜）。
// English: factors used by factor candidates created before cutoff (YYYYMMDD); empty cutoff ⇒ empty
// set. Judging "new" by never-selected beats inventing a registration date.
func (d *DB) FactorsSeenBefore(cutoff string) (map[string]bool, error) {
	seen := map[string]bool{}
	if strings.TrimSpace(cutoff) == "" {
		return seen, nil
	}
	// 紧凑 YYYYMMDD → "YYYY-MM-DD 00:00:00"：created_at 是带横线的时间串，
	// 直接拿紧凑形态比大小会把 12 月读成 1 月（字符串序第一条不同就错）。
	dashed := cutoff
	if len(cutoff) == 8 {
		dashed = cutoff[:4] + "-" + cutoff[4:6] + "-" + cutoff[6:8]
	}
	rows, err := d.db.Query(
		`SELECT factors FROM research_candidates WHERE kind='factor' AND factors<>'' AND created_at < ?`,
		dashed+" 00:00:00")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var combo []string
		if json.Unmarshal([]byte(raw), &combo) != nil {
			continue
		}
		for _, fid := range combo {
			seen[fid] = true
		}
	}
	return seen, rows.Err()
}
