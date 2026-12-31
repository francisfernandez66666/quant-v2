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
//  2. 规则开关 rules.research.auto_adjudicate_enabled 缺省开、显式 false 关（2026-12-30 owner 裁决）：
//     正式执行要求生效值为 true；--dry-run 只读预览允许在显式关闭时运行（不写库/不写文件）；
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
	"regexp"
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

// loadCandidateEvidence §NONFACTOR-CORE-METRIC（§445 E10）：读取最新回放任务的证据包，
// 校验 candidate_id 与当前动态口径（adj_basis_current）——证据包来自旧候选/旧口径任务即判
// evidence_stale，绝不拿旧任务冒充当前口径。
// English: loads the newest replay evidence packet and rejects stale candidate/basis mismatches.
func loadCandidateEvidence(db *store.DB, c *store.Candidate, basis research.AdjBasis) (*research.CandidateEvidence, string) {
	if db == nil || c == nil {
		return nil, "evidence_stale"
	}
	tk, err := db.LatestTaskByRef(store.TaskBacktestStrategy, c.ID)
	if err != nil || tk == nil || strings.TrimSpace(tk.ResultText) == "" {
		return nil, "evidence_stale"
	}
	var ev research.CandidateEvidence
	if err := json.Unmarshal([]byte(tk.ResultText), &ev); err != nil {
		return nil, "evidence_stale"
	}
	if ev.CandidateID != c.ID {
		return nil, "evidence_stale"
	}
	if strings.TrimSpace(ev.AdjBasisCurrent) == "" || ev.AdjBasisCurrent != basis.Tag {
		return nil, "evidence_stale"
	}
	return &ev, ""
}

// evidenceTrials 证据包全口径试验数（预筛+贪心+坐标+排他轮次；缺省回退 tested_combos）。
// English: full-pipeline trial count of an evidence packet (fallback to tested_combos).
func evidenceTrials(ev *research.CandidateEvidence) int {
	if ev == nil {
		return 0
	}
	n := ev.TrialsPrescreen + ev.TrialsGreedy + ev.TrialsCoord + ev.TrialsRounds
	if n <= 0 {
		n = ev.TestedCombos
	}
	return n
}

// autoAdjudicateNonFactorIneligible §445 E4：非 factor 资格闸不借用因子审计 run_id，
// 只校验证据包身份/当前动态 tag 与样本、校正、holdout、2× 成本、相关性等硬字段。
// English: non-factor eligibility checks (no B4 audit run ID) over the evidence packet.
func autoAdjudicateNonFactorIneligible(db *store.DB, c *store.Candidate, basis research.AdjBasis, batchID string) string {
	if c.Kind != "pattern" && c.Kind != "weights" && c.Kind != "d1rule" {
		// depth/未知类型由分派入口给 skipped_no_metric。
		return ""
	}
	ev, why := loadCandidateEvidence(db, c, basis)
	if why != "" || ev == nil {
		return "evidence_stale"
	}
	// WQ4 / §493：事件日 PIT 降级/缺历史行业映射时禁止自动晋升（人工决策不受影响）。
	if ev.PITDegraded {
		return "pit_event_unavailable"
	}
	if c.Status != store.CandProposed && c.Status != store.CandApproved &&
		c.Status != store.CandApplied && c.Status != store.CandGrayscale {
		return "unexpected_status"
	}
	// §TQ-MTE-CONTROL（2026-12-30）：非 factor 自动批准前必须先过 MTE 前置闸（fail-closed）。
	// 旧证据包缺 contract/ledger/receipt/签名全部 skip mte_not_checked；人工审批路径不受影响。
	if mteWhy := mtePreflightForCandidate(db, c.ID, ev); mteWhy != "" {
		return mteWhy
	}
	minTrig := ev.MinTriggers
	if minTrig < research.EvidenceMinTriggers {
		minTrig = research.EvidenceMinTriggers
	}
	if ev.LowSample != 0 || ev.NOOS < minTrig {
		return "insufficient_triggers"
	}
	if ev.PValueBonf <= 0 || ev.PValueBonf >= research.EvidenceMinPValueBonf {
		return "mcc_not_significant"
	}
	if ev.HoldoutUsed {
		return "holdout_reused"
	}
	if ev.Expectancy2xCostPct <= 0 {
		return "cost_2x_negative"
	}
	if ev.CorrExisting >= research.EvidenceMaxCorr && ev.IncSharpe <= 0 {
		return "redundant_correlation"
	}
	if batchID != "" && c.RerunBatchID != "" && c.RerunBatchID != batchID {
		return "batch_mismatch"
	}
	return ""
}

