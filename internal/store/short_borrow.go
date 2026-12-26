// short_borrow.go — §5.15 融资融券/借券表 schema 与只读/写入 helper。
//
// 当前生产无融资融券/借券数据源：本文件只交付 schema（幂等建表）、loader 写口与
// 缺失即 unavailable 的只读口（绝不伪造 0 费率/可借标志）。
// 注意：store_migrate.go 由核心 agent 维护，本文件提供 EnsureShortBorrowSchema 供迁移/测试显式调用；
// 集成时请把 ShortBorrowSchemaSQL() 的 DDL 原样加入 store_migrate.go 的 migrate() 列表。
// English: schema/loader/read helpers for short-borrow tables; missing source is explicitly unavailable.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ShortBorrowSchemaSQL 返回借券三表的幂等 DDL（供 store_migrate.go 收编与测试断言）。
func ShortBorrowSchemaSQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS short_borrow_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			margin_secs REAL,
			margin_flag INTEGER,
			source TEXT,
			updated_at TEXT,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS short_fee_rate_daily (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			fee_rate_annual REAL,
			source TEXT,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE TABLE IF NOT EXISTS stock_borrowable (
			ts_code TEXT PRIMARY KEY,
			borrowable INTEGER,
			source TEXT,
			updated_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_short_borrow_daily_date ON short_borrow_daily(trade_date)`,
		`CREATE INDEX IF NOT EXISTS idx_short_fee_rate_daily_date ON short_fee_rate_daily(trade_date)`,
	}
}

// EnsureShortBorrowSchema 幂等建借券三表（不改 schemaVersion；测试与 Open 迁移可重复调用）。
func (d *DB) EnsureShortBorrowSchema() error {
	for _, stmt := range ShortBorrowSchemaSQL() {
		if _, err := d.db.Exec(stmt); err != nil {
			return fmt.Errorf("ensure short borrow schema: %w", err)
		}
	}
	return nil
}

// ShortBorrowDailyRow short_borrow_daily 单行；缺失列用 nil 指针（落库为 NULL，不填 0）。
type ShortBorrowDailyRow struct {
	TsCode     string
	TradeDate  string
	MarginSecs *float64
	MarginFlag *int
	Source     string
	UpdatedAt  string
}

// ShortFeeRateDailyRow short_fee_rate_daily 单行；费率缺失用 nil（不得伪造 0）。
type ShortFeeRateDailyRow struct {
	TsCode        string
	TradeDate     string
	FeeRateAnnual *float64
	Source        string
}

// StockBorrowableRow stock_borrowable 单行；可借标志缺失用 nil。
type StockBorrowableRow struct {
	TsCode     string
	Borrowable *int
	Source     string
	UpdatedAt  string
}

// UpsertShortBorrowDailyRows 幂等 upsert short_borrow_daily（事务，自动保证 schema 存在）。
func (d *DB) UpsertShortBorrowDailyRows(rows []ShortBorrowDailyRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if err := d.EnsureShortBorrowSchema(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO short_borrow_daily
		(ts_code, trade_date, margin_secs, margin_flag, source, updated_at)
		VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		var secs any
		if r.MarginSecs != nil {
			secs = *r.MarginSecs
		}
		var flag any
		if r.MarginFlag != nil {
			flag = *r.MarginFlag
		}
		res, err := stmt.Exec(r.TsCode, r.TradeDate, secs, flag, r.Source, r.UpdatedAt)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// UpsertShortFeeRateDailyRows 幂等 upsert short_fee_rate_daily。
func (d *DB) UpsertShortFeeRateDailyRows(rows []ShortFeeRateDailyRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if err := d.EnsureShortBorrowSchema(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO short_fee_rate_daily
		(ts_code, trade_date, fee_rate_annual, source) VALUES (?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		var rate any
		if r.FeeRateAnnual != nil {
			rate = *r.FeeRateAnnual
		}
		res, err := stmt.Exec(r.TsCode, r.TradeDate, rate, r.Source)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// UpsertStockBorrowableRows 幂等 upsert stock_borrowable。
func (d *DB) UpsertStockBorrowableRows(rows []StockBorrowableRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if err := d.EnsureShortBorrowSchema(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO stock_borrowable
		(ts_code, borrowable, source, updated_at) VALUES (?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		var flag any
		if r.Borrowable != nil {
			flag = *r.Borrowable
		}
		res, err := stmt.Exec(r.TsCode, flag, r.Source, r.UpdatedAt)
		if err != nil {
			return n, err
		}
		aff, _ := res.RowsAffected()
		n += aff
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// shortBorrowTableExists 判断借券表是否存在（只读 sqlite_master，缺表时按 unavailable 降级）。
func (d *DB) shortBorrowTableExists(name string) (bool, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// isNoSuchTable 兜底识别 SQLite 缺表错误。
func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}

// ShortBorrowQuote 单日借券读数；Available=false 时 UnavailableReason 必填，数值字段保持 nil/零不冒充。
type ShortBorrowQuote struct {
	TsCode            string   `json:"ts_code"`
	TradeDate         string   `json:"trade_date"`
	MarginSecs        *float64 `json:"margin_secs,omitempty"`
	MarginFlag        *int     `json:"margin_flag,omitempty"`
	FeeRateAnnual     *float64 `json:"fee_rate_annual,omitempty"`
	Borrowable        *int     `json:"borrowable,omitempty"`
	Source            string   `json:"source,omitempty"`
	Available         bool     `json:"available"`
	UnavailableReason string   `json:"unavailable_reason,omitempty"`
}

// ShortBorrowOnDate 只读某标的某日借券综合读数。缺表/缺行返回 Available=false + 原因（err=nil）。
// 不伪造 0 费率/可借标志；部分源缺失时对应字段保持 nil。
func (d *DB) ShortBorrowOnDate(tsCode, date string) (ShortBorrowQuote, error) {
	q := ShortBorrowQuote{TsCode: tsCode, TradeDate: date}
	ok, err := d.shortBorrowTableExists("short_borrow_daily")
	if err != nil {
		return q, err
	}
	if !ok {
		q.UnavailableReason = "short_borrow_schema_missing"
		return q, nil
	}
	var secs sql.NullFloat64
	var flag sql.NullInt64
	var source sql.NullString
	err = d.db.QueryRow(`SELECT margin_secs, margin_flag, source FROM short_borrow_daily
		WHERE ts_code=? AND trade_date=?`, tsCode, date).Scan(&secs, &flag, &source)
	if errors.Is(err, sql.ErrNoRows) {
		q.UnavailableReason = "short_borrow_row_missing"
		return q, nil
	}
	if isNoSuchTable(err) {
		q.UnavailableReason = "short_borrow_schema_missing"
		return q, nil
	}
	if err != nil {
		return q, err
	}
	q.Available = true
	if secs.Valid {
		v := secs.Float64
		q.MarginSecs = &v
	}
	if flag.Valid {
		v := int(flag.Int64)
		q.MarginFlag = &v
	}
	if source.Valid {
		q.Source = source.String
	}
	// 费率（可选；缺表/缺行不伪造 0）。
	if feeOK, ferr := d.shortBorrowTableExists("short_fee_rate_daily"); ferr == nil && feeOK {
		var rate sql.NullFloat64
		var src sql.NullString
		if rerr := d.db.QueryRow(`SELECT fee_rate_annual, source FROM short_fee_rate_daily
			WHERE ts_code=? AND trade_date=?`, tsCode, date).Scan(&rate, &src); rerr == nil {
			if rate.Valid {
				v := rate.Float64
				q.FeeRateAnnual = &v
			}
			if src.Valid && q.Source == "" {
				q.Source = src.String
			}
		}
	}
	// 可借标志（可选）。
	if bOK, berr := d.shortBorrowTableExists("stock_borrowable"); berr == nil && bOK {
		var b sql.NullInt64
		if rerr := d.db.QueryRow(`SELECT borrowable FROM stock_borrowable WHERE ts_code=?`, tsCode).Scan(&b); rerr == nil && b.Valid {
			v := int(b.Int64)
			q.Borrowable = &v
		}
	}
	return q, nil
}

// ShortBorrowAvailability 只读判断借券数据是否可用：借券表与费率表都存在且各至少有一行。
// 缺表/空表返回 Available=false + 原因（不报错、不假造）。
func (d *DB) ShortBorrowAvailability() (bool, string, error) {
	for _, t := range []string{"short_borrow_daily", "short_fee_rate_daily"} {
		ok, err := d.shortBorrowTableExists(t)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "short_borrow_schema_missing", nil
		}
	}
	var n1, n2 int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM short_borrow_daily`).Scan(&n1); err != nil {
		if isNoSuchTable(err) {
			return false, "short_borrow_schema_missing", nil
		}
		return false, "", err
	}
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM short_fee_rate_daily`).Scan(&n2); err != nil {
		if isNoSuchTable(err) {
			return false, "short_borrow_schema_missing", nil
		}
		return false, "", err
	}
	if n1 == 0 || n2 == 0 {
		return false, "short_borrow_empty", nil
	}
	return true, "", nil
}

// BorrowOn 供 backtest.ExecutionModel 的借券数据接口调用：返回某标的某日的年化借券费率与可借标志。
// 缺表/缺行/缺费率/明确不可借一律 ok=false（不伪造 0 费/可借）。err 仅表示真实查询错误。
func (d *DB) BorrowOn(tsCode, date string) (annualRate float64, borrowable bool, ok bool, err error) {
	q, err := d.ShortBorrowOnDate(tsCode, date)
	if err != nil {
		return 0, false, false, err
	}
	if !q.Available || q.FeeRateAnnual == nil {
		return 0, false, false, nil
	}
	canBorrow := false
	if q.Borrowable != nil {
		canBorrow = *q.Borrowable != 0
	} else if q.MarginFlag != nil {
		canBorrow = *q.MarginFlag != 0
	}
	if !canBorrow {
		return 0, false, false, nil
	}
	return *q.FeeRateAnnual, true, true, nil
}
