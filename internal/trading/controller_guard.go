// controller_guard.go：自 controller.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package trading

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
)

// ReconcileOrderStates §ORDER-STATE-PULL（2026-10-30）：用网关当日委托状态校正本地在途单。
//
// 为什么需要这条腿：终态（已撤/废单/已成）在整条链上只有**推送**一条路——网关落库失败、
// outbox 丢事件、进程重启都会让 Go 永久停在「撤单中」，而「撤单中」按设计全额占用战略额度。
// 2026-10-30 的两笔卡单（300502 撞键丢终态 / 002415 重发幻影）就是这样锁死了 3.6 万空间。
//
// 本函数**只应用终态**（阶段一）：
//   - 不做"网关查无此单 → 判终态"的推断——那个方向等于放预算，误判就是多买；
//   - 本地不存在的 signal_id 不补行（对账不是建账）；
//   - 本地已是终态的不改写（秩守卫在 ApplyOrderReportTx 里还有一层）。
//
// English: pull the gateway's same-day order states and apply TERMINAL statuses only. No
// "missing ⇒ terminal" inference in phase one (that direction releases budget and can over-buy).
func (c *Controller) ReconcileOrderStates(now time.Time) {
	c.reconcileOrderStates(now, false)
}

// reconcileOrderStates force=true 跳过 30s 节流（收盘终局核对必须立刻拿到最新状态）。
// English: force skips the 30s throttle (used by the close-time final check).
func (c *Controller) reconcileOrderStates(now time.Time, force bool) {
	if c == nil || c.store == nil {
		return
	}
	c.mu.Lock()
	if !force && !c.lastOrderReconAt.IsZero() && now.Sub(c.lastOrderReconAt) < 30*time.Second {
		c.mu.Unlock()
		return
	}
	c.lastOrderReconAt = now
	c.mu.Unlock()

	gc := c.gatewayClient()
	if gc == nil {
		return
	}
	day := cntime.In(now).Format("2006-01-02")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	states, err := gc.OrderStates(ctx, day)
	if err != nil || states == nil {
		// 网关不可达是常态（熔断/重启）：不刷屏，排障时能看到最近一次失败即可。
		log.Printf("[trading] §ORDER-STATE-PULL 拉取网关委托状态失败(day=%s): %v", day, err)
		return
	}
	rows := states.Orders
	fixed := 0
	for _, row := range rows {
		if row.SignalID == "" || !store.IsTerminalOrderStatus(row.Status) {
			continue
		}
		cur, qerr := c.store.RealOrderStatusForUser(c.userID, row.SignalID)
		if qerr != nil || cur == "" || store.IsTerminalOrderStatus(cur) {
			continue
		}
		reason := "§ORDER-STATE-PULL 网关委托状态对账（" + row.Status + "）"
		action, aerr := c.store.ApplyOrderReportTx(store.RealOrder{
			OrderID:   row.OrderID,
			SignalID:  row.SignalID,
			Code:      row.Code,
			Side:      row.Side,
			Status:    row.Status,
			Price:     row.Price,
			Qty:       row.Qty,
			CreatedAt: row.CreatedAt,
			UserID:    c.userID,
			Reason:    reason,
		})
		if aerr != nil {
			log.Printf("[trading] §ORDER-STATE-PULL 收敛失败 signal=%s -> %s: %v", row.SignalID, row.Status, aerr)
			continue
		}
		if action != store.OrderReportAdvanced {
			continue
		}
		fixed++
		log.Printf("[trading] §ORDER-STATE-PULL 本地单收敛 signal=%s %s: %s -> %s",
			row.SignalID, row.Code, cur, row.Status)
		opslog.Logf("quant", "订单状态对账收敛 %s %s %s → %s（本地曾停滞）",
			row.SignalID, row.Code, cur, row.Status)
	}
	if fixed > 0 {
		log.Printf("[trading] §ORDER-STATE-PULL 本轮收敛 %d 笔停滞委托（day=%s）", fixed, day)
	}
	c.reconcileMissingOrders(day, states)
	// §ORDER-STATE-PULL-STALE（2026-11-02，缺省关）：阶段一/二的候选都来自**当日**委托表，
	// 历史日的在途行永远进不了判据——现网两笔 10-30 的「撤单中」因此挂了三个交易日。
	// 这一腿按自己的节流走（10 分钟一次），开关关时直接返回，今天行为逐字节不变。
	c.reconcileStaleLocalOrders(now)
}

// staleRow 一条跨交易日仍未收敛的本地委托行（§ORDER-STATE-PULL-STALE 的候选单元）。
type staleRow struct {
	orderID, signalID, code, status, day, side string
}

// stalePullEvery §ORDER-STATE-PULL-STALE 的节流：跨日行不急，10 分钟一趟足够。
// 为什么不用阶段一的 30s：每趟要按**每个历史日**各拉一次网关账，代价高一个量级，
// 而这些行的正确性只关系到"账面残留与额度释放"，不关系到当日发单。
const stalePullEvery = 10 * time.Minute

// staleMissLimit 连续多少轮"该日网关账里没有这笔"才判废单。与阶段二同值（6），
// 保持"放额度"这条方向上的证据强度一致，不因为换了个日就放宽。
const staleMissLimit = 6

// stalePullMaxDays 最多回溯几个历史交易日：只清最近挂着的账，不去翻几个月前的老行。
const stalePullMaxDays = 5

