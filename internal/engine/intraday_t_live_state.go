// intraday_t_live_state.go：自 intraday_t_live.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package engine

import (
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/store"
)

// publishTFundsHeartbeat §FUNDS-TODAY（2026-10-30）：T 侧资金帧的 10s 心跳。
//
// 为什么需要：T 侧原本只在 T 轮（挂在打分主循环里）发布。2026-10-30 实测单轮打分在行情源降级时
// 可被拉到 4~15 分钟，于是 t_at 长时间不更新，卡片一直显示「T 侧读数未更新」——而 T 侧的额度/
// 在途腿/收益都是账本读数，与打分重活无关。现在构造一个**只读**的临时轮次，复用 publishTFunds
// 的同一套公式与落盘路径（不算判定、不下单），让 T 侧也按 10s 刷新。
//
// 输入来源与真实 T 轮完全同源：tParamsFor（MS/盲区）、totalAssetsOf（券商快照优先）、
// AvailableCash（30 分钟新鲜度口径）、bookValue（账本腿）、dayLedger（当日收益）。
func (e *Engine) publishTFundsHeartbeat(uid string) {
	if e == nil {
		return
	}
	if uid == "" {
		uid = e.liveOwner()
	}
	st := e.tLiveFor(uid)
	ctrl := e.QMTController()
	e.mu.RLock()
	db := e.realStore
	e.mu.RUnlock()
	if st == nil || ctrl == nil || db == nil {
		return
	}
	now := e.nowTime()
	sc := e.sizingConfigFor(uid)
	p, _, missing := e.tParamsFor(uid, sc.T, sc.ShadowOn())
	p.MissingKeyInput = missing
	quotes := e.snapshotQuotes()
	// 这一轮是**只读轮次**：它只为资金帧取数，不开腿、不撤单、不收摊，所以 force/canOpen 刻意留零值。
	// 但凡是轮次对象可能被读到的装配字段都必须填齐——2026-11-02 盘中实录：这里漏了 `ctrl`，
	// §P1（bb85a36）之后 totalAssetsOf 改走 r.ctrl.GetRealAccountFor，nil 接收器解引用把整个
	// 进程在 10s 心跳里打死，现网 130+ 次重启、整天零买入评估（打分循环从没跑到）。
	// day/dash 与两张缓存同理：`dash=""` 会让按日过滤静默返回空账（把"读不到"伪装成"当日无盈亏"），
	// nil map 一旦被写即 panic——留空等于给下一笔改动埋同一颗雷。
	r := &tLiveRound{
		e: e, uid: uid, ctrl: ctrl, db: db, st: st, p: p, now: now, quotes: quotes,
		day: cntime.DayCompactOf(now), dash: cntime.DayOf(now),
		positions:     map[string]store.RealPosition{},
		prices:        map[string]float64{},
		legFactsCache: map[string]map[string]*tLiveLegFact{},
		ordersCache:   map[string]map[string][]store.RealOrder{},
	}
	poses, err := db.RealPositionsForUser(uid)
	if err != nil {
		return // 持仓读不到：保持上一帧，不伪造
	}
	for _, pos := range poses {
		if pos.Qty <= 0 {
			continue
		}
		code := pureTsCode(pos.TsCode)
		r.positions[code] = pos
		if q := quotes[code]; q != nil && q.Price > 0 {
			r.prices[code] = q.Price
		} else if pos.CurPrice > 0 {
			r.prices[code] = pos.CurPrice
		}
	}
	r.total = r.totalAssetsOf()
	r.cash, r.cashOK = ctrl.AvailableCash()
	r.book = st.bookValue(r.prices)
	r.publishTFunds()
}

// totalAssetsOf 总资产：优先券商快照口径（与 dynamicBuyQty 同优先级），回落账本合计。
func (r *tLiveRound) totalAssetsOf() float64 {
	if acc, err := r.ctrl.GetRealAccountFor(r.uid); err == nil && acc.TotalAsset > 0 {
		r.total = acc.TotalAsset
		return r.total
	}
	if v, err := r.ctrl.TotalAssetsFor(r.uid); err == nil && v > 0 {
		r.total = v
		return r.total
	}
	return 0
}

// dayLossBlocked 熔断日判定（W8 §2.4）：risk.checkDayLoss 只拦买入，反 T 卖腿始终放行，
// 所以"熔断日两向都不开新腿"只能由编排层自己判。权益分母取不到时**按熔断日处理**——
// 少做一轮 T 是机会成本，在盲区里做日内双向操作是资损方向。
func (r *tLiveRound) dayLossBlocked() (bool, string) {
	cfg := r.ctrl.Config()
	if cfg.RiskGate.DayLossLimitPct <= 0 {
		return false, ""
	}
	pnl, err := r.db.TodayRealizedPnl(r.uid, r.dash)
	if err != nil {
		return true, fmt.Sprintf("今日已实现盈亏读数失败（按熔断日处理）：%v", err)
	}
	if pnl >= 0 {
		return false, ""
	}
	base := r.total
	if base <= 0 {
		if v, verr := r.ctrl.TotalAssetsFor(r.uid); verr == nil && v > 0 {
			base = v
		}
	}
	if base <= 0 {
		base = cfg.InitialCapital
	}
	if base <= 0 {
		return true, "已实现亏损达阈与否无法判定（权益分母不可得，按熔断日处理）"
	}
	if lossPct := -pnl / base * 100; lossPct >= cfg.RiskGate.DayLossLimitPct {
		return true, fmt.Sprintf("日内已实现亏损 %.0f = 总资产 %.2f%% ≥ 阈值 %.2f%%", -pnl, lossPct, cfg.RiskGate.DayLossLimitPct)
	}
	return false, ""
}

