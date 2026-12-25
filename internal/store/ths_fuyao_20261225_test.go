// ths_fuyao_20261225_test.go — 福耀（fuyao）新增表的迁移、幂等 upsert 与查询辅助测试。
//
// 口径（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.2）：
//   - 所有新表由 store.Open 的幂等迁移建立；
//   - 所有写入走固定列 INSERT OR REPLACE，重复导入行数不变；
//   - null 保持 NULL，不补 0；查询带明确日期/tag 条件，不跨日。
package store

import (
	"testing"
)

// strPtrStore 返回字符串指针副本（测试构造 nullable 字段用）。
func strPtrStore(s string) *string { return &s }

// i64PtrStore 返回 int64 指针副本。
func i64PtrStore(v int64) *int64 { return &v }

// f64PtrStore 返回 float64 指针副本。
func f64PtrStore(v float64) *float64 { return &v }

// TestFuyaoStoreMigrateTables 验证 store.Open 迁移建出全部福耀新增表。
func TestFuyaoStoreMigrateTables(t *testing.T) {
	db := testDB(t)
	want := []string{
		"ths_tickers", "ths_index_catalog", "ths_index_members",
		"ths_fin_income", "ths_fin_balance", "ths_fin_cashflow",
		"ths_notice", "ths_flash",
		"ths_stock_news_detail", "ths_stock_news_daily", "ths_stock_news_risk",
		"ths_limit_up_stats_daily", "ths_hot_rank_daily", "ths_hot_rank_trend",
		"ths_auction_research", "ths_auction_benchmark",
	}
	for _, table := range want {
		var name string
		err := db.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil {
			t.Fatalf("缺表 %s: %v", table, err)
		}
	}
}

