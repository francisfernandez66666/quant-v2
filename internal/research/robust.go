// robust.go §ENH-B 多重检验稳健性护栏（纯 Go，无新依赖）。
//
// 背景：夜间 grid/坐标上升每晚评估上千组合（#260 实测 5 小时），选出的"最优"天然
// 高估（selection bias / multiple testing）——这是"回测看着好、审批不敢用"的方法论
// 缺口。本模块移植两件轻量武器：
//
//  1. Deflated IR（Deflated Sharpe Ratio 的日频 IC-IR 简化版，Bailey & López de Prado 思路）：
//     N 次独立试验下纯噪声的最大期望 IR ≈ sqrt(2·ln N / T)（标准正态极值期望 × IR 抽样
//     波动 1/√T）。DSR = 观测 IR − 该折减项：DSR≤0 表示"最优值与噪声里海选出来的最好
//     结果不可区分"。此处省略偏度/峰度修正项（日频 IC 近似正态，且仓库护栏本就是
//     均值/标准差口径），保持可复算的极简式。
//     English: simplified Deflated Sharpe for daily IC-IR — observed IR minus the expected
//     maximum of N noise trials (sqrt(2 ln N / T)); skew/kurtosis adjustment omitted by design.
//
//  2. PBO-lite（CSCV 简化版）：把样本外 IC 序列切 K 个连续块，统计与全段同号的块数。
//     同号率 <50% 说明全段 IR 靠个别块撑起（回测过拟合/制度碎片），跨块稳定性不足。
//     English: K-block sign-consistency on the OOS segment; <50% same-sign blocks flags
//     backtest-overfitting risk.
//
// 接入语义（观察期先软标注，不做硬 reject）：DSR<0 → C2 护栏降一档（strong→standard→weak），
// reason 透出 DSR/trials/PBO 供审批人决策。
package research

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"
)

// DeflatedIR 返回折减后 IR：ir − sqrt(2·ln(N)/T)。trials≤1 或 days≤1 时无折减意义，
// 原样返回 ir（单试验无选择性偏差）。
// English: ir minus the expected max IR of `trials` noise runs over `days` observations.
func DeflatedIR(ir float64, trials, days int) float64 {
	if trials <= 1 || days <= 1 {
		return ir
	}
	deflate := math.Sqrt(2 * math.Log(float64(trials)) / float64(days))
	return ir - deflate
}

// PBOSignConsistency 把 OOS IC 行按时间序切 blocks 个连续块，返回 (与全段同号且非零的块数, 非平凡块数)。
// 块内样本 <minPerBlock 或 IR=NaN/0 的块不计入分母（无观测不判定，保守）。
// English: splits OOS rows into contiguous blocks and counts blocks whose IR sign matches
// the whole segment; trivial/empty blocks are excluded from the denominator.
func PBOSignConsistency(rows []ICRow, blocks, minPerBlock int) (int, int) {
	if blocks <= 0 {
		blocks = 4
	}
	if minPerBlock <= 0 {
		minPerBlock = 5
	}
	overall := irOrZero(rows)
	if overall == 0 || len(rows) < blocks*minPerBlock {
		return 0, 0
	}
	per := len(rows) / blocks
	consistent, total := 0, 0
	for b := 0; b < blocks; b++ {
		lo := b * per
		hi := lo + per
		if b == blocks-1 {
			hi = len(rows) // 末块吃掉余数，块间无缝无叠
		}
		ir := irOrZero(rows[lo:hi])
		if ir == 0 {
			continue
		}
		total++
		if (ir > 0) == (overall > 0) {
			consistent++
		}
	}
	return consistent, total
}

