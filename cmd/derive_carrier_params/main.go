package main

// cmd/derive_carrier_params —— 把 Go 侧的**出厂默认值**按载体参数名打出来。
//
// 为什么需要它（2026-11-04）
//   QMT 内置策略与本地执行器是两个独立进程，它们不认识 Go 的配置对象，只能靠
//   `qmt_gateway/local_executor_params.json` 里烘进去的数。以前那些数是**人手抄**的，
//   抄错一位（0.45 抄成 0.54）没有任何东西会响——而它改的是策略的含义，不是某个数字。
//   这条工具把"抄"从流程里拿掉：值只存在于 Go 的一处（结构体默认 + 访问器），
//   脚本按名字取，取不到就整批红。
//
// 边界（不许越过的两条）
//   1. 本文件**一个数字都不许出现**。任何看起来像阈值的字面量都意味着第二本账。
//      需要 Go 内部的常量时，调用那一侧已有的导出访问器；没有访问器的键一律走
//      `--report` 的"未映射"清单，等 owner 决定要不要在 Go 侧把它命名出来。
//   2. 只读。这里不写盘、不动配置、不接数据源；根对象一律是**出厂默认**
//      （DefaultSizingConfig / 空 TConfig / DefaultQMTConfig / paper.DefaultConfig），
//      即"一个从没被账号改过的号会得到什么"，不是现网值。
//
// 用法
//   go run ./cmd/derive_carrier_params                 # 全部键，JSON
//   go run ./cmd/derive_carrier_params --scale_floor   # 只打某几键
//   go run ./cmd/derive_carrier_params --provenance    # 键 → 真源文件（审计用）
//
// 输出契约：`{"params": {...}, "provenance": {key: "internal/config/config.go:DefaultSizingConfig"}}`。
// 任何一键取值 panic/失败 ⇒ 不打半成品，直接退出码 1 并把键名打到 stderr。
// English: prints the factory defaults of the Go decision layer under the carrier parameter names.
// This file must contain no numeric literal at all; values come only from Go accessors.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/engine"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategies/break_down"
	"quant-trading-v2/internal/strategies/double_bump"
	"quant-trading-v2/internal/strategies/dragon"
	"quant-trading-v2/internal/strategies/dragon_return"
	"quant-trading-v2/internal/strategies/factor"
	"quant-trading-v2/internal/strategies/good_news_fade"
	"quant-trading-v2/internal/strategies/high_churn"
	"quant-trading-v2/internal/strategies/leader_decay"
	nshape "quant-trading-v2/internal/strategies/n_shape"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/tcalib"
	"quant-trading-v2/internal/vwapcalib"
)

// collector 攒住"载体键 → 值 + 真源"。重复键直接判红：同一枚数由两处供给正是本仓反复锤过的双账形态。
// English: collects key -> value plus its source; a duplicate key is fatal (two suppliers, one number).
type collector struct {
	params map[string]interface{}
	prov   map[string]string
}

func newCollector() *collector {
	return &collector{params: map[string]interface{}{}, prov: map[string]string{}}
}

func (c *collector) put(key, source string, value interface{}) {
	if prev, dup := c.prov[key]; dup {
		fmt.Fprintf(os.Stderr, "DERIVE_DUPLICATE key=%s first=%s second=%s\n", key, prev, source)
		os.Exit(1)
	}
	c.params[key] = value
	c.prov[key] = source
}

func main() {
	only := map[string]bool{}
	wantProv := false
	for _, arg := range os.Args[1:] {
		if arg == "--provenance" {
			wantProv = true
			continue
		}
		only[arg] = true
	}

	c := newCollector()
	collectSizing(c)
	collectTConfig(c)
	collectQMT(c)
	collectEmotion(c)
	collectFlow(c)
	collectPaperCost(c)
	collectSignalctl(c)
	collectBoards(c)
	collectEngineTimings(c)
	collectBearTactics(c)
	collectNShape(c)
	collectScoreScale(c)
	collectFactorScoring(c)
	collectCarrierVocabulary(c)
	collectCarrierShape(c)
	collectMinuteMacdObserve(c)
	collectProtectiveWaterline(c)
	collectDailyBarsPump(c)
	collectExecWindow(c)
	collectFuyao(c)

	keys := make([]string, 0, len(c.params))
	for k := range c.params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// 输出先攒 params，再按 --provenance 决定是否带真源表：
	// 编码只在最后做一次，中途任何取值失败都已 exit，调用方因此永远拿不到半张表。
	out := map[string]interface{}{"params": map[string]interface{}{}}
	pj := out["params"].(map[string]interface{})
	for _, k := range keys {
		if len(only) > 0 && !only[k] {
			continue
		}
		pj[k] = c.params[k]
	}
	if wantProv {
		pv := map[string]string{}
		for k := range pj {
			pv[k] = c.prov[k]
		}
		out["provenance"] = pv
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "DERIVE_ENCODE_FAIL err=%v\n", err)
		os.Exit(1)
	}
}

// collectSizing 取动态仓位合成的出厂形状。
// 根对象是 `DefaultSizingConfig().WithDefaults()`——先出厂、再补默认映射，
// 与引擎装配 Regime 时走的是同一条链（config.WithDefaults 注释），所以这里不需要重写任何兜底。
func collectSizing(c *collector) {
	collectSizingWith(c, config.DefaultSizingConfig().WithDefaults())
}

// collectSizingWith 按给定 SizingConfig 派生（测试用账号配置验证三态；生产仍走出厂默认）。
func collectSizingWith(c *collector, sc config.SizingConfig) {
	const src = "internal/config/config.go:DefaultSizingConfig"
	c.put("sizing_enabled", src, sc.EnabledOn())
	c.put("sizing_shadow", src, sc.ShadowOn())
	c.put("budget_mode", src, sc.BudgetModeOf())
	c.put("sizing_mode", src, sc.ModeOf())
	c.put("power_p", src, sc.PowerPOf())
	c.put("group_floor_market", src, sc.GroupFloor("market"))
	c.put("group_floor_stock", src, sc.GroupFloor("stock"))
	c.put("scale_floor", src, sc.Floor)
	c.put("scale_cap", src, sc.Cap)
	c.put("emotion_scales", src, sc.EmotionScales)
	c.put("state_scales", src, sc.StateScales)
	c.put("tier_scales", src, sc.TierScales)
	c.put("tier_red_default", "internal/config/config.go:SizingConfig.TierScales[Red]", sc.TierScales["Red"])
	c.put("breadth_missing_scale", src, sc.BreadthMissingScale)
	c.put("macro_window_scales", src, sc.MacroWindowScales)
	c.put("macro_lead_days", src, sc.MacroLeadDays)
	c.put("macro_lead_curve", src, sc.MacroLeadCurve)
	c.put("macro_event_day_scale", src, sc.MacroEventDayScale)
	c.put("holiday_scales", src, sc.HolidayScales)
	c.put("holiday_block_new", src, sc.HolidayBlockNewOn())
	c.put("llm_bearish_scale", src, sc.LLMBearishScale)
	c.put("kelly_lambda", src, sc.KellyLambda)
	c.put("kelly_min_prob", src, sc.KellyMinProb)
	c.put("vol_target_pct", src, sc.VolTargetPct)
	c.put("vol_clamp", "internal/config/config.go:SizingConfig.VolClampLo/Hi",
		[]float64{sc.VolClampLo, sc.VolClampHi})
	c.put("max_total_position_pct", src, sc.MaxTotalPositionPct)
	c.put("per_trade_position_pct", src, sc.PerTradePositionPct)
	c.put("per_trade_position_max_pct", src, sc.PerTradePositionMaxPct)
	c.put("max_drawdown_pct", src, sc.MaxDrawdownPctOf())
	c.put("stoploss_guard_count", src, sc.StoplossGuardCount)
	c.put("stoploss_guard_window_days", src, sc.StoplossGuardWindowDays)
	c.put("sl_offset_risk_budget_keep", "internal/config/config.go:SizingConfig.RiskBudgetKeepOn", sc.RiskBudgetKeepOn())
	c.put("cluster_cap_pct", "internal/config/config.go:SizingConfig.ClusterCapPctOf", sc.ClusterCapPctOf())
	c.put("cluster_rho", "internal/config/config.go:SizingConfig.ClusterRhoOf", sc.ClusterRhoOf())
	c.put("sell_boost_level", "internal/config/config.go:SizingConfig.SellBoostLevelOf", sc.SellBoostLevelOf())
	c.put("sl_offset_per_pct", src, sc.SLOffsetPerPct)
	c.put("sl_offset_cap", src, sc.SLOffsetCap)
	c.put("tp_offset_per_pct", src, sc.TPOffsetPerPct)
	c.put("tp_offset_cap", src, sc.TPOffsetCap)
	c.put("sl_offset_min_index_drop", src, sc.SLOffsetMinIndexDrop)
	c.put("bear_sl_tighten_pt", src, sc.BearSLTightenPt)
	// index_scale_thresholds 的键是"档位"（-1 / -2 / deep），值是"该档缩放"。
	// 载体要的是同一批数，只是换了两个名字（bands 与 scales）——换算只做**改名**，不做算术。
	c.put("index_scale_thresholds", src, sc.IndexScaleThresholds)
}