// ── 每轮主流程 ────────────────────────────────────────────────────────────────────────

func (r *tLiveRound) execute() {
	// 0a 跨日收敛先于一切：昨日 open 必须先与 orders/fills 对账再消费（§2.3「绝不重启后当没发生过」）。
	r.rollStaleOpen()

	// 0b 当日对账：成交真相只取 fills。对账读数取不到时本轮整体不动钱——
	// 在不知道"昨天那两条腿到底成没成"的情况下继续配对或新开，是把不确定性放大成两笔。
	if _, err := r.facts(r.day); err != nil {
		log.Printf("%s 对账读数不可得（本轮不动钱）：%v", tLLogTag, err)
		return
	}

	// 1 在途腿：先对账、再配对/收摊。**配对先于开新腿**——顺序一旦颠倒，
	// 同一轮里可能先开一条新腿又去配旧腿，两条腿时间上重叠，正是 Q13 要避开的形态。
	for _, rnd := range r.st.openRounds() {
		r.reconcile(rnd)
		if rnd.Status != tLStatusOpen {
			continue
		}
		// P3：熔断日封买回通道 ⇒ 反 T 只能转战略减仓（唯一还会改终态的规则）。
		// 撤在途委托必须**先于**转终态：否则终态写下去、委托还挂着，晚到的成交就是无主成交
		// （仓位变了，但没有一条腿认领它）。
		if state, why := r.premiseGone(rnd); state != "" {
			r.cancelOpenKeys(rnd)
			r.finish(rnd, state, why)
			continue
		}
		// 其余三个触发源（stop / verdict / regime）不在这里——它们是"提前配平"，
		// 由 pair() 内部的 accelReason 处理，不改终态语义。
		r.pair(rnd)
	}
	if !r.canOpen {
		if r.openWhy != "" {
			r.st.noteBlock("step0", r.openWhy, "")
		}
		return
	}
	// 2 开新腿判定链。
	r.openPass()

	// 3 每日总账：一天一行，落在尾盘判定时刻之后（该时刻后不再开新腿，计数已经稳定）。
	// 为什么这条不是可选项（§6.3 B 组第 19 条）：**当日 T 腿委托笔数与报撤比**是
	// "日内频繁反向会不会被券商异常交易观察"的唯一量化证据。没有这一行，灰度期只能靠肉数日志，
	// 而肉数出来的比例永远是不可复核的——本项目对"只能靠人记着的合规证据"一律不收。
	r.logDailyLedger()
}

// logDailyLedger 打一行当日 T 腿总账（每账号每日一行；跨日由账本 load 自然重置）。
// 委托笔数取 orders 表的真值（含撤后重报的每一笔），不是回转条数——两者差多少就是重报了多少次。
// English: the once-a-day ledger line; placement counts come from the orders table (re-submissions
// included), because submission volume is the compliance evidence this line exists to record.
func (r *tLiveRound) logDailyLedger() {
	// 闩在账本上而不是在轮对象上：每轮都会 new 一个 tLiveRound，挂在轮上等于每天打几十行。
	if r.st == nil || !r.force {
		return
	}
	r.st.mu.Lock()
	if r.st.ledgerLogged {
		r.st.mu.Unlock()
		return
	}
	r.st.ledgerLogged = true
	r.st.mu.Unlock()
	opened, done, unwound, converted, openNow, pnlNet, pnlGross := r.st.dayLedger()
	cost := r.st.dayCost()
	placed, canceled, filled, err := r.db.TLegOrderLedger(r.uid, r.dash)
	ratio := 0.0
	if placed > 0 {
		ratio = float64(canceled) / float64(placed) * 100
	}
	if err != nil {
		// 台账读不到不等于 0 笔：这条线本身就是证据，证据缺了必须说出来而不是填个好看的数。
		log.Printf("%s 每日总账 开腿%d 配对%d 收摊%d 转战略%d 在途%d 净%.2f 毛%.2f｜委托台账读取失败（报撤比不可得）：%v",
			tLLogTag, opened, done, unwound, converted, openNow, pnlNet, pnlGross, err)
		return
	}
	log.Printf("%s 每日总账 账号=%s 开腿%d 配对%d 收摊%d 转战略%d 在途%d 做T净=%.2f 做T毛=%.2f｜委托%d笔 撤%d笔 成交%d笔 报撤比%.1f%%｜成本 佣金买%.2f 佣金卖%.2f 印花%.2f 滑点%.2f 估算占比%.0f%% 参与率中位%.4f%% 最大%.4f%%",
		tLLogTag, r.uid, opened, done, unwound, converted, openNow, pnlNet, pnlGross,
		placed, canceled, filled, ratio,
		cost.FeeBuy, cost.FeeSell, cost.StampTax, cost.SlipCost, cost.FeeEstimateShare*100,
		cost.ParticipationPctP50, cost.ParticipationPctMax)
}