// ── §ROBUST-4 2026-12-07：稳健性四件套（完整 DSR / 真 CSCV PBO / Monte Carlo / 全口径试验计数）──
//
// 现有 DeflatedIR 省略偏度/峰度修正、PBOSignConsistency 只是"4 块同号"、没有 Monte Carlo，
// 且 Trials 只统计坐标上升一阶段——都会让"多重检验后的显著性"被高估。这里一次补齐，
// 仍保持"观察期只软标注、不硬 reject"的既有语义。
//
// English: robustness quartet — Cornish-Fisher deflated IR, true CSCV PBO, Monte-Carlo p-value,
// and a full-pipeline trial count. Observation-period semantics (soft notes, no hard reject) stand.

// pboNullHypothesis PBO 的零假设：随机挑选时约 0.5。
// >0.5 表示"挑最优"这个动作本身有害（IS 最优在 OOS 系统性排名靠后）；≤0.5 才可接受。
// 写成代码常量而不是散在注释里——门禁 §309 ⑧ 的负锁要靠它（注释会被剔掉）。
// English: PBO null hypothesis is 0.5 (random picking), NOT 1; >0.5 means selection itself hurts.
const pboNullHypothesis = 0.5

// DeflatedIRFull Cornish-Fisher 修正的 deflated IR（现有 DeflatedIR 的超集）：
//
//	z  = √(2·ln N)                            // N 次试验最大值分位（与旧式同源）
//	zc = z + (z²−1)·skew/6 + (z³−3z)·(kurt−3)/24 − (2z³−5z)·skew²/36
//	return ir − zc/√T
//
// z 刻意沿用 √(2 ln N)：skew=0、kurt=3 时 zc=z，与 DeflatedIR(ir,trials,days) **逐位一致**
// （`TestDeflatedIRFullMatchesLegacyAtZero` 兼容锁）；若改用 erfinv 分位数，所有历史候选的
// DSR 读数会整体漂移，违反"升级不改变既有读数"的默认纪律。
// kurt 是非超额峰度（正态=3）。trials≤1 或 days≤1 时不折减，原样返回 ir。
// English: Cornish-Fisher adjusted deflated IR; base z stays sqrt(2 ln N) so the zero-moment
// case is bit-identical to the legacy helper (kurt is non-excess; normal=3).
func DeflatedIRFull(ir float64, trials, days, skew, kurt float64) float64 {
	if trials <= 1 || days <= 1 {
		return ir
	}
	z := math.Sqrt(2 * math.Log(trials))
	zc := z + (z*z-1)*skew/6 + (z*z*z-3*z)*(kurt-3)/24 - (2*z*z*z-5*z)*skew*skew/36
	return ir - zc/math.Sqrt(days)
}

// icSkewKurt 由日频 IC 序列算偏度与非超额峰度（供 DeflatedIRFull 用）。
// 样本 <3 或标准差为 0 时返回 (0, 3)——走无修正路径，绝不编造形状。
// 公式：μ=mean(IC)、σ=总体标准差、Skew=mean(((x−μ)/σ)³)、Kurt=mean(((x−μ)/σ)⁴)。
// English: sample skewness and non-excess kurtosis of the daily IC series; degenerate input → (0,3).
func icSkewKurt(rows []ICRow) (float64, float64) {
	n := len(rows)
	if n < 3 {
		return 0, 3
	}
	mu := 0.0
	for _, r := range rows {
		mu += r.IC
	}
	mu /= float64(n)
	var v float64
	for _, r := range rows {
		d := r.IC - mu
		v += d * d
	}
	sd := math.Sqrt(v / float64(n))
	if sd == 0 {
		return 0, 3
	}
	var m3, m4 float64
	for _, r := range rows {
		z := (r.IC - mu) / sd
		m3 += z * z * z
		m4 += z * z * z * z
	}
	return m3 / float64(n), m4 / float64(n)
}

// PBOAcceptable PBO 判据（零假设方向锁）：≤0.5 可接受；>0.5 表示"挑最优"本身有害。
// NaN（样本不足）判不可接受——不能把"算不出"当成"没问题"。
// English: PBO acceptance per the null hypothesis; NaN is not acceptable (unknown ≠ fine).
func PBOAcceptable(pbo float64) bool {
	return !isNaN(pbo) && pbo <= pboNullHypothesis
}

