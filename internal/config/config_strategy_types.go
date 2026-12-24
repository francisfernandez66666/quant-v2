package config

import ()

// StrategyConfig 各策略的独立参数配置。
// （StrategyConfig holds the per-strategy parameter configuration.）
type StrategyConfig struct {
	// §3.3 组合层横截面分位下限（0=off，缺省/负=不走分位闸，字节行为同今天）。
	// 只在 combat_agent 当日候选池统一计算一次；战法包不改自己的绝对分。
	// omitempty：存量配置回显不因新增字段产生字节差异。
	RankMinPct float64 `json:"rank_min_pct,omitempty"`
	// 龙头战法配置
	Dragon DragonConfig `json:"dragon"`
	// 双响炮战法配置
	DoubleBump DoubleBumpConfig `json:"double_bump"`
	// N 形战法配置
	NShape NShapeConfig `json:"n_shape"`
	// 龙回头战法配置
	DragonReturn DragonReturnConfig `json:"dragon_return"`
	// 动量分权重配置
	Momentum MomentumConfig `json:"momentum"`
	// 宏观利空门控配置
	MacroGate MacroGateConfig `json:"macro_gate"`
	// §SHORT-1 做空四战法配置（高位滞涨/放量破位/龙头断板/利好兑现砸盘）
	Short ShortStrategiesConfig `json:"short"`
	// UpdatedAt §中-6 配置版本戳（2026-09-22 傍晚批）：最近一次服务端写入时间（RFC3339Nano，UTC）。
	// 由 MergeStrategyConfig/SetStrategyConfig 统一盖戳，**客户端提交值不参与 merge**（只用于
	// 写请求的乐观锁比对）——两个管理员先后保存时，后写者版本对不上即回 409，不再静默覆盖。
	// 空串=历史配置尚无版本，首个写请求跳过比对并补盖。
	// English: §mid-6 server-stamped version of the strategy config; POST bodies echo it back for
	// optimistic-locking (mismatch → 409 instead of silent last-write-wins overwrite).
	UpdatedAt string `json:"updated_at,omitempty"`
}

// ShortStrategiesConfig §SHORT-1 做空战法配置（docs/SHORT_STRATEGIES_PLAN_20260912.md）。
// 做空信号定位=卖出侧决策：受全局 short_enabled 门控，本配置为战法层参数。
// 阈值字段 ≤0 时走代码默认（70/60/65/60），保证旧配置零迁移兼容。
// §HIGH-CHURN-FIX 2026-12-03：高位滞涨门槛 60→70（单边背离不再给分）。
// （ShortStrategiesConfig configures the four bear-side tactics; zero thresholds fall back to code
// defaults so existing configs need no migration.）
type ShortStrategiesConfig struct {
	// Enabled 做空战法层开关（缺省 nil=启用；实际还受全局 short_enabled 总闸门控）
	Enabled *bool `json:"enabled"`
	// HighChurnMin 高位滞涨通过门槛（默认 70）
	HighChurnMin float64 `json:"high_churn_min"`
	// BreakDownMin 放量破位通过门槛（默认 60）
	BreakDownMin float64 `json:"break_down_min"`
	// LeaderDecayMin 龙头断板通过门槛（默认 65，四战法最严——断板有反包风险）
	LeaderDecayMin float64 `json:"leader_decay_min"`
	// GoodNewsFadeMin 利好兑现砸盘通过门槛（默认 60）
	GoodNewsFadeMin float64 `json:"good_news_fade_min"`
	// MarginRate 模拟盘融券开仓保证金率（默认 0.5=50%，占用=数量×开仓价×保证金率）
	MarginRate float64 `json:"margin_rate"`
	// AnnualFeeRate 融券年化费率（默认 0.083=8.3%，按自然日对开仓名义额计提）
	AnnualFeeRate float64 `json:"annual_fee_rate"`
}

