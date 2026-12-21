package paper

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

// Position 模拟持仓。
// SignalPrice 为信号发出时的信号价（辅助参照），CostPrice 为实际撮合价（实时价）。
// English: a paper position. SignalPrice is the reference signal price; CostPrice is the actual
// fill price (live price).
type Position struct {
	Code     string `json:"code"`     // 代码
	Name     string `json:"name"`     // 名称
	Strategy string `json:"strategy"` // 战法
	// StrategyType 该持仓所属战法池类型（fillLocked 时由信号 StrategyType 记录；
	// 卖出时收益按此回池。旧数据/手动买入为空 → 归"其他池"）。
	// English: the strategy-pool type this position belongs to (recorded at fill from the signal's
	// StrategyType; sale proceeds return to that pool on exit. Empty for legacy data / manual buys,
	// which fall into the "other" pool).
	StrategyType string    `json:"strategy_type,omitempty"` // 战法类型
	Qty          int       `json:"qty"`                     // 数量
	CostPrice    float64   `json:"cost_price"`              // 成本价
	Cost         float64   `json:"cost"`                    // 成本
	SignalPrice  float64   `json:"signal_price"`            // 信号价
	SignalAt     time.Time `json:"signal_at"`               // 信号时间
	FilledAt     time.Time `json:"filled_at"`               // 成交时间
	// Mark 最近一次估值价（实时快照，前端展示现价/浮盈用）。
	// English: last mark price from the live snapshot, for live P/L display.
	Mark float64 `json:"mark"` // 市值/标记价
	// ATR 该股 ATR14（开仓信号携带，镜像写 report 账时供 C4/ATR 动态止损距离计算；
	// 手动买入为 0 → 镜像回退固定百分比止损）。
	// English: the stock's ATR14 carried by the opening signal — used by the report-book mirror for
	// C4 ATR dynamic stop distance; 0 for manual buys (mirror falls back to fixed-percentage stops).
	ATR float64 `json:"atr,omitempty"`
	// §C2 成交时点市场 VWAP 与信号价偏差（0/空=未采集，不伪造）。
	// English: §C2 market VWAP at fill time and signal-vs-VWAP premium (zero = not captured).
	MarketVWAP     float64 `json:"market_vwap,omitempty"`
	VWAPPremiumPct float64 `json:"vwap_premium_pct,omitempty"`
	// AnchorPrice §ANCHOR-FIRST（2026-10-24 裁决二）首次买入价锚点＝建仓那笔成交的**含费**
	// 每股成本，与当刻的 CostPrice 同值，但此后**永不被改写**。
	// 为什么必须再养一个价：CostPrice 是盈亏口径，加仓必须摊薄（`addToPositionLocked` 重算
	// `p.Cost/p.Qty`），而止盈/止损/移动止盈的分母跟着摊薄走会造成两个形态——高位加仓把止损线
	// 一起抬高（该砍的砍不掉）、低位摊薄制造假盈利提前触发；移动止盈的 `highest > cost` 前置
	// 更会被一次加仓直接抹掉资格。裁决二把风险线钉回首次买入价，盈亏口径保持摊薄不变。
	// 写入冻结：只在 fillLocked 建仓处写一次；加仓/减仓/改成本一律不碰（由测试锁死）。
	// 0=未知（本批之前落盘的存量持仓）→ 影子期不参与判定、对照表点名，回填属 W3。
	// English: §ANCHOR-FIRST — fee-inclusive per-share cost of the opening fill, written once and
	// never rewritten. CostPrice stays the diluted P&L basis; the anchor is the risk-line basis the
	// ruling froze at the first buy. 0 = legacy position (named in the shadow table, backfilled in W3).
	AnchorPrice float64 `json:"anchor_price,omitempty"`
	// AnchorAt 锚点写入时刻（与建仓同时刻，用于回填审计与"锚点是否可信"判读）。
	// 存量持仓的 AnchorAt 为零值，前端/对照表按 AnchorPrice==0 一并视为未回填。
	// English: when the anchor was stamped (same instant as the opening fill); zero alongside
	// AnchorPrice==0 means "not backfilled".
	AnchorAt time.Time `json:"anchor_at,omitempty"`
	// AnchorSource §DYN-T（方案 §1.6a，六轮前的四轮 T4-6 定口径）锚点是从哪来的：
	//   first_lot         层账里最早那一批的含费买入价（＝真正的首买价，最可信）
	//   first_buy_order   买入历史（实盘 orders/fills）里最早一笔成交单价
	//   cost_fallback     只有摊薄成本可读（存量无层账、又查不到买入历史）
	//   none              什么价都拿不到，AnchorPrice 保持 0
	// 为什么必须留来源而不只留价格：来源决定这道锚点**有没有资格开 T 腿**（none 与空来源不许开；
	// cost_fallback 自 2026-11-18 owner 裁决起允许，已知代价是锚点可能被加仓摊薄、随成本漂移）。
	// 不留来源就没法把"首买成交可证"与"只有摊薄成本"分开，两种基准会在读数面与判据上混成一团。
	// English: provenance decides T eligibility — unknown provenance stays closed, while a
	// cost-derived anchor is admitted by the 2026-11-18 owner ruling at the cost of drift.
	AnchorSource string `json:"anchor_source,omitempty"`
	// Lots §T1-PARTIAL（2026-10-24 裁决三）批次层账：同一交易日买到的股数合成一批。
	// 它只回答"这批哪天买的 ⇒ 今天可卖多少"，不改任何价格口径（结算仍按 CostPrice 摊薄、
	// 风险线仍按 AnchorPrice 冻结）。空层账＝本批之前落盘的存量持仓 ⇒ 退回旧的整仓二值判定。
	// 为什么必须存在：旧实现一个持仓只有一个 FilledAt，且加仓从不刷新它——当日加过仓的持仓
	// 会带着昨日底仓的日期被判"整仓可卖"（T+1 漏放），而全仓今日买入时退出裁决又被整单挡死。
	// English: per-day buy batches, answering only "which day was this lot bought → how much is
	// sellable today". Prices are untouched (settlement stays on the diluted CostPrice, risk lines on the
	// frozen AnchorPrice). An empty ledger means a legacy position and falls back to the old binary rule.
	Lots []PositionLot `json:"lots,omitempty"`
	// Status §T1-PARTIAL 持仓的卖出状态："部分可卖"＝这条持仓此刻有一部分股卖不掉（层账里有当日批）
	// 且另一部分能卖——由建仓/加仓/减仓三条路径按层账重算，不参与任何撮合判定。
	// 为什么要这个字段：裁决三之后"减仓只卖掉一半"变成正常结局，用户必须能在账面上看到
	// "为什么没卖光"，否则会被读成引擎出错。
	// 全仓今日买入（可卖 0）刻意不打标签：那一态的读数已经在 sellable_qty=0 上，把两个维度挤进
	// 同一个字符串，前端就无法分别显示"卖得掉多少"与"为什么卖不掉"。
	// English: sell-side status marker — "部分可卖" only for the mixed case (part T+1-locked, part sellable).
	// Recomputed from the lot ledger on the open/add/trim paths; never feeds an execution decision. The
	// fully-locked case is intentionally unlabelled because sellable_qty=0 already says it.
	Status string `json:"status,omitempty"`
	// EntryMeta 入场评分快照（从信号 Meta 透传；供 report 镜像建仓与策略退出的
	// first_wave_high/pullback_low/entry_nphase/vol_ratio 等判据使用）。
	EntryMeta map[string]float64 `json:"entry_meta,omitempty"`
}

