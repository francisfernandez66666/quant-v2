// execution_data_test.go §5.9/§5.15 成交约束/容量只读数据口与借券表测试。
// English: tests for read-only execution constraint data accessors and short-borrow helpers.
package store

import (
	"testing"
)

// TestLimitOnDate stk_limit 单日只读：命中返回价、缺行 ok=false、不得猜测。
func TestLimitOnDate(t *testing.T) {
	db := openTestDB(t)
	if _, ok, err := db.LimitOnDate("300001.SZ", "20240102"); err != nil || ok {
		t.Fatalf("空库应 ok=false, got ok=%v err=%v", ok, err)
	}
	if _, err := db.InsertRows("stk_limit",
		[]string{"ts_code", "trade_date", "up_limit", "down_limit"},
		[]map[string]any{{"ts_code": "300001.SZ", "trade_date": "20240102", "up_limit": 11.0, "down_limit": 9.0}}); err != nil {
		t.Fatalf("seed stk_limit: %v", err)
	}
	l, ok, err := db.LimitOnDate("300001.SZ", "20240102")
	if err != nil || !ok {
		t.Fatalf("LimitOnDate: ok=%v err=%v", ok, err)
	}
	if l.Date != "20240102" || l.Up != 11.0 || l.Down != 9.0 {
		t.Fatalf("LimitRow 不符: %+v", l)
	}
	if _, ok, _ := db.LimitOnDate("300001.SZ", "20240103"); ok {
		t.Fatal("缺行必须 ok=false")
	}
}

// TestRawBarOnDate ths_daily 原始日线只读（不经复权）：命中返回原始 OHLC/量额，缺行 ok=false。
func TestRawBarOnDate(t *testing.T) {
	db := openTestDB(t)
	// §514：RawBarOnDate 的日线表随当前 K 线源；本用例夹具写 ths_daily，显式装配 hithink。
	ConfigureSource("hithink", true)
	t.Cleanup(func() { ConfigureSource("", false) })
	if _, err := db.UpsertThsDailyRows([]ThsDailyRow{{
		TsCode: "600519.SH", TradeDate: "20240102",
		Open: 10, High: 11, Low: 9.5, Close: 10.5, Vol: 12345, Amount: 678900,
	}}); err != nil {
		t.Fatalf("seed ths_daily: %v", err)
	}
	b, ok, err := db.RawBarOnDate("600519.SH", "20240102")
	if err != nil || !ok {
		t.Fatalf("RawBarOnDate: ok=%v err=%v", ok, err)
	}
	if b.Date != "20240102" || b.Open != 10 || b.High != 11 || b.Low != 9.5 || b.Close != 10.5 || b.Vol != 12345 || b.Amount != 678900 {
		t.Fatalf("Bar 不符: %+v", b)
	}
	if _, ok, _ := db.RawBarOnDate("600519.SH", "20240103"); ok {
		t.Fatal("缺行必须 ok=false")
	}
}

// TestLimitCoverage stk_limit 覆盖率只读统计：配对计数 + 空区间 unavailable。
func TestLimitCoverage(t *testing.T) {
	db := openTestDB(t)
	// §514：LimitCoverage 的日线表随当前 K 线源；本用例夹具写 ths_daily，显式装配 hithink。
	ConfigureSource("hithink", true)
	t.Cleanup(func() { ConfigureSource("", false) })
	st0, err := db.LimitCoverage("20240101", "20240131")
	if err != nil {
		t.Fatalf("LimitCoverage empty: %v", err)
	}
	if st0.Available || st0.UnavailableReason != "no_ths_daily_rows" || st0.Total != 0 {
		t.Fatalf("无行应 unavailable: %+v", st0)
	}
	if _, err := db.UpsertThsDailyRows([]ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20240102", Open: 10, High: 10, Low: 10, Close: 10, Vol: 100, Amount: 1000},
		{TsCode: "000002.SZ", TradeDate: "20240102", Open: 20, High: 20, Low: 20, Close: 20, Vol: 100, Amount: 2000},
	}); err != nil {
		t.Fatalf("seed ths_daily: %v", err)
	}
	if _, err := db.InsertRows("stk_limit",
		[]string{"ts_code", "trade_date", "up_limit", "down_limit"},
		[]map[string]any{{"ts_code": "000001.SZ", "trade_date": "20240102", "up_limit": 11.0, "down_limit": 9.0}}); err != nil {
		t.Fatalf("seed stk_limit: %v", err)
	}
	st, err := db.LimitCoverage("20240101", "20240131")
	if err != nil {
		t.Fatalf("LimitCoverage: %v", err)
	}
	if !st.Available || st.Total != 2 || st.Covered != 1 {
		t.Fatalf("覆盖率统计不符: %+v", st)
	}
	if st.Ratio != 0.5 {
		t.Fatalf("Ratio=%v 期望 0.5", st.Ratio)
	}
}

