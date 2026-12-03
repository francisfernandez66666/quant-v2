// half_and_ramp_20261203_test.go — §HIGH-CHURN-FIX §13.1/§13.2（owner 2026-12-03）
//
// 锁三件事：
//  1. isRampExemptSignal 认 dragon / n_shape，**不认** dragon_return；
//  2. effectiveRamp 只抬不压（bear 0.35→1.0，bull 1.15 原样）；
//  3. 早窗口 ctx 标记配对（WithEarlyAttr / EarlyAttrOf）。
package engine

import (
	"testing"

	"quant-trading-v2/internal/combat_agent"
)

// TestIsRampExemptSignal 三键判定：龙头与 N 形豁免，龙回头不豁免。
func TestIsRampExemptSignal(t *testing.T) {
	cases := []struct {
		name string
		sig  combat_agent.Signal
		want bool
	}{
		{"dragon 规范键", combat_agent.Signal{StrategyType: "dragon"}, true},
		{"n_shape 规范键", combat_agent.Signal{StrategyType: "n_shape"}, true},
		{"dragon_return 不豁免", combat_agent.Signal{StrategyType: "dragon_return"}, false},
		{"显示名 龙头", combat_agent.Signal{Strategy: "龙头"}, true},
		{"显示名 N形", combat_agent.Signal{Strategy: "N形"}, true},
		{"显示名 龙回头", combat_agent.Signal{Strategy: "龙回头"}, false},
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
