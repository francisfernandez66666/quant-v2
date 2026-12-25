package engine

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/ordbudget"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
	"quant-trading-v2/internal/vwapcalib"
)

// isContinuousTrade 连续竞价时段门（§B6 软回踩）。做成包级变量是为了让单测能把
// "集合竞价 / 收盘竞价"钉死——否则用例的通过与否会依赖跑测试的时刻（凌晨跑通、开盘跑红）。
// 生产装配期不覆盖它，永远等于 data.IsContinuousTrade。
// English: session gate seam for the pullback rule; tests pin it, production keeps data.IsContinuousTrade.
var isContinuousTrade = data.IsContinuousTrade

// autoPlace AUTO_TRADING_PLAN M1：qmt.enabled + mode=auto 时把做多买入信号直连网关下单。
// 幂等：signal_id 唯一键（Orders 表 UNIQUE），熔断中跳过；现价缺省时用信号触发价。
// 金额按 fixed_amount（受 max_positions 预检约束）；code 补后缀便于网关识别交易所。
// §SIGNAL_CONTROLLER 20260917：本函数只负责执行（模式/涨停封板/整手/资金降档/幂等/下单），
// 战法白名单与买入确认状态机已迁出——调用方必须先经信号控制器 pass 裁定（dispatchLive 收口，
// 本函数包私不可外部直调，防绕过准入的后门）。
// English: AUTO_TRADING_PLAN M1 — pure execution (mode/sealed-board/lot/cash/idempotency); strategy
// whitelist & confirm moved to the signal controller; unexported so no path bypasses admission.
// autoPlace 执行层入口（无动态定权版本）：等价于 autoPlaceScaled(…, 0, false)。
// 保留旧签名是为了不惊动大量既有执行层单测；生产唯一调用方 dispatchLive 走带缩放的版本。
// English: the no-sizing entry point (equivalent to autoPlaceScaled(…, 0, false)); kept so the
// existing execution-layer tests stay untouched. The only production caller is dispatchLive.
func (e *Engine) autoPlace(sig combat_agent.Signal, live map[string]*data.StockInfo) {
	e.autoPlaceScaled(sig, live, 0, false, dynBudgetCtx{})
}

// atrRiskBudgetQty §C3 由账户权益与 ATR 止损距离倒推股数。
// 返回 (股数, 权益, ok)；ATR<=0、权益不可得、无实盘账本时 ok=false（整条弃权，不伪造成 0）。
// 止损倍数取该账号 rules.position.atr_stop_mult，缺省 2.5（与纪律/ATR 动态止损同口径）。
// English: §C3 derives the risk-budget lot count from equity and ATR stop distance; missing inputs
// abstain. The stop multiplier comes from the account's position config (default 2.5).
func (e *Engine) atrRiskBudgetQty(sig combat_agent.Signal, price, riskPct float64) (qty int, equity float64, ok bool) {
	if sig.ATR <= 0 || price <= 0 || riskPct <= 0 {
		return 0, 0, false
	}
	e.mu.RLock()
	st := e.realStore
	cm := e.cfgMgr
	uid := e.userID
	e.mu.RUnlock()
	if uid == "" {
		uid = e.liveOwner()
	}
	if st == nil || uid == "" {
		return 0, 0, false
	}
	total := e.totalAssetsFor(uid)
	if total <= 0 {
		return 0, 0, false
	}
	mult := 2.5
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Position.ATRStopMult > 0 {
			mult = rules.Position.ATRStopMult
		}
	}
	stopDist := sig.ATR * mult
	if stopDist <= 0 {
		return 0, 0, false
	}
	riskAmt := total * riskPct / 100
	return int(riskAmt/stopDist/100) * 100, total, true
}

// dynamicBuyQty §DYN-SIZE-v3 实盘动态预算：总资产 × 动态缩放，再受行业/单票 35% 额度与现金约束。
//
// 口径见 docs/DYN_SIZE_V3_PLAN_20261023.md §4。关键点：
//   - 基数=券商 total_asset（不可得时回落 TotalAssets；两者皆无 → 不开仓）；
//   - 行业/单票额度把**在途买单**计入当前市值，避免连续信号穿透；
//   - 行业未知时禁用行业额度，单票 35% 始终兜底；
//   - 额度不足 1 手 → 跳过，不允许“先凑 1 手”突破 35%。
//
// English: v3 live dynamic budget — total assets × scale, then capped by 35% industry/stock rooms
// (including pending buys) and cash. Missing equity abstains; an insufficient room skips instead
// of forcing one lot through the cap.
// dynBudgetCtx 定权层带给执行层的拆分读数（§DYN-SIZE v4 / 方案 §1.4）。
//
// 为什么单独造一个类型而不是多传两个 float：这三个数必须**成组**出现——只带 MS 不带 SS
// 会让单笔金额按市场组算、目标按另一套算；带全零则执行层显式回落到旧的 buyScale 口径
// （老调用点与单测仍在用旧签名，回落路径要可辨识，不能装作有拆分）。
// English: the split reading passed from sizing into execution as one unit; all-zero means the
// caller stayed on the legacy blended buyScale.
type dynBudgetCtx struct {
	MarketScale float64
	StockScale  float64
	// FlowBlend §FLOW-BLEND 后置金额乘子（0.80~1.20，默认 1.0）。定权层算、执行层用同一值；
	// 0=未注入（兜底按 1.0，见 hasSplit/下文取值），不把"没传"当成缩额。
	FlowBlend float64
	// TargetMultiplier 侧策略战略目标乘子；0=未注入=1.0，T 调用恒传 1.0。
	TargetMultiplier float64
	// TimeRamp D7 分时释放因子；0=未注入=1.0，T 调用恒传 1.0（结构上不缩 T 额度）。
	TimeRamp float64
	// Intent §HIGH-CHURN-FIX §13.2（owner 2026-12-03）：new / add。加仓与龙头/N 形/双凸
	// 三种形态战法豁免分时 ramp 钳制（但仍吃总动态仓位预算）；空串等同 new。
	Intent string
	// QuadrantDecision/Reason §FLOW-QUADRANT 四象限决策（由 Decision 带出，传给风控最后一道闸）。
	// "block_buy"=禁抄底/禁加仓→拒单；空=不拦。
	QuadrantDecision string
	QuadrantReason   string
	// MissingKeyInput 数据盲区标志（目标封顶半仓，且日内 T 层整体关闭，§1.5）。
	MissingKeyInput bool
	// MissingKeyDims §INDEX-BLIND：与上面那枚 bool 同组的"缺了哪几维"。
	// 构造点必须一起带（漏带＝卡片只能显示"缺失"两个字，处置方向又得靠猜）。
	MissingKeyDims []string
	// At 本轮快照时刻（北京时间）。黄金坑回购期据此把侧策略乘子归 1.0，
	// 不读 mode/level——bear / range / bull 三态在 14:00 后一视同仁。
	At time.Time
	// §SECTOR-FACTOR P2：板块因子只读标量（与 Decision 同名同义）。空/0 均表示"未注入或弃权"，
	// 不参与任何金额算术，只供 reason 落库与观察期相关性分析。
	// English: P2 read-only sector-factor scalars travelling alongside MS/SS; never used in sizing math.
	SectorState   string
	SectorFactor  float64
	SectorObserve bool
	KellyFactor   float64
}

// hasSplit 是否带了有效拆分读数。
func (c dynBudgetCtx) hasSplit() bool { return c.MarketScale > 0 && c.StockScale > 0 }

// targetMultiplier 14:00 之后的目标仓位乘子（只抬不压）。
//
// 14:00 后的"中性化"只对**压低**方向生效：bear 的 TM<1 放回 1.0（恢复原意），
// bull 的 TM>1 保留（"牛市就是可以顶穿 14:00 的中性化"）。写成恒 1.0 会让牛市在 14:00
// 反而少配 15%，方向与 owner 2026-12-02 的二次裁决相反。
func (c dynBudgetCtx) targetMultiplier() float64 {
	// 14:00 后侧策略不再缩放目标——**只抬不压**（owner 2026-12-02 二次裁决）：
	// bear 的 TM<1 放回 1.0（原意），bull 的 TM>1 **保留**（"牛市就是可以顶穿 14:00 的
	// TM 中性化"）。写成恒 1.0 会让牛市在 14:00 反而少 15%，方向与裁决相反。
	if signalctl.SideBuyFullRelease(c.At) {
		if c.TargetMultiplier > 1 {
			return c.TargetMultiplier
		}
		return 1.0
	}
	if c.TargetMultiplier <= 0 || math.IsNaN(c.TargetMultiplier) {
		return 1.0
	}
	return c.TargetMultiplier
}

// timeRamp D7 释放因子；0/NaN/Inf 一律 1.0（未注入 = 今天的行为）。
// 牛市档 1.15 大于 1，**盲区里也照原样放行**（owner 2026-12-02：牛市就是可以顶穿
// 盲区 50% 的封顶）；bear 的 ≤1 档结构上不会穿透。
func (c dynBudgetCtx) timeRamp() float64 {
	if c.TimeRamp <= 0 || math.IsNaN(c.TimeRamp) || math.IsInf(c.TimeRamp, 0) {
		return 1.0
	}
	return c.TimeRamp
}

// isRampExemptSignal §HIGH-CHURN-FIX §13.2（owner 2026-12-03）+ §PATTERN-TPOOL（2026-12-04）：
// 只认 dragon/n_shape/double_bump 三类形态战法豁免分时 ramp 钳制
// （2026-12-16 §1.5 曾收窄为两类；2026-12-24 owner 裁决恢复 double_bump，与龙头/N 形同等：
// 仅 ramp 豁免 + T 池资格，侧策略/目标乘子/硬帽不变）。
// 规范键取自 signalctl.StrategyKeyOf，再用归一表兜底中英文别名。
// dragon_return / momentum 不享受 T 池与 ramp 特权（见 §T-POOL-PRIVILEGE）。
// 用归一表而非写中文：与准入探针/幂等键同一键空间，避免两套口径。
func isRampExemptSignal(sig combat_agent.Signal) bool {
	// 先走规范键：绝大多数信号在 StrategyType/StrategyID 已带规范战法 ID（如 "double_bump"）。
	key := signalctl.StrategyKeyOf(sig)
	if patternStrategyKey(key) {
		return true
	}
	// 兼容未填规范键、只带中文显示名的历史信号：用统一别名归一表兜底（双凸/双响炮等）。
	name := combat_agent.NormalizeStrategyName(sig.Strategy)
	return name == combat_agent.NormalizeStrategyName("dragon") ||
		name == combat_agent.NormalizeStrategyName("n_shape") ||
		name == combat_agent.NormalizeStrategyName("double_bump")
}

// patternStrategyKey 形态战法的规范键集合（**唯一一份**，ramp 豁免与 T 池豁免共用）。
// 2026-12-16 §1.5 曾收窄为龙头/N 形两类；2026-12-24 owner 裁决恢复 double_bump，
// 现为龙头/N 形/双凸三类：新增形态类目只改这里，并同步载体 `_PRIVILEGED_KINDS`
// （门禁 §355 锁 Go/Python 同表），否则会出现"有的形态吃得到池、有的吃不到"且屏上无报错。
func patternStrategyKey(key string) bool {
	switch key {
	case "dragon", "n_shape", "double_bump":
		return true
	}
	return false
}

// effectiveRamp 把"是否豁免"套到分时 ramp 上：只抬不压。
// 豁免时取 max(ramp, 1.0)——ramp 的 bull 档是 1.15，恒 1.0 会把牛市压回 1.0（反而少买 13%），
// 与"豁免钳制"的意图相反；只有 bear 的 0.35/0.50 需要被抬到 1.0。
func effectiveRamp(base float64, exempt bool) float64 {
	if exempt && base < 1.0 {
		return 1.0
	}
	return base
}

// shadowTargetRatio 影子期的目标仓位读数基准（固定 50%）。
// 影子模式的定义是"只留痕不执法"，但留痕必须有个可比较的目标值；用真实 MS 会让影子与正式
// 同一份日志无法区分"缩到一半"还是"按因子缩"。owner 方案 §1.5 定的是 0.50。
const shadowTargetRatio = 0.50

// tLiveFor 返回该账号当日的实盘 T 账本；accountsRoot 未注入（无数据目录）时返回 nil，
// 调用方按"无 T 腿"处理——这只在纯内存/单测环境出现，生产恒有目录。
func (e *Engine) tLiveFor(uid string) *tLiveStore {
	if uid == "" {
		uid = e.liveOwner()
	}
	e.mu.RLock()
	rg, root := e.tLiveReg, e.accountsRoot
	e.mu.RUnlock()
	if rg != nil {
		return rg.get(uid)
	}
	if root == "" {
		return nil
	}
	e.mu.Lock()
	if e.tLiveReg == nil {
		e.tLiveReg = newTLiveRegistry(root)
	}
	rg = e.tLiveReg
	e.mu.Unlock()
	return rg.get(uid)
}

// dynBuyReadout §DECISION-TODAY（2026-10-28）一次动态预算计算的读数快照。
//
// 只看"这一笔为什么是这个量/为什么没买"需要的数：定权拆分（MS/SS/单笔占比）→ 账户目标层
// （总资产/现金/目标/当前/剩余）→ 三道额度帽（行业/单票/簇）→ 结果（数量/受限项/拒因）。
// 它只描述当次计算，不参与判定；调用方负责落 signal_decisions（被拦也落）。
type dynBuyReadout struct {
	At              time.Time
	MarketScale     float64
	StockScale      float64
	PerTradePct     float64
	Total           float64
	Cash            float64
	Target          float64
	CurStrat        float64
	Room            float64
	IndustryRoom    float64
	StockRoom       float64
	ClusterRoom     float64
	CappedBy        string
	SkipReason      string
	Qty             int
	Notional        float64
	MissingKeyInput bool
	// MissingKeyDims §INDEX-BLIND：这一笔定权时缺的到底是哪几维（进决策快照的 reason）。
	MissingKeyDims []string
	CashStale      bool
	// §MANUAL-BOOK-FALLBACK（11-06）：本轮账户维度读数来自柜台还是 owner 手动维护的实盘。
	// 只作展示/排障标注，不参与任何硬闸；空值＝今天的柜台口径，前端按"字段存在才显示"兼容。
	Source string
	AsOf   string
	// PendingNote §P1-1（2026-10-30）在途买单占用的一句话摘要（空=无在途）。
	// 事故当天「受限项=target」看不出是谁占的，这条把代码/数量/状态点出来。
	PendingNote string
	// PatternNote §PATTERN-TPOOL §1.2⑥ 读数：形态战法这一笔吃到多少 T 池。
	// 空＝不是形态战法（类目未命中）；`pattern_pool=off`＝是形态战法但开关没开
	// （让"功能等于没接"在决策快照上直接可见，不只靠启动清单那一行）。
	PatternNote string
	// §SECTOR-FACTOR P2 只读标量（从 dynBudgetCtx 原样搬入，供 reason 拼装）。
	// English: P2 read-only sector-factor scalars copied from dynBudgetCtx for the reason text.
	SectorState   string
	SectorFactor  float64
	SectorObserve bool
	KellyFactor   float64
}

