package n_shape

// derive_carrier_test.go —— 导出阈值表与战法生产在用的常量同源（§CLOUD-BOX-UNIFY ITEM-10）。
//
// 判据取自导出表、期望值另取自常量定义：两边漂任何一边这里就红，不给"派生腿悄悄换数"留缝。
// 这条腿是载体（rules_nshape.py）能复刻云端决策的前提——载体只认烘参，烘参只认这张表。

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// nsFloat 从导出表取一枚数（JSON 形状里 int/float64 都算数）。
func nsFloat(t *testing.T, table map[string]interface{}, key string) float64 {
	t.Helper()
	raw, ok := table[key]
	if !ok {
		t.Fatalf("导出表缺键 %s", key)
	}
	switch v := raw.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	default:
		t.Fatalf("导出键 %s 类型不是数：%T", key, raw)
	}
	return 0
}

// TestNShapeDeriveCoreThresholds 七个核心阈值逐键锁死：满分、门槛、强/弱分档。
// 这七枚是"信号成不成立"的唯一判据，漂了就等于换了一条战法。
func TestNShapeDeriveCoreThresholds(t *testing.T) {
	table := DeriveCarrierThresholds()
	want := map[string]float64{
		"n_shape_max_d1":      MaxD1,
		"n_shape_max_d2":      MaxD2,
		"n_shape_max_d3":      MaxD3,
		"n_shape_max_d4":      MaxD4,
		"n_shape_threshold":   Threshold,
		"n_shape_strong_min":  float64(StrongMin),
		"n_shape_observe_min": float64(ObserveMin),
	}
	for key, expected := range want {
		if got := nsFloat(t, table, key); got != expected {
			t.Fatalf("%s 导出=%v 期望=%v（导出腿与常量漂移）", key, got, expected)
		}
	}
}

// TestNShapeDeriveDimensionBands 四维档位与时间进度逐键锁死。
// 这些数决定"同一只票在云端和盒上算出来的分是否一样"，比满分更容易被顺手改。
func TestNShapeDeriveDimensionBands(t *testing.T) {
	table := DeriveCarrierThresholds()
	want := map[string]float64{
		// D2 集合竞价 / 量比 / 超额
		"n_shape_auction_best_lo":    nsAuctionBestLo,
		"n_shape_auction_best_hi":    nsAuctionBestHi,
		"n_shape_auction_best_score": nsAuctionBestScore,
		"n_shape_auction_high_score": nsAuctionHighScore,
		"n_shape_auction_low_score":  nsAuctionLowScore,
		"n_shape_vol_lo":             nsVolLo,
		"n_shape_vol_hi":             nsVolHi,
		"n_shape_vol_cap":            nsVolCap,
		"n_shape_vol_lo_score":       nsVolLoScore,
		"n_shape_vol_hi_score":       nsVolHiScore,
		"n_shape_vol_over_score":     nsVolOverScore,
		"n_shape_excess_full_pct":    nsExcessFullPct,
		"n_shape_excess_max_score":   nsExcessMaxScore,
		// 时间进度 + 均量窗口
		"n_shape_session_open_hhmm": nsSessionOpenHHMM,
		"n_shape_session_minutes":   nsSessionMinutes,
		"n_shape_time_floor":        nsTimeFloorRatio,
		"n_shape_avg_vol_window":    nsAvgVolWindow,
		// D3 斐波那契（盒内无 PE，PE 档位刻意不导出）
		"n_shape_fib_best_lo":       nsFibBestLo,
		"n_shape_fib_best_hi":       nsFibBestHi,
		"n_shape_fib_shallow_lo":    nsFibShallowLo,
		"n_shape_fib_deep_hi":       nsFibDeepHi,
		"n_shape_fib_best_ratio":    nsFibBestRatio,
		"n_shape_fib_shallow_ratio": nsFibShallowRatio,
		"n_shape_fib_deep_ratio":    nsFibDeepRatio,
		// D4 资金确认
		"n_shape_macd_score":        nsMACDScore,
		"n_shape_vol_confirm_score": nsVolConfirmScore,
		"n_shape_vol_confirm_mult":  nsVolConfirmMult,
		// 单位换算
		"n_shape_shares_per_lot": nsSharesPerLot,
	}
	for key, expected := range want {
		if got := nsFloat(t, table, key); got != expected {
			t.Fatalf("%s 导出=%v 期望=%v（导出腿与常量漂移）", key, got, expected)
		}
	}
}

