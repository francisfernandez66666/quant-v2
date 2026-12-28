package store

import (
	"fmt"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// ThsTickerMetaListSource 记录 list_date 来自同花顺已入库证券主数据 ths_tickers。
const ThsTickerMetaListSource = "hithink_ticker_meta"

// StockMetaBackfillResult 是一次 ths_tickers → stocks 元数据回填的计数读数。
type StockMetaBackfillResult struct {
	TickerRows     int
	Inserted       int64
	ListDateFilled int64
	Skipped        int
}

// validCompactPITDate 校验紧凑 YYYYMMDD 形态（仅形态，不猜日期业务含义）。
func validCompactPITDate(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// BackfillStockMetaFromThsTickers 用已入库的 ths_tickers（asset_type='a-share'）补齐 stocks
// 的 PIT 元数据：为缺失的行情代码补骨架行，并只给 list_date 为空的行写入上市日
// （list_date_source='hithink_ticker_meta'）。绝不覆盖既有 list_date/delist_date，
// 也不触碰 delist_date（退市日仍只认供应商/交易所公告）。重复执行幂等。
func (d *DB) BackfillStockMetaFromThsTickers() (StockMetaBackfillResult, error) {
	var res StockMetaBackfillResult
	if err := d.ensurePITSchema(); err != nil {
		return res, err
	}
	rows, err := d.db.Query(`SELECT ts_code, COALESCE(name,''), COALESCE(exchange,''),
		COALESCE(list_date,'') FROM ths_tickers
		WHERE asset_type='a-share' AND ts_code != '' ORDER BY ts_code`)
	if err != nil {
		return res, fmt.Errorf("backfill stock meta query ths_tickers: %w", err)
	}
	type metaRow struct {
		code     string
		name     string
		exchange string
		listDate string
	}
	var metas []metaRow
	for rows.Next() {
		var m metaRow
		if err := rows.Scan(&m.code, &m.name, &m.exchange, &m.listDate); err != nil {
			rows.Close()
			return res, fmt.Errorf("backfill stock meta scan: %w", err)
		}
		metas = append(metas, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, fmt.Errorf("backfill stock meta rows: %w", err)
	}
	rows.Close()

	// 回填用单事务批量写入（建骨架行 + 补空 list_date），任何错误统一回滚。
	tx, err := d.db.Begin()
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()
	ins, err := tx.Prepare(`INSERT OR IGNORE INTO stocks
		(ts_code, name, area, industry, market, list_date, delist_date,
		 list_date_source, delist_date_source, updated_at)
		VALUES (?, ?, '', '', ?, ?, '', ?, '', ?)`)
	if err != nil {
		return res, fmt.Errorf("backfill stock meta prepare insert: %w", err)
	}
	defer ins.Close()
	upd, err := tx.Prepare(`UPDATE stocks SET list_date=?, list_date_source=?, updated_at=?
		WHERE ts_code=? AND COALESCE(list_date,'')=''`)
	if err != nil {
		return res, fmt.Errorf("backfill stock meta prepare update: %w", err)
	}
	defer upd.Close()

	// 统一北京时间写入戳，逐行按 ticker 元数据补齐/更新，不改既有非空字段。
	now := cntime.Now().Format("2006-01-02 15:04:05")
	for _, m := range metas {
		res.TickerRows++
		ld := normalizePITDate(m.listDate)
		if !validCompactPITDate(ld) {
			res.Skipped++
			continue
		}
		code := strings.TrimSpace(m.code)
		if code == "" {
			res.Skipped++
			continue
		}
		r, err := ins.Exec(code, strings.TrimSpace(m.name), strings.TrimSpace(m.exchange), ld,
			ThsTickerMetaListSource, now)
		if err != nil {
			return res, fmt.Errorf("backfill stock meta insert %s: %w", code, err)
		}
		if n, _ := r.RowsAffected(); n > 0 {
			res.Inserted += n
			continue
		}
		r, err = upd.Exec(ld, ThsTickerMetaListSource, now, code)
		if err != nil {
			return res, fmt.Errorf("backfill stock meta update %s: %w", code, err)
		}
		if n, _ := r.RowsAffected(); n > 0 {
			res.ListDateFilled += n
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	return res, nil
}
