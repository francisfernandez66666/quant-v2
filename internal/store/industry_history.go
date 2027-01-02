// industry_history.go — §515 §INDUSTRY-HISTORY-IMPORT（2027-01-02）：历史行业映射导入。
//
// 契约（读侧已在 backtest_pit.go 固定）：stock_industry_history(ts_code, industry,
// effective_from, effective_to)，闭区间、effective_to 空=至今、空行业=缺映射。
// 导入纪律：全部校验通过才激活；事务内先写 _stage 表、校验覆盖（日线表随 §514 当前源），
// 通过后 DROP/RENAME 原子切换并保留旧表备份 stock_industry_history_bak_<ver>；写
// industry_history_versions 与 data_versions(scope='stock_industry_history')。
// 绝不回填/改写 stocks.industry（历史映射只进独立表）。
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"quant-trading-v2/internal/cntime"
)

// IndustryHistoryRow 导入输入行（日期 YYYYMMDD；EffectiveTo 空=至今）。
type IndustryHistoryRow struct {
	TsCode         string
	Industry       string
	EffectiveFrom  string
	EffectiveTo    string
	Classification string
}

// IndustryHistoryImportInput 导入参数与数据。
type IndustryHistoryImportInput struct {
	Version        string
	Source         string
	Classification string
	WindowStart    string
	WindowEnd      string
	Rows           []IndustryHistoryRow
	DryRun         bool
	// StageOnly=true：仅把官方全量历史引入生产表并登记 status='staged'，不写 data_versions、
	// 不激活 B4（覆盖仍不足时保持 fail-closed）；仍记录 coverage_missing 供验收。
	StageOnly bool
}

// IndustryHistoryImportResult 导入读数。
type IndustryHistoryImportResult struct {
	Version         string   `json:"version"`
	Rows            int      `json:"rows"`
	Codes           int      `json:"codes"`
	Digest          string   `json:"digest"`
	CoverageTotal   int      `json:"coverage_total"`
	CoverageMissing int      `json:"coverage_missing"`
	UnknownCodes    int      `json:"unknown_codes"`
	DelistedSamples int      `json:"delisted_samples"`
	BackupTable     string   `json:"backup_table,omitempty"`
	Activated       bool     `json:"activated"`
	Staged          bool     `json:"staged"`
	Samples         []string `json:"samples,omitempty"`
}

// 行业历史导入 fail-closed 错误。
var (
	ErrIndustryHistoryInvalid  = errors.New("INDUSTRY_HISTORY_INVALID")
	ErrIndustryHistoryCoverage = errors.New("historical_industry_coverage_incomplete")
)