// ShortTacticsEnabled 返回做空战法层开关（nil=默认启用）。
// （ShortTacticsEnabled reports the tactic-layer switch; nil defaults to enabled.）
func (s *ShortStrategiesConfig) ShortTacticsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// MacroGateConfig 宏观利空门控（E1）：股指期货交割日等高影响宏观事件作为整体利空，
// 当日处于影响期时买入信号统一降级，仅超高置信度（"特别高质量信号"）放行。
// 默认：交割日（contract）开启门控，放行置信度 ≥0.85，N 形超短在交割日一律 watch。
// （MacroGateConfig configures the E1 macro bearish gate: on contract-delivery (交割日) or other
// high-impact macro days, buy signals are downgraded as a whole unless they are exceptionally
// high-confidence ("特别高质量信号"). Defaults: gate on for contract days, allow-through confidence
// ≥0.85, and N-shape ultra-short is always watch on delivery days.）
type MacroGateConfig struct {
	// Enabled 总开关（默认 false：未配置时行为不变，保证向后兼容）。
	// English: master switch (default false — no config means no behavior change, backward compatible).
	// 是否启用
	Enabled bool `json:"enabled"`
	// Levels 触发门控的宏观事件级别（如 ["contract"]）；空时默认 ["contract"]。
	// English: macro-event levels that trigger the gate (e.g. ["contract"]); empty defaults to ["contract"].
	// 触发门控的宏观事件级别列表
	Levels []string `json:"levels"`
	// MinConfidence 放行买入信号的最低置信度（0~1，默认 0.85；低于此置信度的买入降级为 watch）。
	// English: minimum confidence for a buy signal to pass the gate (0~1, default 0.85); buys below are downgraded to watch.
	// 宏观门控放行买入最低置信度
	MinConfidence float64 `json:"min_confidence"`
	// BlockNShape 交割日是否对 N 形超短一律拦截（默认 true：超短对交割日波动最敏感）。
	// nil 表示使用默认 true；显式 false 才取消拦截。
	// English: whether N-shape ultra-short is always blocked on delivery days (default true — ultra-short is most sensitive to delivery-day swings). nil means default true; only an explicit false disables it.
	// 交割日是否拦截 N 形超短
	BlockNShape *bool `json:"block_n_shape,omitempty"`
	// BlockMomentum 交割日是否拦截动量 watch 观察信号（默认 true）。
	// nil 表示使用默认 true；显式 false 才取消拦截。
	// English: whether the momentum watch signal is also blocked on delivery days (default true). nil means default true; only an explicit false disables it.
	// 交割日是否拦截动量观察信号
	BlockMomentum *bool `json:"block_momentum,omitempty"`
	// RedBlockNewBuy Red 档是否禁止一切新开仓买入（默认 false：owner 2026-10-21 裁决「更倾向提高
	// 信号门槛收束，而不是直接全部拒绝」）。true 时 Red 日全部 buy（含龙头/N 形/策略）在**信号生成层**
	// 降级 watch；执行层不感知该开关，仍只执行信号给出的动作。
	// English: Red-day new-buy kill switch (default false — the owner prefers raising signal thresholds
	// over blanket rejection). When true, every buy is degraded to watch at the signal-generation layer;
	// execution stays dumb and only acts on the final action.
	// Red 档禁止新开仓
	RedBlockNewBuy *bool `json:"red_block_new_buy,omitempty"`

	// ── §MARKET_RISK_GATE P3 风险档扩展（全部向后兼容：未配置即取下方默认）──

	// RiskGateEnabled 分层风险档总开关（裁决④/§九：默认 true=上线即保护）。
	// nil 或 true=启用 Red/Yellow 风险档收紧；显式 false=应急一键回退（风险档不参与信号降级，退回旧 E1 纯宏观门控语义）。
	// English: master switch for the tiered risk gate. nil/true = Red/Yellow tightening active (protection on by default); an explicit false = emergency rollback to the old E1 pure-macro-gate behavior.
	// 风险档总开关
	RiskGateEnabled *bool `json:"risk_gate_enabled,omitempty"`
	// EmotionEnabled 情绪相位是否参与风险档合成（裁决④：默认 true）。false 时仅宏观事件+市场状态定档，
	// 冰点/退潮/背离不再触发降级——这是"情绪维度误伤"的独立热回退阀。
	// English: whether the emotion phase feeds the tier. false = only macro events + market state decide, i.e. an independent hot-rollback for over-eager emotion downgrades.
	// 情绪相位参与风险档开关
	EmotionEnabled *bool `json:"emotion_enabled,omitempty"`
	// EmotionLevels 参与风险档合成的情绪相位集合（默认 ["冰点","退潮","背离"]）。
	// EmotionLevels emotion phases that feed tier synthesis (default ice/retreat/divergence).
	// 参与合成的情绪相位列表
	EmotionLevels []string `json:"emotion_levels,omitempty"`
	// YellowConfidence Yellow 档放行买入的最低置信度（默认 0.90；低于此降级 watch）。
	// YellowConfidence minimum buy confidence to pass a Yellow day (default 0.90).
	// Yellow 档放行置信度门槛
	YellowConfidence float64 `json:"yellow_confidence,omitempty"`
	// RedConfidence Red 档放行买入的最低置信度（默认 0.92；系统性风险日门槛更高）。
	// RedConfidence minimum buy confidence to pass a Red day (default 0.92 — stricter on systemic-risk days).
	// Red 档放行置信度门槛
	RedConfidence float64 `json:"red_confidence,omitempty"`
	// BreadthWeakUpRatio "震荡且上涨占比偏弱"判定的上涨占比阈值（默认 0.40；range 且 up/(up+down) < 此值 → Yellow）。
	// 家数缺失（upRatio=NaN）时该条件弃权，不触发。
	// BreadthWeakUpRatio up-share threshold for the "range + weak breadth" Yellow trigger (default 0.40); abstains when the ratio is NaN (counts missing).
	// range 弱势广度阈值
	BreadthWeakUpRatio float64 `json:"breadth_weak_up_ratio,omitempty"`
	// MacroSectorMap 板块级映射（中观层，差距5）：宏观事件级别/情绪 → 受影响板块名列表；
	// 风险日命中这些板块的买入信号门槛再上浮一档（Yellow→按 Red 对待）。默认空=板块层不生效（显式配置才启用，避免上线即误伤）。
	// MacroSectorMap maps a macro level / emotion to affected sector names; on risk days buys in those
	// sectors take one tier stricter (Yellow→treated as Red). Default empty = sector layer off until configured.
	// 板块级风险映射
	MacroSectorMap map[string][]string `json:"macro_sector_map,omitempty"`
	// HighImpactLevels 视为"高影响"的宏观事件级别（默认 ["cpi","fomc","nfp"]；用于 Red 的"高影响事件×退潮/背离"组合与 Yellow）。
	// HighImpactLevels event levels treated as high-impact (default cpi/fomc/nfp) for the Red combo and Yellow.
	// 高影响宏观事件级别列表
	HighImpactLevels []string `json:"high_impact_levels,omitempty"`
	// ContractLevel 股指期货交割日的事件级别名（默认 "contract"）——Red 的"交割日当日"与 Yellow 的"交割影响期"据此识别。
	// ContractLevel is the event-level name for index-futures delivery day (default "contract").
	// 交割日事件级别名
	ContractLevel string `json:"contract_level,omitempty"`
	// CalibrateEnabled §MARKET_RISK_GATE P6 日历校准开关（默认 true）：true=每日一次用外部API/LLM 校准
	// CPI/FOMC/NFP/交割日真实发布日（失败静默降级公式，不阻断）；false=纯公式估算（行为=校准前）。
	// nil 视为默认 true。
	// English: P6 calendar-calibration switch (nil/true = calibrate real CPI/FOMC/delivery dates once per
	// day via external API/LLM with silent formula fallback; false = formula-only, the pre-calibration behavior).
	// 日历校准开关
	CalibrateEnabled *bool `json:"calibrate_enabled,omitempty"`
	// CalibrateMonths 校准前瞻月数（默认 3，仅取未来 N 个月事件节省 LLM token）。
	// CalibrateMonths is the forward horizon in months for calibration (default 3).
	// 校准前瞻月数
	CalibrateMonths int `json:"calibrate_months,omitempty"`
	// CalibrateAPIURL 外部宏观日历 API（返回 JSON 事件数组；空=不用 API，仅走 LLM）。
	// CalibrateAPIURL is an optional external macro-calendar API (JSON array); empty = LLM only.
	// 外部日历API地址
	CalibrateAPIURL string `json:"calibrate_api_url,omitempty"`
	// WarnDays §三 作用层6（差距4）前瞻预警窗口：距高影响事件（交割日/CPI/FOMC/NFP）≤ 该天数时，
	// 每日出一条"临近高影响事件"提醒（默认 3；<=0 回退 3，上限 7）。
	// English: the P5 forward-warning window — when a high-impact event (delivery/CPI/FOMC/NFP) is at most
	// this many days away (default 3, clamped 1~7), a daily "upcoming event" reminder is emitted.
	// 前瞻预警窗口天数
	WarnDays int `json:"warn_days,omitempty"`
}

