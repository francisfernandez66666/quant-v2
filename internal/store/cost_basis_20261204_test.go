// cost_basis_20261204_test.go — §COST-BASIS（2026-12-04）成本基准的行为锁。
//
// 三件事（对应方案 §5.5 的第 1/2/3/10 条）：
//   - 加权纯函数：两笔买入 → 含费/不含费两个期望值逐值相等；
//   - 卖出不改单价（移动加权平均法），amount 跟着数量线性缩；
//   - fills 重放与库内成本自洽：写入后重放值必须等于库内值（"屏上 = 重放"这条自洽锁的单元形态）。
package store

import (
	"math"
	"testing"
	"time"
)

func TestWeightedCostTable(t *testing.T) {
	cases := []struct {
		name       string
		prevAmount float64
		prevQty    int
		price      float64
		fee        float64
		qty        int
		want       float64
		ok         bool
	}{
		{"两笔买入-不含费", 1500 * 15.97, 1500, 16.98, 0, 2500, 16.60125, true},
		{"两笔买入-含费37元", 1500 * 15.97, 1500, 16.98, 37, 2500, 16.6105, true},
		{"首仓", 0, 0, 10, 0, 1000, 10, true},
		{"数量为0", 1000, 100, 10, 0, 0, 0, false},
		{"价格为0", 1000, 100, 0, 0, 100, 0, false},
	}
	for _, c := range cases {
		got, ok := WeightedCost(c.prevAmount, c.prevQty, c.price, c.fee, c.qty)
		if ok != c.ok {
			t.Fatalf("%s: ok=%v want %v", c.name, ok, c.ok)
		}
		if ok && math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("%s: got %.6f want %.6f", c.name, got, c.want)
		}
	}
}

func TestRecomputeCostBasisReplay(t *testing.T) {
	db := testDB(t)
	uid := "u_cost"
	day := time.Now().Format("2006-01-02") + " 09:30:00"

	// 买入 1500@15.97（佣金 5）→ 卖出 500 → 再买 2500@16.98（佣金 5）。
	fills := []RealFill{
		{OrderID: "o1", Code: "000995.SZ", Side: "买入", Price: 15.97, Qty: 1500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "o2", Code: "000995.SZ", Side: "卖出", Price: 17.00, Qty: 500, Fee: 5, TradedAt: day, UserID: uid},
		{OrderID: "o3", Code: "000995.SZ", Side: "买入", Price: 16.98, Qty: 2500, Fee: 5, TradedAt: day, UserID: uid},
	}
	for _, f := range fills {
		if err := db.ApplyRealFill(f); err != nil {
			t.Fatalf("apply fill %s: %v", f.OrderID, err)
		}
	}
	p, err := db.RealPositionByCodeForUser(uid, "000995.SZ")
	if err != nil {
		t.Fatalf("read position: %v", err)
	}
	if p.Qty != 3500 {
		t.Fatalf("持仓应为 1500-500+2500=3500，got %d", p.Qty)
	}
	replay, replayQty, ok, err := db.RecomputeCostBasis(uid, "000995.SZ")
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	if replayQty != p.Qty {
		t.Fatalf("重放股数应与账上一致: %d vs %d", replayQty, p.Qty)
	}
	// 自洽锁：库内成本必须等于重放值（成交回报路径已把重放写回）。
	if math.Abs(replay-p.CostPrice) > 1e-9 {
		t.Fatalf("库内成本 %.6f 与重放 %.6f 不一致（§COST-BASIS 自洽锁）", p.CostPrice, replay)
	}
	// 卖出不改单价：卖 500 后剩 1000 股，成本额按 1000/1500 缩；
	// 再买 2500@16.98 后按 (剩余成本额 + 新额 + 费) / 3500 摊。
	want := ((1500*15.97+5)*(1000.0/1500.0) + 2500*16.98 + 5) / 3500
	if math.Abs(p.CostPrice-want) > 1e-6 {
		t.Fatalf("加权成本应为 %.6f，got %.6f", want, p.CostPrice)
	}
	if math.Abs(p.Amount-p.CostPrice*float64(p.Qty)) > 1e-6 {
		t.Fatalf("amount 必须 = 成本 × 数量（基数错配会让下一笔加仓从错基数起算），got %.2f", p.Amount)
	}
}

// TestSellKeepsPerShareCost 卖出不改单价（移动加权平均法）——§5.5 第 2 条。
func TestSellKeepsPerShareCost(t *testing.T) {
	db := testDB(t)
	uid := "u_sell_cost"
	day := time.Now().Format("2006-01-02") + " 10:00:00"
	if err := db.ApplyRealFill(RealFill{OrderID: "b1", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 1000, Fee: 0, TradedAt: day, UserID: uid}); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{OrderID: "s1", Code: "600000.SH", Side: "卖出",
		Price: 12, Qty: 400, Fee: 0, TradedAt: day, UserID: uid}); err != nil {
		t.Fatalf("sell: %v", err)
	}
	p, err := db.RealPositionByCodeForUser(uid, "600000.SH")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if math.Abs(p.CostPrice-10) > 1e-9 {
		t.Fatalf("卖出不得改变每股成本，got %.6f", p.CostPrice)
	}
	if math.Abs(p.Amount-6000) > 1e-6 {
		t.Fatalf("amount 应随数量缩到 6000，got %.2f", p.Amount)
	}
}