// statusPartSellable §T1-PARTIAL 的展示态文案（唯一写入点，避免各处手打字符串漂移）。
// English: the one status literal written by the partial-sellable path.
const statusPartSellable = "部分可卖"

// PendingExitQty 该持仓名下尚未执行完的残量退出意图股数（0＝无欠账）。
// 语义钉死为"意图量"，不承诺与 Qty−今日批次之和相等：手动加过仓、部分卖出后都只会让意图
// 缩量或提前作废，绝不反向虚增（虚增会把一次已经卖完的退出说成没卖完）。
// English: outstanding residual-exit quantity for this code (0 = nothing owed). Deliberately the intent
// quantity, not a recomputed Qty−intraday sum, so it can never overstate what is still unsold.
func (e *Engine) PendingExitQty(code string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pe := e.pendingExits[code]; pe != nil {
		return pe.WantQty
	}
	return 0
}

// SellableQty 该代码当前可卖股数（与卖出入口同源；不在账返回 0）。
// English: shares sellable now for a code (same source as the sell path; 0 when not held).
func (e *Engine) SellableQty(code string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sellableQtyLocked(e.positions[code], time.Now())
}

// AnchorOrCost 返回风险线应使用的基准价：有锚点用锚点，存量无锚点持仓回落成本价。
// ⚠ 本方法是 §ANCHOR-FIRST **W3 切硬**时的读取入口；W2 影子期不消费它（对照表用 AnchorPrice
// 原值，0 就是"未知"，绝不拿成本价冒充首买价参与对照，否则两侧永远相同、对照表恒绿即恒盲）。
// English: the risk-line basis (anchor when known, diluted cost for legacy positions). This is the W3
// read entry — the W2 shadow table deliberately uses the raw AnchorPrice so "unknown" never masquerades
// as "identical".
func (p *Position) AnchorOrCost() float64 {
	if p.AnchorPrice > 0 {
		return p.AnchorPrice
	}
	return p.CostPrice
}