// mtePreflightForCandidate §TQ-MTE-CONTROL：非 factor 自动审批的 MTE 前置闸。
// 调 MTEPreflightFromTask 校验 ledger/receipt/签名；再用单调高水位与一次性 burn 校验复核。
// 任何缺失/不匹配一律返回 "mte_not_checked"（不调用 approve/apply）。
// English: fail-closed MTE preflight with monotonic high-water and burned-once recheck.
func mtePreflightForCandidate(db *store.DB, candidateID int64, ev *research.CandidateEvidence) string {
	st, why := research.MTEPreflightFromTask(db, candidateID, ev)
	if why != "" || !st.MTEChecked || !st.SealedEvaluated || st.Receipt == nil {
		return "mte_not_checked"
	}
	prev := research.EvidenceHighWaterBaseBar
	if st.HighWaterBar != nil {
		prev = *st.HighWaterBar
	}
	if next := research.MonotonicHighWater(prev, ev.DSROOS, research.EvidenceHighWaterStepCap); next < prev-1e-12 {
		return "mte_not_checked"
	}
	req := research.SealedRequest{
		SealedSetID:        st.Receipt.SealedSetID,
		ResearchContractID: st.Receipt.ResearchContractID,
		SpecManifestHash:   st.Receipt.SpecManifestHash,
		DatasetHash:        st.Receipt.DatasetHash,
	}
	if ok, burnWhy := research.SealedOOSBurnedOnce(st.Receipt, req); ok || burnWhy != "sealed_oos_burned" {
		return "mte_not_checked"
	}
	return ""
}