// TestNShapeDerivePriorityAndEmotion 时间优先级表与情绪字样。
//
// 优先级表是"10 点后还买不买"的唯一判据（strong_min 门槛）；情绪字样必须与
// emotionHardBlock 的键同源，否则"衰退禁开仓"在盒上永远不成立（GBK 会把中文字面量咬成 ?）。
func TestNShapeDerivePriorityAndEmotion(t *testing.T) {
	table := DeriveCarrierThresholds()
	prio, ok := table["n_shape_priority"].(map[string]interface{})
	if !ok {
		t.Fatalf("n_shape_priority 不是字典：%T", table["n_shape_priority"])
	}
	if got := nsFloat(t, prio, "strong_min"); got != float64(StrongMin) {
		t.Fatalf("优先级表 strong_min=%v 期望=%v", got, StrongMin)
	}
	if got := nsFloat(t, prio, "open_hhmm"); got != float64(t915) {
		t.Fatalf("优先级表 open_hhmm=%v 期望=%v", got, t915)
	}
	if got := nsFloat(t, prio, "close_hhmm"); got != float64(t1500) {
		t.Fatalf("优先级表 close_hhmm=%v 期望=%v", got, t1500)
	}
	if got := nsFloat(t, prio, "block_minutes"); got != nsPrioBlockMinutes {
		t.Fatalf("优先级表 block_minutes=%v 期望=%v", got, nsPrioBlockMinutes)
	}

	emo, ok := table["n_shape_emotion_tokens"].(map[string]interface{})
	if !ok {
		t.Fatalf("n_shape_emotion_tokens 不是字典：%T", table["n_shape_emotion_tokens"])
	}
	block, ok := emo["block"].([]string)
	if !ok || len(block) != 1 || block[0] != nsPhaseRecession {
		t.Fatalf("情绪硬闸字样=%v 期望=[%s]", emo["block"], nsPhaseRecession)
	}
	// 硬闸键必须真的在 emotionHardBlock 里，否则导出的词与判据不同源。
	if !emotionHardBlock[block[0]] {
		t.Fatalf("导出的硬闸字样 %q 不在 emotionHardBlock 里", block[0])
	}
	if emo["retreat"] != nsPhaseRetreat || emo["climax"] != nsPhaseClimax {
		t.Fatalf("情绪扣分字样=%v/%v", emo["retreat"], emo["climax"])
	}
}