// MarketValue 返回该持仓按当前估值价的市值。
// English: returns the position's market value at the current mark price.
func (p *Position) MarketValue() float64 { return p.Mark * float64(p.Qty) }

// MarshalJSON 输出持仓字段外加浮动盈亏/滑点/延迟等计算值（前端直接展示）。
// English: marshals the position with computed floating P/L, slippage and latency for the frontend.
func (p Position) MarshalJSON() ([]byte, error) {
	// alias 原始 Position 类型别名（避免自定义 MarshalJSON 造成无限递归）。
	type alias Position
	// SellableQty §T1-PARTIAL 可卖量上屏：前端"减仓"要知道今天到底能卖多少，否则用户填的量
	// 一定被引擎封顶、看不出发生了什么。口径与卖出入口完全同源（同一个 LayersOfPosition），
	// 不是第二把尺子。
	return json.Marshal(&struct {
		alias
		Pnl         float64 `json:"pnl"`
		PnlPct      float64 `json:"pnl_pct"`
		SlippagePct float64 `json:"slippage_pct"`
		LatencySec  int64   `json:"latency_sec"`
		SellableQty int     `json:"sellable_qty"`
	}{
		alias:       alias(p),
		Pnl:         p.PnL(),
		PnlPct:      round2(p.PnLPct()),
		SlippagePct: round2(p.SlippagePct()),
		LatencySec:  p.LatencySec(),
		SellableQty: LayersOfPosition(&p, time.Now()).Sellable,
	})
}

// PnL 返回浮动盈亏（正=盈利）。
// English: returns the floating P/L (positive = profit).
func (p *Position) PnL() float64 { return (p.Mark - p.CostPrice) * float64(p.Qty) }

// PnLPct 返回浮动盈亏百分比（相对成本）。
// English: returns the floating P/L percent relative to cost.
func (p *Position) PnLPct() float64 {
	if p.Cost <= 0 {
		return 0
	}
	return (p.MarketValue() - p.Cost) / p.Cost * 100
}

// SlippagePct 返回「成交价 vs 信号价」滑点百分比（正=买贵了）。
// English: the fill-vs-signal price slippage percent (positive = filled higher than signal).
func (p *Position) SlippagePct() float64 {
	if p.SignalPrice <= 0 {
		return 0
	}
	return (p.CostPrice - p.SignalPrice) / p.SignalPrice * 100
}

