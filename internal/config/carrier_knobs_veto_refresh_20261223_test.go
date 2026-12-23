// carrier_knobs_veto_refresh_20261223_test.go — §STRATEGY-VETO-T / §SELL-PRICE-REFRESH 出厂值锁（2026-12-23）。
//
// 锁三枚旋钮的默认值：两项开关默认开（owner 2026-12-23 12:29 裁决），
// 现价偏离阈值默认 0.5（百分数）。阈值唯一真源在 carrier_knobs.go，访问器与常量一致。
package config

import (
	"math"
	"testing"
)

// TestCarrierTStrategyVetoKnobDefault 锁 t_strategy_veto_enabled 默认开。
func TestCarrierTStrategyVetoKnobDefault(t *testing.T) {
	if !CarrierTStrategyVetoEnabled() {
		t.Fatalf("CarrierTStrategyVetoEnabled() default must be true")
	}
}

// TestCarrierSellPriceRefreshKnobsDefault 锁卖出腿实时刷新开关默认开、偏离阈值默认 0.5。
func TestCarrierSellPriceRefreshKnobsDefault(t *testing.T) {
	if !CarrierSellPriceRefreshEnabled() {
		t.Fatalf("CarrierSellPriceRefreshEnabled() default must be true")
	}
	if math.Abs(CarrierSellPriceStaleDevPct()-0.5) > 1e-9 {
		t.Fatalf("CarrierSellPriceStaleDevPct() default = %v, want 0.5", CarrierSellPriceStaleDevPct())
	}
}
