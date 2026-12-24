package n_shape

// derive_carrier.go —— N 形战法阈值的**只读导出**（§CLOUD-BOX-UNIFY ITEM-10，2026-12-10）。
//
// 为什么需要它：载体（QMT 内置策略 / 本地执行器）里的 `rules_nshape.py` 是这条战法的
// 执行腿，而载体只认烘进 `local_executor_params.json` 的数。值若由人在 py 里再写一遍，
// 就是本仓反复锤的"两本账"——改 Go 的阈值那天，盒子继续用旧值，且没有任何东西会响。
//
// 边界
//   本文件**一个数字都没有**，全部转调 knobs.go / scorer.go 里生产判定正在用的常量。
//   载体侧的键名一律 `n_shape_` 前缀，与本文件逐键同名（derive_carrier_params.py 只做恒等搬运）。
//   情绪相位（衰退/退潮/高潮）走这里导出而不是写进 py：产物跑在 GBK 终端上，中文字面量
//   会被静默换成 '?'，"衰退禁开仓"就永远不成立（本仓锤过的形状）。
//
// 为什么不在 internal/config/carrier_knobs.go 里加访问器（方案 §11.2 A 的原写法）：
//   `internal/strategies/n_shape` 已经 import `internal/config`（见 n_shape.go 的 cfg 字段），
//   config 反向 import 本包会构成**编译期循环依赖**。各战法包的既有做法就是本文件这种
//   "包内 derive_carrier.go 导出、derive_carrier_params 采集"（break_down / high_churn /
//   leader_decay / good_news_fade / double_bump / dragon / dragon_return 七家同形），
//   单点同源的实质（一枚数只有一个家）完全成立。
//
// English: read-only export of the N-shape thresholds. No numbers here — every value is the
// package constant the live scorer already uses, so the carrier's baked params have one owner.

import "quant-trading-v2/internal/config"

// DeriveCarrierThresholds 返回本战法的全部评分阈值（键名＝载体 params 键名）。
func DeriveCarrierThresholds() map[string]interface{} {
	nsc := config.DefaultStrategyConfig().NShape
	return map[string]interface{}{
		// 总分与四维满分、信号硬闸
		"n_shape_max_d1":      MaxD1,
		"n_shape_max_d2":      MaxD2,
		"n_shape_max_d3":      MaxD3,
		"n_shape_max_d4":      MaxD4,
		"n_shape_threshold":   Threshold,
		"n_shape_strong_min":  StrongMin,
		"n_shape_observe_min": ObserveMin,

		// D2 相对强度：集合竞价 / 量比 / 超额收益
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

		// 日内时间进度（D2b / D4b 共用）+ 20 日均量窗口
		"n_shape_session_open_hhmm": nsSessionOpenHHMM,
		"n_shape_session_minutes":   nsSessionMinutes,
		"n_shape_time_floor":        nsTimeFloorRatio,
		"n_shape_avg_vol_window":    nsAvgVolWindow,

		// D3 斐波那契回撤档位
		//
		// 为什么没有 PE 那几档：盒内没有 PE 读数（precalc 不烘），载体因此恒走
		// Go 自己的**无 PE 兜底**分支（斐波那契），PE 档位在盒上没有任何消费方。
		// 把它们烘进参数就是造"导出键没人读"的死键（本仓 `_clear` 三键的原形）。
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

		// 单位换算：Go 的 KLine 量是股、快照量是手，载体必须按同一口径换算
		// （左侧一突的两枚阈值只有 res.LeftSignal 读数消费，盒上不产信号，故不导出）
		"n_shape_shares_per_lot": nsSharesPerLot,

		// 时间优先级表（priorityOf）：窗口边界 + 衰减档位 + 情绪扣分
		"n_shape_priority": map[string]interface{}{
			"open_hhmm":     t915,
			"freeze_hhmm":   t920,
			"gold_end_hhmm": t1000,
			"am_end_hhmm":   t1130,
			"pm_start_hhmm": t1300,
			"close_hhmm":    t1500,
			"pre_score":     nsPrioPreAuctionScore,
			"gold_score":    nsPrioGoldScore,
			"base_score":    nsPrioBaseScore,
			"am_step":       nsPrioAMStep,
			"pm_step":       nsPrioPMStep,
			"block_minutes": nsPrioBlockMinutes,
			"am_base_hhmm":  nsPrioAMBaseHHMM,
			"pm_base_hhmm":  nsPrioPMBaseHHMM,
			"retreat_cut":   nsPrioRetreatCut,
			"retreat_floor": nsPrioRetreatFloor,
			"climax_cut":    nsPrioClimaxCut,
			"climax_floor":  nsPrioClimaxFloor,
			"strong_min":    StrongMin,
			"observe_min":   ObserveMin,
		},

		// 情绪相位字样（载体不许在 py 里写中文）
		"n_shape_emotion_tokens": map[string]interface{}{
			"block":   []string{nsPhaseRecession},
			"retreat": nsPhaseRetreat,
			"climax":  nsPhaseClimax,
		},

		// §FIVE-STRATEGIES 2026-12-16 新键（closed_bars_only 影子期默认 1，其余默认 0=关）
		"n_shape_closed_bars_only":  boolToInt(nsc.ClosedBarsOnlyEnabled()),
		"n_shape_morph_gate":        boolToInt(nsc.MorphologyGateEnabled),
		"n_shape_block_cold":        boolToInt(nsc.BlockSectorCold),
		"n_shape_cold_mult":         nsc.SectorColdMult,
		"n_shape_block_overdrawn":   boolToInt(nsc.BlockPreOverdrawn),
		"n_shape_overdrawn_pct":     nsc.PreOverdrawnPct * 100,
		"n_shape_overheat_max_pct":  nsc.OverheatMaxGainPct * 100,
		"n_shape_overheat_atr":      nsc.OverheatAtrMult,
		"n_shape_chase_max_pct":     nsc.ChaseMaxGapPct * 100,
		"n_shape_fail_days":         nsc.FailExitDays,
		"n_shape_fail_drawdown_pct": nsc.FailExitDrawdownPct * 100,
		"n_shape_min_amount":        nsc.MinAmount,

		// §NSHAPE-EVENT-QUANT 2026-12-24：D1 四态协议 / 校准 / 分钟 MACD / 最小一手 / 排名开关。
		// 默认全部 0/关闭（legacy 字节等价）；阈值与公式系数唯一真源在 knobs.go。
		"n_shape_d1_semantics":                nsc.D1Semantics,
		"n_shape_d1_zero_neutral":             boolToInt(nsc.D1ZeroNeutral),
		"n_shape_threshold_zero":              nsc.ThresholdZero,
		"n_shape_d1_calibration":              boolToInt(nsc.D1Calibration),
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
		// §NSHAPE-EVENT-QUANT P2-③ 2026-12-24：n_shape 拥挤度灰度参数（数值三键，默认全 0/关）。
		"n_shape_crowd_enabled":          nsCrowdEnabledDefault,
		"n_shape_crowd_max_order_amount": nsCrowdMaxOrderAmountDefault,
		"n_shape_crowd_daily_cap":        nsCrowdDailyCapDefault,
	}
}

// boolToInt 把开关导出成载体参数里的 0/1。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