// WarnWindow 前瞻预警窗口（默认 3，夹在 1~7）。
func (m MacroGateConfig) WarnWindow() int {
	if m.WarnDays <= 0 {
		return 3
	}
	if m.WarnDays > 7 {
		return 7
	}
	return m.WarnDays
}

// CalibrateOn 日历校准是否启用（nil 默认 true）。
func (m MacroGateConfig) CalibrateOn() bool { return m.CalibrateEnabled == nil || *m.CalibrateEnabled }

// CalibrateHorizonMonths 校准前瞻月数（默认 3）。
func (m MacroGateConfig) CalibrateHorizonMonths() int {
	if m.CalibrateMonths <= 0 || m.CalibrateMonths > 12 {
		return 3
	}
	return m.CalibrateMonths
}

// ── §MARKET_RISK_GATE P3 默认值访问器（nil/零值 → 出厂默认，保证向后兼容且默认 ON）──

// RiskGateOn 风险档总开关（nil 默认 true）。
func (m MacroGateConfig) RiskGateOn() bool { return m.RiskGateEnabled == nil || *m.RiskGateEnabled }

// EmotionOn 情绪维度是否参与合成（nil 默认 true）。
func (m MacroGateConfig) EmotionOn() bool { return m.EmotionEnabled == nil || *m.EmotionEnabled }