// collectTConfig 取"从没配过 T 的账号"的生效值。
// 根对象刻意是**零值** TConfig：TConfig 整块没有被 DefaultSizingConfig 物化（config.go 注释），
// 出厂值全部由各访问器给出，所以零值 + 访问器 == 出厂生效值，而物化副本反而会把
// "键缺失"和"显式配 0"两态抹平——那正是本项目最忌的静默改档。
func collectTConfig(c *collector) {
	const src = "internal/config/config.go:TConfig accessors (zero value = factory)"
	tc := &config.TConfig{}
	c.put("t_enabled", src, tc.TEnabled())
	c.put("t_shadow", src, tc.TShadowNoTOf())
	c.put("t_buy_first", src, tc.TBuyFirst())
	c.put("t_sell_first", src, tc.TSellFirst())
	c.put("t_intraday_cap_pct", src, tc.TIntradayCapPct())
	c.put("t_min_spread_pct", src, tc.TMinSpreadPct())
	c.put("t_max_rounds", src, tc.TMaxRounds())
	c.put("t_force_unwind_at", src, tc.TForceUnwindHM())
	c.put("t_last_open_at", src, tc.TLastOpenHM())
	c.put("t_vwap_dev_pct", src, tc.VWAPDevPctOf())
	c.put("t_min_amplitude_pct", src, tc.TMinAmplitudePctOf())
	c.put("t_min_market_scale", src, tc.TMinMarketScaleOf())
	c.put("t_sell_env_min_market_scale", src, tc.TSellEnvMinMarketScaleOf())
	c.put("t_intraday_sell_cap_total_pct", src, tc.TIntradaySellCapTotalPctOf())
	c.put("t_market_plunge_pct", src, tc.TMarketPlungePctOf())
	c.put("t_near_extreme_pct", src, tc.TNearExtremePctOf())
	c.put("t_limit_distance_pct", src, tc.TLimitDistancePctOf())
	c.put("t_open_cooling_min", src, tc.TOpenCoolingMinOf())
	c.put("t_stop_guard_pct", src, tc.TStopGuardPctOf())
	c.put("t_round_stop_pct", src, tc.TRoundStopPctOf())
	c.put("t_loss_breaker_pct", src, tc.TLossBreakerPctOf())
	c.put("t_vol_ratio_max", src, tc.TVolRatioMaxOf())
	c.put("t_regime_gate_enabled", src, tc.TRegimeGateEnabledOf())
	c.put("t_min_amount_wan", src, tc.TMinAmountWanOf())
	c.put("t_min_turnover_pct", src, tc.TMinTurnoverPctOf())
	// §T-TURNOVER-TIER（owner 2026-11-20）：分档表与平铺值**同出 Go 一处真源**。
	// 显式配了 min_turnover_pct 的账号这里得到 nil ⇒ 载体与云端同向地"只认平铺值"。
	c.put("t_min_turnover_tiers", src, tc.TMinTurnoverTiersOf())
	// §SELL-LEG-GUARD D-3 (2026-12-01): the same float-cap ruler for the T leg's
	// VWAP-deviation and amplitude gates; the flat keys above stay as the
	// strictest fallback when the market cap cannot be read.
	c.put("t_vwap_dev_tiers", src, tc.TVWAPDevTiersOf())
	c.put("t_min_amplitude_tiers", src, tc.TMinAmplitudeTiersOf())
	c.put("t_min_listed_days", src, tc.TMinListedDaysOf())
	// §T-LEG-F3-20261125（owner 2026-11-25「先 A 后 B」）：上市天数闸按数据覆盖自动切换。
	// 两个值都住在 internal/config/carrier_knobs.go（与 side_ramp_* 同一先例），
	// 因为它们是**载体侧的运行策略**而不是账号级 T 配置——账号级 t_min_listed_days
	// 仍然是"B 档一旦打开时的门槛"，两者语义不同，不能合并成一个键。
	const f3src = "internal/config/carrier_knobs.go:carrierTListedDays*"
	c.put("t_listed_days_auto", f3src, config.CarrierTListedDaysAuto())
	c.put("t_listed_days_coverage_min_pct", f3src, config.CarrierTListedDaysCoverageMinPct())
	c.put("t_vwap_check_tol_pct", src, tc.TVWAPCheckTolPctOf())
	// §STRATEGY-VETO-T（2026-12-23）：因子反向裁决取消/禁止反向 T 腿总闸（默认开）。
	const vetoSrc = "internal/config/carrier_knobs.go:carrierTStrategyVetoEnabled"
	c.put("t_strategy_veto_enabled", vetoSrc, config.CarrierTStrategyVetoEnabled())
}

// collectQMT 取执行侧金额与时段闸的出厂值。
// 时段闸在 Go 里是逗号分隔字符串，载体里是 [起,止] 数组——这里只出 Go 的原文，
// 改名/拆形由脚本做（形态转换不是数值来源）。
func collectQMT(c *collector) {
	const src = "internal/config/config.go:DefaultQMTConfig"
	q := config.DefaultQMTConfig()
	c.put("qmt_no_cancel_windows", src, q.NoCancelWindows)
	c.put("qmt_no_new_order_windows", src, q.NoNewOrderWindows)
	c.put("daily_buy_cap", "internal/config/config.go:QMTConfig.DailyBudgetAmount", q.DailyBudgetAmount)
	c.put("min_order_amount", "internal/config/config.go:QMTConfig.EffectiveMinOrderAmount", q.EffectiveMinOrderAmount())
	c.put("qmt_min_buy_price", src, q.MinBuyPrice)
	c.put("qmt_daily_max_buys", src, q.DailyMaxBuys)
	c.put("qmt_max_positions", src, q.MaxPositions)
	c.put("risk_day_loss_limit_pct", "internal/config/config.go:RiskGateConfig.DayLossLimitPct", q.RiskGate.DayLossLimitPct)
	c.put("risk_concept_value_pct", "internal/config/config.go:DefaultQMTConfig RiskGate.ConceptValuePct", q.RiskGate.ConceptValuePct)
	c.put("risk_max_order_amount", "internal/config/config.go:RiskGateConfig.MaxOrderAmount", q.RiskGate.MaxOrderAmount)
	c.put("entry_pullback_pct", src, q.EntryPullbackPct)
	c.put("entry_pullback_max_gap_pct", src, q.EntryPullbackMaxGapPct)
	c.put("entry_timeout_sec", src, q.EntryTimeoutSec)
	// §CARRIER-PARITY-1105：载体要与现网同款地撤单/改价/排队占预算，四枚值只从 Go 取。
	// 前两枚出厂为关（0），照实搬 0 不是"把门拆了"——Go 的语义本来就是由 owner 按下。
	c.put("signal_gone_cancel_sec", src, q.SignalGoneCancelSec)
	c.put("sell_signal_gone_cancel_sec", src, q.SellSignalGoneCancelSec)
	c.put("vwap_reprice_pct", src, q.VWAPRepricePct)
	c.put("buy_room_guard", "internal/engine/buy_reserve.go:buyRoomGuardOn", engine.BuyRoomGuardDefaultForCarrier())
	c.put("reprice_max_per_day", "internal/engine/buy_reprice_20261105.go:repriceMaxPerDay",
		engine.RepriceMaxPerDayForCarrier())
	// §VWAP-PULLBACK-DYNAMIC（2026-12-21）：动态回踩幅度 + 既有 sanity/unit 三键补真源，
	// session_windows 唯一真源与派生桶边界一起入映射链（共 16 条）。
	const vwapSrc = "internal/config/carrier_knobs.go:CarrierVwap*"
	c.put("vwap_pullback_dynamic_enabled", vwapSrc, config.CarrierVwapPullbackDynamicEnabled())
	c.put("vwap_pullback_fill_prob", vwapSrc, config.CarrierVwapPullbackFillProb())
	c.put("vwap_pullback_calib_days", vwapSrc, config.CarrierVwapPullbackCalibDays())
	c.put("vwap_pullback_min_samples", vwapSrc, config.CarrierVwapPullbackMinSamples())
	c.put("vwap_pullback_min_bars_per_day", vwapSrc, config.CarrierVwapPullbackMinBarsPerDay())
	c.put("vwap_pullback_pct_min", vwapSrc, config.CarrierVwapPullbackPctMin())
	c.put("vwap_pullback_pct_max", vwapSrc, config.CarrierVwapPullbackPctMax())
	c.put("vwap_pullback_regime_ma_window", vwapSrc, config.CarrierVwapPullbackRegimeMaWindow())
	c.put("vwap_pullback_regime_slope_lookback", vwapSrc, config.CarrierVwapPullbackRegimeSlopeLookback())
	c.put("vwap_pullback_scale_minutes", vwapSrc, config.CarrierVwapPullbackScaleMinutes())
	c.put("vwap_pullback_forward_sec", vwapSrc, config.CarrierVwapPullbackForwardSec())
	c.put("vwap_sanity_lo", vwapSrc, config.CarrierVwapSanityLo())
	c.put("vwap_sanity_hi", vwapSrc, config.CarrierVwapSanityHi())
	c.put("vwap_unit_candidates", vwapSrc, config.CarrierVwapUnitCandidates())
	c.put("vwap_pullback_box_max_codes_per_round", vwapSrc, config.CarrierVwapPullbackBoxMaxCodesPerRound())
	c.put("vwap_pullback_box_budget_sec", vwapSrc, config.CarrierVwapPullbackBoxBudgetSec())
	c.put("vwap_pullback_box_retry_sec", vwapSrc, config.CarrierVwapPullbackBoxRetrySec())
	c.put("session_windows", "internal/config/carrier_knobs.go:CarrierSessionWindows", config.CarrierSessionWindows())
	c.put("vwap_pullback_bucket_edges", "internal/vwapcalib:SplitSessionWindows(config.CarrierSessionWindows)",
		vwapcalib.SplitSessionWindows(config.CarrierSessionWindows()))
	// §SELL-PRICE-REFRESH（2026-12-23）：卖出腿发单前实时刷新限价 + 现价偏离保护。
	const sellPriceSrc = "internal/config/carrier_knobs.go:carrierSellPrice*"
	c.put("sell_price_refresh_enabled", sellPriceSrc, config.CarrierSellPriceRefreshEnabled())
	c.put("sell_price_stale_dev_pct", sellPriceSrc, config.CarrierSellPriceStaleDevPct())
	// §CONFIRM-WINDOW-MONOTONIC（2026-12-25）：确认观察窗单调化两开关 + 执行价 P0 五键。
	const confirmMonoSrc = "internal/config/carrier_knobs.go:carrierSellConfirmMonotonicEnabled/carrierBuyConfirmMonotonicEnabled"
	c.put("sell_confirm_monotonic_enabled", confirmMonoSrc, config.CarrierSellConfirmMonotonicEnabled())
	c.put("buy_confirm_monotonic_enabled", confirmMonoSrc, config.CarrierBuyConfirmMonotonicEnabled())
	const execPriceSrc = "internal/config/carrier_knobs.go:carrierExecPrice*"
	c.put("exec_price_policy_enabled", execPriceSrc, config.CarrierExecPricePolicyEnabled())
	c.put("exec_price_max_slip_bps", execPriceSrc, config.CarrierExecPriceMaxSlipBps())
	c.put("exec_price_max_spread_pct", execPriceSrc, config.CarrierExecPriceMaxSpreadPct())
	c.put("exec_price_flash_dev_pct", execPriceSrc, config.CarrierExecPriceFlashDevPct())
	c.put("exec_price_flash_window_sec", execPriceSrc, config.CarrierExecPriceFlashWindowSec())
}

