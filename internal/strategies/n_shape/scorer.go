// Package n_shape scorer — N 形超短策略 D1~D4 评分核心。
//
// 本文件实现了N形超短策略的核心评分逻辑，包含D1~D4四维评分体系：
//
// 评分体系总分 100，由四个维度加权组成：
//
//   - D1 事件驱动（40分）：事件驱动匹配。
//     采用三段式计算：YAML负面阻断（硬闸）→ LLM评分（优先）→ YAML正面兜底。
//     目前实际走前两段：D1 完全由 LLM D1Scorer 独立打分（与板块利好/利空事件分解耦），
//     LLMD1Score 直接以 0~40 满分制传入，calcD1 不再乘 MaxD1（利空→blocked=0）。
//     信号硬闸门：D1>0（放宽，原为 D1=40），配合 LLM 评分体系。
//
//   - D2 相对强度 RS（30分）：三层proxy衡量资金攻击意愿。
//     ① 集合竞价涨幅（15分）：+1.5%~+5% 最佳（15分），>5% 次之（10分），低开微涨（2分）
//     ② 量比（8分）：1.2~1.8 得4分，1.8~3.0 得8分，>3.0 得3分（过高说明一致性太强）
//     ③ 超额收益（7分）：（个股涨幅-基准涨幅）/ 3%，上限7分
//     软门槛：D2 仅贡献总分，不单独拦截信号。
//
//   - D3 超跌确认（20分）：判断回调深度是否到位。
//     有PE数据时：PE<15 满20分，<30 得10分，<50 得5分，>50 不计分。
//     无PE数据时：用斐波那契回调深度替代。
//     深度0.382~0.618 得12分（最理想），0.2~0.382 得16分，0.618~1.0 得8分。
//
//   - D4 资金确认（10分）：MACD+量能双确认。
//     MACD水上（DIF>DEA且DIF>0）：5分
//     当日累计量 > 20日均量×1.5（按时间进度折算）：5分
//
// 评分始终计算（D1不足时也出总分），信号硬闸门：D1>0 且 总分≥60 → Valid=true → 才生成信号
// 时间衰减：10:00后优先级降低，14:30后再降低。
// 情绪否决："衰退"阶段禁止入场；"退潮"减30基础分；"高潮"减20基础分。
//
// （English: Core D1~D4 scoring for the N-shape strategy, total 100. D1 is a three-stage event gate (YAML negative block →
// LLM score → YAML backstop) and the signal gate is D1>0 with total ≥60; D2/D3/D4 are soft contributors. Scores decay with
// time after 10:00, and emotion phases veto ("衰退"), slash ("退潮" −30) or reduce ("高潮" −20) the base priority.）
package n_shape

import (
	"fmt"
	"math"
	"strings"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategies/patternlib"
	"quant-trading-v2/internal/strategy"
)

// N 形评分各维度满分常量。
const (
	MaxD1      = 40.0 // D1 事件维度满分（D1 event dimension max）
	MaxD2      = 30.0 // D2 相对强度维度满分（D2 relative-strength dimension max）
	MaxD3      = 20.0 // D3 超跌维度满分（D3 oversold dimension max）
	MaxD4      = 10.0 // D4 资金维度满分（D4 fund dimension max）
	Threshold  = 60.0 // 总分通过阈值（需≥60 才视为有效信号）（Total pass threshold, ≥60 for a valid signal）
	StrongMin  = 80   // 高优先级基础分阈值（≥80 可开仓）（High-priority base threshold, ≥80 allows opening）
	ObserveMin = 40   // 可观察最低基础分（<40 直接 mute）（Minimum observable base, <40 mutes）
)

// 时间窗口定义（HHMM 整数格式，用于优先级计算）。（Time-window constants in HHMM integer form for priority math.）
const (
	t915  = 915  // 9:15 集合竞价开始（9:15 auction opens）
	t920  = 920  // 9:20 不可撤单（9:20 orders become irreversible）
	t925  = 925  // 9:25 集合竞价结束（9:25 auction closes）
	t935  = 935  // 9:35 开盘后5分钟（9:35 five minutes after open）
	t1000 = 1000 // 10:00（10:00）
	t1030 = 1030 // 10:30（10:30）
	t1130 = 1130 // 11:30 午休（11:30 lunch break）
	t1300 = 1300 // 13:00 下午开盘（13:00 afternoon open）
	t1400 = 1400 // 14:00（14:00）
	t1430 = 1430 // 14:30（14:30）
	t1457 = 1457 // 14:57 尾盘集合竞价开始（14:57 closing auction starts）
	t1500 = 1500 // 15:00 收盘（15:00 market close）
)

// emotionHardBlock 情绪硬闸：标记不可操作的周期阶段。
// "衰退"阶段禁止任何开仓操作。（Emotion hard-block: "衰退" (recession) forbids any position opening.）
// §CLOUD-BOX-UNIFY ITEM-10：字样取自 knobs.go 的 nsPhaseRecession（载体要靠烘参拿同一批词，
// 这里若再写一遍中文字面量，就成了"载体一份、Go 一份"的第二本账）。
var emotionHardBlock = map[string]bool{nsPhaseRecession: true}

// PriorityResult 时间优先级计算结果。
// 根据当前时间、D1分数、是否龙头、情绪周期计算优先级。
// Level 为基础分（0~100），Label 为等级（strong/observe/mute），CanOpen 表示是否允许开仓。
//
// （PriorityResult is the time-priority computation result.）
type PriorityResult struct {
	Level   int    `json:"level"`    // 优先级基础分（Priority base score）
	Label   string `json:"label"`    // 提醒级别（strong/observe/mute）（Remind level: strong/observe/mute）
	CanOpen bool   `json:"can_open"` // 是否允许开仓（Whether opening is allowed）
}

