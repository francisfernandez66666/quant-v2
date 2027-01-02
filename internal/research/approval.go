// approval.go — §AUTO-ADJUDICATE 统一审批服务（人工 handler 与自动裁决共用同一副作用路径）。
//
// 设计要点：
//   - 安全顺序沿用旧 handler：Apply 失败不改状态；Apply 成功先写 approved，可应用类型再写 applied；
//   - reject 复用同一移除/禁用语义，库里本无条目视为已收敛；
//   - 自动来源在 manual_decided_at 非空或 decision_source=manual 时永久不覆盖人工决定；
//   - §NONFACTOR-CORE-METRIC（§445）：唯一总入口 AutoDecisionForCandidate 按 kind 分派：
//     factor → AutoDecisionForExcess（只认 B4 主指标 avg_excess）；pattern → 样本外
//     t_oos/DSR_oos（AutoDecisionForNonFactor）；weights → 增量 Sharpe/IR；
//     d1rule → Rank IC t/ICIR；depth/未知 → skip/skipped_no_metric，禁止跨指标混用。
package research

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// DecisionAction 审批动作（approve | reject | grayscale）。
type DecisionAction string

const (
	DecisionApprove DecisionAction = "approve"
	DecisionReject  DecisionAction = "reject"
	// DecisionGrayscale §500：灰度观察动作收编进统一审批服务（此前 HTTP/CLI 各自直写
	// 状态/灰度库，无人工锁、无审计、无意图账）。ApplyGrayscale 本身幂等（同 candidate_id
	// 不重复追加），经统一服务后自动裁决按 ManualDecidedAt/DecisionSource 正确锁死。
	DecisionGrayscale DecisionAction = "grayscale"
)

// ErrManualDecisionLocksAuto 人工决定已锁定候选，自动任务不得覆盖。
var ErrManualDecisionLocksAuto = errors.New("research: candidate locked by manual decision")

// ErrRuleArmConflict 由 apply.go 定义：同 ID 条目 CandID 或 arm 不一致时由 Apply 阶段 fail-closed。

// DecisionRequest 统一审批请求。
type DecisionRequest struct {
	CandidateID         int64
	Action              DecisionAction
	Source              string // manual | auto
	BatchID             string
	ExpectedBasis       string
	ExpectedDataVersion string
	// RuleArm §FUYAO-S3-SHADOW-APPROVAL：显式条目级 arm 意图；空串=legacy，仅 factor approve 接受 live/shadow。
	RuleArm string
}

// DecisionResult 统一审批结果。
type DecisionResult struct {
	CandidateID    int64
	OldStatus      string
	NewStatus      string
	AppliedKind    string
	Source         string
	Reason         string
	ReloadRequired bool
	// RuleArm 回显本次显式 arm 意图（空串=legacy）。
	RuleArm string
}

