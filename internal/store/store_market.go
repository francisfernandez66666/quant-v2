// store_market.go：自 store.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package store

import (
	"database/sql"
	"fmt"
	"log"
	"quant-trading-v2/internal/cntime"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（driver 名 "sqlite"）
)

// MaxTradeDate 返回某张行情表（daily/daily_basic/...）中指定股票的最近交易日，无数据返回空串。
// 用于逐票断点续传：从 max+1 日开始拉取。
// （MaxTradeDate returns a stock's latest loaded trade date in a bar table ("" if none),
// enabling per-stock resume from the next trading day.）
func (d *DB) MaxTradeDate(table, tsCode string) (string, error) {
	// trade_date 为 YYYYMMDD 字符串，字典序即时间序
	query := fmt.Sprintf("SELECT MAX(trade_date) FROM %s WHERE ts_code=?", table)
	var v sql.NullString
	if err := d.db.QueryRow(query, tsCode).Scan(&v); err != nil {
		return "", err
	}
	return v.String, nil
}

// MaxTradeDateAll 返回某行情表全局最近交易日（全部股票），无数据返回空串。
// （MaxTradeDateAll returns the latest trade date across all stocks in a bar table.）
func (d *DB) MaxTradeDateAll(table string) (string, error) {
	query := fmt.Sprintf("SELECT MAX(trade_date) FROM %s", table)
	var v sql.NullString
	if err := d.db.QueryRow(query).Scan(&v); err != nil {
		return "", err
	}
	return v.String, nil
}

// StockDelistDate 返回某代码的退市日（YYYYMMDD）；未退市/无记录返回空串。
// §N-12a：入参允许裸 6 位（分钟接口的形态）或带后缀的 ts_code——stocks 表只有 ts_code，
// 故用前缀匹配兜住裸代码。查不到 != 退市，调用方不得把空值当成“已退市”。
// English: returns delist_date for a code (bare 6-digit or full ts_code); empty = still listed
// or unknown, which callers must NOT treat as delisted.
func (d *DB) StockDelistDate(code string) (string, error) {
	var v sql.NullString
	err := d.db.QueryRow(
		`SELECT COALESCE(delist_date,'') FROM stocks WHERE ts_code=? OR ts_code LIKE ? LIMIT 1`,
		code, code+".%",
	).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return v.String, nil
}

// StockListDate 返回某代码的上市日（YYYYMMDD）；无记录/未装载返回空串。
// §DYN-T（方案 §8.4.4b 流动性前置）：做日内回转要排除次新股——它们单日振幅经常 10% 以上，
// 2.5% 的振幅门形同不设。查不到**不等于"没有上市日"**，调用方必须按"读数不可得"处理（fail-closed），
// 不能把空值当"上市很久"放行。
// English: list_date for a code (bare or ts_code); empty = unknown, which the T liquidity gate must
// treat as "reading unavailable" (block), never as "old enough".
func (d *DB) StockListDate(code string) (string, error) {
	var v sql.NullString
	err := d.db.QueryRow(
		`SELECT COALESCE(list_date,'') FROM stocks WHERE ts_code=? OR ts_code LIKE ? LIMIT 1`,
		code, code+".%",
	).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return v.String, nil
}

// MaxEndDate 返回财务类表（fina_indicator/income/cashflow）中某股票的最新报告期。
// （MaxEndDate returns a stock's latest report end_date in a financial table.）
func (d *DB) MaxEndDate(table, tsCode string) (string, error) {
	query := fmt.Sprintf("SELECT MAX(end_date) FROM %s WHERE ts_code=?", table)
	var v sql.NullString
	if err := d.db.QueryRow(query, tsCode).Scan(&v); err != nil {
		return "", err
	}
	return v.String, nil
}