// reconcileStaleLocalOrders §ORDER-STATE-PULL-STALE（2026-11-02，owner 令，缺省关）：
// 把拉取对账用到**跨交易日**的本地非终态行上。
//
// 成因（不是猜测，是现网读数）：reconcileOrderStates 拉的是 `day=今天`，阶段二的候选又按
// `strings.HasPrefix(o.CreatedAt, day)` 过滤，所以 10-30 那两笔 600362「撤单中」在 11-02
// 既进不了阶段一（当日账里没有它的终态），也进不了阶段二（当日过滤把它挡掉）——
// 结构上永远不会被收敛，运维面只剩一条 CANCEL_UNRESOLVED。
//
// 三条边界与阶段二同源，一条都不许放宽：
//   - ① 只认真实委托号：pend:/seq:/空 引用本来就不在柜台账里，按缺失判终态＝凭空放预算；
//   - ② 该日的网关账必须**非空**：整天零行时"查无此单"不是证据（库被重置/归档/那天就没上送），
//     与阶段二的"新鲜且非空快照"同一条取向，只是历史日没有 age 可判，所以只判非空；
//   - ③ 单日一轮要收 ≥3 笔视为"那本账坏了"而不是"同时有三笔幻影"，只告警不动钱。
//
// 方向性说明：先应用网关给出的**真实终态**（零推断），只有连续 6 轮查无此单才判废单；
// 两者都写 opslog，复盘能看出是哪条腿放的额度。
// English: reconcile non-terminal local rows from previous trading days against the gateway's
// per-day ledger. Default off; reuses phase two's three quality gates without relaxing any.
func (c *Controller) reconcileStaleLocalOrders(now time.Time) {
	if c == nil || c.store == nil {
		return
	}
	c.mu.RLock()
	cfg := c.cfg
	last := c.lastStalePullAt
	c.mu.RUnlock()
	if !cfg.OrderStatePullStaleOn() {
		return // 缺省＝今天行为：一次网关请求都不多发
	}
	if !last.IsZero() && now.Sub(last) < stalePullEvery {
		return
	}
	gc := c.gatewayClient()
	if gc == nil {
		return
	}
	all, err := c.store.RealOrdersForUser(c.userID)
	if err != nil {
		return
	}
	today := cntime.In(now).Format("2006-01-02")
	// 候选：非终态 + 创建日是**过去**的交易日 + 真实委托号（闸①）。
	byDay := map[string][]staleRow{}
	for _, o := range all {
		if store.IsTerminalOrderStatus(o.Status) {
			continue
		}
		created := strings.TrimSpace(o.CreatedAt)
		if len(created) < 10 {
			continue
		}
		d := created[:10]
		if d >= today {
			continue // 当日行归阶段一/二，这里只处理跨日的，两套判据不许互相重叠
		}
		if o.OrderID == "" || strings.HasPrefix(o.OrderID, "pend:") || strings.HasPrefix(o.OrderID, "seq:") {
			continue // 闸①
		}
		byDay[d] = append(byDay[d], staleRow{orderID: o.OrderID, signalID: o.SignalID, code: o.Code, status: o.Status, day: d, side: o.Side})
	}
	if len(byDay) == 0 {
		c.mu.Lock()
		c.lastStalePullAt = now // 没有候选也要推进节流戳，否则每 30s 全表扫一遍 orders
		c.mu.Unlock()
		return
	}
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	if len(days) > stalePullMaxDays {
		days = days[len(days)-stalePullMaxDays:] // 回溯上限：只清最近的，不翻旧账
	}
	c.mu.Lock()
	c.lastStalePullAt = now
	c.mu.Unlock()

	for _, d := range days {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		states, err := gc.OrderStates(ctx, d)
		cancel()
		if err != nil || states == nil {
			log.Printf("[trading] §ORDER-STATE-PULL-STALE 该日账拉不到（day=%s），不动钱: %v", d, err)
			continue
		}
		// 闸②：整日零行＝"那天网关本上没东西"，不是"这笔单不存在"。
		if len(states.Orders) == 0 {
			log.Printf("[trading] §ORDER-STATE-PULL-STALE 跳过 day=%s：网关该日账为空（查无此单不构成证据）", d)
			continue
		}
		present := make(map[string]GatewayOrderState, len(states.Orders))
		for _, r := range states.Orders {
			if r.SignalID != "" {
				present[r.SignalID] = r
			}
		}
		var toVoid []staleRow
		c.mu.Lock()
		if c.stalePullMiss == nil {
			c.stalePullMiss = map[string]int{}
		}
		for _, row := range byDay[d] {
			key := d + "|" + row.signalID // 分日计数：同一把 signal 在不同日各自独立
			gw, ok := present[row.signalID]
			if !ok {
				c.stalePullMiss[key]++
				if c.stalePullMiss[key] >= staleMissLimit {
					toVoid = append(toVoid, row)
					delete(c.stalePullMiss, key)
				}
				continue
			}
			delete(c.stalePullMiss, key) // 看到一次就清零（与阶段二同款，防"见过一次就永远计数"）
			if !store.IsTerminalOrderStatus(gw.Status) {
				continue // 网关也还没终态：这笔确实还在途，什么都不做
			}
			// 真实终态优先：零推断，直接把网关的事实写回本地。
			if _, aerr := c.store.ApplyOrderReportTx(store.RealOrder{
				OrderID: row.orderID, SignalID: row.signalID, Code: row.code, Side: row.side,
				Status: gw.Status, Price: gw.Price, Qty: gw.Qty, CreatedAt: gw.CreatedAt,
				UserID: c.userID,
				Reason: "§ORDER-STATE-PULL-STALE 网关 " + d + " 日账终态对账（" + gw.Status + "）",
			}); aerr != nil {
				log.Printf("[trading] §ORDER-STATE-PULL-STALE 应用终态失败 %s -> %s: %v", row.signalID, gw.Status, aerr)
				continue
			}
			log.Printf("[trading] §ORDER-STATE-PULL-STALE 跨日收敛：%s %s %s → %s（day=%s）",
				row.signalID, row.code, row.status, gw.Status, d)
			opslog.Logf("quant", "跨日委托终态对账收敛 %s %s %s → %s（day=%s）", row.signalID, row.code, row.status, gw.Status, d)
		}
		c.mu.Unlock()
		// 闸③：单日一轮要收 ≥3 笔缺失＝更像那本账坏了，不动钱。
		if len(toVoid) >= 3 {
			opslog.Logf("quant", "§ORDER-STATE-PULL-STALE **未执行**判废：day=%s 单轮成片缺失 %d 笔（按网关账异常处理）", d, len(toVoid))
			log.Printf("[trading] §ORDER-STATE-PULL-STALE 跳过判废 day=%s：单轮缺失 %d 笔（成片缺失不动钱）", d, len(toVoid))
			continue
		}
		for _, row := range toVoid {
			if _, err := c.store.ApplyOrderReportTx(store.RealOrder{
				OrderID: row.orderID, SignalID: row.signalID, Code: row.code,
				Status: "废单", CreatedAt: now.Format(time.RFC3339), UserID: c.userID,
				Reason: "§ORDER-STATE-PULL-STALE 连续 6 轮网关 " + d + " 日账查无此单（真实号+该日账非空+非成片缺失）",
			}); err != nil {
				log.Printf("[trading] §ORDER-STATE-PULL-STALE 判废失败 %s: %v", row.signalID, err)
				continue
			}
			log.Printf("[trading] §ORDER-STATE-PULL-STALE：跨日 %s %s 连续 %d 轮查无此单，判废单（day=%s）",
				row.signalID, row.code, staleMissLimit, d)
			opslog.Logf("quant", "跨日委托判废 %s %s 连续 %d 轮网关查无此单 → 废单（day=%s）",
				row.signalID, row.code, staleMissLimit, d)
		}
	}
}

