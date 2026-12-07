// §ROBUST-4 稳健性四件套回归测试（2026-12-07）：
// 完整 Cornish-Fisher DSR 的兼容性与偏度/峰度方向、真 CSCV PBO 的已知矩阵与零假设方向、
// Monte Carlo 的固定 seed 可复现、全口径试验计数、以及"样本不足不编 0"。
//
// English: regression tests for the robustness quartet — full Cornish-Fisher deflated IR,
// true CSCV PBO (known matrix + null-hypothesis direction), reproducible Monte-Carlo p-value,
// full-pipeline trial count and the "never fabricate 0 on insufficient sample" lock.
package research

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeflatedIRFullMatchesLegacyAtZero 兼容锁：skew=0、kurt=3（正态）时与旧 DeflatedIR 逐位一致。
// 这是"升级不改变既有读数"的默认纪律——若换用 Erfinv 分位数，所有历史候选的 DSR 会整体漂移。
// English: bit-identical to the legacy helper at zero moments (upgrade must not shift old readouts).
func TestDeflatedIRFullMatchesLegacyAtZero(t *testing.T) {
	cases := []struct {
		ir           float64
		trials, days int
	}{
		{0.5, 1000, 750},
		{0.12, 37, 260},
		{-0.31, 5, 90},
	}
	for _, c := range cases {
		want := DeflatedIR(c.ir, c.trials, c.days)
		got := DeflatedIRFull(c.ir, float64(c.trials), float64(c.days), 0, 3)
		if got != want {
			t.Fatalf("零偏零超额峰度应与旧式逐位一致: ir=%v trials=%d days=%d got=%v want=%v",
				c.ir, c.trials, c.days, got, want)
		}
	}
	// 退化输入不折减。
	if got := DeflatedIRFull(0.4, 1, 500, -1, 8); got != 0.4 {
		t.Fatalf("trials=1 应原样返回: %v", got)
	}
	if got := DeflatedIRFull(0.4, 100, 1, -1, 8); got != 0.4 {
		t.Fatalf("days=1 应原样返回: %v", got)
	}
}

// TestDeflatedIRFullSkewReduction 偏度/峰度必须真的参与折减，且方向严格按 §5.2 的
// Cornish-Fisher 公式：负偏让分位阈值下降（DSR 上升＝折减变小），正偏抬高阈值（折减变大），
// 超额峰度 >0（厚尾）同样抬高阈值。锁的是"公式符号没被换皮"，不是某个拍出来的大小。
// English: skew/kurt must actually enter the reduction; sign follows the §5.2 formula
// (negative skew lowers the quantile, positive skew / fat tails raise it).
func TestDeflatedIRFullSkewReduction(t *testing.T) {
	const ir, trials, days = 0.42, 500.0, 600.0
	zero := DeflatedIRFull(ir, trials, days, 0, 3)
	// |skew| 取 0.5：Cornish-Fisher 的三阶项带 −skew² 修正，|skew|≥1 时该项会压过线性项，
	// 方向不再单调。0.5 是"线性项仍占优"的区间，用来锁符号没有被写反。
	neg := DeflatedIRFull(ir, trials, days, -0.5, 3)
	pos := DeflatedIRFull(ir, trials, days, 0.5, 3)
	fat := DeflatedIRFull(ir, trials, days, 0, 9)
	if math.Abs(neg-zero) < 1e-9 || math.Abs(pos-zero) < 1e-9 {
		t.Fatalf("偏度没参与计算: zero=%v neg=%v pos=%v", zero, neg, pos)
	}
	if !(neg > zero && pos < zero) {
		t.Fatalf("偏度方向不符 Cornish-Fisher: neg=%v zero=%v pos=%v", neg, zero, pos)
	}
	if !(fat < zero) {
		t.Fatalf("超额峰度应抬高阈值（DSR 下降）: zero=%v fat=%v", zero, fat)
	}
}

// TestDeflatedIRFullUsesSkewKurt 锁字段被消费而不是摆设：
// windowed.go 必须从样本内 IC 序列算 Skew/Kurt，并把这两个字段真的传给 DeflatedIRFull。
// English: the discovery chain computes Skew/Kurt from in-sample IC rows and passes them into
// DeflatedIRFull — the fields are consumed, not decoration.
func TestDeflatedIRFullUsesSkewKurt(t *testing.T) {
	src := mustReadResearchFile(t, "windowed.go")
	if !strings.Contains(src, "res.Skew, res.Kurt = icSkewKurt(inRows)") {
		t.Fatalf("Skew/Kurt 未从样本内 IC 序列计算")
	}
	if !strings.Contains(src, "DeflatedIRFull(res.InsampleIR") || !strings.Contains(src, "res.Skew, res.Kurt)") {
		t.Fatalf("Skew/Kurt 未传给 DeflatedIRFull")
	}
	// 形状函数自身也要对退化输入给 (0,3)，不能编造分布。
	if s, k := icSkewKurt(nil); s != 0 || k != 3 {
		t.Fatalf("空样本应返回 (0,3): %v %v", s, k)
	}
}