// priorityOf 根据时间、D1分数、是否龙头、情绪周期计算当前时刻的优先级。
// 这是N形策略时间优先级计算的核心函数，决定是否允许开仓以及开仓的优先级。
//
// 时间窗口权重：
//
//	9:15~9:20   70分（集合竞价，不可开仓）
//	9:20~10:00 100分（黄金窗口）
//	10:00~11:30 初始90，每半小时扣5分：90→85→80→75
//	13:00~15:00 初始90，每半小时扣7.5：90→82.5→75→67.5→60
//
// 情绪因子修正：退潮-30（最低10）、高潮-20（最低20）。
// "衰退"直接否决（返回 -1/mute/false）。
//
// （priorityOf computes the time priority from clock time, D1, leader flag and emotion phase.）
func priorityOf(t int, d1 float64, isLeader bool, emotion string) PriorityResult {
	if t < t915 || t > t1500 {
		return PriorityResult{-1, "mute", false}
	}
	if t >= t915 && t < t920 {
		return PriorityResult{nsPrioPreAuctionScore, "observe", false}
	}

	var base int
	switch {
	case t >= t920 && t < t1000:
		base = nsPrioGoldScore
	case t >= t1000 && t <= t1130:
		// 10:00 起分钟数（Minutes since 10:00）
		mins := float64(t/100*60 + t%100 - (nsPrioAMBaseHHMM/100*60 + nsPrioAMBaseHHMM%100))
		blocks := math.Floor(mins / nsPrioBlockMinutes)
		base = int(nsPrioBaseScore - nsPrioAMStep*blocks)
	case t >= t1300 && t <= t1500:
		// 13:00 起分钟数（Minutes since 13:00）
		mins := float64(t/100*60 + t%100 - (nsPrioPMBaseHHMM/100*60 + nsPrioPMBaseHHMM%100))
		blocks := math.Floor(mins / nsPrioBlockMinutes)
		base = int(nsPrioBaseScore - nsPrioPMStep*blocks)
	default:
		base = 0
	}
	// 基础分下限保护：时间衰减后不出现负分（Floor the base so time decay never goes negative）
	if base < 0 {
		base = 0
	}

	switch emotion {
	case nsPhaseRetreat:
		base = maxInt(nsPrioRetreatFloor, base-nsPrioRetreatCut)
	case nsPhaseClimax:
		base = maxInt(nsPrioClimaxFloor, base-nsPrioClimaxCut)
	}
	if emotionHardBlock[emotion] {
		return PriorityResult{-1, "mute", false}
	}

	// 分数落到三档标签：≥StrongMin 记 strong 并允许开仓，<ObserveMin 记 mute
	// （连提示都不给），中间档只 observe 观察，不开仓也不告警。
	label := "observe"
	canOpen := false
	if base >= StrongMin {
		label = "strong"
		canOpen = true
	} else if base < ObserveMin {
		label = "mute"
	}
	return PriorityResult{base, label, canOpen}
}

// WaveA 昨日波形（A波）数据。（WaveA is yesterday's A-wave data.）
// 用于 N 形形态识别：A波是 N 形的"第一竖"，昨日已完成的拉升波形。（Used for N-shape recognition: the A wave is the first vertical of the N.）
type WaveA struct {
	ADate                      string  // 日期（Date）
	AOpen, AHigh, ALow, AClose float64 // 昨开/昨高/昨低/昨收（Prev open/high/low/close）
	AVol                       float64 // 昨日成交量（Yesterday's volume）
	AChgPct                    float64 // 昨日涨幅百分比（Yesterday's gain %）
	AAboveMA60                 bool    // 昨日收盘是否站上60日均线（中期趋势多头）（Close above the 60-day MA, mid-term bullish）
	IsSectorLeader             bool    // 是否为板块内龙头股（Whether it is the sector leader）
	PrevSessionWeak            bool    // 前日是否弱势（用于排除弱转强假突破）（Whether the prior day was weak, filters fake weak-to-strong breaks）
}

// IntradayB 日内快照（B段）数据。（IntradayB is the intraday B-segment snapshot.）
// 包含竞价数据、当前价格/量、MACD 指标等，是评分的主要输入。（Contains auction data, live price/volume and MACD — the main scoring input.）
type IntradayB struct {
	TTime         int     // 当前时间（HHMM 整数格式，如 935=9:35）（Current time as HHMM, e.g. 935 = 9:35）
	CurPrice      float64 // 当前最新价格（Current latest price）
	CumVol        float64 // 当日累计成交量（手）（Cumulative volume of the day）
	AuctionVol    float64 // 集合竞价成交量（Auction volume）
	AuctionHigh   float64 // 集合竞价最高价（Auction high）
	AuctionLow    float64 // 集合竞价最低价（Auction low）
	AuctionChgPct float64 // 集合竞价涨跌幅（%）（Auction change %）
	AuctionTrend  string  // 集合竞价趋势描述（如 "上行"/"下行"/"平开"）（Auction trend, e.g. 上行/下行/平开）
	BenchCurChg   float64 // 基准指数（大盘/创业板）当前涨跌幅（Benchmark index current change %）
	EventType     string  // 当日事件类型（Today's event type）
	PrevClose     float64 // 前日收盘价（Previous close）
	PrevHigh      float64 // 前日最高价（Previous high）
	PrevLow       float64 // 前日最低价（Previous low）
	AvgDailyVol   float64 // 20日均量（用于量比计算）（20-day average volume, for volume-ratio math）

	// 分钟级 MACD 指标，用于 D4 资金确认。（Minute-level MACD for D4 fund confirmation.）
	MinuteMACDDIF float64 // MACD DIF 快线（MACD DIF fast line）
	MinuteMACDDEA float64 // MACD DEA 慢线（MACD DEA slow line）
	MinuteMACDBar float64 // MACD 柱状图值（MACD histogram value）
}