// reconcileMissingOrders §ORDER-STATE-PULL 阶段二（2026-10-30，owner 裁决**默认开**）：
// 本地「撤单中」且持有真实委托号的单，连续 N 轮在网关当日委托状态里查无此单 → 判废单释放额度。
//
// 默认开的代价是"缺失"成了放预算的证据，所以配了三道质量闸（见下面 ①②③ 注释，方案 §8.3）：
//   - ① 只对真实委托号生效（pend:/seq: 占位本来就是本地引用，不在网关账里）；
//   - ② 必须有新鲜且非空的券商委托表快照（网关没看到柜台时，查无 ≠ 不存在）；
//   - ③ 单轮待收敛 ≥3 笔视为网关账异常，只告警不动钱；
//   - N 与网关 manual_sync_miss_limit 同值（6 轮 ≈ 3 分钟），远长于正常回报延迟；
//     每条收敛都写 opslog，便于复盘。显式关闭：rules.qmt.order_state_pull_close_missing=false。
func (c *Controller) reconcileMissingOrders(day string, states *GatewayOrderStates) {
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if !cfg.OrderStatePullCloseMissingOn() || states == nil || len(states.Orders) == 0 {
		return
	}
	// 质量闸②：必须有一张**新鲜且非空**的券商委托表快照。没有它，"网关账里没有"只是
	// "网关今天没看到柜台"，不是"柜台没有这笔单"（网关库被重置/桥刚起来都会是这个形态）。
	// 窗口取 180s：委托表快照正常节拍 10~30s，3 分钟仍无新快照就当不可信。
	if states.SnapshotN <= 0 || states.SnapshotAge < 0 || states.SnapshotAge > 180 {
		log.Printf("[trading] §ORDER-STATE-PULL 阶段二跳过：券商委托表快照不可信 n=%d age=%ds",
			states.SnapshotN, states.SnapshotAge)
		return
	}
	// 按信号号建立券商在册集合，下面只对本地仍挂在撤单态的单做收敛判定。
	present := make(map[string]bool, len(states.Orders))
	for _, r := range states.Orders {
		if r.SignalID != "" {
			present[r.SignalID] = true
		}
	}
	all, err := c.store.RealOrdersForUser(c.userID)
	if err != nil {
		return
	}
	const missLimit = 6
	now := time.Now()
	c.mu.Lock()
	if c.orderMissingHits == nil {
		c.orderMissingHits = map[string]int{}
	}
	type demote struct {
		sid, code, oid string
	}
	var toDemote []demote
	for _, o := range all {
		if o.Status != "撤单中" && o.Status != "已报待撤" && o.Status != "部成待撤" {
			delete(c.orderMissingHits, o.SignalID)
			continue
		}
		if !strings.HasPrefix(o.CreatedAt, day) {
			continue
		}
		// 质量闸①：占位引用本来就不在柜台委托表里，按缺失判终态等于凭空放预算。
		if strings.HasPrefix(o.OrderID, "pend:") || strings.HasPrefix(o.OrderID, "seq:") || o.OrderID == "" {
			continue
		}
		if present[o.SignalID] {
			delete(c.orderMissingHits, o.SignalID)
			continue
		}
		c.orderMissingHits[o.SignalID]++
		if c.orderMissingHits[o.SignalID] >= missLimit {
			toDemote = append(toDemote, demote{sid: o.SignalID, code: o.Code, oid: o.OrderID})
			delete(c.orderMissingHits, o.SignalID)
		}
	}
	c.mu.Unlock()
	// 质量闸③：单轮要收 3 笔以上，更像"网关那本账坏了"而不是"同时有三笔幻影单"——
	// 这种情况下不动钱，只把现象喊出来（放预算的方向错一次就是多买一笔）。
	if len(toDemote) >= 3 {
		opslog.Logf("quant", "§ORDER-STATE-PULL 阶段二**未执行**：单轮待收敛 %d 笔（成片缺失按网关账异常处理），day=%s 快照 n=%d age=%ds",
			len(toDemote), day, states.SnapshotN, states.SnapshotAge)
		log.Printf("[trading] §ORDER-STATE-PULL 阶段二跳过：单轮待收敛 %d 笔（成片缺失不动钱，请核网关账）", len(toDemote))
		return
	}
	for _, d := range toDemote {
		reason := "§ORDER-STATE-PULL 连续 6 轮网关查无此单（阶段二，默认开；真实号+可信快照+非成片缺失）"
		if _, err := c.store.ApplyOrderReportTx(store.RealOrder{
			OrderID: d.oid, SignalID: d.sid, Code: d.code, Side: SideBuy,
			Status: "废单", CreatedAt: now.Format(time.RFC3339), UserID: c.userID, Reason: reason,
		}); err != nil {
			log.Printf("[trading] §ORDER-STATE-PULL 阶段二收敛失败 %s: %v", d.sid, err)
			continue
		}
		log.Printf("[trading] §ORDER-STATE-PULL 阶段二：%s %s 连续 %d 轮查无此单，判废单", d.sid, d.code, missLimit)
		opslog.Logf("quant", "订单状态阶段二收敛 %s %s 连续 %d 轮网关查无此单 → 废单",
			d.sid, d.code, missLimit)
	}
}

