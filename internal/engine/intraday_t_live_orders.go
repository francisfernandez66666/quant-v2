// intraday_t_live_orders.go：自 intraday_t_live.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package engine

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// ── 2 开新腿判定链（step0 → step9）──────────────────────────────────────────────────

// openPass 逐只实盘持仓走一遍判定链；任一步不过就留痕并结束本票本轮（§8.4.6）。
func (r *tLiveRound) openPass() {
	codes := make([]string, 0, len(r.positions))
	for code := range r.positions {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		dir, qty, block := r.openPlan(code)
		if block != "" {
			step, rest := splitTLStep(block)
			r.st.noteBlock(step, rest, code)
			continue
		}
		if qty < tLMinBaseKeep {
			r.st.noteBlock("step7", "额度截断后不足 1 手", code)
			continue
		}
		r.openLeg(code, dir, qty)
	}
}

// openPlan 返回 (方向, 计划股数, "stepN 原因")；原因为空串表示允许开腿。
func (r *tLiveRound) openPlan(code string) (string, int, string) {
	pos, ok := r.positions[code]
	if !ok || pos.Qty <= 0 {
		return "", 0, "step0 无持仓"
	}
	if r.st.openRoundsForCode(code) != nil {
		return "", 0, "step1 该票已有在途腿（两腿串行：配对先于新开，绝不叠腿）"
	}
	// 锚点前置（§8.4.5）：没有锚点时止盈/止损基准会回落到摊薄成本，T 腿一成交就拖走风控参数线。
	// 实盘侧只有 anchor_price 一列、没有 anchor_source 列，故成本回落档无法在此辨识（已在交付说明里上报）。
	// 锚点前置（§8.4.5）：光有 anchor_price>0 不够，来源必须是**可证**那一档。
	// none/空值一律不开腿——否则"用一个不存在的基准"就从实盘侧绕回来了
	// （纸面侧同判据是 paper.Position.AnchorTicket，两边各一份、门禁 §127 锁字面量一致）。
	// cost_fallback 自 2026-11-18 owner 裁决起放行：物理机上没有首买成交可证的持仓，
	// 坚持只认 first_buy_order 会让 T 腿永远开不了（代价＝锚点可能随加仓漂移，已接受）。
	if pos.AnchorPrice <= 0 || !pos.AnchorTicket() {
		return "", 0, fmt.Sprintf("step0 锚点不可证(anchor_price=%.4f source=%q)：无基准来源不得开 T（T 腿不许改动卖出裁决基准）",
			pos.AnchorPrice, orDashSource(pos.AnchorSource))
	}
	q := r.quotes[code]
	if q == nil || q.Price <= 0 {
		return "", 0, "step0 无实时价（fail-closed）"
	}
	v, okV := data.VWAPOf(q)
	if !okV {
		return "", 0, fmt.Sprintf("step0 分时均线不可信(Volume=%.0f Amount=%.0f)，不做 T 也不回落成本口径", q.Volume, q.Amount)
	}
	price := q.Price
	dev := (price - v) / v * 100
	buyDir := r.p.BuyFirst && dev <= -r.p.VWAPDevPct
	sellDir := r.p.SellFirst && dev >= r.p.VWAPDevPct
	if !buyDir && !sellDir {
		return "", 0, fmt.Sprintf("step4 现价相对分时均线只偏 %.2f%%，未达偏离门 ±%.2f%%", dev, r.p.VWAPDevPct)
	}
	// 方向门（step0）：正 T 新增敞口 ⇒ 环境门 + 大盘急跌门；反 T 减敞口 ⇒ 弱环境门 + 当日总量帽。
	if buyDir {
		if r.p.MinMarketScale > 0 && r.p.MarketFactor < r.p.MinMarketScale {
			return "", 0, fmt.Sprintf("step0 正T环境门 MF=%.3f<%.2f", r.p.MarketFactor, r.p.MinMarketScale)
		}
		if r.p.MarketPlungePct < 0 && r.p.IndexChangePct <= r.p.MarketPlungePct {
			return "", 0, fmt.Sprintf("step0 大盘急跌 %.2f%% ≤ %.2f%%，停正T", r.p.IndexChangePct, r.p.MarketPlungePct)
		}
	}
	if sellDir {
		if r.p.MarketFactor < r.p.SellEnvMinMarketScale {
			return "", 0, fmt.Sprintf("step0 反T环境门 MF=%.3f<%.2f（极端弱势不做T）", r.p.MarketFactor, r.p.SellEnvMinMarketScale)
		}
		if why := r.sellCapWhy(); why != "" {
			return "", 0, "step0 " + why
		}
	}
	if why := r.liquidityBlock(code, q); why != "" {
		return "", 0, "step0.5 " + why
	}
	// §W-09 量能门：位置在流动性前置之后、跨账号互斥之前——它与流动性前置是同一类
	// （"这只票今天适不适合做 T"），而互斥是合规红线，归因顺序上先报适配性、再报红线。
	// 形态门在 canOpen 那条链上（全市场一票否决），不在这里。
	if why := r.volumeBlock(code); why != "" {
		return "", 0, "step0.6 " + why
	}
	// 跨账号同码反向互斥（§8.4.5 对手方不变量，合规红线：对敲不申请、不做）。
	if r.readers.oppositeLeg != nil {
		if blocked, why := r.readers.oppositeLeg(r.uid, code, dirOf(buyDir, sellDir), r.day); blocked {
			return "", 0, "step1.5 " + why
		}
	}
	if r.p.MaxRounds > 0 {
		if used := r.st.tRoundCountFor(code); used >= r.p.MaxRounds {
			return "", 0, fmt.Sprintf("step2 单码当日回转次数已满(%d/%d)", used, r.p.MaxRounds)
		}
	}
	if tLHM(r.now) >= r.p.LastOpenHM {
		return "", 0, fmt.Sprintf("step3 已过最后开腿时刻 %s（只配对/收摊，不开新的半态腿）", r.p.LastOpenHM)
	}
	if tLInCooling(r.now, r.p.OpenCoolingMin) {
		return "", 0, "step3 开盘冷静期内（分时均线样本不足，V 与现价几乎重合）"
	}
	if why := r.intradayBlock(code, q, v); why != "" {
		return "", 0, "step4 " + why
	}
	if why := r.vminBlock(code, v); why != "" {
		return "", 0, "step4 " + why
	}
	if why := r.signalBlock(code, price, v); why != "" {
		return "", 0, "step5 " + why
	}
	if r.readers.strategicBusy != nil && r.readers.strategicBusy(code) {
		return "", 0, "step6 该股有未执行战略裁定/战略在途单，T 让路（§8.7）"
	}
	dir, qty, why := r.quota(code, pos, q, v, buyDir, sellDir)
	if why != "" {
		return "", 0, "step7 " + why
	}
	return dir, qty, ""
}

