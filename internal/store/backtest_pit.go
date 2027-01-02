// 事件日 PIT 历史行业映射与成分查询（WQ4 / §493）。
// 只在 stock_industry_history 真实存在且逐事件日覆盖完整时可用；绝不回落到
// stocks.industry（当前行业）冒充历史行业。
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// IndustryPITStats 事件日历史行业覆盖读数。
type IndustryPITStats struct {
	Table   string
	Missing int
	Total   int
}

// HistoricalIndustryTable 返回已落位的历史行业映射表名；无表返回空串。
// 合同 schema（读侧）：
//
//	stock_industry_history(
//	  ts_code TEXT, industry TEXT,
//	  effective_from TEXT, effective_to TEXT   -- YYYYMMDD；effective_to 为空=至今；两端均含（闭区间）
//	)
//
// 同一股票同一日期只应命中一条；NULL/空 industry 视为缺映射。
func (d *DB) HistoricalIndustryTable() (string, error) {
	ok, err := d.TableExists("stock_industry_history")
	if err != nil {
		return "", err
	}
	if ok {
		return "stock_industry_history", nil
	}
	return "", nil
}

// HistoricalIndustryCoverage 统计 [start,end] 内每个在市股票-交易日是否有历史行业映射。
// 任一活跃股票-交易日缺映射都计入 Missing；调用方必须把 Missing>0 视为 degraded。
func (d *DB) HistoricalIndustryCoverage(start, end string) (IndustryPITStats, error) {
	st := IndustryPITStats{Table: "stock_industry_history"}
	// §514：日线表随当前 K 线源（box→qmt_daily_bars / hithink→ths_daily / legacy→daily）。
	row := d.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN h.industry IS NULL OR h.industry = '' THEN 1 ELSE 0 END),0)
		FROM %s dv
		JOIN stocks s ON s.ts_code = dv.ts_code
		LEFT JOIN stock_industry_history h ON h.ts_code = dv.ts_code
			AND h.effective_from <= dv.trade_date
			AND (h.effective_to IS NULL OR h.effective_to = '' OR h.effective_to >= dv.trade_date)
		WHERE dv.trade_date >= ? AND dv.trade_date <= ?
		  AND s.list_date != '' AND s.list_date <= dv.trade_date
		  AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > dv.trade_date)`, d.klineDailyTable()),
		start, end)
	if err := row.Scan(&st.Total, &st.Missing); err != nil {
		return st, err
	}
	return st, nil
}

// LimitUpCountsRangePIT 事件日历史行业口径涨停家数（PIT 池 + 历史行业映射）。
// 只统计事件日在市（list_date<=date<delist_date）且有历史行业映射的涨停股；
// 缺映射的涨停股不静默归入空行业，而是由 HistoricalIndustryCoverage 显式报 degraded。
func (d *DB) LimitUpCountsRangePIT(start, end string) ([]LimitUpCountRow, error) {
	// §514：与 K 线同表（防事件合成与 K 线跨源）。
	rows, err := d.db.Query(fmt.Sprintf(`SELECT dv.trade_date, h.industry, COUNT(*) AS cnt
		FROM %s dv
		JOIN stk_limit l ON l.ts_code = dv.ts_code AND l.trade_date = dv.trade_date
		JOIN stocks s ON s.ts_code = dv.ts_code
		JOIN stock_industry_history h ON h.ts_code = dv.ts_code
			AND h.effective_from <= dv.trade_date
			AND (h.effective_to IS NULL OR h.effective_to = '' OR h.effective_to >= dv.trade_date)
		WHERE dv.trade_date >= ? AND dv.trade_date <= ?
		  AND s.list_date != '' AND s.list_date <= dv.trade_date
		  AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > dv.trade_date)
		  AND h.industry != ''
		  AND dv.close >= l.up_limit * 0.995 AND dv.close > 0
		GROUP BY dv.trade_date, h.industry
		ORDER BY dv.trade_date ASC, cnt DESC`, d.klineDailyTable()), start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LimitUpCountRow{}
	for rows.Next() {
		var r LimitUpCountRow
		if err := rows.Scan(&r.Date, &r.Industry, &r.Count); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// IndustryConstituentsPIT 返回历史行业 industry 在 date 当日有成交且处于时点池的股票。
func (d *DB) IndustryConstituentsPIT(industry, date string) ([]string, error) {
	// §514：日线表随当前 K 线源。
	rows, err := d.db.Query(fmt.Sprintf(`SELECT DISTINCT s.ts_code FROM %s dv
		JOIN stocks s ON s.ts_code = dv.ts_code
		JOIN stock_industry_history h ON h.ts_code = dv.ts_code
			AND h.industry = ?
			AND h.effective_from <= dv.trade_date
			AND (h.effective_to IS NULL OR h.effective_to = '' OR h.effective_to >= dv.trade_date)
		WHERE dv.trade_date = ? AND dv.close > 0
		  AND s.list_date != '' AND s.list_date <= dv.trade_date
		  AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > dv.trade_date)`, d.klineDailyTable()),
		industry, date)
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

// HistoricalIndustryDigest 历史行业映射表内容摘要（缓存键输入版本分量）。
// 表不存在返回空串（严格 PIT 模式会在之前就 degraded，不会走到缓存键伪造）。
func (d *DB) HistoricalIndustryDigest() (string, error) {
	ok, err := d.TableExists("stock_industry_history")
	if err != nil || !ok {
		return "", err
	}
	rows, err := d.db.Query(`SELECT ts_code, COALESCE(industry,''), COALESCE(effective_from,''), COALESCE(effective_to,'')
		FROM stock_industry_history ORDER BY ts_code, effective_from, industry, effective_to`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var ts, ind, from, to string
		if err := rows.Scan(&ts, &ind, &from, &to); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s|%s|%s|%s\n", ts, ind, from, to)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
