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

// TestDeriveTStrategyVetoKnob 校验 collectTConfig 派生 t_strategy_veto_enabled 且与访问器同源。
func TestDeriveTStrategyVetoKnob(t *testing.T) {
	c := newCollector()
	collectTConfig(c)
	got, ok := c.params["t_strategy_veto_enabled"]
	if !ok {
		t.Fatalf("collectTConfig missing key t_strategy_veto_enabled")
	}
	want := cfg.CarrierTStrategyVetoEnabled()
	if got != want {
		t.Fatalf("t_strategy_veto_enabled = %v (%T), want %v", got, got, want)
	}
	if got != true {
		t.Fatalf("t_strategy_veto_enabled default = %v, want true", got)
	}
}

// TestDeriveSellPriceRefreshKnobs 校验 collectQMT 派生卖出腿实时刷新两枚旋钮且与访问器同源。
func TestDeriveSellPriceRefreshKnobs(t *testing.T) {
	c := newCollector()
	collectQMT(c)
	gotEnabled, ok := c.params["sell_price_refresh_enabled"]
	if !ok {
		t.Fatalf("collectQMT missing key sell_price_refresh_enabled")
	}
	wantEnabled := cfg.CarrierSellPriceRefreshEnabled()
	if gotEnabled != wantEnabled || gotEnabled != true {
		t.Fatalf("sell_price_refresh_enabled = %v (%T), want %v (true)", gotEnabled, gotEnabled, wantEnabled)
	}
	gotDev, ok := c.params["sell_price_stale_dev_pct"]
	if !ok {
		t.Fatalf("collectQMT missing key sell_price_stale_dev_pct")
	}
	g, ok := gotDev.(float64)
	wantDev := cfg.CarrierSellPriceStaleDevPct()
	if !ok || math.Abs(g-wantDev) > 1e-9 {
		t.Fatalf("sell_price_stale_dev_pct = %v (%T), want %v", gotDev, gotDev, wantDev)
	}
}

// TestDeriveNShapeEventQuantKeys §NSHAPE-EVENT-QUANT（2026-12-24）+ §NSHAPE-LIVE-D1（2026-12-26）：
// collectNShape 必须包含新增 D1 四态/校准/分钟 MACD/最小一手/排名/VWAP 覆盖键；
// 5 键 live（四态/中性态阈值/D4 MACD/最小一手），其余保持关（0/哨兵值）。
func TestDeriveNShapeEventQuantKeys(t *testing.T) {
	c := newCollector()
	collectNShape(c)
	liveDefaults := map[string]float64{
		"n_shape_d1_semantics":    1,
		"n_shape_d1_zero_neutral": 1,
		"n_shape_threshold_zero":  50,
		"n_shape_d4_macd_enabled": 1,
		"n_shape_min_one_lot":     1,
	}
	offDefaults := map[string]float64{
		"n_shape_d1_calibration":              0,
		"n_shape_confirm_observe_early":       0,
		"n_shape_rank_enabled":                0,
		"n_shape_rank_min_pct":                0,
		"vwap_pullback_pct_n_shape":           0,
		"max_signal_vwap_premium_pct_n_shape": -1,
		"n_shape_crowd_enabled":               0,
		"n_shape_crowd_max_order_amount":      0,
		"n_shape_crowd_daily_cap":             0,
	}
	for key, want := range offDefaults {
		raw, ok := c.params[key]
		if !ok {
			t.Fatalf("collectNShape missing key %q", key)
		}
		got, ok := raw.(float64)
		if !ok {
			if iv, isInt := raw.(int); isInt {
				got = float64(iv)
			} else {
				t.Fatalf("%s 类型非数值: %T", key, raw)
			}
		}
		if got != want {
			t.Fatalf("%s = %v, want %v", key, got, want)
		}
	}
	for key, want := range liveDefaults {
		raw, ok := c.params[key]
		if !ok {
			t.Fatalf("collectNShape missing key %q", key)
		}
		var got float64
		switch v := raw.(type) {
		case float64:
			got = v
		case int:
			got = float64(v)
		default:
			t.Fatalf("%s 类型非数值: %T", key, raw)
		}
		if got != want {
			t.Fatalf("%s = %v, want %v", key, got, want)
		}
	}
	for key, want := range map[string]float64{
		"n_shape_macd_fast":                 12,
		"n_shape_macd_slow":                 26,
		"n_shape_macd_signal":               9,
		"n_shape_macd_window_bars":          48,
		"n_shape_macd_min_bars":             34,
		"n_shape_macd_cache_ttl_sec":        60,
		"n_shape_macd_max_codes_per_round":  8,
		"n_shape_macd_fetch_count":          480,
		"n_shape_macd_prev_day_seed":        1,
		"n_shape_macd_insufficient_ttl_sec": 30,
		"n_shape_rank_min_candidates":       5,
	} {
		raw, ok := c.params[key]
		if !ok {
			t.Fatalf("collectNShape missing key %q", key)
		}
		var got float64
		switch v := raw.(type) {
		case float64:
			got = v
		case int:
			got = float64(v)
		default:
			t.Fatalf("%s 类型非数值: %T", key, raw)
		}
		if got != want {
			t.Fatalf("%s = %v (%T), want %v", key, raw, raw, want)
		}
	}
	// P2-③ 列表键：默认空且类型为 [][]string；修改返回副本不得污染真源。
	rawList, ok := c.params["n_shape_crowd_block_windows"]
	if !ok {
		t.Fatal("collectNShape missing key n_shape_crowd_block_windows")
	}
	gotList, ok := rawList.([][]string)
	if !ok || !reflect.DeepEqual(gotList, cfg.CarrierNShapeCrowdBlockWindows()) {
		t.Fatalf("n_shape_crowd_block_windows = %v (%T), want %v", rawList, rawList, cfg.CarrierNShapeCrowdBlockWindows())
	}
	if len(gotList) != 0 || gotList == nil {
		t.Fatalf("n_shape_crowd_block_windows default 应为非 nil 空 [][]string: %v", gotList)
	}
	gotList = append(gotList, []string{"09:30", "10:00"})
	if again := cfg.CarrierNShapeCrowdBlockWindows(); len(again) != 0 {
		t.Fatalf("修改派生返回值污染了真源: %v", again)
	}
}

