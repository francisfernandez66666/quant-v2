// auto_adjudicate.go §AUTO-ADJUDICATE（2026-12-26）：全量重跑批次收尾的自动审批命令。
//
// 用法：
//
//	research --db <db> auto-adjudicate --batch <rerun_batch_id> --data-dir <dir>
//	    [--dry-run] [--limit N] [--json]
//
// 设计要点（§5.17）：
//  1. 启动前置：RefreshAdjBasis → 当前数据版本最新一条 source='formal', scope='full'
//     审计必须 verdict='ok' 且 shadow_status IN ('ok','unavailable')，否则整批中止；
//  2. 规则开关 rules.research.auto_adjudicate_enabled 代码默认 false：正式执行要求为 true，
//     --dry-run 只读预览允许在开关关闭时运行（不写库/不写文件）；
//  3. 符号判据唯一入口 research.AutoDecisionForExcess（B4 主指标 avg_excess）；
//  4. 审批副作用走统一 research.DecideCandidate（不复制 Apply 逻辑）；
//  5. 幂等：同一 (batch, candidate, adj_basis, data_version) 已有成功留档 → 跳过；
//     人工决定（manual_decided_at 非空或 decision_source=manual）永久锁定不被覆盖。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// autoAdjudicateOptions 自动审批命令参数。
type autoAdjudicateOptions struct {
	BatchID string
	DataDir string
	DryRun  bool
	Limit   int
	JSON    bool
}