// facts 某交易日的 T 腿成交/委托索引（按前缀过滤，只捞 t0: 键）。
// 缓存到轮次：尾盘收摊要同时看今天与昨日的腿，逐票重复查会把这些查询放大成持仓数倍。
func (r *tLiveRound) facts(dayCompact string) (map[string]*tLiveLegFact, error) {
	if f, ok := r.legFactsCache[dayCompact]; ok {
		return f, nil
	}
	if len(dayCompact) != 8 {
		return nil, fmt.Errorf("回转记录的日子字段非法：%s（对账无法按日过滤）", dayCompact)
	}
	dash := dayCompact[:4] + "-" + dayCompact[4:6] + "-" + dayCompact[6:8]
	fills, err := r.db.ListFillsByDay(r.uid, dash)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*tLiveLegFact{}
	for _, f := range fills {
		key := strings.TrimSpace(f.SignalID)
		if !strings.HasPrefix(key, tLKeyPrefix) || f.Qty <= 0 {
			continue // 非 T 腿（战略/退出键）不参与回转对账；空键更不许当成"匹配一切"
		}
		acc := byKey[key]
		if acc == nil {
			acc = &tLiveLegFact{}
			byKey[key] = acc
		}
		amt := f.Amount
		if amt <= 0 {
			amt = f.Price * float64(f.Qty)
		}
		acc.qty += f.Qty
		acc.amount += amt
		acc.anyFill = true
		// 分项聚合（B1）：fills 表的 Fee 是佣金、StampTax 是印花税；任一 >0 就说明这一腿有券商口径。
		if f.Fee > 0 || f.StampTax > 0 {
			acc.comm += f.Fee
			acc.stamp += f.StampTax
			acc.fee += f.Fee + f.StampTax
			acc.hasFee = true
		}
	}
	orders, oerr := r.db.RealOrdersForUser(r.uid)
	if oerr != nil {
		return nil, oerr
	}
	bySignal := map[string][]store.RealOrder{}
	for _, o := range orders {
		key := strings.TrimSpace(o.SignalID)
		if strings.HasPrefix(key, tLKeyPrefix) {
			bySignal[key] = append(bySignal[key], o)
		}
	}
	// 两张缓存**自愈**：它们只是同一轮内的重复取数加速，缺了重建一份就行，
	// 不该因为"某个装配点漏填字段"而让 nil map 赋值 panic（2026-11-02 心跳漏 ctrl
	// 就是同一形状——那次打死的是整个进程，所以这里按"能自愈就不要炸"处置）。
	if r.ordersCache == nil {
		r.ordersCache = map[string]map[string][]store.RealOrder{}
	}
	if r.legFactsCache == nil {
		r.legFactsCache = map[string]map[string]*tLiveLegFact{}
	}
	r.ordersCache[dayCompact] = bySignal
	r.legFactsCache[dayCompact] = byKey
	// 委托行按键挂到成交事实上（同一天的键同名；跨日轮次只用自己的那天）。
	for key, rows := range bySignal {
		acc := byKey[key]
		if acc == nil {
			acc = &tLiveLegFact{}
			byKey[key] = acc
		}
		acc.orders = append(acc.orders, rows...)
	}
	return byKey, nil
}

// fact 当日某键的成交事实（无记录返回零值指针，调用方按 qty==0 判"没成交"）。
func (r *tLiveRound) fact(key string) *tLiveLegFact {
	m, err := r.facts(r.day)
	if err != nil {
		return &tLiveLegFact{}
	}
	if f, ok := m[key]; ok {
		return f
	}
	return &tLiveLegFact{}
}

// pairFact 配对腿的聚合事实：首腿用回转 ID，第二腿用 ID+":p"，撤单重报为 ":p2"…
// 全部前缀聚合，否则重报的那一截成交会凭空消失在账本里（价差算少、配对判不成）。
func (r *tLiveRound) pairFact(id string) *tLiveLegFact {
	m, err := r.facts(r.day)
	out := &tLiveLegFact{}
	if err != nil {
		return out
	}
	for k, f := range m {
		if k == id+tLPairSuffix || strings.HasPrefix(k, id+tLPairSuffix) {
			out.qty += f.qty
			out.amount += f.amount
			out.fee += f.fee
			out.comm += f.comm
			out.stamp += f.stamp
			out.hasFee = out.hasFee || f.hasFee
			out.anyFill = out.anyFill || f.anyFill
			out.orders = append(out.orders, f.orders...)
		}
	}
	return out
}

// nextPairKey 配对腿的下一个可用键：首腿成交后先试 ID+":p"，该键已有委托但被撤/废
// （零成交终态）时按 :p2、:p3 递增。刻意不复用同一键重放——orders 唯一键的放行条件
// （ResetFailedRealOrder）只覆盖"发送失败/已撤零成交"，把重报键递增资损面最小。
func (r *tLiveRound) nextPairKey(id string) string {
	base := id + tLPairSuffix
	if len(r.fact(base).orders) == 0 {
		return base
	}
	for n := 2; n < 20; n++ {
		k := fmt.Sprintf("%s%d", base, n)
		if len(r.fact(k).orders) == 0 {
			return k
		}
	}
	return base
}

