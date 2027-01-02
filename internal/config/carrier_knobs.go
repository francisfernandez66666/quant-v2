// Package config 的载体侧形态旋钮（§BOX-FIX-20261123）。
//
// 本文件只放"QMT 载体与云端决策机都必须用同一个数"的策略旋钮，并各给一个
// 只读访问器。值只能有一个家：载体（QMT 内置策略 / 本地执行器）读的是烘进
// `local_executor_params.json` 的数，由 `cmd/derive_carrier_params` 从这里的访问器
// 取出、再由 `scripts/derive_carrier_params.py` 写进参数文件。任何一枚数在 Python
// 里再写一遍就是第二本账——改真源那天载体继续用旧值，而不会有任何东西会响
// （本仓反复锤过的双账形态，见 AGENTS「参数单点同源」）。
package config

// §BOX-FIX-20261123 载体形态旋钮的出厂值。
//
// 口径说明：
//   - 卖出观察窗（sell_confirm_rounds / sell_confirm_sec / sell_confirm_rebound_pct）：一个卖出
//     触发必须连续命中至少 2 轮、持续至少 60 秒，且现价未较窗口内最低点反弹 0.7 个百分点
//     才允许真的发单。2026-11-27 owner 裁决：反弹即重置计时但保留最低点，跌回去才重新计数。
//     今日 000672 从 -3% 减半到 -6% 清仓只隔 58 秒、000009 只因低于 MA5×0.96 一分钱就被清掉
//     ——都是"一跳清仓"。观察窗只推迟时机，不改变方向与数量（RD 半仓 / SL 全清）。
//     云端 exit_confirm_min=15 是另一条腿（云端卖出）的口径，刻意不复用、不换算。
//   - 上限折扣（market_scale_ceiling_margin）：盒子自算的 market_scale 不得高于外脑
//     读数，且再让 10%（owner 2026-11-23 裁决用 71.5% 那一档：外脑 0.7946 × 0.9 =
//     0.7152）。外脑读数缺失/过期时盒子退回盲区帽（missing_key_target_cap），
//     所以断更只会更保守，不会放大敞口。
//   - 同票重发闸（buy_retry_improve_pct / buy_retry_max_per_day）：同一只票当日已经发过
//     买单之后，只有"价格真的往下走"才允许再发一次，且一天最多 3 次。今日 000088
//     （盐田港）从 13:23 到 13:54 以同一个 4.56 连发 5 笔、笔笔 600 秒被陈旧撤单、
//     笔笔零成交（当天最低 4.57），把 1.7~2 万资金锁了半小时——这就是这条闸要关掉的形态：
//     撤单释放当日买意向是对的（手动撤单必须能重来），但"价格没反转就照原价再发"不是。
const (
	carrierSellConfirmRounds = 2
	carrierSellConfirmSec    = 60.0
	// 反弹闸：观察窗内价格较最低点反弹 ≥ 该百分点就不放行（重置计时，等跌回去）。
	// English: bounce off the window low (percentage points) that defers a sell.
	carrierSellConfirmReboundPct    = 0.7
	carrierMarketScaleCeilingMargin = 0.9
	// 再发一次必须比上一次的限价低这么多（百分比）。0.2% 在 4~10 元区间约等于"至少低一跳"，
	// 既不放过同价重发，也不会把正常回调挡在门外。
	carrierBuyRetryImprovePct = 0.2
	// 同一只票一天的买单次数上限（含第一次）。这是防"价格来回抖"的病态循环的硬底。
	carrierBuyRetryMaxPerDay = 3

	// §CLOUD-BOX-UNIFY ITEM-4（owner 2026-12-10）：单笔金额帽 order_amount_cap 归零之后
	// （0＝关），"在途买单占款"从它身上解耦成独立的一枚数：预算里要为已发出但未成交的
	// 买单预留多少元。旧代码拿 order_amount_cap 当占款估算，帽一关占款就一起消失，
	// 同轮就会把同一笔钱再花一次。默认 30000 = 3× min_order_amount。
	// English: money reserved for in-flight buys once the per-order cap is disabled.
	carrierPendingReserveAmount = 30000.0

	// §SELL-EXIT-20261208：观察窗按腿覆盖 + 回差复位。扁平标量，与 derive 的三元组兼容。
	carrierSellConfirmResetBufferPct = 0.5
	carrierSellConfirmRoundsStopLoss = 1
	carrierSellConfirmSecStopLoss    = 0.0
	carrierSellConfirmRoundsClear    = 2
	carrierSellConfirmSecClear       = 30.0
	carrierSellConfirmReboundClear   = 0.0
	carrierSellConfirmRoundsReduce   = 2
	carrierSellConfirmSecReduce      = 30.0

	// §CLOUD-BOX-UNIFY ITEM-1（owner 2026-12-10）：把盒子的卖出观察窗从「轮次 + 秒」改成
	// 与云端同一把尺——「持续命中分钟数」，并加一条抗插针硬上限。
	//
	// 为什么要换尺子：盒子一轮轮询间隔 6~45 秒不定，`2 轮 + 60 秒` 可能在 12 秒完成、也可能
	// 拖到 90 秒，与云端 `ExitConfirmMin=15` 根本不可比（§2.2）。换分钟后两侧语义一致。
	//
	//   - 通用窗 `sell_confirm_window_min`=15：对齐云端 `ExitConfirmMin`（供 reduce / 移植卖腿使用）；
	//   - 止损分腿 `sell_confirm_window_min_stop_loss`=5：owner 裁定（既不首轮即出、也不拖 15 分钟）；
	//   - 止盈两腿 `sell_confirm_window_min_take_profit`（2026-12-30 owner 裁决新增，默认 10）与
	//     `sell_confirm_window_min_take_profit_clear`（2026-12-22 30→15，2026-12-30 15→10）：
	//     真实 kind 是 `take_profit` 与 `take_profit_clear`（"剩余跟峰值"那条腿），
	//     **key 必须按真实 kind 名烘出**，不能沿用旧 `_clear`（旧三键
	//     `sell_confirm_{rounds,sec,rebound}_clear` 无任何腿查得到，是导出死键，见 §2.1 陷阱）。
	//     常量名叫 Trail 只是 Go 侧的语义别名；
	//   - 抗插针硬上限 `sell_confirm_window_cap_min`=30：首次命中起最多等 30 分钟，
	//     期间无论是否反弹都放行（反弹只重置连续命中计时，不重置 first_hit_at）。
	carrierSellConfirmWindowMin           = 15.0
	carrierSellConfirmWindowMinStopLoss   = 5.0
	carrierSellConfirmWindowMinTakeProfit = 10.0
	carrierSellConfirmWindowMinTrail      = 10.0
	carrierSellConfirmWindowCapMin        = 30.0

	// TP-RISK-20261217: closing-budget reserve (minutes) for the sell observation
	// window. 0 = off (legacy). Within this many minutes of the containing
	// session_windows end the window is compressed to the remaining budget and
	// fires immediately once inside the reserve (prevents pending sells from
	// dying at the session gate).
	// 中文说明：卖出观察窗的收盘保留分钟数。0 = 关闭（沿用旧行为）。
	// 距当前交易时段结束不足该分钟数时，确认窗自动压缩到剩余预算，进入保留窗即放行，
	// 避免已触发的卖单拖到时段闸门（14:52 等）被整轮拒掉。
	carrierSellConfirmCloseReserveMin = 5.0

	// §SELL-OBS-HOTRELOAD（2026-12-18）：同日 sell_obs 快照的最大年龄（秒）。
	// 0/负数 = 关闭恢复（fail-closed），载体与云端热更 loader 共用同一静态真源。
	carrierSellObsRestoreMaxAgeSec = 600

	// §SELL-EXIT-20261208：保护性腿"触发即成交"报价模式。hit 分支跳过成本地板，
	// 否则跌破成本后挂单仍被抬到成本之上（2026-12-08 皇台酒业实证）。
	carrierTPSellPriceModeHit = "hit"
	carrierSellHitBufferTicks = 1.0
	carrierTPRequoteMaxClear  = 3
	// §SELL-EXIT-20261208：保护腿是否用"对手价"报价。false = 参数级回滚到线价
	// （tp_sell_price_mode 对这三条腿已不生效，不能再当回滚开关）。
	carrierTPSellHitEnabled = true
	// clear 腿解除浮盈前置；true=回退到 12-08 之前的行为。
	carrierTPClearRequireProfit = false

	// §T-TREND / §SEESAW 2026-12-08。
	// W6.3：做 T 失败改市价追回（false＝回到认赔转减仓，会丢筹码）。
	carrierTChaseBack              = true
	carrierTRegimeUseTrend         = true
	carrierTSellCapOffensive       = 20.0
	carrierTSellCapDefensive       = 40.0
	carrierTCarrierCapPctDefensive = 40.0
	// 2026-12-08 owner：跷跷板直接开实盘，不跑影子期。
	carrierSeesawEnabled      = true
	carrierSeesawBandPct      = 2.0
	carrierSeesawSlopeBandPct = 1.0
	carrierSectorMinMembers   = 5
	carrierSectorRpsStrong    = 70.0
	carrierSectorCrowdHot     = 80.0
	carrierSectorBreadthLine  = 0.5

	// §SEESAW-CORRECT-HOLD-ONLY / §IDLE-EXIT / §VWAP-FILL / §SIGNAL-HEAT（2026-12-31）。
	// 两项 seesaw 旋钮只用于云端防守标签资格；三枚执行 cfg 出厂全关，逐字节等价旧行为。
	carrierSeesawDefensiveMinRet5Pct = 0.0
	carrierSeesawBarsMaxLagDays      = 1
)

// 三枚执行层 cfg 为出厂静态地图（只读真源，访问器深拷贝防调用方污染）。
var (
	carrierIdleExitCfg = map[string]interface{}{
		"enabled":                  true,
		"min_hold_days":            5,
		"amp_lookback_days":        5,
		"max_daily_amp_pct":        1.0,
		"high_giveback_pct":        0.2,
		"max_wait_sec":             1800,
		"trail_retr_pct":           0.4,
		"stage2_max_wait_sec":      1800,
		"respect_manual_hold_only": true,
		"stage1_fraction":          0.5,
		"max_attempts":             99,
	}
	carrierVwapFillCfg = map[string]interface{}{
		"enabled":          true,
		"chase_cap_pct":    0.30,
		"quote_max_age_ms": 3000,
		"price_mode":       "ask1",
	}
	carrierSignalHeatCfg = map[string]interface{}{
		"enabled":                true,
		"ttl_sec":                300,
		"max_codes":              20,
		"max_attempts_per_round": 3,
		"retry_cooldown_sec":     30,
		"max_gen_gap":            1,
	}
)

// CarrierSellConfirmRounds 返回卖出观察窗的确认轮数（连续命中多少轮才放行）。
// English: rounds a sell trigger must hold before firing.
func CarrierSellConfirmRounds() int { return carrierSellConfirmRounds }

// CarrierSellConfirmSec 返回卖出观察窗的确认秒数（持续命中多少秒才放行）。
// English: seconds a sell trigger must hold before firing.
func CarrierSellConfirmSec() float64 { return carrierSellConfirmSec }

// CarrierSellConfirmReboundPct 返回观察窗的反弹闸阈值（百分点）。
// English: rebound (percentage points) off the window low that defers a sell.
func CarrierSellConfirmReboundPct() float64 { return carrierSellConfirmReboundPct }

// CarrierMarketScaleCeilingMargin 返回盒子自算 market_scale 相对外脑读数的保守折扣。
// English: conservative discount applied to the cloud MarketScale ceiling.
func CarrierMarketScaleCeilingMargin() float64 { return carrierMarketScaleCeilingMargin }

// CarrierBuyRetryImprovePct 返回同票再发买单要求的最小价格改善（百分比）。
// English: minimum price improvement (%) required before re-buying the same symbol.
func CarrierBuyRetryImprovePct() float64 { return carrierBuyRetryImprovePct }

// CarrierBuyRetryMaxPerDay 返回同一只票当日买单次数上限（含第一次）。
// English: hard cap on buy attempts per symbol per trading day.
func CarrierBuyRetryMaxPerDay() int { return carrierBuyRetryMaxPerDay }

// CarrierPendingReserveAmount 返回在途买单占款估算（元）；order_amount_cap 归零后
// 占款不再借用单笔帽，改由这枚数独立表达。
// English: money (CNY) reserved for in-flight buy orders until they fill or cancel.
func CarrierPendingReserveAmount() float64 { return carrierPendingReserveAmount }

