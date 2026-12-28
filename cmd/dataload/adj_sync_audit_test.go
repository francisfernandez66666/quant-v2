package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/testutil"
)

// dlTestDailyKRow 本地 parquet 行结构（与 hithink daily-k dump schema 对齐）。
type dlTestDailyKRow struct {
	ThsCode    string  `parquet:"thscode"`
	Currency   string  `parquet:"currency"`
	Interval   string  `parquet:"interval"`
	Adjusted   string  `parquet:"adjusted"`
	DateMs     int64   `parquet:"date_ms"`
	OpenPrice  float64 `parquet:"open_price"`
	HighPrice  float64 `parquet:"high_price"`
	LowPrice   float64 `parquet:"low_price"`
	ClosePrice float64 `parquet:"close_price"`
	Volume     float64 `parquet:"volume"`
	Turnover   float64 `parquet:"turnover"`
}

// dlTestAdjRow 本地 parquet 行结构（与 hithink adjustment-factors dump schema 对齐）。
type dlTestAdjRow struct {
	ThsCode          string  `parquet:"thscode"`
	Ticker           string  `parquet:"ticker"`
	ExDateMs         int64   `parquet:"ex_date_ms"`
	DividendPerShare float64 `parquet:"dividend_per_share"`
	PerShareBonus    float64 `parquet:"per_share_bonus"`
	AllotmentRatio   float64 `parquet:"allotment_ratio"`
	AllotmentPrice   float64 `parquet:"allotment_price"`
	Currency         string  `parquet:"currency"`
}

func dlMs(t *testing.T, day string) int64 {
	t.Helper()
	tm, err := time.ParseInLocation("20060102", day, time.FixedZone("CST", 8*3600))
	if err != nil {
		t.Fatalf("parse day %s: %v", day, err)
	}
	return tm.UnixMilli()
}

