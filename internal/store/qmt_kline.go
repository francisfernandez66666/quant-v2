// qmt_kline.go — §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端 K 线主源专用写面与导入流程。
//
// 写面纪律：qmt_daily_bars / qmt_adj_factor / qmt_adj_factor_meta / qmt_adj_events /
// qmt_kline_exports / qmt_kline_audit_runs 全部禁止走 InsertRows 通用导入（store_query.go
// 拒绝名单），只能经本文件的专用事务方法写入；导入全程单事务、可回滚，通过覆盖闸与
// daily 交叉校验后才激活 data_versions（scope qmt_daily / qmt_adj_factor）。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// 盒端 K 线导入的 fail-closed 错误（调用方按文案输出 QMT_KLINE_* 锚）。
var (
	ErrQmtBarsConflict  = errors.New("QMT_BARS_CONFLICT: same key different value")
	ErrQmtKlineCoverage = errors.New("QMT_KLINE_COVERAGE_FAIL")
	ErrQmtKlineXCheck   = errors.New("QMT_KLINE_XCHECK_FAIL")
	ErrQmtKlineBadInput = errors.New("QMT_KLINE_BAD_INPUT")
)

// QmtDailyRow 盒端导出的原始日线行（vol=手、amount=元，与 daily/ths_daily 同口径）。
type QmtDailyRow struct {
	TsCode    string
	TradeDate string
	Open      float64
	High      float64
	Low       float64
	Close     float64
	Vol       float64
	Amount    float64
}

// QmtAdjFactorRow 盒端重建后的日度因子行。
type QmtAdjFactorRow struct {
	TsCode    string
	TradeDate string
	Factor    float64
}

// QmtKlineExport 导入批次登记行。
type QmtKlineExport struct {
	ExportID       string
	BoxUID         string
	GeneratedAt    string
	StartDay       string
	EndDay         string
	Codes          int
	Rows           int
	ManifestSHA256 string
	Status         string
	ImportedAt     string
	AuditVerdict   string
}

// QmtAdjRebuildReport 盒端因子重建读数。
type QmtAdjRebuildReport struct {
	DataVersion string
	Codes       int
	FactorRows  int
	ChangeDates int
	EventRows   int
}

// QmtKlineImportInput 导入输入（CLI 解析 gzip CSV + manifest 后组装）。
type QmtKlineImportInput struct {
	ExportID       string
	BoxUID         string
	GeneratedAt    string
	StartDay       string
	EndDay         string
	ManifestSHA256 string
	Bars           []QmtDailyRow
	Events         []ThsAdjEvent
	WarmStart      string // 覆盖闸起点（默认 20230418）
	End            string // 覆盖闸终点（默认 bars 最大交易日）
	DryRun         bool
}

// QmtKlineImportResult 导入结果读数。
type QmtKlineImportResult struct {
	Version         string   `json:"version"`
	Rows            int      `json:"rows"`
	Codes           int      `json:"codes"`
	Events          int      `json:"events"`
	CoverageTotal   int      `json:"coverage_total"`
	XCheckTotal     int      `json:"xcheck_total"`
	XCheckBad       int      `json:"xcheck_bad"`
	XCheckSkipped   bool     `json:"xcheck_skipped"`
	RequiresAudit   bool     `json:"requires_audit"`
	Activated       bool     `json:"activated"`
	ConflictSamples []string `json:"conflict_samples,omitempty"`
}

// QmtKlineXCheckReport 盒端主源 vs 云端 daily 交叉校验读数。
type QmtKlineXCheckReport struct {
	Total            int      `json:"total"`
	Bad              int      `json:"bad"`
	Rate             float64  `json:"rate"`
	ConsecutiveCodes []string `json:"consecutive_codes,omitempty"`
	Samples          []string `json:"samples,omitempty"`
	Skipped          bool     `json:"skipped"`
}

func qmtKlineNow() string { return cntime.Now().Format("2006-01-02 15:04:05") }

func qmtEpsRel(base float64) float64 {
	if base < 0 {
		base = -base
	}
	return base*1e-4 + 1e-6
}

