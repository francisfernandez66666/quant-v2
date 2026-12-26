package n_shape

// knobs.go —— N 形评分阈值的**具名常量**（§CLOUD-BOX-UNIFY ITEM-10，2026-12-10）。
//
// 为什么把内联字面量提成常量：载体（QMT 内置策略）要按同一套算式复刻这条战法，
// 而载体只认烘进 PARAMS 的数。值若还散落在函数体里，derive_carrier.go 就只能
// 手抄一遍——那正是本仓反复锤的"两本账"（改一处，另一处静默用旧值）。
//
// 纪律：这里**只做命名，不改任何一枚数的取值**。所有算式、比较、档位边界
// 与提成常量之前逐字一致；scorer.go 的既有用例（TestEvaluateWaveFullChain /
// TestGenerateSignal / TestFullChainCanOpenGate）就是这条约束的行为腿。
//
// English: named constants only — no value changes. They exist so the carrier's baked
// params can be derived from one source instead of hand-copied into Python.
const (
	// ── D2 相对强度：集合竞价档位（calcD2）────────────────────────────────
	nsAuctionBestLo    = 1.5  // 竞价涨幅理想区下沿（%）
	nsAuctionBestHi    = 5.0  // 竞价涨幅理想区上沿（%）
	nsAuctionBestScore = 15.0 // 理想区得分
	nsAuctionHighScore = 10.0 // 高开过度（>5%）得分
	nsAuctionLowScore  = 2.0  // 低开（<0%）得分

	// ── D2b 量比档位 ─────────────────────────────────────────────────────
	nsVolLo        = 1.2 // 温和放量下沿
	nsVolHi        = 1.8 // 理想放量下沿
	nsVolCap       = 3.0 // 放量过度上沿
	nsVolLoScore   = 4.0 // 温和放量得分
	nsVolHiScore   = 8.0 // 理想放量得分
	nsVolOverScore = 3.0 // 放量过度得分

	// ── D2c 超额收益 ─────────────────────────────────────────────────────
	nsExcessFullPct  = 3.0 // 每 3% 超额拿满
	nsExcessMaxScore = 7.0 // 超额收益满分

	// ── 日内时间进度（calcD2 / calcD4 共用）──────────────────────────────
	nsSessionOpenHHMM = 570   // 9:30（HHMM 整数）
	nsSessionMinutes  = 330.0 // 9:30~15:00 共 330 分钟
	nsTimeFloorRatio  = 0.1   // 时间进度下限（开盘瞬间不把普通成交误判成放量）
	// 20 日均量窗口（buildIntradayB 的 avgVol(kl[:len-1], 20)）。载体算同一枚
	// 均量时必须用同一个窗口，否则量比腿在两侧的分母不同。
	nsAvgVolWindow = 20

	// ── D3 估值档位（calcD3，有 PE 时）────────────────────────────────────
	nsPELow       = 15.0
	nsPEMid       = 30.0
	nsPEHigh      = 50.0
	nsPELowRatio  = 1.0  // PE<15 → MaxD3 × 1.0
	nsPEMidRatio  = 0.5  // PE<30 → MaxD3 × 0.5
	nsPEHighRatio = 0.25 // PE<50 → MaxD3 × 0.25

	// ── D3 斐波那契回撤档位（无 PE 时）──────────────────────────────────
	nsFibBestLo       = 0.382 // 黄金回调区下沿
	nsFibBestHi       = 0.618 // 黄金回调区上沿
	nsFibShallowLo    = 0.2   // 浅回调下沿
	nsFibDeepHi       = 1.0   // 深回调上沿
	nsFibBestRatio    = 0.6   // 黄金回调区 → MaxD3 × 0.6
	nsFibShallowRatio = 0.8   // 浅回调 → MaxD3 × 0.8
	nsFibDeepRatio    = 0.4   // 深回调 → MaxD3 × 0.4

	// ── D4 资金确认（calcD4）─────────────────────────────────────────────
	nsMACDScore       = 5.0 // MACD 水上
	nsVolConfirmScore = 5.0 // 量能放大
	nsVolConfirmMult  = 1.5 // 累计量 > 日均量 × 1.5（按时间进度折算）

	// ── 左侧一突（Evaluate 尾部）────────────────────────────────────────
	nsLeftPrevHighMult = 1.005 // 现价 > 前高 × 1.005
	nsLeftVolRatio     = 1.8   // 量比 ≥ 1.8
	nsSharesPerLot     = 100.0 // 股→手换算（Go 的 KLine 量是股、快照量是手）

	// ── priorityOf 时间优先级 ────────────────────────────────────────────
	nsPrioPreAuctionScore = 70  // 9:15~9:20 竞价段基础分
	nsPrioGoldScore       = 100 // 9:20~10:00 黄金窗口
	nsPrioBaseScore       = 90.0
	nsPrioAMStep          = 5.0  // 上午每半小时扣 5 分
	nsPrioPMStep          = 7.5  // 下午每半小时扣 7.5 分
	nsPrioBlockMinutes    = 30.0 // 扣分的时间块长度（分钟）
	nsPrioAMBaseHHMM      = 1000 // 上午衰减起算时刻
	nsPrioPMBaseHHMM      = 1300 // 下午衰减起算时刻
	nsPrioRetreatCut      = 30   // "退潮"扣分
	nsPrioRetreatFloor    = 10   // "退潮"扣分后的地板
	nsPrioClimaxCut       = 20   // "高潮"扣分
	nsPrioClimaxFloor     = 20   // "高潮"扣分后的地板

	// ── 情绪相位字样 ────────────────────────────────────────────────────
	// 载体侧不能在 py 里写中文字面量（GBK 终端会静默换成 '?'），必须走烘参；
	// 这三个词是 Go 侧的唯一出处，derive_carrier.go 原样导出。
	nsPhaseRecession = "衰退"
	nsPhaseRetreat   = "退潮"
	nsPhaseClimax    = "高潮"

	// ── §NSHAPE-EVENT-QUANT 2026-12-24：D1 四态 / 校准 / 分钟 MACD 窗口 / 排名 ──
	// D1 概率校准公式：prob = base + (d1/MaxD1)*slope（scorer.go 与载体共用同源）。
	nsD1CalibBase  = 0.2
	nsD1CalibSlope = 0.4
	// 分钟 MACD 周期与窗口：与 internal/indicator 的默认值同口径；窗口 48 = 云端 48 根 5m。
	nsMACDFast             = 12
	nsMACDSlow             = 26
	nsMACDSignal           = 9
	nsMACDWindowBars       = 48
	nsMACDMinBars          = 34
	nsMACDCacheTTLSec      = 60
	nsMACDMaxCodesPerRound = 8
	nsMACDFetchCount       = 480
	// P2-①: cross-day prewarm seed toggle (1=use complete previous day, 0=legacy single-day)
	// and the shorter cache TTL used only when the state is insufficient.
	nsMACDPrevDaySeed        = 1
	nsMACDInsufficientTTLSec = 30
	// 横截面分位闸最小候选数（P1 开关默认关）。
	nsRankMinCandidates = 5
	// 默认关闭/不启用的可调哨兵（导出为静态参数文件键的出厂默认值）。
	nsCrowdEnabledDefault        = 0
	nsCrowdMaxOrderAmountDefault = 0.0
	nsCrowdDailyCapDefault       = 0.0
	// §NSHAPE-LIVE-D1（2026-12-26）：D1 四态 / 中性态条件阈值 / 盒端分钟 MACD / 最小一手直接 live。
	// 其余开关（校准/横截面分位/拥挤度/提前观察/VWAP 回踩）保持 0=关闭。
	nsD1SemanticsDefault                   = 1
	nsD1ZeroNeutralDefault                 = 1
	nsThresholdZeroDefault                 = 50.0
	nsD4MACDEnabledDefault                 = 1
	nsMACDPrevDaySeedDefault               = 1
	nsMACDInsufficientTTLSecDefault        = 30
	nsMinOneLotDefault                     = 1
	nsConfirmObserveEarlyDefault           = 0
	nsRankEnabledDefault                   = 0
	nsRankMinPctDefault                    = 0.0
	nsVWAPPullbackPctNShapeDefault         = 0.0
	nsMaxSignalVWAPPremiumPctNShapeDefault = -1.0
)

// AvgVolWindow 20 日均量窗口。导出给 combat_agent 的输入构造函数（buildIntradayB）
// 与载体（烘参键 n_shape_avg_vol_window）共用——量比腿的分母必须是同一个窗口。
// English: the 20-day average-volume window, shared by the input builder and the carrier.
const AvgVolWindow = nsAvgVolWindow
