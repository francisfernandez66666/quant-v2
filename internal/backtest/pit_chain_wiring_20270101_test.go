// WQ4 / §493：B4 事件链严格 PIT 接线回归。
// 证明 Run 默认不再静默走当前 stocks.industry（旧 SynthesizeEvents），
// 缺历史行业映射 fail-closed，以及历史行业随事件日变化/退市/上市已知答案。
package backtest

import (
	"testing"

	"quant-trading-v2/internal/store"
)

func makeStrictCalendarOnly(t *testing.T, db *store.DB) {
	t.Helper()
	// 补全 20230103..20230112 的自然日 trade_cal 行（休市日 is_open=0），
	// 否则宽松日历覆盖检查会判断档。
	have := map[string]bool{}
	d := "20230103"
	open := map[string]bool{
		"20230103": true, "20230104": true, "20230105": true, "20230106": true,
		"20230109": true, "20230110": true, "20230111": true, "20230112": true,
	}
	var cols = []string{"cal_date", "is_open"}
	var rows []map[string]any
	for _, day := range []string{
		"20230103", "20230104", "20230105", "20230106", "20230107", "20230108",
		"20230109", "20230110", "20230111", "20230112",
	} {
		d = day
		_ = d
		if !have[day] {
			have[day] = true
			o := 0
			if open[day] {
				o = 1
			}
			rows = append(rows, map[string]any{"cal_date": day, "is_open": o})
		}
	}
	if _, err := db.InsertRows("trade_cal", cols, rows); err != nil {
		t.Fatalf("补 trade_cal 失败: %v", err)
	}
}