// signalGoneLiveness §SIGNAL-GONE（2026-11-05）：把当日动态仓位快照折成"这条信号还在不在被算"的视图。
//
// 为什么用 signal_decisions 而不是另建一本"在途信号账"：这张表由打分链每一轮、每一条信号都写
// （放行/被拦/跳过都落行，见 engine.persistDynBuyDecision），同键 last-write 只刷新 at，
// 所以"at 还在一起变老"就是"这一轮又算出它了"的现成读数。再造一本账就是第二个真源，
// 而本仓库最贵的错误恰恰是"两处各记一份、其中一份没人更新"。
//
// 三态不许折叠（missing ≠ empty ≠ stale）：
//   - loaded=false：查库失败/没库 —— 什么都不做；
//   - loaded=true 且 lastAt 空：今天一条决策都没有 —— 同样是"不知道"，不是"信号全消失"；
//   - freshest 老过宽限：整条打分链停摆（崩了/熔断/休市），此时所有行的 at 一起变老，
//     "信号消失"和"没人算了"根本分不开 —— 一律不撤（撤错的方向是少买，但当日幂等键下
//     撤掉的单不会补挂，见 config.SignalGoneCancelSec 的缺省关理由）。
//
// §SIGNAL-WATCH（2026-12-16）：真源改成 signal_live（引擎每轮写、SweepOrders 每轮读一次）。
type signalGoneLiveness struct {
	// lastAt 是 委托幂等键 → 该信号当日最后一次被算出的时刻（buy:/sell: 共用同一张 map）。
	lastAt map[string]time.Time
	// bearByCode 纯码 → 最后一次出现卖出方向读数的时刻（反转判据）。
	bearByCode map[string]time.Time
	// freshest 心跳 @chain 的时刻；零值＝今天没有心跳（不是"链停了"，是"没有读数"）。
	freshest time.Time
	// loaded 读数是否真的拿到（与"拿到了但是空的"分开）。
	loaded bool
}

// signalGoneLivenessFor 读当日活性表并折叠成视图。只在两把开关至少一把开着时调用
// （全关＝零次查询＝今天的原样行为）。
func (c *Controller) signalGoneLivenessFor(day string) signalGoneLiveness {
	view := signalGoneLiveness{lastAt: map[string]time.Time{}, bearByCode: map[string]time.Time{}}
	if c.store == nil || day == "" {
		return view
	}
	rows, err := c.store.SignalLiveForDay(c.userID, day)
	if err != nil {
		log.Printf("[trading] §SIGNAL-WATCH 读当日活性表失败（当作不知道，一条都不撤）day=%s: %v", day, err)
		return view
	}
	view.loaded = true
	for _, x := range rows {
		at, perr := time.Parse(time.RFC3339, x.At)
		if perr != nil {
			continue
		}
		if x.Key == SignalLiveChainKey {
			// 心跳：只推进 freshest，不进 lastAt（@chain 不是委托键）。
			if at.After(view.freshest) {
				view.freshest = at
			}
			continue
		}
		if strings.HasPrefix(x.Key, signalLiveBearPfx) {
			code := strings.TrimPrefix(x.Key, signalLiveBearPfx)
			if prev, ok := view.bearByCode[code]; !ok || at.After(prev) {
				view.bearByCode[code] = at
			}
			continue
		}
		if prev, ok := view.lastAt[x.Key]; !ok || at.After(prev) {
			view.lastAt[x.Key] = at
		}
	}
	return view
}

