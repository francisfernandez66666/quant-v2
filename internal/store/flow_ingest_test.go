// flow_ingest_test.go — §FLOW-INGEST-PUSH 存储层行为腿：
// 幂等/完成可见/同事务写正式表/marker 对账/节点排除地址归一。
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// flowTestIngest 存储层测试助手：填充缺省批号/快照号并投喂单批。
func flowTestIngest(t *testing.T, db *DB, collectorID, batchID, snapshotID string, env FlowIngestEnvelope) (FlowIngestResult, error) {
	t.Helper()
	if env.BatchID == "" {
		env.BatchID = batchID
	}
	if env.SnapshotID == "" {
		env.SnapshotID = snapshotID
	}
	if len(env.Payload) == 0 {
		env.Payload = json.RawMessage(`{}`)
	}
	raw, err := json.Marshal(map[string]any{
		"batch_id": env.BatchID, "snapshot_id": env.SnapshotID, "kind": env.Kind,
		"phase": env.Phase, "trade_date": env.TradeDate, "seq": env.Seq,
		"is_last": env.IsLast, "payload": json.RawMessage(env.Payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	return db.IngestFlowBatch(collectorID, raw, env, "127.0.0.1:1")
}

func mustCollector(t *testing.T, db *DB) string {
	t.Helper()
	view, _, err := db.CreateFlowCollector("test-collector", "http://box.example:8789/", false, true)
	if err != nil {
		t.Fatalf("CreateFlowCollector: %v", err)
	}
	id, _ := view["collector_id"].(string)
	if id == "" {
		t.Fatalf("collector_id empty: %+v", view)
	}
	return id
}

func TestFlowIngestMarketCompleteVisibilityAndFinalPreference(t *testing.T) {
	db := testDB(t)
	cid := mustCollector(t, db)
	day := "20261219"
	payload := `{"flow":{"date":"2026-12-19","main_net":-1.5e8,"main_pct":null,"small_net":2e7,"medium_net":3e7,"large_net":-4e7,"super_large_net":-1.1e8}}`
	res, err := flowTestIngest(t, db, cid, "batch_intra_001", "snap_intra_001", FlowIngestEnvelope{
		Kind: "market", Phase: "intraday", TradeDate: day, Seq: 0, IsLast: true,
		Payload: json.RawMessage(payload),
	})
	if err != nil || !res.Complete || res.Duplicate {
		t.Fatalf("market intraday 完成失败: res=%+v err=%v", res, err)
	}
	now := time.Now()
	m, ok := db.GetCompleteFlowMarketSnapshot(day, now)
	if !ok || m.Phase != "intraday" || m.MainPct != nil || m.Source != "eastmoney_flow_push" {
		t.Fatalf("intraday 快照应可见且保持 main_pct NULL/source 固定: ok=%v m=%+v", ok, m)
	}
	if _, ok := db.GetCompleteFlowMarketSnapshot(day, now.Add(4*time.Minute)); ok {
		t.Fatal("intraday 超过 3 分钟必须不可见")
	}

	// 幂等重放同一字节：duplicate=true/complete=true，不新增行。
	res2, err := flowTestIngest(t, db, cid, "batch_intra_001", "snap_intra_001", FlowIngestEnvelope{
		Kind: "market", Phase: "intraday", TradeDate: day, Seq: 0, IsLast: true,
		Payload: json.RawMessage(payload),
	})
	if err != nil || !res2.Duplicate || !res2.Complete {
		t.Fatalf("duplicate 重放失败: res=%+v err=%v", res2, err)
	}

	// final 优先：即使 intraday 过期，final 仍可见。
	finalPayload := `{"flow":{"date":"20261219","main_net":1e8,"main_pct":1.25,"small_net":2e7,"medium_net":3e7,"large_net":4e7,"super_large_net":6e7}}`
	if _, err := flowTestIngest(t, db, cid, "batch_final_001", "snap_final_001", FlowIngestEnvelope{
		Kind: "market", Phase: "final", TradeDate: day, Seq: 0, IsLast: true,
		Payload: json.RawMessage(finalPayload),
	}); err != nil {
		t.Fatalf("final ingest: %v", err)
	}
	mf, ok := db.GetCompleteFlowMarketSnapshot(day, now.Add(time.Hour))
	if !ok || mf.Phase != "final" || mf.MainPct == nil || *mf.MainPct != 1.25 {
		t.Fatalf("final 应优先且长期可见: ok=%v m=%+v", ok, mf)
	}
}

func TestFlowIngestSectorMultiBatchAndIntradayFreshness(t *testing.T) {
	db := testDB(t)
	cid := mustCollector(t, db)
	day := "20261219"
	mkRows := func(start, n int) []FlowSectorRow {
		rows := make([]FlowSectorRow, 0, n)
		for i := 0; i < n; i++ {
			rows = append(rows, FlowSectorRow{
				Code: fmt.Sprintf("BK%04d", start+i), Name: fmt.Sprintf("板块%d", start+i),
				ChangePct: 1.1, LimitupCnt: 1, VolumeRank: i + 1, Amount: 1e9,
				NetInflow: 2e7, Turnover: 3e9, FlowPctBps: 10,
			})
		}
		return rows
	}
	p1, _ := json.Marshal(FlowSectorPayload{ExpectedTotal: 20, Sectors: mkRows(1, 10)})
	r1, err := flowTestIngest(t, db, cid, "batch_sec_mb01", "snap_sec_mb", FlowIngestEnvelope{
		Kind: "sector", Phase: "intraday", TradeDate: day, Seq: 0, IsLast: false,
		Payload: p1,
	})
	if err != nil || r1.Complete {
		t.Fatalf("first batch should be accepted open: res=%+v err=%v", r1, err)
	}
	p2, _ := json.Marshal(FlowSectorPayload{ExpectedTotal: 20, Sectors: mkRows(11, 10)})
	r2, err := flowTestIngest(t, db, cid, "batch_sec_mb02", "snap_sec_mb", FlowIngestEnvelope{
		Kind: "sector", Phase: "intraday", TradeDate: day, Seq: 1, IsLast: true,
		Payload: p2,
	})
	if err != nil || !r2.Complete {
		t.Fatalf("last batch should complete: res=%+v err=%v", r2, err)
	}
	now := time.Now()
	got, ok := db.GetCompleteFlowSectorSnapshot(day, now)
	if !ok || len(got) != 20 || got[0].Code != "BK0001" || got[19].Code != "BK0020" {
		t.Fatalf("multi-batch sector snapshot invalid: ok=%v len=%d", ok, len(got))
	}
	if _, ok := db.GetCompleteFlowSectorSnapshot(day, now.Add(4*time.Minute)); ok {
		t.Fatal("stale intraday sector snapshot must not be visible")
	}
}

func TestFlowIngestSectorCompleteAndRollback(t *testing.T) {
	db := testDB(t)
	cid := mustCollector(t, db)
	day := "20261219"
	rows := make([]FlowSectorRow, 0, 20)
	for i := 0; i < 20; i++ {
		rows = append(rows, FlowSectorRow{
			Code: fmt.Sprintf("BK%04d", i+1), Name: fmt.Sprintf("板块%d", i+1),
			ChangePct: 1.1, LimitupCnt: 1, VolumeRank: i + 1, Amount: 1e9,
			NetInflow: 2e7, Turnover: 3e9, FlowPctBps: 10,
		})
	}
	sp, _ := json.Marshal(FlowSectorPayload{ExpectedTotal: 20, Sectors: rows})
	res, err := flowTestIngest(t, db, cid, "batch_sec_0001", "snap_sec_0001", FlowIngestEnvelope{
		Kind: "sector", Phase: "final", TradeDate: day, Seq: 0, IsLast: true,
		Payload: sp,
	})
	if err != nil || !res.Complete {
		t.Fatalf("sector 完成失败: res=%+v err=%v", res, err)
	}
	got, ok := db.GetCompleteFlowSectorSnapshot(day, time.Now())
	if !ok || len(got) != 20 || got[0].Code != "BK0001" || got[0].CompleteAt == "" {
		t.Fatalf("sector 快照应可见: ok=%v len=%d first=%+v", ok, len(got), got[0])
	}

	// 完成的最后一批准入：覆盖 expected_total 全量但只给 1 行且 turnover<=0 的末批 -> 422 回滚整快照。
	badRows := []FlowSectorRow{{Code: "BK9001", Name: "坏板块", Amount: 1, NetInflow: 1, Turnover: 0, FlowPctBps: 0}}
	bp, _ := json.Marshal(FlowSectorPayload{ExpectedTotal: 1, Sectors: badRows})
	_, err = flowTestIngest(t, db, cid, "batch_sec_bad1", "snap_sec_bad1", FlowIngestEnvelope{
		Kind: "sector", Phase: "final", TradeDate: day, Seq: 0, IsLast: true, Payload: bp,
	})
	if err == nil {
		t.Fatal("turnover 正行不足 20 必须整快照回滚")
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM flow_sector_snapshot WHERE snapshot_id='snap_sec_bad1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("失败快照不得留下正式表行: n=%d err=%v", n, err)
	}
}

func TestFlowIngestStockFinalBatchWritesAndReconcilesMarker(t *testing.T) {
	db := testDB(t)
	dir := t.TempDir()
	cid := mustCollector(t, db)
	day := "20261219"
	prog := &FlowIngestProgress{CodesTotal: 2, CodesNoData: 0, CodesError: 0, SkippedBSE: 0, ElapsedSec: 1.5}
	p1 := `{"rows":[{"ts_code":"000001.SZ","trade_date":"20261219","main_net":1e7,"main_pct":null,"amount":null,"small_net":1e6,"medium_net":2e6,"large_net":3e6,"super_large_net":4e6}]}`
	r1, err := flowTestIngest(t, db, cid, "batch_stk_0001", "snap_stk_0001", FlowIngestEnvelope{
		Kind: "stock", Phase: "final", TradeDate: day, Seq: 0, IsLast: false,
		Payload: json.RawMessage(p1), Progress: prog,
	})
	if err != nil || r1.Complete {
		t.Fatalf("非末批应仅接收不完成: res=%+v err=%v", r1, err)
	}
	if d, _ := db.MaxStockFlowDay(); d != "" {
		t.Fatalf("未完成快照不得让个股行可见, MaxStockFlowDay=%q", d)
	}

	p2 := `{"rows":[{"ts_code":"600000.SH","trade_date":"20261219","main_net":2e7,"main_pct":2.5,"amount":8e8,"small_net":1e6,"medium_net":2e6,"large_net":3e6,"super_large_net":4e6}]}`
	r2, err := flowTestIngest(t, db, cid, "batch_stk_0002", "snap_stk_0001", FlowIngestEnvelope{
		Kind: "stock", Phase: "final", TradeDate: day, Seq: 1, IsLast: true,
		Payload: json.RawMessage(p2), Progress: prog,
	})
	if err != nil || !r2.Complete {
		t.Fatalf("末批完成失败: res=%+v err=%v", r2, err)
	}
	if d, _ := db.MaxStockFlowDay(); d != day {
		t.Fatalf("完成后个股行才可见: day=%q", d)
	}
	if n, _ := db.CountStockFlowCodes(day); n != 2 {
		t.Fatalf("应写入 2 只票, got %d", n)
	}
	if err := db.ReconcileFlowMarker(dir); err != nil {
		t.Fatalf("ReconcileFlowMarker: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "moneyflow_run.json"))
	if err != nil {
		t.Fatalf("marker 未写: %v", err)
	}
	var m MoneyflowRunMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("marker JSON: %v", err)
	}
	if m.Day != day || m.Status != "ok" || m.CodesTotal != 2 || m.CodesOK != 2 || m.RowsWritten != 2 ||
		m.CoveragePct != 100 || m.Note != "flow-ingest" {
		t.Fatalf("marker 读数不符: %+v", m)
	}
	if _, err := time.Parse(time.RFC3339, m.StartedAt); err != nil {
		t.Fatalf("started_at 非 RFC3339: %q err=%v", m.StartedAt, err)
	}
	if _, err := time.Parse(time.RFC3339, m.FinishedAt); err != nil {
		t.Fatalf("finished_at 非 RFC3339: %q err=%v", m.FinishedAt, err)
	}

	// 末批重放：duplicate=true/complete=true，且不重复写行。
	r3, err := flowTestIngest(t, db, cid, "batch_stk_0002", "snap_stk_0001", FlowIngestEnvelope{
		Kind: "stock", Phase: "final", TradeDate: day, Seq: 1, IsLast: true,
		Payload: json.RawMessage(p2), Progress: prog,
	})
	if err != nil || !r3.Duplicate || !r3.Complete {
		t.Fatalf("末批重放应 duplicate+complete: res=%+v err=%v", r3, err)
	}
	if n, _ := db.CountStockFlowCodes(day); n != 2 {
		t.Fatalf("重放不得重复写行, got %d", n)
	}
}

// TestFlowIngestRejectsBatchCountMismatch 末批完成事务必须核对快照 batch_count 与实际批次数一致。
func TestFlowIngestRejectsBatchCountMismatch(t *testing.T) {
	db := testDB(t)
	cid := mustCollector(t, db)
	day := "20261219"
	prog := &FlowIngestProgress{CodesTotal: 2, SkippedBSE: 0, ElapsedSec: 1.0}
	p1 := `{"rows":[{"ts_code":"000001.SZ","trade_date":"20261219","main_net":1e7,"main_pct":null,"amount":null,"small_net":1e6,"medium_net":2e6,"large_net":3e6,"super_large_net":4e6}]}`
	if _, err := flowTestIngest(t, db, cid, "batch_bc_0001", "snap_bc_0001", FlowIngestEnvelope{
		Kind: "stock", Phase: "final", TradeDate: day, Seq: 0, IsLast: false,
		Payload: json.RawMessage(p1), Progress: prog,
	}); err != nil {
		t.Fatalf("首批入库失败: %v", err)
	}
	if _, err := db.db.Exec(`UPDATE flow_snapshot SET batch_count=99 WHERE snapshot_id='snap_bc_0001'`); err != nil {
		t.Fatal(err)
	}
	p2 := `{"rows":[{"ts_code":"600000.SH","trade_date":"20261219","main_net":2e7,"main_pct":2.5,"amount":8e8,"small_net":1e6,"medium_net":2e6,"large_net":3e6,"super_large_net":4e6}]}`
	if _, err := flowTestIngest(t, db, cid, "batch_bc_0002", "snap_bc_0001", FlowIngestEnvelope{
		Kind: "stock", Phase: "final", TradeDate: day, Seq: 1, IsLast: true,
		Payload: json.RawMessage(p2), Progress: prog,
	}); err == nil || !strings.Contains(err.Error(), "payload_invalid") {
		t.Fatalf("batch_count 不一致必须 payload_invalid, got %v", err)
	}
	if n, _ := db.CountStockFlowCodes(day); n != 0 {
		t.Fatalf("失败完成事务不得写正式表, got %d", n)
	}
}

// TestFlowRelayExclusionURLsNormalizeAndFilter 节点排除集合按归一 URL 过滤且保留 relay_enabled 语义。
func TestFlowRelayExclusionURLsNormalizeAndFilter(t *testing.T) {
	db := testDB(t)
	if _, _, err := db.CreateFlowCollector("excluded", "HTTP://Box.Example:8789/", false, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.CreateFlowCollector("relay", "http://relay.example:8789", false, true); err != nil {
		t.Fatal(err)
	}
	rev, _, err := db.CreateFlowCollector("revoked", "http://revoked.example:8789", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RevokeFlowCollector(rev["collector_id"].(string)); err != nil {
		t.Fatal(err)
	}
	// 重复地址去重
	if _, _, err := db.CreateFlowCollector("excluded2", "http://box.example:8789", false, false); err != nil {
		t.Fatal(err)
	}
	urls, err := db.FlowRelayExclusionURLs()
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 1 || urls[0] != "http://box.example:8789" {
		t.Fatalf("排除集合应只剩归一后的 excluded 地址, got %#v", urls)
	}
}
