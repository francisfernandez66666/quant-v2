// store_query.go：自 store.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（driver 名 "sqlite"）
)

// Exec 执行一条 SQL 写入/DDL（面向同仓跨包测试夹具，生产路径请走具名业务方法）。
// English: executes one SQL statement for in-repo cross-package test fixtures.
func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	return d.db.Exec(query, args...)
}

// QueryRows 执行只读查询，返回 列名→值 的行切片（TEXT 以 string 返回，其余按驱动原生类型）。
// 供增量导出（dataload export-delta）等通用读取场景；仅限 SELECT。
// English: runs a read-only query returning rows as column→value maps (TEXT as string, other types
// native). For generic reads like the delta export; SELECT only.
func (d *DB) QueryRows(query string, args ...any) ([]map[string]any, error) {
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	// 逐行读取：每列用指针接收原生值，组装为列名→值 的 map。
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			m[c] = vals[i]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// InsertRows 批量 INSERT OR REPLACE（单事务），用于各表的断点续传式装载。
// cols 为与 Tushare 返回字段一致的小写列名；值为 nil 的单元格写入 NULL。
// §INSERTLOCK（2026-09-22 修复批）：表名/列名直进 fmt.Sprintf 拼语句，写入前强制做
// 「裸标识符 + 真实 schema」双层校验（见 validateInsertSurface）——未知列/非法标识符
// 显式报错，杜绝导入面（delta import/dataload）被伪列名注入或写错列静默失败。
// （InsertRows bulk-upserts rows in one transaction per call, for resumable loading.
// cols are lowercase column names matching Tushare's returned fields; nil cells become NULL.）
func (d *DB) InsertRows(table string, cols []string, rows []map[string]any) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	// §ADJ-HITHINK：复权因子/事件/元数据只允许 store 内部重建与同步 API 写入，
	// 禁止通用导入面（delta / 临时脚本）绕过版本与审计直接写。
	switch strings.ToLower(table) {
	case "ths_adj_factor", "ths_adj_factor_meta", "ths_adj_events",
		"ths_adj_factor_stage", "ths_adj_factor_meta_stage", "ths_adj_events_stage":
		return 0, fmt.Errorf("store insert %s: managed adjustment table rejects generic writes", table)
	// §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端 K 线主源五表 + 审计表只允许 store 专用事务方法写，
	// 禁止通用导入面绕过版本/审计直接写（表存在即可被 PRAGMA 回退放行，必须显式拒绝）。
	case "qmt_daily_bars", "qmt_adj_factor", "qmt_adj_factor_meta", "qmt_adj_events",
		"qmt_kline_exports", "qmt_kline_audit_runs":
		return 0, fmt.Errorf("store insert %s: managed adjustment table rejects generic writes", table)
	}
	if strings.EqualFold(strings.TrimSpace(table), "adj_factor") {
		return 0, fmt.Errorf("store insert %s: legacy adjustment table is retired", table)
	}
	// §INSERTLOCK 写入面校验：非法标识符 / 白名单外表列 / 实际 schema 缺列 → 显式报错。
	if err := d.validateInsertSurface(table, cols); err != nil {
		return 0, err
	}
	// 生成占位符与 INSERT OR REPLACE 语句（列名来自调用方，与表结构对齐）。
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	query := fmt.Sprintf("INSERT OR REPLACE INTO %s (%s) VALUES (%s)",
		table, strings.Join(cols, ","), placeholders)
	// 单事务批量写入：失败整体回滚，保证断点续传一致性。
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := insertRowsTx(tx, query, rows, cols)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// insertRowsTx 在调用方已有事务里批量写（§FLOW-INGEST-PUSH 完成事务要求同 Tx 写正式表）。
func insertRowsTx(tx *sql.Tx, query string, rows []map[string]any, cols []string) (int64, error) {
	stmt, err := tx.Prepare(query)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	// 逐行按列取值：值为 nil 的单元格写 NULL。
	for _, r := range rows {
		args := make([]any, 0, len(cols))
		for _, c := range cols {
			if v, ok := r[c]; ok && v != nil {
				args = append(args, v)
			} else {
				args = append(args, nil)
			}
		}
		if _, err := stmt.Exec(args...); err != nil {
			return 0, fmt.Errorf("store insert: %w", err)
		}
	}
	return int64(len(rows)), nil
}

// TableColumns 各表写入时的列清单（与 migrate 的建表列一致）。
// （TableColumns returns each table's writable column list, aligned with the schema.）
func TableColumns(table string) []string {
	switch table {
	case "stocks":
		return []string{"ts_code", "name", "area", "industry", "market", "list_date", "delist_date"}
	case "trade_cal":
		return []string{"cal_date", "is_open"}
	case "daily":
		// §P2-F（2026-10-06 修复批 波 5）：source 列 = 这一行的数据来源标记
		// （baostock / tushare / sina_degraded / eastmoney_degraded；NULL = 本列落地前的老行）。
		// 为什么必须有这一列：sidecar 的降级腿（新浪/东财）给不出涨跌幅/估值/ST，旧实现把
		// 它们写成空串→Go 侧折成 0，于是"断源日"在库里与"平盘日"完全同形，广度统计跟着失真，
		// 事后也无从筛除。有了来源列，读侧才能把降级行**排除**而不是当成真读数（判据单源见
		// daily_source.go 的 DailySourceNotDegraded/DailySourceDegradedOnly，别在统计点各写一遍 LIKE）。
		return []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "change", "pct_chg", "vol", "amount", "source"}
	case "index_daily":
		// 指数日线不参与降级链（sidecar 的 index_kline 无 akshare 兜底腿），保持原列不动——
		// 与 daily 共用一条 case 会让指数写入面凭空多一个不存在的列（validateInsertSurface 即红）。
		return []string{"ts_code", "trade_date", "open", "high", "low", "close", "pre_close", "change", "pct_chg", "vol", "amount"}
	case "daily_basic":
		return []string{"ts_code", "trade_date", "turnover_rate", "turnover_rate_f", "volume_ratio", "pe", "pe_ttm", "pb", "ps", "ps_ttm", "pcf_ttm", "dv_ratio", "dv_ttm", "total_share", "float_share", "free_share", "total_mv", "circ_mv", "is_st"}
	case "stk_limit":
		return []string{"ts_code", "trade_date", "up_limit", "down_limit"}
	case "fina_indicator":
		return []string{"ts_code", "end_date", "ann_date", "eps", "roe", "roe_waa", "roa", "roe_dt", "grossprofit_margin", "netprofit_margin", "debt_to_assets", "yoy_or", "yoy_net_profit", "or_yoy", "netprofit_yoy"}
	case "income":
		// §5.16 PIT：ann_date/ann_date_source 为收入表公告日列（迁移补列，写入白名单同步放行）。
		return []string{"ts_code", "end_date", "ann_date", "ann_date_source", "n_income_attr_p", "revenue", "total_revenue"}
	case "cashflow":
		return []string{"ts_code", "end_date", "n_cashflow_act", "n_cashflow_inv_act", "n_cashflow_fnc_act"}
	case "sector_history":
		return []string{"trade_date", "industry", "limitup_cnt", "change_pct", "member_count", "top_stocks"}
	case "minute_klines":
		// §MINUTE-K：列名与日线家族保持同一写法（vol/amount 小写），但**没有** trade_date/复权列——
		// 分钟行的时间身份就是 ts 本身（北京时间墙钟），复权口径则刻意不入表（见建表注释）。
		return []string{"ts_code", "scale", "ts", "open", "high", "low", "close", "vol", "amount"}
	case "box_daily_bars":
		// §DAILY-BARS-BOX（2026-12-28）：盒端日线上行表，按 source 分行保存。
		return []string{"ts_code", "trade_date", "basis", "volume_unit", "source",
			"open", "high", "low", "close", "vol", "amount", "box_uid", "updated_at"}
	// §REPLAY-INPUTS 2026-11-28 四张新表的写入面白名单（与建表列逐字一致）。
	// 漏登记的后果不是"报错拒绝"而是更难查的形状：TableColumns 返回 nil ⇒
	// 调用方拿到空列清单 ⇒ InsertRows 报"列清单为空"；而在已建表的环境里它会退化成
	// PRAGMA 校验，把"忘了登记白名单"混成"列名非法"，排障方向一开始就错。
	case "stock_moneyflow_daily":
		return []string{"ts_code", "trade_date", "main_net", "main_pct", "amount",
			"small_net", "medium_net", "large_net", "super_large_net", "source", "fetched_at"}
	case "stock_float_share_daily":
		return []string{"ts_code", "trade_date", "float_share", "source"}
	case "sector_map_daily":
		return []string{"trade_date", "ts_code", "sector", "sector_type"}
	case "leader_rank_daily":
		return []string{"trade_date", "ts_code", "sector", "pct_chg", "gain_rank"}
	case "research_factor_health":
		// §FACTOR-LIFECYCLE 2026-12-07 因子级健康度写入白名单（与建表列逐字一致）。
		return []string{"created_at", "factor_id", "ir_window", "ir_slope", "kl_drift",
			"crowding", "zero_signal_days", "verdict"}
	case "ths_adj_events":
		return []string{"ts_code", "ex_date", "dividend", "bonus_ratio", "allot_ratio", "allot_price", "raw_rows", "payload_hash", "payload_json", "updated_at"}
	case "data_versions":
		return []string{"scope", "version", "built_at", "source_sha256", "row_count", "events_hash", "tail_seq", "last_date", "detail_json"}
	case "fina_pit_versions":
		// §TQ-PIT-VERSION 2026-12-30：版本化财务（复合主键 ts_code/end_date/revision_seq）。
		return []string{"ts_code", "end_date", "revision_seq", "ann_date", "knowledge_time", "ingest_time",
			"source", "source_hash", "report_type", "eps", "roe", "roe_waa", "roa", "roe_dt",
			"grossprofit_margin", "netprofit_margin", "debt_to_assets", "yoy_or", "yoy_net_profit",
			"or_yoy", "netprofit_yoy"}
	case "ths_adj_factor_meta":
		return []string{"ts_code", "data_version", "first_date", "last_date", "row_count", "change_dates", "event_count", "events_hash", "method", "built_at"}
	case "ths_adj_audit_runs":
		return []string{"run_id", "started_at", "finished_at", "data_version", "scope", "source", "from_date", "to_date", "checked_rows", "cross_checked_rows", "internal_checked_rows", "missing_rows", "bad_rows", "unverified_rows", "bad_codes", "max_dev_pp", "p50_dev_pp", "p95_dev_pp", "shadow_provider", "shadow_checked_rows", "shadow_ex_date_mismatches", "shadow_factor_mismatch_rows", "shadow_max_dev_pp", "shadow_status", "verdict", "samples_json", "detail_json"}
	}
	return nil
}

