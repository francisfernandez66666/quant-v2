// Package strategy 定义战法策略的核心类型和接口。
// 本包是所有战法策略的基础包，定义了：
//   - Strategy 接口：所有具体战法必须实现的接口
//   - Signal: 交易信号结构体
//   - Evaluation: 战法评分结果
//   - ExitContext: 止盈止损评估的上下文参数
//   - ExitResult: 止盈止损评估结果
//   - 各种常量定义：信号类型、交易动作、优先级等
//
// 所有具体战法（Dragon/DoubleBump/NShape/DragonReturn）均实现 Strategy 接口,
// 通过 Evaluate → GenerateSignal 两阶段生成交易信号。
// （Package strategy defines core types and interfaces for strategies.）
package strategy

import "time"

// SignalType 战法信号类型标识。（SignalType identifies a strategy signal type.）
type SignalType string

// 战法信号类型取值（与后端信号落库的 type 字段一致）。
const (
	SignalDragon        SignalType = "dragon"         // 龙头（Dragon）
	SignalDoubleBump    SignalType = "double_bump"    // 双响炮（Double Bump）
	SignalNShape        SignalType = "n_shape"        // N 形超短（N-shape ultra-short）
	SignalDragonReturn  SignalType = "dragon_return"  // 龙回头(中线)（Dragon Return, mid-line）
	SignalShortSkeleton SignalType = "short_skeleton" // 做空骨架（Short-sell skeleton）
	// §SHORT-1 做空四战法（docs/SHORT_STRATEGIES_PLAN_20260912.md）：卖出侧决策信号（持仓 sell/非持仓 watch）
	SignalHighChurn    SignalType = "high_churn"     // 高位滞涨（放量不涨派发）（High-level churn/distribution）
	SignalBreakDown    SignalType = "break_down"     // 放量破位（趋势终结）（Volume breakdown）
	SignalLeaderDecay  SignalType = "leader_decay"   // 龙头断板（情绪退潮）（Leader board-break decay）
	SignalGoodNewsFade SignalType = "good_news_fade" // 利好兑现砸盘（买预期卖现实）（Good-news fully-priced fade）
	SignalFactor       SignalType = "factor"         // 因子战法（E6：自动发现的因子组合，实盘信号）（Factor strategy, E6）
	SignalPattern      SignalType = "pattern"        // 形态战法（F3：自动发现的形态模板，实盘信号）（Pattern strategy, F3）
	SignalMomentum     SignalType = "momentum"       // 动量（量价齐升观察/买入，§动量入模拟盘）
)

// ScoreScale 战法评分的**分值域刻度**（0~100）：权重×此值＝该维的分，总分也以此封顶，
// 置信度＝总分/此值。载体侧对应的参数名是 `pct_scale`（rules_ladder 两条腿都读它）。
//
// 为什么放这里而不是各战法自己写 100：这个数不是某一维的阈值，而是**所有分的公共尺度**——
// 各包以前各写一遍字面量，载体侧却要一个键（pct_scale），于是一枚数有两处主人；
// 谁改自己那一处，另一处不会跟着动，两条腿就在同一轮里用不同的尺度归一同一批分。
// 现在 dragon / double_bump 的评分腿都转调这一枚（其余战法沿用各自的内联尺度属既有形态，
// 本批不动它们——动它们要一并重算其阈值用例，超出"把没主人的旋钮找到主人"的范围）。
// English: the shared 0-100 score scale; the carrier reads it as pct_scale, so it must have
// exactly one owner instead of one literal per tactic package.
const ScoreScale = 100.0

// ScoreMinBars 因子/形态两条发现类战法共同的**最少日K根数**门槛：不足这个数，
// 均线族与分位数都算不出来，评分腿一律按 nodata 返回（factor.go / pattern.go 同一条线）。
//
// 为什么也放这里：载体侧只有一枚 `min_bars`（rules_factor 的两条规则共用），而 Go 是两处
// 各写一个 30 的字面量——一处理解成"因子战法要 30 根"、另一处改成交 25，载体那枚键就同时
// 是 25 和 30。收敛成一枚之后，两个包读的是同一个门槛，改一次两边一起动。
// English: the minimum daily-bar count both the factor and pattern tactics require; the carrier
// has a single min_bars knob, so the two packages must share one owner for it.
const ScoreMinBars = 30