// collectEmotion 取情绪相位判定阈值的出厂值。
// 真源是 research 侧那份内置默认（data 包不自带默认，cfg 由调用方给），
// 所以这里加一个只读导出（internal/research/derive_carrier.go），而不是再抄一份表。
func collectEmotion(c *collector) {
	const src = "internal/research/emotion_phase.go:emotionPhaseDefaultCfg"
	e := research.EmotionPhaseDefaultThresholds()
	c.put("emo_ice_limitup_max", src, e.EmoIceLimitupMax)
	c.put("emo_ice_board_max", src, e.EmoIceBoardMax)
	c.put("emo_start_limitup_min", src, e.EmoStartLimitupMin)
	c.put("emo_start_limitup_max", src, e.EmoStartLimitupMax)
	c.put("emo_start_board_max", src, e.EmoStartBoardMax)
	c.put("emo_ferment_limitup_min", src, e.EmoFermentLimitupMin)
	c.put("emo_ferment_limitup_max", src, e.EmoFermentLimitupMax)
	c.put("emo_ferment_board_max", src, e.EmoFermentBoardMax)
	c.put("emo_climax_limitup_min", src, e.EmoClimaxLimitupMin)
	c.put("emo_climax_board_min", src, e.EmoClimaxBoardMin)
	c.put("emo_retreat_limitup_max", src, e.EmoRetreatLimitupMax)
	c.put("emo_retreat_board_max", src, e.EmoRetreatBoardMax)
	c.put("emo_diverge_limitup_drop", src, e.EmoDivergeLimitupDrop)
	c.put("emo_diverge_board_drop", src, e.EmoDivergeBoardDrop)
	c.put("emotion_phases", "internal/research/emotion_phase.go:emotionPhases", research.EmotionPhaseNames())
}

// collectFlow 取资金流因子的出厂档位（5 日与当日两条腿的键名与载体侧一致，原样搬）。
// 三个开关都走 SizingConfig 上的访问器——出厂档里 Enabled 是 nil（＝开），
// 直接打 `*f.Enabled` 会 panic，打 nil 会让载体收到 null 而不是 true。
func collectFlow(c *collector) {
	const src = "internal/config/sizing_flow.go:DefaultFlowFactorConfig"
	f := config.DefaultSizingConfig().FlowFactor
	c.put("flow_factor_enabled", "internal/config/config.go:SizingConfig.FlowFactorOn", config.DefaultSizingConfig().FlowFactorOn())
	// §SECTOR-FACTOR 两枚键（开关 + 幅度）紧跟同族开关：开关是 bool 单独 put（不能塞进
	// CarrierFlowKnob 的 float64 Value），幅度由 carrier_knobs 转调同一枚出厂访问器。
	// English: sector-factor switch (bool) + amplitude, both from the single factory source.
	c.put("sector_factor_enabled",
		"internal/config/config.go:SizingConfig.SectorFactorOn",
		config.DefaultSizingConfig().SectorFactorOn()) // 出厂 true（nil=开，owner 2026-12-09）
	// 幅度不在这里 put：它走 FlowQuadrantCarrierKnobs（同一枚数两处 put 会 DERIVE_DUPLICATE）。
	c.put("flow_sell_enabled", "internal/config/config.go:SizingConfig.FlowSellOn", config.DefaultSizingConfig().FlowSellOn())
	c.put("flow_ratio_basis", "internal/config/config.go:SizingConfig.FlowRatioBasisOf", config.DefaultSizingConfig().FlowRatioBasisOf())
	c.put("flow_5d_scales", src, f.Buy5DScales)
	c.put("flow_bands", src, f.Buy5DBands)
	c.put("flow_today_scales", src, f.BuyTodayScales)
	c.put("flow_today_bands", src, f.BuyTodayBands)
	c.put("flow_sell_scales", src, f.SellScales)
	c.put("flow_sell_bands", src, f.SellBands)
}

// collectPaperCost 取费用口径。
// 实盘 T 与纸面账本同源是既有裁决（§8.9a：不新造费率），所以出厂值就取纸面那一份；
// 执行器里的 t_commission_rate / t_min_commission / t_stamp_tax_rate / t_slippage_bps
// 全部从这一处来。
func collectPaperCost(c *collector) {
	const src = "internal/paper/paper_config.go:DefaultConfig"
	p := paper.DefaultConfig()
	c.put("t_commission_rate", src, p.CommissionRate)
	c.put("t_min_commission", src, p.MinCommission)
	c.put("t_stamp_tax_rate", src, p.StampTaxRate)
	c.put("t_slippage_bps", src, p.SlippageBps)
}

// collectSignalctl 取仓位链里"常量级"的封顶值。
// MissingKeyTargetCap 早就有导出读数（§DYN-BLIND 的出声腿用它，避免第二处写 0.50），
// 这里同样只调导出函数。
func collectSignalctl(c *collector) {
	c.put("missing_key_target_cap", "internal/signalctl/sizing.go:MissingKeyTargetCap", signalctl.MissingKeyTargetCap())
	// §FLOW-QUADRANT 2026-11-20：四象限/后置乘子的全部阈值从这里搬（零新数字，
	// 逐条转调 signalctl 自己的常量块）。载体侧读的就是同一批键名。
	const flowSrc = "internal/signalctl/derive_carrier_flow.go:FlowQuadrantCarrierKnobs"
	for _, knob := range signalctl.FlowQuadrantCarrierKnobs() {
		c.put(knob.Key, flowSrc, knob.Value)
	}
}

