// ths_adj_rebuild.go — 同花顺复权因子全量/局部重建与 stage 原子切换（§ADJ-HITHINK §5.1.4）。
//
// 全量模式（FromStage=true）只写四张 *_stage 表（ths_daily_stage 由 hithink-sync 全量回填先行写好），
// 不触碰正式表；局部历史重算（FromStage=false, Codes!=nil）读正式 ths_daily，在单事务内替换指定标的
// 的正式因子行与 meta。两种模式均不依赖旧 adj_factor 表。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ThsAdjEventRecord 标准化事件表的完整落库行（含原始行计数/哈希/摘要）。
type ThsAdjEventRecord struct {
	ThsAdjEvent
	RawRows     int
	PayloadHash string
	PayloadJSON string
}

// ThsAdjRebuildOpts 重建参数。
type ThsAdjRebuildOpts struct {
	DataVersion string
	DumpSHA256  string
	BatchSize   int
	Codes       []string
	FromStage   bool
	DryRun      bool
	// DataDir 可选：manifest 归档目录（仅 CLI 使用，本层不写文件）。
	DataDir string
}

// ThsAdjRebuildReport 重建报告。
type ThsAdjRebuildReport struct {
	DataVersion      string  `json:"data_version"`
	DailyRows        int     `json:"daily_rows"`
	FactorRows       int     `json:"factor_rows"`
	EventRows        int     `json:"event_rows"`
	Codes            int     `json:"codes"`
	ChangeDates      int     `json:"change_dates"`
	MissingPrevClose int     `json:"missing_prev_close"`
	BadEvents        int     `json:"bad_events"`
	DurationSeconds  float64 `json:"duration_seconds"`
}

const stageDailyDDL = `CREATE TABLE IF NOT EXISTS ths_daily_stage (
	ts_code TEXT NOT NULL, trade_date TEXT NOT NULL,
	open REAL DEFAULT 0, high REAL DEFAULT 0, low REAL DEFAULT 0, close REAL DEFAULT 0,
	vol REAL DEFAULT 0, amount REAL DEFAULT 0,
	PRIMARY KEY (ts_code, trade_date)
)`

const stageEventsDDL = `CREATE TABLE IF NOT EXISTS ths_adj_events_stage (
	ts_code TEXT NOT NULL, ex_date TEXT NOT NULL,
	dividend REAL NOT NULL DEFAULT 0, bonus_ratio REAL NOT NULL DEFAULT 0,
	allot_ratio REAL NOT NULL DEFAULT 0, allot_price REAL NOT NULL DEFAULT 0,
	raw_rows INTEGER NOT NULL DEFAULT 1, payload_hash TEXT NOT NULL, payload_json TEXT,
	updated_at TEXT NOT NULL, PRIMARY KEY (ts_code, ex_date)
)`

const stageFactorDDL = `CREATE TABLE IF NOT EXISTS ths_adj_factor_stage (
	ts_code TEXT NOT NULL, trade_date TEXT NOT NULL, factor REAL NOT NULL,
	PRIMARY KEY (ts_code, trade_date)
)`

const stageMetaDDL = `CREATE TABLE IF NOT EXISTS ths_adj_factor_meta_stage (
	ts_code TEXT PRIMARY KEY, data_version TEXT NOT NULL,
	first_date TEXT NOT NULL, last_date TEXT NOT NULL, row_count INTEGER NOT NULL,
	change_dates INTEGER NOT NULL, event_count INTEGER NOT NULL, events_hash TEXT NOT NULL,
	method TEXT NOT NULL, built_at TEXT NOT NULL
)`

// ResetThsDailyStage 重建 ths_daily_stage（DROP+CREATE，全量回填开始时调用）。
func (d *DB) ResetThsDailyStage() error {
	if _, err := d.db.Exec(`DROP TABLE IF EXISTS ths_daily_stage`); err != nil {
		return err
	}
	_, err := d.db.Exec(stageDailyDDL)
	return err
}

// ResetThsAdjEventsStage 重建 ths_adj_events_stage（DROP+CREATE）。
func (d *DB) ResetThsAdjEventsStage() error {
	if _, err := d.db.Exec(`DROP TABLE IF EXISTS ths_adj_events_stage`); err != nil {
		return err
	}
	_, err := d.db.Exec(stageEventsDDL)
	return err
}