// ── 0a 跨日收敛 ───────────────────────────────────────────────────────────────────────

// rollStaleOpen 昨日（及更早）仍为 open 的记录：先对账、再显式收摊。
// 处置口径与纸面侧 rollTRoundsLocked 同构，但**买回侧同样不许跨日追买**（Q8）：
//   - 正 T 买腿有成交而配对不足 ⇒ unwound（机动仓被迫成隔夜底仓，次日 CurStrat 含它）；
//   - 反 T 卖腿有成交而未买回 ⇒ converted（那次高抛转战略减仓，不是 T 收益）；
//   - 两腿都齐 ⇒ 补记 done（回报比状态落盘更早的场景，崩溃恢复后不欠一笔收益统计）；
//   - 完全查无委托（幽灵）⇒ unwound 留痕，绝不"当它成交了"继续配对。
func (r *tLiveRound) rollStaleOpen() {
	stale := r.st.staleOpenRounds()
	if len(stale) == 0 {
		return
	}
	for _, rnd := range stale {
		fills, err := r.facts(rnd.Day)
		if err != nil {
			// 对账源不可得时**保持 open 并下一轮再试**：这里的"显式留痕"必须建立在
			// 知道腿成没成的前提上，凭猜测写终态会把一条真成交的回转折进噪声里。
			log.Printf("%s 跨日对账失败，%s 暂不收摊（下一轮重试）：%v", tLLogTag, rnd.ID, err)
			continue
		}
		first := fills[rnd.ID]
		pair := &tLiveLegFact{}
		for k, f := range fills {
			if k == rnd.ID+tLPairSuffix || strings.HasPrefix(k, rnd.ID+tLPairSuffix) {
				pair.add(f)
			}
		}
		if rnd.Dir == tLDirBuy {
			rnd.BuyFilled = first.qtyOf()
			rnd.BuyPrice = tLRound3(first.avgPrice())
			rnd.SellFilled = pair.qty
			rnd.SellPrice = tLRound3(pair.avgPrice())
		} else {
			rnd.SellFilled = first.qtyOf()
			rnd.SellPrice = tLRound3(first.avgPrice())
			rnd.BuyFilled = pair.qty
			rnd.BuyPrice = tLRound3(pair.avgPrice())
		}
		switch {
		case !first.exists() && !pair.exists():
			r.seal(rnd, tLStatusUnwound, "跨日对账：orders/fills 查无该回转的委托（幽灵 open 收敛）")
		case r.roundMatched(rnd):
			// 两腿齐但从未收尾（回报先于落盘的崩溃窗口）：按 done 补记，收益属于昨天那一天。
			r.seal(rnd, tLStatusDone, "跨日对账：两腿均已成交，补记完成")
		case rnd.Dir == tLDirBuy:
			r.seal(rnd, tLStatusUnwound, fmt.Sprintf(
				"跨日未配平：买腿 %d 股、配对卖腿 %d 股，机动仓已成隔夜底仓（次日战略仓位含它并自动压缩剩余空间）",
				rnd.BuyFilled, rnd.SellFilled))
		default:
			r.seal(rnd, tLStatusConvert, fmt.Sprintf(
				"跨日未回补：卖腿 %d 股、买回 %d 股 ⇒ 反 T 转战略减仓（§8.5.2 只有信号才回补，且绝不隔夜追买）",
				rnd.SellFilled, rnd.BuyFilled))
		}
	}
}

// sealStale 与 finish 的差别只在写回哪里：跨日记录留在留档集合（legacy）里，不进当日账本，
// 否则一条昨日 open 会被今天"在途查询"看见并参与配对。
func (r *tLiveRound) seal(rnd *TRoundLive, state, reason string) {
	rnd.Status = state
	rnd.ClosedAt = r.now.Format(time.RFC3339)
	if state != tLStatusDone {
		rnd.UnwindReason = reason
	}
	rnd.FrozenCash = 0 // 终态一律释放冻结：否则那条反 T 腿会永远占着回购款、账户系统性欠用现金
	if r.roundMatched(rnd) {
		r.fillPnl(rnd)
	}
	// 跨日收敛同样要补 B1 读数（否则昨日腿的滑点/未成交原因永远缺一截）。
	r.refreshSlip(rnd)
	r.markUnfilled(rnd)
	if err := r.st.sealStale(rnd); err != nil {
		log.Printf("%s 跨日收摊落盘失败 %s：%v", tLLogTag, rnd.ID, err)
	}
	log.Printf("%s 回转跨日收摊 %s %s(%s) → %s 原因=%s", tLLogTag, rnd.ID, rnd.Dir, rnd.Name, state, reason)
}

// ── 0b 当日对账 ───────────────────────────────────────────────────────────────────────

