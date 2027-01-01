// t1_bought_read_fail_20270101_test.go — §498 / P2-GO-T1-BOUGHT-READ-FAILOPEN：
// 今日买入量读失败必须 fail-closed，绝不折成 0 放松 T+1 可卖量与配对净额化。
package risk

import (
	"strings"
	"testing"
)

func TestT1BoughtReadFailureFailsClosed(t *testing.T) {
	db := t1DB(t)
	t1Seed(t, db, "u_rfail", 1000, 0) // 持仓 1000、当日买入 0
	g := NewGate(db, "u_rfail", nil)
	cfg := qmtCfg()

	// 正常路径：可卖 1000，卖出 1000 应通过 T+1 闸。
	if v := g.CheckLiveOrder(cfg, t1SellOrder()); !v.Pass {
		t.Fatalf("正常读数应放行 T+1 卖出, got %+v", v)
	}

	// 制造读失败：移除今日买入量唯一读源 fills_effective。
	if _, err := db.Exec(`DROP VIEW fills_effective`); err != nil {
		t.Fatalf("DROP VIEW fills_effective: %v", err)
	}
	if _, err := db.TodayBoughtQtyChecked("u_rfail", "600000.SH", g.today()); err == nil {
		t.Fatalf("TodayBoughtQtyChecked 应显式返回错误，不得折成 0")
	}
	v := g.CheckLiveOrder(cfg, t1SellOrder())
	if v.Pass {
		t.Fatalf("当日买入量不可得时必须 fail-closed 拒单, got %+v", v)
	}
	if !strings.Contains(v.Reason, "当日买入量读取失败") {
		t.Fatalf("拒单原因应点名当日买入量不可得, got %q", v.Reason)
	}
	if g.tPairingCovered(t1SellOrder()) {
		t.Fatalf("当日买入量不可得时配对净额化不得放行")
	}
}
