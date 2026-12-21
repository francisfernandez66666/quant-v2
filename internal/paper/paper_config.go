package paper

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

func vwapPremiumPct(fill, vwap float64) float64 {
	if vwap <= 0 {
		return 0
	}
	return (fill - vwap) / vwap * 100
}

// LimitUpPct 是 data.LimitUpPct 的薄委托（§R6 P1-4：全系统唯一口径）：paper 包内的
// 调用点保持局部可读，实现绝不在此复制第二份。2026-07-06 起 ST 与同板块普通股同档
// （主板 9.9/双创 19.9/北交 29.9），不按名称返回 0；<=0 仅作防御性“板宽不可得”fail-closed。
func LimitUpPct(code, name string) float64 {
	// §R6 P1-4 收敛到 data.LimitUpPct（全系统唯一口径，含北交所 30% 板）。
	// English: delegated to data.LimitUpPct — single authoritative board-aware threshold.
	return data.LimitUpPct(code, name)
}

// Config 模拟盘配置（rules.paper）。
// English: paper-trading config (rules.paper).
type Config struct {
	Enabled      bool    `json:"enabled"`       // 总开关（默认 false）
	FixedAmount  float64 `json:"fixed_amount"`  // 每票固定买入资金（元，默认 10000；现金不足时按剩余现金整手买入）
	MaxPositions int     `json:"max_positions"` // 自定义持仓上限（0=不设限，持仓数由本金/现金余额自然决定；默认 0）
	// MaxDistinctStocks 种类数硬上限（0=不设限）：legacy/dynamic 都拦截新开仓。
	MaxDistinctStocks int     `json:"max_distinct_stocks"`
	InitialCapital    float64 `json:"initial_capital"` // 初始资金（元，默认 100000）
	// AutoSell 卖出信号自动成交开关（阶段1.1 全自动执行）：开启时 清仓/减仓/硬止盈/硬止损
	// 告警直接在模拟盘自动平仓。由 config.PaperConfig.AutoSell 缺省填充（未配置=true）。
	// English: auto-sell switch (full-auto execution) — when on, 清仓/减仓/hard-TP/hard-SL alerts close
	// paper positions automatically. Defaulted from config.PaperConfig.AutoSell (true when unset).
	AutoSell bool `json:"auto_sell"` // 自动卖出
	// §R0 仿真级参数（后台可配，热加载）
	SlippageBps    float64 `json:"slippage_bps"`    // 滑点基点（万N，默认5=0.05%）
	CommissionRate float64 `json:"commission_rate"` // 佣金率（默认0.00025）
	StampTaxRate   float64 `json:"stamp_tax_rate"`  // 印花税率（仅卖出，默认0.0005）
	MinCommission  float64 `json:"min_commission"`  // 单笔最低佣金（默认5元）
	// ReentryCooldownMin 同票清仓后再入场冷却（分钟；§R1.4，取 paper_r12 的 reEntryTracker）。
	// 0 = 不限制（默认，兼容旧行为）；>0 时清仓后该时间段内禁止同票再次买入，
	// 防止"刚止损又追高"式的回马枪。可由后台 rules.paper.reentry_cooldown_min 配置。
	// English: re-entry cooldown (minutes, §R1.4) — 0 = unlimited (legacy default); >0 blocks re-buying
	// the same code within the window after a full close. Configurable via rules.paper.reentry_cooldown_min.
	ReentryCooldownMin int `json:"reentry_cooldown_min"`

	// §DYN-SIZE-v3 动态预算口径：dynamic 时池权益×缩放是唯一预算来源，固定金额/IR/每池次数/
	// 每日预算/持仓数量上限全部让位。legacy 保持旧行为。由 paper.ConfigFromRules 从账号 sizing
	// 配置装配；默认 legacy，代码合并本身不改变现有行为。
	// English: v3 dynamic budget — pool equity × scale is the sole budget source; the legacy fixed
	// amount / IR / daily count / daily budget / position-count caps all yield. Default legacy.
	BudgetMode string `json:"budget_mode,omitempty"`
	// SizingEnabled/SizingShadow 动态缩放是否开启/影子；影子或未开启时预算按中性 1.0 计算。
	SizingEnabled bool `json:"sizing_enabled,omitempty"`
	SizingShadow  bool `json:"sizing_shadow,omitempty"`
	// SingleStockCapPct 单票集中度上限（%，0=动态模式下回退 35）。行业上限复用 SetSectorExposure。
	// English: single-stock concentration cap (%; 0 falls back to 35 in dynamic mode). The industry
	// cap reuses SetSectorExposure.
	SingleStockCapPct float64 `json:"single_stock_cap_pct,omitempty"`

	// MaxOrderAmount §F-4（2026-11-01）单笔委托金额绝对帽（元，0=关）：与实盘
	// risk.checkMaxOrderAmount 同阈值、同语义——本单成交额（qty×成交价，含滑点上浮后）超帽即拒。
	// 值由 paper.ConfigFromRules 从账号的 qmt.risk_gate.max_order_amount 装配，纸面不另设一套阈值。
	//
	// 为什么纸面也必须吃这道帽：纸面账本的意义是"实盘能做成什么样"。实盘这道帽是硬拒（胖手误的
	// 最后防线），若纸面不拦，同一笔 100 万的单在纸面成交、在实盘被拒，两本账从此一个持仓一个没有——
	// 这比"金额差一点"更难解释。故这里选**拒单**而不是减额（减额同样是分歧：纸面有仓、实盘没有）。
	// English: §F-4 — the absolute per-order notional cap, same threshold and semantics as the live
	// risk gate (reject, not shrink), fed from the account's qmt.risk_gate.max_order_amount. A paper
	// book that fills what live would refuse stops being evidence about live.
	MaxOrderAmount float64 `json:"max_order_amount,omitempty"`

	// §SHORT-3 纸面融券做空（模拟盘做空侧，决策④）：做空战法信号 → 融券卖出开仓（负持仓），
	// 下跌买回平仓获利、上涨触发做空止损；独立做空资金池 shortCash，与做多池完全隔离，
	// 净值并入总账户。ShortCapital=0 即整条做空侧关闭（默认，影子期安全）。
	// English: §SHORT-3 paper short-selling book — bear-tactic signals open short positions in a
	// dedicated margin pool (shortCash, isolated from the long pools); drops profit on buy-back,
	// stop-loss on rallies; equity merges into the total curve. ShortCapital=0 disables the side
	// entirely (the safe shadow-run default).
	ShortEnabled     bool    `json:"short_enabled"`       // 融券做空开关（缺省配合 ShortCapital>0 生效）
	ShortCapital     float64 `json:"short_capital"`       // 做空池初始预算（元；0=不开设做空池）
	ShortMarginRate  float64 `json:"short_margin_rate"`   // 融券开仓保证金率（默认 0.5）
	ShortFeeAnnual   float64 `json:"short_fee_annual"`    // 融券年化费率（默认 0.083，按日对开仓名义额计提）
	ShortFixedAmount float64 `json:"short_fixed_amount"`  // 单笔融券开仓名义预算（元；0=回退 FixedAmount）
	ShortStopLossPct float64 `json:"short_stop_loss_pct"` // 做空止损：价格上涨超开仓价该百分比强制买回（默认 8；≤0=关闭，仅靠信号/手动平仓）
}

