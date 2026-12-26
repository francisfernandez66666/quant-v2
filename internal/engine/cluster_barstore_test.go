// cluster_barstore_test.go —— §T-CLUSTER 日线读面（2026-12-03 §295 前置）的回归锁。
//
// 背景（两个真因，缺一都仍然读不到）：
//  1. 旧实现读 `e.realStore`（live.db），而 live.db 只从 trading.db 迁了 real_* 表，
//     daily 表从建库起就是 0 行 —— 这是 2026-12-02 实录 1,801 条「日线读数整体不可用」的主因；
//  2. 旧实现拿到 6 位裸码后直接查 `daily.ts_code`，而该列存的是带后缀的 `600519.SH`，
//     即使换了库、行都在，也仍然查不到。
//
// 本文件只用两个临时库（一个有行、一个空表）把这两条钉死，不碰网络、不碰生产库。
// English: regression lock for the cluster-gate bar read — the research DB must win over the
// empty ledger DB, and the 6-digit code must be re-suffixed before hitting `daily.ts_code`.
package engine

import (
	"quant-trading-v2/internal/testutil"
	"testing"

	"quant-trading-v2/internal/store"
)

// openClusterTestDB 造一个带 suffix 的日线库：close 从 10 起步逐日 +0.1，给收益序列稳定的形状。
func openClusterTestDB(t *testing.T, name string, withRows bool) *store.DB {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/" + name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if !withRows {
		// 空表也需装配路由，否则 HfqBars 会以 ErrAdjSourceNotReady 报错（与「没有行」语义不同）。
		store.ConfigureSource("hithink", true)
		t.Cleanup(func() { store.ConfigureSource("", false) })
		return db
	}
	dates := dayBarsTestDates()
	rows := make([]map[string]any, 0, len(dates))
	for i, d := range dates {
		px := 10.0 + float64(i)*0.1
		rows = append(rows, map[string]any{
			"ts_code": "600519.SH", "trade_date": d,
			"open": px, "high": px, "low": px, "close": px, "vol": 100.0, "amount": px * 10000,
		})
	}
	if _, err := db.InsertRows("daily", store.TableColumns("daily"), rows); err != nil {
		t.Fatalf("InsertRows daily: %v", err)
	}
	testutil.SeedThsFromDaily(t, db, "adj-engine-cluster-001")
	return db
}

// TestClusterSeriesReadsResearchDB 研究库有行、账本库空表时，序列必须可用。
func TestClusterSeriesReadsResearchDB(t *testing.T) {
	live := openClusterTestDB(t, "live.db", false)
	research := openClusterTestDB(t, "trading.db", true)
	e := &Engine{realStore: live, d1Store: research}

	if got := e.barStore(); got != research {
		t.Fatalf("barStore 必须优先选研究库（trading.db），实际拿到 %p", got)
	}
	ser, has, failed := e.loadClusterSeries("600519")
	if failed {
		t.Fatalf("研究库有行不应判查询失败")
	}
	if !has || len(ser) == 0 {
		t.Fatalf("研究库有 5 行日线，序列不应为空：has=%v len=%d", has, len(ser))
	}
}

// TestClusterSeriesFallsBackToLedgerDB 研究库未接（nil）时回落账本库；账本库空表 ⇒ 样本不足而非查询失败。
func TestClusterSeriesFallsBackToLedgerDB(t *testing.T) {
	live := openClusterTestDB(t, "live.db", false)
	e := &Engine{realStore: live}

	if got := e.barStore(); got != live {
		t.Fatalf("d1Store 为 nil 时必须回落 realStore")
	}
	ser, has, failed := e.loadClusterSeries("600519")
	if failed {
		t.Fatalf("空表属于「没有行」，不能记成查询失败（两者语义不同）")
	}
	if has || len(ser) != 0 {
		t.Fatalf("空表应返回 has=false 且零长度，实际 has=%v len=%d", has, len(ser))
	}
}

// TestClusterSeriesResuffixesCode 裸码必须补回后缀才能命中 daily.ts_code（第二真因）。
func TestClusterSeriesResuffixesCode(t *testing.T) {
	if got := withSuffix("600519"); got != "600519.SH" {
		t.Fatalf("withSuffix(600519) = %q，期望 600519.SH", got)
	}
	research := openClusterTestDB(t, "trading.db", true)
	e := &Engine{d1Store: research}
	// 同时用裸码与带后缀两种入参，结果必须一致（归一在函数内部完成）。
	_, hasBare, _ := e.loadClusterSeries("600519")
	_, hasFull, _ := e.loadClusterSeries("600519.SH")
	if !hasBare || !hasFull {
		t.Fatalf("裸码/带后缀都应命中同一批日线：bare=%v full=%v", hasBare, hasFull)
	}
}
