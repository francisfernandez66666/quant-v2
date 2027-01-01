// evidence.go §NONFACTOR-CORE-METRIC（2026-12-27）：非 factor 候选回放证据包读数。
//
// 证据包复用 research_tasks.ResultText（JSON）与 ResultNum=t_oos 落盘；
// 本文件只做统计量计算与 JSON 结构定义，不碰审批/裁决（由 scheduler 完成回调补齐
// candidate_id/adj_basis_current/窗口后写回）。核心指标口径：
//
//	t_oos = mean(r_i) / (std(r_i)/sqrt(N_oos))（样本外逐笔净额收益）
//	DSR_oos = 按 tested_combos 通缩的 Sharpe 概率（Φ(deflatedSharpe)）
//	WFE = 样本外期望 / 样本内期望（walk-forward efficiency，无正样本内期望时记 0）
//
// English: evidence-packet metrics for non-factor candidates (t_oos / DSR_oos / 2x-cost /
// walk-forward efficiency). Pure computation only; persistence happens in the scheduler callback.
package btreplay

import (
	"encoding/json"
	"math"
	"sort"
	"time"

	"quant-trading-v2/internal/research"
)

// replayEvidence JSON 契约与 research.CandidateEvidence 的 json tag 逐键对齐；
// candidate_id/adj_basis_current/window_start/window_end 由 scheduler 完成回调补写。
type replayEvidence struct {
	CandidateID         int64   `json:"candidate_id"`
	AdjBasisCurrent     string  `json:"adj_basis_current,omitempty"`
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
	CorrExisting        float64 `json:"corr_existing,omitempty"`
	WFE                 float64 `json:"wfe"`
	HoldoutUsed         bool    `json:"holdout_used"`
	Fidelity            string  `json:"fidelity,omitempty"`
	OOSStart            string  `json:"oos_start,omitempty"`
	OOSEnd              string  `json:"oos_end,omitempty"`
	PBO                 float64 `json:"pbo,omitempty"`
	Skew                float64 `json:"skew,omitempty"`
	Kurt                float64 `json:"kurt,omitempty"`
	TrialsPrescreen     int     `json:"trials_prescreen,omitempty"`
	TrialsGreedy        int     `json:"trials_greedy,omitempty"`
	TrialsCoord         int     `json:"trials_coord,omitempty"`
	TrialsRounds        int     `json:"trials_rounds,omitempty"`
	WinRate             float64 `json:"win_rate,omitempty"`
	ProfitFactor        float64 `json:"profit_factor,omitempty"`
	IncSharpe           float64 `json:"incremental_sharpe,omitempty"`
	IncIR               float64 `json:"incremental_ir,omitempty"`
	RankICt             float64 `json:"rank_ic_t,omitempty"`
	ICIR                float64 `json:"icir,omitempty"`
	VerifyOK            *bool   `json:"verify_ok,omitempty"`
	ParetoOK            *bool   `json:"pareto_ok,omitempty"`
	StaleAdjBasis       bool    `json:"stale_adj_basis,omitempty"`
	DemotedDisabled     bool    `json:"demoted_disabled,omitempty"`
	// §TQ-MTE-CONTROL（2026-12-30）：多重检验防御读数（旧证据包缺字段=未校验）。
	ResearchContractID string   `json:"research_contract_id,omitempty"`
	NEff               *int     `json:"n_eff,omitempty"`
	HighWaterBar       *float64 `json:"high_water_bar,omitempty"`
	MTEChecked         *bool    `json:"mte_checked,omitempty"`
	SealedEvaluated    *bool    `json:"sealed_evaluated,omitempty"`
	// WQ4 / §493：事件/时点池 PIT 降级（与 research.CandidateEvidence.PITDegraded 同键）。
	PITDegraded bool `json:"pit_degraded,omitempty"`
}

// effectiveTrialsForEvidence 按预注册规格日频回报矩阵计算有效试验数（N_eff）。
// 单回放无多规格矩阵时调用方保持 MTEChecked=false；多规格 sweep 路径才是真实调用方。
// English: compute effective trial count from pre-registered per-spec daily return matrix.
func effectiveTrialsForEvidence(trialReturns [][]float64, nominal int) (int, bool) {
	return research.EffectiveTrials(trialReturns, nominal, research.EvidenceVarianceFloor)
}

// oneSampleT 单样本 t 统计量（H0: 均值=0）：mean/(sd/sqrt(n))；n<2 或方差<=0 返回 0。
// English: one-sample t statistic (zero-mean null); degenerate input returns 0.
func oneSampleT(returns []float64) float64 {
	n := len(returns)
	if n < 2 {
		return 0
	}
	var sum, sum2 float64
	for _, r := range returns {
		sum += r
		sum2 += r * r
	}
	mean := sum / float64(n)
	variance := sum2/float64(n) - mean*mean
	if variance <= 0 {
		return 0
	}
	sd := math.Sqrt(variance)
	if sd <= 0 {
		return 0
	}
	return mean / (sd / math.Sqrt(float64(n)))
}

