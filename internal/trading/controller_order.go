// controller_order.go：自 controller.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package trading

import (
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/risk"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// PlaceOrder 下单入口（§R4-9 指标接线）：统计成功/被拒后委托 placeOrder 执行真实守卫链。
// English: PlaceOrder wraps placeOrder, counting accepted vs rejected orders for metrics.
func (c *Controller) PlaceOrder(req OrderRequest) (*OrderResult, error) {
	// 板价钳制（owner 2026-12-01）：限价单必须落在当日涨跌停价之间；
	// 取不到当日板价时拒绝，绝不拿历史 stk_limit 行充当今日。
	adj, note, ok := c.clampToLimitPrice(&req)
	if !ok {
		metrics.OrdersRejected()
		return nil, fmt.Errorf("%s", note)
	}
	if note != "" {
		log.Printf("[trading] %s %s %s", req.Code, req.Side, note)
		opslog.Logf("quant", "LIMIT-CLAMP %s(%s) %s price=%.2f 策略=%s/%s", req.Code, req.Name, note, adj, req.StrategyID, req.Strategy)
	}
	req.Price = adj
	res, err := c.placeOrder(req)
	if err != nil {
		metrics.OrdersRejected()
	} else if res == nil || !res.OK {
		metrics.OrdersRejected()
	} else {
		metrics.OrdersPlaced()
	}
	return res, err
}

// placeOrder 下单（幂等 + 熔断 + 前置守卫）。
//   - 熔断中：拒绝新下单并返回错误；
//   - 前置守卫（ST/单日纪律/白名单/仓位上限）全部通过后才落库占位——不打算下的单绝不写 orders 表，
//     避免被拒订单留下幽灵行污染当日统计；
//   - signal_id 已在 orders 表：返回已存在（幂等，不重复下单）。
//
// English: placeOrder runs the full guard chain with idempotency + breaker + pre-checks — rejects
// while tripped; all guards (ST / daily discipline / whitelist / position cap) run BEFORE the pending
// ticket is persisted so rejected orders never leave phantom rows; a signal_id already in the table
// short-circuits.
func (c *Controller) placeOrder(req OrderRequest) (*OrderResult, error) {
	// §R3-1 P0-C 下单互斥：整段串行化（见结构体字段注释）。
	c.orderMu.Lock()
	defer c.orderMu.Unlock()

	// 两道最前置的拒绝先过：熔断开着就把熔断原因带回调用方（前端能直接显示"为什么不下单"），
	// 配置在读锁下取快照，避免热更新途中读到半份配置。
	if c.Tripped() {
		// §D5：currentTripReason 自带 RLock，此处调用方未持锁（安全）；旧名 tripReasonLocked 误导。
		return nil, fmt.Errorf("qmt circuit-breaker open: %s", c.currentTripReason())
	}
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if !cfg.Enabled {
		return nil, fmt.Errorf("qmt disabled")
	}
	// §R4-1 kill-switch（人工紧急停止）：置位时拒绝一切新下单（auto 与手动全路径）。
	// 已报未成交委托由 SweepOrders 撤单闭环 / HaltAll 处理；卖出同样被拦——紧急停止语义下
	// 一切柜台动作都停，宁可人工接手也不让系统在未知状态下继续动作。
	// English: §R4-1 kill switch — when engaged, ALL new orders (auto & manual, both sides) are
	// rejected; unfilled tickets are handled by SweepOrders/HaltAll. Deliberate fail-stop semantics.
	if cfg.Halted {
		return nil, fmt.Errorf("qmt kill-switch engaged (halted=true)：人工紧急停止中，拒绝一切新下单")
	}
	// §CANCEL-STATE（2026-10-28）禁挂单时段闸：集合竞价/尾盘窗口内交易所不接受（或不接受新的）
	// 委托，system 不该发起。这里挡的是**发起**，不是"发起后被拒"——被拒的委托会在柜台留痕，
	// 并让本地状态机多一个需要解释的非终态（2026-10-28 的 600362 正是 14:57:48 的尾盘新单）。
	// 拦在风控闸之前：窗口拒绝是"现在不能下单"，比任何风控理由更早成立。
	// English: refuse new orders inside the no-new-order windows (auction/close sessions).
	if blocked, label := c.windowsRef().NewOrderBlocked(c.now()); blocked {
		return nil, ErrNoNewOrderWindow(label)
	}
	// §504 §ORDER-EXEC-WINDOW：本次允许下单窗口截止时刻随请求透传到网关/桥（桥执行前重验）。
	req.ValidUntil = c.OrderValidUntil(c.now())
	if c.store == nil {
		return nil, fmt.Errorf("qmt store not set")
	}

	// §WS-C 风控闸口统一入口：ST/黑名单/T+1/涨跌停不可追单/行情新鲜度硬闸/日内已实现亏损熔断/
	// 单票集中度/买入纪律/白名单/仓位上限 全部收敛到 risk.Gate.CheckLiveOrder 单一权威入口——
	// controller 不再散装守卫（新增闸口只改 gate，不可能漏装）。命中即拒单并记录 risk_gates 命中；
	// 新闸（涨跌停/新鲜度/熔断/集中度）额外高优告警。无数据字段（PrevClose/StalenessMs 等）对应闸
	// fail-open 跳过。English: §WS-C unified risk gate — every pre-order guard lives in one authoritative
	// entry (adding a gate means editing only the gate, it can't be forgotten); hits are recorded in
	// risk_gates; new gates also alert; missing quote fields fail their gates open.
	lo := risk.LiveOrder{
		SignalID:      req.SignalID,
		Code:          req.Code,
		Name:          req.Name,
		Strategy:      req.Strategy,
		StrategyID:    req.StrategyID,
		StrategyType:  req.StrategyType,
		Side:          req.Side,
		Price:         req.Price,
		Qty:           req.Qty,
		Amount:        req.Amount,
		StalenessMs:   req.StalenessMs,
		CurrentPrice:  req.CurrentPrice,
		PrevClose:     req.PrevClose,
		DynamicBudget: req.DynamicBudget,
		// §DYN-T 批 7：做 T 标记必须透传给风控（漏装＝集中度按全额拦 T 买腿，灰度账号稍集中就永远开不了 T）。
		IntradayT: req.IntradayT,
		// 黄金坑回购期：定权层已跳过四象限硬闸，这里必须同步清掉随单携带的
		// block_buy 决策，否则 risk.CheckLiveOrder 的最后一道闸仍会拒单。
		QuadrantDecision: func() string {
			if signalctl.SideBuyFullRelease(time.Now().In(cntime.Loc)) {
				return ""
			}
			return req.QuadrantDecision
		}(),
		QuadrantReason: req.QuadrantReason,
	}
	if v := c.gate.CheckLiveOrder(cfg, lo); !v.Pass {
		return nil, fmt.Errorf("%s", v.Reason)
	} else if v.ClampQty > 0 {
		// §T1-PARTIAL-W5 减量放行落地：闸门只说"最多能卖这么多"，改量必须在这里做——
		// 不在这里改就等于闸判了不执行（§WS-C 的假放行族）。三个字段要同步：
		//   ① req.Qty：后续占位行、幂等键、成交回报全靠它；
		//   ② req.Amount：按原单价等比缩放（原值为 0 说明调用方没给金额，保持 0 由下游算）；
		//   ③ lo.Qty：本函数后面还有闸读 lo，不留旧值会让后面的闸按旧量判（比原量更大＝更严，
		//      但那会让"已钳位"的读数与真实下单量对不上，排障时看不出到底报了多少）。
		// English: §T1-PARTIAL-W5 — the gate only reports the cap; rewriting the qty has to happen
		// here, otherwise the clamp is a no-op (the §WS-C "gate passed but executor ignored it" family).
		origQty := req.Qty
		req.Qty = v.ClampQty
		if req.Amount > 0 && origQty > 0 {
			req.Amount = req.Amount / float64(origQty) * float64(v.ClampQty)
		}
		lo.Qty = req.Qty
		lo.Amount = req.Amount
		log.Printf("[qmt] §T1-PARTIAL-W5 减量放行 %s 请求 %d 股 → 实报 %d 股（%s）",
			req.Code, origQty, req.Qty, v.Reason)
	}

	// 幂等：同一 signal_id 不重复下单。
	// §GAP 修复：占位行 order_id 用 "pend:<signal_id>"——此前恒为空串，与 order_id 主键冲突，
	// 第二笔起的新单被 INSERT OR IGNORE 误判为重复（静默不下单），网关单号回填也永不命中。
	// §GAP2-W1 重试放行：命中已有行时先尝试把可重放行重置为"已报"——发送失败（§GAP2-W1）
	// 与「已撤且零成交」（§H1-MG）同语义放行；真正的重复（已报待回报/部分成交/已成/已撤有成交）
	// 仍被唯一键拦截，返回 duplicate。
	existed, err := c.store.UpsertRealOrder(store.RealOrder{
		OrderID:   "pend:" + req.SignalID,
		SignalID:  req.SignalID,
		Code:      req.Code,
		Side:      req.Side,
		Status:    "已报",
		Price:     req.Price,
		Qty:       req.Qty,
		CreatedAt: req.CreatedAt,
		UserID:    c.userID, // §W2-10 委托行打归属账号（多账号审计/后续租户读过滤）
		// §C2 下单时点 VWAP 随委托行落库，成交回报到达时由 store 继承并算偏差。
		MarketVWAP:           req.MarketVWAP,
		VWAPSource:           req.VWAPSource,
		VWAPAsOf:             req.VWAPAsOf,
		SignalVWAPPremiumPct: req.SignalVWAPPremiumPct,
		TimeoutSec:           req.TimeoutSec,
		// §SIGNAL-ATTRIBUTION：信号价/腿身份随占位行落库（成交回报到达时由 store 继承）。
		SignalPrice:       req.SignalPrice,
		SignalLabel:       req.SignalLabel,
		SignalKind:        req.SignalKind,
		SignalPriceSource: req.SignalPriceSource,
		// §DYN-T 批 8 补齐：日内回转腿的标志必须**随占位行落库**，不只是给风控看。
		// 漏在这里的后果不是审计缺一列那么轻：引擎的目标仓位模型读 `PendingBuy.intraday_t`
		// 来把"排队未成交的 T 买腿"从战略在途里剔出去（CurStrat），落库缺这一位
		// 就等于让日内低吸永久按战略建仓计价——目标空间被吃掉，下一笔战略买入被误拦。
		// 风控侧（risk.checkConcentration）早就吃得到这个标志（W8-A），所以这个洞只红在读侧。
		// English: the T flag must land in the placeholder row too, or the target-position model
		// keeps counting a queued T leg as a strategic entry.
		IntradayT: req.IntradayT,
	})
	if err != nil {
		return nil, err
	}
	if existed {
		// §ORDER-STATE-PULL（2026-10-30）：网关已判该 signal_id 终态的，当日不再重发。
		// 必须挡在 ResetFailedRealOrder 之前——那个函数会把「零成交已撤」重置为已报放行，
		// 而网关侧这条 signal_id 已是终态，重发只会拿到 409（002415 的 09:39 就这样白跑）。
		if blocked, berr := c.store.IsOrderRetryBlocked(c.userID, req.SignalID); berr == nil && blocked {
			return &OrderResult{OK: false, Retired: true,
				Err: "signal retired today (gateway reported terminal)"}, nil
		}
		reset, rerr := c.store.ResetFailedRealOrder(c.userID, req.SignalID)
		if rerr != nil {
			return nil, rerr
		}
		if !reset {
			return &OrderResult{OK: false, Err: "duplicate signal_id (already ordered)"}, nil
		}
		log.Printf("[trading] %s 此前发送失败，本次重试放行", req.SignalID)
	}

	if req.PriceType == "" {
		req.PriceType = cfg.PriceType
		if req.PriceType == "" {
			req.PriceType = "market"
		}
	}

	var res *OrderResult
	if req.Side == SideSell {
		res, err = c.execRef().PlaceSell(req)
	} else {
		res, err = c.execRef().PlaceBuy(req)
	}
	if err != nil {
		// §ORDER-STATE-PULL（2026-10-30）：网关判定该 signal_id 已终态（409 + code=terminal）。
		// 这不是"发送失败"：下单请求根本没被受理，且这个键今天不该再出现。
		// 处理：行落终态 + 置当日重发禁令（同事务），返回 Retired 让调用方按"已终结"跳过，
		// 绝不走下面的 MarkRealOrderSendFailed（那会把行降级成可重试的"发送失败"）。
		if termStatus, ok := GatewayTerminalRejection(err); ok {
			reason := "§ORDER-STATE-PULL 网关判定信号已终态（" + termStatus + "），当日不再重发"
			if ferr := c.store.FinalizeTerminalSignal(c.userID, req.SignalID, termStatus, reason); ferr != nil {
				log.Printf("[trading] §ORDER-STATE-PULL 终态收口失败 %s: %v", req.SignalID, ferr)
			}
			log.Printf("[trading] %s 网关判定已终态(%s)，当日不再重发", req.SignalID, termStatus)
			opslog.Logf("quant", "信号已终态不再重发 %s %s %s qty=%d 网关状态=%s",
				req.SignalID, req.Side, req.Code, req.Qty, termStatus)
			return &OrderResult{OK: false, Retired: true,
				Err: "signal already terminal (" + termStatus + ")"}, nil
		}
		// §GAP2-W1 发送失败降级：占位行从"已报"改为"发送失败"——
		// ①不再冒充已报污染买入纪律统计（幽灵单虚耗当日预算的根因）；
		// ②同 signal_id 下次重试经 ResetFailedRealOrder 放行，止损自动单不会因一次网络抖动被封死整天。
		// 带状态守卫：若回报线程已推进到 部分成交/已成（超时但券商实际受理），绝不回退真实进度。
		// English: §GAP2-W1 on a send error, demote the placeholder from 已报 to 发送失败 so it stops
		// polluting buy-discipline accounting and can be retried under the same signal_id. Status-guarded:
		// fills that already landed via report callbacks are never rolled back.
		if merr := c.store.MarkRealOrderSendFailed(c.userID, req.SignalID); merr != nil {
			log.Printf("[trading] mark send-failed %s: %v", req.SignalID, merr)
		}
		opslog.Logf("quant", "下单发送失败(降级可重试) %s %s %s qty=%d: %v", req.SignalID, req.Side, req.Code, req.Qty, err)
		return nil, err
	}
	// §R3-1 P0-A 业务拒单兜底：网关返回 200+ok:false（券商侧拒绝：资金不足/废单等）时
	// err 为 nil，旧实现直接落到"回填单号"分支——占位行永远停留"已报"，既虚耗当日买入纪律
	// 预算（幽灵已报行），又永不满足 ResetFailedRealOrder 的重置条件（该 signal_id 整天封死）。
	// 与 §GAP2-W1 的传输失败降级同口径处理：降级为"发送失败"，下次同键重试可放行。
	// duplicate 形态在上方 existed 分支已经提前返回，不会进入这里。
	// English: R3-1 P0-A — on a 200+ok:false business rejection (nil error), demote the placeholder
	// from 已报 to 发送失败 so it stops polluting buy-discipline accounting and the same signal_id can
	// be retried later; duplicates never reach here (handled above).
	if res != nil && !res.OK {
		if merr := c.store.MarkRealOrderSendFailed(c.userID, req.SignalID); merr != nil {
			log.Printf("[trading] mark send-failed (business reject) %s: %v", req.SignalID, merr)
		}
		log.Printf("[trading] %s 网关业务拒单: %s（占位行已降级发送失败，可重试）", req.SignalID, res.Err)
		opslog.Logf("quant", "网关业务拒单 %s %s %s qty=%d price=%.2f: %s",
			req.SignalID, req.Side, req.Code, req.Qty, req.Price, res.Err)
		return res, nil
	}
	// 回填网关委托单号并更新状态（占位行按 signal_id 定位）。
	// §P1-2（2026-10-30）：网关回显的就是本地占位号时不必回填——那种"单号"不指向任何柜台委托，
	// 写回只会让人误以为拿到了真实引用（终态 409 已经挡住了真正的假成功）。
	if res.OrderID != "" && res.OrderID != "pend:"+req.SignalID {
		if err := c.store.UpdateRealOrderBySignalID(c.userID, req.SignalID, res.OrderID, "已报"); err != nil {
			log.Printf("[trading] backfill order id: %v", err)
		}
	}
	// §DAILY_OPSLOG 下单受理（网关已收单）——含策略归因与金额口径
	opslog.Logf("quant", "下单受理 %s %s %s qty=%d price=%.2f amount=%.0f 策略=%s/%s order=%s",
		req.SignalID, req.Side, req.Code, req.Qty, req.Price, req.Amount, req.StrategyID, req.Strategy, res.OrderID)
	// §T1-PARTIAL-W5 回填实际报出量：req.Qty 此时已是风控钳位后的值（未钳位时等于原请求量），
	// 调用方靠它分辨"要求卖的量"与"真正报出去的量"，进而决定残量要不要另记一笔。
	if res != nil {
		res.PlacedQty = req.Qty
	}
	return res, nil
}

// Reconcile 从网关拉取全量持仓并落库（对账）。网关不可达时返回错误（不落库）。
// §R3-8 P1-G 三处收口：
//  1. 空快照守卫——网关 /state 在通道断连时也返回空列表（broker.py），不可信快照
//     禁止清账：仅 Connected=true 时才接受"全平"语义；
//  2. 清仓落库——此前 len==0 直接跳过，本地 real_positions 永不清除，陈旧行持续影响
//     Advise/仓位上限；现走用户隔离的 ReconcilePositionsForUser 清理本账号行；
//  3. 用户隔离——只动 本账号 ∪ 遗留全局 行，绝不清其他账号的 scoped 行。
//
// English: R3-8 P1-G — empty snapshots are only trusted when the gateway reports connected;
// a fully-flat book now clears local rows via user-scoped reconciliation (legacy rows included,
// other accounts' rows never touched).
func (c *Controller) Reconcile() error {
	st, err := c.execRef().State()
	if err != nil {
		return err
	}
	if c.store == nil {
		return nil
	}
	if len(st.Positions) == 0 && !st.Connected {
		log.Printf("[trading] 对账跳过: 网关未连接且持仓快照为空（不可信，禁止清账）")
		return nil
	}
	if _, err := c.store.ReconcilePositionsForUser(c.userID, st.Positions); err != nil {
		return err
	}
	// 委托流水对账（此前 State 拉回即丢）：仅记日志差异告警，自动纠偏仍留给回报线程。
	// §DYN-SIZE-v3：改为按 order_id 集合比较——网关 State 只带回窗口内委托，本地是全量，
	// 用 len() 比必然“恒不等”，47 次/日假告警掩盖真实缺失。集合比只报真正缺失的 id。
	// English: compare order_id sets, not lengths — the gateway returns a window while the local
	// book is full-history, so len() always differs and drowns out real missing orders.
	local, lerr := c.store.RealOrdersForUser(c.userID)
	if lerr != nil {
		log.Printf("[trading] 委托对账读取本地失败: %v", lerr)
		return nil
	}
	// 双边各自建 order_id 集合，仅比较差集用于告警，不改本地账。
	localSet := make(map[string]bool, len(local))
	for _, o := range local {
		if o.OrderID != "" {
			localSet[o.OrderID] = true
		}
	}
	remoteSet := make(map[string]bool, len(st.Orders))
	for _, o := range st.Orders {
		if o.OrderID != "" {
			remoteSet[o.OrderID] = true
		}
	}
	var missingLocal, missingRemote []string
	for id := range remoteSet {
		if !localSet[id] {
			missingLocal = append(missingLocal, id)
		}
	}
	for id := range localSet {
		if !remoteSet[id] {
			missingRemote = append(missingRemote, id)
		}
	}
	if len(missingLocal) > 0 || len(missingRemote) > 0 {
		log.Printf("[trading] 对账差异: 网关有本地无 %d 笔%v / 本地有网关无 %d 笔%v（以回报线程为准，仅告警）",
			len(missingLocal), sampleIDs(missingLocal, 5), len(missingRemote), sampleIDs(missingRemote, 5))
	}
	return nil
}

// sampleIDs 截断 id 列表用于日志（避免大单量时刷屏）。
// English: truncates an id list for logging so large books cannot flood the log.
func sampleIDs(ids []string, n int) []string {
	if len(ids) <= n {
		return ids
	}
	return append(append([]string(nil), ids[:n]...), fmt.Sprintf("...(+%d)", len(ids)-n))
}

// MaybeReconcile §W6-a 周期对账接线（此前 Controller.Reconcile 是零调用死代码，
// report_url 未配时双向对账均不存在）：按 interval 节流（默认 5min）主动拉网关全量持仓落库。
//
// §D5（2026-09-22 修复批）注释与实现对齐：旧注释写「差异仅记日志告警——自动纠偏留给显式人工/
// 后续策略，避免误覆盖在途状态」，而实现走的正是 Reconcile → store.ReconcilePositionsForUser
// **以网关快照为唯一真值的全量覆盖**（本账号行 upsert + 快照里没有的行删除）——也就是说
// "自动纠偏"从来就发生了，注释把它否认掉会让后来人按错误心智模型改这段代码（例如以为
// 覆盖要人工授权而在别处重复实现纠偏）。按实现改注释：
//   - 持仓腿：**自动全量覆盖**（券商为准），可信前提是 Reconcile 内部的"空快照 + 未连接 → 拒清"
//     守卫（§R3-8 P1-G）；
//   - 委托腿：仅比对条数、记差异日志，**不**自动纠偏（状态推进以回报线程为准）。
//
// English: §D5 — the comment now matches the code: the positions leg IS auto-corrected (gateway
// snapshot wins, via user-scoped ReconcilePositionsForUser, guarded by the empty-snapshot/
// not-connected check), while only the orders leg is log-and-wait-for-reports.
func (c *Controller) MaybeReconcile(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	c.mu.RLock()
	last := c.lastReconcileAt
	enabled := c.cfg.Enabled
	c.mu.RUnlock()
	if !enabled || time.Since(last) < interval {
		return
	}
	c.mu.Lock()
	c.lastReconcileAt = time.Now()
	c.mu.Unlock()
	go func() {
		if err := c.Reconcile(); err != nil {
			log.Printf("[trading] 周期对账失败（下次窗口重试）: %v", err)
			return
		}
		if poses, err := c.store.RealPositionsForUser(c.userID); err == nil {
			log.Printf("[trading] 周期对账完成: %d 持仓已与网关同步", len(poses))
		}
	}()
}

// CancelOrder §R4-1 手动撤单：撤网关委托并把本地行推进为"已撤"。撤单失败如实返回错误
// （网关 409=已成交/已撤/无法撤，交由回报线程推进状态），绝不吞掉失败让首尔误判成功。
// English: §R4-1 manual cancel — cancels at the gateway and marks the local row 已撤 on success;
// failures surface as errors (gateway 409 = filled/cancelled/uncancellable → let report thread progress).
//
// §CANCEL-STATE（2026-10-28）语义更正：本函数**不再**把本地行直接写成「已撤」。
// 网关返回 ok 只代表"撤单请求被客户端受理"，交易所可能拒绝（收盘集合竞价、已成交）；
// 把它当终态就是 2026-10-28 600362 事故的成因（实际成交丢失、买入列表没有该票）。
// 现在只写「撤单中」（非终态，冻结照算），终态由回报/快照推进。
// 同时加禁撤窗口闸：集合竞价期间交易所不接受撤单，发出去注定被拒，不发。
// ManualOrderRefusal 手动入口（HTTP）的统一前置闸：**先判今天开不开市，再判窗口**。
// 与 placeOrder/CancelOrder 内部那条同来源（同一个 data.IsTradingDay + 同一份窗口配置），
// 免得出现"handler 放行、控制器拒单"两套文案（10-28 的回显对不上就是这么来的）。
// 返回空串＝放行；非空串＝直接把这句作为 409 正文回给操作人。
// English: the manual-entry gate — market-closed first, then the session window; empty means allow.
// Now 返回控制器当前时刻（测试可用 SetNow 注入）。
// 手动入口闸用它判"今天开不开市"：时钟走控制器而不是各自 time.Now()，
// 用例才能钉出"周六 09:25"与"周三 09:25"两种形状，而不必看跑测试的那天是星期几。
// English: the controller clock, exposed so the manual-entry gate is test-pinnable.
func (c *Controller) Now() time.Time { return c.now() }

// OrderValidUntil §504 计算本次允许下单窗口的截止时刻（RFC3339，北京时），供 /order 透传。
func (c *Controller) OrderValidUntil(now time.Time) string {
	return c.windowsRef().NewOrderDeadline(now).Format(time.RFC3339)
}

// ManualOrderRefusal 手动入口闸：非交易日/非下单窗口时返回可直接回 409 的原因文案，
// 空串=放行；forCancel 切换撤单口径（撤单窗口与下单窗口是两张表）。时钟由调用方注入，
// 测试才能钉出「周六 09:25」与「周三 09:25」两种形状。
func (c *Controller) ManualOrderRefusal(now time.Time, forCancel bool) string {
	if !data.IsTradingDay(now) {
		action := "挂单"
		if forCancel {
			action = "撤单"
		}
		return ErrMarketClosed(action).Error()
	}
	if forCancel {
		if blocked, label := c.windowsRef().CancelBlocked(now); blocked {
			return ErrNoCancelWindow(label).Error()
		}
		return ""
	}
	if blocked, label := c.windowsRef().NewOrderBlocked(now); blocked {
		return ErrNoNewOrderWindow(label).Error()
	}
	return ""
}

// CancelOrder 手动撤单入口：禁撤窗口内直接拒绝（绝不发了让交易所拒——那会拿到一次
// 「受理成功」的假回执）；发出后先补留痕三列再推进状态（§FIX-20261028-F14 顺序红线）。
func (c *Controller) CancelOrder(orderID string) error {
	c.mu.RLock()
	enabled := c.cfg.Enabled
	c.mu.RUnlock()
	if !enabled {
		return fmt.Errorf("qmt disabled")
	}
	// §CANCEL-STATE 禁撤窗口闸：窗口内直接拒绝（不向网关发请求）。
	// 为什么不"发了让交易所拒"：那会拿到一次"受理成功"的假回执，正是本次事故的形态。
	if blocked, label := c.windowsRef().CancelBlocked(c.now()); blocked {
		return ErrNoCancelWindow(label)
	}
	if err := c.execRef().Cancel(orderID); err != nil {
		return err
	}
	if c.store != nil {
		// §FIX-20261028-F14（2026-10-29）：先补**留痕三列**（不带状态守卫），再推进状态。
		// 顺序很重要：留痕走 SetCancelTrace 时行可能已被回报推成终态，照样能写进去；
		// 若先 Mark（带 `status IN (…)` 守卫）就会 CAS 落空、三列永远为空（本地实测 8/8 全空）。
		if _, err := c.store.SetCancelTrace(c.userID, orderID, "manual", "手动撤单请求已发出，等待交易所确认"); err != nil {
			log.Printf("[trading] cancel trace %s: %v", orderID, err)
		}
		// 请求已发出但交易所未确认 → 置「撤单中」；返回 false 表示行已终态/不存在（无需再撤）。
		if ok, err := c.store.MarkRealOrderCancelRequested(c.userID, orderID, "manual", "手动撤单请求已发出，等待交易所确认"); err != nil {
			log.Printf("[trading] cancel mark local %s: %v", orderID, err)
		} else if !ok {
			log.Printf("[trading] cancel mark local %s skipped: 已终态或不存在（留痕已单独补齐）", orderID)
		}
	}
	return nil
}

// HaltAllFailure §0925EVE-A2：kill-switch 批量撤单中单笔失败的明细。
// 为什么要带 order_id+原因：旧实现撤单失败只 log+continue，操作者按下"停止交易"后
// 只看到一个成功计数——没撤掉的单仍在网关挂着，却对触发者完全不可见（本仓主题「降级报成功」）。
// English: one per-order cancel failure (order id + reason) surfaced to the caller.
type HaltAllFailure struct {
	OrderID string `json:"order_id"` // 撤单失败的委托号；"-"/非单号值表示批量前置环节失败（如清单读取）
	Reason  string `json:"reason"`   // 失败原因（网关错误文本），供前端逐条展示
}

// HaltAllResult §0925EVE-A2：HaltAll 的结构化返回。
// Cancelled 保留旧"成功笔数"语义（HTTP 响应字段名不变，向后兼容）；Failed 是新增的
// 失败明细数组——恒非 nil（JSON 序列化成 []而非 null），前端据此无条件渲染。
//
// §CANCEL-STATE（2026-10-28）语义收窄：Cancelled 现在的含义是"**撤单请求已发出**笔数"
// （本地行进入「撤单中」等交易所确认），不再是"已确认撤成"。字段名保持不变以免破坏前端契约，
// 但前端文案已同步改成"已发出撤单请求，等待交易所确认"。
// English: structured HaltAll result; Cancelled counts cancel requests accepted by the gateway
// (orders now sit in 撤单中 awaiting exchange confirmation), Failed is always non-nil.
type HaltAllResult struct {
	Cancelled int              `json:"cancelled"` // 撤单请求已发出的笔数（等待交易所确认）
	Failed    []HaltAllFailure `json:"failed"`    // 撤单失败明细（空数组=全部撤成）
}

// HaltAll §R4-1 kill-switch 配套：撤销本地账本中全部"已报"/"部成"未成交委托（非占位行）。
// 占位行（pend:，从未到达网关）不撤——由 MarkRealOrderSendFailed 降级口径处理。
// §0925EVE-A2：返回值从裸 int（只有成功数）升级为 HaltAllResult——失败笔同样必须到达
// 操作者眼前（HTTP 响应 + 前端提示 + p1 量规告警三腿），log+continue 只是留痕不是告知。
// 量规 halt_cancel_fail_count 每轮以 len(Failed) 覆写（含清零）：清零这步不能省，否则
// 上次置位的失败会一直挂着让告警处于 firing 态、恢复（resolved）永远发不出去。
// 多账号下各 Controller 覆写同一进程级量规与 settlement_diff_count 同口径（单实盘账户场景，可接受）。
// English: §R4-1 kill-switch companion — cancels every unfilled 已报/部成 (non-placeholder) order.
// §0925EVE-A2: returns a structured result (cancelled count + per-order failure list) instead of
// a bare count, and always overwrites the halt_cancel_fail_count gauge so the alert can resolve.
func (c *Controller) HaltAll() HaltAllResult {
	// failed 预分配为空切片：保证 JSON 侧是 [] 而不是 null（前端/门禁都按数组消费）
	res := HaltAllResult{Failed: make([]HaltAllFailure, 0)}
	// store==nil：控制器无账本可撤（研究环境/降级装配），按"零撤单零失败"返回，量规同步清零
	if c.store == nil {
		metrics.SetGauge("halt_cancel_fail_count", 0)
		return res
	}
	orders, err := c.store.RealOrdersForUser(c.userID)
	if err != nil {
		// 清单都读不出来时旧实现静默 return 0——kill-switch 按下后一笔没撤却显示"撤销 0 笔
		// 成功"，正是本缺陷族里最迷惑的形态。现在记为一条前置失败（OrderID 用占位符 "-"），
		// 让操作者在响应与告警里看到"为什么连清单都读不到"。
		log.Printf("[trading] HaltAll 委托清单读取失败(用户=%s): %v", c.userID, err)
		res.Failed = append(res.Failed, HaltAllFailure{OrderID: "-", Reason: "委托清单读取失败: " + err.Error()})
		metrics.SetGauge("halt_cancel_fail_count", int64(len(res.Failed)))
		return res
	}
	for _, o := range orders {
		// §P1-7 kill-switch 同样覆盖部成，撤销剩余未成交部分。
		// §CANCEL-STATE（2026-10-28）：撤单中/旧待撤别名也算在途（还没确认撤成），
		// 紧急停止要把它们一并再撤一次（幂等：网关对已撤单返回明确失败，进 Failed 明细）。
		if !isCancellableStatus(o.Status) || strings.HasPrefix(o.OrderID, "pend:") {
			continue
		}
		// §SUBSCRIPTION（2026-11-01 裁决 6，缺省关）撤单护栏：仅申购段 ∧ 0 值登记形态的行不发撤单
		// （柜台不接受撤它，发过去只得到拒单 + Failed 明细 + 前端「笔撤单请求未发出」）。
		// 白名单形状：判据只在「仅申购段 ∧ 0 值」这一类成立时跳过，其余（含字段脏的真实委托、
		// 陌生前缀）一律照撤——紧急停止不许因为一个新护栏静默漏撤真单。
		// 既有规矩「紧急停止仍撤全部可撤真实委托」的口径随之明确为"可撤的真实委托"，
		// 见 docs/IMPL_QMT_DATA_SUBSCRIPTION_20261101.md B4。
		if c.cfg.SubscriptionCancelGuard && CancelSkipsSubscriptionRow(o.Code, o.Qty, o.Price) {
			log.Printf("[trading] §SUBSCRIPTION 申购登记行不发撤单（紧急停止）order=%s code=%s qty=%d price=%.2f",
				o.OrderID, o.Code, o.Qty, o.Price)
			continue
		}
		if err := c.execRef().Cancel(o.OrderID); err != nil {
			// §0925EVE-A2：失败不再只 log——记入明细，随响应回传前端并进 p1 量规。
			// 本地行状态不动（可能仍"已报"），撤不掉的留给 SweepOrders 闭环/人工处置。
			log.Printf("[trading] HaltAll 撤单失败 %s: %v", o.OrderID, err)
			res.Failed = append(res.Failed, HaltAllFailure{OrderID: o.OrderID, Reason: err.Error()})
			continue
		}
		// §CANCEL-STATE：撤单请求已发出 ≠ 已撤。置「撤单中」等交易所确认；
		// 窗口内被交易所拒绝的（收盘集合竞价）由网关回执/快照回退，失败明细由本轮返回。
		// §FIX-20261028-F14：留痕先写（终态行也要留），再推进状态。
		if _, err := c.store.SetCancelTrace(c.userID, o.OrderID, "halt", "紧急停止撤单请求已发出，等待交易所确认"); err != nil {
			log.Printf("[trading] halt cancel trace %s: %v", o.OrderID, err)
		}
		if ok, err := c.store.MarkRealOrderCancelRequested(c.userID, o.OrderID, "halt", "紧急停止撤单请求已发出，等待交易所确认"); err == nil && ok {
			res.Cancelled++
		}
	}
	metrics.SetGauge("halt_cancel_fail_count", int64(len(res.Failed)))
	return res
}

// SweepResult 撤单闭环单轮执行摘要。
// （SweepResult is one cancel-sweep round's summary.）
type SweepResult struct {
	Cancelled  int  // 成功撤销的未成交单数
	Demoted    int  // 占位行降级为发送失败的笔数
	Skipped    int  // 时间不可解析等跳过数
	Errors     int  // 撤单失败笔数（已成交被拒/网关暂不可撤等，留回报线程处理）
	CloseSweep bool // 本轮是否执行了收盘清单
	// WindowSkipped §CANCEL-STATE（2026-10-28）：因落在禁撤窗口而**未发出**撤单请求的笔数。
	// 单列出来而不是并进 Skipped：Skipped 是"这单不需要撤"，WindowSkipped 是"想撤但现在不能撤"，
	// 两者在排障时的含义完全不同（后者说明该单还挂在柜台上）。
	WindowSkipped int // 禁撤窗口内被跳过的撤单笔数
	// SubscriptionSkipped §SUBSCRIPTION（2026-11-01 裁决 6）：因是申购登记行（仅申购段 ∧ 0 值）
	// 而未发撤单的笔数。开关关闭时恒 0（护栏不生效），所以这个数字本身就是"护栏开着且真拦到了"
	// 的证据，运维可据此判断开关键有没有按下。
	// English: cancels skipped because the row is an IPO-subscription registration (guard only;
	// stays 0 while the switch is off, which doubles as proof of the switch state).
	SubscriptionSkipped int // 申购登记行未发撤单的笔数
	// SignalGoneCancelled §SIGNAL-GONE（2026-11-05）：本轮**只因**"信号消失"而发出的撤单笔数。
	// 它并进上面的 Cancelled（撤的是同一条腿，不另开一条撤单路），单列只为让运维看得出撤单理由；
	// 开关关着时恒 0，所以这个数字本身就是"这条腿开着且真撤到了"的证据（同 SubscriptionSkipped 取向）。
	SignalGoneCancelled int
	// SignalGoneUnknown §SIGNAL-GONE：买入挂单认不出自己信号键的笔数（键不是 buy: 幂等形状，
	// 或当日决策表里没有这一行）。不并进 Skipped：Skipped 是"这单不需要撤"，这里是"这单说不清
	// 信号还在不在"。它持续不为 0 就是键空间漂移的现场证据（§C6 那把尺子又分叉了）。
	SignalGoneUnknown int
	// SignalReversedCancelled §SIGNAL-WATCH（2026-12-16）：只因"信号反转"撤的笔数。
	SignalReversedCancelled int
	// SellSignalGoneCancelled §SIGNAL-WATCH：只因"卖出判据消失"撤的笔数（并进 Cancelled，单列只为读数）。
	SellSignalGoneCancelled int
	// SellSignalGoneUnknown §SIGNAL-WATCH：卖单认不出自己键/方向不明的笔数。
	SellSignalGoneUnknown int
	// SignalGoneIdle §SIGNAL-GONE：开关开着，但当日决策表给不出"打分链还在跑"的读数
	// （今天零行／查库失败／全链停摆超过宽限）⇒ 一条都不撤。
	// 这就是 missing ≠ empty：没读数和"信号都消失了"是两种完全不同的现象，后者才该撤单。
	SignalGoneIdle bool
}
