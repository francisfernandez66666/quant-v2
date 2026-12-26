package data

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
)

// writeDumpParquet 把给定行写成 parquet 测试文件（§ADJ-HITHINK dump 解析用例）。
func writeDumpParquet[T any](t *testing.T, rows []T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dump.parquet")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create parquet: %v", err)
	}
	w := parquet.NewGenericWriter[T](f)
	if _, err := w.Write(rows); err != nil {
		t.Fatalf("write parquet: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close parquet: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	return p
}

func msOfCST(t *testing.T, ymd string) int64 {
	t.Helper()
	tm, err := time.ParseInLocation("20060102", ymd, time.FixedZone("CST", 8*3600))
	if err != nil {
		t.Fatalf("parse date %s: %v", ymd, err)
	}
	return tm.UnixMilli()
}

// TestStreamDailyKAdjustedPassThrough 验证 adjusted 列逐行透传、分布统计与 since 过滤（§5.1.3）。
func TestStreamDailyKAdjustedPassThrough(t *testing.T) {
	rows := []thsDumpDailyKRow{
		{ThsCode: "600519.SH", Adjusted: " none ", DateMs: msOfCST(t, "20240102"), OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 10.5, Volume: 100, Turnover: 1050},
		{ThsCode: "600519.SH", Adjusted: "NONE", DateMs: msOfCST(t, "20240103"), OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 10.6, Volume: 100, Turnover: 1060},
		{ThsCode: "000001.SZ", Adjusted: "QFQ", DateMs: msOfCST(t, "20240104"), OpenPrice: 5, HighPrice: 6, LowPrice: 4, ClosePrice: 5.5, Volume: 50, Turnover: 275},
		{ThsCode: "000001.SZ", Adjusted: "NONE", DateMs: msOfCST(t, "20240105"), ClosePrice: 0}, // 非法行（close<=0）
	}
	p := writeDumpParquet(t, rows)
	var got []HithinkDailyKRow
	st, err := StreamDailyKParquetWithStats(p, "", func(r HithinkDailyKRow) error {
		got = append(got, r)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamDailyKParquetWithStats: %v", err)
	}
	if st.Total != 4 || st.SkippedBad != 1 || st.Codes != 2 {
		t.Fatalf("stats mismatch: %+v", st)
	}
	if st.ByAdjusted["NONE"] != 3 || st.ByAdjusted["QFQ"] != 1 {
		t.Fatalf("adjusted distribution mismatch: %+v", st.ByAdjusted)
	}
	if st.MinDate != "20240102" || st.MaxDate != "20240104" {
		t.Fatalf("date bounds mismatch: %+v", st)
	}
	if len(got) != 3 || got[0].Adjusted != "NONE" || got[2].Adjusted != "QFQ" {
		t.Fatalf("adjusted pass-through mismatch: %+v", got)
	}
	// since 截断只影响回调，不影响分布统计
	var filtered []HithinkDailyKRow
	st2, err := StreamDailyKParquetWithStats(p, "20240104", func(r HithinkDailyKRow) error {
		filtered = append(filtered, r)
		return nil
	})
	if err != nil {
		t.Fatalf("filtered stream: %v", err)
	}
	if len(filtered) != 1 || filtered[0].Date != "20240104" {
		t.Fatalf("since filter mismatch: %+v", filtered)
	}
	if st2.ByAdjusted["NONE"] != 3 || st2.ByAdjusted["QFQ"] != 1 {
		t.Fatalf("stats should cover full dump: %+v", st2.ByAdjusted)
	}
}

// TestStreamAdjFactorsEvents 验证复权事件 dump 解析（时间戳换算、空代码跳过、错误传播）。
func TestStreamAdjFactorsEvents(t *testing.T) {
	rows := []thsDumpAdjRow{
		{ThsCode: "600519.SH", ExDateMs: msOfCST(t, "20240620"), DividendPerShare: 2.5, PerShareBonus: 0, AllotmentRatio: 0, AllotmentPrice: 0, Currency: "CNY"},
		{ThsCode: "", ExDateMs: msOfCST(t, "20240621"), DividendPerShare: 1},
		{ThsCode: "000001.SZ", ExDateMs: msOfCST(t, "20240626"), DividendPerShare: 0.5, PerShareBonus: 0.1, AllotmentRatio: 0.2, AllotmentPrice: 7.5, Currency: "CNY"},
	}
	p := writeDumpParquet(t, rows)
	var got []HithinkAdjEvent
	if err := StreamAdjFactorsParquet(p, func(ev HithinkAdjEvent) error {
		got = append(got, ev)
		return nil
	}); err != nil {
		t.Fatalf("StreamAdjFactorsParquet: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 valid events, got %d: %+v", len(got), got)
	}
	if got[0].ThsCode != "600519.SH" || got[0].ExDate != "20240620" || got[0].Dividend != 2.5 {
		t.Fatalf("event[0] mismatch: %+v", got[0])
	}
	if got[1].BonusRatio != 0.1 || got[1].AllotRatio != 0.2 || got[1].AllotPrice != 7.5 {
		t.Fatalf("event[1] mismatch: %+v", got[1])
	}
}