// DefaultConfig 返回模拟盘出厂默认配置。
// §R11 费率给真实默认值（此前注释称默认万2.5/最低5元但实际全 0，净值系统性虚高）：
// 佣金=max(成交额×0.025%,5元)、印花税卖出 0.05%、滑点 5bp。config.json 可覆盖；
// 测试经 testCfg() 显式置零保持确定性。
// English: factory defaults now carry realistic A-share fees (commission max(rate,¥5), stamp tax on
// sells only, slippage) instead of silent zeros; config-overridable, tests zero them explicitly.
func DefaultConfig() Config {
	return Config{
		Enabled:        false,
		FixedAmount:    10000,
		MaxPositions:   0,
		InitialCapital: 100000,
		AutoSell:       true,
		SlippageBps:    5,
		CommissionRate: 0.00025,
		StampTaxRate:   0.0005,
		MinCommission:  5,
		// §SHORT-3 融券做空默认：开关开但预算 0 = 做空池未开设（影子期安全默认），
		// 后台配 ShortCapital>0 才真正开仓；保证金/费率/止损用真实券商口径默认值。
		ShortEnabled:     true,
		ShortCapital:     0,
		ShortMarginRate:  0.5,
		ShortFeeAnnual:   0.083,
		ShortStopLossPct: 8,
	}
}