// Ctx 策略运行上下文，包含板块、情绪、LLM 等多种数据。（Ctx carries sector, emotion and LLM context for scoring.）
type Ctx struct {
	// LLM D1 评分字段（§NEWS-GATE 2026-11-12：带符号制）
	// LLMD1Score > 0 时优先使用 LLM 正向评分（替换 YAML EventMatcher 的得分）；
	// LLMD1Score < 0 = LLM 判定明确利空（负分原样传导，买入硬闸天然不过，原 LLMBlocked 布尔标记已废除）。
	// （Signed LLM D1 fields: >0 takes precedence over the YAML matcher; <0 = explicit bearish, passed through.）
	LLMD1Score float64 // LLM 给出的个股 D1 带符号评分（−40~+40），0 表示无 LLM 结果（signed LLM D1 score −40~+40; 0 = no LLM result）

	EmotionPhase       string  // 情绪周期阶段（"冰点"/"启动"/"高潮"/"退潮"/"衰退"）（Emotion phase: 冰点/启动/高潮/退潮/衰退）
	EventDesc          string  // 事件描述文本（用于 D1 YAML 兜底匹配）（Event description for D1 YAML fallback matching）
	SectorTurnover     float64 // 板块当日成交额（Sector daily turnover）
	SectorTurnoverMA20 float64 // 板块20日平均成交额（用于判断板块冷热）（Sector 20-day avg turnover, gauges sector activity）
	PreEventReturn5d   float64 // 事件预支回报率5日（大于40%可能已被提前透支）（5-day pre-event return; >40% may be pre-priced）
	StockPE            float64 // 个股PE（用于D3超跌评分）（Stock PE for D3 oversold scoring）
	AvgDailyVol        float64 // 20日均量（用于D4量能放大对比）（20-day avg volume for D4 volume expansion）
	// ── §FIVE-STRATEGIES 2026-12-16 优化新增输入 ──
	Code              string              // 股票代码（连板/板感知涨停阈值用）
	Bars              []data.KLine        // 日K序列（守卫/过热/完成 K 过滤用）
	LiveBarIncomplete bool                // 末根是否盘中未完成 bar
	Amount            float64             // 当日成交额（元，流动性闸）
	SignalPrice       float64             // 一突触发价/信号价（追高闸）
	Cfg               config.NShapeConfig // 账号生效的 N 形策略配置（开关全默认 0/false）
	// §NSHAPE-EVENT-QUANT 2026-12-24：D1 四态（positive/neutral/negative/pending/absent）。
	// 空串时按 LLMD1Score 推断（<0 negative、>0 positive、0 neutral），保持旧调用兼容。
	D1State string
}

// ScoreResult N 形策略完整评分结果。（ScoreResult is the complete N-shape scoring result.）
// 包含 D1~D4 各维分数、总分、有效性标志和信号标志。（Holds D1~D4 scores, total, validity and signal flags.）
type ScoreResult struct {
	D1Event     float64  `json:"d1"`               // D1 事件硬闸得分（0~40）（D1 event-gate score 0~40）
	D2RS        float64  `json:"d2"`               // D2 相对强度得分（0~30）（D2 relative-strength score 0~30）
	D3Pullback  float64  `json:"d3"`               // D3 超跌确认得分（0~20）（D3 oversold-pullback score 0~20）
	D4Accept    float64  `json:"d4"`               // D4 资金确认得分（0~10）（D4 fund-acceptance score 0~10）
	Total       float64  `json:"total"`            // 总分（D1+D2+D3+D4，0~100）（Total, D1+D2+D3+D4, 0~100）
	Valid       bool     `json:"valid"`            // 是否有效信号（D1>0 且 总分≥60）（Valid signal: D1>0 and total ≥60）
	Priority    int      `json:"priority"`         // 时间优先级分数（0~100）（Time priority score 0~100）
	RemindLevel string   `json:"remind"`           // 提醒级别（strong/observe/mute）（Remind level: strong/observe/mute）
	CanOpen     bool     `json:"can_open"`         // 是否允许开仓（Whether opening is allowed）
	LeftSignal  bool     `json:"left_signal"`      // 左侧一突信号（价格突破前高且量比≥1.8）（Left breakout: price above prev-high with volume ratio ≥1.8）
	RightSignal bool     `json:"right_signal"`     // 右侧信号（二突破确认，由外部状态机设置）（Right signal: second-breakout confirmed, set by external state machine）
	Matched     []string `json:"matched"`          // 匹配到的 D1 事件规则列表（Matched D1 event rules）
	Reason      string   `json:"reason,omitempty"` // 失败原因或备注（Failure reason or remarks）
	D2Desc      string   `json:"d2_desc"`          // D2 相对强度描述（D2 relative-strength description）
	D3Desc      string   `json:"d3_desc"`          // D3 超跌确认描述（D3 oversold description）
	D4Desc      string   `json:"d4_desc"`          // D4 资金确认描述（D4 fund description）
}

// LeftSideScorer N 形策略左侧评分器。（LeftSideScorer is the N-shape left-side scorer.）
// 负责 D1~D4 四维评分计算和有效性判断。（Computes the D1~D4 scores and validity.）
type LeftSideScorer struct {
	matcher *data.EventMatcher // 事件匹配器，用于 D1 评分（Event matcher for D1 scoring）
}

// NewLeftSideScorer 创建左侧评分器实例。（NewLeftSideScorer creates a left-side scorer.）
func NewLeftSideScorer(matcher *data.EventMatcher) *LeftSideScorer {
	return &LeftSideScorer{matcher: matcher}
}

