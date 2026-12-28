package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// adjTestRows 构造 3 个交易日的 ths_daily 测试行。
func adjTestRows(code string, dates []string, closes []float64) []ThsDailyRow {
	out := make([]ThsDailyRow, 0, len(dates))
	for i, d := range dates {
		c := closes[i]
		out = append(out, ThsDailyRow{
			TsCode: code, TradeDate: d,
			Open: c, High: c, Low: c, Close: c, Vol: 1000, Amount: c * 1000,
		})
	}
	return out
}

// TestRebuildThsAdjFactorsNoEventStock 无事件标的必须全 1.0 物化（不得跳过）。
func TestRebuildThsAdjFactorsNoEventStock(t *testing.T) {
	db := openTestDB(t)
	rows := adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.5})
	if _, err := db.UpsertThsDailyRows(rows); err != nil {
		t.Fatalf("UpsertThsDailyRows: %v", err)
	}
	rep, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{
		Codes: []string{"000001.SZ"}, DataVersion: "adj-noevt-001",
	})
	if err != nil {
		t.Fatalf("RebuildThsAdjFactors: %v", err)
	}
	if rep.Codes != 1 || rep.FactorRows != 2 {
		t.Fatalf("no-event stock must be materialized: %+v", rep)
	}
	var factors []float64
	rs, err := db.QueryRows(`SELECT factor FROM ths_adj_factor WHERE ts_code=? ORDER BY trade_date`, "000001.SZ")
	if err != nil {
		t.Fatalf("query factors: %v", err)
	}
	for _, r := range rs {
		factors = append(factors, toFloat(r["factor"]))
	}
	if len(factors) != 2 || factors[0] != 1 || factors[1] != 1 {
		t.Fatalf("no-event factors must all be 1.0, got %v", factors)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil || dv.Version != "adj-noevt-001" {
		t.Fatalf("data version not updated: %+v err=%v", dv, err)
	}
}

