// 回测专用查询（B4 合成事件/板块成分）。
package store

import "fmt"

// Industries 返回全部股票的行业映射（ts_code → industry，仅非空）。
// （Industries returns ts_code → industry for all stocks with a known industry.）
func (d *DB) Industries() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT ts_code, industry FROM stocks WHERE industry IS NOT NULL AND industry != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var code, ind string
		if err := rows.Scan(&code, &ind); err != nil {
			return nil, err
		}
		out[code] = ind
	}
	return out, rows.Err()
}

// StockIndustries 返回全量上市公司的行业映射（ts_code → industry，空行业名剔除）。
// §ENH-4 事件因子 news_score@sector 的行业传导用。
// English: StockIndustries maps every listed ts_code to its industry name (empty names dropped).
func (d *DB) StockIndustries() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT ts_code, industry FROM stocks WHERE industry IS NOT NULL AND industry != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var code, ind string
		if err := rows.Scan(&code, &ind); err != nil {
			return nil, err
		}
		out[code] = ind
	}
	return out, rows.Err()
}

// IndustryConstituents 返回某行业在 date 当日有成交的股票代码。
// （IndustryConstituents returns codes of an industry that traded on date.）
func (d *DB) IndustryConstituents(industry, date string) ([]string, error) {
	// §514：与 SynthesizeEventsPIT 同表（K 线表随源），防事件合成与 K 线跨源。
	rows, err := d.db.Query(fmt.Sprintf(`SELECT s.ts_code FROM stocks s
		JOIN %s d ON d.ts_code = s.ts_code
		WHERE s.industry = ? AND d.trade_date = ? AND d.close > 0`, d.klineDailyTable()), industry, date)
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

// LimitUpCountsByIndustry 统计 date 当日各行业涨停家数（close ≥ up_limit×0.995 防四舍五入误差）。
// （LimitUpCountsByIndustry counts limit-up stocks per industry on date.）
// LimitUpCountRow 区间涨停统计的一行：某交易日某行业的涨停家数。
// English: one row of range limit-up stats — count per (trade-date, industry).
type LimitUpCountRow struct {
	Date     string // 日期
	Industry string // 行业
	Count    int    // 数量
}

// LimitUpCountsRange 区间版涨停统计（性能关键）：单日版逐日查询在 742 个交易日上
// 每次 ~8.8s 随机 I/O（3GB 库、页缓存冷），合成阶段累计近 2 小时且全程零输出。
// 区间版一条 SQL 顺序扫索引范围 + GROUP BY，秒级完成。结果按日期升序、组内按家数降序。
// English: range-scan limit-up counts per (date, industry) in ONE indexed query — the per-day
// loop cost ~8.8s random I/O per day (~2h total) on the small VPS; this returns in seconds.
func (d *DB) LimitUpCountsRange(start, end string) ([]LimitUpCountRow, error) {
	// §BT-NULL-INDUSTRY（2026-11-28 生产首跑）：stocks.industry 允许 NULL（新股/退市股未归类），
	// 直接 Scan 进 string 会整条 B4 回测炸掉。归一为空串，交给 SynthesizeEvents 跳过。
	rows, err := d.db.Query(fmt.Sprintf(`SELECT dv.trade_date, COALESCE(s.industry, '') AS industry, COUNT(*) AS cnt
		FROM %s dv
		JOIN stk_limit l ON l.ts_code = dv.ts_code AND l.trade_date = dv.trade_date
		JOIN stocks s ON s.ts_code = dv.ts_code
		WHERE dv.trade_date >= ? AND dv.trade_date <= ?
		  AND dv.close >= l.up_limit * 0.995 AND dv.close > 0
		GROUP BY dv.trade_date, COALESCE(s.industry, '')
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

// LimitUpCountsByIndustry 限制UpCounts按Industry（DB方法）。
func (d *DB) LimitUpCountsByIndustry(date string) (map[string]int, error) {
	rows, err := d.db.Query(fmt.Sprintf(`SELECT COALESCE(s.industry, ''), COUNT(*) FROM %s dv
		JOIN stk_limit l ON l.ts_code = dv.ts_code AND l.trade_date = dv.trade_date
		JOIN stocks s ON s.ts_code = dv.ts_code
		WHERE dv.trade_date = ? AND dv.close >= l.up_limit * 0.995 AND dv.close > 0
		GROUP BY COALESCE(s.industry, '')`, d.klineDailyTable()), date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var ind string
		var n int
		if err := rows.Scan(&ind, &n); err != nil {
			return nil, err
		}
		out[ind] = n
	}
	return out, rows.Err()
}

// LimitUpStocks 返回 date 当日某行业涨停的股票代码。
// （LimitUpStocks returns limit-up codes of an industry on date.）
func (d *DB) LimitUpStocks(date, industry string) ([]string, error) {
	rows, err := d.db.Query(fmt.Sprintf(`SELECT s.ts_code FROM %s dv
		JOIN stk_limit l ON l.ts_code = dv.ts_code AND l.trade_date = dv.trade_date
		JOIN stocks s ON s.ts_code = dv.ts_code
		WHERE dv.trade_date = ? AND s.industry = ? AND dv.close >= l.up_limit * 0.995 AND dv.close > 0`,
		d.klineDailyTable()), date, industry)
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
