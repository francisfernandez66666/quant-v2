package store

import (
	"strings"
	"testing"
)

func adjDailyCols() []string {
	return []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "pct_chg", "vol", "amount", "source"}
}

func isoDailyRow(code, date string, close, preClose, pctChg float64, source string) map[string]any {
	return map[string]any{
		"ts_code": code, "trade_date": date, "open": close, "high": close, "low": close,
		"close": close, "pre_close": preClose, "pct_chg": pctChg, "vol": 100, "amount": 1000, "source": source,
	}
}

// TestAuditExplicitIsolationFakeFlatAndNormalFlat 假平盘 pre_close 归入显式隔离而非
// cross-source bad；正常平盘与真实除权（含 pct_chg=0 的真实事件）不得误伤。
func TestAuditExplicitIsolationFakeFlatAndNormalFlat(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{9.93, 10.16}),
		nil, "adj-iso-fakeflat")
	// daily 假平盘：close=pre_close=10.16，pct_chg=0，但 stage 前收=9.93 且无事件/因子未变。
	if _, err := db.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 9.93, 9.93, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260106", 10.16, 10.16, 0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	// 旧口径（无隔离）：误判 cross_source_mismatch → fail。
	legacy, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("legacy audit: %v", err)
	}
	if legacy.BadRows != 1 || legacy.Verdict != "fail" {
		t.Fatalf("legacy 口径应把假平盘判 bad: %+v", legacy)
	}
	// option-a 显式隔离：归入 fake_flat_pre_close，bad=0/verdict=ok 且不计 verified。
	rep, err := db.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("explicit isolation audit: %v", err)
	}
	if rep.Verdict != "ok" || rep.BadRows != 0 || rep.UnverifiedRows != 0 || rep.IsolatedRows != 1 {
		t.Fatalf("fake flat 应隔离且不改 verdict: %+v", rep)
	}
	found := false
	for _, rule := range rep.IsolationRules {
		if rule.Rule == AdjIsolationRuleFakeFlatPreClose && rule.Count == 1 && len(rule.Samples) == 1 {
			found = true
		}
	}
	if !found || rep.IsolationPolicy != AdjIsolationPolicyOptionA {
		t.Fatalf("缺 fake_flat_pre_close 显式隔离清单: %+v", rep)
	}
	if rep.CrossCheckedRows != 0 || rep.InternalVerifiedRows != rep.CheckedRows-rep.IsolatedRows {
		t.Fatalf("隔离行不得计入已验证: checked=%d cross=%d verified=%d isolated=%d",
			rep.CheckedRows, rep.CrossCheckedRows, rep.InternalVerifiedRows, rep.IsolatedRows)
	}

	// 正常平盘：pre_close == prev close，不得隔离。
	db2 := openTestDB(t)
	seedStoreThs(t, db2,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10}),
		nil, "adj-iso-normalflat")
	if _, err := db2.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260106", 10, 10, 0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily normal flat: %v", err)
	}
	rep2, err := db2.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("normal flat audit: %v", err)
	}
	if rep2.Verdict != "ok" || rep2.IsolatedRows != 0 || rep2.CrossCheckedRows != 1 || rep2.BadRows != 0 {
		t.Fatalf("正常平盘不得隔离: %+v", rep2)
	}

	// 真实除权日（pct_chg=0 但存在有效分红事件且因子变化）：不得当作假平盘隔离。
	db3 := openTestDB(t)
	seedStoreThs(t, db3,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 9}),
		[]ThsAdjEvent{{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}},
		"adj-iso-realex")
	if _, err := db3.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260106", 9, 9, 0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily real ex: %v", err)
	}
	rep3, err := db3.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("real ex audit: %v", err)
	}
	if rep3.Verdict != "ok" || rep3.IsolatedRows != 0 || rep3.BadRows != 0 {
		t.Fatalf("真实除权日不得误隔离: %+v", rep3)
	}
}

