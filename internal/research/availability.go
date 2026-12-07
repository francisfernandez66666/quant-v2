// availability.go §DATA-WINDOW-ALIGN 2026-12-07：数据期对齐。
//
// 背景：预筛只看样本内 70%（约到 2025-10），而资金流类新因子的数据从 2026-05 才有，
// 于是在评估窗内 0 个 IC 行 → 被预筛静默丢弃，整条新因子推广链"看起来跑完了、其实没进池"。
//
// 修法：在算交易日清单**之前**，用 SQL 探测各因子真实依赖表的最早 trade_date，取
// "参与因子的最晚起点"抬高评估起点。**不要**用 FactorCoverage 的窗口内统计来对齐——
// 窗口早于数据起点时装配列全 NaN，ValueDays=0，拿不到起点（初版方案就错在这里）。
//
// English: raise the evaluation start to the latest first-date among the factors' real source
// tables. Probing is O(1) SQL (MIN(trade_date)), not a wider panel assembly.
package research

import (
	"log"
	"sort"

	"quant-trading-v2/internal/store"
)

// sourceTable 一张依赖表 + 它真实的日期列。
// **不是所有表都叫 trade_date**：d1_scores 的日期列是 date，其余是 trade_date。
// English: a dependency table plus its actual date column (d1_scores uses "date").
type sourceTable struct{ Table, DateCol string }

// factorSourceTables 因子 → 真实依赖表（多个依赖取"最晚起点"，保证每列都有数据）。
//
// 依据 internal/research/market_legs.go 的 fillMarketLegs 实读：
//
//	FlowToday/Flow5d/FlowCapToday/FlowCap5d ← db.StockFlowSeries（stock_moneyflow_daily）
//	FlowCap* 另依赖流通股本 ← db.FloatSharesForCodeRange（**stock_float_share_daily**，不是 daily_basic）
//	  daily_basic.float_share 只是经 syncFloatShareDailySQL 种子灌进 stock_float_share_daily 的上游，
//	  对齐必须盯真源表；盯 daily_basic 会让 subtrain 起点早于 float_share 表实际覆盖 → FlowCap 仍 NaN。
//	SectorFlowQuantile ← db.SectorFlowRange（sector_flow_daily）+ 归属 sector_map_daily
//	SectorGainRank ← db.LeaderRanksForCode（leader_rank_daily，**不是** sector_flow_daily）
//	IndexChange ← db.IndexBars（index_daily）；D1 ← db.D1ScoresRange（d1_scores，列名 date）
//
// English: factor → real source tables (verified against market_legs.go). FlowCap's float-share
// dependency is stock_float_share_daily, not the daily_basic seed table.
var factorSourceTables = map[string][]sourceTable{
	"FlowToday":          {{"stock_moneyflow_daily", "trade_date"}},
	"Flow5d":             {{"stock_moneyflow_daily", "trade_date"}},
	"FlowCapToday":       {{"stock_moneyflow_daily", "trade_date"}, {"stock_float_share_daily", "trade_date"}},
	"FlowCap5d":          {{"stock_moneyflow_daily", "trade_date"}, {"stock_float_share_daily", "trade_date"}},
	"SectorFlowQuantile": {{"sector_flow_daily", "trade_date"}, {"sector_map_daily", "trade_date"}},
	"SectorGainRank":     {{"leader_rank_daily", "trade_date"}},
	"IndexChange":        {{"index_daily", "trade_date"}},
	"D1":                 {{"d1_scores", "date"}},
}

// constantFactors 横截面结构性无 IC 的因子：不参与对齐（否则会为它们白抬窗口）。
// IndexChange 是每日全市场同一个常数（见 discover_panels_test.go 的既有定性）。
// English: structurally cross-sectionally constant factors; excluded from alignment.
var constantFactors = map[string]bool{"IndexChange": true}

// EarliestTableDate 返回某表某日期列的最早值（YYYYMMDD）；表空/不存在返回 ""。
// table/dateCol 只来自上面的内部白名单，不来自外部输入（无注入面）。
// English: earliest value of table.dateCol, "" when the table is empty or missing.
func EarliestTableDate(db *store.DB, table, dateCol string) string {
	if db == nil {
		return ""
	}
	return db.EarliestDateCol(table, dateCol)
}

// AlignedStart 返回"非恒定因子各依赖表最早日期"的最大值（即所有因子都有数据的最早日）；
// 无可用因子返回 ""（调用方保持原 start）。requested 仅用于日志/兜底。
// English: the max of each non-constant factor's latest dependency first-date; "" when none.
func AlignedStart(db *store.DB, fids []string, requested string) (aligned string, detail map[string]string) {
	detail = make(map[string]string)
	if db == nil {
		return "", detail
	}
	for _, fid := range fids {
		if constantFactors[fid] {
			continue
		}
		tables, ok := factorSourceTables[fid]
		if !ok || len(tables) == 0 {
			continue
		}
		latest := ""
		for _, t := range tables {
			d := EarliestTableDate(db, t.Table, t.DateCol)
			if d == "" {
				// 该依赖表此刻还没有数据：这说明因子在这个库里拿不到输入，跳过它更能
				// 保护"其它因子"的窗口（不因一张空表把整窗打没）。
				continue
			}
			if d > latest {
				latest = d
			}
		}
		if latest == "" {
			continue
		}
		detail[fid] = latest
		if latest > aligned {
			aligned = latest
		}
	}
	if aligned != "" && aligned <= requested {
		// 探测结果不比请求起点更晚时不标注（保持行为可预测）。
		log.Printf("[discover] 数据期对齐探测：%s 未晚于请求起点 %s，保持原窗口", aligned, requested)
		return "", detail
	}
	return aligned, detail
}

// sortedFactorIDs 把候选因子排成稳定顺序（仅用于日志输出，避免 map 乱序）。
// English: stable factor ordering for log output.
func sortedFactorIDs(fids []string) []string {
	out := append([]string{}, fids...)
	sort.Strings(out)
	return out
}

// alignWindowLongEnough 对齐护栏：对齐后交易日数必须 ≥ MinDays*2，否则放弃对齐
// （防止把窗口压到几乎没有样本，反而让 IR 更不稳）。
// English: alignment guard — require ≥ MinDays*2 trading days after raising the start.
func alignWindowLongEnough(days, minDays int) bool {
	return days >= minDays*2
}
