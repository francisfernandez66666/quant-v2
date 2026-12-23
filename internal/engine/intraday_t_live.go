// intraday_t_live.go — 批 8 / W8-B：实盘（真柜台）日内回转「做 T」的编排与状态机。
//
// 与纸面侧的分工（docs/FIX_PLAN_20261025_W8_LIVE_T.md §2.1）：**可复用的只有判定语义**。
// 日内口径、门槛链、配对先于新开、尾盘两态、留一手、不烧槽、不改锚点——这些作为不变量逐条搬；
// 状态、锁、对账、幂等全部独立，因为实盘腿要经"委托→回报→orders/fills 两表落库"，
// 中间任何一环掉线都会出现"回转状态说成了、委托说没成"的半态，只能靠 orders 表对账收敛。
// 钱的动作一律落在**实盘账本**（real_positions / orders / fills / 柜台可用资金）上，绝不碰纸面账本。
//
// 每轮次序（顺序即安全，§8.4.6）：
//
//	0   时段/开关/账本前置（runIntradayTLive）
//	0a  跨日收敛：昨日 open 先与 orders 对账再显式收摊（幽灵 open 必收敛，§2.3）
//	0b  当日在途腿对账：成交真相只取 fills，状态账本只是"意图"
//	1   配对/收摊（**配对先于开新腿**，同一时刻同码只允许一条腿）
//	2   开新腿判定链 step0→step9（任一步不过就留痕并结束本票本轮）
//
// 三条硬约束来自 Q13 实读而不是偏好：两腿串行、不做两腿事务（配对失败一律收摊不追买，Q8）、
// 不烧退出槽/不关生命周期/不改锚点。幂等键 `t0:<code>:<dir>:<YYYYMMDD>:<seq>`，配对腿在同键后
// 加 `:p`（撤单重报再加序号），与退出/减仓键 `sell:<码>:<类>:<日>`、战略买入键 `buy:<码>:<战法>:<日>`
// 正交——一次 T 回转不得吞掉当日真正的退出/减仓裁决。
//
// 读不到就说读不到：本文件的每个读数缺口（无价 / 分时均线不可信 / 分钟链校验不一致 / 流动性缺项 /
// 可卖量不足 / 资金口径不可得 / 跨账号在途查不到）一律按"不开腿"处置，并计入 step 统计（§8.9 的
// 可观测形状），**绝不**用 0 或默认值把"看不清水位"伪装成"水位安全"。
//
// English: the live (real-broker) intraday round-trip orchestrator. Only the decision semantics are
// shared with the paper book; state, locking, reconciliation and idempotency are independent because a
// live leg lives across orders/fills tables. Legs are strictly serial, pairing always runs before any
// new leg, half states are sealed with an explicit trail (never chased, never offset by another
// account), and every missing reading blocks the round instead of degrading to the old cost basis.
package engine