// LatencySec 返回信号发出→成交的延迟秒数。
// English: returns the seconds from signal generation to fill.
func (p *Position) LatencySec() int64 {
	if p.SignalAt.IsZero() {
		return 0
	}
	d := int64(p.FilledAt.Sub(p.SignalAt).Seconds())
	if d < 0 {
		return 0
	}
	return d
}

// Trade 一笔模拟成交记录（买入含信号价参照与延迟）。
// English: one paper fill. Buys carry the reference signal price and latency.
type Trade struct {
	Code     string `json:"code"`     // 代码
	Name     string `json:"name"`     // 名称
	Strategy string `json:"strategy"` // 战法
	// StrategyType 该成交所属战法池类型（分池/盘后研究落库归类用；空=其他池/手动）。
	// English: the strategy-pool type of this fill (for pooling and post-close research export; empty =
	// the other pool / manual).
	StrategyType string    `json:"strategy_type,omitempty"` // 战法类型
	Side         string    `json:"side"`                    // buy / sell（买入/卖出）
	Price        float64   `json:"price"`                   // 价格
	SignalPrice  float64   `json:"signal_price,omitempty"`  // 信号价
	Qty          int       `json:"qty"`                     // 数量
	Amount       float64   `json:"amount"`                  // 成交额
	Time         time.Time `json:"time"`                    // 时间
	// LatencySec 信号发出→成交 的秒数（买入时记录；量化信号时效性）。
	// English: seconds from signal generation to fill (recorded on buys; quantifies signal timeliness).
	LatencySec int64 `json:"latency_sec,omitempty"` // 信号→成交延迟（秒）
	// Fee 本笔成交费用（佣金+印花税，§R1/R2 费用入账审计字段；0=未收费）。
	// English: fees charged on this fill (commission + stamp tax; audit field for fee accounting).
	Fee    float64 `json:"fee,omitempty"`    // 本笔成交费用（佣金+印花税）
	Reason string  `json:"reason,omitempty"` // 原因
	// §C2 成交时点市场 VWAP 与偏差（0/空=未采集）。
	MarketVWAP     float64 `json:"market_vwap,omitempty"`
	VWAPPremiumPct float64 `json:"vwap_premium_pct,omitempty"`
}

// ── §R1/R2 费用模型（A股口径）───────────────────────────────────────────
// 佣金 = max(成交额 × CommissionRate, MinCommission)；印花税 = 卖出成交额 × StampTaxRate（仅卖出，
// 无最低）；费率 ≤0 视为不收（兼容既有测试/用户配置）。须持锁调用（读 cfg 快照语义）。

// buyFeeLocked 计算买入佣金：成交额 × 费率（含最低佣金封底），费率≤0 视为不收。须持锁调用。
func (e *Engine) buyFeeLocked(cost float64) float64 {
	if e.cfg.CommissionRate <= 0 {
		return 0
	}
	fee := cost * e.cfg.CommissionRate
	if e.cfg.MinCommission > 0 && fee < e.cfg.MinCommission {
		fee = e.cfg.MinCommission
	}
	return fee
}

// sellFeeLocked 计算卖出费用：佣金（含最低佣金封底）+ 印花税（仅卖出收取）。须持锁调用。
func (e *Engine) sellFeeLocked(proceeds float64) float64 {
	fee := 0.0
	if e.cfg.CommissionRate > 0 {
		fee = proceeds * e.cfg.CommissionRate
		if e.cfg.MinCommission > 0 && fee < e.cfg.MinCommission {
			fee = e.cfg.MinCommission
		}
	}
	if e.cfg.StampTaxRate > 0 {
		fee += proceeds * e.cfg.StampTaxRate
	}
	return fee
}

