// gate.go — §WS-C 风控闸口统一入口（B2/B3 收口）。
//
// 背景：审计发现 `internal/risk` 只有 M8Check 被接线，CheckSignal/PositionLimitCheck/CheckDrawdown
// 是零生产调用死代码；实盘守卫却散落在 controller.placeOrder（ST/黑名单/纪律/白名单/仓位上限）、
// combat_agent 卖出侧与 discipline 探针——同一只股的安全判定无单一权威入口，新增闸口易漏装；
// 且缺机构级闸：日内已实现亏损熔断、单票市值集中度、涨跌停不可追单、行情新鲜度硬闸。
//
// Gate 把 controller 的下单前置守卫收敛到 CheckLiveOrder 单一入口（controller 只保留 orderMu
// 串行、幂等与 executor 分发），并新增上述四类闸（全部默认关，配置启用，命中即拒单+记录+告警）。
//
// English: §WS-C unifies every live-order pre-check behind a single authoritative RiskGate entry point
// (the controller keeps only serialization, idempotency and executor dispatch), and adds four
// institutional gates — intraday realized-loss circuit breaker, single-stock value concentration,
// limit-up/down chase blocking, and quote-staleness hard gate — all off by default, each recording a
// risk_gates hit and alerting when it trips.
package risk

import (
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// SideBuy/SideSell 下单方向（与 trading 包同语义，避免包循环依赖而镜像常量）。
// English: order sides mirroring the trading package constants (avoids an import cycle).
const (
	SideBuy  = "买入"
	SideSell = "卖出"
)

// 风控闸名具名常量（§RISK-GATES-EXPLICIT，2026-12-11）。
//
// 为什么要有这一层：闸名此前是散落在 checks 切片里的裸字符串，写错一个字读面就分家
// （risk_gates 表按 gate 列聚合，`"stale_quote"` 与 `"stalequote"` 会成为两行），
// 而且"一共几道闸"只能人肉数代码。这里把闸名收敛成具名常量、由 AllRiskGates() 派生全名单，
// 「漏登记一道闸」从此可以被一条断言抓住，而不是靠读代码。
//
// 铁律：常量值 = 历史字符串原样，一个字节都不改。risk_gates 里已经落库的历史行按这些字符串
// 聚合，改值等于把过去的留痕切到另一道闸名下（存量数据无迁移）。
//
// English: named gate identifiers (value == the historical literal, byte-for-byte, so previously
// recorded risk_gates rows keep aggregating correctly). AllRiskGates() derives the full list so a
// forgot-to-register gate becomes an assertion failure instead of a manual code count.
const (
	// GateSideUnknown 方向白名单前置 fail-close（未知方向直接拒单，不是 checks 表的一员，
	// 但同属"能出现在 risk_gates.gate 列里的闸名"，故一并纳入全名单）。
	GateSideUnknown = "side_unknown"
	// GateST ST/退市股禁买。
	GateST = "st"
	// GateQuadrantBlock §FLOW-QUADRANT 四象限硬拒买。
	GateQuadrantBlock = "quadrant_block"
	// GateBlacklist 个股黑名单禁买。
	GateBlacklist = "blacklist"
	// GateMaxOrderAmount 单笔金额绝对帽。
	GateMaxOrderAmount = "max_order_amount"
	// GateT1Sellable T+1 可卖量（含在途卖单）。
	GateT1Sellable = "t1_sellable"
	// GateLimitUpDown 涨停不可追买 / 跌停不可追卖。
	GateLimitUpDown = "limit_up_down"
	// GateStaleQuote 行情新鲜度硬闸。
	GateStaleQuote = "stale_quote"
	// GatePriceCrossCheck §XCHECK 价格复核闸。
	GatePriceCrossCheck = "price_cross_check"
	// GateDayLoss 日内已实现亏损熔断。
	GateDayLoss = "day_loss"
	// GateConcentration 单票市值集中度。
	GateConcentration = "concentration"
	// GateSectorExposure §C1 行业敞口。
	GateSectorExposure = "sector_exposure"
	// GateConceptExposure §C1-V2 概念敞口。
	GateConceptExposure = "concept_exposure"
	// GateBuyDiscipline 买入纪律（已成交笔数/预算/可用资金）。
	GateBuyDiscipline = "buy_discipline"
	// GateWhitelist 战法白名单。
	GateWhitelist = "whitelist"
	// GateMaxPositions 持仓数上限。
	GateMaxPositions = "max_positions"
)

// AllRiskGates 返回全部风控闸名的权威清单（含入口方向闸 side_unknown）。
//
// 顺序 = CheckLiveOrder 的实际评估顺序（side_unknown 在最前），读面/门禁/前端共用这一份，
// 不再各自维护字符串表。新增闸必须同时登记到 checks 里，否则
// 「len(AllRiskGates()) == len(checks)+1」这条断言会红。
//
// English: authoritative list of every gate name (entrance side-whitelist gate first, then the
// checks-slice order). Derived from the same source the gate itself iterates, so a new gate that is
// forgotten in checks trips the length assertion instead of silently missing from read surfaces.
func AllRiskGates() []string {
	return []string{
		GateSideUnknown,
		GateST,
		GateQuadrantBlock,
		GateBlacklist,
		GateMaxOrderAmount,
		GateT1Sellable,
		GateLimitUpDown,
		GateStaleQuote,
		GatePriceCrossCheck,
		GateDayLoss,
		GateConcentration,
		GateSectorExposure,
		GateConceptExposure,
		GateBuyDiscipline,
		GateWhitelist,
		GateMaxPositions,
	}
}

// LiveOrder 下单风控视图：Gate 需要的全部判定字段（由 controller 从 OrderRequest 装配，
// 行情相关字段缺失时相应闸 fail-open 跳过——宁可放行也不因数据缺口误拦）。
// English: the risk view of an order — all fields the gate needs, assembled by the controller from the
// order request; quote fields that are absent make their gates fail open.
//   - SignalID     信号唯一标识（幂等键；买入纪律统计时排除本单自身）；
//   - Code         证券代码（带后缀，黑名单/涨跌停/集中度/T+1 判定主键）；
//   - Name         证券名称（ST/退市风险判定依据）；
//   - Strategy     战法显示名；StrategyID 战法库规则 ID；StrategyType 规范战法 ID
//     （白名单判定三键，任一命中即视为在白名单内）；
//   - Side         买卖方向（SideBuy/SideSell）；§N-4（2026-09-22 修复批）：**方向不做 fail-open**——
//     非这两值的订单在 CheckLiveOrder 入口即拒（fail-close），理由见该函数注释；
//   - Price        参考委托价；Qty 股数；Amount 委托金额（元；缺失时按 Qty×Price 回退估算）。
type LiveOrder struct {
	SignalID     string
	Code         string
	Name         string
	Strategy     string
	StrategyID   string
	StrategyType string
	Side         string
	Price        float64
	Qty          int
	Amount       float64

	// StalenessMs 行情快照陈旧度（毫秒；-1=未提供，StaleQuoteGuard 跳过）。
	// CurrentPrice 现价（集中度闸用；0=未提供）。PrevClose 昨收（涨跌停闸用；0=未提供）。
	StalenessMs  int64
	CurrentPrice float64
	PrevClose    float64

	// DynamicBudget §DYN-SIZE-v3：本单由动态预算生成，旧的持仓数/每日次数/每日预算/战法分配让位
	// （预算已在执行层按 35% 额度减额）；行业/单票检查仍保留为第二道保险，不因本标记放行。
	// English: v3 dynamic-budget marker — legacy count/budget/strategy-alloc gates yield because the
	// executor already shrank the order to the 35% rooms; sector/single-stock checks still apply as a
	// second safety net and are NOT bypassed by this flag.
	DynamicBudget bool

	// IntradayT §DYN-T（批 7 / W8-A）：本单是日内回转的一条腿（正 T 买腿 / 反 T 卖腿）。
	// 只有**买方向**会被集中度净额化，且必须过下面 checkConcentration 里的可卖量复核；
	// 卖方向本来就不增集中度，这个标志对它是纯留痕。
	// English: intraday round-trip marker. Only buy legs can be netted, and only after the
	// sellable-base re-check inside checkConcentration; sell legs never add concentration anyway.
	IntradayT bool

	// QuadrantDecision §FLOW-QUADRANT 四象限决策（由定权层 Decision 带出，唯一最后一道硬拒买闸消费）。
	// "block_buy"=禁抄底/禁加仓命中→拒单；空/其它=不拦。做空方向的单不会带 block_buy（定权层只判 buy&&做多）。
	QuadrantDecision string
	QuadrantReason   string
}

// Verdict 单笔下单的风控裁定。
// English: Verdict is the risk ruling for one live order.
type Verdict struct {
	// Pass 是否通过风控（true=全部闸口放行）。
	Pass bool `json:"pass"`
	// Action 建议动作：pass=放行 / block=阻断 / wait=等待（预留）。
	Action string `json:"action"` // pass/block/wait
	// Gate 命中的闸口标识（与 checks 表中 gate 字段一致；放行时为空）。
	Gate string `json:"gate"` // 命中的闸口标识
	// Reason 阻断原因（人可读，写入 risk_gates 留痕与告警内容）。
	Reason string `json:"reason"`
	// Alert 非空=触发上层告警的标题（仅新机构级闸会携带）。
	Alert string `json:"alert,omitempty"` // 非空=触发上层告警的标题
	// Blocked 是否被彻底阻断（不进入后续下单流程；与 Action=block 同义）。
	Blocked bool `json:"blocked"`
	// ClampQty §T1-PARTIAL-W5 减量放行时**允许报出的股数**（0=不钳位，按原请求量下单）。
	// 只有 Pass=true 且 ClampQty>0 才有意义：调用方必须把下单量改成这个值，否则闸门等于没生效
	// （这正是 §WS-C 要防的"闸判了但执行层不认"）。它不改 Action/Reason 语义，仍是一次放行。
	// English: §T1-PARTIAL-W5 — the share count actually allowed through (0 = no clamping). Only
	// meaningful with Pass=true; the caller MUST replace the order qty with it.
	ClampQty int `json:"clamp_qty,omitempty"`
}

// Gate 下单风控闸：依赖本地账本（store）与归属账号，产出阻断裁定并记录命中。
// English: Gate is the live-order risk gate backed by the local ledger and the owning account.
type Gate struct {
	// st 本地账本（持久化持仓/委托/账户快照；买入纪律与 M8 判定的数据源），可空（为空时相关闸跳过）。
	st *store.DB
	// userID 归属资金账号（账本查询与 risk_gates 留痕均按账号过滤）。
	userID string
	// legacyCashGlobal 是否允许读 user_id='' 遗留资金行（仅 owner/旧部署）。
	legacyCashGlobal bool
	// now 时间源（可注入便于测试；交易日期与券商快照新鲜度判定均基于此）。
	now func() time.Time
	// onGate 告警回调（可空；仅 alert=true 的新闸命中时以 high 级别触发）。
	onGate func(level, title, content string)
	// crossPrice §XCHECK 2026-09-22 C批：独立复核价格源（code→价格，可空=闸跳过）。
	// 由装配层注入 DataCoordinator.CrossCheckPrice（新浪→腾讯→东财多源链），与本单行情
	// 快照来源解耦——复核的是「两源同刻价差」，快照自身脏了也能被这层抓出来。
	// English: §XCHECK independent cross-check price source (nil = gate skipped), wired from the
	// data coordinator so the reference price is verified against a different multi-source chain.
	crossPrice func(code string) (float64, error)
	// realizedPnlFn §0926E2E-W1A 测试缝（包内注入，生产为 nil 走 st.TodayRealizedPnl）：
	// 注入点选在"闸读盈亏"而不是造假 DB——store.DB 是具体类型且无裸 SQL 出口，
	// 用例只需要证明"查询报错→拒单、报数→照常"这一条语义。
	// English: package-internal test seam for the realized-PnL read (nil = use st).
	realizedPnlFn func(userID, day string) (float64, error)
	// stratFilledFn / stratFrozenFn §STRATEGY-FIX（2026-10-06 波 1）测试缝（包内注入，生产为 nil 走 st）：
	// 战法维两本账的「查询报错 → 子闸 fail-closed 拒单」分支用关库跑不到——checkBuyDiscipline
	// 开头先把全局三本账（已成交/在途/卖出回款）读掉，库一关就红在 "read buy fills"，
	// 永远走不到子闸 2b。而「在途冻结那一条会报错吗」恰恰是本批新加的账，必须有真反证，
	// 所以沿用 realizedPnlFn 的同一种缝：注入点选在闸读数这一步，不造假 DB。
	// English: package-internal test seams for the two per-strategy ledgers (nil = use st), same
	// shape as realizedPnlFn — closing the whole DB trips the global ledgers before sub-gate 2b runs.
	stratFilledFn func(userID, day, strategyKey string) (float64, error)
	// stratFrozenFn 战法维在途冻结读数（见上一字段注释）。
	stratFrozenFn func(userID, day, strategyKey string) (float64, error)
	// industryOf §C1 行业来源（code→行业名；nil=闸跳过）。由装配层注入 DataCoordinator，
	// 避免 risk 包依赖 data 的具体协调器（也便于测试注入固定行业）。
	// English: §C1 industry source injected by the assembly layer (nil = gate skipped).
	industryOf func(code string) string
	// conceptMinCoverage §C1-V2 概念库覆盖率门槛（%）：低于该值 → 概念敞口闸弃权（fail-open）。
	// 由装配层从 rules.concept.min_coverage_pct 注入；<=0 时按 95。
	// English: §C1-V2 concept coverage floor; below it the concept gate abstains (fail-open).
	conceptMinCoverage float64
	// conceptMaxStaleness §C1-V2 概念数据最大陈旧时长（<=0=不检查）。
	conceptMaxStaleness time.Duration
}

// NewGate 创建风控闸。onGate 可空（命中时告警回调；新闸默认高优告警，存量守卫不告警）。
// English: NewGate builds a risk gate; onGate may be nil (new gates alert high, legacy guards don't).
func NewGate(st *store.DB, userID string, onGate func(level, title, content string)) *Gate {
	return &Gate{st: st, userID: userID, now: time.Now, onGate: onGate}
}

// SetLegacyCashGlobal 设置资金读取是否允许 legacy 全局行（与 Controller 同口径）。
func (g *Gate) SetLegacyCashGlobal(v bool) { g.legacyCashGlobal = v }

// cashAccount 按闸的资金口径读账户（owner 允许 legacy；其他账号只看自己的行）。
func (g *Gate) cashAccount() (store.RealAccount, error) {
	if g.st == nil {
		return store.RealAccount{}, nil
	}
	return g.st.GetRealAccountScoped(g.userID, g.legacyCashGlobal)
}

// totalAssets 读取总资产（现金+持仓市值），口径同 cashAccount。
func (g *Gate) totalAssets() (float64, error) {
	if g.st == nil {
		return 0, nil
	}
	return g.st.TotalAssetsScoped(g.userID, g.legacyCashGlobal)
}

// gateBook §MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 1）：闸的账户维度读数，两维各自选源。
//
//	柜台资金回报新鲜（§M12-A 那把 30 分钟尺，真源 store.CashReportFresh）⇒ 逐字今天：
//	  Cash/Total 都取柜台口径，source=counter，本批对行为零影响。
//	柜台不新鲜 **且** owner 维护了当日手动账 ⇒ Cash/Total 取手动账，source=manual；
//	  手动总资产优先取 owner 填的合计，没填则「手动现金 + Σ手动持仓×成本价」——
//	  成本价口径必须在 reason 里点名（它会让集中度分母偏小或偏大，是已知的近似，不是精确市值）。
//	两本账都拿不到 ⇒ 原样返回柜台值（可能是零值/陈旧值），调用方走改前的保守分支。
//
// 为什么不在这里判"10 分钟"（闸3/闸4 内联那把尺）：那两闸的 10 分钟是**对券商余额的保守折算**，
// 语义是"这个数可能已经花掉一部分"；手动账没有这个问题（它本来就是人刚敲的），
// 所以手动腿一律全额、不折算——把两件事折成一把尺会同时改坏两个方向。
type gateBook struct {
	Cash        float64
	CashAt      string
	CashSource  string // counter | manual | none（none=柜台读不到且没有当日手动账）
	Total       float64
	TotalSource string
	ManualDay   string
}

// gateBook 把「这一本账现在是谁给的」收成一处（§MANUAL-BOOK-UNIFY 裁决 1）：
// 柜台资金在 §M12-A 30 分钟窗内就吃柜台；否则仅当当日手动资金可用
// （asof 属今日、未被柜台接管）才回落手动；读不到一律保持柜台原值、留 CashSource=none，
// 由上层 fail-closed——静默换成空账会在桥断当天放行买入。
// English: single source selection for the account book; fresh counter cash wins, a same-day
// manual book is the fallback, and an unreadable book stays fail-closed instead of faking zero.
func (g *Gate) gateBook() gateBook {
	b := gateBook{CashSource: "none", TotalSource: "counter", ManualDay: g.today()}
	if g.st == nil {
		return b
	}
	acc, err := g.cashAccount()
	if err == nil {
		b.Cash = acc.AvailableCash
		b.CashAt = acc.UpdatedAt
		if store.CashReportFresh(acc.UpdatedAt, g.now()) {
			b.CashSource = "counter"
			if total, terr := g.totalAssets(); terr == nil {
				b.Total = total
			}
			return b
		}
	}
	v, verr := g.st.ManualBookViewFor(g.userID, b.ManualDay)
	if verr != nil {
		// 手动账可用性读失败＝旁路故障，不许改变主链读数：两维维持柜台原值（可能已陈旧），
		// 由 §M12-A 的 fresh 判据自己 fail-close。这里若折成空账或 0 会当场解开买入。
		// English: a broken manual-book read must not change the main-chain values; stay fail-closed.
		log.Printf("[risk] §MANUAL-BOOK 手动账读取失败（按不可用处理，保持柜台原值）uid=%s: %v", g.userID, verr)
		return b
	}
	if v.CashUsable {
		b.Cash = v.Cash.Account.AvailableCash
		b.CashAt = v.CashAsOf
		b.CashSource = "manual"
		total := v.Cash.Account.TotalAsset
		if total <= 0 {
			total = b.Cash
			for _, p := range v.Positions {
				price := p.CostPrice
				total += price * float64(p.Qty)
			}
		}
		b.Total = total
		b.TotalSource = "manual"
		return b
	}
	// 资金维度不可用，但持仓维度可能可用（两维独立）：总资产仍按柜台口径给，
	// 免得"没录资金"把集中度分母凭空变成 0 而让闸整道弃权（弃权＝放行，方向是放钱）。
	return b
}

// gatePositionForGates 该码在闸里的持仓读数（柜台快照属于当前交易日 ⇒ 柜台；否则手动今日行）。
// 返回 ok=false 表示两本账都没有这一码（调用方按改前"查不到"分支走，不新造放行路径）。
func (g *Gate) gatePositionForGates(code string) (qty int, cost, cur float64, source string, ok bool) {
	if g.st == nil {
		return 0, 0, 0, "none", false
	}
	p, err := g.st.RealPositionByCodeForUser(g.userID, code)
	if err == nil && p.Qty > 0 {
		if positionSnapshotFresh(p.UpdatedAt, g.today()) {
			return p.Qty, p.CostPrice, p.CurPrice, "counter", true
		}
	}
	v, verr := g.st.ManualBookViewFor(g.userID, g.today())
	if verr != nil || !v.PositionsUsable {
		// 手动账不可用 ⇒ 回落柜台原值（哪怕快照陈旧），与改前逐字一致。
		if err == nil && p.Qty > 0 {
			return p.Qty, p.CostPrice, p.CurPrice, "counter", true
		}
		return 0, 0, 0, "none", false
	}
	for _, mp := range v.Positions {
		if mp.TsCode == code {
			return mp.Qty, mp.CostPrice, 0, "manual", true
		}
	}
	// 手动账可用但没有这一码：柜台有就用柜台，两边都没有才算查不到。
	if err == nil && p.Qty > 0 {
		return p.Qty, p.CostPrice, p.CurPrice, "counter", true
	}
	return 0, 0, 0, "none", false
}

// manualTodayBought 当日经改账买入的股数（§MANUAL-BOOK-UNIFY 裁决 1 的 T+1 补腿）。
// 读失败按 0 处理并留痕——少扣一项会让可卖量偏松，所以这条必须能被日志数出来。
func (g *Gate) manualTodayBought(code string) int {
	if g.st == nil {
		return 0
	}
	n, err := g.st.ManualTodayBoughtQty(g.userID, code, g.today())
	if err != nil {
		log.Printf("[risk] §MANUAL-BOOK 当日改账买入读取失败（按 0 扣减，可卖量偏松，请核对）uid=%s code=%s: %v",
			g.userID, code, err)
		return 0
	}
	return n
}

// totalAssetsForGates 集中度/日亏/板块/概念四道闸共用的总资产分母（§MANUAL-BOOK-UNIFY 裁决 1）。
//
// 柜台资金新鲜 ⇒ 逐字今天的柜台合计；柜台不可信且手动当日账可用 ⇒ 用手动账合计（source=manual，
// reason 里必须点名，因为手动合计在没有填 total_asset 时是**成本价口径**的近似，不是实时市值）。
// 两本账都拿不到 ⇒ 原样返回柜台值（可能是 0），调用方走改前的"分母不可得即跳过"分支——
// 那条分支是 fail-open，但它 open 的依据是"没有任何可信分母"，不是"有一份被我说成不可信的读数"。
func (g *Gate) totalAssetsForGates() (float64, string) {
	total, err := g.totalAssets()
	if err != nil {
		total = 0
	}
	b := g.gateBook()
	if b.CashSource == "manual" && b.Total > 0 {
		return b.Total, "manual"
	}
	return total, "counter"
}

// manualTotalLabel 手动口径在拒单文案里的那半句（把"这是成本价近似"这件事写进用户看得见的那行）。
func manualTotalLabel(source string) string {
	if source != "manual" {
		return ""
	}
	return "，分母=手动实盘（成本价口径，非实时市值）"
}

// gatePositionRows 敞口类与持仓数类判据共用的持仓行（§MANUAL-BOOK-UNIFY 2026-11-06 裁决 1）。
//
// 柜台至少有一行的 updated_at 属于当前交易日 ⇒ 柜台在报数 ⇒ 逐字今天的柜台行；
// 否则手动账今日可用 ⇒ 把手动行转成同形状的行喂进去（CanUseQty 一律 nil：
// 手动账没有柜台 T+1 可卖量，伪造一个 0 会把"不可卖"说成柜台结论，伪造正数更不行）。
// 两本账都没有 ⇒ 原样返回柜台值与错误，调用方走改前分支（含"读失败视为命中"那条）。
func (g *Gate) gatePositionRows() ([]store.RealPosition, error, string) {
	if g.st == nil {
		return nil, nil, "none"
	}
	pos, err := g.st.RealPositionsForUser(g.userID)
	counterReporting := err == nil && store.CounterPositionsReporting(pos, g.today())
	if err == nil && counterReporting {
		return pos, nil, "counter"
	}
	v, verr := g.st.ManualBookViewFor(g.userID, g.today())
	if verr == nil && v.PositionsUsable {
		out := make([]store.RealPosition, 0, len(v.Positions))
		for _, mp := range v.Positions {
			out = append(out, store.RealPosition{
				TsCode: mp.TsCode, Name: mp.Name, Qty: mp.Qty, CostPrice: mp.CostPrice,
				UpdatedAt: mp.AsOf,
			})
		}
		return out, nil, "manual"
	}
	return pos, err, "counter"
}

// SetCrossPriceSource §XCHECK 2026-09-22 C批：注入价格复核闸的独立复核源（可空=闸保持跳过，
// 零行为变化）。setter 而非构造参数：复核源在引擎装配尾段（registry）才就绪，且旧调用方
// 无需感知本闸存在。
// English: §XCHECK injects the cross-check price source (nil keeps the gate inert); a setter
// because the coordinator is only available late in engine assembly.
func (g *Gate) SetCrossPriceSource(fn func(code string) (float64, error)) {
	g.crossPrice = fn
}

// SetIndustrySource §C1 注入行业来源（nil=行业敞口闸保持跳过，零行为变化）。
// English: §C1 injects the industry lookup (nil keeps the sector gate inert).
func (g *Gate) SetIndustrySource(fn func(code string) string) {
	g.industryOf = fn
}

// SetConceptPolicy §C1-V2 注入概念库覆盖率门槛与最大陈小时数（<=0 时按 95%/48h；陈小时=0 关闭）。
// English: §C1-V2 injects the coverage floor and max staleness (<=0 → 95%/48h; staleness 0 = off).
func (g *Gate) SetConceptPolicy(minCoveragePct float64, maxStalenessHours int) {
	if minCoveragePct <= 0 {
		minCoveragePct = 95
	}
	g.conceptMinCoverage = minCoveragePct
	if maxStalenessHours < 0 {
		maxStalenessHours = 0
	}
	g.conceptMaxStaleness = time.Duration(maxStalenessHours) * time.Hour
}

// gateCheck 单道下单前置闸的评估项：gate=留痕用的具名闸名，alert=命中是否触发高优告警，
// run 返回非空字符串即视为命中并携带人可读原因。
// English: one pre-order gate check — gate is the named identifier, alert controls high-priority
// alerting, run returns a non-empty reason when the gate blocks the order.
type gateCheck struct {
	gate  string
	alert bool
	run   func() string
}

// liveOrderChecks 构造下单前置闸的评估序列（CheckLiveOrder 的唯一闸表来源）。
//
// 拆成独立函数而不是内联，是为了让「闸数对账」可被断言：AllRiskGates() 与这里必须严格同源同序
// （用例断言 len(AllRiskGates()) == len(checks)+1 且逐项 gate 名一致），新增/删除闸时漏登记一处会红。
// clampQty 用指针承接 §T1-PARTIAL-W5 的减量放行股数（CheckLiveOrder 是单 goroutine 纯判据，不放 Gate 字段）。
//
// English: builds the ordered gate list (single source of truth for CheckLiveOrder). Extracted so the
// gate-count reconciliation can be asserted against AllRiskGates() instead of a manual code count;
// clampQty carries the §T1-PARTIAL-W5 shrink-allow share count out via a pointer.
func (g *Gate) liveOrderChecks(cfg config.QMTConfig, o LiveOrder, clampQty *int) []gateCheck {
	return []gateCheck{
		{GateST, false, func() string { return g.checkST(o) }},                             // ST/退市股禁买
		{GateQuadrantBlock, true, func() string { return g.checkQuadrantBlock(o) }},        // §FLOW-QUADRANT 四象限硬拒买（必推告警）
		{GateBlacklist, false, func() string { return g.checkBlacklist(cfg, o) }},          // 个股黑名单禁买
		{GateMaxOrderAmount, true, func() string { return g.checkMaxOrderAmount(cfg, o) }}, // 单笔金额绝对帽
		{GateT1Sellable, false, func() string { // T+1 可卖量（含在途卖单）
			reason, clamp := g.checkT1Sellable(cfg, o)
			if reason == "" && clamp > 0 {
				*clampQty = clamp
			}
			return reason
		}},
		{GateLimitUpDown, true, func() string { return g.checkLimitPrice(cfg, o) }},          // 涨停不可追买/跌停不可追卖
		{GateStaleQuote, true, func() string { return g.checkStaleQuote(cfg, o) }},           // 行情新鲜度硬闸
		{GatePriceCrossCheck, true, func() string { return g.checkPriceCross(cfg, o) }},      // §XCHECK 价格复核闸（数据类闸与上闸聚拢）
		{GateDayLoss, true, func() string { return g.checkDayLoss(cfg, o) }},                 // 日内已实现亏损熔断
		{GateConcentration, true, func() string { return g.checkConcentration(cfg, o) }},     // 单票市值集中度
		{GateSectorExposure, true, func() string { return g.checkSectorExposure(cfg, o) }},   // §C1 行业敞口
		{GateConceptExposure, true, func() string { return g.checkConceptExposure(cfg, o) }}, // §C1-V2 概念敞口
		{GateBuyDiscipline, false, func() string { return g.checkBuyDiscipline(cfg, o) }},    // 买入纪律（已成交笔数/预算/可用资金）
		{GateWhitelist, false, func() string { return g.checkWhitelist(cfg, o) }},            // 战法白名单
		{GateMaxPositions, false, func() string { return g.checkMaxPositions(cfg, o) }},      // 持仓数上限
	}
}

// CheckLiveOrder 下单前置守卫统一入口：按序执行全部闸口，首个命中即返回阻断裁定
// （后续闸不再评估，行为与既有 controller 短路语义一致）。全部放行返回 Pass。
// English: single entry for all live-order pre-checks — runs every gate in order and returns the first
// blocking verdict (later gates are not evaluated, matching the existing short-circuit semantics).
func (g *Gate) CheckLiveOrder(cfg config.QMTConfig, o LiveOrder) *Verdict {
	// §N-4（2026-09-22 修复批，M-1 升级项之一）方向白名单前置 fail-close：未知方向直接拒单。
	// 缺陷原文：本文件多数闸按 `o.Side == SideBuy` / `o.Side != SideSell` 精确匹配来区分方向
	// （checkST:184、checkBlacklist:198、checkT1Sellable:218、checkLimitPrice:277/284、
	// checkDayLoss:365、checkConcentration:399、checkWhitelist:436、checkMaxPositions:452、
	// checkBuyDiscipline:493）。传入 "buy"/"SELL"/" 买入"（带空格）等非法串时，这些闸的
	// 「非买」与「非卖」两个分支同时不成立 → **T+1 卖出限制闸、涨停拒买闸、跌停拒卖闸三道方向性
	// 闸一起静默跳过**（还捎带 ST/黑名单/买入纪律），而下游 executor 是 `Side == SideSell ? 卖 : 买`
	// 的二分，非法值最终会被默认成某个真实方向落到柜台。
	// 为何这么改：未知方向不得享受任何方向性闸的"跳过红利"——方向是全部方向性守卫的判定前提，
	// 前提本身不可信时唯一安全的姿势是拒单（fail-close），而不是让每道闸各自弃权。
	// 放在 CheckLiveOrder 开头而不是各闸内部：这里是唯一权威入口（生产仅 controller.placeOrder
	// 一处调用），一次性前置即可覆盖全部现有与后续新增闸，杜绝"新闸忘了装"这一族失效。
	// English: §N-4 fail-close side whitelist at the single authoritative entry — an unknown side
	// would silently skip every directional gate (T+1 sellable / limit-up buy / limit-down sell, plus
	// ST/blacklist/buy-discipline) while the executor still folds it into one real side. An unknown
	// direction must never collect the skip dividend of directional gates, so we reject once here
	// instead of letting each gate abstain on its own.
	if o.Side != SideBuy && o.Side != SideSell {
		return g.verdict(GateSideUnknown, fmt.Sprintf(
			"非法下单方向(side=%q)：只接受 %s/%s（不做任何归一/缺省），未知方向一律拒单（fail-close，防止方向性风控闸被静默跳过）",
			o.Side, SideBuy, SideSell), true)
	}
	// 闸口清单：按序评估，gate=留痕标识（具名常量，见顶部 Gate* 定义；新增闸必须同时加到
	// AllRiskGates() 与 checks，否则闸数对账断言会红），alert=命中是否触发高优告警
	// （新机构级闸为 true），run 返回非空字符串即视为命中并携带原因。其中
	// st/blacklist/t1_sellable/buy_discipline/whitelist/max_positions 为存量守卫（不告警），
	// 其余为新增机构闸（命中高优告警）。闸数不在这里写死——以 len(checks) 与 AllRiskGates() 为准。
	// §T1-PARTIAL-W5 钳位量出口：checks 表里每道闸的 run 只返回拒单原因（签名统一），
	// 减量档需要额外把"允许股数"带出循环，所以用本函数的局部变量承接——CheckLiveOrder 是
	// 单次调用单 goroutine 的纯判据，不放 Gate 字段上（放字段＝并发下会串单）。
	clampQty := 0
	checks := g.liveOrderChecks(cfg, o, &clampQty)
	// 短路语义：首个命中即返回阻断裁定，后续闸不再评估（与原 controller 行为一致）。
	for _, c := range checks {
		if reason := c.run(); reason != "" {
			return g.verdict(c.gate, reason, c.alert)
		}
	}
	// 全部闸口通过 → 放行。§T1-PARTIAL-W5：若 T+1 闸把本单钳过，必须把钳位量一并交回，
	// 由 controller 改写下单量（否则就是"闸说能卖、执行层照原量报出"的假放行）。
	if clampQty > 0 {
		return &Verdict{
			Pass:     true,
			Action:   "pass",
			Reason:   fmt.Sprintf("风控通过（T+1 减量放行：本单按 %d 股报出）", clampQty),
			ClampQty: clampQty,
		}
	}
	return &Verdict{Pass: true, Action: "pass", Reason: "风控通过"}
}

// CheckPortfolio §WS-C 组合级兜底（M8）：Gate 统一入口对 M8 的只读封装（委托 M8CheckWith）。
// §F-7（20260917）：实盘执行链路与本方法共用 risk.M8CheckWith 唯一判定，旧 Engine 副本已删除。
func (g *Gate) CheckPortfolio(cfg *config.Rules, currentTotal, peakTotal float64) *CheckResult {
	return M8CheckWith(cfg, currentTotal, peakTotal)
}

// verdict 记录命中（risk_gates 表）并按需触发高优告警。
// English: verdict records the hit (risk_gates table) and optionally fires a high-priority alert.
func (g *Gate) verdict(gate, reason string, alert bool) *Verdict {
	// 留痕：命中写入 risk_gates 表（账号+交易日+闸口+原因）；账本缺失时静默跳过。
	if g.st != nil {
		_ = g.st.RecordRiskGate(g.userID, g.today(), gate, reason)
	}
	// 高优告警：仅 alert=true 的新机构级闸命中时触发（存量守卫保持静默，不打扰）。
	if alert && g.onGate != nil {
		g.onGate("high", "风控闸口拦截", fmt.Sprintf("[%s] %s", gate, reason))
	}
	return &Verdict{Pass: false, Action: "block", Gate: gate, Reason: reason, Blocked: true}
}

// today 交易日的本地日期（北京时）。English: today's date in Beijing time.
func (g *Gate) today() string {
	return cntime.In(g.now()).Format("2006-01-02")
}

// checkQuadrantBlock §FLOW-QUADRANT 四象限硬拒买（最后一道统一执行闸）。
// 定权层已把 DecideQuadrant 的 block_buy 带在 LiveOrder 上；这里只做执行兜底，不重算判据
// （重算会与定权层漂移，且 gate 层拿不到量比全量）。仅买方向生效、卖出放行（敞口可退出）；
// 做空方向的单定权层不会带 block_buy，故天然豁免。alert=true 命中必推。
// English: final execution gate for the quadrant buy-block decided upstream; buy side only.
func (g *Gate) checkQuadrantBlock(o LiveOrder) string {
	if o.Side != SideBuy {
		return ""
	}
	if o.QuadrantDecision == "block_buy" {
		if o.QuadrantReason != "" {
			return "四象限硬闸(" + o.QuadrantReason + ")"
		}
		return "四象限硬闸"
	}
	return ""
}

// checkST §GAP1.6 ST/退市风险股拒绝买入（仅买方向；卖出放行——已存在的风险敞口必须可退出）。
// English: ST/delisting-risk stocks rejected on BUY only; sells stay open so existing exposure can exit.
func (g *Gate) checkST(o LiveOrder) string {
	// 仅买方向生效；卖出放行（已持有敞口必须保留退出通道）。
	if o.Side != SideBuy {
		return ""
	}
	// 名称含 ST/退市特征即命中，拒绝买入。
	if combat_agent.IsSTStock(o.Name) {
		return fmt.Sprintf("ST/退市风险股禁止买入: %s", o.Name)
	}
	return ""
}

// checkBlacklist §GAP1.7 黑名单接线（仅买方向）：命中 qmt.blacklist 即拒。
// English: §GAP1.7 blacklist wiring (buy-only) via the canonical normalized matcher.
func (g *Gate) checkBlacklist(cfg config.QMTConfig, o LiveOrder) string {
	// 仅买方向生效：黑名单拦截的是"新增敞口"，卖出放行避免强迫扛单。
	if o.Side != SideBuy {
		return ""
	}
	// 命中 qmt.blacklist（规范化比对）即拒；卖出方向已在上方放行。
	if config.CodeInBlacklist(cfg.Blacklist, o.Code) {
		return fmt.Sprintf("黑名单股票禁止买入: %s", o.Code)
	}
	return ""
}

// checkT1Sellable §WS-A T+1 可卖量前置守卫（仅卖出）：当日买入份额当日不可卖。
// **未知仓位 fail-open**：本地无该持仓行时跳过，交由券商柜台终裁——宁可多问柜台也不拦合法退出。
// §UAT-D4（2026-09-16）：可卖量同时扣减「当日在途卖单」（SumOpenSellQty：已报/部成等非终态行）——
// 旧口径只数 持仓−当日买入（均已结算成交），并发双卖（手动双入口或 M8+止损同轮）两笔校验输入相同、
// 双双放行，合计超过 T+1 可卖量（2026-09-16 实跑 01:16:36 两笔同秒卖单全成交复现）。柜台终裁仍在，
// 但废单发生在真实交易所、留废单记录；并入在途量后先到者占额度，后到者在网关侧就被拦下。
// §N-3（2026-09-22 傍晚批）联动：在途项口径由「整笔委托量」改为「未成交余量」，三项扣减算式见下。
//
// §0925EVE-W2-A1（2026-09-26 批）判定改口径——「柜台 can_use_qty 优先，本地推算作交叉告警」：
//   - 改前行为：可卖量**只有**本地推算一条腿（p.Qty − 当日买入 − 在途卖未成余量）。柜台每轮
//     对账快照都携带真实 T+1 可卖量 can_use_qty，但旧 store.RealPosition 无该字段、被
//     encoding/json 静默丢弃（§0925EVE 全量审计锤实"全仓非测试代码零命中"）——本地看不到
//     的柜台侧事实（人工在券商端的账外成交、柜台冻结口径、当日买入结算细节）全部缺失，
//     可卖量偶发虚高，卖单到交易所吃废单。
//   - 改后行为：持仓行 CanUseQty 可读且 >=0（柜台真值）时，可卖量 = min(柜台值, 本地推算)。
//     为什么是 min 而不是无条件取柜台值（裁决的资损约束决定）：柜台值**更小**（可卖更少）时
//     绝不能放行更多卖出——min 在收紧侧完整兑现"柜台优先"；柜台值**更大**时本地仍封顶，
//     因为本地三项扣减里的在途卖单（§UAT-D4）在柜台快照窗口内不可信地缺席（快照先于本单
//     受理，并发第二笔若只读柜台值会再次双双放行——正是 09-16 实录形态），且"柜台比本地
//     乐观"本身意味着两本账有一本错了，未见证据前不放大卖出权限。
//   - 交叉告警（不静默）：柜台值与本地推算偏差绝对值超过阈值 max(100 股, 持仓×2%) 时以
//     warn 级走既有 onGate 告警通道（接线方 registry.go 将非 high/low 级别映射为中档推送，
//     本批不改接线文件，已核该级别可达）。阈值为什么不能是 0：成交回报先于/晚于快照到达的
//     时序 skew 天然产生整手（100 股=A 股最小交易单位）级瞬时差，0 阈值天天误报；
//     为什么不能是大绝对值：千手仓位下绝对阈值会吞掉同比例的记账漂移——2% 相对灵敏度
//     兜住大仓，100 股地板兜住"整手噪声"。告警内容带齐 qty/bought/openSell/counter 四项：
//     若偏差恰可被在途卖量解释（柜台冻结口径），人看一眼即可排除，宁多报不静默——
//     本批主题就是"静默失效"。
//   - 柜台值读不到（CanUseQty=nil：桥通道旧 7 键行、成交回报建的行、存量未对账行）退回
//     本地推算，现行为原样保留；柜台值为 0（当日新仓全锁）是真值、照常收紧。
//
// English: §A1 — the broker-reported T+1 sellable qty (can_use_qty, now persisted) takes
// precedence in the tightening direction: sellable = min(counter, local estimate), with a
// warn-level cross-check alert when they diverge beyond max(100 shares, 2% of the position).
// The local estimate keeps the §UAT-D4 open-sell deduction because a broker snapshot cannot
// see orders accepted after it was taken; when the counter value is absent, behavior is
// exactly as before (local only).
//
// §T1-PARTIAL-W5（2026-10-24 owner 裁决 Q7）返回值扩成 (拒单原因, 允许股数) 双通道：
//   - 拒单档（默认，`t1_clamp_qty` 未开）：请求量 > 可卖量 ⇒ 返回原因、允许股数 0，语义与改前逐字相同。
//   - 减量档（显式开）：请求量 > 可卖量且可卖量 > 0 ⇒ **放行**，返回空原因 + 可卖量，由调用方把下单量
//     改成这个数。为什么不是"闸内改量"：Gate 是纯判据层，不持有委托对象；改量必须在 controller
//     的 placeOrder 里落，否则会出现"闸说放行、执行层仍按原量报出"的假放行（§WS-C 的失效族）。
//   - 可卖量为 0 时**两档都拒**：钳到 0 股不是放行，是一张必被柜台打回的零股委托。
//
// English: returns (block reason, allowed qty). Default keeps the legacy whole-order rejection;
// with `t1_clamp_qty` on, an oversized sell is clamped to the sellable slice (reason empty) and the
// caller must rewrite the order qty — a gate that "passes" without the executor honouring the clamp
// is exactly the §WS-C failure family. sellable==0 rejects in both modes.
func (g *Gate) checkT1Sellable(cfg config.QMTConfig, o LiveOrder) (string, int) {
	// 仅卖出方向且开关启用且账本可用时才检查；其余情况跳过（不钳位）。
	if o.Side != SideSell || !cfg.EnforceT1Enabled() || g.st == nil {
		return "", 0
	}
	// §POSITION-LAYER B10（2026-12-02）：T+N 由**资产规格**决定，不再默认全是 A 股的 T+1。
	// 实物金 ETF（`assetclass.SpecOf(...).TPlusN == 0`）当日买入当日可卖——这是它的核心玩法；
	// 黄金股 ETF 仍是 T+1（两者同在 gold_etf 类里，按 `kind` 分，不许一起放成 T+0）。
	// 未登记的资产类别沿用 `TPlusN=1`（与改前逐字一致）。
	tPlusN := assetclass.SpecOf(o.Code, o.Name).TPlusN
	// 未知仓位 fail-open：本地查不到该持仓行时跳过校验，交由券商柜台终裁（不拦合法退出）。
	if p, perr := g.st.RealPositionByCodeForUser(g.userID, o.Code); perr == nil && p.Qty > 0 {
		// 可卖量 = 持仓 − 当日已买入（未结算不可卖） − 当日改账买入 − 当日在途卖单的未成交余量（§N-3 净额口径：
		// 已报/部成/待撤等非终态行按 qty−已成交 占额度，成交腿已由 p.Qty 扣过，不在此重复）。
		bought, berr := g.st.TodayBoughtQtyChecked(g.userID, o.Code, g.today())
		if berr != nil && tPlusN > 0 {
			// §498 / P2-GO-T1-BOUGHT-READ-FAILOPEN：读失败绝不当 0 放松可卖量，直接拒单留痕。
			log.Printf("[risk] §T1-BOUGHT-UNKNOWN 当日买入量不可得，T+1 卖出 fail-closed uid=%s code=%s: %v",
				g.userID, o.Code, berr)
			return "当日买入量读取失败，T+1 可卖量不可证（拒单）", 0
		}
		if tPlusN <= 0 {
			// T+0 资产：当日买入不占用可卖量（"当天买当天卖"是它存在的理由）。
			bought = 0
		}
		openSell := g.st.SumOpenSellQty(g.userID, o.Code, g.today())
		// §MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 1）两条补腿，都只在柜台读数不可信时才改变结果：
		//   ① 持仓基线：柜台快照不属于今日（桥断冻结）且手动账今日有这一码 ⇒ 基线换手动量；
		//   ② 当日买入：人工在券商 App 下的买单不进 orders，改账流水是唯一有据可查的那一份。
		// 两本账同时被写时 ② 会重复扣减，方向是**偏紧**（少卖），不是偏松——这是刻意选的错向，
		// 也是方案 §9.1 如实登记的那条固有代价（没走改账入口的那笔买入仍然看不见，闸拦不住）。
		baseQty := p.Qty
		qtySource := "柜台"
		manualBought := g.manualTodayBought(o.Code)
		if !positionSnapshotFresh(p.UpdatedAt, g.today()) {
			if mq, _, _, src, ok := g.gatePositionForGates(o.Code); ok && src == "manual" && mq > 0 {
				baseQty = mq
				qtySource = "手动实盘"
			}
		}
		sellable := baseQty - bought - manualBought - openSell
		// 四项扣减后可能为负（数据时序误差），下限取 0 仅用于比较与提示。
		if sellable < 0 {
			sellable = 0
		}
		basis := "本地推算"
		// §A1-FRESH（2026-11-06）：can_use_qty 只在快照属于当前交易日时可信任。
		// 券商禁令/桥断开会把持仓快照冻结在较早交易日，can_use_qty 仍是"当日新仓全锁"旧值，
		// 而 T+1 隔夜已解锁——拿昨天的 0 当今天的权威可卖量会误杀合法隔夜仓退出。
		// 陈旧快照一律当读不到，回落本地推算（持仓−当日买入−在途卖），不冒充柜台真值。
		counterPresent := p.CanUseQty != nil && *p.CanUseQty >= 0
		counterFresh := counterPresent && positionSnapshotFresh(p.UpdatedAt, g.today())
		if counterPresent && !counterFresh {
			log.Printf("[risk] §A1-FRESH %s %s 跳过陈旧柜台可卖量 can_use_qty=%d（快照 updated_at=%s 早于今日 %s，T+1 隔夜已解锁，回落本地推算）",
				g.userID, o.Code, *p.CanUseQty, p.UpdatedAt, g.today())
		}
		// §A1 柜台值优先（收紧方向）+ 交叉告警：nil / 负值 / 陈旧快照都按"读不到"退回本地推算。
		if counterFresh {
			counter := *p.CanUseQty
			localEst := sellable
			if counter < localEst {
				sellable = counter // 柜台更小：一律以柜台为准（资损方向，裁决钉死）
			}
			basis = fmt.Sprintf("柜台 can_use_qty=%d", counter)
			// 交叉告警：偏差阈值 max(100 股, 2%×持仓量)，理由见函数头（改前此对比根本不存在，
			// 因为柜台值从未入账——这条告警就是断腿修复后的"两本账互相守望"腿）。
			dev := counter - localEst
			if dev < 0 {
				dev = -dev
			}
			thr := p.Qty / 50
			if thr < 100 {
				thr = 100
			}
			if dev > thr {
				content := fmt.Sprintf("%s %s：柜台可卖口径 %d 与本地推算 %d 偏差 %d 股(阈值 %d)，持仓 %d 当日买入 %d 改账买入 %d 在途卖 %d —— 可卖量已按 min 收紧，偏差请核对本成交链与柜台账外操作",
					g.userID, o.Code, counter, localEst, dev, thr, baseQty, bought, manualBought, openSell)
				log.Printf("[risk] §A1 T+1 可卖量交叉偏差告警: %s", content)
				if g.onGate != nil {
					g.onGate("warn", "T+1 可卖量交叉偏差", content)
				}
			}
		}
		// 请求量超过可卖量：按档位处置（先到者占额度，后到者在网关侧被拦）。
		// §T1-PARTIAL-W5：可卖量 > 0 且显式开了减量档 ⇒ 放行可卖的那一截；否则维持整单拒。
		if o.Qty > sellable {
			if cfg.T1ClampEnabled() && sellable > 0 {
				// 减量放行留痕：这是"闸门改了执行量"的一次真实资损向决定，必须能从日志与
				// risk_gates 两处回看到"哪一单被砍到多少"，否则事后无法解释"为什么只卖了一半"。
				reason := fmt.Sprintf("T+1 减量放行: 可卖 %d < 请求 %d，本单按 %d 股报出（%s；持仓 %d(%s), 当日买入 %d, 改账买入 %d, 在途卖 %d）",
					sellable, o.Qty, sellable, basis, baseQty, qtySource, bought, manualBought, openSell)
				log.Printf("[risk] §T1-PARTIAL-W5 %s %s %s", g.userID, o.Code, reason)
				if g.st != nil {
					_ = g.st.RecordRiskGate(g.userID, g.today(), "t1_sellable_clamped", reason)
				}
				if g.onGate != nil {
					g.onGate("warn", "T+1 可卖量减量放行", reason)
				}
				return "", sellable
			}
			return fmt.Sprintf("T+1 不可卖: 当日买入/在途卖单锁定, 可卖 %d < 请求 %d（%s；持仓 %d(%s), 当日买入 %d, 改账买入 %d, 在途卖 %d）",
				sellable, o.Qty, basis, baseQty, qtySource, bought, manualBought, openSell), 0
		}
	}
	return "", 0
}

// positionSnapshotFresh §A1-FRESH（2026-11-06）：持仓快照是否属于当前交易日。
// 只有 updated_at 落在 today（或更晚）才认为柜台可卖量 can_use_qty 新鲜可信任；
// 早于 today 的快照（桥断开/券商禁令冻结）还停在"当日新仓全锁"旧值，而 T+1 隔夜已解锁，
// 不能拿来当今天的权威可卖量。updated_at 为空或无法解析时保守返回 true（维持改前行为，不扩大回归面）。
//
// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 1）：判据本体已上收到 store.SnapshotBelongsToDay 单点
// （闸、控制器、引擎 resolver 三处共吃一把尺），本函数**保留名字与调用点**并转调——
// 门禁 ②-A1-FRESH 两处锚（函数声明 + 调用点形状）因此照旧命中，不是把锁挪空。
func positionSnapshotFresh(updatedAt, today string) bool {
	return store.SnapshotBelongsToDay(updatedAt, today)
}

// checkMaxOrderAmount 单笔委托金额绝对帽（默认关，阈值 0=放行一切）：本单金额（装配缺失时
// 回退 qty×参考价）超过 cfg.RiskGate.MaxOrderAmount → 买卖双向拒单+告警。
// 定位（§AUDIT-PM 2026-09-15）：手动下单入口不经 sizing 通道，胖手误（多打一个 0）此前只有
// 价格守卫与日预算兜底，缺一道与信号策略无关的绝对上限；自动单同享此帽做双保险。
// English: absolute per-order amount cap (0 = off). Rejects buys and sells whose amount
// (or qty×ref price when Amount is unset) exceeds the threshold — the hard ceiling for the
// manual entry point, independent of strategy sizing.
func (g *Gate) checkMaxOrderAmount(cfg config.QMTConfig, o LiveOrder) string {
	// 绝对帽开关：阈值 ≤0 视为未启用，放行一切；非有限阈值弃权拒绝（绝不静默放宽）。
	if cfg.RiskGate.MaxOrderAmount <= 0 {
		return ""
	}
	if math.IsNaN(cfg.RiskGate.MaxOrderAmount) || math.IsInf(cfg.RiskGate.MaxOrderAmount, 0) {
		return "单笔金额绝对帽配置非有限，fail-closed 拒单"
	}
	// §P2-GW-CAP：声明金额必须有限，并用最终 qty×price 重算名义额双向校验；
	// NaN/Inf 的比较恒 False，若不显式拒会让金额帽静默失效。
	if math.IsNaN(o.Amount) || math.IsInf(o.Amount, 0) ||
		math.IsNaN(o.Price) || math.IsInf(o.Price, 0) {
		return "单笔金额/价格非有限，fail-closed 拒单"
	}
	notional := o.Price * float64(o.Qty)
	if math.IsNaN(notional) || math.IsInf(notional, 0) {
		return "单笔委托名义额非有限，fail-closed 拒单"
	}
	amt := o.Amount
	if amt <= 0 {
		amt = notional
	} else if notional > 0 {
		amt = math.Max(amt, notional)
	}
	// 买卖双向校验：超帽即拒（手动入口胖手误的最后防线）。
	if amt > cfg.RiskGate.MaxOrderAmount {
		return fmt.Sprintf("单笔金额超限: %.0f > 绝对帽 %.0f（%s %s %d股，请核对数量与价格）",
			amt, cfg.RiskGate.MaxOrderAmount, o.Side, o.Code, o.Qty)
	}
	return ""
}

// checkLimitPrice 涨停不可追买（默认关）/ 跌停不可追卖（§A5-常开：默认开，显式 false 才关）。
// 板感知阈值取 data.LimitUpPct 唯一权威实现；无昨收（PrevClose<=0）时 fail-open 跳过（数据缺口不误拦）。
// English: block chasing a limit-up buy (off by default) / limit-down sell (on by default since
// §A5-always-on). Board-aware threshold from the canonical data.LimitUpPct; fails open when
// PrevClose is unknown.
func (g *Gate) checkLimitPrice(cfg config.QMTConfig, o LiveOrder) string {
	// 无昨收或参考价（≤0）时 fail-open：数据缺口不误拦，交由柜台判定。
	if o.PrevClose <= 0 || o.Price <= 0 {
		return ""
	}
	// §DRAGON-UPSTOP-FIX：优先用当日 stk_limit 权威行（同一北京交易日内），
	// ST 等板宽不按名称猜；无当日行/行非法才回退前缀默认板宽并按闸语义 fail-closed/fail-open。
	if g.st != nil {
		day := cntime.In(g.now()).Format("20060102")
		if rows, err := g.st.LimitRange(o.Code, day, day); err == nil {
			for _, row := range rows {
				if row.Date == day && row.Up > 0 && row.Down > 0 {
					if o.Side == SideBuy && cfg.RiskGate.LimitUpBlockBuy && o.Price >= row.Up {
						return fmt.Sprintf("涨停不可追买: 参考价 %.2f ≥ 涨停价 %.2f（当日板价）", o.Price, row.Up)
					}
					if o.Side == SideSell && cfg.RiskGate.LimitDownBlockSellEnabled() && o.Price <= row.Down {
						return fmt.Sprintf("跌停不可追卖: 参考价 %.2f ≤ 跌停价 %.2f（当日板价）", o.Price, row.Down)
					}
					return ""
				}
			}
		}
	}
	// 板感知涨停幅度（主板/创业板/科创板差异）取 data.LimitUpPct 唯一权威实现。
	pct := data.LimitUpPct(o.Code, o.Name)
	// 买入方向：参考价达到昨收×(1+涨幅) 即视为涨停，拒追买。
	if o.Side == SideBuy && cfg.RiskGate.LimitUpBlockBuy {
		if pct <= 0 {
			return "板宽不可得，涨停不可追买闸无法判定"
		}
		limitUp := o.PrevClose * (1 + pct/100)
		if o.Price >= limitUp {
			return fmt.Sprintf("涨停不可追买: 参考价 %.2f ≥ 涨停价 %.2f（昨收 %.2f +%.1f%%）", o.Price, limitUp, o.PrevClose, pct)
		}
	}
	// 卖出方向：参考价跌至昨收×(1−跌幅) 即视为跌停，拒追卖（防止底部割在跌停板上）。
	// §A5-常开（owner 裁决 2026-09-26）：本闸未配置即生效，仅显式 limit_down_block_sell=false 关闭。
	// §DRAGON-UPSTOP-FIX：卖侧板宽不可得时保持放行（与 PrevClose<=0 fail-open 同向），
	// 不给数据缺口误封退出。
	if o.Side == SideSell && cfg.RiskGate.LimitDownBlockSellEnabled() {
		if pct <= 0 {
			return ""
		}
		limitDown := o.PrevClose * (1 - pct/100)
		if o.Price <= limitDown {
			return fmt.Sprintf("跌停不可追卖: 参考价 %.2f ≤ 跌停价 %.2f（昨收 %.2f −%.1f%%）", o.Price, limitDown, o.PrevClose, pct)
		}
	}
	return ""
}

// checkStaleQuote 行情新鲜度硬闸（默认关）：下单时快照陈旧度超阈值 → 拒单+告警
// （原 fetcher 只打日志不拦单）。无快照（StalenessMs<0）时跳过。
// English: quote-staleness hard gate (off by default) — orders are rejected + alerted when the snapshot
// is staler than the threshold; never-fetched (StalenessMs<0) is skipped.
func (g *Gate) checkStaleQuote(cfg config.QMTConfig, o LiveOrder) string {
	// 开关（阈值 ≤0）或未提供快照（-1=从未拉取）时不检查。
	if cfg.RiskGate.StaleQuoteMs <= 0 || o.StalenessMs < 0 {
		return ""
	}
	// 快照陈旧度超阈值 → 拒单+告警（防基于过期价格误判下单）。
	if o.StalenessMs > cfg.RiskGate.StaleQuoteMs {
		return fmt.Sprintf("行情快照陈旧: %dms > 阈值 %dms", o.StalenessMs, cfg.RiskGate.StaleQuoteMs)
	}
	return ""
}

// checkPriceCross §XCHECK 2026-09-22 C批 价格复核闸（默认关，买卖双向都查）：
// 委托参考价与独立复核源价的偏离 |o.Price−cross|/cross×100 超过 cfg.RiskGate.CrossCheckPct 即命中。
// 与 stale_quote 的分工：新鲜度闸只看「快照多旧」，看不到「快照虽然新但价格本身脏」
// （单源数据错、除权口径错位等）——本闸用另一条取价链同刻对价，专防这类单源污染价。
// 复核的是「两源同刻价差」而非趋势判断，故买卖双向同视。
// 命中姿势（§WS-C 影子惯例，同 signal_ctl.shadow_blacklist）：
//   - 影子（CrossCheckShadow 非显式 false，默认）→ 仅写 risk_gates 留痕（[shadow] 前缀）+ 放行；
//   - 正式（shadow=false）→ 返回拒单原因，由 verdict 统一落库并触发高优告警。
//
// 跳过/放行（fail-open）分支：闸关闭（pct≤0）/ 未注入复核源 / 参考价缺失（o.Price≤0）/
// 复核源取价出错或返回 ≤0 ——数据缺口不误拦，与同族数据类闸（stale_quote/limit 无昨收）一致姿势。
// English: §XCHECK price cross-check (off by default, both sides). Compares the order reference
// price against an independent quote chain; fails open on any data gap; shadow hits record-and-pass
// ([shadow] prefix in risk_gates), enforced hits (cross_check_shadow=false) reject + alert.
func (g *Gate) checkPriceCross(cfg config.QMTConfig, o LiveOrder) string {
	// 关闭 / 未注入复核源 / 无参考价 → 跳过（零配置零行为变化）。
	pct := cfg.RiskGate.CrossCheckPct
	if pct <= 0 || g.crossPrice == nil || o.Price <= 0 {
		return ""
	}
	// 独立源取价：失败或价格非法一律 fail-open——复核的意义是拦「两源同刻真实价差」，
	// 拿不到复核价时没有判定依据，宁可放行也不因数据缺口误拦（与同族数据类闸一致）。
	cross, err := g.crossPrice(o.Code)
	if err != nil || cross <= 0 {
		return ""
	}
	// 偏离度 = |参考价 − 复核价| / 复核价 × 100（分母取复核侧，与"以独立源为准"语义一致）。
	dev := (o.Price - cross) / cross * 100
	if dev < 0 {
		dev = -dev
	}
	if dev <= pct {
		return ""
	}
	// 中文格式化拒单文案：含代码、两价、实测偏差与阈值，供 risk_gates 留痕与告警直读。
	reason := fmt.Sprintf("价格复核偏差超限: %s 参考价 %.3f 与独立复核价 %.3f 偏离 %.2f%% > 阈值 %.2f%%（两源同刻价差，疑似单源脏价）",
		o.Code, o.Price, cross, dev, pct)
	// 影子期（默认）：只留痕放行——留痕走 RecordRiskGate 直写（不经 verdict，verdict 语义是拒单），
	// 原因带 [shadow] 前缀供前端闸口卡片/审计区分；正式化（shadow=false）才返回原因拒单。
	if !cfg.RiskGate.CrossCheckEnforce() {
		if g.st != nil {
			_ = g.st.RecordRiskGate(g.userID, g.today(), "price_cross_check", "[shadow] "+reason)
		}
		return ""
	}
	return reason
}

// checkDayLoss 日内已实现亏损熔断（默认关）：今日卖出已实现亏损占总资产比例达阈值 → 熔断当日新买入
// （卖出/清仓放行）。已实现盈亏取本地账本口径（TodayRealizedPnl）；总资产口径不可得时
// 回落 InitialCapital；两者皆无则跳过（fail-open）。
// English: intraday realized-loss circuit breaker (off by default) — when today's realized sell losses
// reach the threshold as a share of total assets, new buys are broken (sells stay open). P&L from the
// local ledger; falls back to InitialCapital when total assets are unavailable; both unknown → skip.
func (g *Gate) checkDayLoss(cfg config.QMTConfig, o LiveOrder) string {
	// 未启用/无账本/非买方向（卖出与清仓必须始终放行，熔断只断新买入）→ 不检查。
	if cfg.RiskGate.DayLossLimitPct <= 0 || g.st == nil || o.Side != SideBuy {
		return ""
	}
	// 已实现盈亏取本地账本口径；查询失败或今日为盈利（≥0）时直接放行。
	pnl, err := g.st.TodayRealizedPnl(g.userID, g.today())
	if err != nil || pnl >= 0 {
		return ""
	}
	// 分母（总资产）优先取账本实时口径，不可得时回落初始本金；两者皆无则跳过（fail-open）。
	// §MANUAL-BOOK-UNIFY 裁决 1：柜台不可信且手动当日账可用时分母取手动合计（成本价口径，reason 点名）。
	base := 0.0
	if total, _ := g.totalAssetsForGates(); total > 0 {
		base = total
	} else if cfg.InitialCapital > 0 {
		base = cfg.InitialCapital
	}
	if base <= 0 {
		return ""
	}
	// 亏损占比 = |今日已实现亏损| / 总资产 × 100，达阈值即熔断当日一切新买入。
	lossPct := -pnl / base * 100
	if lossPct >= cfg.RiskGate.DayLossLimitPct {
		return fmt.Sprintf("日内已实现亏损熔断: 今日亏损 %.0f = 总资产 %.1f%% ≥ 阈值 %.1f%%（熔断当日新买入）",
			-pnl, lossPct, cfg.RiskGate.DayLossLimitPct)
	}
	return ""
}

// checkConcentration 单票市值集中度（默认关）：买入后该票预计市值（现有持仓+本单金额）/ 总资产
// 超阈值 → 拒新买。总资产口径不可得时跳过（fail-open）。
// English: single-stock value concentration (off by default) — the stock's projected market value after
// this buy (held + order amount) over total assets above the cap rejects the buy; total-assets unknown
// fails open.
func (g *Gate) checkConcentration(cfg config.QMTConfig, o LiveOrder) string {
	// 未启用/无账本/非买方向（卖出减少集中度，无需检查）→ 不检查。
	// §DYN-SIZE-v3：dynamic 模式已在执行层把预算减到单票 35% 额度内；本检查仍保留为第二道保险——
	// 正常路径不应命中，命中说明预算读数（总资产/持仓/在途）与风控读数漂移，宁可拒买。
	// English: dynamic mode already shrank the budget to the single-stock room; this check stays as a
	// second safety net so any drift between budget inputs and gate inputs fails closed.
	if cfg.RiskGate.SingleStockValuePct <= 0 || g.st == nil || o.Side != SideBuy {
		return ""
	}
	// 总资产不可得（账本缺失或 ≤0）时失败跳过 —— 以草率分母算出的比例不可信。
	// §MANUAL-BOOK-UNIFY 裁决 1：分母与分子都按同一本账取（柜台可信走柜台，否则走手动当日账），
	// 混用两本账会让"分子是手动量、分母是柜台合计"算出一个谁也不认的百分比。
	total, totalSource := g.totalAssetsForGates()
	if total <= 0 {
		return ""
	}
	// 现有持仓市值：优先现价，现价缺失回落成本价；两者皆无按 0 估算（只计本单金额）。
	// 手动态没有实时市值可用（手动账只有成本价），reason 里点名这个近似。
	posVal := 0.0
	if qty, cost, cur, _, ok := g.gatePositionForGates(o.Code); ok && qty > 0 {
		price := cur
		if price <= 0 {
			price = cost
		}
		if price > 0 {
			posVal = price * float64(qty)
		}
	}
	// §DYN-T 批 7：日内回转的**正 T 买腿**按净额增量计（当日会配等量底仓卖出，收盘持仓回到原量）。
	//
	// 但"标了 T 就净额"是不行的：标志由编排层给出，而编排层完全可能在底仓根本卖不出等量时
	// 仍报出这条买腿（T+1 锁定、已挂卖单占用、持仓刚被别的裁决减掉）。所以这里自己复核一次
	// 可卖量——`持仓量 − 当日买入量` 必须覆盖本单股数，覆盖不了就**按全额计**：
	// 宁可误拦一笔日内回转，也不能让一笔事实上会加仓的买单借"做 T"的名义绕过集中度闸
	// （与 §DYN-SIZE-v3「dynamic 标记不放行第二道保险」同一条哲学）。
	// English: a buy-first T leg is netted only after this gate independently re-checks the
	// sellable base (held − same-day buys). If the pairing can't be covered, charge the full amount —
	// a falsely blocked round-trip is acceptable, a strategic add-on wearing a T flag is not.
	netAmount := o.Amount
	if o.IntradayT && o.Side == SideBuy && o.Qty > 0 && g.tPairingCovered(o) {
		netAmount = 0
	}
	// 买入后该票预计市值 = 现有持仓市值 + 本单净额，占总资产比例超上限即拒新买。
	proj := posVal + netAmount
	if proj/total*100 > cfg.RiskGate.SingleStockValuePct {
		return fmt.Sprintf("单票集中度超限: 预计市值 %.0f / 总资产 %.0f = %.1f%% > 上限 %.1f%%%s",
			proj, total, proj/total*100, cfg.RiskGate.SingleStockValuePct, manualTotalLabel(totalSource))
	}
	return ""
}

// tPairingCovered 复核"这条正 T 买腿当日真能配平"：该账号该票的**可卖量 ≥ 本单股数**。
//
// 可卖量口径沿用引擎侧 T+1 的那一条：持仓量 − 当日买入量（当日买入部分 T+1 不可卖）。
// 任何一环取不到（无账本、持仓读失败、当日买入读失败）一律返回 false ⇒ 调用方按全额计。
// 这里**不做** fail-open：净额化是给日内手法让路，不是给"读数缺失"让路。
// English: re-checks that the pairing really covers this leg (sellable qty >= order qty).
// Any missing reading returns false, i.e. the gate charges the full amount — netting is a
// concession to the round-trip mechanic, never to an absent reading.
func (g *Gate) tPairingCovered(o LiveOrder) bool {
	if g.st == nil {
		return false
	}
	// §MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 1）：持仓基线与 T+1 闸**同源**——
	// 柜台快照不属于今日且手动账今日有这一码时用手动量。不同源会出现"T+1 闸按手动量说可卖 800，
	// 集中度复核按柜台旧量说配不平"，两条判据互相打脸，而屏上只显示后一条。
	qty, _, _, _, ok := g.gatePositionForGates(o.Code)
	if !ok || qty <= 0 {
		return false
	}
	today, err := g.st.TodayBoughtQtyChecked(g.userID, o.Code, g.today())
	// §498：读失败/负值均视为"不可证"，不给配对净额化放行。
	if err != nil || today < 0 {
		return false
	}
	return qty-today-g.manualTodayBought(o.Code) >= o.Qty
}

// checkSectorExposure §C1 行业敞口：买入后目标行业预计市值 / 总资产 超过上限 → 拒新买。
// 未知行业、总资产不可得、无行业源 → fail-open（弃权）；影子期只写 risk_gates 留痕并放行。
// English: §C1 sector exposure — projected sector value / total assets above the cap rejects the
// buy; unknown inputs abstain; shadow mode records a hit but passes.
func (g *Gate) checkSectorExposure(cfg config.QMTConfig, o LiveOrder) string {
	// §DYN-SIZE-v3：dynamic 模式已在执行层把预算减到行业 35% 剩余额度内（含在途）；本检查同样
	// 保留为第二道保险，读数漂移时 fail-closed。
	// English: dynamic mode already shrank to the sector room (in-flight included); keep this check
	// as a second safety net that fails closed on input drift.
	if o.Side != SideBuy || cfg.RiskGate.SectorValuePct <= 0 || g.st == nil || g.industryOf == nil {
		return ""
	}
	target := strings.TrimSpace(g.industryOf(o.Code))
	if target == "" {
		return "" // 行业未知 → 弃权，不把“取不到”当 0 敞口
	}
	// 总资产不可得（账本缺失或 ≤0）→ 弃权：用不可信分母算出的比例没有意义。
	// §MANUAL-BOOK-UNIFY 裁决 1：柜台不可信时分母取手动当日账合计（板块敞口按成本价口径估算，已在文案点名）。
	total, _ := g.totalAssetsForGates()
	if total <= 0 {
		return ""
	}
	// 本单金额：优先用委托金额，缺失时按 价×量 估算。
	amount := o.Amount
	if amount <= 0 {
		amount = o.Price * float64(o.Qty)
	}
	if amount <= 0 {
		return ""
	}
	// §MANUAL-BOOK-UNIFY 裁决 1：持仓行按同源规则选（柜台在报数走柜台，否则走手动当日行）。
	positions, err, _ := g.gatePositionRows()
	if err != nil {
		return ""
	}
	// 逐持仓聚合目标行业市值：现价优先，缺失回退成本价；未知行业不计入（弃权）。
	held := 0.0
	for _, p := range positions {
		if p.Qty <= 0 || strings.TrimSpace(p.TsCode) == "" {
			continue
		}
		ind := strings.TrimSpace(g.industryOf(p.TsCode))
		if ind == "" || ind != target {
			continue
		}
		price := p.CurPrice
		if price <= 0 {
			price = p.CostPrice
		}
		if price > 0 {
			held += price * float64(p.Qty)
		}
	}
	// 买入后预计行业市值占比；未超上限直接放行。
	proj := held + amount
	pct := proj / total * 100
	if pct <= cfg.RiskGate.SectorValuePct {
		return ""
	}
	reason := fmt.Sprintf("行业敞口超限: 行业=%s 预计市值 %.0f / 总资产 %.0f = %.1f%% > 上限 %.1f%%",
		target, proj, total, pct, cfg.RiskGate.SectorValuePct)
	if cfg.RiskGate.SectorValueShadowOn() {
		// 影子期：留痕但不拒单（回滚/灰度期内不改变真实下单行为）。
		_ = g.st.RecordRiskGate(g.userID, g.today(), "sector_exposure", "[shadow] "+reason)
		return ""
	}
	return reason
}

// checkConceptExposure §C1-V2 概念敞口：一只股票多概念时取“命中的最大敞口概念”检查，
// 不做重叠求和；覆盖率不足/概念未知/总资产不可得 → 弃权。影子期只留痕。
// English: §C1-V2 concept exposure — check the single largest matching concept (no overlap sum);
// low coverage / unknown concept / missing assets abstain; shadow records only.
func (g *Gate) checkConceptExposure(cfg config.QMTConfig, o LiveOrder) string {
	if o.Side != SideBuy || cfg.RiskGate.ConceptValuePct <= 0 || g.st == nil {
		return ""
	}
	_, total, coverage, lastSuccess, err := g.st.ConceptCoverage()
	if err != nil || total == 0 {
		return ""
	}
	// 数据过期与覆盖率不足同属“概念库不可信”，一律弃权（fail-open），不误拦。
	if g.conceptMaxStaleness > 0 && lastSuccess != "" {
		if t, perr := time.Parse(time.RFC3339, lastSuccess); perr == nil && time.Since(t) > g.conceptMaxStaleness {
			return ""
		}
	}
	floor := g.conceptMinCoverage
	if floor <= 0 {
		floor = 95
	}
	if coverage < floor {
		return "" // 覆盖率不足 → 概念数据不可信，弃权
	}
	targetConcepts, err := g.st.ConceptMembersForTsCode(o.Code)
	if err != nil || len(targetConcepts) == 0 {
		return "" // 概念未知 → 弃权
	}
	// 总资产不可得 → 弃权；概念敞口的分母必须是可信总资产。
	// §MANUAL-BOOK-UNIFY 裁决 1：柜台不可信且手动当日账可用时分母取手动合计。
	assets, _ := g.totalAssetsForGates()
	if assets <= 0 {
		return ""
	}
	// 本单金额：委托金额优先，缺失按 价×量 估算。
	amount := o.Amount
	if amount <= 0 {
		amount = o.Price * float64(o.Qty)
	}
	if amount <= 0 {
		return ""
	}
	// §MANUAL-BOOK-UNIFY 裁决 1：持仓行按同源规则选（柜台在报数走柜台，否则走手动当日行）。
	positions, err, _ := g.gatePositionRows()
	if err != nil {
		return ""
	}
	// 逐持仓按概念聚合市值；单只票的多概念分别计入，最终按单概念取最大敞口，不做重叠求和。
	held := map[string]float64{}
	for _, p := range positions {
		if p.Qty <= 0 || strings.TrimSpace(p.TsCode) == "" {
			continue
		}
		price := p.CurPrice
		if price <= 0 {
			price = p.CostPrice
		}
		if price <= 0 {
			continue
		}
		mv := price * float64(p.Qty)
		codes, cerr := g.st.ConceptMembersForTsCode(p.TsCode)
		if cerr != nil {
			continue
		}
		for _, c := range codes {
			held[c] += mv
		}
	}
	// 只检查本单目标股票命中的概念，取其中预计占比最大的一个作为判定口径。
	worstPct, worstConcept := 0.0, ""
	for _, c := range targetConcepts {
		pct := (held[c] + amount) / assets * 100
		if pct > worstPct {
			worstPct, worstConcept = pct, c
		}
	}
	if worstConcept == "" || worstPct <= cfg.RiskGate.ConceptValuePct {
		return ""
	}
	// 超限：影子期只写 risk_gates（原因带 [shadow]）并放行；正式期返回拒单原因。
	reason := fmt.Sprintf("概念敞口超限: 概念=%s 预计市值 %.0f / 总资产 %.0f = %.1f%% > 上限 %.1f%%（覆盖率 %.1f%%）",
		worstConcept, held[worstConcept]+amount, assets, worstPct, cfg.RiskGate.ConceptValuePct, coverage)
	if cfg.RiskGate.ConceptValueShadowOn() {
		_ = g.st.RecordRiskGate(g.userID, g.today(), "concept_exposure", "[shadow] "+reason)
		return ""
	}
	return reason
}

// checkWhitelist 策略白名单校验（仅买方向；卖出不受限——退出的持仓其战法可能不在白名单，
// 拦截卖出会强迫扛单）。§SIGNAL_CONTROLLER 20260917：判定逻辑不再本地实现，统一调用
// signalctl.AdmitStrategy——与信号控制器 live 通道同一成员资格规则（规范键 StrategyType 优先、
// 空白名单=内置四形态+库规则默认全集、动量/未知来源必须显式列名），作为下单前最后防线保留
// （正常路径信号已在控制器裁定时被拦，走到这里说明调用方绕过了编排——仍需兜底）。
// §0926E2E-3A 口径显式声明（2026-09-26 全量评价批裁决=选项A）：白名单**只约束自动信号通道**。
// Strategy=="" 的放行不是漏网而是编排设计——手动单没有"战法"概念，天然不在成员资格域内；
// 对手动单的风控由其余各闸兜底（单笔金额帽/单日累计/单票集中度/持仓数上限/黑名单），
// 改道"手动单打 strategy=手动 标再纳入白名单"被否：改 UI+契约、需回归手动全链，收益不抵风险。
// English: the whitelist governs the automatic-signal channel only; manual orders carry no strategy
// by design and stay covered by the remaining hard gates (amount caps / concentration / position count).
func (g *Gate) checkWhitelist(cfg config.QMTConfig, o LiveOrder) string {
	// 仅买方向且带战法标识时检查；卖出不受限（退出通道必须保留）。
	if o.Side != SideBuy || o.Strategy == "" {
		return ""
	}
	// 装配信号视图，委托 signalctl.AdmitStrategy 做"唯一成员资格规则"判定
	// （正常路径在控制器裁定时已被拦，走到这里说明调用方绕过了编排 —— 兜底防线）。
	sig := combat_agent.Signal{Code: o.Code, Strategy: o.Strategy, StrategyID: o.StrategyID, StrategyType: o.StrategyType}
	if ok, _ := signalctl.AdmitStrategy(signalctl.Policy{Strategies: cfg.Strategies}, sig); !ok {
		return fmt.Sprintf("strategy %q not in qmt whitelist", o.Strategy)
	}
	return ""
}

// checkMaxPositions 仓位上限校验（仅买方向，按账号过滤）：max_positions>0 且当前持仓数已达上限。
// English: position-count cap (buy-only, per-account) — reject new buys when max_positions is reached.
func (g *Gate) checkMaxPositions(cfg config.QMTConfig, o LiveOrder) string {
	// 未启用（≤0）/非买方向（卖出减仓不受持仓数限制）/无账本 → 不检查。
	// §DYN-SIZE-v3：dynamic 模式下持仓数量上限退场（仓位由 35% 额度/现金决定）。
	if o.DynamicBudget || cfg.MaxPositions <= 0 || o.Side != SideBuy || g.st == nil {
		return ""
	}
	// 按账号读取本地持仓行；读取失败视为命中（错误原因即进入判定留痕）。
	// §MANUAL-BOOK-UNIFY 裁决 1：柜台不报数时持仓数按手动当日账数——否则"桥断 + 手上 5 只票"
	// 会被数成 0 只，持仓数上限这道闸在最需要它的时候反而最先弃权。
	poses, err, _ := g.gatePositionRows()
	if err != nil {
		return fmt.Sprintf("read real positions: %v", err)
	}
	// 持仓数已达上限 → 拒绝新的买入。
	if len(poses) >= cfg.MaxPositions {
		return fmt.Sprintf("real positions %d >= max_positions %d", len(poses), cfg.MaxPositions)
	}
	return ""
}

// checkBuyDiscipline §GAP1.3/1.4 买入纪律预检（从 controller 原样迁入）：单日买入笔数上限、
// 单日买入预算、近似可用资金 + §R4-3 券商口径可用资金双闸。守卫先于占位落库执行。
//
// 闸口各自的口径（三闸互补，别把它们混成同一个口径）——**动态冻结账模型（2026-09-18）**：
// 占用 = 已成交（fills 客观成交事实）+ 在途冻结（orders 状态派生：已报=全额、部成=未成交余量、
// 已撤/部撤/废单/已成=自动解冻）− 卖出回款（fills 卖出金额，实时回血）。
// 这个口径下「撤单解冻」不再吃预算、「在途占着钱」仍然成立、**卖出即回血**：
//   - 闸1 笔数：数**今日已成交**买入笔数（fills 表，按委托去重）——「今天最多买成几笔」；
//     这是买入唯一的硬终点：今日已成交笔数达上限，当日量化买入才结束；
//   - 闸2 预算：占用（已成交+冻结−卖出回款，钳 0）+ 本次 > 预算即拒——撤单释放、
//     成交多少算多少、卖出回款实时释放额度，预算闸是活的；
//   - 闸3 近似资金：本金 − 持仓成本 − 在途冻结 + 今日已实现盈亏（仅在券商快照过期/缺失时兜底，
//     本就发生在券商冻结不可信的场景，故恒扣本地冻结，与 TrustBrokerFreezeEnabled 无关；
//     今日已成交买入的成本已随 ApplyRealFill 落进持仓，**不另扣成交额**——双扣是旧公式缺陷；
//     卖出经「持仓成本回落 + 已实现盈亏」两条路让该闸同步回血）；
//   - 闸4 券商口径：券商 AvailableCash 本身就是权威冻结账（报单冻结/成交扣除/撤单解冻/
//     卖出回增都在柜台侧发生），本地只做 TrustBrokerFreezeEnabled=false 时的显式扣减防双算。
//
// 卖出方向永不设量闸（用户裁决 2026-09-18：卖出没有终点，倒完货为止）——ST/黑名单放行卖出、
// 笔数/预算/资金闸只看买入；卖出仅受 T+1 可卖量（市场规则）与跌停拒追卖（价格保护）约束。
//
// English: §GAP1.3/1.4 buy-discipline precheck (migrated from the controller): daily buy-count cap,
// daily budget and estimated/broker available-cash gates, run before the pending ticket persists.
// Unified freeze-ledger basis since 2026-09-18: occupied = filled (fills) + frozen-in-transit
// (derived from order status — submitted freezes, fills deduct, cancels release).
func (g *Gate) checkBuyDiscipline(cfg config.QMTConfig, o LiveOrder) string {
	if o.Side != SideBuy || g.st == nil {
		return ""
	}
	// 本单金额缺失时按 qty×参考价回退估算。
	amount := o.Amount
	if amount <= 0 {
		amount = o.Price * float64(o.Qty)
	}
	today := g.today()
	// 冻结账三本账各取一次：已成交买入金额（fills）、在途冻结（orders 状态派生）、卖出回款（fills）。
	// filledAmt 是「真花掉的钱」，frozen 是「报出去还没成交、仍占着的钱」——撤单即消失；
	// sellProceeds 是「卖出去收回的钱」——实时对冲占用，让两道金额闸都随卖出动态回血。
	filledAmt, ferr := g.st.SumBuyFilledAmountByDay(g.userID, today)
	if ferr != nil {
		return fmt.Sprintf("read buy fills: %v", ferr)
	}
	// §C1（2026-09-22 修复批）：冻结查询错误不再吞成 0——读取失败按拒绝放行处理（fail-closed），
	// 与相邻两本账（ferr/serr）同一姿势：宁可少买，DB 故障期间绝不放水超买。
	frozen, frerr := g.st.LocalBuyFrozen(g.userID, today)
	if frerr != nil {
		return fmt.Sprintf("read frozen: %v", frerr)
	}
	sellProceeds, serr := g.st.SumSellFilledAmountByDay(g.userID, today)
	if serr != nil {
		return fmt.Sprintf("read sell fills: %v", serr)
	}
	// 闸1：单日买入笔数上限（0=不限）——**已成交**口径（2026-09-18 修正，原为已报口径）。
	//
	// 旧口径数 orders 里今日「已报/部成/已成」的委托数，等于报单即占额度：一笔报出去当场被券商
	// 废掉、或一直挂在委托簿上没成交，同样吃掉一天的买入额度，用户会因为一堆根本没成交的报单被
	// 锁死买入权（事故形态：daily_max_buys=5，当日 5 笔报单实际 0 成交，闸口仍报「今日已报 5 笔」）。
	// 这条纪律的语义是「今天最多买成几笔」，故以 fills 表为准——柜台回报落下的客观成交事实。
	// 附带收益：交割单 sync_fills 补记的手工成交（没有本地 orders 行）也能正确计入。
	// 防信号风暴的能力不因此丢失：闸2 预算按「已成交 + 在途冻结」计——无节制报单会先在金额闸上
	// 撞墙（见 checkBuyDiscipline 头注的闸口分工）。
	// §DYN-SIZE-v3：dynamic 模式下每日次数/每日预算/战法分配退场，仅保留下方现金类守卫。
	// English: v3 dynamic mode retires the daily count/budget and strategy allocation; the cash
	// guards below remain active.
	if !o.DynamicBudget {
		if cfg.DailyMaxBuys > 0 {
			filled, ferr := g.st.CountBuyFilledOrdersByDay(g.userID, today)
			if ferr != nil {
				return fmt.Sprintf("read buy fills: %v", ferr)
			}
			if filled >= cfg.DailyMaxBuys {
				return fmt.Sprintf("单日买入笔数达上限 %d（今日已成交 %d 笔）", cfg.DailyMaxBuys, filled)
			}
		}
		// 闸2：单日买入预算（0=不限）——**动态冻结账口径（2026-09-18，原为已报口径再改静态冻结账）**。
		//
		// 占用 = 已成交金额（fills，真花掉的钱）+ 在途冻结（LocalBuyFrozen：已报=全额、
		// 部成=未成交余量、已撤/部撤/废单/已成=自动解冻）− 卖出回款（fills 卖出金额）。
		// 卖出即回血：回款实时对冲当日占用，预算闸是活的——预算不够时卖一笔，额度立刻回来。
		// 占用钳到 0：清旧仓的回款可以吃满当日预算，但不会把预算放大到超出配置值
		// （预算语义仍是「单日净投入上限」，不是「可无限循环放大」）。
		// 买入的终点只有一个：闸1 今日已成交笔数达上限。预算/资金闸都随成交与回款动态伸缩。
		if cfg.DailyBudgetAmount > 0 {
			occupied := filledAmt + frozen - sellProceeds
			if occupied < 0 {
				occupied = 0
			}
			if occupied+amount > cfg.DailyBudgetAmount {
				return fmt.Sprintf("单日买入预算不足: 已成交 %.0f + 在途冻结 %.0f − 卖出回款 %.0f = 占用 %.0f，+ 本次 %.0f > 预算 %.0f（卖出回款可实时释放额度）",
					filledAmt, frozen, sellProceeds, occupied, amount, cfg.DailyBudgetAmount)
			}
		}
		// §STRATEGY_ALLOC 子闸 2b：每战法单日预算（可选）。
		// 与全局闸2 正交——后者控"今天总共能花多少"，本闸控"每个战法今天最多能花多少"。
		//
		// §STRATEGY-FIX（2026-10-06 波 1）两处修正：
		//   ① 取键改由 resolveStratKeyForGate 委托 signalctl.StrategyKeyOf。旧实现在此注释里写
		//      「按 LiveOrder.StrategyID 精确匹配」，而内置战法的 StrategyID 恒为空串、回退成显示名，
		//      对五个内置战法**恒不命中**＝本闸形同虚设（详见该函数注释里的完整取值链）。
		//   ② 判定口径从「只比已成交」改成「已成交 + 本战法在途冻结」。旧注释写着
		//      「LocalBuyFrozen 无 strategy 维度……此处作为叠加守卫足够保守」——那是幻觉注释：
		//      全局闸 2 只保总量，同一战法连发时本闸对本战法的在途一分钱都不感知，
		//      可以一路穿透到全局闸才停（"足够保守"的前提并不存在）。战法维度的在途账
		//      已由 store.LocalBuyFrozenByStrategy 补上，本处经 g.stratFrozenAmount 消费它
		//      （测试缝优先，见结构体字段注释）。
		//      与全局闸 2 的有意差异：本子闸**不做卖出回款对冲**——实盘卖出的幂等键带的是
		//      类别（止损/止盈/减仓）而不是战法键，「这个战法今天回血多少」在账本上问不出来，
		//      硬凑近似只会把保守换成假精确。方向上本子闸因此比全局闸更紧（毛花口径）。
		// 查询错误一律按拒绝放行处理（fail-closed），与相邻三本账（filled/frozen/proceeds）同姿势。
		if cfg.StrategyAllocs != nil {
			stratKey := resolveStratKeyForGate(o)
			alloc, hasAlloc := strategyAllocFor(cfg, stratKey)
			if hasAlloc && alloc > 0 {
				filledByStrat, sErr := g.stratFilledAmount(today, stratKey)
				if sErr != nil {
					return fmt.Sprintf("查询战法资金分配: %v", sErr)
				}
				frozenByStrat, fErr := g.stratFrozenAmount(today, stratKey)
				if fErr != nil {
					return fmt.Sprintf("查询战法在途冻结: %v", fErr)
				}
				if filledByStrat+frozenByStrat+amount > alloc {
					return fmt.Sprintf("战法[%s] 日预算不足: 今日已成交 %.0f + 在途冻结 %.0f + 本次 %.0f > 分配预算 %.0f（本子闸不做卖出回款对冲，口径较全局预算闸偏紧）",
						stratKey, filledByStrat, frozenByStrat, amount, alloc)
				}
			}
		}
	} // §DYN-SIZE-v3: end of legacy daily/strategy-allocation gates
	// book 闸3/闸4 共用的账户维度读数（§MANUAL-BOOK-UNIFY 2026-11-06 裁决 1）。
	// 取一次而不是两闸各取一次：两闸必须对"这轮用的是哪本账"给同一个答案，
	// 各取各的会出现"闸3 按手动跳过近似、闸4 按柜台 50% 折算"这种自相矛盾的拒单。
	book := g.gateBook()
	// 闸3：近似可用资金闸（依赖 InitialCapital 配置；无本金口径时跳过）。
	if cfg.InitialCapital > 0 {
		// 券商账户快照 10 分钟内视为新鲜；新鲜时直接用券商口径，跳过本地近似估算。
		brokerFresh := false
		// §MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 1）：柜台资金不可信时，手动当日账就是可用资金读数。
		// 手动腿一律**跳过**本金近似估算——近似口径的原料是"本金 − 柜台持仓成本 − 在途冻结 + 已实现盈亏"，
		// 而桥断时那份柜台持仓成本本身就是昨天的，拿它去近似一个今天的人敲余额，只会把两本账糊成一个数。
		if book.CashSource == "manual" && book.Cash > 0 {
			brokerFresh = true
		} else if acc, aerr := g.cashAccount(); aerr == nil && acc.AvailableCash > 0 {
			if at, perr := time.ParseInLocation("2006-01-02 15:04:05", acc.UpdatedAt, cntime.Loc); perr == nil &&
				g.now().Sub(at) <= 10*time.Minute {
				brokerFresh = true
			}
		}
		if !brokerFresh {
			// 近似口径（动态冻结账）：预估可用 = 本金 − 持仓成本 − 在途冻结 + 今日已实现盈亏。
			// 持仓由 ApplyRealFill 同事务即时更新：今日已成交买入的成本**已在持仓里**，
			// 故不再另扣成交额——旧公式 held+filledAmt 对当日已成交单双扣（成交后额度凭空少一半），
			// 这是比「已报口径」更隐蔽的同族缺陷，2026-09-18 一并修掉。
			// 卖出回款走两条路进来：持仓成本回落（held 下降）+ 已实现盈亏（pnl 上升），
			// 所以近似闸与预算闸一样是活的——卖出即回血，清仓后资金立刻可再投入。
			// 走到这里的前提就是券商快照过期/缺失——券商冻结不可用，故**恒扣**本地冻结，
			// 与 TrustBrokerFreezeEnabled 无关（该开关只影响闸4 对券商余额的扣减策略）。
			pos, perr := g.st.RealPositionsForUser(g.userID)
			if perr != nil {
				return fmt.Sprintf("read real positions: %v", perr)
			}
			held := 0.0
			for _, p := range pos {
				held += p.CostPrice * float64(p.Qty)
			}
			// §0926E2E-W1A（2026-09-26 全量审计批，owner 令按推荐执行）：已实现盈亏查询出错**不再吞成 0**。
			// 旧写法注释称"取 0 保守"，实际方向恰好相反——当日亏损被吞掉时 avail 被抬高，
			// 数据缺口变成了放水口子；本分支开头 positions 读错已是"拒单"口径，pnl 对齐同族语义：
			// 算不清就不放行（fail-close）。
			pnlSrc := g.st.TodayRealizedPnl
			if g.realizedPnlFn != nil {
				pnlSrc = g.realizedPnlFn // 测试缝（见结构体字段注释，生产不装配）
			}
			pnl, pnlErr := pnlSrc(g.userID, today)
			if pnlErr != nil {
				return fmt.Sprintf("已实现盈亏不可得（近似资金闸保守拒买，§0926E2E-W1A）: %v", pnlErr)
			}
			avail := cfg.InitialCapital - held - frozen + pnl
			// 再扣固定/比例保留现金后与本次金额比较。
			avail -= cfg.Money.EffectiveReserve(avail)
			if amount > avail {
				return fmt.Sprintf("可用资金不足: 预估可用 %.0f（本金%.0f−持仓成本%.0f−在途冻结%.0f+已实现盈亏%.0f%v）< 本次 %.0f",
					avail, cfg.InitialCapital, held, frozen, pnl,
					func() string {
						if cfg.Money.EffectiveReserve(avail) > 0 {
							return fmt.Sprintf("−保留现金%.0f", cfg.Money.EffectiveReserve(avail))
						}
						return ""
					}(),
					amount)
			}
		}
	}
	// 闸4-A：手动实盘口径可用资金（§MANUAL-BOOK-UNIFY 2026-11-06，owner 裁决 1）。
	// 只在柜台资金读数不可信且手动当日账可用时生效，且**全额**、不按 10 分钟折算——
	// 折算的前提是"这个数可能已经花掉一部分"，而人刚敲的数没有这个问题（它的问题是"可能敲错"，
	// 那由来源标注与 asof 上屏解决，不该由打折解决）。
	if book.CashSource == "manual" && book.Cash > 0 {
		cap := book.Cash
		var frozenDed, reserveDed float64
		if !cfg.Money.TrustBrokerFreezeEnabled() {
			frozenDed = frozen
			cap -= frozenDed
		}
		reserveDed = cfg.Money.EffectiveReserve(cap)
		cap -= reserveDed
		if amount > cap {
			return fmt.Sprintf("可用资金不足(手动实盘口径 asof=%s): 上限 %.2f < 本次 %.2f（在途冻结%.0f, 保留现金%.0f；柜台回报不可信，本笔按手动账判定）",
				book.CashAt, cap, amount, frozenDed, reserveDed)
		}
		return ""
	}
	// 闸4：券商口径可用资金双闸（§R4-3）——在近似口径之外，用券商上报的可用现金再校验一次。
	if acc, err := g.cashAccount(); err == nil && acc.AvailableCash > 0 {
		at, perr := time.ParseInLocation("2006-01-02 15:04:05", acc.UpdatedAt, cntime.Loc)
		if perr == nil {
			// 快照新鲜用全额；陈旧（>10 分钟）保守折算 50%，防止过期余额放行超额单。
			cap := acc.AvailableCash
			fresh := g.now().Sub(at) <= 10*time.Minute
			if !fresh {
				cap = acc.AvailableCash * 0.5
			}
			label := "实时"
			if !fresh {
				label = "陈旧保守折算50%"
			}
			// 不信任券商冻结时扣本地在途冻结（复用闸3 取好的同一份冻结值）；再扣保留现金，得到可下单上限。
			var frozenDed, reserveDed float64
			if !cfg.Money.TrustBrokerFreezeEnabled() {
				frozenDed = frozen
				cap -= frozenDed
			}
			reserveDed = cfg.Money.EffectiveReserve(cap)
			cap -= reserveDed
			if amount > cap {
				return fmt.Sprintf("可用资金不足(券商口径%s): 上限 %.2f < 本次 %.2f（上报于 %s%s%s）",
					label, cap, amount, acc.UpdatedAt,
					func() string {
						if frozenDed > 0 {
							return fmt.Sprintf(", 在途冻结%.0f", frozenDed)
						}
						return ""
					}(),
					func() string {
						if reserveDed > 0 {
							return fmt.Sprintf(", 保留现金%.0f", reserveDed)
						}
						return ""
					}())
			}
		} else if acc.AvailableCash > 0 {
			// 时间戳解析异常：无法判断新鲜度，按最保守的 50% 折算兜底。
			if amount > acc.AvailableCash*0.5 {
				return fmt.Sprintf("可用资金不足(券商口径, 时间戳异常保守折算50%%): 上限 %.2f < 本次 %.2f",
					acc.AvailableCash*0.5, amount)
			}
		}
	}
	return ""
}

// resolveStratKeyForGate 从 LiveOrder 派生 StrategyAllocs 匹配键与战法账本查询键。
//
// §STRATEGY-FIX（2026-10-06 波 1）：本函数原先自写两行优先级「StrategyID 非空则用它，否则回退
// 显示名 Strategy」——那一行回退腿就是「战法日预算闸对五个内置战法恒不触发」的精确落点：
//   - 配置侧只收规范 ID（server/qmt.go knownStrategyList 白名单校验，非白名单键直接 400），
//     所以显示名「龙头」作为键**根本存不进 StrategyAllocs**；
//   - 下单侧内置信号的 StrategyID 恒为空串（combat_agent/agent.go 只有库规则才填 ID），
//     于是内置五战法一律落到回退腿、拿显示名去查规范键的表 ⇒ hasAlloc 恒 false ⇒ 子闸恒不触发；
//   - 而被跳过的 o.StrategyType 恰恰就是规范键本身（dragon/double_bump/…，引擎
//     engine.go 构造 OrderRequest 时已填、控制器 controller.go 已全量透传到 LiveOrder）。
//
// 修法不是「在本函数里再排一次优先级」，而是**取消本地优先级**：三把闸（本函数取键、
// engine.go 的买入幂等键、signalctl 的准入探针）从 §C6 起就约定同源于
// signalctl.StrategyKeyOf（StrategyType → StrategyID → 显示名归一映射），本函数此前是
// 该约定的第四处「另写一份」，所以才会出现「幂等键认得 dragon、预算闸只认得 龙头」的分叉。
// 现委托同一函数：以后 StrategyKeyOf 的优先级怎么改，三处一起漂，永不再分叉。
// 本包已 import signalctl 与 combat_agent（见文件头 import 块），委托不引入新依赖。
// English: delegate to signalctl.StrategyKeyOf — the same single source the buy idempotency key
// (engine.go) and the admission probe already share since §C6. The old local two-line priority
// (StrategyID else display name) skipped StrategyType, which is exactly the canonical key live orders
// carry, so per-strategy budgets silently never matched for all five built-in strategies.
func resolveStratKeyForGate(o LiveOrder) string {
	return signalctl.StrategyKeyOf(combat_agent.Signal{
		StrategyType: o.StrategyType,
		StrategyID:   o.StrategyID,
		Strategy:     o.Strategy,
	})
}

// strategyAllocFor 从 QMTConfig.StrategyAllocs 中查找指定策略的日预算。
// 先按 exact key 查找，若未命中则空值=false（不限制）。
// 键空间由调用方（resolveStratKeyForGate → signalctl.StrategyKeyOf）与配置写入侧
// （server/qmt.go 白名单校验）共同钉死为规范 ID；本函数刻意不做任何回退——
// 「查不到就不限」是本闸的 fail-open 边界，加隐式模糊匹配只会让配置写错变成静默放水。
func strategyAllocFor(cfg config.QMTConfig, key string) (float64, bool) {
	if cfg.StrategyAllocs == nil {
		return 0, false
	}
	v, ok := cfg.StrategyAllocs[key]
	return v, ok && v > 0
}

// stratFilledAmount 读本战法「今日已成交」金额（子闸 2b 的第一本账）。
// 生产走 store.SumBuyFilledAmountByDayForStrategy；g.stratFilledFn 非空时走注入值——
// 那把缝只为把「查询报错 → fail-closed 拒单」这条分支跑成真反证（原因见结构体字段注释）。
// English: per-strategy filled ledger read (nil seam = call store).
func (g *Gate) stratFilledAmount(today, stratKey string) (float64, error) {
	if g.stratFilledFn != nil {
		return g.stratFilledFn(g.userID, today, stratKey)
	}
	return g.st.SumBuyFilledAmountByDayForStrategy(g.userID, today, stratKey)
}

// stratFrozenAmount 读本战法「今日在途冻结」金额（子闸 2b 的第二本账，§STRATEGY-FIX 波 1 新增）。
// 与 stratFilledAmount 同一把缝、同一姿势；两本账在 store 侧共用 signalIDHasStrategySQL 一个谓词。
// English: per-strategy in-flight freeze read (nil seam = call store).
func (g *Gate) stratFrozenAmount(today, stratKey string) (float64, error) {
	if g.stratFrozenFn != nil {
		return g.stratFrozenFn(g.userID, today, stratKey)
	}
	return g.st.LocalBuyFrozenByStrategy(g.userID, today, stratKey)
}
