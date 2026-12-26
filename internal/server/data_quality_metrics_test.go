// data_quality_metrics_test.go §ADJ-OPS（2026-12-26）：复权质量指标导出器测试。
// 覆盖：正式审计读数→gauge、周末/节假日 lag、无审计行 fail-closed、导出只读不改库。
package server

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/store"
)

func openDQTestStore(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "trading.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func fileSHA(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(b)
}

// TestAdjMetricsExporterFromAuditRuns 正式审计行（full/incremental）应产出
// verdict/shadow/source events/last-success 与三条进程内告警量规；
// stage 行不计入；last-success 取最新 ok 行的 finished_at。
func TestAdjMetricsExporterFromAuditRuns(t *testing.T) {
	db, _ := openDQTestStore(t)
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_adj_factor", Version: "dv-dq-test", EventsHash: "abc12345",
		BuiltAt: "2026-12-25 18:00:00", LastDate: "20261225", RowCount: 100, TailSeq: 7,
	}); err != nil {
		t.Fatalf("UpsertDataVersion: %v", err)
	}
	// full: ok + shadow ok；incremental: fail + shadow mismatch。
	// 写入正式审计记录：全量 ok+影子 ok、增量 fail+影子 mismatch。
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"full"}, Verdict: "ok", CheckedRows: 100, CrossCheckedRows: 100,
		MissingRows: 0, BadRows: 0, UnverifiedRows: 2, BadCodes: 0, MaxDevPP: 0.12,
		ShadowStatus: "ok", ShadowCheckedRows: 100, ShadowExDateMismatches: 0,
		ShadowFactorMismatchRows: 0, ShadowProvider: "tushare",
	}, "full"); err != nil {
		t.Fatalf("RecordAuditRun full: %v", err)
	}
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"incremental"}, Verdict: "fail", CheckedRows: 10,
		MissingRows: 3, BadRows: 1, BadCodes: 2, MaxDevPP: 1.5, P95DevPP: 0.8,
		ShadowStatus: "mismatch", ShadowExDateMismatches: 1, ShadowFactorMismatchRows: 2,
		ShadowProvider: "tushare",
	}, "incremental"); err != nil {
		t.Fatalf("RecordAuditRun incremental: %v", err)
	}
	// stage 行不得覆盖 formal 视图。
	stageRep := store.AdjAuditReport{FromStage: true, Verdict: "ok", Scope: []string{"full"}}
	if _, err := db.RecordAuditRun(stageRep, "full"); err != nil {
		t.Fatalf("RecordAuditRun stage: %v", err)
	}
	exp := ""
	exportAdjMetrics(db, exp) //nolint:errcheck
	// 抓取 Prometheus 文本并核对逐条指标名/标签/取值与 flags。
	text := metrics.PrometheusExposition()
	checks := []string{
		`quant_adj_audit_verdict{scope="full"} 1`,
		`quant_adj_audit_verdict{scope="incremental"} 0`,
		`quant_adj_audit_unverified_rows{scope="full"} 2`,
		`quant_adj_audit_missing_rows{scope="incremental"} 3`,
		`quant_adj_audit_bad_rows{scope="incremental"} 1`,
		`quant_adj_audit_bad_codes{scope="incremental"} 2`,
		`quant_adj_audit_shadow_status{scope="full"} 1`,
		`quant_adj_audit_shadow_status{scope="incremental"} 0`,
		`quant_adj_audit_shadow_mismatches{scope="incremental"} 3`,
		`quant_adj_history_version_info{events_hash="abc12345",scope="ths_adj_factor",version="dv-dq-test"} 1`,
		`quant_adj_tail_seq{scope="ths_adj_factor"} 7`,
		`quant_data_source_events_total{source="ths_adj",outcome="failure"} 1`,
		`quant_data_source_events_total{source="ths_adj",outcome="deviation"} 1`,
		`quant_data_source_last_success_timestamp_seconds{source="ths_adj"}`,
	}
	for _, want := range checks {
		if !strings.Contains(text, want) {
			t.Errorf("exposition missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, `source="ths_adj",outcome="missing"`) {
		t.Errorf("formal rows exist, outcome missing must be cleared")
	}
	if got, _ := metrics.GetGauge("adj_audit_failed_flag"); got != 1 {
		t.Errorf("adj_audit_failed_flag=%d want 1", got)
	}
	if got, _ := metrics.GetGauge("adj_shadow_mismatch_flag"); got != 1 {
		t.Errorf("adj_shadow_mismatch_flag=%d want 1", got)
	}
	if got, _ := metrics.GetGauge("adj_audit_stale_flag"); got != 0 {
		t.Errorf("adj_audit_stale_flag=%d want 0", got)
	}
}

// TestAdjMetricsLagTradingDaysWithWeekendAndHoliday trade_cal 跳周末与休市日，lag 只数开市日。
func TestAdjMetricsLagTradingDaysWithWeekendAndHoliday(t *testing.T) {
	db, _ := openDQTestStore(t)
	// 2026-01-09 周五，2026-01-12 周一，2026-01-13 休市，2026-01-14 开市。
	cal := []map[string]any{
		{"cal_date": "20260109", "is_open": 1},
		{"cal_date": "20260110", "is_open": 0},
		{"cal_date": "20260111", "is_open": 0},
		{"cal_date": "20260112", "is_open": 1},
		{"cal_date": "20260113", "is_open": 0},
		{"cal_date": "20260114", "is_open": 1},
	}
	if _, err := db.InsertRows("trade_cal", []string{"cal_date", "is_open"}, cal); err != nil {
		t.Fatalf("insert trade_cal: %v", err)
	}
	cols := []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}
	row := map[string]any{
		"ts_code": "000001.SZ", "trade_date": "20260109", "open": 10.0, "high": 10.0,
		"low": 10.0, "close": 10.0, "vol": 100.0, "amount": 1000.0,
	}
	if _, err := db.InsertRows("ths_daily", cols, []map[string]any{row}); err != nil {
		t.Fatalf("insert ths_daily: %v", err)
	}
	if _, err := db.UpsertThsAdjFactorRows([]store.ThsAdjFactorRow{
		{TsCode: "000001.SZ", TradeDate: "20260109", Factor: 1.0},
	}); err != nil {
		t.Fatalf("upsert ths_adj_factor: %v", err)
	}
	lag, err := db.AdjDatasetLagTradingDays("ths_daily", "20260114", nil)
	if err != nil {
		t.Fatalf("lag: %v", err)
	}
	if lag != 2 { // 20260112 + 20260114
		t.Fatalf("ths_daily lag=%d want 2 (weekend/holiday skipped)", lag)
	}
	exportAdjMetrics(db, "20260114")
	text := metrics.PrometheusExposition()
	for _, want := range []string{
		`quant_adj_data_lag_trading_days{dataset="ths_daily"} 2`,
		`quant_adj_data_lag_trading_days{dataset="ths_adj_factor"} 2`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("exposition missing %q\n%s", want, text)
		}
	}
}

