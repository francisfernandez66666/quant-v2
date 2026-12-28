// shadow_seed.go — §FUYAO-STAGE3（§436）条目级 shadow 候选补齐与人工审批 CLI。
//
// 背景：8 个 financial 因子已按 owner 2026-12-27 批准写入 band，但生产研究候选里没有
// 对应的单因子条目，无法经统一审批入口创建 shadow 白名单。本文件提供两步显式人工动作：
//  1. shadow-seed：为指定因子补一条 kind=factor 的 proposed 候选（可重复执行，幂等）；
//     不伪造 B4 回测/超额证据（metric/ic_mean/ir/avg_excess 均为 0，params 标明
//     backtest_evidence=none 且带 origin=fuyao_stage3_shadow_20261228）；候选 params
//     预置 shadow=true/rule_arm=shadow，即使被旧路径误审批也保持只观察不下单。
//  2. approve-shadow：显式 RuleArm="shadow" + Source="manual" 调用统一审批服务
//     research.DecideCandidate（与 HTTP 审批端点同一副作用路径），落盘 applied_factors.json。
//
// 纪律：不手改 applied_factors.json；不改全局 rule_arm；不自动转 live；账号白名单仍由
// POST /api/config/qmt 单独维护并触发载体投递。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"strings"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

const (
	// shadowSeedOrigin 候选来源标记，用于幂等查找与人工审计；变更即视为新候选族。
	shadowSeedOrigin = "fuyao_stage3_shadow_20261228"
	// shadowSeedReason 候选理由：明确无回测证据、仅 shadow 观察用途。
	shadowSeedReason = "福耀阶段3条目级 shadow 候选（owner 2026-12-27 批准 financial band；仅观察不下单；无 B4 回测证明，不得据此转 live）"
	// shadowSeedFidelity 不冒充日K回放结论；明确此候选未做回放。
	shadowSeedFidelity = "未做回放：条目级 shadow 观察候选（无 B4 回测证据）"
)

// shadowSeedCandidatePayload 构造候选 weights JSON 的固定形状。
type shadowSeedCandidatePayload struct {
	Weights      map[string]float64 `json:"weights"`
	Directions   map[string]int     `json:"directions"`
	BuyThreshold float64            `json:"buy_threshold"`
}

// shadowSeedParamsMarker 解析候选 params 中的来源标记。
type shadowSeedParamsMarker struct {
	Origin string `json:"origin"`
}

// parseShadowSeedFactors 解析 --factors 逗号列表并去重（保持输入顺序）。
func parseShadowSeedFactors(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		f := strings.TrimSpace(p)
		if f == "" {
			continue
		}
		if seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--factors 不能为空（逗号分隔因子 ID）")
	}
	return out, nil
}

// buildShadowSeedCandidate 纯函数构造一条 shadow 观察用 factor 候选。
func buildShadowSeedCandidate(factor string, buyThreshold float64, horizon int) (*store.Candidate, error) {
	factor = strings.TrimSpace(factor)
	if factor == "" {
		return nil, fmt.Errorf("因子 ID 不能为空")
	}
	if buyThreshold <= 0 {
		return nil, fmt.Errorf("buy_threshold 必须 > 0，实得 %v", buyThreshold)
	}
	if horizon <= 0 {
		return nil, fmt.Errorf("horizon 必须 > 0，实得 %d", horizon)
	}
	factorsJSON, err := json.Marshal([]string{factor})
	if err != nil {
		return nil, err
	}
	// §FUYAO-STAGE3-BANDS：8 个 financial 的建议规则方向均为 +1（负向因子已编码在 band offset，
	// 不得二次取反）；单因子等权 1.0，仅用于 shadow 观察命中统计。
	weightsJSON, err := json.Marshal(shadowSeedCandidatePayload{
		Weights:      map[string]float64{factor: 1.0},
		Directions:   map[string]int{factor: 1},
		BuyThreshold: buyThreshold,
	})
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"origin":            shadowSeedOrigin,
		"stage":             "fuyao_stage3_shadow",
		"intent":            "shadow_observation",
		"band_approval":     "owner_2026-12-27_financial_bands",
		"backtest_evidence": "none",
		"shadow":            true,
		"rule_arm":          "shadow",
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return &store.Candidate{
		Kind:     "factor",
		Status:   store.CandProposed,
		Factors:  string(factorsJSON),
		Weights:  string(weightsJSON),
		Horizon:  horizon,
		Reason:   shadowSeedReason,
		Params:   string(paramsJSON),
		Fidelity: shadowSeedFidelity,
		// Metric/ICMean/IR/AvgExcess 保持零值：不编造任何回测/统计证据。
	}, nil
}