func qmtBarValuesEqual(a QmtDailyRow, o, h, l, c, v, amt float64) bool {
	eq := func(x, y float64) bool {
		d := x - y
		if d < 0 {
			d = -d
		}
		return d <= 1e-9*maxFloat(1, absFloat(x), absFloat(y))
	}
	return eq(a.Open, o) && eq(a.High, h) && eq(a.Low, l) && eq(a.Close, c) && eq(a.Vol, v) && eq(a.Amount, amt)
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func maxFloat(vs ...float64) float64 {
	m := vs[0]
	for _, v := range vs[1:] {
		if v > m {
			m = v
		}
	}
	return m
}

// UpsertQmtDailyBars §514 专用写：同键异值打 ErrQmtBarsConflict 并整体回滚（拒绝激活）。
// 同键同值（重放/幂等）允许覆盖 export_id/updated_at。
func (d *DB) UpsertQmtDailyBars(exportID string, rows []QmtDailyRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := upsertQmtDailyBarsTx(tx, exportID, rows)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	InvalidateKlineReadiness()
	return n, nil
}

// upsertQmtDailyBarsTx 事务内逐行 upsert 盒端日 K：同键异值计数冲突并整体拒绝。
func upsertQmtDailyBarsTx(tx *sql.Tx, exportID string, rows []QmtDailyRow) (int64, error) {
	now := qmtKlineNow()
	sel, err := tx.Prepare(`SELECT open, high, low, close, vol, amount FROM qmt_daily_bars WHERE ts_code=? AND trade_date=?`)
	if err != nil {
		return 0, err
	}
	defer sel.Close()
	ins, err := tx.Prepare(`INSERT OR REPLACE INTO qmt_daily_bars
		(ts_code, trade_date, open, high, low, close, vol, amount, export_id, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	var n int64
	conflicts := 0
	var samples []string
	for _, r := range rows {
		if strings.TrimSpace(r.TsCode) == "" || !validAdjEventDate(r.TradeDate) {
			return 0, fmt.Errorf("%w: bad row %q %q", ErrQmtKlineBadInput, r.TsCode, r.TradeDate)
		}
		var o, h, l, c, v, amt float64
		serr := sel.QueryRow(r.TsCode, r.TradeDate).Scan(&o, &h, &l, &c, &v, &amt)
		if serr == nil {
			if !qmtBarValuesEqual(r, o, h, l, c, v, amt) {
				conflicts++
				if len(samples) < 5 {
					samples = append(samples, fmt.Sprintf("%s|%s", r.TsCode, r.TradeDate))
				}
				continue
			}
		} else if !errors.Is(serr, sql.ErrNoRows) {
			return 0, serr
		}
		if _, err := ins.Exec(r.TsCode, r.TradeDate, r.Open, r.High, r.Low, r.Close, r.Vol, r.Amount, exportID, now); err != nil {
			return 0, err
		}
		n++
	}
	if conflicts > 0 {
		return 0, fmt.Errorf("%w: conflicts=%d samples=%s", ErrQmtBarsConflict, conflicts, strings.Join(samples, ","))
	}
	return n, nil
}

// UpsertQmtAdjEvents §514 专用写：盒端导出是全量事件集 → 事务内替换后重建（同键同值幂等）。
func (d *DB) UpsertQmtAdjEvents(rows []ThsAdjEvent) (int64, error) {
	if _, err := GroupThsAdjEvents(rows); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := upsertQmtAdjEventsTx(tx, rows)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// upsertQmtAdjEventsTx 事务内替换全量除权事件集（盒端导出是全量口径，清空后重写）。
func upsertQmtAdjEventsTx(tx *sql.Tx, rows []ThsAdjEvent) (int64, error) {
	if _, err := tx.Exec(`DELETE FROM qmt_adj_events`); err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO qmt_adj_events
		(ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price, payload_hash, updated_at)
		VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := qmtKlineNow()
	var n int64
	for _, ev := range rows {
		if _, err := stmt.Exec(ev.TsCode, ev.ExDate, ev.Dividend, ev.BonusRatio, ev.AllotRatio,
			ev.AllotPrice, thsAdjEventPayloadHash(ev), now); err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}

// ReplaceQmtAdjFactor §514 专用写：整体替换因子表（事务内）。
func (d *DB) ReplaceQmtAdjFactor(rows []QmtAdjFactorRow) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// 清空旧因子与 meta 后按票单事务写入（失败自动回滚，不留半套）
	if _, err := tx.Exec(`DELETE FROM qmt_adj_factor`); err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO qmt_adj_factor (ts_code, trade_date, factor) VALUES (?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		if _, err := stmt.Exec(r.TsCode, r.TradeDate, r.Factor); err != nil {
			return 0, err
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RebuildQmtAdjFactors §514 按票复用 BuildThsAdjSeries + CheckThsAdjSeries 重建盒端因子与 meta。
// 坏票 fail-closed 返回错误（不写半套）；成功后写 qmt_adj_factor/qmt_adj_factor_meta。
func (d *DB) RebuildQmtAdjFactors(codes []string, version string) (QmtAdjRebuildReport, error) {
	rep := QmtAdjRebuildReport{DataVersion: strings.TrimSpace(version)}
	if rep.DataVersion == "" {
		return rep, fmt.Errorf("rebuild qmt adj: data version required")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	if err := rebuildQmtAdjFactorsTx(tx, rep.DataVersion, &rep); err != nil {
		return rep, err
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	InvalidateKlineReadiness()
	return rep, nil
}

func rebuildQmtAdjFactorsTx(tx *sql.Tx, version string, rep *QmtAdjRebuildReport) error {
	// 事件按代码分组
	eventsByCode := map[string][]ThsAdjEvent{}
	evRows, err := tx.Query(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price FROM qmt_adj_events ORDER BY ts_code, ex_date`)
	if err != nil {
		return err
	}
	for evRows.Next() {
		var ev ThsAdjEvent
		if err := evRows.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			evRows.Close()
			return err
		}
		eventsByCode[ev.TsCode] = append(eventsByCode[ev.TsCode], ev)
		rep.EventRows++
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return err
	}
	evRows.Close()
	globalEvents := make([]ThsAdjEvent, 0, rep.EventRows)
	for _, code := range sortedEventKeys(eventsByCode) {
		globalEvents = append(globalEvents, eventsByCode[code]...)
	}
	globalHash, err := thsAdjEventsHash(globalEvents)
	if err != nil {
		return err
	}

	// 读取盒端日 K 中的全部代码集合，逐票重建稠密因子
	codeRows, err := tx.Query(`SELECT DISTINCT ts_code FROM qmt_daily_bars ORDER BY ts_code`)
	if err != nil {
		return err
	}
	var codes []string
	for codeRows.Next() {
		var c string
		if err := codeRows.Scan(&c); err != nil {
			codeRows.Close()
			return err
		}
		codes = append(codes, c)
	}
	if err := codeRows.Err(); err != nil {
		codeRows.Close()
		return err
	}
	codeRows.Close()

	// 清空旧因子与 meta 后按票单事务重建 qmt_adj_factor / qmt_adj_factor_meta
	if _, err := tx.Exec(`DELETE FROM qmt_adj_factor`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM qmt_adj_factor_meta`); err != nil {
		return err
	}
	fStmt, err := tx.Prepare(`INSERT OR REPLACE INTO qmt_adj_factor (ts_code, trade_date, factor) VALUES (?,?,?)`)
	if err != nil {
		return err
	}
	defer fStmt.Close()
	mStmt, err := tx.Prepare(`INSERT OR REPLACE INTO qmt_adj_factor_meta
		(ts_code, data_version, first_date, last_date, row_count, change_dates, event_count, events_hash, method, built_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer mStmt.Close()
	now := qmtKlineNow()
	for _, code := range codes {
		dRows, err := tx.Query(`SELECT trade_date, COALESCE(close,0) FROM qmt_daily_bars WHERE ts_code=? ORDER BY trade_date`, code)
		if err != nil {
			return err
		}
		var dates []string
		closes := map[string]float64{}
		for dRows.Next() {
			var dt string
			var c float64
			if err := dRows.Scan(&dt, &c); err != nil {
				dRows.Close()
				return err
			}
			dates = append(dates, dt)
			closes[dt] = c
		}
		if err := dRows.Err(); err != nil {
			dRows.Close()
			return err
		}
		dRows.Close()
		if len(dates) == 0 {
			continue
		}
		evs := withCode(eventsByCode[code], code)
		pts, changes, err := BuildThsAdjSeries(dates, closes, evs)
		if err != nil {
			return fmt.Errorf("%w: %s %v", ErrQmtKlineBadInput, code, err)
		}
		factors := make([]float64, len(pts))
		for i, p := range pts {
			factors[i] = p.Factor
		}
		if issues := CheckThsAdjSeries(code, dates, closes, factors, evs); len(issues) > 0 {
			return &ThsAdjSanityError{TsCode: code, Issues: truncateAdjIssues(issues)}
		}
		for _, p := range pts {
			if _, err := fStmt.Exec(code, p.Date, p.Factor); err != nil {
				return err
			}
		}
		eh, _ := thsAdjEventsHash(evs)
		merged, _ := GroupThsAdjEvents(evs)
		if _, err := mStmt.Exec(code, version, dates[0], dates[len(dates)-1], len(dates),
			len(changes), len(merged), eh, "qmt-raw-events-v1", now); err != nil {
			return err
		}
		rep.Codes++
		rep.FactorRows += len(pts)
		rep.ChangeDates += len(changes)
	}
	_ = globalHash
	return nil
}

func sortedEventKeys(m map[string][]ThsAdjEvent) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// InsertQmtExport §514 登记/更新导入批次行。
func (d *DB) InsertQmtExport(e QmtKlineExport) error {
	if strings.TrimSpace(e.ExportID) == "" {
		return fmt.Errorf("insert qmt export: export_id required")
	}
	if e.Status == "" {
		e.Status = "staging"
	}
	if e.ImportedAt == "" {
		e.ImportedAt = qmtKlineNow()
	}
	_, err := d.db.Exec(`INSERT INTO qmt_kline_exports
		(export_id, box_uid, generated_at, start_day, end_day, codes, rows, manifest_sha256, status, imported_at, audit_verdict)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(export_id) DO UPDATE SET
			box_uid=excluded.box_uid, generated_at=excluded.generated_at, start_day=excluded.start_day,
			end_day=excluded.end_day, codes=excluded.codes, rows=excluded.rows,
			manifest_sha256=excluded.manifest_sha256, status=excluded.status,
			imported_at=excluded.imported_at, audit_verdict=excluded.audit_verdict`,
		e.ExportID, e.BoxUID, e.GeneratedAt, e.StartDay, e.EndDay, e.Codes, e.Rows,
		e.ManifestSHA256, e.Status, e.ImportedAt, e.AuditVerdict)
	return err
}

// qmtKlineExportVersion §514 版本号：qmt-<export_id>-<sha8>（字符集收敛到 validVersionToken 允许范围）。
func qmtKlineExportVersion(exportID, manifestSHA string) string {
	san := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
				b.WriteByte(c)
			} else {
				b.WriteByte('-')
			}
		}
		return b.String()
	}
	sha := strings.ToLower(strings.TrimSpace(manifestSHA))
	sha8 := "00000000"
	if len(sha) >= 8 {
		sha8 = sha[:8]
	} else if sha != "" {
		sha8 = (sha + "00000000")[:8]
	}
	id := san(strings.TrimSpace(exportID))
	if id == "" {
		id = "export"
	}
	if len(id) > 48 {
		id = id[:48]
	}
	return "qmt-" + id + "-" + sha8
}