// writeTestParquet 写出最小 parquet 文件（含浮点列），供 hithink dump 读侧用例复用。
func writeTestParquet[T any](t *testing.T, rows []T) string {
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

func openDataloadTestDBPath(t *testing.T) (*store.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dl.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func openDataloadTestDB(t *testing.T) *store.DB {
	db, _ := openDataloadTestDBPath(t)
	return db
}

// dlRawExec 在独立连接上执行写 SQL（测试篡改/建旧表用）。
func dlRawExec(t *testing.T, path, q string, args ...any) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(q, args...); err != nil {
		t.Fatalf("raw exec %q: %v", q, err)
	}
}

// TestHithinkSyncDailyKFullRejectsNonUnadjustedAndQuarantines §5.1.3：非不复权/坏价标的被隔离并报错，
// 仅 NONE 标的写入 ths_daily_stage。
func TestHithinkSyncDailyKFullRejectsNonUnadjustedAndQuarantines(t *testing.T) {
	db := openDataloadTestDB(t)
	rows := []dlTestDailyKRow{
		{ThsCode: "600519.SH", Adjusted: "NONE", DateMs: dlMs(t, "20260105"), OpenPrice: 10, HighPrice: 11, LowPrice: 9.5, ClosePrice: 10.5, Volume: 10000, Turnover: 105000},
		{ThsCode: "600519.SH", Adjusted: "NONE", DateMs: dlMs(t, "20260106"), OpenPrice: 10.5, HighPrice: 11, LowPrice: 10, ClosePrice: 10.8, Volume: 10000, Turnover: 108000},
		{ThsCode: "000001.SZ", Adjusted: "QFQ", DateMs: dlMs(t, "20260105"), OpenPrice: 5, HighPrice: 6, LowPrice: 4, ClosePrice: 5.5, Volume: 10000, Turnover: 55000},
	}
	dump := writeTestParquet(t, rows)
	rep, err := syncDailyKFull(db, dailyKFullOpts{DumpPath: dump, BatchSize: 10})
	if err == nil || !strings.Contains(err.Error(), "隔离") {
		t.Fatalf("non-unadjusted stock must fail with quarantine, got rep=%+v err=%v", rep, err)
	}
	if rep.NonUnadjusted != 1 || len(rep.QuarantineCodes) != 1 || rep.QuarantineCodes[0] != "000001.SZ" {
		t.Fatalf("quarantine report mismatch: %+v", rep)
	}
	if rep.ByAdjusted["NONE"] != 2 || rep.ByAdjusted["QFQ"] != 1 {
		t.Fatalf("adjusted distribution mismatch: %+v", rep.ByAdjusted)
	}
	// 被隔离标的的全部 stage 行被移除；NONE 标的保留。
	got, err := db.QueryRows(`SELECT ts_code, COUNT(*) AS n FROM ths_daily_stage GROUP BY ts_code`)
	if err != nil {
		t.Fatalf("query stage: %v", err)
	}
	if len(got) != 1 || got[0]["ts_code"] != "600519.SH" {
		t.Fatalf("stage should only keep clean stock, got %+v", got)
	}
}

// TestHithinkSyncDailyKFullPriceSanity 坏价（high<close）标的隔离。
func TestHithinkSyncDailyKFullPriceSanity(t *testing.T) {
	db := openDataloadTestDB(t)
	rows := []dlTestDailyKRow{
		{ThsCode: "600519.SH", Adjusted: "NONE", DateMs: dlMs(t, "20260105"), OpenPrice: 10, HighPrice: 11, LowPrice: 9.5, ClosePrice: 10.5},
		{ThsCode: "600000.SH", Adjusted: "NONE", DateMs: dlMs(t, "20260105"), OpenPrice: 10, HighPrice: 9, LowPrice: 9.5, ClosePrice: 10.5},
	}
	rep, err := syncDailyKFull(db, dailyKFullOpts{DumpPath: writeTestParquet(t, rows), BatchSize: 10})
	if err == nil || rep.PriceAnomalyRows != 1 {
		t.Fatalf("bad price row must be quarantined: rep=%+v err=%v", rep, err)
	}
	if len(rep.QuarantineCodes) != 1 || rep.QuarantineCodes[0] != "600000.SH" {
		t.Fatalf("quarantine code mismatch: %+v", rep.QuarantineCodes)
	}
}

// TestHithinkSyncAdjIncrementalFutureTail 纯未来新增（ex_date > 最近定稿日）+ 新 ths_daily 日期
// 只做尾部追加：version/events_hash 不变，tail_seq+1。
func TestHithinkSyncAdjIncrementalFutureTail(t *testing.T) {
	db := openDataloadTestDB(t)
	testutil.SeedThsAdjFixture(t, db, []store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
	}, nil, "adj-tail-v1")
	if _, err := db.UpsertThsDailyRows([]store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260107", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
	}); err != nil {
		t.Fatalf("append new day: %v", err)
	}
	dump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260108"), DividendPerShare: 1, Currency: "CNY"},
	})
	if err := syncAdjIncremental(db, dump, "sha-tail", 100, ""); err != nil {
		t.Fatalf("syncAdjIncremental tail: %v", err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("ActiveDataVersion: %v", err)
	}
	if dv.Version != "adj-tail-v1" {
		t.Fatalf("pure tail must keep version, got %q", dv.Version)
	}
	if dv.TailSeq != 1 || dv.LastDate != "20260107" || dv.RowCount != 3 {
		t.Fatalf("tail bump fields mismatch: %+v", dv)
	}
	// 新日因子延续 1.0（未来事件未生效）
	frows, qerr := db.QueryRows(`SELECT factor FROM ths_adj_factor WHERE ts_code='000001.SZ' AND trade_date='20260107'`)
	if qerr != nil || len(frows) != 1 {
		t.Fatalf("query factor: %v rows=%d", qerr, len(frows))
	}
	if f, _ := frows[0]["factor"].(float64); f != 1.0 {
		t.Fatalf("new tail day factor should stay 1.0, got %v", frows[0]["factor"])
	}
}