// signalWatchVerdict 返回 (reversed, gone, unknown)。三个都不成立 ⇒ 这一单不因信号动它。
//
// 不变量：I-1 反转不需要宽限，消失需要宽限；I-2 缺失 ≠ 为零（键不在表里 ⇒ 不知道）；
// I-3 卖单绝不因多头信号撤（卖侧的"反转"= 判据线回穿 ⇒ 不再产出 ⇒ 走消失那条腿）。
func signalWatchVerdict(live signalGoneLiveness, o store.RealOrder, now time.Time,
	day string, buyGrace, sellGrace time.Duration) (bool, bool, bool) {
	key, scope, known := NormalizeOrderSignalID(o.SignalID, day)
	// 做 T 腿（t0:）不在本腿射程：不撤，也不计 Unknown（它不是"认不出的信号键"）。
	if !known && strings.HasPrefix(strings.TrimSpace(o.SignalID), "t0:") {
		return false, false, false
	}
	// 该方向的开关关着 ⇒ 这一单根本不在射程（既不算 Unknown，也不撤）。
	// 少了这一条，只开卖侧时 buyGrace=0 会把所有买单判成"一过就消失"。
	if o.Side == SideBuy && buyGrace <= 0 {
		return false, false, false
	}
	if o.Side == SideSell && sellGrace <= 0 {
		return false, false, false
	}
	// 方向必须与键空间一致：sell: 键挂在买单上说明键空间漂移了 ⇒ 不知道（绝不猜）
	if known && (scope == SignalScopeBuy) != (o.Side == SideBuy) {
		known = false
	}
	grace := buyGrace
	if known && scope == SignalScopeSell {
		if sellGrace <= 0 {
			return false, false, false // 卖侧开关关着：这一单不在射程，也不是"不知道"
		}
		grace = sellGrace
	}
	// 反转只对买单成立：卖单方向见 §1 I-3（多头信号绝不撤卖单）。
	reversedNow := func() bool {
		if !known || scope != SignalScopeBuy {
			return false
		}
		at, ok := live.bearByCode[pureCodeOfKey(key)]
		return ok && now.Sub(at) <= grace
	}
	var lastAt time.Time
	var seen bool
	if known {
		lastAt, seen = live.lastAt[key]
	}
	switch {
	case !known || !seen:
		// 键从没被算过 = 不知道。但已经转向的票，买键不再产出是正常的：
		// 那是"反转"，不是 Unknown 噪声（理由优先级也要它赢过 gone）。
		if reversedNow() {
			return true, false, false
		}
		return false, false, true
	case reversedNow():
		return true, false, false // 买键仍活，但本票反向读数新鲜 ⇒ 反转
	case now.Sub(lastAt) > grace:
		return false, true, false // 消失
	}
	return false, false, false // 活着
}