// strategyPoolLabel 战法池类型 → 展示名。
// §命名纠错：dragon=龙头、dragon_return=龙回头（与配置段/回测战法名统一——
// 旧版把 dragon 标成"龙回头"造成用户看到两个龙回头却没有龙头的困惑）。
// §名称规整：n_shape 统一为"N形"（与配置白名单/研究任务/scheduler 映射同口径，
// 旧展示"N形超短"仍被 PoolKeyForStrategy 别名接受）；新增 momentum=动量。
// English: strategy-pool type → display label; dragon="龙头", dragon_return="龙回头",
// n_shape="N形" (canonical), momentum="动量".
func strategyPoolLabel(t string) string {
	switch t {
	case "dragon":
		return "龙头"
	case "double_bump":
		return "双响炮"
	case "n_shape":
		return "N形"
	case "dragon_return":
		return "龙回头"
	case "momentum":
		return "动量"
	}
	return "其他"
}

// Engine 模拟盘引擎：独立于真实持仓的虚拟撮合/估值/统计。
// path 为 JSON 持久化路径（空则不落盘，纯内存）。
// English: the paper engine — virtual fill/mark/statistics, isolated from the real book.
// path is the JSON persistence file (empty = in-memory only).
type Engine struct {
	cfg Config // 当前生效的模拟盘配置

	mu             sync.Mutex                // 保护引擎状态的互斥锁
	cash           float64                   // 现金
	pools          map[string]float64        // 战法资金池：key=策略类型（""=其他/手动池），Σpools == cash
	poolTypes      []string                  // 启用的战法类型（不含 ""），保持有序；空=未分仓（单池）
	poolPerf       map[string]*PoolPerf      // 战法资金池持久化表现：key=策略类型（买入累计成本/已实现盈亏）
	poolMaxPos     map[string]int            // 每池持仓上限：key=策略类型（0=该池不单独设限，仅受全局上限约束；可自定义）
	poolBuyRules   map[string]*PoolBuyRule   // 每池买入纪律规则（冷却/日限/门槛/预算配比）
	poolGrp        map[string]string         // §Phase3 A/B 对照组：poolKey → 组标签（A=回测最优/B=灰度观察）
	poolIR         map[string]float64        // §Phase4 IR 动态仓位：poolKey → 参考 IR（自动买入金额缩放）
	poolDiscipline map[string]poolDiscipline // 运行时状态：每池今日买入计数/花费/最近时间
	// §C 规则细分池：fac_1/pat_2 等 EnsurePool 开立的动态池 key 集合（SetStrategyPools
	// 重建时必须合并保留，否则配置同步会把规则池冲掉）；labelFn 解析规则 ID → 显示名。
	extraPoolKeys map[string]bool // 规则细分池动态 key 集合
	labelFn       func(string) string
	positions     map[string]*Position // 持仓数
	trades        []Trade              // trades
	orders        []Order              // 订单生命周期（阶段1.3）：信号→订单→成交/拒绝 全留痕
	equity        []EquityPoint        // equity
	hasFilled     bool                 // 是否发生过任何成交：false 期间 Snapshot 不记净值点（无买入不应有净值曲线）
	realized      float64              // 已实现盈亏累计
	path          string               // path
	// 账本镜像回调（阶段1.2 两本账合一）：paper 为唯一真实账本，开仓/清仓经回调同步写
	// report 持仓账（由 engine/registry 注入），退出引擎/持仓页/打分池消费的 rpt 与模拟盘一致。
	// onOpen 在新开仓后触发（含手动买入；加仓不触发）；onClose 仅在整笔清仓时触发（部分减仓不触发）。
	// English: book-mirror callbacks (unified books) — paper is the single source of truth; opens/closes
	// are mirrored into the report holding book via callbacks injected by engine/registry, so the rpt
	// consumed by exit engines / positions page / scoring pool stays consistent with the paper book.
	// onOpen fires after a NEW position (manual buys included; add-ons excluded); onClose fires only on
	// full closes (partial trims excluded).
	onOpen  func(p Position)
	onClose func(code string, price, qty float64, reason string)
	// onDecision §W-02：每次动态预算算完播一条决策快照（nil=不记录）。
	// 与 onOpen/onClose 同款：**不得**在回调里取 e.mu（调用方持锁，会自锁）。
	onDecision func(DecisionRecord)
	// trimDone 当日减仓去重：code → "YYYYMMDD"（同一交易日同一持仓只响应一次减仓类信号，
	// 防止多轮告警把仓位反复减半）。清仓类无需去重（平仓后自然 no-op）。
	// English: same-day trim dedup — code → "YYYYMMDD"; trim-type signals act at most once per code per
	// trading day so repeated alerts can't keep halving the position. Full closes need no dedup (natural
	// no-op once flat).
	trimDone map[string]string // 当日减仓去重表（code → 交易日）
	// pendingExits §T1-PARTIAL（裁决三 W4）残量退出意图：code → 因 T+1 没卖完的那部分。
	// 与 trimDone 正交（3.3 要求两者互不吞并）：去重表只管"减仓信号当日还能不能再来一次"，
	// 意图表只管"这笔退出裁决还欠多少股没卖"，次日由 RunPendingExits 无条件补卖。
	// English: §T1-PARTIAL residual exit intents per code — orthogonal to trimDone (dedup says whether a
	// trim signal may act again today; the intent says how much of an exit is still unsold).
	pendingExits map[string]*PendingExit
	// reEntry 同票清仓后再入场冷却追踪器（§R1.4，来自 paper_r12）。清仓时记录时间，
	// 新开仓前置检查处调用 canReEnter 拦住冷却期内回马枪。nil 安全（未启用冷却时为 nil）。
	// English: re-entry cooldown tracker (§R1.4, paper_r12). Records close time; the fill pre-check calls
	// canReEnter to block re-buys inside the cooldown window after a full close. nil-safe.
	reEntry *reEntryTracker
	// anchorBook §ANCHOR-T1（owner 2026-11-19）首买锚点簿：code → 冻结的锚点（含它属于哪个交易日）。
	// 为什么持仓对象上已经有 AnchorPrice 还要这一张表：清仓时持仓对象整条被删
	// （sellAllLocked / ResetPool / 减到 0 后被下一次建仓覆盖），锚点跟着消失，于是
	// 「当天清仓 → 当天再买回来」会把锚点重置成第二次买入的成本，止盈/止损的分母随之漂移。
	// 规则只有一条：簿里那一行的交易日 == 本笔成交的交易日 ⇒ 沿用，否则按本笔成交重新冻结
	// （这就是 owner 要的"清仓了也要 T+1 才清除"）。
	// English: the first-buy anchor book — code → frozen anchor + the trading day it belongs to.
	// Clearing a position deletes the position object, so a same-day re-buy would otherwise
	// re-freeze the anchor at the new cost. Same day reuses; a new day re-freezes.
	anchorBook map[string]anchorBookEntry
	// §SIGNAL_CONTROLLER 20260917：买入确认状态机（discipline/buyConfirm/SetDiscipline）已整体迁出——
	// 战法白名单、个股·板块黑名单与持续性确认窗由信号控制器（internal/signalctl）paper 通道
	// 在 registry 分发前统一裁定；本引擎回归纯执行器（池/撮合/费率/上限），不再持有交易裁决状态。
	// English: the buy-confirm state machine moved to the signal controller (paper channel, applied at
	// registry dispatch); this engine is now execution-only.
	// lastBuyReject 买入拒绝订单去重：code → 最近一次拒绝原因。探针改为每轮重放全量活跃
	// 买入信号后，不可撮合信号（持仓上限/涨停/无行情等）会每 5s 触达一次——同一原因只留痕
	// 一次，防止 orders 表与磁盘写被刷爆；成功成交时清除该码记录。
	// English: rejected-buy order dedup — code → last reject reason. With the probe now re-feeding the
	// full active buy set each round, an unfillable code would log a rejected order every 5s; the same
	// reason is audited once. Cleared on a successful fill.
	lastBuyReject map[string]string

	// §DYN-GLOBAL「dynamic 预算已生效、缩放未交付」半开态留痕去重：记录最近一次告警的自然日
	// （cntime.DayOf 口径）。探针每轮都进 OnSignals，不去重会把日志刷爆；配置被修正后无需清零——
	// 次日仍会按当时的取值重新判断一次。
	// English: once-per-day dedup for the half-open budget warning above (probe calls OnSignals every
	// round, so an undeduped log line would flood). No reset needed after a fix — the next day re-checks.
	budgetWarnDay string

	// tRounds §T-MODE（2026-10-24 裁决四 W6/W7）做 T 回转账：每条记录一次"两腿成对"的日内回转。
	// 独立于 trades/orders —— trades 是成交流水（一次回转产生两条），orders 是委托生命周期留痕，
	// 回转账回答的是第三个问题："这两条成交是不是同一次回转的两条腿、锁了多少价差"。
	// English: §T-MODE T-round ledger — one record per two-leg intraday round. Kept apart from trades
	// (fill stream) and orders (order lifecycle) because it answers a third question: whether two fills
	// belong to the same round and what spread was locked.
	tRounds []TRound
	// shadowNoTOn / shadowNoT §T-COST B5（2026-10-27）"不做 T"影子账开关与状态。
	// 开关由 engine 每轮从账号级 sizing.t.shadow_no_t 注入（热生效）；状态只被镜像/采样/读数组装
	// 触碰，**任何判定（Room/预算/风控）都不得读取**——那是这套对照实验成立的前提。
	// English: §T-COST B5 no-T shadow switch/state; never read by any decision path, only mirroring,
	// sampling and the readout (see t_shadow_no_t.go).
	shadowNoTOn bool
	shadowNoT   *tShadowNoTBook
	// tCfgWarnDay §8.8 配置自洽告警（min_spread 与振幅门打架）的每日一次去重。刻意与下面的
	// tWarnDay 分开：两把闸在同一个启动日各自都可能要出声，共用一个 latch 会让先响的那条把后响的吞掉。
	tCfgWarnDay string
	// tWarnDay 做 T 被预算口径挡下时的每日一次告警去重（与 budgetWarnDay 同口径，但独立计数：
	// 两者解除条件不同——预算半开态改配置就消失，做 T 禁用还要看 Q5 的口径）。
	// English: once-per-day dedup for the "T blocked by budget pipeline" log, tracked separately from
	// budgetWarnDay because the two clear under different conditions.
	tWarnDay string
	// tBlockDay / tBlock §DYN-T 被拦计数（按"哪一步拦的"归一，方案 §8.9）。
	// 为什么必须有：灰度期最贵的不是少做了几轮，而是**不知道为什么会少做**——
	// 只写"没做 T"的日志，两周后没人能判断是门槛过严还是行情不给振幅。
	// 每条留痕按 (step, code) 每日去重打印，计数则每次累加，供接口/面板汇总。
	// English: per-step block counters with a once-per-day line per (step, code), so "why no T round"
	// is answerable from data instead of from memory.
	tBlockDay string
	tBlock    map[string]int
	// tBlockLogged 留痕去重表（每个 (step,code) 每天只打一行），与计数分开：
	// 计数要"每次都加"，日志不能每 5 秒刷一行。
	tBlockLogged map[string]bool
	// sizingCtx §DYN-SIZE v4：engine 每轮注入的定权上下文（市场缩放、单笔基准、天花板、盲区标志）。
	// 为什么不进 Config：Config 是会落盘的账号规则，而 MS 是**本轮行情算出来的数**，
	// 落盘就等于把某一时刻的市场读数固化成长期配置。
	sizingCtx paperSizingCtx
	// sidePolicy / sideAdmission 是引擎每轮注入的瞬态准入上下文；disabled 时零操作。
	// 回调只提供裁定，不在纸面锁内反查纸面账本，避免自锁。
	sidePolicy    signalctl.SidePolicyState
	sideAdmission BuyAdmissionFunc
	// nowFn 做 T 的时钟缝（nil ⇒ time.Now）。存在的理由只有一个：`RunIntradayT` 内部取"现在"
	// 判断是否已到 14:50 尾盘强制配平线，取真实时间会让**全部正 T 用例在 14:50 之后必然变红**
	// （force=true 直接跳过开腿）——白天绿、晚上红的测试等于没有测试。生产路径永远留 nil。
	// English: clock seam for §T-MODE only. RunIntradayT compares "now" against the 14:50 forced-pairing
	// line; reading the wall clock makes every buy-first case fail after 14:50 (force short-circuits leg
	// opening). nil in production — the seam exists so tests can pin a session time.
	nowFn func() time.Time

	// §C1 行业敞口（与实盘态同口径）：上限%、影子开关、行业查询源。默认全关/影子，
	// 未注入时闸自然跳过，零行为变化。
	// English: §C1 sector exposure (same semantics as the live gate) — cap %, shadow switch and
	// industry lookup; all inert by default/when not injected.
	sectorLimitPct float64
	sectorShadow   bool
	industryOf     func(code string) string
	// singleStockLimitPct §DYN-SIZE-v3 单票集中度上限（%；0=动态模式回退 35）。
	// English: v3 single-stock concentration cap (%; 0 falls back to 35 in dynamic mode).
	singleStockLimitPct float64
	// §C1-V2 概念敞口（与实盘同口径）：上限、影子、覆盖率门槛、覆盖率读数、股票→概念反查。
	// 覆盖率不可得/低于门槛时闸弃权；概念未知也弃权。
	// English: §C1-V2 paper concept exposure — cap, shadow, coverage floor, coverage reading and
	// stock→concepts lookup; missing/low-coverage inputs abstain.
	conceptLimitPct    float64
	conceptShadow      bool
	conceptMinCoverage float64
	conceptCoverageFn  func() (pct float64, ok bool)
	conceptsOf         func(code string) []string

	// §SHORT-3 融券做空侧（详见 short.go）：独立做空池 shortCash（预算，与做多 cash/pools
	// 完全隔离）+ 负持仓表 shorts + 已实现盈亏 shortRealized + 利息按日计提去重表 shortFeeDone。
	// 净值口径：总资产 = 做多(cash+mv) + 做空(shortCash + Σ担保占用 + 浮动盈亏)。
	// English: §SHORT-3 paper short book — a dedicated margin budget (shortCash, fully isolated from
	// the long cash/pools), negative positions (shorts), realized P&L and per-day fee accrual dedup.
	// Equity = long (cash+mv) + short (shortCash + Σ frozen margin + floating P&L).
	shorts        map[string]*ShortPosition // 融券负持仓：code → 空头
	shortCash     float64                   // 做空池可用现金（扣除保证金占用与费用后）
	shortRealized float64                   // 做空已实现盈亏（买回平仓结算，含费用）
	shortFeeDone  map[string]string         // 融券利息计提去重：code → 已计提交易日
	shortOpenSeen map[string]string         // 开仓信号去重：code → 触发交易日（同日同码只下一笔融券单）
}

