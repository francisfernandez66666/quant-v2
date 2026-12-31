// fill_effective_cost_firstbuy_20270101_test.go — WQ3 / §492 成本重放与首买价读口收敛。
// 锁两项：成本重放必须读 fills_effective（人工方向勘误生效/撤销同步反映到成本与漂移），
// 首买价必须与成本重放共享 CanonicalFillOrder（同秒按数字 trade_id，而非插入 id）。
package store

import (
	"math"
	"testing"
)

// TestCostBasisReplayUsesEffectiveView 验证成本重放不再绕过 fills_effective。
func TestCostBasisReplayUsesEffectiveView(t *testing.T) {
	db := newAmendTestDB(t)
	seed := seedMisbookedSell(t, db)

	before, err := db.RecomputeCostBasisDetailed("u_amend", "603468.SH")
	if err != nil {
		t.Fatalf("before recompute: %v", err)
	}
	if !before.OK || before.HeldQty != 900 || math.Abs(before.Cost-22.55) > 0.01 {
		t.Fatalf("勘误前应按买入 900 股计成本: %+v", before)
	}
	amd, err := db.CreateFillAmendment(mustFillID(t, db, seed.TradeID), "卖出", "实为卖出勘误", "owner")
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	if _, err := db.ApplyFillAmendment(amd.ID, "owner"); err != nil {
		t.Fatalf("apply amendment: %v", err)
	}
	after, err := db.RecomputeCostBasisDetailed("u_amend", "603468.SH")
	if err != nil {
		t.Fatalf("after recompute: %v", err)
	}
	if after.OK || after.HeldQty != 0 {
		t.Fatalf("改判为卖出后成本重放应无持仓: %+v", after)
	}
	if _, err := db.RevokeFillAmendment(amd.ID); err != nil {
		t.Fatalf("revoke amendment: %v", err)
	}
	reverted, err := db.RecomputeCostBasisDetailed("u_amend", "603468.SH")
	if err != nil {
		t.Fatalf("revert recompute: %v", err)
	}
	if !reverted.OK || reverted.HeldQty != 900 {
		t.Fatalf("撤销勘误后应回到 900 股: %+v", reverted)
	}
}

// TestFirstBuyPriceSharesCanonicalFillOrder 同秒两笔买入：trade_id 数字小者在前，
// 即使它的插入 id 更大；与成本重放同一比较器。
func TestFirstBuyPriceSharesCanonicalFillOrder(t *testing.T) {
	db := newAmendTestDB(t)
	const code, uid, sec = "600519.SH", "u_firstbuy", "2026-09-22 10:00:00"
	second := RealFill{OrderID: "O2", Code: code, Side: "买入", Price: 20.0, Qty: 100,
		Amount: 2000, TradedAt: sec, SignalID: "s2", TradeID: "200", UserID: uid}
	first := RealFill{OrderID: "O1", Code: code, Side: "买入", Price: 10.0, Qty: 100,
		Amount: 1000, TradedAt: sec, SignalID: "s1", TradeID: "100", UserID: uid}
	if err := db.ApplyRealFill(second); err != nil {
		t.Fatalf("seed second trade_id: %v", err)
	}
	if err := db.ApplyRealFill(first); err != nil {
		t.Fatalf("seed first trade_id: %v", err)
	}
	price, ok := db.EarliestBuyFillPrice(code)
	if !ok || math.Abs(price-10.0) > 0.001 {
		t.Fatalf("首买价应按 canonical trade_id=100 得 10.0，实得 %.3f ok=%v", price, ok)
	}
	det, err := db.RecomputeCostBasisDetailed(uid, code)
	if err != nil || !det.OK || math.Abs(det.Cost-15.0) > 0.01 {
		t.Fatalf("成本重放应先 10 后 20 得均价 15: %+v err=%v", det, err)
	}
}
