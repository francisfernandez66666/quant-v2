package store

import (
	"sort"
	"testing"
)

// seedStoreThs 在 store 包内测试造 ths_daily+事件并重建因子/meta/data_versions。
func seedStoreThs(t *testing.T, db *DB, rows []ThsDailyRow, events []ThsAdjEvent, version string) {
	t.Helper()
	if version == "" {
		version = "adj-store-test-001"
	}
	if _, err := db.UpsertThsDailyRows(rows); err != nil {
		t.Fatalf("UpsertThsDailyRows: %v", err)
	}
	recs := make([]ThsAdjEventRecord, 0, len(events))
	for _, ev := range events {
		recs = append(recs, ThsAdjEventRecord{ThsAdjEvent: ev})
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		t.Fatalf("ReplaceThsAdjEvents: %v", err)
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
	if _, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{Codes: codes, FromStage: false, DataVersion: version}); err != nil {
		t.Fatalf("RebuildThsAdjFactors: %v", err)
	}
	ConfigureSource("hithink", true)
	t.Cleanup(func() { ConfigureSource("", false) })
}