// PBONote 把 PBO 读数格式化成可审计文案；不可算时明确写"样本不足"，绝不写成 PBO=0 冒充。
// English: format PBO for audit notes; unknown is stated as insufficient sample, never rendered as 0.
func PBONote(pbo float64, combos int) string {
	if isNaN(pbo) || combos <= 0 {
		return "PBO=样本不足"
	}
	return fmt.Sprintf("PBO=%.3f combos=%d", pbo, combos)
}

// PBO 真 CSCV（组合式对称交叉验证）：
//
//	rowsByTrial: 策略名 → 该策略样本外（或全段）IC 序列。**先按日期取交集对齐**
//	（不同组合的有效日不同，日期不齐的块不可比），再切 2k 个连续块，
//	枚举 C(2k,k) 个"样本内块组合"，其余块为样本外；统计 IS 最优策略在 OOS 排名
//	低于中位（相对排名 < pboNullHypothesis）的比例。
//
// 返回 (PBO, 有效组合数)。策略 <2 或对齐后行数 <2k 时返回 (NaN, 0)——样本不足不编 0。
// English: true CSCV — align by date, split into 2k blocks, enumerate C(2k,k) IS sets and count
// how often the IS-best trial ranks below median OOS. Insufficient sample → (NaN, 0).
func PBO(rowsByTrial map[string][]ICRow, k int) (float64, int) {
	if k < 1 {
		k = 4
	}
	if len(rowsByTrial) < 2 {
		return nan(), 0
	}
	names := make([]string, 0, len(rowsByTrial))
	for n := range rowsByTrial {
		names = append(names, n)
	}
	sort.Strings(names)
	// 每个策略的 日期→IC 索引。
	idx := make([]map[string]float64, len(names))
	for i, n := range names {
		m := make(map[string]float64, len(rowsByTrial[n]))
		for _, r := range rowsByTrial[n] {
			m[r.Date] = r.IC
		}
		idx[i] = m
	}
	// 交集日期（升序）。
	var common []string
	for d := range idx[0] {
		ok := true
		for i := 1; i < len(idx); i++ {
			if _, has := idx[i][d]; !has {
				ok = false
				break
			}
		}
		if ok {
			common = append(common, d)
		}
	}
	sort.Strings(common)
	blocks := 2 * k
	if len(common) < blocks {
		return nan(), 0
	}
	size := len(common) / blocks
	// 每策略每块的 IC 行：把对齐后的公共日按块切分，每块打包成一个 ICRow 序列，
	// 供后面 C(blocks,k) 枚举在样本内/样本外两块上分别算 IR。
	// English: pack each aligned common day into per-block ICRow slices (trial ⇒ block ⇒ rows).
	blockRows := make([][][]ICRow, len(names)) // [trial][block][]ICRow
	for i := range names {
		blockRows[i] = make([][]ICRow, blocks)
		for b := 0; b < blocks; b++ {
			lo := b * size
			hi := lo + size
			if b == blocks-1 {
				hi = len(common)
			}
			// 末块吞掉整除余数，保证所有公共日都被覆盖（不丢最后几个残日）。
			// English: the last block absorbs the remainder so no common day is dropped.
			rows := make([]ICRow, 0, hi-lo)
			for _, d := range common[lo:hi] {
				rows = append(rows, ICRow{Date: d, N: 1, IC: idx[i][d]})
			}
			blockRows[i][b] = rows
		}
	}
	// 枚举 C(blocks,k) 个 IS 块组合。
	var combos [][]int
	var pick func(start int, cur []int)
	pick = func(start int, cur []int) {
		if len(cur) == k {
			combos = append(combos, append([]int{}, cur...))
			return
		}
		for i := start; i < blocks; i++ {
			pick(i+1, append(cur, i))
		}
	}
	pick(0, nil)
	if len(combos) == 0 {
		return nan(), 0
	}
	bad := 0
	for _, c := range combos {
		inSet := make(map[int]bool, k)
		for _, b := range c {
			inSet[b] = true
		}
		isIR := make([]float64, len(names))
		oosIR := make([]float64, len(names))
		for i := range names {
			var inRows, outRows []ICRow
			for b := 0; b < blocks; b++ {
				if inSet[b] {
					inRows = append(inRows, blockRows[i][b]...)
				} else {
					outRows = append(outRows, blockRows[i][b]...)
				}
			}
			isIR[i] = irOrZero(inRows)
			oosIR[i] = irOrZero(outRows)
		}
		// IS 最优策略
		best := 0
		for i := 1; i < len(names); i++ {
			if isIR[i] > isIR[best] {
				best = i
			}
		}
		// 该策略的 OOS 相对排名（升序，0=最差、1=最好）
		below := 0
		for i := range names {
			if i != best && oosIR[i] < oosIR[best] {
				below++
			}
		}
		rel := 0.0
		if len(names) > 1 {
			rel = float64(below) / float64(len(names)-1)
		}
		if rel < pboNullHypothesis {
			bad++
		}
	}
	return float64(bad) / float64(len(combos)), len(combos)
}