// Evaluate 完整评分入口。按顺序执行 D1→D2→D3→D4 评分。（Evaluate is the full scoring entry, running D1→D2→D3→D4 in order.）
//
// 评分流程：
//  1. 情绪硬闸检查（"衰退"阶段直接返回）
//  2. D1 事件评分 → 两段式：YAML 负面过滤 → LLM 带符号评分（§NEWS-GATE 2026-11-12：
//     负面命中=强制负分/LLM 负分原样传导，D1>0 硬闸天然不过；LLM 正向评分以其为准；
//     LLM 无结果走 YAML EventMatcher 兜底。信号硬闸从 D1=40 放宽到 D1>0）。
//  3. 板块冷热检查：板块成交 < 20日均量×2 → sector_cold
//  4. 事件预支检查：5日涨幅 > 40% → pre_overdrawn
//  5. D2 相对强度评分（集合竞价+量比+超额收益）
//  6. D3 超跌评分（PE 或斐波那契深度）
//  7. D4 资金评分（MACD+量能）
//  8. 计算总分，判断 full_chain 有效性（D1>0 且 总分≥60）
//  9. 10:00 后降级处理
//  10. 左侧一突信号检测
//
// （English: 1 emotion hard-block → 2 three-stage D1 → 3 sector-cold check → 4 event pre-priced check → 5 D2 → 6 D3 →
// 7 D4 → 8 total + validity (D1>0 and ≥60) → 9 post-10:00 downgrade → 10 left-signal detection.）
func (s *LeftSideScorer) Evaluate(wa *WaveA, ib *IntradayB, ctx *Ctx) *ScoreResult {
	res := &ScoreResult{}

	// 情绪硬闸：衰退期一律拒绝入场（可能伴随流动性枯竭/恐慌）（Emotion hard-block: veto recessions — likely liquidity drought/panic）
	if emotionHardBlock[ctx.EmotionPhase] {
		res.Reason = "emotion_recession_block"
		return res
	}

	// D1: 事件硬闸 — 两段式计算（YAML 负面过滤 → LLM 带符号评分）（D1 event gate: YAML negative filter → signed LLM）
	d1, tags, blocked := s.calcD1(ctx)
	res.Matched = tags
	// §NSHAPE-EVENT-QUANT 2026-12-24：四态语义（开关 n_shape_d1_semantics=1）。
	// 0=legacy：下面原有的 d1<0 / blocked / d1_not_full 路径逐字节不变。
	allowZeroNeutral := false
	thresholdEff := Threshold
	if ctx.Cfg.D1Semantics == 1 {
		d1State := d1StateOf(ctx, d1)
		if d1 < 0 || blocked {
			d1State = "negative"
		}
		switch d1State {
		case "negative":
			res.D1Event = d1
			res.Reason = "d1_negative"
			return res
		case "pending":
			res.Reason = "d1_pending"
			return res
		case "absent":
			res.Reason = "d1_absent"
			return res
		case "neutral":
			if !ctx.Cfg.D1ZeroNeutral {
				res.Reason = "d1_neutral_blocked"
				return res
			}
			d1 = 0
			allowZeroNeutral = true
			if ctx.Cfg.ThresholdZero > 0 {
				thresholdEff = ctx.Cfg.ThresholdZero
			}
		default: // positive
			if d1 <= 0 {
				res.Reason = "d1_absent"
				return res
			}
		}
	}
	if d1 < 0 {
		// §NEWS-GATE 明确利空（负分）：D1Event 记负值并提前返回——D1>0 硬闸天然不过，
		// 诊断面保留负分与命中规则（Record the negative D1 + first hit rule as the failure reason）
		res.D1Event = d1
		res.Reason = "d1_neg:" + (func() string {
			if len(tags) > 0 {
				return tags[0]
			}
			return ""
		})()
		return res
	}
	if blocked {
		// 兼容兜底：calcD1 当前恒返回 false（防御性保留）（defensive; calcD1 no longer returns true）
		res.Reason = "d1_neg:" + (func() string {
			if len(tags) > 0 {
				return tags[0]
			}
			return ""
		})()
		return res
	}
	// D1 概率校准开关（默认 false=原始分；true 时把 0~40 原始分线性映射为胜率×40，
	// 样本不足时线性——见 §4.2.3 d1_calibrated）。0 关闭时逐字节不变。
	if ctx.Cfg.D1Calibration && d1 > 0 {
		prob := nsD1CalibBase + (d1/MaxD1)*nsD1CalibSlope
		d1 = prob * MaxD1
	}
	res.D1Event = d1
	cfg := ctx.Cfg

	// 形态闸（§4.2.3）：morphology_gate_enabled 打开时调用；关闭时保持旧行为（不拦）。
	morphBlocked := ""
	if cfg.MorphologyGateEnabled {
		if why := morphologyGate(wa, ib); why != "" {
			morphBlocked = "morph:" + why
		}
	}

	// 板块冷清检查：板块当日成交 < 20日均量×冷清倍数 → 流动性不足。
	// 开关 block_sector_cold 打开时硬拦（Valid=false 并 return）；关闭时只写 Reason（旧行为）。
	coldMult := cfg.SectorColdMult
	if coldMult <= 0 {
		coldMult = 2.0
	}
	if ctx.SectorTurnoverMA20 > 0 && ctx.SectorTurnover < ctx.SectorTurnoverMA20*coldMult {
		res.Reason = "sector_cold"
		if cfg.BlockSectorCold {
			res.Valid = false
			return res
		}
	}
	// 事件预支检查：事件发生后 5 日内涨幅已超阈值（默认 40%）。
	overdrawnPct := cfg.PreOverdrawnPct
	if overdrawnPct <= 0 {
		overdrawnPct = 0.40
	}
	if ctx.PreEventReturn5d > overdrawnPct {
		res.Reason = "pre_overdrawn"
		if cfg.BlockPreOverdrawn {
			res.Valid = false
			return res
		}
	}

	// 过热 / 流动性 / 追高守卫（patternlib 纯函数；全部 0=off）
	bars := patternlib.CompleteBars(ctx.Bars, ctx.LiveBarIncomplete && cfg.ClosedBarsOnlyEnabled())
	gcfg := patternlib.GuardConfig{
		OverheatMaxGainPct:  cfg.OverheatMaxGainPct,
		OverheatAtrMult:     cfg.OverheatAtrMult,
		ChaseMaxGapPct:      cfg.ChaseMaxGapPct,
		FailExitDays:        cfg.FailExitDays,
		FailExitDrawdownPct: cfg.FailExitDrawdownPct,
		MinAmount:           cfg.MinAmount,
	}
	blockedReason := ""
	if len(bars) > 0 {
		if hit, why := patternlib.Overheated(bars, &data.StockInfo{Code: ctx.Code}, gcfg); hit {
			blockedReason = why
		}
	}
	if blockedReason == "" && cfg.MinAmount > 0 && (ctx.Amount <= 0 || ctx.Amount < cfg.MinAmount) {
		blockedReason = "liquidity_block:amount_below_min"
	}
	if blockedReason == "" && cfg.ChaseMaxGapPct > 0 && ctx.SignalPrice > 0 {
		if hit, why := patternlib.ChaseTooFar(ctx.SignalPrice, ib.CurPrice, gcfg); hit {
			blockedReason = why
		}
	}

	// D2: 三层受益 proxy（集合竞价强度+量比+超额收益）
	// 同时按时间窗口与情绪周期计算优先级基础分（D2 three-layer proxies; also compute priority base from time/emotion）
	prio := priorityOf(ib.TTime, d1, wa.IsSectorLeader, ctx.EmotionPhase)
	res.Priority = prio.Level
	res.RemindLevel = prio.Label
	res.CanOpen = prio.CanOpen

	d2 := s.calcD2(wa, ib)
	res.D2RS = d2
	res.D2Desc = d2desc(wa, ib, d2)

	// D3: 超跌确认 — PE或斐波那契回调深度（D3 oversold — PE or Fibonacci pullback depth）
	d3 := s.calcD3(wa, ib, ctx)
	res.D3Pullback = d3
	res.D3Desc = d3desc(wa, ib, ctx, d3)

	// D4: 资金确认 — MACD水上 + 量能放大（D4 fund — MACD above zero-line + volume expansion）
	d4 := s.calcD4(ib, ctx.AvgDailyVol)
	res.D4Accept = d4
	res.D4Desc = d4desc(ib, ctx.AvgDailyVol, d4)

	res.Total = res.D1Event + res.D2RS + res.D3Pullback + res.D4Accept

	// 评分始终计算，但信号硬闸门：D1>0 且 总分≥60 才 Valid
	// D1 标准从 ==40 放宽到 >0，使 LLM 打分的个股也能通过闸门；
	// D2/D3/D4 仅贡献总分（软门槛），不单独拦截信号。
	// （Scores always computed, but only D1>0 with total ≥60 is valid — D1 relaxed from ==40 to >0 for LLM-scored stocks;
	// D2/D3/D4 are soft contributors only.）
	if morphBlocked != "" {
		res.Valid = false
		if res.Reason == "" {
			res.Reason = morphBlocked
		} else {
			res.Reason = morphBlocked + ";" + res.Reason
		}
	} else if blockedReason != "" {
		res.Valid = false
		if res.Reason == "" {
			res.Reason = blockedReason
		} else {
			res.Reason = blockedReason + ";" + res.Reason
		}
	} else if (d1 > 0 || allowZeroNeutral) && res.Total >= thresholdEff {
		res.Valid = true
	} else if d1 > 0 || allowZeroNeutral {
		// D1 有分但总分不足（D2/D3/D4 凑分不够）（D1 scored but total insufficient after D2/D3/D4）
		if res.Reason == "" {
			res.Reason = "total_below_threshold"
		} else {
			res.Reason += ";total_below_threshold"
		}
	} else {
		// D1 未满分（事件强度不足），无 D1 分无信号（D1 not scored — insufficient event strength, no signal）
		if res.Reason == "" {
			res.Reason = "d1_not_full"
		} else {
			res.Reason += ";d1_not_full"
		}
	}

	// 10:00 后降级：即使 Valid，但时间优先级不足 strong 则降级为 observe 不可开仓
	// （黄金窗口过后追高风险上升，需要更严格的入场条件）（After 10:00, downgrade to observe/no-open unless priority is strong —
	// chasing risk rises past the golden window.）
	if res.Valid && res.Priority < StrongMin {
		res.RemindLevel = "observe"
		res.CanOpen = false
		if res.Reason == "" {
			res.Reason = "post_10am_downgraded"
		} else {
			res.Reason = "post_10am_downgraded:" + res.Reason
		}
	}

	// 一突信号检测: 当前价 > 前日最高价×1.005 且量比 ≥ 1.8，且必须有有效 D1 事件分
	// 说明已有主力资金开始攻击，是左侧抢先入场信号（Left-breakout detection: price > prev-high×1.005 with volume ratio ≥1.8 —
	// main capital is attacking, a left-side early-entry signal）。无 D1 事件分不标一突，避免
	// "无特定事件"之类的占位低分仍触发左侧买入/提醒。
	// English: left-breakout requires a valid D1 event score along with the price/volume shape, so a
	// placeholder low/zero D1 never fires the left-buy reminder.
	if res.D1Event > 0 && ib.CurPrice > ib.PrevHigh*nsLeftPrevHighMult && ib.CumVol > 0 && ib.PrevClose > 0 {
		// 量比 = 当日累计成交量(手) / 近20日日均成交量(手)。
		// ib.CumVol 已为手，ib.AvgDailyVol 为股，需统一为手后比较。
		// English: volume ratio = today's cumulative volume (lots) / 20-day average daily volume (lots).
		// ib.CumVol is already in lots; ib.AvgDailyVol is in shares, so convert to lots before comparing.
		volRatio := 0.0
		if ib.AvgDailyVol > 0 {
			volRatio = ib.CumVol / (ib.AvgDailyVol / nsSharesPerLot)
		}
		if volRatio >= nsLeftVolRatio {
			res.LeftSignal = true
		}
	}

	// 右侧信号: 二突确认后设置（Right signal: set once the second breakout is confirmed）
	// RightSignal 由外部状态机设置（RightSignal is set by the external state machine）

	return res
}

