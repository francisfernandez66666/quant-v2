// tca_real_20261211_test.go §REAL-TCA 行为腿：实盘当日 TCA 的 bp 方向、缺信号价跳过、
// 无样本不伪造 0。
// English: real-book daily TCA behavior tests — bp sign convention, missing signal-price skip,
// and no-sample serialization (never a fake 0).
package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// openTCATestDB 建一个临时库；建表（Open）即可，写成交量靠 UpsertRealOrder/ApplyRealFill。
func openTCATestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "tca.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return db
}

func TestRealFillSlippageBuySell(t *testing.T) {
	db := openTCATestDB(t)
	const day = "2026-12-11"
	uid := "u_tca"

	// 买贵 1%：信号价 10.0，成交 10.1 → buy bp = (10.1-10.0)/10.0*1e4 = +100
	if _, err := db.UpsertRealOrder(RealOrder{
		OrderID: "O1", SignalID: "buy:600000:fac_1:20261211", Code: "600000.SH",
		Side: "买入", Status: "已成", Price: 10.1, Qty: 100,
		CreatedAt: "2026-12-11 09:30:00", UserID: uid, SignalPrice: 10.0,
	}); err != nil {
		t.Fatalf("UpsertRealOrder buy: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{
		OrderID: "O1", Code: "600000.SH", Side: "买入", Price: 10.1, Qty: 100, Amount: 1010,
		TradedAt: "2026-12-11 09:30:05", SignalID: "buy:600000:fac_1:20261211", UserID: uid,
		SignalPrice: 10.0,
	}); err != nil {
		t.Fatalf("ApplyRealFill buy: %v", err)
	}

	// 卖便宜 1%：信号价 10.0，成交 9.9 → sell bp = (10.0-9.9)/10.0*1e4 = +100
	if _, err := db.UpsertRealOrder(RealOrder{
		OrderID: "O2", SignalID: "sell:600000:fac_1:20261211", Code: "600000.SH",
		Side: "卖出", Status: "已成", Price: 9.9, Qty: 100,
		CreatedAt: "2026-12-11 10:00:00", UserID: uid, SignalPrice: 10.0,
	}); err != nil {
		t.Fatalf("UpsertRealOrder sell: %v", err)
	}
	if err := db.ApplyRealFill(RealFill{
		OrderID: "O2", Code: "600000.SH", Side: "卖出", Price: 9.9, Qty: 100, Amount: 990,
		TradedAt: "2026-12-11 10:00:08", SignalID: "sell:600000:fac_1:20261211", UserID: uid,
		SignalPrice: 10.0,
	}); err != nil {
		t.Fatalf("ApplyRealFill sell: %v", err)
	}

	tca, err := db.RealFillSlippage(day, uid)
	if err != nil {
		t.Fatalf("RealFillSlippage: %v", err)
	}
	if tca.Buys != 1 || tca.Sells != 1 {
		t.Fatalf("buys/sells = %d/%d, want 1/1", tca.Buys, tca.Sells)
	}
	if tca.Priced != 2 || tca.Skipped != 0 {
		t.Fatalf("priced/skipped = %d/%d, want 2/0", tca.Priced, tca.Skipped)
	}
	if tca.BuyMedBps == nil || !nearly(*tca.BuyMedBps, 100, 0.5) {
		t.Fatalf("buy_med_bps = %v, want ≈ +100 (买贵为正)", tca.BuyMedBps)
	}
	if tca.SellMedBps == nil || !nearly(*tca.SellMedBps, 100, 0.5) {
		t.Fatalf("sell_med_bps = %v, want ≈ +100 (卖便宜为正)", tca.SellMedBps)
	}
	// 延迟：09:30:05−09:30:00=5s，10:00:08−10:00:00=8s，中位=6.5s
	if tca.MedianLatencyS == nil || !nearly(*tca.MedianLatencyS, 6.5, 0.01) {
		t.Fatalf("median_latency_s = %v, want ≈ 6.5", tca.MedianLatencyS)
	}
}

func TestRealFillSlippageSkipsMissingSignalPrice(t *testing.T) {
	db := openTCATestDB(t)
	const day = "2026-12-11"
	uid := "u_tca"

	// 有信号价的一笔
	if err := db.ApplyRealFill(RealFill{
		OrderID: "P1", Code: "600000.SH", Side: "买入", Price: 10.05, Qty: 100, Amount: 1005,
		TradedAt: "2026-12-11 09:31:00", SignalID: "buy:600000", UserID: uid, SignalPrice: 10.0,
	}); err != nil {
		t.Fatalf("fill priced: %v", err)
	}
	// 无信号价的另一笔（fill 自身 0、对应委托也不给），应进 Skipped 不进 Priced
	if err := db.ApplyRealFill(RealFill{
		OrderID: "P2", Code: "600001.SH", Side: "买入", Price: 20.0, Qty: 100, Amount: 2000,
		TradedAt: "2026-12-11 09:32:00", SignalID: "buy:600001", UserID: uid,
	}); err != nil {
		t.Fatalf("fill skipped: %v", err)
	}

	tca, err := db.RealFillSlippage(day, uid)
	if err != nil {
		t.Fatalf("RealFillSlippage: %v", err)
	}
	if tca.Priced != 1 || tca.Skipped != 1 {
		t.Fatalf("priced/skipped = %d/%d, want 1/1", tca.Priced, tca.Skipped)
	}
	if tca.BuyMedBps == nil || !nearly(*tca.BuyMedBps, 50, 0.5) {
		t.Fatalf("buy_med_bps = %v, want ≈ +50 (只有带信号价那笔计入)", tca.BuyMedBps)
	}
}

func TestRealFillSlippageNoSampleNoFakeZero(t *testing.T) {
	db := openTCATestDB(t)
	tca, err := db.RealFillSlippage("2026-12-11", "u_none")
	if err != nil {
		t.Fatalf("RealFillSlippage: %v", err)
	}
	if tca.Priced != 0 || tca.Buys != 0 || tca.Sells != 0 {
		t.Fatalf("empty day should have zero counts, got %+v", tca)
	}
	// 无样本时 bp/延迟字段必须缺席（指针 nil），不能伪造 0。
	if tca.BuyMedBps != nil || tca.SellMedBps != nil || tca.BuyP90Bps != nil ||
		tca.SellP90Bps != nil || tca.MedianLatencyS != nil {
		t.Fatalf("no-sample TCA must not fabricate values: %+v", tca)
	}
	raw, err := json.Marshal(tca)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, exists := m["buy_med_bps"]; exists {
		t.Fatalf("no-sample JSON must not contain buy_med_bps: %s", string(raw))
	}
	if v, ok := m["priced"]; !ok || v.(float64) != 0 {
		t.Fatalf("priced must serialize as 0, got %s", string(raw))
	}
}

// nearly 浮点近似比较。
func nearly(a, b, tol float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= tol
}
