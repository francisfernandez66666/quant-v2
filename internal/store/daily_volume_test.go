// daily_volume_test.go —— §LOCAL-DAILY-VOL 读面契约（2026-12-03）。
//
// 三条必须钉住，任何一条漂了都会让"20 日均量"变成错的数：
//  1. 不含当日（上界 exclusive）：当日未收盘的 K 线进分母会把量比压低，门就形同不设；
//  2. 只取最近 n 根（LIMIT 生效），且按日升序返回（最老在前）——形状稳定，调用方不必再排；
//  3. 缺行/空表返回零长度而不是错误（"没有历史"≠"库坏了"，两者的处置不同）。
package store

import (
	"path/filepath"
	"testing"
)

// openDailyVolumeDB 建一个只装 daily 的临时库，写入 20261201..20261205 共 5 行（vol=100..500）。
func openDailyVolumeDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows := make([]map[string]any, 0, 5)
	for i, d := range []string{"20261201", "20261202", "20261203", "20261204", "20261205"} {
		rows = append(rows, map[string]any{
			"ts_code": "600000.SH", "trade_date": d,
			"open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0,
			"vol": float64((i + 1) * 100), "amount": 10000.0,
		})
	}
	if _, err := db.InsertRows("daily", TableColumns("daily"), rows); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return db
}

// TestRecentDailyVolumesExcludesBeforeDay：beforeDay=20261205 时必须只返回前 4 根（不含当日）。
func TestRecentDailyVolumesExcludesBeforeDay(t *testing.T) {
	db := openDailyVolumeDB(t)
	got, err := db.RecentDailyVolumes("600000.SH", "20261205", 10)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("应返回 4 根（不含 20261205 当日），实得 %d 根：%v", len(got), got)
	}
	// 升序：100,200,300,400（最老在前）
	want := []float64{100, 200, 300, 400}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 根应为 %.0f，实得 %.0f（顺序必须升序）", i, want[i], got[i])
		}
	}
}

// TestRecentDailyVolumesLimit：n 小于总行数时只取最近 n 根，仍然升序。
func TestRecentDailyVolumesLimit(t *testing.T) {
	db := openDailyVolumeDB(t)
	got, err := db.RecentDailyVolumes("600000.SH", "20261206", 3)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应返回 3 根，实得 %d", len(got))
	}
	if got[0] != 300 || got[2] != 500 {
		t.Fatalf("应取最近 3 根 300/400/500，实得 %v", got)
	}
}

// TestRecentDailyVolumesEmpty：没有行/没有这个代码时返回零长度，不报错。
func TestRecentDailyVolumesEmpty(t *testing.T) {
	db := openDailyVolumeDB(t)
	got, err := db.RecentDailyVolumes("000001.SZ", "20261206", 20)
	if err != nil {
		t.Fatalf("缺行不应报错（那是「没有历史」不是「库坏了」）：%v", err)
	}
	if len(got) != 0 {
		t.Fatalf("未知代码应返回空，实得 %v", got)
	}
}

// TestLatestDailyDateBefore：stale 判据的日期源，上界同样不含 beforeDay。
func TestLatestDailyDateBefore(t *testing.T) {
	db := openDailyVolumeDB(t)
	got, err := db.LatestDailyDateBefore("600000.SH", "20261205")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got != "20261204" {
		t.Fatalf("最新一根应为 20261204（不含 20261205），实得 %q", got)
	}
	got, err = db.LatestDailyDateBefore("000001.SZ", "20261206")
	if err != nil || got != "" {
		t.Fatalf("未知代码应返回空串+nil，实得 %q/%v", got, err)
	}
}