// TestShortBorrow 借券表：缺表/缺行显式 unavailable（不伪造 0）；写入后可用；
// 可借且费率齐全才 BorrowOn ok；明确不可借/缺费率返回 ok=false。
func TestShortBorrow(t *testing.T) {
	db := openTestDB(t)
	// 迁移已建空表 → empty；随后删表验证 schema_missing 分支。
	ok, reason, err := db.ShortBorrowAvailability()
	if err != nil || ok || reason != "short_borrow_empty" {
		t.Fatalf("空表应 unavailable: ok=%v reason=%q err=%v", ok, reason, err)
	}
	q0, err := db.ShortBorrowOnDate("600001.SH", "20240102")
	if err != nil || q0.Available || q0.UnavailableReason != "short_borrow_row_missing" {
		t.Fatalf("空表查询应显式 unavailable: %+v err=%v", q0, err)
	}
	for _, tb := range []string{"short_borrow_daily", "short_fee_rate_daily", "stock_borrowable"} {
		if _, err := db.db.Exec("DROP TABLE IF EXISTS " + tb); err != nil {
			t.Fatalf("drop %s: %v", tb, err)
		}
	}
	if ok, reason, err := db.ShortBorrowAvailability(); err != nil || ok || reason != "short_borrow_schema_missing" {
		t.Fatalf("缺表应 unavailable: ok=%v reason=%q err=%v", ok, reason, err)
	}
	qm0, err := db.ShortBorrowOnDate("600001.SH", "20240102")
	if err != nil || qm0.Available || qm0.UnavailableReason != "short_borrow_schema_missing" {
		t.Fatalf("缺表查询应显式 unavailable: %+v err=%v", qm0, err)
	}
	if _, ok, _, err := db.BorrowOn("600001.SH", "20240102"); err != nil || ok {
		t.Fatalf("缺表 BorrowOn 应 ok=false: ok=%v err=%v", ok, err)
	}
	// 建空表 → empty。
	if err := db.EnsureShortBorrowSchema(); err != nil {
		t.Fatalf("EnsureShortBorrowSchema: %v", err)
	}
	if ok, reason, err := db.ShortBorrowAvailability(); err != nil || ok || reason != "short_borrow_empty" {
		t.Fatalf("空表应 unavailable: ok=%v reason=%q err=%v", ok, reason, err)
	}
	secs := 1.5e6
	flag := 1
	rate := 0.085
	borrowable := 1
	noBorrow := 0
	if _, err := db.UpsertShortBorrowDailyRows([]ShortBorrowDailyRow{
		{TsCode: "600001.SH", TradeDate: "20240102", MarginSecs: &secs, MarginFlag: &flag, Source: "test", UpdatedAt: "2026-12-26 00:00:00"},
		{TsCode: "600002.SH", TradeDate: "20240102", MarginSecs: nil, MarginFlag: nil, Source: "test"},
	}); err != nil {
		t.Fatalf("UpsertShortBorrowDailyRows: %v", err)
	}
	if _, err := db.UpsertShortFeeRateDailyRows([]ShortFeeRateDailyRow{
		{TsCode: "600001.SH", TradeDate: "20240102", FeeRateAnnual: &rate, Source: "test"},
	}); err != nil {
		t.Fatalf("UpsertShortFeeRateDailyRows: %v", err)
	}
	if _, err := db.UpsertStockBorrowableRows([]StockBorrowableRow{
		{TsCode: "600001.SH", Borrowable: &borrowable, Source: "test"},
		{TsCode: "600003.SH", Borrowable: &noBorrow, Source: "test"},
	}); err != nil {
		t.Fatalf("UpsertStockBorrowableRows: %v", err)
	}
	ok, reason, err = db.ShortBorrowAvailability()
	if err != nil || !ok || reason != "" {
		t.Fatalf("有行后应可用: ok=%v reason=%q err=%v", ok, reason, err)
	}
	q, err := db.ShortBorrowOnDate("600001.SH", "20240102")
	if err != nil || !q.Available {
		t.Fatalf("ShortBorrowOnDate: %+v err=%v", q, err)
	}
	if q.FeeRateAnnual == nil || *q.FeeRateAnnual != 0.085 || q.Borrowable == nil || *q.Borrowable != 1 {
		t.Fatalf("借券字段未完整回填: %+v", q)
	}
	// 缺行显式 unavailable。
	if qm, _ := db.ShortBorrowOnDate("999999.SZ", "20240102"); qm.Available || qm.UnavailableReason != "short_borrow_row_missing" {
		t.Fatalf("缺行应 unavailable: %+v", qm)
	}
	ar, canBorrow, bok, err := db.BorrowOn("600001.SH", "20240102")
	if err != nil || !bok || !canBorrow || ar != 0.085 {
		t.Fatalf("BorrowOn 可借: ar=%v can=%v ok=%v err=%v", ar, canBorrow, bok, err)
	}
	// 缺费率（600002 无 fee_rate）→ ok=false。
	if _, _, bok, err := db.BorrowOn("600002.SH", "20240102"); err != nil || bok {
		t.Fatalf("缺费率应 ok=false: ok=%v err=%v", bok, err)
	}
}
