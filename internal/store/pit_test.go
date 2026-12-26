package store

import (
	"errors"
	"strings"
	"testing"
)

// TestStockMetaStatsCoverage 锁定覆盖率读数口径（分母/分子、缺 list/delist 计数、空表）。
func TestStockMetaStatsCoverage(t *testing.T) {
	db := testDB(t)

	// 空表：覆盖率必须为 0，不得把空表伪装成 100%。
	basic, err := db.StockMetaStats()
	if err != nil {
		t.Fatalf("StockMetaStats empty: %v", err)
	}
	if basic.Total != 0 || basic.WithList != 0 || basic.WithDelist != 0 {
		t.Fatalf("空表计数应全 0，实得 %+v", basic)
	}
	if basic.ListCoverage() != 0 || basic.DelistCoverage() != 0 {
		t.Fatalf("空表覆盖率应 0，实得 list=%.4f delist=%.4f", basic.ListCoverage(), basic.DelistCoverage())
	}
	pit, err := db.StockMetaPITStats("20250101")
	if err != nil {
		t.Fatalf("StockMetaPITStats empty: %v", err)
	}
	if pit.MissingList != 0 || pit.MissingDelist != 0 || pit.ListedActive != 0 || pit.DelistedKnown != 0 {
		t.Fatalf("空表扩展读数应全 0，实得 %+v", pit)
	}

	// 5 行样本：1 缺 list；1 有 delist；1 疑似退市缺 delist（旧行情）；1 正常在市（近期行情）。
	if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
		{"ts_code": "600001.SH", "name": "在市", "list_date": "20180101", "delist_date": ""},
		{"ts_code": "600002.SH", "name": "已退市", "list_date": "20150101", "delist_date": "20230630"},
		{"ts_code": "600003.SH", "name": "缺上市日", "list_date": "", "delist_date": ""},
		{"ts_code": "600004.SH", "name": "疑似退市缺退市日", "list_date": "20200101", "delist_date": ""},
		{"ts_code": "600005.SH", "name": "正常在市", "list_date": "20210101", "delist_date": ""},
	}); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "600004.SH", "trade_date": "20200102"},
		{"ts_code": "600005.SH", "trade_date": "20241231"},
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	basic, err = db.StockMetaStats()
	if err != nil {
		t.Fatalf("StockMetaStats: %v", err)
	}
	if basic.Total != 5 || basic.WithList != 4 || basic.WithDelist != 1 {
		t.Fatalf("基础读数不符: %+v", basic)
	}
	if got := basic.ListCoverage(); got < 0.799 || got > 0.801 {
		t.Fatalf("ListCoverage 期望 0.8，实得 %.4f", got)
	}
	pit, err = db.StockMetaPITStats("20250101")
	if err != nil {
		t.Fatalf("StockMetaPITStats: %v", err)
	}
	if pit.Total != 5 || pit.WithList != 4 || pit.WithDelist != 1 {
		t.Fatalf("PIT 基础字段不符: %+v", pit)
	}
	if pit.MissingList != 1 || pit.MissingDelist != 1 {
		t.Fatalf("缺失计数不符（期望 MissingList=1 MissingDelist=1），实得 %+v", pit)
	}
	if pit.DelistedKnown != 1 || pit.ListedActive != 4 {
		t.Fatalf("DelistedKnown/ListedActive 不符: %+v", pit)
	}
	// list=4/5=0.8；delist 已知样本=WithDelist(1)+MissingDelist(1)=2 -> 0.5。
	if pit.ListCoverage() != basic.ListCoverage() {
		t.Fatalf("PIT ListCoverage 应与基础一致")
	}
	if got := pit.DelistCoverage(); got < 0.499 || got > 0.501 {
		t.Fatalf("DelistCoverage 期望 0.5（1/2），实得 %.4f", got)
	}
}