// TestPBOKnownMatrix 已知矩阵：IS 最优策略在 OOS 恒最差 ⇒ PBO=1；恒最好 ⇒ PBO=0。
// 构造 4 策略 × 16 行、2k=8 块（每块 2 行），前 4 块为 IS 偏置区、后 4 块反向。
// English: known matrix — IS-best always OOS-worst gives PBO=1; always-best gives PBO=0.
func TestPBOKnownMatrix(t *testing.T) {
	dates := make([]string, 16)
	for i := range dates {
		dates[i] = fmt.Sprintf("2026-01-%02d", i+1)
	}
	// 4 个策略都按同一方向翻转（A 最强、C 次之、D 再次、B 反向），用微幅交替噪声保证
	// 每个策略的 IC 标准差非 0（常数序列会被 irOrZero 判 0）。这样 IS 排名与 OOS 排名完全
	// 相反，且 A 在每个 IS 组合里都最强。
	build := func(aIs, aOOS float64) map[string][]ICRow {
		rows := map[string][]ICRow{"A": {}, "B": {}, "C": {}, "D": {}}
		scales := map[string]float64{"A": 1, "B": -1, "C": 0.5, "D": 0.2}
		for i, d := range dates {
			base := aOOS
			if i < 8 {
				base = aIs
			}
			for _, name := range []string{"A", "B", "C", "D"} {
				v := scales[name] * base
				if i%2 == 0 {
					v += 0.05
				} else {
					v -= 0.05
				}
				rows[name] = append(rows[name], ICRow{Date: d, N: 1, IC: v})
			}
		}
		return rows
	}
	// A 在 IS 强、OOS 弱 ⇒ 每个 IS 组合都挑 A，而 A 在 OOS 垫底。
	worst, n1 := PBO(build(1, -1), 4)
	if n1 != 70 {
		t.Fatalf("C(8,4) 组合数应为 70，实际 %d", n1)
	}
	if math.Abs(worst-1.0) > 1e-9 {
		t.Fatalf("IS 最优 OOS 恒最差时 PBO 应=1，实际 %v", worst)
	}
	// A 全程最强 ⇒ 每个组合都挑 A 且 OOS 也第一。
	best, _ := PBO(build(1, 1), 4)
	if math.Abs(best) > 1e-9 {
		t.Fatalf("IS 最优 OOS 恒最好时 PBO 应=0，实际 %v", best)
	}
}

// TestPBONullHypothesisHalf 零假设方向锁：纯随机策略集的 PBO ≈ 0.5（不是 1）；
// 判据函数对 0.4 判可接受、0.7 判不可接受、NaN 判不可接受（"算不出"≠"没问题"）。
// English: null hypothesis is 0.5 — random strategy sets land near 0.5; acceptance is ≤0.5.
func TestPBONullHypothesisHalf(t *testing.T) {
	// 单次 70 组枚举的抽样波动很大（±0.1 以上），所以锁"多 seed 均值≈0.5"而不是单次值。
	dates := make([]string, 48)
	for i := range dates {
		dates[i] = fmt.Sprintf("2026-02-%02d", i+1)
	}
	sum, cnt := 0.0, 0
	for seed := int64(11); seed <= 30; seed++ {
		rng := rand.New(rand.NewSource(seed))
		rows := map[string][]ICRow{}
		for _, name := range []string{"A", "B", "C", "D", "E", "F", "G"} {
			for _, d := range dates {
				rows[name] = append(rows[name], ICRow{Date: d, N: 1, IC: rng.NormFloat64()})
			}
		}
		pbo, n := PBO(rows, 4)
		if n == 0 {
			t.Fatalf("随机矩阵应能算出组合")
		}
		// 单 seed 的 PBO 离散度很大（组合共用同一批块，70 组不独立；实测同一随机生成器下
		// 各 seed 落在 0~0.86），所以只锁"多 seed 均值≈0.5"这个无偏性判据，不锁单次值。
		sum += pbo
		cnt++
	}
	mean := sum / float64(cnt)
	if mean < 0.40 || mean > 0.60 {
		t.Fatalf("随机策略集的 PBO 均值应≈0.5（零假设），20 个 seed 均值=%v", mean)
	}
	if !PBOAcceptable(0.4) {
		t.Fatalf("PBO=0.4 应可接受")
	}
	if PBOAcceptable(0.7) {
		t.Fatalf("PBO=0.7 应不可接受（挑最优有害）")
	}
	if PBOAcceptable(nan()) {
		t.Fatalf("NaN 应判不可接受")
	}
	if pboNullHypothesis != 0.5 {
		t.Fatalf("零假设常量必须是 0.5，实际 %v", pboNullHypothesis)
	}
}