func dirOf(buy, sell bool) string {
	if buy {
		return tLDirBuy
	}
	if sell {
		return tLDirSell
	}
	return ""
}

// sellCapWhy 当日反 T 卖腿市值总量帽（分母 min(总资产, 持仓市值)，六轮 T6-2）：
// 与 CurStrat 同一批读数，不另取快照——两个来源不同会让帽的松紧随读取时点漂。
func (r *tLiveRound) sellCapWhy() string {
	if r.p.IntradaySellCapTotalPct <= 0 {
		return ""
	}
	if r.capBase <= 0 {
		return "反T总量帽分母不可得，按不过处理"
	}
	limit := r.capBase * r.p.IntradaySellCapTotalPct / 100
	if remain := limit - r.st.sellFirstNotional(r.day); remain <= 0 {
		return fmt.Sprintf("当日反T卖腿市值已达总量帽 %.0f（分母 min(总资产,持仓市值)=%.0f），不再开卖腿", limit, r.capBase)
	}
	return ""
}

// liquidityBlock 流动性前置（§8.4.4b）：任一读数不可得**按不过处理**。
func (r *tLiveRound) liquidityBlock(code string, q *data.StockInfo) string {
	p := r.p
	if p.MinAmountWan > 0 {
		if q.Amount <= 0 {
			return "当日成交额读数不可得，按不过处理"
		}
		if w := q.Amount / 10000.0; w < p.MinAmountWan {
			return fmt.Sprintf("当日成交额 %.0f 万 < %.0f 万", w, p.MinAmountWan)
		}
	}
	if floor := p.TurnoverFloorPct(q); floor > 0 {
		if q.Turnover <= 0 {
			return "换手率读数不可得，按不过处理"
		}
		if q.Turnover < floor {
			return fmt.Sprintf("换手率 %.2f%% < %.2f%%", q.Turnover, floor)
		}
	}
	if strings.Contains(strings.ToUpper(q.Name), "ST") {
		return "ST/退市整理股不做日内回转（风险警示/退市整理 + 停牌风险，止损通道随时关门）"
	}
	if p.MinListedDays > 0 {
		if r.readers.stockMeta == nil {
			return "上市天数无源（未接 stockMeta），按不过处理"
		}
		days, isST, ok := r.readers.stockMeta(code)
		if isST {
			return "ST 股不做日内回转"
		}
		if !ok || days <= 0 {
			return "上市天数读数不可得，按不过处理"
		}
		if days < int(p.MinListedDays) {
			return fmt.Sprintf("上市 %d 天 < %.0f 天（次新股日内振幅常超 10%%，振幅门形同不设）", days, p.MinListedDays)
		}
	}
	return ""
}

// intradayBlock 日内位置：振幅门 → 近极值带 → 涨/跌停距离（偏离门已在方向判定里过）。
func (r *tLiveRound) intradayBlock(code string, q *data.StockInfo, v float64) string {
	p := r.p
	base := q.PrevClose
	if base <= 0 {
		base = q.Close
	}
	if base <= 0 || q.High <= 0 || q.Low <= 0 || q.High < q.Low {
		return "日内 High/Low/PrevClose 读数不完整"
	}
	if amp := (q.High - q.Low) / base * 100; amp < p.MinAmplitudePct {
		return fmt.Sprintf("当日振幅 %.2f%% < 门槛 %.2f%%（振幅不够就走不完价差，开了也配不上对）", amp, p.MinAmplitudePct)
	}
	dev := (q.Price - v) / v * 100
	if dev < 0 && q.Price < q.Low*(1+p.NearExtremePct/100) {
		return "正T位置门：现价已砸到日内低点附近，不接正在砸向低点的刀"
	}
	if dev > 0 && q.Price < q.High*(1-p.NearExtremePct/100) {
		return "反T位置门：涨过又回落过半，不在近高点区，不做半山腰卖"
	}
	if p.LimitDistancePct > 0 {
		lp := paper.LimitUpPct(code, q.Name)
		if lp <= 0 {
			// §DRAGON-UPSTOP-FIX：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%）；
			// 仅板宽异常（lp<=0）时防御性 fail-closed，本轮不做 T。
			return "板宽不可得：距涨跌停门无法判定，本轮不做 T"
		}
		up := tLRound2(base * (1 + lp/100))
		down := tLRound2(base * (1 - lp/100))
		if up > 0 && q.Price >= up*(1-p.LimitDistancePct/100) {
			return "逼近涨停：反T卖腿可能封板、正T也买不进，本票本轮不做"
		}
		if down > 0 && q.Price <= down*(1+p.LimitDistancePct/100) {
			return "逼近跌停：正T买腿买得到也卖不掉，本票本轮不做"
		}
	}
	return ""
}

// vminBlock 分钟链一致性校验（§8.4.1 校验腿）：两个读数不一致时至少有一个不可信，不动资金。
// 分钟链自己取不到只降级、不拦——它不该成为日内操作的新单点依赖。
func (r *tLiveRound) vminBlock(code string, v float64) string {
	if r.readers.minuteBasis == nil || v <= 0 {
		return ""
	}
	vm, ok := r.readers.minuteBasis(code)
	if !ok || vm <= 0 {
		return ""
	}
	if dev := math.Abs(vm-v) / v * 100; dev > r.p.VWAPCheckTolPct {
		return fmt.Sprintf("分时均线校验不一致：主源%.3f vs 分钟链%.3f 偏差%.2f%%>%.2f%%", v, vm, dev, r.p.VWAPCheckTolPct)
	}
	return ""
}