// TestUniverseAtPITBoundaries 锁定时点池边界与 UniverseAtWithStats 统计。
func TestUniverseAtPITBoundaries(t *testing.T) {
	db := testDB(t)
	if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
		{"ts_code": "600001.SH", "name": "list==asOf", "list_date": "20200102", "delist_date": ""},
		{"ts_code": "600002.SH", "name": "list>asOf", "list_date": "20200103", "delist_date": ""},
		{"ts_code": "600003.SH", "name": "delist==asOf", "list_date": "20190101", "delist_date": "20200102"},
		{"ts_code": "600004.SH", "name": "delist>asOf", "list_date": "20190101", "delist_date": "20200103"},
		{"ts_code": "600005.SH", "name": "list为空", "list_date": "", "delist_date": ""},
		{"ts_code": "600006.SH", "name": "delist为NULL", "list_date": "20200101"},
	}); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	codes, stats, err := db.UniverseAtWithStats("20200102")
	if err != nil {
		t.Fatalf("UniverseAtWithStats: %v", err)
	}
	want := map[string]bool{"600001.SH": true, "600004.SH": true, "600006.SH": true}
	if len(codes) != len(want) {
		t.Fatalf("时点池应 3 只，实得 %v", codes)
	}
	for _, c := range codes {
		if !want[c] {
			t.Fatalf("意外代码 %s（list>asOf / delist==asOf / list 为空必须排除）", c)
		}
	}
	if stats.InPool != 3 {
		t.Fatalf("InPool 期望 3，实得 %d", stats.InPool)
	}
	// 600004 的 delist_date 非空且 > asOf，是池内的已退市样本。
	if stats.DelistedInPool != 1 {
		t.Fatalf("DelistedInPool 期望 1（600004），实得 %d", stats.DelistedInPool)
	}
	if stats.Total != 6 || stats.WithList != 5 || stats.WithDelist != 2 {
		t.Fatalf("统计字段不符: %+v", stats)
	}
	// 现有 UniverseAt 应与新统计同口径。
	legacy, err := db.UniverseAt("20200102")
	if err != nil {
		t.Fatalf("UniverseAt: %v", err)
	}
	if len(legacy) != len(codes) {
		t.Fatalf("UniverseAt 与 UniverseAtWithStats 数量不一致: %v vs %v", legacy, codes)
	}
}

// TestPITUniverseGuardFailsOnLowCoverage 校验覆盖率/无 stocks record fail-closed。
func TestPITUniverseGuardFailsOnLowCoverage(t *testing.T) {
	t.Run("list_coverage_low", func(t *testing.T) {
		db := testDB(t)
		if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
			{"ts_code": "600001.SH", "name": "A", "list_date": "20180101", "delist_date": ""},
			{"ts_code": "600002.SH", "name": "B", "list_date": "20180101", "delist_date": ""},
			{"ts_code": "600003.SH", "name": "缺上市日", "list_date": "", "delist_date": ""},
		}); err != nil {
			t.Fatalf("seed stocks: %v", err)
		}
		err := db.PITUniverseGuard("20210101")
		if err == nil || !errors.Is(err, ErrPITUniverseIncomplete) {
			t.Fatalf("覆盖率 2/3 应返回 ErrPITUniverseIncomplete，实得 %v", err)
		}
		if !strings.Contains(err.Error(), "list_date") {
			t.Fatalf("错误应点名 list_date 覆盖不足，实得 %v", err)
		}
	})
	t.Run("daily_code_without_stocks_record", func(t *testing.T) {
		db := testDB(t)
		if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
			{"ts_code": "600001.SH", "name": "A", "list_date": "20180101", "delist_date": ""},
			{"ts_code": "600002.SH", "name": "B", "list_date": "20180101", "delist_date": ""},
		}); err != nil {
			t.Fatalf("seed stocks: %v", err)
		}
		if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
			{"ts_code": "688999.SH", "trade_date": "20210104"},
		}); err != nil {
			t.Fatalf("seed daily: %v", err)
		}
		err := db.PITUniverseGuard("20210101")
		if err == nil || !errors.Is(err, ErrPITUniverseIncomplete) {
			t.Fatalf("行情有码但 stocks 无 record 应失败，实得 %v", err)
		}
		if !strings.Contains(err.Error(), "688999.SH") {
			t.Fatalf("错误应点名缺失代码 688999.SH，实得 %v", err)
		}
	})
	t.Run("ok", func(t *testing.T) {
		db := testDB(t)
		if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
			{"ts_code": "600001.SH", "name": "A", "list_date": "20180101", "delist_date": ""},
			{"ts_code": "600002.SH", "name": "B", "list_date": "20150101", "delist_date": "20230630"},
		}); err != nil {
			t.Fatalf("seed stocks: %v", err)
		}
		if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
			{"ts_code": "600001.SH", "trade_date": "20210104"},
			{"ts_code": "600002.SH", "trade_date": "20230103"},
		}); err != nil {
			t.Fatalf("seed daily: %v", err)
		}
		if err := db.PITUniverseGuard("20210101"); err != nil {
			t.Fatalf("覆盖完整时守卫应通过，实得 %v", err)
		}
	})
}

