// cmd/derive_carrier_params/main_test.go — 派生层旋钮同源锁（2026-12-17 §STOP-LOSS-RISK-ADAPTIVE）。
//
// 锁的是：collectCarrierShape 打出的 14 枚键必须齐全，且每个值与 internal/config
// 访问器同源（不是第二本账）。本文件不写任何阈值字面量：比较对象是访问器。
//
// English: derives 14 adaptive stop-loss knobs and asserts they mirror the config accessors.
package main

import (
	"math"
	"reflect"
	"testing"

	cfg "quant-trading-v2/internal/config"
	"quant-trading-v2/internal/vwapcalib"
)

// TestDeriveStopLossKnobs 校验 collectCarrierShape 包含 14 枚止损自适应键且同源。
func TestDeriveStopLossKnobs(t *testing.T) {
	c := newCollector()
	collectCarrierShape(c)

	// 预期键值表：逐项对照 Go 真源访问器，确保派生输出不漏键、不改默认值。
	checks := map[string]interface{}{
		"stop_loss_adaptive_enabled":    cfg.CarrierStopLossAdaptiveEnabled(),
		"stop_loss_adaptive_atr_mult":   cfg.CarrierStopLossAdaptiveAtrMult(),
		"stop_loss_adaptive_atr_bars":   cfg.CarrierStopLossAdaptiveAtrBars(),
		"stop_loss_adaptive_cap_pp":     cfg.CarrierStopLossAdaptiveCapPP(),
		"stop_loss_stress_min_signals":  cfg.CarrierStopLossStressMinSignals(),
		"stop_loss_stress_vol_ratio":    cfg.CarrierStopLossStressVolRatio(),
		"stop_loss_stress_day_pct":      cfg.CarrierStopLossStressDayPct(),
		"stop_loss_stress_flow_pct":     cfg.CarrierStopLossStressFlowPct(),
		"stop_loss_stress_vwap_pct":     cfg.CarrierStopLossStressVwapPct(),
		"stop_loss_probe_guard_enabled": cfg.CarrierStopLossProbeGuardEnabled(),
		"stop_loss_probe_rebound_pct":   cfg.CarrierStopLossProbeReboundPct(),
		"stop_loss_probe_open_windows":  cfg.CarrierStopLossProbeOpenWindows(),
		"stop_loss_probe_open_extra_pp": cfg.CarrierStopLossProbeOpenExtraPP(),
		"stop_loss_rebuy_block":         cfg.CarrierStopLossRebuyBlock(),
	}
	for key, want := range checks {
		got, ok := c.params[key]
		if !ok {
			t.Fatalf("collectCarrierShape missing key %q", key)
		}
		if key == "stop_loss_probe_open_windows" {
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s = %v, want %v", key, got, want)
			}
			continue
		}
		switch w := want.(type) {
		case float64:
			g, ok := got.(float64)
			if !ok || math.Abs(g-w) > 1e-9 {
				t.Fatalf("%s = %v (%T), want %v", key, got, got, want)
			}
		default:
			if got != want {
				t.Fatalf("%s = %v (%T), want %v (%T)", key, got, got, want, want)
			}
		}
	}
	// §359 浮盈保护 4 枚 + 收盘预算 1 枚也必须在同一张表里（where 与 defaults 同源）。
	checks359 := map[string]interface{}{
		"tp_profit_protect_enabled":      cfg.CarrierTPProfitProtectEnabled(),
		"tp_profit_giveback_frac_pct":    cfg.CarrierTPProfitGivebackFracPct(),
		"tp_profit_giveback_cap_pp":      cfg.CarrierTPProfitGivebackCapPP(),
		"tp_profit_lock_pp":              cfg.CarrierTPProfitLockPP(),
		"sell_confirm_close_reserve_min": cfg.CarrierSellConfirmCloseReserveMin(),
	}
	for key, want := range checks359 {
		got, ok := c.params[key]
		if !ok {
			t.Fatalf("collectCarrierShape missing key %q", key)
		}
		if wantBool, isBool := want.(bool); isBool {
			if got != wantBool {
				t.Fatalf("%s = %v, want %v", key, got, want)
			}
			continue
		}
		g, ok := got.(float64)
		w := want.(float64)
		if !ok || math.Abs(g-w) > 1e-9 {
			t.Fatalf("%s = %v (%T), want %v", key, got, got, want)
		}
	}
}

// TestDeriveVwapPullbackDynamicKnobs 校验 §VWAP-PULLBACK-DYNAMIC 的 16 条映射齐全且同源。
func TestDeriveVwapPullbackDynamicKnobs(t *testing.T) {
	c := newCollector()
	collectQMT(c)
	checks := map[string]interface{}{
		"vwap_pullback_dynamic_enabled":       cfg.CarrierVwapPullbackDynamicEnabled(),
		"vwap_pullback_fill_prob":             cfg.CarrierVwapPullbackFillProb(),
		"vwap_pullback_calib_days":            cfg.CarrierVwapPullbackCalibDays(),
		"vwap_pullback_min_samples":           cfg.CarrierVwapPullbackMinSamples(),
		"vwap_pullback_min_bars_per_day":      cfg.CarrierVwapPullbackMinBarsPerDay(),
		"vwap_pullback_pct_min":               cfg.CarrierVwapPullbackPctMin(),
		"vwap_pullback_pct_max":               cfg.CarrierVwapPullbackPctMax(),
		"vwap_pullback_regime_ma_window":      cfg.CarrierVwapPullbackRegimeMaWindow(),
		"vwap_pullback_regime_slope_lookback": cfg.CarrierVwapPullbackRegimeSlopeLookback(),
		"vwap_pullback_scale_minutes":         cfg.CarrierVwapPullbackScaleMinutes(),
		"vwap_pullback_forward_sec":           cfg.CarrierVwapPullbackForwardSec(),
		"vwap_sanity_lo":                      cfg.CarrierVwapSanityLo(),
		"vwap_sanity_hi":                      cfg.CarrierVwapSanityHi(),
		"vwap_unit_candidates":                cfg.CarrierVwapUnitCandidates(),
		"session_windows":                     cfg.CarrierSessionWindows(),
		"vwap_pullback_bucket_edges":          vwapcalib.SplitSessionWindows(cfg.CarrierSessionWindows()),
	}
	for key, want := range checks {
		got, ok := c.params[key]
		if !ok {
			t.Fatalf("collectQMT missing key %q", key)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %v (%T), want %v (%T)", key, got, got, want, want)
		}
	}
	// 原文默认值锁（防止访问器与派生层一起漂移）。
	params := c.params
	if params["vwap_pullback_dynamic_enabled"] != true ||
		params["vwap_pullback_fill_prob"] != 0.65 ||
		params["vwap_pullback_forward_sec"] != 300 ||
		!reflect.DeepEqual(params["vwap_pullback_bucket_edges"],
			[][2]string{{"09:30", "10:30"}, {"10:30", "11:30"}, {"13:00", "13:56"}, {"13:56", "14:52"}}) {
		t.Fatalf("unexpected vwap pullback defaults: %v", params)
	}
}