// §TP-LADDER-20261124 两段式止盈阶梯的出厂值（owner 2026-11-24 九条裁决）。
//
// 口径：旧载体只有一条 `take_profit_ratio=1.05` 的**全平**腿，命中即清仓、不看战法、
// 不看涨停、无观察窗（今天 002579/000678/000009 都在 +7%~+14% 被一刀切清掉）。
// 现在换成：Stage 0 按各战法自己的止盈点卖**一半**；Stage 1 剩余跟着**峰值**走，
// 回吐到线再清。没有战法止盈点的票（`fac_*` 占绝大多数）走"峰值回撤"两档。
//
// 单位（这里最容易出岔，别混）：
//   - `...TakeProfitPct` 与 `...GivebackPP`、`...PeakArmPct` 是**百分点**（30 表示 +30%）；
//   - `...RetrPct` 是**相对峰值价的百分比**（3 表示从最高价回落 3%，不是 3 个百分点）。
//
// 为什么有 TP 的票 Stage 1 用"百分点回吐"而不是"相对峰值价回撤"：owner 说的
// 「30% 掉到 25% 清」在相对峰值价口径下只有 3.85% 的回撤，永远够不到 5% 的清仓线——
// 两句话本来就是两种量纲，各用各的才对。
const (
	// 阶梯总闸。false 只停 TP/TT 两条腿（-7% 清仓、-4% 减仓、破位照旧），
	// 这是**异常止血**用的开关，不是灰度：本方案按 owner 令实盘直上，没有影子期。
	carrierTPLadderEnabled = true
	// Stage 1 的常量（规则层不许写字面量；0＝Stage 0 用 falsy 判，不需要第二个常量）。
	carrierTPStageHalf = 1
	// Stage 0 卖出的仓位比例（owner 裁决 2："卖一半"）。规则层不许写字面量，所以 0.5
	// 也必须有个家；与 -4% 减仓的 reduce_position_fraction 刻意分开——两个 0.5 是两条腿，
	// 调其中一条不该顺手改掉另一条。
	carrierTPHalfFraction = 0.5
	// §HIGH-CHURN-FIX §13.3（owner 2026-12-03）：建仓不低于两手（单位：手）。
	// 载体 `intent=="new"` 终闸与 Go 最低金额闸同段，不足即拒（不抬量）。
	carrierMinOpenLots = 2
	// 无战法止盈点的票启动阶梯所需的最低**峰值浮盈**（百分点）。
	// 0＝只要峰值站上成本即可；D1 生效前的 0 会让峰值只涨 1.5% 的票武装（11-25 现场：
	// 000415/000680/000735 峰值 +1.49/+1.47/+2.88 个点，在浮亏 2.6~3.8 个点时被卖半）。
	// 2026-12-01 改档后它（3.0）与最低档 half_retr（10cm 的 4%）不再相等，但仍小于三档里的
	// 任何一档、且不 binding（peak_arm 只管"峰值要先站上成本"，不管回撤多少卖半）。
	// 保留 3.0 是为了让"峰值站上成本 3 个点才武装"这条口径在参数文件里看得见，且将来若 D1
	// 判据被放宽，它还会是一条独立的锁（写 0 就不会）。
	carrierTPPeakArmPct = 3.0
	// §14.2（owner 2026-12-10）：峰值回撤三档**统一成 卖半 4% / 清剩余 7%**。
	// 2026-12-01 的 4/6/7 与 7/10/12 两套板宽差异被取消——“卖半要快、清剩余稍远”这条
	// 结构关系保留（4 < 7），但不再按 10cm/20cm/30cm 拉开。20cm/30cm 三键**保留**
	// （载体 `_tp_thresholds` 仍按板宽查键、参数文件与烘参链路不动），只是值与主板相同；
	// 这样回滚只需改回这六个数，不用重新接板宽识别。
	// English: §14.2 unifies peak-retrace bands to 4/7 across all board widths; the
	// 20cm/30cm keys remain (carrier still looks them up) but carry the same values.
	carrierTPTrailHalfRetrPct  = 4.0
	carrierTPTrailClearRetrPct = 7.0
	// 20cm 创业板/科创板：§14.2 起与主板同值（4/7）。
	carrierTPTrailHalfRetrPct20  = 4.0
	carrierTPTrailClearRetrPct20 = 7.0
	// 30cm 北交所（4/8/92 段，复用载体既有的 t_bse_board_prefixes）：§14.2 起同值（4/7）。
	carrierTPTrailHalfRetrPct30  = 4.0
	carrierTPTrailClearRetrPct30 = 7.0
	// 有战法止盈点的票：Stage 1 允许从峰值浮盈回吐这么多**百分点**才清（30→25）。
	carrierTPGivebackPP = 5.0
	// 裁决 7：当日已触发过止盈（TP/TT）的票，当天禁止再加仓/回买。
	carrierTPRebuyBlock = true
	// 裁决 9：龙头止盈点兜底 30%（与纸面的 dragon.TakeProfitPct 出厂 10 刻意不同——
	// 龙头是超短战法，实盘这条腿要的是"封板后别把利润全让回去"）。
	carrierTPDragonTakeProfitPct = 30.0
	// 裁决 9 + owner 2026-11-24 追加：龙头今日封过板、开板这么久仍不回封就清仓。
	// **不要求已过 30%**——「龙头很可能买入的时候已经是龙尾巴了，买入第二天可能就断板」。
	carrierTPDragonOpenNoResealSec = 900.0

	// TP-RISK-20261217: profit protection constraints (Stage 0 half-sale and the
	// Stage 1 hard profit floor). All values are percentages/points as named;
	// 0 disables the individual term. Master switch false restores legacy.
	// 中文说明：浮盈保护约束（Stage 0 卖半附加触发 + Stage 1 保盈锁利地板）。
	// 数值单位按命名：百分比/百分点；单个项置 0 即关闭该项；总闸 false 完全回旧档。
	carrierTPProfitProtectEnabled  = true
	carrierTPProfitGivebackFracPct = 35.0
	carrierTPProfitGivebackCapPP   = 3.0
	carrierTPProfitLockPP          = 1.5
	// 2026-12-30 D1（owner 裁决）：profit-protect / 锁利兜底的武装门槛（峰值浮盈百分点，默认 5.0）。
	// `<=0` 或缺失时回落 `tp_peak_arm_pct`（3.0，保持旧口径可回滚）；原 3.0 只保留给旧 4% 回撤阶梯。
	carrierTPProfitProtectArmPct = 5.0
)

// §HUANGTAI-TP-AUDIT-20261207（owner 裁决 #1/#2/#5）：Stage-0 止盈的成本闸与卖单限价。
//
// 现场：2026-12-07 09:35:35 皇台酒业(000995) 被 v2211 的 Stage-0 止盈以 16.53 卖掉 1000 股，
// 而按 fills 重放的加权成本是 16.6934（实亏 −0.979%）。根因有两层：
//  1. 规则层拿 `tp_open_price`（当前建仓段的首买价）当分母，而重放成本才是真值；
//  2. Stage-0 止盈是唯一跳过 `_confirm_sell` 观察窗的卖出腿，一跳就成交。
//
// 现在成本以云端每轮烘进 `tp_plan[code].cost` 的重放值为准（重放值存在时冻结值只做兜底），
// 并加一道"必须高于成本 + 费用缓冲"的闸；卖单价格改用线价（不是 tick），
// 钳价与涨跌停三级降级放在载体 dispatch（那里同时握有 ContextInfo 与 tick）。
const (
	// 成本闸总闸：true 时 take_profit / take_profit_clear 必须站上"成本 + 费用缓冲"。
	// 关掉它只是回到旧口径（仍以重放成本为分母），不是"允许亏本止盈"的开关。
	carrierTPCostGateEnabled = true
	// 卖出费用缓冲（百分点）：成本 × (1 + buffer/100) 才是允许止盈的最低卖价。
	// 覆盖佣金 + 印花税 + 过户费的合计口径（约 0.08 个百分点），0.1 留一点余量。
	carrierTPFeeBufferPct = 0.1
	// 卖单限价模式：line = 线价（回撤线，且不低于成本 + 缓冲）；rebound = 线价再与
	// 窗口低点反弹价取高。两种模式都**不使用 tick 作价格**（那是 002771 废单的成因）。
	carrierTPSellPriceMode = "line"
	// 同一只票当日止盈重挂次数上限（TPR 短码，与原 TP 分开计数）。
	carrierTPRequoteMax = 2
	// 止盈挂单超过这么久仍未成交，视为需要撤单重挂（秒）。
	carrierTPOrderTimeoutSec = 60.0
	// 止盈重挂短码前缀：与 TP/TT 分开，避免被 `_tp_fired` 计入阶梯已触发。
	carrierTPRequoteCode = "TPR"
)

// STOP-LOSS-RISK-ADAPTIVE 2026-12-17：止损自适应缓冲 / 压力否决 / probe guard / 回补闸。
// 所有键由 internal/config/carrier_knobs.go 统一定义默认值，经 derive 链烘入载体；
// Python 规则层零裸数字，阈值只从 PARAMS 读取。
const (
	// 止损自适应总开关；false = 完整旧行为（直接返回 _shifted_lines 原值，不做 probe 抑制）。
	carrierStopLossAdaptiveEnabled = true
	// 波动率缓冲倍率：buffer_pp = mult * vol_pct（百分点/倍）；<=0 表示缓冲为 0。
	carrierStopLossAdaptiveAtrMult = 0.5
	// ATR 计算使用 bars_closed 末尾多少根日 K；<=0 跳过 ATR，走当日振幅兜底。
	carrierStopLossAdaptiveAtrBars = 5
	// 缓冲绝对上限（百分点），最多外移 1.5pp；<=0 表示不放宽。
	carrierStopLossAdaptiveCapPP = 1.5
	// 压力信号 quorum：已知信号数 < 该值不放宽；命中数 >= 该值取消放宽与 probe guard。
	carrierStopLossStressMinSignals = 2
	// 量能压力阈值：volume_ratio >= 该值且当日跌幅 <= day_pct 记命中。
	carrierStopLossStressVolRatio = 2.0
	// 当日跌幅压力阈值（相对 prev_close 的百分比，负数为跌）。
	carrierStopLossStressDayPct = -1.0
	// 主力资金压力阈值（百分比；优先 flow_today_pct，缺失回退 flow_cap_today_pct）。
	carrierStopLossStressFlowPct = -1.0
	// 相对 VWAP 乖离压力阈值（vwap_dev <= 该值记命中）。
	carrierStopLossStressVwapPct = -1.0
	// 结构 probe guard 子开关；false 表示不做规则层清仓抑制。
	carrierStopLossProbeGuardEnabled = true
	// 相对当日低点回升幅度阈值（百分比），达到即判"下探回升"。
	carrierStopLossProbeReboundPct = 1.0
	// 早盘窗口内允许抑制清仓的超出清仓线深度上限（百分点）；跌深于此仍放行。
	carrierStopLossProbeOpenExtraPP = 1.0
	// 止损/减仓成交（含当日已发单）后当日禁止 new/add 回补；false = 旧行为。
	carrierStopLossRebuyBlock = true
)

// 早盘插针保护窗口（半开区间 [start,end)，HH:MM，复用 rule_window_hit）。
// 空列表表示关闭早盘 probe 条件。使用 [][]string 形态，访问器返回拷贝防止改坏真源。
var carrierStopLossProbeOpenWindows = [][]string{{"09:30", "09:45"}}

// n_shape 拥挤度时段禁买窗口（§NSHAPE-EVENT-QUANT P2-③ 2026-12-24）。
// 空列表表示关闭；元素为北京时间半开区间 [start,end) 的 HH:MM，复用 rule_window_hit。
// 默认 nil/空 = 不改 legacy 行为；访问器返回深拷贝防调用方污染真源。
var carrierNShapeCrowdBlockWindows = [][]string{}

// CarrierTPCostGateEnabled 返回 Stage-0 止盈成本闸总闸。
// English: master switch for the take-profit cost gate.
func CarrierTPCostGateEnabled() bool { return carrierTPCostGateEnabled }

// CarrierTPFeeBufferPct 返回止盈卖价必须覆盖的费用缓冲（百分点）。
// English: fee buffer (percentage points) a take-profit sell must clear above cost.
func CarrierTPFeeBufferPct() float64 { return carrierTPFeeBufferPct }

// CarrierTPSellPriceMode 返回卖单限价模式（line / rebound）。
// English: take-profit sell price mode (line or rebound).
func CarrierTPSellPriceMode() string { return carrierTPSellPriceMode }

// CarrierTPRequoteMax 返回同一只票当日止盈重挂次数上限。
// English: daily cap on take-profit re-quotes per symbol.
func CarrierTPRequoteMax() int { return carrierTPRequoteMax }

// CarrierTPOrderTimeoutSec 返回止盈挂单的陈旧判定秒数。
// English: seconds after which an unfilled take-profit order is stale.
func CarrierTPOrderTimeoutSec() float64 { return carrierTPOrderTimeoutSec }

// CarrierTPRequoteCode 返回止盈重挂短码前缀。
// English: short-code prefix used for take-profit re-quotes.
func CarrierTPRequoteCode() string { return carrierTPRequoteCode }

// CarrierTPProfitProtectEnabled 返回浮盈保护总闸（回吐预算 + 锁利地板）。
// 中文：false 时两条止盈腿完全回到旧 4%/7% 与 tp_giveback_pp 行为。
func CarrierTPProfitProtectEnabled() bool { return carrierTPProfitProtectEnabled }

// CarrierTPProfitGivebackFracPct 返回浮盈回吐预算的比例项（百分比，35.0 = 35%）。
func CarrierTPProfitGivebackFracPct() float64 { return carrierTPProfitGivebackFracPct }

// CarrierTPProfitGivebackCapPP 返回浮盈回吐预算的绝对上限（百分点）。
func CarrierTPProfitGivebackCapPP() float64 { return carrierTPProfitGivebackCapPP }

// CarrierTPProfitLockPP 返回保盈锁利地板（百分点，0 = 关闭锁利线）。
func CarrierTPProfitLockPP() float64 { return carrierTPProfitLockPP }

// CarrierTPProfitProtectArmPct 返回 profit-protect / 锁利兜底的武装门槛（百分点，<=0 回落 tp_peak_arm_pct）。
// English: minimum peak P&L (points) that arms profit-protection and the lock floor.
func CarrierTPProfitProtectArmPct() float64 { return carrierTPProfitProtectArmPct }