// findShadowSeedCandidate 在既有候选中按单因子 + params.origin 查找，保证幂等。
func findShadowSeedCandidate(cands []store.Candidate, factor string) *store.Candidate {
	for i := range cands {
		c := &cands[i]
		if c.Kind != "factor" {
			continue
		}
		var factors []string
		if json.Unmarshal([]byte(c.Factors), &factors) != nil || len(factors) != 1 || factors[0] != factor {
			continue
		}
		var marker shadowSeedParamsMarker
		if json.Unmarshal([]byte(c.Params), &marker) != nil || marker.Origin != shadowSeedOrigin {
			continue
		}
		return c
	}
	return nil
}

// seedShadowCandidate 幂等补齐单因子候选；返回候选与是否新建。
func seedShadowCandidate(db *store.DB, factor string, buyThreshold float64, horizon int) (*store.Candidate, bool, error) {
	cands, err := db.ListCandidates("")
	if err != nil {
		return nil, false, err
	}
	if existing := findShadowSeedCandidate(cands, factor); existing != nil {
		if existing.Status == store.CandRejected {
			return existing, false, fmt.Errorf("因子 %s 的 shadow 候选 #%d 已被驳回，拒绝自动重建", factor, existing.ID)
		}
		return existing, false, nil
	}
	cand, err := buildShadowSeedCandidate(factor, buyThreshold, horizon)
	if err != nil {
		return nil, false, err
	}
	id, err := db.SaveCandidate(cand)
	if err != nil {
		return nil, false, err
	}
	cand.ID = id
	return cand, true, nil
}

// cmdShadowSeed 执行 shadow-seed 子命令：为逗号分隔的因子补齐 proposed 候选。
// 用法：research --db <trading.db> shadow-seed --factors RDRatio,FCF [--threshold 70] [--horizon 5]
func cmdShadowSeed(db *store.DB, args []string) error {
	fs := flag.NewFlagSet("shadow-seed", flag.ContinueOnError)
	factorsRaw := fs.String("factors", "", "逗号分隔的因子 ID 列表（如 RDRatio,FCF）")
	threshold := fs.Float64("threshold", 70, "复合分买入阈值（1..100，缺省 70）")
	horizon := fs.Int("horizon", 5, "前瞻天数（缺省 5）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *threshold <= 0 || *threshold > 100 {
		return fmt.Errorf("--threshold 必须在 (0,100]，实得 %v", *threshold)
	}
	factors, err := parseShadowSeedFactors(*factorsRaw)
	if err != nil {
		return err
	}
	created, existing := 0, 0
	for _, factor := range factors {
		c, isNew, err := seedShadowCandidate(db, factor, *threshold, *horizon)
		if err != nil {
			return fmt.Errorf("因子 %s: %w", factor, err)
		}
		action := "existing"
		if isNew {
			action = "created"
			created++
		} else {
			existing++
		}
		fmt.Printf("SHADOW_SEED_CANDIDATE factor=%s candidate=%d status=%s action=%s\n",
			factor, c.ID, c.Status, action)
	}
	fmt.Printf("SHADOW_SEED_RESULT total=%d created=%d existing=%d\n", len(factors), created, existing)
	return nil
}

// approveShadowCandidate 通过统一审批服务以人工 shadow 意图审批单条候选。
func approveShadowCandidate(db *store.DB, dataDir string, id int64) (research.DecisionResult, error) {
	if id <= 0 {
		return research.DecisionResult{}, fmt.Errorf("--id 必须为正整数")
	}
	return research.DecideCandidate(db, dataDir, research.DecisionRequest{
		CandidateID: id,
		Action:      research.DecisionApprove,
		Source:      "manual",
		RuleArm:     "shadow",
	})
}

// cmdApproveShadow 执行 approve-shadow 子命令：显式 shadow 人工审批，不自动转 live。
// 用法：research --db <trading.db> approve-shadow --id <candidate_id>
func cmdApproveShadow(db *store.DB, dataDir string, args []string) error {
	fs := flag.NewFlagSet("approve-shadow", flag.ContinueOnError)
	id := fs.Int64("id", 0, "候选 ID（必填）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 {
		return fmt.Errorf("--id 必填且必须为正整数")
	}
	res, err := approveShadowCandidate(db, dataDir, *id)
	if err != nil {
		return err
	}
	fmt.Printf("SHADOW_APPROVE_RESULT candidate=%d old_status=%s new_status=%s applied_kind=%s rule_arm=%s reload_required=%v\n",
		res.CandidateID, res.OldStatus, res.NewStatus, res.AppliedKind, res.RuleArm, res.ReloadRequired)
	return nil
}
