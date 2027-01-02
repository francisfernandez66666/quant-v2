// qmt_kline_read.go — §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端主源读侧。
//
// 只读 qmt_daily_bars × qmt_adj_factor（复权）与 qmt_daily_bars（原始），语义与 ths 读侧
// 完全同构：窗口内每行因子必须存在、合法；meta 版本与 data_versions(scope='qmt_adj_factor')
// 一致；CheckThsAdjSeries 通过后才返回 bars；任何异常 fail-closed（ErrAdjMissing /
// *ThsAdjSanityError）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// qmtRawBars 读盒端未复权日 K（升序），形状与 RawBars 一致。
func (d *DB) qmtRawBars(tsCode, start, end string) ([]Bar, error) {
	query := `SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM qmt_daily_bars WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`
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

// qmtHfqBars 读盒端后复权日 K（close × factor），与 thsHfqBars 同款不变量校验。
func (d *DB) qmtHfqBars(tsCode, start, end string) ([]Bar, error) {
	rows, err := d.db.Query(`SELECT trade_date,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0)
		FROM qmt_daily_bars WHERE ts_code=? AND trade_date>=? AND trade_date<=? ORDER BY trade_date`,
		tsCode, start, end)
	if err != nil {
		return nil, err
	}
	var rawBars []Bar
	var dates []string
	closes := map[string]float64{}
	for rows.Next() {
		var b Bar
		if err := rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount); err != nil {
			rows.Close()
			return nil, err
		}
		rawBars = append(rawBars, b)
		dates = append(dates, b.Date)
		closes[b.Date] = b.Close
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(rawBars) == 0 {
		return []Bar{}, nil
	}

	// 1) 窗口因子映射（缺失立即 ErrAdjMissing，不返回部分 bars）。
	fmap := map[string]float64{}
	fr, err := d.db.Query(`SELECT trade_date, factor FROM qmt_adj_factor
		WHERE ts_code=? AND trade_date>=? AND trade_date<=?`, tsCode, start, end)
	if err != nil {
		return nil, err
	}
	for fr.Next() {
		var dt string
		var f float64
		if err := fr.Scan(&dt, &f); err != nil {
			fr.Close()
			return nil, err
		}
		fmap[dt] = f
	}
	if err := fr.Err(); err != nil {
		fr.Close()
		return nil, err
	}
	fr.Close()
	winFactors := make([]float64, len(dates))
	for i, dt := range dates {
		f, ok := fmap[dt]
		if !ok {
			return nil, fmt.Errorf("%w: %s %s", ErrAdjMissing, tsCode, dt)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
				TsCode: tsCode, Date: dt, Reason: "nonpositive_factor", Detail: fmt.Sprintf("factor=%v", f),
			}}}
		}
		winFactors[i] = f
	}

	// 2) 版本与 meta 校验（scope 固定 qmt_adj_factor）。
	active, err := d.ActiveDataVersion("qmt_adj_factor")
	if err != nil {
		return nil, fmt.Errorf("store: qmt adj active data version unavailable: %w", err)
	}
	var metaVersion, firstDate, lastDate string
	var metaRows int
	err = d.db.QueryRow(`SELECT data_version, row_count, first_date, last_date FROM qmt_adj_factor_meta WHERE ts_code=?`, tsCode).
		Scan(&metaVersion, &metaRows, &firstDate, &lastDate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
			TsCode: tsCode, Date: dates[0], Reason: "missing_meta", Detail: "qmt_adj_factor_meta 缺行",
		}}}
	}
	if err != nil {
		return nil, err
	}
	if metaVersion != active.Version {
		return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
			TsCode: tsCode, Date: dates[0], Reason: "version_mismatch",
			Detail: fmt.Sprintf("meta=%s active=%s", metaVersion, active.Version),
		}}}
	}
	var totalRows int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM qmt_daily_bars WHERE ts_code=?`, tsCode).Scan(&totalRows); err != nil {
		return nil, err
	}
	if metaRows != totalRows {
		return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
			TsCode: tsCode, Date: dates[0], Reason: "meta_row_count_mismatch",
			Detail: fmt.Sprintf("meta=%d qmt_daily_bars=%d", metaRows, totalRows),
		}}}
	}
	_ = firstDate
	_ = lastDate

	// 3) 边界日：窗口前最近一个交易日及因子，放入校验序列首部但不返回。
	checkDates := make([]string, 0, len(dates)+1)
	checkCloses := map[string]float64{}
	var boundaryDate string
	var boundaryFactor float64
	var bClose float64
	err = d.db.QueryRow(`SELECT trade_date, COALESCE(close,0) FROM qmt_daily_bars
		WHERE ts_code=? AND trade_date < ? ORDER BY trade_date DESC LIMIT 1`, tsCode, dates[0]).
		Scan(&boundaryDate, &bClose)
	hasBoundary := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if hasBoundary {
		err = d.db.QueryRow(`SELECT factor FROM qmt_adj_factor WHERE ts_code=? AND trade_date=?`, tsCode, boundaryDate).
			Scan(&boundaryFactor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s boundary %s", ErrAdjMissing, tsCode, boundaryDate)
		}
		if err != nil {
			return nil, err
		}
		if math.IsNaN(boundaryFactor) || math.IsInf(boundaryFactor, 0) || boundaryFactor <= 0 {
			return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
				TsCode: tsCode, Date: boundaryDate, PrevDate: dates[0], Reason: "nonpositive_factor",
				Detail: fmt.Sprintf("boundary factor=%v", boundaryFactor),
			}}}
		}
		checkDates = append(checkDates, boundaryDate)
		checkCloses[boundaryDate] = bClose
	}
	checkDates = append(checkDates, dates...)
	for _, dt := range dates {
		checkCloses[dt] = closes[dt]
	}
	baseFactor := winFactors[0]
	if hasBoundary {
		baseFactor = boundaryFactor
	}
	checkFactors := make([]float64, 0, len(checkDates))
	if hasBoundary {
		checkFactors = append(checkFactors, 1.0)
	}
	for _, f := range winFactors {
		checkFactors = append(checkFactors, f/baseFactor)
	}
	if !hasBoundary && math.Abs(winFactors[0]-1.0) > 1e-9 {
		return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: []ThsAdjIssue{{
			TsCode: tsCode, Date: dates[0], Reason: "multiplier_mismatch",
			Detail: fmt.Sprintf("首日因子应为 1.0，实得 %.10f", winFactors[0]),
		}}}
	}

	// 4) 事件序列（边界日之后至 end）。
	eventFrom := dates[0]
	if hasBoundary {
		eventFrom = boundaryDate
	}
	evRows, err := d.db.Query(`SELECT ts_code, ex_date, dividend, bonus_ratio, allot_ratio, allot_price
		FROM qmt_adj_events WHERE ts_code=? AND ex_date > ? AND ex_date <= ? ORDER BY ex_date`,
		tsCode, eventFrom, end)
	if err != nil {
		return nil, err
	}
	var events []ThsAdjEvent
	for evRows.Next() {
		var ev ThsAdjEvent
		if err := evRows.Scan(&ev.TsCode, &ev.ExDate, &ev.Dividend, &ev.BonusRatio, &ev.AllotRatio, &ev.AllotPrice); err != nil {
			evRows.Close()
			return nil, err
		}
		events = append(events, ev)
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return nil, err
	}
	evRows.Close()

	// 5) 统一校验。
	issues := CheckThsAdjSeries(tsCode, checkDates, checkCloses, checkFactors, events)
	if len(issues) > 0 {
		return nil, &ThsAdjSanityError{TsCode: tsCode, Issues: truncateAdjIssues(issues)}
	}

	// 6) 校验通过后才做 hfq 换算（价格乘因子，量额不变）。
	out := make([]Bar, len(rawBars))
	for i, b := range rawBars {
		f := winFactors[i]
		b.Open *= f
		b.High *= f
		b.Low *= f
		b.Close *= f
		out[i] = b
	}
	return out, nil
}