// Order 订单生命周期记录（阶段1.3）：一次"信号→订单→结果"的完整审计条目，
// 与 Trade（仅成交）互补——被拒绝/部分成交的尝试也留痕，便于复盘为何没买进/没卖出。
// English: an order-lifecycle record (one full signal→order→outcome audit entry), complementing
// Trade (fills only) — rejected/partial attempts are kept too, so missed fills are reviewable.
type Order struct {
	ID           string    `json:"id"`                      // 订单号（ord_<seq>）
	Code         string    `json:"code"`                    // 股票代码
	Name         string    `json:"name"`                    // 股票名称
	Strategy     string    `json:"strategy"`                // 战法名
	StrategyType string    `json:"strategy_type,omitempty"` // 战法池类型
	Side         string    `json:"side"`                    // buy / sell（买入/卖出）
	Kind         string    `json:"kind"`                    // 来源：自动撮合/手动买入/自动清仓/自动减仓/手动卖出/手动减仓
	SignalPrice  float64   `json:"signal_price,omitempty"`  // 信号价（参照）
	Price        float64   `json:"price"`                   // 成交价（rejected 时为 0）
	Qty          int       `json:"qty"`                     // 成交数量（rejected 0；partial 为部分量）
	Status       string    `json:"status"`                  // filled=全部成交 / partial=部分成交 / rejected=已拒绝
	Reason       string    `json:"reason,omitempty"`        // 拒绝原因或触发理由（告警文案）
	CreatedAt    time.Time `json:"created_at"`              // 下单时间
}

// orderSeq 订单号自增（进程内唯一即可，重启从时间戳续）。
// English: in-process order sequence; restarts reseed from the timestamp.
var orderSeq atomic.Int64

// newOrderID 生成全局唯一订单 ID（格式 ORD + 纳秒时间戳）。
func newOrderID() string {
	return fmt.Sprintf("ord_%d_%d", time.Now().Unix(), orderSeq.Add(1))
}

// EquityPoint 净值序列（按交易日一个点）。
// English: an equity-curve point, one per trading day.
type EquityPoint struct {
	Date  string  `json:"date"`  // YYYY-MM-DD（交易日）
	Value float64 `json:"value"` // 总资产 = 现金 + 持仓市值
	Cash  float64 `json:"cash"`  // 现金
}

// Stats 绩效与信号质量汇总。
// English: performance and signal-quality summary.
type Stats struct {
	InitialCapital float64 `json:"initial_capital"`  // 初始资金
	Cash           float64 `json:"cash"`             // 现金
	MarketValue    float64 `json:"market_value"`     // 市值
	TotalValue     float64 `json:"total_value"`      // 总资产
	TotalReturnPct float64 `json:"total_return_pct"` // 总收益率
	RealizedPnl    float64 `json:"realized_pnl"`     // 已实现盈亏
	OpenPositions  int     `json:"open_positions"`   // 持仓数
	WinRatePct     float64 `json:"win_rate_pct"`     // 已平仓胜率
	// 信号质量统计：买入信号→成交 的滑点与延迟
	FilledBuys        int     `json:"filled_buys"`         // 已撮合的买入信号数
	AvgSlippagePct    float64 `json:"avg_slippage_pct"`    // 平均滑点%（成交价相对信号价）
	AvgLatencySec     float64 `json:"avg_latency_sec"`     // 平均信号→成交延迟（秒）
	MaxLatencySec     int64   `json:"max_latency_sec"`     // 最大延迟（秒）
	SlippageCost      float64 `json:"slippage_cost"`       // 滑点累计成本（元，相对信号价多花的钱）
	SignalAmountPct   float64 `json:"signal_amount_pct"`   // 滑点成本占初始资金比（%）
	TodayReturnPct    float64 `json:"today_return_pct"`    // 当日收益%
	EquityCurvePoints int     `json:"equity_curve_points"` // 净值点数量
	// §R2.2 绩效指标（净值序列计算）
	SharpeRatio float64 `json:"sharpe_ratio,omitempty"`     // 年化夏普比率
	MaxDrawdown float64 `json:"max_drawdown_pct,omitempty"` // 最大回撤%
	Calmar      float64 `json:"calmar,omitempty"`           // Calmar 比率
	Expectancy  float64 `json:"expectancy_pct,omitempty"`   // 每笔期望收益率%
	// §SHORT-3 融券做空侧统计（做空池未开设时全为 0，前端按 enabled 显隐）。
	// English: §SHORT-3 short-book stats (all zero when the pool isn't funded; the frontend gates on enabled).
	ShortEnabled    bool    `json:"short_enabled,omitempty"`     // 做空侧是否启用
	ShortCash       float64 `json:"short_cash,omitempty"`        // 做空池可用现金
	ShortMarginUsed float64 `json:"short_margin_used,omitempty"` // 冻结保证金合计
	ShortFloatPnl   float64 `json:"short_float_pnl,omitempty"`   // 空头浮动盈亏合计
	ShortRealized   float64 `json:"short_realized,omitempty"`    // 空头已实现盈亏累计
	ShortPositions  int     `json:"short_positions,omitempty"`   // 空头持仓数
	ShortEquity     float64 `json:"short_equity,omitempty"`      // 做空侧权益（现金+保证金+浮动）
}

