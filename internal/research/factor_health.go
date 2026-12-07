// factor_health.go — §FACTOR-LIFECYCLE 2026-12-07：因子级健康度（漂移 / 拥挤 / 零信号）。
//
// 与 lifecycle.go 的 EvaluateDemote 分工：那个盯的是**战法级**逐日 IR/胜率并会真的改战法
// 启用状态；这里只看**因子级**读数，结论只进 research_factor_health 表与 [factor-health]
// 日志，**绝不改任何战法状态**（§311 ④ 有结构负锁：本文件不许出现 Enabled / UpdateCandidateStatus）。
//
// 三条判据的口径：
//   - stale：评估窗口尾部连续 zero 信号天数 ≥ ZeroSignalDays。必须靠"交易日骨架先填 0"判，
//     数 signal_decisions 的行数永远发现不了"从没出过信号"（fac_172~179 正是这种形态）。
//   - drift：当前日信号数 10 桶直方图与基线直方图的 KL 散度 > KLThreshold。首次运行没有
//     基线（base=nil）时**跳过**该判据，而不是拿 0 顶班（0 会被读成"完全没漂移"）。
//   - crowded：窗口内日信号占比的平方和（HHI）> CrowdingMax，即信号过度集中在少数几天。
//
// English: factor-level health (drift / crowding / zero-signal). Read-only with respect to
// strategy state — results land in research_factor_health and logs, never in enabled flags.
package research

import (
	"math"
	"sort"
)

// DailyFactorStat 某因子单日的归因读数（与 lifecycle.go 的 DailyStat 区分：那个是战法级）。
// SignalDays=0 表示当天该因子的所有战法都没有产出 signal_decisions 行。
// English: one factor's single-day stat; zero SignalDays means no signal row that day.
type DailyFactorStat struct {
	FactorID   string
	IR         float64
	SignalDays int
}

// HealthOpts 健康度阈值。零值字段由 normalizeHealthOpts 填默认值（20 / 0.5 / 0.3 / 20）。
// English: health thresholds; zero values fall back to defaults.
type HealthOpts struct {
	ZeroSignalDays int     // 连续零信号阈值（默认 20 交易日）
	KLThreshold    float64 // KL 漂移阈值（默认 0.5）
	CrowdingMax    float64 // 拥挤度上限（默认 0.3）
	SlopeWindow    int     // IR 斜率窗口（默认 20）
}

// FactorHealth 单因子健康度结论（一行落 research_factor_health）。
// English: per-factor health verdict (one row in research_factor_health).
type FactorHealth struct {
	FactorID       string
	IRWindow       float64
	IRSlope        float64
	KLDrift        float64
	Crowding       float64
	ZeroSignalDays int
	Verdict        string // healthy | drift | crowded | stale
}

// 健康度判定的三个默认阈值与直方图桶数。桶数固定 10：更细会把"日信号数 ±1"也判成漂移，
// 更粗则集中在 3 天与集中在 8 天看起来一样。
// English: default thresholds and the fixed 10-bucket histogram.
const (
	defaultZeroSignalDays = 20
	defaultKLThreshold    = 0.5
	defaultCrowdingMax    = 0.3
	defaultSlopeWindow    = 20
	factorHealthBuckets   = 10
	// minCrowdingSamples 拥挤度的最小样本闸（总信号数）。低于它 HHI 是纯噪声（2 个信号落在
	// 两天就是 0.5），宁可弃权也不把人叫起来查一个"月中只出过两个信号"的因子。
	minCrowdingSamples = 10
)

// normalizeHealthOpts 零值填默认（负值同样回默认：负阈值没有语义，只会让判据恒真/恒假）。
// English: fill zero/negative thresholds with defaults.
func normalizeHealthOpts(o HealthOpts) HealthOpts {
	if o.ZeroSignalDays <= 0 {
		o.ZeroSignalDays = defaultZeroSignalDays
	}
	if o.KLThreshold <= 0 {
		o.KLThreshold = defaultKLThreshold
	}
	if o.CrowdingMax <= 0 {
		o.CrowdingMax = defaultCrowdingMax
	}
	if o.SlopeWindow <= 0 {
		o.SlopeWindow = defaultSlopeWindow
	}
	return o
}

// meanIR 取窗口尾部的均值 IR。窗口为空 → 0。
// English: mean IR over the tail window (0 when empty).
func meanIR(hist []DailyFactorStat, w int) float64 {
	if len(hist) == 0 || w <= 0 {
		return 0
	}
	start := len(hist) - w
	if start < 0 {
		start = 0
	}
	sum := 0.0
	for _, s := range hist[start:] {
		sum += s.IR
	}
	return sum / float64(len(hist)-start)
}