// industryDateValid 校验紧凑日期 YYYYMMDD 形态（8 位纯数字）。
func industryDateValid(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// industryBakTable 生成旧表备份表名 stock_industry_history_bak_<ver>（版本字符收敛为
// 字母数字下划线，避免标识符注入与非法表名；空/超长做兜底截断）。
func industryBakTable(version string) string {
	var b strings.Builder
	for i := 0; i < len(version); i++ {
		c := version[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	v := b.String()
	if v == "" {
		v = "ver"
	}
	if len(v) > 40 {
		v = v[:40]
	}
	return "stock_industry_history_bak_" + v
}

// historicalIndustryDigestRows 规范化摘要（同内容 digest 不变，不同内容必变）。
func historicalIndustryDigestRows(rows []IndustryHistoryRow) string {
	sorted := make([]IndustryHistoryRow, len(rows))
	copy(sorted, rows)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].TsCode != sorted[j].TsCode {
			return sorted[i].TsCode < sorted[j].TsCode
		}
		if sorted[i].EffectiveFrom != sorted[j].EffectiveFrom {
			return sorted[i].EffectiveFrom < sorted[j].EffectiveFrom
		}
		if sorted[i].Industry != sorted[j].Industry {
			return sorted[i].Industry < sorted[j].Industry
		}
		return sorted[i].EffectiveTo < sorted[j].EffectiveTo
	})
	h := sha256.New()
	for _, r := range sorted {
		fmt.Fprintf(h, "%s|%s|%s|%s|%s\n", r.TsCode, r.Industry, r.EffectiveFrom, r.EffectiveTo, r.Classification)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// validateIndustryRows 逐行校验：日期合法、from<=to、行业非空、同票区间不重叠不重复。
func validateIndustryRows(rows []IndustryHistoryRow) error {
	if len(rows) == 0 {
		return fmt.Errorf("%w: empty rows", ErrIndustryHistoryInvalid)
	}
	byCode := map[string][]IndustryHistoryRow{}
	for i, r := range rows {
		r.TsCode = strings.TrimSpace(r.TsCode)
		r.Industry = strings.TrimSpace(r.Industry)
		r.EffectiveFrom = normalizePITDate(r.EffectiveFrom)
		r.EffectiveTo = normalizePITDate(r.EffectiveTo)
		if r.TsCode == "" {
			return fmt.Errorf("%w: row %d empty ts_code", ErrIndustryHistoryInvalid, i)
		}
		if r.Industry == "" {
			return fmt.Errorf("%w: row %d empty industry (%s)", ErrIndustryHistoryInvalid, i, r.TsCode)
		}
		if !industryDateValid(r.EffectiveFrom) {
			return fmt.Errorf("%w: row %d bad effective_from %q", ErrIndustryHistoryInvalid, i, r.EffectiveFrom)
		}
		if r.EffectiveTo != "" {
			if !industryDateValid(r.EffectiveTo) {
				return fmt.Errorf("%w: row %d bad effective_to %q", ErrIndustryHistoryInvalid, i, r.EffectiveTo)
			}
			if r.EffectiveTo < r.EffectiveFrom {
				return fmt.Errorf("%w: row %d effective_to < effective_from (%s)", ErrIndustryHistoryInvalid, i, r.TsCode)
			}
		}
		rows[i] = r
		byCode[r.TsCode] = append(byCode[r.TsCode], r)
	}
	for code, list := range byCode {
		sort.Slice(list, func(i, j int) bool { return list[i].EffectiveFrom < list[j].EffectiveFrom })
		for i := 1; i < len(list); i++ {
			prev := list[i-1]
			cur := list[i]
			// 闭区间：前段无终止（至今）或 prev.to >= cur.from 即重叠/重复。
			if prev.EffectiveTo == "" || prev.EffectiveTo >= cur.EffectiveFrom {
				return fmt.Errorf("%w: overlapping intervals %s %s..%s / %s..%s",
					ErrIndustryHistoryInvalid, code, prev.EffectiveFrom, prev.EffectiveTo, cur.EffectiveFrom, cur.EffectiveTo)
			}
		}
	}
	return nil
}

// historicalIndustryCoverageOn 覆盖统计（日线表 + 映射表均参数化；stage 与正式表共用同一判据）。
// 判据与 HistoricalIndustryCoverage 完全一致：dv 来自当前 K 线源日线表，h 来自待激活映射表。
func historicalIndustryCoverageOn(q queryer, dailyTable, mapTable, start, end string) (IndustryPITStats, error) {
	st := IndustryPITStats{Table: "stock_industry_history"}
	row := q.QueryRow(fmt.Sprintf(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN h.industry IS NULL OR h.industry = '' THEN 1 ELSE 0 END),0)
		FROM %s dv
		JOIN stocks s ON s.ts_code = dv.ts_code
		LEFT JOIN %s h ON h.ts_code = dv.ts_code
			AND h.effective_from <= dv.trade_date
			AND (h.effective_to IS NULL OR h.effective_to = '' OR h.effective_to >= dv.trade_date)
		WHERE dv.trade_date >= ? AND dv.trade_date <= ?
		  AND s.list_date != '' AND s.list_date <= dv.trade_date
		  AND (s.delist_date IS NULL OR s.delist_date = '' OR s.delist_date > dv.trade_date)`,
		dailyTable, mapTable), start, end)
	if err := row.Scan(&st.Total, &st.Missing); err != nil {
		return st, err
	}
	return st, nil
}

// ImportIndustryHistory §515 导入主流程（单事务/可回滚）：
// 校验 → 写 stage → 覆盖闸（HistoricalIndustryCoverage 同判据，日线表随 §514 当前源）→
// 备份旧表并原子切换 → 写 industry_history_versions + data_versions(stock_industry_history)。
func (d *DB) ImportIndustryHistory(in IndustryHistoryImportInput) (IndustryHistoryImportResult, error) {
	res := IndustryHistoryImportResult{}
	version := strings.TrimSpace(in.Version)
	if !validVersionToken(version) {
		return res, fmt.Errorf("%w: invalid version %q", ErrIndustryHistoryInvalid, in.Version)
	}
	res.Version = version
	rows := make([]IndustryHistoryRow, len(in.Rows))
	copy(rows, in.Rows)
	if err := validateIndustryRows(rows); err != nil {
		return res, err
	}
	start := normalizePITDate(in.WindowStart)
	if start == "" {
		start = "20230801"
	}
	end := normalizePITDate(in.WindowEnd)
	if end == "" {
		end = "20261231"
	}
	if !industryDateValid(start) || !industryDateValid(end) || start > end {
		return res, fmt.Errorf("%w: bad window %q..%q", ErrIndustryHistoryInvalid, start, end)
	}
	digest := historicalIndustryDigestRows(rows)
	codes := map[string]bool{}
	for _, r := range rows {
		codes[r.TsCode] = true
	}
	res.Rows = len(rows)
	res.Codes = len(codes)
	res.Digest = digest
	// 未知代码/退市样本允许但报告计数（不阻断）。
	if ok, err := d.tableExists("stocks"); err != nil {
		return res, err
	} else if ok {
		rowsQ, qerr := d.db.Query(`SELECT ts_code, COALESCE(delist_date,'') FROM stocks`)
		if qerr != nil {
			return res, qerr
		}
		known := map[string]string{}
		for rowsQ.Next() {
			var c, dd string
			if serr := rowsQ.Scan(&c, &dd); serr != nil {
				rowsQ.Close()
				return res, serr
			}
			known[c] = dd
		}
		rowsQ.Close()
		for c := range codes {
			if _, ok := known[c]; !ok {
				res.UnknownCodes++
			} else if known[c] != "" {
				res.DelistedSamples++
			}
		}
	}
	if in.DryRun {
		return res, nil
	}

	// 单事务写 stage → 覆盖闸校验 → 备份/切换 → 版本登记，任一步失败整体回滚
	tx, err := d.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	const stageTable = "stock_industry_history_stage"
	if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + stageTable); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`CREATE TABLE ` + stageTable + ` (
		ts_code TEXT NOT NULL,
		industry TEXT NOT NULL,
		effective_from TEXT NOT NULL,
		effective_to TEXT NOT NULL DEFAULT '',
		classification TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_industry_history_stage_code ON ` + stageTable + `(ts_code, effective_from)`); err != nil {
		return res, err
	}
	stmt, err := tx.Prepare(`INSERT INTO ` + stageTable + ` (ts_code, industry, effective_from, effective_to, classification) VALUES (?,?,?,?,?)`)
	if err != nil {
		return res, err
	}
	for _, r := range rows {
		cls := strings.TrimSpace(r.Classification)
		if cls == "" {
			cls = strings.TrimSpace(in.Classification)
		}
		if _, err := stmt.Exec(r.TsCode, r.Industry, r.EffectiveFrom, r.EffectiveTo, cls); err != nil {
			stmt.Close()
			return res, err
		}
	}
	stmt.Close()
	// 覆盖闸：在 stage 表上按与 HistoricalIndustryCoverage 相同的 SQL/日线表判据检查。
	// StageOnly 允许覆盖不足时落库留档（status='staged'、不写 data_versions、不激活 B4）
	cov, err := historicalIndustryCoverageOn(tx, d.klineDailyTable(), stageTable, start, end)
	if err != nil {
		return res, err
	}
	res.CoverageTotal = cov.Total
	res.CoverageMissing = cov.Missing
	if cov.Total == 0 {
		return res, fmt.Errorf("%w: total=0 window=%s..%s", ErrIndustryHistoryCoverage, start, end)
	}
	if cov.Missing > 0 && !in.StageOnly {
		return res, fmt.Errorf("%w: total=%d missing=%d window=%s..%s",
			ErrIndustryHistoryCoverage, cov.Total, cov.Missing, start, end)
	}
	// 备份旧表（若存在）并原子切换。
	oldExists := false
	var oldName sql.NullString
	if err := tx.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='stock_industry_history'`).Scan(&oldName); err == nil && oldName.Valid {
		oldExists = true
	}
	backup := industryBakTable(version)
	if oldExists {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + backup); err != nil {
			return res, err
		}
		if _, err := tx.Exec(`CREATE TABLE ` + backup + ` AS SELECT * FROM stock_industry_history`); err != nil {
			return res, err
		}
		if _, err := tx.Exec(`DROP TABLE stock_industry_history`); err != nil {
			return res, err
		}
		res.BackupTable = backup
	}
	if _, err := tx.Exec(`ALTER TABLE ` + stageTable + ` RENAME TO stock_industry_history`); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_stock_industry_history_code ON stock_industry_history(ts_code, effective_from)`); err != nil {
		return res, err
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	cls := strings.TrimSpace(in.Classification)
	if cls == "" {
		cls = "CSRC1"
	}
	// 版本状态：覆盖齐全才 active；StageOnly 落 staged（B4 继续 fail-closed）
	status := "active"
	if in.StageOnly {
		status = "staged"
	}
	if _, err := tx.Exec(`INSERT INTO industry_history_versions
		(version, source, classification, window_start, window_end, rows, digest, imported_at, status)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(version) DO UPDATE SET
			source=excluded.source, classification=excluded.classification,
			window_start=excluded.window_start, window_end=excluded.window_end,
			rows=excluded.rows, digest=excluded.digest, imported_at=excluded.imported_at, status=excluded.status`,
		version, strings.TrimSpace(in.Source), cls, start, end, len(rows), digest, now, status); err != nil {
		return res, err
	}
	// 只有正式激活才写 data_versions；staged 不进版本注册表，B4 严格 PIT 不误判已就绪
	if !in.StageOnly {
		detail, _ := json.Marshal(map[string]any{
			"digest": digest, "classification": cls, "source": strings.TrimSpace(in.Source),
			"window_start": start, "window_end": end, "rows": len(rows), "codes": len(codes),
		})
		if _, err := tx.Exec(`INSERT INTO data_versions
			(scope, version, built_at, source_sha256, row_count, events_hash, tail_seq, last_date, detail_json)
			VALUES ('stock_industry_history',?,?,?,?,?,0,?,?)
			ON CONFLICT(scope) DO UPDATE SET version=excluded.version, built_at=excluded.built_at,
				source_sha256=excluded.source_sha256, row_count=excluded.row_count,
				events_hash=excluded.events_hash, tail_seq=0, last_date=excluded.last_date, detail_json=excluded.detail_json`,
			version, now, nullIfEmpty(in.Source), len(rows), digest, end, string(detail)); err != nil {
			return res, err
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Activated = !in.StageOnly
	res.Staged = in.StageOnly
	return res, nil
}