// TestRebuildThsAdjFactorsLocalRecomputePreservesOtherCodes 局部重算只替换指定 code，其他标的逐值保留。
func TestRebuildThsAdjFactorsLocalRecomputePreservesOtherCodes(t *testing.T) {
	db := openTestDB(t)
	rows := append(
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		adjTestRows("600000.SH", []string{"20260105", "20260106"}, []float64{20, 20.4})...)
	if _, err := db.UpsertThsDailyRows(rows); err != nil {
		t.Fatalf("UpsertThsDailyRows: %v", err)
	}
	ev := []ThsAdjEvent{
		{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 0.5},
		{TsCode: "600000.SH", ExDate: "20260106", Dividend: 1.0},
	}
	recs := []ThsAdjEventRecord{{ThsAdjEvent: ev[0]}, {ThsAdjEvent: ev[1]}}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		t.Fatalf("ReplaceThsAdjEvents: %v", err)
	}
	if _, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{Codes: []string{"000001.SZ", "600000.SH"}, DataVersion: "adj-v1"}); err != nil {
		t.Fatalf("initial rebuild: %v", err)
	}
	var before600 float64
	if err := db.db.QueryRow(`SELECT factor FROM ths_adj_factor WHERE ts_code='600000.SH' AND trade_date='20260106'`).Scan(&before600); err != nil {
		t.Fatalf("read 600000 factor: %v", err)
	}
	// 修改 000001.SZ 事件后局部重算，只传 000001.SZ。
	recs[0].ThsAdjEvent.Dividend = 1.0
	recs[0].PayloadHash = ""
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		t.Fatalf("ReplaceThsAdjEvents update: %v", err)
	}
	rep, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{Codes: []string{"000001.SZ"}, DataVersion: "adj-v2"})
	if err != nil {
		t.Fatalf("local rebuild: %v", err)
	}
	if rep.Codes != 1 || rep.FactorRows != 2 {
		t.Fatalf("local rebuild scope mismatch: %+v", rep)
	}
	var after600 float64
	if err := db.db.QueryRow(`SELECT factor FROM ths_adj_factor WHERE ts_code='600000.SH' AND trade_date='20260106'`).Scan(&after600); err != nil {
		t.Fatalf("read 600000 factor after: %v", err)
	}
	if after600 != before600 {
		t.Fatalf("local rebuild must preserve other code factor: before=%v after=%v", before600, after600)
	}
	var f1 float64
	if err := db.db.QueryRow(`SELECT factor FROM ths_adj_factor WHERE ts_code='000001.SZ' AND trade_date='20260106'`).Scan(&f1); err != nil {
		t.Fatalf("read 000001 factor: %v", err)
	}
	if f1 <= 1.1 {
		t.Fatalf("changed event should raise factor > 1.1, got %v", f1)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil || dv.Version != "adj-v2" || dv.EventsHash == "" {
		t.Fatalf("data version after local rebuild: %+v err=%v", dv, err)
	}
	// 未变更标的的 meta 版本也必须随局部重建对齐到 active 版本（否则读侧 version_mismatch）。
	var stale int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_factor_meta WHERE data_version != 'adj-v2'`).Scan(&stale); err != nil {
		t.Fatalf("count stale meta versions: %v", err)
	}
	if stale != 0 {
		t.Fatalf("local rebuild must align all meta data_version, stale=%d", stale)
	}
	if mm, err := db.AdjMetaMismatchCount(); err != nil || mm != 0 {
		t.Fatalf("AdjMetaMismatchCount after local rebuild: n=%d err=%v", mm, err)
	}
}

// TestRebuildThsAdjFactorsIdempotent 同 dump 重复重建 row_count/events_hash 稳定。
func TestRebuildThsAdjFactorsIdempotent(t *testing.T) {
	db := openTestDB(t)
	rows := adjTestRows("600519.SH", []string{"20260105", "20260106", "20260107"}, []float64{100, 91, 92})
	if _, err := db.UpsertThsDailyRows(rows); err != nil {
		t.Fatalf("UpsertThsDailyRows: %v", err)
	}
	recs := []ThsAdjEventRecord{{ThsAdjEvent: ThsAdjEvent{TsCode: "600519.SH", ExDate: "20260106", Dividend: 10}}}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events", recs); err != nil {
		t.Fatalf("ReplaceThsAdjEvents: %v", err)
	}
	r1, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{Codes: []string{"600519.SH"}, DataVersion: "adj-idem-1"})
	if err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	dv1, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("version 1: %v", err)
	}
	r2, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{Codes: []string{"600519.SH"}, DataVersion: "adj-idem-1"})
	if err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	dv2, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("version 2: %v", err)
	}
	if r1.FactorRows != r2.FactorRows || dv1.EventsHash != dv2.EventsHash || dv1.RowCount != dv2.RowCount {
		t.Fatalf("rebuild not idempotent: r1=%+v r2=%+v dv1=%+v dv2=%+v", r1, r2, dv1, dv2)
	}
}

// TestSwapThsAdjStagesAtomicAndDataVersions stage 四表 + data_versions 单事务切换。
func TestSwapThsAdjStagesAtomicAndDataVersions(t *testing.T) {
	db := openTestDB(t)
	if err := db.ResetThsDailyStage(); err != nil {
		t.Fatalf("ResetThsDailyStage: %v", err)
	}
	rows := append(
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 9}),
		adjTestRows("600000.SH", []string{"20260105", "20260106"}, []float64{20, 20})...)

	// 先放一份旧正式数据，验证 swap 后整体被替换。
	if _, err := db.ReplaceThsDailyStageRows(rows[:2]); err != nil {
		t.Fatalf("ReplaceThsDailyStageRows old: %v", err)
	}
	_ = db.ResetThsAdjEventsStage()
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events_stage", nil); err != nil {
		t.Fatalf("Replace old events: %v", err)
	}
	if _, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{FromStage: true, DataVersion: "adj-swap-001"}); err != nil {
		t.Fatalf("old stage rebuild: %v", err)
	}
	if err := db.SwapThsAdjStages("adj-swap-001", `{"phase":"old"}`); err != nil {
		t.Fatalf("old swap: %v", err)
	}

	// 新 stage 数据：两只标的 + 事件。
	if err := db.ResetThsDailyStage(); err != nil {
		t.Fatalf("ResetThsDailyStage 2: %v", err)
	}
	if _, err := db.ReplaceThsDailyStageRows(rows); err != nil {
		t.Fatalf("ReplaceThsDailyStageRows new: %v", err)
	}
	if _, err := db.ReplaceThsAdjEvents("ths_adj_events_stage", []ThsAdjEventRecord{{
		ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1},
	}}); err != nil {
		t.Fatalf("Replace new events: %v", err)
	}
	if _, err := db.RebuildThsAdjFactors(ThsAdjRebuildOpts{FromStage: true, DataVersion: "adj-swap-002"}); err != nil {
		t.Fatalf("new stage rebuild: %v", err)
	}
	if err := db.SwapThsAdjStages("adj-swap-002", `{"phase":"new"}`); err != nil {
		t.Fatalf("new swap: %v", err)
	}
	var nDaily, nFactor int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_daily`).Scan(&nDaily); err != nil {
		t.Fatalf("count ths_daily: %v", err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_factor`).Scan(&nFactor); err != nil {
		t.Fatalf("count ths_adj_factor: %v", err)
	}
	if nDaily != 4 || nFactor != 4 {
		t.Fatalf("swap counts mismatch: daily=%d factor=%d", nDaily, nFactor)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil || dv.Version != "adj-swap-002" || dv.EventsHash == "" || dv.RowCount != 4 {
		t.Fatalf("active version after swap: %+v err=%v", dv, err)
	}
	ddv, err := db.ActiveDataVersion("ths_daily")
	if err != nil || ddv.Version != "adj-swap-002" || ddv.RowCount != 4 {
		t.Fatalf("ths_daily version after swap: %+v err=%v", ddv, err)
	}
	// 多 code 的 meta 也必须同事务切换。
	var metaCodes int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_factor_meta`).Scan(&metaCodes); err != nil || metaCodes != 2 {
		t.Fatalf("meta codes after swap: %d err=%v", metaCodes, err)
	}
}

