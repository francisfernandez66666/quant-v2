// daily_basic_backfill.go — §C（2026-11-29）tushare daily_basic 补空列腿的 store 写口。
//
// 为什么不能复用 InsertRows：那条走 INSERT OR REPLACE，整行覆盖。
// 现网 daily_basic 的行由 baostock 日更腿写（turnover_rate/pe_ttm/pb 等有值），
// 而股本/市值/股息率 11 列从 20200102 起全空。tushare 侧补列若整行覆盖，
// 会把 baostock 已写实的估值列换成 tushare 口径（或反过来被旧值盖回 NULL）——
// 破坏主键事实，正是 §0.5 探针 8 的成因。
//
// SQLite 关键约束（对齐修正 ④）：ON CONFLICT DO UPDATE ... WHERE col IS NULL
// 的 WHERE 是**整行条件**，做不到"只补这一行的空列"。所以逐列 COALESCE(
// daily_basic.col, excluded.col)：旧值非 NULL 时原样保留，NULL 才取 tushare 新值。
// 白名单含 API 返回的 15 个可变列（DailyBasicByDate 字段串无 pcf_ttm，故 pcf 不补）；
// ts_code/trade_date 是主键，不参与 SET。COALESCE 保证多纳入的列也不会覆盖已有值。
//
// English: column-wise COALESCE upsert for daily_basic: fills only NULL columns,
// never overwrites values already written by the baostock daily leg.
package store

import (
	"fmt"
	"strings"
)

// DailyBasicSourceTushare 写侧来源标记，报告头 daily_basic_src=tushare_daily_basic 的常量真源。
// 与 replay_inputs.go:60 的注释同义；接上写侧后，回放面板可区分补列行与原始 baostock 行。
const DailyBasicSourceTushare = "tushare_daily_basic"

// dailyBasicBackfillCols 逐列补空的白名单（15 列，与 tushare DailyBasicByDate 字段串的
// 可变列逐字一致；pcf_ttm 表里有列但 API 未请求，刻意不补）。
// pcf_ttm 在表里有列但 API 没请求，刻意不补——未标定的列宁可留空也不伪造。
var dailyBasicBackfillCols = []string{
	"turnover_rate", "turnover_rate_f", "volume_ratio",
	"pe", "pe_ttm", "pb", "ps", "ps_ttm",
	"dv_ratio", "dv_ttm",
	"total_share", "float_share", "free_share", "total_mv", "circ_mv",
}

// DailyBasicBackfillCols 暴露白名单列的只读副本（dataload 把 API 行收敛到白名单时用）。
func DailyBasicBackfillCols() []string {
	return append([]string(nil), dailyBasicBackfillCols...)
}

// MaxDailyBasicFilledDay 已补列的最大交易日（float_share 有值）；空表返回 ""。
// float_share 是补列工单的目标列（LnMktCap/FlowCap 分母都依赖它），用它当断点尺
// 与收尾复读尺，避免"某日只补了 turnover 就当完成"。
func (d *DB) MaxDailyBasicFilledDay() (string, error) {
	var v string
	err := d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM daily_basic WHERE float_share IS NOT NULL AND float_share > 0`).Scan(&v)
	return v, err
}

// CountNonEmpty 统计 daily_basic 指定白名单列的非空行数（验收探针/覆盖率用）。
// 列名必须在补列白名单内才放行——SQL 由 fmt 拼列名，绝不接受任意外部输入（注入面）。
func (d *DB) CountNonEmpty(table, col string) (int64, error) {
	if table != "daily_basic" {
		return 0, fmt.Errorf("store: CountNonEmpty 只支持 daily_basic，got %q", table)
	}
	allowed := false
	for _, c := range dailyBasicBackfillCols {
		if c == col {
			allowed = true
			break
		}
	}
	if !allowed {
		return 0, fmt.Errorf("store: CountNonEmpty 列 %q 不在补列白名单（拒绝拼 SQL）", col)
	}
	var n int64
	err := d.db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s IS NOT NULL", table, col)).Scan(&n)
	return n, err
}

// UpsertDailyBasicCols 逐列补空：只写目标行里仍为 NULL 的白名单列，已有值一律保留。
// 返回实际受影响行数（含"行在但全部非空、什么都没补"的情形，便于调用方统计覆盖）。
// 主键 ts_code+trade_date 冲突时走 DO UPDATE，其他约束冲突照常报错。
func (d *DB) UpsertDailyBasicCols(rows []map[string]any) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	// 白名单来自包内常量，不接调用方传入列名（防 SQL 注入 + 防误写 amount 等口径列）。
	setParts := make([]string, 0, len(dailyBasicBackfillCols))
	for _, col := range dailyBasicBackfillCols {
		setParts = append(setParts, fmt.Sprintf("%s=COALESCE(daily_basic.%s,excluded.%s)", col, col, col))
	}
	query := fmt.Sprintf(`INSERT INTO daily_basic (ts_code,trade_date,%s) VALUES (?,?,%s)
		ON CONFLICT(ts_code,trade_date) DO UPDATE SET %s`,
		strings.Join(dailyBasicBackfillCols, ","),
		strings.TrimSuffix(strings.Repeat("?,", len(dailyBasicBackfillCols)), ","),
		strings.Join(setParts, ","))
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(query)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for i, r := range rows {
		code, ok1 := r["ts_code"].(string)
		day, ok2 := r["trade_date"].(string)
		if !ok1 || !ok2 || strings.TrimSpace(code) == "" || strings.TrimSpace(day) == "" {
			return 0, fmt.Errorf("store: daily_basic 第 %d 行主键缺失（ts_code/trade_date 必须非空字符串）", i)
		}
		args := []any{code, day}
		for _, col := range dailyBasicBackfillCols {
			args = append(args, r[col]) // nil 写 NULL，COALESCE 保留旧值
		}
		if _, err := stmt.Exec(args...); err != nil {
			return 0, fmt.Errorf("store upsert daily_basic cols: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(rows)), nil
}