// EmotionLevelSet 参与合成的情绪相位集合（默认 冰点/退潮/背离）。
func (m MacroGateConfig) EmotionLevelSet() map[string]bool {
	levels := m.EmotionLevels
	if len(levels) == 0 {
		levels = []string{"冰点", "退潮", "背离"}
	}
	set := make(map[string]bool, len(levels))
	for _, l := range levels {
		set[l] = true
	}
	return set
}

// YellowMinConf Yellow 档放行置信度（默认 0.90）。
func (m MacroGateConfig) YellowMinConf() float64 {
	if m.YellowConfidence <= 0 {
		return 0.90
	}
	return m.YellowConfidence
}

// RedMinConf Red 档放行置信度（默认 0.92）。
func (m MacroGateConfig) RedMinConf() float64 {
	if m.RedConfidence <= 0 {
		return 0.92
	}
	return m.RedConfidence
}

// RedBlockNewBuyOn Red 档是否禁止新开仓（nil 默认 false）。
// English: Red-day new-buy block (nil defaults to false).
func (m MacroGateConfig) RedBlockNewBuyOn() bool {
	return m.RedBlockNewBuy != nil && *m.RedBlockNewBuy
}

// WeakBreadthUpRatio range 弱势广度阈值（默认 0.40）。
func (m MacroGateConfig) WeakBreadthUpRatio() float64 {
	if m.BreadthWeakUpRatio <= 0 {
		return 0.40
	}
	return m.BreadthWeakUpRatio
}

// HighImpactSet 高影响事件级别集合（默认 cpi/fomc/nfp）。
func (m MacroGateConfig) HighImpactSet() map[string]bool {
	levels := m.HighImpactLevels
	if len(levels) == 0 {
		levels = []string{"cpi", "fomc", "nfp"}
	}
	set := make(map[string]bool, len(levels))
	for _, l := range levels {
		set[l] = true
	}
	return set
}

// ContractLevelName 交割日级别名（默认 contract）。
func (m MacroGateConfig) ContractLevelName() string {
	if m.ContractLevel == "" {
		return "contract"
	}
	return m.ContractLevel
}

