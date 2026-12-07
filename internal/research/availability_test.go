// availability_test.go — §DATA-WINDOW-ALIGN 2026-12-07：数据期对齐行为锁。
//
// 这一批修的是"修了等于没修、日志看不出来"的形态：晚数据因子在样本内窗口里 0 个 IC 行，
// 被预筛静默丢弃，整条推广链"跑完了却没进池"。锁的重点因此不在数值，而在：
//
//	① 探测走 SQL 真源表（尤其 FlowCap 的流通股本真源是 stock_float_share_daily，不是 daily_basic 种子表）；
//	② 多依赖取较晚起点（保证每一列都有数据，而不是被最早那张表带跑）；
//	③ 常数列（IndexChange）不参与对齐（否则为一个结构性无 IC 的列白抬窗口）；
//	④ 空库退回空串（调用方保持原 start，不因探测失败把窗口打没）。
//
// English: behavioural locks for data-window alignment — probe real source tables via SQL (FlowCap's
// float-share source is stock_float_share_daily, not the daily_basic seed), take the latest dependency
// start, skip structurally-constant factors, and fall back to "" on empty input.
package research

import (
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/store"
)

// newAvailDB 建一个临时库（DDL 全量建表），供各对齐用例共用。
func newAvailDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "avail.db"))
	if err != nil {
		t.Fatalf("开库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// insertFlow 写入一行 stock_moneyflow_daily（该表多列 NOT NULL，必须整行给全）。
func insertFlow(t *testing.T, db *store.DB, code, day string) {
	t.Helper()
	row := map[string]any{
		"ts_code": code, "trade_date": day, "main_net": 1.0, "main_pct": 0.1,
		"amount": 10.0, "small_net": 0.0, "medium_net": 0.0, "large_net": 0.0,
		"super_large_net": 0.0, "source": "test", "fetched_at": day,
	}
	if _, err := db.InsertRows("stock_moneyflow_daily", store.TableColumns("stock_moneyflow_daily"),
		[]map[string]any{row}); err != nil {
		t.Fatalf("写 stock_moneyflow_daily 失败: %v", err)
	}
}

// insertFloatShare 写入一行 stock_float_share_daily。
func insertFloatShare(t *testing.T, db *store.DB, code, day string) {
	t.Helper()
	row := map[string]any{"ts_code": code, "trade_date": day, "float_share": 1.0, "source": "test"}
	if _, err := db.InsertRows("stock_float_share_daily", store.TableColumns("stock_float_share_daily"),
		[]map[string]any{row}); err != nil {
		t.Fatalf("写 stock_float_share_daily 失败: %v", err)
	}
}

// insertIndex 写入一行 index_daily（用于常数列 IndexChange 的依赖）。
func insertIndex(t *testing.T, db *store.DB, code, day string) {
	t.Helper()
	row := map[string]any{
		"ts_code": code, "trade_date": day, "open": 1.0, "high": 1.0, "low": 1.0, "close": 1.0,
		"pre_close": 1.0, "change": 0.0, "pct_chg": 0.0, "vol": 1.0, "amount": 1.0,
	}
	if _, err := db.InsertRows("index_daily", store.TableColumns("index_daily"),
		[]map[string]any{row}); err != nil {
		t.Fatalf("写 index_daily 失败: %v", err)
	}
}

// TestEarliestTableDateReadsMin 最小日期读对；空表返回空串。
func TestEarliestTableDateReadsMin(t *testing.T) {
	db := newAvailDB(t)
	if got := EarliestTableDate(db, "stock_moneyflow_daily", "trade_date"); got != "" {
		t.Fatalf("空表应返回空串，得 %q", got)
	}
	insertFlow(t, db, "600519.SH", "20260511")
	insertFlow(t, db, "000001.SZ", "20260510") // 更早的那天
	if got := EarliestTableDate(db, "stock_moneyflow_daily", "trade_date"); got != "20260510" {
		t.Fatalf("最早日期应为 20260510，得 %q", got)
	}
}

// TestEarliestTableDateUsesDateCol d1_scores 的日期列是 date 而不是 trade_date：
// 用对列名取得到；用错列名返回空串且**不 panic**（store 把 SQL 错误折成空串）。
func TestEarliestTableDateUsesDateCol(t *testing.T) {
	db := newAvailDB(t)
	if err := db.UpsertD1Scores("20260510", []store.D1ScoreRow{{Code: "600519.SH", Score: 1}}); err != nil {
		t.Fatalf("写 d1 失败: %v", err)
	}
	if err := db.UpsertD1Scores("20260511", []store.D1ScoreRow{{Code: "000001.SZ", Score: 1}}); err != nil {
		t.Fatalf("写 d1 失败: %v", err)
	}
	if got := EarliestTableDate(db, "d1_scores", "date"); got != "20260510" {
		t.Fatalf("d1_scores.date 最早应为 20260510，得 %q", got)
	}
	// 负锁：用错列名（trade_date 在 d1_scores 里不存在）不得 panic，返回空串。
	if got := EarliestTableDate(db, "d1_scores", "trade_date"); got != "" {
		t.Fatalf("错列名应返回空串（不是崩），得 %q", got)
	}
}

// TestAlignedStartTakesLatestDependency FlowCapToday 有两条依赖，必须取较晚起点
// （stock_float_share_daily 20260601），保证资金流与流通股本两列都有数据。
func TestAlignedStartTakesLatestDependency(t *testing.T) {
	db := newAvailDB(t)
	insertFlow(t, db, "600519.SH", "20260501")
	insertFloatShare(t, db, "600519.SH", "20260601")
	got, detail := AlignedStart(db, []string{"FlowCapToday"}, "20200101")
	if got != "20260601" {
		t.Fatalf("FlowCapToday 对齐起点应取较晚依赖 20260601，得 %q（detail=%v）", got, detail)
	}
}

// TestAlignedStartIgnoresConstant IndexChange 是每日全市场常数（结构性无横截面 IC），
// 它的数据再早也不应把窗口抬早——对齐只由非恒定因子 Flow5d 决定。
func TestAlignedStartIgnoresConstant(t *testing.T) {
	db := newAvailDB(t)
	insertIndex(t, db, "000001.SH", "20200101") // 常数列依赖，起得很早
	insertFlow(t, db, "600519.SH", "20260501")  // 真因子依赖
	got, detail := AlignedStart(db, []string{"IndexChange", "Flow5d"}, "20190101")
	if got != "20260501" {
		t.Fatalf("常数列不应参与对齐，起点应为 Flow5d 的 20260501，得 %q（detail=%v）", got, detail)
	}
}

// TestAlignedStartEmptyFallback 候选因子全无映射 / 全空表 ⇒ 返回空串（调用方保持原 start）。
func TestAlignedStartEmptyFallback(t *testing.T) {
	db := newAvailDB(t)
	if got, _ := AlignedStart(db, []string{"NoSuchFactor"}, "20200101"); got != "" {
		t.Fatalf("未映射因子应返回空串，得 %q", got)
	}
	// 有映射但源表为空：同样返回空串。
	if got, _ := AlignedStart(db, []string{"Flow5d"}, "20200101"); got != "" {
		t.Fatalf("空源表应返回空串，得 %q", got)
	}
}

// TestAlignedStartNotLaterThanRequested 探测结果不比请求起点更晚时返回空串（保持行为可预测）。
func TestAlignedStartNotLaterThanRequested(t *testing.T) {
	db := newAvailDB(t)
	insertFlow(t, db, "600519.SH", "20260501")
	if got, _ := AlignedStart(db, []string{"Flow5d"}, "20260601"); got != "" {
		t.Fatalf("对齐点不晚于请求起点时应返回空串，得 %q", got)
	}
}

// TestFactorDayStatsCarriesDates 诊断字段：窗口内最早/最晚有值的日期（只作诊断，不参与对齐）。
func TestFactorDayStatsCarriesDates(t *testing.T) {
	// 三日、两只票：A 三日都有值（有变差），B 末日为 NaN。
	dates := []string{"20260301", "20260302", "20260303"}
	panels := []*Panel{
		{Code: "A", Series: &factor.StockSeries{Dates: dates}, Factors: map[string][]float64{
			"F": {1.0, 2.0, 3.0},
		}},
		{Code: "B", Series: &factor.StockSeries{Dates: dates}, Factors: map[string][]float64{
			"F": {4.0, 5.0, 6.0},
		}},
	}
	got := FactorCoverage(panels, "F")
	if got.FirstDate != "20260301" || got.LastDate != "20260303" {
		t.Fatalf("诊断日期应为 20260301..20260303，得 %+v", got)
	}
	// 旧断言不被破坏：有值 3 日、变差 3 日。
	if got.ValueDays != 3 || got.VaryingDays != 3 {
		t.Fatalf("ValueDays/VaryingDays 旧语义不得被破坏，得 %+v", got)
	}
}

// TestAlignSkipsWhenWindowTooShort 护栏：对齐后交易日不足 MinDays*2 时放弃对齐
// （防止把窗口压到几乎没有样本，反而让 IR 更不稳）。
func TestAlignSkipsWhenWindowTooShort(t *testing.T) {
	if alignWindowLongEnough(39, 20) {
		t.Fatalf("39 < 20*2 应判不足（放弃对齐）")
	}
	if !alignWindowLongEnough(40, 20) {
		t.Fatalf("40 == 20*2 应判足够（执行对齐）")
	}
}

// TestEarliestTableDateNormalizesDashed 生产上两张表是横线形态日期：
//
//	d1_scores.date = "2026-08-24"、sector_flow_daily.trade_date = "2026-05-27"。
//
// 若 EarliestTableDate 原样返回横线串，它与紧凑日（daily.trade_date="20240102"）做字符串比较会
// 恒判偏小 ⇒ 对齐起点算错且**不报错**。这里锁死"探测结果必须归一成紧凑 YYYYMMDD"。
// English: dashed-form dates (d1_scores / sector_flow_daily) must be normalised to compact YYYYMMDD.
func TestEarliestTableDateNormalizesDashed(t *testing.T) {
	db := newAvailDB(t)
	// 横线形态直接写入（生产就是这么写的：UpsertD1Scores / UpsertSectorFlowDaily 不归一 TradeDate）。
	if err := db.UpsertD1Scores("2026-08-24", []store.D1ScoreRow{{Code: "600519.SH", Score: 1}}); err != nil {
		t.Fatalf("写 d1（横线）失败: %v", err)
	}
	if err := db.UpsertSectorFlowDaily(store.SectorFlowDailyRow{
		TradeDate: "2026-05-27", Sector: "半导体", NetInflow: 1, Amount: 10, Delta: 0.1,
	}); err != nil {
		t.Fatalf("写 sector_flow（横线）失败: %v", err)
	}
	if got := EarliestTableDate(db, "d1_scores", "date"); got != "20260824" {
		t.Fatalf("d1_scores 横线日期应归一成 20260824，得 %q", got)
	}
	if got := EarliestTableDate(db, "sector_flow_daily", "trade_date"); got != "20260527" {
		t.Fatalf("sector_flow_daily 横线日期应归一成 20260527，得 %q", got)
	}
}

// TestSectorFlowQuantileIgnoresSectorMapForAlign SectorFlowQuantile 的板块归属是 as-of +
// 前向回填（早于首份快照也有值），故 **sector_map_daily 不参与起点对齐**：
// 即使 sector_map_daily 只有很晚的 3 天，对齐起点也必须由真源 sector_flow_daily 决定，
// 否则会将起点拖到 20261124 ⇒ 窗口过短 ⇒ 护栏跳过对齐（align 变 no-op）。
// English: sector_map_daily must not constrain alignment — the quantile uses as-of sector attribution.
func TestSectorFlowQuantileIgnoresSectorMapForAlign(t *testing.T) {
	db := newAvailDB(t)
	// 真源早期就有数据（横线形态）。
	if err := db.UpsertSectorFlowDaily(store.SectorFlowDailyRow{
		TradeDate: "2026-05-27", Sector: "半导体", NetInflow: 1, Amount: 10, Delta: 0.1,
	}); err != nil {
		t.Fatalf("写 sector_flow 失败: %v", err)
	}
	// 归属表只有很晚的一天（紧凑形态）——不得把对齐起点拖到这里。
	if _, err := db.UpsertSectorMapDay("20261124", map[string]string{"600519.SH": "半导体"}, nil); err != nil {
		t.Fatalf("写 sector_map 失败: %v", err)
	}
	got, detail := AlignedStart(db, []string{"SectorFlowQuantile"}, "20200101")
	if got != "20260527" {
		t.Fatalf("SectorFlowQuantile 对齐起点应由 sector_flow_daily 决定=20260527，"+
			"不得被 sector_map_daily(20261124) 拖后，得 %q（detail=%v）", got, detail)
	}
}