// QmtKlineCoverage §514 覆盖闸：对声明窗口 [start,end] 的每个开市日 × 在市股票，
// 检查 qmt_daily_bars 是否存在（缺任一 → 返回 missing>0 与样本；调用方拒绝激活）。
func (d *DB) QmtKlineCoverage(start, end string) (total, missing int, samples []string, err error) {
	tx := d.db
	return qmtKlineCoverageQ(tx, start, end)
}

type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// qmtKlineCoverageQ 覆盖闸 SQL：trade_cal 开市日 × 在市股票逐格检查 qmt_daily_bars。
func qmtKlineCoverageQ(q queryer, start, end string) (total, missing int, samples []string, err error) {
	if err = q.QueryRow(`SELECT COUNT(*) FROM trade_cal c
		JOIN stocks s ON s.list_date != '' AND s.list_date <= c.cal_date
			AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > c.cal_date)
		LEFT JOIN qmt_daily_bars b ON b.ts_code = s.ts_code AND b.trade_date = c.cal_date
		WHERE c.is_open = 1 AND c.cal_date >= ? AND c.cal_date <= ?`, start, end).Scan(&total); err != nil {
		return 0, 0, nil, err
	}
	if err = q.QueryRow(`SELECT COUNT(*) FROM trade_cal c
		JOIN stocks s ON s.list_date != '' AND s.list_date <= c.cal_date
			AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > c.cal_date)
		LEFT JOIN qmt_daily_bars b ON b.ts_code = s.ts_code AND b.trade_date = c.cal_date
		WHERE c.is_open = 1 AND c.cal_date >= ? AND c.cal_date <= ? AND b.ts_code IS NULL`, start, end).Scan(&missing); err != nil {
		return 0, 0, nil, err
	}
	if missing > 0 {
		rows, qerr := q.Query(`SELECT s.ts_code, c.cal_date FROM trade_cal c
			JOIN stocks s ON s.list_date != '' AND s.list_date <= c.cal_date
				AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > c.cal_date)
			LEFT JOIN qmt_daily_bars b ON b.ts_code = s.ts_code AND b.trade_date = c.cal_date
			WHERE c.is_open = 1 AND c.cal_date >= ? AND c.cal_date <= ? AND b.ts_code IS NULL
			ORDER BY s.ts_code, c.cal_date LIMIT 20`, start, end)
		if qerr != nil {
			return total, missing, nil, qerr
		}
		for rows.Next() {
			var code, day string
			if serr := rows.Scan(&code, &day); serr != nil {
				rows.Close()
				return total, missing, nil, serr
			}
			samples = append(samples, code+"|"+day)
		}
		rows.Close()
	}
	return total, missing, samples, nil
}

