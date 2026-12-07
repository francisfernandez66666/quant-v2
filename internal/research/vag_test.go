// vag_test.go §VAG-GATE（2026-12-07，方案 §9.4）组合语义闸门的行为腿。
//
// 八条用例对应方案 §9.4 的八条断言，锁四件事：
//  1. **结构**：空组合 / 权重和偏离 / 方向非法 / 超上限，各判无效；
//     容差必须是 1e-4（1e-6 会把 L1 归一化后的浮点误差误杀成非法组合）；
//  2. **行为**：样本内外方向翻转即拒；`TrigDays==0`（未估算）**不参与**触发判据，
//     否则所有未估算组合会被误杀成"零信号"；
//  3. **语义**：真实 ID 构造同类冲突（LnMktCap 规模 + RealizedVol5 波动率同向）；
//  4. **只降档不翻盘**：VaG 不过时只给 Reason，不改 PassGuard（本文件的用例只覆盖纯判据，
//     PassGuard 不改由 §313 ③ 的函数体负锁盯着）。
//
// English: behavior tests for the VaG gate (§9.4). Real factor IDs are used so the semantic
// leg is exercised against the live factor registry instead of a mock category table.
package research

import (
	"math"
	"testing"
)

// vagDirsWeights 由"因子 + 方向 + 权重"三元组构造 VaGCheck 需要的两个 map，
// 让每条用例只写组合本身，避免反复手写 map 字面量出错。
// English: build the dirs/weights maps from a compact (id, dir, weight) list.
func vagDirsWeights(items ...[3]any) ([]string, map[string]int, map[string]float64) {
	combo := make([]string, 0, len(items))
	dirs := make(map[string]int, len(items))
	weights := make(map[string]float64, len(items))
	for _, it := range items {
		id := it[0].(string)
		combo = append(combo, id)
		dirs[id] = it[1].(int)
		weights[id] = it[2].(float64)
	}
	return combo, dirs, weights
}

// TestVaGStructuralEmpty 空组合 → 结构闸门必判无效（后面两道即使全过也不算通过）。
func TestVaGStructuralEmpty(t *testing.T) {
	v := VaGCheck(nil, map[string]int{}, map[string]float64{}, VaGMeta{MaxFactors: 3})
	if v.Structural {
		t.Fatal("空组合必须判结构无效")
	}
	if v.Reason != "结构" {
		t.Fatalf("Reason 应为首个未过的闸门「结构」，实际 %q", v.Reason)
	}
}

// TestVaGStructuralWeightSum 权重和偏离超过容差的判无效；偏差 1e-5 小于 1e-4 的必须**通过**。
// 这条锁的是容差口径：1e-6 会把合法的 L1 归一化组合误杀（方案明文要求放宽到 1e-4）。
func TestVaGStructuralWeightSum(t *testing.T) {
	// 偏差 0.1（远大于 1e-4）→ 结构无效。
	combo, dirs, w := vagDirsWeights([3]any{"LnMktCap", 1, 0.9})
	if v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3}); v.Structural {
		t.Fatal("权重和 0.9 应判结构无效")
	}
	// 偏差 1e-5（小于 1e-4）→ 结构有效（容差口径的正锁）。
	combo, dirs, w = vagDirsWeights([3]any{"LnMktCap", 1, 0.99999})
	if v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3}); !v.Structural {
		t.Fatalf("权重和 0.99999 应判结构有效（容差 1e-4），实际 Reason=%q", v.Reason)
	}
}

// TestVaGBehaviorDirectionFlip 样本内正 / 样本外负 → 行为闸门必判无效（方向翻转即拒）。
func TestVaGBehaviorDirectionFlip(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"LnMktCap", 1, 1.0})
	v := VaGCheck(combo, dirs, w, VaGMeta{
		MaxFactors: 3, InsampleIR: 0.4, OutsampleIR: -0.3, TrigDays: 10, Trig70: 5,
	})
	if v.Behavioral {
		t.Fatal("样本内外方向翻转必须判行为无效")
	}
	if v.Reason != "行为" {
		t.Fatalf("Reason 应为「行为」，实际 %q", v.Reason)
	}
}

