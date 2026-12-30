// halt_governance_20261230_test.go §TQ-GOVERNANCE（2026-12-30）：红级熔断保护性负锁。
// HaltAll 只撤未成交委托并拒绝新增风险单，绝不自动市价清仓持仓（IPS §4 成文语义的代码保护）。
// English: governance guard tests — HaltAll never auto-liquidates positions, and halted
// kill-switch rejects new orders on both buy and sell sides.
package trading

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// haltRecordExec 记录所有下单调用；撤单沿用 NoopExecutor 成功口径。
// English: executor recording any place-buy/place-sell call during halt operations.
type haltRecordExec struct {
	NoopExecutor
	placeBuy  int
	placeSell int
	cancels   []string
}

func (x *haltRecordExec) PlaceBuy(req OrderRequest) (*OrderResult, error) {
	x.placeBuy++
	return &OrderResult{OK: false}, nil
}
func (x *haltRecordExec) PlaceSell(req OrderRequest) (*OrderResult, error) {
	x.placeSell++
	return &OrderResult{OK: false}, nil
}
func (x *haltRecordExec) Cancel(orderID string) error {
	x.cancels = append(x.cancels, orderID)
	return nil
}

// TestHaltAllDoesNotLiquidatesPositions halt 后不产生任何新委托（含市价卖出），持仓行不变，
// 仅未成交委托进入撤单流程；撤单中/旧待撤等非终态仍在途集合内。
func TestHaltAllDoesNotLiquidatesPositions(t *testing.T) {
	db := testDB(t)
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	now := time.Now().Format(time.RFC3339)
	if _, err := db.UpsertRealPositions([]store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发银行", Qty: 1000, CostPrice: 10, Amount: 10000, HighestPrice: 11, Strategy: "dragon"},
		{TsCode: "000001.SZ", Name: "平安银行", Qty: 500, CostPrice: 12, Amount: 6000, HighestPrice: 13, Strategy: "n_shape"},
	}); err != nil {
		t.Fatalf("seed positions: %v", err)
	}
	seedHaltOrders(t, db, "u_gov", []store.RealOrder{
		{OrderID: "GW-GOV-1", SignalID: "SIG-GOV-1", Code: "600000.SH", Side: SideBuy, Status: "已报", Price: 10, Qty: 100, CreatedAt: now},
		{OrderID: "GW-GOV-2", SignalID: "SIG-GOV-2", Code: "000001.SZ", Side: SideSell, Status: "部成", Price: 12, Qty: 100, CreatedAt: now},
		{OrderID: "GW-GOV-3", SignalID: "SIG-GOV-3", Code: "000001.SZ", Side: SideBuy, Status: "已成", Price: 12, Qty: 100, CreatedAt: now},
	})
	beforeOrders, err := db.RealOrdersForUser("u_gov")
	if err != nil {
		t.Fatalf("orders before: %v", err)
	}
	exec := &haltRecordExec{}
	ctrl := newPinnedController(exec, db, "u_gov", cfg, nil)

	res := ctrl.HaltAll()
	if res.Cancelled != 2 || len(res.Failed) != 0 {
		t.Fatalf("HaltAll 期望撤 2 笔无失败: %+v", res)
	}
	if exec.placeBuy != 0 || exec.placeSell != 0 {
		t.Fatalf("HaltAll 不得调用任何下单接口: buy=%d sell=%d", exec.placeBuy, exec.placeSell)
	}
	afterOrders, err := db.RealOrdersForUser("u_gov")
	if err != nil {
		t.Fatalf("orders after: %v", err)
	}
	if len(afterOrders) != len(beforeOrders) {
		t.Fatalf("HaltAll 不得新增/删除订单行: before=%d after=%d", len(beforeOrders), len(afterOrders))
	}
	status := map[string]string{}
	for _, o := range afterOrders {
		status[o.OrderID] = o.Status
	}
	if status["GW-GOV-1"] != "撤单中" || status["GW-GOV-2"] != "撤单中" || status["GW-GOV-3"] != "已成" {
		t.Fatalf("在途单应进撤单中、已成单不动: %+v", status)
	}
	poses, err := db.RealPositionsForUser("u_gov")
	if err != nil {
		t.Fatalf("positions after: %v", err)
	}
	if len(poses) != 2 {
		t.Fatalf("持仓行数发生变化: %+v", poses)
	}
	got := map[string]int{}
	for _, p := range poses {
		got[p.TsCode] = p.Qty
	}
	if got["600000.SH"] != 1000 || got["000001.SZ"] != 500 {
		t.Fatalf("持仓数量被修改（禁止自动清仓）: %+v", got)
	}
}

// TestHaltAllRejectsNewOrdersBothSides halted=true 时买入与卖出新单均被 kill-switch 拒绝。
func TestHaltAllRejectsNewOrdersBothSides(t *testing.T) {
	db := testDB(t)
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.Halted = true
	ctrl := newPinnedController(&haltRecordExec{}, db, "u_gov2", cfg, nil)
	for _, side := range []string{SideBuy, SideSell} {
		_, err := ctrl.placeOrder(OrderRequest{
			SignalID: "SIG-HALT-" + side, Code: "600000.SH", Name: "浦发银行",
			Side: side, Price: 10, Qty: 100, Amount: 1000, Strategy: "manual",
		})
		if err == nil || !strings.Contains(err.Error(), "kill-switch") {
			t.Fatalf("side=%s 应被 kill-switch 拒绝, got err=%v", side, err)
		}
	}
	orders, err := db.RealOrdersForUser("u_gov2")
	if err != nil {
		t.Fatalf("orders: %v", err)
	}
	if len(orders) != 0 {
		t.Fatalf("被拒新单不应落 orders 行: %+v", orders)
	}
}