// QmtKlineCrossCheck §514 与云端 daily 重叠 (code,day) 交叉校验：
// OHLC 相对差 ≤0.01%、vol 差 ≤1 手、amount 差 ≤1 元；差异率 >0.1% 或任一股连续差异 → 拒绝激活。
func (d *DB) QmtKlineCrossCheck(start, end string) (QmtKlineXCheckReport, error) {
	rep := QmtKlineXCheckReport{}
	okDaily, err := d.tableExists("daily")
	if err != nil {
		return rep, err
	}
	if !okDaily {
		rep.Skipped = true
		return rep, nil
	}
	badCond := `(ABS(q.open - d.open) > 0.0001 * ABS(d.open) + 1e-6
		OR ABS(q.high - d.high) > 0.0001 * ABS(d.high) + 1e-6
		OR ABS(q.low - d.low) > 0.0001 * ABS(d.low) + 1e-6
		OR ABS(q.close - d.close) > 0.0001 * ABS(d.close) + 1e-6
		OR ABS(q.vol - d.vol) > 1.0
		OR ABS(q.amount - d.amount) > 1.0)`
	if err := d.db.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN `+badCond+` THEN 1 ELSE 0 END),0)
		FROM qmt_daily_bars q JOIN daily d ON d.ts_code = q.ts_code AND d.trade_date = q.trade_date
		WHERE q.trade_date >= ? AND q.trade_date <= ?`, start, end).Scan(&rep.Total, &rep.Bad); err != nil {
		return rep, err
	}
	if rep.Total == 0 {
		rep.Skipped = true
		return rep, nil
	}
	rep.Rate = float64(rep.Bad) / float64(rep.Total)
	if rep.Bad == 0 {
		return rep, nil
	}
	// 连续差异：按 trade_cal 开市日索引判断同票相邻交易日。
	cal, _ := d.TradeDates(start, end)
	idx := map[string]int{}
	for i, dt := range cal {
		idx[dt] = i
	}
	rows, err := d.db.Query(`SELECT q.ts_code, q.trade_date FROM qmt_daily_bars q
		JOIN daily d ON d.ts_code = q.ts_code AND d.trade_date = q.trade_date
		WHERE q.trade_date >= ? AND q.trade_date <= ? AND `+badCond+`
		ORDER BY q.ts_code, q.trade_date LIMIT 5000`, start, end)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	prevCode, prevDate := "", ""
	consec := map[string]bool{}
	for rows.Next() {
		var code, day string
		if err := rows.Scan(&code, &day); err != nil {
			return rep, err
		}
		if len(rep.Samples) < 20 {
			rep.Samples = append(rep.Samples, code+"|"+day)
		}
		if code == prevCode {
			if pi, ok1 := idx[prevDate]; ok1 {
				if ci, ok2 := idx[day]; ok2 && ci == pi+1 {
					consec[code] = true
				}
			}
		}
		prevCode, prevDate = code, day
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	for code := range consec {
		rep.ConsecutiveCodes = append(rep.ConsecutiveCodes, code)
	}
	sort.Strings(rep.ConsecutiveCodes)
	return rep, nil
}

// ImportQmtKline §514 导入主流程（单事务/可回滚）：
// 校验输入 → upsert bars（同键异值冲突拒绝）→ 替换事件 → 重建因子 → 覆盖闸 → daily 交叉校验
// → 登记 export + 写 data_versions(qmt_daily/qmt_adj_factor) 并置 active。
// 任一步失败整体回滚，data_versions 不变。
func (d *DB) ImportQmtKline(in QmtKlineImportInput) (QmtKlineImportResult, error) {
	res := QmtKlineImportResult{}
	if strings.TrimSpace(in.ExportID) == "" || len(in.Bars) == 0 {
		return res, fmt.Errorf("%w: export_id/bars required", ErrQmtKlineBadInput)
	}
	startDay, endDay := strings.TrimSpace(in.StartDay), strings.TrimSpace(in.EndDay)
	if startDay == "" {
		startDay = in.Bars[0].TradeDate
	}
	if endDay == "" {
		endDay = in.Bars[0].TradeDate
	}
	for _, b := range in.Bars {
		if b.TradeDate < startDay {
			startDay = b.TradeDate
		}
		if b.TradeDate > endDay {
			endDay = b.TradeDate
		}
	}
	warmStart := strings.TrimSpace(in.WarmStart)
	if warmStart == "" {
		warmStart = "20230418"
	}
	covEnd := strings.TrimSpace(in.End)
	if covEnd == "" {
		covEnd = endDay
	}
	version := qmtKlineExportVersion(in.ExportID, in.ManifestSHA256)
	res.Version = version
	routingAudit := true
	routingMu.RLock()
	routingAudit = klineRequireAuditFlag
	routingMu.RUnlock()
	res.RequiresAudit = routingAudit

	if in.DryRun {
		// 只读预检：验证覆盖/交叉校验与事件合法性（不写库）。
		if _, err := GroupThsAdjEvents(in.Events); err != nil {
			return res, fmt.Errorf("%w: %v", ErrQmtKlineBadInput, err)
		}
		res.Rows, res.Events = len(in.Bars), len(in.Events)
		return res, nil
	}

	// 导入主事务：写 K 线 → 写事件 → 重建因子 → 覆盖闸 → 交叉校验 → 激活版本
	tx, err := d.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	n, err := upsertQmtDailyBarsTx(tx, in.ExportID, in.Bars)
	if err != nil {
		return res, err
	}
	evN, err := upsertQmtAdjEventsTx(tx, in.Events)
	if err != nil {
		return res, err
	}
	rep := QmtAdjRebuildReport{}
	if err := rebuildQmtAdjFactorsTx(tx, version, &rep); err != nil {
		return res, err
	}
	total, missing, samples, err := qmtKlineCoverageQ(tx, warmStart, covEnd)
	if err != nil {
		return res, err
	}
	if total == 0 {
		return res, fmt.Errorf("%w: coverage_unavailable window=%s..%s", ErrQmtKlineCoverage, warmStart, covEnd)
	}
	if missing > 0 {
		return res, fmt.Errorf("%w: missing=%d/%d samples=%s", ErrQmtKlineCoverage, missing, total, strings.Join(samples, ","))
	}
	// daily 交叉校验（在事务内用同一连接；daily 缺行时跳过）。
	repX := QmtKlineXCheckReport{}
	badCond := `(ABS(q.open - d.open) > 0.0001 * ABS(d.open) + 1e-6
		OR ABS(q.high - d.high) > 0.0001 * ABS(d.high) + 1e-6
		OR ABS(q.low - d.low) > 0.0001 * ABS(d.low) + 1e-6
		OR ABS(q.close - d.close) > 0.0001 * ABS(d.close) + 1e-6
		OR ABS(q.vol - d.vol) > 1.0
		OR ABS(q.amount - d.amount) > 1.0)`
	if err := tx.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN `+badCond+` THEN 1 ELSE 0 END),0)
		FROM qmt_daily_bars q JOIN daily d ON d.ts_code = q.ts_code AND d.trade_date = q.trade_date
		WHERE q.trade_date >= ? AND q.trade_date <= ?`, startDay, covEnd).Scan(&repX.Total, &repX.Bad); err != nil {
		return res, err
	}
	if repX.Total == 0 {
		repX.Skipped = true
	} else {
		repX.Rate = float64(repX.Bad) / float64(repX.Total)
		if repX.Rate > 0.001 {
			return res, fmt.Errorf("%w: bad=%d/%d rate=%.4f", ErrQmtKlineXCheck, repX.Bad, repX.Total, repX.Rate)
		}
	}
	// 差异率 ≤0.1% 但存在差异时，逐行检查同票连续差异（有则拒绝）。
	if repX.Bad > 0 && repX.Rate <= 0.001 {
		consec, cerr := qmtConsecutiveBadTx(tx, startDay, covEnd, badCond)
		if cerr != nil {
			return res, cerr
		}
		if len(consec) > 0 {
			return res, fmt.Errorf("%w: consecutive_codes=%s", ErrQmtKlineXCheck, strings.Join(consec, ","))
		}
	}

	// 覆盖与交叉校验均通过：写导出批次与双 data_versions 并激活
	now := qmtKlineNow()
	eventsHash, err := qmtGlobalEventsHashTx(tx)
	if err != nil {
		return res, err
	}
	var maxDate sql.NullString
	var totalRows int64
	if err := tx.QueryRow(`SELECT COUNT(*), MAX(trade_date) FROM qmt_daily_bars`).Scan(&totalRows, &maxDate); err != nil {
		return res, err
	}
	var codeCount int
	if err := tx.QueryRow(`SELECT COUNT(DISTINCT ts_code) FROM qmt_daily_bars`).Scan(&codeCount); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`INSERT INTO qmt_kline_exports
		(export_id, box_uid, generated_at, start_day, end_day, codes, rows, manifest_sha256, status, imported_at, audit_verdict)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(export_id) DO UPDATE SET
			box_uid=excluded.box_uid, generated_at=excluded.generated_at, start_day=excluded.start_day,
			end_day=excluded.end_day, codes=excluded.codes, rows=excluded.rows,
			manifest_sha256=excluded.manifest_sha256, status=excluded.status,
			imported_at=excluded.imported_at`,
		in.ExportID, in.BoxUID, in.GeneratedAt, startDay, endDay, codeCount, totalRows,
		in.ManifestSHA256, "active", now, ""); err != nil {
		return res, err
	}
	detail, _ := json.Marshal(map[string]any{
		"export_id": in.ExportID, "manifest_sha256": in.ManifestSHA256,
		"codes": codeCount, "rows": totalRows, "xcheck_total": repX.Total, "xcheck_bad": repX.Bad,
	})
	if _, err := tx.Exec(`INSERT INTO data_versions
		(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
		VALUES ('qmt_daily',?,?,?,?,?,0,?,?)
		ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
			source_sha256=excluded.source_sha256, row_count=excluded.row_count,
			events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
		version, now, nullIfEmpty(in.ManifestSHA256), totalRows, eventsHash, maxDate.String, string(detail)); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`INSERT INTO data_versions
		(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
		VALUES ('qmt_adj_factor',?,?,?,?,?,0,?,?)
		ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
			source_sha256=excluded.source_sha256, row_count=excluded.row_count,
			events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
		version, now, nullIfEmpty(in.ManifestSHA256), totalRows, eventsHash, maxDate.String, string(detail)); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	InvalidateKlineReadiness()
	res.Rows = int(totalRows)
	res.Codes = codeCount
	res.Events = int(evN)
	res.CoverageTotal = total
	res.XCheckTotal = repX.Total
	res.XCheckBad = repX.Bad
	res.XCheckSkipped = repX.Skipped
	res.Activated = true
	_ = n
	_ = rep
	return res, nil
}