// TestThsAdjEventsDiffFutureVsHistory 纯未来新增进 TailCodes，历史新增/修改/删除进 ChangedCodes。
func TestThsAdjEventsDiffFutureVsHistory(t *testing.T) {
	existing := []ThsAdjEventRecord{
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}},
	}
	finalized := map[string]string{"000001.SZ": "20260106"}
	incoming := []ThsAdjEventRecord{
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}},
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260601", Dividend: 2}},
	}
	res, err := DiffThsAdjEvents(existing, incoming, finalized)
	if err != nil {
		t.Fatalf("DiffThsAdjEvents: %v", err)
	}
	if len(res.ChangedCodes) != 0 || len(res.TailCodes) != 1 || res.TailCodes[0] != "000001.SZ" {
		t.Fatalf("future-only event should be tail: %+v", res)
	}
	if res.Reasons["000001.SZ"] != "added_future" {
		t.Fatalf("reason mismatch: %+v", res.Reasons)
	}
	// 同一批事件作为历史新增（ex_date <= 定稿边界）⇒ changed。
	res2, err := DiffThsAdjEvents(existing, incoming, map[string]string{"000001.SZ": "20260602"})
	if err != nil {
		t.Fatalf("DiffThsAdjEvents hist: %v", err)
	}
	if len(res2.ChangedCodes) != 1 || len(res2.TailCodes) != 0 || res2.Reasons["000001.SZ"] != "added_history" {
		t.Fatalf("history-added event should be changed: %+v", res2)
	}
	// 未知定稿边界按历史保守处理。
	res3, err := DiffThsAdjEvents(existing, incoming, nil)
	if err != nil || len(res3.ChangedCodes) != 1 {
		t.Fatalf("unknown boundary should conservatively be changed: %+v err=%v", res3, err)
	}
}

// TestThsAdjEventsDiffModifiedRemoved 修改/删除事件判定 + 幂等。
func TestThsAdjEventsDiffModifiedRemoved(t *testing.T) {
	existing := []ThsAdjEventRecord{
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}},
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260107", Dividend: 0.5}},
	}
	finalized := map[string]string{"000001.SZ": "20260110"}
	same, err := DiffThsAdjEvents(existing, existing, finalized)
	if err != nil || len(same.ChangedCodes) != 0 || len(same.TailCodes) != 0 {
		t.Fatalf("identical events should produce empty diff: %+v err=%v", same, err)
	}
	// 修改 20260106 的分红
	mod := []ThsAdjEventRecord{
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1.2}},
		{ThsAdjEvent: ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260107", Dividend: 0.5}},
	}
	res, err := DiffThsAdjEvents(existing, mod, finalized)
	if err != nil || len(res.ChangedCodes) != 1 || res.Reasons["000001.SZ"] != "modified" {
		t.Fatalf("modified event diff: %+v err=%v", res, err)
	}
	// 删除 20260107
	rem := []ThsAdjEventRecord{existing[0]}
	res2, err := DiffThsAdjEvents(existing, rem, finalized)
	if err != nil || len(res2.ChangedCodes) != 1 || res2.Reasons["000001.SZ"] != "removed" {
		t.Fatalf("removed event diff: %+v err=%v", res2, err)
	}
}

