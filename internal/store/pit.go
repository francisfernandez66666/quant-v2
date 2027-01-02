package store

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
)

// §5.10 / §5.16 PIT 股票池、退市补全与覆盖率守卫。
// 说明：本文件刻意不改 store_market.go 的存量方法签名；StockMetaStats 现有三字段保持兼容，
// 需要完整缺失计数/覆盖率时走 StockMetaPITStats(asOf)（返回 PITStockMetaStats）。
const (
	// PITListCoverageMin list_date 覆盖率下限（分母=stocks 总行数）。
	PITListCoverageMin = 0.99
	// PITDelistCoverageMin 已知退市样本 delist_date 覆盖率下限。
	PITDelistCoverageMin = 0.95
	// PITRequireListDate 时点池必须要求 list_date（空 date 不当作全历史在市）。
	PITRequireListDate = true
	// pitDelistLookbackDays 无 delist_date 但最后行情早于该天数的样本视作"疑似退市缺日期"。
	pitDelistLookbackDays = 365
	// pitLastDateBatchSize §ADJ-QUALITY-LATENCY：候选集定点取最后行情日的每批容量。
	// 用覆盖索引 (ts_code, trade_date) 做 SEARCH 取代全表 GROUP BY，保持输出逐字段等价。
	pitLastDateBatchSize = 400
)

// ErrPITUniverseIncomplete 覆盖率/元数据不足时的 fail-closed 错误（研究/B4 入口不得吞掉）。
var ErrPITUniverseIncomplete = errors.New("PIT universe incomplete")

// StockMetaPITStats 是 StockMetaStats 的 PIT 扩展读数。
// 字段命名对齐计划 §5.10：Total/WithList/WithDelist/MissingList/MissingDelist/ListedActive/DelistedKnown。
type PITStockMetaStats struct {
	StockMetaStats
	AsOf          string
	MissingList   int
	MissingDelist int
	ListedActive  int
	DelistedKnown int
}

// ListCoverage 返回 list_date 覆盖率（Total=0 时为 0，不伪造 100%）。
func (s StockMetaStats) ListCoverage() float64 {
	if s.Total <= 0 {
		return 0
	}
	return float64(s.WithList) / float64(s.Total)
}

// DelistCoverage 返回基础三字段口径的退市日覆盖（WithDelist/Total）。
// 精确的"已知退市样本"覆盖率见 PITStockMetaStats.DelistCoverage（把疑似退市缺日期计入分母）。
func (s StockMetaStats) DelistCoverage() float64 {
	if s.Total <= 0 {
		return 0
	}
	return float64(s.WithDelist) / float64(s.Total)
}

// ListCoverage 覆盖嵌入的基础方法（语义一致）。
func (s PITStockMetaStats) ListCoverage() float64 { return s.StockMetaStats.ListCoverage() }

// DelistCoverage 已知退市样本覆盖率 = WithDelist / (WithDelist + MissingDelist)。
// 无任何已知退市样本（分母 0）时返回 0（空表/未装载不伪装成达标）。
func (s PITStockMetaStats) DelistCoverage() float64 {
	denom := s.WithDelist + s.MissingDelist
	if denom <= 0 {
		return 0
	}
	return float64(s.WithDelist) / float64(denom)
}

// UniverseStats 时点股票池与覆盖率读数（回放/研究报告统一使用）。
type UniverseStats struct {
	AsOf           string  `json:"as_of"`
	Total          int     `json:"total"`
	WithList       int     `json:"with_list"`
	WithDelist     int     `json:"with_delist"`
	MissingList    int     `json:"missing_list"`
	MissingDelist  int     `json:"missing_delist"`
	ListedActive   int     `json:"listed_active"`
	DelistedKnown  int     `json:"delisted_known"`
	InPool         int     `json:"in_pool"`
	DelistedInPool int     `json:"delisted_in_pool"`
	ListCoverage   float64 `json:"pit_list_coverage"`
	DelistCoverage float64 `json:"pit_delist_coverage"`
}

// IsEmpty 是否没有任何覆盖率读数（空库/未初始化）。
func (u UniverseStats) IsEmpty() bool { return u.Total == 0 }

// normalizePITDate 统一紧凑日期（YYYYMMDD），允许输入带连字符/斜杠。
func normalizePITDate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "/", "")
	return s
}

// compactDayBefore 在固定北京时区（cntime.Loc，不依赖宿主 TZ）下把 YYYYMMDD 回退 days 天。
func compactDayBefore(day string, days int) (string, bool) {
	t, err := time.ParseInLocation("20060102", day, cntime.Loc)
	if err != nil {
		return "", false
	}
	return t.AddDate(0, 0, -days).Format("20060102"), true
}

