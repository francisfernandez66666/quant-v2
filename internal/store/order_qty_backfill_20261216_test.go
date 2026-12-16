// order_qty_backfill_20261216_test.go — §ORDER-QTY（2026-12-16）实盘账本行为锁。
//
// 本文件钉住 F-2 的两半：
//  1. 委托状态回报携带的 qty 只补空、绝不下调——首次回报插入时旧盒子把"成交数量"当委托量
//     落 0，三道钱闸（PendingBuys / localBuyFrozen / SumOpenSellQty）因此在已报/已撤单上
//     集体失明；补空必须排在状态早退之前，并且与状态推进同事务原子提交。
//  2. 三道钱闸的"已成交关联"统一走 fillQtyByOrderSQL：同时认 order_id 与 signal_id（含柜台
//     24 字符截断的双向匹配 + 成交交易日闸），并按成交归属过滤防跨账号串账；空 signal_id 的
//     委托绝不许把全账成交都吸进来。
//
// English: §ORDER-QTY regression — order-report qty backfills only empty cells (never lowers),
// commits atomically with status advance, and all three money gates share fillQtyByOrderSQL
// (order_id OR truncated signal_id with day guard, owned by the same account).
package store

import (
	"math"
	"testing"
)

// orderQtyOf 直接按 order_id 读 orders.qty，避免 RealOrdersForUser 的"本账号 ∪ 遗留全局行"
// 口径把两行混在一起看不出究竟改了哪一行。
func orderQtyOf(t *testing.T, db *DB, orderID string) int {
	t.Helper()
	var qty int
	if err := db.db.QueryRow(`SELECT COALESCE(qty,0) FROM orders WHERE order_id=?`, orderID).Scan(&qty); err != nil {
		t.Fatalf("读 order %s qty 失败: %v", orderID, err)
	}
	return qty
}

// orderStatusOf 直接按 order_id 读 orders.status。
func orderStatusOf(t *testing.T, db *DB, orderID string) string {
	t.Helper()
	var status string
	if err := db.db.QueryRow(`SELECT status FROM orders WHERE order_id=?`, orderID).Scan(&status); err != nil {
		t.Fatalf("读 order %s status 失败: %v", orderID, err)
	}
	return status
}