// MonteCarloPValue 固定 seed 可复现：每轮从 N(0,1/√T) 抽 trials 个 IR 取最大值，
// 重复 iters 轮，返回 P(max ≥ observedIR)。iters<=0 用 10000；seed==0 用 42（固定）。
// 纯噪声下 observedIR 越小 p 越大；p 小说明观测 IR 在多重试验中不寻常。
// English: reproducible Monte-Carlo p-value — max of `trials` noise IRs (std 1/sqrt(T)) per round.
func MonteCarloPValue(observedIR float64, trials, days, iters int, seed int64) float64 {
	if iters <= 0 {
		iters = 10000
	}
	if seed == 0 {
		seed = 42
	}
	if trials < 1 {
		trials = 1
	}
	if days < 1 {
		return nan()
	}
	rng := rand.New(rand.NewSource(seed))
	sd := 1 / math.Sqrt(float64(days))
	ge := 0
	for i := 0; i < iters; i++ {
		best := math.Inf(-1)
		for t := 0; t < trials; t++ {
			v := rng.NormFloat64() * sd
			if v > best {
				best = v
			}
		}
		if best >= observedIR {
			ge++
		}
	}
	return float64(ge) / float64(iters)
}

// trialsTotalOf 全口径试验数：预筛 + 贪心子集评估 + 坐标上升 + 排他轮次。
// DSR/MC 的折减基数只有用全口径才不低估选择偏差（旧 Trials 只算坐标上升一阶段）。
// English: full-pipeline trial count for DSR/MC deflation; the legacy Trials only counted the
// coordinate-ascent stage and therefore underestimated selection bias.
func trialsTotalOf(prescreen, greedy, coord, rounds int) int {
	return prescreen + greedy + coord + rounds
}