// TradeAction 交易动作类型。（TradeAction is a trade action type.）
type TradeAction string

// 交易动作类型取值。
const (
	ActionBuy   TradeAction = "buy"   // 买入（Buy）
	ActionSell  TradeAction = "sell"  // 卖出（Sell）
	ActionHold  TradeAction = "hold"  // 持仓（Hold）
	ActionWatch TradeAction = "watch" // 观察（Watch）
)

// Priority 信号优先级（1 最高，5 最低）。（Priority is the signal priority, 1 highest to 5 lowest.）
type Priority int

// 信号优先级取值（1 最高，5 最低）。
const (
	P1   Priority = 1 // 立即执行（Execute immediately）
	P2   Priority = 2 // 尽快执行（Execute soon）
	P3_5 Priority = 3 // 带条件执行（Execute conditionally）
	P3   Priority = 4 // 普通关注（Normal attention）
	P4   Priority = 5 // 仅记录（Log only）
)

// Signal 交易信号，由 GenerateSignal 生成，供 CombatAgent 消费。
// 这是战法策略的核心输出，包含了交易决策的所有关键信息：
//   - Code/Name: 股票标识
//   - Type: 战法类型（dragon/double_bump/n_shape等）
//   - Action: 交易动作（buy/sell/hold/watch）
//   - Priority: 优先级（1-5，1最高）
//   - Confidence: 置信度（0.0-1.0）
//   - Meta: 评分明细（供前端展示）
//
// （Signal is a trade signal produced by GenerateSignal for the CombatAgent.）
type Signal struct {
	Code       string             `json:"code"`           // 股票代码（Stock code）
	Name       string             `json:"name"`           // 股票名称（Stock name）
	Type       SignalType         `json:"type"`           // 战法类型（Strategy type）
	Action     TradeAction        `json:"action"`         // 交易动作（Trade action）
	Priority   Priority           `json:"priority"`       // 优先级（Priority）
	Price      float64            `json:"price"`          // 当前价格（Current price）
	Qty        int                `json:"qty"`            // 建议数量（Suggested quantity）
	Amount     float64            `json:"amount"`         // 成交金额（Trade amount）
	Reason     string             `json:"reason"`         // 信号理由（Signal reason）
	Confidence float64            `json:"confidence"`     // 置信度 0.0~1.0（Confidence 0.0~1.0）
	Timestamp  int64              `json:"timestamp"`      // 生成时间戳（Generation timestamp）
	Meta       map[string]float64 `json:"meta,omitempty"` // 分数明细（Score breakdown）
	// Reasons 各维度理由文本，键与 Meta 的维度键对应（d1/f1_seal/vol_score/…）。
	// §0929DIM：本字段是「战法评分→信号」边界上**理由文本的唯一载体**——
	// GenerateSignal 必须把 eval.Reasons 带过来，CombatAgent 再拷进 combat_agent.Signal.Reasons，
	// 前端才能把 d1_desc~d4_desc 显示出来。历史上这一拷贝缺失，文本在边界被静默丢弃。
	// 类型仍标 json:"-"：策略信号只在进程内流转，落库/下发由 combat_agent.Signal 负责。
	// English: per-dimension reason text keyed like Meta. §0929DIM — this is the only carrier of reason
	// text across the strategy→signal boundary: GenerateSignal must copy eval.Reasons in and the
	// CombatAgent must copy it onto combat_agent.Signal.Reasons, otherwise the frontend's d1_desc~d4_desc
	// render empty. Stays json:"-" since strategy signals only travel in-process.
	Reasons map[string]string `json:"-"`
	// StrategyName 可选：覆盖默认的战法名（string(runner.Type)）。
	// 用于同一战法类型下有多个独立规则时区分信号（如多因子战法各规则），使消息中心去重键互不冲突。
	// English: optional override for the default strategy name (string(runner.Type)). Used when a single
	// strategy type hosts several independent rules (e.g. multiple factor strategies), so each signal's
	// message-center dedup key stays distinct.
	StrategyName string `json:"strategy_name,omitempty"`
	// Score/Threshold/EntryStyle 仅供进程内侧策略准入；不广播，避免改订单/信号契约。
	Score      float64 `json:"-"`
	Threshold  float64 `json:"-"`
	EntryStyle string  `json:"-"`
	// SideWeight 逐票左右侧金额权重，仅供本轮 live/paper 自动买入透传；不广播、不落盘。
	SideWeight float64 `json:"-"`
}

