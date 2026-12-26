package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// TestFinaHistoryPITBoundary 锁定 ann_date 披露日当日可得、未来不可得、缺公告日不进 PIT。
func TestFinaHistoryPITBoundary(t *testing.T) {
	db := testDB(t)
	if _, err := db.InsertRows("fina_indicator", TableColumns("fina_indicator"), []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20191231", "ann_date": "20200201", "roe": 1.0},
		{"ts_code": "600000.SH", "end_date": "20200331", "ann_date": "20200401", "roe": 2.0},
		{"ts_code": "600000.SH", "end_date": "20200630", "ann_date": "20200801", "roe": 3.0},
		{"ts_code": "600000.SH", "end_date": "20180930", "ann_date": "", "roe": 9.0},
	}); err != nil {
		t.Fatalf("seed fina_indicator: %v", err)
	}
	pts, st, err := db.FinaHistoryPITWithStats("600000.SH", "20200401")
	if err != nil {
		t.Fatalf("FinaHistoryPITWithStats: %v", err)
	}
	if len(pts) != 2 {
		t.Fatalf("asOf=20200401 应含 20191231 与 20200331(公告日==asOf)，实得 %+v", pts)
	}
	if pts[0].EndDate != "20191231" || pts[1].EndDate != "20200331" {
		t.Fatalf("PIT 点应按 end_date 升序，实得 %+v", pts)
	}
	if pts[1].AnnDate != "20200401" || pts[1].Metrics["roe"] != 2.0 {
		t.Fatalf("公告日==asOf 当日应可得且值正确，实得 %+v", pts[1])
	}
	for _, p := range pts {
		if p.EndDate == "20200630" || p.EndDate == "20180930" {
			t.Fatalf("未来报告(20200630)或空公告日(20180930)不得进入 PIT: %+v", p)
		}
	}
	if st.MissingAnnRows != 1 {
		t.Fatalf("缺 ann_date 行应计 MissingAnnRows=1，实得 %d", st.MissingAnnRows)
	}
	if st.FutureRows != 1 || st.TotalRows != 4 || st.IncludedPoints != 2 {
		t.Fatalf("统计不符: %+v", st)
	}
	// 公开 API 同口径。
	pts2, err := db.FinaHistoryPIT("600000.SH", "20200401")
	if err != nil || len(pts2) != len(pts) {
		t.Fatalf("FinaHistoryPIT 与 WithStats 不一致: len=%d err=%v", len(pts2), err)
	}
}