// ── §NONFACTOR-CORE-METRIC（§445）G0–G7 非 factor 硬门槛入口 ──
//
// 复用本文件已有的 DeflatedIRFull / PBOAcceptable / MonteCarloPValue / trialsTotalOf 四件套，
// 把观察期软标注升级为自动裁决路径上的一票否决（不改既有软标注函数签名与语义）。
// 门槛阈值取自 docs/RESEARCH_NONFACTOR_VALIDATION_20261227.md §6.2/§6.3：
//
//	G0 口径/保真 → G1 样本功效 → G2 样本外隔离 → G3 多重检验 → G4 核心指标
//	→ G5 成本与 Pareto 现实性 → G6 组合增量去冗余 → G7 退役/开关闭环。
//
// English: hard-gate entry for non-factor auto-adjudication (G0–G7) reusing the existing
// robustness quartet; legacy soft-note helpers and semantics stay untouched.
const (
	// EvidenceMinTriggers G1 最小样本外独立触发数（建议 ≥30）。
	EvidenceMinTriggers = 30
	// EvidenceMinTOOS G4 样本外 t 统计量门槛（Harvey-Liu-Zhu t>3）。
	EvidenceMinTOOS = 3.0
	// EvidenceMinDSROOS G4 多重检验通缩后的门槛（DSR_oos ≥ 0.95）。
	EvidenceMinDSROOS = 0.95
	// EvidenceMinWFE G2 Walk-Forward Efficiency 下限（<0.5 提示过拟合）。
	EvidenceMinWFE = 0.5
	// EvidenceMinPValueBonf G3 Bonferroni 校正后显著性上限（<0.05）。
	EvidenceMinPValueBonf = 0.05
	// EvidenceMaxMCP G3 Monte Carlo p 值上限。
	EvidenceMaxMCP = 0.05
	// EvidenceMaxCorr G6 与已应用组合相关性上限（<0.9）。
	EvidenceMaxCorr = 0.9
	// EvidenceParetoMinWinRate / EvidenceParetoMinProfitFactor / EvidenceParetoMinSharpe /
	// EvidenceParetoMinCalmar 与 internal/config/backtest.go 的 Pareto 默认门槛同值（30/1/0.5/0.5）。
	EvidenceParetoMinWinRate      = 30.0
	EvidenceParetoMinProfitFactor = 1.0
	EvidenceParetoMinSharpe       = 0.5
	EvidenceParetoMinCalmar       = 0.5
	// EvidenceMaxDrawdownPct owner 最大回撤上限。
	EvidenceMaxDrawdownPct = 30.0
)

// parseEvidenceDate 解析证据包窗口日期（兼容 YYYYMMDD / YYYY-MM-DD / 带时间）。
// 解析失败返回零值（不阻断门槛，保持向后兼容）。
func parseEvidenceDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02", "20060102"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t
		}
	}
	return time.Time{}
}

// evidenceFidelityDeclared G0 保真水印：非空时必须显式声明近似/降级（日K近似不冒充实盘预期）。
func evidenceFidelityDeclared(f string) bool {
	f = strings.TrimSpace(f)
	if f == "" {
		return true
	}
	lf := strings.ToLower(f)
	for _, tok := range []string{"近似", "降级", "declared", "degraded", "approx"} {
		if strings.Contains(f, tok) || strings.Contains(lf, tok) {
			return true
		}
	}
	return false
}