// TestOrderQtyBackfillOnlyFillsEmpty 0 → 3000 后重放 2000 必须忽略；状态推进也不覆盖已有 qty。
func TestOrderQtyBackfillOnlyFillsEmpty(t *testing.T) {
	db := testDB(t)
	base := RealOrder{
		OrderID: "GW-QTY-1", SignalID: "buy:600000.SH:dragon:20261216", Code: "600000.SH",
		Side: "买入", Status: "已报", Price: 10, Qty: 0,
		CreatedAt: "2026-12-16 09:31:00", UserID: "u1",
	}
	if _, err := db.UpsertRealOrder(base); err != nil {
		t.Fatalf("seed order: %v", err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 0 {
		t.Fatalf("初始 qty 应为 0, got %d", got)
	}

	// 同状态重放带 qty=3000：状态秩不升（已报→已报），但空 qty 必须被补上。
	first := base
	first.Qty = 3000
	act, err := db.ApplyOrderReportTx(first)
	if err != nil || act != OrderReportQtyFilled {
		t.Fatalf("首次补空应返回 %s: act=%q err=%v", OrderReportQtyFilled, act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 3000 {
		t.Fatalf("qty 应补成 3000, got %d", got)
	}

	// 再来 2000：已有值绝不下调，应返回 ignored 且 qty 保持 3000。
	second := base
	second.Qty = 2000
	act, err = db.ApplyOrderReportTx(second)
	if err != nil || act != OrderReportIgnored {
		t.Fatalf("已有 qty 的等秩重放应 %s: act=%q err=%v", OrderReportIgnored, act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 3000 {
		t.Fatalf("qty 不得下调，应保持 3000, got %d", got)
	}

	// 状态推进到部成但回报带更大的 qty=4000：状态推进，qty 仍保持 3000（只补空不覆盖）。
	third := base
	third.Status = "部成"
	third.Qty = 4000
	act, err = db.ApplyOrderReportTx(third)
	if err != nil || act != OrderReportAdvanced {
		t.Fatalf("部成应推进: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 3000 {
		t.Fatalf("推进状态时不得用回报 qty 覆盖已有值, got %d", got)
	}
	if got := orderStatusOf(t, db, base.OrderID); got != "部成" {
		t.Fatalf("状态应推进为部成, got %q", got)
	}
}

// TestOrderQtyBackfillTerminalCancelled 已撤终态零 qty 行也必须能补空（旧实现早退在补空之前，
// 终态行永远补不回来）；补齐后仍不得被低秩回报改状态或下调 qty。
func TestOrderQtyBackfillTerminalCancelled(t *testing.T) {
	db := testDB(t)
	base := RealOrder{
		OrderID: "GW-QTY-CANCEL", SignalID: "buy:000001.SZ:dragon:20261216", Code: "000001.SZ",
		Side: "买入", Status: "已撤", Price: 10, Qty: 0,
		CreatedAt: "2026-12-16 10:00:00", UserID: "u1",
	}
	if _, err := db.UpsertRealOrder(base); err != nil {
		t.Fatalf("seed cancelled order: %v", err)
	}
	rep := base
	rep.Qty = 500
	act, err := db.ApplyOrderReportTx(rep)
	if err != nil || act != OrderReportQtyFilled {
		t.Fatalf("已撤终态零 qty 应补空: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 500 {
		t.Fatalf("终态 qty 应补成 500, got %d", got)
	}

	// 低秩"已报"晚到：不推状态、不下调 qty。
	late := base
	late.Status = "已报"
	late.Qty = 200
	act, err = db.ApplyOrderReportTx(late)
	if err != nil || act != OrderReportIgnored {
		t.Fatalf("终态晚到低秩回报应 no-op: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 500 {
		t.Fatalf("终态 qty 不应被下调, got %d", got)
	}
	if got := orderStatusOf(t, db, base.OrderID); got != "已撤" {
		t.Fatalf("终态状态不应被回退, got %q", got)
	}

	// 另一个已撤零 qty 行收到"已报"带 qty：状态不推进（秩更低），但补空仍应成功且状态保持已撤。
	base2 := RealOrder{
		OrderID: "GW-QTY-CANCEL2", SignalID: "buy:000002.SZ:dragon:20261216", Code: "000002.SZ",
		Side: "买入", Status: "已撤", Price: 10, Qty: 0,
		CreatedAt: "2026-12-16 10:05:00", UserID: "u1",
	}
	if _, err := db.UpsertRealOrder(base2); err != nil {
		t.Fatalf("seed cancelled order2: %v", err)
	}
	rep2 := base2
	rep2.Status = "已报"
	rep2.Qty = 600
	act, err = db.ApplyOrderReportTx(rep2)
	if err != nil || act != OrderReportQtyFilled {
		t.Fatalf("低秩回报补空仍应返回 qty_filled: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, base2.OrderID); got != 600 {
		t.Fatalf("qty 应补成 600, got %d", got)
	}
	if got := orderStatusOf(t, db, base2.OrderID); got != "已撤" {
		t.Fatalf("低秩回报不得回退终态, got %q", got)
	}
}

// TestOrderQtyBackfillUserScope 归属双分支：空账号只写 user_id=” 行，非空账号只写本账号行，
// 同 signal_id 的跨账号行互不串写（既补不串、也不新建伪行之外的副作用）。
func TestOrderQtyBackfillUserScope(t *testing.T) {
	db := testDB(t)
	const sig = "buy:600519.SH:dragon:20261216"
	global := RealOrder{
		OrderID: "GW-Q-GLOBAL", SignalID: sig, Code: "600519.SH", Side: "买入",
		Status: "已报", Price: 100, Qty: 0, CreatedAt: "2026-12-16 09:30:00", UserID: "",
	}
	u1 := RealOrder{
		OrderID: "GW-Q-U1", SignalID: sig, Code: "600519.SH", Side: "买入",
		Status: "已报", Price: 100, Qty: 0, CreatedAt: "2026-12-16 09:31:00", UserID: "u1",
	}
	for _, o := range []RealOrder{global, u1} {
		if _, err := db.UpsertRealOrder(o); err != nil {
			t.Fatalf("seed %s: %v", o.OrderID, err)
		}
	}

	// 空账号回报：只补 global 行，u1 行保持 0。
	repG := global
	repG.Qty = 777
	if act, err := db.ApplyOrderReportTx(repG); err != nil || act != OrderReportQtyFilled {
		t.Fatalf("空账号补空应 qty_filled: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, global.OrderID); got != 777 {
		t.Fatalf("global 行应补成 777, got %d", got)
	}
	if got := orderQtyOf(t, db, u1.OrderID); got != 0 {
		t.Fatalf("空账号回报不得写本账号行, got %d", got)
	}

	// u1 回报：只补 u1 行，global 不动。
	repU := u1
	repU.Qty = 888
	if act, err := db.ApplyOrderReportTx(repU); err != nil || act != OrderReportQtyFilled {
		t.Fatalf("u1 补空应 qty_filled: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, u1.OrderID); got != 888 {
		t.Fatalf("u1 行应补成 888, got %d", got)
	}
	if got := orderQtyOf(t, db, global.OrderID); got != 777 {
		t.Fatalf("u1 回报不得写 global 行, got %d", got)
	}

	// u2 无本地行：补插新行（带 qty），不得碰 global/u1。
	u2 := RealOrder{
		OrderID: "GW-Q-U2", SignalID: sig, Code: "600519.SH", Side: "买入",
		Status: "已报", Price: 100, Qty: 999, CreatedAt: "2026-12-16 09:32:00", UserID: "u2",
	}
	if act, err := db.ApplyOrderReportTx(u2); err != nil || act != OrderReportInserted {
		t.Fatalf("u2 无本地行应补插: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, u2.OrderID); got != 999 {
		t.Fatalf("u2 补插行 qty 应为 999, got %d", got)
	}
	if got := orderQtyOf(t, db, global.OrderID); got != 777 {
		t.Fatalf("u2 回报不得写 global 行, got %d", got)
	}
	if got := orderQtyOf(t, db, u1.OrderID); got != 888 {
		t.Fatalf("u2 回报不得写 u1 行, got %d", got)
	}
}

// TestOrderQtyBackfillAtomicTxAndRollback 状态推进与 qty 补空同事务：任一语句失败整体回滚，
// 不许出现"状态推进了但 qty 还是 0"或"qty 写了但状态回退"的半写形态。
func TestOrderQtyBackfillAtomicTxAndRollback(t *testing.T) {
	db := testDB(t)
	base := RealOrder{
		OrderID: "GW-QTY-TX", SignalID: "buy:600036.SH:dragon:20261216", Code: "600036.SH",
		Side: "买入", Status: "已报", Price: 30, Qty: 0,
		CreatedAt: "2026-12-16 09:40:00", UserID: "u1",
	}
	if _, err := db.UpsertRealOrder(base); err != nil {
		t.Fatalf("seed order: %v", err)
	}
	// 人为让事务内的 status UPDATE 失败：若 qty 补空不在同一事务，它会抢先落盘。
	if _, err := db.db.Exec(`CREATE TRIGGER fail_order_status BEFORE UPDATE OF status ON orders
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	rep := base
	rep.Status = "部成"
	rep.Qty = 400
	if _, err := db.ApplyOrderReportTx(rep); err == nil {
		t.Fatal("status UPDATE 失败时整体应报错，不得吞掉")
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 0 {
		t.Fatalf("事务回滚后 qty 必须仍是 0（不得出现半写）, got %d", got)
	}
	if got := orderStatusOf(t, db, base.OrderID); got != "已报" {
		t.Fatalf("事务回滚后状态必须仍是已报, got %q", got)
	}
	if _, err := db.db.Exec(`DROP TRIGGER fail_order_status`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	// 恢复后同一回报重放：状态与 qty 一并落盘。
	act, err := db.ApplyOrderReportTx(rep)
	if err != nil || act != OrderReportAdvanced {
		t.Fatalf("恢复后应正常推进: act=%q err=%v", act, err)
	}
	if got := orderQtyOf(t, db, base.OrderID); got != 400 {
		t.Fatalf("qty 应补成 400, got %d", got)
	}
	if got := orderStatusOf(t, db, base.OrderID); got != "部成" {
		t.Fatalf("状态应为部成, got %q", got)
	}
}

// TestMoneyGatesUseOrderFillConstructor 三道钱闸共同吃 fillQtyByOrderSQL：
// PendingBuys/LocalBuyFrozen 认 order_id 关联（ext: 载体单的 signal_id 与成交不同也能扣减）、
// 跨账号成交不计；SumOpenSellQty 保留遗留全局行可见与日键过滤。
func TestMoneyGatesUseOrderFillConstructor(t *testing.T) {
	db := testDB(t)
	const day = "2026-12-16"

	// --- 买入侧：ext: 委托 + order_id 匹配成交 ---
	buy := RealOrder{
		OrderID: "1253", SignalID: "ext:20261216:1253", Code: "000034.SZ",
		Side: "买入", Status: "部成", Price: 10, Qty: 1000,
		CreatedAt: "2026-12-16 09:35:00", UserID: "u1",
	}
	if _, err := db.UpsertRealOrder(buy); err != nil {
		t.Fatalf("seed ext buy: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{
		OrderID: "1253", Code: "000034.SZ", Side: "买入", Price: 10, Qty: 400, Amount: 4000,
		TradedAt: "2026-12-16 09:36:00", SignalID: "buy:000034.SZ:factor_composite:2026-12-16",
		UserID: "u1", TradeID: "FILL-BUY-U1",
	}); err != nil {
		t.Fatalf("apply u1 buy fill: %v", err)
	}
	// 同 order_id 的他人成交：归属过滤必须排除，否则 u1 的余量会被多扣。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "1253", Code: "000034.SZ", Side: "买入", Price: 10, Qty: 100, Amount: 1000,
		TradedAt: "2026-12-16 09:37:00", SignalID: "", UserID: "u2", TradeID: "FILL-BUY-U2",
	}); err != nil {
		t.Fatalf("apply u2 buy fill: %v", err)
	}

	pending, err := db.PendingBuys("u1", day)
	if err != nil {
		t.Fatalf("PendingBuys: %v", err)
	}
	if len(pending) != 1 || pending[0].Remain != 600 {
		t.Fatalf("PendingBuys 应按 order_id 扣成交且排除他账号：want Remain=600, got %+v", pending)
	}
	frozen, err := db.LocalBuyFrozen("u1", day)
	if err != nil {
		t.Fatalf("LocalBuyFrozen: %v", err)
	}
	if math.Abs(frozen-6000) > 1e-6 {
		t.Fatalf("LocalBuyFrozen 应为 10*(1000-400)=6000, got %.2f", frozen)
	}

	// --- 卖出侧：遗留全局行可见 + 本账号行扣成交 + 日键/终态/他账号排除 ---
	sellGlobal := RealOrder{
		OrderID: "SELL-G", SignalID: "sell:600001.SH:sl:20261216", Code: "600001.SH",
		Side: "卖出", Status: "部成", Price: 10, Qty: 500,
		CreatedAt: "2026-12-16 10:00:00", UserID: "",
	}
	sellU1 := RealOrder{
		OrderID: "SELL-U1", SignalID: "sell:600001.SH:tp:20261216", Code: "600001.SH",
		Side: "卖出", Status: "已报", Price: 10, Qty: 400,
		CreatedAt: "2026-12-16 10:01:00", UserID: "u1",
	}
	sellU2 := RealOrder{
		OrderID: "SELL-U2", SignalID: "sell:600001.SH:tp:20261216", Code: "600001.SH",
		Side: "卖出", Status: "已报", Price: 10, Qty: 200,
		CreatedAt: "2026-12-16 10:02:00", UserID: "u2",
	}
	sellOld := RealOrder{
		OrderID: "SELL-OLD", SignalID: "sell:600001.SH:tp:20261215", Code: "600001.SH",
		Side: "卖出", Status: "已报", Price: 10, Qty: 300,
		CreatedAt: "2026-12-15 10:00:00", UserID: "u1",
	}
	sellDone := RealOrder{
		OrderID: "SELL-DONE", SignalID: "sell:600001.SH:tp:20261216", Code: "600001.SH",
		Side: "卖出", Status: "已成", Price: 10, Qty: 999,
		CreatedAt: "2026-12-16 10:03:00", UserID: "u1",
	}
	for _, o := range []RealOrder{sellGlobal, sellU1, sellU2, sellOld, sellDone} {
		if _, err := db.UpsertRealOrder(o); err != nil {
			t.Fatalf("seed %s: %v", o.OrderID, err)
		}
	}
	// u1 卖单成交 100（同 signal_id 关联）。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "SELL-U1", Code: "600001.SH", Side: "卖出", Price: 10, Qty: 100, Amount: 1000,
		TradedAt: "2026-12-16 10:05:00", SignalID: "sell:600001.SH:tp:20261216",
		UserID: "u1", TradeID: "FILL-SELL-U1",
	}); err != nil {
		t.Fatalf("apply u1 sell fill: %v", err)
	}
	// 全局行挂一笔成交 200。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "SELL-G", Code: "600001.SH", Side: "卖出", Price: 10, Qty: 200, Amount: 2000,
		TradedAt: "2026-12-16 10:04:00", SignalID: "sell:600001.SH:sl:20261216",
		UserID: "", TradeID: "FILL-SELL-G",
	}); err != nil {
		t.Fatalf("apply global sell fill: %v", err)
	}

	// 期望：全局 500-200=300 + u1 400-100=300 = 600；u2/前日/终态行都不计。
	if got := db.SumOpenSellQty("u1", "600001.SH", day); got != 600 {
		t.Fatalf("SumOpenSellQty 应为 300+300=600, got %d", got)
	}
}

// TestFillQtyByOrderSQLTruncatedSignalAndOwnership 截断 24 字符 signal_id 双向匹配：
// 同日命中、跨日不误配（traded_at 日闸）、他账号不计、遗留全局行计入、
// 空 signal_id 的委托不得匹配全账成交。
func TestFillQtyByOrderSQLTruncatedSignalAndOwnership(t *testing.T) {
	db := testDB(t)
	// 25 字符完整业务键 vs 柜台回报的 24 字符截断前缀。
	const fullSID = "buy:603468:fac_1:20260922"
	const truncSID = "buy:603468:fac_1:2026092"
	order := RealOrder{
		OrderID: "GW-TRUNC", SignalID: fullSID, Code: "603468.SH",
		Side: "买入", Status: "部成", Price: 10, Qty: 1000,
		CreatedAt: "2026-09-22 09:30:00", UserID: "u3",
	}
	if _, err := db.UpsertRealOrder(order); err != nil {
		t.Fatalf("seed trunc order: %v", err)
	}
	// 同日截断成交：order_id 不同，只能靠 signal_id 反向腿命中。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "other-gw-1", Code: "603468.SH", Side: "买入", Price: 10, Qty: 300, Amount: 3000,
		TradedAt: "2026-09-22 10:00:00", SignalID: truncSID, UserID: "u3", TradeID: "TR-1",
	}); err != nil {
		t.Fatalf("apply same-day truncated fill: %v", err)
	}
	// 前一日同名截断成交：traded_at 日（20260923）不在委托编号里 ⇒ 不得命中。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "other-gw-2", Code: "603468.SH", Side: "买入", Price: 10, Qty: 100, Amount: 1000,
		TradedAt: "2026-09-23 10:00:00", SignalID: truncSID, UserID: "u3", TradeID: "TR-2",
	}); err != nil {
		t.Fatalf("apply cross-day truncated fill: %v", err)
	}
	// 他账号同日完整 signal_id 成交：归属过滤必须排除。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "other-gw-3", Code: "603468.SH", Side: "买入", Price: 10, Qty: 999, Amount: 9990,
		TradedAt: "2026-09-22 10:01:00", SignalID: fullSID, UserID: "u4", TradeID: "TR-3",
	}); err != nil {
		t.Fatalf("apply other-account fill: %v", err)
	}

	fillQty := func(orderID string) int {
		t.Helper()
		var got int
		if err := db.db.QueryRow(`SELECT `+fillQtyByOrderSQL("o")+` FROM orders o WHERE o.order_id=?`, orderID).Scan(&got); err != nil {
			t.Fatalf("query fillQty %s: %v", orderID, err)
		}
		return got
	}
	if got := fillQty("GW-TRUNC"); got != 300 {
		t.Fatalf("截断同日成交应计 300（跨日/他账号不计）, got %d", got)
	}
	// 遗留全局成交（user_id=''）按归属过滤口径仍计入。
	if err := db.ApplyRealFill(RealFill{
		OrderID: "legacy-gw", Code: "603468.SH", Side: "买入", Price: 10, Qty: 50, Amount: 500,
		TradedAt: "2026-09-22 10:02:00", SignalID: fullSID, UserID: "", TradeID: "TR-4",
	}); err != nil {
		t.Fatalf("apply legacy fill: %v", err)
	}
	if got := fillQty("GW-TRUNC"); got != 350 {
		t.Fatalf("遗留全局成交应计 50（总 350）, got %d", got)
	}

	// 空 signal_id 的委托：必须有 o.signal_id <> '' 守卫，不能把任意成交吸进来。
	empty := RealOrder{
		OrderID: "GW-EMPTY", SignalID: "", Code: "600000.SH",
		Side: "买入", Status: "部成", Price: 10, Qty: 1000,
		CreatedAt: "2026-09-22 09:30:00", UserID: "u5",
	}
	if _, err := db.UpsertRealOrder(empty); err != nil {
		t.Fatalf("seed empty-signal order: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{
		OrderID: "other-empty", Code: "600000.SH", Side: "买入", Price: 10, Qty: 200, Amount: 2000,
		TradedAt: "2026-09-22 10:00:00", SignalID: "anything", UserID: "u5", TradeID: "TR-5",
	}); err != nil {
		t.Fatalf("apply fill for empty-signal order: %v", err)
	}
	if got := fillQty("GW-EMPTY"); got != 0 {
		t.Fatalf("空 signal_id 委托不得匹配任何 signal_id 成交, got %d", got)
	}
}