// pureCodeOfKey：key 形如 <ns>:<纯码>:...，第 2 段就是纯码（买入裸码、卖出纯码，两者同形）。
func pureCodeOfKey(key string) string {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// SweepOrders §R4-1 撤单闭环主入口（30s 节流，由引擎 5s 循环调用）：
//  1. 未成交超时自动撤：orders 表 状态=已报 且滞留超过 cancel_stale_sec（默认 120s）→
//     调网关撤单，成功即把本地行推进为"已撤"。撤单被拒（已成交/交易所号未回报）不重试强撤，
//     交由回报线程（§R4-4 单调状态机）推进真实状态；
//  2. 占位行清理：pend: 占位（从未到达网关）滞留超时 → MarkRealOrderSendFailed 降级，
//     释放同 signal_id 重试通道，不再整天虚耗买入纪律预算；
//  3. 收盘清单：到达 close_sweep_at（北京时，默认 14:52）且当日未执行过 → 对当日全部
//     "已报"未成交委托撤单（A 股收盘前清掉悬置单，资金/持仓状态归零进清算）。
//
// 熔断中跳过（网关不可达时撤单必然失败，避免错误风暴）。English: §R4-1 cancel-loop entry
// (30s throttled, called from the engine's 5s cycle): stale unfilled auto-cancel, placeholder
// demotion, and the once-a-day pre-close cancel list. Skipped while the breaker is open.
// §C1b：函数最前面有一段**不受** Enabled/Tripped/cancel_stale_sec 管辖的跨日陈旧买单无条件
// 降级（纯本地账），下面的网关撤单主循环才受既有早退约束。
func (c *Controller) SweepOrders(now time.Time) *SweepResult {
	// §ORDER-STATE-PULL（2026-10-30）：先用网关当日委托状态校正本地在途单。
	// 放在所有早退之前：熔断/关闭时更需要它（那时推送腿本身可能就是断的）。
	c.ReconcileOrderStates(now)
	// §C1b（2026-09-22 修复批）跨日陈旧买单无条件清扫：A 股委托收盘即失效，前日的
	// 已报/部成 买单必然是僵尸行；此路解冻不依赖网关可达（旧行为在熔断/关闭/
	// cancel_stale_sec=-1 下整体早退，网关崩溃遗留挂单永无兜底）。30s 独立节流。
	if c.store != nil {
		c.mu.RLock()
		lastStale := c.lastStaleSweepAt
		c.mu.RUnlock()
		if now.Sub(lastStale) >= 30*time.Second {
			c.mu.Lock()
			c.lastStaleSweepAt = now
			c.mu.Unlock()
			beforeDay := cntime.In(now).Format("2006-01-02")
			n, err := c.store.SweepStaleBuyOrders(c.userID, beforeDay)
			if err != nil {
				log.Printf("[trading] §C1b 跨日陈旧买单清扫失败: %v", err)
			} else if n > 0 {
				log.Printf("[trading] §C1b 跨日陈旧买单降级废单 %d 笔（账户=%s，早于 %s）", n, c.userID, beforeDay)
				opslog.Logf("quant", "跨日陈旧买单无条件降级 %d笔 账户=%s 早于%s（网关撤单路未覆盖部分的本地兜底）", n, c.userID, beforeDay)
			}
		}
	}
	c.mu.RLock()
	cfg := c.cfg
	last := c.lastSweepAt
	c.mu.RUnlock()
	if !cfg.Enabled || c.store == nil || c.Tripped() {
		return nil
	}
	if now.Sub(last) < 30*time.Second {
		return nil
	}
	c.mu.Lock()
	c.lastSweepAt = now
	c.mu.Unlock()

	// 阈值解析：-1=关闭自动撤单；0=默认 120s
	staleSec := cfg.CancelStaleSec
	if staleSec == 0 {
		staleSec = 120
	}

	// 收盘清单判定：北京时到达 close_sweep_at（默认 1452）且本交易日未执行过
	bj := cntime.In(now)
	day := bj.Format("20060102")
	hhmm := bj.Hour()*100 + bj.Minute()
	closeAt := cfg.CloseSweepAt
	if closeAt == 0 {
		closeAt = 1452
	}
	// §CANCEL-STATE（2026-10-28）禁撤窗口闸：集合竞价期间交易所不接受撤单，整轮网关撤单跳过。
	// 为什么要在这里（而不是循环内）判断：收盘清单的"当日一次"标记必须在被窗口挡掉时**不消费**，
	// 否则这一轮被跳过之后，当天就再也不会执行收盘清单（标记已置位），悬置单只能等次日兜底。
	windowBlocked, windowLabel := c.windowsRef().CancelBlocked(now)
	closeSweep := false
	if closeAt > 0 && hhmm >= closeAt && data.IsTradingDay(bj) {
		c.mu.RLock()
		lastDay := c.lastCloseSweepDay
		c.mu.RUnlock()
		if lastDay != day && !windowBlocked {
			c.mu.Lock()
			c.lastCloseSweepDay = day
			c.mu.Unlock()
			closeSweep = true
		}
	}
	// §SIGNAL-GONE（2026-11-05）：`cancel_stale_sec=-1`（整条超时撤单关掉）不再连带关掉
	// "信号消失即撤"——那是运维关掉超时撤单、但仍希望挂单跟着信号走时唯一能表达的形状。
	// 开关关着时这里一个字节都不变（与今天的早退完全同条件）。
	signalGoneOn := cfg.SignalGoneCancelSec > 0
	sellGoneOn := cfg.SellSignalGoneCancelSec > 0
	signalWatchOn := signalGoneOn || sellGoneOn
	if staleSec < 0 && !closeSweep && !signalWatchOn {
		return nil // 自动撤单已关闭、未到收盘清单时刻，且没有信号监测这条腿
	}

	orders, err := c.store.RealOrdersForUser(c.userID)
	if err != nil {
		log.Printf("[trading] 撤单闭环读取订单失败: %v", err)
		return nil
	}
	res := &SweepResult{CloseSweep: closeSweep}
	// §SIGNAL-WATCH（2026-12-16）：把"今天这一轮打分链还在不在跑、每条信号最后一次算出是什么时候"
	// 读一次（整轮只读一次，不按单反复查库）。两把开关都关着时连查库都不发生 ⇒ 与今天逐字节同形。
	live := signalGoneLiveness{}
	buyGrace := time.Duration(cfg.SignalGoneCancelSec) * time.Second
	sellGrace := time.Duration(cfg.SellSignalGoneCancelSec) * time.Second
	if signalWatchOn {
		live = c.signalGoneLivenessFor(day)
		maxGrace := buyGrace
		if sellGrace > maxGrace {
			maxGrace = sellGrace
		}
		if !live.loaded || live.freshest.IsZero() {
			res.SignalGoneIdle = true // 查库失败 / 今天没有心跳：不是"全消失"，是"没有读数"
		}
		if maxGrace > 0 && !live.freshest.IsZero() && now.Sub(live.freshest) > maxGrace {
			res.SignalGoneIdle = true // 心跳自己停了：整条腿闭嘴，交给 stale/sweep
			log.Printf("[trading] §SIGNAL-WATCH 未启用本轮：当日心跳停在 %s 前（最宽宽限 %s），"+
				"判为打分链停摆而非信号消失，本轮不因信号撤单", live.freshest.Format(time.RFC3339), maxGrace)
		}
	}
	signalWatchActive := signalWatchOn && !res.SignalGoneIdle
	for _, o := range orders {
		// §P1-7 超时撤单范围扩展到部成：已报/部成 均可能剩余未成交，需自动撤销。
		// §CANCEL-STATE（2026-10-28）：「撤单中」不重复发撤单请求——它已经有一笔在途的撤单请求，
		// 再发就是重复撤（交易所对已撤单会回失败，徒增噪声）。它的收敛交给网关的快照路径
		// （撤单生效→终态；连续 N 轮未生效→§CANCEL-REJECT 回退在途态）。
		// §505：待核对单（结果未知态）与已报同权，继续计入在途撤单集合。
		if o.Status != "已报" && o.Status != "部成" && o.Status != "待核对" {
			continue
		}
		// §MANUAL-SYNC（2026-10-28）手动委托不参与例行自动撤单/收盘清场：
		// 券商 App 里手下的单（signal_id=ext:<委托号>）是用户自己的动作，超时 120s
		// 就被系统撤掉属于越权误杀；紧急停止（HaltAll）仍会连它们一起撤。
		if strings.HasPrefix(o.SignalID, "ext:") {
			continue
		}
		// §SUBSCRIPTION（2026-11-01 裁决 6，缺省关）例行超时撤单/收盘清场同样跳过申购登记行。
		// 单列一个计数而不并进 Skipped：Skipped 是"这单不需要撤"，SubscriptionSkipped 是
		// "这类行压根不是可撤对象"，两者在排障时的含义不同（同 WindowSkipped 的分列理由）。
		if c.cfg.SubscriptionCancelGuard && CancelSkipsSubscriptionRow(o.Code, o.Qty, o.Price) {
			res.SubscriptionSkipped++
			continue
		}
		at, perr := time.Parse(time.RFC3339, o.CreatedAt)
		if perr != nil {
			res.Skipped++
			continue
		}
		age := now.Sub(cntime.In(at))
		// §C2 软回踩买单：优先用按单超时（timeout_sec>0），否则沿用全局 cancel_stale_sec。
		// 卖单不受 entry_timeout_sec 影响（它只约束回踩入场单）。
		// English: §C2 pullback buys use their per-order timeout when set; sells keep the global value.
		orderStale := staleSec
		if o.Side == "买入" && o.TimeoutSec > 0 {
			orderStale = o.TimeoutSec
		}
		orderStaleAfter := time.Duration(orderStale) * time.Second
		if strings.HasPrefix(o.OrderID, "pend:") {
			// 占位行从未到达网关：超时降级为"发送失败"（同 signal_id 可重试）
			if orderStale > 0 && age > orderStaleAfter {
				if err := c.store.MarkRealOrderSendFailed(c.userID, o.SignalID); err == nil {
					res.Demoted++
				} else {
					res.Errors++
				}
			}
			continue
		}
		// §SIGNAL-WATCH（2026-12-16）信号腿：反转（买单）/ 消失（买卖两侧）/ 未知三态。
		// 逐单不再有 o.Side == SideBuy 外闸——方向由 verdict 自证（外闸会让卖单永远进不了这条腿）。
		// 触发条件只是多一个，撤单仍然只走下面同一次 RequestCancel。
		reversed, gone, unknown := false, false, false
		if signalWatchActive {
			reversed, gone, unknown = signalWatchVerdict(live, o, now, day, buyGrace, sellGrace)
			if unknown {
				if o.Side == SideSell {
					res.SellSignalGoneUnknown++
				} else {
					res.SignalGoneUnknown++
				}
			}
		}
		staleHit := orderStale > 0 && age > orderStaleAfter
		if !(staleHit || closeSweep || gone || reversed) {
			continue
		}
		// §TRADE-CARD（2026-11-05）：撤单理由在这里一次算定，后面**留痕、动作快照、提醒文案**
		// 三处都吃同一个变量——三个触发条件在次日的含义完全不同（"到期了"要查 cancel_stale_sec、
		// "信号消失了"要查打分链、"收盘清场"每天都发生），折成一句就把三条排障线索抹成一条。
		// 优先级 signal_reversed > signal_gone > close_sweep > sweep。
		traceSource, traceReason := SweepSourceSweep, "例行超时撤单：挂单超过 cancel_stale_sec 未成交，撤单请求已发出，等待交易所确认"
		switch {
		case reversed && !staleHit && !closeSweep:
			traceSource = SweepSourceSignalReversed
			traceReason = fmt.Sprintf(
				"买入信号反转即撤：该股本轮出现卖出方向活跃信号（%d 秒内），撤单请求已发出，等待交易所确认",
				int(buyGrace.Seconds()))
		case gone && !staleHit && !closeSweep:
			traceSource = SweepSourceSignalGone
			if o.Side == SideBuy {
				traceReason = fmt.Sprintf("信号消失即撤：该买入信号超过 %d 秒未再被算出，撤单请求已发出，等待交易所确认",
					cfg.SignalGoneCancelSec)
			} else {
				traceReason = fmt.Sprintf("卖出判据已不成立：该卖出信号超过 %d 秒未再被算出，撤单请求已发出，等待交易所确认",
					cfg.SellSignalGoneCancelSec)
			}
		case closeSweep && !staleHit:
			traceSource = SweepSourceClose
			traceReason = "收盘清单撤单请求已发出，等待交易所确认"
		}
		// §TRADE-CARD / §BUY-REPRICE（2026-11-05）：撤单只有一条出口 RequestCancel——
		// 窗口闸、撤单调用、orders.cancel_* 留痕、状态推进、动作快照五件事都在那一处做完。
		// 本函数的三个触发条件（超时/信号消失/收盘清单）与 VWAP 改价那条腿共用它，
		// 所以不会出现"某条腿撤了单但卡上没有留痕"这种形状。
		switch c.RequestCancel(o, traceSource, traceReason, now, day) {
		case CancelWindowBlocked:
			res.WindowSkipped++
		case CancelRefused, CancelStateNotAdvanced:
			res.Errors++
			log.Printf("[trading] 自动撤单未成功 %s(%s %s qty=%d, 滞留%s)，下轮再评估",
				o.OrderID, o.Code, o.Side, o.Qty, age.Round(time.Second))
		case CancelRequested:
			res.Cancelled++
			switch traceSource {
			case SweepSourceSignalGone:
				res.SignalGoneCancelled++
				if o.Side == SideSell {
					res.SellSignalGoneCancelled++
				}
			case SweepSourceSignalReversed:
				res.SignalReversedCancelled++
			}
			metrics.OrdersCancelled() // §R4-9 撤单计数
			log.Printf("[trading] 自动撤单请求已发出 %s %s %s qty=%d (滞留%s, 收盘清单=%v, 撤单来源=%s, 状态=撤单中)",
				o.OrderID, o.Code, o.Side, o.Qty, age.Round(time.Second), closeSweep, traceSource)
		}
	}
	if signalGoneOn {
		// 三个读数一条不落全打：撤了几笔（SignalGoneCancelled）、几笔说不清（Unknown）、
		// 整链是否停摆（Idle）。少了任何一项，"这条腿今天到底在不在工作"就只能靠猜。
		// 保留旧行（历史日志对账锚点），新增 §SIGNAL-WATCH 行补卖侧/反转读数。
		log.Printf("[trading] §SIGNAL-GONE 本轮宽限=%s 因消失撤单=%d 键未知=%d 读数不可用=%v",
			buyGrace, res.SignalGoneCancelled-res.SellSignalGoneCancelled, res.SignalGoneUnknown, res.SignalGoneIdle)
	}
	if signalWatchOn {
		log.Printf("[trading] §SIGNAL-WATCH 本轮买宽限=%s 卖宽限=%s 反转撤单=%d 消失撤单(买)=%d 消失撤单(卖)=%d 键未知(买)=%d 键未知(卖)=%d 读数不可用=%v",
			buyGrace, sellGrace, res.SignalReversedCancelled,
			res.SignalGoneCancelled-res.SellSignalGoneCancelled, res.SellSignalGoneCancelled,
			res.SignalGoneUnknown, res.SellSignalGoneUnknown, res.SignalGoneIdle)
	}
	if windowBlocked {
		// 窗口内不发撤单请求，但整轮节流/占位降级等仍照常；留痕让运维能看到"这段时间没撤单"。
		log.Printf("[trading] §CANCEL-STATE 禁撤窗口(%s)生效：本轮跳过 %d 笔网关撤单（占位降级不受影响）",
			windowLabel, res.WindowSkipped)
	}
	// §P1-1（2026-10-30）收盘终局核对：收盘清单跑完后，再强制拉一次网关状态，
	// 然后对仍停在「撤单中」的单点名告警。拿不到终态的**保留在途态**（绝不猜"已撤"），
	// 由次日晨间报表与 CANCEL_UNRESOLVED 告警交人工核对——这正是 10-30 两笔卡单
	// 只有到次日才被清掉的形态，现在当天收盘就会留下可查的告警。
	if closeSweep {
		c.reconcileOrderStates(now, true)
		day := cntime.In(now).Format("2006-01-02")
		if n, age, err := c.store.CountStuckCancelBuys(c.userID, day); err != nil {
			log.Printf("[trading] §P1-1 收盘卡单统计失败: %v", err)
		} else if n > 0 {
			log.Printf("[trading] §P1-1 CANCEL_UNRESOLVED 收盘仍有 %d 笔撤单中未确认（最久 %s）",
				n, age.Round(time.Second))
			opslog.Logf("quant", "CANCEL_UNRESOLVED 收盘仍有 %d 笔撤单中未确认（最久 %s，账户=%s）——次日晨间须核对柜台委托",
				n, age.Round(time.Second), c.userID)
		}
		// §P1-4 每日一行终态收敛率：终态数/当日委托数。低于 100% 就是"当天还有单没落地"，
		// 比逐条日志更适合次日复盘（10-30 卡单当天没有任何一条汇总读数）。
		if total, terminal, serr := c.store.OrderConvergenceStats(c.userID, day); serr == nil && total > 0 {
			opslog.DayOnce("order-convergence:"+day, func() {
				opslog.Logf("quant", "当日订单终态收敛率 %d/%d（%.1f%%）账户=%s",
					terminal, total, float64(terminal)*100/float64(total), c.userID)
			})
		}
	}
	if res.Cancelled+res.Demoted > 0 || closeSweep {
		log.Printf("[trading] 撤单闭环本轮: 撤销=%d 占位降级=%d 失败=%d 跳过=%d 收盘清单=%v",
			res.Cancelled, res.Demoted, res.Errors, res.Skipped, closeSweep)
		// §DAILY_OPSLOG 收盘清单属每日留档节点；常规轮次仅在确有动作时记
		if closeSweep || res.Cancelled+res.Demoted > 0 {
			opslog.Logf("quant", "撤单闭环 撤销=%d 占位降级=%d 失败=%d 收盘清单=%v",
				res.Cancelled, res.Demoted, res.Errors, closeSweep)
		}
	}
	return res
}

// currentTripReason 返回熔断原因（**自带 RLock**，调用方无需持锁）。
// §D5（2026-09-22 修复批）注释与命名对齐实现：旧名 tripReasonLocked 的 `Locked` 后缀在 Go 惯例里
// 表示"调用方需持锁、本函数不加锁"，而注释也这么写（"不加锁，调用方需持锁/已检查"），实现却自己
// `c.mu.RLock()`——注释与名字双双说谎。当前唯一调用点 placeOrder 在未持锁状态下调用，暂时没死锁，
// 但按名传锁（未来有人在持有 c.mu 的路径上复用）就是自锁死锁（RWMutex 不可重入）。
// 二选一里取了「按实现改注释+改名」：不改成真正的 unlocked 版本，因为 placeOrder 调用点没有现成的
// 持锁上下文（那里紧接着才 RLock 取 cfg 快照），做成 unlocked 版本反而扩大临界区。
// 未直接叫 tripReason：与同名字段 c.tripReason 冲突（Go 不允许类型上字段与方法同名），故用 current- 前缀。
// English: §D5 — renamed to match the implementation: the function DOES lock (RLock) itself, so the
// `Locked` suffix and its "caller must hold the lock" comment were both wrong and could have caused a
// self-deadlock if reused from a locked path. `currentTripReason` (not `tripReason`) because the
// controller already has a field with that exact name.
func (c *Controller) currentTripReason() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tripReason
}