// d1StateOf 归一 D1 四态；空/未知 D1State 按带符号分推断（0=neutral）。
func d1StateOf(ctx *Ctx, d1 float64) string {
	if ctx != nil {
		switch st := strings.ToLower(strings.TrimSpace(ctx.D1State)); st {
		case "positive", "neutral", "negative", "pending", "absent":
			return st
		}
	}
	if d1 < 0 {
		return "negative"
	}
	if d1 > 0 {
		return "positive"
	}
	return "neutral"
}

// calcD1 计算 D1 事件评分。两段式计算：（calcD1 computes the D1 event score in two stages.）
//
//	Stage 1: YAML 负面过滤（始终执行）
//	  EventMatcher 只做 negative_filter，命中即**强制负分 −40**（规则级命中=明确利空顶格；
//	  §NEWS-GATE 2026-11-12 owner 裁决：拦截标记废除，负分本身即拦截语义）。
//
//	Stage 2: LLM 带符号评分（优先于 YAML）
//	  LLMD1Score<0（LLM 判定利空，量级与正向对称）→ 原样返回负分；
//	  LLMD1Score>0 → 直接作为 D1 得分（不再 ×MaxD1）。
//
// blocked 返回值保留仅为兼容签名，当前恒为 false（负分经 d1<0 传导，不再有布尔拦截）。
// D1 评分收拢到 combat_agent/d1_scorer，此方法仅在 LLM 结果已传入时调用。
// （Stage 1 YAML negative filter → forced negative −40; Stage 2 signed LLM score takes priority —
// negative passes through as-is, positive used directly. The bool stays for signature compat, always false.）
func (s *LeftSideScorer) calcD1(ctx *Ctx) (float64, []string, bool) {
	// Stage 1: YAML 负面过滤 → 强制负分顶格（Stage 1: YAML negative filter → forced negative at cap）
	if ctx.EventDesc != "" && ctx.EventDesc != "null" && s.matcher != nil {
		mr := s.matcher.MatchD1(ctx.EventDesc)
		if mr.Blocked {
			return -40, []string{mr.BlockReason}, false
		}
	}

	// Stage 2: LLM 带符号评分（Stage 2: signed LLM scoring）
	if ctx.LLMD1Score < 0 {
		return ctx.LLMD1Score, []string{"llm_negative"}, false
	}
	if ctx.LLMD1Score > 0 {
		return ctx.LLMD1Score, []string{"llm_d1"}, false
	}

	return 0, nil, false
}