// signalBlock 信号侧（§8.4.2）：正 T 要新且活跃的买入信号；反 T 是否决门（有卖出裁决或贴着止盈止损线就不做）。
// 两侧语义刻意相反：正 T 缺信号＝不作为（安全），反 T 缺信号＝照做（减敞口）。
func (r *tLiveRound) signalBlock(code string, price, v float64) string {
	dev := (price - v) / v * 100
	if dev < 0 {
		if !r.p.BuyFirst {
			return "正T方向未开（t.mode）"
		}
		if r.readers.newBuySignal == nil {
			return "正T需要活跃买入信号，但未接 newBuySignal 回调（不作为）"
		}
		id, ok := r.readers.newBuySignal(code, r.st.lastRoundEndedAtOf(code, tLDayStart(r.now)))
		if !ok {
			return "无候选 B 口径的新活跃买入信号（老信号不许反复低吸）"
		}
		if r.st.signalConsumed(id) {
			return "该信号已被本账 T 腿消费（§8.4.3 一次性消费）"
		}
		if r.e != nil && r.e.tStrategicConsumed(id) {
			return "该信号已被战略买单消费，同一判断不买第二次"
		}
		return ""
	}
	if !r.p.SellFirst {
		return "反T方向未开（t.mode）"
	}
	if r.readers.activeSellVerdict != nil && r.readers.activeSellVerdict(code) {
		return "反T否决：已有活跃卖出裁决，交给信号执行（§8.7）"
	}
	if r.readers.stopLineDistance == nil {
		return "反T否决门未接线（无 stopLineDistance 回调），宁可不 T"
	}
	d, ok := r.readers.stopLineDistance(code, price)
	if !ok {
		return "反T否决：止盈/止损线距离读数不可得，按否决处理（fail-closed）"
	}
	if d < r.p.StopGuardPct {
		return fmt.Sprintf("反T否决：距止盈/止损线 %.2f%% < %.2f%%（止盈止损优先于做T）", d, r.p.StopGuardPct)
	}
	return ""
}

// quota 额度门（§8.3 的 T 侧公式）：单票 50% 帽 / T 仓额度 / T 可用现金 / 底仓可卖量 / 留一手。
func (r *tLiveRound) quota(code string, pos store.RealPosition, q *data.StockInfo, v float64, buyDir, sellDir bool) (string, int, string) {
	price := q.Price
	if price <= 0 {
		return "", 0, "无有效现价"
	}
	capPct := r.p.CapPct
	if r.tPoolActive {
		capPct *= r.tQuotaScale // Σ单票申请额度超出池时等比缩，T 腿优先
	}
	capQty := tLLotFloor(paper.T0Cap(pos.Qty, capPct/100.0))
	if capQty < tLMinBaseKeep {
		return "", 0, fmt.Sprintf("单票 T 帽（%.0f%%）不足 1 手", capPct)
	}
	// 账户级硬帽：开关开时取 T 池剩余（已扣黄金与在途腿）；关时走旧 TQ 公式，
	// 但比值一律取纯市场因子 MarketFactor（不含 riskBudgetCap/账户回撤，§MARKET-SCALE-ACCOUNT-CAP）。
	tqQty := 0
	if r.tPoolActive {
		tqQty = tLLotFloor(int(r.tPoolRemain / price))
	} else if mf := math.Min(r.p.MarketFactor, 1.0); mf < 1 {
		tqQty = tLLotFloor(int((r.total * (1 - mf)) / price))
	}
	if buyDir {
		// T 可用现金 = 可用现金 − 战略剩余空间 − 反 T 冻结专款：先给战略留足，剩下的才是 T 的。
		cashT, why := r.cashForT()
		if why != "" {
			return "", 0, why
		}
		qty := tLMinLot(capQty, tqQty, tLLotFloor(int(cashT/(price*(1+r.p.FeeBufferPct/100)))))
		if qty < tLMinBaseKeep {
			return "", 0, fmt.Sprintf("正T额度截到 %d 股（单票帽 %d / TQ %d / 现金可负担额度后不足 1 手）",
				qty, capQty, tqQty)
		}
		// 配对前提：当日买入的机动仓 T+1 不可卖，第二腿只能卖原有底仓 ⇒ 底仓可卖量必须覆盖本腿，
		// 否则开出来就是一条注定配不上的半态腿（§8.2「底仓可卖量不足即半态」）。
		sellable := r.db.BuyableQtyForUserSell(r.uid, pos.TsCode, r.dash)
		if sellable < qty {
			return "", 0, fmt.Sprintf("底仓可卖量 %d < 计划买腿 %d（T+1 下配不上对，不开半态腿）", sellable, qty)
		}
		return tLDirBuy, qty, ""
	}
	// 反 T 卖腿：留一手（≥1 手）+ 卖后 ≥50% 原持仓 + 单票 50% 帽 + T 仓额度 TQ + 当日总量帽余量。
	// TQ 同样约束卖腿（§8.1 表：MS=1.0 时"反 T 也无额度"）——回转的两条腿是同一笔机动额度，
	// 只给买腿上帽会让"满仓市"里还能高抛底仓、把 T 变成第二条减仓通道。
	maxSell := capQty
	if tqQty <= 0 {
		return "", 0, fmt.Sprintf("T 仓额度为 0（MF=%.2f 已达目标仓位上限），两向都不开回转", r.p.MarketFactor)
	}
	// 依次收紧卖腿上界：T 仓额度、留 50% 原持仓、留一手、当日总量帽、底仓可卖量。
	if tqQty < maxSell {
		maxSell = tqQty
	}
	if keep := tLLotFloor(pos.Qty * tLSellKeepPositionPct / 100); keep < maxSell {
		maxSell = keep
	}
	if halfKeep := pos.Qty - tLMinBaseKeep; halfKeep < maxSell {
		maxSell = halfKeep
	}
	if r.p.IntradaySellCapTotalPct > 0 && r.capBase > 0 {
		remain := r.capBase*r.p.IntradaySellCapTotalPct/100 - r.st.sellFirstNotional(r.day)
		if byCap := tLLotFloor(int(remain / price)); byCap < maxSell {
			maxSell = byCap
		}
	}
	sellable := r.db.BuyableQtyForUserSell(r.uid, pos.TsCode, r.dash)
	if sellable < maxSell {
		maxSell = sellable
	}
	qty := tLLotFloor(maxSell)
	if qty < tLMinBaseKeep {
		return "", 0, fmt.Sprintf("反T额度截到 %d 股（留一手+卖后≥50%%原持仓+单票帽+总量帽余量）", qty)
	}
	return tLDirSell, qty, ""
}

