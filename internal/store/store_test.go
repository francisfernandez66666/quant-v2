// 存储层往返测试：建库 → upsert → hfq 换算读取。
package store

import (
	"os"
	"path/filepath"
	"testing"
)

// testDB 临时建库并在结束后清理。
func testDB(t *testing.T) *DB {
	t.Helper()
	p := filepath.Join(t.TempDir(), "t.db")
	db, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close(); os.Remove(p) })
	return db
}

// TestInsertAndHfq 验证 ths_daily + 事件因子重建后 HfqBars 正确换算（唯一源 hithink）。
func TestInsertAndHfq(t *testing.T) {
	db := testDB(t)
	rows := []ThsDailyRow{
		{TsCode: "600000.SH", TradeDate: "20250101", Open: 10.0, High: 11.0, Low: 9.5, Close: 10.5, Vol: 1000, Amount: 1e6},
		{TsCode: "600000.SH", TradeDate: "20250102", Open: 10.6, High: 12.0, Low: 10.4, Close: 11.8, Vol: 1200, Amount: 1.2e6},
	}
	// 20250102 除权，当日事件使乘数从 1.0 变 1.5（送转 0.5），之后不变。
	events := []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250102", BonusRatio: 0.5}}
	seedStoreThs(t, db, rows, events, "adj-insert-001")

	bars, err := db.HfqBars("600000.SH", "20250101", "20250102")
	if err != nil {
		t.Fatalf("HfqBars: %v", err)
	}
	if len(bars) != 2 {
		t.Fatalf("HfqBars 条数=%d，期望 2", len(bars))
	}
	// hfq_close = close*adj_factor（1.0 / 1.5）
	if !almostEq(bars[0].Close, 10.5, 1e-9) || !almostEq(bars[1].Close, 11.8*1.5, 1e-9) {
		t.Fatalf("hfq close 错误: %v %v", bars[0].Close, bars[1].Close)
	}
	if !almostEq(bars[0].Open, 10.0, 1e-9) || !almostEq(bars[1].Open, 10.6*1.5, 1e-9) {
		t.Fatalf("hfq open 错误: %v %v", bars[0].Open, bars[1].Open)
	}
}

// TestResume 验证断点续传的 Max 查询（daily 全局/单票、财务 end_date）。
func TestResume(t *testing.T) {
	db := testDB(t)

	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "600000.SH", "trade_date": "20250101", "close": 1.0},
		{"ts_code": "600000.SH", "trade_date": "20250103", "close": 1.1},
		{"ts_code": "000001.SZ", "trade_date": "20250102", "close": 2.0},
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// 续传起点查询：全局最大交易日取到 0103，单票维度各取自己那侧的最新一天，
	// 增量拉数就是靠这三类查询决定从哪天继续。
	if v, _ := db.MaxTradeDateAll("daily"); v != "20250103" {
		t.Fatalf("MaxTradeDateAll=%q", v)
	}
	if v, _ := db.MaxTradeDate("daily", "600000.SH"); v != "20250103" {
		t.Fatalf("MaxTradeDate(600000)=%q", v)
	}
	if v, _ := db.MaxTradeDate("daily", "000001.SZ"); v != "20250102" {
		t.Fatalf("MaxTradeDate(000001)=%q", v)
	}

	// INSERT OR REPLACE 幂等：重插同一主键应覆盖不增行
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "600000.SH", "trade_date": "20250101", "close": 9.9},
	}); err != nil {
		t.Fatalf("reinsert: %v", err)
	}
	if n, _ := db.Count("daily", ""); n != 3 {
		t.Fatalf("Count=%d，期望 3（UPSERT 幂等）", n)
	}

	// 财务表按 end_date 续传
	if _, err := db.InsertRows("fina_indicator", TableColumns("fina_indicator"), []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20250331", "ann_date": "20250425", "roe": 2.5},
	}); err != nil {
		t.Fatalf("fina insert: %v", err)
	}
	if v, _ := db.MaxEndDate("fina_indicator", "600000.SH"); v != "20250331" {
		t.Fatalf("MaxEndDate=%q", v)
	}
	fh, err := db.FinaHistory("600000.SH")
	if err != nil || len(fh) != 1 || fh[0].AnnDate != "20250425" || fh[0].ROE != 2.5 {
		t.Fatalf("FinaHistory 异常: %+v err=%v", fh, err)
	}
}
