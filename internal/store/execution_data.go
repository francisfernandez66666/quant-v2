// execution_data.go — §5.9/§5.15 成交约束与容量诊断的只读数据读取口。
//
// 本文件只提供只读查询（stk_limit / ths_daily / trade_cal 别名），不改变任何写路径，
// 也不改主回测指标。所有缺失都显式返回 ok=false / Available=false，绝不猜测涨跌停或以 0 冒充数据。
// English: read-only data accessors for execution-constraint and capacity diagnostics.
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// LimitOnDate 读取某标的某交易日的涨跌停价（stk_limit 单日只读查询）。
// 返回 ok=false 表示当日无 stk_limit 行（调用方必须标 missing_limit，不得猜测涨停）。
// English: read a single (ts_code, trade_date) stk_limit row; ok=false means the row is missing.
func (d *DB) LimitOnDate(tsCode, date string) (LimitRow, bool, error) {
	var l LimitRow
	err := d.db.QueryRow(`SELECT trade_date, COALESCE(up_limit,0), COALESCE(down_limit,0)
		FROM stk_limit WHERE ts_code=? AND trade_date=?`, tsCode, date).
		Scan(&l.Date, &l.Up, &l.Down)
	if errors.Is(err, sql.ErrNoRows) {
		return LimitRow{}, false, nil
	}
	if err != nil {
		return LimitRow{}, false, err
	}
	return l, true, nil
}

// RawBarOnDate 读取某标的某交易日的 ths_daily 未复权原始日线（约束看原始价，不经 Hfq 复权）。
// 返回 ok=false 表示当日无行情（不得视为可成交）。
// English: read one raw (unadjusted) ths_daily bar for constraint checks; ok=false means no bar.
func (d *DB) RawBarOnDate(tsCode, date string) (Bar, bool, error) {
	var b Bar
	// §514：日线表随源切换（box→qmt_daily_bars / hithink→ths_daily / legacy→daily）。
	err := d.db.QueryRow(fmt.Sprintf(`SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM %s WHERE ts_code=? AND trade_date=?`, d.klineDailyTable()), tsCode, date).
		Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount)
	if errors.Is(err, sql.ErrNoRows) {
		return Bar{}, false, nil
	}
	if err != nil {
		return Bar{}, false, err
	}
	return b, true, nil
}

// TradingDates 是 TradeDates 的接口别名（满足 backtest.ExecutionData 的只读交易日历查询）。
// English: alias of TradeDates so *DB satisfies backtest.ExecutionData.
func (d *DB) TradingDates(from, to string) ([]string, error) {
	return d.TradeDates(from, to)
}

// LimitCoverageStat stk_limit 在 ths_daily 行上的覆盖率只读统计。
// Total/Covered 按 (ts_code, trade_date) 配对 ths_daily 与 stk_limit；
// Ratio = Covered/Total；Total=0 或无可判定行时 Available=false + 原因。
type LimitCoverageStat struct {
	From              string  `json:"from"`
	To                string  `json:"to"`
	Total             int     `json:"total"`
	Covered           int     `json:"covered"`
	Ratio             float64 `json:"ratio"`
	Available         bool    `json:"available"`
	UnavailableReason string  `json:"unavailable_reason,omitempty"`
}

// LimitCoverage 统计 [from,to] 区间内 ths_daily 行有多少配有有效 stk_limit 行（只读）。
// 阈值判定（ExecutionLimitCoverageMin=0.98）在调用方/backtest 包完成，避免反向依赖。
func (d *DB) LimitCoverage(from, to string) (LimitCoverageStat, error) {
	st := LimitCoverageStat{From: from, To: to}
	// §514：日线表随源（box→qmt_daily_bars / hithink→ths_daily / legacy→daily）；stk_limit 仍独立配对。
	err := d.db.QueryRow(fmt.Sprintf(`SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN l.ts_code IS NOT NULL AND (l.up_limit IS NOT NULL OR l.down_limit IS NOT NULL) THEN 1 ELSE 0 END),0)
		FROM %s b
		LEFT JOIN stk_limit l ON l.ts_code = b.ts_code AND l.trade_date = b.trade_date
		WHERE b.trade_date >= ? AND b.trade_date <= ?`, d.klineDailyTable()), from, to).Scan(&st.Total, &st.Covered)
	if err != nil {
		return st, err
	}
	if st.Total == 0 {
		st.Available = false
		st.UnavailableReason = "no_ths_daily_rows"
		return st, nil
	}
	st.Ratio = float64(st.Covered) / float64(st.Total)
	st.Available = true
	return st, nil
}