// prepareTPool 开关打开时把账户级 T 池与单票额度仲裁一次算好（owner 18:1x/18:58）。
//
// 三层结构：T仓 = A − max(D,S)（book.TPoolRoomOf 单点）；黄金战略额度先从池里扣
// （T 腿优先）；剩下按 Σ单票申请额度缩放，保证 Σ批准的 T 额度 + 黄金战略额度 ≤ T仓。
// 任何读数不可得都 fail-closed：tPoolBlocked 非空 ⇒ 本轮不开腿，绝不按 0 额度放行。
func (r *tLiveRound) prepareTPool() {
	r.tQuotaScale = 1
	if r == nil || r.e == nil {
		return
	}
	sc := r.e.sizingConfigFor(r.uid)
	if !sc.TPoolIdentityEnabledOf() {
		return // 缺省关：今天的行为逐字不变
	}
	// TM/ramp 从现成的侧策略快照取（与资金帧读数同源），MS 用本轮 T 参数的同一份读数；
	// 不在这里再触发一次 regime 装配（那会让"只算额度"依赖行情链路，夹具里也无法验）。
	side := r.e.SidePolicySnapshot()
	r.tPoolActive = true
	// §PATTERN-TPOOL：StratNet 取 T 轮自己的那一个出口（与 fundsTargetCurRoom 同一组输入），
	// 形态战法买得越多，这里算出的池越小 ⇒ 下一轮 tqQty 自动下降，不需要新增任何额度字段。
	_, curStrat, _, _ := r.targetCurRoom()
	// T 池只认纯市场因子 MarketFactor（账户回撤/riskBudgetCap 不进 T 池）。
	r.tPool = book.TPoolRoomOf(book.TPoolInput{
		Total: r.total, Ceiling: sc.MaxTotalPositionPct, MS: r.p.MarketFactor,
		TM:     signalctl.TargetMultiplierForIntent(side, "new"),
		Ramp:   signalctl.SideTimeRamp(side, r.now),
		BuyLeg: r.book.BuyLegValue, SellLeg: r.book.SellLegValue,
		StratNet: curStrat,
	})
	// 黄金战略额度：持仓市值 + 黄金在途买单（剔黄金 T 腿），与 fundsTargetCurRoom 的 cur 同口径。
	for code, pos := range r.positions {
		if pos.Qty <= 0 || assetclass.SpecOf(code, pos.Name).Class != assetclass.ClassGoldETF {
			continue
		}
		r.tPoolGold += r.prices[code] * float64(pos.Qty)
	}
	pend, err := r.db.PendingBuys(r.uid, r.dash)
	if err != nil {
		// 在途买单读不到就 fail-closed 阻断本轮 T 池仲裁，不拿不完整资金口径放行。
		r.tPoolBlocked = "T 池仲裁：黄金在途买单读不到（fail-closed）"
		return
	}
	for _, pb := range pend {
		if pb.IntradayT || assetclass.SpecOf(pb.Code, "").Class != assetclass.ClassGoldETF {
			continue
		}
		r.tPoolGold += pb.Price * float64(pb.Remain)
	}
	remain := r.tPool - r.tPoolGold - r.book.BuyLegValue
	if remain < 0 {
		remain = 0
	}
	r.tPoolRemain = remain
	capPct := r.p.CapPct
	if capPct <= 0 {
		capPct = 50
	}
	sum := 0.0
	for code, pos := range r.positions {
		if pos.Qty > 0 {
			sum += r.prices[code] * float64(pos.Qty) * capPct / 100
		}
	}
	if sum > remain {
		if sum <= 0 {
			r.tPoolBlocked = "T 池仲裁：单票申请额度不可得（fail-closed）"
		} else {
			r.tQuotaScale = remain / sum
		}
	}
}

// cashForT T 可用现金（§8.3）：可用现金 − 战略剩余空间 − 反 T 冻结专款。
func (r *tLiveRound) cashForT() (float64, string) {
	if !r.cashOK {
		return 0, "可用资金口径不可得（fail-close）"
	}
	room := r.strategicRoom()
	cashT := r.cash - room - r.book.FrozenCash
	if cashT < 0 {
		cashT = 0
	}
	// §B11：账户级 T 池是第二道硬帽（T 腿优先，黄金已先扣），与现金闸取小。
	if r.tPoolActive && cashT > r.tPoolRemain {
		cashT = r.tPoolRemain
	}
	if cashT < r.p.FeeBufferPct {
		return 0, fmt.Sprintf("T 可用现金 %.0f 不足 1 手（战略剩余空间 %.0f 与反 T 冻结专款 %.0f 优先）",
			cashT, room, r.book.FrozenCash)
	}
	return cashT, ""
}

// strategicRoom 目标剩余空间（Room）：total×min(MS,天花板) − 战略当前仓位。
// 与 dynamicBuyQty 同一套口径（正 T 买腿剔除、反 T 卖腿加回），但这里只要 Room 这个数——
// 不调 dynamicBuyQty 是因为它含"单笔基准 10%×SS"与行业/单票额度，那是战略建仓的帽，
// T 腿刻意不占它（§8.3 隔离纪律 1），拿来缩 T 腿会把日内手法当成第二套战略预算。
func (r *tLiveRound) strategicRoom() float64 {
	_, _, room, _ := r.targetCurRoom()
	return room
}

// targetCurRoom 目标 / 战略当前 / 剩余（一次算出，供 T 可用现金与「今日资金」读数共用）。
//
// 为什么抽出来：同一个式子若在 strategicRoom 和资金帧里各写一遍，某天调了 T 腿净额口径
// 就会出现"资金卡显示剩余 3 万、T 腿按剩余 2 万算"的双账；抽成一个出口后，
// 面板看到的和开腿用的是同一组数。
// 返回 ok=false 表示在途委托读数不可得（此时 room 仍按"只算持仓"给保守值，调用方自行决定是否动钱）。
func (r *tLiveRound) targetCurRoom() (target, cur, room float64, ok bool) {
	sc := r.e.sizingConfigFor(r.uid)
	ceiling := sc.MaxTotalPositionPct
	pend, err := r.db.PendingBuys(r.uid, data.TradingDayDate(r.now))
	if err != nil {
		// 在途读不到时不放大 T 额度，也不把战略空间当已花（与旧 strategicRoom 同口径）：
		// 这一分支**不套 T 腿净额**（旧实现是提前 return，腿净额在其后），保持口径逐字不变。
		target, cur, room, _ = fundsTargetCurRoom(r.total, r.p.MarketScale, ceiling, r.positions, r.prices, nil, tLiveBook{})
		return target, cur, room, false
	}
	return fundsTargetCurRoom(r.total, r.p.MarketScale, ceiling, r.positions, r.prices, pend, r.book)
}