// TestDeriveMinuteMacdObserveKnobs §MINUTE-MACD-OBSERVE（2026-12-24）：collectMinuteMacdObserve
// 必须导出 13 枚键，值与 internal/config 访问器同源，两枚白名单为空 []string{}。
func TestDeriveMinuteMacdObserveKnobs(t *testing.T) {
	c := newCollector()
	collectMinuteMacdObserve(c)
	checks := map[string]interface{}{
		"minute_macd_observe_enabled":              cfg.CarrierMinuteMacdObserveEnabled(),
		"minute_macd_observe_kinds":                cfg.CarrierMinuteMacdObserveKinds(),
		"minute_macd_observe_consume_kinds":        cfg.CarrierMinuteMacdObserveConsumeKinds(),
		"minute_macd_observe_fast":                 cfg.CarrierMinuteMacdObserveFast(),
		"minute_macd_observe_slow":                 cfg.CarrierMinuteMacdObserveSlow(),
		"minute_macd_observe_signal":               cfg.CarrierMinuteMacdObserveSignal(),
		"minute_macd_observe_window_bars":          cfg.CarrierMinuteMacdObserveWindowBars(),
		"minute_macd_observe_min_bars":             cfg.CarrierMinuteMacdObserveMinBars(),
		"minute_macd_observe_cache_ttl_sec":        cfg.CarrierMinuteMacdObserveCacheTTLSec(),
		"minute_macd_observe_insufficient_ttl_sec": cfg.CarrierMinuteMacdObserveInsufficientTTLSec(),
		"minute_macd_observe_fetch_count":          cfg.CarrierMinuteMacdObserveFetchCount(),
		"minute_macd_observe_prev_day_seed":        cfg.CarrierMinuteMacdObservePrevDaySeed(),
		"minute_macd_observe_max_codes_per_round":  cfg.CarrierMinuteMacdObserveMaxCodesPerRound(),
	}
	for key, want := range checks {
		got, ok := c.params[key]
		if !ok {
			t.Fatalf("collectMinuteMacdObserve missing key %q", key)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %v (%T), want %v (%T)", key, got, got, want, want)
		}
	}
	// 白名单必须编码为 [] 而不是 null：非 nil 空 []string。
	for _, key := range []string{"minute_macd_observe_kinds", "minute_macd_observe_consume_kinds"} {
		list, ok := c.params[key].([]string)
		if !ok || list == nil || len(list) != 0 {
			t.Fatalf("%s 必须是空 []string，实得 %#v (%T)", key, c.params[key], c.params[key])
		}
	}
}

// TestDeriveMaxDrawdownPctTriState 默认仍 0.1；账号配置显式 0 经 MaxDrawdownPctOf 派生输出 0（关闭）。
func TestDeriveMaxDrawdownPctTriState(t *testing.T) {
	c := newCollector()
	collectSizing(c)
	got, ok := c.params["max_drawdown_pct"].(float64)
	if !ok || math.Abs(got-0.10) > 1e-12 {
		t.Fatalf("默认 max_drawdown_pct 应 0.10, got %v (%T)", c.params["max_drawdown_pct"], c.params["max_drawdown_pct"])
	}
	zero := 0.0
	sc := cfg.DefaultSizingConfig()
	sc.MaxDrawdownPct = &zero
	sc = sc.WithDefaults()
	c2 := newCollector()
	collectSizingWith(c2, sc)
	got2, ok := c2.params["max_drawdown_pct"].(float64)
	if !ok || got2 != 0 {
		t.Fatalf("显式 0 应派生输出 0, got %v (%T)", c2.params["max_drawdown_pct"], c2.params["max_drawdown_pct"])
	}
}