// TestEnsureStockMetaCoverageDerivesFirstBarOnlyExplicitly 锁定显式派生 first_bar 且绝不伪造 delist。
func TestEnsureStockMetaCoverageDerivesFirstBarOnlyExplicitly(t *testing.T) {
	db := testDB(t)
	if _, err := db.InsertRows("stocks", TableColumns("stocks"), []map[string]any{
		{"ts_code": "600010.SH", "name": "daily派生", "list_date": "", "delist_date": ""},
		{"ts_code": "600011.SH", "name": "ths_daily派生", "list_date": "", "delist_date": ""},
		{"ts_code": "600012.SH", "name": "已有上市日", "list_date": "20180101", "delist_date": ""},
		{"ts_code": "600013.SH", "name": "无行情不猜", "list_date": "", "delist_date": ""},
	}); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	if _, err := db.InsertRows("daily", TableColumns("daily"), []map[string]any{
		{"ts_code": "600010.SH", "trade_date": "20200106"},
		{"ts_code": "600010.SH", "trade_date": "20200103"},
	}); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	if _, err := db.InsertRows("ths_daily", []string{"ts_code", "trade_date"}, []map[string]any{
		{"ts_code": "600011.SH", "trade_date": "20191230"},
	}); err != nil {
		t.Fatalf("seed ths_daily: %v", err)
	}

	// 1) 默认 EnsureStockMetaCoverage 不得静默推断任何日期，也不得伪造 delist_date。
	if _, err := db.EnsureStockMetaCoverage(); err != nil {
		t.Fatalf("EnsureStockMetaCoverage default: %v", err)
	}
	listDate := func(code string) (ld, ls, dd, ds string) {
		t.Helper()
		err := db.db.QueryRow(`SELECT COALESCE(list_date,''), COALESCE(list_date_source,''),
			COALESCE(delist_date,''), COALESCE(delist_date_source,'') FROM stocks WHERE ts_code=?`, code).
			Scan(&ld, &ls, &dd, &ds)
		if err != nil {
			t.Fatalf("read stocks %s: %v", code, err)
		}
		return
	}
	for _, code := range []string{"600010.SH", "600011.SH", "600013.SH"} {
		ld, ls, dd, ds := listDate(code)
		if ld != "" || ls != "" {
			t.Fatalf("默认路径不应派生 %s 的 list_date，实得 ld=%q ls=%q", code, ld, ls)
		}
		if dd != "" || ds != "" {
			t.Fatalf("绝不能伪造 %s 的 delist_date，实得 dd=%q ds=%q", code, dd, ds)
		}
	}

	// 2) 显式开启 first_bar 派生：仅填为空 list_date，source=first_bar；delist 仍为空。
	if _, err := db.EnsureStockMetaCoverage(StockMetaCoverageOptions{DeriveListDateFromFirstBar: true}); err != nil {
		t.Fatalf("EnsureStockMetaCoverage explicit: %v", err)
	}
	ld, ls, dd, ds := listDate("600010.SH")
	if ld != "20200103" || ls != "first_bar" {
		t.Fatalf("600010 应由 daily 首个交易日派生 20200103/first_bar，实得 %q/%q", ld, ls)
	}
	if dd != "" || ds != "" {
		t.Fatalf("600010 不得伪造 delist_date，实得 %q/%q", dd, ds)
	}
	ld, ls, _, _ = listDate("600011.SH")
	if ld != "20191230" || ls != "first_bar" {
		t.Fatalf("600011 应由 ths_daily 首个交易日派生 20191230/first_bar，实得 %q/%q", ld, ls)
	}
	ld, ls, dd, ds = listDate("600012.SH")
	if ld != "20180101" || ls != "" {
		t.Fatalf("已有 list_date 不得被覆盖，实得 %q/%q", ld, ls)
	}
	if dd != "" || ds != "" {
		t.Fatalf("不得伪造已有上市日股票的 delist_date，实得 %q/%q", dd, ds)
	}
	ld, ls, dd, ds = listDate("600013.SH")
	if ld != "" || ls != "" {
		t.Fatalf("无行情票不得猜 list_date，实得 %q/%q", ld, ls)
	}
	if dd != "" || ds != "" {
		t.Fatalf("600013 不得伪造 delist_date，实得 %q/%q", dd, ds)
	}
}