// autoAdjudicateIneligible 返回候选不具备自动裁决资格的原因（空串=合格）。
// 检查项按 §5.17.1 顺序：人工锁定 → 非 factor 走独立证据闸（不借用 B4 run_id）→
// factor 按 B4 口径/数据版本/审计引用/状态/质量计数逐项校验。
func autoAdjudicateIneligible(db *store.DB, c *store.Candidate, basis research.AdjBasis, batchID string) string {
	if c.ManualDecidedAt != "" || c.DecisionSource == "manual" {
		return "manual_locked"
	}
	if c.Kind != "factor" {
		return autoAdjudicateNonFactorIneligible(db, c, basis, batchID)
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
	if why := autoAdjudicateFactorSampleGate(c); why != "" {
		return why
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

// autoAdjudicateFactorSampleGate §P1-AUTO-ADJ-LOW-N：因子候选自动审批必须有可证的有效样本量。
// 从候选审计回显 reason 中解析 `B4事件=N 入选=M`（不伪造统计值），要求入选事件数
// 不低于既有证据门槛 research.EvidenceMinTriggers；缺字段或样本不足一律 skip。
func autoAdjudicateFactorSampleGate(c *store.Candidate) string {
	if c == nil {
		return "sample_unproven"
	}
	m := regexp.MustCompile(`B4事件=(\d+)\s+入选=(\d+)`).FindStringSubmatch(c.Reason)
	if len(m) != 3 {
		return "b4_sample_unproven"
	}
	events, err1 := strconv.Atoi(m[1])
	selected, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || events <= 0 || selected < 0 || selected > events {
		return "b4_sample_unproven"
	}
	if selected < research.EvidenceMinTriggers {
		return "b4_sample_low"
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
	enabled := rules != nil && rules.Research.AutoAdjudicateOn()
	if !opts.DryRun && !enabled {
		err := fmt.Errorf("auto_adjudicate_enabled=false（%s），正式自动审批已被显式关闭阻断（先 --dry-run 审阅，必要时删掉 false 或改回 true）", cfgPath)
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
	cumulativeTrials := 0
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
					CandidateID: c.ID, AutoDecision: store.SkipIneligible,
					AutoDecisionReason: item.Reason, AutoDecidedAt: now,
				}); err != nil {
					item.Error = err.Error()
					sum.Errors++
				}
				if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
					BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
					DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
					AvgExcess: c.AvgExcess, Action: store.AutoActSkipped, SkipReason: store.SkipIneligible,
					OldStatus: c.Status, NewStatus: c.Status, CreatedAt: now,
					Status: skippedStatus(item.Error), Error: item.Error, Reason: item.Reason,
				}); rerr != nil && item.Error == "" {
					item.Error = rerr.Error()
					sum.Errors++
				}
			}
			sum.Items = append(sum.Items, item)
			continue
		}
		// §NONFACTOR-CORE-METRIC（§445）：按 kind 唯一分派；非 factor 先读证据包并跑 G0–G7 硬门槛，
		// factor 仍只认 B4 主指标 avg_excess（禁止跨指标混用）。
		var evidence *research.CandidateEvidence
		if c.Kind != "factor" {
			evidence, _ = loadCandidateEvidence(db, &c, basis)
		} else {
			// WQ4 / §493：factor 也必须尊重事件日 PIT 降级标记，不因只看 avg_excess 而误放行。
			if ev, _ := loadCandidateEvidence(db, &c, basis); ev != nil && ev.PITDegraded {
				evidence = ev
			}
		}
		if evidence != nil && evidence.PITDegraded {
			item.Action = store.AutoActSkipped
			item.SkipReason = store.SkipIneligible
			item.Reason = "pit_event_unavailable"
			sum.Skipped++
			sum.Items = append(sum.Items, item)
			continue
		}
		planned, skipReason := research.AutoDecisionForCandidate(&c, evidence)
		if c.Kind == "pattern" && evidence != nil {
			gAction, gReason := research.EvidenceGateFromTask(evidence, basis.Tag, cumulativeTrials)
			if gAction != "approve" {
				planned, skipReason = gAction, gReason
			}
		}
		if c.Kind != "factor" && evidence != nil {
			cumulativeTrials += evidenceTrials(evidence)
		}
		item.Planned = planned
		rejectReason := ""
		if planned == "reject" {
			rejectReason = skipReason
			skipReason = ""
			if rejectReason == "" && c.Kind != "factor" {
				rejectReason = research.AutoDecisionRejectReason(evidence)
			}
			item.Reason = rejectReason
		}
		if skipReason != "" {
			item.Action = store.AutoActSkipped
			item.SkipReason = skipReason
			item.Reason = skipReason
			sum.Skipped++
			if !opts.DryRun {
				if err := db.UpdateCandidateDecisionAudit(store.CandidateDecisionAudit{
					CandidateID: c.ID, AutoDecision: skipReason,
					AutoDecisionReason: skipReason, AutoDecidedAt: now,
				}); err != nil {
					item.Error = err.Error()
					sum.Errors++
				}
				if _, rerr := db.RecordAutoDecision(store.CandidateAutoDecision{
					BatchID: effBatch, CandidateID: c.ID, AdjBasis: basis.Tag,
					DataVersion: basis.DataVersion, AuditRunID: audit.RunID, Horizon: horizon,
					AvgExcess: c.AvgExcess, Action: store.AutoActSkipped, SkipReason: skipReason,
					OldStatus: c.Status, NewStatus: c.Status, CreatedAt: now,
					Status: skippedStatus(item.Error), Error: item.Error, Reason: skipReason,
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
		req := research.DecisionRequest{
			CandidateID: c.ID, Action: action, Source: "auto", BatchID: effBatch,
		}
		// factor 候选沿用 B4 口径/数据版本双校验；非 factor 的口径新鲜度已由证据包 adj_basis_current 守住。
		if c.Kind == "factor" {
			req.ExpectedBasis = basis.Tag
			req.ExpectedDataVersion = basis.DataVersion
		}
		res, derr := research.DecideCandidate(db, dataDir, req)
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
				Status: "error", Error: derr.Error(), Reason: "decision_failed",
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
			CreatedAt: now, Status: "ok", Error: "", Reason: rejectReason,
		}); rerr != nil {
			item.Error = rerr.Error()
			sum.Errors++
		}
		// §APPROVED-SWITCH-AUTOBAKE（§446）：审批通过且 auto_switch_enabled 生效（缺省开）时，
		// CLI 仅写两账号待同步队列（server 单写者消费），绝不直接改 auth.json。
		if planned == "approve" && rules != nil && rules.Research.AutoSwitchOn() {
			for _, uid := range research.SwitchSyncUIDs {
				if qerr := research.EnqueueSwitchSync(dataDir, uid, candidateSwitchRuleID(&c), "auto_adjudicate"); qerr != nil {
					log.Printf("§APPROVED-SWITCH-AUTOBAKE 入队失败 uid=%s 候选 #%d: %v", uid, c.ID, qerr)
				}
			}
		}
		sum.Items = append(sum.Items, item)
	}
	if sum.Errors > 0 {
		log.Printf("§AUTO-ADJUDICATE-FAIL 批次 %s 存在 %d 条失败（状态未推进，下次重试）", batchID, sum.Errors)
	}
	return sum, nil
}