// autoAdjudicateItem 单个候选的自动裁决结果（JSON 数组元素）。
type autoAdjudicateItem struct {
	CandidateID int64   `json:"candidate_id"`
	Kind        string  `json:"kind"`
	Horizon     int     `json:"horizon"`
	AvgExcess   float64 `json:"avg_excess"`
	Action      string  `json:"action"` // approved | applied | rejected | skipped
	Planned     string  `json:"planned,omitempty"`
	SkipReason  string  `json:"skip_reason,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	OldStatus   string  `json:"old_status,omitempty"`
	NewStatus   string  `json:"new_status,omitempty"`
	AppliedKind string  `json:"applied_kind,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// autoAdjudicateSummary 批次汇总（stdout JSON）。
type autoAdjudicateSummary struct {
	BatchID     string               `json:"batch_id"`
	AdjBasis    string               `json:"adj_basis"`
	DataVersion string               `json:"data_version"`
	AuditRunID  string               `json:"audit_run_id"`
	DryRun      bool                 `json:"dry_run"`
	Approved    int                  `json:"approved"`
	Applied     int                  `json:"applied"`
	Rejected    int                  `json:"rejected"`
	Skipped     int                  `json:"skipped"`
	Errors      int                  `json:"errors"`
	Idempotent  int                  `json:"idempotent"`
	Items       []autoAdjudicateItem `json:"items"`
}

// reasonCounterNonZero 检查 reason 文案中形如 "<key>=<整数>" 的计数是否非零；
// 未出现该字段视为不适用（返回 false，不阻断）。
func reasonCounterNonZero(reason, key string) bool {
	idx := strings.Index(reason, key)
	if idx < 0 {
		return false
	}
	rest := reason[idx+len(key):]
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	n, err := strconv.Atoi(rest[:i])
	if err != nil {
		return true
	}
	return n != 0
}

// autoAdjudicatePreconditions 校验整批执行前置：当前口径可解析、当前数据版本最新一条
// 正式 full 审计 verdict=ok 且 shadow_status 为 ok/unavailable（mismatch/NULL/warn/fail 阻断）。
func autoAdjudicatePreconditions(db *store.DB) (research.AdjBasis, store.AdjAuditRunView, error) {
	if err := research.RefreshAdjBasis(db); err != nil {
		return research.AdjBasis{}, store.AdjAuditRunView{}, fmt.Errorf("当前复权口径不可解析: %w", err)
	}
	basis, ok := research.CurrentAdjBasis()
	if !ok || strings.TrimSpace(basis.Tag) == "" {
		return research.AdjBasis{}, store.AdjAuditRunView{}, errors.New("当前复权口径为空（RefreshAdjBasis 未成功）")
	}
	audit, err := db.LatestFormalFullAudit(basis.DataVersion)
	if err != nil {
		return basis, store.AdjAuditRunView{}, fmt.Errorf("缺少当前数据版本最新正式 full 审计: %w", err)
	}
	if audit.Verdict != "ok" {
		return basis, audit, fmt.Errorf("最新正式 full 审计 verdict=%q（要求 ok）", audit.Verdict)
	}
	switch audit.ShadowStatus {
	case "ok", "unavailable":
	default:
		return basis, audit, fmt.Errorf("最新正式 full 审计 shadow_status=%q（要求 ok/unavailable）", audit.ShadowStatus)
	}
	return basis, audit, nil
}

// autoAdjudicateIneligible 返回候选不具备自动裁决资格的原因（空串=合格）。
// 检查项按 §5.17.1 顺序：口径/数据版本/审计引用/B4 状态/质量计数/人工锁定。
func autoAdjudicateIneligible(db *store.DB, c *store.Candidate, basis research.AdjBasis, batchID string) string {
	if c.ManualDecidedAt != "" || c.DecisionSource == "manual" {
		return "manual_locked"
	}
	if c.AdjBasis != basis.Tag {
		return "adj_basis_mismatch"
	}
	if c.B4DataVersion != basis.DataVersion {
		return "data_version_mismatch"
	}
	if strings.TrimSpace(c.B4AuditRunID) == "" {
		return "missing_audit_run_id"
	}
	okAudit, err := db.FormalFullOkAuditRunExists(c.B4AuditRunID, c.B4DataVersion)
	if err != nil {
		return "audit_lookup_error:" + err.Error()
	}
	if !okAudit {
		return "audit_run_not_formal_full_ok"
	}
	if c.B4Status != "ok" {
		return "b4_status_not_ok"
	}
	if c.B4BadAdjStocks != 0 {
		return "bad_adj_stocks_nonzero"
	}
	if c.B4SkippedEventsBadAdj != 0 {
		return "skipped_events_bad_adj_nonzero"
	}
	if reasonCounterNonZero(c.Reason, "反推坏复权股=") {
		return "reason_bad_adj_nonzero"
	}
	if reasonCounterNonZero(c.Reason, "反推未验证行=") {
		return "reason_unverified_nonzero"
	}
	if batchID != "" && c.RerunBatchID != "" && c.RerunBatchID != batchID {
		return "batch_mismatch"
	}
	if batchID != "" && c.RerunBatchID == "" {
		return "batch_missing"
	}
	if math.IsNaN(c.AvgExcess) || math.IsInf(c.AvgExcess, 0) {
		// 交给 AutoDecisionForExcess 返回 skipped_no_metric；资格层不重复判定。
		return ""
	}
	if c.Status != store.CandProposed && c.Status != store.CandApproved &&
		c.Status != store.CandApplied && c.Status != store.CandGrayscale {
		return "unexpected_status"
	}
	return ""
}

// runAutoAdjudicate 执行自动审批主流程。
// 返回汇总与错误；前置失败返回 errors 且不产生任何候选写入。
func runAutoAdjudicate(db *store.DB, opts autoAdjudicateOptions) (*autoAdjudicateSummary, error) {
	if db == nil {
		return nil, errors.New("auto-adjudicate: nil store")
	}
	batchID := strings.TrimSpace(opts.BatchID)
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = research.ResolveDataDir()
	}
	// 规则开关：仅正式执行强制要求 true；--dry-run 只读预览允许关闭时先审阅。
	cfgPath := filepath.Join(dataDir, "config.json")
	rules := config.NewManager(cfgPath).Get()
	enabled := rules != nil && rules.Research.AutoAdjudicateEnabled
	if !opts.DryRun && !enabled {
		err := fmt.Errorf("auto_adjudicate_enabled=false（%s），正式自动审批已阻断（先 --dry-run 审阅并显式开启开关）", cfgPath)
		log.Printf("§AUTO-ADJUDICATE-FAIL 整批中止: %v", err)
		return nil, err
	}

	basis, audit, err := autoAdjudicatePreconditions(db)
	if err != nil {
		log.Printf("§AUTO-ADJUDICATE-FAIL 整批中止: %v", err)
		return nil, err
	}
	if err := db.EnsureCandidateProofSchema(); err != nil {
		return nil, err
	}
	cands, err := db.ListCandidates("")
	if err != nil {
		return nil, fmt.Errorf("读取候选失败: %w", err)
	}
	sum := &autoAdjudicateSummary{
		BatchID: batchID, AdjBasis: basis.Tag, DataVersion: basis.DataVersion,
		AuditRunID: audit.RunID, DryRun: opts.DryRun,
		Items: make([]autoAdjudicateItem, 0, len(cands)),
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	processed := 0
	for i := range cands {
		c := cands[i]
		// --batch 提供时只处理本批次候选；其它批次不计入报表。
		if batchID != "" && c.RerunBatchID != batchID {
			continue
		}
		if opts.Limit > 0 && processed >= opts.Limit {
			break
		}
		processed++
		effBatch := batchID
		if effBatch == "" {
			effBatch = strings.TrimSpace(c.RerunBatchID)
		}
		if effBatch == "" {
			effBatch = "default"
		}
		horizon := research.ParseCandidateHorizon(&c)
		item := autoAdjudicateItem{
			CandidateID: c.ID, Kind: c.Kind, Horizon: horizon, AvgExcess: c.AvgExcess,
			OldStatus: c.Status, NewStatus: c.Status,
		}
		// 人工锁定：绝不覆盖人工决定，也不改写候选自动列。
		if c.ManualDecidedAt != "" || c.DecisionSource == "manual" {
			item.Action = store.AutoActSkipped
			item.SkipReason = store.SkipIneligible
			item.Reason = "manual_locked"
			sum.Skipped++
			sum.Items = append(sum.Items, item)
			continue
		}
		// 幂等：同元组已有成功自动裁决记录 → 不再调用 DecideCandidate。
		if okRow, err := db.HasSuccessfulAutoDecision(effBatch, c.ID, basis.Tag, basis.DataVersion); err == nil && okRow {
			item.Action = store.AutoActSkipped
			item.SkipReason = "idempotent"
			item.Reason = "already_decided"
			sum.Idempotent++
			sum.Items = append(sum.Items, item)
			continue
		}
		if why := autoAdjudicateIneligible(db, &c, basis, batchID); why != "" {
			item.Action = store.AutoActSkipped
			item.SkipReason = store.SkipIneligible
			item.Reason = why
			sum.Skipped++
			if !opts.DryRun {
				if err := db.UpdateCandidateDecisionAudit(store.CandidateDecisionAudit{
					CandidateID: c.ID, AutoDecision: store.SkipIneligible, AutoDecidedAt: now,
				}); err != nil {
					item.Error = err.Error()
					sum.Errors++
				}
				if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
					BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
					DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
					AvgExcess: c.AvgExcess, Action: store.AutoActSkipped, SkipReason: store.SkipIneligible,
					OldStatus: c.Status, NewStatus: c.Status, CreatedAt: now,
					Status: autoDecisionStatus(item.Error), Error: item.Error,
				}); rerr != nil && item.Error == "" {
					item.Error = rerr.Error()
					sum.Errors++
				}
			}
			sum.Items = append(sum.Items, item)
			continue
		}
		// 唯一符号判据：只认 B4 主指标 avg_excess。
		planned, skipReason := research.AutoDecisionForExcess(c.AvgExcess)
		item.Planned = planned
		if skipReason != "" {
			item.Action = store.AutoActSkipped
			item.SkipReason = skipReason
			item.Reason = skipReason
			sum.Skipped++
			if !opts.DryRun {
				if err := db.UpdateCandidateDecisionAudit(store.CandidateDecisionAudit{
					CandidateID: c.ID, AutoDecision: skipReason, AutoDecidedAt: now,
				}); err != nil {
					item.Error = err.Error()
					sum.Errors++
				}
				if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
					BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
					DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
					AvgExcess: c.AvgExcess, Action: store.AutoActSkipped, SkipReason: skipReason,
					OldStatus: c.Status, NewStatus: c.Status, CreatedAt: now,
					Status: autoDecisionStatus(item.Error), Error: item.Error,
				}); rerr != nil && item.Error == "" {
					item.Error = rerr.Error()
					sum.Errors++
				}
			}
			sum.Items = append(sum.Items, item)
			continue
		}
		// 预览模式：只输出拟动作，不写库（汇总仍按拟动作计数便于 owner 审阅）。
		if opts.DryRun {
			if planned == "approve" {
				if kindIsDirectApply(c.Kind) {
					item.Action = store.AutoActApplied
					item.NewStatus = store.CandApplied
					sum.Applied++
				} else {
					item.Action = store.AutoActApproved
					item.NewStatus = store.CandApproved
					sum.Approved++
				}
			} else {
				item.Action = store.AutoActRejected
				item.NewStatus = store.CandRejected
				sum.Rejected++
			}
			sum.Items = append(sum.Items, item)
			continue
		}
		action := research.DecisionApprove
		if planned == "reject" {
			action = research.DecisionReject
		}
		res, derr := research.DecideCandidate(db, dataDir, research.DecisionRequest{
			CandidateID: c.ID, Action: action, Source: "auto", BatchID: effBatch,
			ExpectedBasis: basis.Tag, ExpectedDataVersion: basis.DataVersion,
		})
		if derr != nil {
			item.Error = derr.Error()
			item.Action = store.AutoActSkipped
			item.Reason = "decision_failed"
			sum.Errors++
			if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
				BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
				DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
				AvgExcess: c.AvgExcess, Action: store.AutoActSkipped, SkipReason: "decision_failed",
				OldStatus: c.Status, NewStatus: c.Status, CreatedAt: now,
				Status: "error", Error: derr.Error(),
			}); rerr != nil {
				log.Printf("§AUTO-ADJUDICATE-FAIL 记录失败裁决出错 候选 #%d: %v", c.ID, rerr)
			}
			sum.Items = append(sum.Items, item)
			continue
		}
		item.OldStatus = res.OldStatus
		item.NewStatus = res.NewStatus
		item.AppliedKind = res.AppliedKind
		if planned == "reject" {
			item.Action = store.AutoActRejected
			sum.Rejected++
		} else if res.NewStatus == store.CandApplied {
			item.Action = store.AutoActApplied
			sum.Applied++
		} else {
			item.Action = store.AutoActApproved
			sum.Approved++
		}
		if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
			BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
			DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
			AvgExcess: c.AvgExcess, Action: item.Action, SkipReason: "",
			OldStatus: res.OldStatus, NewStatus: res.NewStatus, AppliedKind: res.AppliedKind,
			CreatedAt: now, Status: "ok", Error: "",
		}); rerr != nil {
			item.Error = rerr.Error()
			sum.Errors++
		}
		sum.Items = append(sum.Items, item)
	}
	if sum.Errors > 0 {
		log.Printf("§AUTO-ADJUDICATE-FAIL 批次 %s 存在 %d 条失败（状态未推进，下次重试）", batchID, sum.Errors)
	}
	return sum, nil
}

