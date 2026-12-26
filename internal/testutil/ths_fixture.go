// Package testutil 提供跨包测试夹具（仅测试编译/调用；不含生产逻辑）。
package testutil

import (
	"fmt"
	"sort"
	"testing"

	"quant-trading-v2/internal/store"
)

// SeedThsAdjFixture 写入 ths_daily + 标准化事件，并用生产重建链生成因子/meta/data_versions。
// 调用后默认装配路由 primary_source=hithink、ths_factors_ready=true（测试结束恢复出厂默认）。
func SeedThsAdjFixture(t testing.TB, db *store.DB, rows []store.ThsDailyRow, events []store.ThsAdjEvent, version string) {
	t.Helper()
	if version == "" {
		version = "adj-test-001"
	}
	if _, err := db.UpsertThsDailyRows(rows); err != nil {
		t.Fatalf("SeedThsAdjFixture UpsertThsDailyRows: %v", err)
	}
	recs := make([]store.ThsAdjEventRecord, 0, len(events))
	for _, ev := range events {
		recs = append(recs, store.ThsAdjEventRecord{ThsAdjEvent: ev})
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		t.Fatalf("SeedThsAdjFixture ReplaceThsAdjEvents: %v", err)
	}
	codeSet := map[string]bool{}
	for _, r := range rows {
		codeSet[r.TsCode] = true
	}
	codes := make([]string, 0, len(codeSet))
	for c := range codeSet {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	if _, err := db.RebuildThsAdjFactors(store.ThsAdjRebuildOpts{
		Codes: codes, FromStage: false, DataVersion: version,
	}); err != nil {
		t.Fatalf("SeedThsAdjFixture RebuildThsAdjFactors: %v", err)
	}
	store.ConfigureSource("hithink", true)
	t.Cleanup(func() { store.ConfigureSource("", false) })
}

// SeedThsNoEvent 便捷夹具：为每个 (code, dates, closes) 生成无事件全 1.0 因子。
func SeedThsNoEvent(t testing.TB, db *store.DB, code string, dates []string, closes []float64, version string) {
	t.Helper()
	rows := make([]store.ThsDailyRow, 0, len(dates))
	for i, d := range dates {
		c := 10.0
		if i < len(closes) {
			c = closes[i]
		}
		rows = append(rows, store.ThsDailyRow{
			TsCode: code, TradeDate: d,
			Open: c, High: c, Low: c, Close: c, Vol: 1000, Amount: c * 1000,
		})
	}
	SeedThsAdjFixture(t, db, rows, nil, version)
}

// SeedThsFromDaily 把旧夹具写入的 daily 表整体镜像到 ths_daily 并生成 1.0 复权因子与 data_versions。
// 仅用于既有测试夹具迁移：新测试请直接调用 SeedThsAdjFixture。
func SeedThsFromDaily(t testing.TB, db *store.DB, version string) {
	t.Helper()
	rows, err := db.QueryRows(`SELECT ts_code, trade_date, open, high, low, close, vol, amount FROM daily`)
	if err != nil {
		t.Fatalf("SeedThsFromDaily 读 daily: %v", err)
	}
	out := make([]store.ThsDailyRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.ThsDailyRow{
			TsCode:    fmt.Sprint(r["ts_code"]),
			TradeDate: fmt.Sprint(r["trade_date"]),
			Open:      anyToFloat(r["open"]),
			High:      anyToFloat(r["high"]),
			Low:       anyToFloat(r["low"]),
			Close:     anyToFloat(r["close"]),
			Vol:       anyToFloat(r["vol"]),
			Amount:    anyToFloat(r["amount"]),
		})
	}
	SeedThsAdjFixture(t, db, out, nil, version)
}

// anyToFloat 将 map 中的数值字段（float/int/json.Number）宽松转为 float64，其它返回 0。
func anyToFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case []byte:
		var f float64
		fmt.Sscan(string(x), &f)
		return f
	case string:
		var f float64
		fmt.Sscan(x, &f)
		return f
	default:
		return 0
	}
}
