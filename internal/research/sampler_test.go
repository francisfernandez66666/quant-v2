// sampler_test.go §COMBO-SEARCH 2026-12-07：采样器 / 新因子保护位 / 复杂度惩罚 / 去重门。
//
// 这些用例锁的是"探索类改动不许改变缺省行为"这条红线：
// grid 必须与老贪心逐字节等价、Tested() 必须诚实、复杂度惩罚只在非 grid 生效、
// 跨批次去重缺省仍是老口径（否则 grid 回归会被悄悄打破）。
//
// English: locks for the combo-search upgrade — grid must stay byte-identical to the legacy
// greedy ordering, Tested() must be honest, the complexity penalty only applies to non-grid
// samplers, and cross-batch dedup keeps the legacy gate unless explicitly switched on.
package research

import (
	"reflect"
	"testing"
)

// TestGridSamplerByteIdentical grid 下候选序列必须与老贪心一致：按 IR 降序。
// 老贪心口径是"严格大于才更新"，等价于降序优先；这里直接用 4 个候选的确定性 IR 锁顺序。
// English: grid ordering equals the legacy IR-desc greedy order.
func TestGridSamplerByteIdentical(t *testing.T) {
	cands := []string{"A", "B", "C", "D"}
	ir := map[string]float64{"A": 0.1, "B": 0.9, "C": 0.5, "D": 0.3}
	got := NewSampler("", 0).Rank(cands, ir)
	want := []string{"B", "C", "D", "A"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grid 排序 = %v，期望 %v（缺省采样器必须与老贪心逐字节一致）", got, want)
	}
}

// TestGridSamplerStableOrder IR 相等时必须保持传入顺序（sort.SliceStable）。
// 非稳定排序会让等 IR 候选换序 ⇒ 老贪心的"相等取先出现"被打破 ⇒ grid 回归红。
// English: equal-IR candidates keep the input order (stable sort).
func TestGridSamplerStableOrder(t *testing.T) {
	cands := []string{"X", "Y", "Z"}
	ir := map[string]float64{"X": 0.4, "Y": 0.4, "Z": 0.4}
	got := NewSampler("grid", 0).Rank(cands, ir)
	if !reflect.DeepEqual(got, cands) {
		t.Fatalf("等 IR 时顺序被改变: %v，期望原序 %v", got, cands)
	}
}

// TestSamplerTestedHonest Tested() 必须按"实际评估过的候选"累计（含被排除/NaN 的），
// 且该数是 DSR/Bonferroni 的折减基数——用 len(factors) 冒充会把基数压小、虚高稳健性。
// English: Tested() counts every evaluated candidate (not just the ranked-in ones), which is the
// deflation base used by DSR.
func TestSamplerTestedHonest(t *testing.T) {
	for _, kind := range []string{"grid", "random", "bayes"} {
		s := NewSampler(kind, 7)
		cands := make([]string, 0, 100)
		ir := map[string]float64{}
		for i := 0; i < 100; i++ {
			fid := string(rune('a'+i%26)) + string(rune('0'+i/26))
			cands = append(cands, fid)
			// 每 10 个里故意留 1 个没有 IR（模拟被排除/NaN 的候选）。
			if i%10 != 0 {
				ir[fid] = float64(i) / 100
			}
		}
		_ = s.Rank(cands, ir)
		if got := s.Tested(); got != 100 {
			t.Fatalf("%s Tested()=%d，期望 100（评估过的候选数必须诚实计入）", kind, got)
		}
	}
}

// TestProtectNewFactorIncluded 每个"新因子"在 topN ≥ 新因子数时都必须至少出现在一个组合里。
// 这里锁纯逻辑部分（ProtectNewSet + protectNewForRound），组合装配由窗口发现负责。
// English: every new factor gets a turn within the first len(newFactors) rounds.
func TestProtectNewFactorIncluded(t *testing.T) {
	pool := []string{"OldA", "OldB", "NewX", "NewY"}
	seen := map[string]bool{"OldA": true, "OldB": true}
	newFactors := ProtectNewSet(pool, seen)
	if !reflect.DeepEqual(newFactors, []string{"NewX", "NewY"}) {
		t.Fatalf("新因子集合 = %v，期望 [NewX NewY]", newFactors)
	}
	// topN = 新因子数：每一轮都能拿到一个不同的新因子；越界后返回空串。
	got := []string{}
	for r := 0; r < len(newFactors); r++ {
		got = append(got, protectNewForRound(newFactors, r))
	}
	if !reflect.DeepEqual(got, newFactors) {
		t.Fatalf("保护位注入序列 = %v，期望 %v", got, newFactors)
	}
	if s := protectNewForRound(newFactors, len(newFactors)); s != "" {
		t.Fatalf("轮次越界应返回空串，得到 %q", s)
	}
}