// TestAuditThsAdjFactorCleanAndVersionMismatch 正式表干净审计通过；版本错配导致 BadCodes 非 0。
func TestAuditThsAdjFactorCleanAndVersionMismatch(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-audit-001")
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("AuditThsAdjFactor: %v", err)
	}
	if rep.Verdict != "ok" || rep.BadRows != 0 || rep.MissingRows != 0 || rep.BadCodes != 0 || rep.DataVersion != "adj-audit-001" {
		t.Fatalf("clean audit mismatch: %+v", rep)
	}
	if rep.CheckedRows != 2 || rep.InternalVerifiedRows != 2 {
		t.Fatalf("checked/verified mismatch: %+v", rep)
	}
	// 篡改 meta 版本 ⇒ BadCodes
	if _, err := db.db.Exec(`UPDATE ths_adj_factor_meta SET data_version='wrong-version' WHERE ts_code='000001.SZ'`); err != nil {
		t.Fatalf("tamper meta: %v", err)
	}
	rep2, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("AuditThsAdjFactor mismatch: %v", err)
	}
	if rep2.BadCodes == 0 || rep2.Verdict != "fail" {
		t.Fatalf("version mismatch must fail audit: %+v", rep2)
	}
}

// TestAuditThsAdjFactorCrossSourceVerification 跨源 daily.pct_chg 对照：匹配通过、偏差失败、降级行 unverified。
func TestAuditThsAdjFactorCrossSourceVerified(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-audit-cross")
	dailyCols := []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "pct_chg", "vol", "amount", "source"}
	if _, err := db.InsertRows("daily", dailyCols, []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20260105", "open": 10, "high": 10, "low": 10, "close": 10, "pre_close": 9.9, "pct_chg": 1.0, "vol": 100, "amount": 1000, "source": "tushare"},
		{"ts_code": "000001.SZ", "trade_date": "20260106", "open": 10, "high": 10.2, "low": 10, "close": 10.2, "pre_close": 10, "pct_chg": 2.0, "vol": 100, "amount": 1000, "source": "tushare"},
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	rep, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit cross clean: %v", err)
	}
	if rep.CrossCheckedRows != 1 || rep.BadRows != 0 || rep.Verdict != "ok" || rep.MaxDevPP > 0.01 {
		t.Fatalf("matching cross-source should pass: %+v", rep)
	}
	// 篡改 pct_chg 造成跨源偏差
	if _, err := db.db.Exec(`UPDATE daily SET pct_chg=9.0 WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
		t.Fatalf("tamper pct_chg: %v", err)
	}
	rep2, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit cross mismatch: %v", err)
	}
	if rep2.BadRows == 0 || rep2.Verdict != "fail" {
		t.Fatalf("cross-source mismatch must fail: %+v", rep2)
	}
	// 降级来源行 => unverified => warn
	if _, err := db.db.Exec(`UPDATE daily SET pct_chg=2.0, source='sina_degraded' WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
		t.Fatalf("mark degraded: %v", err)
	}
	rep3, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit unverified: %v", err)
	}
	if rep3.UnverifiedRows != 1 || rep3.Verdict != "warn" {
		t.Fatalf("degraded source rows must be unverified/warn: %+v", rep3)
	}
}

