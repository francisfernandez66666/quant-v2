// multiaccount_scope_20270101_test.go — §496 / §7 #43+#44：
// 券商 trade_id / order_id 跨账号唯一范围未证时，判重与委托补插必须按账号作用域收敛。
package store

import (
	"database/sql"
	"errors"
	"testing"
)

func TestUpsertRealOrderRejectsCrossAccountOrderID(t *testing.T) {
	db := testDB(t)
	o1 := RealOrder{OrderID: "SHARED-1", SignalID: "SIG-A", Code: "600000.SH", Side: "买入",
		Status: "已报", Qty: 100, CreatedAt: "2026-12-01 09:31:00", UserID: "uA"}
	if _, err := db.UpsertRealOrder(o1); err != nil {
		t.Fatalf("UpsertRealOrder uA: %v", err)
	}
	// 同账号同号幂等，不报错
	if existed, err := db.UpsertRealOrder(o1); err != nil || !existed {
		t.Fatalf("同账号同号应幂等: existed=%v err=%v", existed, err)
	}
	// 不同账号同号必须显式拒收
	o2 := o1
	o2.SignalID = "SIG-B"
	o2.UserID = "uB"
	if _, err := db.UpsertRealOrder(o2); !errors.Is(err, ErrOrderAccountMismatch) {
		t.Fatalf("跨账号 order_id 应返回 ErrOrderAccountMismatch, got %v", err)
	}
	// ApplyOrderReportTx 补插路径同样拒收
	o3 := o2
	o3.SignalID = "SIG-B2"
	o3.Status = "已成"
	if _, err := db.ApplyOrderReportTx(o3); !errors.Is(err, ErrOrderAccountMismatch) {
		t.Fatalf("ApplyOrderReportTx 跨账号应拒收, got %v", err)
	}
	var owner string
	if err := db.db.QueryRow(`SELECT user_id FROM orders WHERE order_id='SHARED-1'`).Scan(&owner); err != nil || owner != "uA" {
		t.Fatalf("uA 委托被跨账号改写: owner=%q err=%v", owner, err)
	}
}

func TestApplyRealFillDedupScopedByAccount(t *testing.T) {
	db := testDB(t)
	base := RealFill{
		OrderID: "O-SHARED", TradeID: "T-SHARED", Code: "600000.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-12-01 09:35:00",
		SignalID: "SIG-A", UserID: "uA",
	}
	if err := db.ApplyRealFill(base); err != nil {
		t.Fatalf("ApplyRealFill uA: %v", err)
	}
	// 同账号同 trade_id 重放幂等，不重复计仓
	if err := db.ApplyRealFill(base); err != nil {
		t.Fatalf("同账号重放: %v", err)
	}
	b := base
	b.UserID = "uB"
	b.SignalID = "SIG-B"
	// 现网 idx_fills_trade 是全局唯一索引（复合主键迁移未获批）：跨账号同 trade_id
	// 必须 fail-closed 报错，绝不能被判成"同账号重放"静默吞掉并算进 uA。
	if err := db.ApplyRealFill(b); err == nil {
		t.Fatalf("跨账号同 trade_id 在全局唯一索引下必须 fail-closed 报错，不得静默成功")
	}
	pa, err := db.RealPositionByCodeForUser("uA", "600000.SH")
	if err != nil || pa.Qty != 100 {
		t.Fatalf("uA 持仓应 100, got %+v err=%v", pa, err)
	}
	pb, err := db.RealPositionByCodeForUser("uB", "600000.SH")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("读 uB 持仓异常: %v", err)
	}
	if pb.Qty != 0 {
		t.Fatalf("跨账号失败不得把成交错记到 uB, got %+v", pb)
	}

	// 无 trade_id 时走复合键判重：作用域收敛后两账号同形真实成交都能落账。
	c := RealFill{OrderID: "O-NOTID", Code: "600001.SH", Side: "买入",
		Price: 10, Qty: 100, Amount: 1000, TradedAt: "2026-12-01 09:36:00",
		SignalID: "SIG-C", UserID: "uC"}
	if err := db.ApplyRealFill(c); err != nil {
		t.Fatalf("ApplyRealFill uC: %v", err)
	}
	d := c
	d.UserID = "uD"
	d.SignalID = "SIG-D"
	if err := db.ApplyRealFill(d); err != nil {
		t.Fatalf("无 trade_id 时跨账号同形成交不得被误判为重放: %v", err)
	}
	pd, err := db.RealPositionByCodeForUser("uD", "600001.SH")
	if err != nil || pd.Qty != 100 {
		t.Fatalf("uD 持仓应 100, got %+v err=%v", pd, err)
	}
}