// ── 开腿与落账 ────────────────────────────────────────────────────────────────────────

// openLeg 登记回转并下第一腿。
//
// **先落账后下单**：状态账本是"意图"，orders/fills 是"事实"；反过来会在"下单已受理、落账前崩溃"
// 的窗口里留下一条没人认领的委托。先落账的代价是可能留下幽灵 open，而那条路径有对账收敛（锁 13）。
// 同步下单被明确拒绝时立刻标终态（不留半态）；异步排队时保持 open，由下一轮对账裁定。
func (r *tLiveRound) openLeg(code, dir string, qty int) {
	// B1 时延读数：判定时刻＝进入开腿落账；"委托落库"在本层只能观察到受理（异步队列入队或网关返回），
	// 柜台真正入库的时刻在网关侧不可观测——这里记的是**我们能诚实拿到的那一段**，注释同源。
	decidedAt := time.Now()
	pos := r.positions[code]
	q := r.quotes[code]
	price := q.Price
	v, _ := data.VWAPOf(q)
	vmin := 0.0
	if r.readers.minuteBasis != nil {
		vmin, _ = r.readers.minuteBasis(code) // 取不到留 0：记录里 0 就是"没有校验读数"，不伪造
	}
	if r.st.hasOpenRound(code) {
		// 双保险：判定链已经查过一次，这里再查一次是因为开腿与配对之间可能已被别的轮次插入。
		// 命中即记阻断并返回，避免同一票并发开出第二条腿。
		r.st.noteBlock("step1", "并发下该票已有在途腿", code)
		return
	}
	seq := r.st.tRoundCountFor(code) + 1
	id := fmt.Sprintf("%s%s:%s:%s:%d", tLKeyPrefix, code, dir, r.day, seq)
	rnd := &TRoundLive{
		ID: id, Day: r.day, Code: code, Name: q.Name, Dir: dir, Status: tLStatusOpen, Qty: qty,
		AnchorPrice:    pos.AnchorPrice,
		BaseQty:        pos.Qty,
		UsedSignalID:   "",
		VWAP:           tLRound3(v),
		Vmin:           tLRound3(vmin),
		DevPct:         tLRound2((price - v) / v * 100),
		High:           q.High,
		Low:            q.Low,
		AmplitudePct:   tLRound2(r.amplitudePct(q)),
		AmountWan:      tLRound2(q.Amount / 10000),
		TurnoverPct:    tLRound2(q.Turnover),
		MarketScaleAt:  r.p.MarketScale,
		MarketFactorAt: r.p.MarketFactor,
		OpenedAt:       r.now.Format(time.RFC3339),
		// B1：决策价与参与率在开腿瞬间落库。参与率分母＝**当时已累计**的当日成交额（q.Amount），
		// 不是全天量——盘中的"全天量"是未来数据，用它当分母会系统性低估参与率。
		DecisionPrice: tLRound4(price),
	}
	// §SIGNAL-ATTRIBUTION（R15）：量比只服务展示，不参与本层判定（准入判据在 rules_t 的
	// t_vol_ratio_max）。读不到就留 0，序列化时 omitempty 自然消失。
	if r.p.VolRatio != nil {
		if ratio, ok := r.p.VolRatio(code); ok && ratio > 0 {
			rnd.VolRatio = tLRound2(ratio)
		}
	}
	if q.Amount > 0 {
		rnd.ParticipationPct = tLRound4(price * float64(qty) / q.Amount * 100)
	}
	if dir == tLDirSell {
		// 冻结回购专款 = 现价×量 + 费用缓冲：买回价高于卖价时也要有钱等着，
		// 否则"尾盘有信号却不回补"会变成现金不足造成的半态，而不是一次决策（评审 P1-1）。
		buf := r.p.FeeBufferPct
		if buf <= 0 {
			buf = tLFeeBufferPctDefault
		}
		rnd.FrozenCash = tLRound2(float64(qty) * price * (1 + buf/100))
	} else if r.readers.newBuySignal != nil {
		// 正 T 开腿即消费信号（一次性消费，§8.4.3 ①）；反 T 由规则发起，不占信号。
		if id2, ok := r.readers.newBuySignal(code, r.st.lastRoundEndedAtOf(code, tLDayStart(r.now))); ok {
			rnd.UsedSignalID = id2
		}
	}
	if err := r.st.put(rnd); err != nil {
		log.Printf("%s 回转落账失败 %s：%v（不落账不下单）", tLLogTag, id, err)
		return
	}
	log.Printf("%s 开腿 %s %s(%s) %d股@%.2f 底仓%d股 V=%.3f Vmin=%.3f 偏差%.2f%% 振幅%.2f%% 成交额%.0f万 换手%.2f%% MS=%.3f MF=%.3f 信号=%s 冻结=%.0f",
		tLLogTag, id, dir, q.Name, qty, price, pos.Qty, v, vmin, rnd.DevPct, rnd.AmplitudePct,
		rnd.AmountWan, rnd.TurnoverPct, r.p.MarketScale, r.p.MarketFactor, orDashTL(rnd.UsedSignalID), rnd.FrozenCash)

	var err error
	if dir == tLDirBuy {
		err = r.buyLeg(rnd, id, qty, price, "正T买入腿")
	} else {
		_, err = r.sellLeg(pos, qty, id, price, "反T卖出腿（高抛）")
	}
	// 判定 → 委托受理的毫秒（无论成否都记：被拒的时延同样是执行链路的读数）。
	rnd.LatencyMs = int(time.Since(decidedAt).Milliseconds())
	if err != nil {
		// 开腿被拦 ⇒ 不留半态：立即标终态并释放冻结款（§8.4.6 step8「被拦 → 不开，不留半态」）。
		// 不重试、不换键重放：重试就是同一判断买/卖两次，换键重放则绕过了 orders 唯一键这层去重。
		r.st.noteBlock("step8", "开腿被拒: "+err.Error(), code)
		r.finish(rnd, tLStatusUnwound, "开腿被拦（不留半态）："+err.Error())
		return
	}
	// 时延是下单之后才有的读数：补一次落盘（覆盖率上 fail-open——时延丢了不影响判定，
	// 但丢了"这一腿从判定到受理用了多久"这个证据，滑点归因就少一半）。
	if perr := r.st.put(rnd); perr != nil {
		log.Printf("%s 时延读数落盘失败 %s：%v", tLLogTag, id, perr)
	}
	if dir == tLDirBuy && rnd.UsedSignalID != "" && r.e != nil {
		r.e.tMarkTConsumed(rnd.UsedSignalID)
	}
}

