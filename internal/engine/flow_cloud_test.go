// flow_cloud_test.go — §FLOW-INGEST-PUSH 读侧行为腿：
// 云端完成态快照优先（不触 legacy 网络）；miss 回落既有直连腿并照常写库。
package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

func cloudTestIngest(t *testing.T, db *store.DB, cid, batchID, snapshotID, raw string, env store.FlowIngestEnvelope) {
	t.Helper()
	if _, err := db.IngestFlowBatch(cid, []byte(raw), env, "127.0.0.1:1"); err != nil {
		t.Fatalf("IngestFlowBatch %s: %v", batchID, err)
	}
}

func TestFlowIngestEngineCloudFirstAndMissFallback(t *testing.T) {
	e := newFlowMoneyTestEngine(t)
	nb := time.Now().In(cntime.Loc)
	today := nb.Format("2006-01-02")
	day := strings.ReplaceAll(today, "-", "")
	now := time.Date(nb.Year(), nb.Month(), nb.Day(), 10, 30, 0, 0, cntime.Loc)
	// 成交额腿由云端读侧等价的同日分母提供。
	e.indexAmountSeriesFn = func(n int, tday string) ([]data.IndexAmountDay, string, error) {
		return []data.IndexAmountDay{
			{TradeDate: "2026-01-02", Amount: 3800e8},
			{TradeDate: tday, Amount: 4000e8},
		}, "em:000001.SH", nil
	}
	view, _, err := e.d1Store.CreateFlowCollector("engine-test", "http://box.example:8789", false, true)
	if err != nil {
		t.Fatal(err)
	}
	cid := view["collector_id"].(string)
	// market：主力净流入 -1.2 亿 / 4000 亿。
	mp := `{"flow":{"date":"` + today + `","main_net":-1.2e8,"main_pct":-1.2,"small_net":1e6,"medium_net":2e6,"large_net":3e6,"super_large_net":4e6}}`
	cloudTestIngest(t, e.d1Store, cid, "batch_mkt_0001", "snap_mkt_0001", mp, store.FlowIngestEnvelope{
		BatchID: "batch_mkt_0001", SnapshotID: "snap_mkt_0001", Kind: "market", Phase: "final",
		TradeDate: day, Seq: 0, IsLast: true, Payload: json.RawMessage(mp),
	})
	rows := make([]store.FlowSectorRow, 0, 20)
	for i := 0; i < 20; i++ {
		rows = append(rows, store.FlowSectorRow{
			Code: fmt.Sprintf("BK%04d", i+1), Name: fmt.Sprintf("板块%d", i+1),
			ChangePct: 1.0, LimitupCnt: 1, VolumeRank: i + 1, Amount: 1e9,
			NetInflow: 3e6, Turnover: 1e9, FlowPctBps: 10,
		})
	}
	sp, _ := json.Marshal(store.FlowSectorPayload{ExpectedTotal: 20, Sectors: rows})
	cloudTestIngest(t, e.d1Store, cid, "batch_sec_0001", "snap_sec_0001", string(sp), store.FlowIngestEnvelope{
		BatchID: "batch_sec_0001", SnapshotID: "snap_sec_0001", Kind: "sector", Phase: "final",
		TradeDate: day, Seq: 0, IsLast: true, Payload: sp,
	})
	// 不注入 legacy 资金流腿；若引擎试图走网络会拿不到数。仍挂一个直连桩以证明不被碰。
	direct := &mockTransport{body: strings.ReplaceAll(proxyTestFFlow, "%TODAY%", today)}
	api := data.NewMarketAPI()
	api.SetTransport(direct)
	e.marketAPI = api
	e.fillFlowMoney(now)
	if got := atomic.LoadInt64(&direct.calls); got != 0 {
		t.Fatalf("云端命中时不得触 legacy 网络，calls=%d", got)
	}
	row, err := e.d1Store.GetFlowFactorDaily(today)
	if err != nil || row == nil || row.FlowMarketDelta == nil {
		t.Fatalf("云端快照应写库: row=%+v err=%v", row, err)
	}
	e.flowMoneyMu.RLock()
	m, sday := e.sectorDeltaMap, e.sectorDeltaDay
	src := e.flowMktSrc
	e.flowMoneyMu.RUnlock()
	if sday != today || len(m) != 20 || m["板块1"] <= 0 {
		t.Fatalf("云端板块映射应写入 20 项: day=%s len=%d map=%v", sday, len(m), m)
	}
	if src != "cloud" {
		t.Fatalf("云端命中应标 market_src=cloud, got %q", src)
	}

	// 另一独立引擎：云端无快照 -> 回落直连桩并写库。
	e2 := newFlowMoneyTestEngine(t)
	e2.indexAmountSeriesFn = e.indexAmountSeriesFn
	direct2 := &mockTransport{body: strings.ReplaceAll(proxyTestFFlow, "%TODAY%", today)}
	api2 := data.NewMarketAPI()
	api2.SetTransport(direct2)
	e2.marketAPI = api2
	e2.fillFlowMoney(now)
	if got := atomic.LoadInt64(&direct2.calls); got == 0 {
		t.Fatal("云端 miss 必须回落 legacy 直连腿")
	}
	if row2, err := e2.d1Store.GetFlowFactorDaily(today); err != nil || row2 == nil || row2.FlowMarketDelta == nil {
		t.Fatalf("回落直连后应写库: row=%+v err=%v", row2, err)
	}
	e2.flowMoneyMu.RLock()
	src2 := e2.flowMktSrc
	e2.flowMoneyMu.RUnlock()
	if src2 == "cloud" {
		t.Fatalf("miss 回落不得标 cloud, got %q", src2)
	}
}