// irSlope 尾部窗口 IR 对时间的线性回归斜率（x=0..w-1，单位：IR/交易日）。
// 少于两点返回 0——一点样本算不出斜率，写 0 比写 NaN 更安全（NaN 会污染告警读数）。
// English: least-squares slope of IR over the tail window; <2 points → 0.
func irSlope(hist []DailyFactorStat, w int) float64 {
	if len(hist) < 2 || w < 2 {
		return 0
	}
	start := len(hist) - w
	if start < 0 {
		start = 0
	}
	n := len(hist) - start
	if n < 2 {
		return 0
	}
	var sumX, sumY, sumXY, sumXX float64
	for i, s := range hist[start:] {
		x := float64(i)
		y := s.IR
		sumX += x
		sumY += y
		sumXY += x * y
		sumXX += x * x
	}
	fn := float64(n)
	den := fn*sumXX - sumX*sumX
	if math.Abs(den) < 1e-12 {
		return 0
	}
	return (fn*sumXY - sumX*sumY) / den
}

// tailZeroDays 尾部连续零信号天数。遇到第一条非零就停（中间断过不算"连续"）。
// English: consecutive zero-signal days at the tail of the window.
func tailZeroDays(hist []DailyFactorStat) int {
	n := 0
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].SignalDays != 0 {
			break
		}
		n++
	}
	return n
}

// crowdingOf 窗口内日信号占比的平方和（HHI）。总信号为 0 → 0（零信号由 stale 判，
// 拥挤度此时没有含义，返回 0 而不是 1）。样本少于 2 天同样返回 0。
//
// **最小样本闸**：总信号数 < minCrowdingSamples 时返回 0（弃权）。没有这道闸，HHI 在小样本上
// 是纯噪声——一个因子一个月只出 2 个信号、恰好分布在两天，HHI 就是 0.5，会被判成"拥挤"。
// 拥挤的本义是"信号很多但集中在少数几天"，样本不足时既不该判拥挤也不该判健康（弃权）。
// English: Herfindahl index of daily signal shares; abstains (0) below the minimum sample size —
// HHI on a handful of signals is pure noise, not crowding.
func crowdingOf(hist []DailyFactorStat, w int) float64 {
	if len(hist) < 2 {
		return 0
	}
	start := len(hist) - w
	if start < 0 {
		start = 0
	}
	total := 0
	for _, s := range hist[start:] {
		if s.SignalDays > 0 {
			total += s.SignalDays
		}
	}
	if total < minCrowdingSamples {
		return 0
	}
	hhi := 0.0
	for _, s := range hist[start:] {
		if s.SignalDays <= 0 {
			continue
		}
		p := float64(s.SignalDays) / float64(total)
		hhi += p * p
	}
	return hhi
}

// histogramOf 把日信号数压成 `buckets` 桶的计数直方图（0 值单独落第 0 桶）。
// 桶宽按窗口内最大值自适应：固定步长（如每 2 个信号一桶）会让高信号因子恒落最后一桶。
// English: adaptive-width histogram of daily signal counts (0 falls into bucket 0).
func histogramOf(vals []int, buckets int) []float64 {
	out := make([]float64, buckets)
	if buckets <= 0 || len(vals) == 0 {
		return out
	}
	maxV := 0
	for _, v := range vals {
		if v > maxV {
			maxV = v
		}
	}
	if maxV == 0 {
		out[0] = float64(len(vals))
		return out
	}
	for _, v := range vals {
		if v <= 0 {
			out[0]++
			continue
		}
		idx := v * buckets / (maxV + 1)
		if idx >= buckets {
			idx = buckets - 1
		}
		out[idx]++
	}
	return out
}

// normalizeDist 把计数向量归一为概率分布；带平滑项，避免 KL 里出现 log(0)。
// English: normalize counts to a smoothed distribution (no log(0)).
func normalizeDist(counts []float64) []float64 {
	out := make([]float64, len(counts))
	total := 0.0
	for _, c := range counts {
		total += c
	}
	if total <= 0 {
		for i := range out {
			out[i] = 1.0 / float64(len(out))
		}
		return out
	}
	eps := 1e-9
	den := total + eps*float64(len(counts))
	for i, c := range counts {
		out[i] = (c + eps) / den
	}
	return out
}