// MomentumConfig 动量分权重配置（默认 量价40 + MACD30 + 走势30，合计≤100）。
// （MomentumConfig defines momentum-score weights; defaults: price-volume 40 + MACD 30 + trend 30, total ≤ 100.）
type MomentumConfig struct {
	// 量价分权重（0~100）
	VolumePriceWeight float64 `json:"volume_price_weight"`
	// MACD分权重（0~100）
	MACDWeight float64 `json:"macd_weight"`
	// 走势分权重（0~100）
	TrendWeight float64 `json:"trend_weight"`
	// 动量分触发信号阈值（默认 60）
	SignalThreshold float64 `json:"signal_threshold"`
	// BuySignalThreshold 动量买入阈值：动量分 ≥ 此值且数据有效时发 buy 级信号（经信号控制器
	// 白名单准入后归动量池撮合；动量永不在默认白名单全集内，需在战法开关面板显式开启）。
	// 默认 75（高于 watch 阈值 60 一档，避免动量信号大量直接转买单）；≤0 时回退默认。
	// English: momentum BUY threshold — score at/above this (with valid data) emits a buy signal that,
	// once admitted by the signal controller whitelist (momentum is never in the default set), routes
	// to the momentum pool. Default 75; <=0 falls back to default.
	// 动量买入阈值
	BuySignalThreshold float64 `json:"buy_signal_threshold"`
	// MomentumGateEnabled 动量分"提升才提醒"门槛开关：开启后仅当动量分明显提升时
	// 才放行 double_bump/龙头/龙回头 战法信号（N 形不套用）。可热更新，前端 Settings 动量分组内开关控制。
	// English: momentum-gate switch — when on, only a meaningful momentum-score improvement lets the
	// double-bump / dragon / dragon-return strategies pass their signal (N-shape is exempt).
	// MomentumGate是否启用
	MomentumGateEnabled bool `json:"momentum_gate_enabled"`
	// MomentumDeltaTol 动量分回落容忍差：当前动量分 ≥ 上一轮 − 该值 视为"未明显回落"，仍算提升。
	// 默认 5 分。English: momentum delta tolerance — current score >= prior - tolerance still counts as
	// an improvement (no obvious fall). Default 5.
	// 动量分回落容忍差
	MomentumDeltaTol float64 `json:"momentum_delta_tol"`
	// ── §FIVE-STRATEGIES 2026-12-16：动量优化新键（全部默认 0/false = 旧 40/30/30 路径）──
	ResidualMomentumEnabled   bool    `json:"residual_momentum_enabled"`
	MomentumWindow            int     `json:"momentum_window"`
	SkipRecentDays            int     `json:"skip_recent_days"`
	TsMomentumEnabled         bool    `json:"ts_momentum_enabled"`
	TsMomentumWindow          int     `json:"ts_momentum_window"`
	TurnoverZEnabled          bool    `json:"turnover_z_enabled"`
	MinVolRatio               float64 `json:"min_vol_ratio"`
	MaxIntradayGainPct        float64 `json:"max_intraday_gain_pct"`
	ChaseMaxGapPct            float64 `json:"chase_max_gap_pct"`
	FailExitDays              int     `json:"fail_exit_days"`
	ExitScoreDrop             float64 `json:"exit_score_drop"`
	MinAmount                 float64 `json:"min_amount"`
	MomentumStandaloneEnabled bool    `json:"momentum_standalone_enabled"`
	MomentumRegimeGate        bool    `json:"momentum_regime_gate"`
}