func (r *tLiveRound) amplitudePct(q *data.StockInfo) float64 {
	base := q.PrevClose
	if base <= 0 {
		base = q.Close
	}
	if base <= 0 || q.High < q.Low {
		return 0
	}
	return (q.High - q.Low) / base * 100
}

// buyLeg 买腿下单：与战略买入同一条队列、同一套幂等键（orders.signal_id 唯一键）。
// IntradayT=true 让集中度按净额计（§8.11 / W8-A：复核在 risk 层，本层不重复实现）；
// Strategy 留空＝T 是执行手法不是战法（Q12），因此不进白名单判定、不进战法统计。
func (r *tLiveRound) buyLeg(rnd *TRoundLive, key string, qty int, price float64, why string) error {
	orderPrice := tLRound2(price + tLTick) // 现价 + 1 个最小变动价位（§C2 方案 C：保成交优先）
	cfg := r.ctrl.Config()
	// VWAP 四列按"有就记、没有留空"的姿势装配（与战略买入同口径）：缺失时保持 0/空，
	// 绝不为了"看着有数"把现价写进 market_vwap——那会把灰度期的 VWAP 归因变成假证据。
	vwap, vwapOK := data.VWAPOf(r.quotes[rnd.Code])
	vwapSource, vwapAsOf := "", ""
	if vwapOK {
		vwapSource = "quote"
		vwapAsOf = r.now.Format(time.RFC3339)
	}
	req := trading.OrderRequest{
		SignalID:  key,
		Code:      withSuffix(rnd.Code),
		Name:      rnd.Name,
		Side:      trading.SideBuy,
		PriceType: "limit",
		Price:     orderPrice,
		Qty:       qty,
		Amount:    float64(qty) * orderPrice,
		CreatedAt: r.now.Format(time.RFC3339),
		// 资金口径不可得时上游已 fail-closed（canOpen=false / 尾盘买回走许可判定），这里只补新鲜度留痕。
		StalenessMs:          r.e.quoteStalenessMs(rnd.Code),
		CurrentPrice:         price,
		PrevClose:            tLPrevCloseOf(r.quotes[rnd.Code]),
		MarketVWAP:           vwap,
		VWAPSource:           vwapSource,
		VWAPAsOf:             vwapAsOf,
		SignalVWAPPremiumPct: tLPremiumPct(orderPrice, vwap, vwapOK),
		// §DYN-SIZE-v3 同姿势：动态预算已把额度算好，旧的持仓数/每日次数/战法分配闸让位。
		DynamicBudget: true,
		// §DYN-T 批 8（不变量 12）：这一腿是日内回转，不是战略建仓——集中度按净额计（净额化的
		// 复核在 risk 层已完成，本层不重复实现也不许改它）。
		IntradayT: true,
		// §SIGNAL-ATTRIBUTION（2026-12-03）：T 腿的信号价＝本次开腿决策价（rnd.DecisionPrice 同源，
		// 都是"开腿那一刻的盘口价"）；腿类型按方向落 t_buy/t_sell，标签由持仓战法叠加。
		SignalPrice:       rnd.DecisionPrice,
		SignalKind:        store.SignalKindOf(key),
		SignalLabel:       tLLegName(rnd.Dir),
		SignalPriceSource: store.SignalPriceTDecision,
	}
	req.PriceType = tLFirstNonEmpty(cfg.PriceType, "limit")
	sig := combat_agent.Signal{ID: key, Code: rnd.Code, Name: rnd.Name, Direction: "做多", Action: "buy", Price: price}
	r.e.mu.RLock()
	ch := r.e.buyCh
	r.e.mu.RUnlock()
	if ch != nil {
		select {
		case ch <- buyTask{req: req, sig: sig}:
			log.Printf("%s %s 已入异步买单队列 %s %d股@%.2f", tLLogTag, why, key, qty, orderPrice)
			return nil
		default:
			// 队列满：与 autoPlaceScaled 的 FIX#8 同语义，宁阻塞当前轮也不丢这条腿——
			// 丢弃会让账本留下一条永远等不到回报的 open。
			log.Printf("%s 买单队列满 ⇒ 同步兜底 %s %s", tLLogTag, why, key)
		}
	}
	res, err := r.ctrl.PlaceOrder(req)
	if err != nil {
		return err
	}
	if res != nil && !res.OK {
		if strings.HasPrefix(res.Err, "duplicate") {
			// 同键当日已有委托：幂等命中＝这条腿已经报过了，按"已下"处理（不重复动钱）。
			return nil
		}
		reject := res.Err
		if reject == "" {
			reject = "网关未受理"
		}
		return fmt.Errorf("%s", reject)
	}
	log.Printf("%s %s 已报 %s %d股@%.2f order=%s", tLLogTag, why, key, qty, orderPrice, tLOrderID(res))
	return nil
}

// sellLeg 卖腿下单：复用实盘部分卖原语 sellRealPosition（不走全平 delete+冷却分支）。
// class 参数刻意不带 止损/止盈/m8 任何一个全平类名——T 腿不得进入全平类的聚合口径
// （realSoldOrOpenQtyToday 按类累加，混进去等于让一次回转吞掉当日真正的退出裁决）。
func (r *tLiveRound) sellLeg(pos store.RealPosition, qty int, key string, price float64, why string) (int, error) {
	if qty <= 0 {
		return 0, nil
	}
	placed, err := r.e.sellRealPosition(r.ctrl, pos, qty, key, price, "做T", why, true)
	if err != nil {
		return placed, err
	}
	if placed <= 0 {
		return placed, fmt.Errorf("卖出未受理（qty/price 守卫）")
	}
	return placed, nil
}

// ── 终态与「做 T 收益」 ───────────────────────────────────────────────────────────────