// TestAuditExplicitIsolationDegradedAndOutOfCoverage 降级源隔离、池外码登记与
// detail_json/视图可查询。
func TestAuditExplicitIsolationDegradedAndOutOfCoverage(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		nil, "adj-iso-degraded")
	if _, err := db.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260106", 10.2, 10, 2.0, "sina_degraded"),
		// 池外旧码（不在 ths_daily/因子覆盖内）应登记但不得干扰 verdict。
		isoDailyRow("000016.SZ", "20260106", 2.5, 2.4, 4.0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	// 默认旧口径保持 degraded ⇒ unverified=1/warn。
	legacy, err := db.AuditThsAdjFactor(nil, "20260101", "20260131", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("legacy audit: %v", err)
	}
	if legacy.UnverifiedRows != 1 || legacy.Verdict != "warn" {
		t.Fatalf("默认口径必须保持 degraded⇒unverified/warn: %+v", legacy)
	}
	rep, err := db.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("explicit audit: %v", err)
	}
	if rep.Verdict != "ok" || rep.UnverifiedRows != 0 || rep.IsolatedRows != 1 || rep.OutOfCoverageCodes != 1 {
		t.Fatalf("显式隔离/池外登记 mismatch: %+v", rep)
	}
	if len(rep.IsolationRules) != 1 || rep.IsolationRules[0].Rule != AdjIsolationRuleDegradedSource {
		t.Fatalf("缺 degraded_source 清单: %+v", rep.IsolationRules)
	}
	if len(rep.OutOfCoverageSamples) != 1 || rep.OutOfCoverageSamples[0] != "000016.SZ" {
		t.Fatalf("池外码样本 mismatch: %+v", rep.OutOfCoverageSamples)
	}
	id, err := db.RecordAuditRun(rep, "full")
	if err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	rows, err := db.QueryRows(`SELECT detail_json FROM ths_adj_audit_runs WHERE run_id=?`, id)
	if err != nil || len(rows) != 1 {
		t.Fatalf("query detail_json: %v rows=%d", err, len(rows))
	}
	detail := rows[0]["detail_json"].(string)
	for _, k := range []string{"isolation_policy", "degraded_source", "out_of_coverage_codes"} {
		if !strings.Contains(detail, k) {
			t.Fatalf("detail_json 缺 %s: %s", k, detail)
		}
	}
	byScope, err := db.LatestAdjAuditByScope()
	if err != nil {
		t.Fatalf("LatestAdjAuditByScope: %v", err)
	}
	v, ok := byScope["full"]
	if !ok || v.IsolatedRows != 1 || v.OutOfCoverageCodes != 1 || len(v.IsolationRules) != 1 {
		t.Fatalf("审计视图未暴露隔离清单: %+v ok=%v", v, ok)
	}
}

// TestAuditNoopEventDoesNotBadCode 全零无操作事件在事件表/hash 保留但不再触发
// bad_rows/bad_codes（missing_event_change）；有效事件缺失仍必须 fail。
func TestAuditNoopEventDoesNotBadCode(t *testing.T) {
	db := openTestDB(t)
	noop := []ThsAdjEvent{{TsCode: "000001.SZ", ExDate: "20260106"}}
	seedStoreThs(t, db,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10}),
		noop, "adj-noop-001")
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_events WHERE ts_code='000001.SZ' AND ex_date='20260106'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("全零事件必须保留在事件表: n=%d err=%v", n, err)
	}
	dv, err := db.ActiveDataVersion("ths_adj_factor")
	if err != nil {
		t.Fatalf("ActiveDataVersion: %v", err)
	}
	wantHash, err := ThsAdjEventsHash(noop)
	if err != nil || dv.EventsHash != wantHash || dv.EventsHash == "" {
		t.Fatalf("全零事件必须计入 events_hash: got=%s want=%s err=%v", dv.EventsHash, wantHash, err)
	}
	rep, err := db.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit noop: %v", err)
	}
	if rep.BadRows != 0 || rep.BadCodes != 0 || rep.Verdict != "ok" {
		t.Fatalf("全零事件不应报 missing_event_change: %+v", rep)
	}

	// 有效事件但因子未变（真实缺失）仍必须 fail。
	db2 := openTestDB(t)
	seedStoreThs(t, db2,
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10}),
		[]ThsAdjEvent{{TsCode: "000001.SZ", ExDate: "20260106", Dividend: 1}}, "adj-noop-002")
	if _, err := db2.db.Exec(`UPDATE ths_adj_factor SET factor=1.0 WHERE ts_code='000001.SZ' AND trade_date='20260106'`); err != nil {
		t.Fatalf("tamper factor: %v", err)
	}
	rep2, err := db2.AuditThsAdjFactor(nil, "", "", AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit real event: %v", err)
	}
	if rep2.BadRows == 0 || rep2.BadCodes == 0 || rep2.Verdict != "fail" {
		t.Fatalf("有效事件缺失必须 fail: %+v", rep2)
	}
}