// collectBoards 取分板块涨跌停幅度。
// 唯一口径是 data.LimitUpPct（§R6 P1-4 收敛过），载体要的是一档一档的数，
// 所以这里按板块探针代码调用同一个函数取值——探针写在 data/derive_carrier.go 里，
// 连同"问的是谁"一起导出，避免读数的人以为拿到的是全系统通用值。
func collectBoards(c *collector) {
	const src = "internal/data/limitup_pct.go:LimitUpPct (via probe codes)"
	bands := data.LimitUpPctBands()
	c.put("t_limit_pct_main", src, bands["main"])
	c.put("t_limit_pct_wide", src, bands["wide"])
	c.put("t_limit_pct_star", src, bands["star"])
	c.put("t_limit_pct_bse", src, bands["bse"])
	c.put("t_limit_pct_probe_codes", "internal/data/derive_carrier.go:LimitUpPctProbeCodes",
		data.LimitUpPctProbeCodes())
}

// collectEngineTimings 取做 T 的时序常量。
// Go 侧是 time.Duration，载体 params 一律按**秒**收——换算用 Duration.Seconds()，
// 不在这里手写 60（那等于把单位口径的第二份定义放进工具）。
func collectEngineTimings(c *collector) {
	const src = "internal/engine/intraday_t_live.go (exported readouts)"
	c.put("t_ghost_grace_sec", src, engine.TGhostGraceSeconds())
	c.put("t_premise_grace_sec", src, engine.TPremiseGraceSeconds())
	c.put("t_regime_stale_sec", src, engine.TRegimeStaleSeconds())
	c.put("t_min_base_keep_qty", src, engine.TMinBaseKeepQty())
	c.put("t_regime_min_votes", src, engine.TRegimeMinVotes())
}

// collectBearTactics 取做空战法的评分阈值与派生窗口（§DERIVE-CARRIER-1105 / 1106 扩到七包）。
//
// 为什么必须补这一腿：qmt_gateway/rules_form.py 是从这四个 Go 战法移植的，它按
// FORM_PARAM_KEYS 声明自己读哪些 params，而那 102 枚键在参数文件里**一个都不存在**——
// 产物里每条移植规则第一次被调用就 raise KeyError('bd_min_bars')。规则代码搬完了，
// 值没搬。现在值由各战法包**转调自己的常量**导出（各包 derive_carrier.go），
// 本函数只是把这几张表并进派生结果，一个数都不在这里落地。
//
// 11-06 这批又并进来三个包（double_bump / dragon / dragon_return）：它们是
// qmt_gateway/rules_ladder.py 那四条做多腿的真源，声明的 115 枚旋钮此前同样没有主人。
// 加进**同一个批次列表**而不是另开一个函数：批次列表的形状（source + table，空表即判红）
// 就是这批唯一要防的东西——"包在、旋钮空"必须当场停，而不是等装载闸去猜。
//
// rule_side 与四枚 kind 走的是"已有名字"那条路：strategy.ActionSell / Signal* 本来就是
// 命名常量（战法出信号用的就是它们），所以这里只做 string 转换，不写 "sell" 这个字面量。
// English: every tactic threshold comes from the tactic package's own constants;
// the side and the kinds come from the already-named strategy identifiers.
func collectBearTactics(c *collector) {
	for _, batch := range []struct {
		src   string
		table map[string]interface{}
	}{
		{"internal/combat_agent/adapter.go:shortXxx window constants", combat_agent.DeriveCarrierWindows()},
		{"internal/strategies/break_down/break_down.go:bdXxx constants", break_down.DeriveCarrierThresholds()},
		{"internal/strategies/high_churn/high_churn.go:hcXxx constants", high_churn.DeriveCarrierThresholds()},
		{"internal/strategies/leader_decay/leader_decay.go:ldXxx constants", leader_decay.DeriveCarrierThresholds()},
		{"internal/strategies/good_news_fade/good_news_fade.go:gfXxx constants", good_news_fade.DeriveCarrierThresholds()},
		{"internal/strategies/double_bump/double_bump.go:dbXxx constants + factory strategy cfg", double_bump.DeriveCarrierThresholds()},
		{"internal/strategies/dragon/dragon.go:dgXxx constants + factory strategy cfg", dragon.DeriveCarrierThresholds()},
		{"internal/strategies/dragon_return/dragon_return.go:drXxx constants", dragon_return.DeriveCarrierThresholds()},
	} {
		if len(batch.table) == 0 {
			// 空表＝那一包里一个读数都没导出。这比"键缺失"更安静，必须当场判红。
			fmt.Fprintf(os.Stderr, "DERIVE_EMPTY_TABLE source=%s\n", batch.src)
			os.Exit(1)
		}
		for _, key := range sortedInterfaceKeys(batch.table) {
			c.put(key, batch.src, batch.table[key])
		}
	}
	// 四个战法的信号种类与方向：Go 出信号用的就是这两组命名常量（战法包内不重写）。
	const sideSrc = "internal/strategy/types.go:ActionSell"
	c.put("rule_side", sideSrc, string(strategy.ActionSell))
	const kindSrc = "internal/strategy/types.go:Signal* type constants"
	c.put("break_down_kind", kindSrc, string(strategy.SignalBreakDown))
	c.put("high_churn_kind", kindSrc, string(strategy.SignalHighChurn))
	c.put("leader_decay_kind", kindSrc, string(strategy.SignalLeaderDecay))
	c.put("good_news_fade_kind", kindSrc, string(strategy.SignalGoodNewsFade))
}

// collectNShape 取 N 形战法（n_shape）的全部评分阈值（§CLOUD-BOX-UNIFY ITEM-10，2026-12-10）。
//
// 为什么单列一个函数而不并进 collectBearTactics：那张表是**熊市战术**（断板/高换手/
// 龙头断板/利好兑现）的批次，n_shape 是做多形态战法，语义不同；混进去以后"这批到底
// 是谁的旋钮"就没人答得上来。
//
// 值全部转调 internal/strategies/n_shape 的 DeriveCarrierThresholds（那一侧一个数字都没有，
// 只转调 knobs.go / scorer.go 里生产判定正在用的常量）。空表＝导出断了，当场判红：
// "包在、旋钮空"比"键缺失"更安静，正是 11-04 那批事故的形状。
// English: N-shape thresholds, read from the tactic package's own constants.
func collectNShape(c *collector) {
	const src = "internal/strategies/n_shape/knobs.go:nsXxx constants"
	table := nshape.DeriveCarrierThresholds()
	if len(table) == 0 {
		fmt.Fprintf(os.Stderr, "DERIVE_EMPTY_TABLE source=%s\n", src)
		os.Exit(1)
	}
	for _, key := range sortedInterfaceKeys(table) {
		c.put(key, src, table[key])
	}
	// §NSHAPE-EVENT-QUANT P2-③ 2026-12-24：列表键另起独立 source（真源在 carrier_knobs.go，不在 knobs.go）。
	const crowdSrc = "internal/config/carrier_knobs.go:carrierNShapeCrowdBlockWindows"
	c.put("n_shape_crowd_block_windows", crowdSrc, config.CarrierNShapeCrowdBlockWindows())
}

// collectScoreScale 取两条做多腿共用的**分值域刻度**与两个战法共用的**最少根数**。
//
// 为什么单独成一个采集函数：载体侧 rules_ladder 的 `pct_scale` 与 rules_factor 的 `min_bars`
// 都是**一枚数供两条腿**（dragon 与 double_bump 用同一个尺度归一各自的加权分；factor 与
// pattern 用同一条"不足几根就不算"的线）。Go 侧此前是各包各写字面量，所以这两枚一旦
// 由某个包自己导出，就会变成"两个战法两个主人、载体只有一个键"——collector.put 会判红，
// 判得对。现在它们是 internal/strategy/types.go 的两枚公共常量，两处战法都转调它，
// 这里也从那一处取。
// English: the shared score scale and the shared minimum-bar guard, both taken from the
// single strategy-package constants the tactics themselves now call.
func collectScoreScale(c *collector) {
	const src = "internal/strategy/types.go:ScoreScale"
	c.put("pct_scale", src, strategy.ScoreScale)
	const barsSrc = "internal/strategy/types.go:ScoreMinBars (factor.go + pattern.go both call it)"
	c.put("min_bars", barsSrc, strategy.ScoreMinBars)
}

// collectFactorScoring 取因子战法那条移植腿（rules_factor.py）声明的评分旋钮。
// 每一枚都是 internal/strategies/factor 自己判据用的常量（factor.go 顶部那组 +
// finaScore 读的那张表），本函数只并表，不落地任何一个数。
// entry_side 走的是"已有名字"那条路（战法出信号用的就是 strategy.ActionBuy）。
// English: the factor rule library's own scale/fallback constants and its absolute bands.
func collectFactorScoring(c *collector) {
	const src = "internal/strategies/factor/factor.go:factorDefaultXxx / scoreDomainXxx constants"
	scoring := factor.DeriveCarrierScoring()
	if len(scoring) == 0 {
		fmt.Fprintf(os.Stderr, "DERIVE_EMPTY_TABLE source=%s (scoring)\n", src)
		os.Exit(1)
	}
	for _, key := range sortedInterfaceKeys(scoring) {
		c.put(key, src, scoring[key])
	}
	c.put("score_domain", src, factor.DeriveCarrierScoreDomain())
	c.put("financial_bands", "internal/strategies/factor/factor.go:finaBands table",
		factor.DeriveCarrierFinancialBands())
	c.put("entry_side", "internal/strategy/types.go:ActionBuy (via factor entry readout)",
		factor.DeriveCarrierEntrySide())
}

