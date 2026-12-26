// approval.go — §AUTO-ADJUDICATE 统一审批服务（人工 handler 与自动裁决共用同一副作用路径）。
//
// 设计要点：
//   - 安全顺序沿用旧 handler：Apply 失败不改状态；Apply 成功先写 approved，可应用类型再写 applied；
//   - reject 复用同一移除/禁用语义，库里本无条目视为已收敛；
//   - 自动来源在 manual_decided_at 非空或 decision_source=manual 时永久不覆盖人工决定；
//   - 符号判据唯一入口 AutoDecisionForExcess（只认 B4 主指标 avg_excess）。
package research

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// DecisionAction 审批动作（approve | reject）。
type DecisionAction string

const (
	DecisionApprove DecisionAction = "approve"
	DecisionReject  DecisionAction = "reject"
)

// ErrManualDecisionLocksAuto 人工决定已锁定候选，自动任务不得覆盖。
var ErrManualDecisionLocksAuto = errors.New("research: candidate locked by manual decision")

// DecisionRequest 统一审批请求。
type DecisionRequest struct {
	CandidateID         int64
	Action              DecisionAction
	Source              string // manual | auto
	BatchID             string
	ExpectedBasis       string
	ExpectedDataVersion string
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
}

// AutoDecisionForExcess 唯一符号判据：仅按 B4 主指标 avg_excess 分流。
// >0 自动通过；<0 自动驳回；==0 / NaN / Inf 跳过并返回原因。
func AutoDecisionForExcess(avgExcess float64) (action, reason string) {
	switch {
	case math.IsNaN(avgExcess) || math.IsInf(avgExcess, 0):
		return "skip", "skipped_no_metric"
	case avgExcess > 0:
		return "approve", ""
	case avgExcess < 0:
		return "reject", ""
	default:
		return "skip", "skipped_zero"
	}
}

// DecideCandidate 统一审批服务入口。
// source=manual 时写 decision_source=manual 与 manual_decided_at；source=auto 时写 auto_*。
func DecideCandidate(db *store.DB, dataDir string, req DecisionRequest) (DecisionResult, error) {
	if db == nil {
		return DecisionResult{}, errors.New("research: nil store")
	}
	action := DecisionAction(strings.ToLower(strings.TrimSpace(string(req.Action))))
	if action != DecisionApprove && action != DecisionReject {
		return DecisionResult{}, fmt.Errorf("research: unsupported decision action %q", req.Action)
	}
	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "" {
		source = "manual"
	}
	c, err := db.CandidateByID(req.CandidateID)
	if err != nil {
		return DecisionResult{}, err
	}
	if c == nil {
		return DecisionResult{}, fmt.Errorf("research: candidate %d not found", req.CandidateID)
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
		AppliedKind: appliedKindOf(c.Kind)}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	switch action {
	case DecisionApprove:
		applied := false
		reload := false
		switch c.Kind {
		case "weights":
			if err := ApplyWeights(dataDir, c); err != nil {
				return res, fmt.Errorf("应用权重失败(状态未变更，可修复后重新审批): %w", err)
			}
			applied = true
		case "factor":
			if err := ApplyFactorRule(dataDir, c); err != nil {
				return res, fmt.Errorf("应用因子规则失败(状态未变更，可修复后重新审批): %w", err)
			}
			applied = true
			reload = true
		case "pattern":
			if err := ApplyPatternRule(dataDir, c); err != nil {
				return res, fmt.Errorf("应用形态规则失败(状态未变更，可修复后重新审批): %w", err)
			}
			applied = true
			reload = true
		case SectorQuadrantKind:
			if err := ApplySectorQuadrantShadow(dataDir, c); err != nil {
				return res, fmt.Errorf("写四象限影子参数失败(状态未变更，可修复后重新审批): %w", err)
			}
			applied = true
		}
		if err := db.UpdateCandidateStatus(c.ID, store.CandApproved); err != nil {
			return res, err
		}
		res.NewStatus = store.CandApproved
		if applied {
			if err := db.UpdateCandidateStatus(c.ID, store.CandApplied); err != nil {
				return res, err
			}
			res.NewStatus = store.CandApplied
			res.ReloadRequired = reload
		}
	case DecisionReject:
		if c.Status == store.CandApplied || c.Status == store.CandApproved {
			if dataDir == "" {
				return res, errors.New("研究库未接入")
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
					return res, fmt.Errorf("从战法库移除失败(状态未变更): %w", remErr)
				}
				res.ReloadRequired = true
			}
		}
		if err := db.UpdateCandidateStatus(c.ID, store.CandRejected); err != nil {
			return res, err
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
	if err := db.UpdateCandidateDecisionAudit(audit); err != nil {
		return res, err
	}
	res.AppliedKind = appliedKindOf(c.Kind)
	return res, nil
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