// TestHithinkSyncAdjIncrementalHistoricalRestatement 历史事件新增 ⇒ changed codes 整只重算，生成新版本。
func TestHithinkSyncAdjIncrementalHistoricalRestatement(t *testing.T) {
	db := openDataloadTestDB(t)
	testutil.SeedThsAdjFixture(t, db, []store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 9, High: 9, Low: 9, Close: 9, Vol: 1000, Amount: 9000},
	}, nil, "adj-hist-v1")
	dump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 1, Currency: "CNY"},
	})
	if err := syncAdjIncremental(db, dump, "sha-hist", 100, ""); err != nil {
		t.Fatalf("syncAdjIncremental history: %v", err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("ActiveDataVersion: %v", err)
	}
	if dv.Version == "adj-hist-v1" || dv.EventsHash == "" {
		t.Fatalf("historical restatement must bump version and events_hash: %+v", dv)
	}
	rows, err := db.QueryRows(`SELECT factor FROM ths_adj_factor WHERE ts_code='000001.SZ' AND trade_date='20260106'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("query factor: %v len=%d", err, len(rows))
	}
	if f, _ := rows[0]["factor"].(float64); f <= 1.1 {
		t.Fatalf("historical event must change factor at 20260106, got %v", rows[0]["factor"])
	}
}

// TestHithinkSyncAdjIncrementalPreservesOmittedCodeEvents 上游 dump 整只代码缺事件时
// 保留库内现有事件（不得把历史公司行为删成空，否则复权收益与 pct_chg 交叉校验失败）。
func TestHithinkSyncAdjIncrementalPreservesOmittedCodeEvents(t *testing.T) {
	db := openDataloadTestDB(t)
	testutil.SeedThsAdjFixture(t, db, []store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "600000.SH", TradeDate: "20260105", Open: 20, High: 20, Low: 20, Close: 20, Vol: 1000, Amount: 20000},
		{TsCode: "600000.SH", TradeDate: "20260106", Open: 20, High: 20, Low: 20, Close: 20, Vol: 1000, Amount: 20000},
	}, nil, "adj-omit-v1")
	// 先以正常双代码 dump 同步，事件与生产同源（parseAdjDump 生成的 payload hash）。
	both := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 1, Currency: "CNY"},
		{ThsCode: "600000.SH", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 2, Currency: "CNY"},
	})
	if err := syncAdjIncremental(db, both, "sha-both", 100, ""); err != nil {
		t.Fatalf("syncAdjIncremental both: %v", err)
	}
	dv1, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("ActiveDataVersion: %v", err)
	}
	// 新 dump 只含 000001.SZ（与库内一致），整只漏掉 600000.SH。
	dump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 1, Currency: "CNY"},
	})
	if err := syncAdjIncremental(db, dump, "sha-omit", 100, ""); err != nil {
		t.Fatalf("syncAdjIncremental omit: %v", err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("ActiveDataVersion: %v", err)
	}
	if dv.Version != dv1.Version {
		t.Fatalf("omitted code must not bump version, got %q want %q", dv.Version, dv1.Version)
	}
	evs, err := db.ListThsAdjEvents("ths_adj_events")
	if err != nil {
		t.Fatalf("ListThsAdjEvents: %v", err)
	}
	var kept bool
	for _, e := range evs {
		if e.TsCode == "600000.SH" && e.ExDate == "20260106" {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("omitted code event must be preserved, got events=%+v", evs)
	}
	rows, err := db.QueryRows(`SELECT factor FROM ths_adj_factor WHERE ts_code='600000.SH' AND trade_date='20260106'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("query factor: %v len=%d", err, len(rows))
	}
	if f, _ := rows[0]["factor"].(float64); f <= 1.05 {
		t.Fatalf("preserved event factor must stay adjusted, got %v", rows[0]["factor"])
	}
}