// SignalResult 批量信号结果。（SignalResult is a batch signal result.）
type SignalResult struct {
	Signals  []Signal `json:"signals"`  // 本次产出的全部信号列表（All signals produced this round）
	Analyzed bool     `json:"analyzed"` // 是否完成了实际分析（false 表示数据不足/未评分）（Whether scoring actually ran; false = insufficient data / unscored）
}

// Evaluation 战法评分结果，由 Evaluate 返回。
// 这是战法评分的核心输出，包含了：
//   - TotalScore: 综合总分（0-100）
//   - Details: 各维度分数明细
//   - Pass: 是否通过硬闸
//   - Level: 信号级别（full_chain/brief/watch/nodata）
//   - Confidence: 置信度（0.0-1.0）
//   - Reasons: 各维度理由（供前端展示）
//
// （Evaluation is the scoring result returned by Evaluate.）
type Evaluation struct {
	TotalScore float64            `json:"total_score"` // 综合总分（Composite total score）
	Details    map[string]float64 `json:"details"`     // 各维度分数（Per-dimension scores）
	Pass       bool               `json:"pass"`        // 是否通过硬闸（Whether the hard gate passed）
	Level      string             `json:"level"`       // 信号级别(full_chain/fail/nodata)（Signal level: full_chain/fail/nodata）
	Confidence float64            `json:"confidence"`  // 置信度（Confidence）
	Reasons    map[string]string  `json:"reasons"`     // 各维度理由（Per-dimension reasons）
	// PoolPrivileged 只读读数（2026-12-16 §3.2）：本评估是否属于可吃 T 池/ramp 豁免的
	// 特权形态战法（dragon / n_shape / double_bump 为 true）。唯一赋值来源是
	// patternStrategyKey / _pattern_pool_exempt，不得由账号配置覆盖。
	PoolPrivileged bool `json:"pool_privileged,omitempty"`
}