// finish 收尾一条当日回转：置终态、算收益、**一律释放冻结款**、落盘、打日志。
// FrozenCash 的释放是资金面的硬要求：目标仓位模型按 bookValue 扣它，
// 一条忘了释放的腿会让这笔钱在整个账户里永久"被借走"，账户系统性欠用现金。
func (r *tLiveRound) finish(rnd *TRoundLive, state, reason string) {
	if rnd.Status == tLStatusDone || rnd.Status == tLStatusUnwound || rnd.Status == tLStatusConvert {
		return // 已终态：不重复收尾（重复落盘会把 ClosedAt 与收益口径搅浑）
	}
	rnd.Status = state
	rnd.ClosedAt = r.now.Format(time.RFC3339)
	if state != tLStatusDone {
		rnd.UnwindReason = reason
	}
	if state == tLStatusDone && r.roundMatched(rnd) {
		r.fillPnl(rnd)
	}
	// B1：首腿滑点在终态补一次（成交价来自对账，开腿那一刻还没有），未成交腿留原因码。
	r.refreshSlip(rnd)
	r.markUnfilled(rnd)
	rnd.FrozenCash = 0
	if err := r.st.put(rnd); err != nil {
		log.Printf("%s 终态落盘失败 %s：%v", tLLogTag, rnd.ID, err)
	}
	net, gross := rnd.TPnlNet, rnd.TPnlGross
	log.Printf("%s 回转 %s %s(%s) 终态=%s 买%d@%.3f 卖%d@%.3f 毛%.2f 净%.2f 费用估算=%v 原因=%s",
		tLLogTag, rnd.ID, rnd.Dir, rnd.Name, state, rnd.BuyFilled, rnd.BuyPrice, rnd.SellFilled, rnd.SellPrice,
		gross, net, rnd.FeeEst, reason)
}

// fillPnl 「做 T 收益」独立口径（§8.9a / 六轮 T6-5）：
//   - 只有配平的轮算收益，converted/unwound 的仓位变更属战略侧，计进去就是把日内手法虚增成收益；
//   - q = min(买腿成交量, 卖腿成交量)，未成交部分不参与盈亏；
//   - 费用优先取券商成交回报，取不到才按纸面同公式估算并标 FeeEst=true；
//   - **不回写任何基准**：这两个数不进 EntryPrice/持仓成本，也不进卖出裁决的分母。
//
// B1（§2.2）：未成交的机会成本**绝不**进 t_pnl_net。净额公式固定为
// gross − fee_buy − fee_sell − stamp_tax；反事实只在 B2 的离线标定里估。
func (r *tLiveRound) fillPnl(rnd *TRoundLive) {
	q := rnd.BuyFilled
	if rnd.SellFilled < q {
		q = rnd.SellFilled
	}
	if q <= 0 || rnd.BuyPrice <= 0 || rnd.SellPrice <= 0 {
		return
	}
	gross := (rnd.SellPrice - rnd.BuyPrice) * float64(q)
	buyAmt := rnd.BuyPrice * float64(q)
	sellAmt := rnd.SellPrice * float64(q)
	feeBuy, feeSell, stamp, source := r.roundFee(rnd, buyAmt, sellAmt)
	rnd.QMatched = q
	rnd.TPnlGross = tLRound2(gross)
	// 先落分项、再按**分项之和**算净额：这样 |gross − 三项和 − net| < 0.01 由构造保证，
	// 判据 1 验的是"分项确实被算进去了"，而不是一个恒等式（反证：滑点置 0 时它会红）。
	rnd.FeeBuy, rnd.FeeSell, rnd.StampTax = tLRound2(feeBuy), tLRound2(feeSell), tLRound2(stamp)
	rnd.TPnlNet = tLRound2(rnd.TPnlGross - (rnd.FeeBuy + rnd.FeeSell + rnd.StampTax))
	rnd.FeeSource = source
	rnd.FeeEst = source != tLFeeSourceBroker
}

// roundFee 该轮两腿费用分项：**逐腿**取券商回报，哪条腿没有就用估算补哪条腿，
// 并在来源不一致时标 mixed——把"一条实测+一条估算"混成一个 broker 数是本批明令禁止的混算。
// 返回 (买腿佣金, 卖腿佣金, 卖腿印花税, 来源 broker/estimate/mixed)。
func (r *tLiveRound) roundFee(rnd *TRoundLive, buyAmt, sellAmt float64) (feeBuy, feeSell, stamp float64, source string) {
	first := r.fact(rnd.ID)
	pair := r.pairFact(rnd.ID)
	// 首腿／配对腿各自对应买还是卖，由方向决定（正 T 首腿买、反 T 首腿卖）。
	buyFact, sellFact := first, pair
	if rnd.Dir == tLDirSell {
		buyFact, sellFact = pair, first
	}
	// 估算腿（与 paper.buyFeeLocked/sellFeeLocked 同式）：佣金 max(额×0.025%, 5)，印花税 0.05%。
	estBuy := math.Max(buyAmt*tLCommissionRate, tLMinCommission)
	estSell := math.Max(sellAmt*tLCommissionRate, tLMinCommission)
	estStamp := sellAmt * tLStampTaxRate
	buyBroker := buyFact != nil && buyFact.hasFee
	sellBroker := sellFact != nil && sellFact.hasFee
	if buyBroker {
		feeBuy = buyFact.comm
	} else {
		feeBuy = estBuy
	}
	if sellBroker {
		feeSell, stamp = sellFact.comm, sellFact.stamp
	} else {
		feeSell, stamp = estSell, estStamp
	}
	switch {
	case buyBroker && sellBroker:
		source = tLFeeSourceBroker
	case !buyBroker && !sellBroker:
		source = tLFeeSourceEstimate
	default:
		source = tLFeeSourceMixed
	}
	if math.IsNaN(feeBuy+feeSell+stamp) || feeBuy < 0 || feeSell < 0 || stamp < 0 {
		return 0, 0, 0, tLFeeSourceEstimate
	}
	return feeBuy, feeSell, stamp, source
}

// 费用来源三态（与纸面同名，前端/日汇总按字面量读）。
const (
	tLFeeSourceBroker   = "broker"
	tLFeeSourceEstimate = "estimate"
	tLFeeSourceMixed    = "mixed"
)

// refreshSlip 用**首腿成交均价**对决策价算滑点（B1 判据 2 的数据来源）。
// 只锚首腿：配对腿由价差阈值触发，没有"判定报价"；给它编一个决策价等于把两件事焊在一起。
func (r *tLiveRound) refreshSlip(rnd *TRoundLive) {
	if rnd == nil || rnd.DecisionPrice <= 0 {
		return
	}
	px, qty := rnd.BuyPrice, rnd.BuyFilled
	if rnd.Dir == tLDirSell {
		px, qty = rnd.SellPrice, rnd.SellFilled
	}
	if qty <= 0 || px <= 0 {
		return
	}
	v := (px - rnd.DecisionPrice) / rnd.DecisionPrice * 1e4
	if rnd.Dir == tLDirSell {
		v = -v // 卖腿：成交低于决策价才是对我不利（正数）
	}
	rnd.SlipBps = tLRound2(v)
}