// dynamicBuyQty 算一笔买入的最终股数，并把每一项乘子的读数一并带出。
//
// 返回值第二项是"读数"而不是错误：缺关键读数时本函数仍返回股数（按保守口径），
// 由调用方决定是下单还是弃权——把"算不出"与"算出 0"混在一个 int 里，
// 事后审计就分不清"没买是因为判据缺"还是"没买是因为算出来就是 0"。
// 所有乘子（凯利/板块/方向/预算）的入参来自 ctx，本函数不再自己取数：取数在锁外做完，
// 这里只做纯计算，保证同一份 ctx 重算两次结果一致（撮合与审计用同一把尺）。
func (e *Engine) dynamicBuyQty(sig combat_agent.Signal, price, buyScale float64, sizingCfg config.SizingConfig, ctrl *trading.Controller, ctx dynBudgetCtx) (int, *dynBuyReadout) {
	out := &dynBuyReadout{At: time.Now(), MissingKeyInput: ctx.MissingKeyInput, MissingKeyDims: ctx.MissingKeyDims}
	// §SECTOR-FACTOR P2：把只读标量从 ctx 搬入本笔读数（供 persistDynBuyDecision 拼 reason）。
	// English: copy the P2 sector scalars from ctx for the persisted decision reason.
	out.SectorState, out.SectorFactor, out.SectorObserve, out.KellyFactor =
		ctx.SectorState, ctx.SectorFactor, ctx.SectorObserve, ctx.KellyFactor
	e.mu.RLock()
	st := e.realStore
	uid := e.userID
	mkt := e.marketAPI
	e.mu.RUnlock()
	if uid == "" {
		uid = e.liveOwner()
	}
	if st == nil || uid == "" || mkt == nil {
		log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：账本/账号/行情未就绪", sig.Code)
		out.SkipReason = "账本/账号/行情未就绪"
		return 0, out
	}
	// §MANUAL-BOOK-UNIFY（11-06 裁决 1）：账户维度读数统一走这一个 resolver，两维各自选源。
	// 柜台在报数 ⇒ 逐字今天的柜台口径；柜台不报数且 owner 维护了当日手动账 ⇒ 用那份（内存选择，绝不写回 real_*）。
	acctBook := e.accountBookFor(uid)
	out.Source = acctBook.Source
	out.AsOf = acctBook.AsOf
	// 基数优先用 total_asset；资金维来自手动账时不许拿柜台账本合计去补，
	// 否则两本账会混成一份看似精确的基数。
	total := 0.0
	if acctBook.Account.TotalAsset > 0 {
		total = acctBook.Account.TotalAsset
	} else if acctBook.CashSource != accountSourceManual {
		if v := e.totalAssetsFor(uid); v > 0 {
			total = v
		}
	}
	out.Total = total
	if total <= 0 {
		log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：总资产不可得", sig.Code)
		opslog.DayOnce("dynbudget-equity:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-SIZE-v3 总资产不可得，跳过 %s(%s)", sig.Code, sig.Name)
		})
		out.SkipReason = "总资产不可得"
		return 0, out
	}
	// 手动资金维（owner 裁决 1）：它现在**就是**本轮的可用资金口径，参与买入判定不再是越界行为；
	// 但 CashStale 仍保持 true、读数面仍带 source/asof——"用得上"不等于"和柜台读数一样可信"，
	// 这两件事在屏上必须分开，否则下一次没人维护手动账时没人看得出来。
	var cash float64
	if acctBook.CashSource == accountSourceManual {
		cash = acctBook.Account.AvailableCash
		out.Cash = cash
		out.CashStale = true
		log.Printf("[qmt] %s §MANUAL-BOOK 动态预算使用手动实盘资金 %.0f（source=manual asof=%s，非柜台读数）",
			sig.Code, out.Cash, acctBook.CashAsOf)
	} else {
		var fresh bool
		cash, fresh = ctrl.AvailableCash()
		out.Cash = cash
		out.CashStale = !fresh
		if !fresh {
			log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：可用资金口径不可得（且未维护手动实盘）", sig.Code)
			opslog.DayOnce("dynbudget-cash:"+sig.Code, func() {
				opslog.Logf("quant", "§DYN-SIZE-v3 可用资金不可得，跳过 %s(%s)", sig.Code, sig.Name)
			})
			out.CashStale = true
			out.SkipReason = "可用资金口径不可得"
			return 0, out
		}
	}

	// 行业/单票额度分母=总资产；上限默认 35%，账号配置为正数时以配置为准。
	qcfg := ctrl.Config()
	indCap := clampCapPct(qcfg.RiskGate.SectorValuePct)
	stockCap := clampCapPct(qcfg.RiskGate.SingleStockValuePct)

	// 聚合当前市值：持仓 + 在途买单（已报全额/部成未成交余量）。
	// §DYN-SIZE v4 新增两条纪律（方案 §1.5）：
	// ① **fail-closed**：持仓读不到、或有持仓定价不了 → 本轮直接不开仓。旧实现 `err == nil`
	//    静默跳过等于把"读不到"当成"没有仓位"，目标剩余空间被高估——这正是"半仓之上一笔打满"
	//    的另一半根因（前一半天目标是把 Scale 当预算倍数）。
	// ② T 腿**不计入战略当前仓位**（CurStrat），但**全额计入行业/单票额度市值**：
	//    前者防止一笔日内低吸吃掉战略剩余空间，后者防止 T 腿变成"更便宜的资金来源"（§8.4.6）。
	stockVal := map[string]float64{} // 集中度口径的当前市值（含 T 腿，一行都不许少）
	indVal := map[string]float64{}
	// posByCode / posPrices 是喂给 fundsTargetCurRoom 的两份输入（§W-06 算式合一）：
	// 持仓按纯码索引，价格只放"能定出价"的（缺价的持仓让 curUnknown fail-closed，不进这里）。
	posByCode := map[string]store.RealPosition{}
	var frozenCash float64 // 冻结回购款（反 T 专款）
	curUnknown := false    // 有仓位读不到定价 → 本轮 fail-closed
	e.mu.RLock()
	industryFn := e.industryFn
	e.mu.RUnlock()
	industryOf := func(code string) string {
		if industryFn != nil {
			return strings.TrimSpace(industryFn(code))
		}
		if mkt == nil {
			return ""
		}
		return strings.TrimSpace(mkt.GetStockIndustry(pureTsCode(code)))
	}
	// 持仓同样吃 resolver：桥断时用 owner 维护的手动实盘行，且只读、
	// 不回填 real_positions。读不到这个事实必须保留（原 fail-closed 分支）。
	poses := acctBook.Positions
	if acctBook.PositionsErr != nil {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：持仓读取失败（fail-closed，不把读不到当成空仓）：%v", sig.Code, acctBook.PositionsErr)
		opslog.DayOnce("dyntarget-posread:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 持仓读取失败跳过 %s 原因=%v", sig.Code, acctBook.PositionsErr)
		})
		out.SkipReason = "持仓读取失败（fail-closed）"
		return 0, out
	}
	posPrices := map[string]float64{} // 供 T 腿按同一轮行情折市值（与底仓同源，不另取快照）
	for _, p := range poses {
		if p.Qty <= 0 {
			continue
		}
		px := p.CurPrice
		if px <= 0 {
			px = p.CostPrice
		}
		if px <= 0 {
			// 定价不可得的持仓**计入未知**而不是跳过：跳过会让 CurStrat 偏低、Room 偏高，
			// 方向是"更敢买"，正是本批要关掉的那类缺陷。
			curUnknown = true
			continue
		}
		code := pureTsCode(p.TsCode)
		v := px * float64(p.Qty)
		stockVal[code] += v
		posPrices[code] = px
		posByCode[code] = p
		// §W-06 算式合一：Σ底仓这一项**不再就地累加**，交给 fundsTargetCurRoom 统一算。
		// 以前这里手写 stratVal += v、下面手写 curStrat = stratVal − tBuyVal + tSellVal，
		// 与资金卡那套各算一遍，漂移了也没有任何报警（本次修的就是这个）。
		// English: the held-position term now feeds fundsTargetCurRoom instead of a local copy.
		if ind := industryOf(code); ind != "" {
			indVal[ind] += v
		}
	}
	pend, err := st.PendingBuys(uid, data.TradingDayDate(cntime.Now()))
	if err != nil {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：在途买单读取失败（连续信号会穿透目标）：%v", sig.Code, err)
		opslog.DayOnce("dyntarget-pendread:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 在途买单读取失败跳过 %s 原因=%v", sig.Code, err)
		})
		out.SkipReason = "在途买单读取失败"
		return 0, out
	}
	for _, pb := range pend {
		code := pureTsCode(pb.Code)
		v := pb.Price * float64(pb.Remain)
		stockVal[code] += v // 集中度口径：T 腿同样占用行业/单票额度，不放行
		if ind := industryOf(code); ind != "" {
			indVal[ind] += v
		}
		if pb.IntradayT {
			// §W-06-R1（owner 2026-10-29 21:53 裁决）：**在途**正 T 买腿不占战略空间。
			// 这里以前写 `tBuyVal += v`，但 stratVal 在这行之前就 continue 了、从没加过这笔，
			// 随后 `curStrat = stratVal − tBuyVal` 等于把它扣了第二次 ⇒ room 偏小（多扣）。
			// 裁决 R1 是"中性"，不是"负贡献"。删掉这行，只留 continue。
			// 已成交的 T 买腿在下面按 book.BuyLegValue 扣一次（那是 R2，别跟着一起删）。
			// English: an in-flight T buy leg was never added to stratVal, so subtracting it here
			// double-counted it; R1 removes the subtraction only.
			continue
		}
	}
	// 已成交的 T 腿从回转账本取：买腿要减、卖腿（欠着买回）要加回，冻结款要留出。
	// §W-06：book 原样交给 fundsTargetCurRoom，不再在这里拆成 tBuyVal/tSellVal 两个局部量。
	book := e.tLiveFor(uid).bookValue(posPrices)
	frozenCash += book.FrozenCash
	// §B0 实盘持仓数上限（owner 2026-10-27 定 6）：只拦**新票**，已持仓票的加仓不受限
	// （否则"持仓满就永不补仓"）。计数口径＝有持仓的代码 ∪ 在途买单的代码——两本账都在上面，
	// 不再新增一次查询；T 腿持有同一代码时也算一个持仓（它确实是仓）。
	// 0=不设限（旧行为），负数同 0。判据只看"这一单会不会新开一只票"。
	if maxPos := ctrl.Config().MaxPositions; maxPos > 0 {
		held := map[string]bool{}
		for code, v := range stockVal {
			if v > 0 {
				held[code] = true
			}
		}
		if code := pureTsCode(sig.Code); !held[code] && len(held) >= maxPos {
			log.Printf("[qmt] %s(%s) §B0 持仓数已达上限 %d（当前 %d 只），不新开仓", sig.Code, sig.Name, maxPos, len(held))
			opslog.DayOnce("maxpos:"+sig.Code, func() {
				opslog.Logf("quant", "§B0 持仓数上限 %s(%s) 上限=%d 当前=%d 总资产=%.0f 策略=%s/%s",
					sig.Code, sig.Name, maxPos, len(held), total, sig.StrategyID, sig.Strategy)
			})
			out.SkipReason = fmt.Sprintf("持仓数已达上限 %d（当前 %d 只）", maxPos, len(held))
			return 0, out
		}
	}
	if curUnknown {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：有持仓无法定价（fail-closed）总资产=%.0f", sig.Code, total)
		opslog.DayOnce("dyntarget-posprice:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 持仓缺价跳过 %s 总资产=%.0f", sig.Code, total)
		})
		out.SkipReason = "有持仓无法定价（fail-closed）"
		return 0, out
	}

	targetInd := industryOf(sig.Code)

	// ── §T-COST B3 相关性簇（2026-10-27）──────────────────────────────────────────
	// 单票 35% / 行业 35% 管不住"不同行业、走势却几乎一样"的三四只票（同一轮主题的
	// 龙头/跟风/补涨）。簇帽把"同一注赌注"的合计敞口钉在 ClusterCapPct（默认 40%）。
	// 值口径与上面两道帽**完全同源**（stockVal 已含在途与 T 腿），所以四道帽之间不会
	// 出现"这个算 T 腿、那个不算"的口径分裂。
	// 取小不叠乘：ordbudget 里簇额度与其它三道帽是 min 关系，不是乘积（见那里的注释）。
	// English: §T-COST B3 cluster cap — same value basis as the industry/stock caps, min()'d
	// with them in ordbudget (never multiplied).
	clusterCap := sizingCfg.ClusterCapPctOf()
	clusterRead := clusterGateRead{Reason: "cluster_cap_pct=0（关闭）"}
	if clusterCap > 0 {
		clusterRead = e.clusterGateFor(sig.Code, stockVal, industryOf, clusterCap, sizingCfg.ClusterRhoOf())
	}

	// ── §DYN-SIZE v4：目标仓位层（方案 §1.4）────────────────────────────────────────
	// 把"市场组决定目标总仓位、个股组决定这一笔大小"分开算，是本批的核心修复：
	// 旧模型里 Scale 既当预算倍数又混着个股因子，中性 1.0 时一笔可吃掉半个账户。
	// 逐信号重算 Regime（纯函数 + 3s 缓存读数）：目标只作上限不作下限，读数漂移方向偏保守。
	// 拆分读数由定权层（Decision）带下来，执行层**不重算定权**：
	// 一是保证"目标仓位按什么算"与"这一笔按什么算"是同一份数，二是装配 Regime 会触发行情读数，
	// 每个信号一次等于在下单路径上打外网。ctx 缺省（老调用点/单测）时回落控制器给的 buyScale。
	marketScale, stockScale := ctx.MarketScale, ctx.StockScale
	if marketScale <= 0 {
		marketScale = 1.0
	}
	if stockScale <= 0 {
		stockScale = 1.0
	}
	// 单笔占比（§B0，owner 2026-10-27）：不再是固定 10%，而是按因子在 [lo,hi] 之间线性动。
	// 旧口径 = perTradePct × MS × SS（0.10×0.67≈6.7%），9.5 万账户每笔只有 6~8k，
	// 目标仓位被切成一堆碎单——这正是 owner 报的"仓位管理非常累"。
	// 新口径 eff = lo + (hi−lo)×(MS×SS)（signalctl.PerTradePct 单一实现点 + 硬夹），
	// 且**不再额外乘 MS×SS**（那会二次计权）。
	perTradeLo := sizingCfg.PerTradePositionPct
	if perTradeLo <= 0 || perTradeLo > 1 {
		perTradeLo = 0.10 // 与出厂默认同值；越界（把 10% 写成 10）按默认，不让它放大成单笔满仓
	}
	perTradeHi := sizingCfg.PerTradePositionMaxPct
	if perTradeHi <= 0 {
		perTradeHi = 0.30 // 与出厂默认同值；0/缺失一律按 30% 上限
	}
	// §FLOW-BLEND：后置金额乘子（三项资金流/放量合成，恒定 ±20%）。ctx 未注入（老调用点/单测）
	// 时 blend=1.0，PerTradePctBlend 与原 PerTradePct 逐字一致——零行为变更。
	flowBlend := ctx.FlowBlend
	if flowBlend <= 0 || math.IsNaN(flowBlend) {
		flowBlend = 1.0
	}
	perTradePct := signalctl.PerTradePctBlend(marketScale, stockScale, perTradeLo, perTradeHi, flowBlend)
	ceiling := sizingCfg.MaxTotalPositionPct
	if ceiling <= 0 || ceiling > 1 {
		ceiling = 1.0 // 天花板语义：>1 是配置手滑，钳到 1.0（总资产上限）
	}
	// ── §W-06 算式合一：目标/当前/剩余只走一个出口 ────────────────────────────────
	// 这里以前就地重算目标占比 / curStrat / targetVal / room，与 fundsTargetCurRoom
	// （资金卡那条路径）是同一算式的两份实现 ⇒ 可以各自漂移且没有任何报警。
	// 现在两条路径共用同一个函数，差异只剩**输入**（价格源、缺价策略），而这两项是刻意保留的
	// （执法 fail-closed 不买、卡片必须有读数），见 §W-06「另外两处差异」。
	// 注意：marketScale 未做 min(ceiling) —— 这一步在函数里做（math.Min 只允许一处）。
	out.PendingNote = pendingBuysNote(pend)
	// §HIGH-CHURN-FIX §13.2：龙头 / N 形 / 双凸 / 加仓豁免 ramp 钳制（只抬不压，仍吃总预算）。
	ramp := effectiveRamp(ctx.timeRamp(), ctx.Intent == "add" || isRampExemptSignal(sig))
	targetVal, curStrat, room, _ := fundsTargetCurRoomWithScales(
		total, marketScale, ceiling, ctx.targetMultiplier(), ramp, posByCode, posPrices, pend, book)
	// §PATTERN-TPOOL（2026-12-04，owner「允许形态战法占用 t 仓资金，不要新增仓位逻辑」）：
	// 形态战法可以吃 T 池（= A − max(动态, 战略, 实际战略净额)），**不新增任何仓位公式**。
	// 两个变量刻意分开：patternExempt 只判类目（决定能不能吃池），ramp 豁免还看 intent/持仓。
	// §1.2⑥ 读数：reason 追加 pattern_pool=<本笔加池金额>；开关没开时记 pattern_pool=off。
	// 池的 S 项必须用**账户级分时释放** ctx.timeRamp()（未豁免）：T 腿（intraday_t_live 的
	// SideTimeRamp）与载体（side_time_ramp_raw）都用这一份。传上面已抬成 1.0 的 ramp 会让
	// 同一账户同一时刻算出两个池（熊市卖腿>买腿时差 0.65D），云端与盒子各买各的。
	if patternExempt := isRampExemptSignal(sig); patternExempt {
		if sizingCfg.TPoolIdentityEnabledOf() {
			roomBefore := room
			room += patternPoolRoom(total, marketScale, ctx.targetMultiplier(), ceiling, ctx.timeRamp(), book, curStrat)
			// 安全夹：形态战法可以涨破动态目标，但持仓市值不可能超过总资产。
			// room 的基座是 target=D×ramp、pool 的基座是 A−max(D,S,strat)，两者不同源，
			// 所以 room+pool ≤ A−strat 并不恒成立（ramp=1.15 的牛市经常超出）——这一夹是真闸。
			if cap := total - curStrat; room > cap {
				room = cap
			}
			if room < 0 {
				room = 0
			}
			// 读数取**夹后**的实际增量：夹前差值会把"本该被夹掉的额度"报成已生效，
			// 而现场要看的是"这一笔最终多拿了多少"。
			out.PatternNote = fmt.Sprintf("pattern_pool=%.0f", room-roomBefore)
		} else {
			// 开关关着＝本批功能等于没接（T 腿看不见池的消耗，会双计）。决策快照如实记，
			// 不静默跳过：owner 打开前就能在「今日动态仓位」看到这一笔没有吃到池。
			out.PatternNote = "pattern_pool=off"
		}
	}
	// §P0-5（2026-10-30）：扣掉"已定量、还没落库"的同轮预占。
	// 不加这一句，同一轮的多笔信号会各自按同一份余额定量，合计穿透目标仓位
	// （当天实测：三笔 52,497 对剩余 40,915，最终超目标 11,616）。
	if reserved := e.reservedBuyAmount(uid); reserved > 0 {
		room -= reserved
		if room < 0 {
			room = 0
		}
		log.Printf("[qmt] %s(%s) §P0-5 预算预占 已占=%.0f 剩余=%.0f", sig.Code, sig.Name, reserved, room)
	}
	// 日志用的"目标占比"直接由 target 反推，不再自己写一遍 min(MS, ceiling)——
	// 那正是本批要消灭的第二份实现（门禁 #11 钉住本文件里不许再出现那几个局部量名——
	// 注释里也不能写，否则 grep 锁会被注释命中，看起来像"还在算"）。
	targetPct := 0.0
	if total > 0 {
		targetPct = targetVal / total
	}
	out.MarketScale, out.StockScale = marketScale, stockScale
	out.PerTradePct = perTradePct
	out.Target, out.CurStrat, out.Room = targetVal, curStrat, room
	// 缩放：影子/未开启时中性 1.0；否则用 MarketScale×StockScale（定权未跑时回落控制器给的 buyScale）。
	scale := 1.0
	if sizingCfg.EnabledOn() && !sizingCfg.ShadowOn() {
		if ctx.hasSplit() {
			scale = marketScale * stockScale
		} else if buyScale > 0 {
			scale = buyScale
		}
	}
	// 影子期**只留痕不收紧**：这里算出"会按多少目标执行"并打日志，但不把 TargetRoom 交给预算层。
	// （owner 的 §1.5 是"影子期按 50% 读数"，不是"影子期改变真实下单"；把观察期当执法会误伤回滚路径。）
	targetRoomSet := sizingCfg.EnabledOn() && !sizingCfg.ShadowOn()
	shadowRatio := shadowTargetRatio
	antiCash := cash - frozenCash // 反 T 冻结回购款是专款，战略买入不得动用（§8.3 纪律 3）
	if antiCash < 0 {
		antiCash = 0
	}
	res := ordbudget.Compute(ordbudget.Inputs{
		Base:      total,
		CapEquity: total,
		// §B0：perTradePct 已是"eff"（含 lo/hi 夹取），这里**不许**再乘 MS×SS（二次计权）。
		Scale:             perTradePct,
		Price:             price,
		Cash:              antiCash,
		Lot:               ordbudget.DefaultLot,
		IndustryCapPct:    indCap,
		SingleStockCapPct: stockCap,
		IndustryValue:     indVal[targetInd],
		StockValue:        stockVal[pureTsCode(sig.Code)],
		IndustryKnown:     targetInd != "",
		FeeBufferPct:      0.6,
		TargetRoom:        room,
		TargetRoomSet:     targetRoomSet,
		// §T-COST B3：簇额度（与上面三道帽取小）。ClusterSet 单列是因为"簇值恰为 0"
		// 是有效读数（这簇还没有别的仓位），不能与"未启用"混为一谈。
		ClusterCapPct: clusterCap,
		ClusterValue:  clusterRead.Value,
		ClusterSet:    clusterRead.Applied,
	})
	// §DYN-TARGET 留痕：目标/当前/剩余/拆分缩放一次打全，事后能否解释"为什么只买了这些"全靠这行。
	// 正T买腿/反T卖腿直接取 book 的两个分量（不再有 tBuyVal/tSellVal 两个局部量）。
	log.Printf("[qmt] %s(%s) §DYN-TARGET 总资产=%.0f MS=%.3f SS=%.3f 缩放=%.3f 目标=%.0f(占比%.3f 天花板%.2f) 战略当前=%.0f 正T买腿=%.0f 反T卖腿=%.0f 剩余=%.0f 单笔基准=%.2f 影子目标占比=%.2f 缺失关键输入=%v%s",
		sig.Code, sig.Name, total, marketScale, stockScale, scale, targetVal, targetPct, ceiling,
		curStrat, book.BuyLegValue, book.SellLegValue, room, perTradePct, shadowRatio, ctx.MissingKeyInput,
		// §INDEX-BLIND：缺失时把维度一并打出来（只有 true/false 的那些年，
		// "该去查状态机、情绪还是指数"全靠对时间线，而这行本来就是解释金额用的主留痕）。
		paper.MissingDimsSuffix(ctx.MissingKeyDims))
	// §B0：单笔占比的区间与生效值单独一行（区间写错时这里一眼能看出来）。
	log.Printf("[qmt] %s(%s) §B0 单笔占比 lo=%.3f hi=%.3f eff=%.3f（MS=%.3f SS=%.3f，金额≈%.0f）",
		sig.Code, sig.Name, perTradeLo, perTradeHi, perTradePct, marketScale, stockScale, total*perTradePct)
	if !targetRoomSet && sizingCfg.ShadowOn() {
		log.Printf("[qmt] %s(%s) §DYN-TARGET 影子期读数：目标=%.0f 剩余=%.0f（不收紧，仅留痕）", sig.Code, sig.Name, targetVal, room)
	}
	out.IndustryRoom, out.StockRoom, out.ClusterRoom = res.IndustryRoom, res.StockRoom, res.ClusterRoom
	out.CappedBy, out.SkipReason = res.CappedBy, res.SkipReason
	if res.SkipReason != "" {
		log.Printf("[qmt] %s(%s) §DYN-SIZE-v3 跳过：%s（总资产=%.0f 缩放=%.3f 行业=%q 行业额度=%.0f 单票额度=%.0f 现金=%.0f 簇额度=%.0f 簇已用=%.0f）",
			sig.Code, sig.Name, res.SkipReason, total, scale, targetInd, res.IndustryRoom, res.StockRoom, cash,
			res.ClusterRoom, clusterRead.Value)
		opslog.DayOnce("dynbudget-skip:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-SIZE-v3 跳过 %s(%s) 原因=%s 总资产=%.0f 缩放=%.3f 行业=%s 行业额度=%.0f 单票额度=%.0f 现金=%.0f 簇额度=%.0f 簇已用=%.0f 策略=%s/%s",
				sig.Code, sig.Name, res.SkipReason, total, scale, targetInd, res.IndustryRoom, res.StockRoom, cash,
				res.ClusterRoom, clusterRead.Value, sig.StrategyID, sig.Strategy)
		})
		out.Qty, out.Notional = 0, 0
		return 0, out
	}
	log.Printf("[qmt] %s(%s) §DYN-SIZE-v3 预算 qty=%d 金额=%.0f（总资产=%.0f 缩放=%.3f 约束=%s 行业=%q 行业额度=%.0f 单票额度=%.0f）",
		sig.Code, sig.Name, res.Qty, res.Notional, total, scale, res.CappedBy, targetInd, res.IndustryRoom, res.StockRoom)
	// §T-COST B3 簇帽留痕：只在"真参与了预算"时打一行，把簇 id / 成员 / 已用值 / 剩余额度一次写全。
	// 事后要回答"这单为什么被拦"必须能只看这一行（簇帽的判据是别的票，不是这只票本身）。
	if clusterRead.Applied {
		log.Printf("[qmt] %s(%s) §T-CLUSTER 簇=%s 成员=%s 簇已用=%.0f 簇额度=%.0f 上限=%.0f%% 缺读数对=%d 约束=%s",
			sig.Code, sig.Name, clusterRead.ClusterID, strings.Join(clusterRead.Members, ","),
			clusterRead.Value, res.ClusterRoom, clusterCap, clusterRead.Unknown, res.CappedBy)
	}
	opslog.DayOnce("dynbudget:"+sig.Code, func() {
		opslog.Logf("quant", "§DYN-SIZE-v3 预算 %s(%s) qty=%d 金额=%.0f 总资产=%.0f 缩放=%.3f 约束=%s 行业=%s 行业额度=%.0f 单票额度=%.0f 策略=%s/%s",
			sig.Code, sig.Name, res.Qty, res.Notional, total, scale, res.CappedBy, targetInd, res.IndustryRoom, res.StockRoom, sig.StrategyID, sig.Strategy)
	})
	out.Qty, out.Notional = res.Qty, res.Notional
	return res.Qty, out
}

