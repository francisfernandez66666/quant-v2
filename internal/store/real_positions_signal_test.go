// real_positions_signal_test.go —— §SIGNAL-ATTRIBUTION 成交继承委托信号价（2026-12-03）。
//
// 锁一条链路：下单时写进 orders 的信号价/腿身份，成交回报到达时由 ApplyRealFill
// 在**同一事务**里继承进 fills；两边都没有时必须落 missing，绝不拿成交价冒充信号价。
package store

import (
	"path/filepath"
	"testing"
)

func openSignalTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestApplyRealFillInheritsSignalFromOrder 委托行有信号价 → 成交行必须继承。
func TestApplyRealFillInheritsSignalFromOrder(t *testing.T) {
	db := openSignalTestDB(t)
	if _, err := db.UpsertRealOrder(RealOrder{
		OrderID: "O-SIG-1", SignalID: "buy:600000:dragon:20261203", Code: "600000.SH",
		Side: "买入", Status: "已报", Price: 10.05, Qty: 100, CreatedAt: "2026-12-03 09:35:00",
		UserID: "u1", SignalPrice: 10.0, SignalLabel: "龙头·买入",
		SignalKind: SignalKindBuyStrategy, SignalPriceSource: SignalPriceSignal,
	}); err != nil {
		t.Fatalf("upsert order: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{
		OrderID: "O-SIG-1", Code: "600000.SH", Side: "买入", Price: 10.02, Qty: 100,
		Amount: 1002, TradedAt: "2026-12-03 09:36:00", SignalID: "buy:600000:dragon:20261203",
		UserID: "u1",
	}); err != nil {
		t.Fatalf("apply fill: %v", err)
	}
	fills, err := db.RealFills()
	if err != nil || len(fills) != 1 {
		t.Fatalf("读取成交失败：err=%v n=%d", err, len(fills))
	}
	f := fills[0]
	if f.SignalPrice != 10.0 {
		t.Fatalf("成交必须继承委托的信号价 10.00，实得 %.4f（拿成交价 10.02 冒充即为错）", f.SignalPrice)
	}
	if f.SignalLabel != "龙头·买入" || f.SignalKind != SignalKindBuyStrategy {
		t.Fatalf("腿身份未继承：label=%q kind=%q", f.SignalLabel, f.SignalKind)
	}
	if f.SignalPriceSource != SignalPriceSignal {
		t.Fatalf("来源应继承 signal，实得 %q", f.SignalPriceSource)
	}
}

// TestApplyRealFillMissingSignalNotFaked 两边都没有信号价 → 0 + missing，绝不用成交价顶替。
func TestApplyRealFillMissingSignalNotFaked(t *testing.T) {
	db := openSignalTestDB(t)
	if err := db.ApplyRealFill(RealFill{
		OrderID: "O-SIG-2", Code: "600001.SH", Side: "买入", Price: 20.5, Qty: 100,
		Amount: 2050, TradedAt: "2026-12-03 10:00:00", SignalID: "", UserID: "u1",
	}); err != nil {
		t.Fatalf("apply fill: %v", err)
	}
	fills, _ := db.RealFills()
	if len(fills) != 1 {
		t.Fatalf("应有 1 笔成交")
	}
	if fills[0].SignalPrice != 0 {
		t.Fatalf("无信号价时必须保持 0，实得 %.4f（拿成交价冒充即造假）", fills[0].SignalPrice)
	}
	if fills[0].SignalPriceSource != SignalPriceMissing {
		t.Fatalf("来源应为 missing，实得 %q", fills[0].SignalPriceSource)
	}
}

// TestApplyRealFillTKindFromSignalID signal_id 为 t0: 时腿类型必须落 t_buy/t_sell。
func TestApplyRealFillTKindFromSignalID(t *testing.T) {
	db := openSignalTestDB(t)
	if err := db.ApplyRealFill(RealFill{
		OrderID: "O-SIG-3", Code: "600002.SH", Side: "买入", Price: 8.0, Qty: 200,
		Amount: 1600, TradedAt: "2026-12-03 10:10:00",
		SignalID: "t0:600002:buy_first:20261203:0", UserID: "u1",
	}); err != nil {
		t.Fatalf("apply fill: %v", err)
	}
	fills, _ := db.RealFills()
	if len(fills) != 1 || fills[0].SignalKind != SignalKindTBuy {
		t.Fatalf("t0 买入腿应落 t_buy，实得 %+v", fills)
	}
}