// calcD2 计算 D2 相对强度评分（满分 30）。（calcD2 computes D2 relative strength, max 30.）
//
// PRD 公式:
//
//	D2 = D2a(竞价强度) + D2b(量比) + D2c(超额收益)
//
// D2a 竞价强度（15分上限）:
//   - 竞价涨幅 1.5%~5%: 15分（最理想，温和高开有空间）
//   - 竞价涨幅 > 5%: 10分（过高的开盘可能透支涨幅）
//   - 竞价涨幅 < 0%: 2分（低开但可能弱转强）
//
// D2b 量比（8分上限）:
//   - 量比 = 当前累计量 / (日均量 × 时间进度比例)
//   - 1.2~1.8: 4分（温和放量）
//   - 1.8~3.0: 8分（理想放量，资金有序介入）
//   - > 3.0: 3分（放量过度，一致性过强易反转）
//
// D2c 超额收益（7分上限）:
//   - 超额 = 个股涨幅 - 基准涨幅
//   - 每 3% 超额得 7 分，线性插值，上限 7 分
//
// （English: auction strength 15 (1.5~5% best, >5% = 10, <0% = 2) + volume ratio 8 (1.2~1.8 = 4, 1.8~3.0 = 8, >3.0 = 3) +
// excess return 7 (linear, +7 per 3% above the benchmark, capped).）
func (s *LeftSideScorer) calcD2(wa *WaveA, ib *IntradayB) float64 {
	score := 0.0
	switch {
	case ib.AuctionChgPct >= nsAuctionBestLo && ib.AuctionChgPct <= nsAuctionBestHi:
		score += nsAuctionBestScore
	case ib.AuctionChgPct > nsAuctionBestHi:
		score += nsAuctionHighScore
	case ib.AuctionChgPct < 0:
		score += nsAuctionLowScore
	}
	// D2b: 量比 = CumVol / (AvgDailyVol × 时间进度)（Volume ratio = CumVol / (AvgDailyVol × time progress)）
	if ib.AvgDailyVol > 0 && ib.CumVol > 0 {
		mins := float64(ib.TTime/100*60 + ib.TTime%100 - nsSessionOpenHHMM)
		if mins < 0 {
			mins = 0
		}
		timeRatio := mins / nsSessionMinutes
		if timeRatio < nsTimeFloorRatio {
			timeRatio = nsTimeFloorRatio
		}
		// 量比单位统一（§4.2.2 D4）：AvgDailyVol 是"股"，CumVol 是"手"，先换算成手再比。
		avgLots := ib.AvgDailyVol / nsSharesPerLot
		ratio := safeDiv(ib.CumVol, avgLots*timeRatio)
		switch {
		case ratio >= nsVolHi && ratio <= nsVolCap:
			score += nsVolHiScore
		case ratio > nsVolCap:
			score += nsVolOverScore
		case ratio >= nsVolLo && ratio < nsVolHi:
			score += nsVolLoScore
		}
	}
	stockChg := safeDiv(ib.CurPrice, ib.PrevClose) - 1
	// D2c 单位修正（§4.2.2 D3）：BenchCurChg 是百分点（1.0=1%），stockChg 是比例（0.01=1%），
	// 统一除以 ScoreScale 转成比例后再相减；Go 与载体 rules_nshape.py 同式修改。
	excess := stockChg - ib.BenchCurChg/strategy.ScoreScale
	score += math.Min(nsExcessMaxScore, math.Max(0.0, excess/(nsExcessFullPct/strategy.ScoreScale)*nsExcessMaxScore))
	return math.Min(score, MaxD2)
}