// TestMonteCarloDeterministic 固定 seed 两次逐位相同；不同 seed 在 [0,1] 内；
// 观测 IR 极大 ⇒ p 很小，观测 IR 极小 ⇒ p≈1。1000 轮够快，判定给足容差。
// English: same seed reproduces bit-identically; p lands in [0,1]; extreme IRs give p≈0 / p≈1.
func TestMonteCarloDeterministic(t *testing.T) {
	a := MonteCarloPValue(0.35, 200, 500, 1000, 42)
	b := MonteCarloPValue(0.35, 200, 500, 1000, 42)
	if a != b {
		t.Fatalf("同 seed 应逐位相同: %v vs %v", a, b)
	}
	c := MonteCarloPValue(0.35, 200, 500, 1000, 99)
	if c < 0 || c > 1 {
		t.Fatalf("p 值越界: %v", c)
	}
	if high := MonteCarloPValue(10, 200, 500, 1000, 42); high > 0.01 {
		t.Fatalf("观测 IR 远超噪声上界时 p 应很小: %v", high)
	}
	if low := MonteCarloPValue(-10, 200, 500, 1000, 42); low < 0.99 {
		t.Fatalf("观测 IR 低于所有噪声时应 p≈1: %v", low)
	}
	// seed==0 / iters<=0 走固定缺省，仍须可复现且合法。
	d := MonteCarloPValue(0.2, 50, 300, 0, 0)
	if d < 0 || d > 1 {
		t.Fatalf("缺省参数 p 值越界: %v", d)
	}
}

// TestTrialsTotalIncludesAllStages 全口径试验计数：预筛 10 + 贪心 20 + 坐标 30 = 60，
// 再加 2 个排他轮次 = 62——不能只等于 opt.Trials（旧口径会低估选择偏差）。
// English: full-pipeline trial count; the legacy Trials-only value would understate selection bias.
func TestTrialsTotalIncludesAllStages(t *testing.T) {
	if got := trialsTotalOf(10, 20, 30, 0); got != 60 {
		t.Fatalf("全口径试验数应为 60，实际 %d", got)
	}
	if got := trialsTotalOf(10, 20, 30, 2); got != 62 {
		t.Fatalf("含排他轮次应为 62，实际 %d", got)
	}
	if got := trialsTotalOf(0, 0, 7, 0); got != 7 {
		t.Fatalf("仅坐标上升时应退化为 7，实际 %d", got)
	}
}

// TestPBONotFabricated 单组合/空输入时返回 (NaN, 0)，文案明确写"样本不足"，绝不写 PBO=0。
// English: a single trial yields (NaN, 0) and the note says "insufficient sample", never PBO=0.
func TestPBONotFabricated(t *testing.T) {
	pbo, combos := PBO(map[string][]ICRow{"only": {{Date: "2026-01-05", N: 1, IC: 0.5}}}, 4)
	if combos != 0 || !math.IsNaN(pbo) {
		t.Fatalf("单组合应返回 (NaN,0)，实际 (%v,%d)", pbo, combos)
	}
	note := PBONote(pbo, combos)
	if !strings.Contains(note, "样本不足") {
		t.Fatalf("文案应明确写样本不足: %q", note)
	}
	if strings.Contains(note, "PBO=0.000") {
		t.Fatalf("不许把算不出渲染成 PBO=0: %q", note)
	}
	// 日期不交集的组合也无法对齐，同样判样本不足。
	a := []ICRow{{Date: "2026-03-02", N: 1, IC: 0.1}, {Date: "2026-03-03", N: 1, IC: 0.2}}
	b := []ICRow{{Date: "2026-04-02", N: 1, IC: 0.3}, {Date: "2026-04-03", N: 1, IC: 0.4}}
	if pbo2, c2 := PBO(map[string][]ICRow{"a": a, "b": b}, 4); c2 != 0 || !math.IsNaN(pbo2) {
		t.Fatalf("无交集日期应判样本不足，实际 (%v,%d)", pbo2, c2)
	}
}

// mustReadResearchFile 读取同包源文件（用于"字段真的被消费"的结构锁）。
// English: read a sibling source file for structure locks.
func mustReadResearchFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(".", name))
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", name, err)
	}
	return string(b)
}