// kindIsDirectApply 判断候选类型是否会在批准时同步落盘（最终态 applied）；
// 其余可应用类型止步 approved。与 research.DecideCandidate 的终态映射一致。
func kindIsDirectApply(kind string) bool {
	switch kind {
	case "weights", "factor", "pattern", "sector_quadrant":
		return true
	}
	return false
}

// autoDecisionStatus 失败时写 status='error'，便于同元组重试；成功时写 'ok'。
func autoDecisionStatus(errMsg string) string {
	if strings.TrimSpace(errMsg) != "" {
		return "error"
	}
	return "ok"
}

// cmdAutoAdjudicate 子命令入口：解析 flag、执行、输出 JSON/文本。
func cmdAutoAdjudicate(db *store.DB, args []string) {
	fs := flag.NewFlagSet("auto-adjudicate", flag.ContinueOnError)
	batch := fs.String("batch", "", "重跑批次号（匹配 research_candidates.rerun_batch_id；空=处理全部合格候选）")
	dataDir := fs.String("data-dir", "", "数据目录（读取 config.json 的 rules.research.auto_adjudicate_enabled）")
	dryRun := fs.Bool("dry-run", false, "只输出拟动作名单（不写库、不写文件）")
	limit := fs.Int("limit", 0, "最多处理 N 条候选（0=不限）")
	asJSON := fs.Bool("json", false, "输出 JSON 汇总")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("auto-adjudicate 参数解析失败: %v", err)
	}
	sum, err := runAutoAdjudicate(db, autoAdjudicateOptions{
		BatchID: *batch, DataDir: *dataDir, DryRun: *dryRun, Limit: *limit, JSON: *asJSON,
	})
	if err != nil {
		log.Fatalf("§AUTO-ADJUDICATE-FAIL: %v", err)
	}
	if *asJSON {
		js, jerr := json.MarshalIndent(sum, "", "  ")
		if jerr != nil {
			log.Fatalf("序列化汇总失败: %v", jerr)
		}
		fmt.Println(string(js))
	} else {
		mode := "apply"
		if sum.DryRun {
			mode = "dry-run"
		}
		fmt.Printf("auto-adjudicate[%s] batch=%s basis=%s dv=%s audit=%s approved=%d applied=%d rejected=%d skipped=%d errors=%d idempotent=%d\n",
			mode, sum.BatchID, sum.AdjBasis, sum.DataVersion, sum.AuditRunID,
			sum.Approved, sum.Applied, sum.Rejected, sum.Skipped, sum.Errors, sum.Idempotent)
		for _, it := range sum.Items {
			fmt.Printf("  #%d kind=%s h=%d avg=%.6f action=%s skip=%s reason=%s status=%s->%s\n",
				it.CandidateID, it.Kind, it.Horizon, it.AvgExcess, it.Action, it.SkipReason, it.Reason, it.OldStatus, it.NewStatus)
		}
	}
	if sum.Errors > 0 {
		log.Fatalf("§AUTO-ADJUDICATE-FAIL 批次 %s 有 %d 条失败", sum.BatchID, sum.Errors)
	}
}
