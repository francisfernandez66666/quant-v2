// internal/config/carrier_knobs_stop_loss_20261217_test.go — §STOP-LOSS-RISK-ADAPTIVE 旋钮默认值与访问器锁（2026-12-17）。
//
// 锁四件事：
//  1. 14 枚止损自适应旋钮的出厂默认值与访问器一致（开关默认开，缺省值即新规）；
//  2. 列表访问器返回深拷贝（调用方改坏返回值不得污染真源）；
//  3. 旧 -7%/-4% 两枚比率不在本批改动范围；
//  4. 中文注释：规则层 Python 侧只消费派生结果，这里守的是唯一真源。
//
// English: default-value and accessor locks for the adaptive stop-loss knobs.
package config_test

import (
	"math"
	"testing"

	cfg "quant-trading-v2/internal/config"
)

// TestStopLossKnobsDefaultsAndAccessors 校验 14 枚旋钮默认值与访问器。
func TestStopLossKnobsDefaultsAndAccessors(t *testing.T) {
	if !cfg.CarrierStopLossAdaptiveEnabled() {
		t.Fatalf("stop_loss_adaptive_enabled default must be true")
	}
	if !cfg.CarrierStopLossProbeGuardEnabled() {
		t.Fatalf("stop_loss_probe_guard_enabled default must be true")
	}
	if !cfg.CarrierStopLossRebuyBlock() {
		t.Fatalf("stop_loss_rebuy_block default must be true")
	}
	floats := []struct {
		name string
		got  float64
		want float64
	}{
		{"stop_loss_adaptive_atr_mult", cfg.CarrierStopLossAdaptiveAtrMult(), 0.5},
		{"stop_loss_adaptive_cap_pp", cfg.CarrierStopLossAdaptiveCapPP(), 1.5},
		{"stop_loss_stress_vol_ratio", cfg.CarrierStopLossStressVolRatio(), 2.0},
		{"stop_loss_stress_day_pct", cfg.CarrierStopLossStressDayPct(), -1.0},
		{"stop_loss_stress_flow_pct", cfg.CarrierStopLossStressFlowPct(), -1.0},
		{"stop_loss_stress_vwap_pct", cfg.CarrierStopLossStressVwapPct(), -1.0},
		{"stop_loss_probe_rebound_pct", cfg.CarrierStopLossProbeReboundPct(), 1.0},
		{"stop_loss_probe_open_extra_pp", cfg.CarrierStopLossProbeOpenExtraPP(), 1.0},
	}
	for _, f := range floats {
		if math.Abs(f.got-f.want) > 1e-9 {
			t.Fatalf("%s default = %v, want %v", f.name, f.got, f.want)
		}
	}
	ints := []struct {
		name string
		got  int
		want int
	}{
		{"stop_loss_adaptive_atr_bars", cfg.CarrierStopLossAdaptiveAtrBars(), 5},
		{"stop_loss_stress_min_signals", cfg.CarrierStopLossStressMinSignals(), 2},
	}
	for _, v := range ints {
		if v.got != v.want {
			t.Fatalf("%s default = %d, want %d", v.name, v.got, v.want)
		}
	}

	windows := cfg.CarrierStopLossProbeOpenWindows()
	if len(windows) != 1 || len(windows[0]) != 2 ||
		windows[0][0] != "09:30" || windows[0][1] != "09:45" {
		t.Fatalf("stop_loss_probe_open_windows default = %v, want [[09:30 09:45]]", windows)
	}
	// 深拷贝：改返回值不得影响下一次读取。
	windows[0][0] = "00:00"
	again := cfg.CarrierStopLossProbeOpenWindows()
	if again[0][0] != "09:30" {
		t.Fatalf("probe windows must be returned by copy, got %v", again)
	}

	// 旧止损/减仓线比例保持不变（-7% / -4%）。
	if math.Abs(cfg.CarrierStopLossRatio()-0.93) > 1e-9 {
		t.Fatalf("CarrierStopLossRatio = %v, want 0.93", cfg.CarrierStopLossRatio())
	}
	if math.Abs(cfg.CarrierReduceRatio()-0.96) > 1e-9 {
		t.Fatalf("CarrierReduceRatio = %v, want 0.96", cfg.CarrierReduceRatio())
	}
}