// isBareInsertIdent §INSERTLOCK 第一层防线：仅接受裸 SQL 标识符（字母/下划线开头，
// 其后字母/数字/下划线，长度 ≤ 64）——引号/反引号/空白/括号/逗号/分号/连字符一律拒绝。
// 表名列名以 fmt.Sprintf 直进语句文本，本校验把「列名位注入」（如 "a) , (SELECT ..."）
// 挡在拼语句之前。
func isBareInsertIdent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// validateInsertSurface §INSERTLOCK 写入面校验（InsertRows 前置闸）：
//  1. 表名与每个列名必须是裸标识符（isBareInsertIdent，防语句拼接注入）；
//  2. 表在 TableColumns 白名单内 → 列必须全部 ∈ 白名单（大小写不敏感，SQLite 列名不区分），
//     未知列显式报错；
//  3. 表不在白名单（migrations 扩展表/研究临时表，如 ths_break_pool_daily）→ 回退运行时
//     PRAGMA table_info 按实际 schema 校验：表不存在（schema 为空）或列缺失都显式报错。
//
// 拒绝而非静默容忍的取向：拼错列名旧行为依赖 SQLite 报错（信息含原始语句）或干脆写歪数据，
// 本闸在本地给出精确缺列信息，防导入脚本带错列继续跑。
// English: pre-flight write-surface validation — bare identifiers only, subset of the
// TableColumns whitelist when the table is known, runtime PRAGMA schema check otherwise;
// unknown columns error explicitly.
func (d *DB) validateInsertSurface(table string, cols []string) error {
	if !isBareInsertIdent(table) {
		return fmt.Errorf("store insert %q: 非法表名（仅允许裸标识符，禁止引号/空白/括号等）", table)
	}
	if len(cols) == 0 {
		return fmt.Errorf("store insert %s: 列清单为空", table)
	}
	for _, c := range cols {
		if !isBareInsertIdent(c) {
			return fmt.Errorf("store insert %s: 非法列名 %q（仅允许裸标识符）", table, c)
		}
	}
	allow := make(map[string]bool)
	if known := TableColumns(table); known != nil {
		for _, c := range known {
			allow[strings.ToLower(c)] = true
		}
	} else {
		// 白名单外表：以数据库实际 schema 为准（表不存在时 allow 为空 → 显式拒绝）。
		rows, err := d.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return fmt.Errorf("store insert %s: 查询表结构失败: %w", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return fmt.Errorf("store insert %s: 读取表结构失败: %w", table, err)
			}
			allow[strings.ToLower(name)] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store insert %s: 读取表结构失败: %w", table, err)
		}
		if len(allow) == 0 {
			return fmt.Errorf("store insert %s: 表不存在或无列结构（写入面白名单拒绝未知表）", table)
		}
	}
	for _, c := range cols {
		if !allow[strings.ToLower(c)] {
			return fmt.Errorf("store insert %s: 未知列 %q（不在该表写入白名单/实际结构中）", table, c)
		}
	}
	return nil
}