// ReplaceThsDailyStageRows 向 ths_daily_stage 批量幂等写入（全量回填用）。
func (d *DB) ReplaceThsDailyStageRows(rows []ThsDailyRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if _, err := d.db.Exec(stageDailyDDL); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_daily_stage
		(ts_code, trade_date, open, high, low, close, vol, amount) VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int64
	for _, r := range rows {
		res, err := stmt.Exec(r.TsCode, r.TradeDate, r.Open, r.High, r.Low, r.Close, r.Vol, r.Amount)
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

// ReplaceThsAdjEvents 把标准化事件写入指定事件表（正式或 stage；仅重建/增量 API 可写）。
func (d *DB) ReplaceThsAdjEvents(table string, recs []ThsAdjEventRecord) (int64, error) {
	if table != "ths_adj_events" && table != "ths_adj_events_stage" {
		return 0, fmt.Errorf("store: invalid adj events table %q", table)
	}
	if _, err := d.db.Exec(stageEventsDDL); err != nil && table == "ths_adj_events_stage" {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf(`DELETE FROM %s`, table)); err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(fmt.Sprintf(`INSERT OR REPLACE INTO %s
		(ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price, raw_rows, payload_hash, payload_json, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, table))
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := cntime.Now().Format("2006-01-02 15:04:05")
	var n int64
	for _, r := range recs {
		hash := r.PayloadHash
		if hash == "" {
			hash = thsAdjEventPayloadHash(r.ThsAdjEvent)
		}
		raw := r.RawRows
		if raw <= 0 {
			raw = 1
		}
		pj := r.PayloadJSON
		if pj == "" {
			b, _ := json.Marshal(r.ThsAdjEvent)
			pj = string(b)
		}
		if _, err := stmt.Exec(r.TsCode, r.ExDate, r.Dividend, r.BonusRatio, r.AllotRatio, r.AllotPrice, raw, hash, pj, now); err != nil {
			return n, err
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// ThsAdjEventsDiffResult 事件 diff 结果：历史变更需要整只重算，纯未来新增只需尾部追加。
type ThsAdjEventsDiffResult struct {
	ChangedCodes []string          // 需要整只历史重算的标的
	TailCodes    []string          // 仅未来新增（ex_date > 最近定稿交易日），只需尾部展开
	Reasons      map[string]string // code -> added_history|modified|removed|added_future
}

// DiffThsAdjEvents 对比已有事件与最新事件，区分历史重述（changed）与纯未来新增（tail）。
// finalizedLastDate：各标的最近已定稿交易日（缺失/空按未知处理，新增按历史变更保守处理）。
func DiffThsAdjEvents(existing, incoming []ThsAdjEventRecord, finalizedLastDate map[string]string) (ThsAdjEventsDiffResult, error) {
	res := ThsAdjEventsDiffResult{Reasons: map[string]string{}}
	ex := map[string]ThsAdjEventRecord{}
	for _, r := range existing {
		h := r.PayloadHash
		if h == "" {
			h = thsAdjEventPayloadHash(r.ThsAdjEvent)
		}
		r.PayloadHash = h
		ex[r.TsCode+"\x00"+r.ExDate] = r
	}
	seen := map[string]bool{}
	changed := map[string]bool{}
	tail := map[string]bool{}
	for _, r := range incoming {
		if !validAdjEventDate(r.ExDate) || r.TsCode == "" {
			return res, &ThsAdjBuildError{Code: r.TsCode, ExDate: r.ExDate, Reason: "bad_event_date"}
		}
		h := r.PayloadHash
		if h == "" {
			h = thsAdjEventPayloadHash(r.ThsAdjEvent)
		}
		k := r.TsCode + "\x00" + r.ExDate
		seen[k] = true
		old, ok := ex[k]
		if !ok {
			last := strings.TrimSpace(finalizedLastDate[r.TsCode])
			if last != "" && r.ExDate > last {
				tail[r.TsCode] = true
				if _, exists := res.Reasons[r.TsCode]; !exists {
					res.Reasons[r.TsCode] = "added_future"
				}
				continue
			}
			changed[r.TsCode] = true
			res.Reasons[r.TsCode] = "added_history"
			continue
		}
		if old.PayloadHash != h {
			changed[r.TsCode] = true
			res.Reasons[r.TsCode] = "modified"
		}
	}
	for k, r := range ex {
		if !seen[k] {
			changed[r.TsCode] = true
			res.Reasons[r.TsCode] = "removed"
		}
	}
	for c := range tail {
		if !changed[c] {
			res.TailCodes = append(res.TailCodes, c)
		}
	}
	for c := range changed {
		res.ChangedCodes = append(res.ChangedCodes, c)
	}
	sort.Strings(res.ChangedCodes)
	sort.Strings(res.TailCodes)
	return res, nil
}

// RebuildThsAdjFactors 全量（stage）/局部（正式）重建复权因子。
func (d *DB) RebuildThsAdjFactors(opts ThsAdjRebuildOpts) (ThsAdjRebuildReport, error) {
	start := cntime.Now()
	rep := ThsAdjRebuildReport{DataVersion: strings.TrimSpace(opts.DataVersion)}
	if rep.DataVersion == "" {
		rep.DataVersion = "adj-" + cntime.Now().Format("20060102")
	}
	if !opts.FromStage && len(opts.Codes) == 0 {
		return rep, fmt.Errorf("rebuild ths adj: local mode requires Codes (FromStage=false)")
	}
	dailyTable := "ths_daily"
	factorTable := "ths_adj_factor"
	metaTable := "ths_adj_factor_meta"
	eventsTable := "ths_adj_events"
	if opts.FromStage {
		dailyTable = "ths_daily_stage"
		factorTable = "ths_adj_factor_stage"
		metaTable = "ths_adj_factor_meta_stage"
		eventsTable = "ths_adj_events_stage"
	}
	ok, err := d.tableExists(dailyTable)
	if err != nil {
		return rep, err
	}
	if !ok {
		return rep, fmt.Errorf("rebuild ths adj: missing %s", dailyTable)
	}
	if opts.FromStage {
		if _, err := d.db.Exec(stageEventsDDL); err != nil {
			return rep, err
		}
		if _, err := d.db.Exec(stageFactorDDL); err != nil {
			return rep, err
		}
		if _, err := d.db.Exec(stageMetaDDL); err != nil {
			return rep, err
		}
	}
	// 读取事件
	eventsByCode := map[string][]ThsAdjEvent{}
	evRows, err := d.db.Query(fmt.Sprintf(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price FROM %s ORDER BY ts_code, ex_date`, eventsTable))
	if err != nil {
		return rep, err
	}
	for evRows.Next() {
		var ev ThsAdjEvent
		if err := evRows.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			evRows.Close()
			return rep, err
		}
		eventsByCode[ev.TsCode] = append(eventsByCode[ev.TsCode], ev)
		rep.EventRows++
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return rep, err
	}
	evRows.Close()
	if _, err := GroupThsAdjEvents(flattenEvents(eventsByCode)); err != nil {
		rep.BadEvents++
		return rep, err
	}

	// 读取行情，按 code 分组
	type dailyPoint struct {
		date  string
		close float64
	}
	codeSet := map[string]bool{}
	var codes []string
	if opts.FromStage {
		rows, err := d.db.Query(`SELECT DISTINCT ts_code FROM ` + dailyTable + ` ORDER BY ts_code`)
		if err != nil {
			return rep, err
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return rep, err
			}
			codes = append(codes, c)
		}
		rows.Close()
	} else {
		codes = normalizeScopeCodes(opts.Codes)
		for _, c := range codes {
			codeSet[c] = true
		}
	}
	// 局部只重建指定 codes，但 events hash 需全市场。
	type adjMetaRow struct {
		code, version, first, last, eventsHash, method, builtAt string
		rowCount, changeDates, eventCount                       int
	}
	type builtCode struct {
		code    string
		points  []ThsAdjPoint
		meta    adjMetaRow
		changes int
	}
	var built []builtCode

	readCloses := func(code string) ([]string, map[string]float64, error) {
		where := "ts_code=?"
		args := []any{code}
		if !opts.FromStage && len(codes) > 0 {
			// 单 code 查询无需 IN
		}
		rows, err := d.db.Query(fmt.Sprintf(`SELECT trade_date, COALESCE(close,0) FROM %s WHERE %s ORDER BY trade_date`, dailyTable, where), args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		var dates []string
		closes := map[string]float64{}
		for rows.Next() {
			var dt string
			var c float64
			if err := rows.Scan(&dt, &c); err != nil {
				return nil, nil, err
			}
			dates = append(dates, dt)
			closes[dt] = c
		}
		return dates, closes, rows.Err()
	}

	// 逐票读取本地日线收盘并合并事件生成稠密因子序列；缺失收盘跳过（不捏造）。
	now := cntime.Now().Format("2006-01-02 15:04:05")
	for _, code := range codes {
		dates, closes, err := readCloses(code)
		if err != nil {
			return rep, err
		}
		if len(dates) == 0 {
			continue
		}
		rep.DailyRows += len(dates)
		evs := eventsByCode[code]
		pts, changes, err := BuildThsAdjSeries(dates, closes, evs)
		if err != nil {
			if be, ok := err.(*ThsAdjBuildError); ok {
				if be.Reason == "prev_close_missing" {
					rep.MissingPrevClose++
				} else {
					rep.BadEvents++
				}
			}
			return rep, err
		}
		eh, _ := thsAdjEventsHash(withCode(evs, code))
		merged, _ := GroupThsAdjEvents(evs)
		m := adjMetaRow{
			code: code, version: rep.DataVersion, first: dates[0], last: dates[len(dates)-1],
			rowCount: len(dates), changeDates: len(changes), eventCount: len(merged),
			eventsHash: eh, method: "hithink-adj-events-v1", builtAt: now,
		}
		built = append(built, builtCode{code: code, points: pts, meta: m, changes: len(changes)})
		rep.Codes++
		rep.FactorRows += len(pts)
		rep.ChangeDates += len(changes)
	}

	if opts.DryRun {
		rep.DurationSeconds = time.Since(start).Seconds()
		return rep, nil
	}

	// 在单事务内切换 stage 表并刷新 data_versions/元数据，失败整体回滚。
	tx, err := d.db.Begin()
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	if opts.FromStage {
		if _, err := tx.Exec(`DELETE FROM ` + factorTable); err != nil {
			return rep, err
		}
		if _, err := tx.Exec(`DELETE FROM ` + metaTable); err != nil {
			return rep, err
		}
	} else {
		for _, code := range codes {
			if _, err := tx.Exec(`DELETE FROM `+factorTable+` WHERE ts_code=?`, code); err != nil {
				return rep, err
			}
			if _, err := tx.Exec(`DELETE FROM `+metaTable+` WHERE ts_code=?`, code); err != nil {
				return rep, err
			}
		}
	}
	fStmt, err := tx.Prepare(fmt.Sprintf(`INSERT OR REPLACE INTO %s (ts_code, trade_date, factor) VALUES (?,?,?)`, factorTable))
	if err != nil {
		return rep, err
	}
	defer fStmt.Close()
	mStmt, err := tx.Prepare(fmt.Sprintf(`INSERT OR REPLACE INTO %s
		(ts_code, data_version, first_date, last_date, row_count, change_dates, event_count, events_hash, method, built_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, metaTable))
	if err != nil {
		return rep, err
	}
	defer mStmt.Close()
	for _, bc := range built {
		for _, p := range bc.points {
			if _, err := fStmt.Exec(bc.code, p.Date, p.Factor); err != nil {
				return rep, err
			}
		}
		m := bc.meta
		if _, err := mStmt.Exec(m.code, m.version, m.first, m.last, m.rowCount, m.changeDates, m.eventCount, m.eventsHash, m.method, m.builtAt); err != nil {
			return rep, err
		}
	}
	// 局部重算只重写变更标的的因子与 meta，但 data_versions 会推进到新版本；
	// 未变更标的的 meta.data_version 必须同事务对齐，否则读侧按版本校验会整体 fail-closed。
	if !opts.FromStage {
		if _, err := tx.Exec(`UPDATE `+metaTable+` SET data_version=? WHERE data_version != ?`, rep.DataVersion, rep.DataVersion); err != nil {
			return rep, err
		}
	}
	// 守恒校验（同一事务内）
	if err := checkConservationTx(tx, dailyTable, factorTable, metaTable, opts.FromStage, codes); err != nil {
		return rep, err
	}
	// 局部重算更新 data_versions（全量由 SwapThsAdjStages 更新）
	if !opts.FromStage {
		globalEvents := flattenEvents(eventsByCode)
		gh, err := thsAdjEventsHash(globalEvents)
		if err != nil {
			return rep, err
		}
		var totalRows int64
		var maxDate sql.NullString
		if err := tx.QueryRow(`SELECT COUNT(*), MAX(trade_date) FROM ths_adj_factor`).Scan(&totalRows, &maxDate); err != nil {
			return rep, err
		}
		detail, _ := json.Marshal(map[string]any{"mode": "local", "changed_codes": codes})
		if _, err := tx.Exec(`INSERT INTO data_versions
			(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
			VALUES ('ths_adj_factor',?,?,?,?,?,0,?,?)
			ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
				source_sha256=excluded.source_sha256, row_count=excluded.row_count,
				events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
			rep.DataVersion, now, nullIfEmpty(opts.DumpSHA256), totalRows, gh, maxDate.String, string(detail)); err != nil {
			return rep, err
		}
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	rep.DurationSeconds = time.Since(start).Seconds()
	return rep, nil
}

func withCode(evs []ThsAdjEvent, code string) []ThsAdjEvent {
	out := make([]ThsAdjEvent, 0, len(evs))
	for _, ev := range evs {
		if ev.TsCode == "" {
			ev.TsCode = code
		}
		out = append(out, ev)
	}
	return out
}

func flattenEvents(m map[string][]ThsAdjEvent) []ThsAdjEvent {
	var out []ThsAdjEvent
	for _, v := range m {
		out = append(out, v...)
	}
	return out
}

func checkConservationTx(tx *sql.Tx, dailyTable, factorTable, metaTable string, fromStage bool, codes []string) error {
	scopeFilter := "1=1"
	var args []any
	if !fromStage && len(codes) > 0 {
		scopeFilter = "ts_code IN (" + placeholders(len(codes)) + ")"
		for _, c := range codes {
			args = append(args, c)
		}
	}
	// 对局部模式只校验被替换 codes 的覆盖（>= code 行数）；全量校验全表。
	var missing, orphan, bad int
	if err := tx.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s d
		LEFT JOIN %s f ON f.ts_code=d.ts_code AND f.trade_date=d.trade_date
		WHERE %s AND f.factor IS NULL`, dailyTable, factorTable, prefixCol(scopeFilter, "d")), args...).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return fmt.Errorf("rebuild ths adj conservation: missing=%d", missing)
	}
	if err := tx.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s f
		LEFT JOIN %s d ON d.ts_code=f.ts_code AND d.trade_date=f.trade_date
		WHERE %s AND d.ts_code IS NULL`, factorTable, dailyTable, prefixCol(scopeFilter, "f")), args...).Scan(&orphan); err != nil {
		return err
	}
	if orphan != 0 {
		return fmt.Errorf("rebuild ths adj conservation: orphan=%d", orphan)
	}
	if err := tx.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s f
		WHERE %s AND (f.factor IS NULL OR f.factor <= 0 OR f.factor != f.factor)`, factorTable, prefixCol(scopeFilter, "f")), args...).Scan(&bad); err != nil {
		return err
	}
	if bad != 0 {
		return fmt.Errorf("rebuild ths adj conservation: bad=%d", bad)
	}
	if fromStage {
		var dc, fc, mc, mdc int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + dailyTable).Scan(&dc); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + factorTable).Scan(&fc); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + metaTable).Scan(&mc); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(DISTINCT ts_code) FROM ` + dailyTable).Scan(&mdc); err != nil {
			return err
		}
		if dc != fc {
			return fmt.Errorf("rebuild ths adj conservation: daily rows=%d factor rows=%d", dc, fc)
		}
		if mc != mdc {
			return fmt.Errorf("rebuild ths adj conservation: meta rows=%d distinct codes=%d", mc, mdc)
		}
	}
	return nil
}