// markUnfilled 终态时归纳"下了单但没成交/被撤"的腿及原因码。
// **只记事实，不算机会成本**：反事实（若成交能赚多少）不可观测，只在 B2 离线标定里估（§2.2）。
func (r *tLiveRound) markUnfilled(rnd *TRoundLive) {
	if rnd == nil {
		return
	}
	first := r.fact(rnd.ID)
	pair := r.pairFact(rnd.ID)
	legs := []*tLiveLegFact{first, pair}
	rnd.Unfilled, rnd.UnfilledReason = false, ""
	for _, f := range legs {
		if f == nil || f.qty > 0 || len(f.orders) == 0 {
			continue // 没下过单不算"未成交"；成交了当然也不算
		}
		rnd.Unfilled = true
		rnd.UnfilledReason = tLUnfilledReasonOf(f)
		return
	}
}

// tLUnfilledReasonOf 从委托终态归纳原因码：canceled（撤单）/ rejected（废单）/ timeout（超时未成）/ no_fill。
// 顺序上"撤/废"优先于"超时"：一条被撤的单也是"等了很久"，但它有更具体的原因。
func tLUnfilledReasonOf(f *tLiveLegFact) string {
	for _, o := range f.orders {
		switch {
		case strings.Contains(o.Status, tLStatusCancelToken):
			return "canceled"
		case strings.Contains(o.Status, "废") || strings.Contains(o.Status, "拒"):
			return "rejected"
		}
	}
	return "timeout"
}

// ── 供判定链使用的引擎侧读数 ──────────────────────────────────────────────────────────

// strategicBusy 该票有未执行的战略裁定或在途战略买单 ⇒ T 让路（§8.7「信号执行 > 做 T」）。
// 裁定表 liveDecisions 只存非 pass 的留痕项，pass 的已经在本轮 dispatch 里被执行；
// 两种形态都要让路：前者说明"这件事还轮到执行层判"，后者说明"本轮已经在动这笔钱了"。
func (r *tLiveRound) strategicBusy(code string) bool {
	pure := pureTsCode(code)
	r.e.mu.RLock()
	for k := range r.e.liveDecisions {
		if strings.HasPrefix(k, pure+"@") {
			r.e.mu.RUnlock()
			return true
		}
	}
	r.e.mu.RUnlock()
	for key, rows := range r.ordersCache[r.day] {
		if !strings.HasPrefix(key, "buy:"+pure+":") {
			continue
		}
		for _, o := range rows {
			if tLOpenOrderStatus(o.Status) {
				return true
			}
		}
	}
	return false
}

// tLiveStopLineDistance 现价距止盈/止损线的最小距离%（反 T 否决门，实盘版）。
//
// 与纸面 tStopLineDistanceOf 同判据但取数不同：那条读 paper.Position.AnchorPrice，这条读
// real_positions.anchor_price——实盘侧的锚点与纸面账本没有任何关系，串库比串数更糟。
// 基准刻意用锚点而非成本：拿摊薄成本凑数会正中本批要修的那个洞（T 腿摊薄成本 ⇒ 判线漂移）。
func (e *Engine) tLiveStopLineDistance(uid, code string, price float64) (float64, bool) {
	if price <= 0 {
		return 0, false
	}
	e.mu.RLock()
	db := e.realStore
	e.mu.RUnlock()
	if db == nil || uid == "" {
		return 0, false
	}
	pos, err := db.RealPositionByCodeForUser(uid, withSuffix(code))
	if err != nil || pos.AnchorPrice <= 0 {
		return 0, false
	}
	slPct := e.disciplineStopLossPct(uid)
	tpPct := e.disciplineTakeProfitPct(uid)
	if slPct <= 0 && tpPct <= 0 {
		return 0, false
	}
	best := -1.0
	if slPct > 0 {
		d := (price - pos.AnchorPrice*(1-slPct/100)) / price * 100
		if d < 0 {
			d = 0 // 已破线：距离 0 ⇒ 否决门必然命中（该由裁决处理，不是由 T 处理）
		}
		best = dMin(best, d)
	}
	if tpPct > 0 {
		d := (pos.AnchorPrice*(1+tpPct/100) - price) / price * 100
		if d < 0 {
			d = 0
		}
		best = dMin(best, d)
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

// tLiveOppositeLeg 跨账号同码反向在途查询（§8.4.5 对手方不变量，合规红线：对敲不申请、不做）。
// 读不到状态时按互斥命中（fail-closed）：当前生产只有一个账号，这条落码是为了
// "以后加账号时不留未验证路径"，而不是等第二个账号出现时才现补。
func (e *Engine) tLiveOppositeLeg(selfUID, code, dir, day string) (bool, string) {
	e.mu.RLock()
	rg := e.tLiveReg
	e.mu.RUnlock()
	if rg == nil {
		return true, "跨账号回转状态不可得（无账本根目录），按互斥命中"
	}
	return rg.oppositeOpenLeg(selfUID, code, dir, day)
}

// ── 小工具 ────────────────────────────────────────────────────────────────────────────

// tLHM 北京时 HHMM（字符串比较即时间比较，与纸面同口径）。
func tLHM(t time.Time) string { return cntime.In(t).Format("1504") }

// tLDayStart 当日 09:30（候选 B "今天新出的信号才算数"的基准）。
func tLDayStart(t time.Time) time.Time {
	cst := cntime.In(t)
	return time.Date(cst.Year(), cst.Month(), cst.Day(), 9, 30, 0, 0, cst.Location())
}

// tLInCooling 开盘冷静期内（默认 9:30 起 15 分钟）：此刻 V 与现价几乎重合，偏离门失效。
func tLInCooling(t time.Time, minutes float64) bool {
	if minutes <= 0 {
		return false
	}
	return cntime.In(t).Before(tLDayStart(t).Add(time.Duration(minutes) * time.Minute))
}

// tLLotFloor 向下取整到整手；不足 1 手返回 0（两腿都必须整手，零股只能清仓卖出）。
func tLLotFloor(qty int) int {
	if qty < tLMinBaseKeep {
		return 0
	}
	return qty / tLMinBaseKeep * tLMinBaseKeep
}
