// internal/config/carrier_knobs_vwap_pullback_dynamic_20261221_test.go
// — §VWAP-PULLBACK-DYNAMIC 旋钮默认值与访问器锁（2026-12-21）。
//
// 锁三件事：
//  1. 14 个 vwap 常量（11 个 pullback + 3 个 sanity/unit）与 carrierSessionWindows 默认值；
//  2. 列表/二维数组访问器返回拷贝（改返回值不得污染真源）；
//  3. SplitSessionWindows(CarrierSessionWindows()) 产出 4 个桶边界。
//
// English: default-value and copy-semantics locks for the dynamic pullback knobs.
package config_test

import (
	"math"
	"reflect"
	"testing"

	cfg "quant-trading-v2/internal/config"
	"quant-trading-v2/internal/vwapcalib"
)

// TestCarrierVwapPullbackDynamicDefaults 校验 14 个常量与会话窗口真源。
func TestCarrierVwapPullbackDynamicDefaults(t *testing.T) {
	if !cfg.CarrierVwapPullbackDynamicEnabled() {
		t.Fatalf("vwap_pullback_dynamic_enabled default must be true")
	}
	floats := []struct {
		name string
		got  float64
		want float64
	}{
		{"vwap_pullback_fill_prob", cfg.CarrierVwapPullbackFillProb(), 0.65},
		{"vwap_pullback_pct_min", cfg.CarrierVwapPullbackPctMin(), 0.15},
		{"vwap_pullback_pct_max", cfg.CarrierVwapPullbackPctMax(), 3.0},
		{"vwap_sanity_lo", cfg.CarrierVwapSanityLo(), 0.5},
		{"vwap_sanity_hi", cfg.CarrierVwapSanityHi(), 2.0},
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
		{"vwap_pullback_calib_days", cfg.CarrierVwapPullbackCalibDays(), 20},
		{"vwap_pullback_min_samples", cfg.CarrierVwapPullbackMinSamples(), 30},
		{"vwap_pullback_min_bars_per_day", cfg.CarrierVwapPullbackMinBarsPerDay(), 30},
		{"vwap_pullback_regime_ma_window", cfg.CarrierVwapPullbackRegimeMaWindow(), 20},
		{"vwap_pullback_regime_slope_lookback", cfg.CarrierVwapPullbackRegimeSlopeLookback(), 5},
		{"vwap_pullback_scale_minutes", cfg.CarrierVwapPullbackScaleMinutes(), 5},
		{"vwap_pullback_forward_sec", cfg.CarrierVwapPullbackForwardSec(), 300},
	}
	for _, v := range ints {
		if v.got != v.want {
			t.Fatalf("%s default = %d, want %d", v.name, v.got, v.want)
		}
	}

	units := cfg.CarrierVwapUnitCandidates()
	if !reflect.DeepEqual(units, []int{100, 10000}) {
		t.Fatalf("vwap_unit_candidates default = %v, want [100 10000]", units)
	}
	units[0] = 7
	if again := cfg.CarrierVwapUnitCandidates(); !reflect.DeepEqual(again, []int{100, 10000}) {
		t.Fatalf("CarrierVwapUnitCandidates must return a copy, got %v", again)
	}

	windows := cfg.CarrierSessionWindows()
	wantWindows := [][]string{{"09:30", "11:30"}, {"13:00", "14:52"}}
	if !reflect.DeepEqual(windows, wantWindows) {
		t.Fatalf("session_windows default = %v, want %v", windows, wantWindows)
	}
	windows[0][0] = "00:00"
	if again := cfg.CarrierSessionWindows(); !reflect.DeepEqual(again, wantWindows) {
		t.Fatalf("CarrierSessionWindows must deep-copy, got %v", again)
	}

	edges := vwapcalib.SplitSessionWindows(cfg.CarrierSessionWindows())
	wantEdges := [][2]string{{"09:30", "10:30"}, {"10:30", "11:30"}, {"13:00", "13:56"}, {"13:56", "14:52"}}
	if !reflect.DeepEqual(edges, wantEdges) {
		t.Fatalf("derived bucket edges = %v, want %v", edges, wantEdges)
	}
}
