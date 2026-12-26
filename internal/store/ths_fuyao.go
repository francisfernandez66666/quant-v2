// ths_fuyao.go — 福耀（fuyao.aicubes.cn）接入新增 ths_* 表的幂等写入/查询方法。
//
// 纪律（docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.2）：
//   - 所有写入走固定列 INSERT OR REPLACE（幂等 upsert），重复导入行数不变；
//   - null 存 NULL，不补 0；主键列为 NOT NULL；
//   - 读方法一律带日期参数，不用无日期 MAX 冒充当日。
package store

import (
	"database/sql"
	"strings"
)

// ── 批次 A：ticker 元数据 / 指数目录 / 指数成分 ──

// ThsTickerRow ths_tickers 单行。
type ThsTickerRow struct {
	TsCode          string
	Ticker          *string
	Name            *string
	Exchange        *string
	AssetType       *string
	Currency        *string
	ListDate        *string
	EndDate         *string
	LastTradeDate   *string
	LastDeliveryDay *string
	FetchedDay      *string
}

// UpsertThsTickers 幂等写入 ticker 元数据（同日重复导入行数不变）。
func (d *DB) UpsertThsTickers(rows []ThsTickerRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_tickers
		(ts_code, ticker, name, exchange, asset_type, currency, list_date, end_date,
		 last_trade_date, last_delivery_date, fetched_day) VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.Ticker, r.Name, r.Exchange, r.AssetType, r.Currency,
			r.ListDate, r.EndDate, r.LastTradeDate, r.LastDeliveryDay, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsIndexCatalogRow ths_index_catalog 单行。
type ThsIndexCatalogRow struct {
	Day        string
	ThsCode    string
	Name       *string
	Tag        string
	FetchedDay *string
}

// UpsertThsIndexCatalog 幂等写入某日某 tag 的指数目录快照。
func (d *DB) UpsertThsIndexCatalog(rows []ThsIndexCatalogRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_index_catalog
		(day, thscode, name, tag, fetched_day) VALUES (?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.ThsCode, r.Name, r.Tag, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsIndexMemberRow ths_index_members 单行。
type ThsIndexMemberRow struct {
	Day        string
	IndexCode  string
	IndexName  *string
	Tag        *string
	StockCode  string
	StockName  *string
	FetchedDay *string
}

// UpsertThsIndexMembers 幂等写入某日指数成分快照（按 (day,index_code,stock_code) 主键）。
func (d *DB) UpsertThsIndexMembers(rows []ThsIndexMemberRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_index_members
		(day, index_code, index_name, tag, stock_code, stock_name, fetched_day) VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.IndexCode, r.IndexName, r.Tag, r.StockCode, r.StockName, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ── 批次 B：三大报表 / 公告 / 快讯 / 个股新闻聚合 / 风险评分 ──

// ThsFinIncomeRow ths_fin_income 单行（金额原币元，指针保留 NULL）。
type ThsFinIncomeRow struct {
	TsCode                        string
	PeriodEnd                     string
	ReportDateMs                  *int64
	FiscalYear                    *int64
	FiscalPeriod                  *string
	Period                        *string
	Currency                      *string
	OperatingIncome               *float64
	OperatingCosts                *float64
	OperatingExpenses             *float64
	SalesFee                      *float64
	ManageFee                     *float64
	ResearchAndDevelopmentExpense *float64
	OperatingProfit               *float64
	InterestExpenses              *float64
	ProfitTotal                   *float64
	IncomeTaxExpense              *float64
	NetProfit                     *float64
	ParentHolderNetProfit         *float64
	BasicEps                      *float64
	FetchedDay                    *string
}

// UpsertThsFinIncome 幂等写入利润表。
func (d *DB) UpsertThsFinIncome(rows []ThsFinIncomeRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_fin_income
		(ts_code, period_end, report_date_ms, fiscal_year, fiscal_period, period, currency,
		 operating_income, operating_costs, operating_expenses, sales_fee, manage_fee,
		 research_and_development_expenses, operating_profit, interest_expenses, profit_total,
		 income_tax_expense, net_profit, parent_holder_net_profit, basic_eps, fetched_day)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.PeriodEnd, r.ReportDateMs, r.FiscalYear, r.FiscalPeriod,
			r.Period, r.Currency, r.OperatingIncome, r.OperatingCosts, r.OperatingExpenses,
			r.SalesFee, r.ManageFee, r.ResearchAndDevelopmentExpense, r.OperatingProfit,
			r.InterestExpenses, r.ProfitTotal, r.IncomeTaxExpense, r.NetProfit,
			r.ParentHolderNetProfit, r.BasicEps, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsFinBalanceRow ths_fin_balance 单行。
type ThsFinBalanceRow struct {
	TsCode              string
	PeriodEnd           string
	ReportDateMs        *int64
	FiscalYear          *int64
	FiscalPeriod        *string
	Period              *string
	Currency            *string
	AssetsTotal         *float64
	TotalCurrentAssets  *float64
	NonCurrentNetsTotal *float64
	Cash                *float64
	AccountsReceivable  *float64
	TotalDebt           *float64
	HolderEquityTotal   *float64
	FetchedDay          *string
}

// UpsertThsFinBalance 幂等写入资产负债表。
func (d *DB) UpsertThsFinBalance(rows []ThsFinBalanceRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_fin_balance
		(ts_code, period_end, report_date_ms, fiscal_year, fiscal_period, period, currency,
		 assets_total, total_current_assets, non_current_nets_total, cash, accounts_receivable,
		 total_debt, holder_equity_total, fetched_day) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.PeriodEnd, r.ReportDateMs, r.FiscalYear, r.FiscalPeriod,
			r.Period, r.Currency, r.AssetsTotal, r.TotalCurrentAssets, r.NonCurrentNetsTotal,
			r.Cash, r.AccountsReceivable, r.TotalDebt, r.HolderEquityTotal, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsFinCashflowRow ths_fin_cashflow 单行。
type ThsFinCashflowRow struct {
	TsCode                      string
	PeriodEnd                   string
	ReportDateMs                *int64
	FiscalYear                  *int64
	FiscalPeriod                *string
	Period                      *string
	Currency                    *string
	ActCashFlowNet              *float64
	InvestCashFlowNet           *float64
	FinancingCashFlowNet        *float64
	PayFixedAssetsEtcCash       *float64
	PayDividendsProfitsInterest *float64
	CashEquivalentsNetAddition  *float64
	FetchedDay                  *string
}

// UpsertThsFinCashflow 幂等写出现金流量表。
func (d *DB) UpsertThsFinCashflow(rows []ThsFinCashflowRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_fin_cashflow
		(ts_code, period_end, report_date_ms, fiscal_year, fiscal_period, period, currency,
		 act_cash_flow_net, invest_cash_flow_net, financing_cash_flow_net,
		 pay_fixed_assets_etc_cash, pay_dividends_profits_interest_cash,
		 cash_equivalents_net_addition, fetched_day) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.PeriodEnd, r.ReportDateMs, r.FiscalYear, r.FiscalPeriod,
			r.Period, r.Currency, r.ActCashFlowNet, r.InvestCashFlowNet, r.FinancingCashFlowNet,
			r.PayFixedAssetsEtcCash, r.PayDividendsProfitsInterest, r.CashEquivalentsNetAddition,
			r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsNoticeRow ths_notice 单行。
type ThsNoticeRow struct {
	TsCode             *string
	Seq                string
	Date               *string
	NoticeDay          *string
	Title              *string
	NoteType           *string
	PcURL              *string
	FetchedDay         *string
	DetailJSON         *string
	InterpretationJSON *string
}

// UpsertThsNotice 幂等写入公告（seq 为主键）。
func (d *DB) UpsertThsNotice(rows []ThsNoticeRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_notice
		(ts_code, seq, date, notice_day, title, note_type, pc_url, fetched_day, detail_json, interpretation_json)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.Seq, r.Date, r.NoticeDay, r.Title, r.NoteType,
			r.PcURL, r.FetchedDay, r.DetailJSON, r.InterpretationJSON)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsFlashRow ths_flash 单行。
type ThsFlashRow struct {
	ID           string
	Seq          *string
	TagID        *string
	Title        *string
	Summary      *string
	EncodedURL   *string
	TagsJSON     *string
	CreateTimeMs *int64
	UpdateTimeMs *int64
	FetchedDay   *string
}

// UpsertThsFlash 幂等写入快讯（id 为主键）。
func (d *DB) UpsertThsFlash(rows []ThsFlashRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_flash
		(id, seq, tag_id, title, summary, encoded_url, tags_json, create_time_ms, update_time_ms, fetched_day)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.ID, r.Seq, r.TagID, r.Title, r.Summary, r.EncodedURL, r.TagsJSON,
			r.CreateTimeMs, r.UpdateTimeMs, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsStockNewsDetailRow ths_stock_news_detail 单行（研究/明细）。
type ThsStockNewsDetailRow struct {
	Day          string
	TsCode       string
	TimelineJSON *string
	AnomalyJSON  *string
	FetchedDay   *string
}

// UpsertThsStockNewsDetail 幂等写入个股新闻明细。
func (d *DB) UpsertThsStockNewsDetail(rows []ThsStockNewsDetailRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_stock_news_detail
		(day, ts_code, timeline_json, anomaly_json, fetched_day) VALUES (?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.TimelineJSON, r.AnomalyJSON, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsStockNewsDailyRow ths_stock_news_daily 单行（无条目不得写行）。
type ThsStockNewsDailyRow struct {
	Day       string
	TsCode    string
	NoticeCnt *int64
	FlashCnt  *int64
	NegCnt    *int64
	Src       *string
}

// UpsertThsStockNewsDaily 幂等写入个股新闻聚合。
func (d *DB) UpsertThsStockNewsDaily(rows []ThsStockNewsDailyRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_stock_news_daily
		(day, ts_code, notice_cnt, flash_cnt, neg_cnt, src) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.NoticeCnt, r.FlashCnt, r.NegCnt, r.Src)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsStockNewsRiskRow ths_stock_news_risk 单行（abs_score/src/fetched_day 必填）。
type ThsStockNewsRiskRow struct {
	Day          string
	TsCode       string
	AbsScore     float64
	Src          string
	ModelVersion *string
	FetchedDay   string
}

// UpsertThsStockNewsRisk 幂等写入风险评分（不跨日覆盖旧日）。
func (d *DB) UpsertThsStockNewsRisk(rows []ThsStockNewsRiskRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_stock_news_risk
		(day, ts_code, abs_score, src, model_version, fetched_day) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.AbsScore, r.Src, r.ModelVersion, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ── 批次 C：涨停统计 / 热榜 ──

// ThsLimitUpStatsRow ths_limit_up_stats_daily 单行（trade_date=YYYYMMDD）。
type ThsLimitUpStatsRow struct {
	TradeDate           string
	SealRate            *float64
	OpenStockCount      *int64
	LimitUpStockCount   *int64
	TouchedLimitUpCount *int64
	BoardOne            *int64
	BoardTwo            *int64
	BoardThree          *int64
	BoardFour           *int64
	BoardFivePlus       *int64
	PromoTwo            *float64
	PromoThree          *float64
	PromoFour           *float64
	PromoFivePlus       *float64
	ExactBoardsJSON     *string
	TimestampMs         *int64
	FetchedDay          *string
}

// UpsertThsLimitUpStatsDaily 幂等写入单日涨停统计。
func (d *DB) UpsertThsLimitUpStatsDaily(r ThsLimitUpStatsRow) (int64, error) {
	res, err := d.db.Exec(`INSERT OR REPLACE INTO ths_limit_up_stats_daily
		(trade_date, seal_rate, open_stock_count, limit_up_stock_count, touched_limit_up_stock_count,
		 board_one, board_two, board_three, board_four, board_five_plus,
		 promo_two, promo_three, promo_four, promo_five_plus,
		 exact_boards_json, timestamp_ms, fetched_day)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.TradeDate, r.SealRate, r.OpenStockCount, r.LimitUpStockCount, r.TouchedLimitUpCount,
		r.BoardOne, r.BoardTwo, r.BoardThree, r.BoardFour, r.BoardFivePlus,
		r.PromoTwo, r.PromoThree, r.PromoFour, r.PromoFivePlus,
		r.ExactBoardsJSON, r.TimestampMs, r.FetchedDay)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ThsHotRankRow ths_hot_rank_daily 单行。
type ThsHotRankRow struct {
	Day        string
	TsCode     string
	Source     string
	Rank       int64
	RankChange *int64
	Heat       *string
	RankTrend  *string
	SampleTs   *int64
	FetchedDay *string
}

// UpsertThsHotRankDaily 幂等写入热榜日行。
func (d *DB) UpsertThsHotRankDaily(rows []ThsHotRankRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_hot_rank_daily
		(day, ts_code, source, rank, rank_change, heat, rank_trend, sample_ts, fetched_day)
		VALUES (?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.Source, r.Rank, r.RankChange, r.Heat,
			r.RankTrend, r.SampleTs, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsHotRankTrendRow ths_hot_rank_trend 单行。
type ThsHotRankTrendRow struct {
	TsCode     string
	Day        string
	Rank       int64
	FetchedDay *string
}

// UpsertThsHotRankTrend 幂等写入排名趋势。
func (d *DB) UpsertThsHotRankTrend(rows []ThsHotRankTrendRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_hot_rank_trend
		(ts_code, day, rank, fetched_day) VALUES (?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.Day, r.Rank, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ── 批次 D：竞价研究表（仅研究库，不进 precalc/载体）──

// ThsAuctionResearchRow ths_auction_research 单行。
type ThsAuctionResearchRow struct {
	Day            string
	TsCode         string
	WarnType       string
	WarnName       *string
	WarnTimestamp  int64
	BidPrice       *float64
	BidChangeRatio *float64
	BidAmount      *float64
	PreviousAmount *float64
	BidVolume      *float64
	PreviousVolume *float64
	Explain        *string
	Grade          *string
	RelatedBlock   *string
	FetchedDay     *string
}

// UpsertThsAuctionResearch 幂等写入竞价机会研究行。
func (d *DB) UpsertThsAuctionResearch(rows []ThsAuctionResearchRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_auction_research
		(day, ts_code, warn_type, warn_name, warn_timestamp, bid_price, bid_change_ratio,
		 bid_amount, previous_amount, bid_volume, previous_volume, explain, grade, related_block, fetched_day)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.WarnType, r.WarnName, r.WarnTimestamp,
			r.BidPrice, r.BidChangeRatio, r.BidAmount, r.PreviousAmount, r.BidVolume,
			r.PreviousVolume, r.Explain, r.Grade, r.RelatedBlock, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ThsAuctionBenchmarkRow ths_auction_benchmark 单行（auction_pct 百分数原值）。
type ThsAuctionBenchmarkRow struct {
	Day        string
	TsCode     string
	AuctionPct *float64
	TagsJSON   *string
	DateMs     *int64
	FetchedDay *string
}

// UpsertThsAuctionBenchmark 幂等写入竞价短线风向标研究行。
func (d *DB) UpsertThsAuctionBenchmark(rows []ThsAuctionBenchmarkRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_auction_benchmark
		(day, ts_code, auction_pct, tags_json, date_ms, fetched_day) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.Day, r.TsCode, r.AuctionPct, r.TagsJSON, r.DateMs, r.FetchedDay)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	return n, tx.Commit()
}

// ── 批次 A/B 查询辅助（带明确条件，不拿 MAX 冒充当日）──

// ThsTickersTsCodes 按 asset_type 取 ticker 代码列表（升序）；assetType 空=全部。
func (d *DB) ThsTickersTsCodes(assetType string) ([]string, error) {
	var rows *sql.Rows
	var err error
	if assetType == "" {
		rows, err = d.db.Query(`SELECT ts_code FROM ths_tickers ORDER BY ts_code`)
	} else {
		rows, err = d.db.Query(`SELECT ts_code FROM ths_tickers WHERE asset_type=? ORDER BY ts_code`, assetType)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ThsTickerNames 返回 ths_tickers 的 6 位码 → 名称映射（快讯 tags 归属映射用；空表返回空 map）。
func (d *DB) ThsTickerNames() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT ts_code, name FROM ths_tickers WHERE name IS NOT NULL AND name<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var code, name string
		if err := rows.Scan(&code, &name); err != nil {
			return nil, err
		}
		if bare := PureCode(strings.TrimSpace(code)); len(bare) == 6 {
			if n := strings.TrimSpace(name); n != "" {
				out[bare] = n
			}
		}
	}
	return out, rows.Err()
}

// ThsStockNewsRiskOnDay 读取指定北京交易日的风险评分行（day 精确匹配，不跨日）。
func (d *DB) ThsStockNewsRiskOnDay(day string, minAbsScore float64) ([]ThsStockNewsRiskRow, error) {
	return d.ThsStockNewsRiskOnDayWithSrc(day, minAbsScore, "")
}

// ThsStockNewsRiskOnDayWithSrc 按来源过滤读取当日风险评分行（day 精确匹配，不跨日）。
// src 为空时保持旧口径（不限来源）；非空时只返回 src 精确匹配的行（FUYAO-LLM-WIRING 只认 llm）。
func (d *DB) ThsStockNewsRiskOnDayWithSrc(day string, minAbsScore float64, src string) ([]ThsStockNewsRiskRow, error) {
	q := `SELECT day, ts_code, abs_score, src, model_version, fetched_day
		FROM ths_stock_news_risk WHERE day=? AND abs_score>=?`
	args := []interface{}{day, minAbsScore}
	if src != "" {
		q += ` AND src=?`
		args = append(args, src)
	}
	q += ` ORDER BY ts_code`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThsStockNewsRiskRow
	for rows.Next() {
		var r ThsStockNewsRiskRow
		if err := rows.Scan(&r.Day, &r.TsCode, &r.AbsScore, &r.Src, &r.ModelVersion, &r.FetchedDay); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ThsIndexMembersOnDay 读取某日某 tag 的成分行（研究/校验用；不跨日）。
func (d *DB) ThsIndexMembersOnDay(day, tag string) ([]ThsIndexMemberRow, error) {
	rows, err := d.db.Query(`SELECT day, index_code, index_name, tag, stock_code, stock_name, fetched_day
		FROM ths_index_members WHERE day=? AND tag=? ORDER BY index_code, stock_code`, day, tag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThsIndexMemberRow
	for rows.Next() {
		var r ThsIndexMemberRow
		if err := rows.Scan(&r.Day, &r.IndexCode, &r.IndexName, &r.Tag, &r.StockCode, &r.StockName, &r.FetchedDay); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ThsFinIncomeLatestState ths_fin_income 单票最新披露时间戳与最大报告期（每日增量筛选用）。
type ThsFinIncomeLatestState struct {
	MaxReportDateMs int64
	MaxPeriodEnd    string
}

// ThsFinIncomeLatestStates 读取 ths_fin_income 每票 MAX(report_date_ms) 与 MAX(period_end)。
func (d *DB) ThsFinIncomeLatestStates() (map[string]ThsFinIncomeLatestState, error) {
	rows, err := d.db.Query(`SELECT ts_code, MAX(report_date_ms), MAX(period_end) FROM ths_fin_income GROUP BY ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ThsFinIncomeLatestState{}
	for rows.Next() {
		var code string
		var ms sql.NullInt64
		var pe sql.NullString
		if err := rows.Scan(&code, &ms, &pe); err != nil {
			return nil, err
		}
		st := ThsFinIncomeLatestState{}
		if ms.Valid {
			st.MaxReportDateMs = ms.Int64
		}
		if pe.Valid {
			st.MaxPeriodEnd = pe.String
		}
		out[code] = st
	}
	return out, rows.Err()
}

// ThsNoticeDetailCache 读取近窗口已落库公告的正文详情缓存（seq -> detail_json），
// 供 news-notice 重跑/盘前补缺口时复用，避免对同一公告重复请求 NoticeDetail。
func (d *DB) ThsNoticeDetailCache(sinceCompact string) (map[string]string, error) {
	rows, err := d.db.Query(
		`SELECT seq, detail_json FROM ths_notice WHERE notice_day >= ? AND detail_json IS NOT NULL AND detail_json <> ''`,
		sinceCompact)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var seq, dj string
		if err := rows.Scan(&seq, &dj); err != nil {
			return nil, err
		}
		out[seq] = dj
	}
	return out, rows.Err()
}