// CarrierStopLossAdaptiveEnabled 返回止损自适应总开关。
func CarrierStopLossAdaptiveEnabled() bool { return carrierStopLossAdaptiveEnabled }

// CarrierStopLossAdaptiveAtrMult 返回波动率缓冲倍率（百分点/倍）。
func CarrierStopLossAdaptiveAtrMult() float64 { return carrierStopLossAdaptiveAtrMult }

// CarrierStopLossAdaptiveAtrBars 返回 ATR 计算窗口的日 K 根数。
func CarrierStopLossAdaptiveAtrBars() int { return carrierStopLossAdaptiveAtrBars }

// CarrierStopLossAdaptiveCapPP 返回缓冲绝对上限（百分点）。
func CarrierStopLossAdaptiveCapPP() float64 { return carrierStopLossAdaptiveCapPP }

// CarrierStopLossStressMinSignals 返回压力信号 quorum 阈值。
func CarrierStopLossStressMinSignals() int { return carrierStopLossStressMinSignals }

// CarrierStopLossStressVolRatio 返回量能压力阈值。
func CarrierStopLossStressVolRatio() float64 { return carrierStopLossStressVolRatio }

// CarrierStopLossStressDayPct 返回当日跌幅压力阈值（百分比）。
func CarrierStopLossStressDayPct() float64 { return carrierStopLossStressDayPct }

// CarrierStopLossStressFlowPct 返回主力资金压力阈值（百分比）。
func CarrierStopLossStressFlowPct() float64 { return carrierStopLossStressFlowPct }

// CarrierStopLossStressVwapPct 返回 VWAP 乖离压力阈值（百分比）。
func CarrierStopLossStressVwapPct() float64 { return carrierStopLossStressVwapPct }

// CarrierStopLossProbeGuardEnabled 返回结构 probe guard 子开关。
func CarrierStopLossProbeGuardEnabled() bool { return carrierStopLossProbeGuardEnabled }

// CarrierStopLossProbeReboundPct 返回相对当日低点回升幅度阈值（百分比）。
func CarrierStopLossProbeReboundPct() float64 { return carrierStopLossProbeReboundPct }

// CarrierStopLossProbeOpenWindows 返回早盘 probe 保护窗口的拷贝（防调用方改坏真源）。
func CarrierStopLossProbeOpenWindows() [][]string {
	out := make([][]string, 0, len(carrierStopLossProbeOpenWindows))
	for _, window := range carrierStopLossProbeOpenWindows {
		row := make([]string, len(window))
		copy(row, window)
		out = append(out, row)
	}
	return out
}

// CarrierNShapeCrowdBlockWindows 返回 n_shape 拥挤度时段禁买窗口的深拷贝（空时返回非 nil 空切片保证 JSON []）。
func CarrierNShapeCrowdBlockWindows() [][]string {
	out := make([][]string, 0, len(carrierNShapeCrowdBlockWindows))
	for _, window := range carrierNShapeCrowdBlockWindows {
		row := make([]string, len(window))
		copy(row, window)
		out = append(out, row)
	}
	return out
}

// CarrierStopLossProbeOpenExtraPP 返回早盘窗口超额崩跌阈值（百分点）。
func CarrierStopLossProbeOpenExtraPP() float64 { return carrierStopLossProbeOpenExtraPP }

// CarrierStopLossRebuyBlock 返回止损后当日禁止回补的开关。
func CarrierStopLossRebuyBlock() bool { return carrierStopLossRebuyBlock }

// CarrierTPLadderEnabled 返回止盈阶梯总闸（异常止血用）。
// English: master switch for the two-stage take-profit ladder.
func CarrierTPLadderEnabled() bool { return carrierTPLadderEnabled }

// CarrierTPStageHalf 返回 Stage 1 的阶段编号。
// English: stage number that means "half already sold".
func CarrierTPStageHalf() int { return carrierTPStageHalf }

// CarrierTPHalfFraction 返回 Stage 0 卖出的仓位比例（0.5＝卖一半）。
// English: fraction of the position sold at the strategy take-profit point.
func CarrierTPHalfFraction() float64 { return carrierTPHalfFraction }

// CarrierMinOpenLots §HIGH-CHURN-FIX §13.3：建仓最低手数（owner 2026-12-03：不低于两手）。
// 只约束 intent=="new"；add/reduce/t_leg 不受此闸（加仓金额语义由 13.2 与 min_order_amount 管）。
func CarrierMinOpenLots() int { return carrierMinOpenLots }

// CarrierTPPeakArmPct 返回无战法止盈点的票启动阶梯所需的最低峰值浮盈（百分点）。
// English: minimum peak P&L (points) before the retrace ladder may arm.
func CarrierTPPeakArmPct() float64 { return carrierTPPeakArmPct }

// CarrierTPTrailHalfRetrPct 返回 10cm 主板"卖一半"的峰值回撤（相对峰值价 %）。
// English: peak retrace (%) that triggers the half sale on main-board names.
func CarrierTPTrailHalfRetrPct() float64 { return carrierTPTrailHalfRetrPct }

// CarrierTPTrailClearRetrPct 返回 10cm 主板"清剩余"的峰值回撤（相对峰值价 %）。
// English: peak retrace (%) that clears the rest on main-board names.
func CarrierTPTrailClearRetrPct() float64 { return carrierTPTrailClearRetrPct }

// CarrierTPTrailHalfRetrPct20 返回 20cm 创业板/科创板"卖一半"的峰值回撤。
// English: half-sale peak retrace (%) on ChiNext/STAR names.
func CarrierTPTrailHalfRetrPct20() float64 { return carrierTPTrailHalfRetrPct20 }

// CarrierTPTrailClearRetrPct20 返回 20cm 创业板/科创板"清剩余"的峰值回撤。
// English: clear peak retrace (%) on ChiNext/STAR names.
func CarrierTPTrailClearRetrPct20() float64 { return carrierTPTrailClearRetrPct20 }

// CarrierTPTrailHalfRetrPct30 返回 30cm 北交所"卖一半"的峰值回撤。
// English: half-sale peak retrace (%) on Beijing Stock Exchange names.
func CarrierTPTrailHalfRetrPct30() float64 { return carrierTPTrailHalfRetrPct30 }

// CarrierTPTrailClearRetrPct30 返回 30cm 北交所"清剩余"的峰值回撤。
// English: clear peak retrace (%) on Beijing Stock Exchange names.
func CarrierTPTrailClearRetrPct30() float64 { return carrierTPTrailClearRetrPct30 }

// CarrierTPGivebackPP 返回有战法止盈点的票 Stage 1 允许的浮盈回吐（百分点）。
// English: peak-P&L give-back (points) allowed before clearing the rest.
func CarrierTPGivebackPP() float64 { return carrierTPGivebackPP }

// CarrierTPRebuyBlock 返回"当日止盈过的票禁止再买"是否生效。
// English: block same-day re-buys of a name that took profit today.
func CarrierTPRebuyBlock() bool { return carrierTPRebuyBlock }

// CarrierTPDragonTakeProfitPct 返回龙头战法的载体止盈点（百分点，账号显式值优先）。
// English: carrier-side dragon take-profit point (points); an explicit account value wins.
func CarrierTPDragonTakeProfitPct() float64 { return carrierTPDragonTakeProfitPct }

// CarrierTPDragonOpenNoResealSec 返回龙头开板不回封多久判清仓（秒）。
// English: seconds off the limit-up board before the dragon leg clears.
func CarrierTPDragonOpenNoResealSec() float64 { return carrierTPDragonOpenNoResealSec }

// CarrierTPDragonReturnTakeProfitPct 返回龙回头战法的止盈点（百分点）——转调账号级策略出厂表
// （`DragonReturn.TakeProfitPct` 是**小数** 0.25，这里只做单位换算 ×100，不产生新数）。
// English: dragon-return take-profit point; the strategy config stores 0.25, this is the same number as points.
func CarrierTPDragonReturnTakeProfitPct() float64 {
	return DefaultStrategyConfig().DragonReturn.TakeProfitPct * 100
}

// §SELL-LEG-GUARD-20261201 信号位移旋钮（owner 2026-12-01 裁决，D-7）。
//
// 口径：做多信号**调高止盈点、调低止损/减仓点**（让利润跑）；做空信号**调低止盈点、
// 调高止损/减仓点**（早落袋、早离场）。这是"把线搬到别处"，不是"越了线还不出"——
// 后者是延持（`MaxExtends`），已随本批退役（D-8）。
//
// 六枚一律是**正数量级**，方向由 `dir`（+1 做多 / −1 做空 / 0 无信号）承载，
// 统一成 `XEff = X + dir*ΔX`。拆成 bull/bear 两份符号是方向写反的唯一根源，刻意不拆。
//
// 与云端 `DisciplineConfig` 的同名键是同一组数（云端由 `sellParamsOf` 读，载体由烘参读），
// 本处只放**载体侧形态**的那一份，值由 `derive_carrier_params` 从
// `internal/config/carrier_knobs.go` 打出来，Python 侧一个数都不许再写。
const (
	// 止盈点位移（百分点）：做多 15→18，做空 15→12。
	carrierSigShiftTPPts = 3.0
	// 清仓线位移（百分点）：做多 −7→−8，做空 −7→−6。单独封顶见 carrierSigShiftSLCapPts。
	carrierSigShiftSLPts = 1.0
	// 减仓线位移（百分点）：做多 −4→−5，做空 −4→−3。
	carrierSigShiftReducePts = 1.0
	// 峰值回撤容忍位移（百分点）：做多 7→8，做空 7→6。
	carrierSigShiftPBPts = 1.0
	// D-6：清仓线位移单独封顶 1 个百分点（四板统一，不按板宽分档）。
	// 敢让清仓线参与位移的唯一理由是幅度被封死：单笔最大亏损 7%→8%，而不是
	// "清仓线变成第二个止盈"。这条必须写进 PROGRESS，否则三个月后有人会拿
	// 2026-11-20 的旧裁决「做多信号压不过清仓线」把它当 bug 改回去。
	carrierSigShiftSLCapPts = 1.0
	// 位移总量硬上限（任何一条线都不得超出）。
	carrierSigShiftMaxPts = 3.0
	// 做多信号新鲜度窗口（秒）。**0＝复用 `sell_signal_max_age_sec`（默认 300）**——两者说的是
	// 同一件事（"这条信号还算不算新鲜"），分两把尺只会造出"位移认、观察窗不认"的错位。
	// 之所以仍把它当第 7 枚键导出来：D-7 的口径是"7 枚全走 derive 链"，少一枚就会让
	// `UNHOUSED=0` 变成一句空话（那条闸只看得见被导出的键）。
	carrierSigShiftSignalMaxAgeSec = 0
)

// CarrierSigShiftTPPts 返回止盈点位移量（百分点，正数）。
// English: take-profit line shift in percentage points (positive magnitude).
func CarrierSigShiftTPPts() float64 { return carrierSigShiftTPPts }

// CarrierSigShiftSLPts 返回清仓线位移量（百分点，正数）。
// English: clear-line shift in percentage points (positive magnitude).
func CarrierSigShiftSLPts() float64 { return carrierSigShiftSLPts }

// CarrierSigShiftReducePts 返回减仓线位移量（百分点，正数）。
// English: trim-line shift in percentage points (positive magnitude).
func CarrierSigShiftReducePts() float64 { return carrierSigShiftReducePts }

// CarrierSigShiftPBPts 返回峰值回撤容忍的位移量（百分点，正数）。
// English: peak-retrace tolerance shift in percentage points (positive magnitude).
func CarrierSigShiftPBPts() float64 { return carrierSigShiftPBPts }

// CarrierSigShiftSLCapPts 返回清仓线位移的单独封顶（百分点，D-6）。
// English: D-6 cap on the clear-line shift alone (percentage points).
func CarrierSigShiftSLCapPts() float64 { return carrierSigShiftSLCapPts }

// CarrierSigShiftMaxPts 返回位移总量的硬上限（百分点）。
// English: hard ceiling on any single line's shift (percentage points).
func CarrierSigShiftMaxPts() float64 { return carrierSigShiftMaxPts }

// CarrierSigShiftSignalMaxAgeSec 返回做多信号新鲜度窗口（秒）；**0＝复用
// `sell_signal_max_age_sec`**（载体侧读到 0 时按后者兜底，再缺则用 300）。
// English: freshness window for the bull signal in seconds; 0 means "reuse
// sell_signal_max_age_sec".
func CarrierSigShiftSignalMaxAgeSec() int { return carrierSigShiftSignalMaxAgeSec }

// §SIGNAL-PRICE-DERIVE-20261203 卖出线的比例形态（成交归因反推信号价用）。
//
// 载体烘参里的 `stop_loss_ratio` / `reduce_position_ratio` 此前只有 Python 默认表一处主人
// （`qmt_gateway/local_executor.py` 的 PARAMS_DEFAULT），Go 与云端都没有可读的同一枚数。
// 云端要按"载体真正用的那条线"反推成交信号价时，只能去读参数文件——那是第二本账：
// 改这里不会动那个文件，改那个文件也不会有任何东西会响（本仓反复锤过的双账形态）。
//
// 现在两枚都转调 `DefaultDisciplineConfig()` 的百分点（清仓 7 / 减仓 4），与云端卖出链
// `sellParamsOf` 读的是同一组出厂值；`derive_carrier_params` 再把同一份数烘进参数文件。
// 注意这是**载体形态**（相对成本的乘子，1 表示不亏），不是百分点本身。
const carrierPctScale = 100.0