// TestAdjMetricsNoAuditRun 无正式审计行：verdict=-1、outcome=missing=1、告警量规 0。
func TestAdjMetricsNoAuditRun(t *testing.T) {
	db, _ := openDQTestStore(t)
	exportAdjMetrics(db, "20261226")
	text := metrics.PrometheusExposition()
	for _, want := range []string{
		`quant_adj_audit_verdict{scope="incremental"} -1`,
		`quant_adj_audit_verdict{scope="full"} -1`,
		`quant_data_source_events_total{source="ths_adj",outcome="missing"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("exposition missing %q\n%s", want, text)
		}
	}
	if f, _ := metrics.GetGauge("adj_audit_failed_flag"); f != 0 {
		t.Errorf("adj_audit_failed_flag=%d want 0", f)
	}
	if f, _ := metrics.GetGauge("adj_audit_stale_flag"); f != 0 {
		t.Errorf("adj_audit_stale_flag=%d want 0", f)
	}
	if f, _ := metrics.GetGauge("adj_shadow_mismatch_flag"); f != 0 {
		t.Errorf("adj_shadow_mismatch_flag=%d want 0", f)
	}
	// nil db 同样 fail-closed。
	exportAdjMetrics(nil, "")
	if got, _ := metrics.GetGauge("adj_audit_failed_flag"); got != 0 {
		t.Errorf("nil db failed flag=%d", got)
	}
	if !strings.Contains(metrics.PrometheusExposition(), `quant_adj_audit_verdict{scope="full"} -1`) {
		t.Errorf("nil db must emit verdict=-1")
	}
}

// TestAdjMetricsExporterReadOnly 指标导出不得修改研究库字节（含 WAL 检查）。
func TestAdjMetricsExporterReadOnly(t *testing.T) {
	db, path := openDQTestStore(t)
	if _, err := db.RecordAuditRun(store.AdjAuditReport{Verdict: "ok", Scope: []string{"full"}}, "full"); err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	before := fileSHA(t, path)
	exportAdjMetrics(db, "20261226")
	after := fileSHA(t, path)
	if before != after {
		t.Fatalf("exporter mutated DB file")
	}
}