// CandidateEvidence §NONFACTOR-CORE-METRIC（§445）：非 factor 候选证据包（research_tasks.result_text JSON）。
// 字段与 docs/RESEARCH_NONFACTOR_VALIDATION_20261227.md §5.5/§6 对齐；factor 不使用本结构。
type CandidateEvidence struct {
	CandidateID         int64   `json:"candidate_id"`
	AdjBasisCurrent     string  `json:"adj_basis_current"`
	WindowStart         string  `json:"window_start,omitempty"`
	WindowEnd           string  `json:"window_end,omitempty"`
	NOOS                int     `json:"n_oos"`
	MinTriggers         int     `json:"min_triggers,omitempty"`
	LowSample           int     `json:"low_sample,omitempty"`
	ExpectancyOOSPct    float64 `json:"expectancy_oos_pct"`
	TOOS                float64 `json:"t_oos"`
	DSROOS              float64 `json:"dsr_oos"`
	TestedCombos        int     `json:"tested_combos"`
	PValueBonf          float64 `json:"p_value_bonf"`
	SharpeOOS           float64 `json:"sharpe_oos"`
	MDDOOS              float64 `json:"mdd_oos"`
	CalmarOOS           float64 `json:"calmar_oos"`
	Expectancy2xCostPct float64 `json:"expectancy_2x_cost_pct"`
	CorrExisting        float64 `json:"corr_existing"`
	WFE                 float64 `json:"wfe"`
	HoldoutUsed         bool    `json:"holdout_used"`
	Fidelity            string  `json:"fidelity,omitempty"`
	OOSStart            string  `json:"oos_start,omitempty"`
	OOSEnd              string  `json:"oos_end,omitempty"`
	PBO                 float64 `json:"pbo"`
	Skew                float64 `json:"skew"`
	Kurt                float64 `json:"kurt"`
	TrialsPrescreen     int     `json:"trials_prescreen,omitempty"`
	TrialsGreedy        int     `json:"trials_greedy,omitempty"`
	TrialsCoord         int     `json:"trials_coord,omitempty"`
	TrialsRounds        int     `json:"trials_rounds,omitempty"`
	VerifyOK            *bool   `json:"verify_ok,omitempty"`
	ParetoOK            *bool   `json:"pareto_ok,omitempty"`
	IncSharpe           float64 `json:"incremental_sharpe,omitempty"`
	IncIR               float64 `json:"incremental_ir,omitempty"`
	RankICt             float64 `json:"rank_ic_t,omitempty"`
	ICIR                float64 `json:"icir,omitempty"`
	// WinRate/ProfitFactor/MDDOOS 等风险现实性读数（G5 Pareto 硬门槛）；缺省 0 仍按门槛 fail-closed。
	WinRate         float64 `json:"win_rate,omitempty"`
	ProfitFactor    float64 `json:"profit_factor,omitempty"`
	StaleAdjBasis   bool    `json:"stale_adj_basis,omitempty"`
	DemotedDisabled bool    `json:"demoted_disabled,omitempty"`
	// §TQ-MTE-CONTROL（2026-12-30）：多重检验防御读数（全部 omitempty，旧证据包缺字段=未校验）。
	// 不复用/不改 HoldoutUsed；ResearchContractID 绑定预注册 manifest，更新 result_text 不能自填新合同。
	ResearchContractID string   `json:"research_contract_id,omitempty"`
	NEff               *int     `json:"n_eff,omitempty"`
	HighWaterBar       *float64 `json:"high_water_bar,omitempty"`
	MTEChecked         *bool    `json:"mte_checked,omitempty"`
	SealedEvaluated    *bool    `json:"sealed_evaluated,omitempty"`
	// WQ4 / §493：事件日 PIT 契约缺历史行业映射/池覆盖时置 true，禁止自动晋级伪装通过。
	PITDegraded bool `json:"pit_degraded,omitempty"`
}

// AutoDecisionForExcess 唯一 B4 符号判据：仅按主指标 AvgExcess 分流。
// >0 自动通过；<0 自动驳回；==0 / NaN / Inf 跳过并返回原因。
func AutoDecisionForExcess(AvgExcess float64) (action, reason string) {
	if math.IsNaN(AvgExcess) || math.IsInf(AvgExcess, 0) {
		return "skip", "skipped_no_metric"
	}
	if AvgExcess > 0 {
		return "approve", ""
	}
	if AvgExcess == 0 {
		return "skip", "skipped_zero"
	}
	return "reject", ""
}

// AutoDecisionForNonFactor 非 factor 核心判据：以样本外 t_oos / DSR_oos 裁决。
// t_oos<0 → reject；t_oos≥3.0 且 DSR_oos≥0.95 → approve；其余 skip 并返回细因。
func AutoDecisionForNonFactor(TOOS, DSROOS float64) (action, reason string) {
	if math.IsNaN(TOOS) || math.IsInf(TOOS, 0) || math.IsNaN(DSROOS) || math.IsInf(DSROOS, 0) {
		return "skip", "skipped_no_metric"
	}
	if TOOS < 0 {
		return "reject", ""
	}
	margin := math.Min(TOOS-3.0, (DSROOS-0.95)/0.95)
	if margin >= 0 {
		return "approve", ""
	}
	return "skip", "core_metric_below_gate"
}

