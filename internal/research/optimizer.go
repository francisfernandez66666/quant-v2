// 自动研究优化器（B5）：对因子权重做坐标上升，优化复合 IC/IR，带护栏输出候选。
// English: automatic research optimizer (B5): runs coordinate ascent over factor weights to optimize composite IC/IR, outputting candidates with guards.
package research

import (
	"math"
	"sort"
)

// OptimizeOpts 优化器选项。
// English: OptimizeOpts configures the weight optimizer.
// （OptimizeOpts configures the weight optimizer.）
type OptimizeOpts struct {
	Factors []string // 因子池
	// English: factor pool.
	Horizon int // 前瞻天数（默认 5）
	// English: forward horizon in days (default 5).
	MinStocks int // 每日最小样本（默认 10）
	// English: minimum daily sample (default 10).
	Metric string // 优化目标：ir | ic（默认 ir）
	// English: optimization target: ir | ic (default ir).
	MaxIter int // 坐标上升轮数（默认 6）
	// English: coordinate-ascent rounds (default 6).
	Step float64 // 每轮步长（默认 0.1）
	// English: step size per round (default 0.1).
	GuardMinIR float64 // 护栏：|IR| 下限（默认 0.3）
	// English: guard: |IR| lower bound (default 0.3).
	GuardMinDays int // 护栏：有效日下限（默认 20）
	// English: guard: minimum valid-day count (default 20).

	// §GAP 二.3#4 真 hold-out：寻优只在 [Start,End] 样本内区间评估（空=全区间，向后兼容）。
	// 样本外区间仅用于验证报告，绝不参与坐标上升——此前权重在全区间（含所谓样本外）寻优，
	// hold-out 只是描述性分段、形同虚设。
	// English: true hold-out — coordinate ascent only sees the in-sample window; the out-of-sample
	// segment is reserved for validation reporting only.
	Start string // 寻优区间开始日期（YYYY-MM-DD，空=全区间）
	End   string // 寻优区间结束日期（YYYY-MM-DD，空=全区间）
}

// OptResult 优化结果。
// English: OptResult is the optimizer output for one weight set.
// （OptResult is the optimizer output for one weight set.）
type OptResult struct {
	Weights map[string]float64 // 归一化权重（L1 和 = 1）
	// English: normalized weights (L1 sum = 1).
	ICMean    float64 // 复合分平均 IC
	ICStd     float64 // 复合分 IC 标准差
	IR        float64 // 信息比率 = ICMean / ICStd
	NDays     int     // 有效评估天数
	PassGuard bool    // 是否通过护栏校验
	Reason    string  // 护栏判定理由（未通过时说明原因）
	// Trials §ENH-B 试验计数：坐标上升累计评估过的权重组合数（含初值），
	// 供 DSR 多重检验折减（DeflatedIR）使用。
	Trials int
	// TrialsTotal §ROBUST-4 全口径试验计数：预筛 + 贪心子集 + 坐标上升 + 排他轮次。
	// 单阶段旧入口只填 Trials，窗口发现链会在 windowed.go 里覆盖成全口径值。
	// English: full-pipeline trial count (pre-screen + greedy + coordinate ascent + exclusion rounds).
	TrialsTotal int
}