// collectCarrierVocabulary 取做 T 移植腿（rules_t.py）声明的那批**判据写法**：
// 时段边界、板块前缀与 ST 字样、行情门认的档位串、可开 T 的锚点来源、被撤的字样、
// 卖腿必须留下的底仓比例、费用缓冲、成本安全倍数、开盘钟点。
//
// 为什么这些也要从 Go 出：它们在 Go 都不是"配置项"而是**判据本身**——
// switch 的 case、Contains 的字样、quota 里的那次除法。移植腿在自己的机器上调不到
// Go 的函数，只能收一张烘进 params 的表；表一旦由载体自己写，改 Go 的那一处不会有任何东西响。
// 单位/形态换算一律用被测对象自己的方法（Duration.Seconds / time.Format），这里不写数字。
// English: the gate vocabulary and ratios the live T chain itself compares against, exported
// so the ported carrier never becomes the owner of a decision the engine makes.
func collectCarrierVocabulary(c *collector) {
	const dataSrc = "internal/data/trade_time.go + limitup_pct.go (gate tables)"
	c.put("t_session_windows", dataSrc, data.ActiveSessionWindows())
	boards := data.LimitUpBoardTables()
	if len(boards) == 0 {
		fmt.Fprintf(os.Stderr, "DERIVE_EMPTY_TABLE source=%s (board tables)\n", dataSrc)
		os.Exit(1)
	}
	c.put("t_wide_board_prefixes", "internal/data/limitup_pct.go:limitUpWidePrefixes", boards["wide"])
	c.put("t_bse_board_prefixes", "internal/data/limitup_pct.go:limitUpBsePrefixes", boards["bse"])
	c.put("t_st_markers", "internal/data/limitup_pct.go:limitUpMarkerST", boards["st"])

	const engineSrc = "internal/engine/intraday_t_live.go (regime gate / keep / token / clock)"
	c.put("t_regime_allow_states", engineSrc, engine.TRegimeAllowStates())
	c.put("t_regime_block_states", engineSrc, engine.TRegimeBlockStates())
	c.put("t_cancelled_status_tokens", engineSrc, []string{engine.TCancelStatusToken()})
	c.put("t_min_remaining_position_pct", engineSrc, engine.TSellKeepPositionPct())
	c.put("t_fee_buffer_pct", engineSrc, engine.TFeeBufferPct())
	c.put("t_session_open_hhmm", engineSrc, engine.TDayStartClock())

	c.put("t_anchor_ok_sources", "internal/store/real_positions.go:anchorTicketSources",
		store.TAnchorOkSources())
	// 成本安全倍数：min_spread_pct 的安全边际，真源是标定包那枚出厂默认。
	// 载体用它乘成本线，Go 用它乘成本线（tcalib.Params.MinSpreadPct），同一枚数两处用。
	c.put("t_cost_safety_multiplier", "internal/tcalib/tcalib.go:DefaultSafetyMul", tcalib.DefaultSafetyMul)
}