// AutoDecisionRejectReason §NONFACTOR-CORE-METRIC：非 factor 的拒绝细因。
// t_oos<0 → core_metric_below_gate；2× 成本转负 → cost_2x_negative。
func AutoDecisionRejectReason(ev *CandidateEvidence) string {
	if ev == nil {
		return "core_metric_below_gate"
	}
	if ev.Expectancy2xCostPct <= 0 {
		return "cost_2x_negative"
	}
	return "core_metric_below_gate"
}

// AutoDecisionForCandidate 唯一总入口：按 kind 分派核心指标，禁止跨指标混用。
// factor → B4；pattern → t_oos/DSR_oos；weights → 增量 Sharpe/IR；d1rule → Rank IC t/ICIR；
// depth 及其它无核心指标类型 → skip/skipped_no_metric。
func AutoDecisionForCandidate(c *store.Candidate, evidence *CandidateEvidence) (action, reason string) {
	if c == nil {
		return "skip", "skipped_no_metric"
	}
	switch c.Kind {
	case "factor":
		return AutoDecisionForExcess(c.AvgExcess)
	case "pattern":
		if evidence == nil {
			return "skip", "skipped_no_metric"
		}
		if evidence.HoldoutUsed {
			return "skip", "holdout_reused"
		}
		if evidence.Expectancy2xCostPct <= 0 {
			return "reject", "cost_2x_negative"
		}
		return AutoDecisionForNonFactor(evidence.TOOS, evidence.DSROOS)
	case "weights":
		if evidence == nil {
			return "skip", "skipped_no_metric"
		}
		return decisionForWeights(evidence)
	case "d1rule":
		if evidence == nil {
			return "skip", "skipped_no_metric"
		}
		return decisionForD1Rule(evidence)
	case "depth":
		return "skip", "skipped_no_metric"
	default:
		return "skip", "skipped_no_metric"
	}
}

// decisionForWeights 权重候选的样本外增量 Sharpe/IR 判据（证据缺失时调用方已拦截）。
func decisionForWeights(ev *CandidateEvidence) (action, reason string) {
	if ev.IncSharpe > 0 && ev.IncIR > 0 {
		return "approve", ""
	}
	if ev.IncSharpe < 0 || ev.IncIR < 0 {
		return "reject", ""
	}
	return "skip", "skipped_below_gate"
}

// decisionForD1Rule 日级打分规则的样本外 Rank IC t / ICIR 判据。
func decisionForD1Rule(ev *CandidateEvidence) (action, reason string) {
	if ev.RankICt >= 3.0 && ev.ICIR > 0 {
		return "approve", ""
	}
	if ev.RankICt < 0 || ev.ICIR < 0 {
		return "reject", ""
	}
	return "skip", "skipped_below_gate"
}