// TestAuditExplicitIsolationBseStaleAndPlanBasis 北交所未调整前收事件日、
// 陈旧 daily 收盘行、owner 确认的方案口径差异逐只清单显式隔离，且影子隔离清单一致。
func TestAuditExplicitIsolationBseStaleAndPlanBasis(t *testing.T) {
	// 1) 北交所 .BJ 事件日 daily.pre_close 未按除权参考价调整（等于前收、pct_chg 原始涨跌）。
	dbBse := openTestDB(t)
	seedStoreThs(t, dbBse,
		adjTestRows("920001.BJ", []string{"20260105", "20260106"}, []float64{10, 10.5}),
		[]ThsAdjEvent{{TsCode: "920001.BJ", ExDate: "20260106", Dividend: 1}}, "adj-iso-bse")
	if _, err := dbBse.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("920001.BJ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("920001.BJ", "20260106", 10.5, 10, 5.0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily bse: %v", err)
	}
	repBse, err := dbBse.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit bse: %v", err)
	}
	if repBse.Verdict != "ok" || repBse.BadRows != 0 || repBse.IsolatedRows != 1 || len(repBse.IsolationRules) != 1 ||
		repBse.IsolationRules[0].Rule != AdjIsolationRuleBseUnadjustedPreClose {
		t.Fatalf("北交所未调整前收应显式隔离: %+v", repBse)
	}
	if err := dbBse.AuditShadow(&repBse, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("shadow bse: %v", err)
	}
	if repBse.ShadowStatus != "ok" || repBse.ShadowExDateMismatches != 0 || repBse.ShadowIsolatedRows != 1 ||
		len(repBse.ShadowIsolationRules) != 1 || repBse.ShadowIsolationRules[0].Rule != AdjIsolationRuleBseUnadjustedPreClose {
		t.Fatalf("北交所未调整前收影子隔离 mismatch: %+v", repBse)
	}

	// 2) 陈旧 daily 行：无事件/因子未变/pct_chg=0/pre_close=前收，但 daily.close 低于 stage 收盘。
	dbStale := openTestDB(t)
	seedStoreThs(t, dbStale,
		adjTestRows("920079.BJ", []string{"20260105", "20260106"}, []float64{13.57, 14.01}),
		nil, "adj-iso-stale")
	if _, err := dbStale.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("920079.BJ", "20260105", 13.57, 13.57, 0, "tushare"),
		isoDailyRow("920079.BJ", "20260106", 13.57, 13.57, 0, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily stale: %v", err)
	}
	repStale, err := dbStale.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit stale: %v", err)
	}
	if repStale.Verdict != "ok" || repStale.BadRows != 0 || repStale.IsolatedRows != 1 || len(repStale.IsolationRules) != 1 ||
		repStale.IsolationRules[0].Rule != AdjIsolationRuleStaleDailyClose {
		t.Fatalf("陈旧 daily 行应显式隔离: %+v", repStale)
	}
	if err := dbStale.AuditShadow(&repStale, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("shadow stale: %v", err)
	}
	if repStale.ShadowStatus != "ok" || repStale.ShadowIsolatedRows != 1 ||
		len(repStale.ShadowIsolationRules) != 1 || repStale.ShadowIsolationRules[0].Rule != AdjIsolationRuleStaleDailyClose {
		t.Fatalf("陈旧 daily 行影子隔离 mismatch: %+v", repStale)
	}

	// 3) 方案比例 vs 交易所除权参考价口径差异（显式逐只清单）：只隔离清单内行，
	// 清单外真实 mismatch 仍必须 fail。
	dbPlan := openTestDB(t)
	seedStoreThs(t, dbPlan,
		adjTestRows("600734.SH", []string{"20220214", "20220215"}, []float64{2.86, 1.29}),
		[]ThsAdjEvent{{TsCode: "600734.SH", ExDate: "20220215", BonusRatio: 2.5}}, "adj-iso-plan")
	if _, err := dbPlan.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("600734.SH", "20220214", 2.86, 2.86, 0, "tushare"),
		isoDailyRow("600734.SH", "20220215", 1.29, 1.23, 4.878, "baostock"),
	}); err != nil {
		t.Fatalf("seed daily plan: %v", err)
	}
	repPlan, err := dbPlan.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20220101", "20221231", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit plan: %v", err)
	}
	if repPlan.Verdict != "ok" || repPlan.BadRows != 0 || repPlan.IsolatedRows != 1 || len(repPlan.IsolationRules) != 1 ||
		repPlan.IsolationRules[0].Rule != AdjIsolationRulePlanBasisPreCloseDiff {
		t.Fatalf("清单内方案口径差异应显式隔离: %+v", repPlan)
	}
	if err := dbPlan.AuditShadow(&repPlan, nil, "20220101", "20221231", ShadowOptions{}); err != nil {
		t.Fatalf("shadow plan: %v", err)
	}
	if repPlan.ShadowStatus != "ok" || repPlan.ShadowIsolatedRows != 1 ||
		len(repPlan.ShadowIsolationRules) != 1 || repPlan.ShadowIsolationRules[0].Rule != AdjIsolationRulePlanBasisPreCloseDiff {
		t.Fatalf("方案口径差异影子隔离 mismatch: %+v", repPlan)
	}

	// 同一形态但不在逐只清单内的代码仍必须判 bad/fail（不得放宽阈值）。
	dbOther := openTestDB(t)
	seedStoreThs(t, dbOther,
		adjTestRows("600735.SH", []string{"20220214", "20220215"}, []float64{2.86, 1.29}),
		[]ThsAdjEvent{{TsCode: "600735.SH", ExDate: "20220215", BonusRatio: 2.5}}, "adj-iso-plan-other")
	if _, err := dbOther.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("600735.SH", "20220214", 2.86, 2.86, 0, "tushare"),
		isoDailyRow("600735.SH", "20220215", 1.29, 1.23, 4.878, "baostock"),
	}); err != nil {
		t.Fatalf("seed daily plan other: %v", err)
	}
	repOther, err := dbOther.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20220101", "20221231", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit plan other: %v", err)
	}
	if repOther.Verdict != "fail" || repOther.BadRows == 0 || repOther.IsolatedRows != 0 {
		t.Fatalf("清单外 mismatch 必须 fail: %+v", repOther)
	}
}