// klDivergence KL(cur || base)。任一维度 base 为 0 时该维贡献 0（基线的"没见过"不该
// 制造无穷大）；两侧都先归一，调用方不必预处理。长度不一致时按较短的对齐。
// English: KL(cur||base) with zero-safe handling of the base distribution.
func klDivergence(cur, base []float64) float64 {
	n := len(cur)
	if len(base) < n {
		n = len(base)
	}
	if n == 0 {
		return 0
	}
	p := normalizeDist(cur[:n])
	q := normalizeDist(base[:n])
	kl := 0.0
	for i := 0; i < n; i++ {
		if p[i] <= 0 || q[i] <= 0 {
			continue
		}
		kl += p[i] * math.Log(p[i]/q[i])
	}
	if kl < 0 {
		kl = 0
	}
	return kl
}

// EvaluateFactorHealth §FACTOR-LIFECYCLE 纯函数：输入按时间升序的逐日读数 + 基线分布，
// 输出单因子健康度。判据优先级 stale > drift > crowded > healthy：
// 零信号是最确定的失效（连读数都没有），漂移与拥挤只是"读数变坏"的两种形态。
// base=nil 时跳过 drift；hist 为空时没有可判对象，返回 healthy 且各读数为 0。
// English: pure health evaluation. Priority stale > drift > crowded > healthy; nil base skips
// the drift test; empty history returns a neutral healthy verdict.
func EvaluateFactorHealth(hist []DailyFactorStat, base []float64, opts HealthOpts) FactorHealth {
	opts = normalizeHealthOpts(opts)
	fh := FactorHealth{Verdict: "healthy"}
	if len(hist) == 0 {
		return fh
	}
	fh.FactorID = hist[0].FactorID
	fh.IRWindow = meanIR(hist, opts.SlopeWindow)
	fh.IRSlope = irSlope(hist, opts.SlopeWindow)
	fh.ZeroSignalDays = tailZeroDays(hist)
	fh.Crowding = crowdingOf(hist, opts.SlopeWindow)

	// 漂移只在有基线时计算；窗口与基线桶数同为 factorHealthBuckets。
	if len(base) > 0 {
		vals := make([]int, 0, len(hist))
		for _, s := range hist {
			vals = append(vals, s.SignalDays)
		}
		fh.KLDrift = klDivergence(histogramOf(vals, factorHealthBuckets), base)
	}

	switch {
	case fh.ZeroSignalDays >= opts.ZeroSignalDays:
		fh.Verdict = "stale"
	case len(base) > 0 && fh.KLDrift > opts.KLThreshold:
		fh.Verdict = "drift"
	case fh.Crowding > opts.CrowdingMax:
		fh.Verdict = "crowded"
	}
	return fh
}

// SignalCountsToBase 由一段"日信号数"序列生成 KL 基线分布（10 桶）。
// 供夜间包装把窗口前 60 个交易日的计数压成 base；空输入或**全零输入**返回 nil
// （调用方据此跳过 drift）。
//
// 全零必须返回 nil 而不是"全落第 0 桶的分布"：全零基线是一个退化的概率分布（集中在第 0 桶），
// 拿它去比"最近开始出信号"会让 KL 爆炸——**那是因子复活，不是漂移**。这正是"没有读数 ≠ 读数为 0"
// 同一条纪律在分布层的写法。
// English: build the KL baseline distribution from a prior window of daily signal counts;
// an all-zero window yields nil (no baseline), because "no signals yet" is not a distribution.
func SignalCountsToBase(vals []int) []float64 {
	if len(vals) == 0 {
		return nil
	}
	total := 0
	for _, v := range vals {
		if v > 0 {
			total += v
		}
	}
	if total == 0 {
		return nil
	}
	return normalizeDist(histogramOf(vals, factorHealthBuckets))
}

// SortHealthByVerdict §FACTOR-LIFECYCLE 输出排序：坏的在前（stale > drift > crowded > healthy），
// 同档按 factor_id 升序，保证日志与落库顺序稳定（顺序稳定才能做逐日 diff）。
// English: stable ordering — worst verdict first, then factor_id.
func SortHealthByVerdict(rows []FactorHealth) {
	rank := map[string]int{"stale": 0, "drift": 1, "crowded": 2, "healthy": 3}
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := rank[rows[i].Verdict], rank[rows[j].Verdict]
		if ri != rj {
			return ri < rj
		}
		return rows[i].FactorID < rows[j].FactorID
	})
}