func createHistoryTable(t *testing.T, db *store.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS stock_industry_history (
		ts_code TEXT NOT NULL, industry TEXT NOT NULL,
		effective_from TEXT NOT NULL, effective_to TEXT DEFAULT '')`); err != nil {
		t.Fatalf("建 stock_industry_history 失败: %v", err)
	}
}

func seedHistoryFromStocks(t *testing.T, db *store.DB) {
	t.Helper()
	inds, err := db.Industries()
	if err != nil {
		t.Fatalf("读 stocks 行业失败: %v", err)
	}
	var rows []map[string]any
	for code, ind := range inds {
		rows = append(rows, map[string]any{
			"ts_code": code, "industry": ind,
			"effective_from": "20150101", "effective_to": "",
		})
	}
	if _, err := db.InsertRows("stock_industry_history",
		[]string{"ts_code", "industry", "effective_from", "effective_to"}, rows); err != nil {
		t.Fatalf("灌历史行业失败: %v", err)
	}
}

// 缺历史行业映射表时严格 Run 必须返回 PITDegradedError（零结果，不静默回退当前行业）。
func TestRunStrictPITDegradesWithoutHistoricalIndustry(t *testing.T) {
	db := seedBT(t)
	makeStrictCalendarOnly(t, db)
	opts := DefaultOptions()
	opts.Start, opts.End = "20230105", "20230109"
	opts.Lookback = 2
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	rep, err := Run(db, opts)
	if err == nil {
		t.Fatalf("缺历史行业映射却成功返回: rec=%+v", rep)
	}
	if !IsPITDegraded(err) {
		t.Fatalf("应为 PITDegradedError，实得: %T %v", err, err)
	}
	pe := err.(*PITDegradedError)
	if pe.Report.Reason != "historical_industry_unavailable" || pe.Report.Promotable {
		t.Fatalf("降级读数不符: %+v", pe.Report)
	}
	if rep != nil {
		t.Fatalf("fail-closed 不应返回报告: %+v", rep)
	}
}

// 有完整历史行业映射时严格 Run 成功；当前 stocks.industry 被改也不影响历史事件行业。
func TestRunStrictPITUsesHistoricalIndustryNotCurrentStocks(t *testing.T) {
	db := seedBT(t)
	makeStrictCalendarOnly(t, db)
	createHistoryTable(t, db)
	seedHistoryFromStocks(t, db)
	// 把当前行业改掉：芯片股 300001 当前改为「医药」；历史映射仍是「芯片」。
	if _, err := db.Exec(`UPDATE stocks SET industry='医药' WHERE ts_code='300001.SZ'`); err != nil {
		t.Fatalf("改当前行业失败: %v", err)
	}
	opts := DefaultOptions()
	opts.Start, opts.End = "20230105", "20230109"
	opts.Lookback = 2
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	rep, err := Run(db, opts)
	if err != nil {
		t.Fatalf("严格 PIT Run 失败: %v", err)
	}
	if rep.PIT == nil || !rep.PIT.Promotable || !rep.PIT.HistoricalIndustryOK || rep.PIT.Degraded {
		t.Fatalf("PIT 报告应可晋级: %+v", rep.PIT)
	}
	if !rep.Promotable {
		t.Fatalf("严格 PIT 成功但 Promotable=false")
	}
	if rep.Manifest == nil || rep.Manifest.PIT == nil || rep.Manifest.PIT.IndustryTable != "stock_industry_history" {
		t.Fatalf("manifest 缺 PIT 契约读数: %+v", rep.Manifest)
	}
	// 芯片事件仍按历史行业存在（当前行业被改成医药也不能把芯片事件抹掉）。
	seenChip := false
	for _, e := range rep.Events {
		if e.Industry == "芯片" {
			seenChip = true
		}
	}
	if !seenChip {
		t.Fatalf("历史行业芯片事件丢失（疑似回退当前 stocks.industry）")
	}
}

// 已知答案：历史行业变化 + 退市 + 上市（事件日股票池）都按事件日裁决。
func TestSynthesizeEventsPITKnownAnswerIndustryChangeAndListDelist(t *testing.T) {
	db := seedBT(t)
	makeStrictCalendarOnly(t, db)
	createHistoryTable(t, db)
	seedHistoryFromStocks(t, db)
	// 300006.SZ 从 20230106 起行业由芯片改为军工。
	if _, err := db.Exec(`UPDATE stock_industry_history SET effective_to='20230105' WHERE ts_code='300006.SZ'`); err != nil {
		t.Fatalf("截断历史映射失败: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO stock_industry_history(ts_code,industry,effective_from,effective_to)
		VALUES('300006.SZ','军工','20230106','')`); err != nil {
		t.Fatalf("追加行业变化失败: %v", err)
	}
	// 300005.SZ 20230109 退市（当日不在池）；300004.SZ 20230110 才上市（此前不在池）。
	if _, err := db.Exec(`UPDATE stocks SET delist_date='20230109' WHERE ts_code='300005.SZ'`); err != nil {
		t.Fatalf("设退市日失败: %v", err)
	}
	if _, err := db.Exec(`UPDATE stocks SET list_date='20230110' WHERE ts_code='300004.SZ'`); err != nil {
		t.Fatalf("设上市日失败: %v", err)
	}
	events, rep, err := SynthesizeEventsPIT(db, "20230103", "20230112", 3, 3)
	if err != nil {
		t.Fatalf("SynthesizeEventsPIT: %v", err)
	}
	if !rep.Promotable || !rep.HistoricalIndustryOK || rep.MissingRows != 0 {
		t.Fatalf("覆盖完整应可晋级: %+v", rep)
	}
	// 计算 20230105 与 20230110 芯片成分数：
	// 20230105 芯片在市：300001,2,3,5,6（300004 要到 20230110 才上市）→ 5 只；
	// 20230110 芯片在市：300001,2,3 + 300004（300006 已改军工、300005 已退市）→ 4 只。
	byDate := map[string]int{}
	for _, e := range events {
		if e.Industry == "芯片" {
			byDate[e.Date] = e.Constituents
		}
	}
	if byDate["20230105"] != 5 {
		t.Fatalf("20230105 芯片成分=%d 期望 5（%v）", byDate["20230105"], byDate)
	}
	if byDate["20230110"] != 4 {
		t.Fatalf("20230110 芯片成分=%d 期望 4（%v）", byDate["20230110"], byDate)
	}
	// 退市日当日 300005 不在池：军工 20230109 成分不含 300005。
	cons, err := db.IndustryConstituentsPIT("军工", "20230109")
	if err != nil {
		t.Fatalf("IndustryConstituentsPIT: %v", err)
	}
	for _, c := range cons {
		if c == "300005.SZ" {
			t.Fatalf("退市日 300005 仍在军工成分: %v", cons)
		}
	}
}