// persistDynBuyDecision §DECISION-TODAY（2026-10-28）把一次动态预算计算落成当日快照。
//
// 粒度：同账号、同日、同代码、同战法一天一行（last-write）——用户要回答的是
// "今天这只票按什么算的/为什么没买"，而不是每次扫描的时间序列。
// 落库失败只告警不阻断下单：观测面不能反过来拦资金路径。
// 保留期：启动不清理，日切时按 45 天自然日清一次（30 个交易日量级）。
func (e *Engine) persistDynBuyDecision(sig combat_agent.Signal, d *dynBuyReadout) {
	if d == nil {
		return
	}
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil {
		return
	}
	// §W-03：按**逐成员**落行，不是只写 e.userID 一个。
	// 引擎是按配置指纹在 coreUsers 多账号间共享的（registry.go），只写单值 ⇒
	// 共享引擎下除主账号外所有成员打开「今日动态仓位」恒空，而前端本来就按 user_id 过滤，
	// 多写的行不会串号。空 uid 跳过（旧装配的空账号不落行）。
	uids := e.memberIDs()
	day := data.TradingDayDate(d.At)
	stage := "evaluated"
	if d.Qty <= 0 {
		stage = "skipped"
	}
	reason := d.SkipReason
	if reason == "" && d.CappedBy != "" {
		reason = "受限于 " + d.CappedBy
	}
	// §INDEX-BLIND（2026-11-02）：盲区态下「受限项/原因」必须点名缺的是哪一维。
	// 为什么不加表列：signal_decisions 加列会牵动 schemaVersion（那是 W-05 的领地，
	// store/schema_version_bump_test.go 有 !=2 即 Fatal 的断言锁），而这一列今天已有承载位。
	// 现网教训：11-02 全天 545/859 行都写着同一句"已达动态目标仓位"，
	// 看不出那 84 行其实是"因为看不见大盘而被封顶"——原因与结论混在同一句话里才是可解释的账。
	if d.MissingKeyInput {
		if reason != "" {
			reason += "；"
		}
		reason += paper.BlindReasonMarker + paper.MissingDimsSuffix(d.MissingKeyDims)
	}
	// §P1-1：被目标仓位拦住、或被其它原因跳过时，把在途买单占用一并写进「原因」——
	// 这样信号表的「受限项/原因」不再只有一个 target，而是能点到具体代码与状态。
	if d.PendingNote != "" && (stage == "skipped" || d.CappedBy == "target") {
		if reason != "" {
			reason += "；"
		}
		reason += "在途买单占用：" + d.PendingNote
	}
	// §PATTERN-TPOOL §1.2⑥：形态战法的池读数进同一列（pattern_pool=<金额> / pattern_pool=off）。
	// 与上面两段同一姿势：只增不覆盖，且只在类目命中时出现——非形态信号逐字节不变。
	if d.PatternNote != "" {
		if reason != "" {
			reason += "；"
		}
		reason += d.PatternNote
	}
	// §SECTOR-FACTOR P2：板块因子读数进同一列（observe 期）+ kelly 供相关性分析。
	// 两段都不进 ⇒ P1 字节不变（enabled=false && observe=false 时 SectorState 空、SectorObserve false）。
	// observe 分支**弃权也显式记**（"非弃权率"要靠它数得出来）；real 分支仅在真有 state 时出现。
	// English: append the P2 sector segment; observe always records (even abstention), real only with state.
	if d.SectorObserve {
		seg := "｜板块(观察)=弃权"
		if d.SectorState != "" {
			seg = "｜板块(观察)=" + d.SectorState + "×" + fmt.Sprintf("%.2f", d.SectorFactor)
		}
		reason += seg + "|kelly×" + fmt.Sprintf("%.2f", d.KellyFactor)
	} else if d.SectorState != "" {
		reason += "｜板块=" + d.SectorState + "×" + fmt.Sprintf("%.2f", d.SectorFactor)
	}
	// 落库失败只告警不阻断下单（既有纪律，保留）。逐成员写：每个 uid 一次，
	// 失败只影响那一个账号，不让别人的快照跟着丢。
	for _, uid := range uids {
		if uid == "" {
			continue
		}
		if err := st.UpsertSignalDecision(store.SignalDecision{
			UserID: uid, Day: day, Channel: "live",
			Code: pureTsCode(sig.Code), Strategy: signalctl.StrategyKeyOf(sig),
			At: d.At.Format(time.RFC3339), Stage: stage,
			MarketScale: d.MarketScale, StockScale: d.StockScale, PerTradePct: d.PerTradePct,
			Total: d.Total, Cash: d.Cash, Target: d.Target, CurStrat: d.CurStrat, Room: d.Room,
			IndustryRoom: d.IndustryRoom, StockRoom: d.StockRoom, ClusterRoom: d.ClusterRoom,
			CappedBy: d.CappedBy, Qty: d.Qty, Notional: d.Notional,
			MissingKeyInput: d.MissingKeyInput, CashStale: d.CashStale, Reason: reason,
			PendingNote: d.PendingNote,
		}); err != nil {
			log.Printf("[qmt] %s §DECISION-TODAY 决策快照落库失败（不阻断下单）uid=%s：%v", sig.Code, uid, err)
		}
	}
	// §W-03：清理的 key **保持按天**（不补 uid）。PruneSignalDecisions 是按 cutoff 全局剪的，
	// 逐账号各清一次只是重复劳动；上面改成逐成员写之后，这里若也按 uid 反而会在日志里
	// 造出"清理了 N 次"的假象。写快照逐成员、清理按天，两者的去重粒度本就不同。
	opslog.DayOnce("sd-prune:"+day, func() {
		if cutoff, err := time.Parse("20060102", day); err == nil {
			if _, perr := st.PruneSignalDecisions(cutoff.AddDate(0, 0, -45).Format("20060102")); perr != nil {
				log.Printf("[qmt] §DECISION-TODAY 保留期清理失败（下次日切再试）：%v", perr)
			}
			// §SIGNAL-WATCH（2026-12-16）：活性表同 45 天保留期，挂在同一个日切钩子（不新开定时器）。
			if _, perr := st.PruneSignalLive(cutoff.AddDate(0, 0, -45).Format("20060102")); perr != nil {
				log.Printf("[qmt] §SIGNAL-WATCH 活性表保留期清理失败（下次日切再试）：%v", perr)
			}
		}
	})
}