// reconcile 用 fills 的真值刷新一轮的成交量与均价，并收敛幽灵 open / 已配平的轮。
// 状态账本只是意图；意图与事实不一致时，一律以事实为准（§8.6）。
func (r *tLiveRound) reconcile(rnd *TRoundLive) {
	first := r.fact(rnd.ID)
	pair := r.pairFact(rnd.ID)
	changed := false
	apply := func(filled *int, px *float64, f *tLiveLegFact) {
		if f.qty != *filled || tLRound3(f.avgPrice()) != *px {
			*filled = f.qty
			*px = tLRound3(f.avgPrice())
			changed = true
		}
	}
	if rnd.Dir == tLDirBuy {
		apply(&rnd.BuyFilled, &rnd.BuyPrice, first)
		apply(&rnd.SellFilled, &rnd.SellPrice, pair)
	} else {
		apply(&rnd.SellFilled, &rnd.SellPrice, first)
		apply(&rnd.BuyFilled, &rnd.BuyPrice, pair)
	}
	// 幽灵 open（W8 §3.1 锁 13）：状态说 open，orders 里两腿都查无委托、fills 里也无成交。
	// 判据必须同时看"没有任何委托行"和"过了宽限期"：前者是事实缺失，后者排除刚排队还没落单的正常态。
	if !first.anyFill && !pair.anyFill && len(first.orders) == 0 && len(pair.orders) == 0 &&
		r.olderThanGrace(rnd) {
		r.finish(rnd, tLStatusUnwound, "对账：状态账本说 open，orders/fills 查无对应委托（幽灵 open 必收敛，不按已成交继续配对）")
		return
	}
	if changed {
		r.refreshSlip(rnd)
		if err := r.st.put(rnd); err != nil {
			log.Printf("%s 对账落盘失败 %s：%v", tLLogTag, rnd.ID, err)
		}
	}
	if r.roundMatched(rnd) {
		r.finish(rnd, tLStatusDone, r.matchedReason(rnd))
	}
}

// olderThanGrace 开腿是否已过幽灵判定宽限期（OpenedAt 解析失败按"已过"处理：
// 一条时间戳都读不出来的记录没有资格被当成新腿继续等）。
func (r *tLiveRound) olderThanGrace(rnd *TRoundLive) bool {
	return r.olderThan(rnd, tLGhostGrace)
}

// olderThan 开腿是否已超过 d（§W-06-R4 抽取：腿龄门有两个用途——幽灵宽限与本笔止损的腿龄门，
// 第二份时间戳解析逻辑一旦出现，两处的"解析失败算什么"就会各自漂移）。
// 解析失败按"已过"处理，与 olderThanGrace 同口径。
func (r *tLiveRound) olderThan(rnd *TRoundLive, d time.Duration) bool {
	at, err := time.Parse(time.RFC3339, rnd.OpenedAt)
	if err != nil {
		return true
	}
	return r.now.Sub(at) > d
}

// roundMatched 两腿是否已按等量配平（只有配平才谈"做 T 收益"）。
func (r *tLiveRound) roundMatched(rnd *TRoundLive) bool {
	if rnd.Dir == tLDirBuy {
		return rnd.BuyFilled > 0 && rnd.SellFilled >= rnd.BuyFilled
	}
	return rnd.SellFilled > 0 && rnd.BuyFilled >= rnd.SellFilled
}

func (r *tLiveRound) matchedReason(rnd *TRoundLive) string {
	q := rnd.BuyFilled
	if rnd.SellFilled < q {
		q = rnd.SellFilled
	}
	if rnd.Dir == tLDirBuy {
		return fmt.Sprintf("正T配对完成：买%.3f→卖%.3f %d股", rnd.BuyPrice, rnd.SellPrice, q)
	}
	return fmt.Sprintf("反T配对完成：卖%.3f→买%.3f %d股", rnd.SellPrice, rnd.BuyPrice, q)
}

// ── 1 配对与收摊 ──────────────────────────────────────────────────────────────────────

// pair 处理一条已开腿的第二腿。
//
// 正 T（第一腿=买）：现价相对买价走出 min_spread_pct 有利价差 ⇒ 卖**等量底仓**；
// 到尾盘判定时刻**无条件**卖出等量（亏损也卖：这是把敞口减回原状，不需要许可）。
// 反 T（第一腿=卖）：
//   - 盘中回落达价差 ⇒ 自动买回（那是当日卖掉的那部分底仓，敞口回到开腿前，不新增敞口）；
//   - 尾盘 ⇒ §8.5.2 (b) **只有活跃买入信号才回补**，且要重走战略闸门；无信号 ⇒ converted；
//     亏损超过 loss_breaker_pct ⇒ 一律封买回通道；
//   - 买回被拦（现金/纪律/涨停/无价/闸门不放行）⇒ 显式 unwound 留痕，**绝不重试、绝不隔夜追买、
//     绝不用另一个账号反向对补**（§8.6 + 对手方不变量）。
func (r *tLiveRound) pair(rnd *TRoundLive) {
	force := r.force
	price := r.prices[rnd.Code]
	if price <= 0 {
		// 无有效价：不下结论、不动状态——除了尾盘那条"买回侧"的腿：它本来就不该在没有价格时
		// 悬着过夜，按 §8.6「买回被拦（无价）」显式收摊。
		if force && rnd.Dir == tLDirSell && rnd.SellFilled > rnd.BuyFilled {
			r.finish(rnd, tLStatusUnwound, "尾盘买回被拦：该票本轮无实时价（不追买、不留过夜）")
		}
		return
	}
	if rnd.Dir == tLDirBuy {
		r.pairBuyFirst(rnd, price, force)
		return
	}
	r.pairSellFirst(rnd, price, force)
}