// TestFinaHistoryPITLatestRevision 同一报告期多条公告：取 ann_date<=asOf 中最大的一条。
// 生产表当前 PK 为 (ts_code,end_date)，本测试用无 PK 原始表模拟未来/历史存在修订行时的 Go 侧分组逻辑。
func TestFinaHistoryPITLatestRevision(t *testing.T) {
	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "rev.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TABLE fina_indicator (
		ts_code TEXT, end_date TEXT, ann_date TEXT, ann_date_source TEXT DEFAULT '',
		eps REAL, roe REAL, roe_waa REAL, roa REAL, roe_dt REAL,
		grossprofit_margin REAL, netprofit_margin REAL, debt_to_assets REAL,
		yoy_or REAL, yoy_net_profit REAL, or_yoy REAL, netprofit_yoy REAL)`); err != nil {
		t.Fatalf("create raw fina_indicator: %v", err)
	}
	for _, row := range []struct {
		end, ann string
		roe      float64
	}{
		{"20200331", "20200401", 1.0}, // 初始公告
		{"20200331", "20200410", 2.0}, // 修订（<=asOf 20200415 最新）
		{"20200331", "20200501", 3.0}, // 未来修订（不得泄漏）
		{"20191231", "20200101", 5.0},
	} {
		if _, err := raw.Exec(`INSERT INTO fina_indicator(ts_code,end_date,ann_date,roe) VALUES(?,?,?,?)`,
			"600000.SH", row.end, row.ann, row.roe); err != nil {
			t.Fatalf("insert revision: %v", err)
		}
	}
	db := &DB{db: raw}
	pts, err := db.FinaHistoryPIT("600000.SH", "20200415")
	if err != nil {
		t.Fatalf("FinaHistoryPIT: %v", err)
	}
	if len(pts) != 2 {
		t.Fatalf("应含 2 个报告期，实得 %+v", pts)
	}
	var got FinPoint
	for _, p := range pts {
		if p.EndDate == "20200331" {
			got = p
		}
	}
	if got.AnnDate != "20200410" || got.Metrics["roe"] != 2.0 {
		t.Fatalf("同报告期修订应取 <=asOf 最大 ann_date=20200410/roe=2，实得 %+v", got)
	}
	// asOf 早于修订日 -> 仍是初版。
	early, err := db.FinaHistoryPIT("600000.SH", "20200405")
	if err != nil {
		t.Fatalf("FinaHistoryPIT early: %v", err)
	}
	for _, p := range early {
		if p.EndDate == "20200331" && (p.AnnDate != "20200401" || p.Metrics["roe"] != 1.0) {
			t.Fatalf("asOf=20200405 应取初版 20200401/roe=1，实得 %+v", p)
		}
	}
}

// TestThsFinIncomePIT report_date_ms 必须固定按 UTC+8（cntime）转日，TZ=UTC 下不变。
func TestThsFinIncomePIT(t *testing.T) {
	db := testDB(t)
	// 北京 2020-04-29 00:30 = UTC 2020-04-28 16:30（UTC 与北京日期差一天，锁时区口径）。
	msCross := time.Date(2020, 4, 29, 0, 30, 0, 0, cntime.Loc).UnixMilli()
	if gotUTC := time.UnixMilli(msCross).In(time.UTC).Format("20060102"); gotUTC != "20200428" {
		t.Fatalf("测试夹具前提失败：UTC 日应 20200428，实得 %s", gotUTC)
	}
	msPrev := time.Date(2020, 4, 28, 10, 0, 0, 0, cntime.Loc).UnixMilli()
	msFuture := time.Date(2020, 10, 30, 9, 0, 0, 0, cntime.Loc).UnixMilli()
	sp := func(s string) *string { return &s }
	np := func(v float64) *float64 { return &v }
	if _, err := db.UpsertThsFinIncome([]ThsFinIncomeRow{
		{TsCode: "600519.SH", PeriodEnd: "20200331", ReportDateMs: &msCross,
			ParentHolderNetProfit: np(100), OperatingIncome: np(1000), BasicEps: np(1.5), Period: sp("Q1")},
		{TsCode: "600519.SH", PeriodEnd: "20191231", ReportDateMs: &msPrev,
			ParentHolderNetProfit: np(50), OperatingIncome: np(800)},
		{TsCode: "600519.SH", PeriodEnd: "20200630", ReportDateMs: nil,
			ParentHolderNetProfit: np(999)},
		{TsCode: "600519.SH", PeriodEnd: "20200930", ReportDateMs: &msFuture,
			ParentHolderNetProfit: np(777)},
	}); err != nil {
		t.Fatalf("seed ths_fin_income: %v", err)
	}
	// asOf=20200428：北京日历 20200429 的那条必须排除（不能按 UTC 20200428 误纳入）。
	pts, st, err := db.ThsFinIncomePITWithStats("600519.SH", "20200428")
	if err != nil {
		t.Fatalf("ThsFinIncomePITWithStats: %v", err)
	}
	if len(pts) != 1 || pts[0].EndDate != "20191231" {
		t.Fatalf("asOf=20200428 应只含 20191231，实得 %+v", pts)
	}
	if st.MissingAnnRows != 1 || st.FutureRows != 2 || st.IncludedPoints != 1 {
		t.Fatalf("统计不符（20200429 跨日行与 20200930 未来行均为 future）: %+v", st)
	}
	// asOf=20200429：北京 20200429 那条纳入，period_end 映射 end_date，report_date_ms 原值保留。
	pts, err = db.ThsFinIncomePIT("600519.SH", "20200429")
	if err != nil {
		t.Fatalf("ThsFinIncomePIT: %v", err)
	}
	if len(pts) != 2 {
		t.Fatalf("asOf=20200429 应含 2 个报告期，实得 %+v", pts)
	}
	if pts[0].EndDate != "20191231" || pts[1].EndDate != "20200331" {
		t.Fatalf("应按 end_date 升序，实得 %+v", pts)
	}
	got := pts[1]
	if got.AnnDate != "20200429" || got.Source != "ths_fin_income" || got.ReportDateMs != msCross {
		t.Fatalf("report_date_ms 转日/来源映射不符: %+v", got)
	}
	if got.Metrics["parent_holder_net_profit"] != 100 || got.Metrics["operating_income"] != 1000 || got.Metrics["basic_eps"] != 1.5 {
		t.Fatalf("指标映射不符: %+v", got.Metrics)
	}
}

// TestPITFinancialLoaderWritesAnnDate 锁定 loader 公告日规则：ann_date 优先，空则 f_ann_date，
// 两者都空保持空并计 missing（不猜日期）。
func TestPITFinancialLoaderWritesAnnDate(t *testing.T) {
	cases := []struct {
		name, ann, fAnn, wantDate, wantSrc string
	}{
		{"ann_优先", "20200430", "20200428", "20200430", "ann_date"},
		{"ann空回落f_ann", "", "20200429", "20200429", "f_ann_date"},
		{"都空不猜", "", "", "", ""},
		{"横线归一", "2020-04-30", "", "20200430", "ann_date"},
	}
	for _, c := range cases {
		d, s := NormalizeIncomeAnnDate(c.ann, c.fAnn)
		if d != c.wantDate || s != c.wantSrc {
			t.Fatalf("%s: NormalizeIncomeAnnDate(%q,%q)=(%q,%q)，期望 (%q,%q)",
				c.name, c.ann, c.fAnn, d, s, c.wantDate, c.wantSrc)
		}
	}

	db := testDB(t)
	rows := []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20191231", "ann_date": "20200430", "f_ann_date": "20200428",
			"n_income_attr_p": 11.0, "revenue": 100.0, "total_revenue": 101.0},
		{"ts_code": "600000.SH", "end_date": "20200331", "ann_date": "", "f_ann_date": "20200429",
			"n_income_attr_p": 22.0, "revenue": 200.0, "total_revenue": 201.0},
		{"ts_code": "600000.SH", "end_date": "20200630", "ann_date": "", "f_ann_date": "",
			"n_income_attr_p": 33.0, "revenue": 300.0, "total_revenue": 301.0},
	}
	n, missing, err := db.UpsertIncomeRowsPIT(rows)
	if err != nil {
		t.Fatalf("UpsertIncomeRowsPIT: %v", err)
	}
	if n != 3 || missing != 1 {
		t.Fatalf("写入行数/缺公告日计数不符: n=%d missing=%d", n, missing)
	}
	read := func(end string) (ann, src string, ni float64) {
		t.Helper()
		if err := db.db.QueryRow(`SELECT COALESCE(ann_date,''), COALESCE(ann_date_source,''), COALESCE(n_income_attr_p,0)
			FROM income WHERE ts_code=? AND end_date=?`, "600000.SH", end).Scan(&ann, &src, &ni); err != nil {
			t.Fatalf("read income %s: %v", end, err)
		}
		return
	}
	if ann, src, ni := read("20191231"); ann != "20200430" || src != "ann_date" || ni != 11.0 {
		t.Fatalf("ann_date 优先规则落库不符: ann=%q src=%q ni=%v", ann, src, ni)
	}
	if ann, src, _ := read("20200331"); ann != "20200429" || src != "f_ann_date" {
		t.Fatalf("f_ann_date 回落规则落库不符: ann=%q src=%q", ann, src)
	}
	if ann, src, _ := read("20200630"); ann != "" || src != "" {
		t.Fatalf("两者都空应留空不猜: ann=%q src=%q", ann, src)
	}
	// 标注已有 loader 行（供 main.go/baostock.go 接入时使用）。
	row := map[string]any{"ann_date": "", "f_ann_date": "20210101"}
	if miss := AnnotateIncomeRowPIT(row); miss {
		t.Fatalf("f_ann_date 非空不应计缺失")
	}
	if row["ann_date"] != "20210101" || row["ann_date_source"] != "f_ann_date" {
		t.Fatalf("AnnotateIncomeRowPIT 结果不符: %+v", row)
	}
}

// TestIncomeAnnDateMigrationIdempotent 老库 income(无 ann_date) 重复 Open 不报 duplicate column，
// 新列幂等补齐且存量行保留（ann_date 默认空串）。
func TestIncomeAnnDateMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_income.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE income (
		ts_code TEXT NOT NULL, end_date TEXT NOT NULL,
		n_income_attr_p REAL, revenue REAL, total_revenue REAL,
		PRIMARY KEY (ts_code, end_date))`); err != nil {
		t.Fatalf("create legacy income: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO income(ts_code,end_date,n_income_attr_p,revenue,total_revenue)
		VALUES('600000.SH','20191231',10,20,21)`); err != nil {
		t.Fatalf("insert legacy income: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("第 %d 次 Open（老库迁移必须幂等不报 duplicate column）: %v", i+1, err)
		}
		hasAnn, err := db.hasColumn("income", "ann_date")
		if err != nil || !hasAnn {
			t.Fatalf("第 %d 次 Open 后 income.ann_date 应存在: has=%v err=%v", i+1, hasAnn, err)
		}
		hasSrc, err := db.hasColumn("income", "ann_date_source")
		if err != nil || !hasSrc {
			t.Fatalf("第 %d 次 Open 后 income.ann_date_source 应存在: has=%v err=%v", i+1, hasSrc, err)
		}
		var ann, src string
		var ni float64
		if err := db.db.QueryRow(`SELECT COALESCE(ann_date,''), COALESCE(ann_date_source,''), COALESCE(n_income_attr_p,0)
			FROM income WHERE ts_code='600000.SH' AND end_date='20191231'`).Scan(&ann, &src, &ni); err != nil {
			t.Fatalf("第 %d 次 Open 后老行应保留: %v", i+1, err)
		}
		if ann != "" || src != "" || ni != 10 {
			t.Fatalf("老行 ann_date 应默认空串且金额保留: ann=%q src=%q ni=%v", ann, src, ni)
		}
		_ = db.Close()
	}
}