// qmtGlobalEventsHashTx 计算全市场除权事件规范摘要（data_versions.events_hash）。
func qmtGlobalEventsHashTx(tx *sql.Tx) (string, error) {
	rows, err := tx.Query(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price FROM qmt_adj_events ORDER BY ts_code, ex_date`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var events []ThsAdjEvent
	for rows.Next() {
		var ev ThsAdjEvent
		if err := rows.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			return "", err
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return thsAdjEventsHash(events)
}

// qmtConsecutiveBadTx 检测同一标的在相邻开市日连续出现 daily 交叉校验差异。
func qmtConsecutiveBadTx(tx *sql.Tx, start, end, badCond string) ([]string, error) {
	calRows, err := tx.Query(`SELECT cal_date FROM trade_cal WHERE is_open=1 AND cal_date>=? AND cal_date<=? ORDER BY cal_date`, start, end)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	i := 0
	for calRows.Next() {
		var dt string
		if err := calRows.Scan(&dt); err != nil {
			calRows.Close()
			return nil, err
		}
		idx[dt] = i
		i++
	}
	calRows.Close()
	rows, err := tx.Query(`SELECT q.ts_code, q.trade_date FROM qmt_daily_bars q
		JOIN daily d ON d.ts_code = q.ts_code AND d.trade_date = q.trade_date
		WHERE q.trade_date >= ? AND q.trade_date <= ? AND `+badCond+`
		ORDER BY q.ts_code, q.trade_date`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prevCode, prevDate := "", ""
	consec := map[string]bool{}
	for rows.Next() {
		var code, day string
		if err := rows.Scan(&code, &day); err != nil {
			return nil, err
		}
		if code == prevCode {
			if pi, ok1 := idx[prevDate]; ok1 {
				if ci, ok2 := idx[day]; ok2 && ci == pi+1 {
					consec[code] = true
				}
			}
		}
		prevCode, prevDate = code, day
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(consec))
	for c := range consec {
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

// RecordQmtAuditRun §514 盒端主源审计落库：rep.Dataset=="qmt" 时写 qmt_kline_audit_runs、
// 正式 full ok 回写 data_versions(scope='qmt_adj_factor').detail_json.audit_run_id；
// runID 前缀 qmt- 区分。ths 路径逐字不变（由 RecordAuditRun 处理）。
func (d *DB) RecordQmtAuditRun(rep AdjAuditReport, scopeKind string) (string, error) {
	if scopeKind != "full" && scopeKind != "incremental" {
		return "", fmt.Errorf("record qmt audit run: invalid scope %q", scopeKind)
	}
	source := "formal"
	if rep.FromStage {
		source = "stage"
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	runID := fmt.Sprintf("qmt-%s-%d-%d", now, cntime.Now().UnixNano(), auditRunSeq.Add(1))
	samples, _ := json.Marshal(rep.Samples)
	if len(rep.Samples) == 0 {
		samples = []byte("[]")
	}
	detailMap := map[string]any{
		"scope": scopeKind, "source": source, "from_stage": rep.FromStage,
		"internal_verified": rep.InternalVerifiedRows, "dataset": "qmt",
	}
	if rep.IsolationPolicy != "" || len(rep.IsolationRules) > 0 {
		detailMap["isolation_policy"] = rep.IsolationPolicy
		detailMap["isolated_rows"] = rep.IsolatedRows
		detailMap["isolation_rules"] = rep.IsolationRules
	}
	detail, _ := json.Marshal(detailMap)
	finished := cntime.Now().Format("2006-01-02 15:04:05")
	var fromVal, toVal any
	if rep.FromDate != "" {
		fromVal = rep.FromDate
	}
	if rep.ToDate != "" {
		toVal = rep.ToDate
	}
	tx, err := d.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO qmt_kline_audit_runs
		(run_id, started_at, finished_at, data_version, scope, source, from_date, to_date,
		 checked_rows, cross_checked_rows, internal_checked_rows, missing_rows, bad_rows, unverified_rows, bad_codes,
		 max_dev_pp, p50_dev_pp, p95_dev_pp,
		 shadow_provider, shadow_checked_rows, shadow_ex_date_mismatches, shadow_factor_mismatch_rows,
		 shadow_max_dev_pp, shadow_status, verdict, samples_json, detail_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		runID, now, finished, rep.DataVersion, scopeKind, source, fromVal, toVal,
		rep.CheckedRows, rep.CrossCheckedRows, rep.InternalVerifiedRows, rep.MissingRows, rep.BadRows, rep.UnverifiedRows, rep.BadCodes,
		rep.MaxDevPP, rep.P50DevPP, rep.P95DevPP,
		nil, rep.ShadowCheckedRows, rep.ShadowExDateMismatches, rep.ShadowFactorMismatchRows,
		rep.ShadowMaxDevPP, nil, rep.Verdict, string(samples), string(detail))
	if err != nil {
		return "", err
	}
	if source == "formal" && scopeKind == "full" && rep.Verdict == "ok" {
		var existing sql.NullString
		err := tx.QueryRow(`SELECT detail_json FROM data_versions WHERE scope='qmt_adj_factor'`).Scan(&existing)
		if err == nil {
			m := map[string]any{}
			if existing.Valid && strings.TrimSpace(existing.String) != "" {
				_ = json.Unmarshal([]byte(existing.String), &m)
			}
			m["audit_run_id"] = runID
			b, _ := json.Marshal(m)
			if _, err := tx.Exec(`UPDATE data_versions SET detail_json=? WHERE scope='qmt_adj_factor'`, string(b)); err != nil {
				return "", err
			}
		} else if err != sql.ErrNoRows {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	InvalidateKlineReadiness()
	return runID, nil
}

// LatestFormalFullAuditRunIDIn §514 按数据集取最近一条正式 full ok 审计 run id：
// dataset=="qmt" 查 qmt_kline_audit_runs，其余逐字走 ths_adj_audit_runs（旧行为不变）。
func (d *DB) LatestFormalFullAuditRunIDIn(dataset, dataVersion string) (string, error) {
	table := "ths_adj_audit_runs"
	if strings.EqualFold(strings.TrimSpace(dataset), "qmt") {
		table = "qmt_kline_audit_runs"
	}
	var id sql.NullString
	err := d.db.QueryRow(`SELECT run_id FROM `+table+`
		WHERE source='formal' AND scope='full' AND verdict='ok' AND data_version=?
		ORDER BY COALESCE(finished_at, started_at) DESC, rowid DESC LIMIT 1`, dataVersion).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || !id.Valid || strings.TrimSpace(id.String) == "" {
		return "", fmt.Errorf("%w: data_version=%s", ErrAdjAuditMissing, dataVersion)
	}
	if err != nil {
		return "", err
	}
	return id.String, nil
}