// DragonConfig 龙头战法参数：多因子权重、回撤止盈止损阈值、买入条件等。
// （DragonConfig tunes the dragon-leader strategy: multi-factor weights, drawdown/take-profit/stop-loss thresholds, buy conditions.）
type DragonConfig struct {
	// F1 封单强度权重
	F1SealWeight float64 `json:"f1_seal_weight"`
	// F2 板块共振权重
	F2ResonanceWeight float64 `json:"f2_resonance_weight"`
	// F3 溢价权重
	F3PremiumWeight float64 `json:"f3_premium_weight"`
	// F4 相对强度(RS)权重
	F4RsWeight float64 `json:"f4_rs_weight"`
	// 买入后最大回撤容忍比例
	PullbackMaxPct float64 `json:"pullback_max_pct"`
	// 破板跌幅达此值减半仓
	BreakerSellHalfPct float64 `json:"breaker_sell_half_pct"`
	// 破板跌幅达此值清仓
	BreakerSellAllPct float64 `json:"breaker_sell_all_pct"`
	// 买入后回撤减半仓阈值
	BuyPullbackSellHalfPct float64 `json:"buy_pullback_sell_half_pct"`
	// 买入后回撤清仓阈值
	BuyPullbackSellAllPct float64 `json:"buy_pullback_sell_all_pct"`
	// 买入日收盘低于买入价比例止损
	BuyDayCloseBelow float64 `json:"buy_day_close_below"`
	// 次日开盘低于此比例则卖出
	NextOpenIfBelow float64 `json:"next_open_if_below"`
	// 止盈比例(%)，浮盈达此值落袋（默认 10）
	TakeProfitPct float64 `json:"take_profit_pct"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：龙头优化新键（默认 0/false = 旧判据）──
	ClosedBarsOnly       bool    `json:"closed_bars_only"`
	SealVolumeMode       int     `json:"seal_volume_mode"`
	SectorBreadthMode    int     `json:"sector_breadth_mode"`
	SectorMinLimitup     int     `json:"sector_min_limitup"`
	RsMode               int     `json:"rs_mode"`
	MaxConsecutiveBoards int     `json:"max_consecutive_boards"`
	OverheatMaxGainPct   float64 `json:"overheat_max_gain_pct"`
	ChaseMaxGapPct       float64 `json:"chase_max_gap_pct"`
	FailExitBars         int     `json:"fail_exit_bars"`
	MinAmount            float64 `json:"min_amount"`
}

// DoubleBumpConfig 双响炮战法参数：一突/二突放量倍数、调整周期、仓位比例等。
// （DoubleBumpConfig tunes the double-bump strategy: first/second breakout volume multiples, adjustment window, position ratios.）
type DoubleBumpConfig struct {
	// 一突放量倍数阈值
	FirstBreakVolumeMultiple float64 `json:"first_break_volume_multiple"`
	// 二突放量倍数阈值
	SecondBreakVolumeMultiple float64 `json:"second_break_volume_multiple"`
	// 调整期最大量比
	AdjustVolRatioMax float64 `json:"adjust_vol_ratio_max"`
	// 调整超期天数（超期判弱）
	AdjustDaysOverflow int `json:"adjust_days_overflow"`
	// 第二波当日最低涨跌幅(%)：<=该值判无效，水下不评买入
	MinChangePct float64 `json:"min_change_pct"`
	// 仓位因子权重
	PositionWeight float64 `json:"position_weight"`
	// 均线因子权重
	MAWeight float64 `json:"ma_weight"`
	// 量能因子权重
	VolumeWeight float64 `json:"volume_weight"`
	// 双响炮止盈比例
	DoubleBumpTakeProfitPct float64 `json:"double_bump_take_profit_pct"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：双凸优化新键（默认 0/false = 旧路径）──
	ClosedBarsOnly            bool    `json:"closed_bars_only"`
	SecondWaveRequireBullBody bool    `json:"second_wave_require_bull_body"`
	SecondWaveMinCLV          float64 `json:"second_wave_min_clv"`
	AdjustMinDepthPct         float64 `json:"adjust_min_depth_pct"`
	AdjustMaxDepthPct         float64 `json:"adjust_max_depth_pct"`
	AdjustVolShrinkMax        float64 `json:"adjust_vol_shrink_max"`
	AdjustMaxDays             int     `json:"adjust_max_days"`
	MaxConsecutiveBoards      int     `json:"max_consecutive_boards"`
	OverheatMaxGainPct        float64 `json:"overheat_max_gain_pct"`
	OverheatWarnPct           float64 `json:"overheat_warn_pct"`
	ChaseMaxGapPct            float64 `json:"chase_max_gap_pct"`
	FailExitDays              int     `json:"fail_exit_days"`
	FailExitDrawdownPct       float64 `json:"fail_exit_drawdown_pct"`
	MinAmount                 float64 `json:"min_amount"`
}

// NShapeConfig N 形战法参数：D1~D4 评分阈值、旗形整理区间、突破量比等。
// （NShapeConfig tunes the N-shape strategy: D1-D4 score thresholds, flag-consolidation window, breakout volume ratios.）
type NShapeConfig struct {
	// N 形形态总分阈值
	NPatternScoreThreshold float64 `json:"n_pattern_score_threshold"`
	// 硬止损比例
	HardStopLoss float64 `json:"hard_stop_loss"`
	// §扫参应用（STRATEGY_OPTIMIZE_PLAN）：移动止盈回撤%(从阶段高点)与最长持仓天数。
	// 0=不启用（保持既有退出规则不变）；>0 时由 CheckExit 在既有规则之前执行——
	// 与扫参的统一出场引擎同语义，寻优冠军参数可一键应用到实盘且口径一致。
	// English: sweep-aligned trailing-stop %% and max-hold-days knobs; 0 = disabled (legacy rules only).
	// 移动止盈回撤幅度(%)
	TrailingDrawbackPct float64 `json:"trailing_drawback_pct,omitempty"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days,omitempty"`
	// ── §FIVE-STRATEGIES 2026-12-16：N 形优化新键（closed_bars_only 缺省 true=影子期完成 K）──
	ClosedBarsOnly        *bool   `json:"closed_bars_only,omitempty"`
	MorphologyGateEnabled bool    `json:"morphology_gate_enabled"`
	BlockSectorCold       bool    `json:"block_sector_cold"`
	SectorColdMult        float64 `json:"sector_cold_mult"`
	BlockPreOverdrawn     bool    `json:"block_pre_overdrawn"`
	PreOverdrawnPct       float64 `json:"pre_overdrawn_pct"`
	OverheatMaxGainPct    float64 `json:"overheat_max_gain_pct"`
	OverheatAtrMult       float64 `json:"overheat_atr_mult"`
	ChaseMaxGapPct        float64 `json:"chase_max_gap_pct"`
	FailExitDays          int     `json:"fail_exit_days"`
	FailExitDrawdownPct   float64 `json:"fail_exit_drawdown_pct"`
	MinAmount             float64 `json:"min_amount"`
	D1Calibration         bool    `json:"d1_calibration"`
	// §NSHAPE-EVENT-QUANT 2026-12-24：D1 四态语义开关（0=legacy 字节等价；1=positive/neutral/negative/pending/absent）。
	D1Semantics   int     `json:"d1_semantics"`
	D1ZeroNeutral bool    `json:"d1_zero_neutral"`
	ThresholdZero float64 `json:"threshold_zero"`
}

