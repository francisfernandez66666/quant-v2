// pit_events_20270101_test.go — WQ4 / §493 事件日 PIT 守门与不可伪装通过反证。
// 锁两项：缺上市/退市 PIT 覆盖或历史行业映射时 SynthesizeEventsPIT 一律降级、零事件、
// promotable=false；旧 SynthesizeEvents 读当前 stocks.industry，不能冒充历史 OOS 证据。
package backtest

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

func TestSynthesizeEventsPITFailClosedWithoutHistoricalIndustry(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "pit.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	// 1) 无 list_date 覆盖：PITUniverseGuard 必须 fail-closed。
	if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,industry,list_date,delist_date)
		VALUES('600519.SH','A','白酒','','')`); err != nil {
		t.Fatalf("seed stock: %v", err)
	}
	evs, rep, err := SynthesizeEventsPIT(db, "20260105", "20260106", 1, 3)
	if err == nil || !rep.Degraded || rep.Promotable || len(evs) != 0 || rep.Reason != "pit_universe_incomplete" {
		t.Fatalf("PIT 池缺覆盖应 fail-closed: evs=%v rep=%+v err=%v", evs, rep, err)
	}
	// 2) 补齐 PIT 池但无历史行业映射表：不得回退当前 stocks.industry。
	if _, err := db.Exec(`UPDATE stocks SET list_date='20200101' WHERE ts_code='600519.SH'`); err != nil {
		t.Fatalf("update list_date: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO daily(ts_code,trade_date,close,pre_close) VALUES('600519.SH','20260105',11.0,10.0)`); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	evs, rep, err = SynthesizeEventsPIT(db, "20260105", "20260106", 1, 3)
	if err != nil || !rep.Degraded || !rep.UniverseOK || rep.HistoricalIndustryOK || rep.Promotable || len(evs) != 0 {
		t.Fatalf("缺历史行业映射必须 degraded/unavailable: evs=%v rep=%+v err=%v", evs, rep, err)
	}
	if rep.Reason != "historical_industry_unavailable" {
		t.Fatalf("降级原因应点名历史行业映射缺失，实得 %q", rep.Reason)
	}
}

func TestLegacySynthesizeEventsUsesCurrentIndustryNotHistorical(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	// 同一天 4 只涨停股，当前行业标签从"旧板块"改成"新板块"会改变事件名——
	// 证明旧链依赖当前 stocks.industry，不是逐事件 as-of 历史行业。
	for i := 0; i < 4; i++ {
		code := []string{"600001.SH", "600002.SH", "600003.SH", "600004.SH"}[i]
		if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,industry,list_date)
			VALUES(?,?, '旧板块','20190101')`, code, code); err != nil {
			t.Fatalf("seed stock: %v", err)
		}
		if _, err := db.Exec(`INSERT INTO daily(ts_code,trade_date,close,pre_close) VALUES(?,'20260105',11.0,10.0)`, code); err != nil {
			t.Fatalf("seed daily: %v", err)
		}
		if _, err := db.Exec(`INSERT INTO stk_limit(ts_code,trade_date,up_limit) VALUES(?,'20260105',11.0)`, code); err != nil {
			t.Fatalf("seed limit: %v", err)
		}
	}
	before, err := SynthesizeEvents(db, "20260105", "20260105", 3, 3)
	if err != nil || len(before) != 1 || before[0].Industry != "旧板块" {
		t.Fatalf("旧链应命中当前行业: %+v err=%v", before, err)
	}
	if _, err := db.Exec(`UPDATE stocks SET industry='新板块'`); err != nil {
		t.Fatalf("mutate industry: %v", err)
	}
	after, err := SynthesizeEvents(db, "20260105", "20260105", 3, 3)
	if err != nil || len(after) != 1 || after[0].Industry != "新板块" {
		t.Fatalf("当前行业变动即改变历史事件，证明非 PIT: %+v err=%v", after, err)
	}
}
