// store_qmt_schema.go — §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端 K 线主源独立建表。
//
// 设计约束（方案 §0-3/§0-4）：
//   - 新表放独立文件、走 Open 的 ensure* 链惰性建表；**不进 store_migrate.go**、不动 schemaVersion；
//   - 五张 qmt_* 表全部列入 InsertRows 的通用写拒绝名单，写入只经 qmt_kline.go 的专用事务方法；
//   - 表列面与 ths_* 对齐（qmt_adj_factor_meta / qmt_kline_audit_runs），便于复用读侧校验与审计；
//   - industry_history_versions 是 §515 行业历史导入的版本登记表（独立新表）。
package store

import "fmt"

// qmtKlineSchemaStmts 盒端 K 线主源 + 行业历史版本表的幂等 DDL。
func qmtKlineSchemaStmts() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS qmt_daily_bars (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			open REAL DEFAULT 0,
			high REAL DEFAULT 0,
			low REAL DEFAULT 0,
			close REAL DEFAULT 0,
			vol REAL DEFAULT 0,
			amount REAL DEFAULT 0,
			export_id TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_qmt_daily_bars_date ON qmt_daily_bars(trade_date)`,
		`CREATE TABLE IF NOT EXISTS qmt_adj_events (
			ts_code TEXT NOT NULL,
			ex_date TEXT NOT NULL,
			dividend REAL NOT NULL DEFAULT 0,
			bonus_ratio REAL NOT NULL DEFAULT 0,
			allot_ratio REAL NOT NULL DEFAULT 0,
			allot_price REAL NOT NULL DEFAULT 0,
			payload_hash TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (ts_code, ex_date)
		)`,
		`CREATE TABLE IF NOT EXISTS qmt_adj_factor (
			ts_code TEXT NOT NULL,
			trade_date TEXT NOT NULL,
			factor REAL NOT NULL,
			PRIMARY KEY (ts_code, trade_date)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_qmt_adj_factor_date ON qmt_adj_factor(trade_date)`,
		`CREATE TABLE IF NOT EXISTS qmt_adj_factor_meta (
			ts_code TEXT PRIMARY KEY,
			data_version TEXT NOT NULL,
			first_date TEXT NOT NULL,
			last_date TEXT NOT NULL,
			row_count INTEGER NOT NULL,
			change_dates INTEGER NOT NULL,
			event_count INTEGER NOT NULL,
			events_hash TEXT NOT NULL,
			method TEXT NOT NULL,
			built_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS qmt_kline_exports (
			export_id TEXT PRIMARY KEY,
			box_uid TEXT NOT NULL DEFAULT '',
			generated_at TEXT NOT NULL DEFAULT '',
			start_day TEXT NOT NULL DEFAULT '',
			end_day TEXT NOT NULL DEFAULT '',
			codes INTEGER NOT NULL DEFAULT 0,
			rows INTEGER NOT NULL DEFAULT 0,
			manifest_sha256 TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'staging',
			imported_at TEXT NOT NULL DEFAULT '',
			audit_verdict TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS qmt_kline_audit_runs (run_id TEXT PRIMARY KEY, started_at TEXT NOT NULL, finished_at TEXT, data_version TEXT, scope TEXT, source TEXT NOT NULL DEFAULT 'formal', from_date TEXT, to_date TEXT, checked_rows INTEGER, cross_checked_rows INTEGER, internal_checked_rows INTEGER, missing_rows INTEGER, bad_rows INTEGER, unverified_rows INTEGER, bad_codes INTEGER, max_dev_pp REAL, p50_dev_pp REAL, p95_dev_pp REAL, shadow_provider TEXT, shadow_checked_rows INTEGER, shadow_ex_date_mismatches INTEGER, shadow_factor_mismatch_rows INTEGER, shadow_max_dev_pp REAL, shadow_status TEXT, verdict TEXT, samples_json TEXT, detail_json TEXT)`,
		`CREATE INDEX IF NOT EXISTS idx_qmt_kline_audit_runs_started ON qmt_kline_audit_runs(started_at)`,
		`CREATE TABLE IF NOT EXISTS industry_history_versions (
			version TEXT PRIMARY KEY,
			source TEXT NOT NULL DEFAULT '',
			classification TEXT NOT NULL DEFAULT '',
			window_start TEXT NOT NULL DEFAULT '',
			window_end TEXT NOT NULL DEFAULT '',
			rows INTEGER NOT NULL DEFAULT 0,
			digest TEXT NOT NULL DEFAULT '',
			imported_at TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active'
		)`,
	}
}

// ensureQmtKlineSchema §514 幂等建表（Open 时调用；不动 schemaVersion）。
func (d *DB) ensureQmtKlineSchema() error {
	for _, stmt := range qmtKlineSchemaStmts() {
		if _, err := d.db.Exec(stmt); err != nil {
			return fmt.Errorf("store qmt kline schema: %w", err)
		}
	}
	return nil
}

// ensureIndustryHistorySchema §515 行业历史版本表（与 qmt schema 同批建表，幂等）。
func (d *DB) ensureIndustryHistorySchema() error {
	return d.ensureQmtKlineSchema()
}