// CarrierPctScale 返回百分点换算标度（100）。导出给"按线推价"这类需要把
// `tp_pct`/`giveback_pp` 这类百分点折成比率的调用方，避免那边再写一个 100.0。
// English: percentage-point scale (100), exported so line-price derivations reuse it.
func CarrierPctScale() float64 { return carrierPctScale }

// CarrierStopLossRatio 返回清仓线的价格比例（0.93＝−7%）。
// English: price ratio of the clear line (0.93 means −7%).
func CarrierStopLossRatio() float64 {
	return (carrierPctScale - DefaultDisciplineConfig().StopLossPct) / carrierPctScale
}

// CarrierReduceRatio 返回减仓线的价格比例（0.96＝−4%）。
// English: price ratio of the trim line (0.96 means −4%).
func CarrierReduceRatio() float64 {
	return (carrierPctScale - DefaultDisciplineConfig().ReducePct) / carrierPctScale
}

// §SELL-LEG-GUARD-20261201 载体的结构常量（与六枚位移量同走 derive 链）。
// 规则层有一条"不许出现裸数字"的硬闸：方向值与出厂新鲜度窗口也必须从烘参读，
// 否则 Python 侧就成了第二份阈值真源。这三个方向值与 Go `signalLineShift` 的
// `dir` 完全同义；300 是 `sellParamsOf` 的 `bullMaxAge` 出厂值。
const (
	carrierSigShiftDirLong        = 1
	carrierSigShiftDirShort       = -1
	carrierSigShiftDirNone        = 0
	carrierSellSignalMaxAgeSecDef = 300
)

// CarrierSigShiftDirLong 返回做多方向值（+1）。
func CarrierSigShiftDirLong() int { return carrierSigShiftDirLong }

// CarrierSigShiftDirShort 返回做空方向值（−1）。
func CarrierSigShiftDirShort() int { return carrierSigShiftDirShort }

// CarrierSigShiftDirNone 返回无信号方向值（0）。
func CarrierSigShiftDirNone() int { return carrierSigShiftDirNone }

// CarrierSellSignalMaxAgeSecDefault 返回信号新鲜度出厂窗口（秒）。
func CarrierSellSignalMaxAgeSecDefault() int { return carrierSellSignalMaxAgeSecDef }

// §SIDE-POLICY-20261124 熊市左右侧比例与牛市镜像剧本的载体出厂旋钮。
// 数值只在此处定义，载体规则层必须从 PARAMS 读；缺键时按方案弃权，不写兜底常量。
const (
	carrierSidePolicyEnabledDefault = false
	carrierSideFlowStrongDelta      = 0.50
	carrierSideFlowSlopeStep        = 0.15
	carrierSideFlowPMDelta          = 0.20
	carrierSideGapHighPct           = 1.00
	carrierSideGapLowPct            = -1.00
	carrierSidePMIndexDropPct       = -1.00
	carrierSidePMIndexRisePct       = 1.00
	carrierSideBearTargetL1         = 0.85
	carrierSideBearTargetL2         = 0.70
	carrierSideBullTargetL1         = 1.05
	carrierSideBullTargetL2         = 1.10
	carrierSideBullTargetL3         = 1.15
	carrierSideWeightLo             = 0.80
	carrierSideWeightHi             = 1.20
	carrierSideLeftScoreFloor       = 80.0
	carrierSideLeftScoreMargin      = 10.0
	carrierSideLeftStableRounds     = 2
	carrierSideLeftStableGapSec     = 60.0
	carrierSideLeftStableMaxDrop    = 2.0
	carrierSidePMCheckFrom          = "13:00"
	carrierSidePMBlockUntil         = "14:00"
	carrierSideBucketMinutes        = 30
	// 落库板块合计作为侧策略备选读数时的最大 age（秒）。
	// 超过它就重新 fail-closed 到冷启动；900=15 分钟，是 owner 推荐口径的保守默认。
	carrierSideAggMaxAgeSec = 900
	// 大盘腿失败计数的时间窗（秒）。成功不清零，只让窗口过期淘汰旧失败；
	// 否则 50% 占空比的时通时断会让"连续失败 2 轮"永远锁不上（2026-11-27 事故 E）。
	carrierSideProxyMissWindowSec    = 600
	carrierSidePolicyTTLSec          = 2700.0
	carrierSideFreshnessHeartbeatSec = 1200.0
	// D6-a 2026-11-25：极强右侧回买。margin 是**分数点**（阈值 + 15 分），不是百分比。
	// owner 2026-11-25 裁决「极强选 A，默认开」⇒ On = true（显式写 false 才是退路）。
	// 它只解 tp_rebuy_block 这一条：same_symbol_day 与 bear L1 的 side_policy_no_new
	// 都排在它外面/后面，穿透不出去（§239 有负锁）。
	carrierSideRightRebuyOn     = true
	carrierSideRightRebuyMargin = 15.0
	// D7 2026-11-25：动态目标的分时释放阶梯。owner 2026-11-25 裁决「默认开」⇒ On = true。
	// 数值全是「MS 派生目标的百分比」，单位是倍率（0.70 = 70%），不是百分数。
	//
	// ★ 2026-12-02 owner 裁决（覆盖 11-25 的牛熊对称分时）：**牛市不看钟点，恒 1.15**。
	// 原话「牛熊由净流入+量能定，不是按时段定」，且「总的动态仓位还是要跟 ramp 有关系」。
	// 所以 bull 只有**一格**（1.15，可以穿透 ceiling 到总资产的 115%，实际仍受可用现金约束），
	// 不再有 AM/PM 两档；bear 保持分时（0.35 → 0.50 → full_at 后 1.0）——低开那半天
	// 本来就是"先别把仓位打满"的场景，而牛市上午 70% 曾让 09:30–13:00 的强信号白白踏空。
	carrierSideRampOn   = true
	carrierSideRampBull = 1.15
	// bull 档的合法上限（表校验用；1.15 大于 1 是**有意**的，bear 那两格仍必须 ≤1）。
	carrierSideRampBullMax = 1.50
	// 2026-11-25 owner 修正：开盘默认熊市放 35% 动态仓位（0.30 是中间稿，已放宽）。
	carrierSideRampBearAM    = 0.35
	carrierSideRampBearPM    = 0.50
	carrierSideRampPMCheckAt = "13:00"
	carrierSideRampFullAt    = "14:00"
)

// CarrierSidePolicyEnabledDefault 返回侧策略总闸的出厂值；账号 runtime 显式值优先。
func CarrierSidePolicyEnabledDefault() bool { return carrierSidePolicyEnabledDefault }

// CarrierSideFlowStrongDelta 返回强净流入/强净流出的归一阈值。
func CarrierSideFlowStrongDelta() float64 { return carrierSideFlowStrongDelta }

// CarrierSideFlowSlopeStep 返回每 30 分钟斜率触发档。
func CarrierSideFlowSlopeStep() float64 { return carrierSideFlowSlopeStep }

// CarrierSideFlowPMDelta 返回 13:00 累计净流入强度变化阈值。
func CarrierSideFlowPMDelta() float64 { return carrierSideFlowPMDelta }

// CarrierSideGapHighPct 返回 09:30 高开阈值（百分点）。
func CarrierSideGapHighPct() float64 { return carrierSideGapHighPct }

// CarrierSideGapLowPct 返回 09:30 低开阈值（百分点）。
func CarrierSideGapLowPct() float64 { return carrierSideGapLowPct }

// CarrierSidePMIndexDropPct 返回 13:00 指数大跌阈值（百分点）。
func CarrierSidePMIndexDropPct() float64 { return carrierSidePMIndexDropPct }

// CarrierSidePMIndexRisePct 返回牛市镜像的指数大涨确认阈值（百分点）；只分档，不新增准入硬闸。
func CarrierSidePMIndexRisePct() float64 { return carrierSidePMIndexRisePct }

// CarrierSideBearTargetL1 返回 bear 收紧第一档目标乘子。
func CarrierSideBearTargetL1() float64 { return carrierSideBearTargetL1 }

// CarrierSideBearTargetL2 返回 bear 收紧第二档目标乘子。
func CarrierSideBearTargetL2() float64 { return carrierSideBearTargetL2 }

// CarrierSideBullTargetL1 返回 bull 放宽第一档目标乘子。
func CarrierSideBullTargetL1() float64 { return carrierSideBullTargetL1 }

// CarrierSideBullTargetL2 返回 bull 放宽第二档目标乘子。
func CarrierSideBullTargetL2() float64 { return carrierSideBullTargetL2 }

// CarrierSideBullTargetL3 返回 bull 放宽第三档目标乘子。
func CarrierSideBullTargetL3() float64 { return carrierSideBullTargetL3 }

// CarrierSideWeightLo 返回最终单笔权重下限。
func CarrierSideWeightLo() float64 { return carrierSideWeightLo }

// CarrierSideWeightHi 返回最终单笔权重上限。
func CarrierSideWeightHi() float64 { return carrierSideWeightHi }

// CarrierSideLeftScoreFloor 返回强左侧信号分数地板。
func CarrierSideLeftScoreFloor() float64 { return carrierSideLeftScoreFloor }

// CarrierSideLeftScoreMargin 返回强左侧超过规则阈值的最小分差。
func CarrierSideLeftScoreMargin() float64 { return carrierSideLeftScoreMargin }

// CarrierSideLeftStableRounds 返回强左侧连续观察轮数。
func CarrierSideLeftStableRounds() int { return carrierSideLeftStableRounds }

// CarrierSideLeftStableGapSec 返回强左侧最小观察间隔（秒）。
func CarrierSideLeftStableGapSec() float64 { return carrierSideLeftStableGapSec }

// CarrierSideLeftStableMaxDrop 返回强左侧连续观察允许的最大分数回落。
func CarrierSideLeftStableMaxDrop() float64 { return carrierSideLeftStableMaxDrop }

// CarrierSidePMCheckFrom 返回午后检查起点。
func CarrierSidePMCheckFrom() string { return carrierSidePMCheckFrom }

// CarrierSidePMBlockUntil 返回 no-new latch 终点。
func CarrierSidePMBlockUntil() string { return carrierSidePMBlockUntil }

// CarrierSideBucketMinutes 返回资金流固定桶长（分钟）。
func CarrierSideBucketMinutes() int { return carrierSideBucketMinutes }

// CarrierSideAggMaxAgeSec 返回落库板块合计备选读数的最大 age（秒）。
func CarrierSideAggMaxAgeSec() int { return carrierSideAggMaxAgeSec }

// CarrierSideProxyMissWindowSec 返回大盘腿失败计数的时间窗（秒）。
func CarrierSideProxyMissWindowSec() int { return carrierSideProxyMissWindowSec }

// CarrierSidePolicyTTLSec 返回进攻态新鲜度 TTL（秒）。
func CarrierSidePolicyTTLSec() float64 { return carrierSidePolicyTTLSec }

// CarrierSideFreshnessHeartbeatSec 返回进攻态新鲜度心跳（秒）。
func CarrierSideFreshnessHeartbeatSec() float64 { return carrierSideFreshnessHeartbeatSec }

// CarrierSideRightRebuyEnabled 返回 D6-a 极强右侧回买总闸（缺省开，显式 false 才是退路）。
// English: master switch for the strong-right-entry rebuy escape hatch (D6-a).
func CarrierSideRightRebuyEnabled() bool { return carrierSideRightRebuyOn }

// CarrierSideRightRebuyMargin 返回 D6-a 的"极强"分差（**分数点**，不是百分比）。
// English: score margin above the rule threshold that counts as "extremely strong".
func CarrierSideRightRebuyMargin() float64 { return carrierSideRightRebuyMargin }

// CarrierSideRampEnabled 返回 D7 分时释放总闸（缺省开，显式 false 才是退路）。
// English: master switch for the time-of-day release ramp (D7).
func CarrierSideRampEnabled() bool { return carrierSideRampOn }

// CarrierSideRampBull 返回牛市释放倍率（owner 2026-12-02：不看钟点，恒 1.15）。
// English: bull release factor; time-of-day independent since 2026-12-02.
func CarrierSideRampBull() float64 { return carrierSideRampBull }

// CarrierSideRampBullMax 返回 bull 档的合法上限（表校验用；1.15 > 1 是有意的）。
func CarrierSideRampBullMax() float64 { return carrierSideRampBullMax }

// CarrierSideRampBearAM 返回熊市上午档。
// English: bear morning ramp factor.
func CarrierSideRampBearAM() float64 { return carrierSideRampBearAM }

// CarrierSideRampBearPM 返回熊市 13:00 无坏信号后的档位（上午档 + 15 个点）。
// English: bear post-13:00 factor when no bad signal is latched.
func CarrierSideRampBearPM() float64 { return carrierSideRampBearPM }

// CarrierSideRampPMCheckAt 返回午后检查起点（HH:MM）。
// English: afternoon check start time.
func CarrierSideRampPMCheckAt() string { return carrierSideRampPMCheckAt }

// CarrierSideRampFullAt 返回无条件满额时刻（HH:MM）。
// English: time after which the ramp is 1.0 unconditionally.
func CarrierSideRampFullAt() string { return carrierSideRampFullAt }