// TestNShapeDeriveEventQuantNewKeys §NSHAPE-EVENT-QUANT（2026-12-24）新键逐键锁值与默认值：
// §NSHAPE-LIVE-D1（2026-12-26）起 D1 四态/条件阈值/盒端分钟 MACD/最小一手为 live，
// 其余（校准/横截面分位/拥挤度/提前观察/VWAP）保持 0/关闭；阈值来自 knobs.go。
func TestNShapeDeriveEventQuantNewKeys(t *testing.T) {
	table := DeriveCarrierThresholds()
	defaults := map[string]float64{
		"n_shape_d1_semantics":                nsD1SemanticsDefault,
		"n_shape_d1_zero_neutral":             nsD1ZeroNeutralDefault,
		"n_shape_threshold_zero":              nsThresholdZeroDefault,
		"n_shape_d1_calibration":              0,
		"n_shape_d1_calib_base":               nsD1CalibBase,
		"n_shape_d1_calib_slope":              nsD1CalibSlope,
		"n_shape_d4_macd_enabled":             nsD4MACDEnabledDefault,
		"n_shape_macd_fast":                   nsMACDFast,
		"n_shape_macd_slow":                   nsMACDSlow,
		"n_shape_macd_signal":                 nsMACDSignal,
		"n_shape_macd_window_bars":            nsMACDWindowBars,
		"n_shape_macd_min_bars":               nsMACDMinBars,
		"n_shape_macd_cache_ttl_sec":          nsMACDCacheTTLSec,
		"n_shape_macd_max_codes_per_round":    nsMACDMaxCodesPerRound,
		"n_shape_macd_fetch_count":            nsMACDFetchCount,
		"n_shape_macd_prev_day_seed":          nsMACDPrevDaySeed,
		"n_shape_macd_insufficient_ttl_sec":   nsMACDInsufficientTTLSec,
		"n_shape_min_one_lot":                 nsMinOneLotDefault,
		"n_shape_confirm_observe_early":       nsConfirmObserveEarlyDefault,
		"n_shape_rank_enabled":                nsRankEnabledDefault,
		"n_shape_rank_min_pct":                nsRankMinPctDefault,
		"n_shape_rank_min_candidates":         nsRankMinCandidates,
		"vwap_pullback_pct_n_shape":           nsVWAPPullbackPctNShapeDefault,
		"max_signal_vwap_premium_pct_n_shape": nsMaxSignalVWAPPremiumPctNShapeDefault,
		"n_shape_crowd_enabled":               nsCrowdEnabledDefault,
		"n_shape_crowd_max_order_amount":      nsCrowdMaxOrderAmountDefault,
		"n_shape_crowd_daily_cap":             nsCrowdDailyCapDefault,
	}
	for key, expected := range defaults {
		if got := nsFloat(t, table, key); got != expected {
			t.Fatalf("%s 导出=%v 期望=%v", key, got, expected)
		}
	}
	// 常量语义锚：公式系数与 MACD 窗口必须与方案同值，禁止悄悄改。
	if nsD1CalibBase != 0.2 || nsD1CalibSlope != 0.4 {
		t.Fatalf("D1 校准系数漂移: base=%v slope=%v", nsD1CalibBase, nsD1CalibSlope)
	}
	if nsMACDFast != 12 || nsMACDSlow != 26 || nsMACDSignal != 9 || nsMACDWindowBars != 48 || nsMACDMinBars != 34 {
		t.Fatalf("MACD 口径漂移: %d/%d/%d window=%d min=%d", nsMACDFast, nsMACDSlow, nsMACDSignal, nsMACDWindowBars, nsMACDMinBars)
	}
}

// TestNShapeDeriveLiveDefaults §NSHAPE-LIVE-D1（2026-12-26）：云端出厂配置与载体 knobs 常量
// 交叉锁定，防止只改一侧导致云端/盒端口径漂移；D1Calibration 与 D1Semantics 正交保持 false。
func TestNShapeDeriveLiveDefaults(t *testing.T) {
	nsc := config.DefaultStrategyConfig().NShape
	if nsc.D1Semantics != nsD1SemanticsDefault {
		t.Fatalf("D1Semantics config=%d knob=%d 不一致", nsc.D1Semantics, nsD1SemanticsDefault)
	}
	if nsc.D1Semantics != 1 {
		t.Fatalf("D1Semantics config=%d want=1", nsc.D1Semantics)
	}
	if nsc.D1ZeroNeutral != (nsD1ZeroNeutralDefault == 1) {
		t.Fatalf("D1ZeroNeutral config=%v knob=%d 不一致", nsc.D1ZeroNeutral, nsD1ZeroNeutralDefault)
	}
	if nsc.ThresholdZero != nsThresholdZeroDefault {
		t.Fatalf("ThresholdZero config=%v knob=%v 不一致", nsc.ThresholdZero, nsThresholdZeroDefault)
	}
	if nsc.ThresholdZero != 50.0 {
		t.Fatalf("ThresholdZero config=%v want=50", nsc.ThresholdZero)
	}
	if nsD4MACDEnabledDefault != 1 {
		t.Fatalf("nsD4MACDEnabledDefault=%d want=1", nsD4MACDEnabledDefault)
	}
	if nsMinOneLotDefault != 1 {
		t.Fatalf("nsMinOneLotDefault=%d want=1", nsMinOneLotDefault)
	}
	if nsc.D1Calibration {
		t.Fatalf("D1Calibration 必须保持 false（与 D1Semantics 正交）")
	}
}
