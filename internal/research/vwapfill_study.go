// vwapfill_study.go — §VWAP-FILL-OFFLINE-STUDY 纯函数离线研究口径（2026-12-31）。
//
// 只读评估有界追价（chase cap）与低波离场候选参数的成交率/实现短差/回让成本，
// 样本不足绝不输出 proposed_params；研究结果不自动改仓库出厂默认。
package research

import "math"

// VwapFillSample 单笔 PIT 决策样本：决策时刻冻结的盘口/VWAP/目标价与柜台结果。
type VwapFillSample struct {
	Symbol       string  `json:"symbol"`
	Day          string  `json:"day"`
	DecisionAt   string  `json:"decision_at"` // 决策时刻（PIT 截止，≥ 分钟 K 时间不得越过）
	Target       float64 `json:"target"`
	Ask1         float64 `json:"ask1"`
	Bid1         float64 `json:"bid1"`
	Last         float64 `json:"last"`
	VWAP         float64 `json:"vwap"`
	Outcome      string  `json:"outcome"` // never_placed / cancelled / partial / filled
	ShortfallBps float64 `json:"shortfall_bps"`
	GivebackBps  float64 `json:"giveback_bps"`
	HoldSec      float64 `json:"hold_sec"`
}

// VwapFillStudyResult 网格单格结果；SampleOK=false 时 ProposedParams 必须为空。
type VwapFillStudyResult struct {
	ChaseCapPct    float64            `json:"chase_cap_pct"`
	Samples        int                `json:"samples"`
	SampleOK       bool               `json:"sample_ok"`
	FillRate       *float64           `json:"fill_rate"`
	ShortfallBps   *float64           `json:"shortfall_bps"`
	GivebackBps    *float64           `json:"giveback_bps"`
	HoldSec        *float64           `json:"hold_sec"`
	Buckets        map[string]int     `json:"buckets"`
	ProposedParams map[string]float64 `json:"proposed_params,omitempty"`
}

// VwapFillStudy 纯函数：按 chase cap 判定可成交上界并聚合样本指标。
// 不读库、不写库、不依赖宿主时区。
func VwapFillStudy(samples []VwapFillSample, chaseCapPct float64, minSamples int) VwapFillStudyResult {
	res := VwapFillStudyResult{
		ChaseCapPct: chaseCapPct,
		Buckets:     map[string]int{"never_placed": 0, "cancelled": 0, "partial": 0, "filled": 0},
	}
	var filled, shortSum, giveSum, holdSum float64
	n := 0
	for _, s := range samples {
		if s.Target <= 0 || s.Ask1 <= 0 || s.VWAP <= 0 || math.IsNaN(s.Ask1) || math.IsInf(s.Ask1, 0) {
			continue
		}
		if _, ok := res.Buckets[s.Outcome]; !ok {
			continue
		}
		res.Buckets[s.Outcome]++
		n++
		capPx := s.Target * (1.0 + chaseCapPct/100.0)
		reachable := s.Ask1 <= capPx
		if reachable && (s.Outcome == "filled" || s.Outcome == "partial") {
			filled++
			shortSum += s.ShortfallBps
			giveSum += s.GivebackBps
			holdSum += s.HoldSec
		}
	}
	res.Samples = n
	res.SampleOK = minSamples > 0 && n >= minSamples && filled > 0
	if !res.SampleOK {
		return res
	}
	fr, sb, gb, hs := filled/float64(n), shortSum/filled, giveSum/filled, holdSum/filled
	res.FillRate, res.ShortfallBps, res.GivebackBps, res.HoldSec = &fr, &sb, &gb, &hs
	if n >= minSamples && fr > 0.5 && sb < 0 {
		res.ProposedParams = map[string]float64{
			"chase_cap_pct": chaseCapPct,
			"sample_n":      float64(n),
		}
	}
	return res
}