// §BUY-PENDING-ENTRY-20261126 买入侧四枚（owner 2026-11-26 裁决）。
// 起因是 2026-11-26 09:33 两笔买入合计 39,198 超出动态目标 21,173：
// 柜台 ORDER 行尺寸字段未填时被整行丢弃 ⇒ 第二笔拿不到"已占用"。
// 四枚都只影响**买入侧准入**，不碰卖出链、不碰 T 腿额度。
const (
	// 进程内买单账：柜台连行都还没有时，等这么久才允许判死（秒）。
	carrierOpenBuysGraceSec = 120.0
	// 确认窗的最小**真实时间跨度**（秒）。轮数够了但时间没到，继续等。
	carrierBuyConfirmMinSpanSec = 180.0
	// 信号断档超过这么久 ⇒ 确认窗从零开始（秒）。
	carrierBuyConfirmResetSec = 300.0
	// last <= vwap×(1-pct) 时跳过本笔（不追刀）。缺省开；显式 false 是退路。
	carrierEntryPullbackChaseGuard = true
)

// §SIDE-FLOW-PROXY-20261126 资金流替补与早释五枚（owner 2026-11-26 裁决）。
// 起因是 2026-11-26 大盘 fflow 腿间歇失败 ⇒ sideFlow 样本 90 s 后过期 ⇒
// 侧策略整天回 cold_start_bear ⇒ 动态目标被压在 35%。
const (
	// 大盘腿弃权时用「板块合计净流入」当替补样本。
	carrierSideFlowProxyEnabled = true
	// 大盘腿连续失败几轮后锁定替补（当日不切回，防源抖动清桶）。
	carrierSideFlowProxyAfterRounds = 2
	// 冷启动期「净流入 + 放量」早释腿总闸。
	carrierSideInflowReversalEnabled = true
	// 放量下限（vol_surge_delta ≥ 1.0 即放量态，与 VolSurgeDeltaOf 同源）。
	carrierSideInflowVolMin = 1.0
	// 释放后净流入跌破此值 ⇒ 当日回落（不再释放）。
	carrierSideInflowFadeDelta = 0.20
)

// CarrierOpenBuysGraceSec 返回进程内买单账的判死等待秒数。
// English: seconds a process-local open-buy entry may wait before it is considered dead.
func CarrierOpenBuysGraceSec() float64 { return carrierOpenBuysGraceSec }

// CarrierBuyConfirmMinSpanSec 返回买入确认窗的最小真实时间跨度（秒）。
// English: minimum wall-clock span (seconds) for the two-round buy confirmation window.
func CarrierBuyConfirmMinSpanSec() float64 { return carrierBuyConfirmMinSpanSec }

// CarrierBuyConfirmResetSec 返回确认窗断档重置秒数。
// English: signal gap (seconds) after which the confirmation window restarts from zero.
func CarrierBuyConfirmResetSec() float64 { return carrierBuyConfirmResetSec }

// CarrierEntryPullbackChaseGuard 返回"不追刀"闸是否生效。
// English: skip the buy when the last price is already below the pullback target.
func CarrierEntryPullbackChaseGuard() bool { return carrierEntryPullbackChaseGuard }

// CarrierSideFlowProxyEnabled 返回资金流替补腿总闸。
// English: use the sector-aggregate inflow as a stand-in when the market leg fails.
func CarrierSideFlowProxyEnabled() bool { return carrierSideFlowProxyEnabled }

// CarrierSideFlowProxyAfterRounds 返回大盘腿连续失败几轮后锁定替补。
// English: consecutive market-leg failures before the proxy source is latched for the day.
func CarrierSideFlowProxyAfterRounds() int { return carrierSideFlowProxyAfterRounds }

// CarrierSideInflowReversalEnabled 返回冷启动期早释腿总闸。
// English: master switch for the cold-start early-release leg.
func CarrierSideInflowReversalEnabled() bool { return carrierSideInflowReversalEnabled }

// CarrierSideInflowVolMin 返回早释所需的放量下限（vol_surge_delta）。
// English: minimum volume-surge delta required by the early-release leg.
func CarrierSideInflowVolMin() float64 { return carrierSideInflowVolMin }

// CarrierSideInflowFadeDelta 返回释放后回落的净流入阈值。
// English: normalized inflow level below which the early release is taken back.
func CarrierSideInflowFadeDelta() float64 { return carrierSideInflowFadeDelta }

// §T-LEG-F3-20261125 上市天数闸的自动切换旋钮（owner 2026-11-25 裁决「先 A 后 B」）。
//
// A 档 = 闸显式关（floor 0），B 档 = 闸开（floor = t_min_listed_days）。
// 切换判据是**数据覆盖**：`list_date` 是静态字段，补一次就永远对，
// 所以"观察期"在数据侧没有意义（方案 §10 F3）。覆盖读不到 ⇒ 留在 A 档并在
// 读数里点名（`off(auto cov=na)`）——看不见不等于放行。
const (
	carrierTListedDaysAuto           = true
	carrierTListedDaysCoverageMinPct = 95.0
)

// CarrierTListedDaysAuto 返回上市天数闸是否按数据覆盖自动切换（缺省开）。
// English: whether the listed-days gate is switched by data coverage.
func CarrierTListedDaysAuto() bool { return carrierTListedDaysAuto }

// CarrierTListedDaysCoverageMinPct 返回切到 B 档所需的最小 list_date 覆盖率（%）。
// English: minimum list_date coverage (percent) required to enable the gate.
func CarrierTListedDaysCoverageMinPct() float64 { return carrierTListedDaysCoverageMinPct }

// §PORT-SELL-GUARD-20261201 移植卖出腿的两道减速闸（owner 2026-12-01 裁决）。
//
// 为什么需要它：移植腿（`rules_form` / `rules_factor` / `rules_ladder` 里除豁免外的
// 全部 kind）的卖出数量是 `_f_sell_qty` 给的**整仓**，它们只判"该不该走"，不看
// "这笔卖出有没有赚"、也不看"现价是不是正贴着当日最低"。2026-12-01 现场
// 000088 就是被 `high_churn` 在当日最低价附近整仓清掉的（成本 4.51 / 卖价 4.44）。
//
// 两条闸都**只降速、不否掉**：浮盈不足降级半仓（还有一半继续跟），贴着最低点
// 先延后几轮（跌势里别把筹码一次交在最低点），超轮数改半仓。真正否掉一笔卖出的
// 权力仍只在战法本身和云端裁决内核手里。
const (
	// 整仓腿的浮盈闸：pnl_now <= 该值（%）⇒ 降级半仓。0.0 ＝"一分钱没赚就只卖一半"。
	carrierPortSellPnlFloorPct = 0.0
	// 降级后的卖出比例（>0 且 <=1；越界 ⇒ 整条闸弃权，不静默改成整仓）。
	carrierPortSellHalfFraction = 0.5
	// 位置闸：现价距当日最低 <= 该（%）即视为"砸在低点"，本轮延后不发。
	carrierPortSellNearLowPct = 1.0
	// 位置闸连续延后的轮数上限，超过即改半仓（≈6 分钟，一轮≈60s）。
	carrierPortSellNearLowMaxRounds = 6
)

// carrierPortSellExempt 是**豁免 kind**（D-1 owner 裁决）：龙头战法与龙头的两条衍生腿
// 天生就是"开板就走/退潮就走"，位置闸会把它们拖在最该走的时刻之后。
// `double_bump` **刻意不豁免**（它是形态战法，不是龙头腿）。
var carrierPortSellExempt = []string{"dragon", "dragon_return", "leader_decay", "leader_decay_v2"}

// carrierPortSellHalfKinds 是"整仓卖降级为半仓"的 kind 白名单（2026-12-30 D4 owner 裁决）。
// 命中 kind 的移植全仓卖在 `_port_sell_guard` 近低延后分支之后、盈利闸之前降级为半仓
// （默认只含高换手 `high_churn`；空列表 = 回滚旧行为）。
var carrierPortSellHalfKinds = []string{"high_churn"}

// CarrierPortSellHalfKinds 返回降级半仓的 kind 列表深拷贝（防调用方改坏真源）。
// English: deep-copied list of ported-sell kinds that degrade full exits to half.
func CarrierPortSellHalfKinds() []string {
	out := make([]string, len(carrierPortSellHalfKinds))
	copy(out, carrierPortSellHalfKinds)
	return out
}

// CarrierPortSellPnlFloorPct 返回整仓腿浮盈闸的降级阈值（%，0＝没赚就只卖一半）。
// English: profit floor (percent) below which a whole-position ported sell is halved.
func CarrierPortSellPnlFloorPct() float64 { return carrierPortSellPnlFloorPct }

// CarrierPortSellHalfFraction 返回降级后的卖出比例。
// English: fraction sold when a whole-position ported sell is degraded.
func CarrierPortSellHalfFraction() float64 { return carrierPortSellHalfFraction }

// CarrierPortSellNearLowPct 返回位置闸"贴着当日最低"的判定宽度（%）。
// English: how close (percent) to the day's low counts as "selling at the bottom".
func CarrierPortSellNearLowPct() float64 { return carrierPortSellNearLowPct }

// CarrierPortSellNearLowMaxRounds 返回位置闸连续延后的轮数上限（超过改半仓）。
// English: consecutive deferral rounds before the near-low gate degrades to a half sale.
func CarrierPortSellNearLowMaxRounds() int { return carrierPortSellNearLowMaxRounds }

// CarrierPortSellExempt 返回豁免 kind 列表（D-1）。
// English: ported-sell kinds exempt from both gates (dragon family, D-1).
func CarrierPortSellExempt() []string {
	out := make([]string, len(carrierPortSellExempt))
	copy(out, carrierPortSellExempt)
	return out
}

// §SELL-EXIT-20261208 访问器（唯一真源，派生器按名字取值）。
// CarrierSellConfirmResetBufferPct 观察窗回差复位阈值（%）：价格回到线上方这么多才清时钟。
func CarrierSellConfirmResetBufferPct() float64 { return carrierSellConfirmResetBufferPct }

// CarrierSellConfirmRoundsStopLoss 止损腿的确认轮数（1＝首轮即出，只防单笔插针）。
func CarrierSellConfirmRoundsStopLoss() int { return carrierSellConfirmRoundsStopLoss }

// CarrierSellConfirmSecStopLoss 止损腿的最短等待秒数（0＝不额外等待）。
func CarrierSellConfirmSecStopLoss() float64 { return carrierSellConfirmSecStopLoss }

// CarrierSellConfirmRoundsClear 尾随清仓腿的确认轮数。
func CarrierSellConfirmRoundsClear() int { return carrierSellConfirmRoundsClear }

// CarrierSellConfirmSecClear 尾随清仓腿的最短等待秒数。
func CarrierSellConfirmSecClear() float64 { return carrierSellConfirmSecClear }

// CarrierSellConfirmReboundClear 清仓腿的反弹闸（0＝关；该腿本身按 rebound=False 调用）。
func CarrierSellConfirmReboundClear() float64 { return carrierSellConfirmReboundClear }

// CarrierSellConfirmRoundsReduce 减仓腿的确认轮数。
func CarrierSellConfirmRoundsReduce() int { return carrierSellConfirmRoundsReduce }

// CarrierSellConfirmSecReduce 减仓腿的最短等待秒数。
func CarrierSellConfirmSecReduce() float64 { return carrierSellConfirmSecReduce }

// CarrierSellConfirmWindowMin 观察窗的通用分钟数（§CLOUD-BOX-UNIFY ITEM-1，对齐云端 ExitConfirmMin）。
// English: generic sell observation window in minutes (matches cloud ExitConfirmMin).
func CarrierSellConfirmWindowMin() float64 { return carrierSellConfirmWindowMin }

// CarrierSellConfirmWindowMinStopLoss 止损腿的分钟窗（owner 裁定 5 分钟：挡单根影线、又不拖太久）。
// English: stop-loss leg observation window in minutes.
func CarrierSellConfirmWindowMinStopLoss() float64 { return carrierSellConfirmWindowMinStopLoss }

// CarrierSellConfirmWindowMinTakeProfit 止盈卖半腿（kind=take_profit）的分钟窗 10（2026-12-30 owner 裁决）。
// 烘参键名必须是 `sell_confirm_window_min_take_profit`。
// English: take-profit half-sale (kind=take_profit) observation window in minutes.
func CarrierSellConfirmWindowMinTakeProfit() float64 { return carrierSellConfirmWindowMinTakeProfit }

// CarrierSellConfirmWindowMinTrail 移动止盈（"剩余跟峰值"腿，真实 kind=take_profit_clear）的分钟窗 10（2026-12-30 由 15 改）。
// 烘参键名必须是 `sell_confirm_window_min_take_profit_clear`（按真实 kind 名，不是 `_trail`/`_clear`）。
// English: trailing take-profit (kind=take_profit_clear) observation window in minutes.
func CarrierSellConfirmWindowMinTrail() float64 { return carrierSellConfirmWindowMinTrail }

// CarrierSellConfirmWindowCapMin 抗插针硬上限（分钟）：首次命中起最多等这么久，期间不论反弹都放行。
// English: hard anti-spike cap (minutes) on the sell observation window.
func CarrierSellConfirmWindowCapMin() float64 { return carrierSellConfirmWindowCapMin }

// CarrierSellConfirmCloseReserveMin 收盘确认窗时间预算的保留分钟数（0 = 关闭）。
func CarrierSellConfirmCloseReserveMin() float64 { return carrierSellConfirmCloseReserveMin }