func prefixCol(filter, alias string) string {
	if filter == "1=1" {
		return "1=1"
	}
	return strings.ReplaceAll(filter, "ts_code", alias+".ts_code")
}

// SwapThsAdjStages 单事务原子切换四张 stage 表并 upsert data_versions（ths_daily/ths_adj_factor）。
func (d *DB) SwapThsAdjStages(dataVersion string, manifestJSON string) error {
	dataVersion = strings.TrimSpace(dataVersion)
	if !validVersionToken(dataVersion) {
		return fmt.Errorf("swap ths adj stages: invalid data version %q", dataVersion)
	}
	for _, t := range []string{"ths_daily_stage", "ths_adj_events_stage", "ths_adj_factor_stage", "ths_adj_factor_meta_stage"} {
		ok, err := d.tableExists(t)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("swap ths adj stages: missing %s", t)
		}
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 先在事务内读取计数与事件哈希
	var dailyRows, factorRows, eventRows int64
	var dailyMax, factorMax sql.NullString
	var dailyMin sql.NullString
	if err := tx.QueryRow(`SELECT COUNT(*), MIN(trade_date), MAX(trade_date) FROM ths_daily_stage`).Scan(&dailyRows, &dailyMin, &dailyMax); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*), MAX(trade_date) FROM ths_adj_factor_stage`).Scan(&factorRows, &factorMax); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ths_adj_events_stage`).Scan(&eventRows); err != nil {
		return err
	}
	var events []ThsAdjEvent
	er, err := tx.Query(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price FROM ths_adj_events_stage ORDER BY ts_code, ex_date`)
	if err != nil {
		return err
	}
	for er.Next() {
		var ev ThsAdjEvent
		if err := er.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			er.Close()
			return err
		}
		events = append(events, ev)
	}
	er.Close()
	if err := er.Err(); err != nil {
		return err
	}
	eventsHash, err := thsAdjEventsHash(events)
	if err != nil {
		return err
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	for _, pair := range [][2]string{
		{"ths_daily", "ths_daily_stage"},
		{"ths_adj_events", "ths_adj_events_stage"},
		{"ths_adj_factor", "ths_adj_factor_stage"},
		{"ths_adj_factor_meta", "ths_adj_factor_meta_stage"},
	} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + pair[0]); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, pair[1], pair[0])); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_ths_adj_factor_date ON ths_adj_factor(trade_date)`); err != nil {
		return err
	}
	manifest := strings.TrimSpace(manifestJSON)
	if manifest == "" {
		manifest = "{}"
	}
	if _, err := tx.Exec(`INSERT INTO data_versions
		(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
		VALUES ('ths_daily',?,?,?,?,?,0,?,?)
		ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
			source_sha256=excluded.source_sha256, row_count=excluded.row_count,
			events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
		dataVersion, now, nil, dailyRows, "", dailyMax.String, manifest); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO data_versions
		(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
		VALUES ('ths_adj_factor',?,?,?,?,?,0,?,?)
		ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
			source_sha256=excluded.source_sha256, row_count=excluded.row_count,
			events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
		dataVersion, now, nil, factorRows, eventsHash, factorMax.String, manifest); err != nil {
		return err
	}
	return tx.Commit()
}

// ThsAdjTailReport 纯尾部追加报告。
type ThsAdjTailReport struct {
	Codes          int    `json:"codes"`
	Rows           int    `json:"rows"`
	NewMax         string `json:"new_max"`
	TailSeq        int64  `json:"tail_seq"`
	SeedVersion    string `json:"seed_version"`
	EventsHashKept string `json:"events_hash"`
}

// ThsAdjCodesMissingMeta 返回 ths_daily 中存在但 ths_adj_factor_meta 缺失的标的（新上市/首次同步需整只重建）。
func (d *DB) ThsAdjCodesMissingMeta() ([]string, error) {
	rows, err := d.db.Query(`SELECT DISTINCT d.ts_code FROM ths_daily d
		LEFT JOIN ths_adj_factor_meta m ON m.ts_code=d.ts_code WHERE m.ts_code IS NULL ORDER BY d.ts_code`)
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

// AppendThsAdjTail 纯尾部追加（§5.1.5 第 3–5 步）：对 ths_daily 新增交易日按上一交易日因子延续，
// 只更新 meta.last_date/row_count 并推进 data_versions.tail_seq/last_date/row_count，
// 不改 version/events_hash（历史内容未变）。整轮单事务，任一标的失败全部回滚。
// eventsByCode 为最新标准化事件集合（只读取其中 ex_date > meta.last_date 的事件）。
func (d *DB) AppendThsAdjTail(eventsByCode map[string][]ThsAdjEvent) (ThsAdjTailReport, error) {
	var rep ThsAdjTailReport
	tx, err := d.db.Begin()
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	ver, err := activeDataVersionTx(tx, "ths_adj_factor")
	if err != nil {
		return rep, err
	}
	rep.SeedVersion, rep.EventsHashKept = ver.Version, ver.EventsHash
	type metaInfo struct {
		code, lastDate string
		rowCount       int
	}
	rows, err := tx.Query(`SELECT ts_code, last_date, row_count FROM ths_adj_factor_meta ORDER BY ts_code`)
	if err != nil {
		return rep, err
	}
	var metas []metaInfo
	for rows.Next() {
		var m metaInfo
		if err := rows.Scan(&m.code, &m.lastDate, &m.rowCount); err != nil {
			rows.Close()
			return rep, err
		}
		metas = append(metas, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, err
	}
	rows.Close()
	fStmt, err := tx.Prepare(`INSERT OR REPLACE INTO ths_adj_factor (ts_code, trade_date, factor) VALUES (?,?,?)`)
	if err != nil {
		return rep, err
	}
	defer fStmt.Close()
	mStmt, err := tx.Prepare(`UPDATE ths_adj_factor_meta SET last_date=?, row_count=? WHERE ts_code=?`)
	if err != nil {
		return rep, err
	}
	defer mStmt.Close()
	for _, m := range metas {
		dr, err := tx.Query(`SELECT trade_date, COALESCE(close,0) FROM ths_daily
			WHERE ts_code=? AND trade_date>? ORDER BY trade_date`, m.code, m.lastDate)
		if err != nil {
			return rep, err
		}
		var newDates []string
		closes := map[string]float64{}
		for dr.Next() {
			var dt string
			var c float64
			if err := dr.Scan(&dt, &c); err != nil {
				dr.Close()
				return rep, err
			}
			newDates = append(newDates, dt)
			closes[dt] = c
		}
		if err := dr.Err(); err != nil {
			dr.Close()
			return rep, err
		}
		dr.Close()
		if len(newDates) == 0 {
			continue
		}
		var prevClose float64
		if err := tx.QueryRow(`SELECT COALESCE(close,0) FROM ths_daily WHERE ts_code=? AND trade_date=?`, m.code, m.lastDate).Scan(&prevClose); err != nil {
			return rep, err
		}
		var prevFactor float64
		if err := tx.QueryRow(`SELECT factor FROM ths_adj_factor WHERE ts_code=? AND trade_date=?`, m.code, m.lastDate).Scan(&prevFactor); err != nil {
			return rep, fmt.Errorf("append tail %s boundary factor %s: %w", m.code, m.lastDate, err)
		}
		closes[m.lastDate] = prevClose
		checkDates := append([]string{m.lastDate}, newDates...)
		evs := make([]ThsAdjEvent, 0, len(eventsByCode[m.code]))
		for _, ev := range eventsByCode[m.code] {
			if ev.ExDate > m.lastDate {
				evs = append(evs, ev)
			}
		}
		pts, _, err := BuildThsAdjSeries(checkDates, closes, evs)
		if err != nil {
			return rep, fmt.Errorf("append tail %s: %w", m.code, err)
		}
		for i, dt := range newDates {
			f := prevFactor * pts[i+1].Factor
			if _, err := fStmt.Exec(m.code, dt, f); err != nil {
				return rep, err
			}
			rep.Rows++
		}
		if newDates[len(newDates)-1] > rep.NewMax {
			rep.NewMax = newDates[len(newDates)-1]
		}
		if _, err := mStmt.Exec(newDates[len(newDates)-1], m.rowCount+len(newDates), m.code); err != nil {
			return rep, err
		}
		rep.Codes++
	}
	// data_versions.ths_adj_factor 推进 tail_seq/last_date/row_count；不改 version/events_hash。
	now := cntime.Now().Format("2006-01-02 15:04:05")
	if rep.Rows > 0 {
		res, err := tx.Exec(`UPDATE data_versions SET tail_seq=tail_seq+1, last_date=?, row_count=?, built_at=?
			WHERE scope='ths_adj_factor'`, rep.NewMax, ver.RowCount+int64(rep.Rows), now)
		if err != nil {
			return rep, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return rep, fmt.Errorf("%w: scope=ths_adj_factor", ErrDataVersionMissing)
		}
		rep.TailSeq = ver.TailSeq + 1
	} else {
		rep.TailSeq = ver.TailSeq
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	return rep, nil
}

// activeDataVersionTx 在事务内读取指定 scope 的当前数据版本（不存在返回错误）。
func activeDataVersionTx(tx *sql.Tx, scope string) (DataVersion, error) {
	var v DataVersion
	var sha, detail sql.NullString
	err := tx.QueryRow(`SELECT scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json
		FROM data_versions WHERE scope=?`, scope).Scan(
		&v.Scope, &v.Version, &v.BuiltAt, &sha, &v.RowCount, &v.EventsHash, &v.TailSeq, &v.LastDate, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return v, fmt.Errorf("%w: scope=%s", ErrDataVersionMissing, scope)
	}
	if err != nil {
		return v, err
	}
	v.SourceSHA256 = sha.String
	v.DetailJSON = detail.String
	if strings.TrimSpace(v.Version) == "" || !validVersionToken(v.Version) || strings.TrimSpace(v.BuiltAt) == "" {
		return v, fmt.Errorf("%w: scope=%s invalid version/built_at", ErrDataVersionMissing, scope)
	}
	return v, nil
}

// DeleteThsDailyStageCodes 从 ths_daily_stage 删除隔离标的（异常/混复权模式）。
func (d *DB) DeleteThsDailyStageCodes(codes []string) error {
	if len(codes) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range codes {
		if _, err := tx.Exec(`DELETE FROM ths_daily_stage WHERE ts_code=?`, c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ThsDailyStageDiff 全量回填 stage 与正式 ths_daily / 旧 daily 的重叠差异计数（close 差 > 0.02）。
type ThsDailyStageDiff struct {
	OverlapFormal   int64  `json:"overlap_formal"`
	CloseDiffFormal int64  `json:"close_diff_formal"`
	OverlapDaily    int64  `json:"overlap_daily"`
	CloseDiffDaily  int64  `json:"close_diff_daily"`
	StageRows       int64  `json:"stage_rows"`
	StageMaxDate    string `json:"stage_max_date"`
	DailyLatest     string `json:"daily_latest"`
}

// ThsDailyStageDiffReport 计算 stage 与正式表/旧 daily 的重叠与差异（只读）。
func (d *DB) ThsDailyStageDiffReport() (ThsDailyStageDiff, error) {
	var rep ThsDailyStageDiff
	has := func(t string) bool { ok, err := d.tableExists(t); return err == nil && ok }
	if err := d.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(trade_date),'') FROM ths_daily_stage`).Scan(&rep.StageRows, &rep.StageMaxDate); err != nil {
		return rep, err
	}
	if has("daily") {
		_ = d.db.QueryRow(`SELECT COALESCE(MAX(trade_date),'') FROM daily`).Scan(&rep.DailyLatest)
	}
	if has("ths_daily") {
		if err := d.db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN ABS(s.close - o.close) > 0.02 THEN 1 ELSE 0 END),0)
			FROM ths_daily_stage s JOIN ths_daily o ON o.ts_code=s.ts_code AND o.trade_date=s.trade_date`).
			Scan(&rep.OverlapFormal, &rep.CloseDiffFormal); err != nil {
			return rep, err
		}
	}
	if has("daily") {
		if err := d.db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN ABS(s.close - o.close) > 0.02 THEN 1 ELSE 0 END),0)
			FROM ths_daily_stage s JOIN daily o ON o.ts_code=s.ts_code AND o.trade_date=s.trade_date`).
			Scan(&rep.OverlapDaily, &rep.CloseDiffDaily); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// ListThsAdjEvents 读取事件表（正式或 stage；只读，供增量 diff 使用）。
