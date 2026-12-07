// sampler.go §COMBO-SEARCH 2026-12-07：组合搜索采样器（grid / random / bayes TPE-lite）。
//
// 背景：现有"贪心前向选择"每一步都把所有候选按同一口径（复合 IR 严格递增）排序，
// 老因子一旦先发占位，搜索空间就单调收缩；random/bayes 用来给"探索"留口子。
//
// 三条纪律：
//  1. **grid 缺省逐字节回归**：`grid.Rank` 必须用 `sort.SliceStable` 按 IR 降序，IR 相等时
//     保持输入原序——老贪心是"严格大于才更新、相等取先出现"，换成非稳定排序会让等 IR
//     候选换序，`TestGridSamplerByteIdentical` 当场红。
//  2. **Tested() 诚实**：累计"实际评估过的候选数"，用于 DSR/Bonferroni 折减基数；
//     不许用 `len(factors)` 或坐标上升轮次冒充。
//  3. **random/bayes 固定 seed**：同一 seed 同一顺序，否则断点缓存与回放都不可复现。
//
// English: combo sampler interface (grid | random | bayes TPE-lite). Grid stays byte-identical to
// the legacy greedy ordering (stable IR-desc), Tested() reports the honest evaluation count, and
// random/bayes are deterministic under a fixed seed.
package research

import (
	"hash/fnv"
	"math"
	"sort"

	"quant-trading-v2/internal/store"
)

// ComboSampler 只决定"下一步给谁排序"；候选 IR 仍由上层 windowCompositeICForSubsets 算。
// English: the sampler only decides the ordering of the next candidates; IR is still computed upstream.
type ComboSampler interface {
	// Rank 按采样策略给候选排序；grid=按 IR 降序（与现贪心 ir>bestCandIR 逐字节等价）。
	// 只排 ir map 里存在的键（被排除/NaN 的候选不进排序）。
	Rank(cands []string, ir map[string]float64) []string
	// Tested 累计评估的候选数（DSR/Bonferroni 折减基数）。
	Tested() int
}

// NewSampler 按名称构造采样器：""/"grid"=grid，其余非法值也回落 grid（缺省安全）。
// English: build a sampler by name; empty/unknown falls back to grid (safe default).
func NewSampler(kind string, seed int64) ComboSampler {
	switch kind {
	case "random":
		return &randomSampler{seed: seed}
	case "bayes":
		return &bayesSampler{seed: seed}
	default:
		return &gridSampler{}
	}
}

// gridSampler 现行为：按 IR 降序、相等保持原序。English: legacy IR-desc ordering.
type gridSampler struct {
	tested int
}

// Rank 按 IR 降序稳定排序。English: stable IR-desc rank.
func (g *gridSampler) Rank(cands []string, ir map[string]float64) []string {
	ranked := make([]string, 0, len(cands))
	for _, c := range cands {
		if _, ok := ir[c]; ok {
			ranked = append(ranked, c)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ir[ranked[i]] > ir[ranked[j]] })
	// 计数按**传入的候选数**而不是"进了 irMap 的数"：上层为每个候选都实算过复合 IC，
	// 被排除/NaN 的候选同样是"评估过的一次试验"，DSR 折减基数必须把它们算进去。
	g.tested += len(cands)
	return ranked
}

// Tested 累计评估数。English: cumulative evaluations.
func (g *gridSampler) Tested() int { return g.tested }

// randomSampler 固定 seed 的确定性随机序：按 hash(seed,fid) 升序。
// 用哈希而非全局洗牌，保证"同一 seed 同一候选集"在任何调用顺序下都得到同一序列。
// English: deterministic random order by hash(seed,fid), so the same seed and candidate set yield
// the same sequence regardless of call order.
type randomSampler struct {
	seed   int64
	tested int
}

// Rank 按 hash 升序返回全部候选。English: hash-ascending order.
func (r *randomSampler) Rank(cands []string, ir map[string]float64) []string {
	ranked := make([]string, 0, len(cands))
	for _, c := range cands {
		if _, ok := ir[c]; ok {
			ranked = append(ranked, c)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return mixKey(r.seed, ranked[i]) < mixKey(r.seed, ranked[j])
	})
	r.tested += len(cands)
	return ranked
}

// Tested 累计评估数。English: cumulative evaluations.
func (r *randomSampler) Tested() int { return r.tested }

// bayesSampler TPE-lite（五维内、秒级评估）：用已观测 IR 的均值/标准差做 z 分数，
// 再叠加一个极小的、由 hash 决定的探索扰动（不改变"强 IR 优先"的大方向）。
// 真正的 GP-EI 在高维上是秒级开销，夜跑不划算（沿用 2026-09-20 调研结论）。
//
// English: TPE-lite. Rank by the z-score of each candidate's IR against the running mean/std of
// observed IR, plus a tiny hash-based exploration jitter. Deliberately lightweight for nightly runs.
type bayesSampler struct {
	seed   int64
	tested int
	sum    float64
	sumSq  float64
	seen   int
}