// pairBuyFirst 正 T 的第二腿：卖出等量底仓。
func (r *tLiveRound) pairBuyFirst(rnd *TRoundLive, price float64, force bool) {
	if rnd.BuyFilled <= 0 {
		if !force {
			return // 买腿还没成交：继续等，不动资金
		}
		// 尾盘零成交：先撤在途委托再收摊。带着一条"可能晚些成交"的委托进收盘竞价，
		// 等于让账本说"没有了"而柜台还挂着——那是幽灵敞口，不是半态留痕。
		r.cancelOpenKeys(rnd)
		r.finish(rnd, tLStatusUnwound, "尾盘买腿零成交：撤残量后收摊（机动仓未建立，不追买）")
		return
	}
	need := rnd.BuyFilled - rnd.SellFilled
	if need <= 0 {
		return // 对账环节会收尾
	}
	// §W-06-R4 加速配平：三个触发源共用一个出口（跳过价差门，立即发第二腿）。
	// accelTag 同时用于日志归因与失败分支的处置（加速失败即收摊，不许回去继续扛）。
	accelTag := ""
	if !force {
		if accel := r.accelReason(rnd, price); accel == "" {
			fav := (price - rnd.BuyPrice) / rnd.BuyPrice * 100
			if fav < r.p.MinSpreadPct {
				return // 价差没到：继续等（不追高卖）
			}
		} else {
			accelTag = accel
		}
	}
	if r.hasPendingPair(rnd) {
		if !force {
			return // 配对腿已在柜台挂着：不叠单（同一腿也不允许两条同时在途）
		}
		r.cancelOpenKeys(rnd) // 尾盘：撤掉未成交的残量，再按真实差额补一腿
	}
	pos, ok := r.positions[rnd.Code]
	if !ok || pos.Qty <= 0 {
		r.finish(rnd, tLStatusUnwound, "持仓行已不在账（被其他裁决平掉），回转作废")
		return
	}
	sellable := r.db.BuyableQtyForUserSell(r.uid, pos.TsCode, r.dash)
	if sellable < need {
		// T+1：当日买入的机动仓不可卖，第二腿只能卖原有底仓；底仓可卖量不足即半态（§8.2）。
		if force {
			r.finish(rnd, tLStatusUnwound, fmt.Sprintf(
				"尾盘强制配平失败：底仓可卖 %d < 需卖 %d ⇒ 机动仓被迫隔夜（次日战略仓位含它）", sellable, need))
			return
		}
		// 裁决 A：加速的语义是"不能再等"，失败就收摊，不许回去继续扛——
		// "stop" 的含义是"价差已亏到线，不许再扛"，失败后保持 open 会让它扛到 −8%。
		if accelTag != "" {
			r.finish(rnd, tLStatusUnwound, fmt.Sprintf(
				"加速配平失败（accel=%s）：底仓可卖 %d < 需卖 %d ⇒ 收摊不追（机动仓隔夜，次日战略仓位含它）",
				accelTag, sellable, need))
			return
		}
		r.markBlocked(rnd, "step7", fmt.Sprintf("配对可卖量不足 %d<%d", sellable, need))
		return
	}
	placed, err := r.sellLeg(pos, need, r.nextPairKey(rnd.ID), price, "正T卖出腿（配对/尾盘强制配平）")
	if err != nil {
		if force {
			r.finish(rnd, tLStatusUnwound, "配对卖腿被拒："+err.Error())
			return
		}
		if accelTag != "" {
			r.finish(rnd, tLStatusUnwound, "加速配平失败（accel="+accelTag+"）：配对卖腿被拒："+err.Error())
			return
		}
		log.Printf("%s 正T配对卖腿被拒 %s: %v（回转保持 open，下一轮再试）", tLLogTag, rnd.Code, err)
		r.markBlocked(rnd, "step8", "配对卖腿被拒: "+err.Error())
		return
	}
	// accelTag ∈ {"", "stop", "verdict", "regime"}：首周复盘必须按这三个标签**分组**算平均价差，
	// 成因完全不同（止损 / 让位信号 / 行情翻转），混在一起会得出"这套规则到底亏了多少"的错误结论。
	log.Printf("%s 正T配对卖腿已报 %s %d股@%.2f（回转 %s，等待回报，accel=%s）", tLLogTag, rnd.Code, placed, price, rnd.ID, accelTag)
}