// StrategyPoolState 一个战法资金池的展示快照（前端分仓条）。
// Cost/Realized/Floating/ReturnPct 为该池持久化的累计表现：买入按成交成本累计（卖出不减，
// 收益仍记该池），卖出按实现盈亏累计，浮动盈亏按当前持仓现价估算；
// 总涨跌幅 = (已实现 + 浮动) / 累计买入成本。Stats 为该池独立的绩效/信号质量汇总（前端
// 切换到该池 tab 时，页顶统计卡/信号质量卡据此展示，与全局统计并列）。
// BuyRule 为该池当前生效的买入纪律（§A3 前端预填；nil=未设置纪律，仅受全局约束）。
// English: one strategy cash pool's display snapshot (frontend allocation strip).
// Cost/Realized/Floating/ReturnPct are the pool's persisted cumulative performance; Stats is the
// pool's own performance/signal-quality summary. BuyRule is the pool's active buy discipline
// (§A3 frontend prefill; nil = no discipline set).
type StrategyPoolState struct {
	Key       string  `json:"key"`       // 策略类型（""=其他/手动池）
	Label     string  `json:"label"`     // 展示名
	Cash      float64 `json:"cash"`      // 池内可用现金
	RatioPct  float64 `json:"ratio_pct"` // 占总现金比例（%）
	Positions int     `json:"positions"` // 池内持仓数
	// MaxPos 该池持仓上限（0=不单独设限，仅受全局上限约束；与全局解耦可自定义）。
	// English: this pool's position cap (0 = no per-pool limit, only the global cap applies; decoupled
	// from the global cap and customizable).
	MaxPos    int     `json:"max_pos"`    // 持仓上限
	Cost      float64 `json:"cost"`       // 累计买入成本（按买入后计数，卖出不减）
	Realized  float64 `json:"realized"`   // 已实现盈亏（卖出结算，仍记本池）
	Floating  float64 `json:"floating"`   // 浮动盈亏（当前持仓市值 - 成本）
	ReturnPct float64 `json:"return_pct"` // 总涨跌幅（%）= (已实现+浮动)/累计成本
	Stats     Stats   `json:"stats"`      // 该池独立绩效/信号质量汇总（前端分仓 tab 统计卡用）
	// BuyRule 该池当前生效的买入纪律快照（nil=未设置）。§A3 分仓设置弹窗预填用。
	BuyRule *PoolBuyRule `json:"buy_rule,omitempty"` // 该池买入纪律
}

// PoolPerf 一个战法资金池的持久化表现（成本基准 + 已实现盈亏）。
// English: a strategy pool's persisted performance (cost basis + realized P&L).
type PoolPerf struct {
	Cost     float64 `json:"cost"`     // 累计买入成本（按买入后计数，卖出不减）
	Realized float64 `json:"realized"` // 已实现盈亏（卖出结算，仍记本池）
}