// DecideCandidate 统一审批服务入口。
// source=manual 时写 decision_source=manual 与 manual_decided_at；source=auto 时写 auto_*。
func DecideCandidate(db *store.DB, dataDir string, req DecisionRequest) (DecisionResult, error) {
	if db == nil {
		return DecisionResult{}, errors.New("research: nil store")
	}
	action := DecisionAction(strings.ToLower(strings.TrimSpace(string(req.Action))))
	if action != DecisionApprove && action != DecisionReject && action != DecisionGrayscale {
		return DecisionResult{}, fmt.Errorf("research: unsupported decision action %q", req.Action)
	}
	// §FUYAO-S3-SHADOW-APPROVAL：显式 arm 仅允许 approve 且取值严格为 live/shadow；
	// 非法值不做裁剪/大小写归一，避免 "live " / "SHADOW" 被静默放行。
	// §500：grayscale 与 rule_arm 组合显式拒绝（灰度是 paper A/B，不是 arm 语义）。
	arm := req.RuleArm
	if arm != "" && action != DecisionApprove {
		return DecisionResult{}, fmt.Errorf("%w: action %q 不接受 rule_arm", ErrRuleArmInvalid, action)
	}
	if arm != "" && arm != "live" && arm != "shadow" {
		return DecisionResult{}, fmt.Errorf("%w: 非法 rule_arm=%q（只允许 live/shadow）", ErrRuleArmInvalid, arm)
	}
	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "" {
		source = "manual"
	}
	// shadow 只能由人工审批创建：在读取候选/任何写库、写配置之前即拒绝自动路径。
	if arm == "shadow" && source != "manual" {
		return DecisionResult{}, fmt.Errorf("%w: source=%q 不能创建 shadow 条目", ErrRuleArmManualOnly, source)
	}
	c, err := db.CandidateByID(req.CandidateID)
	if err != nil {
		return DecisionResult{}, err
	}
	if c == nil {
		return DecisionResult{}, fmt.Errorf("research: candidate %d not found", req.CandidateID)
	}
	// 显式 arm 仅支持 factor 候选；pattern/weights 不走本机制（灰度是 paper A/B，语义不同）。
	if arm != "" && c.Kind != "factor" {
		return DecisionResult{}, fmt.Errorf("%w: kind=%s", ErrRuleArmFactorOnly, c.Kind)
	}
	if source == "auto" {
		if strings.TrimSpace(c.ManualDecidedAt) != "" || strings.TrimSpace(c.DecisionSource) == "manual" {
			return DecisionResult{CandidateID: c.ID, OldStatus: c.Status, NewStatus: c.Status, Source: source, Reason: "manual_locked"},
				ErrManualDecisionLocksAuto
		}
		if req.ExpectedBasis != "" && c.AdjBasis != req.ExpectedBasis {
			return DecisionResult{}, fmt.Errorf("research: candidate basis %q != expected %q", c.AdjBasis, req.ExpectedBasis)
		}
		if req.ExpectedDataVersion != "" && c.B4DataVersion != req.ExpectedDataVersion {
			return DecisionResult{}, fmt.Errorf("research: candidate data_version %q != expected %q", c.B4DataVersion, req.ExpectedDataVersion)
		}
	}
	res := DecisionResult{CandidateID: c.ID, OldStatus: c.Status, NewStatus: c.Status, Source: source,
		AppliedKind: appliedKindOf(c.Kind), RuleArm: arm}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	// §500 S1：全部前置校验已通过、任何文件副作用发生之前，先写 intent=pending
	// （同 candidate+action 存在 pending/executing 行时复用——重试幂等续跑）。
	intentID, intentReused, ierr := db.UpsertResearchDecisionIntent(store.ResearchDecisionIntent{
		CandidateID: c.ID, Action: string(action), Source: source, RuleArm: arm})
	if ierr != nil {
		return res, fmt.Errorf("写决策意图账失败(状态未变更): %w", ierr)
	}
	if intentReused {
		log.Printf("[research] §500 决策意图复用 candidate=%d action=%s intent=%d（重试幂等续跑）",
			c.ID, action, intentID)
	}
	if ierr := db.UpdateResearchDecisionIntent(intentID, store.ResearchIntentExecuting, "", ""); ierr != nil {
		return res, fmt.Errorf("决策意图置 executing 失败(状态未变更): %w", ierr)
	}
	// failIntent §500：任一步失败 → intent=failed+reason，返回 error；已成功子步骤不回滚
	// （副作用函数幂等，重试从 S2 续跑）。
	failIntent := func(r DecisionResult, err error) (DecisionResult, error) {
		_ = db.UpdateResearchDecisionIntent(intentID, store.ResearchIntentFailed, err.Error(), "")
		return r, err
	}
	switch action {
	case DecisionApprove:
		applied := false
		reload := false
		switch c.Kind {
		case "weights":
			if err := ApplyWeights(dataDir, c); err != nil {
				return failIntent(res, fmt.Errorf("应用权重失败(状态未变更，可修复后重新审批): %w", err))
			}
			applied = true
		case "factor":
			if arm != "" {
				// §FUYAO-S3-SHADOW-APPROVAL：显式 arm 走独立入口；失败不推进候选状态/审计。
				basis, ok := CurrentAdjBasis()
				if !ok {
					return failIntent(res, fmt.Errorf("应用因子规则失败(状态未变更，可修复后重新审批): %w",
						fmt.Errorf("%w: ApplyFactorRuleWithBasisAndArm 需要先刷新动态口径", ErrAdjBasisUnavailable)))
				}
				if err := ApplyFactorRuleWithBasisAndArm(dataDir, c, basis, arm); err != nil {
					return failIntent(res, fmt.Errorf("应用因子规则失败(状态未变更，可修复后重新审批): %w", err))
				}
			} else if err := ApplyFactorRule(dataDir, c); err != nil {
				return failIntent(res, fmt.Errorf("应用因子规则失败(状态未变更，可修复后重新审批): %w", err))
			}
			applied = true
			reload = true
		case "pattern":
			if err := ApplyPatternRule(dataDir, c); err != nil {
				return failIntent(res, fmt.Errorf("应用形态规则失败(状态未变更，可修复后重新审批): %w", err))
			}
			applied = true
			reload = true
		case SectorQuadrantKind:
			if err := ApplySectorQuadrantShadow(dataDir, c); err != nil {
				return failIntent(res, fmt.Errorf("写四象限影子参数失败(状态未变更，可修复后重新审批): %w", err))
			}
			applied = true
		}
		if err := db.UpdateCandidateStatus(c.ID, store.CandApproved); err != nil {
			return failIntent(res, err)
		}
		res.NewStatus = store.CandApproved
		if applied {
			if err := db.UpdateCandidateStatus(c.ID, store.CandApplied); err != nil {
				return failIntent(res, err)
			}
			res.NewStatus = store.CandApplied
			res.ReloadRequired = reload
		}
	case DecisionGrayscale:
		// §500：灰度观察统一走审批服务（ApplyGrayscale 幂等；arm+grayscale 已在入口拒绝）。
		if c.Kind != "factor" && c.Kind != "pattern" {
			return failIntent(res, fmt.Errorf("灰度仅支持 factor/pattern 候选（kind=%s）", c.Kind))
		}
		if err := ApplyGrayscale(dataDir, c); err != nil {
			return failIntent(res, fmt.Errorf("写入灰度库失败(状态未变更): %w", err))
		}
		if err := db.UpdateCandidateStatus(c.ID, StatusGrayscale); err != nil {
			return failIntent(res, err)
		}
		res.NewStatus = StatusGrayscale
	case DecisionReject:
		if c.Status == store.CandApplied || c.Status == store.CandApproved {
			if dataDir == "" {
				return failIntent(res, errors.New("研究库未接入"))
			}
			libID := "fac_" + strconv.FormatInt(c.ID, 10)
			if c.Kind == "pattern" {
				libID = "pat_" + strconv.FormatInt(c.ID, 10)
			}
			if c.Kind == "factor" || c.Kind == "pattern" {
				var remErr error
				if c.Kind == "pattern" {
					remErr = RemoveAppliedPatternRule(dataDir, libID)
				} else {
					remErr = RemoveAppliedFactorRule(dataDir, libID)
				}
				if remErr != nil && !strings.Contains(remErr.Error(), "不存在") {
					return failIntent(res, fmt.Errorf("从战法库移除失败(状态未变更): %w", remErr))
				}
				res.ReloadRequired = true
			}
		}
		if err := db.UpdateCandidateStatus(c.ID, store.CandRejected); err != nil {
			return failIntent(res, err)
		}
		// §P1-CLI-APPROVAL-MANUAL-LOCK-MISSING：HTTP/CLI/自动否决共用 G7 撤开关队列，
		// 由单写者 server 消费并从两账号 qmt.strategies 移除 fac_/pat_ ID、排
		// carrier_urgent，避免规则表已删但白名单残留导致 sync_strategy_switches.py rule_missing。
		if (c.Kind == "factor" || c.Kind == "pattern") && dataDir != "" {
			ruleID := "fac_" + strconv.FormatInt(c.ID, 10)
			if c.Kind == "pattern" {
				ruleID = "pat_" + strconv.FormatInt(c.ID, 10)
			}
			if err := EnqueueSwitchWithdraw(dataDir, ruleID); err != nil {
				return failIntent(res, fmt.Errorf("否决白名单同步入队失败(状态未变更): %w", err))
			}
		}
		res.NewStatus = store.CandRejected
	}
	audit := store.CandidateDecisionAudit{CandidateID: c.ID}
	if source == "auto" {
		audit.DecisionSource = "auto"
		if res.NewStatus == store.CandRejected {
			audit.AutoDecision = store.CandAutoRejected
		} else {
			audit.AutoDecision = store.CandAutoApproved
		}
		audit.AutoDecidedAt = now
	} else {
		audit.DecisionSource = "manual"
		audit.ManualDecidedAt = now
	}
	if err := persistDecisionAudit(db, audit); err != nil {
		return failIntent(res, err)
	}
	// §500 S4：审计落库成功才把意图账收口为 done（附产物指纹账）。
	if derr := db.UpdateResearchDecisionIntent(intentID, store.ResearchIntentDone, "", sideEffectLogOf(dataDir, res)); derr != nil {
		return failIntent(res, derr)
	}
	res.AppliedKind = appliedKindOf(c.Kind)
	return res, nil
}