// TestFuyaoStoreUpsertsIdempotent 验证各表重复 upsert 行数不变且 null 保持 NULL。
func TestFuyaoStoreUpsertsIdempotent(t *testing.T) {
	db := testDB(t)

	// 批次 A：tickers / catalog / members
	tickers := []ThsTickerRow{
		{TsCode: "600519.SH", Ticker: strPtrStore("600519"), Name: strPtrStore("贵州茅台"),
			Exchange: strPtrStore("SH"), AssetType: strPtrStore("a-share"), Currency: strPtrStore("CNY"),
			ListDate: strPtrStore("2001-08-27"), FetchedDay: strPtrStore("20261225")},
		{TsCode: "300750.SZ", Ticker: strPtrStore("300750"), Name: strPtrStore("宁德时代"),
			Exchange: strPtrStore("SZ"), AssetType: strPtrStore("index"), Currency: strPtrStore("CNY"),
			FetchedDay: strPtrStore("20261225")},
	}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsTickers(tickers); err != nil || n != 2 {
			t.Fatalf("UpsertThsTickers round=%d n=%d err=%v", i, n, err)
		}
	}
	if got, _ := db.ThsTickersTsCodes(""); len(got) != 2 {
		t.Fatalf("tickers 行数应保持 2，got=%v", got)
	}
	// 显式 null 不补 0：读回 end_date 是 NULL。
	var nullCols int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM ths_tickers WHERE end_date IS NULL AND last_trade_date IS NULL`).
		Scan(&nullCols); err != nil || nullCols != 2 {
		t.Fatalf("null 列应保持 NULL, count=%d err=%v", nullCols, err)
	}

	catalog := []ThsIndexCatalogRow{
		{Day: "20261225", ThsCode: "881101", Name: strPtrStore("白酒"), Tag: "industry",
			FetchedDay: strPtrStore("20261225")},
	}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsIndexCatalog(catalog); err != nil || n != 1 {
			t.Fatalf("UpsertThsIndexCatalog round=%d n=%d err=%v", i, n, err)
		}
	}
	var catCount int
	_ = db.db.QueryRow(`SELECT COUNT(*) FROM ths_index_catalog`).Scan(&catCount)
	if catCount != 1 {
		t.Fatalf("index_catalog 应保持 1 行，got=%d", catCount)
	}

	members := []ThsIndexMemberRow{
		{Day: "20261225", IndexCode: "881101", IndexName: strPtrStore("白酒"),
			Tag: strPtrStore("industry"), StockCode: "600519.SH",
			StockName: strPtrStore("贵州茅台"), FetchedDay: strPtrStore("20261225")},
	}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsIndexMembers(members); err != nil || n != 1 {
			t.Fatalf("UpsertThsIndexMembers round=%d n=%d err=%v", i, n, err)
		}
	}

	// 批次 B：三大报表 / 公告 / 快讯 / 新闻聚合 / 风险
	inc := []ThsFinIncomeRow{{TsCode: "600519.SH", PeriodEnd: "2026-09-30",
		ReportDateMs: i64PtrStore(1793001600000), OperatingIncome: f64PtrStore(100.0),
		FetchedDay: strPtrStore("20261225")}}
	bal := []ThsFinBalanceRow{{TsCode: "600519.SH", PeriodEnd: "2026-09-30",
		ReportDateMs: i64PtrStore(1793001600000), AssetsTotal: f64PtrStore(500.0),
		FetchedDay: strPtrStore("20261225")}}
	cf := []ThsFinCashflowRow{{TsCode: "600519.SH", PeriodEnd: "2026-09-30",
		ReportDateMs: i64PtrStore(1793001600000), ActCashFlowNet: f64PtrStore(30.0),
		FetchedDay: strPtrStore("20261225")}}
	notice := []ThsNoticeRow{{TsCode: strPtrStore("600519.SH"), Seq: "seq-1",
		NoticeDay: strPtrStore("20261224"), Title: strPtrStore("公告"),
		FetchedDay: strPtrStore("20261225")}}
	flash := []ThsFlashRow{{ID: "flash-1", Title: strPtrStore("快讯"),
		FetchedDay: strPtrStore("20261225")}}
	detail := []ThsStockNewsDetailRow{{Day: "20261225", TsCode: "600519.SH",
		FetchedDay: strPtrStore("20261225")}}
	newsDaily := []ThsStockNewsDailyRow{{Day: "20261225", TsCode: "600519.SH",
		NoticeCnt: i64PtrStore(1), FlashCnt: i64PtrStore(2), NegCnt: i64PtrStore(0),
		Src: strPtrStore("his_news")}}
	risk := []ThsStockNewsRiskRow{{Day: "20261225", TsCode: "600519.SH", AbsScore: 0.8,
		Src: "llm", FetchedDay: "20261225"}}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsFinIncome(inc); err != nil || n != 1 {
			t.Fatalf("UpsertThsFinIncome n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsFinBalance(bal); err != nil || n != 1 {
			t.Fatalf("UpsertThsFinBalance n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsFinCashflow(cf); err != nil || n != 1 {
			t.Fatalf("UpsertThsFinCashflow n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsNotice(notice); err != nil || n != 1 {
			t.Fatalf("UpsertThsNotice n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsFlash(flash); err != nil || n != 1 {
			t.Fatalf("UpsertThsFlash n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsStockNewsDetail(detail); err != nil || n != 1 {
			t.Fatalf("UpsertThsStockNewsDetail n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsStockNewsDaily(newsDaily); err != nil || n != 1 {
			t.Fatalf("UpsertThsStockNewsDaily n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsStockNewsRisk(risk); err != nil || n != 1 {
			t.Fatalf("UpsertThsStockNewsRisk n=%d err=%v", n, err)
		}
	}

	// 批次 C：涨停统计 / 热榜日 / 热榜趋势
	stats := ThsLimitUpStatsRow{TradeDate: "20261224", SealRate: f64PtrStore(0.72),
		PromoTwo: f64PtrStore(0.3), FetchedDay: strPtrStore("20261225")}
	for i := 0; i < 2; i++ {
		if _, err := db.UpsertThsLimitUpStatsDaily(stats); err != nil {
			t.Fatalf("UpsertThsLimitUpStatsDaily err=%v", err)
		}
	}
	hot := []ThsHotRankRow{{Day: "20261224", TsCode: "600519.SH", Source: "hot24", Rank: 3,
		RankChange: i64PtrStore(2), FetchedDay: strPtrStore("20261225")}}
	trend := []ThsHotRankTrendRow{{TsCode: "600519.SH", Day: "20261224", Rank: 3,
		FetchedDay: strPtrStore("20261225")}}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsHotRankDaily(hot); err != nil || n != 1 {
			t.Fatalf("UpsertThsHotRankDaily n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsHotRankTrend(trend); err != nil || n != 1 {
			t.Fatalf("UpsertThsHotRankTrend n=%d err=%v", n, err)
		}
	}

	// 批次 D：竞价研究表
	auction := []ThsAuctionResearchRow{{Day: "20261225", TsCode: "600519.SH",
		WarnType: "limit_up", WarnTimestamp: 1793000000000,
		Explain: strPtrStore("explain"), FetchedDay: strPtrStore("20261225")}}
	bench := []ThsAuctionBenchmarkRow{{Day: "20261225", TsCode: "600519.SH",
		AuctionPct: f64PtrStore(1.2), DateMs: i64PtrStore(1793000000000),
		FetchedDay: strPtrStore("20261225")}}
	for i := 0; i < 2; i++ {
		if n, err := db.UpsertThsAuctionResearch(auction); err != nil || n != 1 {
			t.Fatalf("UpsertThsAuctionResearch n=%d err=%v", n, err)
		}
		if n, err := db.UpsertThsAuctionBenchmark(bench); err != nil || n != 1 {
			t.Fatalf("UpsertThsAuctionBenchmark n=%d err=%v", n, err)
		}
	}

	// 全表行数复核：重复导入后每表仍恰 1 行。
	for _, table := range []string{
		"ths_tickers", "ths_index_catalog", "ths_index_members",
		"ths_fin_income", "ths_fin_balance", "ths_fin_cashflow",
		"ths_notice", "ths_flash", "ths_stock_news_detail", "ths_stock_news_daily",
		"ths_stock_news_risk", "ths_limit_up_stats_daily", "ths_hot_rank_daily",
		"ths_hot_rank_trend", "ths_auction_research", "ths_auction_benchmark",
	} {
		want := 1
		if table == "ths_tickers" {
			want = 2
		}
		var got int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s 行数 want=%d got=%d err=%v", table, want, got, err)
		}
	}
}

// TestFuyaoStoreReadHelpers 验证带日期/tag/阈值条件的查询辅助不跨日。
func TestFuyaoStoreReadHelpers(t *testing.T) {
	db := testDB(t)
	if _, err := db.UpsertThsTickers([]ThsTickerRow{
		{TsCode: "600519.SH", AssetType: strPtrStore("a-share")},
		{TsCode: "300750.SZ", AssetType: strPtrStore("index")},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ThsTickersTsCodes("a-share")
	if err != nil || len(got) != 1 || got[0] != "600519.SH" {
		t.Fatalf("ThsTickersTsCodes 过滤异常: %v err=%v", got, err)
	}
	all, err := db.ThsTickersTsCodes("")
	if err != nil || len(all) != 2 {
		t.Fatalf("ThsTickersTsCodes 全量异常: %v err=%v", all, err)
	}

	if _, err := db.UpsertThsStockNewsRisk([]ThsStockNewsRiskRow{
		{Day: "20261225", TsCode: "600519.SH", AbsScore: 0.8, Src: "llm", FetchedDay: "20261225"},
		{Day: "20261225", TsCode: "000001.SZ", AbsScore: 0.2, Src: "llm", FetchedDay: "20261225"},
		{Day: "20261224", TsCode: "300750.SZ", AbsScore: 0.9, Src: "llm", FetchedDay: "20261224"},
	}); err != nil {
		t.Fatal(err)
	}
	risks, err := db.ThsStockNewsRiskOnDay("20261225", 0.5)
	if err != nil || len(risks) != 1 || risks[0].TsCode != "600519.SH" {
		t.Fatalf("ThsStockNewsRiskOnDay 精确日/阈值异常: %+v err=%v", risks, err)
	}
	risks, err = db.ThsStockNewsRiskOnDay("20261225", 0.0)
	if err != nil || len(risks) != 2 {
		t.Fatalf("阈值 0 也不得跨日: %+v err=%v", risks, err)
	}

	if _, err := db.UpsertThsIndexMembers([]ThsIndexMemberRow{
		{Day: "20261225", IndexCode: "881101", Tag: strPtrStore("industry"), StockCode: "600519.SH"},
		{Day: "20261225", IndexCode: "885001", Tag: strPtrStore("cn_concept"), StockCode: "600519.SH"},
		{Day: "20261224", IndexCode: "881101", Tag: strPtrStore("industry"), StockCode: "000001.SZ"},
	}); err != nil {
		t.Fatal(err)
	}
	ind, err := db.ThsIndexMembersOnDay("20261225", "industry")
	if err != nil || len(ind) != 1 || ind[0].IndexCode != "881101" {
		t.Fatalf("ThsIndexMembersOnDay tag/日过滤异常: %+v err=%v", ind, err)
	}
}