// collectCarrierShape 取载体形态旋钮（§BOX-FIX-20261123）。
// 值全部转调 internal/config 的只读访问器：卖出观察窗的轮数/秒数、云端仓位上限的保守折扣，
// 以及同票重发闸的价格改善幅度与当日次数上限。
// 这几枚数是策略语义，必须与载体共用一处真源；本函数只按名字打值，不产生任何数字。
func collectCarrierShape(c *collector) {
	const src = "internal/config/carrier_knobs.go:CarrierSellConfirm/SellConfirmSec/MarketScaleCeilingMargin/BuyRetryImprovePct/BuyRetryMaxPerDay"
	c.put("sell_confirm_rounds", src, config.CarrierSellConfirmRounds())
	c.put("sell_confirm_sec", src, config.CarrierSellConfirmSec())
	// 2026-11-27：反弹闸阈值必须和载体观察窗共用同一个 Go 真源，避免参数文件另立一本账。
	c.put("sell_confirm_rebound_pct", src, config.CarrierSellConfirmReboundPct())
	c.put("market_scale_ceiling_margin", src, config.CarrierMarketScaleCeilingMargin())
	c.put("buy_retry_improve_pct", src, config.CarrierBuyRetryImprovePct())
	c.put("buy_retry_max_per_day", src, config.CarrierBuyRetryMaxPerDay())
	// §CLOUD-BOX-UNIFY ITEM-4：order_amount_cap 归零后，在途买单占款改由这枚独立数表达。
	c.put("pending_reserve_amount", "internal/config/carrier_knobs.go:carrierPendingReserveAmount",
		config.CarrierPendingReserveAmount())
	// §SELL-EXIT-20261208：观察窗分腿（扁平标量，与 derive 三元组兼容）+ 回差复位。
	c.put("sell_confirm_reset_buffer_pct", src, config.CarrierSellConfirmResetBufferPct())
	c.put("sell_confirm_rounds_stop_loss", src, config.CarrierSellConfirmRoundsStopLoss())
	c.put("sell_confirm_sec_stop_loss", src, config.CarrierSellConfirmSecStopLoss())
	c.put("sell_confirm_rounds_clear", src, config.CarrierSellConfirmRoundsClear())
	c.put("sell_confirm_sec_clear", src, config.CarrierSellConfirmSecClear())
	c.put("sell_confirm_rebound_clear", src, config.CarrierSellConfirmReboundClear())
	c.put("sell_confirm_rounds_reduce", src, config.CarrierSellConfirmRoundsReduce())
	c.put("sell_confirm_sec_reduce", src, config.CarrierSellConfirmSecReduce())
	// §CLOUD-BOX-UNIFY ITEM-1（owner 2026-12-10）：观察窗改用分钟尺，与云端同口径。
	// 移动止盈那条腿的真实 kind 是 `take_profit_clear`，键名必须按真实 kind 名烘出，
	// 否则又会变成「导出键没人查得到」的死键（旧 `_clear` 三键就是这么死的）。
	c.put("sell_confirm_window_min", src, config.CarrierSellConfirmWindowMin())
	c.put("sell_confirm_window_min_stop_loss", src, config.CarrierSellConfirmWindowMinStopLoss())
	// 中文：两条止盈腿（take_profit / take_profit_clear）2026-12-30 owner 裁决均为 10 分钟。
	c.put("sell_confirm_window_min_take_profit", src, config.CarrierSellConfirmWindowMinTakeProfit())
	c.put("sell_confirm_window_min_take_profit_clear", src, config.CarrierSellConfirmWindowMinTrail())
	c.put("sell_confirm_window_cap_min", src, config.CarrierSellConfirmWindowCapMin())
	// 中文：卖出观察窗的收盘保留分钟预算（0 = 关闭）。
	c.put("sell_confirm_close_reserve_min", src, config.CarrierSellConfirmCloseReserveMin())
	// §SELL-OBS-HOTRELOAD：快照恢复最大年龄，静态真源唯一出处。
	c.put("sell_obs_restore_max_age_sec", src, config.CarrierSellObsRestoreMaxAgeSec())
	// 保护性腿"触发即成交"模式与 clear 腿浮盈闸回退开关。
	c.put("tp_sell_price_mode_hit", src, config.CarrierTPSellPriceModeHit())
	c.put("tp_sell_hit_enabled", src, config.CarrierTPSellHitEnabled())
	c.put("sell_hit_buffer_ticks", src, config.CarrierSellHitBufferTicks())
	c.put("tp_requote_max_clear", src, config.CarrierTPRequoteMaxClear())
	c.put("tp_clear_require_profit", src, config.CarrierTPClearRequireProfit())
	// 做 T / 跷跷板 / 四象限阈值。
	c.put("t_chase_back", src, config.CarrierTChaseBack())
	c.put("t_regime_use_trend", src, config.CarrierTRegimeUseTrend())
	c.put("t_sell_cap_offensive", src, config.CarrierTSellCapOffensive())
	c.put("t_sell_cap_defensive", src, config.CarrierTSellCapDefensive())
	c.put("t_carrier_cap_pct_defensive", src, config.CarrierTCarrierCapPctDefensive())
	c.put("seesaw_enabled", src, config.CarrierSeesawEnabled())
	c.put("seesaw_band_pct", src, config.CarrierSeesawBandPct())
	c.put("seesaw_slope_band_pct", src, config.CarrierSeesawSlopeBandPct())
	c.put("seesaw_defensive_min_ret5_pct", src, config.CarrierSeesawDefensiveMinRet5Pct())
	c.put("seesaw_bars_max_lag_days", src, config.CarrierSeesawBarsMaxLagDays())
	c.put("idle_exit_cfg", src, config.CarrierIdleExitCfg())
	c.put("vwap_fill_cfg", src, config.CarrierVwapFillCfg())
	c.put("signal_heat_cfg", src, config.CarrierSignalHeatCfg())
	c.put("sector_min_members", src, config.CarrierSectorMinMembers())
	c.put("sector_rps_strong", src, config.CarrierSectorRpsStrong())
	c.put("sector_crowd_hot", src, config.CarrierSectorCrowdHot())
	c.put("sector_breadth_line", src, config.CarrierSectorBreadthLine())
	// §HIGH-CHURN-FIX §13.3（owner 2026-12-03）：建仓不低于两手（真源 carrier_knobs.go）。
	c.put("min_open_lots", src, config.CarrierMinOpenLots())
	// §SELL-LEG-GUARD-20261201（owner D-7）：信号位移六枚正数量级旋钮。
	// 载体四腿（止损/减仓/止盈/止盈清剩余）一律从这六个数推"位移后的线"，
	// 与云端 `sellParamsOf` 读的 `DisciplineConfig` 同名键是同一组数（云端由 Go 常量给出）。
	const shiftSrc = "internal/config/carrier_knobs.go:CarrierSigShift*"
	c.put("sig_shift_tp_pts", shiftSrc, config.CarrierSigShiftTPPts())
	c.put("sig_shift_sl_pts", shiftSrc, config.CarrierSigShiftSLPts())
	c.put("sig_shift_reduce_pts", shiftSrc, config.CarrierSigShiftReducePts())
	c.put("sig_shift_pb_pts", shiftSrc, config.CarrierSigShiftPBPts())
	c.put("sig_shift_sl_cap_pts", shiftSrc, config.CarrierSigShiftSLCapPts())
	c.put("sig_shift_max_pts", shiftSrc, config.CarrierSigShiftMaxPts())
	c.put("sig_shift_signal_max_age_sec", shiftSrc, config.CarrierSigShiftSignalMaxAgeSec())
	// 规则层禁止裸数字：方向值与出厂窗口也从同一处导出，Python 侧只读。
	c.put("sig_shift_dir_long", shiftSrc, config.CarrierSigShiftDirLong())
	c.put("sig_shift_dir_short", shiftSrc, config.CarrierSigShiftDirShort())
	c.put("sig_shift_dir_none", shiftSrc, config.CarrierSigShiftDirNone())
	c.put("sell_signal_max_age_sec", shiftSrc, config.CarrierSellSignalMaxAgeSecDefault())
	// §SIGNAL-PRICE-DERIVE-20261203：卖出线的比例形态（`1 - pct/100`），云端成交归因
	// 按它反推"载体真正挂在哪个价"时必须读同一枚数，不能再抄一份 0.93/0.96 到 Go 里。
	const lineSrc = "internal/config/carrier_knobs.go:CarrierStopLossRatio/CarrierReduceRatio"
	c.put("stop_loss_ratio", lineSrc, config.CarrierStopLossRatio())
	c.put("reduce_position_ratio", lineSrc, config.CarrierReduceRatio())
	// §PORT-SELL-GUARD-20261201（owner D-1/D-2）：移植卖出腿的两道减速闸 + 豁免清单。
	// 与上面的位移旋钮同源同链：Python 侧只读 PARAMS，一个数都不许再写。
	const guardSrc = "internal/config/carrier_knobs.go:CarrierPortSell*"
	c.put("port_sell_pnl_floor_pct", guardSrc, config.CarrierPortSellPnlFloorPct())
	c.put("port_sell_half_fraction", guardSrc, config.CarrierPortSellHalfFraction())
	c.put("port_sell_near_low_pct", guardSrc, config.CarrierPortSellNearLowPct())
	c.put("port_sell_near_low_max_rounds", guardSrc, config.CarrierPortSellNearLowMaxRounds())
	c.put("port_sell_exempt", guardSrc, config.CarrierPortSellExempt())
	// 2026-12-30 D4：整仓卖降级半仓的 kind 白名单（默认 ["high_churn"]）。
	c.put("port_sell_half_kinds", guardSrc, config.CarrierPortSellHalfKinds())
	// §SIDE-POLICY-20261124：熊市左右侧比例与牛市镜像。逐键转调唯一真源，工具不产生新数。
	const sideSrc = "internal/config/carrier_knobs.go:CarrierSide*"
	c.put("side_policy_enabled", sideSrc, config.CarrierSidePolicyEnabledDefault())
	c.put("side_flow_strong_delta", sideSrc, config.CarrierSideFlowStrongDelta())
	c.put("side_flow_slope_step", sideSrc, config.CarrierSideFlowSlopeStep())
	c.put("side_flow_pm_delta", sideSrc, config.CarrierSideFlowPMDelta())
	c.put("side_gap_high_pct", sideSrc, config.CarrierSideGapHighPct())
	c.put("side_gap_low_pct", sideSrc, config.CarrierSideGapLowPct())
	c.put("side_pm_index_drop_pct", sideSrc, config.CarrierSidePMIndexDropPct())
	c.put("side_pm_index_rise_pct", sideSrc, config.CarrierSidePMIndexRisePct())
	c.put("side_bear_target_l1", sideSrc, config.CarrierSideBearTargetL1())
	c.put("side_bear_target_l2", sideSrc, config.CarrierSideBearTargetL2())
	c.put("side_bull_target_l1", sideSrc, config.CarrierSideBullTargetL1())
	c.put("side_bull_target_l2", sideSrc, config.CarrierSideBullTargetL2())
	c.put("side_bull_target_l3", sideSrc, config.CarrierSideBullTargetL3())
	c.put("side_weight_lo", sideSrc, config.CarrierSideWeightLo())
	c.put("side_weight_hi", sideSrc, config.CarrierSideWeightHi())
	c.put("side_left_score_floor", sideSrc, config.CarrierSideLeftScoreFloor())
	c.put("side_left_score_margin", sideSrc, config.CarrierSideLeftScoreMargin())
	c.put("side_left_stable_rounds", sideSrc, config.CarrierSideLeftStableRounds())
	c.put("side_left_stable_gap_sec", sideSrc, config.CarrierSideLeftStableGapSec())
	c.put("side_left_stable_max_drop", sideSrc, config.CarrierSideLeftStableMaxDrop())
	c.put("side_pm_check_from", sideSrc, config.CarrierSidePMCheckFrom())
	c.put("side_pm_block_until", sideSrc, config.CarrierSidePMBlockUntil())
	c.put("side_bucket_minutes", sideSrc, config.CarrierSideBucketMinutes())
	// 2026-11-27：板块备选新鲜度与失败计数时间窗都从 Go 真源导出，参数文件不许再立第二本账。
	c.put("side_agg_max_age_sec", sideSrc, config.CarrierSideAggMaxAgeSec())
	c.put("side_proxy_miss_window_sec", sideSrc, config.CarrierSideProxyMissWindowSec())
	c.put("side_policy_ttl_sec", sideSrc, config.CarrierSidePolicyTTLSec())
	c.put("side_freshness_heartbeat_sec", sideSrc, config.CarrierSideFreshnessHeartbeatSec())
	// D6-a 2026-11-25：极强右侧回买（只解 tp_rebuy_block）。margin 是分数点不是百分比。
	c.put("side_right_rebuy_enabled", sideSrc, config.CarrierSideRightRebuyEnabled())
	c.put("side_right_rebuy_margin", sideSrc, config.CarrierSideRightRebuyMargin())
	// D7 2026-11-25 / 2026-12-02：动态目标的分时释放阶梯（乘在 MS 派生目标上）。
	// 牛市 2026-12-02 起只有**一格** 1.15（与钟点无关），熊市仍是 am/pm/full 三档。
	c.put("side_ramp_enabled", sideSrc, config.CarrierSideRampEnabled())
	c.put("side_ramp_bull", sideSrc, config.CarrierSideRampBull())
	c.put("side_ramp_bull_max", sideSrc, config.CarrierSideRampBullMax())
	c.put("side_ramp_bear_am", sideSrc, config.CarrierSideRampBearAM())
	c.put("side_ramp_bear_pm", sideSrc, config.CarrierSideRampBearPM())
	c.put("side_ramp_pm_check_at", sideSrc, config.CarrierSideRampPMCheckAt())
	c.put("side_ramp_full_at", sideSrc, config.CarrierSideRampFullAt())
	// §BUY-PENDING-ENTRY-20261126：买入侧在途/确认窗/追刀闸四枚（owner 2026-11-26 裁决）。
	const buySrc = "internal/config/carrier_knobs.go:CarrierOpenBuys/BuyConfirm/EntryPullback"
	c.put("open_buys_grace_sec", buySrc, config.CarrierOpenBuysGraceSec())
	c.put("buy_confirm_min_span_sec", buySrc, config.CarrierBuyConfirmMinSpanSec())
	c.put("buy_confirm_reset_sec", buySrc, config.CarrierBuyConfirmResetSec())
	c.put("entry_pullback_chase_guard", buySrc, config.CarrierEntryPullbackChaseGuard())
	// §SIDE-FLOW-PROXY-20261126：资金流替补与早释五枚。
	c.put("side_flow_proxy_enabled", sideSrc, config.CarrierSideFlowProxyEnabled())
	c.put("side_flow_proxy_after_rounds", sideSrc, config.CarrierSideFlowProxyAfterRounds())
	c.put("side_inflow_reversal_enabled", sideSrc, config.CarrierSideInflowReversalEnabled())
	c.put("side_inflow_vol_min", sideSrc, config.CarrierSideInflowVolMin())
	c.put("side_inflow_fade_delta", sideSrc, config.CarrierSideInflowFadeDelta())
	// §TP-LADDER-20261124 两段式止盈阶梯（owner 2026-11-24 九条裁决）。
	// 全部转调 internal/config/carrier_knobs.go 的访问器；本函数不产生任何数字。
	const tpSrc = "internal/config/carrier_knobs.go:CarrierTP*"
	c.put("tp_ladder_enabled", tpSrc, config.CarrierTPLadderEnabled())
	c.put("tp_stage_half", tpSrc, config.CarrierTPStageHalf())
	c.put("tp_half_fraction", tpSrc, config.CarrierTPHalfFraction())
	c.put("tp_peak_arm_pct", tpSrc, config.CarrierTPPeakArmPct())
	c.put("tp_trail_half_retr_pct", tpSrc, config.CarrierTPTrailHalfRetrPct())
	c.put("tp_trail_clear_retr_pct", tpSrc, config.CarrierTPTrailClearRetrPct())
	c.put("tp_trail_half_retr_pct_20cm", tpSrc, config.CarrierTPTrailHalfRetrPct20())
	c.put("tp_trail_clear_retr_pct_20cm", tpSrc, config.CarrierTPTrailClearRetrPct20())
	c.put("tp_trail_half_retr_pct_30cm", tpSrc, config.CarrierTPTrailHalfRetrPct30())
	c.put("tp_trail_clear_retr_pct_30cm", tpSrc, config.CarrierTPTrailClearRetrPct30())
	// 中文：浮盈保护约束（回吐预算 + 锁利地板），默认总闸开启。
	c.put("tp_profit_protect_enabled", tpSrc, config.CarrierTPProfitProtectEnabled())
	c.put("tp_profit_giveback_frac_pct", tpSrc, config.CarrierTPProfitGivebackFracPct())
	c.put("tp_profit_giveback_cap_pp", tpSrc, config.CarrierTPProfitGivebackCapPP())
	c.put("tp_profit_lock_pp", tpSrc, config.CarrierTPProfitLockPP())
	// 2026-12-30 D1：profit-protect / 锁利兜底的武装门槛（<=0 或缺失回落 tp_peak_arm_pct）。
	c.put("tp_profit_protect_arm_pct", tpSrc, config.CarrierTPProfitProtectArmPct())
	c.put("tp_giveback_pp", tpSrc, config.CarrierTPGivebackPP())
	c.put("tp_rebuy_block", tpSrc, config.CarrierTPRebuyBlock())
	c.put("tp_dragon_take_profit_pct", tpSrc, config.CarrierTPDragonTakeProfitPct())
	c.put("tp_dragon_open_no_reseal_sec", tpSrc, config.CarrierTPDragonOpenNoResealSec())
	// §HUANGTAI-TP-AUDIT-20261207（owner 裁决 #1/#2/#5）：成本闸与卖单限价。
	// 成本真值＝按 fills 重放的加权成本（云端每轮烘进 tp_plan[code].cost）；
	// 这里只导出"允许止盈的最低卖价必须覆盖多少费用"与卖单价格模式/重挂上限。
	c.put("tp_cost_gate_enabled", tpSrc, config.CarrierTPCostGateEnabled())
	c.put("tp_fee_buffer_pct", tpSrc, config.CarrierTPFeeBufferPct())
	c.put("tp_sell_price_mode", tpSrc, config.CarrierTPSellPriceMode())
	c.put("tp_requote_max", tpSrc, config.CarrierTPRequoteMax())
	c.put("tp_order_timeout_sec", tpSrc, config.CarrierTPOrderTimeoutSec())
	c.put("tp_requote_code", tpSrc, config.CarrierTPRequoteCode())
	// 两枚战法止盈点是**转调**而非新数：双凸读战法包的出厂常量，龙回头读账号级策略出厂表
	// 并把小数换成百分点（0.25 → 25）。账号里显式配过的值在烘参时优先，这里只烘兜底。
	c.put("tp_double_bump_take_profit_pct",
		"internal/strategies/double_bump:DefaultTakeProfitPct", double_bump.DefaultTakeProfitPct)
	c.put("tp_dragon_return_take_profit_pct",
		"internal/config/config.go:DefaultStrategyConfig().DragonReturn.TakeProfitPct*100",
		config.CarrierTPDragonReturnTakeProfitPct())
	// STOP-LOSS-RISK-ADAPTIVE 2026-12-17：止损自适应缓冲 / 压力否决 / probe guard / 回补闸。
	// 中文：14 枚旋钮全部转调 internal/config 只读访问器，本函数不产生任何数字。
	const stopSrc = "internal/config/carrier_knobs.go:CarrierStopLoss*"
	c.put("stop_loss_adaptive_enabled", stopSrc, config.CarrierStopLossAdaptiveEnabled())
	c.put("stop_loss_adaptive_atr_mult", stopSrc, config.CarrierStopLossAdaptiveAtrMult())
	c.put("stop_loss_adaptive_atr_bars", stopSrc, config.CarrierStopLossAdaptiveAtrBars())
	c.put("stop_loss_adaptive_cap_pp", stopSrc, config.CarrierStopLossAdaptiveCapPP())
	c.put("stop_loss_stress_min_signals", stopSrc, config.CarrierStopLossStressMinSignals())
	c.put("stop_loss_stress_vol_ratio", stopSrc, config.CarrierStopLossStressVolRatio())
	c.put("stop_loss_stress_day_pct", stopSrc, config.CarrierStopLossStressDayPct())
	c.put("stop_loss_stress_flow_pct", stopSrc, config.CarrierStopLossStressFlowPct())
	c.put("stop_loss_stress_vwap_pct", stopSrc, config.CarrierStopLossStressVwapPct())
	c.put("stop_loss_probe_guard_enabled", stopSrc, config.CarrierStopLossProbeGuardEnabled())
	c.put("stop_loss_probe_rebound_pct", stopSrc, config.CarrierStopLossProbeReboundPct())
	c.put("stop_loss_probe_open_windows", stopSrc, config.CarrierStopLossProbeOpenWindows())
	c.put("stop_loss_probe_open_extra_pp", stopSrc, config.CarrierStopLossProbeOpenExtraPP())
	c.put("stop_loss_rebuy_block", stopSrc, config.CarrierStopLossRebuyBlock())
	// §301600-NSHAPE-RISK-T（2026-12-18）：28 枚机构级旋钮，默认全关。
	const instSrc = "internal/config/carrier_knobs.go:CarrierStopBreakeven/TPTrailAtr/TPBlowoff/AddPyramid/AddLossGuard/ReduceVol/TLegStop/TSpreadVol"
	c.put("stop_breakeven_enabled", instSrc, config.CarrierStopBreakevenEnabled())
	c.put("stop_breakeven_arm_pct", instSrc, config.CarrierStopBreakevenArmPct())
	c.put("stop_breakeven_extra_pp", instSrc, config.CarrierStopBreakevenExtraPP())
	c.put("tp_trail_atr_enabled", instSrc, config.CarrierTPTrailAtrEnabled())
	c.put("tp_trail_atr_bars", instSrc, config.CarrierTPTrailAtrBars())
	c.put("tp_trail_atr_mult", instSrc, config.CarrierTPTrailAtrMult())
	c.put("tp_trail_atr_floor_pct", instSrc, config.CarrierTPTrailAtrFloorPct())
	c.put("tp_trail_atr_arm_pct", instSrc, config.CarrierTPTrailAtrArmPct())
	c.put("tp_blowoff_enabled", instSrc, config.CarrierTPBlowoffEnabled())
	c.put("tp_blowoff_vol_ratio", instSrc, config.CarrierTPBlowoffVolRatio())
	c.put("tp_blowoff_retr_pct", instSrc, config.CarrierTPBlowoffRetrPct())
	c.put("tp_blowoff_min_profit_pct", instSrc, config.CarrierTPBlowoffMinProfitPct())
	c.put("add_pyramid_enabled", instSrc, config.CarrierAddPyramidEnabled())
	c.put("add_pyramid_arm_pct", instSrc, config.CarrierAddPyramidArmPct())
	c.put("add_pyramid_max_times", instSrc, config.CarrierAddPyramidMaxTimes())
	c.put("add_pyramid_size_pct", instSrc, config.CarrierAddPyramidSizePct())
	c.put("add_loss_guard_enabled", instSrc, config.CarrierAddLossGuardEnabled())
	c.put("add_loss_guard_loss_pct", instSrc, config.CarrierAddLossGuardLossPct())
	c.put("reduce_vol_enabled", instSrc, config.CarrierReduceVolEnabled())
	c.put("reduce_vol_bars", instSrc, config.CarrierReduceVolBars())
	c.put("reduce_vol_mult", instSrc, config.CarrierReduceVolMult())
	c.put("reduce_vol_floor_pp", instSrc, config.CarrierReduceVolFloorPP())
	c.put("reduce_vol_cap_pp", instSrc, config.CarrierReduceVolCapPP())
	c.put("t_leg_stop_enabled", instSrc, config.CarrierTLegStopEnabled())
	c.put("t_leg_stop_pct", instSrc, config.CarrierTLegStopPct())
	c.put("t_spread_vol_enabled", instSrc, config.CarrierTSpreadVolEnabled())
	c.put("t_spread_vol_mult", instSrc, config.CarrierTSpreadVolMult())
	c.put("t_spread_vol_max_pct", instSrc, config.CarrierTSpreadVolMaxPct())
}