// TestComplexityPenalty 两组合 IR 相同时因子更少的胜出：惩罚随深度线性增长，
// 且 grid 权重必须为 0（否则缺省行为就被改了）。
// English: with equal IR the shallower combo wins, and grid's penalty weight is zero.
func TestComplexityPenalty(t *testing.T) {
	pen3 := complexityWeightOf("random") * complexityPenalty(3)
	pen7 := complexityWeightOf("random") * complexityPenalty(7)
	ir := 0.5
	if !(ir-pen3 > ir-pen7) {
		t.Fatalf("3 因子组合得分 %.4f 应高于 7 因子 %.4f", ir-pen3, ir-pen7)
	}
	if complexityWeightOf("grid") != 0 || complexityWeightOf("") != 0 {
		t.Fatalf("grid 的复杂度权重必须为 0（缺省逐字节回归）")
	}
	if complexityWeightOf("bayes") != 1 {
		t.Fatalf("bayes 的复杂度权重应为 1")
	}
}

// TestDedupCrossBatchOnlyExact 开启跨批次精确去重后：同批次仍按 Jaccard 拦，跨批次只拦完全相同。
// 缺省（开关关）时老口径不变：跨批次近似重复照样拦。
// English: with the opt-in switch, in-batch near-dups are blocked but cross-batch only exact matches;
// the default keeps the legacy cross-batch Jaccard gate.
func TestDedupCrossBatchOnlyExact(t *testing.T) {
	batch := [][]string{{"A", "B", "C", "D"}}
	// 与批次内组合 Jaccard=4/5=0.8 ⇒ 拦。
	near := []string{"A", "B", "C", "D", "E"}
	if drop, why := DedupVerdict(near, batch, 0.8, true, false, true); !drop || why != "near_batch" {
		t.Fatalf("同批次近似重复应被拦（why=%q drop=%v）", why, drop)
	}
	// 跨批次近似重复：开关开 ⇒ 放行；开关关 ⇒ 拦（老口径）。
	far := []string{"A", "B", "C", "Z"}
	if drop, _ := DedupVerdict(far, batch, 0.8, true, false, true); drop {
		t.Fatalf("跨批次精确去重开启后，跨批次近似重复不该被拦")
	}
	if drop, why := DedupVerdict(far, batch, 0.8, false, false, true); !drop || why != "near_history" {
		t.Fatalf("缺省口径应拦跨批次近似重复（why=%q drop=%v）", why, drop)
	}
	// 完全相同组合：两种口径都拦。
	if drop, why := DedupVerdict([]string{"Q", "R"}, nil, 0.8, true, true, false); !drop || why != "exact_history" {
		t.Fatalf("完全相同的历史组合必须拦（why=%q drop=%v）", why, drop)
	}
}

// TestFailureMemoryExcludes 失败组合按指纹可查、可并入排除集；空组合不算失败。
// 纯逻辑半边（DB 往返在 store 包的 TestInsertFailureRoundtrip 里锁）。
// English: failure fingerprints and exclusion merging (DB round-trip lives in the store package).
func TestFailureMemoryExcludes(t *testing.T) {
	base := [][]string{{"A", "B"}}
	extra := [][]string{{"B", "A"}, {"C", "D"}}
	merged := mergeExcludes(base, extra)
	if len(merged) != 2 {
		t.Fatalf("合并后应为 2 组（A+B 去重、C+D 保留），得到 %d: %v", len(merged), merged)
	}
	if fp := comboFingerprint([]string{"B", "A"}); fp != comboFingerprint([]string{"A", "B"}) {
		t.Fatalf("组合指纹必须与顺序无关")
	}
	if drop := sameBatchNearDup([]string{"A"}, nil, 0.8); drop {
		t.Fatalf("空批次不该拦任何组合")
	}
}

// TestFSABlocksFrequentSkeleton 3/10=0.3 > 0.15 ⇒ 拦；0/10 ⇒ 不拦；阈值 0（缺省）恒不拦。
// English: FSA blocks a skeleton used more than the threshold; disabled at 0.
func TestFSABlocksFrequentSkeleton(t *testing.T) {
	counts := map[string]int{comboFingerprint([]string{"A", "B"}): 3}
	if !FSABlocked([]string{"B", "A"}, counts, 10, 0.15) {
		t.Fatalf("3/10 应超过 0.15 阈值并被拦（指纹按集合，顺序无关）")
	}
	if FSABlocked([]string{"C", "D"}, counts, 10, 0.15) {
		t.Fatalf("0/10 不该被拦")
	}
	if FSABlocked([]string{"A", "B"}, counts, 10, 0) {
		t.Fatalf("阈值 0（缺省关）必须恒放行")
	}
	if FSABlocked([]string{"A", "B"}, counts, 0, 0.15) {
		t.Fatalf("空候选池不该把骨架判超限")
	}
}