// Rank 按 z 分数 + 探索扰动降序。English: z-score + exploration jitter, descending.
func (b *bayesSampler) Rank(cands []string, ir map[string]float64) []string {
	ranked := make([]string, 0, len(cands))
	for _, c := range cands {
		if _, ok := ir[c]; ok {
			ranked = append(ranked, c)
		}
	}
	mean, std := 0.0, 1.0
	if b.seen >= 2 {
		mean = b.sum / float64(b.seen)
		v := b.sumSq/float64(b.seen) - mean*mean
		if v > 0 {
			std = math.Sqrt(v)
		} else {
			std = 1.0
		}
	}
	score := func(fid string) float64 {
		z := 0.0
		if std > 0 {
			z = (ir[fid] - mean) / std
		}
		// 扰动幅度 1e-6：只做等分时的稳定破平，不会把明显更优的候选挤下去。
		jitter := float64(mixKey(b.seed, fid)%1_000_000) / 1e12
		return z + jitter
	}
	sort.SliceStable(ranked, func(i, j int) bool { return score(ranked[i]) > score(ranked[j]) })
	// 这一轮观测到的 IR 计入下一轮的均值/方差（按评估序）。
	for _, fid := range ranked {
		b.sum += ir[fid]
		b.sumSq += ir[fid] * ir[fid]
		b.seen++
	}
	b.tested += len(cands)
	return ranked
}

// Tested 累计评估数。English: cumulative evaluations.
func (b *bayesSampler) Tested() int { return b.tested }

// mixKey 用 FNV-1a 把 seed 与因子 ID 混成一个确定性整数（random/bayes 共用）。
// English: deterministic FNV-1a hash of seed + factor ID.
func mixKey(seed int64, id string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	u := uint64(seed)
	for i := 0; i < 8; i++ {
		buf[i] = byte(u >> (8 * i))
	}
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(id))
	return h.Sum64()
}

// complexityPenalty 复杂度惩罚（§6.1 第 3 条）：`score = IR - 0.02*len(factors)`。
// 返回的是"该深度需要被扣掉的量"，由调用方乘上 sampler 权重后从 IR 里减。
// 单点常量：0.02 是方案给的数，散落到调用点就无法一处调参。
// English: complexity penalty = 0.02 per factor (plan §6.1 item 3), kept in one place.
func complexityPenalty(n int) float64 {
	if n <= 0 {
		return 0
	}
	return 0.02 * float64(n)
}

// complexityWeightOf 采样器对应的复杂度权重：grid 必须为 0（逐字节回归老行为，
// 老贪心没有这一项），random/bayes 为 1（探索态需要抑制"堆因子刷 IR"）。
// English: complexity weight per sampler — 0 for grid (byte-identical legacy), 1 otherwise.
func complexityWeightOf(kind string) float64 {
	if kind == "" || kind == "grid" {
		return 0
	}
	return 1
}

// ProtectNewSet 从候选池里筛出"新因子"：不在 seenBefore 里的即为新（从未被历史候选使用过）。
// 这是 `--protect-new` 的纯逻辑部分，方便单测；日期窗口的"历史"由 store.FactorsSeenBefore 给。
// English: pure helper for --protect-new — factors absent from the historical-seen set are "new".
func ProtectNewSet(pool []string, seenBefore map[string]bool) []string {
	out := make([]string, 0, len(pool))
	for _, fid := range pool {
		if !seenBefore[fid] {
			out = append(out, fid)
		}
	}
	sort.Strings(out)
	return out
}

// protectNewForRound 第 r 轮要强制塞进 selected 起点的因子；r ≥ len(newFactors) 时返回空。
// 保护位只在 topN ≥ 新因子数时能穷尽覆盖（plan §6.2）。
// English: the factor force-injected at round r; empty once all new factors have had a turn.
func protectNewForRound(newFactors []string, r int) string {
	if r < 0 || r >= len(newFactors) {
		return ""
	}
	return newFactors[r]
}

// recentFactorsSeen 计算"截至 cutoff 已被历史候选使用过的因子集合"（供 ProtectNewSet 用）。
// 表不存在（空库）时返回空集 = 全部视为新因子，方向安全（宁多保护不误杀）。
// English: factors used by candidates created before cutoff; empty DB ⇒ empty set (all protected).
func recentFactorsSeen(db *store.DB, cutoff string) map[string]bool {
	seen, err := db.FactorsSeenBefore(cutoff)
	if err != nil || seen == nil {
		return map[string]bool{}
	}
	return seen
}