// Config 返回当前生效的 QMT 配置副本。
// English: Config returns a copy of the current QMT config.
func (c *Controller) Config() config.QMTConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

// gatewayClient 构建一个直连网关的临时客户端（读当前 cfg 的 gateway_url/token）。
// §QMT-DUAL：broker 切换/状态读取不经过下单执行器抽象，独立建客户端避免耦合 Executor 接口。
// English: builds a throwaway gateway client from the current config for broker status/switch,
// bypassing the order executor abstraction.
func (c *Controller) gatewayClient() *QMTClient {
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if !cfg.Enabled || cfg.GatewayURL == "" {
		return nil
	}
	return NewQMTClient(cfg.GatewayURL, cfg.Token, 8*time.Second, 0)
}

// GatewayBrokerStatus 查询网关 active 通道与双路径状态（§QMT-DUAL，admin 观察用）。
// English: queries the gateway's active broker and dual-path liveness for admin observability.
func (c *Controller) GatewayBrokerStatus() (*GatewayBrokerStatus, error) {
	gc := c.gatewayClient()
	if gc == nil {
		return nil, ErrGatewayNotConfigured
	}
	return gc.BrokerStatus()
}

// SwitchGatewayBroker 切换网关 active 通道（xt=miniqmt / queued=qmt 桥），§QMT-DUAL admin 入口。
// English: switches the gateway's active broker between xt (miniQMT) and queued (QMT bridge).
func (c *Controller) SwitchGatewayBroker(broker string) error {
	if broker != "xt" && broker != "queued" {
		return fmt.Errorf("broker must be xt|queued, got %q", broker)
	}
	gc := c.gatewayClient()
	if gc == nil {
		return ErrGatewayNotConfigured
	}
	if err := gc.SwitchBroker(broker); err != nil {
		return err
	}
	log.Printf("[trading] admin 切换网关 active 通道 -> %s (用户=%s)", broker, c.userID)
	return nil
}