// SetSectorExposure §C1 注入行业敞口参数（limitPct<=0 或 industryOf=nil 时闸跳过）。
// shadow=true 时命中只打日志放行，与实盘 risk_gates 影子期同口径。
// English: §C1 injects the sector cap; shadow mode logs and passes, mirroring the live gate.
func (e *Engine) SetSectorExposure(limitPct float64, shadow bool, industryOf func(code string) string) {
	e.mu.Lock()
	e.sectorLimitPct = limitPct
	e.sectorShadow = shadow
	e.industryOf = industryOf
	e.mu.Unlock()
}

// SetConceptExposure §C1-V2 注入纸面概念敞口参数（任一依赖缺席/上限<=0 时闸跳过）。
// English: §C1-V2 injects paper concept exposure; any missing dependency keeps the gate inert.
func (e *Engine) SetConceptExposure(limitPct float64, shadow bool, minCoverage float64,
	coverageFn func() (float64, bool), conceptsOf func(code string) []string) {
	e.mu.Lock()
	e.conceptLimitPct = limitPct
	e.conceptShadow = shadow
	e.conceptMinCoverage = minCoverage
	e.conceptCoverageFn = coverageFn
	e.conceptsOf = conceptsOf
	e.mu.Unlock()
}

// checkConceptExposureLocked §C1-V2 纸面概念敞口检查（调用方须持 e.mu）。
// 与实盘同口径：单票多概念取最大敞口，不做重叠求和；覆盖率不足/概念未知弃权。
// English: §C1-V2 paper concept check — single largest matching concept, no overlap sum;
// low coverage / unknown concept abstain.
func (e *Engine) checkConceptExposureLocked(code string, orderCost float64) (bool, string) {
	if e.conceptLimitPct <= 0 || e.conceptCoverageFn == nil || e.conceptsOf == nil || orderCost <= 0 {
		return true, ""
	}
	coverage, ok := e.conceptCoverageFn()
	if !ok || coverage < e.conceptMinCoverage {
		return true, ""
	}
	targets := e.conceptsOf(code)
	if len(targets) == 0 {
		return true, ""
	}
	total := e.cash
	for _, p := range e.positions {
		price := p.Mark
		if price <= 0 {
			price = p.CostPrice
		}
		if price > 0 {
			total += price * float64(p.Qty)
		}
	}
	if total <= 0 {
		return true, ""
	}
	held := map[string]float64{}
	for _, p := range e.positions {
		if p.Qty <= 0 {
			continue
		}
		price := p.Mark
		if price <= 0 {
			price = p.CostPrice
		}
		if price <= 0 {
			continue
		}
		for _, c := range e.conceptsOf(p.Code) {
			held[c] += price * float64(p.Qty)
		}
	}
	worstPct, worst := 0.0, ""
	for _, c := range targets {
		pct := (held[c] + orderCost) / total * 100
		if pct > worstPct {
			worstPct, worst = pct, c
		}
	}
	if worst == "" || worstPct <= e.conceptLimitPct {
		return true, ""
	}
	reason := fmt.Sprintf("概念敞口超限: 概念=%s 预计市值 %.0f / 总资产 %.0f = %.1f%% > 上限 %.1f%%（覆盖率 %.1f%%）",
		worst, held[worst]+orderCost, total, worstPct, e.conceptLimitPct, coverage)
	if e.conceptShadow {
		log.Printf("[paper] §C1-V2 概念敞口影子命中（放行） %s: %s", code, reason)
		return true, ""
	}
	return false, reason
}