// EvidenceGateFromTask §445 非 factor 证据包 G0–G7 硬门槛入口。
// 返回 (action, reason)：action ∈ {approve, reject, skip}；空 reason=通过或普通拒绝。
// adjBasisCurrent 为当前动态复权口径 tag（与 evidence.adj_basis_current 比对）；
// cumulativeTrials 为跨候选累计试验数（>=0，计入 trialsTotalOf 全口径）。
func EvidenceGateFromTask(ev *CandidateEvidence, adjBasisCurrent string, cumulativeTrials int) (string, string) {
	if ev == nil {
		return "skip", "evidence_stale"
	}
	// G0 假设与口径：动态口径一致、非 stale、fidelity 显式声明。
	if strings.TrimSpace(adjBasisCurrent) == "" || strings.TrimSpace(ev.AdjBasisCurrent) != strings.TrimSpace(adjBasisCurrent) {
		return "skip", "adj_basis_mismatch"
	}
	if ev.StaleAdjBasis {
		return "skip", "adj_basis_mismatch"
	}
	if !evidenceFidelityDeclared(ev.Fidelity) {
		return "skip", "fidelity_undeclared"
	}
	// G1 统计功效：样本门槛与低样本标记。
	minTrig := ev.MinTriggers
	if minTrig < EvidenceMinTriggers {
		minTrig = EvidenceMinTriggers
	}
	if ev.LowSample != 0 || ev.NOOS < minTrig {
		return "skip", "insufficient_triggers"
	}
	// 建议跨 ≥2 自然月/regime：两日期都存在时检查窗口跨度。
	if st, en := parseEvidenceDate(ev.OOSStart), parseEvidenceDate(ev.OOSEnd); !st.IsZero() && !en.IsZero() {
		if en.Before(st.AddDate(0, 2, 0)) {
			return "skip", "insufficient_triggers"
		}
	}
	// G2 样本外隔离：walk-forward WFE、holdout 未复用、verify 复核一致。
	if ev.WFE < EvidenceMinWFE {
		return "skip", "walk_forward_missing"
	}
	if ev.HoldoutUsed {
		return "skip", "holdout_reused"
	}
	if ev.VerifyOK != nil && !*ev.VerifyOK {
		return "skip", "verify_mismatch"
	}
	// G5 成本现实性优先：2× 成本转负 → 直接 reject。
	if ev.Expectancy2xCostPct <= 0 {
		return "reject", "cost_2x_negative"
	}
	// G4 核心指标之拒绝侧：t_oos<0 → reject。
	if ev.TOOS < 0 && !math.IsNaN(ev.TOOS) && !math.IsInf(ev.TOOS, 0) {
		return "reject", "core_metric_below_gate"
	}
	// G3 多重检验：试验数用全口径 + 跨候选累计。
	trials := trialsTotalOf(ev.TrialsPrescreen, ev.TrialsGreedy, ev.TrialsCoord, ev.TrialsRounds)
	if trials <= 0 {
		trials = ev.TestedCombos
	}
	if cumulativeTrials > 0 {
		trials += cumulativeTrials
	}
	if trials < 1 {
		trials = 1
	}
	days := ev.NOOS
	if days < 1 {
		days = 1
	}
	if DeflatedIRFull(ev.SharpeOOS, float64(trials), float64(days), ev.Skew, ev.Kurt) <= 0 {
		return "skip", "dsr_below_threshold"
	}
	if ev.PValueBonf >= EvidenceMinPValueBonf || ev.PValueBonf <= 0 {
		return "skip", "mcc_not_significant"
	}
	if mc := MonteCarloPValue(ev.SharpeOOS, trials, days, 0, 0); math.IsNaN(mc) || mc > EvidenceMaxMCP {
		return "skip", "mc_p_high"
	}
	if !PBOAcceptable(ev.PBO) {
		return "skip", "pbo_reject"
	}
	// G5 Pareto 硬门槛与最大回撤上限。
	if ev.ParetoOK != nil && !*ev.ParetoOK {
		return "skip", "pareto_gate_failed"
	}
	if ev.SharpeOOS < EvidenceParetoMinSharpe || ev.CalmarOOS < EvidenceParetoMinCalmar ||
		ev.WinRate < EvidenceParetoMinWinRate || ev.ProfitFactor < EvidenceParetoMinProfitFactor ||
		ev.MDDOOS > EvidenceMaxDrawdownPct {
		return "skip", "pareto_gate_failed"
	}
	// G6 组合增量与去冗余：相关性 ≥0.9 且增量 Sharpe 不提升 → 冗余。
	if ev.CorrExisting >= EvidenceMaxCorr && ev.IncSharpe <= 0 {
		return "skip", "redundant_correlation"
	}
	// G4 核心指标通过侧：t_oos≥3.0 ∧ DSR_oos≥0.95。
	if ev.TOOS < EvidenceMinTOOS || ev.DSROOS < EvidenceMinDSROOS {
		return "skip", "core_metric_below_gate"
	}
	// G7 开关闭环：退役禁用的条目不自动通过。
	if ev.DemotedDisabled {
		return "skip", "demoted_disabled"
	}
	return "approve", ""
}