// calcD3 计算 D3 超跌确认评分（满分 20）。（calcD3 computes D3 oversold-pullback, max 20.）
//
// PRD v1.0 公式：
//
//	有PE数据时，按估值分档：
//	  PE < 15:  20分（明显低估）
//	  PE < 30:  10分（合理偏低）
//	  PE < 50:  5分（中性）
//	  PE ≥ 50:  0分（高估，不超跌）
//
//	无PE数据时（fallback），用斐波那契回调深度：
//	  深度 = (A波高点 - 当前价) / (A波高点 - A波低点)
//	  0.382~0.618: 12分（黄金回调区，最理想）
//	  0.200~0.382: 16分（浅回调，强度高）
//	  0.618~1.000: 8分（深回调，偏弱）
//	  其他:        0分
//
// （English: with PE — <15→20, <30→10, <50→5, ≥50→0. Without PE (fallback) — Fibonacci depth 0.382~0.618→12, 0.2~0.382→16,
// 0.618~1.0→8, else 0.）
func (s *LeftSideScorer) calcD3(wa *WaveA, ib *IntradayB, ctx *Ctx) float64 {
	if ctx.StockPE > 0 {
		// 有 PE 数据：估值越低回撤容忍度越高（<15 满配，≥50 归零）
		if ctx.StockPE < nsPELow {
			return MaxD3 * nsPELowRatio
		}
		if ctx.StockPE < nsPEMid {
			return MaxD3 * nsPEMidRatio
		}
		if ctx.StockPE < nsPEHigh {
			return MaxD3 * nsPEHighRatio
		}
		return 0
	}
	// 无 PE（兜底）：按回调深度占 A 浪波幅的斐波那契比例打分
	span := wa.AHigh - wa.ALow
	if span <= 0 {
		return 0
	}
	depth := safeDiv(wa.AHigh-ib.CurPrice, span)
	switch {
	case depth >= nsFibBestLo && depth <= nsFibBestHi:
		return MaxD3 * nsFibBestRatio // 回调到 0.382~0.618 黄金分割区
	case depth >= nsFibShallowLo && depth < nsFibBestLo:
		return MaxD3 * nsFibShallowRatio // 浅回调 0.2~0.382：蓄势充分
	case depth > nsFibBestHi && depth <= nsFibDeepHi:
		return MaxD3 * nsFibDeepRatio // 深回调 0.618~1.0：分歧加大
	default:
		return 0
	}
}

// calcD4 计算 D4 资金确认评分（满分 10）。（calcD4 computes D4 fund confirmation, max 10.）
//
// PRD 公式:
//
//	D4 = D4a(MACD水上) + D4b(量能放大)
//
// D4a MACD水上（5分）:
//
//	DIF > DEA 且 DIF > 0 → 5分（趋势多头，资金持续流入）
//
// D4b 量能放大（5分）:
//
//	当日累计量 > 20日均量 × 1.5（按时间进度折算）
//	→ 说明当日有增量资金入场
//
// （English: 5 pts for MACD above zero (DIF>DEA and DIF>0) + 5 pts when cumulative volume > 20-day avg ×1.5 (time-scaled).）
func (s *LeftSideScorer) calcD4(ib *IntradayB, avgVol float64) float64 {
	score := 0.0
	// MACD水上: DIF > DEA AND DIF > 0（MACD above zero line: DIF > DEA and DIF > 0）
	if ib.MinuteMACDDIF > ib.MinuteMACDDEA && ib.MinuteMACDDIF > 0 {
		score += nsMACDScore
	}
	// 量能放大: 当日累计量 > 20日均量 × 1.5 (按时间比例折算)（Volume expansion: cumulative volume > 20-day avg ×1.5, scaled by time progress）
	if ib.CumVol > 0 && avgVol > 0 {
		// 当天时间进度 (从9:30开始到15:00 = 330分钟)（Time progress from 9:30 to 15:00 = 330 minutes）
		mins := float64(ib.TTime/100*60 + ib.TTime%100 - nsSessionOpenHHMM) // 570=9:30（570 = 9:30）
		// 时间进度归一：先把分钟数夹在 [0,330]（盘前与收盘后的数据不让进度为负或超过全天），
		// 再给进度设 10% 下限，避免开盘瞬间期望量太小、把普通成交误判成放量。
		if mins < 0 {
			mins = 0
		}
		if mins > nsSessionMinutes {
			mins = nsSessionMinutes
		}
		timeRatio := mins / nsSessionMinutes
		if timeRatio < nsTimeFloorRatio {
			timeRatio = nsTimeFloorRatio
		}
		// 量能单位统一：avgVol 是"股"，CumVol 是"手"，换算成手后再比。
		expectedVol := (avgVol / nsSharesPerLot) * timeRatio
		if ib.CumVol > expectedVol*nsVolConfirmMult {
			score += nsVolConfirmScore
		}
	}
	return math.Min(score, MaxD4)
}

// morphologyGate 形态学前置过滤。在评分前检查 K 线形态是否满足 N 形基本要求。（morphologyGate is a pre-scoring morphological gate.）
// 返回空字符串表示通过检查；非空字符串为失败原因（如 broke_a_low / weak_wave_a 等）。（Empty string = pass; otherwise the failure reason e.g. broke_a_low / weak_wave_a.）
func morphologyGate(wa *WaveA, ib *IntradayB) string {
	if ib.CurPrice < wa.ALow {
		return "broke_a_low" // 当前价跌破 A 波低点，形态破坏（Price broke below the A-wave low, formation broken）
	}
	// AChgPct 是百分点口径（nshape_input: *100），阈值同口径用 5.0（§4.3.3 单位一致）。
	if wa.AChgPct < 5.0 {
		return "weak_wave_a" // A 波涨幅不足 5%，不够强势（A wave gained <5%, not strong enough）
	}
	if !wa.AAboveMA60 {
		return "a_not_above_ma60" // A 波未站上 60 日线，中期趋势未确认（A wave below the 60-day MA, mid-term trend unconfirmed）
	}
	if wa.IsSectorLeader && !wa.PrevSessionWeak && ib.AuctionChgPct > 5 {
		return "not_weak_to_strong" // 龙头股竞价过高（>5%）但前日非弱，不属弱转强模式（Leader auction >5% with a strong prior day — not a weak-to-strong setup）
	}
	return ""
}