// checkSectorExposureLocked §C1 纸面行业敞口检查（调用方须持 e.mu）。
// 未知行业/总资产不可得 → 放行（弃权）；影子命中只留日志，不拒单。
// English: §C1 paper-book sector check (caller holds e.mu); unknown inputs abstain; shadow logs only.
func (e *Engine) checkSectorExposureLocked(code string, orderCost float64) (bool, string) {
	if e.sectorLimitPct <= 0 || e.industryOf == nil || orderCost <= 0 {
		return true, ""
	}
	target := strings.TrimSpace(e.industryOf(code))
	if target == "" {
		return true, ""
	}
	total := e.cash
	for _, p := range e.positions {
		price := p.Mark
		if price <= 0 {
			price = p.CostPrice
		}
		if price > 0 {
			total += price * float64(p.Qty)
		}
	}
	if total <= 0 {
		return true, ""
	}
	held := 0.0
	for _, p := range e.positions {
		if p.Qty <= 0 {
			continue
		}
		if ind := strings.TrimSpace(e.industryOf(p.Code)); ind == "" || ind != target {
			continue
		}
		price := p.Mark
		if price <= 0 {
			price = p.CostPrice
		}
		if price > 0 {
			held += price * float64(p.Qty)
		}
	}
	proj := held + orderCost
	pct := proj / total * 100
	if pct <= e.sectorLimitPct {
		return true, ""
	}
	reason := fmt.Sprintf("行业敞口超限: 行业=%s 预计市值 %.0f / 总资产 %.0f = %.1f%% > 上限 %.1f%%",
		target, proj, total, pct, e.sectorLimitPct)
	if e.sectorShadow {
		log.Printf("[paper] §C1 行业敞口影子命中（放行） %s: %s", code, reason)
		return true, ""
	}
	return false, reason
}