// pairSellFirst 反 T 的第二腿：买回等量底仓。
func (r *tLiveRound) pairSellFirst(rnd *TRoundLive, price float64, force bool) {
	if rnd.SellFilled <= 0 {
		if !force {
			return
		}
		r.cancelOpenKeys(rnd)
		r.finish(rnd, tLStatusUnwound, "反T卖腿零成交：撤残量后收摊（未形成高抛，不动买回）")
		return
	}
	need := rnd.SellFilled - rnd.BuyFilled
	if need <= 0 {
		return
	}
	// §W-06-R4：与 pairBuyFirst 同一出口（三个触发源共用），accelTag 落日志与失败文案。
	accelTag := ""
	if force {
		// 尾盘两态判定：买回需要许可，减敞口不需要（正 T 那一半的时钟义务保留）。
		why, allowed := r.allowBuyBack(rnd, price, need)
		if !allowed {
			state := tLStatusConvert
			if r.dayBlocked {
				// 熔断日不是"这条减仓由 T 决定"，而是被动收摊：仓位变更由熔断触发，标 unwound。
				state = tLStatusUnwound
			}
			r.finish(rnd, state, why)
			return
		}
	} else {
		if accel := r.accelReason(rnd, price); accel == "" {
			fav := (rnd.SellPrice - price) / rnd.SellPrice * 100
			if fav < r.p.MinSpreadPct {
				return // 盘中配对只看价差
			}
		} else {
			accelTag = accel
		}
	}
	if r.hasPendingPair(rnd) {
		if !force {
			return
		}
		r.cancelOpenKeys(rnd)
	}
	// 买回的钱是开腿时就冻好的专款（§8.3 纪律 3）；专款不够 ⇒ 按 §8.6 收摊，不去动战略现金。
	if r.cashOK && r.cash < float64(need)*price*(1+r.p.FeeBufferPct/100) {
		r.finish(rnd, tLStatusUnwound, fmt.Sprintf(
			"买回被拦：可用现金 %.0f 不足 %d股@%.2f（专款之外不与战略买入抢钱，不追买）%s", r.cash, need, price, tLAccelSuffix(accelTag)))
		return
	}
	if err := r.buyLeg(rnd, r.nextPairKey(rnd.ID), need, price, "反T买回腿"); err != nil {
		// 不变量 6：买回被拦一律显式留痕收摊，**绝不重试**——重试就是"隔夜追买"的前一天形态。
		r.finish(rnd, tLStatusUnwound, "买回被拦，收摊不追买："+err.Error()+tLAccelSuffix(accelTag))
		return
	}
	log.Printf("%s 反T买回腿已报 %s %d股@%.2f（回转 %s）", tLLogTag, rnd.Code, need, price, rnd.ID)
}

// allowBuyBack 尾盘买回许可（§8.5.2 (b) + §8.5.3）。返回 (原因, 是否放行)。
// 拒绝时的状态区分由调用方按 reason 决定：熔断日＝被动收摊（unwound），其余＝主动转战略减仓（converted）。
func (r *tLiveRound) allowBuyBack(rnd *TRoundLive, price float64, need int) (string, bool) {
	if r.dayBlocked {
		return "熔断日：买回通道关闭 ⇒ 在途反 T 卖腿收摊（两向都不开新动作，不追买）", false
	}
	// §W-06-R4：尾盘买回熔断统一改用 round_stop_pct（**原为 loss_breaker_pct=3.0，现 2.0**），
	// 且算式换成 roundSpreadPctNow（整笔价差率）而不是单腿价差率——
	// 全系统只剩**一个**止损算式：accelReason 的 "stop" 与本处共用它（门禁 #26 钉住）。
	// 口径仍是纯价差不含费；差异只出现在"第二腿已部成"的情形（旧口径忽略已配平部分）。
	pct, _, okSpread := r.roundSpreadPctNow(rnd, price)
	if !okSpread {
		return "买回熔断判定不可得：本笔价差率算不出（首腿未成交/本金为 0）⇒ 封买回通道，转战略减仓", false
	}
	if r.p.RoundStopPct > 0 && pct <= -r.p.RoundStopPct {
		// 亏损一律封买回通道：这条腿不再是"T 买回"，只剩转战略这一条路，而那条路要另走闸门。
		log.Printf("%s t-buyback-breaker 熔断 %s(%s) 价差率%.2f%% 阈值-%.2f%%",
			tLLogTag, rnd.Code, rnd.Name, pct, r.p.RoundStopPct)
		return fmt.Sprintf("买回熔断：价差率 %.2f%% ≤ −%.2f%% ⇒ 封买回通道，转战略减仓", pct, r.p.RoundStopPct), false
	}
	openedAt, err := time.Parse(time.RFC3339, rnd.OpenedAt)
	if err != nil {
		return "开腿时刻不可解析 ⇒ 无法判定信号是否晚于开腿，不回补（fail-closed）", false
	}
	sigID, has := "", false
	if r.readers.activeBuySignal != nil {
		sigID, has = r.readers.activeBuySignal(rnd.Code, openedAt)
	}
	if !has {
		return "尾盘无活跃买入信号 ⇒ 不回补，转战略减仓（§8.5.2 作废买回侧的时钟义务）", false
	}
	if r.st.signalConsumed(sigID) || (r.e != nil && r.e.tStrategicConsumed(sigID)) {
		return "尾盘回补要用的信号已被消费 ⇒ 不再买回（§8.4.3 一次性消费），转战略减仓", false
	}
	// §8.5.3 转战略＝重走闸门：可转量 = min(T 腿数量, 单笔基准, Room, 行业/单票额度, 可用现金)，
	// 实盘的这套额度全在 dynamicBuyQty 一条路径里（与战略买入同一个函数，不是"改个状态"）。
	allowed, why := r.strategicAllowedQty(rnd, price, need)
	if allowed <= 0 {
		return "尾盘回补被战略闸门拦下 ⇒ 转战略减仓：" + why, false
	}
	if allowed < need {
		// 只批了部分 ⇒ 不部分买回：一部分成交的回转既不是 done 也不是干净的 converted，
		// 差额那截会挂着"等下一轮"的幻觉过夜。整轮转战略减仓，明早由卖出裁决接手。
		return fmt.Sprintf("尾盘回补仅部分过闸门 %d/%d ⇒ 整轮转战略减仓（§8.5.3）", allowed, need), false
	}
	rnd.UsedSignalID = sigID
	return "", true
}

