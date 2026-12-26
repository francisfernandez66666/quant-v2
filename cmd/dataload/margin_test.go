// margin_test.go — 借券 loader 默认关闭/无源 unavailable/fake 源 upsert 测试。
package main

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

type marginFakeSource struct {
	borrow []store.ShortBorrowDailyRow
	fee    []store.ShortFeeRateDailyRow
	can    []store.StockBorrowableRow
}

func (f *marginFakeSource) FetchShortBorrowRows(start, end string) ([]store.ShortBorrowDailyRow, error) {
	return f.borrow, nil
}
func (f *marginFakeSource) FetchShortFeeRows(start, end string) ([]store.ShortFeeRateDailyRow, error) {
	return f.fee, nil
}
func (f *marginFakeSource) FetchStockBorrowableRows() ([]store.StockBorrowableRow, error) {
	return f.can, nil
}

func openMarginTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "margin.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMarginLoaderDisabledByDefault(t *testing.T) {
	db := openMarginTestDB(t)
	res, err := DefaultMarginLoader().Load(db, "20260101", "20260131")
	if err != nil {
		t.Fatalf("disabled load err: %v", err)
	}
	if res.Enabled || res.Available || res.UnavailableReason != "margin_loader_disabled" {
		t.Fatalf("默认必须关闭且 unavailable，实得 %+v", res)
	}
}

func TestMarginLoaderUnavailableWithoutSource(t *testing.T) {
	db := openMarginTestDB(t)
	res, err := NewMarginLoader(true, nil).Load(db, "20260101", "20260131")
	if err != nil {
		t.Fatalf("nil source load err: %v", err)
	}
	if res.Available || res.UnavailableReason != "margin_source_unavailable" {
		t.Fatalf("无源必须 unavailable，实得 %+v", res)
	}
	ok, _, err := db.ShortBorrowAvailability()
	if err != nil {
		t.Fatalf("availability err: %v", err)
	}
	if ok {
		t.Fatalf("空库不得被报告为借券可用")
	}
}

// TestMarginLoaderFakeSourceUpsert 验证融资融券 loader 的 FakeSource 写入/覆盖与读数口径。
func TestMarginLoaderFakeSourceUpsert(t *testing.T) {
	db := openMarginTestDB(t)
	secs := 100.0
	flag := 1
	rate := 0.085
	can := 1
	src := &marginFakeSource{
		borrow: []store.ShortBorrowDailyRow{{TsCode: "600000.SH", TradeDate: "20260105", MarginSecs: &secs, MarginFlag: &flag, Source: "fake", UpdatedAt: "2026-01-05T00:00:00Z"}},
		fee:    []store.ShortFeeRateDailyRow{{TsCode: "600000.SH", TradeDate: "20260105", FeeRateAnnual: &rate, Source: "fake"}},
		can:    []store.StockBorrowableRow{{TsCode: "600000.SH", Borrowable: &can, Source: "fake", UpdatedAt: "2026-01-05T00:00:00Z"}},
	}
	res, err := NewMarginLoader(true, src).Load(db, "20260101", "20260131")
	if err != nil {
		t.Fatalf("fake load err: %v", err)
	}
	if !res.Available || res.BorrowRows != 1 || res.FeeRows != 1 || res.BorrowableRows != 1 {
		t.Fatalf("fake load 结果异常: %+v", res)
	}
	r, canB, ok, err := db.BorrowOn("600000.SH", "20260105")
	if err != nil || !ok || !canB || r != rate {
		t.Fatalf("BorrowOn 读回异常 rate=%v can=%v ok=%v err=%v", r, canB, ok, err)
	}
}