// CopyReasons 复制维度理由表，供各战法 GenerateSignal 把 eval.Reasons 带进信号（§0929DIM）。
// 为什么要有这个函数而不是让战法直接把 eval.Reasons 的引用挂到信号上：
// 评分对象在部分战法里会被复用/改写（如 N形 的状态机、战法库的热加载重评），
// 信号一旦与评分共享同一张 map，后续改写会顺着引用把**已发出信号的理由**改掉——
// 复盘时看到的理由就不再是触发那一刻的理由。空输入返回 nil（而不是空 map），
// 让下游的 omitempty 与"无理由"判断保持同一口径。
// （CopyReasons clones the dimension-reason map so a signal never shares it with the evaluation object
// that produced it; a nil input yields nil so omitempty and "no reason" stay consistent downstream.）
func CopyReasons(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ExitContext 止盈止损评估的上下文参数。
// 包含了持仓的所有关键信息，用于评估是否应该止盈或止损：
//   - Code/Name: 股票标识
//   - CostPrice: 持仓成本
//   - CurPrice: 当前价格
//   - EntryAt: 入场时间
//   - EntryMeta: 入场时评分明细（包含highest_price等）
//   - DailyK: 日K线历史
//   - Now: 当前时间
//   - ATR/ATRStopMult: ATR动态止损参数
//
// （ExitContext carries parameters for take-profit / stop-loss evaluation.）
type ExitContext struct {
	Code      string             // 股票代码（Stock code）
	Name      string             // 股票名称（Stock name）
	CostPrice float64            // 持仓成本（Cost price）
	CurPrice  float64            // 当前价格（Current price）
	EntryAt   string             // 入场时间（Entry time）
	EntryMeta map[string]float64 // 入场时评分明细（Score details at entry）
	DailyK    []KLine            // 日 K 线历史（Daily K-line history）
	Now       time.Time          // 当前时间（Current time）

	// C4 ATR 动态止损：ATR 为标的当前 ATR（通常 ATR14，缺日K时为 0），
	// ATRStopMult 为止损倍数（≤0 表示未启用、回退固定百分比）。
	// English: C4 ATR dynamic stop — ATR is the instrument's current ATR (usually ATR14, 0 when daily
	// bars are missing); ATRStopMult is the stop multiplier (≤0 = disabled, fall back to fixed percent).
	ATR         float64 // 标的当前 ATR（通常 ATR14，缺日K时为 0）
	ATRStopMult float64 // ATR 止损倍数（≤0 表示未启用、回退固定百分比）

	// MarketStopOffsetPct §DYN-SIZE P5 大盘两态偏移（百分点，叠加在 ATR/固定止损之上）：
	// >0 = 大盘单日冲击 → 放宽止损；<0 = 趋势破位 → 收紧。0 = 不适用（默认，与改造前逐字一致）。
	// 由引擎用 combat_agent.ComputeStopOffsets 解析后注入——战法层不自己拉大盘（纯逻辑）。
	// English: §DYN-SIZE P5 two-state market offset in percentage points, stacked on top of the
	// ATR/fixed stop (>0 loosens on a single-day shock, <0 tightens on a broken trend); 0 = not
	// applicable (default, byte-identical to the pre-change behavior).
	MarketStopOffsetPct float64
}

// ATRStopPct 返回本持仓的有效止损亏损百分比（相对成本）：
// ATRStopMult>0 且 ATR>0 时返回 ATR×mult/成本×100（动态 ATR 止损），否则返回 fallbackPct（固定百分比）。
//
// §DYN-SIZE P5：最后叠加 `MarketStopOffsetPct`（大盘两态偏移）——放宽时止损线更远、收紧时更近。
// 钳到 (0, 100] 区间：偏移不得把止损推到成本价以下（负止损 = 下一轮必卖）或超过 100%。
// English: returns this position's effective stop-loss loss percent (vs cost): ATR×mult/cost×100 when
// ATR stopping is active (ATRStopMult>0 and ATR>0), else the fixed fallbackPct. §DYN-SIZE P5 stacks
// the market offset on top, clamped to (0, 100].
func (c *ExitContext) ATRStopPct(fallbackPct float64) float64 {
	base := fallbackPct
	if c.ATRStopMult > 0 && c.ATR > 0 && c.CostPrice > 0 {
		if atrPct := c.ATR * c.ATRStopMult / c.CostPrice * 100; atrPct > 0 {
			base = atrPct
		}
	}
	if c.MarketStopOffsetPct != 0 {
		base += c.MarketStopOffsetPct
		if base <= 0 {
			base = 0.5 // 钳制：偏移不得制造"必卖"（配置异常时的安全侧）
		}
		if base > 100 {
			base = 100
		}
	}
	return base
}

// KLine 简化的 K 线数据结构（用于退出评估）。（KLine is a simplified bar used for exit evaluation.）
type KLine struct {
	Open   float64 // 开盘价（Open）
	High   float64 // 最高价（High）
	Low    float64 // 最低价（Low）
	Close  float64 // 收盘价（Close）
	Volume float64 // 成交量（Volume）
}

// ExitResult 止盈止损评估结果。
// 包含退出理由和建议优先级，供交易执行层决策。
// 返回nil表示继续持有，返回ExitResult表示应该退出。
//
// （ExitResult is the take-profit / stop-loss evaluation result.）
type ExitResult struct {
	Reason   string   // 退出理由（如 "N形硬止损" / "双凸派发信号"）（Exit reason, e.g. N-shape hard stop / Double Bump distribution）
	Priority Priority // 建议优先级（P1 立即执行 ~ P3 普通关注）（Suggested priority, P1 immediate to P3 normal）
}

// Strategy 战法策略接口。所有具体战法必须实现此接口。
// 这是所有战法的统一接口，确保不同战法可以被相同的方式调用和管理。
// 主要方法：
//   - Name: 返回策略中文名称
//   - Type: 返回信号类型标识
//   - Evaluate: 接收行情数据做评分
//   - GenerateSignal: 将评分转为交易信号
//
// （Strategy is the interface all concrete strategies must implement.）
type Strategy interface {
	Name() string                                                  // 策略中文名称（Strategy display name）
	Type() SignalType                                              // 信号类型（Signal type）
	Evaluate(code string, data interface{}) (*Evaluation, error)   // 评分（Scoring）
	GenerateSignal(code string, eval *Evaluation) (*Signal, error) // 生成信号（Signal generation）
}