// collectMinuteMacdObserve 取跨战法分钟 MACD 通用观察指标阈值（§MINUTE-MACD-OBSERVE 2026-12-24）。
//
// 这一族键不属于 n_shape（rules_nshape.N_SHAPE_PARAM_KEYS 台账不含它们），真源放在
// internal/config/carrier_knobs.go 的 CarrierMinuteMacdObserve* 访问器；默认全关
// （enabled=0、kinds/consume_kinds 空），开关关闭时宿主零取数/零订阅/零缓存/零新日志，
// 与旧路径逐字节等价。本函数只按名字打值，不产生任何数字。
func collectMinuteMacdObserve(c *collector) {
	const src = "internal/config/carrier_knobs.go:CarrierMinuteMacdObserve*"
	c.put("minute_macd_observe_enabled", src, config.CarrierMinuteMacdObserveEnabled())
	c.put("minute_macd_observe_kinds", src, config.CarrierMinuteMacdObserveKinds())
	c.put("minute_macd_observe_consume_kinds", src, config.CarrierMinuteMacdObserveConsumeKinds())
	c.put("minute_macd_observe_fast", src, config.CarrierMinuteMacdObserveFast())
	c.put("minute_macd_observe_slow", src, config.CarrierMinuteMacdObserveSlow())
	c.put("minute_macd_observe_signal", src, config.CarrierMinuteMacdObserveSignal())
	c.put("minute_macd_observe_window_bars", src, config.CarrierMinuteMacdObserveWindowBars())
	c.put("minute_macd_observe_min_bars", src, config.CarrierMinuteMacdObserveMinBars())
	c.put("minute_macd_observe_cache_ttl_sec", src, config.CarrierMinuteMacdObserveCacheTTLSec())
	c.put("minute_macd_observe_insufficient_ttl_sec", src, config.CarrierMinuteMacdObserveInsufficientTTLSec())
	c.put("minute_macd_observe_fetch_count", src, config.CarrierMinuteMacdObserveFetchCount())
	c.put("minute_macd_observe_prev_day_seed", src, config.CarrierMinuteMacdObservePrevDaySeed())
	c.put("minute_macd_observe_max_codes_per_round", src, config.CarrierMinuteMacdObserveMaxCodesPerRound())
}