// OptimizeWeights 用坐标上升搜索因子权重，最大化复合 |IR|（或 |IC|）。
// 权重保持非负并归一化（L1=1）。返回带护栏判定的结果。
// English: OptimizeWeights runs coordinate ascent over factor weights to maximize composite
// |IR| (or |IC|); weights stay non-negative and L1-normalized, returning the guard verdict.
// （OptimizeWeights runs coordinate ascent over factor weights to maximize composite
// |IR| (or |IC|); weights stay non-negative and L1-normalized.）
func OptimizeWeights(panels []*Panel, opts OptimizeOpts) OptResult {
	if len(opts.Factors) == 0 {
		return OptResult{Reason: "因子池为空"}
	}
	if opts.Horizon <= 0 {
		opts.Horizon = 5
	}
	if opts.MinStocks <= 0 {
		opts.MinStocks = 10
	}
	if opts.MaxIter <= 0 {
		opts.MaxIter = 6
	}
	if opts.Step <= 0 {
		opts.Step = 0.1
	}

	// 初始等权（L1 归一化，与后续候选同尺度比较）
	// English: start with equal weights (L1-normalized, same scale as later candidates).
	w := make(map[string]float64, len(opts.Factors))
	for _, f := range opts.Factors {
		w[f] = 1.0
	}
	w = cloneWeights(w)
	best := evaluate(panels, opts, w)
	trials := 1 // §ENH-B 试验计数：初值 + 每次坐标上升评估都算一次试验（DSR 折减基数）

	// 坐标上升：对每个因子试"增/减 step 后归一化"，保留最优
	// English: coordinate ascent: for each factor try "increase/decrease by step then normalize", keep the best.
	for it := 0; it < opts.MaxIter; it++ {
		improved := false
		for _, f := range opts.Factors {
			for _, delta := range []float64{opts.Step, -opts.Step} {
				cand := cloneWeights(w)
				cand[f] += delta
				if cand[f] < 0 {
					cand[f] = 0
				}
				r := evaluate(panels, opts, cand)
				trials++
				if better(r, best, opts.Metric) {
					best = r
					w = cand
					improved = true
				}
			}
		}
		if !improved {
			break
		}
	}
	best.Trials = trials
	// 单阶段入口默认与 Trials 同口径；窗口发现链会用全阶段计数覆盖（§ROBUST-4）。
	best.TrialsTotal = trials
	best.Weights = cloneWeights(w) // 末尾再归一化一次（候选 bump 后未归一）
	// English: re-normalize once at the end (candidate was not normalized after the bump).
	// 护栏判定
	// English: guard verdict.
	ir := math.Abs(best.IR)
	switch {
	case len(best.Weights) == 0:
		best.PassGuard, best.Reason = false, "无有效因子"
	case best.NDays < opts.GuardMinDays:
		best.PassGuard, best.Reason = false, "有效日不足"
	case ir < opts.GuardMinIR:
		best.PassGuard, best.Reason = false, "|IR| 低于护栏"
	default:
		best.PassGuard, best.Reason = true, "通过护栏"
	}
	return best
}

// evaluate 计算给定权重下的 IC 统计（§GAP 二.3#4：限定 [Start,End] 样本内区间）。
// English: evaluate computes the IC statistics for the given weights within the in-sample window.
func evaluate(panels []*Panel, opts OptimizeOpts, w map[string]float64) OptResult {
	rows := CompositeICRange(panels, opts.Factors, w, opts.Horizon, opts.MinStocks, opts.Start, opts.End)
	return OptResult{
		ICMean: meanIC(rows), ICStd: stdIC(rows), IR: IR(rows), NDays: len(rows),
	}
}

// better 比较两个结果（目标越大越好）。
// English: better compares two results (larger target value is better).
func better(a, b OptResult, metric string) bool {
	va := math.Abs(a.ICMean)
	vb := math.Abs(b.ICMean)
	if metric == "ir" {
		va = math.Abs(a.IR)
		vb = math.Abs(b.IR)
	}
	return va > vb
}

// cloneWeights 深拷贝权重表并对副本做 L1 归一化（总和=1；全零时原样返回）。
// 供扫参/审批时生成规范化权重，避免调用方持有的原表被间接改写。
// English: deep-copies a weight map and L1-normalizes the copy (sum to 1; all-zero returns as-is).
func cloneWeights(w map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(w))
	for k, v := range w {
		out[k] = v
	}
	// L1 归一化
	// English: L1 normalization.
	var sum float64
	for _, v := range out {
		sum += v
	}
	if sum == 0 {
		return out
	}
	for k, v := range out {
		out[k] = v / sum
	}
	return out
}

// TopFactors 按 |IR| 排序返回因子（供 D1 因子纳管：筛出有效因子）。
// English: TopFactors returns the pool's factors sorted by |IR| descending (for D1 factor onboarding: filtering effective factors).
// （TopFactors sorts the pool's per-factor reports by |IR| descending.）
func TopFactors(reports []*FactorReport) []*FactorReport {
	out := make([]*FactorReport, len(reports))
	copy(out, reports)
	sort.SliceStable(out, func(i, j int) bool {
		return math.Abs(out[i].IR) > math.Abs(out[j].IR)
	})
	return out
}