func (d *DB) ListThsAdjEvents(table string) ([]ThsAdjEventRecord, error) {
	if table != "ths_adj_events" && table != "ths_adj_events_stage" {
		return nil, fmt.Errorf("store: invalid adj events table %q", table)
	}
	rows, err := d.db.Query(fmt.Sprintf(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price,
		COALESCE(raw_rows,1), COALESCE(payload_hash,''), COALESCE(payload_json,'')
		FROM %s ORDER BY ts_code, ex_date`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThsAdjEventRecord
	for rows.Next() {
		var r ThsAdjEventRecord
		if err := rows.Scan(&r.TsCode, &r.ExDate, &r.Dividend, &r.BonusRatio, &r.AllotRatio, &r.AllotPrice,
			&r.RawRows, &r.PayloadHash, &r.PayloadJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ThsDailyLastDateByCode 每只标的 ths_daily 最新交易日（增量 diff 的定稿边界）。
func (d *DB) ThsDailyLastDateByCode() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT ts_code, MAX(trade_date) FROM ths_daily GROUP BY ts_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var c, dt string
		if err := rows.Scan(&c, &dt); err != nil {
			return nil, err
		}
		out[c] = dt
	}
	return out, rows.Err()
}

// ThsAdjEventsHash 全市场合并后事件集合规范哈希（导出给 CLI 生成新版本号）。
func ThsAdjEventsHash(events []ThsAdjEvent) (string, error) {
	return thsAdjEventsHash(events)
}