// skewKurtOf 返回样本偏度与非超额峰度（正态峰度=3）；n<3 或方差为 0 → (0,3)。
// English: sample skewness and non-excess kurtosis; degenerate input returns (0,3).
func skewKurtOf(xs []float64) (float64, float64) {
	n := len(xs)
	if n < 3 {
		return 0, 3
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	mu := sum / float64(n)
	var v float64
	for _, x := range xs {
		d := x - mu
		v += d * d
	}
	sd := math.Sqrt(v / float64(n))
	if sd == 0 {
		return 0, 3
	}
	var m3, m4 float64
	for _, x := range xs {
		z := (x - mu) / sd
		m3 += z * z * z
		m4 += z * z * z * z
	}
	return m3 / float64(n), m4 / float64(n)
}

// normalCDF 标准正态分布 CDF（math.Erfc 实现，避免引入外部依赖）。
func normalCDF(x float64) float64 {
	return 0.5 * math.Erfc(-x/math.Sqrt2)
}

// deflatedSharpeProb 按试验数通缩后的 Sharpe 概率（DSR_oos）：
// z = sqrt(2 ln trials)、deflated = sharpe - z/sqrt(days)，返回 Φ(deflated)。
// trials<=1 时 z=0，退化为 Φ(sharpe)（无选择偏差折减）。
// English: DSR probability from a deflated Sharpe statistic; no deflation when trials<=1.
func deflatedSharpeProb(sharpe float64, trials, days int, skew, kurt float64) float64 {
	if math.IsNaN(sharpe) || math.IsInf(sharpe, 0) || days < 1 {
		return 0
	}
	if trials < 1 {
		trials = 1
	}
	if kurt == 0 {
		kurt = 3
	}
	z := 0.0
	if trials > 1 {
		z = math.Sqrt(2 * math.Log(float64(trials)))
	}
	// Cornish-Fisher 修正项（与 internal/research/robust.go::DeflatedIRFull 同式）。
	zc := z + (z*z-1)*skew/6 + (z*z*z-3*z)*(kurt-3)/24 - (2*z*z*z-5*z)*skew*skew/36
	srDaily := sharpe / math.Sqrt(252)
	def := srDaily - zc/math.Sqrt(float64(days))
	// 输出仍按年化尺度对齐判据（t_oos/DSR 阈值沿用稳健性研究口径）。
	return normalCDF(def*math.Sqrt(252) - zc)
}

// walkForwardWFE 计算粗粒度 walk-forward 效率：按日期切 70% 训练 / 30% 样本外，
// 返回 testExpectancy/trainExpectancy；训练期望<=0 或样本不足返回 0（可信失败）。
// English: crude walk-forward efficiency (last 30% OOS expectancy / first 70% IS expectancy).
func walkForwardWFE(pnls []float64, dates []string) float64 {
	if len(pnls) < 4 || len(pnls) != len(dates) {
		return 0
	}
	ord := make([]int, len(pnls))
	for i := range ord {
		ord[i] = i
	}
	sort.SliceStable(ord, func(a, b int) bool { return dates[ord[a]] < dates[ord[b]] })
	cut := int(float64(len(ord)) * 0.7)
	if cut < 1 || cut >= len(ord) {
		return 0
	}
	mean := func(idx []int) float64 {
		if len(idx) == 0 {
			return 0
		}
		var s float64
		for _, i := range idx {
			s += pnls[i]
		}
		return s / float64(len(idx))
	}
	is := mean(ord[:cut])
	oos := mean(ord[cut:])
	if is <= 0 {
		return 0
	}
	return oos / is
}

// cost2xDeltaPct 2× 成本压力档的额外成本（百分点）：在已有单边滑点/佣金/印花税之上，
// 再加一份同额成本。固定成本模型下为 (2*5bp) + (2*佣金+印花税)。
// English: extra round-trip cost (percentage points) for the 2x-cost stress reading.
func cost2xDeltaPct() float64 {
	slipPct := 2 * costSlippageBps / 100.0 // 买卖各 5bp，共 10bp = 0.1%
	feePct := (2*costCommissionRate + costStampTaxRate) * 100
	return slipPct + feePct
}

// evidenceFromSummary 把单战法回放汇总转成 JSON 证据包（不含 candidate_id/窗口，由调用方补）。
// English: build the evidence struct from a replay summary (caller fills id/window/basis).
func evidenceFromSummary(s *summary) replayEvidence {
	mteChecked := false
	return replayEvidence{
		MTEChecked:          &mteChecked,
		NOOS:                s.Count,
		ExpectancyOOSPct:    s.Expectancy,
		TOOS:                s.TOOS,
		DSROOS:              s.DSROOS,
		TestedCombos:        1,
		PValueBonf:          s.PValue,
		SharpeOOS:           s.Sharpe,
		MDDOOS:              s.MaxDrawdownPct,
		CalmarOOS:           s.Calmar,
		Expectancy2xCostPct: s.Expectancy2xCost,
		WFE:                 s.WFE,
		HoldoutUsed:         s.HoldoutUsed,
		OOSStart:            s.OOSStart,
		OOSEnd:              s.OOSEnd,
		WinRate:             s.WinRate,
		ProfitFactor:        s.ProfitFactor,
		Skew:                s.Skew,
		Kurt:                s.Kurt,
		PITDegraded:         s.PITDegraded,
	}
}

// marshalEvidenceLine 序列化为 EVIDENCE_JSON 单行（无换行/纯 ASCII 由 json.Marshal 保证转义）。
func marshalEvidenceLine(ev replayEvidence) string {
	b, err := json.Marshal(ev)
	if err != nil {
		return ""
	}
	return string(b)
}

// normalizeDateStr 把 YYYYMMDD / YYYY-MM-DD 归一成 YYYY-MM-DD（失败返回原串）。
func normalizeDateStr(s string) string {
	for _, layout := range []string{"20060102", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return s
}