// Count 返回表的行数（可选按日期过滤）。
// （Count returns a table's row count, optionally filtered by a date column lower bound.）
func (d *DB) Count(table string, fromDate string) (int, error) {
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", table)
	var args []any
	// 财务类用 end_date、行情类用 trade_date 作为通用"日期列"（按表内嵌的判断）
	if fromDate != "" {
		if table == "fina_indicator" || table == "income" || table == "cashflow" {
			query += " WHERE end_date >= ?"
		} else {
			query += " WHERE trade_date >= ?"
		}
		args = append(args, fromDate)
	}
	var n int
	if err := d.db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// TradeDates 返回 [from,to]（含）内全部交易日（升序）。
// §CAL-COVER-GO 登记（本批不改）：日历停更时"区间内交易日"会整段缺掉未来那截，调用方按
// 返回集合推进就等于把没维护的日期当作非交易日——与 nearBy 同型，判据要独立看末行覆盖度。
// （TradeDates returns the ascending trade dates within [from,to] inclusive.）
func (d *DB) TradeDates(from, to string) ([]string, error) {
	// 查询开市日历（is_open=1）并升序返回。
	rows, err := d.db.Query("SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date>=? AND cal_date<=? ORDER BY cal_date", from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// StockCodes 返回全部股票代码（含已退市）。
// （StockCodes returns all stock codes, delisted included.）
func (d *DB) StockCodes() ([]string, error) {
	// 全量代码清单，按代码升序。
	rows, err := d.db.Query("SELECT ts_code FROM stocks ORDER BY ts_code")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UniverseAt §WS-D D-2 时点股票池（消除幸存者偏差）：返回截至 date 已上市且未退市的股票
// （list_date ≤ date < delist_date；delist_date 空 = 仍未退市）。date 格式 YYYYMMDD。
// English: §WS-D D-2 point-in-time universe (survivorship-bias-free): stocks listed on or before date
// and not yet delisted (list_date ≤ date < delist_date; empty delist_date = still listed). Date format
// is YYYYMMDD.
func (d *DB) UniverseAt(date string) ([]string, error) {
	// §B4-PIT NULL 口径锁：delist_date 为 NULL（装载行没带过这一列的老 stocks 记录）必须按
	// "仍在市"处理——SQL 三值逻辑里 `delist_date = '' OR delist_date > ?` 对 NULL 整体为 NULL，
	// 会把在市的票静默逐出时点池（池悄悄缩水＝比降级更坏的哑故障）。IS NULL 显式收进放行腿。
	// English: §B4-PIT — a NULL delist_date (legacy rows inserted without the column) must count as
	// still-listed; the old two-branch predicate evaluated NULL and silently evicted live stocks.
	rows, err := d.db.Query(`SELECT ts_code FROM stocks
		WHERE list_date != '' AND list_date <= ?
		  AND (delist_date IS NULL OR delist_date = '' OR delist_date > ?)
		ORDER BY ts_code`, date, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// StockListing §B4-META 一条上市/退市元数据（baostock query_stock_basic 全表逐行）。
// 日期为 YYYYMMDD；ListDate 空=源侧未给出（不覆盖已落库值），DelistDate 空=仍在市。
// English: §B4-META one listing row from baostock query_stock_basic (all stocks incl. delisted).
type StockListing struct {
	TsCode     string
	Name       string
	ListDate   string
	DelistDate string
}

// UpsertStockListings §B4-META（2026-09-26）：把上市/退市日期元数据写入 stocks 表，
// 是 §WS-D D-2 时点股票池（UniverseAt）的数据前提——baostock 装载腿过去把这两列写死成
// 空串（cmd/dataload/baostock.go bsLoadMeta），防线有代码没粮草。语义：
// ① ts_code 不在库（退市票不在 query_all_stock 当日名单）→ INSERT OR IGNORE 补骨架行；
// ② 只在源值非空时覆盖对应日期列（空值不清已有值，避免降级源把真日期抹成空白）；
// ③ name 仅在库内为空时回填（不改已装载的票名）。
// English: §B4-META — backfills list_date/delist_date (the fuel UniverseAt was missing);
// never blanks existing values with empty source data.
func (d *DB) UpsertStockListings(rows []StockListing) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // 提交成功后 Rollback 为 no-op；失败路径统一回滚
	skel, err := tx.Prepare(`INSERT OR IGNORE INTO stocks(ts_code, name) VALUES(?, ?)`)
	if err != nil {
		return 0, err
	}
	defer skel.Close()
	upd, err := tx.Prepare(`UPDATE stocks SET
			list_date   = CASE WHEN ? != '' THEN ? ELSE COALESCE(list_date,'') END,
			delist_date = CASE WHEN ? != '' THEN ? ELSE COALESCE(delist_date,'') END,
			name        = CASE WHEN COALESCE(name,'') = '' THEN ? ELSE name END
		WHERE ts_code = ?`)
	if err != nil {
		return 0, err
	}
	defer upd.Close()
	var n int64
	for _, r := range rows {
		if r.TsCode == "" {
			continue
		}
		if _, err := skel.Exec(r.TsCode, r.Name); err != nil {
			return n, fmt.Errorf("store upsert listing %s: %w", r.TsCode, err)
		}
		res, err := upd.Exec(r.ListDate, r.ListDate, r.DelistDate, r.DelistDate, r.Name, r.TsCode)
		if err != nil {
			return n, fmt.Errorf("store update listing %s: %w", r.TsCode, err)
		}
		c, _ := res.RowsAffected()
		n += c
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// StockMetaStats §B4-PIT 覆盖率读数：stocks 表总数 / list_date 已填 / delist_date 已填。
// 时点股票池判定"防线有没有粮"用——覆盖为 0 时回放必须把降级抬成可见读数而不是静默空池。
// English: §B4-PIT coverage probe (total / list_date filled / delist_date filled) so the replay
// can tell "PIT has data" from "PIT would silently return an empty pool".
// StockMetaStats 基础信息表（stocks）的健康度读数：调用方靠它区分「PIT 有数据」与
// 「PIT 会静默回空池」——后者是最危险的静默降级形态。
type StockMetaStats struct {
	Total      int // stocks 表行数
	WithList   int // list_date 非空
	WithDelist int // delist_date 非空（已退市样本，幸存者偏差的补集）
}

// StockMetaStats 读取基础信息表的统计读数（字段含义见 StockMetaStats），错误原样上抛。
func (d *DB) StockMetaStats() (StockMetaStats, error) {
	var s StockMetaStats
	err := d.db.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN COALESCE(list_date,'') != '' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN COALESCE(delist_date,'') != '' THEN 1 ELSE 0 END), 0)
		FROM stocks`).Scan(&s.Total, &s.WithList, &s.WithDelist)
	return s, err
}

// ReadyStockCount 返回近一年（约 244 个交易日）内有日线数据的股票数。
// 作为"研究池就绪"的代理：B3/B5 因子装配与盘口扫描依赖近一年有行情的股票。
// （ReadyStockCount returns how many stocks have daily bars within the last year
// (~244 trading days), the proxy for "research-ready": B3/B5 factor assembly and
// depth scanning depend on stocks with recent daily data.）
func (d *DB) ReadyStockCount() (int, error) {
	cutoff := cntime.Now().AddDate(-1, 0, 0).Format("20060102")
	var n int
	err := d.db.QueryRow(`SELECT COUNT(DISTINCT ts_code) FROM daily WHERE trade_date >= ?`, cutoff).Scan(&n)
	return n, err
}

// HfqBars 读取某股票 hfq 后复权日线（升序）。
// 数据源路由开关（PrimarySourceThsDaily / ThsFactorsReady）已收为包内私有，
// 唯一写入口见 source_routing.go 的 ConfigureSource / ConfigureSourceFromFile；
// 本文件只经 useThsDaily()/useThsHfq() 读取。
// 注意：门禁未过时 hfq 仍走旧表——ths 复权因子尚在草稿态（对账门禁未过，见
// docs/HITHINK_DATA_SOURCE_PLAN.md §6.3）。
//
// 换算：hfq_close = close * adj_factor（基座因子在收益率/动量等比例型因子里自然抵消；
// 价格类因子如 MA/52周高距在同一基准下自洽，不影响相对结论）。
// （HfqBars reads a stock's hfq back-adjusted daily bars (ascending). hfq_close = close * adj_factor;
// the base factor cancels in ratio-based factors and stays self-consistent for price factors.）
func (d *DB) HfqBars(tsCode, start, end string) ([]Bar, error) {
	// §数据源路由：主源=hithink 且复权门禁通过 → ths 双表 join；
	// 否则走旧表（baostock）——因子口径未定稿前绝不混用两套复权体系。
	if useThsHfq() {
		var n int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM ths_adj_factor WHERE ts_code=?`,
			tsCode).Scan(&n); err == nil && n > 0 {
			return d.thsHfqBars(tsCode, start, end)
		}
	}
	// 主源路径：日线 × 复权因子（缺因子按 1 兜底），后复权口径计算。
	//
	// §ADJ(P0-A 20260922)：adj_factor 是【事件稀疏点】表——写入口 cmd/dataload/baostock.go
	// （bsLoadStockTables 的 adjRows 构造处、bsLoadAdjFactor 专项补齐处）存的 trade_date =
	// normDate(dividoperatedate)（分红实施日），一只票一年通常只有 0~3 行，而不是每个交易日一行。
	// 因此因子必须**前向填充**：取"不晚于该交易日的最近一个事件日"的因子
	// （与同包 ths_tables.go 的 LegacyAdjFactorAt 语义严格一致）。
	// 若写成等值 JOIN（因子日 == 行情日），非除权日全部落空 → COALESCE 兜成 1 →
	// **后复权价退化为不复权价**，回测/因子研究/图表复权口径全链路失真——这正是本处缺陷。
	// 允许例外：allow-legacy-adj-join-eq —— 本函数为前向填充的合法实现点，注释中出现的
	// "因子日 == 行情日" 仅为反面说明，SQL 内不含等值 JOIN 形态。
	query := `SELECT d.trade_date,
		COALESCE(d.open,0), COALESCE(d.high,0), COALESCE(d.low,0), COALESCE(d.close,0),
		COALESCE(d.vol,0), COALESCE(d.amount,0),
		COALESCE((SELECT a.adj_factor FROM adj_factor a
		          WHERE a.ts_code=d.ts_code AND a.trade_date<=d.trade_date
		          ORDER BY a.trade_date DESC LIMIT 1), 1) AS adj
		FROM daily d
		WHERE d.ts_code=? AND d.trade_date>=? AND d.trade_date<=?
		ORDER BY d.trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bar
	// 逐行按复权因子换算：hfc_close = close × adj_factor（量能不换算）。
	for rows.Next() {
		var b Bar
		var adj float64
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount, &adj); err != nil {
			return nil, err
		}
		// hfq 换算：价格类按复权因子等比缩放；量能不需复权
		b.Open *= adj
		b.High *= adj
		b.Low *= adj
		b.Close *= adj
		out = append(out, b)
	}
	return out, rows.Err()
}

// RawBars 读取某股票未复权日线（升序），供回测按真实成交价撮合。
// （RawBars reads a stock's unadjusted daily bars for realistic backtest fills.）
func (d *DB) RawBars(tsCode, start, end string) ([]Bar, error) {
	// §数据源路由：主源=同花顺（新）且该股有 ths 数据 → 读 ths_daily；
	// 无数据回退旧 daily 表（缺口登记重试队列的 provenance 机制随 Phase E 补齐）。
	if useThsDaily() {
		var n int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM ths_daily WHERE ts_code=? AND trade_date<=?`,
			tsCode, end).Scan(&n); err == nil && n > 0 {
			return d.thsRawBars(tsCode, start, end)
		}
	}
	// 旧表路径：直读 daily 未复权行情（供回测真实成交价撮合）。
	query := `SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM daily WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bar
	for rows.Next() {
		var b Bar
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// thsRawBars 读同花顺（新）日K（升序），形状与 RawBars 一致。
func (d *DB) thsRawBars(tsCode, start, end string) ([]Bar, error) {
	// 直读 ths_daily 未复权行情（升序）。
	query := `SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM ths_daily WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bar
	for rows.Next() {
		var b Bar
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// thsHfqBars 读同花顺（新）日K×因子的后复权序列（hfq_close = close × factor）。
//
// §ADJ 两源同核对（P0-A 20260922 施工核实，以代码为准不看文档）：
// ths_adj_factor 的**唯一写入口** cmd/dataload/hithink_sync.go 的 cmdHithinkSyncAdjFactors：
//   - 先 `db.ThsDatesSince(code, since)` 取该标的窗口内**全部交易日**；
//   - 再对每个交易日 `batch = append(batch, ThsAdjFactorRow{TsCode, TradeDate: dt, Factor: cur})`
//     逐日物化**累计**因子（cur 只在跨过除权事件时乘一次乘数，之后原样续写到下一个事件日）。
//
// 即 ths 侧是【日粒度全覆盖的累计值】，与 baostock 侧的【事件稀疏点】形态根本不同 ⇒
// 这里的等值 JOIN 语义**正确**，不需要前向填充（若强行改成子查询反而掩盖"因子未按日物化"
// 的数据缺陷）。允许例外：allow-legacy-adj-join-eq —— 等值 JOIN 作用于 ths_adj_factor
// （日累计全覆盖表），不是事件稀疏的 adj_factor。
// 已知覆盖缺口（门禁放行前须补，本次登记不修）：hithink_sync 只为"窗口内有事件"的标的展开
// （无事件即 continue，与同文件"无事件也物化恒等基线行"的注释不符），且只覆盖 since 之后
// 的日期 —— 门禁切换后，跨 since 之前的区间会被这条内连接丢行。
func (d *DB) thsHfqBars(tsCode, start, end string) ([]Bar, error) {
	// ths_daily JOIN ths_adj_factor：价格类在 SQL 层直接乘因子做后复权（量能不换算）。
	query := `SELECT b.trade_date,
		COALESCE(b.open,0)*f.factor, COALESCE(b.high,0)*f.factor,
		COALESCE(b.low,0)*f.factor, COALESCE(b.close,0)*f.factor,
		COALESCE(b.vol,0), COALESCE(b.amount,0)
		FROM ths_daily b JOIN ths_adj_factor f ON f.ts_code=b.ts_code AND f.trade_date=b.trade_date
		WHERE b.ts_code=? AND b.trade_date>=? AND b.trade_date<=? ORDER BY b.trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bar
	for rows.Next() {
		var b Bar
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DailyBasicRange 读取某股票一段区间的每日指标（升序），供估值/流动性类因子。
// （DailyBasicRange reads a stock's per-day indicators over a range for valuation/liquidity factors.）
func (d *DB) DailyBasicRange(tsCode, start, end string) ([]DailyBasic, error) {
	// 查询区间内每日估值/流动性指标（缺失字段按 0 兜底）。
	query := `SELECT trade_date,
		COALESCE(turnover_rate,0), COALESCE(volume_ratio,0), COALESCE(pe_ttm,0),
		COALESCE(pb,0), COALESCE(ps_ttm,0), COALESCE(pcf_ttm,0), COALESCE(dv_ttm,0),
		COALESCE(total_share,0), COALESCE(total_mv,0), COALESCE(circ_mv,0), COALESCE(is_st,0)
		FROM daily_basic WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyBasic
	for rows.Next() {
		var b DailyBasic
		if err := rows.Scan(&b.Date, &b.TurnoverRate, &b.VolumeRatio, &b.PETTM, &b.PB, &b.PSTTM,
			&b.PcfTTM, &b.DVTTM, &b.TotalShare, &b.TotalMV, &b.CircMV, &b.IsST); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// IncomeHistory 读取某股票全部利润表快照（按报告期升序），供 SUE 等单季净利因子。
// （IncomeHistory reads a stock's income-statement snapshots for single-quarter factors.）
func (d *DB) IncomeHistory(tsCode string) ([]IncomeRow, error) {
	query := `SELECT end_date, COALESCE(n_income_attr_p,0), COALESCE(revenue,0)
		FROM income WHERE ts_code=? ORDER BY end_date`
	rows, err := d.db.Query(query, tsCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IncomeRow
	for rows.Next() {
		var r IncomeRow
		if err := rows.Scan(&r.EndDate, &r.NIncomeAttrP, &r.Revenue); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FinaHistory 读取某股票全部财务指标快照（按报告期升序），供成长/质量因子。
// 含 ann_date（公告日），供回测做点对时（point-in-time）过滤、避免未来函数。
// §N-5（2026-09-22 PM 批）：ann_date 在旧装载行里可以是 NULL（baostock 某些期不给披露日），
// 而 Scan 进 string 会直接报错 → 整次查询失败 → 上游 fina_cache 把 err 吞掉返回 nil，
// 表现是"这只票没有财务因子"（七项指标静默全 0），实际只是披露日缺失。现 COALESCE 成空串，
// 缺失=不可知（下游新鲜度判定据此处理），不再连带丢掉整行数据。
// English: §N-5 — ann_date may be NULL on legacy rows; scanning NULL into a string failed the whole
// query, and the caller swallowed the error, so the stock silently lost all seven financial factors.
// COALESCE to "" now: unknown announcement date, but the row still counts.
func (d *DB) FinaHistory(tsCode string) ([]FinaRow, error) {
	query := `SELECT end_date, COALESCE(ann_date,''),
		COALESCE(eps,0), COALESCE(roe,0), COALESCE(roa,0), COALESCE(grossprofit_margin,0),
		COALESCE(netprofit_margin,0), COALESCE(debt_to_assets,0), COALESCE(yoy_or,0),
		COALESCE(yoy_net_profit,0)
		FROM fina_indicator WHERE ts_code=? ORDER BY end_date`
	rows, err := d.db.Query(query, tsCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FinaRow
	for rows.Next() {
		var f FinaRow
		if err := rows.Scan(&f.EndDate, &f.AnnDate, &f.EPS, &f.ROE, &f.ROA, &f.GrossMargin,
			&f.NetMargin, &f.DebtToAssets, &f.YoyOR, &f.YoyNetProfit); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// IndexBars 读取指数日线（如沪深300，升序），供超额收益基准。
// （IndexBars reads index daily bars (e.g. CSI300) as the excess-return benchmark.）
func (d *DB) IndexBars(tsCode, start, end string) ([]Bar, error) {
	query := `SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM index_daily WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bar
	for rows.Next() {
		var b Bar
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LimitRange 读取某股票一段区间的涨跌停价（升序），供回测 T+1 与涨跌停约束。
// （LimitRange reads a stock's limit-up/down prices over a range for backtest constraints.）
func (d *DB) LimitRange(tsCode, start, end string) ([]LimitRow, error) {
	query := `SELECT trade_date, COALESCE(up_limit,0), COALESCE(down_limit,0) FROM stk_limit
		WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
	rows, err := d.db.Query(query, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LimitRow
	for rows.Next() {
		var l LimitRow
		if err := rows.Scan(&l.Date, &l.Up, &l.Down); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Bar 日线（未复权原始价 + 成交量/额），研究读取的基本单元。
// （Bar is one daily bar with raw prices, the basic read unit for research.）
type Bar struct {
	Date   string  // 交易日 YYYYMMDD
	Open   float64 // 开盘
	High   float64 // 最高
	Low    float64 // 最低
	Close  float64 // 收盘
	Vol    float64 // 成交量（手）
	Amount float64 // 成交额（元）
}

// DailyBasic 每日指标行。
// （DailyBasic is one row of per-day market indicators.）
type DailyBasic struct {
	Date         string  // 日期
	TurnoverRate float64 // 换手率(%)
	VolumeRatio  float64 // 量比
	PETTM        float64 // 市盈率 TTM
	PB           float64 // 市净率
	PSTTM        float64 // 市销率 TTM
	PcfTTM       float64 // 市现率 TTM
	DVTTM        float64 // 股息率 TTM(%)
	TotalShare   float64 // 总股本(股)
	TotalMV      float64 // 总市值(万元)
	CircMV       float64 // 流通市值(万元)
	IsST         int     // 是否 ST（1=是）
}

// IncomeRow 利润表快照行（SUE 单季净利因子来源）。
// （IncomeRow is one income-statement snapshot for single-quarter factors.）
type IncomeRow struct {
	EndDate      string  // 报告期 YYYYMMDD
	NIncomeAttrP float64 // 归母净利润（累计值）
	Revenue      float64 // 营业收入（累计值）
}

// FinaRow 财务指标快照行（质量/成长因子来源）。
// （FinaRow is one financial-indicator snapshot for quality/growth factors.）
type FinaRow struct {
	EndDate      string  // 报告期 YYYYMMDD
	AnnDate      string  // 公告日 YYYYMMDD（点对时过滤用）
	EPS          float64 // 每股收益
	ROE          float64 // 净资产收益率
	ROA          float64 // 总资产收益率
	GrossMargin  float64 // 毛利率(%)
	NetMargin    float64 // 净利率(%)
	DebtToAssets float64 // 资产负债率(%)
	YoyOR        float64 // 营收同比增长(%)
	YoyNetProfit float64 // 净利同比增长(%)
}

// LimitRow 涨跌停价行。
// （LimitRow is one row of limit-up/down prices.）
type LimitRow struct {
	Date string  // 日期
	Up   float64 // 涨停价
	Down float64 // 跌停价
}

// DebugCount 输出各表行数（dataload verify 用）。
// 分钟表单独走 MinuteTableStats：只报行数看不出"回填是不是被上游窗口截了"，
// 必须连同 codes/span/平均每票每日根数一起打（avg 远低于 48 = 截断，见 §MINUTE-K 文件头）。
// （DebugCount logs row counts per table for dataload verify; minute bars print the full summary.）
func (d *DB) DebugCount() {
	for _, t := range []string{"stocks", "trade_cal", "daily", "adj_factor", "daily_basic", "stk_limit", "index_daily", "fina_indicator", "income", "cashflow"} {
		n, err := d.Count(t, "")
		if err != nil {
			log.Printf("[store] %s count err: %v", t, err)
			continue
		}
		log.Printf("[store] %s: %d 行", t, n)
	}
	if st, err := d.MinuteTableStats(5); err != nil {
		log.Printf("[store] minute_klines count err: %v", err)
	} else {
		log.Printf("[store] minute_klines(scale=%d): %s", st.Scale, st)
	}
}

// Checkpoint §W4-c WAL 例行收口：TRUNCATE 模式把 -wal 文件清零并回主库。
// 夜间链/批量装载结束后调用一次，防 -wal 长期膨胀挤占小盘 VPS 磁盘；
// 失败仅记日志不中断调用方。English: truncates the WAL after heavy batch writes.
func (d *DB) Checkpoint() error {
	var ign, logN, ckpt int
	if err := d.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&ign, &logN, &ckpt); err != nil {
		return err
	}
	log.Printf("[store] wal_checkpoint(TRUNCATE): frames=%d→%d", logN, ckpt)
	return nil
}