// TestAuditThsAdjFactorInternalVerification 内部事件不变量破坏（因子与事件不一致）必须报 bad。
func TestAuditThsAdjFactorInternalVerification(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 9}),
		[]ThsAdjEvent{{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}},
		"adj-audit-internal")
	if _, err := db.db.Exec(`UPDATE ths_adj_factor SET factor=1.0 WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
		t.Fatalf("tamper factor: %v", err)
	}
	rep, err := db.AuditThsAdjFactor([]string{"000001.SZ"}, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit internal: %v", err)
	}
	if rep.BadRows == 0 || rep.Verdict != "fail" {
		t.Fatalf("internal inconsistency must fail: %+v", rep)
	}
}

// TestInsertRowsRejectsLegacyAndManaged 通用写入面拒绝旧表与托管表。
func TestInsertRowsRejectsLegacyAndManaged(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.InsertRows("adj_factor", []string{"ts_code", "trade_date", "adj_factor"}, []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20260105", "adj_factor": 1.0},
	}); err == nil || !containsStr(err.Error(), "retired") {
		t.Fatalf("legacy adj_factor write must be rejected as retired, got %v", err)
	}
	for _, tbl := range []string{"ths_adj_factor", "ths_adj_factor_meta", "ths_adj_events"} {
		if _, err := db.InsertRows(tbl, []string{"ts_code"}, []map[string]any{{"ts_code": "000001.SZ"}}); err == nil || !containsStr(err.Error(), "managed adjustment table") {
			t.Fatalf("%s generic write must be rejected, got %v", tbl, err)
		}
	}
}

// TestTableColumnsNoLegacyAdj TableColumns 不再暴露旧 adj_factor 写口。
func TestTableColumnsNoLegacyAdj(t *testing.T) {
	if cols := TableColumns("adj_factor"); len(cols) != 0 {
		t.Fatalf("TableColumns(adj_factor) should be empty, got %v", cols)
	}
}

// TestRecordAuditRunShadowFields 记录审计（含影子字段/source/run_id 回写）。
func TestRecordAuditRunShadowFields(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-record-001")
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	rep.ShadowProvider = "daily_pre_close_calendar"
	rep.ShadowStatus = "ok"
	rep.ShadowCheckedRows = 3
	rep.ShadowMaxDevPP = 0.12
	id, err := db.RecordAuditRun(rep, "full")
	if err != nil || id == "" {
		t.Fatalf("RecordAuditRun: id=%q err=%v", id, err)
	}
	gotID, err := db.LatestFormalFullAuditRunID("adj-record-001")
	if err != nil || gotID != id {
		t.Fatalf("LatestFormalFullAuditRunID: got=%q want=%q err=%v", gotID, id, err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil || !containsStr(dv.DetailJSON, id) {
		t.Fatalf("data_versions.detail_json should carry audit_run_id: %+v err=%v", dv, err)
	}
	byScope, err := db.LatestAdjAuditByScope()
	if err != nil {
		t.Fatalf("LatestAdjAuditByScope: %v", err)
	}
	v, ok := byScope["full"]
	if !ok || v.RunID != id || v.ShadowStatus != "ok" || v.ShadowCheckedRows != 3 || v.ShadowMaxDevPP != 0.12 {
		t.Fatalf("latest audit view mismatch: %+v ok=%v", v, ok)
	}
	// stage 记录不计入正式视图。
	stageRep := rep
	stageRep.FromStage = true
	if _, err := db.RecordAuditRun(stageRep, "full"); err != nil {
		t.Fatalf("RecordAuditRun stage: %v", err)
	}
	byScope2, err := db.LatestAdjAuditByScope()
	if err != nil {
		t.Fatalf("LatestAdjAuditByScope 2: %v", err)
	}
	if byScope2["full"].RunID != id {
		t.Fatalf("stage run must not override formal latest view: %+v", byScope2["full"])
	}
}

// TestBumpAdjTailKeepsVersion 纯尾部追加只推进 tail_seq/last_date/row_count，不改 version/events_hash。
func TestBumpAdjTailKeepsVersion(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-tail-001")
	before, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("version before: %v", err)
	}
	if err := db.BumpAdjTail("ths_adj_factor", "20260107", before.RowCount+3); err != nil {
		t.Fatalf("BumpAdjTail: %v", err)
	}
	after, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("version after: %v", err)
	}
	if after.Version != before.Version || after.EventsHash != before.EventsHash {
		t.Fatalf("tail bump must not change version/events_hash: before=%+v after=%+v", before, after)
	}
	if after.TailSeq != before.TailSeq+1 || after.LastDate != "20260107" || after.RowCount != before.RowCount+3 {
		t.Fatalf("tail bump fields mismatch: before=%+v after=%+v", before, after)
	}
	if err := db.BumpAdjTail("missing_scope", "20260107", 1); !errors.Is(err, ErrDataVersionMissing) {
		t.Fatalf("BumpAdjTail unknown scope must return ErrDataVersionMissing, got %v", err)
	}
}

// TestAuditShadowPreCloseExDate daily.pre_close 隐含除权日但事件/因子未反映 ⇒ mismatch。
func TestAuditShadowPreCloseExDate(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-shadow-ex")
	dailyCols := []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "pct_chg", "vol", "amount", "source"}
	if _, err := db.InsertRows("daily", dailyCols, []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20260105", "open": 10, "high": 10, "low": 10, "close": 10, "pre_close": 10, "pct_chg": 0.0, "vol": 100, "amount": 1000, "source": "tushare"},
		{"ts_code": "000001.SZ", "trade_date": "20260106", "open": 9, "high": 9.2, "low": 9, "close": 9.2, "pre_close": 9.0, "pct_chg": 2.2, "vol": 100, "amount": 900, "source": "tushare"},
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	rep, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := db.AuditShadow(&rep, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("AuditShadow: %v", err)
	}
	if rep.ShadowStatus != "mismatch" || rep.ShadowExDateMismatches == 0 || rep.Verdict != "warn" {
		t.Fatalf("pre_close ex-date mismatch expected: %+v", rep)
	}
	if len(rep.ShadowSamples) == 0 || rep.ShadowSamples[0].Kind != "ex_date" {
		t.Fatalf("missing ex_date shadow sample: %+v", rep.ShadowSamples)
	}
}

// TestAuditShadowCalendarCoverage trade_cal 开市日未覆盖 ⇒ 日历 mismatch。
func TestAuditShadowCalendarCoverage(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-shadow-cal")
	if _, err := db.InsertRows("trade_cal", TableColumns("trade_cal"), []map[string]any{
		{"cal_date": "20260105", "is_open": 1},
		{"cal_date": "20260106", "is_open": 1},
		{"cal_date": "20260107", "is_open": 1},
	}); err != nil {
		t.Fatalf("seed trade_cal: %v", err)
	}
	rep, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := db.AuditShadow(&rep, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("AuditShadow: %v", err)
	}
	if rep.ShadowStatus != "mismatch" || rep.ShadowExDateMismatches == 0 {
		t.Fatalf("calendar coverage mismatch expected: %+v", rep)
	}
	found := false
	for _, s := range rep.ShadowSamples {
		if s.Kind == "calendar" && s.Date == "20260107" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing calendar sample for 20260107: %+v", rep.ShadowSamples)
	}
}

// TestAuditShadowProviderUnavailable tushare 影子源未配置 ⇒ 显式 unavailable（verdict 不变 ok）。
func TestAuditShadowProviderUnavailable(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-shadow-unavail")
	oldLoader := ShadowFactorLoader
	ShadowFactorLoader = nil
	t.Cleanup(func() { ShadowFactorLoader = oldLoader })
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := db.AuditShadow(&rep, nil, "", "", ShadowOptions{Provider: "tushare_adj_factor_shadow", Strict: true}); err != nil {
		t.Fatalf("AuditShadow: %v", err)
	}
	if rep.ShadowStatus != "unavailable" || rep.ShadowProvider != "tushare_adj_factor_shadow" || rep.Verdict != "ok" {
		t.Fatalf("unavailable shadow must not fail verdict: %+v", rep)
	}
	if len(rep.ShadowSamples) == 0 || rep.ShadowSamples[0].Kind != "provider" {
		t.Fatalf("missing provider unavailable sample: %+v", rep.ShadowSamples)
	}
}

// TestAuditThsAdjFactorCoverageMissingOrphan 覆盖集合 SQL：缺因子行/孤立因子行/非正因子
// 必须计入 MissingRows/BadRows 且 Verdict=fail，样本含对应原因。
func TestAuditThsAdjFactorCoverageMissingOrphan(t *testing.T) {
	hasReason := func(samples []ThsAdjIssue, want string) bool {
		for _, s := range samples {
			if s.Reason == want {
				return true
			}
		}
		return false
	}

	// 缺因子行：daily 有行而 ths_adj_factor 缺对应日 → MissingRows=1 且 fail。
	t.Run("missing_factor", func(t *testing.T) {
		db := openTestDB(t)
		seedStoreThs(t, db,
			adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
			nil, "adj-cover-missing")
		if _, err := db.db.Exec(`DELETE FROM ths_adj_factor WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
			t.Fatalf("delete factor row: %v", err)
		}
		rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
		if err != nil {
			t.Fatalf("audit: %v", err)
		}
		if rep.MissingRows != 1 || rep.Verdict != "fail" {
			t.Fatalf("missing factor row must fail: %+v", rep)
		}
		if !hasReason(rep.Samples, "missing_factor") {
			t.Fatalf("缺 missing_factor 样本: %+v", rep.Samples)
		}
	})

	// 孤立因子行：ths_adj_factor 有行而 ths_daily 无对应日 → BadRows 且 fail。
	t.Run("orphan_factor", func(t *testing.T) {
		db := openTestDB(t)
		seedStoreThs(t, db,
			adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
			nil, "adj-cover-orphan")
		if _, err := db.db.Exec(`INSERT INTO ths_adj_factor(ts_code, trade_date, factor) VALUES('000002.SZ','20260105',1.0)`); err != nil {
			t.Fatalf("insert orphan factor: %v", err)
		}
		rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
		if err != nil {
			t.Fatalf("audit: %v", err)
		}
		if rep.BadRows == 0 || rep.Verdict != "fail" {
			t.Fatalf("orphan factor row must fail: %+v", rep)
		}
		if !hasReason(rep.Samples, "orphan_factor") {
			t.Fatalf("缺 orphan_factor 样本: %+v", rep.Samples)
		}
	})

	// 非正因子：factor=0 篡改 → BadRows 且 fail。
	t.Run("nonpositive_factor", func(t *testing.T) {
		db := openTestDB(t)
		seedStoreThs(t, db,
			adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
			nil, "adj-cover-nonpos")
		if _, err := db.db.Exec(`UPDATE ths_adj_factor SET factor=0 WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
			t.Fatalf("tamper factor: %v", err)
		}
		rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
		if err != nil {
			t.Fatalf("audit: %v", err)
		}
		if rep.BadRows == 0 || rep.Verdict != "fail" {
			t.Fatalf("nonpositive factor must fail: %+v", rep)
		}
		if !hasReason(rep.Samples, "nonpositive_factor") {
			t.Fatalf("缺 nonpositive_factor 样本: %+v", rep.Samples)
		}
	})
}

// TestAuditShadowMismatchWarnVsStrict 影子 mismatch 默认 warn；--shadow-strict 升 fail。
func TestAuditShadowMismatchWarnVsStrict(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-shadow-mm")
	dailyCols := []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "pct_chg", "vol", "amount", "source"}
	if _, err := db.InsertRows("daily", dailyCols, []map[string]any{
		{"ts_code": "000001.SZ", "trade_date": "20260105", "open": 10, "high": 10, "low": 10, "close": 10, "pre_close": 10, "pct_chg": 0.0, "vol": 100, "amount": 1000, "source": "tushare"},
		{"ts_code": "000001.SZ", "trade_date": "20260106", "open": 9, "high": 9.2, "low": 9, "close": 9.2, "pre_close": 9.0, "pct_chg": 2.2, "vol": 100, "amount": 900, "source": "tushare"},
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	base, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if base.Verdict != "ok" {
		t.Fatalf("前置主审计应 ok: %+v", base)
	}
	// 非 strict（默认）：mismatch 仅升 warn，不把 verdict 打成 fail。
	warnRep := base
	if err := db.AuditShadow(&warnRep, nil, "", "", ShadowOptions{}); err != nil {
		t.Fatalf("AuditShadow default: %v", err)
	}
	if warnRep.ShadowStatus != "mismatch" || warnRep.Verdict != "warn" {
		t.Fatalf("非 strict 影子 mismatch 应为 warn: %+v", warnRep)
	}
	// strict：mismatch 升 fail。
	rep := base
	if err := db.AuditShadow(&rep, nil, "", "", ShadowOptions{Strict: true}); err != nil {
		t.Fatalf("AuditShadow strict: %v", err)
	}
	if rep.ShadowStatus != "mismatch" || rep.Verdict != "fail" {
		t.Fatalf("strict shadow mismatch should elevate to fail: %+v", rep)
	}
}

// TestAuditShadowFactorMismatch tushare 影子因子相对变化超容差 ⇒ ShadowFactorMismatchRows>0。
func TestAuditShadowFactorMismatch(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-shadow-fac")
	oldLoader := ShadowFactorLoader
	ShadowFactorLoader = func(from, to string, scope []string) (map[string]map[string]float64, error) {
		return map[string]map[string]float64{
			"000001.SZ": {"20260105": 1.0, "20260106": 1.5},
		}, nil
	}
	t.Cleanup(func() { ShadowFactorLoader = oldLoader })
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := db.AuditShadow(&rep, nil, "", "", ShadowOptions{Provider: "tushare_adj_factor_shadow"}); err != nil {
		t.Fatalf("AuditShadow: %v", err)
	}
	if rep.ShadowStatus != "mismatch" || rep.ShadowFactorMismatchRows == 0 || rep.ShadowCheckedRows != 1 {
		t.Fatalf("factor mismatch expected: %+v", rep)
	}
	if rep.ShadowMaxDevPP <= 0 || len(rep.ShadowSamples) == 0 || rep.ShadowSamples[0].Kind != "factor" {
		t.Fatalf("factor mismatch diagnostics missing: %+v", rep)
	}
}

// TestAdjQualitySnapshot 只读质量快照聚合版本/审计/影子/滞后字段且不写库。
func TestAdjQualitySnapshot(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-quality-001")
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	rep.ShadowProvider = "daily_pre_close_calendar"
	rep.ShadowStatus = "ok"
	if _, err := db.RecordAuditRun(rep, "incremental"); err != nil {
		t.Fatalf("record: %v", err)
	}
	snap, err := db.AdjQualitySnapshot("20260106")
	if err != nil {
		t.Fatalf("AdjQualitySnapshot: %v", err)
	}
	if snap.SchemaVersion != "adj-quality/v1" || snap.HistoryVersion != "adj-quality-001" {
		t.Fatalf("snapshot header mismatch: %+v", snap)
	}
	if snap.AuditIncremental == nil || snap.AuditIncremental.Verdict != "ok" {
		t.Fatalf("incremental audit missing: %+v", snap.AuditIncremental)
	}
	if snap.Shadow == nil || snap.Shadow.Status != "ok" {
		t.Fatalf("shadow summary missing: %+v", snap.Shadow)
	}
	if _, ok := snap.DataLagTradingDays["ths_daily"]; !ok {
		t.Fatalf("data lag missing: %+v", snap.DataLagTradingDays)
	}
}

// TestAdjQualitySnapshotReadOnly 只读快照：空库兼容；stage 行不计入
// incremental/full/shadow；无影子增量行不覆盖最近一条带影子 formal 行；调用前后不写库。
func TestAdjQualitySnapshotReadOnly(t *testing.T) {
	// 无数据空库：返回零值快照且不报错（无影子行时 Shadow 必须 nil）。
	empty := openTestDB(t)
	es, err := empty.AdjQualitySnapshot("20260106")
	if err != nil {
		t.Fatalf("empty AdjQualitySnapshot: %v", err)
	}
	if es.SchemaVersion != "adj-quality/v1" || es.HistoryVersion != "" ||
		es.AuditIncremental != nil || es.AuditFull != nil || es.Shadow != nil {
		t.Fatalf("空库快照不应伪造读数: %+v", es)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "quality.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-quality-ro-001")
	base, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	// ① 一条带影子 formal incremental；② 之后一条不带影子 formal incremental（不得覆盖影子）；
	// ③ 一条 stage full 带 mismatch（不得进入 incremental/full/shadow 任一视图）。
	shadowRep := base
	shadowRep.ShadowProvider = "daily_pre_close_calendar"
	shadowRep.ShadowStatus = "ok"
	shadowID, err := db.RecordAuditRun(shadowRep, "incremental")
	if err != nil {
		t.Fatalf("record shadow: %v", err)
	}
	plainRep := base
	plainRep.ShadowStatus = ""
	plainID, err := db.RecordAuditRun(plainRep, "incremental")
	if err != nil {
		t.Fatalf("record plain: %v", err)
	}
	stageRep := base
	stageRep.FromStage = true
	stageRep.ShadowStatus = "mismatch"
	if _, err := db.RecordAuditRun(stageRep, "full"); err != nil {
		t.Fatalf("record stage: %v", err)
	}

	// 只读判据：快照调用前后审计行数与库文件 sha256 必须完全一致。
	var rowsBefore int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_audit_runs`).Scan(&rowsBefore); err != nil {
		t.Fatalf("count before: %v", err)
	}
	before := qualityFileSHA(t, path)
	snap, err := db.AdjQualitySnapshot("20260106")
	if err != nil {
		t.Fatalf("AdjQualitySnapshot: %v", err)
	}
	after := qualityFileSHA(t, path)
	var rowsAfter int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_audit_runs`).Scan(&rowsAfter); err != nil {
		t.Fatalf("count after: %v", err)
	}
	if rowsBefore != rowsAfter || before != after {
		t.Fatalf("快照不得写库: rows %d→%d sha %s→%s", rowsBefore, rowsAfter, before, after)
	}
	if snap.AuditIncremental == nil || snap.AuditIncremental.RunID != plainID {
		t.Fatalf("incremental 应取最新 formal 行: %+v", snap.AuditIncremental)
	}
	if snap.AuditFull != nil {
		t.Fatalf("stage full 不得进入 AuditFull: %+v", snap.AuditFull)
	}
	if snap.Shadow == nil || snap.Shadow.RunID != shadowID || snap.Shadow.Status != "ok" {
		t.Fatalf("Shadow 应保持最近带影子的 formal 行: %+v", snap.Shadow)
	}
}

func qualityFileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db for sha: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// toFloat 将 SQLite 驱动可能返回的数值类型统一转成 float64。
func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case []byte:
		f, _ := strconv.ParseFloat(string(x), 64)
		return f
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}