import (
	"fmt"
	"log"
	"math"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// 回转状态与方向的字面量集中在此：它们同时是状态文件契约、orders 归因前缀与日志口径，
// 散着写字面量等于把契约拆成若干次手滑的机会。
const (
	// tLKeyPrefix 所有 T 腿幂等键的命名空间前缀（复盘时按前缀即可从 orders/fills 捞出全部腿，§2.6）。
	tLKeyPrefix = "t0:"
	// tLPairSuffix 配对腿后缀：第一腿用回转 ID 本身，第二腿用 ID+":p"（撤单重报为 :p2、:p3…）。
	// 两腿键必须不同（W8 §3.1 锁 5），否则第二腿会被自家幂等键拦成"duplicate"、当日永远配不上。
	tLPairSuffix = ":p"

	tLDirBuy  = "buy_first"  // 正 T：先买机动仓，再卖等量底仓
	tLDirSell = "sell_first" // 反 T：先卖底仓，再买回等量（或按新口径不回补）

	// tLRegimeXxx 行情门比较的市场状态字面量（§DERIVE-CARRIER-1105 命名，2026-11-05）。
	// 为什么命名：载体的移植腿要的是"哪几档放行 / 哪几档拦截"这张**表**，而这三枚串此前只在
	// regimeBlock 的 switch 里各出现一次——载体侧要么抄、要么猜。判据与只读导出读同一组常量。
	// 空串**不在**这两张表里：它在 Go 里是"弃权"（放行并出声），既不是放行档也不是拦截档，
	// 折进任何一张都会把"没读数"读成"读到了一档"。
	// English: the regime vocabulary the gate compares against; the carrier reads the same
	// two lists instead of copying the switch. Empty string stays out (it means abstain).
	tLRegimeRange = "range" // 唯一放行档
	tLRegimeBull  = "bull"  // 拦截档
	tLRegimeBear  = "bear"  // 拦截档

	// tLSellKeepPositionPct 反 T 卖腿必须留下的原持仓比例（%）：卖后至少留一半底仓。
	// 为什么从 `pos.Qty / 2` 改写成按百分数：载体侧那枚旋钮就叫"剩余底仓%"，
	// 整数乘除与原来逐位等价（floor(Q*50/100)==floor(Q/2)），改写的全部收益是
	// "判据与导出的读数同处一枚常量"——Go 调它、载体收到的那一份跟着动。
	// English: the same half-position keep leg, spelled as the percentage the carrier reads;
	// integer-equivalent to Qty/2, so this rewrite moves no behaviour.
	tLSellKeepPositionPct = 50

	// tLStatusCancelToken 委托状态里"算被撤"的字样（§DERIVE-CARRIER-1105 命名）。
	// 已报待撤 / 部撤 / 已撤 / 撤单中 全部含它——与纸面同一套"按字样归类"的口径。
	// 为什么必须走 params 而不是移植到 py 里写死：产物跑在 GBK 终端上，中文字面量会被
	// 静默换成 ?（本仓锤过的形状），只有烘进 JSON 的那一份能活着到运行时。
	// English: the counter-status substring Go classifies as "cancelled"; it travels as a
	// param because a Chinese literal inside the artifact is mangled by the GBK console.
	tLStatusCancelToken = "撤"

	tLStatusOpen     = "open"
	tLStatusDone     = "done"      // 唯一有"做 T 收益"的终态（§8.9a）
	tLStatusUnwound  = "unwound"   // 半态收摊：仓位被动变更
	tLStatusConvert  = "converted" // 尾盘不回补/闸门不放行：转战略减仓，不算 T 收益
	tLStatusAccepted = "accepted"  // 预留：本文件只写 open/done/unwound/converted

	tLMinBaseKeep = 100 // 反 T 卖腿必须留下的底仓（1 手）：卖光会走清仓/删行分支，买回腿会被自家闸门挡死

	// tLGhostGrace 幽灵 open 的判定宽限：本轮"先落账后下单"的腿在下一轮才有 orders 行，
	// 队列积压或分发器未启动时更晚；没有宽限期会把刚开出的腿误判成幽灵并当场作废。
	tLGhostGrace = 90 * time.Second

	// 费用估算口径与纸面账本同源（§8.9a：不新造费率）：佣金 max(额×0.025%, 5 元)、卖出印花税 0.05%。
	tLCommissionRate = 0.00025
	tLMinCommission  = 5.0
	tLStampTaxRate   = 0.0005

	tLTick = 0.01 // A 股个股最小变动价位（与 §C2 方案 C 同源，只买个股，不做分品种 tick 表）

	// tLPremiseGrace 腿龄门（§W-06-R4）：开腿后这么久之内不许判"本笔止损"。
	// 2 分钟的依据：覆盖一笔委托从报出到首笔回报的正常延迟，并大于幽灵宽限 tLGhostGrace(90s)。
	// 没有这道门，开腿瞬间的报价抖动 + 成交回填延迟会让止损用错价格基准（买价还是 0、或现价是上一笔）。
	tLPremiseGrace = 2 * time.Minute
	// tRegimeStale 行情读数的**新鲜度门**（§W-09）：超过这么久没更新 ⇒ 弃权，不许拿旧结论做动作。
	// 15 分钟的依据：主循环是分钟级，15 分钟等于"连续 15 轮没更新"，那已经不是抖动而是停了。
	// 出口（accelReason）比入口（regimeBlock）更依赖它——入口过期只是"照常做 T"，
	// 出口误触发是**真金白银的成交**。
	tRegimeStale = 15 * time.Minute
	// tRegimeMinVotes 研判质量的"够了"线，必须与 research 状态机的 MinVotes 一致。
	// **只用于日志分档，不做门**：票数不足时状态机已把结论降级成 range（放行档），
	// 再拦一次等于把放行又收回去（owner 2026-10-29 第 3 条裁决）。
	tRegimeMinVotes = 4

	tLLogTag = "[t-live]"
)

// tLiveReaders 一轮判定所需的外部读数注入面。
//
// 生产由 newTLiveRound 接到引擎的真实数据源上；测试替换同一批函数，
// 于是"读数不可得按不过处理"这条纪律可以被逐条证伪（缺哪个读数就让它返回 !ok）。
// 任何一个字段为 nil 的处置都是"不开腿"（fail-closed），不是"当作通过"。
type tLiveReaders struct {
	// minuteBasis 分钟链复算的分时均线（校验腿）；ok=false 只记降级、不拦（与纸面同口径）。
	minuteBasis func(code string) (vmin float64, ok bool)
	// stockMeta 上市天数与是否 ST；ok=false ⇒ 流动性前置按不过。
	stockMeta func(code string) (listedDays int, isST bool, ok bool)
	// newBuySignal 候选 B：晚于 since 且未被消费的活跃买入信号（正 T 开腿侧）。
	newBuySignal func(code string, since time.Time) (string, bool)
	// activeBuySignal 尾盘回补侧：晚于**开腿时刻**的活跃买入信号（§8.5.4 两个语境不可混用）。
	activeBuySignal func(code string, since time.Time) (string, bool)
	// activeSellVerdict 该码有活跃卖出/退出裁决 ⇒ 反 T 否决（§8.7 信号执行优先）。
	activeSellVerdict func(code string) bool
	// stopLineDistance 现价距止盈/止损线的最小距离%；ok=false 按否决处理。
	stopLineDistance func(code string, price float64) (float64, bool)
	// strategicBusy 该票有未执行的战略裁定或战略在途单 ⇒ T 让路（§8.7）。
	strategicBusy func(code string) bool
	// oppositeLeg 跨账号同码反向在途查询（§8.4.5 对手方不变量）：读不到一律按互斥命中。
	oppositeLeg func(selfUID, code, dir, day string) (blocked bool, why string)
}

// tLiveLegFact 一条腿（一个幂等键）在 fills 表里的客观成交事实。
// 成交真相只来自这里：状态账本说的是"意图"，回报才是"事实"，两者不一致时以事实为准（§8.6）。
type tLiveLegFact struct {
	qty    int
	amount float64 // Σ成交额（用于加权均价）
	fee    float64 // Σ真实回报费用（佣金+印花税，兼容旧口径）
	// comm/stamp 分项：B1 要把佣金与印花税分开记（fee_buy/fee_sell/stamp_tax）。
	// 没有分项就只能在净额里看到一个总数，无法回答"成本里最大的一项是哪个"（一个月后复盘四问之一）。
	comm    float64
	stamp   float64
	hasFee  bool // 是否拿到过**券商口径**的费用（决定 FeeEst）
	orders  []store.RealOrder
	anyFill bool
}

func (f *tLiveLegFact) avgPrice() float64 {
	if f == nil || f.qty <= 0 {
		return 0
	}
	return f.amount / float64(f.qty)
}

// qtyOf  nil 安全地取成交量：账本里"这条腿没有记录"与"记录了但 0 成交"在对账里同义（都是没成）。
func (f *tLiveLegFact) qtyOf() int {
	if f == nil {
		return 0
	}
	return f.qty
}

// exists 该键是否留下过任何痕迹（成交回报或委托行）。两者全无＝这条腿从未存在过。
func (f *tLiveLegFact) exists() bool {
	return f != nil && (f.anyFill || len(f.orders) > 0)
}

// add 聚合另一条键的同腿事实（配对腿的 :p/:p2… 多次重报要合并成"这一腿总共成了多少"）。
func (f *tLiveLegFact) add(o *tLiveLegFact) {
	if f == nil || o == nil {
		return
	}
	f.qty += o.qty
	f.amount += o.amount
	f.fee += o.fee
	f.comm += o.comm
	f.stamp += o.stamp
	f.hasFee = f.hasFee || o.hasFee
	f.anyFill = f.anyFill || o.anyFill
	f.orders = append(f.orders, o.orders...)
}

// tLiveRound 一轮实盘 T 的全部输入与中间读数。
//
// 刻意把"一轮"做成一个值对象而不是散在 Engine 上的字段：同一轮的持仓/行情/资金/账本必须是
// **同源的一次快照**（方案 §8.4.5 对总量帽分母的要求），跨函数各读各的会让判定随读取时点漂移。
type tLiveRound struct {
	e       *Engine
	uid     string
	ctrl    *trading.Controller
	db      *store.DB
	st      *tLiveStore
	p       paper.TParams
	quotes  map[string]*data.StockInfo
	now     time.Time
	day     string // YYYYMMDD（回转归属日）
	dash    string // YYYY-MM-DD（orders/fills 的当日过滤口径）
	force   bool   // 是否已到 force_unwind_at（尾盘只收摊）
	canOpen bool   // 本轮是否允许开新腿（止血/盲区/熔断/资金不可得 任一为假）
	openWhy string // 不许开新腿的全局原因（进 step0 统计）

	positions map[string]store.RealPosition // 纯代码 → 实盘持仓行
	prices    map[string]float64            // 纯代码 → 本轮现价（缺失不入表）
	book      tLiveBook
	total     float64
	cash      float64
	cashOK    bool
	capBase   float64 // 反 T 总量帽分母 = min(总资产, 持仓总市值)

	// §B11 / A6-11（owner 18:1x + 18:58）：账户级 T 池与单票额度仲裁。
	tPoolActive  bool    // 开关打开且本轮输入齐 ⇒ 走恒等式；否则逐字走今天的口径
	tPool        float64 // 账户硬池 T仓 = A − max(D,S)
	tPoolGold    float64 // 黄金战略额度 = 黄金持仓市值 + 黄金在途买单（剔黄金 T 腿）
	tPoolRemain  float64 // T 腿优先后剩余 = max(0, T仓 − 黄金战略额度 − 在途 T 占额)
	tQuotaScale  float64 // 单票额度缩放 = min(1, 剩余池 / Σ单票申请额度)
	tPoolBlocked string  // 在途/读数不可得的原因（非空 ⇒ 本轮不开腿，fail-closed）

	legFactsCache map[string]map[string]*tLiveLegFact // 交易日 → 键 → 成交事实
	ordersCache   map[string]map[string][]store.RealOrder
	dayBlocked    bool

	readers tLiveReaders
}

// runIntradayTLive 实盘做 T 的每轮驱动（与纸面钩子同频率；调用点见 scoring_loop.go 的战略分发之后）。
//
// 前置只拨**最外层**的三道门，且顺序是刻意的：
//  1. 时段门（`IsActiveSession`）：集合竞价没有可靠连续价、盘后没有对手盘，一律不驱动；
//  2. 执行链门：控制器没启用/不在 auto 模式，动了也只会是"标记了状态但下不出单"的假回转；
//  3. 账本门：T 状态账本取不到就不动钱（无账本 = 无幂等 = 无净额口径 = 无收摊依据）。
//
// `t.enabled=false` 的一键止血**不在这里 return**（§8.11.5）：止血要求"当轮停开新腿"，
// 不是在途腿自生自灭——在途腿照常对账、配平、收摊，且不撤在途单。
func (e *Engine) runIntradayTLive(uid string, ctrl *trading.Controller, quotes map[string]*data.StockInfo) {
	now := e.nowTime()
	if ctrl == nil {
		return
	}
	if uid == "" {
		uid = e.liveOwner()
	}
	if !data.IsActiveSession(now) {
		return
	}
	if !ctrl.Enabled() || ctrl.Mode() != "auto" {
		return
	}
	r, why := e.newTLiveRound(uid, ctrl, quotes, now)
	if r == nil {
		if why != "" {
			log.Printf("%s 本轮不驱动：%s", tLLogTag, why)
		}
		return
	}
	r.execute()
}

// newTLiveRound 装配一轮：把账号级配置解析成执行参数，再交给 newTLiveRoundWith。
// 拆成两层是为了让测试能用**手构的 TParams** 驱动同一条编排链：定权读数（MS/盲区）在离线用例里
// 不可得，若把阈值解析写死在装配里，用例就只能靠"盲区把一切拦掉"这条副作用通过——那是假绿。
func (e *Engine) newTLiveRound(uid string, ctrl *trading.Controller, quotes map[string]*data.StockInfo,
	now time.Time) (*tLiveRound, string) {
	sc := e.sizingConfigFor(uid)
	p, _, missing := e.tParamsFor(uid, sc.T, sc.ShadowOn())
	p.MissingKeyInput = missing
	return e.newTLiveRoundWith(uid, ctrl, quotes, now, p)
}

// newTLiveRoundWith 装配一轮（参数已解析）：读账本/持仓/资金，并接好真实读数源。
// 返回 (nil, 原因) 表示本轮整体不动钱（缺的是"动钱的前提"，不是某一条门槛）。
func (e *Engine) newTLiveRoundWith(uid string, ctrl *trading.Controller, quotes map[string]*data.StockInfo,
	now time.Time, p paper.TParams) (*tLiveRound, string) {
	st := e.tLiveFor(uid)
	if st == nil {
		return nil, "T 状态账本不可得（accountsRoot 未注入）——无账本即无幂等，不动钱"
	}
	e.mu.RLock()
	db := e.realStore
	e.mu.RUnlock()
	if db == nil {
		return nil, "实盘账本不可得"
	}
	missing := p.MissingKeyInput
	poses, err := db.RealPositionsForUser(uid)
	if err != nil {
		// 持仓读不到 ≠ 空仓：把"读不到"当"没有仓位"会让下一步在无行情语境里动钱（§1.5 同源纪律）。
		return nil, fmt.Sprintf("实盘持仓读取失败（fail-closed）：%v", err)
	}
	r := &tLiveRound{
		e: e, uid: uid, ctrl: ctrl, db: db, st: st, p: p, quotes: quotes, now: now,
		day:           cntime.DayCompactOf(now),
		dash:          cntime.DayOf(now),
		force:         tLHM(now) >= p.ForceUnwindHM,
		positions:     map[string]store.RealPosition{},
		prices:        map[string]float64{},
		legFactsCache: map[string]map[string]*tLiveLegFact{},
		ordersCache:   map[string]map[string][]store.RealOrder{},
		openWhy:       "",
	}
	var holdValue float64
	for _, pos := range poses {
		if pos.Qty <= 0 {
			continue
		}
		code := pureTsCode(pos.TsCode)
		r.positions[code] = pos
		if q := quotes[code]; q != nil && q.Price > 0 {
			r.prices[code] = q.Price
			holdValue += q.Price * float64(pos.Qty)
		} else if px := pos.CurPrice; px > 0 {
			r.prices[code] = px
			holdValue += px * float64(pos.Qty)
		}
		// 缺价持仓**不进 prices**：判定链据此对该票 fail-closed（step0 无实时价），
		// 但市值仍不能按 0 计进总量帽分母——帽的分母必须与 CurStrat 同一批读数（§8.4.5）。
	}
	r.capBase = math.Min(r.totalAssetsOf(), holdValue)
	r.book = st.bookValue(r.prices)
	r.cash, r.cashOK = ctrl.AvailableCash()
	// §B11：T 池必须在任何开腿判定之前算好（开关关时是空操作，不改变今天的行为）。
	r.prepareTPool()
	// §CANCEL-STATE（2026-10-28）禁挂单窗口闸：T 的两腿是**串行**的（先买后卖或先卖后买），
	// 第二腿若撞上窗口被拒，第一腿已经成交 → 裸腿（只买没卖/只卖没买），这是最坏的形态。
	// 所以窗口闸必须落在"开第一腿之前"，而不是指望 PlaceOrder 逐腿兜住。
	windowBlocked, windowLabel := ctrl.NewOrderBlockedByWindow(now)
	blocked, blockWhy := r.dayLossBlocked()
	r.dayBlocked = blocked
	// 开新腿的许可：止血开关 / 方向都没配 / 影子期 / 关键输入缺失 / 熔断日 / 权益或资金口径不可得。
	// 全部是"这一轮不许开新腿"，没有一条影响已开腿的配对与收摊。
	//
	// §W-09：行情门**先算再 switch，且无条件算一次**。写进 case 条件里的话，
	// 某个前置 case（如 !p.Enabled）命中时它根本不会被调用 ⇒ 弃权日志永远不打，
	// 于是"牛熊关闭 T 到底生效了没有"在日志里查不到证据。
	regimeWhy := r.regimeBlock()
	switch {
	case !p.Enabled:
		r.canOpen, r.openWhy = false, "t.enabled=false 一键止血：只推进在途腿，不开新腿"
	case windowBlocked:
		r.canOpen, r.openWhy = false, "禁挂时段（"+windowLabel+"）：本系统不在该窗口挂新单，本轮不开新腿（避免两腿只成其一）"
	case !p.BuyFirst && !p.SellFirst:
		r.canOpen, r.openWhy = false, "t.mode 未放行任何方向"
	case p.Shadow:
		r.canOpen, r.openWhy = false, "影子期：目标不可信，不做日内双向操作"
	case missing:
		r.canOpen, r.openWhy = false, "关键市场输入缺失"+paper.MissingDimsSuffix(r.p.MissingKeyDims)+
			"（数据盲区）：目标不可信，不做日内双向操作"
	case regimeWhy != "":
		// §W-09 形态门：位置在 missing 之后、dayBlocked 之前——它和 missing/Shadow 是同一类
		// （"环境不可信"），而 dayBlocked/cash/total 是"今天的账户状态"。归因顺序上先报环境、
		// 后报账户，排障时 openWhy 才指向真正的原因。
		r.canOpen, r.openWhy = false, regimeWhy
	case r.dayBlocked:
		r.canOpen, r.openWhy = false, "熔断日两向都不开新腿（在途腿按收摊处理）："+blockWhy
	case !r.cashOK:
		r.canOpen, r.openWhy = false, "可用资金口径不可得（§M12-A 同源 fail-close）"
	case r.tPoolActive && r.tPoolBlocked != "":
		r.canOpen, r.openWhy = false, r.tPoolBlocked
	case r.total <= 0 || r.capBase <= 0:
		r.canOpen, r.openWhy = false, "总资产/持仓市值读数不可得：额度分母缺失不开腿"
	default:
		r.canOpen = true
	}
	// 真实读数源接到引擎侧（与纸面 wireTCallbacks 同一批实现，保证两态判定同源）。
	r.readers = tLiveReaders{
		minuteBasis:       e.tMinuteVWAP,
		stockMeta:         e.tStockMetaOf,
		newBuySignal:      func(code string, since time.Time) (string, bool) { return e.tFreshBuySignal(code, since) },
		activeBuySignal:   func(code string, since time.Time) (string, bool) { return e.tActiveBuySignal(code, since) },
		activeSellVerdict: func(code string) bool { return e.tSellVerdictActive(code) },
		stopLineDistance: func(code string, price float64) (float64, bool) {
			return e.tLiveStopLineDistance(uid, code, price)
		},
		strategicBusy: r.strategicBusy,
		oppositeLeg:   e.tLiveOppositeLeg,
	}
	// §FUNDS-TODAY：每轮把「T 侧」资金事实写成一帧落盘（接口只搬不算）。
	// 放在读数源接好之后：这一帧描述的是"本轮真正要用来判定的那组数"，不是另取一套。
	r.publishTFunds()
	return r, ""
}

// publishTFunds 组装并落盘当日资金帧的**T 侧**（信号仓侧由打分循环写，见 funds_today.go）。
//
// 分工（§FUNDS-TODAY 方案 §7.1）：
//   - 信号仓侧（账户资金 + MS/目标/当前/剩余）：打分循环每轮发布（去重 10s）——
//     它与做 T 开不开无关，挂在 T 循环上会让 sizing.t.enabled=false 的日子永远"尚未定权"；
//   - T 侧（本函数）：额度/可用 T 现金/反 T 冻结/在途腿/当日 T 收益——只有 T 循环算得出来。
//
// 口径纪律：
//   - 全部复用本轮已取好的读数（cash/total/book/targetCurRoom/cashForT/dayLedger），不在这里另算公式；
//   - T 没跑时**不动** T 侧字段（保持上一帧并由 t_at 标出取数时刻），不伪造 0；
//   - 每日清零：帧带 Day，跨日 load 不复活；新交易日首帧之前接口返回 null。
func (r *tLiveRound) publishTFunds() {
	if r == nil || r.st == nil {
		return
	}
	// 旧 t_quota 字段兼容展示：按纯市场因子派生（不含 riskBudgetCap/账户回撤），
	// 新口径以 TPoolRoom/TPoolRemain 为准。
	tQuota := 0.0
	if mf := math.Min(r.p.MarketFactor, 1.0); mf < 1 {
		tQuota = r.total * (1 - mf)
	}
	cashT, _ := r.cashForT() // 口径不可得时回 0（cash_ok 字段已经说明"不可得"，不拿 0 冒充）
	_, done, _, _, openNow, pnlNet, pnlGross := r.st.dayLedger()
	at := r.now.Format(time.RFC3339)
	// §B11：读数两态都算（关时也能在盘中核对金额），但只在开关开时才接进下单口。
	poolReading := 0.0
	poolSrc := "off"
	if r != nil && r.e != nil && r.total > 0 {
		sc := r.e.sizingConfigFor(r.uid)
		// 读数走现成的侧策略快照（纯读锁），不触发 sizingContextFor 的行情装配——
		// 关时也要能看金额，但不能因为"只是看一眼"就在无行情夹具里炸掉。
		side := r.e.SidePolicySnapshot()
		// §PATTERN-TPOOL：读数与仲裁必须同源——这里也传 StratNet，否则开关打开后
		// 「资金帧上的池」比「实际开腿用的池」大，屏上显示还有 8 万、下单只给 5 万（双账）。
		_, curStrat, _, _ := r.targetCurRoom()
		poolReading = book.TPoolRoomOf(book.TPoolInput{
			Total: r.total, Ceiling: sc.MaxTotalPositionPct, MS: r.p.MarketFactor,
			TM:     signalctl.TargetMultiplierForIntent(side, "new"),
			Ramp:   signalctl.SideTimeRamp(side, r.now),
			BuyLeg: r.book.BuyLegValue, SellLeg: r.book.SellLegValue,
			StratNet: curStrat,
		})
		if sc.TPoolIdentityEnabledOf() {
			poolSrc = "total_minus_max_dynamic_strategic"
		}
	}
	r.st.updateFunds(func(f *tLiveFunds) {
		f.TAt = at
		f.TQuota = tQuota
		f.TPoolRoom = poolReading
		f.TPoolSrc = poolSrc
		if r.tPoolActive {
			f.TPoolGold = r.tPoolGold
			f.TPoolRemain = r.tPoolRemain
			f.TPoolQuotaScale = r.tQuotaScale
		}
		f.CashT = cashT
		f.TFrozenCash = r.book.FrozenCash
		f.OpenBuyLegs = r.book.BuyLegValue
		f.OpenSellLegs = r.book.SellLegValue
		f.OpenLegs = openNow
		f.DoneRounds = done
		f.PnlNet = pnlNet
		f.PnlGross = pnlGross
		// §T-REGIME (2026-12-19): market state + age for the carrier's t_macro bake.
		f.MarketState, f.MarketStateAgeSec = r.e.tRegimeFundsFields(r.now)
	})
}