// markPriceLocked 持仓估值价：实时标记优先，缺失回落成本价。
// English: position mark price — live mark first, cost price as fallback.
func (e *Engine) markPriceLocked(p *Position) float64 {
	if p.Mark > 0 {
		return p.Mark
	}
	return p.CostPrice
}

// MarkToMarket 用实时快照价更新持仓估值价。
// English: updates position mark prices from the live snapshot.
func (e *Engine) MarkToMarket(quotes map[string]*data.StockInfo) {
	if !e.cfg.Enabled {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	changed := false
	for code, p := range e.positions {
		if q, ok := quotes[code]; ok && q != nil && q.Price > 0 {
			if p.Mark != q.Price {
				p.Mark = q.Price
				changed = true
			}
		}
	}
	if changed {
		e.persist()
	}
	// §SHORT-3 做空侧估值：刷新空头现价 + 按日计提融券利息 + 涨幅止损强制买回。
	// English: §SHORT-3 — mark the short book, accrue daily lending interest, force-cover rallies.
	e.shortMarkToMarketLocked(quotes)
}

// Snapshot 记录当日净值（同一交易日只保留最新一个点）。
// 值变化才落盘：同日净值不变（价格未波动）不再重复写盘，
// 避免近实时循环每 5s 一次的无意义 IO/日志压力（低配服务器磁盘与 CPU 友好）。
// English: records the day's equity (one point per trading day, overwritten when the day repeats).
// Persists only when the value actually changes — a same-day identical value is not rewritten,
// cutting the pointless every-5s write (friendly to the small server's disk and CPU).
func (e *Engine) Snapshot(now time.Time) {
	if !e.cfg.Enabled {
		return
	}
	// §反馈修复：从未成交过 → 不记录净值点（否则每天一个平线点，"没有买入也有净值曲线"）。
	// 首笔成交后自动开始正常记录；Reset 清盘后回到不记录状态直到再成交。
	if !e.hasFilled {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	date := cntime.DayOf(now) // §TZ1
	mv := e.marketValueLocked()
	// §SHORT-3 净值并入做空侧（shortCash + 担保占用 + 浮动盈亏，见 shortEquityLocked）。
	// English: §SHORT-3 — total equity includes the short book (cash + frozen margin + floating P&L).
	val := e.cash + mv + e.shortEquityLocked()
	// §T-COST B5：每轮估值给影子账落一个点（与真实净值同频）。放在"值没变就不写"之前——
	// 真实权益不动时影子账仍可能因跳过 T 腿而偏离，早退会让归因曲线出现整段空洞。
	if e.shadowNoTOn {
		e.tShadowSampleLocked(now)
	}
	if len(e.equity) > 0 && e.equity[len(e.equity)-1].Date == date {
		last := &e.equity[len(e.equity)-1]
		if last.Value == val && last.Cash == e.cash {
			return
		}
		*last = EquityPoint{Date: date, Value: val, Cash: e.cash}
	} else {
		e.equity = append(e.equity, EquityPoint{Date: date, Value: val, Cash: e.cash})
	}
	e.persist()
}

// marketValueLocked 返回持仓市值（须持锁调用）。
// English: total market value of open positions (caller must hold the lock).
func (e *Engine) marketValueLocked() float64 {
	mv := 0.0
	for _, p := range e.positions {
		mv += p.MarketValue()
	}
	return mv
}

// Positions 返回持仓快照（按代码排序）。
// English: returns a snapshot of open positions (sorted by code).
func (e *Engine) Positions() []Position {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Position, 0, len(e.positions))
	for _, p := range e.positions {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// Holds 判断该模拟盘账本当前是否持有某代码（供按账号逐仓路由卖出信号使用）。
// English: reports whether this paper book currently holds the given code (used by per-account
// sell-signal routing so a sell only reaches the account that actually holds the position).
func (e *Engine) Holds(code string) bool {
	if code == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.positions[code]
	return ok && p != nil && p.Qty > 0
}

// Stats 汇总绩效与信号质量指标（全账号）。
// English: aggregates performance and signal-quality metrics (whole account).
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.statsFor(nil)
}