// TestHithinkSyncAdjDoesNotWriteLegacyTable 同步链绝不写旧 adj_factor 表。
func TestHithinkSyncAdjDoesNotWriteLegacyTable(t *testing.T) {
	db, dbPath := openDataloadTestDBPath(t)
	// 模拟旧表存在（带哨兵值），同步后不得被读写/改写。
	dlRawExec(t, dbPath, `DELETE FROM adj_factor`)
	dlRawExec(t, dbPath, `INSERT INTO adj_factor (ts_code, trade_date, adj_factor) VALUES ('000001.SZ','20260105',99)`)
	testutil.SeedThsAdjFixture(t, db, []store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000},
	}, nil, "adj-legacy-v1")
	dump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260108"), DividendPerShare: 1, Currency: "CNY"},
	})
	if err := syncAdjIncremental(db, dump, "sha-legacy", 100, ""); err != nil {
		t.Fatalf("syncAdjIncremental: %v", err)
	}
	rows, err := db.QueryRows(`SELECT adj_factor FROM adj_factor WHERE ts_code='000001.SZ' AND trade_date='20260105'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("query legacy: %v", err)
	}
	if f, _ := rows[0]["adj_factor"].(float64); f != 99 {
		t.Fatalf("legacy adj_factor must not be modified, got %v", rows[0]["adj_factor"])
	}
}

// TestHithinkSyncFullRebuildFromDumps stage 全量重建 → Swap 原子切换。
func TestHithinkSyncFullRebuildFromDumps(t *testing.T) {
	db := openDataloadTestDB(t)
	if err := db.ResetThsDailyStage(); err != nil {
		t.Fatalf("ResetThsDailyStage: %v", err)
	}
	if _, err := db.ReplaceThsDailyStageRows([]store.ThsDailyRow{
		{TsCode: "600519.SH", TradeDate: "20260105", Open: 100, High: 101, Low: 99, Close: 100, Vol: 1000, Amount: 100000},
		{TsCode: "600519.SH", TradeDate: "20260106", Open: 91, High: 92, Low: 90, Close: 91, Vol: 1000, Amount: 91000},
	}); err != nil {
		t.Fatalf("ReplaceThsDailyStageRows: %v", err)
	}
	recs, bad, err := parseAdjDump(writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "600519.SH", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 10, Currency: "CNY"},
	}))
	if err != nil || bad != 0 || len(recs) != 1 {
		t.Fatalf("parseAdjDump: recs=%+v bad=%d err=%v", recs, bad, err)
	}
	if err := db.ResetThsAdjEventsStage(); err != nil {
		t.Fatalf("ResetThsAdjEventsStage: %v", err)
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events_stage", recs); err != nil {
		t.Fatalf("ReplaceThsAdjEvents stage: %v", err)
	}
	rep, err := db.RebuildThsAdjFactors(store.ThsAdjRebuildOpts{FromStage: true, DataVersion: "adj-stage-001"})
	if err != nil {
		t.Fatalf("Rebuild from stage: %v", err)
	}
	if rep.Codes != 1 || rep.FactorRows != 2 {
		t.Fatalf("rebuild report mismatch: %+v", rep)
	}
	if err := db.SwapThsAdjStages("adj-stage-001", `{"kind":"adj-rebuild"}`); err != nil {
		t.Fatalf("SwapThsAdjStages: %v", err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil || dv.Version != "adj-stage-001" || dv.RowCount != 2 {
		t.Fatalf("active version after swap: %+v err=%v", dv, err)
	}
	fr, err := db.QueryRows(`SELECT factor FROM ths_adj_factor WHERE ts_code='600519.SH' AND trade_date='20260106'`)
	if err != nil || len(fr) != 1 {
		t.Fatalf("factor after swap: err=%v rows=%d", err, len(fr))
	}
	if f, _ := fr[0]["factor"].(float64); f <= 1.1 {
		t.Fatalf("factor after swap must reflect event: %v", fr[0]["factor"])
	}
}

// TestHithinkSyncDuplicateEventsMergedAndBadRejected 同 (code,ex_date) 多行合并；非法事件报错。
func TestHithinkSyncDuplicateEventsMergedAndBadRejected(t *testing.T) {
	dump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 0.3},
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: 0.2},
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260107"), PerShareBonus: 0.5},
	})
	recs, bad, err := parseAdjDump(dump)
	if err != nil || bad != 0 || len(recs) != 2 {
		t.Fatalf("parseAdjDump: recs=%+v bad=%d err=%v", recs, bad, err)
	}
	if recs[0].TsCode != "000001.SZ" || recs[0].ExDate != "20260106" || recs[0].Dividend < 0.4999 || recs[0].RawRows != 2 {
		t.Fatalf("merged record mismatch: %+v", recs[0])
	}
	// 负 per_share_bonus 表示历史缩股（上游合法事件），解析层接受；覆盖期内由因子公式拒绝。
	reverseDump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000887.SZ", ExDateMs: dlMs(t, "20070330"), PerShareBonus: -0.67335},
	})
	if rr, rbad, rerr := parseAdjDump(reverseDump); rerr != nil || rbad != 0 || len(rr) != 1 || rr[0].BonusRatio >= 0 {
		t.Fatalf("reverse split event must be accepted: recs=%+v bad=%d err=%v", rr, rbad, rerr)
	}
	badDump := writeTestParquet(t, []dlTestAdjRow{
		{ThsCode: "000001.SZ", ExDateMs: dlMs(t, "20260106"), DividendPerShare: -1},
	})
	if _, bad, err := parseAdjDump(badDump); err == nil || bad != 1 {
		t.Fatalf("bad event must be rejected: bad=%d err=%v", bad, err)
	}
}

// TestRawDumpArchiving 原始 dump 归档到 $DATA_DIR/raw/hithink/<kind>/<date>-<sha>.parquet 且幂等复用。
func TestRawDumpArchiving(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "dump.parquet")
	content := []byte("fake-parquet-bytes")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	sha, err := fileSHA256(src)
	if err != nil {
		t.Fatalf("fileSHA256: %v", err)
	}
	p1, err := archiveRawDump(filepath.Join(dir, "data"), "daily-k", src, "")
	if err != nil {
		t.Fatalf("archiveRawDump: %v", err)
	}
	if !strings.Contains(filepath.ToSlash(p1), "/raw/hithink/daily-k/") || !strings.HasSuffix(p1, "-"+sha+".parquet") {
		t.Fatalf("unexpected archive path: %s", p1)
	}
	got, err := os.ReadFile(p1)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("archived content mismatch: %v", err)
	}
	p2, err := archiveRawDump(filepath.Join(dir, "data"), "daily-k", src, sha)
	if err != nil || p2 != p1 {
		t.Fatalf("same sha should reuse archive path: p1=%s p2=%s err=%v", p1, p2, err)
	}
}

// TestRunDailySeqExcludesLegacyAdj runDaily 序列表不含旧 adj_factor。
func TestRunDailySeqExcludesLegacyAdj(t *testing.T) {
	seq := buildRunDailySeq(nil)
	want := []string{"daily", "daily_basic", "stk_limit"}
	if len(seq) != len(want) {
		t.Fatalf("runDaily seq length=%d want %d", len(seq), len(want))
	}
	for i, s := range seq {
		if s.table != want[i] {
			t.Fatalf("runDaily seq[%d]=%s want %s", i, s.table, want[i])
		}
		if s.table == "adj_factor" {
			t.Fatal("runDaily seq must not include legacy adj_factor")
		}
	}
}

// TestBaostockWritesNoLegacyAdj baostock 分表清单与 adjfactor 专项补齐均已停写旧表。
func TestBaostockWritesNoLegacyAdj(t *testing.T) {
	if err := bsLoadAdjFactor(nil, nil, nil, "", ""); err == nil || !strings.Contains(err.Error(), "旧 adj_factor 已归档") {
		t.Fatalf("bsLoadAdjFactor must fail explicitly, got %v", err)
	}
	src, err := os.ReadFile("baostock.go")
	if err != nil {
		t.Fatalf("read baostock.go: %v", err)
	}
	if strings.Contains(string(src), `InsertRows("adj_factor"`) {
		t.Fatal("baostock.go must not write legacy adj_factor")
	}
}

// TestDeltaExcludesLegacyAdj delta 导出清单不含旧 adj_factor，也不含派生复权表。
func TestDeltaExcludesLegacyAdj(t *testing.T) {
	for _, d := range deltaTables {
		switch d.name {
		case "adj_factor":
			t.Fatal("deltaTables must not export legacy adj_factor")
		case "ths_daily", "ths_adj_factor", "ths_adj_events", "ths_adj_factor_meta":
			t.Fatalf("deltaTables must not export derived adj tables directly: %s", d.name)
		}
	}
}

// seedAuditFixture 构造可审计的干净 fixture（ths_daily+因子+data_versions）。
func seedAuditFixture(t *testing.T, db *store.DB, version string) {
	t.Helper()
	testutil.SeedThsAdjFixture(t, db, []store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10.2, Low: 9.9, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 10, High: 10.4, Low: 10, Close: 10.2, Vol: 1000, Amount: 10200},
	}, nil, version)
}

// TestAdjAuditUnavailableSources 无任何复权数据时审计必须 fail（不得伪造通过）。
func TestAdjAuditUnavailableSources(t *testing.T) {
	db := openDataloadTestDB(t)
	var buf bytes.Buffer
	oc, err := runAdjAudit(db, adjAuditOptions{Scope: "full", From: "20260101", To: "20260131", Record: true, JSON: true}, &buf)
	if err != nil {
		t.Fatalf("runAdjAudit: %v", err)
	}
	if oc.Report.Verdict == "ok" {
		t.Fatalf("empty DB audit must not pass: %+v", oc.Report)
	}
	if oc.RunID == "" {
		t.Fatal("record run should return run_id")
	}
}

// TestAdjAuditSkipsNonTradingDay 休市日无新数据时记录 skipped_non_trading_day 且 verdict=ok。
func TestAdjAuditSkipsNonTradingDay(t *testing.T) {
	db := openDataloadTestDB(t)
	if _, err := db.InsertRows("trade_cal", store.TableColumns("trade_cal"), []map[string]any{
		{"cal_date": "20261226", "is_open": 0},
	}); err != nil {
		t.Fatalf("seed trade_cal: %v", err)
	}
	var buf bytes.Buffer
	oc, err := runAdjAudit(db, adjAuditOptions{Scope: "incremental", Now: "20261226", Record: true, JSON: true}, &buf)
	if err != nil {
		t.Fatalf("runAdjAudit skip: %v", err)
	}
	if !oc.Skipped || !oc.Report.SkippedNonTradingDay || oc.Report.Verdict != "ok" {
		t.Fatalf("expected non-trading skip: %+v", oc)
	}
	rows, err := db.QueryRows(`SELECT detail_json FROM ths_adj_audit_runs WHERE run_id=?`, oc.RunID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("query audit run: %v rows=%d", err, len(rows))
	}
	if !strings.Contains(rows[0]["detail_json"].(string), "skipped_non_trading_day") {
		t.Fatalf("detail_json missing skipped marker: %v", rows[0]["detail_json"])
	}
}

// TestAdjAuditFullFailureNonZero 审计失败时命令入口返回非零错误。
func TestAdjAuditFullFailureNonZero(t *testing.T) {
	db, dbPath := openDataloadTestDBPath(t)
	seedAuditFixture(t, db, "adj-cli-fail")
	// 篡改因子制造内部不一致
	dlRawExec(t, dbPath, `UPDATE ths_adj_factor SET factor=2.5 WHERE ts_code='000001.SZ' AND trade_date='20260106'`)
	err := cmdAdjAudit(db, []string{"--scope", "full", "--from", "20260101", "--to", "20260131", "--json"})
	if err == nil {
		t.Fatal("failed full audit must return non-zero error")
	}
}

// TestAdjAuditJSONOutput --json 输出可解析 JSON 且字段完整。
func TestAdjAuditJSONOutput(t *testing.T) {
	db := openDataloadTestDB(t)
	seedAuditFixture(t, db, "adj-cli-json")
	var buf bytes.Buffer
	oc, err := runAdjAudit(db, adjAuditOptions{
		Scope: "full", From: "20260101", To: "20260131", Record: true, JSON: true, Now: "20260106",
	}, &buf)
	if err != nil {
		t.Fatalf("runAdjAudit: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, buf.String())
	}
	if m["verdict"] != "ok" || m["data_version"] != "adj-cli-json" || m["run_id"] == "" || m["checked_rows"].(float64) != 2 {
		t.Fatalf("json output mismatch: %+v (outcome=%+v)", m, oc)
	}
}

// TestAdjAuditFromStageRecordsSource --from-stage 读取 stage 表并记录 source='stage'。
func TestAdjAuditFromStageRecordsSource(t *testing.T) {
	db := openDataloadTestDB(t)
	if err := db.ResetThsDailyStage(); err != nil {
		t.Fatalf("ResetThsDailyStage: %v", err)
	}
	if _, err := db.ReplaceThsDailyStageRows([]store.ThsDailyRow{
		{TsCode: "000001.SZ", TradeDate: "20260105", Open: 10, High: 10.2, Low: 9.9, Close: 10, Vol: 1000, Amount: 10000},
		{TsCode: "000001.SZ", TradeDate: "20260106", Open: 10, High: 10.4, Low: 10, Close: 10.2, Vol: 1000, Amount: 10200},
	}); err != nil {
		t.Fatalf("ReplaceThsDailyStageRows: %v", err)
	}
	if err := db.ResetThsAdjEventsStage(); err != nil {
		t.Fatalf("ResetThsAdjEventsStage: %v", err)
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events_stage", nil); err != nil {
		t.Fatalf("ReplaceThsAdjEvents stage: %v", err)
	}
	if _, err := db.RebuildThsAdjFactors(store.ThsAdjRebuildOpts{FromStage: true, DataVersion: "adj-stage-audit"}); err != nil {
		t.Fatalf("Rebuild stage: %v", err)
	}
	var buf bytes.Buffer
	oc, err := runAdjAudit(db, adjAuditOptions{
		Scope: "full", From: "20260101", To: "20260131", FromStage: true, Record: true, JSON: true,
	}, &buf)
	if err != nil {
		t.Fatalf("runAdjAudit stage: %v", err)
	}
	if oc.Report.Verdict != "ok" || oc.Report.DataVersion != "adj-stage-audit" || !oc.Report.FromStage {
		t.Fatalf("stage audit mismatch: %+v", oc.Report)
	}
	rows, err := db.QueryRows(`SELECT source, scope FROM ths_adj_audit_runs WHERE run_id=?`, oc.RunID)
	if err != nil || len(rows) != 1 || rows[0]["source"] != "stage" {
		t.Fatalf("audit run source must be stage: rows=%+v err=%v", rows, err)
	}
}

var _ = errors.Is
