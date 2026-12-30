// fina_pit_versioned_test.go §TQ-PIT-VERSION（2026-12-30）：PIT 四时态可见性/修订隔离/回退/时区。
package strategy_engine

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/store"
)

func pitSeedRows(t *testing.T, db *store.DB, rows []map[string]any) {
	t.Helper()
	if _, err := db.InsertRows("fina_pit_versions", store.TableColumns("fina_pit_versions"), rows); err != nil {
		t.Fatalf("seed fina_pit_versions: %v", err)
	}
}

// TestPITFourTupleExcludesLateIngest knowledge_time<=decision 但 ingest_time>decision 的行必须被跳过。
func TestPITFourTupleExcludesLateIngest(t *testing.T) {
	decision := time.Date(2026, 12, 30, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	lateIngest := store.FinaPITVersion{
		TsCode: "600000.SH", EndDate: "20260930", RevisionSeq: 1, AnnDate: "20261025",
		KnowledgeTime: "2026-12-29T10:00:00+08:00", IngestTime: "2026-12-31T09:00:00+08:00",
		ROE: 77, ValidMask: store.FinaMaskROE,
	}
	if got, skipped := LatestVisibleFinaVersioned([]store.FinaPITVersion{lateIngest}, decision); got != nil || skipped != 1 {
		t.Fatalf("晚入库行必须被跳过: got=%+v skipped=%d", got, skipped)
	}
	// 同一行改为同时可见 → 命中。
	okRow := lateIngest
	okRow.IngestTime = "2026-12-30T09:00:00+08:00"
	got, skipped := LatestVisibleFinaVersioned([]store.FinaPITVersion{okRow}, decision)
	if got == nil || skipped != 0 || got.Roe != 77 || !got.PITVersioned || got.ValidMask&store.FinaMaskROE == 0 {
		t.Fatalf("双时点可见行应命中: got=%+v skipped=%d", got, skipped)
	}
	// SQL/存储层过滤同样剔除晚入库行。
	db, err := store.Open(filepath.Join(t.TempDir(), "pit.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	pitSeedRows(t, db, []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20260930", "revision_seq": 1, "ann_date": "20261025",
			"knowledge_time": "2026-12-29T10:00:00+08:00", "ingest_time": "2026-12-31T09:00:00+08:00",
			"source": "test", "source_hash": "h1", "report_type": "Q3", "roe": 77.0},
	})
	loaded, err := db.LoadFinaPITVersions("600000.SH", decision)
	if err != nil {
		t.Fatalf("LoadFinaPITVersions: %v", err)
	}
	if len(loaded) != 0 {
		t.Fatalf("LoadFinaPITVersions 不应返回晚入库行: %+v", loaded)
	}
}

// TestPITRevisionRestatementIsolated 注入 revision_seq=2 后早于 knowledge_time 读数与注入前一致，
// 晚于则取新版本；SQL NULL 与真 0 由 ValidMask 区分。
func TestPITRevisionRestatementIsolated(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "pit.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	pitSeedRows(t, db, []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20260930", "revision_seq": 1, "ann_date": "20261025",
			"knowledge_time": "2026-10-25T08:00:00+08:00", "ingest_time": "2026-10-25T09:00:00+08:00",
			"source": "test", "source_hash": "rev1", "report_type": "Q3", "roe": 10.0, "eps": nil, "yoy_net_profit": 5.0},
	})
	before := time.Date(2026, 11, 1, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	rows1, err := db.LoadFinaPITVersions("600000.SH", before)
	if err != nil {
		t.Fatalf("load before: %v", err)
	}
	got1, _ := LatestVisibleFinaVersioned(rows1, before)
	if got1 == nil || got1.Roe != 10 || got1.Eps != 0 || got1.ValidMask&store.FinaMaskEPS != 0 {
		t.Fatalf("rev1 读数不符（NULL EPS 不得置有效位）: %+v", got1)
	}
	// 注入 10-K/A 修订 rev2（晚于 before knowledge_time）。
	pitSeedRows(t, db, []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20260930", "revision_seq": 2, "ann_date": "20261120",
			"knowledge_time": "2026-11-20T08:00:00+08:00", "ingest_time": "2026-11-20T09:00:00+08:00",
			"source": "test", "source_hash": "rev2", "report_type": "10-K/A", "roe": 22.0, "eps": 0.0, "yoy_net_profit": 8.0},
	})
	rowsBefore, _ := db.LoadFinaPITVersions("600000.SH", before)
	gotBefore, _ := LatestVisibleFinaVersioned(rowsBefore, before)
	if gotBefore == nil || gotBefore.Roe != 10 || gotBefore.EndDate != got1.EndDate || gotBefore.ValidMask != got1.ValidMask {
		t.Fatalf("修订不得回流旧时点读数: before=%+v now=%+v", got1, gotBefore)
	}
	after := time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	rowsAfter, _ := db.LoadFinaPITVersions("600000.SH", after)
	gotAfter, _ := LatestVisibleFinaVersioned(rowsAfter, after)
	if gotAfter == nil || gotAfter.Roe != 22 || gotAfter.ValidMask&store.FinaMaskEPS == 0 || gotAfter.Eps != 0 {
		t.Fatalf("晚于修订 knowledge_time 应取 rev2（且真 0 EPS 置位）: %+v", gotAfter)
	}
}

// TestPITVersionFallbackToLegacy 空版本表时 LatestVisibleFinaVersioned 返回 nil（调用方回退），
// 且旧 LatestVisibleFina 语义不变结果一致。
func TestPITVersionFallbackToLegacy(t *testing.T) {
	legacy := []store.FinaRow{{EndDate: "20260630", AnnDate: "20260820", ROE: 12, EPS: 0.8}}
	want, skipped := LatestVisibleFina(legacy, "20261230")
	if want == nil || skipped != 0 || want.Roe != 12 || want.PITVersioned {
		t.Fatalf("legacy LatestVisibleFina 语义不应改变: %+v", want)
	}
	decision := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	if got, sk := LatestVisibleFinaVersioned(nil, decision); got != nil || sk != 0 {
		t.Fatalf("空版本表应回退 nil: %+v %d", got, sk)
	}
}

// TestPITUsescntimeNotLocal 北京墙钟时间按 cntime.Loc 解释，TZ=UTC 下结果不变。
func TestPITUsescntimeNotLocal(t *testing.T) {
	row := store.FinaPITVersion{
		TsCode: "600000.SH", EndDate: "20260930", RevisionSeq: 1, AnnDate: "20261025",
		KnowledgeTime: "2026-12-30 09:00:00", IngestTime: "2026-12-30 09:00:00",
		ROE: 15, ValidMask: store.FinaMaskROE,
	}
	// 北京时间 09:30 = UTC 01:30，应可见。
	visible := time.Date(2026, 12, 30, 1, 30, 0, 0, time.UTC)
	if got, _ := LatestVisibleFinaVersioned([]store.FinaPITVersion{row}, visible); got == nil || got.Roe != 15 {
		t.Fatalf("北京 09:30 决策应可见: %+v", got)
	}
	// 北京时间 08:30 = UTC 00:30，应不可见（若误用 UTC 墙钟会把 09:00 当已过）。
	notVisible := time.Date(2026, 12, 30, 0, 30, 0, 0, time.UTC)
	if got, _ := LatestVisibleFinaVersioned([]store.FinaPITVersion{row}, notVisible); got != nil {
		t.Fatalf("北京 08:30 决策不应可见: %+v", got)
	}
}