// ensurePITSchema 幂等补齐 PIT 相关列/表（老库安全；store.Open 的 migrate 应已包含同样 DDL）。
// 只做幂等 DDL，不写任何业务数据。
func (d *DB) ensurePITSchema() error {
	columns := []struct{ table, col, ddl string }{
		{"stocks", "list_date_source", "ALTER TABLE stocks ADD COLUMN list_date_source TEXT NOT NULL DEFAULT ''"},
		{"stocks", "delist_date_source", "ALTER TABLE stocks ADD COLUMN delist_date_source TEXT NOT NULL DEFAULT ''"},
		{"stocks", "updated_at", "ALTER TABLE stocks ADD COLUMN updated_at TEXT"},
		{"income", "ann_date", "ALTER TABLE income ADD COLUMN ann_date TEXT NOT NULL DEFAULT ''"},
		{"income", "ann_date_source", "ALTER TABLE income ADD COLUMN ann_date_source TEXT NOT NULL DEFAULT ''"},
		{"fina_indicator", "ann_date_source", "ALTER TABLE fina_indicator ADD COLUMN ann_date_source TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range columns {
		ok, err := d.tableExists(c.table)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		has, err := d.hasColumn(c.table, c.col)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.Exec(c.ddl); err != nil {
			return fmt.Errorf("store pit schema %s.%s: %w", c.table, c.col, err)
		}
	}
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS index_member_pit (
		index_code TEXT NOT NULL,
		ts_code TEXT NOT NULL,
		in_date TEXT NOT NULL DEFAULT '',
		out_date TEXT NOT NULL DEFAULT '',
		weight REAL,
		source TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (index_code, ts_code, in_date)
	)`); err != nil {
		return fmt.Errorf("store pit schema index_member_pit: %w", err)
	}
	return nil
}

// StockMetaPITStats 读取指定时点的完整元数据读数：
// - list/delist 基础覆盖；
// - MissingDelist：无 delist_date 但存在行情且最后行情早于 asOf-365 天（疑似已退市却没写日期）；
// - ListedActive：无 delist_date 的行数；DelistedKnown：有 delist_date 的行数。
// 绝不回写/伪造任何日期。
func (d *DB) StockMetaPITStats(asOf string) (PITStockMetaStats, error) {
	basic, err := d.StockMetaStats()
	if err != nil {
		return PITStockMetaStats{}, err
	}
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		asOf = cntime.Now().In(cntime.Loc).Format("20060102")
	}
	out := PITStockMetaStats{
		StockMetaStats: basic,
		AsOf:           asOf,
		MissingList:    basic.Total - basic.WithList,
		DelistedKnown:  basic.WithDelist,
		ListedActive:   basic.Total - basic.WithDelist,
	}
	if out.MissingList < 0 {
		out.MissingList = 0
	}
	cutoff, okCut := compactDayBefore(asOf, pitDelistLookbackDays)
	if !okCut {
		return out, nil
	}
	// 仅对"缺退市日 + 有 list_date + 在 asOf 前有行情"的票判断疑似退市：
	// 从未有行情的票可能是未装载，不凭空空推断。
	rows, err := d.db.Query(`SELECT ts_code, COALESCE(list_date,''), COALESCE(delist_date,'') FROM stocks`)
	if err != nil {
		return out, err
	}
	var candidates []string
	for rows.Next() {
		var ts, ld, dd string
		if err := rows.Scan(&ts, &ld, &dd); err != nil {
			rows.Close()
			return out, err
		}
		if strings.TrimSpace(dd) == "" && strings.TrimSpace(ld) != "" {
			candidates = append(candidates, ts)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	if len(candidates) == 0 {
		return out, nil
	}
	lastByCode := map[string]string{}
	collect := func(table string) error {
		exists, err := d.tableExists(table)
		if err != nil || !exists {
			return err
		}
		// §ADJ-QUALITY-LATENCY：只对候选集按批定点取 MAX(trade_date)；
		// 后续只遍历 candidates 读 lastByCode[ts]，故与全表 GROUP BY 输出等价，
		// 但利用 (ts_code, trade_date) 覆盖索引避免 14GB 库全表扫描。
		for start := 0; start < len(candidates); start += pitLastDateBatchSize {
			end := start + pitLastDateBatchSize
			if end > len(candidates) {
				end = len(candidates)
			}
			batch := candidates[start:end]
			ph := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
			q := fmt.Sprintf(`SELECT ts_code, MAX(trade_date) FROM %s
				WHERE ts_code IN (%s) AND trade_date != '' AND trade_date <= ? GROUP BY ts_code`, table, ph)
			args := make([]interface{}, 0, len(batch)+1)
			for _, ts := range batch {
				args = append(args, ts)
			}
			args = append(args, asOf)
			rs, err := d.db.Query(q, args...)
			if err != nil {
				return err
			}
			for rs.Next() {
				var ts string
				var lastNull *string
				if err := rs.Scan(&ts, &lastNull); err != nil {
					rs.Close()
					return err
				}
				if lastNull == nil || *lastNull == "" {
					continue
				}
				if *lastNull > lastByCode[ts] {
					lastByCode[ts] = *lastNull
				}
			}
			if err := rs.Err(); err != nil {
				rs.Close()
				return err
			}
			rs.Close()
		}
		return nil
	}
	if err := collect("daily"); err != nil {
		return out, err
	}
	if err := collect("ths_daily"); err != nil {
		return out, err
	}
	// §514：盒端主源表同样纳入最后行情日候选（缺表由 collect 内 tableExists 跳过）。
	if err := collect("qmt_daily_bars"); err != nil {
		return out, err
	}
	for _, ts := range candidates {
		last := lastByCode[ts]
		if last != "" && last < cutoff {
			out.MissingDelist++
		}
	}
	return out, nil
}

// UniverseAtWithStats §5.10 时点池 + 覆盖率读数：
// 语义固定为 list_date != ” AND list_date <= asOf AND
// (delist_date IS NULL OR delist_date = ” OR delist_date > asOf)，即 delist_date 当日不在池。
func (d *DB) UniverseAtWithStats(date string) ([]string, UniverseStats, error) {
	date = normalizePITDate(date)
	stats, err := d.StockMetaPITStats(date)
	if err != nil {
		return nil, UniverseStats{}, err
	}
	return d.universeAtWithStatsFrom(date, stats)
}

// universeAtWithStatsFrom §ADJ-QUALITY-LATENCY：复用已算出的 PITStockMetaStats，
// 避免 AdjQualitySnapshot 对同一时点重复跑两遍全表元数据聚合。
func (d *DB) universeAtWithStatsFrom(date string, stats PITStockMetaStats) ([]string, UniverseStats, error) {
	date = normalizePITDate(date)
	us := UniverseStats{
		AsOf:           date,
		Total:          stats.Total,
		WithList:       stats.WithList,
		WithDelist:     stats.WithDelist,
		MissingList:    stats.MissingList,
		MissingDelist:  stats.MissingDelist,
		ListedActive:   stats.ListedActive,
		DelistedKnown:  stats.DelistedKnown,
		ListCoverage:   stats.ListCoverage(),
		DelistCoverage: stats.DelistCoverage(),
	}
	rows, err := d.db.Query(`SELECT ts_code, CASE WHEN COALESCE(delist_date,'') != '' THEN 1 ELSE 0 END
		FROM stocks
		WHERE list_date != '' AND list_date <= ?
		  AND (delist_date IS NULL OR delist_date = '' OR delist_date > ?)
		ORDER BY ts_code`, date, date)
	if err != nil {
		return nil, us, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ts string
		var delistedKnown int
		if err := rows.Scan(&ts, &delistedKnown); err != nil {
			return nil, us, err
		}
		out = append(out, ts)
		if delistedKnown != 0 {
			us.DelistedInPool++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, us, err
	}
	us.InPool = len(out)
	return out, us, nil
}

// PITUniverseGuard 研究/B4 入口的 fail-closed 守卫：
// 1) stocks 空表或 list_date 覆盖率 < PITListCoverageMin；
// 2) 行情表（daily/ths_daily）中存在 stocks 无记录的代码。
// 任一命中均返回包装 ErrPITUniverseIncomplete 的错误（details 点名原因）。
// 注：delist 覆盖率阈值只用于 EnsureStockMetaCoverage 告警/验收（不在此处硬拦），
// 避免"长期停牌无行情"被误判为缺退市日而把正常入口打红；退市日缺失通过报告读数与告警暴露。
func (d *DB) PITUniverseGuard(asOf string) error {
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		return fmt.Errorf("%w: asOf 为空（禁止默认用当前全市场代码表）", ErrPITUniverseIncomplete)
	}
	stats, err := d.StockMetaPITStats(asOf)
	if err != nil {
		return fmt.Errorf("%w: 读取元数据失败: %v", ErrPITUniverseIncomplete, err)
	}
	if stats.Total == 0 {
		return fmt.Errorf("%w: stocks 表为空 asOf=%s", ErrPITUniverseIncomplete, asOf)
	}
	if cov := stats.ListCoverage(); cov < PITListCoverageMin {
		return fmt.Errorf("%w: list_date 覆盖率 %.4f (%d/%d) 低于阈值 %.2f asOf=%s",
			ErrPITUniverseIncomplete, cov, stats.WithList, stats.Total, PITListCoverageMin, asOf)
	}
	missing := map[string]bool{}
	for _, table := range []string{"daily", "ths_daily", "qmt_daily_bars"} {
		exists, err := d.tableExists(table)
		if err != nil {
			return fmt.Errorf("%w: 检查行情表 %s 失败: %v", ErrPITUniverseIncomplete, table, err)
		}
		if !exists {
			continue
		}
		q := fmt.Sprintf(`SELECT DISTINCT ts_code FROM %s
			WHERE ts_code != '' AND ts_code NOT IN (SELECT ts_code FROM stocks)
			ORDER BY ts_code LIMIT 16`, table)
		rows, err := d.db.Query(q)
		if err != nil {
			return fmt.Errorf("%w: 检查 %s 无 stocks record 代码失败: %v", ErrPITUniverseIncomplete, table, err)
		}
		for rows.Next() {
			var ts string
			if err := rows.Scan(&ts); err != nil {
				rows.Close()
				return fmt.Errorf("%w: 读取 %s 代码失败: %v", ErrPITUniverseIncomplete, table, err)
			}
			missing[ts] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("%w: 读取 %s 代码失败: %v", ErrPITUniverseIncomplete, table, err)
		}
		rows.Close()
	}
	if len(missing) > 0 {
		sample := make([]string, 0, len(missing))
		for ts := range missing {
			sample = append(sample, ts)
		}
		// 稳定排序输出，便于测试断言与排障。
		for i := 1; i < len(sample); i++ {
			for j := i; j > 0 && sample[j] < sample[j-1]; j-- {
				sample[j], sample[j-1] = sample[j-1], sample[j]
			}
		}
		return fmt.Errorf("%w: 行情表存在 %d 只无 stocks 记录的代码（如 %s）",
			ErrPITUniverseIncomplete, len(missing), strings.Join(sample, ","))
	}
	return nil
}

// StockMetaCoverageOptions EnsureStockMetaCoverage 显式选项。
type StockMetaCoverageOptions struct {
	// DeriveListDateFromFirstBar 仅显式开启时才允许用 daily/ths_daily 首个交易日派生 list_date，
	// 写 list_date_source='first_bar'；绝不触碰 delist_date/delist_date_source。
	DeriveListDateFromFirstBar bool
}

// EnsureStockMetaCoverage 夜间同步后的覆盖率收口：
//   - 默认绝不自动填任何日期（不静默推断）；
//   - 仅在显式传 DeriveListDateFromFirstBar=true 时从首个行情日派生缺失的 list_date 并标记来源；
//   - delist_date 只能来自供应商/交易所公告，本函数永不填；
//   - 低于阈值打 §PIT-META 告警并写 metrics（与质量看板同出口）。
func (d *DB) EnsureStockMetaCoverage(opts ...StockMetaCoverageOptions) (PITStockMetaStats, error) {
	if err := d.ensurePITSchema(); err != nil {
		return PITStockMetaStats{}, err
	}
	var opt StockMetaCoverageOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.DeriveListDateFromFirstBar {
		if err := d.deriveStockListDatesFromFirstBar(); err != nil {
			return PITStockMetaStats{}, err
		}
	}
	stats, err := d.StockMetaPITStats("")
	if err != nil {
		return stats, err
	}
	listCov := stats.ListCoverage()
	delistCov := stats.DelistCoverage()
	denom := stats.WithDelist + stats.MissingDelist
	warn := stats.Total > 0 && (listCov < PITListCoverageMin || (denom > 0 && delistCov < PITDelistCoverageMin))
	// metrics 与 §5.8 同出口（进程内 gauge）；告警只留痕、绝不自动填假日期。
	metrics.SetGauge("quant_pit_list_coverage_bps", int64(listCov*10000))
	if denom > 0 {
		metrics.SetGauge("quant_pit_delist_coverage_bps", int64(delistCov*10000))
	} else {
		metrics.SetGauge("quant_pit_delist_coverage_bps", -1)
	}
	metrics.SetGauge("quant_pit_missing_list_rows", int64(stats.MissingList))
	metrics.SetGauge("quant_pit_missing_delist_rows", int64(stats.MissingDelist))
	if warn {
		log.Printf("§PIT-META 告警：list 覆盖率 %.4f (%d/%d) 阈值 %.2f；delist 覆盖率 %.4f (%d/%d) 阈值 %.2f；"+
			"MissingList=%d MissingDelist=%d（不自动伪造日期，需供应商/交易所公告或显式 first_bar 派生）",
			listCov, stats.WithList, stats.Total, PITListCoverageMin,
			delistCov, stats.WithDelist, denom, PITDelistCoverageMin,
			stats.MissingList, stats.MissingDelist)
	}
	return stats, nil
}

// deriveStockListDatesFromFirstBar 显式派生：仅对 list_date 为空的 stocks 行，取其 daily/ths_daily
// 最早交易日写入 list_date，并标 list_date_source='first_bar'。绝不写 delist_date。
func (d *DB) deriveStockListDatesFromFirstBar() error {
	rows, err := d.db.Query(`SELECT ts_code FROM stocks WHERE COALESCE(list_date,'') = '' ORDER BY ts_code`)
	if err != nil {
		return err
	}
	var codes []string
	for rows.Next() {
		var ts string
		if err := rows.Scan(&ts); err != nil {
			rows.Close()
			return err
		}
		codes = append(codes, ts)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(codes) == 0 {
		return nil
	}
	firstBar := func(table, code string) (string, error) {
		exists, err := d.tableExists(table)
		if err != nil || !exists {
			return "", err
		}
		var v string
		err = d.db.QueryRow(fmt.Sprintf(`SELECT COALESCE(MIN(trade_date),'') FROM %s WHERE ts_code=? AND trade_date != ''`, table), code).Scan(&v)
		if err != nil {
			return "", err
		}
		return v, nil
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	for _, code := range codes {
		first := ""
		for _, table := range []string{"daily", "ths_daily", "qmt_daily_bars"} {
			v, err := firstBar(table, code)
			if err != nil {
				return err
			}
			if v != "" && (first == "" || v < first) {
				first = v
			}
		}
		if first == "" {
			continue
		}
		// 双保险：仅在 list_date 仍为空时写入，不覆盖供应商给出的真实上市日。
		if _, err := d.db.Exec(`UPDATE stocks
			SET list_date=?, list_date_source='first_bar', updated_at=?
			WHERE ts_code=? AND COALESCE(list_date,'')=''`, first, now, code); err != nil {
			return fmt.Errorf("derive list_date first_bar %s: %w", code, err)
		}
	}
	return nil
}

// UpsertStockListingsWithSources 来源感知的上市/退市元数据写入（供应商/交易所公告）。
// 规则：
//   - list_date 仅在源值非空时覆盖，并写入 list_source（空则不改来源）；
//   - delist_date 仅在源值非空时覆盖，并写入 delist_source（禁止用"很久没行情"伪造）；
//   - 空值不清已有日期。
func (d *DB) UpsertStockListingsWithSources(rows []StockListing, listSource, delistSource string) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if err := d.ensurePITSchema(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	skel, err := tx.Prepare(`INSERT OR IGNORE INTO stocks(ts_code, name) VALUES(?, ?)`)
	if err != nil {
		return 0, err
	}
	defer skel.Close()
	upd, err := tx.Prepare(`UPDATE stocks SET
			list_date = CASE WHEN ? != '' THEN ? ELSE COALESCE(list_date,'') END,
			list_date_source = CASE WHEN ? != ''
				THEN COALESCE(NULLIF(?,''), COALESCE(list_date_source,'')) ELSE COALESCE(list_date_source,'') END,
			delist_date = CASE WHEN ? != '' THEN ? ELSE COALESCE(delist_date,'') END,
			delist_date_source = CASE WHEN ? != ''
				THEN COALESCE(NULLIF(?,''), COALESCE(delist_date_source,'')) ELSE COALESCE(delist_date_source,'') END,
			name = CASE WHEN COALESCE(name,'') = '' THEN ? ELSE name END,
			updated_at = ?
		WHERE ts_code = ?`)
	if err != nil {
		return 0, err
	}
	defer upd.Close()
	now := cntime.Now().Format("2006-01-02 15:04:05")
	var n int64
	for _, r := range rows {
		if r.TsCode == "" {
			continue
		}
		ld := normalizePITDate(r.ListDate)
		dd := normalizePITDate(r.DelistDate)
		if _, err := skel.Exec(r.TsCode, r.Name); err != nil {
			return n, fmt.Errorf("store upsert listing %s: %w", r.TsCode, err)
		}
		res, err := upd.Exec(ld, ld, ld, listSource,
			dd, dd, dd, delistSource, r.Name, now, r.TsCode)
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