// auditPersistHook §500 测试缝：非 nil 时替换默认审计落库实现（生产恒 nil，行为零变化）。
var auditPersistHook func(*store.DB, store.CandidateDecisionAudit) error

// persistDecisionAudit 审计落库单一入口（A3/A6 故障注入点）。
func persistDecisionAudit(db *store.DB, a store.CandidateDecisionAudit) error {
	if auditPersistHook != nil {
		return auditPersistHook(db, a)
	}
	return db.UpdateCandidateDecisionAudit(a)
}

// sideEffectLogOf §500 记录本次审批实际写过的产物文件指纹（sha256 前 16 位），
// 供意图账审计与重试幂等复核（读不到的文件按缺席记录，不伪造）。
func sideEffectLogOf(dataDir string, res DecisionResult) string {
	names := map[string]string{
		"weights": "applied_rules.json",
		"factor":  "applied_factors.json",
		"pattern": "applied_patterns.json",
	}
	_ = res
	if dataDir == "" {
		return ""
	}
	parts := make([]string, 0, 4)
	for kind, name := range names {
		raw, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		parts = append(parts, kind+"="+hex.EncodeToString(sum[:])[:16])
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// appliedKindOf 候选类型的落盘产物类别（空=不可应用类型）。
func appliedKindOf(kind string) string {
	switch kind {
	case "weights", "factor", "pattern":
		return kind
	case SectorQuadrantKind:
		return "sector_quadrant_shadow"
	default:
		return ""
	}
}

// CandidateDecisionSummary 从候选记录推导只读自动裁决摘要（CLI/报表共用）。
func CandidateDecisionSummary(c *store.Candidate) map[string]any {
	out := map[string]any{
		"candidate_id":              c.ID,
		"kind":                      c.Kind,
		"status":                    c.Status,
		"avg_excess":                c.AvgExcess,
		"adj_basis":                 c.AdjBasis,
		"b4_data_version":           c.B4DataVersion,
		"b4_status":                 c.B4Status,
		"decision_source":           c.DecisionSource,
		"manual_decided_at":         c.ManualDecidedAt,
		"auto_decision":             c.AutoDecision,
		"auto_decided_at":           c.AutoDecidedAt,
		"b4_bad_adj_stocks":         c.B4BadAdjStocks,
		"b4_skipped_events_bad_adj": c.B4SkippedEventsBadAdj,
	}
	return out
}

// ParseCandidateHorizon 读取候选主 horizon（0 时保持原值）。
func ParseCandidateHorizon(c *store.Candidate) int {
	if c == nil {
		return 0
	}
	if c.B4Horizon > 0 {
		return c.B4Horizon
	}
	return c.Horizon
}

// CandidateFactorsList 解析候选 factors JSON（数组或对象，仅诊断）。
func CandidateFactorsList(c *store.Candidate) []string {
	if c == nil {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(c.Factors), &out); err != nil {
		return nil
	}
	return out
}

// LogDecision 统一审批日志（供 server/CLI 复用）。
func LogDecision(res DecisionResult, err error) {
	if err != nil {
		log.Printf("[research] §ADJ-AUTO 候选 #%d 决定失败 source=%s: %v", res.CandidateID, res.Source, err)
		return
	}
	log.Printf("[research] 候选 #%d 决定完成 source=%s %s -> %s kind=%s", res.CandidateID, res.Source, res.OldStatus, res.NewStatus, res.AppliedKind)
}

var _ = time.RFC3339

// TransitionFactorArm 将已应用的 legacy live 因子条目原地转为条目级 shadow 观察（§SHADOW-ARM-TRANSITION §460）。
// 仅允许人工（actor 非空）对 factor 候选执行 shadow 转换；保留运行统计与 applied_at，不新增条目。
func TransitionFactorArm(db *store.DB, dataDir string, c *store.Candidate, basis AdjBasis, targetArm, actor string) error {
	if strings.TrimSpace(actor) == "" {
		return fmt.Errorf("%w: arm transition is manual-only", ErrRuleArmManualOnly)
	}
	if strings.TrimSpace(targetArm) != "shadow" {
		return fmt.Errorf("%w: target arm must be shadow (got %q)", ErrRuleArmManualOnly, targetArm)
	}
	if c == nil {
		return errors.New("research: nil candidate")
	}
	if c.Kind != "factor" {
		return fmt.Errorf("%w: kind=%s", ErrRuleArmFactorOnly, c.Kind)
	}
	if basis.Tag == "" || basis.Legacy() {
		return fmt.Errorf("%w: 拒绝空/旧复权口径条目", ErrAdjBasisUnavailable)
	}
	id := "fac_" + strconv.FormatInt(c.ID, 10)
	entries, err := ListAppliedFactorRules(dataDir)
	if err != nil {
		return err
	}
	found := -1
	for i := range entries {
		if entries[i].ID != id {
			continue
		}
		if entries[i].CandID != c.ID {
			return fmt.Errorf("%w: id=%s candidate mismatch", ErrRuleArmConflict, id)
		}
		found = i
		break
	}
	if found < 0 {
		return fmt.Errorf("%w: applied entry %s not found", ErrRuleArmConflict, id)
	}
	e := &entries[found]
	if e.AdjBasis != basis.Tag {
		return fmt.Errorf("%w: adj_basis mismatch existing=%q current=%q", ErrRuleArmConflict, e.AdjBasis, basis.Tag)
	}
	if e.Shadow && e.RuleArm == "shadow" {
		return nil
	}
	if effectiveFactorArm(*e) == "off" {
		return fmt.Errorf("%w: cannot transition off entry %s", ErrRuleArmConflict, id)
	}
	// 原子原地更新：只改 shadow/rule_arm/adj_basis，保留 SignalCount/Win/Loss/CumReturn/AppliedAt。
	e.Shadow = true
	e.RuleArm = "shadow"
	e.AdjBasis = basis.Tag
	if err := saveAppliedFactors(dataDir, entries); err != nil {
		return err
	}
	opslog.Audit("research_arm_transition", actor, id, "legacy_live->shadow")
	if db != nil {
		now := cntime.Now().Format("2006-01-02 15:04:05")
		// §500 A6：审计写失败不再静默吞（全仓唯一一处 `_ =` 审计）——副作用文件已写则靠
		// 意图账 + 重试幂等（TransitionFactorArm 对已 shadow 条目幂等返回 nil），不丢失败。
		if err := persistDecisionAudit(db, store.CandidateDecisionAudit{
			CandidateID: c.ID, DecisionSource: "manual", ManualDecidedAt: now,
		}); err != nil {
			return fmt.Errorf("research: arm transition audit persist failed: %w", err)
		}
	}
	for _, uid := range SwitchSyncUIDs {
		if err := EnqueueSwitchSync(dataDir, uid, id, "research_arm_transition"); err != nil {
			log.Printf("[research] §SHADOW-ARM-TRANSITION 排载体同步失败 uid=%s rule=%s: %v", uid, id, err)
		}
	}
	return nil
}

// EffectiveFactorArm 返回条目级有效 arm（只读；供库视图/测试复用，不改条目）。
func EffectiveFactorArm(e AppliedFactorEntry) string {
	return effectiveFactorArm(e)
}
