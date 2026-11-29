// daily_basic_backfill_test.go — §C（2026-11-29）daily_basic 逐列补空的写口回归锁。
//
// 钉三件"写错就污染主键事实"的事：
//   - 已有值绝不覆盖（baostock 写的 turnover_rate/pe_ttm 必须原样保留）；
//   - NULL 列逐列补齐（COALESCE 而非整行 WHERE，后者一条非空就整行跳过）；
//   - 断点尺（float_share 非空末日）与覆盖统计如实反映写入结果。
package store

import (
	"path/filepath"
	"testing"
)

func openDailyBasicTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestDailyBasicBackfillFillsOnlyEmpty 主行为腿：先插 baostock 行（估值有值、股本全空），
// 补列后估值原样、股本补齐；再给一行"股本已有值"，补列不得覆盖。
func TestDailyBasicBackfillFillsOnlyEmpty(t *testing.T) {
	db := openDailyBasicTestDB(t)
	// 先写两条 baostock 形态行（INSERT OR REPLACE：未给列写 NULL）。
	if n, err := db.InsertRows("daily_basic", TableColumns("daily_basic"), []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20261126", "turnover_rate": 1.5, "pe_ttm": 12.0},
		{"ts_code": "000002.SZ", "trade_date": "20261126", "turnover_rate": 2.5, "pe_ttm": 15.0, "float_share": 999.0},
	}); err != nil || n != 2 {
		t.Fatalf("插 baostock 行失败 n=%d err=%v", n, err)
	}
	// tushare 补列：估值给不同值（不得覆盖），股本给真值（应补齐）。
	rows := []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20261126", "turnover_rate": 99.0, "pe_ttm": 99.0, "float_share": 1234.0, "total_share": 2000.0},
		{"ts_code": "000002.SZ", "trade_date": "20261126", "turnover_rate": 99.0, "pe_ttm": 99.0, "float_share": 777.0, "total_share": 3000.0},
	}
	n, err := db.UpsertDailyBasicCols(rows)
	if err != nil || n != 2 {
		t.Fatalf("补列失败 n=%d err=%v", n, err)
	}
	var turnover, pe, floatShare float64
	if err := db.db.QueryRow(`SELECT turnover_rate,pe_ttm,float_share FROM daily_basic WHERE ts_code='000001.SZ' AND trade_date='20261126'`).Scan(&turnover, &pe, &floatShare); err != nil {
		t.Fatal(err)
	}
	if turnover != 1.5 || pe != 12.0 {
		t.Fatalf("已有估值列被覆盖：turnover=%v pe=%v（应 1.5/12.0）", turnover, pe)
	}
	if floatShare != 1234.0 {
		t.Fatalf("空股本列未补齐：float_share=%v（应 1234）", floatShare)
	}
	// 第二行原本 float_share=999，补列给 777 必须保留 999。
	if err := db.db.QueryRow(`SELECT float_share,total_share FROM daily_basic WHERE ts_code='000002.SZ' AND trade_date='20261126'`).Scan(&floatShare, &pe); err != nil {
		t.Fatal(err)
	}
	if floatShare != 999.0 || pe != 3000.0 {
		t.Fatalf("非空列被覆盖 / 另一空列未补：float_share=%v total_share=%v（应 999/3000）", floatShare, pe)
	}
}

// TestDailyBasicBackfillBreakpointAndCoverage 断点尺与覆盖率读数。
func TestDailyBasicBackfillBreakpointAndCoverage(t *testing.T) {
	db := openDailyBasicTestDB(t)
	if last, err := db.MaxDailyBasicFilledDay(); err != nil || last != "" {
		t.Fatalf("空表断点应为 ''，got %q err=%v", last, err)
	}
	if n, err := db.UpsertDailyBasicCols([]map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20261125", "float_share": 100.0},
		{"ts_code": "000002.SZ", "trade_date": "20261126", "float_share": 200.0},
	}); err != nil || n != 2 {
		t.Fatalf("补列失败 n=%d err=%v", n, err)
	}
	if last, err := db.MaxDailyBasicFilledDay(); err != nil || last != "20261126" {
		t.Fatalf("断点末日应为 20261126，got %q err=%v", last, err)
	}
	if n, err := db.CountNonEmpty("daily_basic", "float_share"); err != nil || n != 2 {
		t.Fatalf("非空覆盖应为 2，got %d err=%v", n, err)
	}
	cols := DailyBasicBackfillCols()
	if len(cols) != 15 {
		t.Fatalf("白名单应为 15 列，got %d（pcf_ttm 不在 API 字段串）", len(cols))
	}
}