// CarrierSellObsRestoreMaxAgeSec 同日 sell_obs 快照恢复的最大年龄（秒，0 = 关闭）。
// English: max age (seconds) of a same-day sell_obs snapshot; zero disables restore.
func CarrierSellObsRestoreMaxAgeSec() int { return carrierSellObsRestoreMaxAgeSec }

// CarrierTPSellPriceModeHit 保护腿"对手价"模式的字面量（导出给烘参，判定用字面量比较）。
func CarrierTPSellPriceModeHit() string { return carrierTPSellPriceModeHit }

// CarrierTPSellHitEnabled 保护腿是否用对手价报价；false＝参数级回滚到线价。
func CarrierTPSellHitEnabled() bool { return carrierTPSellHitEnabled }

// CarrierSellHitBufferTicks 对手价再让几跳（1 跳＝0.01 元）。
func CarrierSellHitBufferTicks() float64 { return carrierSellHitBufferTicks }

// CarrierTPRequoteMaxClear 清仓腿的超时重挂上限（0＝无上限，即旧行为）。
func CarrierTPRequoteMaxClear() int { return carrierTPRequoteMaxClear }

// CarrierTPClearRequireProfit 清仓腿是否仍要求浮盈；true＝回到 2026-12-07 之前。
func CarrierTPClearRequireProfit() bool { return carrierTPClearRequireProfit }

// CarrierTRegimeUseTrend 做 T 准入是否改由个股趋势/板块象限判定；false＝回到大盘状态一票否决。
// CarrierTChaseBack 做 T 价差走坏时是否市价追回（而不是转成战略减仓）。
func CarrierTChaseBack() bool { return carrierTChaseBack }

// CarrierTRegimeUseTrend 做T准入是否改由个股趋势/板块象限判定。
func CarrierTRegimeUseTrend() bool { return carrierTRegimeUseTrend }

// CarrierTSellCapOffensive 进攻池做 T 的日内卖出额度（%）。
func CarrierTSellCapOffensive() float64 { return carrierTSellCapOffensive }

// CarrierTSellCapDefensive 防守池做 T 的日内卖出额度（%）。
func CarrierTSellCapDefensive() float64 { return carrierTSellCapDefensive }

// CarrierTCarrierCapPctDefensive 防守池单票做 T 上限（%，必须同步抬高否则被 30% 静默截断）。
func CarrierTCarrierCapPctDefensive() float64 { return carrierTCarrierCapPctDefensive }

// CarrierSeesawEnabled 攻守跷跷板是否进动作矩阵（默认 false＝只影子）。
func CarrierSeesawEnabled() bool { return carrierSeesawEnabled }

// CarrierSeesawBandPct 跷跷板进入某状态所需的两池相对强度差（%）。
func CarrierSeesawBandPct() float64 { return carrierSeesawBandPct }

// CarrierSeesawSlopeBandPct 跷跷板斜率带（%，用于"正在转向"的判据）。
func CarrierSeesawSlopeBandPct() float64 { return carrierSeesawSlopeBandPct }

// CarrierSeesawDefensiveMinRet5Pct 防守池 5 日中位数必须严格超过的最小收益（%）。
func CarrierSeesawDefensiveMinRet5Pct() float64 { return carrierSeesawDefensiveMinRet5Pct }

// CarrierSeesawBarsMaxLagDays 跷跷板 bars_seq 允许的权威交易日滞后上限。
func CarrierSeesawBarsMaxLagDays() int { return carrierSeesawBarsMaxLagDays }