// sortedInterfaceKeys 把 map 的键排序后返回：导出顺序必须稳定，
// 否则同一棵树两次跑出来的 provenance 顺序不同，diff 就成了噪音。
func sortedInterfaceKeys(table map[string]interface{}) []string {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// collectFuyao 取福耀（fuyao）数据管道批次 A/B/C 的 17 个静态旋钮（§FUYAO-SANDBOX 2026-12-25）。
//
// 真源是 internal/config/carrier_knobs.go 的 CarrierFuyao* 访问器；默认全关
// （false/0/0.0/{}），关态逐字节等价旧路径。四张 fuyao_*_bands 默认空 map，
// 本函数只按名字打值，不产生任何阈值数字。
func collectFuyao(c *collector) {
	const src = "internal/config/carrier_knobs.go:CarrierFuyao*"
	c.put("fuyao_meta_enabled", src, config.CarrierFuyaoMetaEnabled())
	c.put("fuyao_meta_max_age_days", src, config.CarrierFuyaoMetaMaxAgeDays())
	c.put("fuyao_buckets_enabled", src, config.CarrierFuyaoBucketsEnabled())
	c.put("fuyao_buckets_max_age_days", src, config.CarrierFuyaoBucketsMaxAgeDays())
	c.put("fuyao_buckets_min_coverage_pct", src, config.CarrierFuyaoBucketsMinCoveragePct())
	c.put("fuyao_fin_enabled", src, config.CarrierFuyaoFinEnabled())
	c.put("fuyao_fin_bands", src, config.CarrierFuyaoFinBands())
	c.put("fuyao_news_enabled", src, config.CarrierFuyaoNewsEnabled())
	c.put("fuyao_news_bands", src, config.CarrierFuyaoNewsBands())
	c.put("fuyao_news_max_age_days", src, config.CarrierFuyaoNewsMaxAgeDays())
	c.put("fuyao_news_risk_enabled", src, config.CarrierFuyaoNewsRiskEnabled())
	c.put("fuyao_news_risk_min_abs_score", src, config.CarrierFuyaoNewsRiskMinAbsScore())
	c.put("fuyao_limit_stats_enabled", src, config.CarrierFuyaoLimitStatsEnabled())
	c.put("fuyao_limit_stats_bands", src, config.CarrierFuyaoLimitStatsBands())
	c.put("fuyao_hotlist_enabled", src, config.CarrierFuyaoHotlistEnabled())
	c.put("fuyao_hotlist_max_age_days", src, config.CarrierFuyaoHotlistMaxAgeDays())
	c.put("fuyao_hotlist_bands", src, config.CarrierFuyaoHotlistBands())
}

// collectProtectiveWaterline 取水上/水下保护卖与独立高频持仓保护通道八键（§PROTECTIVE-WATERLINE 2026-12-29）。
//
// 四保护键与高频通道四键全部转调 internal/config/carrier_knobs.go 访问器，
// 本函数不产生任何数字；八键均属静态旋钮，不进 runtime keys。
func collectProtectiveWaterline(c *collector) {
	const protSrc = "internal/config/carrier_knobs.go:CarrierProtective*"
	c.put("protective_cost_freeze_enabled", protSrc, config.CarrierProtectiveCostFreezeEnabled())
	c.put("protective_waterline_enabled", protSrc, config.CarrierProtectiveWaterlineEnabled())
	c.put("protective_fresh_recheck_enabled", protSrc, config.CarrierProtectiveFreshRecheckEnabled())
	c.put("protective_held_fresh_tick_enabled", protSrc, config.CarrierProtectiveHeldFreshTickEnabled())
	const heldSrc = "internal/config/carrier_knobs.go:CarrierHeldProtect*/CarrierFullScan*"
	c.put("held_protect_channel_enabled", heldSrc, config.CarrierHeldProtectChannelEnabled())
	c.put("held_protect_poll_interval_sec", heldSrc, config.CarrierHeldProtectPollIntervalSec())
	c.put("full_scan_batch_symbols", heldSrc, config.CarrierFullScanBatchSymbols())
	c.put("full_scan_slices_per_tick", heldSrc, config.CarrierFullScanSlicesPerTick())
}

// collectDailyBarsPump 收集盒端日 K 上传泵的两枚静态吞吐旋钮（2026-12-29）。
// 两键均转调 internal/config/carrier_knobs.go 访问器，本函数不产生数字字面量。
func collectDailyBarsPump(c *collector) {
	const pumpSrc = "internal/config/carrier_knobs.go:CarrierDailyBarsPump*"
	c.put("daily_bars_pump_budget_sec", pumpSrc, config.CarrierDailyBarsPumpBudgetSec())
	c.put("daily_bars_pump_max_items", pumpSrc, config.CarrierDailyBarsPumpMaxItems())
}

// collectExecWindow §504 收集桥端执行窗口二次闸静态开关（出厂 false=关，关态零查询）。
func collectExecWindow(c *collector) {
	const src = "internal/config/carrier_knobs.go:CarrierExecWindowGuardEnabled"
	c.put("exec_window_guard_enabled", src, config.CarrierExecWindowGuardEnabled())
}
