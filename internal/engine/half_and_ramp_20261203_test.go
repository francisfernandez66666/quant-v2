// half_and_ramp_20261203_test.go — §HIGH-CHURN-FIX §13.1/§13.2（owner 2026-12-03）
//
// 锁三件事：
//  1. isRampExemptSignal 只认龙头 / N 形 / 双凸三类形态战法（§1.5 2026-12-24 恢复双凸；龙回头/动量不豁免）；
//  2. effectiveRamp 只抬不压（bear 0.35→1.0，bull 1.15 原样）；
//  3. dynBudgetCtx.Intent 的值语义（空=按 new，赋值只影响本函数）。
//
// §13.1 半仓行为腿不在本文件：Go 侧半仓有两处，纸面在 `internal/paper`
// （`half_trim_20261203_test.go` 覆盖"按可卖量取半 / 补一手 / 可卖 0 落 rejected"），
// 实盘 trim 是 `autoExecuteRealSellsRound` 的内联段（要造柜台+账本+纪律状态机，属集成级），
// 由门禁 §298 ⑭ 的静态锁（三源取最小 + 负锁旧写法）兜住。
package engine

import (
	"testing"

	"quant-trading-v2/internal/combat_agent"
)

// TestIsRampExemptSignal 只认龙头 / N 形 / 双凸三类形态战法豁免分时 ramp；龙回头/动量/普通战法不豁免。
func TestIsRampExemptSignal(t *testing.T) {
	cases := []struct {
		name string
		sig  combat_agent.Signal
		want bool
	}{
		{"dragon 规范键", combat_agent.Signal{StrategyType: "dragon"}, true},
		{"n_shape 规范键", combat_agent.Signal{StrategyType: "n_shape"}, true},
		// 2026-12-24 A 档恢复：double_bump 与 dragon/n_shape 同等，规范键与中文显示名都必须命中。
		{"double_bump 规范键", combat_agent.Signal{StrategyType: "double_bump"}, true},
		{"dragon_return 不豁免（2026-12-16 §1.5 收窄）", combat_agent.Signal{StrategyType: "dragon_return"}, false},
		{"momentum 不豁免（代码本无特权，补负锁）", combat_agent.Signal{StrategyType: "momentum"}, false},
		{"显示名 龙头", combat_agent.Signal{Strategy: "龙头"}, true},
		{"显示名 N形", combat_agent.Signal{Strategy: "N形"}, true},
		{"显示名 双凸", combat_agent.Signal{Strategy: "双凸"}, true},
		{"显示名 双响炮", combat_agent.Signal{Strategy: "双响炮"}, true},
		// 显示名兜底分支单测：StrategyType 非规范时 StrategyKeyOf 不返回规范键，
		// 只有 isRampExemptSignal 的 NormalizeStrategyName 兜底分支能命中。
		{"double_bump 显示名兜底", combat_agent.Signal{StrategyType: "custom_alias", Strategy: "双凸"}, true},
		{"显示名 龙回头", combat_agent.Signal{Strategy: "龙回头"}, false},
		{"显示名 动量", combat_agent.Signal{Strategy: "动量"}, false},
		{"因子战法不豁免", combat_agent.Signal{StrategyType: "fac_1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRampExemptSignal(tc.sig); got != tc.want {
				t.Fatalf("isRampExemptSignal(%+v)=%v want %v", tc.sig, got, tc.want)
			}
		})
	}
}

// TestEffectiveRamp 只抬不压：bear 档抬到 1.0，bull 档与中性档原样。
func TestEffectiveRamp(t *testing.T) {
	cases := []struct {
		base   float64
		exempt bool
		want   float64
	}{
		{0.35, true, 1.0},   // bear 早盘被豁免
		{0.50, true, 1.0},   // bear 中段被豁免
		{1.15, true, 1.15},  // bull 不被压回 1.0（否则牛市少买 13%）
		{1.0, true, 1.0},    // 中性原样
		{0.35, false, 0.35}, // 不豁免原样
		{1.15, false, 1.15}, // 不豁免原样
	}
	for _, tc := range cases {
		if got := effectiveRamp(tc.base, tc.exempt); got != tc.want {
			t.Fatalf("effectiveRamp(%v,%v)=%v want %v", tc.base, tc.exempt, got, tc.want)
		}
	}
}

// TestDynBudgetCtxIntentCarries 值参数语义：设 Intent 后 timeRamp 不被改写，
// 且 Intent 为空时视同 new（不豁免）。
func TestDynBudgetCtxIntentCarries(t *testing.T) {
	ctx := dynBudgetCtx{TimeRamp: 0.35}
	if ctx.Intent != "" {
		t.Fatal("零值 Intent 应为空（等同 new）")
	}
	ctx.Intent = "add"
	if ctx.Intent != "add" {
		t.Fatal("Intent 赋值未生效")
	}
	if got := ctx.timeRamp(); got != 0.35 {
		t.Fatalf("timeRamp 不应被 Intent 改写, got %v", got)
	}
}