// ClosedBarsOnlyEnabled N 形形态窗口是否只用完成 K：缺省（nil）= true（影子期默认开），
// 显式 false 才走旧路径（§3.1 唯一例外）。
func (c NShapeConfig) ClosedBarsOnlyEnabled() bool {
	if c.ClosedBarsOnly == nil {
		return true
	}
	return *c.ClosedBarsOnly
}

// DragonReturnConfig 龙回头战法参数：回调幅度、量缩比、止盈止损、持仓天数等。
// （DragonReturnConfig tunes the dragon-return strategy: pullback depth, volume-shrink ratio, take-profit/stop-loss, hold days.）
type DragonReturnConfig struct {
	// 止损比例
	StopLossPct float64 `json:"stop_loss_pct"`
	// 止盈比例
	TakeProfitPct float64 `json:"take_profit_pct"`
	// 最长持仓天数
	MaxHoldDays int `json:"max_hold_days"`
	// 目标价 1 倍数
	Target1Multiplier float64 `json:"target1_multiplier"`
	// 目标价 2 倍数
	Target2Multiplier float64 `json:"target2_multiplier"`
	// 移动止盈回撤幅度
	TrailingDrawback float64 `json:"trailing_drawback"`
	// ── §FIVE-STRATEGIES 2026-12-16：龙回头优化新键（默认 0/false = 旧路径）──
	ClosedBarsOnly     bool    `json:"closed_bars_only"`
	FirstRiseMin       float64 `json:"first_rise_min"`
	FirstRiseMax       float64 `json:"first_rise_max"`
	SectorRpsMin       float64 `json:"sector_rps_min"`
	PullbackMinPct     float64 `json:"pullback_min_pct"`
	PullbackMaxPct     float64 `json:"pullback_max_pct"`
	PullbackAtrMult    float64 `json:"pullback_atr_mult"`
	PullbackDaysMin    int     `json:"pullback_days_min"`
	PullbackDaysMax    int     `json:"pullback_days_max"`
	ShrinkMax          float64 `json:"shrink_max"`
	ConfirmBars        int     `json:"confirm_bars"`
	ConfirmMinVolRatio float64 `json:"confirm_min_vol_ratio"`
	DuckSlopeMode      int     `json:"duck_slope_mode"`
	DuckSlopeMin       float64 `json:"duck_slope_min"`
	OverheatMaxGainPct float64 `json:"overheat_max_gain_pct"`
	OverheatAtrMult    float64 `json:"overheat_atr_mult"`
	ChaseMaxGapPct     float64 `json:"chase_max_gap_pct"`
	FailExitDays       int     `json:"fail_exit_days"`
	MinAmount          float64 `json:"min_amount"`
}

// D1Rule D1 事件匹配规则：模式匹配、方向、评分、是否阻断。
// （D1Rule is an event-matching rule for D1 scoring: pattern, direction, score and block flag.）
type D1Rule struct {
	// 方向：利好/利空
	Direction string `json:"direction"`
	// 匹配得分
	Score float64 `json:"score"`
	// 是否阻断（负面事件）
	Blocked bool `json:"blocked,omitempty"`
}

