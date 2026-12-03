// half_trim_20261203_test.go — §HIGH-CHURN-FIX §13.1（owner 2026-12-03）
//
// 半仓基数从持仓量改为**可卖量**，取整后不足一手但基数够一手 ⇒ 补一手；
// 可卖量连一手都不到 ⇒ 落 rejected 留痕且**不置 trimDone**。
// 全部用现成 partialTestEngine / buyFill / t1Ready 夹具，不依赖行情与网络。
package paper

import (
	"testing"
	"time"
)

// TestHalfTrimUsesSellableBase 持仓 1000（当日买）+ 底仓 1000（昨日）= 2000，
// 可卖 1000 ⇒ 半仓 500（不是按持仓 2000 算出的 1000）。
func TestHalfTrimUsesSellableBase(t *testing.T) {
	e := partialTestEngine(t)
	buyFill(t, e)        // 当日 1000
	t1Ready(e)           // 昨日 1000
	addToday(t, e, 1000) // 再当日 1000 ⇒ 持仓 3000，可卖仍 1000

	if !e.ApplyUnifiedSell("300001", "trim", 11, "[测试] 可卖量半仓") {
		t.Fatal("trim 处置应受理")
	}
	p := e.positions["300001"]
	if p == nil || p.Qty != 1500 {
		t.Fatalf("半仓应按可卖 1000 卖 500，余 1500；got %+v", p)
	}
}

// TestHalfTrimTopsUpOneLot 可卖 300 股（3 手）⇒ 半 150 取整后 100，不是补一手；
// 可卖 100 股（1 手）时 base>=lot 但半取整为 0 ⇒ 补一手卖 100。
func TestHalfTrimTopsUpOneLot(t *testing.T) {
	e := partialTestEngine(t)
	buyFill(t, e) // 当日 1000
	t1Ready(e)    // 两层全回拨到昨日 ⇒ 可卖 1000
	// 把其中 900 股改回"当日买入"⇒ 可卖只剩 100 股（一手）。
	p := e.positions["300001"]
	if p == nil || len(p.Lots) == 0 {
		t.Fatal("缺持仓层账")
	}
	now := time.Now()
	p.Lots[0].Qty = 100                                                      // 昨日只剩 100 股可卖
	p.Lots = append(p.Lots, PositionLot{Qty: 900, Price: 10, FilledAt: now}) // 当日 900 股锁住
	if !e.ApplyUnifiedSell("300001", "trim", 11, "[测试] 补一手") {
		t.Fatal("trim 处置应受理")
	}
	if p == nil || p.Qty != 900 {
		t.Fatalf("可卖 100 股应补一手卖 100，余 900；got %+v", p)
	}
}

// TestHalfTrimRefusesWithoutSellable 当日买入 500、底仓 0 ⇒ 可卖 0，
// trim 必须落 rejected 且不烧 trimDone（次日仍可减仓）。
func TestHalfTrimRefusesWithoutSellable(t *testing.T) {
	e := partialTestEngine(t)
	buyFill(t, e) // 全部当日买入，可卖 0

	// ApplyUnifiedSell 的返回值是"已受理"（持仓在+AutoSell 开即 true），
	// 成交与否看持仓是否变化、槽是否烧掉——这里断言的是后者。
	before := e.positions["300001"].Qty
	e.ApplyUnifiedSell("300001", "trim", 11, "[测试] T+1 不可卖")
	if got := e.positions["300001"].Qty; got != before {
		t.Fatalf("可卖 0 时持仓不得变化，%d -> %d", before, got)
	}
	if e.trimDone["300001"] != "" {
		t.Fatal("被拒的 trim 不得烧掉当日槽")
	}
	found := false
	for _, o := range e.orders {
		if o.Status == "rejected" && o.Reason != "" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("可卖 0 被拒必须留下 rejected 审计行（不许静默）")
	}
}