// strategicAllowedQty 把回转的买回量交给战略预算通道裁一次（不新开旁路）。
func (r *tLiveRound) strategicAllowedQty(rnd *TRoundLive, price float64, qty int) (int, string) {
	if r.e == nil {
		return 0, "引擎不可用（无法走战略闸门）"
	}
	sc := r.e.sizingConfigFor(r.uid)
	sig := combat_agent.Signal{Code: rnd.Code, Name: rnd.Name, Direction: "做多", Action: "buy", Price: price}
	allowed, _ := r.e.dynamicBuyQty(sig, price, 0, sc, r.ctrl,
		dynBudgetCtx{MarketScale: r.p.MarketScale, StockScale: 1.0,
			// D7：T 腿既不消费 TargetMultiplier 也不消费分时 ramp，两者都显式钉 1.0。
			TargetMultiplier: 1.0, TimeRamp: 1.0,
			MissingKeyInput: r.p.MissingKeyInput, MissingKeyDims: r.p.MissingKeyDims,
			At: time.Now().In(cntime.Loc)})
	if allowed > qty {
		allowed = qty
	}
	if allowed <= 0 {
		return 0, "战略预算给出 0 股（目标剩余空间/行业与单票额度/现金任一为限）"
	}
	return allowed, "战略闸门放行"
}

// cancelOpenKeys 撤掉该回转仍未终态的委托（买卖两侧都撤）。
// 只在收摊路径调用：`t.enabled=false` 的止血轮**不撤在途单**（§8.11.5），因为止血停的是"新动作"。
func (r *tLiveRound) cancelOpenKeys(rnd *TRoundLive) {
	keys := []string{rnd.ID}
	m, err := r.facts(r.day)
	if err == nil {
		for k := range m {
			if strings.HasPrefix(k, rnd.ID+tLPairSuffix) {
				keys = append(keys, k)
			}
		}
	}
	for _, k := range keys {
		f := r.fact(k)
		for _, o := range f.orders {
			if !tLOpenOrderStatus(o.Status) {
				continue
			}
			// 网关单号没回填（占位行 pend:）时撤不了：这条只能留在柜台侧由 SweepOrders 收尾，
			// 编排层不去猜单号——猜错的后果是撤掉别人的单。
			if o.OrderID == "" || strings.HasPrefix(o.OrderID, "pend:") {
				log.Printf("%s 撤单跳过（委托号未回填）%s %s", tLLogTag, k, o.Code)
				continue
			}
			if err := r.ctrl.CancelOrder(o.OrderID); err != nil {
				log.Printf("%s 撤单失败 %s %s：%v", tLLogTag, k, o.OrderID, err)
				continue
			}
			log.Printf("%s 收摊撤单 %s %s（状态=%s）", tLLogTag, k, o.OrderID, o.Status)
		}
	}
}

// hasPendingPair 该回转的第二腿是否**已经报出去但还没成交**（在途）。
//
// 为什么必须先问这一句再去对账：配对腿刚报出时，orders 表里还查不到成交、状态仍是"已报/部成"，
// 若直接按"腿没成交"处理就会重报第二条同键委托（柜台按唯一键拒了也是白报一次，还可能踩"频繁撤单"）。
// 在途即本轮什么都不做，下一轮再看——两腿串行的真正含义是"任一时刻至多一条开腿委托活着"。
// English: a pairing leg already in flight means do nothing this round; serialized legs means at
// most one live order per round at any instant.
func (r *tLiveRound) hasPendingPair(rnd *TRoundLive) bool {
	m, err := r.facts(r.day)
	if err != nil {
		return false
	}
	for k, f := range m {
		if k == rnd.ID || !strings.HasPrefix(k, rnd.ID+tLPairSuffix) {
			continue
		}
		for _, o := range f.orders {
			if tLOpenOrderStatus(o.Status) {
				return true
			}
		}
	}
	return false
}

// markBlocked 给一条在途腿盖"最近被哪一步拦"的戳。
//
// 为什么在回转记录上再留一份（除了全局 step 计数之外）：灰度期排障问的是"这条腿为什么挂了
// 40 分钟还没配平"，全局计数只能回答"今天有多少次拦在 step7"，两者合起来才解释得清单笔。
func (r *tLiveRound) markBlocked(rnd *TRoundLive, step, why string) {
	rnd.LastBlockStep = step + " " + why
	r.st.noteBlock(step, why, rnd.Code)
	if err := r.st.put(rnd); err != nil {
		log.Printf("%s 被拦留痕落盘失败 %s：%v", tLLogTag, rnd.ID, err)
	}
}

// orDashSource 空来源在拦截理由里显影成 "<空>"，让"这列上线前的存量行"与"回填判成 none"
// 在日志里可分辨（两者都不开腿，但排障时要知道是哪一种）。
func orDashSource(s string) string {
	if strings.TrimSpace(s) == "" {
		return "<空>"
	}
	return s
}