// D1Config D1 事件匹配规则集 + 四战法软加成配置。
// （D1Config is the set of D1 event-matching rules plus the C1 cross-strategy soft-boost settings.）
type D1Config struct {
	// D1 规则列表
	Rules []D1Rule `json:"rules"`

	// BoostWeight 四战法 D1 软加成权重（C1）：非 N 战法总分 ×(1+BoostWeight×D1/40)，封顶 100。
	// ≤0 表示关闭加成（默认 0.15）。
	// （BoostWeight is the C1 soft-boost weight applied to non-N strategy totals; ≤0 disables it.）
	// 四战法 D1 软加成权重
	BoostWeight float64 `json:"boost_weight,omitempty"`
	// BoostThreshold 加成门槛：D1 分（0~40）低于该值时不做加成（默认 8）。
	// （BoostThreshold is the minimum D1 score (0~40) to trigger the soft boost.）
	// D1 软加成门槛
	BoostThreshold float64 `json:"boost_threshold,omitempty"`

	// ── §NEWS-GATE 2026-11-12（owner 裁决 R5/R6/R8/R9，docs/PLAN_D1_SIGNED_NEWS_GATE_20261112.md）──
	// D1 带符号化后的资讯闸旋钮，全部设置页可调（/api/config/d1 稀疏 merge，热生效）。

	// NewsGateDisable 资讯闸总开关（nil/false=开启；owner 2026-11-12 裁决默认开启）。
	// English: master switch for the news gate (nil/false = enabled).
	NewsGateDisable *bool `json:"news_gate_disable,omitempty"`
	// NewsGateBoostGood 正分通用系数上限：买入信号 Confidence ×(1+boost×D1/40)（默认 0.25，
	// D1=40 → ×1.25；≤0 回落默认）。资讯加权更重落在所有战法的买入决策上（R1/R5）。
	// English: cap of the positive-D1 universal coefficient applied to every strategy's buy confidence.
	NewsGateBoostGood float64 `json:"news_gate_boost_good,omitempty"`
	// NewsGateNegativeCap 强制负分上限（绝对值，默认 40；≤0 回落默认）。负面过滤命中的
	// 负分量级天花板——与正向档位对称（R8：打分与正分对称，上限 −40）。
	// English: magnitude cap of forced negative D1 scores (symmetric with the positive scale).
	NewsGateNegativeCap float64 `json:"news_gate_negative_cap,omitempty"`
	// NewsGateBlockBelow 拒买阈值：D1 < 本值 → 一票否决买入（指针；nil/0 = 任何负分都拦截，
	// owner 裁决 R9「负分直接拦截」）。
	// English: buy-veto threshold — D1 below this vetoes the buy (nil/0 = any negative blocks).
	NewsGateBlockBelow *float64 `json:"news_gate_block_below,omitempty"`
	// NewsGateSectorBlock 板块级强利空也拒买（默认 true，owner 裁决 R4「板块级也拒买」）。
	// English: sector-level severe bearish also vetoes buys (default true per owner).
	NewsGateSectorBlock *bool `json:"news_gate_sector_block,omitempty"`
	// NewsGateSectorScoreMin 板块利空事件分阈值：newsagent 事件 Direction=利空 且
	// Score ≤ 本值 → 映射行业成分股全部拒买（默认 −0.5）。
	// English: sector bearish event score threshold for the sector-level veto.
	NewsGateSectorScoreMin float64 `json:"news_gate_sector_score_min,omitempty"`
}

// normalizeD1 填充 D1Config 缺失的默认值（零值视为未配置）。
// （normalizeD1 fills D1Config defaults when fields are left at zero.）
func normalizeD1(d *D1Config) {
	if d.BoostWeight <= 0 {
		d.BoostWeight = 0.15
	}
	if d.BoostThreshold <= 0 {
		d.BoostThreshold = 8
	}
	// §NEWS-GATE 2026-11-12：资讯闸旋钮默认值（owner §6 裁决定稿）。
	if d.NewsGateBoostGood <= 0 {
		d.NewsGateBoostGood = 0.25
	}
	if d.NewsGateNegativeCap <= 0 {
		d.NewsGateNegativeCap = 40
	}
	if d.NewsGateBlockBelow == nil {
		zero := 0.0
		d.NewsGateBlockBelow = &zero // 默认任何负分都拦截（R9「负分直接拦截」）
	}
	if d.NewsGateSectorBlock == nil {
		tr := true
		d.NewsGateSectorBlock = &tr // 默认板块级也拒买（R4）
	}
	if d.NewsGateSectorScoreMin == 0 {
		d.NewsGateSectorScoreMin = -0.5
	}
}

// Normalized 返回填充默认值后的副本（不改原指针，读侧安全——§NEWS-GATE 引擎读旋钮用）。
// English: returns a defaults-filled copy without mutating the receiver (read-side safe).
func (d *D1Config) Normalized() *D1Config {
	c := *d
	normalizeD1(&c)
	return &c
}