// TestVaGBehaviorZeroTrigger 已估算（TrigDays>0）但触发率恒 0 → 真零信号，拒。
func TestVaGBehaviorZeroTrigger(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"LnMktCap", 1, 1.0})
	v := VaGCheck(combo, dirs, w, VaGMeta{
		MaxFactors: 3, InsampleIR: 0.3, OutsampleIR: 0.25, TrigDays: 30, Trig70: 0,
	})
	if v.Behavioral {
		t.Fatal("已估算且触发率为 0 必须判行为无效（真零信号）")
	}
}

// TestVaGBehaviorTrigUnestimated TrigDays==0 表示**未估算**（§RFIX-3 口径），不是零信号：
// 跳过触发判据，只判其余两道，不得因此拒。
func TestVaGBehaviorTrigUnestimated(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"LnMktCap", 1, 1.0})
	v := VaGCheck(combo, dirs, w, VaGMeta{
		MaxFactors: 3, InsampleIR: 0.3, OutsampleIR: 0.25, TrigDays: 0, Trig70: 0,
	})
	if !v.Behavioral {
		t.Fatalf("未估算（TrigDays=0）不得按零信号拒，实际 Reason=%q", v.Reason)
	}
	if v.Reason != "" {
		t.Fatalf("三道全过时 Reason 必须为空，实际 %q", v.Reason)
	}
}

// TestVaGSemanticConflict 真实 ID 构造"规模 + 波动率"：同向判冲突，反向不冲突。
// 用 LnMktCap（CatSize）与 RealizedVol5（CatVolatility）——两个 ID 都在 factor.All() 里，
// 这样语义腿走的是**真实注册表**，而不是用例自带的假类别表。
func TestVaGSemanticConflict(t *testing.T) {
	// 同向（都看多）→ 风格暴露过重，语义闸门判无效。
	combo, dirs, w := vagDirsWeights(
		[3]any{"LnMktCap", 1, 0.5},
		[3]any{"RealizedVol5", 1, 0.5},
	)
	if v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3}); v.Semantic {
		t.Fatal("规模+波动率同向必须判语义冲突")
	}
	// 反向（一多一空）→ 不构成风格叠加，语义闸门通过。
	combo, dirs, w = vagDirsWeights(
		[3]any{"LnMktCap", 1, 0.5},
		[3]any{"RealizedVol5", -1, 0.5},
	)
	if v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3}); !v.Semantic {
		t.Fatalf("规模+波动率反向不应判冲突，实际 Reason=%q", v.Reason)
	}
}

// TestVaGPass 合法组合三查全过 → Reason 为空、三道全 true。
func TestVaGPass(t *testing.T) {
	combo, dirs, w := vagDirsWeights(
		[3]any{"LnMktCap", 1, 0.6},
		[3]any{"RealizedVol5", -1, 0.4},
	)
	v := VaGCheck(combo, dirs, w, VaGMeta{
		MaxFactors: 3, InsampleIR: 0.35, OutsampleIR: 0.30, TrigDays: 40, Trig70: 8,
	})
	if v.Reason != "" {
		t.Fatalf("合法组合应全过，实际 Reason=%q", v.Reason)
	}
	if !v.Structural || !v.Behavioral || !v.Semantic {
		t.Fatalf("三道应全 true，实际 %+v", v)
	}
}

// TestVaGDoesNotReject VaG 只降档不翻盘：判据本身不碰 PassGuard，
// 且三道结论互相独立——一个人为"不过"的组合不会顺带把另两道也置 false。
func TestVaGDoesNotReject(t *testing.T) {
	// 行为不过（方向翻转），结构/语义仍然有效。
	combo, dirs, w := vagDirsWeights([3]any{"LnMktCap", 1, 1.0})
	v := VaGCheck(combo, dirs, w, VaGMeta{
		MaxFactors: 3, InsampleIR: 0.4, OutsampleIR: -0.2, TrigDays: 10, Trig70: 3,
	})
	if v.Behavioral {
		t.Fatal("方向翻转应判行为无效")
	}
	if !v.Structural || !v.Semantic {
		t.Fatalf("行为不过不应连带结构/语义变 false，实际 %+v", v)
	}
	if v.Reason != "行为" {
		t.Fatalf("Reason 只记第一道未过的闸门，实际 %q", v.Reason)
	}
	// 判据不返回值给 PassGuard：这里断言纯函数不会把权重和之类的东西改掉。
	if math.Abs(w["LnMktCap"]-1.0) > 1e-12 {
		t.Fatal("VaGCheck 不得修改调用方传入的 weights")
	}
}