// cloneCarrierExecCfg 浅拷贝静态执行 cfg 映射（内部值为标量，防调用方污染真源）。
func cloneCarrierExecCfg(src map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// CarrierIdleExitCfg 返回低波持仓分批离场的静态 cfg 副本（默认 enabled=false）。
func CarrierIdleExitCfg() map[string]interface{} { return cloneCarrierExecCfg(carrierIdleExitCfg) }

// CarrierVwapFillCfg 返回 VWAP 有界追价的静态 cfg 副本（默认 enabled=false）。
func CarrierVwapFillCfg() map[string]interface{} { return cloneCarrierExecCfg(carrierVwapFillCfg) }

// CarrierSignalHeatCfg 返回信号热度补位的静态 cfg 副本（默认 enabled=false）。
func CarrierSignalHeatCfg() map[string]interface{} { return cloneCarrierExecCfg(carrierSignalHeatCfg) }

// CarrierSectorMinMembers 板块样本下限（少于它则 state=unknown，不参与判定）。
func CarrierSectorMinMembers() int { return carrierSectorMinMembers }

// CarrierSectorRpsStrong 四象限里"相对强度够强"的 RPS20 分位阈值。
func CarrierSectorRpsStrong() float64 { return carrierSectorRpsStrong }

// CarrierSectorCrowdHot 四象限里"拥挤"的成交额分位阈值。
func CarrierSectorCrowdHot() float64 { return carrierSectorCrowdHot }

// CarrierSectorBreadthLine 板块宽度线（MA20 上方个股占比）。
func CarrierSectorBreadthLine() float64 { return carrierSectorBreadthLine }

// CarrierSectorFactorAmp 板块四象限强度因子的幅度（stock 组第 7 项）。零新数字：直接转调
// SizingConfig 的出厂访问器，所以"Go 出厂改了、载体没跟上"这种漂移在构造上不可能发生。
// English: the sector-factor amplitude, re-exported from the single sizing accessor (no new number).
func CarrierSectorFactorAmp() float64 {
	return DefaultSizingConfig().SectorFactorAmpOf()
}

// §301600-NSHAPE-RISK-T（2026-12-18）：机构级止盈止损 / 加减仓 / 正反 T 的 28 枚旋钮。
// 全部静态阈值，默认关闭（false / 0 / 0.0），关闭态逐字节等价旧行为；唯一真源在此，
// 经 cmd/derive_carrier_params → scripts/derive_carrier_params.py 烘入载体 params。
const (
	// A1 保本锁利：峰值浮盈达到 arm 后，止损线抬到成本 x (1 + extra/100)。
	carrierStopBreakevenEnabled = false
	carrierStopBreakevenArmPct  = 0.0
	carrierStopBreakevenExtraPP = 0.0
	// A2 ATR 自适应回吐带：band = max(floor, mult x vol%)。
	carrierTPTrailAtrEnabled  = false
	carrierTPTrailAtrBars     = 0
	carrierTPTrailAtrMult     = 0.0
	carrierTPTrailAtrFloorPct = 0.0
	carrierTPTrailAtrArmPct   = 0.0
	// A3 放量冲高止盈：量比 / 峰值回撤 / 最低浮盈三条件齐触发半仓止盈。
	carrierTPBlowoffEnabled      = false
	carrierTPBlowoffVolRatio     = 0.0
	carrierTPBlowoffRetrPct      = 0.0
	carrierTPBlowoffMinProfitPct = 0.0
	// B1 盈利加仓（金字塔）。
	carrierAddPyramidEnabled  = false
	carrierAddPyramidArmPct   = 0.0
	carrierAddPyramidMaxTimes = 0
	carrierAddPyramidSizePct  = 0.0
	// B2 亏损禁止加仓。
	carrierAddLossGuardEnabled = false
	carrierAddLossGuardLossPct = 0.0
	// B3 波动自适应早减。
	carrierReduceVolEnabled = false
	carrierReduceVolBars    = 0
	carrierReduceVolMult    = 0.0
	carrierReduceVolFloorPP = 0.0
	carrierReduceVolCapPP   = 0.0
	// C1 T 腿单轮止损。
	carrierTLegStopEnabled = false
	carrierTLegStopPct     = 0.0
	// C2 T 波动自适应点差门槛。
	carrierTSpreadVolEnabled = false
	carrierTSpreadVolMult    = 0.0
	carrierTSpreadVolMaxPct  = 0.0
)

// CarrierStopBreakevenEnabled 返回 A1 保本锁利总闸。
func CarrierStopBreakevenEnabled() bool { return carrierStopBreakevenEnabled }

// CarrierStopBreakevenArmPct 返回 A1 保本武装的峰值浮盈阈值（百分点）。
func CarrierStopBreakevenArmPct() float64 { return carrierStopBreakevenArmPct }

// CarrierStopBreakevenExtraPP 返回 A1 保本线在成本上方多少百分点。
func CarrierStopBreakevenExtraPP() float64 { return carrierStopBreakevenExtraPP }

// CarrierTPTrailAtrEnabled 返回 A2 ATR 回吐带总闸。
func CarrierTPTrailAtrEnabled() bool { return carrierTPTrailAtrEnabled }

// CarrierTPTrailAtrBars 返回 A2 ATR 回吐带日线根数。
func CarrierTPTrailAtrBars() int { return carrierTPTrailAtrBars }

// CarrierTPTrailAtrMult 返回 A2 ATR 倍率。
func CarrierTPTrailAtrMult() float64 { return carrierTPTrailAtrMult }

// CarrierTPTrailAtrFloorPct 返回 A2 回吐带下限（百分点）。
func CarrierTPTrailAtrFloorPct() float64 { return carrierTPTrailAtrFloorPct }

// CarrierTPTrailAtrArmPct 返回 A2 武装阈值（峰值浮盈百分点）。
func CarrierTPTrailAtrArmPct() float64 { return carrierTPTrailAtrArmPct }

// CarrierTPBlowoffEnabled 返回 A3 放量冲高止盈总闸。
func CarrierTPBlowoffEnabled() bool { return carrierTPBlowoffEnabled }

// CarrierTPBlowoffVolRatio 返回 A3 放量量比阈值。
func CarrierTPBlowoffVolRatio() float64 { return carrierTPBlowoffVolRatio }

// CarrierTPBlowoffRetrPct 返回 A3 峰值回撤阈值（百分点）。
func CarrierTPBlowoffRetrPct() float64 { return carrierTPBlowoffRetrPct }

// CarrierTPBlowoffMinProfitPct 返回 A3 触发所需最低浮盈（百分点）。
func CarrierTPBlowoffMinProfitPct() float64 { return carrierTPBlowoffMinProfitPct }

// CarrierAddPyramidEnabled 返回 B1 盈利加仓总闸。
func CarrierAddPyramidEnabled() bool { return carrierAddPyramidEnabled }

// CarrierAddPyramidArmPct 返回 B1 浮盈武装阈值（百分点）。
func CarrierAddPyramidArmPct() float64 { return carrierAddPyramidArmPct }

// CarrierAddPyramidMaxTimes 返回 B1 当日加仓次数上限。
func CarrierAddPyramidMaxTimes() int { return carrierAddPyramidMaxTimes }

// CarrierAddPyramidSizePct 返回 B1 单次加仓占持仓市值百分比。
func CarrierAddPyramidSizePct() float64 { return carrierAddPyramidSizePct }

// CarrierAddLossGuardEnabled 返回 B2 亏损禁止加仓总闸。
func CarrierAddLossGuardEnabled() bool { return carrierAddLossGuardEnabled }

// CarrierAddLossGuardLossPct 返回 B2 禁止加仓的浮亏阈值（百分点）。
func CarrierAddLossGuardLossPct() float64 { return carrierAddLossGuardLossPct }

// CarrierReduceVolEnabled 返回 B3 波动自适应早减总闸。
func CarrierReduceVolEnabled() bool { return carrierReduceVolEnabled }

// CarrierReduceVolBars 返回 B3 波动率日线根数。
func CarrierReduceVolBars() int { return carrierReduceVolBars }

// CarrierReduceVolMult 返回 B3 带宽倍率。
func CarrierReduceVolMult() float64 { return carrierReduceVolMult }

// CarrierReduceVolFloorPP 返回 B3 带宽下限（百分点）。
func CarrierReduceVolFloorPP() float64 { return carrierReduceVolFloorPP }

// CarrierReduceVolCapPP 返回 B3 带宽上限（百分点）。
func CarrierReduceVolCapPP() float64 { return carrierReduceVolCapPP }

// CarrierTLegStopEnabled 返回 C1 T 腿单轮止损总闸。
func CarrierTLegStopEnabled() bool { return carrierTLegStopEnabled }

// CarrierTLegStopPct 返回 C1 T 腿不利变动阈值（百分点）。
func CarrierTLegStopPct() float64 { return carrierTLegStopPct }

// CarrierTSpreadVolEnabled 返回 C2 波动自适应点差门槛总闸。
func CarrierTSpreadVolEnabled() bool { return carrierTSpreadVolEnabled }

// CarrierTSpreadVolMult 返回 C2 波动带宽倍率。
func CarrierTSpreadVolMult() float64 { return carrierTSpreadVolMult }

// CarrierTSpreadVolMaxPct 返回 C2 点差门槛封顶（百分点）。
func CarrierTSpreadVolMaxPct() float64 { return carrierTSpreadVolMaxPct }

// §VWAP-PULLBACK-DYNAMIC（2026-12-21）：VWAP 回踩幅度动态化（目标成交率分位校准）。
//
// 把软回踩幅度从固定常量升级为"按 时段桶 × 历史市场状态 取历史分钟回撤分布的
// 1-fill_prob 分位"，阈值唯一真源仍在本文件；cmd/derive_carrier_params 把这些值
// 烘进载体 params，盒子与云端 Go 镜像读同一份口径（见 internal/vwapcalib）。
// 默认开：vwap_pullback_dynamic_enabled=false 时逐字节回旧行为（基础值 + 旧 gap）。
const (
	// 总开关；false = 完整旧行为。
	carrierVwapPullbackDynamicEnabled = true
	// 目标成交率（0~1）：历史上约该比例的时点能在 forward_sec 内触及该回踩幅度。
	carrierVwapPullbackFillProb = 0.65
	// 取最近 N 个完整历史交易日（不含当日）。
	carrierVwapPullbackCalibDays = 20
	// 单格最小样本数；不足则按 cell -> bucket -> all -> 基础值 逐级回退。
	carrierVwapPullbackMinSamples = 30
	// 单日最少分钟根数（5m 整日 48 根）。
	carrierVwapPullbackMinBarsPerDay = 30
	// 校准值下限/上限（百分数）。
	carrierVwapPullbackPctMin = 0.15
	carrierVwapPullbackPctMax = 3.0
	// 历史 regime 的均线窗口与斜率回看天数（严格因果，只用 < 当日的指数行）。
	carrierVwapPullbackRegimeMaWindow      = 20
	carrierVwapPullbackRegimeSlopeLookback = 5
	// 校准所用分钟周期（与云端 minute_klines.scale 同口径）。
	carrierVwapPullbackScaleMinutes = 5
	// 前向成交窗口（秒）：只统计同日后续 bar 的 t_j - t_i in (0, forward_sec]。
	carrierVwapPullbackForwardSec = 300
	// _vwap_of 的 sanity 带倍数（既有 params 键补入真源链，不新增键）。
	carrierVwapSanityLo = 0.5
	carrierVwapSanityHi = 2.0
	// 2026-12-22: box-side background self-calibration pump budget (local
	// QMT downloaded 5m + index daily history; cloud curves stay as fallback).
	carrierVwapPullbackBoxMaxCodesPerRound = 1
	carrierVwapPullbackBoxBudgetSec        = 1.0
	carrierVwapPullbackBoxRetrySec         = 300.0
	// 盒端日 K 上传泵吞吐（2026-12-29 现场实测）：旧缺省 2 只/2 秒使 1512 只回填需 ~16 个交易日；
	// 调到 20 只/8 秒后一个交易日内可覆盖全池。轮尾预算只影响全市场轮的收尾，
	// 不触碰 2 秒高频持仓保护通道；上传侧余量约 6 倍（320 行/分钟 vs 2048 行/分钟）。
	carrierDailyBarsPumpBudgetSec = 8.0
	carrierDailyBarsPumpMaxItems  = 20
)

var (
	// 量纲候选除数（既有 params 键 vwap_unit_candidates 补入真源链，不新增键）。
	carrierVwapUnitCandidates = []int{100, 10000}
	// session_windows 的唯一 Go 真源（既有 params 键补入真源链，不新增键）；
	// 时段桶边界由 internal/vwapcalib.SplitSessionWindows 从这里派生。
	carrierSessionWindows = [][]string{{"09:30", "11:30"}, {"13:00", "14:52"}}
)

// CarrierVwapPullbackBoxMaxCodesPerRound 返回盒端后台自算泵每轮最多尝试票数。
func CarrierVwapPullbackBoxMaxCodesPerRound() int { return carrierVwapPullbackBoxMaxCodesPerRound }

// CarrierVwapPullbackBoxBudgetSec 返回盒端后台自算泵单轮时间预算（秒）。
func CarrierVwapPullbackBoxBudgetSec() float64 { return carrierVwapPullbackBoxBudgetSec }

// CarrierVwapPullbackBoxRetrySec 返回盒端自算缺数的冷却重试间隔（秒）。
func CarrierVwapPullbackBoxRetrySec() float64 { return carrierVwapPullbackBoxRetrySec }

// CarrierDailyBarsPumpBudgetSec 返回盒端日 K 上传泵单轮时间预算（秒）。
func CarrierDailyBarsPumpBudgetSec() float64 { return carrierDailyBarsPumpBudgetSec }

// CarrierDailyBarsPumpMaxItems 返回盒端日 K 上传泵单轮最多尝试票数。
func CarrierDailyBarsPumpMaxItems() int { return carrierDailyBarsPumpMaxItems }

// CarrierVwapPullbackDynamicEnabled 返回动态回踩总开关。
func CarrierVwapPullbackDynamicEnabled() bool { return carrierVwapPullbackDynamicEnabled }

// CarrierVwapPullbackFillProb 返回目标成交率（0~1）。
func CarrierVwapPullbackFillProb() float64 { return carrierVwapPullbackFillProb }

// CarrierVwapPullbackCalibDays 返回历史校准交易日数。
func CarrierVwapPullbackCalibDays() int { return carrierVwapPullbackCalibDays }

// CarrierVwapPullbackMinSamples 返回单格最小样本数。
func CarrierVwapPullbackMinSamples() int { return carrierVwapPullbackMinSamples }

// CarrierVwapPullbackMinBarsPerDay 返回单日最少分钟根数。
func CarrierVwapPullbackMinBarsPerDay() int { return carrierVwapPullbackMinBarsPerDay }

// CarrierVwapPullbackPctMin 返回校准值下限（百分数）。
func CarrierVwapPullbackPctMin() float64 { return carrierVwapPullbackPctMin }

// CarrierVwapPullbackPctMax 返回校准值上限（百分数）。
func CarrierVwapPullbackPctMax() float64 { return carrierVwapPullbackPctMax }

// CarrierVwapPullbackRegimeMaWindow 返回历史 regime 的均线窗口。
func CarrierVwapPullbackRegimeMaWindow() int { return carrierVwapPullbackRegimeMaWindow }

// CarrierVwapPullbackRegimeSlopeLookback 返回均线斜率回看天数。
func CarrierVwapPullbackRegimeSlopeLookback() int { return carrierVwapPullbackRegimeSlopeLookback }

// CarrierVwapPullbackScaleMinutes 返回校准分钟周期。
func CarrierVwapPullbackScaleMinutes() int { return carrierVwapPullbackScaleMinutes }

// CarrierVwapPullbackForwardSec 返回前向成交窗口（秒）。
func CarrierVwapPullbackForwardSec() int { return carrierVwapPullbackForwardSec }

// CarrierVwapSanityLo 返回 _vwap_of sanity 带下界倍数。
func CarrierVwapSanityLo() float64 { return carrierVwapSanityLo }

// CarrierVwapSanityHi 返回 _vwap_of sanity 带上界倍数。
func CarrierVwapSanityHi() float64 { return carrierVwapSanityHi }

// CarrierVwapUnitCandidates 返回量纲候选除数（拷贝，改返回值不影响真源）。
func CarrierVwapUnitCandidates() []int {
	out := make([]int, len(carrierVwapUnitCandidates))
	copy(out, carrierVwapUnitCandidates)
	return out
}

// CarrierSessionWindows 返回交易时段窗口（深拷贝，改返回值不影响真源）。
func CarrierSessionWindows() [][]string {
	out := make([][]string, len(carrierSessionWindows))
	for i, win := range carrierSessionWindows {
		cp := make([]string, len(win))
		copy(cp, win)
		out[i] = cp
	}
	return out
}

// §STRATEGY-VETO-T / §SELL-PRICE-REFRESH（2026-12-23）：两处交易异常的载体侧开关。
//
// 口径（owner 2026-12-23 12:29 已裁默认开）：
//   - t_strategy_veto_enabled：因子反向裁决取消/禁止反向 T 腿；false 逐字节回旧行为。
//   - sell_price_refresh_enabled：卖出腿发单前实时刷新限价；false 逐字节回旧行为。
//   - sell_price_stale_dev_pct：快照价与实时价偏离超过该百分数时改用实时价，否则保持快照价。
//
// 阈值唯一真源在本文件，经 cmd/derive_carrier_params 烘进载体 params。
const (
	carrierTStrategyVetoEnabled    = true
	carrierSellPriceRefreshEnabled = true
	carrierSellPriceStaleDevPct    = 0.5
)

// CarrierTStrategyVetoEnabled 返回因子反向裁决取消/禁止反向 T 腿的总闸。
func CarrierTStrategyVetoEnabled() bool { return carrierTStrategyVetoEnabled }

// CarrierSellPriceRefreshEnabled 返回卖出腿发单前实时刷新限价的总闸。
func CarrierSellPriceRefreshEnabled() bool { return carrierSellPriceRefreshEnabled }

// CarrierSellPriceStaleDevPct 返回卖出腿刷新限价的现价偏离阈值（百分数）。
func CarrierSellPriceStaleDevPct() float64 { return carrierSellPriceStaleDevPct }

// §MINUTE-MACD-OBSERVE（2026-12-24）：跨战法分钟 MACD 通用观察指标阈值唯一真源。
//
// 口径：
//   - 默认全关（enabled=0，两个白名单为空）：开关关时宿主零取数、零订阅、零缓存、零新日志，
//     与旧路径逐字节等价；
//   - kinds / consume_kinds 是两张独立白名单：第一张允许“记录”，第二张才允许“消费读数”，
//     Phase 1 第二张恒空（只观察、不影响任何战法评分/信号/下单）；
//   - 数值默认与 n_shape D4 首版相同（12/26/9/48/34/60/30/480/1/8），但**是独立键**：
//     调通用观察不改变 n_shape D4，反之亦然；
//   - max_codes_per_round <= 0 表示 0 次放行（fail-closed），刻意与 n_shape D4 的 0=无上限不同。
const (
	carrierMinuteMacdObserveEnabled          = 0
	carrierMinuteMacdObserveFast             = 12
	carrierMinuteMacdObserveSlow             = 26
	carrierMinuteMacdObserveSignal           = 9
	carrierMinuteMacdObserveWindowBars       = 48
	carrierMinuteMacdObserveMinBars          = 34
	carrierMinuteMacdObserveCacheTTLSec      = 60.0
	carrierMinuteMacdObserveInsufficientTTL  = 30.0
	carrierMinuteMacdObserveFetchCount       = 480
	carrierMinuteMacdObservePrevDaySeed      = 1
	carrierMinuteMacdObserveMaxCodesPerRound = 8
)

var (
	// carrierMinuteMacdObserveKinds 是允许记录观察读数的战法 kind 白名单（空=无人记录）。
	carrierMinuteMacdObserveKinds = []string{}
	// carrierMinuteMacdObserveConsumeKinds 是允许消费观察读数的战法 kind 白名单（Phase 1 恒空）。
	carrierMinuteMacdObserveConsumeKinds = []string{}
)

// CarrierMinuteMacdObserveEnabled 返回分钟 MACD 通用观察总开关（0=关，1=开）。
func CarrierMinuteMacdObserveEnabled() int { return carrierMinuteMacdObserveEnabled }

// CarrierMinuteMacdObserveKinds 返回记录白名单副本（空时非 nil 空切片，JSON 为 []）。
func CarrierMinuteMacdObserveKinds() []string {
	out := make([]string, len(carrierMinuteMacdObserveKinds))
	copy(out, carrierMinuteMacdObserveKinds)
	return out
}

// CarrierMinuteMacdObserveConsumeKinds 返回消费白名单副本（空时非 nil 空切片，JSON 为 []）。
func CarrierMinuteMacdObserveConsumeKinds() []string {
	out := make([]string, len(carrierMinuteMacdObserveConsumeKinds))
	copy(out, carrierMinuteMacdObserveConsumeKinds)
	return out
}

// CarrierMinuteMacdObserveFast 返回观察用 MACD 快线周期。
func CarrierMinuteMacdObserveFast() int { return carrierMinuteMacdObserveFast }

// CarrierMinuteMacdObserveSlow 返回观察用 MACD 慢线周期。
func CarrierMinuteMacdObserveSlow() int { return carrierMinuteMacdObserveSlow }

// CarrierMinuteMacdObserveSignal 返回观察用 DEA 平滑周期。
func CarrierMinuteMacdObserveSignal() int { return carrierMinuteMacdObserveSignal }

// CarrierMinuteMacdObserveWindowBars 返回 5m 收盘序列窗口总根数上限。
func CarrierMinuteMacdObserveWindowBars() int { return carrierMinuteMacdObserveWindowBars }

// CarrierMinuteMacdObserveMinBars 返回最少有效收盘根数。
func CarrierMinuteMacdObserveMinBars() int { return carrierMinuteMacdObserveMinBars }

// CarrierMinuteMacdObserveCacheTTLSec 返回 ok 状态缓存 TTL（秒）。
func CarrierMinuteMacdObserveCacheTTLSec() float64 { return carrierMinuteMacdObserveCacheTTLSec }

// CarrierMinuteMacdObserveInsufficientTTLSec 返回 insufficient 状态缓存 TTL（秒）。
func CarrierMinuteMacdObserveInsufficientTTLSec() float64 {
	return carrierMinuteMacdObserveInsufficientTTL
}

// CarrierMinuteMacdObserveFetchCount 返回单次 1m 拉取根数。
func CarrierMinuteMacdObserveFetchCount() int { return carrierMinuteMacdObserveFetchCount }

// CarrierMinuteMacdObservePrevDaySeed 返回是否使用上一完整交易日 48 根 5m 序列作 seed（0/1）。
func CarrierMinuteMacdObservePrevDaySeed() int { return carrierMinuteMacdObservePrevDaySeed }

// CarrierMinuteMacdObserveMaxCodesPerRound 返回每轮允许放行的取数次数上限（<=0 = 0 次）。
func CarrierMinuteMacdObserveMaxCodesPerRound() int { return carrierMinuteMacdObserveMaxCodesPerRound }

// §CONFIRM-WINDOW-MONOTONIC（2026-12-25）：确认观察窗单调化两枚开关 + 执行价 P0 五键。
//
// 口径：
//   - sell_confirm_monotonic_enabled：卖风险窗（stop_loss/reduce）单调 + 风险腿继承 +
//     未命中不清 + probe guard 不否决 + 快照 v2；false 逐字节回旧路径（可回滚）。
//   - buy_confirm_monotonic_enabled：买确认共享 new/add + 反向信号不清 + 快照 v2；
//     false 逐字节回旧路径（可回滚）。
//   - exec_price_policy_enabled：执行价 P0 总闸（发单前按最新盘口重算限价 + collar +
//     插针保护）；false 逐字节回旧 §400/旧买价路径（默认关，待 owner 允许后再开）。
//   - exec_price_max_slip_bps：相对发单时点 arrival mid 的最大滑点帽（bps）。
//   - exec_price_max_spread_pct：盘口 spread 上限（百分数）。
//   - exec_price_flash_dev_pct：相对近期正常 mid 的瞬时跳变阈值（百分数）。
//   - exec_price_flash_window_sec：插针保护观察窗（秒）。
const (
	carrierSellConfirmMonotonicEnabled = true
	carrierBuyConfirmMonotonicEnabled  = true
	carrierExecPricePolicyEnabled      = false
	carrierExecPriceMaxSlipBps         = 100
	carrierExecPriceMaxSpreadPct       = 1.0
	carrierExecPriceFlashDevPct        = 3.0
	carrierExecPriceFlashWindowSec     = 60
)

// CarrierSellConfirmMonotonicEnabled 返回卖风险窗单调化总开关。
func CarrierSellConfirmMonotonicEnabled() bool { return carrierSellConfirmMonotonicEnabled }

// CarrierBuyConfirmMonotonicEnabled 返回买确认单调化/共享总开关。
func CarrierBuyConfirmMonotonicEnabled() bool { return carrierBuyConfirmMonotonicEnabled }

// CarrierExecPricePolicyEnabled 返回执行价 P0 策略总闸。
func CarrierExecPricePolicyEnabled() bool { return carrierExecPricePolicyEnabled }

// CarrierExecPriceMaxSlipBps 返回执行价相对 arrival mid 的最大滑点帽（bps）。
func CarrierExecPriceMaxSlipBps() int { return carrierExecPriceMaxSlipBps }

// CarrierExecPriceMaxSpreadPct 返回盘口 spread 上限（百分数）。
func CarrierExecPriceMaxSpreadPct() float64 { return carrierExecPriceMaxSpreadPct }

// CarrierExecPriceFlashDevPct 返回插针保护瞬时跳变阈值（百分数）。
func CarrierExecPriceFlashDevPct() float64 { return carrierExecPriceFlashDevPct }

// CarrierExecPriceFlashWindowSec 返回插针保护观察窗（秒）。
func CarrierExecPriceFlashWindowSec() int { return carrierExecPriceFlashWindowSec }

// §FUYAO-SANDBOX（2026-12-25）：福耀（fuyao）数据管道批次 A/B/C 的 17 个静态旋钮。
//
// 口径（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.5/§4）：
//   - 全部默认关（false/0/0.0/{}），关态逐字节等价旧路径（可回滚）；
//   - 四张 fuyao_*_bands 是普通静态键（空 map=新因子全部弃权），不进 FACTOR_TABLE_KEYS；
//   - 真源链：本文件常量+访问器 → cmd/derive_carrier_params collectFuyao → derive 脚本 → JSON。
const (
	carrierFuyaoMetaEnabled        = false
	carrierFuyaoMetaMaxAgeDays     = 0
	carrierFuyaoBucketsEnabled     = false
	carrierFuyaoBucketsMaxAgeDays  = 0
	carrierFuyaoBucketsMinCoverage = 0.0
	carrierFuyaoFinEnabled         = true // §FUYAO-STAGE3-BANDS 阶段 3 审批态：仅 8 financial 有 20261225 推荐 band，shadow 观察
	carrierFuyaoNewsEnabled        = false
	carrierFuyaoNewsMaxAgeDays     = 0
	// §FUYAO-LLM-WIRING 阶段 1 审批态：只并入 src=llm 且 abs_score>=0.7 的高置信负面。
	carrierFuyaoNewsRiskEnabled     = true
	carrierFuyaoNewsRiskMinAbsScore = 0.7
	carrierFuyaoLimitStatsEnabled   = false
	carrierFuyaoHotlistEnabled      = false
	carrierFuyaoHotlistMaxAgeDays   = 0
)

var (
	// §FUYAO-STAGE3-BANDS：8 个 financial band 精确来自 20261225 生产 fuyao-shadow 实产物
	// proposed_usage.band_entry；仅作 shadow 观察，不上实盘。其余三表无 band 证据，保持 {}。
	carrierFuyaoFinBands = map[string]interface{}{
		"RDRatio":          map[string]interface{}{"scale": 0.190081},
		"FCF":              map[string]interface{}{"scale": 4518140605.710001},
		"FCFYield":         map[string]interface{}{"scale": 0.180138},
		"Accruals":         map[string]interface{}{"offset": 0.12334, "scale": 0.194028},
		"DebtRatioQ":       map[string]interface{}{"offset": 0.882562, "scale": 0.76221},
		"EquityMultiplier": map[string]interface{}{"offset": 7.31165, "scale": 6.191618},
		"GrossMarginQ":     map[string]interface{}{"scale": 0.625614},
		"NetMarginQ":       map[string]interface{}{"scale": 0.380078},
	}
	carrierFuyaoNewsBands       = map[string]interface{}{}
	carrierFuyaoLimitStatsBands = map[string]interface{}{}
	carrierFuyaoHotlistBands    = map[string]interface{}{}
)

// CarrierFuyaoMetaEnabled 返回官方 ticker 元数据覆盖开关（默认 false=走旧 listed_days）。
func CarrierFuyaoMetaEnabled() bool { return carrierFuyaoMetaEnabled }

// CarrierFuyaoMetaMaxAgeDays 返回 ths_tickers 快照最大允许年龄（0=拒用）。
func CarrierFuyaoMetaMaxAgeDays() int { return carrierFuyaoMetaMaxAgeDays }

// CarrierFuyaoBucketsEnabled 返回官方行业/概念桶表开关（默认 false=走旧多源）。
func CarrierFuyaoBucketsEnabled() bool { return carrierFuyaoBucketsEnabled }

// CarrierFuyaoBucketsMaxAgeDays 返回官方成分快照最大允许年龄（0=拒用）。
func CarrierFuyaoBucketsMaxAgeDays() int { return carrierFuyaoBucketsMaxAgeDays }

// CarrierFuyaoBucketsMinCoveragePct 返回官方映射覆盖率下限（0=拒用）。
func CarrierFuyaoBucketsMinCoveragePct() float64 { return carrierFuyaoBucketsMinCoverage }

// cloneFuyaoBandMap 深拷贝 band map（内层 map[string]interface{} 一并复制，防调用方污染真源）。
func cloneFuyaoBandMap(src map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(src))
	for k, v := range src {
		if m, ok := v.(map[string]interface{}); ok {
			inner := make(map[string]interface{}, len(m))
			for ik, iv := range m {
				inner[ik] = iv
			}
			out[k] = inner
		} else {
			out[k] = v
		}
	}
	return out
}