// executionFlowBlend 只负责标定权重归属：生产定权链已把风格权重合成进 FlowBlend，
// legacy 未注入分支才补乘一次，避免同一笔金额在两层重复计权。
func executionFlowBlend(ctx dynBudgetCtx, styleWeight float64) float64 {
	if ctx.hasSplit() {
		return ctx.FlowBlend
	}
	return signalctl.CombineSideWeight(ctx.FlowBlend, styleWeight)
}

// autoPlaceScaled §DYN-SIZE 执行层入口（带动态仓位缩放）。
//
// buyScale：信号控制器给出的缩放系数（0=未定权，按基准金额；1.0=中性）。
// sizingOn：动态定权总开关是否开启——用于让内联 Yellow 缩放让位（防同一风险双乘）。
// English: §DYN-SIZE execution entry with the controller's buy scale (0 = not sized; 1.0 = neutral)
// and the master switch, so the legacy inline Yellow scaling can yield to it (no double penalty).
func (e *Engine) autoPlaceScaled(sig combat_agent.Signal, live map[string]*data.StockInfo, buyScale float64, sizingOn bool, ctx dynBudgetCtx, budgetCfg ...config.SizingConfig) {
	e.mu.RLock()
	ctrl := e.qmtCtrl
	e.mu.RUnlock()
	if ctrl == nil || !ctrl.Enabled() || ctrl.Mode() != "auto" {
		// §DIAG-0921 静默门插桩（2026-09-01 实录：fac_1 buy 信号进主循环却全程零下单/零日志，
		// 无法定位是哪个静默门吞掉的）：每个静默跳过点打一条 DayOnce 节流日志（每码每天一次），
		// 不刷屏但让"信号为何没下单"一眼可见。
		reason := "ctrl-nil"
		if ctrl != nil {
			if !ctrl.Enabled() {
				reason = "qmt-disabled"
			} else if ctrl.Mode() != "auto" {
				reason = "mode-" + ctrl.Mode()
			}
		}
		log.Printf("[qmt-gate] %s(%s) %s/%s 自动下单跳过: %s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, reason)
		opslog.DayOnce("auto-gate:"+reason+":"+sig.Code, func() {
			opslog.Logf("quant", "auto下单跳过 %s(%s) 策略=%s/%s 原因=%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, reason)
		})
		return
	}
	// §SIDE-POLICY：资金发送前的最后一道买入准入。持仓只认本票 Qty>0，在途买单不算 held；
	// 硬闸证据不可得时明确拒绝，不用虚假的“当日无止盈”兜底放行。
	uid := e.budgetUID()
	// §HIGH-CHURN-FIX §13.2：intent 提升到 sidePolicy 块之外——ramp 豁免（dynamicBuyQty /
	// sendRoomGuard）也要用它，且 sidePolicy 关闭时加仓同样应豁免 ramp。
	heldQty, heldKnown := e.liveSideHeldQty(uid, sig.Code)
	intent := "new"
	if heldQty > 0 {
		intent = "add"
	}
	// ctx 是值参数：这里赋值只影响本函数（dispatch_live.go 的构造点不用改）。
	ctx.Intent = intent
	if e.sidePolicyEnabled() {
		if ok, reason := e.admitSideBuy(uid, sig, intent, heldQty, heldKnown, sideAdmissionClock(), "live", false); !ok {
			log.Printf("[qmt-gate] %s(%s) 自动买入跳过: %s", sig.Code, sig.Name, reason)
			opslog.DayOnce("side-policy:"+reason+":"+sig.Code, func() {
				opslog.Logf("quant", "侧策略自动买入跳过 %s(%s) 原因=%s", sig.Code, sig.Name, reason)
			})
			return
		}
		sig.SideWeight = e.sideStyleWeight(sig, sideAdmissionClock())
	} else {
		sig.SideWeight = 0 // disabled 不允许外部瞬态旧值继续影响金额
	}
	// 定权分支的 Decision.FlowBlend 已含风格权重，执行层不得再乘一次；
	// 只有未注入拆分读数的 legacy 分支才在这里补齐一次合成。
	ctx.FlowBlend = executionFlowBlend(ctx, sig.SideWeight)
	// §EXT-BRAIN-1104 外脑模式买入闸（11-05 券商断 QMT 内置策略的文件/网络之后的安全垫）。
	// 口径：档 2（读不到柜台）/档 3（通道断）/档 4（显式影子态）时**只停开新仓**，
	// 卖出腿（止损/止盈/清仓）原样走既有熔断链——再叠一层只会挡住本来该出的货。
	// 为什么放在这里而不是 dispatchLive：autoPlaceScaled 是实盘买入的唯一执行入口
	// （主循环/5s 轮/测试都从这里走），判据单点；散在两处就会两套账。
	// English: external-brain gate — tiers 2/3/4 stop new live buys only; exits keep their path.
	// §TRADE-LIST-20261112（owner：交易信号 tab 应取「持仓余额 + 量化计算结果」给推荐）：
	// 拦截点由「算预算之前」下移到「动态预算算完 + 决策快照落库之后」。原实现在这里直接
	// return，通道一断就既不跑 dynamicBuyQty、也不写 signal_decisions，于是
	// /api/signals/trades 整天恒空（11-12 现网日志刷满 external-brain-3）。
	// 现在：预算照算、live 决策行照落（stage=evaluated、qty>0、reason 点名未发单），
	// 但**绝不发单**——档 2/3/4 停开新仓的安全语义一字未改。
	var ebBlocked bool
	var ebCode int64
	var ebReason string
	if blocked, code, reason := ctrl.ExternalBrainBlocksAutoBuy(); blocked {
		ebBlocked, ebCode, ebReason = true, code, reason
	}
	cfg := ctrl.Config()
	// §DYN-SIZE-v3：动态预算模式——动态仓位是唯一预算决策者，旧的固定金额/战法金额/每日闸/
	// ATR 风险预算/最低成交额闸全部让位。无配置入参（旧测试/autoPlace）保持 legacy 路径。
	// English: v3 dynamic budget mode makes dynamic sizing the sole authority; the legacy amount,
	// strategy allocation, daily, ATR and min-notional gates all yield. Calls without the config
	// (old tests / autoPlace) stay on the legacy path.
	var sizingCfg config.SizingConfig
	dynamicBudget := false
	if len(budgetCfg) > 0 {
		sizingCfg = budgetCfg[0]
		dynamicBudget = sizingCfg.DynamicBudgetOn()
	}
	// §SIGNAL_CONTROLLER 20260917：此处原内联白名单（含 §20260917 热修键统一）已删除——
	// 战法准入统一由信号控制器 live 通道裁定（dispatchLive 唯一喂入），执行层不再比对名单，
	// 双写漂移（autoPlace 一份、risk.Gate 一份）就此终结。
	price := sig.Price
	var si *data.StockInfo
	if q := live[sig.Code]; q != nil && q.Price > 0 {
		si = q
		price = q.Price
	}
	if price <= 0 {
		// §DIAG-0921 价格无效静默跳过节流日志（触发价缺失且无实时行情时的无声丢弃点）
		log.Printf("[qmt-gate] %s(%s) %s/%s 价格无效跳过: price=%.2f", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, price)
		opslog.DayOnce("auto-price:"+sig.Code, func() {
			opslog.Logf("quant", "auto价格无效跳过 %s(%s) 策略=%s/%s price=%.2f", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, price)
		})
		return
	}
	// §C2 VWAP：下单时点市场 VWAP 只从快照 Amount/Volume 采集；缺失保持 0（不伪造）。
	// 硬过滤与软回踩默认关，配置后才改变报价。
	vwap, vwapOK := data.VWAPOf(si)
	// §C2-VWAP-FAILCLOSED（2026-10-26）：快照缺 VWAP 输入（Amount/Volume）时，旧实现直接跳过
	// 硬过滤与软回踩，仍按现价/信号价下单——风险闸静默变 no-op。现在先补一次全量报价；
	// 仍拿不到且硬过滤已开（阈值>0 且非影子）就跳过本次买入并留痕；影子/仅软回踩时明确记
	// vwap_missing 后按原行为继续（不伪造 VWAP）。
	needVWAP := cfg.MaxSignalVWAPPremiumPct > 0 || cfg.EntryPullbackPct > 0
	if !vwapOK && needVWAP {
		if q := e.vwapQuoteFor(sig.Code); q != nil {
			if v, ok := data.VWAPOf(q); ok {
				vwap, vwapOK = v, true
				if si == nil {
					si = q // 供下方 CurrentPrice/PrevClose 使用
				}
			}
		}
	}
	if !vwapOK {
		hardOn := cfg.MaxSignalVWAPPremiumPct > 0 && !cfg.VWAPPremiumShadowOn()
		if hardOn {
			log.Printf("[qmt] %s(%s) §C2 VWAP 缺失（Amount/Volume 不可得），硬过滤 %.2f%% 已开 → 跳过本次买入",
				sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct)
			opslog.DayOnce("vwap-missing:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP缺失跳过 %s(%s) 阈值=%.2f%% shadow=false 策略=%s/%s（不按无 VWAP 的价格下单）",
					sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if needVWAP {
			opslog.DayOnce("vwap-missing-shadow:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP缺失（影子/软回踩腿） %s(%s) 阈值=%.2f%% shadow=%v 策略=%s/%s：本轮不做 VWAP 过滤/回踩",
					sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct, cfg.VWAPPremiumShadowOn(), sig.StrategyID, sig.Strategy)
			})
		}
	}
	vwapSource, vwapAsOf := "", ""
	priceType := cfg.PriceType
	signalPrice := sig.Price
	if signalPrice <= 0 {
		signalPrice = price
	}
	premium := 0.0
	if vwapOK {
		vwapSource = "quote"
		vwapAsOf = cntime.Now().Format(time.RFC3339)
		// 信号价口径的溢价**只作留痕**（落库列 signal_vwap_premium_pct 的既有语义）；
		// 执法判定已下移到下面那段"委托价口径"，否则会出现"信号价合规、挂单价却高出 8%"的空闸。
		premium = (signalPrice - vwap) / vwap * 100
	}
	// ── §C2-VWAP-PRICE（2026-10-26 方案 C，owner 报的实盘第二条 bug）──────────────────
	// 事故形态：旧软回踩把委托价锚在 `VWAP×(1−entry_pullback_pct%)`，与现价的距离＝回踩幅度＋
	// 当前溢价（生产参数下最大约 8%），且硬闸用**信号价**判定，拦不住"已经涨上去了还挂回踩"——
	// 14:06–14:10 那一排「已撤」就是这么来的：单子根本不可能成交。
	// 当时的处置是把回踩整段关掉、委托价＝现价 + 1 个最小变动价位（0.01 元，保成交优先）。
	// ⚠️ 现状（2026-12-15 复核）：回踩已在下面 §B6 v2 里**重新启用**，但补齐了当时缺的三道护栏
	// （让价上限 `entry_pullback_max_gap_pct` / `data.IsContinuousTrade` 时段门 / 超时撤单），
	// 即"将来若要恢复回踩"的前提已满足。所以这里那句"`entry_pullback_pct` 保留解析但不影响报价"**已过时**，
	// 只是 `orderPrice` 的**基准值**（现价+1tick，同时充当回踩价的天花板）仍由本段算。
	// 排查"挂太低价"时看 §B6 块，不要照本段的旧结论去关开关。
	// A 股最小变动价位统一按 0.01 元；ETF/REITs 是 0.001，本系统自动买入只做个股，
	// 这里刻意不做分品种 tick 表：多一张表就多一处会写错的地方，而写错的后果是**报价低于现价**。
	const minTick = 0.01
	orderPrice := math.Round((price+minTick)*100) / 100
	if orderPrice <= 0 {
		orderPrice = price
	}
	// ── §B6 VWAP 软回踩 v2（owner 2026-10-27：默认 1%、直接生效、超时 120s）──────────────
	// 定价：target = VWAP×(1−p)；floor = 现价×(1−max_gap)；委托价 = max(target, floor)，
	// 再被"现价+1tick"封顶——回踩只往下让，绝不为成交往上追。
	// 三道护栏缺一不可（缺哪一条都会退回 2026-10-26 的形态：14:06–14:10 整批「已撤」）：
	//   ① 让价上限：VWAP 可能离现价很远，没有上限的委托价永远不可能成交；
	//   ② 时段门：只在连续竞价挂回踩，集合竞价一律现价+1tick（9:15–9:25 挂错价是那次事故的另一半）；
	//   ③ 超时撤单：到点未成交就撤，同日同票同战法不重挂（靠既有 buy 幂等键，无需新状态）。
	pullbackOn := false
	pbTarget, pbFloor := 0.0, 0.0
	pbTrace := vwapcalib.Trace{
		Base: cfg.EntryPullbackPct, PctEff: cfg.EntryPullbackPct,
		GapEff: cfg.EffectiveEntryPullbackMaxGapPct(),
		Bucket: -1, Regime: "range", Source: "disabled",
	}
	if cfg.EntryPullbackPct > 0 && vwapOK && isContinuousTrade(time.Now()) {
		now := vwapPullbackNow()
		var pct, gap float64
		pct, gap, pbTrace = e.vwapPullbackEffective(sig.Code, cfg, now)
		pbTarget = vwap * (1 - pct/100)
		if gap > 0 {
			pbFloor = price * (1 - gap/100)
		}
		want := pbTarget
		if pbFloor > want {
			want = pbFloor
		}
		want = math.Round(want*100) / 100
		if want > 0 && want < orderPrice {
			orderPrice = want
			pullbackOn = true
		}
	}
	entryTimeout := 0
	if pullbackOn {
		entryTimeout = cfg.EffectiveEntryTimeoutSec()
		log.Printf("[qmt] %s(%s) §B6 软回踩 目标=%.2f（VWAP %.3f×(1−%.2f%%)） 让价下限=%.2f（现价 %.2f） 委托=%.2f 超时=%ds pct_base=%.2f pct_eff=%.2f gap_eff=%.2f bucket=%d regime=%s source=%s samples=%d",
			sig.Code, sig.Name, pbTarget, vwap, pbTrace.PctEff, pbFloor, price, orderPrice, entryTimeout,
			pbTrace.Base, pbTrace.PctEff, pbTrace.GapEff, pbTrace.Bucket, pbTrace.Regime, pbTrace.Source, pbTrace.Samples)
		opslog.DayOnce("pullback:"+sig.Code, func() {
			opslog.Logf("quant", "§B6 软回踩 %s(%s) 目标=%.2f 下限=%.2f 委托=%.2f 现价=%.2f VWAP=%.3f pct=%.2f timeout=%ds 策略=%s/%s pct_base=%.2f pct_eff=%.2f gap_eff=%.2f bucket=%d regime=%s source=%s samples=%d",
				sig.Code, sig.Name, pbTarget, pbFloor, orderPrice, price, vwap, pbTrace.PctEff, entryTimeout, sig.StrategyID, sig.Strategy,
				pbTrace.Base, pbTrace.PctEff, pbTrace.GapEff, pbTrace.Bucket, pbTrace.Regime, pbTrace.Source, pbTrace.Samples)
		})
	}
	// 板价钳制（owner 2026-12-01）：在 §C2 偏离判定之前先把委托价钳进当日涨跌停
	// 区间，保证日志、§C2 与真实下单看到同一把尺；板价拿不到时按 fail-closed 跳过。
	if ctrl != nil && priceType == "limit" && orderPrice > 0 {
		clampReq := trading.OrderRequest{Code: withSuffix(sig.Code), Name: sig.Name,
			PriceType: priceType, Price: orderPrice}
		if si != nil {
			clampReq.CurrentPrice = si.Price
			clampReq.PrevClose = si.PrevClose
			if clampReq.PrevClose <= 0 {
				clampReq.PrevClose = si.Close
			}
		}
		adj, note, ok := ctrl.ClampToLimitPrice(&clampReq)
		if !ok {
			opslog.DayOnce("limit-price:"+sig.Code, func() {
				opslog.Logf("quant", "板价不可得拒买 %s(%s) 委托=%.2f 策略=%s/%s",
					sig.Code, sig.Name, orderPrice, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if note != "" {
			log.Printf("[qmt] %s(%s) 板价钳制 %s", sig.Code, sig.Name, note)
			opslog.DayOnce("limit-clamp:"+sig.Code, func() {
				opslog.Logf("quant", "板价钳制 %s(%s) %s 委托=%.2f 策略=%s/%s",
					sig.Code, sig.Name, note, adj, sig.StrategyID, sig.Strategy)
			})
			orderPrice = adj
		}
	}
	if vwapOK {
		// 硬闸判定价：委托价（不是信号价、不是现价）——"我实际挂出去多少钱"才是会被成交的价格。
		orderPremium := (orderPrice - vwap) / vwap * 100
		if cfg.MaxSignalVWAPPremiumPct > 0 && orderPremium > cfg.MaxSignalVWAPPremiumPct {
			shadow := cfg.VWAPPremiumShadowOn()
			log.Printf("[qmt] %s(%s) §C2 委托价高于VWAP %.2f%% > 阈值 %.2f%%（现价=%.2f 委托=%.2f VWAP=%.3f）shadow=%v → 不追高跳过",
				sig.Code, sig.Name, orderPremium, cfg.MaxSignalVWAPPremiumPct, price, orderPrice, vwap, shadow)
			opslog.DayOnce("vwap-orderpremium:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP硬闸(委托价口径) %s(%s) 现价=%.2f 委托=%.2f VWAP=%.3f 偏离=%.2f%% 阈值=%.2f%% shadow=%v 策略=%s/%s",
					sig.Code, sig.Name, price, orderPrice, vwap, orderPremium, cfg.MaxSignalVWAPPremiumPct, shadow, sig.StrategyID, sig.Strategy)
			})
			if !shadow {
				return
			}
		}
	}
	// ⚠ 只把**委托价**换成现价+1tick，`price` 保持"本轮估值现价"：
	// 股数折算、最低成交额闸、现金降档、预算留痕全都按现价口径（与模拟盘/回测同尺），
	// 若顺手把 price 一起改掉，一笔 1 万元的预算会被 10.01 元反算成 900 股（少买一整手）。
	entryPrice := orderPrice
	priceType = "limit"
	// §GAP1.5 涨停封板拒买（与模拟盘 paper.LimitUpPct 同款分板块守卫）：
	// 封板股买单现实中几乎无法排队成交，auto 模式直接报单只会买在炸板瞬间或制造虚假成交。
	// English: §GAP1.5 sealed-board buy guard (same board-aware rule as the paper book) — a buy order
	// against a sealed limit-up board is practically unfillable; skip instead of firing at the blast.
	if si := live[sig.Code]; si != nil {
		// §DRAGON-UPSTOP-FIX：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%），按真实板宽判封板；
		// 仅板宽异常（lp<=0）时防御性拒买跳过，不得用 0 比涨幅。
		lp := paper.LimitUpPct(sig.Code, sig.Name)
		if lp <= 0 {
			log.Printf("[qmt] %s(%s) 板宽参数异常拒买跳过", sig.Code, sig.Name)
			opslog.DayOnce("limitup:"+sig.Code, func() {
				opslog.Logf("quant", "板宽不可得拒买 %s(%s) 策略=%s/%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if si.ChangePct >= lp {
			log.Printf("[qmt] %s(%s) 涨停封板 %.1f%%≥%.1f%% 拒买跳过", sig.Code, sig.Name,
				si.ChangePct, lp)
			// §DAILY_OPSLOG 按天/按股去重（同一封板股每 5s 循环都会触达，全记会刷屏）
			opslog.DayOnce("limitup:"+sig.Code, func() {
				opslog.Logf("quant", "涨停封板拒买 %s(%s) 涨幅=%.1f%% 策略=%s/%s", sig.Code, sig.Name, si.ChangePct, sig.StrategyID, sig.Strategy)
			})
			return
		}
	}
	// 最低买入价闸（owner 2026-10-12 裁决）：现价低于阈值的"杂毛股"不做自动买入。
	// 阈值出厂默认 5 元（EffectiveMinBuyPrice 内 0 兜默认、负数=显式关闭，存量账号快照缺键
	// 时反序列化得 0——若当"未配置"旁路，发版即静默放行全部低价股）。配置热生效同 fixed_amount
	// （syncAccountConfig 每轮 QueueConfigUpdate，5s 内生效）。
	// English: minimum buy price floor (owner ruling 2026-10-12) — skip auto-buys below the
	// threshold (factory default 5; zero falls back to the default inside EffectiveMinBuyPrice,
	// negative disables). Hot-effective like fixed_amount via the per-cycle config sync.
	if minP := cfg.EffectiveMinBuyPrice(); minP > 0 && price < minP {
		log.Printf("[qmt] %s(%s) 现价 %.2f 低于最低买入价 %.2f 元，拒买跳过", sig.Code, sig.Name, price, minP)
		opslog.DayOnce("minprice:"+sig.Code, func() {
			opslog.Logf("quant", "低价拒买 %s(%s) 现价=%.2f 最低买入价=%.2f 策略=%s/%s", sig.Code, sig.Name, price, minP, sig.StrategyID, sig.Strategy)
		})
		return
	}
	amount := 0.0
	if !dynamicBudget {
		amount = cfg.FixedAmount
		// §QUANT-TAB 每战法仓位大小：该战法配置了正数金额则覆盖全局 fixed_amount（量化交易页可配）。
		// §UAT-FIX 2026-08-31：面板按战法 ID（fac_1…）配置金额，同键优先，回退显示名，再回退全局。
		if v := cfg.StrategyAmounts[sig.StrategyID]; v > 0 {
			amount = v
		} else if v := cfg.StrategyAmounts[sig.Strategy]; v > 0 {
			amount = v
		}
		if amount <= 0 {
			amount = 10000
		}
		// §DYN-SIZE 动态仓位缩放（BuyScale）：金额 = 基准 × 缩放（个股信号 × 宏观事件 × 大盘情绪 ×
		// 节假日 × 个股波动率 的合成结果，已在信号控制器内算好）。缩后仍走下方整手/现金降档。
		// English: §DYN-SIZE — the amount is the base scaled by the synthesized BuyScale; the lot/cash
		// degradation below still applies afterwards.
		if buyScale > 0 && buyScale != 1.0 {
			orig := amount
			amount = amount * buyScale
			log.Printf("[qmt] %s(%s) §DYN-SIZE 动态缩放 %.0f→%.0f（系数%.3f）", sig.Code, sig.Name, orig, amount, buyScale)
			opslog.DayOnce("dynsize:"+sig.Code, func() {
				opslog.Logf("quant", "§DYN-SIZE 动态缩放 %s(%s) 预算=%.0f→%.0f 系数=%.3f 策略=%s/%s",
					sig.Code, sig.Name, orig, amount, buyScale, sig.StrategyID, sig.Strategy)
			})
		}
		// legacy 金额路径同样消费账户级 FlowBlend；逐票 StyleWeight 已在入口合成进 ctx。
		if blend := ctx.FlowBlend; blend > 0 && !math.IsNaN(blend) && blend != 1.0 {
			orig := amount
			amount *= blend
			log.Printf("[qmt] %s(%s) §FLOW-BLEND legacy 金额 %.0f→%.0f（系数%.3f）", sig.Code, sig.Name, orig, amount, blend)
		}
	}
	// §MARKET_RISK_GATE P4 auto-buy 谨慎层（默认关闭，裁决④）：真金白银下单层的第二道风险闸——
	// Red 当日拒开新仓（DayOnce+opslog 留痕）；Yellow 按仓位档缩放买入金额（优先状态机 MaxPosPct，回退
	// YellowPosScale；缩后仍走下方整手/现金降档）。与信号侧 P3 降级独立叠加。
	// §DYN-SIZE 互斥纪律：动态定权开启时，风险档已作为权重因子进入 BuyScale（Yellow→0.60、Red→硬拦），
	// 此处**不得**再缩一次——同一风险双乘属方案 §5 明令禁止的"双重惩罚"。故 Yellow 内联缩放仅在
	// sizingOn=false 时生效（Red 拒开保留为无害的第二道保险：sizing 开启时 Red 已被硬拦在上游）。
	// English: the P4 auto-buy caution layer (default off, ruling ④). §DYN-SIZE mutual exclusion: with
	// dynamic sizing on, the risk tier is already a weight factor inside BuyScale, so the inline Yellow
	// scaling must yield (double-multiplying one risk is forbidden); the Red rejection stays as a
	// harmless second guard because sizing already hard-blocks Red upstream.
	if cfg.AutoCautionOn() {
		e.mu.RLock()
		tier, maxPos := e.lastRiskTier, e.lastMaxPosPct
		e.mu.RUnlock()
		switch tier {
		case combat_agent.RiskTierRed:
			log.Printf("[qmt] %s(%s) 风险档Red 拒开新仓（auto 谨慎层）", sig.Code, sig.Name)
			opslog.DayOnce("auto-risk-red:"+sig.Code, func() {
				opslog.Logf("quant", "风险档Red拒开新仓 %s(%s) 策略=%s/%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy)
			})
			return
		case combat_agent.RiskTierYellow:
			if sizingOn || dynamicBudget {
				break // §DYN-SIZE：风险档已进 BuyScale/动态预算，不再二次缩放
			}
			scale := cfg.YellowScale()
			if maxPos > 0 && maxPos < scale {
				scale = maxPos // 状态机给出更严的仓位档时以其为准
			}
			if scale > 0 && scale < 1 {
				orig := amount
				amount = amount * scale
				log.Printf("[qmt] %s(%s) 风险档Yellow 降额买入 %.0f→%.0f（系数%.2f）", sig.Code, sig.Name, orig, amount, scale)
				opslog.Logf("quant", "风险档Yellow降额 %s 预算=%.0f→%.0f 系数=%.2f 策略=%s/%s", sig.Code, orig, amount, scale, sig.StrategyID, sig.Strategy)
			}
		}
	}
	qty := 0
	var dec *dynBuyReadout
	if dynamicBudget {
		qty, dec = e.dynamicBuyQty(sig, price, buyScale, sizingCfg, ctrl, ctx)
	} else {
		qty = int(amount/price/100) * 100
	}
	// §CANCEL-STATE（2026-10-28）禁挂单窗口闸：集合竞价/尾盘窗口内交易所不接受新委托。
	// 放在"算完之后、下单之前"而不是函数最前面，是为了保留完整读数（MS/目标/剩余/受限于）——
	// 用户要回答的是"这只票按什么算的、为什么今天没买"，窗口原因必须和计算过程一起出现，
	// 而不是只留一句"没下单"。决策快照 qty 归零 + 原因写明窗口 ⇒ §DECISION-TODAY 显示 stage=skipped。
	// English: refuse new orders inside the session windows, but keep the full sizing readout
	// so the decision snapshot explains *why* nothing was placed.
	if blocked, label := ctrl.NewOrderBlockedByWindow(e.nowTime()); blocked {
		if dec != nil {
			dec.Qty = 0
			dec.Notional = 0
			dec.SkipReason = "禁挂时段（" + label + "）：本系统不在该窗口挂新单，本轮未下单"
		}
		e.persistDynBuyDecision(sig, dec)
		log.Printf("[qmt] %s(%s) §CANCEL-STATE 禁挂窗口(%s)生效：本轮不下单（读数已落决策快照）", sig.Code, sig.Name, label)
		opslog.DayOnce("auto-window:"+label+":"+sig.Code, func() {
			opslog.Logf("quant", "自动下单跳过 %s(%s) 原因=禁挂时段(%s)", sig.Code, sig.Name, label)
		})
		return
	}
	// §DECISION-TODAY：无论放行还是被拦都落一行快照（"没买"也必须有解释）。
	// §TRADE-LIST-20261112：外脑闸（档 2/3/4）在这里才真正拦截——预算读数已按
	// 持仓余额 + 动态仓位算出并落库（交易信号 tab 因此不再恒空），但绝不发单。
	if ebBlocked {
		if dec != nil {
			note := fmt.Sprintf("外脑档%d（%s）：仅出建议、未发单", ebCode, ebReason)
			if strings.TrimSpace(dec.SkipReason) != "" {
				dec.SkipReason += "；" + note
			} else {
				dec.SkipReason = note
			}
		}
		e.persistDynBuyDecision(sig, dec)
		ebTag := fmt.Sprintf("external-brain-%d", ebCode)
		log.Printf("[qmt-gate] %s(%s) %s/%s 自动下单跳过: %s（%s）；预算建议已落决策快照",
			sig.Code, sig.Name, sig.StrategyID, sig.Strategy, ebTag, ebReason)
		opslog.DayOnce("auto-gate:"+ebTag+":"+sig.Code, func() {
			opslog.Logf("quant", "auto下单跳过 %s(%s) 策略=%s/%s 原因=%s 外脑模式=%s（预算建议已落库）",
				sig.Code, sig.Name, sig.StrategyID, sig.Strategy, ebReason, ebTag)
		})
		return
	}
	// §FACAI-BOX-SIGNALS（2026-12-18）：盒内策略自闭环（烘焙时代唯一交易腿）时，
	// 云端只落建议决策行、不往已退役的队列发幽灵单。
	if ctrl.StrategySelfLoop() {
		if dec != nil {
			note := "盒内自闭环（QMT 内置策略执行）：云端仅出建议、不发单"
			if strings.TrimSpace(dec.SkipReason) != "" {
				dec.SkipReason += "；" + note
			} else {
				dec.SkipReason = note
			}
		}
		e.persistDynBuyDecision(sig, dec)
		log.Printf("[qmt-gate] %s(%s) 盒内自闭环：仅落决策建议、不发单", sig.Code, sig.Name)
		return
	}
	e.persistDynBuyDecision(sig, dec)
	if dynamicBudget && qty <= 0 {
		// 具体原因在 dynamicBuyQty 内已按 DayOnce 留痕；这里只结束本单。
		return
	}
	// §C3 ATR 风险预算：用“账户权益 × 单笔风险% / (ATR×止损倍数)”倒推股数，与金额股数取 min。
	// 影子期只记录原本会缩到多少；正式期才真正收紧。缺 ATR/权益时整条弃权。
	// English: §C3 ATR risk budget — qty = equity×risk%/(ATR×stopMult), min()'d with the amount qty.
	// Shadow logs the would-be shrink; enforcement only when shadow=false; missing inputs abstain.
	// §DYN-SIZE-v3：dynamic 模式下 ATR 风险预算退场，不再二次缩股。
	if !dynamicBudget && qty > 0 && cfg.RiskGate.RiskPerTradePct > 0 {
		if qRisk, equity, ok := e.atrRiskBudgetQty(sig, price, cfg.RiskGate.RiskPerTradePct); ok && qRisk < qty {
			shadow := cfg.RiskGate.RiskBudgetShadowOn()
			log.Printf("[qmt] %s(%s) §C3 ATR风险预算 金额股数=%d 风险股数=%d equity=%.0f ATR=%.3f shadow=%v",
				sig.Code, sig.Name, qty, qRisk, equity, sig.ATR, shadow)
			opslog.DayOnce("riskbudget:"+sig.Code, func() {
				opslog.Logf("quant", "§C3 ATR风险预算 %s(%s) 金额股数=%d 风险股数=%d equity=%.0f ATR=%.3f shadow=%v 策略=%s/%s",
					sig.Code, sig.Name, qty, qRisk, equity, sig.ATR, shadow, sig.StrategyID, sig.Strategy)
			})
			if !shadow {
				qty = qRisk
			}
		}
	}
	// §R0.7 修复：高价股不足一手时不再强凑 1 手（旧逻辑 qty=100 导致订单金额超预算数倍）
	if qty <= 0 {
		// §DYN-SIZE-v3：预算可能被动态缩放与 35% 额度同时压缩，文案不再只指向现金。
		log.Printf("[qmt] %s 预算不足以买入一手（现价 %.2f，一手需 %.0f 元，预算 %.0f 元），跳过下单",
			sig.Code, price, price*100, amount)
		opslog.DayOnce("one-lot:"+sig.Code, func() {
			opslog.Logf("quant", "预算不足一手跳过（整手/额度不足） %s 现价=%.2f 一手=%.0f 预算=%.0f 策略=%s/%s",
				sig.Code, price, price*100, amount, sig.StrategyID, sig.Strategy)
		})
		return
	}
	// §UAT-CASH 2026-08-31 → §M12-A 2026-09-22（owner 裁决 A：三态 fail-close）：
	// fixed_amount 是预算上限而非死数——最近上报的可用资金（网关每分钟对账）不足以按预算整手
	// 买入时，降到现金可负担的最大整手数；连一手都买不起才放弃。三态化改的是「口径不可得」的
	// 处置：未接账本/查询失败/回报超 30 分钟时**不自动买**（手动通道不受影响，前端按
	// /api/qmt/state 的 cash_stale 显示降级横幅）。旧两态口径把「真 0」与「不可得」混写成同一个 0：
	// 不可得→调用方视为不设限=毫无资金约束地放行，真 0→cash>0 不成立同样跳过门控——H-4 事故
	// （账本冻结在碎钱 0.03 把当日买入全拦 / 若冻结值是 0 则完全放行）证明两头都是事故。
	// 如今新鲜真 0 与真资金不足走同一个「买不起一手」拒单出口，不再被当成"不设限"。
	// English: §M12-A — three-state cash basis, fail-CLOSED: unknown/stale basis (fresh=false) skips
	// auto-buy entirely (manual path unaffected); a fresh true 0 now falls into the same
	// "cannot afford one lot" rejection as real insufficient cash instead of silently bypassing the cap.
	cash, cashFresh := ctrl.AvailableCash()
	if !cashFresh {
		log.Printf("[qmt] %s 资金口径不可得（§M12-A 自动买入 fail-close），本轮跳过", sig.Code)
		opslog.DayOnce("cashstale:auto-buy", func() {
			opslog.Logf("quant", "资金口径不可得，自动买入 fail-close 暂停（对账回报超30分钟未更新或账本未接入），最近原始值=%.0f；资金数据回鲜后自动恢复", cash)
		})
		return
	}
	{
		// 预留 0.6% 佣金/过户费余量，避免贴着可用资金下单被柜台以"资金不足"废单
		affordable := int(cash*0.994/price/100) * 100
		if affordable < qty {
			if affordable <= 0 {
				log.Printf("[qmt] %s 可用资金 %.0f 不足以买一手(现价 %.2f)，跳过下单", sig.Code, cash, price)
				opslog.DayOnce("nocash:"+sig.Code, func() {
					opslog.Logf("quant", "资金不足跳过 %s 现价=%.2f 可用=%.0f 策略=%s/%s", sig.Code, price, cash, sig.StrategyID, sig.Strategy)
				})
				return
			}
			log.Printf("[qmt] %s 可用资金 %.0f 不足按预算 %d 股买入，自动降档为 %d 股(约 %.0f 元)",
				sig.Code, cash, qty, affordable, float64(affordable)*price)
			opslog.Logf("quant", "资金降档 %s 预算=%d股→%d股 可用=%.0f 现价=%.2f", sig.Code, qty, affordable, cash, price)
			qty = affordable
		}
	}
	// 单笔买入最低成交额闸（owner 2026-10-12 裁决）：成交额=股价×**最终**买入股数，
	// 低于阈值（出厂默认 5000 元）的单子不做自动买入——典型形态=预算/资金降档后的
	// 1 手 2 手碎单（2026-10-12 实盘：50+ 信号 09:54 瞬间打满日预算，后续信号降档成
	// 100~200 股的几块钱碎单堆仓）。判据必须在现金降档**之后**：降档前的名义金额没有
	// 代表性，真正报给柜台的就是降档后的这一单。0 兜默认、负数=显式关闭（同低价闸口径）。
	// English: per-order minimum notional floor (owner ruling 2026-10-12) — notional = price ×
	// FINAL lot count, checked AFTER the cash downgrade (the degraded lot is what actually hits
	// the counter), before order assembly. Factory default 5000; zero falls back to the default,
	// negative disables.
	// §B0（owner 2026-10-27）：dynamic 模式下本闸**恢复生效**。旧实现用 `!dynamicBudget` 把这里
	// 整段跳过，注释理由是「1 手碎单由 35% 额度与现金决定」——但额度帽只封上限、管不住下限，
	// 结果 5k~10k 的单全部放行。加仓同样受本闸约束（owner：闸不豁免加仓，小额一律由 T 腿承担）。
	if minAmt := cfg.EffectiveMinOrderAmount(); minAmt > 0 && float64(qty)*price < minAmt {
		log.Printf("[qmt] %s(%s) 单笔成交额 %.0f 元（%d股×%.2f）低于最低成交额 %.0f 元，拒买跳过（dynamic=%v）",
			sig.Code, sig.Name, float64(qty)*price, qty, price, minAmt, dynamicBudget)
		opslog.DayOnce("minamount:"+sig.Code, func() {
			opslog.Logf("quant", "碎单拒买 %s(%s) 成交额=%.0f（%d股×%.2f）最低成交额=%.0f 策略=%s/%s",
				sig.Code, sig.Name, float64(qty)*price, qty, price, minAmt, sig.StrategyID, sig.Strategy)
		})
		return
	}
	// §HIGH-CHURN-FIX §13.3（owner 2026-12-03）：建仓不低于两手。判据是最终股数
	// （现金降档/整手截断全部算完之后），不足即拒、不抬量。只约束 intent=="new"；
	// 加仓/减仓/T 腿不受此闸（加仓金额语义由 §13.2 与 min_order_amount 管）。
	if intent == "new" {
		if lots := config.CarrierMinOpenLots(); lots > 0 {
			if minQty := lots * ordbudget.DefaultLot; qty < minQty {
				log.Printf("[qmt] %s(%s) 建仓 %d 股低于最低 %d 手（%d 股），拒买跳过", sig.Code, sig.Name, qty, lots, minQty)
				opslog.DayOnce("minopenlots:"+sig.Code, func() {
					opslog.Logf("quant", "建仓不足两手拒买 %s(%s) qty=%d 最低=%d股 策略=%s/%s",
						sig.Code, sig.Name, qty, minQty, sig.StrategyID, sig.Strategy)
				})
				return
			}
		}
	}
	// §GAP2-W1 确定性幂等键（资损级修复）：实盘买入 signal_id 改为 buy:<纯代码>:<稳定战法键>:<交易日>。
	// 旧实现直接用 sig.ID（seqID="SIG"+UnixNano，每轮扫描重新生成）——主循环每 ~5 分钟重扫一次，
	// 同一股票只要持续满足条件就会拿到全新 signal_id 反复真实下单，直到烧满 daily_max_buys/预算；
	// 且 prevBullBuy 去重状态是纯内存态，盘中重启首轮把全部当前 Pass 信号当"新翻转"重放。
	// 新键与卖出键 sell:<码>:<类>:<日> 同构：orders 表 signal_id 唯一键天然防重——
	// 跨轮次重复触发、近实时+主循环双通道叠加、进程重启重放，全部被数据库唯一约束拦截；
	// 同股同战法当日至多一笔买单，与单日笔数/预算纪律的语义一致。
	// §修复 P2#14：战法分量用"稳定键"而非显示名——库规则改名（PanelStrategyName 显示名可变）
	// 会让 buy:<码>:<旧名>:<日> 与 buy:<码>:<新名>:<日> 成为两个互不拦截的键，
	// 盘中改名后同一信号可再下一单（重复下单敞口）；两库规则重名则键碰撞合并（本应两单变一单）。
	// 优先用 StrategyID（fac_1/pat_2 稳定且唯一），内置战法无 ID 时回退规范显示名（龙头/N形…不可改）。
	// English: §P2#14 — the strategy component of the deterministic buy key now uses a stable key instead
	// of the display name. Renaming a library rule changed buy:<code>:<old>:<day> → buy:<code>:<new>:<day>
	// (two non-colliding keys → the same signal could re-fire a real order intraday), and duplicate display
	// names across rules collapsed distinct buys into one. Prefer StrategyID (fac_1/pat_2, stable & unique);
	// built-ins without an ID fall back to their canonical display name (龙头/N形, immutable).
	// §C6（2026-09-22 PM 批清扫）：幂等键与准入探针**必须同键空间**。
	// 旧派生是 StrategyID?:Strategy，而 signalctl 准入探针用 StrategyKeyOf（StrategyType 优先）——
	// 同一 StrategyType 换 StrategyID（库规则重建 fac_old→fac_new）时探针视为同一战法合并准入，
	// 幂等键却不同，同日同股同战法理论上可放行两单（重复下单敞口）。现两键统一由
	// StrategyKeyOf 单点派生：改一处两把闸同步漂移，永不再分叉。
	// English: §C6 — the idempotent buy key now derives from signalctl.StrategyKeyOf (the same single
	// source the admission probe uses), closing the fork where same-Type-but-different-ID rules passed
	// one merged admission yet carried two distinct buy keys (theoretical double-order per day).
	stratKey := signalctl.StrategyKeyOf(sig)
	// §POSITION-LAYER B6（2026-12-02）：幂等键改由 `book.KeyFor` **单点**生成。
	// 形态逐字不变（`buy:<裸码>:<战法>:<YYYYMMDD>`），golden 由 book 包与 §288 双锁；
	// 单点化的意义是"以后新增一路信号源只加一个 Namespace，不再各处拼字符串"。
	id := book.KeyFor(book.NsBuy, sig.Code, stratKey, time.Now(), 0)
	if id == "" {
		// 空键会让幂等退化成"每次都新单"——宁可不下这一单，也不下发一张不可对账的委托。
		log.Printf("[engine] §B6 幂等键为空，跳过本次买入 code=%q strat=%q", sig.Code, stratKey)
		return
	}
	// §P0-5（2026-10-30）：入队前占住本单金额。占位动作必须与"定量"同 goroutine——
	// 下一笔信号在同一轮里定量时才能看见它（async 落库前的那段空窗就是当天穿透的根因）。
	// worker 完成/失败即释放；进程异常退出的残留在 TTL 后自动过期。
	e.reserveBuyBudget(e.budgetUID(), id, float64(qty)*entryPrice)
	// 组装买入订单请求：金额按数量×价格计算，幂等键随信号 ID 传递。
	// §WS-C 行情上下文装配：StalenessMs（fetcher 快照陈旧度）/ CurrentPrice / PrevClose 供
	// risk.Gate 的行情新鲜度、集中度与涨跌停不可追单闸消费（缺失时对应闸 fail-open）。
	// English: §WS-C quote context for the risk gate (staleness / live price / prev close); gates
	// fail open when the fields are missing.
	req := trading.OrderRequest{
		SignalID:     id,
		Code:         withSuffix(sig.Code),
		Name:         sig.Name,
		Strategy:     sig.Strategy,
		StrategyID:   sig.StrategyID,
		StrategyType: sig.StrategyType,
		Side:         trading.SideBuy,
		PriceType:    priceType,
		Price:        entryPrice, // 方案 C：现价 + 1 个最小变动价位（保成交优先）
		Qty:          qty,
		Amount:       float64(qty) * entryPrice,
		CreatedAt:    cntime.Now().Format(time.RFC3339),
		StalenessMs:  e.quoteStalenessMs(sig.Code),
		// §C2 下单时点 VWAP 与信号价偏差（缺失保持 0/空）。
		MarketVWAP:           vwap,
		VWAPSource:           vwapSource,
		VWAPAsOf:             vwapAsOf,
		SignalVWAPPremiumPct: premium,
		// TimeoutSec 只服务软回踩单（按单超时撤挂单）：§B6 起回踩恢复，非回踩单仍为 0
		// （0=沿用全局 cancel_stale_sec 的既有撤单闭环）。
		TimeoutSec: entryTimeout,
		// §DYN-SIZE-v3：标记本单由动态预算生成，让旧数量/每日/行业拒买闸让位。
		DynamicBudget: dynamicBudget,
		// §FLOW-QUADRANT：四象限决策透传给风控最后一道闸（block_buy→拒单；空/缺数据→不拦）。
		QuadrantDecision: ctx.QuadrantDecision,
		QuadrantReason:   ctx.QuadrantReason,
	}
	// §SIGNAL-ATTRIBUTION（2026-12-03）：战法名 + 腿类型拼成一行可读标签；信号价取信号原值
	// （sig.Price），缺失就 0 + missing —— 绝不用下面算出来的 entryPrice 顶替。
	sigKind := store.SignalKindOf(id)
	sigName := combat_agent.StrategyDisplayName(sig.StrategyType)
	if strings.TrimSpace(sigName) == "" {
		sigName = sig.Strategy
	}
	req.SignalKind = sigKind
	req.SignalLabel = strings.TrimSpace(sigName + "·" + store.SignalLegName(sigKind))
	if sig.Price > 0 {
		req.SignalPrice = sig.Price
		req.SignalPriceSource = store.SignalPriceSignal
	} else {
		req.SignalPriceSource = store.SignalPriceMissing
	}
	if si != nil {
		req.CurrentPrice = si.Price
		// §P1-5（2026-09-15）：昨收优先用显式 PrevClose 字段（各行情源已逐点填充）；
		// 未改造源回退旧 Close 字段（语义"依数据源而定"，仍是历史口径）。
		req.PrevClose = si.PrevClose
		if req.PrevClose <= 0 {
			req.PrevClose = si.Close
		}
	}
	// （兼容未启动分发器的调用方，如测试与直调；保持原有行为）。
	// §修复 FIX#8（2026-09-04）：满队不再静默丢弃——旧实现 select default 直接 drop，
	// 开盘首轮/重启重放瞬间几十个信号打满 64 缓冲即丢，且 prevPass 已置位使该股当日不再
	// 翻转重发，买入信号永久丢失（资损方向）。满队时回落同步 PlaceOrder，宁可当前轮阻塞
	// 也不丢单；并发保护由 ctrl.PlaceOrder 自身的 orderMu 串行化保证。
	// English: §FIX#8 — a full buy queue no longer drops the order. The old select-default silently
	// discarded signals once 64 queued (burst at open / replay), and prevPass already set meant the
	// stock would never re-fire that day. Fall back to a synchronous PlaceOrder instead (the
	// controller's own orderMu serializes concurrent callers).
	// §P2#23 锁内快照 buyCh：与 StartBuyDispatcher/StopBuyDispatcher 的锁内写构成竞态
	// （旧实现直读 e.buyCh，与创建/停止并发构成 data race）。快照后使用同一引用。
	// English: P2#23 snapshot buyCh under lock — the old direct read raced with the locked writes in
	// StartBuyDispatcher/StopBuyDispatcher. Use the snapshot for the send below.
	e.mu.RLock()
	buyCh := e.buyCh
	e.mu.RUnlock()
	if buyCh != nil {
		select {
		case buyCh <- buyTask{req: req, sig: sig}:
			// §DYN-T 排队即视为该信号已被战略侧花掉：不在此记账的话，worker 异步成交前
			// 同一条信号会被日内 T 腿当作"未消费的新信号"再买一次（同一判断买两次）。
			e.tMarkStrategicConsumed(sig.ID)
			// §AUDIT-PM 2026-09-15 队列深度量规：崩溃丢单的观测面（深度逼近容量即预警风暴）。
			// §M11（2026-09-22 修复批）推翻旧口径「重启后同 signal_id 自愈重发、不做持久化」——
			// 自愈依赖战法当日重新翻转，重启后条件变化即不再翻转发单；排队单现随停机排空落盘
			// （见 buy_queue_persist.go），下单侧幂等仍由 orders 表 signal_id 唯一键兜底。
			metrics.SetGauge("buy_queue_depth", int64(len(buyCh)))
			log.Printf("[trading] auto order queued %s(%s) qty=%d price=%.2f (async)", sig.Code, sig.Name, qty, price)
		default:
			log.Printf("[trading] auto order QUEUE FULL → 同步下单兜底 %s(%s) qty=%d price=%.2f", sig.Code, sig.Name, qty, price)
			opslog.Logf("quant", "auto 买单队列满回落同步 %s(%s) qty=%d price=%.2f", sig.Code, sig.Name, qty, price)
			// §BUY-REJECT-BACKOFF：同步兜底与 worker 同走 placeOrderNow——退避闸与拒单记账
			// 对一切拨单路径生效，不留"队列满时退避失效"的旁路形态。
			e.placeOrderNow(req, sig)
		}
	} else {
		// §BUY-REJECT-BACKOFF：无分发器调用方（测试/直调）同样过退避闸与记账。
		e.placeOrderNow(req, sig)
	}
}

// placeOrderNow §A+B worker 实际下单：每次读取最新 qmtCtrl（配置热重载安全），调用网关。
// §BUY-REJECT-BACKOFF：拨单前过退避闸——业务拒单（res.OK=false）按代码记账并指数拉长冷却窗；
// 传输失败（err≠nil）不记账（瞬态，§GAP2-W1 的重试语义保留）；下单成功清零退避账。
// English: A+B worker — performs the actual order via the latest qmtCtrl (config hot-reload safe);
// business rejections feed a per-code exponential backoff so a doomed order is no longer re-dialed
// every scoring cycle; transport errors stay retryable and success clears the ledger.
func (e *Engine) placeOrderNow(req trading.OrderRequest, sig combat_agent.Signal) {
	// §P0-5：worker 离开即释放预算预占（成功/失败/异常都走这一条），
	// 之后该单占用由 orders 表的 PendingBuys 接管，不重复计。
	uid := e.budgetUID()
	defer e.releaseBuyBudget(uid, req.SignalID)
	e.mu.RLock()
	ctrl := e.qmtCtrl
	e.mu.RUnlock()
	if ctrl == nil {
		return
	}
	// §TRADE-CARD（2026-11-05）留痕：把"这一笔到底发出去了没"记在**发出动作的这一刻**。
	// 交易提示卡的 加 一行、以及提醒里那句【已自动买入/本轮未下单：原因】只引用它——
	// 旧形态引用的是开关状态（Enabled && mode=auto），被风控拒掉的单也会被报成"已触发"。
	// 做 T 的腿按 req.IntradayT 分键（同一码同日既做 T 又战略加仓是合法形态，折一条就会互相贴错标签）。
	rec := func(placed bool, qty int, orderID, reason string) {
		e.recordTradeAction(tradeAction{
			Kind: tradeActionBuy, Code: sig.Code, OrderID: orderID, Placed: placed,
			Qty: qty, Price: req.Price, Reason: reason, At: time.Now(), IntradayT: req.IntradayT,
		})
	}
	if !e.buyRejectAllow(req.Code) {
		rec(false, 0, "", "同码近期连续被拒，退避窗口内本轮未再拨单")
		return
	}
	// §P0-5 兜底：发送前用最新读数复核剩余空间（含他人预占）。超了就跳过并留痕，
	// 不再让"定量时的余额"一路带到柜台。读数不可得时放行（见 sendRoomGuard 说明）。
	if ok, limit := e.sendRoomGuard(uid, req.Amount, req.SignalID, sig); !ok {
		log.Printf("[qmt] %s(%s) §P0-5 发送前复核不通过：本单 %.0f 超剩余 %.0f，跳过",
			sig.Code, sig.Name, req.Amount, limit)
		opslog.DayOnce("p05-sendguard:"+sig.Code, func() {
			opslog.Logf("quant", "§P0-5 发送前复核拦截 %s(%s) 金额=%.0f 剩余=%.0f（并发预占/仓位变化）",
				sig.Code, sig.Name, req.Amount, limit)
		})
		rec(false, 0, "", "发送前复核未通过：本单金额超剩余空间，未发出")
		return
	}
	res, err := ctrl.PlaceOrder(req)
	if err != nil {
		log.Printf("[trading] auto order %s(%s): %v", sig.Code, sig.Name, err)
		rec(false, 0, "", "下单调用失败："+err.Error())
		return
	}
	if res != nil && !res.OK {
		// duplicate 拦截（controller 幂等键命中，未到网关）不是业务拒单——同键当日已有单，
		// 不得给该代码记退避（否则 A 战法的重复会封住 B 战法同码首拨）。
		// 判据与 controller.go 的 duplicate 返回文案同源（strings.HasPrefix，勿改前缀）。
		if strings.HasPrefix(res.Err, "duplicate") {
			log.Printf("[trading] auto order %s(%s) 幂等拦截（同键当日已有单），不记退避: %s", sig.Code, sig.Name, res.Err)
			// 幂等命中＝这一笔当日**已经报过**，按"已发出"留痕（报成"没下单"是假读数）。
			rec(true, req.Qty, res.OrderID, "同键当日已有委托（幂等命中，本轮未重复下单）")
		} else {
			e.buyRejectRecord(req.Code, res.Err)
			reject := res.Err
			if reject == "" {
				reject = "网关未受理"
			}
			rec(false, 0, res.OrderID, reject)
		}
	} else {
		e.buyRejectClear(req.Code)
		placed := req.Qty
		orderID := ""
		if res != nil {
			orderID = res.OrderID
			if res.PlacedQty > 0 {
				placed = res.PlacedQty // §T1-PARTIAL-W5：报出量可能是风控减量后的量，不许拿请求量冒充
			}
		}
		rec(true, placed, orderID, "委托已受理（≠成交）")
	}
	log.Printf("[trading] auto order %s(%s) qty=%d price=%.2f → %+v", sig.Code, sig.Name, req.Qty, req.Price, res)
	// §DAILY_OPSLOG auto 实际下单结果（受理/业务拒单由 controller 侧另记，此处补策略上下文）
	opslog.Logf("quant", "auto 下单 %s(%s) 策略=%s/%s qty=%d price=%.2f → ok=%v order=%s err=%s",
		sig.Code, sig.Name, req.StrategyID, req.Strategy, req.Qty, req.Price, res.OK, res.OrderID, res.Err)
	// §DYN-T 一次性消费：这笔战略买入真的花掉了该信号 ⇒ 记进消费账，T 腿不得再用同一判断买第二次
	// （反方向由 tMarkTConsumed 覆盖：T 先买过时，战略侧在同一信号上也不得再加买）。
	if res.OK {
		e.tMarkStrategicConsumed(sig.ID)
	}
}

// buyRejectDelay §BUY-REJECT-BACKOFF 退避档位：连续第 streak 次拒单后的冷却窗——
// 2 分钟起步逐次翻倍，封顶 60 分钟（确定性拒绝里「资金不足」这类可能被卖出回款解开，
// 所以留重试通道；但 5s 周期级重拨是纯空转）。
func buyRejectDelay(streak int) time.Duration {
	const maxDelay = 60 * time.Minute
	d := 2 * time.Minute
	for i := 1; i < streak; i++ {
		d *= 2
		if d >= maxDelay {
			return maxDelay
		}
	}
	return d
}

// buyRejectAllow 拨单闸：该代码仍在退避窗内时不再重拨；抑制期读数经 DayOnce 每天每码至多一条。
func (e *Engine) buyRejectAllow(code string) bool {
	e.buyRejectMu.Lock()
	defer e.buyRejectMu.Unlock()
	next, ok := e.buyRejectNextAt[code]
	if !ok || !time.Now().Before(next) {
		return true
	}
	opslog.DayOnce("buy-reject-backoff:"+code, func() {
		opslog.Logf("quant", "买入退避 %s：业务拒单冷却窗内（至 %s），本轮跳过重拨", code, next.Format("15:04:05"))
	})
	return false
}

// buyRejectRecord 记一次业务拒单：连续次数 +1、按档位推后下次可拨时刻，并留一条归因读数。
func (e *Engine) buyRejectRecord(code, reason string) {
	e.buyRejectMu.Lock()
	if e.buyRejectStreak == nil {
		e.buyRejectStreak = make(map[string]int)
	}
	e.buyRejectStreak[code]++
	streak := e.buyRejectStreak[code]
	if e.buyRejectNextAt == nil {
		e.buyRejectNextAt = make(map[string]time.Time)
	}
	next := time.Now().Add(buyRejectDelay(streak))
	e.buyRejectNextAt[code] = next
	e.buyRejectMu.Unlock()
	log.Printf("[qmt] %s 业务拒单退避：连续第 %d 次，冷却至 %s（%s）", code, streak, next.Format("15:04:05"), reason)
}

// buyRejectClear 下单成功（受理或重复拦截之外的正常回包）即清零该代码的退避账。
func (e *Engine) buyRejectClear(code string) {
	e.buyRejectMu.Lock()
	defer e.buyRejectMu.Unlock()
	delete(e.buyRejectNextAt, code)
	delete(e.buyRejectStreak, code)
}

// SetScoringInterval §A+B 设置近实时打分循环间隔（0 → 回退 5s）。
// English: A+B — sets the near-realtime scoring-loop interval (0 → fallback 5s).
func (e *Engine) SetScoringInterval(d time.Duration) {
	e.mu.Lock()
	e.scoringInterval = d
	e.mu.Unlock()
}

// withSuffix 为纯数字股票代码补交易所后缀（600000 → 600000.SH；000001 → 000001.SZ；4/8 开头 → .BJ）。
// §P1-6（2026-09-15）：实现收口到 data.ExchangeSuffix（旧内联 switch 把 `9` 前缀一律 .SH，
// 920xxx 北交所新股被发错交易所——与 data.LimitUpPct 的 92=北交所口径矛盾）。
// English: withSuffix appends the exchange suffix to a bare digit code; implementation delegates to
// data.ExchangeSuffix (§P1-6) so the 920 BJ segment is no longer misrouted to .SH.
func withSuffix(code string) string {
	return data.ExchangeSuffix(code)
}

// paperMark 用实时快照刷新模拟盘估值与净值：优先按账号分发，回退全局引擎。
// 仅交易时段执行（盘后停估值，省内存）；盘后落库由注册表盘后导出 hook 负责。
// English: refreshes paper marks and equity from the live snapshot — per-account dispatch first, global
// engine as the fallback. Runs only during trading hours (no after-hours marking to save memory); the
// post-close research export is handled by the registry's day-close hook.
func (e *Engine) paperMark(quotes map[string]*data.StockInfo) {
	e.mu.RLock()
	mark := e.paperMarkFn
	pe := e.paper
	e.mu.RUnlock()
	if mark != nil {
		mark(quotes)
		return
	}
	if pe != nil && pe.Enabled() && data.IsFullTradingHours(time.Now()) {
		// §F-3（方案甲）：单机回退账本同样每轮注入定权上下文（与共享引擎路径同口径，
		// 避免两套部署形态在"目标仓位是否执法"上分叉）。
		e.injectPaperSizing(e.liveOwner(), pe)
		// §纸面估值修复：持仓不在 5s 快照池时用最近收盘价回填估值价，避免 Mark 恒 0 → 现价0/浮亏-100%。
		// English: backfill marks from the last daily close for held codes missing from the live snapshot,
		// so a held position never displays 0.00 / -100%.
		pe.MarkToMarket(backfillPaperQuotes(e, pe, quotes))
		pe.Snapshot(time.Now())
		// §T1-PARTIAL：单机回退账本同样每轮拨一次残量退出（钩子说明见 registry.dispatchPaperMark）。
		// English: the single-engine fallback book gets the same per-round residual-exit hook.
		pe.RunPendingExits(quotes)
		// §T-MODE：单机回退账本同样每轮拨一次做 T（与共享引擎路径同口径，避免两套部署形态行为分叉）。
		// 账号取主账号：单机回退账本本就是"没有多租户分发时的默认账本"，它只服务一个身份，
		// 配置也只会从那个身份读（与 sell_shadow 的 report 分组回退同口径）。
		// English: same per-round T-round hook for the single-engine fallback deployment; the account is
		// the primary member, since that book only ever serves one identity.
		e.runIntradayT(e.liveOwner(), pe, quotes)
	}
}

// backfillPaperQuotes 为模拟盘持仓中缺失实时价的代码用最近日K收盘价补齐估值行情。
// 仅对 MarkToMarket 生效，不改动快照本身。无法取到收盘价时保持原样（该持仓沿用旧 Mark）。
// English: fills in last-close prices for held paper codes missing a live quote, so MarkToMarket can
// re-mark them. Only affects this valuation pass — the snapshot itself is untouched. Codes with no
// close available are left as-is (their existing Mark is kept).
func backfillPaperQuotes(e *Engine, pe *paper.Engine, quotes map[string]*data.StockInfo) map[string]*data.StockInfo {
	backed := make(map[string]*data.StockInfo, len(quotes)+8)
	for k, v := range quotes {
		backed[k] = v
	}
	if pe == nil || e == nil || e.strategy == nil {
		return backed // 缺依赖时原样返回
	}
	for _, p := range pe.Positions() {
		if p.Code == "" {
			continue
		}
		// 快照已有有效价则跳过，避免覆盖实时行情
		q, ok := backed[p.Code]
		if ok && q != nil && q.Price > 0 {
			continue
		}
		// 缺失时用最近收盘价补估值（仅本估值轮次生效，不改快照本身）
		if c := e.strategy.LastClose(p.Code); c > 0 {
			backed[p.Code] = &data.StockInfo{Code: p.Code, Name: p.Name, Price: c}
		}
	}
	return backed
}

// syncMonitorBase 重建 5s 监控池的 base（持仓池）：自选 ∪ 实盘持仓 ∪ 全部账号模拟盘持仓 ∪ 券商真仓。
// base 无上限、永不轮换——持仓/自选从此永远有 5s 实时行情（纸面估值、实盘建议 RefPrice、
// 自动卖出行情依赖全部恒可用）；与"监控池 hot（≤60）只管潜在机会、可任意淘汰"彻底分离。
// 每一轮近实时循环调用一次，覆盖盘中新买入/手动加仓（含手动录入模拟持仓）。
// §POOL-REAL（2026-12-15）起并入 real_positions：券商回报只写那张表、从不写 report.json，
// 少了这条腿就是"真仓票取不到价 ⇒ 卖出裁决永远弃权"。
// English: rebuilds the monitor-pool base ("held pool"): watchlist ∪ real held ∪ every account's
// paper held ∪ broker truth. Base is uncapped and never rotated — held/watchlist codes always carry a
// live 5s quote (paper valuation, live-advice RefPrice, auto-sell guards all stay warm), decoupled from
// the ≤60 hot pool that only serves speculative candidates and may evict freely. Runs once per
// near-realtime cycle, so intraday buys and manual entries are pinned the next tick.
func (e *Engine) syncMonitorBase() {
	// §POOL-REAL（2026-12-15）实盘归属必须**在 RLock 之外**先取：
	// liveOwner → primaryMember 自己还要 RLock（engine.go:1121），在有写者排队时第二次 RLock
	// 会阻塞在同一个 RWMutex 上，形成自等死锁。
	// English: resolve the live owner before taking the engine RLock (liveOwner re-enters it).
	owner := e.liveOwner()
	e.mu.RLock()
	f := e.fetcher
	rpt := e.rpt
	wl := e.wlMgr
	paper := e.paper
	heldFn := e.paperHeldCodes
	rs := e.realStore
	e.mu.RUnlock()
	if f == nil {
		return
	}
	set := make(map[string]bool)
	wlN, rptN, paperN := 0, 0, 0
	if wl != nil {
		for _, c := range wl.All() {
			if c != "" {
				set[c] = true
				wlN++
			}
		}
	}
	if rpt != nil {
		for _, c := range rpt.HeldPositionCodes() {
			if c != "" {
				set[c] = true
				rptN++
			}
		}
	}
	if heldFn != nil {
		for _, c := range heldFn() {
			if c != "" {
				set[c] = true
				paperN++
			}
		}
	}
	if paper != nil {
		for _, p := range paper.Positions() {
			if p.Code != "" {
				set[p.Code] = true
				paperN++
			}
		}
	}
	// §POOL-REAL（2026-12-15）券商真仓腿：real_positions 是券商回报的唯一落点，
	// 它从不写 report.json，所以上面那条 rpt 腿永远看不到券商买进来的票（正是本方案的缺陷本体）。
	// 失败不早退（池照旧用前三腿构建），但必须打日志——这条腿静默过一次就是一整天卖出链失效。
	// English: broker-truth leg; a read failure degrades the pool but is always logged.
	realN := 0
	if rs != nil {
		codes, err := realHeldCodes(rs, owner)
		if err != nil {
			log.Printf("[pool] §POOL-REAL 券商真仓读取失败 uid=%q（本轮按不含真仓的池算）: %v", owner, err)
		} else {
			for _, c := range codes {
				set[c] = true
				realN++
			}
		}
	}
	if len(set) == 0 {
		return
	}
	codes := make([]string, 0, len(set))
	for c := range set {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	f.SetBaseStocks(codes)
	// §QUOTE_POOL_SPLIT 观测：节流打印 base 构成（自选/实盘/纸面/真仓），线上确认持仓钉仓生效。
	// English: throttled observation log — base composition so ops can confirm pinning.
	if time.Since(e.lastBaseLog) >= 60*time.Second {
		e.lastBaseLog = time.Now()
		log.Printf("[pool] 持仓池 base=%d (自选%d 实盘%d 纸面%d 真仓%d)", len(codes), wlN, rptN, paperN, realN)
	}
}

// SyncMonitorBase 导出持仓池 base 重建（供 main 盘后/休眠分支调用，保证盘后持仓变化亦即时入池；
// 近实时打分循环被会话门禁拦截时，由主循环休眠分支每轮驱动）。
// English: exported held-pool base rebuild — driven from main's after-hours sleep branch so holding
// changes stay pinned even while the session-gated near-realtime loop is idle.
func (e *Engine) SyncMonitorBase() { e.syncMonitorBase() }

// vwapQuoteFor §C2-VWAP-FAILCLOSED：快照缺 Amount/Volume 时补一次全量报价（只读，失败返回 nil）。
// 优先走统一多源协调器（hithink→sina→ths→eastmoney），再回落 MarketAPI 实时链。
func (e *Engine) vwapQuoteFor(code string) *data.StockInfo {
	e.mu.RLock()
	dc, m := e.coordinator, e.marketAPI
	e.mu.RUnlock()
	if dc != nil {
		if q, err := dc.GetQuote(code); err == nil && q != nil && q.Price > 0 {
			return q
		}
	}
	if m != nil {
		if q, err := m.GetRealtimeQuote(code); err == nil && q != nil && q.Price > 0 {
			return q
		}
	}
	return nil
}

// ensureBuyQuotes 在本轮撮合前把"缺实时行情"的买入信号代码纳入监控并给本轮供价。
// 时序修正（§QUOTE_POOL_SPLIT）：信号第一次进入买入确认窗那一刻即被 EnsureStock 永久钉入
// base + 单查 + 合并快照，确认窗（高置信30s/低置信5min）内该股持续有真实行情，窗满后按快照
// 实时价撮合。此前信号可以在打分池（fallback 单查行情）产生、撮合要求的快照池却无此股，
// 导致"信号稳定却行情缺失"整轮拒绝（实盘/模拟盘同病）。已监控但本轮快照无有效价的再单查一次，
// 仍取不到则保持缺失——由撮合侧"行情缺失跳过(不伪造成交)"守卫正常拒绝，不伪造价格。
// English: before this round's fills, bring buy-signal codes lacking a live quote into the monitor
// and price them this round: the moment a signal enters its confirm window it is permanently ensured
// into base (single fetch + snapshot merge), so the confirm window (30s high / 5min low) observes real
// quotes and the fill prices from the fresh snapshot — inverting the old timing where a signal could
// originate in the scoring pool (fallback quote) yet be rejected at fill for the snapshot pool not
// carrying it. If still unpriccable (upstream outage), the existing "missing-quote skip (never
// fabricate)" guard rejects normally; no price is invented.
func (e *Engine) ensureBuyQuotes(buys []combat_agent.Signal, quotes map[string]*data.StockInfo) {
	if len(buys) == 0 {
		return
	}
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return
	}
	ensureQuotesFor(f, buys, quotes)
}

// quoteSource 是补价所需的最小取价面（入池 / 快照 / 单查）。
// 抽成接口只为让同一套取价顺序既能被生产 *data.Fetcher 使用，也能被单测用假面直接驱动；
// 生产装配永远只有 *data.Fetcher 一种实现。
type quoteSource interface {
	Monitoring(code string) bool
	EnsureStock(code string)
	SnapshotQuote(code string) *data.StockInfo
	Quote(code string) (*data.StockInfo, error)
}

// ensureQuotesFor 给缺价信号补 5s 快照价（入池 → 快照 → 单查），返回仍拿不到价的代码。
// §GOLD-PAPER-QUOTE（2026-11-30）：个股 dispatch 与黄金桥接共用这一处取价顺序——
// 黄金 ETF 不在 fetcher 常驻池里，若不补价 paper 会按契约拒单且日志无声。
// quotes 必须是非 nil map（调用方兜底）；拿不到价时绝不写入、绝不伪造。
func ensureQuotesFor(src quoteSource, sigs []combat_agent.Signal, quotes map[string]*data.StockInfo) []string {
	codes := make([]string, 0, len(sigs))
	for _, sig := range sigs {
		codes = append(codes, sig.Code)
	}
	return ensureQuotesForCodes(src, codes, quotes)
}

// ensureQuotesForCodes 与 ensureQuotesFor 同一条取价顺序（入池 → 5s 快照 → 单查），
// 但入参是**裸码列表**：§MANUAL-ANCHOR-HIGH（2026-12-04）的手动账最高价腿没有信号对象，
// 只有持仓行；黄金桥接与个股 dispatch 仍走带信号的那层包装。
//
// 为什么要抽这一层而不是让手动账自己再写一遍：取价顺序一旦有第二份实现，
// "入池"这一步迟早会在其中一份里被漏掉——表现就是"这只票明明有行情却永远补不到价"，
// 而日志上完全看不出来（§GOLD-PAPER-QUOTE 2026-11-30 就是这么踩的）。
// English: one pricing order for both signals and plain code lists; two copies would drift silently.
func ensureQuotesForCodes(src quoteSource, codes []string, quotes map[string]*data.StockInfo) []string {
	var missing []string
	for _, code := range codes {
		if code == "" {
			continue
		}
		if q := quotes[code]; q != nil && q.Price > 0 {
			continue
		}
		if src != nil {
			if !src.Monitoring(code) {
				src.EnsureStock(code)
			}
			if si := src.SnapshotQuote(code); si != nil && si.Price > 0 {
				quotes[code] = si
				continue
			}
			if si, err := src.Quote(code); err == nil && si != nil && si.Price > 0 {
				quotes[code] = si
				continue
			}
		}
		missing = append(missing, code)
	}
	return missing
}

// SetFetcher 设置 5s 实时行情采集器（近实时打分循环的快照来源）。
func (e *Engine) SetFetcher(f *data.Fetcher) {
	e.mu.Lock()
	e.fetcher = f
	e.mu.Unlock()
}

// quoteStalenessMs §WS-C 行情新鲜度（毫秒）：fetcher 未配置时返回 -1（对应风险闸 fail-open）。
// English: §WS-C quote staleness in ms; -1 when no fetcher is configured (the risk gate fails open).
func (e *Engine) quoteStalenessMs(code string) int64 {
	if e.fetcher == nil {
		return -1
	}
	return e.fetcher.StalenessMs(code)
}

// snapshotQuotes 返回 fetcher 最近一轮 5s 实时行情快照（map: code → quote），
// 供 syncMessages 等服务直接把最新价/涨跌幅带进消息中心；fetcher 未配置时返回 nil。
func (e *Engine) snapshotQuotes() map[string]*data.StockInfo {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return nil
	}
	if snap := f.Snapshot(); snap != nil {
		return snap.Stocks
	}
	return nil
}

// updateHotPool 将验证通过的板块成分股并入 5s 实时监控池。
// 热点股随板块轮换替换（上限 60 由 Fetcher 内部裁剪），缺失板块验证结果时保留原热点。
func (e *Engine) updateHotPool(bull, bear []sector_agent.VerifiedSector) {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return
	}
	// 把做多/做空板块的成分股并入热点池（供后续行情轮询与现价刷新）。
	set := make(map[string]bool)
	for _, sec := range bull {
		for _, code := range sec.Stocks {
			set[code] = true
		}
	}
	for _, sec := range bear {
		for _, code := range sec.Stocks {
			set[code] = true
		}
	}
	if len(set) == 0 {
		return // 本轮无验证通过的板块，保持原热点不变
	}
	// 去重后整池替换写入监控池（UpdateHotStocks 内部保证 5s 轮询窗口一致）。
	stocks := make([]string, 0, len(set))
	for code := range set {
		stocks = append(stocks, code)
	}
	f.UpdateHotStocks(stocks)
	log.Printf("[engine] 热点池更新: %d 只板块成分股入 5s 实时池", len(stocks))
}
