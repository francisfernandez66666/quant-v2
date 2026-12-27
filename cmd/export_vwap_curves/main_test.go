package main

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/engine"
	"quant-trading-v2/internal/store"
)

func dayHHMM() []string {
	out := make([]string, 0, 48)
	for i := 0; i < 24; i++ {
		total := 9*60 + 35 + 5*i
		out = append(out, time.Date(2000, 1, 1, total/60, total%60, 0, 0, time.UTC).Format("15:04"))
	}
	for i := 0; i < 24; i++ {
		total := 13*60 + 5 + 5*i
		out = append(out, time.Date(2000, 1, 1, total/60, total%60, 0, 0, time.UTC).Format("15:04"))
	}
	return out
}

func seedMinuteDay(t *testing.T, db *store.DB, code, day string, close, low float64) {
	t.Helper()
	bars := make([]store.MinuteBar, 0, 48)
	for _, hm := range dayHHMM() {
		bars = append(bars, store.MinuteBar{
			TsCode: code, Scale: 5, Ts: day + " " + hm + ":00",
			Open: close, High: close, Low: low, Close: close,
			Vol: 1000, Amount: close * 1000,
		})
	}
	if _, err := db.UpsertMinuteBars(bars); err != nil {
		t.Fatalf("seed bars: %v", err)
	}
}

// seedIndex 写入测试用指数日线序列（覆盖最近 45 个日历日）。
func seedIndex(t *testing.T, db *store.DB) {
	t.Helper()
	end := time.Date(2026, 12, 18, 0, 0, 0, 0, cntime.Loc)
	rows := make([]map[string]any, 0, 45)
	for i := 0; i < 45; i++ {
		day := end.AddDate(0, 0, -i).Format("20060102")
		px := 10.0 + 0.1*float64(45-i)
		rows = append(rows, map[string]any{
			"ts_code": "000001.SH", "trade_date": day,
			"open": px, "high": px, "low": px, "close": px,
			"pre_close": px, "change": 0.0, "pct_chg": 0.0, "vol": 0.0, "amount": 0.0,
		})
	}
	if _, err := db.InsertRows("index_daily", store.TableColumns("index_daily"), rows); err != nil {
		t.Fatalf("seed index: %v", err)
	}
}

func TestBuildExportMatchesEngineCurve(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "live.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, d := range []string{"2026-12-16", "2026-12-17", "2026-12-18"} {
		seedMinuteDay(t, db, "600000.SH", d, 10.0, 9.7)
	}
	seedMinuteDay(t, db, "600000.SH", "2026-12-21", 10.0, 9.7) // today must be excluded
	// 准备指数日线后调用 buildExport，验证当天数据被排除且 MaxBarDay 正确。
	seedIndex(t, db)
	doc := buildExport(db, "20261221", []string{"600000"}, time.Date(2026, 12, 21, 10, 0, 0, 0, cntime.Loc))
	if doc.Day != "20261221" || doc.MaxBarDay != "20261221" {
		t.Fatalf("day/max_bar_day wrong: %+v", doc)
	}
	if doc.Stale {
		t.Fatalf("max_bar_day 20261221 should be fresh vs prev trading day 20261218")
	}
	curve, ok := doc.Curves["600000.SH"]
	if !ok {
		t.Fatalf("missing curve: %+v", doc)
	}
	cfg := engine.VWAPPullbackConfig()
	want, _ := engine.LoadVWAPPullbackCurve(db, "600000.SH", "20261221", cfg)
	if want.All != curve.All || want.AllSamples != curve.AllSamples || want.HasAll != curve.HasAll {
		t.Fatalf("export curve mismatch: got %+v want %+v", curve, want)
	}
	if len(curve.Cells) != len(want.Cells) || len(curve.BucketPooled) != len(want.BucketPooled) {
		t.Fatalf("export curve map sizes mismatch: got %+v want %+v", curve, want)
	}
	if doc.CurveConfigFP == "" || doc.Source != "minute_klines.scale5" {
		t.Fatalf("missing fp/source: %+v", doc)
	}
}

// TestBuildExportEmptyDB 验证空库导出结果不含曲线并标记为 stale。
func TestBuildExportEmptyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "empty.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	doc := buildExport(db, "20261221", []string{"000521.SZ", "600000.SH"}, time.Date(2026, 12, 21, 10, 0, 0, 0, cntime.Loc))
	if len(doc.Curves) != 0 || doc.Reason == "" {
		t.Fatalf("empty db must yield curves={} with reason: %+v", doc)
	}
	if len(doc.Missing) != 2 || doc.Missing[0] != "000521.SZ" || doc.Missing[1] != "600000.SH" {
		t.Fatalf("missing wrong: %+v", doc.Missing)
	}
	if !doc.Stale || doc.MaxBarDay != "" {
		t.Fatalf("empty db must be stale: %+v", doc)
	}
}