// TestAuditShadowStageAlignedAndExplicitIsolation 影子对账按 t.Daily 前一交易行对齐、
// 限定覆盖码，降级源/pct_chg 不可信/假平盘显式隔离，真实除权日不一致仍 mismatch。
func TestAuditShadowStageAlignedAndExplicitIsolation(t *testing.T) {
	db := openTestDB(t)
	seedStoreThs(t, db, append(
		adjTestRows("000001.SZ", []string{"20260105", "20260106", "20260107"}, []float64{10, 10.2, 10.3}),
		append(
			adjTestRows("000002.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
			adjTestRows("000003.SZ", []string{"20260105", "20260106"}, []float64{9.93, 10.16})...,
		)...,
	), nil, "adj-shadow-stage")

	// 000001.SZ：daily 缺 20260106；20260107 的 pre_close=10.2 与 stage 前收 10.2 对齐，
	// 不得因 daily 自己的前一行 10 误判除权日。
	// 000002.SZ：真实隐含除权日（pre_close=9.0 vs stage 前收 10）且无事件/因子变化 → mismatch。
	// 000003.SZ：假平盘 pre_close=10.16（pct_chg=0/close=pre_close/无事件/因子未变）→ 隔离。
	// 000099.SZ：池外旧码，影子不纳入。
	if _, err := db.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260107", 10.3, 10.2, 10.3/10.2*100-100, "tushare"),
		isoDailyRow("000002.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000002.SZ", "20260106", 9.2, 9.0, 2.22, "baostock"),
		isoDailyRow("000003.SZ", "20260105", 9.93, 9.93, 0, "tushare"),
		isoDailyRow("000003.SZ", "20260106", 10.16, 10.16, 0, "tushare"),
		isoDailyRow("000099.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000099.SZ", "20260106", 11, 10, 10, "tushare"),
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	rep, err := db.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := db.AuditShadow(&rep, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("AuditShadow: %v", err)
	}
	if rep.ShadowStatus != "mismatch" || rep.ShadowExDateMismatches != 1 || rep.ShadowCheckedRows != 1 {
		t.Fatalf("应仅 000002.SZ 真实除权日 mismatch: %+v", rep)
	}
	if len(rep.ShadowSamples) != 1 || rep.ShadowSamples[0].TsCode != "000002.SZ" {
		t.Fatalf("影子样本 mismatch: %+v", rep.ShadowSamples)
	}
	fakeFlat := false
	for _, r := range rep.ShadowIsolationRules {
		if r.Rule == AdjIsolationRuleFakeFlatPreClose && r.Count == 1 {
			fakeFlat = true
		}
	}
	if rep.ShadowIsolatedRows != 1 || !fakeFlat {
		t.Fatalf("假平盘影子隔离清单缺失: isolated=%d rules=%+v", rep.ShadowIsolatedRows, rep.ShadowIsolationRules)
	}

	// 降级源 + pct_chg 不可信（pct_chg=0 且 close≠pre_close）也应隔离而非 mismatch。
	db2 := openTestDB(t)
	seedStoreThs(t, db2, append(
		adjTestRows("000001.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
		append(
			adjTestRows("000002.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2}),
			adjTestRows("000003.SZ", []string{"20260105", "20260106"}, []float64{10, 10.2})...,
		)...,
	), nil, "adj-shadow-iso2")
	if _, err := db2.InsertRows("daily", adjDailyCols(), []map[string]any{
		isoDailyRow("000001.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000001.SZ", "20260106", 10.2, 9.0, 2.0, "sina_degraded"),
		isoDailyRow("000002.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000002.SZ", "20260106", 10.2, 10.2, 0, "tushare"), // pct_chg=0 close≠pre_close? close==pre_close，无事件 => fake flat? pre_close=10.2 vs prev 10 => fake flat
		isoDailyRow("000003.SZ", "20260105", 10, 10, 0, "tushare"),
		isoDailyRow("000003.SZ", "20260106", 10.2, 10.2, 0, "tushare"), // fake flat
	}); err != nil {
		t.Fatalf("seed daily 2: %v", err)
	}
	// 将 000002.SZ 改成 pct_chg=0 但 close≠pre_close（pct_chg_zero_close_diff）。
	if _, err := db2.db.Exec(`UPDATE daily SET close=10.2, pre_close=10.0, pct_chg=0 WHERE ts_code='000002.SZ' AND trade_date='20260106'`); err != nil {
		t.Fatalf("update daily 2: %v", err)
	}
	rep2, err := db2.AuditThsAdjTablesWithOptions(FormalAdjAuditTables, nil, "20260101", "20260131", AdjSanityTolerance,
		AdjAuditOptions{ExplicitIsolation: true})
	if err != nil {
		t.Fatalf("audit 2: %v", err)
	}
	if err := db2.AuditShadow(&rep2, nil, "20260101", "20260131", ShadowOptions{}); err != nil {
		t.Fatalf("AuditShadow 2: %v", err)
	}
	if rep2.ShadowStatus != "ok" || rep2.ShadowExDateMismatches != 0 || rep2.ShadowCheckedRows != 0 {
		t.Fatalf("降级/不可信行不应产生影子 mismatch: %+v", rep2)
	}
	seen := map[string]int{}
	for _, r := range rep2.ShadowIsolationRules {
		seen[r.Rule] = r.Count
	}
	if seen[AdjIsolationRuleDegradedSource] != 1 || seen[AdjIsolationRulePctChgZeroCloseDiff] != 1 || seen[AdjIsolationRuleFakeFlatPreClose] != 1 {
		t.Fatalf("影子隔离规则计数 mismatch: %+v", seen)
	}
}
