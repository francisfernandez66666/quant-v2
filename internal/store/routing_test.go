package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestRawBarsRouting §ADJ §5.2：RawBars 唯一源 ths_daily；未就绪显式报错，绝不回退旧 daily。
func TestRawBarsRouting(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := setupRoutingFixture(db); err != nil {
		t.Fatal(err)
	}
	ConfigureSource("hithink", false)
	defer func() { ConfigureSource("", false) }()

	bars, err := db.RawBars("000001.SZ", "20260801", "20260831")
	if err != nil || len(bars) != 2 {
		t.Fatalf("ths 路由应返回2根: %v n=%d", err, len(bars))
	}
	if bars[0].Close != 10.5 { // ths 价格，而非旧表 99
		t.Fatalf("应读到 ths_daily 价格: %+v", bars[0])
	}

	ConfigureSource("", false)
	bars2, err := db.RawBars("000001.SZ", "20260801", "20260831")
	if !errors.Is(err, ErrAdjSourceNotReady) || len(bars2) != 0 {
		t.Fatalf("关闭路由应 ErrAdjSourceNotReady（不得回退旧 daily）: %v %v", err, bars2)
	}

	// 无 ths 数据的代码：开路由也返回空（不回落旧表）
	ConfigureSource("hithink", false)
	bars3, err := db.RawBars("600519.SH", "20260801", "20260831")
	if err != nil || len(bars3) != 0 {
		t.Fatalf("ths 无数据应返回空且不回落旧表: %v n=%d", err, len(bars3))
	}
}

// TestHfqBarsGate 复权门禁：factors_ready=false 时 HfqBars 显式 ErrAdjSourceNotReady；
// 门禁开 → ths join（close×factor），与事件一致。
func TestHfqBarsGate(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := setupRoutingFixture(db); err != nil {
		t.Fatal(err)
	}
	ConfigureSource("hithink", false)
	defer func() { ConfigureSource("", false) }()

	hfq, err := db.HfqBars("000001.SZ", "20260801", "20260831")
	if !errors.Is(err, ErrAdjSourceNotReady) || len(hfq) != 0 {
		t.Fatalf("门禁关闭应 ErrAdjSourceNotReady: %v %+v", err, hfq)
	}
	ConfigureSource("hithink", true)
	hfq2, err := db.HfqBars("000001.SZ", "20260801", "20260831")
	if err != nil || len(hfq2) != 2 {
		t.Fatalf("门禁开启读取失败: %v n=%d", err, len(hfq2))
	}
	if !almostEq(hfq2[0].Close, 10.5, 1e-9) || !almostEq(hfq2[1].Close, 11.8*1.5, 1e-9) {
		t.Fatalf("ths 因子乘数未生效: %+v", hfq2)
	}
}

// TestRawBarsUsesThsDaily 明确 ths_daily 唯一源（旧 daily 干扰值不得出现）。
func TestRawBarsUsesThsDaily(t *testing.T) {
	db := testDB(t)
	rows := []ThsDailyRow{
		{TsCode: "000002.SZ", TradeDate: "20260901", Open: 1, High: 1, Low: 1, Close: 1.1, Vol: 10, Amount: 11},
		{TsCode: "000002.SZ", TradeDate: "20260902", Open: 1, High: 1, Low: 1, Close: 1.2, Vol: 10, Amount: 12},
	}
	seedStoreThs(t, db, rows, nil, "adj-raw-001")
	bars, err := db.RawBars("000002.SZ", "20260901", "20260902")
	if err != nil || len(bars) != 2 || !almostEq(bars[1].Close, 1.2, 1e-9) {
		t.Fatalf("RawBars 应读 ths_daily: %+v err=%v", bars, err)
	}
	// 旧 daily 即使有数据也不参与
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "000002.SZ", "trade_date": "20260901", "close": 99.0},
	}); err != nil {
		t.Fatal(err)
	}
	bars2, err := db.RawBars("000002.SZ", "20260901", "20260902")
	if err != nil || !almostEq(bars2[0].Close, 1.1, 1e-9) {
		t.Fatalf("RawBars 不得回退旧 daily: %+v err=%v", bars2, err)
	}
}