// --- helpers ---
// safeDiv 安全除法，分母为 0 时返回 0（避免评分出现 NaN/Inf）。（safeDiv divides safely, returning 0 on a zero denominator to avoid NaN/Inf.）
func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// maxInt 返回两个整数中的较大值。（maxInt returns the larger of two ints.）
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// minInt 返回两个整数中的较小值。（minInt returns the smaller of two ints.）
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// itoa 将整数转为十进制字符串（Go 内置 strconv.Itoa 的简化等价）。（itoa formats an int to a decimal string.）
func itoa(i int) string {
	return fmt.Sprintf("%d", i)
}

// d1desc 生成 D1 事件维度的描述文本：无匹配返回"无事件"，否则拼接事件标签。（d1desc builds the D1 description: "无事件" when empty, else joined tags.）
func d1desc(tags []string) string {
	if len(tags) == 0 {
		return "无事件"
	}
	return "事件:" + strings.Join(tags, ",")
}

// d2desc 生成 D2 相对强度维度的描述：按 竞价强弱/放量程度/超额收益 组合中文短语。（d2desc builds the D2 description from auction strength, volume and excess return.）
func d2desc(wa *WaveA, ib *IntradayB, score float64) string {
	var parts []string
	// 竞价强度档位（Auction strength tier）
	if ib.AuctionChgPct >= nsAuctionBestLo && ib.AuctionChgPct <= nsAuctionBestHi {
		parts = append(parts, "竞价强")
	} else if ib.AuctionChgPct > nsAuctionBestHi {
		parts = append(parts, "竞价过强")
	} else if ib.AuctionChgPct < 0 {
		parts = append(parts, "竞价弱")
	}
	// 量比档位（与 calcD2 同一时间进度口径）（Volume-ratio tier, same time-progress basis as calcD2）
	if ib.AvgDailyVol > 0 && ib.CumVol > 0 {
		mins := float64(ib.TTime/100*60 + ib.TTime%100 - nsSessionOpenHHMM)
		if mins < 0 {
			mins = 0
		}
		timeRatio := mins / nsSessionMinutes
		if timeRatio < nsTimeFloorRatio {
			timeRatio = nsTimeFloorRatio
		}
		ratio := safeDiv(ib.CumVol, (ib.AvgDailyVol/nsSharesPerLot)*timeRatio)
		if ratio >= nsVolHi {
			parts = append(parts, "放量")
		} else if ratio >= nsVolLo {
			parts = append(parts, "量平")
		} else {
			parts = append(parts, "缩量")
		}
	}
	// 相对大盘超额收益（Excess return vs. benchmark）
	stockChg := safeDiv(ib.CurPrice, ib.PrevClose) - 1
	excess := stockChg - ib.BenchCurChg/strategy.ScoreScale
	if excess > 0.02 {
		parts = append(parts, "超额收益")
	} else if excess < -0.02 {
		parts = append(parts, "落后大盘")
	}
	if len(parts) == 0 {
		return fmt.Sprintf("强度%.0f分", score)
	}
	return strings.Join(parts, ",")
}

// d3desc 生成 D3 超跌确认维度的描述：有 PE 时按估值档位，否则按回撤深度区间。（d3desc builds the D3 description by PE band or pullback-depth range.）
func d3desc(wa *WaveA, ib *IntradayB, ctx *Ctx, score float64) string {
	// PE 估值档位（PE valuation band）
	if ctx.StockPE > 0 {
		if ctx.StockPE < nsPELow {
			return "PE低估"
		} else if ctx.StockPE < nsPEMid {
			return "PE合理偏低"
		} else if ctx.StockPE < nsPEHigh {
			return "PE中性"
		}
		return "PE高估"
	}
	span := wa.AHigh - wa.ALow
	if span <= 0 {
		return "无回撤"
	}
	depth := safeDiv(wa.AHigh-ib.CurPrice, span)
	switch {
	case depth >= nsFibBestLo && depth <= nsFibBestHi:
		return "黄金回撤区"
	case depth >= nsFibShallowLo && depth < nsFibBestLo:
		return "浅回调"
	case depth > nsFibBestHi && depth <= nsFibDeepHi:
		return "深回调"
	}
	return fmt.Sprintf("回撤%.0f分", score)
}

// d4desc 生成 D4 资金确认维度的描述：MACD 水上/水下 + 增量资金/量能平平。（d4desc builds the D4 description: MACD above/below zero + inflow/flat volume.）
func d4desc(ib *IntradayB, avgVol float64, score float64) string {
	var parts []string
	if ib.MinuteMACDDIF > ib.MinuteMACDDEA && ib.MinuteMACDDIF > 0 {
		parts = append(parts, "MACD水上")
	} else {
		parts = append(parts, "MACD水下")
	}
	// 量能对比（与 calcD4 同一时间进度折算口径）（Volume comparison, same time-progress basis as calcD4）
	if ib.CumVol > 0 && avgVol > 0 {
		mins := float64(ib.TTime/100*60 + ib.TTime%100 - nsSessionOpenHHMM)
		if mins < 0 {
			mins = 0
		}
		if mins > nsSessionMinutes {
			mins = nsSessionMinutes
		}
		timeRatio := mins / nsSessionMinutes
		if timeRatio < nsTimeFloorRatio {
			timeRatio = nsTimeFloorRatio
		}
		expectedVol := avgVol * timeRatio
		if ib.CumVol > expectedVol*nsVolConfirmMult {
			parts = append(parts, "增量资金")
		} else {
			parts = append(parts, "量能平平")
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("资金%.0f分", score)
	}
	return strings.Join(parts, ",")
}