// CarrierFuyaoFinEnabled 返回三表财务因子开关（默认 false）。
func CarrierFuyaoFinEnabled() bool { return carrierFuyaoFinEnabled }

// CarrierFuyaoFinBands 返回新金融因子 band 映射（空=全弃权）。
func CarrierFuyaoFinBands() map[string]interface{} {
	return cloneFuyaoBandMap(carrierFuyaoFinBands)
}

// CarrierFuyaoNewsEnabled 返回公告/快讯新闻聚合开关（默认 false）。
func CarrierFuyaoNewsEnabled() bool { return carrierFuyaoNewsEnabled }

// CarrierFuyaoNewsBands 返回新新闻因子 band 映射（空=弃权）。
func CarrierFuyaoNewsBands() map[string]interface{} {
	return cloneFuyaoBandMap(carrierFuyaoNewsBands)
}

// CarrierFuyaoNewsMaxAgeDays 返回新闻聚合新度阈值（0=拒用）。
func CarrierFuyaoNewsMaxAgeDays() int { return carrierFuyaoNewsMaxAgeDays }

// CarrierFuyaoNewsRiskEnabled 返回负面事件并入风险名单开关（阶段 1 审批态默认 true，仅 src=llm）。
func CarrierFuyaoNewsRiskEnabled() bool { return carrierFuyaoNewsRiskEnabled }

// CarrierFuyaoNewsRiskMinAbsScore 返回并入风险名单的最小绝对分（0=闸不成立）。
func CarrierFuyaoNewsRiskMinAbsScore() float64 { return carrierFuyaoNewsRiskMinAbsScore }

// CarrierFuyaoLimitStatsEnabled 返回涨停统计序列开关（默认 false）。
func CarrierFuyaoLimitStatsEnabled() bool { return carrierFuyaoLimitStatsEnabled }

// CarrierFuyaoLimitStatsBands 返回涨停统计 scalar 因子 band 映射（空=弃权）。
func CarrierFuyaoLimitStatsBands() map[string]interface{} {
	return cloneFuyaoBandMap(carrierFuyaoLimitStatsBands)
}

// CarrierFuyaoHotlistEnabled 返回热榜标量因子开关（默认 false）。
func CarrierFuyaoHotlistEnabled() bool { return carrierFuyaoHotlistEnabled }

// CarrierFuyaoHotlistMaxAgeDays 返回热榜日新度阈值（0=拒用）。
func CarrierFuyaoHotlistMaxAgeDays() int { return carrierFuyaoHotlistMaxAgeDays }

// CarrierFuyaoHotlistBands 返回热榜因子 band 映射（空=弃权）。
func CarrierFuyaoHotlistBands() map[string]interface{} {
	return cloneFuyaoBandMap(carrierFuyaoHotlistBands)
}

// §PROTECTIVE-WATERLINE（2026-12-29）：水上/水下保护卖出四键与独立高频持仓保护通道四键。
//
// 口径（docs/PLAN_PROTECTIVE_SELL_WATERLINE_20261229.md §0/§3.D）：
//   - 四保护键出厂 true（成本冻结 / 水位否决 / 卖前 fresh 复核 / 持仓 fresh tick），
//     每项可独立改回 false 回滚，关态逐字节等价旧路径；
//   - 高频通道四键出厂 true/2.0/120/1，总闸 false 时 handlebar 退回单 run_round；
//   - 真源链：本文件常量+访问器 → cmd/derive_carrier_params → derive 脚本 → JSON → baked PARAMS。
const (
	carrierProtectiveCostFreezeEnabled    = true
	carrierProtectiveWaterlineEnabled     = true
	carrierProtectiveFreshRecheckEnabled  = true
	carrierProtectiveHeldFreshTickEnabled = true
	carrierHeldProtectChannelEnabled      = true
	carrierHeldProtectPollIntervalSec     = 2.0
	carrierFullScanBatchSymbols           = 120
	carrierFullScanSlicesPerTick          = 1
)

// CarrierProtectiveCostFreezeEnabled 返回保护腿成本基准冻结开关（默认 true）。
func CarrierProtectiveCostFreezeEnabled() bool { return carrierProtectiveCostFreezeEnabled }

// CarrierProtectiveWaterlineEnabled 返回保护腿水位否决开关（默认 true）。
func CarrierProtectiveWaterlineEnabled() bool { return carrierProtectiveWaterlineEnabled }

// CarrierProtectiveFreshRecheckEnabled 返回保护腿卖前 fresh 复核开关（默认 true）。
func CarrierProtectiveFreshRecheckEnabled() bool { return carrierProtectiveFreshRecheckEnabled }

// CarrierProtectiveHeldFreshTickEnabled 返回持仓决策前 fresh tick 开关（默认 true）。
func CarrierProtectiveHeldFreshTickEnabled() bool { return carrierProtectiveHeldFreshTickEnabled }

// CarrierHeldProtectChannelEnabled 返回独立高频持仓保护通道总闸（默认 true）。
func CarrierHeldProtectChannelEnabled() bool { return carrierHeldProtectChannelEnabled }

// CarrierHeldProtectPollIntervalSec 返回高频持仓保护轮最小间隔（秒）。
func CarrierHeldProtectPollIntervalSec() float64 { return carrierHeldProtectPollIntervalSec }

// CarrierFullScanBatchSymbols 返回全市场扫描每片 symbol 数。
func CarrierFullScanBatchSymbols() int { return carrierFullScanBatchSymbols }

// CarrierFullScanSlicesPerTick 返回每次 handlebar 最多推进的全市场扫描片数。
func CarrierFullScanSlicesPerTick() int { return carrierFullScanSlicesPerTick }

// §504 §ORDER-EXEC-WINDOW（2027-01-02）：桥端执行窗口二次闸静态开关（出厂 false=关）。
// 关态桥执行点零查询、逐字节等价旧路径；显式 true 才在 passorder 前重验 valid_until 与禁挂窗。
const carrierExecWindowGuardEnabled = false

// CarrierExecWindowGuardEnabled 返回桥端执行窗口二次闸开关（默认 false）。
func CarrierExecWindowGuardEnabled() bool { return carrierExecWindowGuardEnabled }