// candidateSwitchRuleID §APPROVED-SWITCH-AUTOBAKE（§446）：候选类型到战法开关 ID 的唯一映射
// （factor/weights/d1rule → fac_<id>；pattern → pat_<id>；其它不产生开关）。
// English: maps an approved candidate kind to its applied strategy switch ID.
func candidateSwitchRuleID(c *store.Candidate) string {
	if c == nil {
		return ""
	}
	if c.Kind == "pattern" {
		return "pat_" + strconv.FormatInt(c.ID, 10)
	}
	switch c.Kind {
	case "factor", "weights", "d1rule":
		return "fac_" + strconv.FormatInt(c.ID, 10)
	}
	return ""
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

// skippedStatus 跳过留档的状态：有错记 error（可重试），无错记 skipped（不构成成功决策幂等锁）。
func skippedStatus(errMsg string) string {
	if strings.TrimSpace(errMsg) != "" {
		return "error"
	}
	return "skipped"
}

// cmdAutoAdjudicate 子命令入口：解析 flag、执行、输出 JSON/文本。
func cmdAutoAdjudicate(db *store.DB, args []string) {
	fs := flag.NewFlagSet("auto-adjudicate", flag.ContinueOnError)
	batch := fs.String("batch", "", "重跑批次号（匹配 research_candidates.rerun_batch_id；空=处理全部合格候选）")
	dataDir := fs.String("data-dir", "", "数据目录（读取 config.json 的 rules.research.auto_adjudicate_enabled）")
	dryRun := fs.Bool("dry-run", false, "只输出拟动作名单（不写库、不写文件）")
	limit := fs.Int("limit", 0, "最多处理 N 条候选（0=不限）")
	asJSON := fs.Bool("json", false, "输出 JSON 汇总")
	// §P2-AUTO-ADJUDICATE-EMPTY-BATCH：空批次曾允许一键审批全库候选；必须显式
	// 给 --batch 或 --all-eligible 二次确认，防止误触发全量自动升级。
	allEligible := fs.Bool("all-eligible", false, "显式确认处理全部合格候选（无 --batch 时必填）")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("auto-adjudicate 参数解析失败: %v", err)
	}
	if strings.TrimSpace(*batch) == "" && !*allEligible {
		log.Fatalf("§AUTO-ADJUDICATE-FAIL 空批次拒执行：请显式指定 --batch <批次号>，或加 --all-eligible 确认处理全部合格候选")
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
