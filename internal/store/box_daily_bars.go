// box_daily_bars.go — 盒端日线上行落库表（§DAILY-BARS-BOX，2026-12-28）。
//
// 表 box_daily_bars 按 (ts_code, basis, volume_unit, trade_date, source) 主键：
//  1. 同一交易日 qmt / baostock（以及历史 hithink）来源分行共存，pregen 消费时同日
//     qmt 优先、baostock 补缺、hithink 默认忽略（D9），绝不让后写补缺源覆盖 qmt 主源；
//  2. 同源同键同值幂等覆盖（updated_at 更新）；同源同键异值打 BOX_DAILY_BARS_CONFLICT
//     并以最新写者为准（同源内不阻塞写入）；
//  3. 不同 source 同日值不同只打 BOX_DAILY_BARS_SOURCE_DIFF 观测日志，不改写对方行。
package store

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// BoxDailyBar 盒端上行日线行（前复权、成交量单位股）。
type BoxDailyBar struct {
	TsCode     string
	TradeDate  string
	Basis      string
	VolumeUnit string
	Source     string
	Open       float64
	High       float64
	Low        float64
	Close      float64
	Vol        float64
	Amount     float64
	BoxUID     string
	UpdatedAt  string
}

func boxDailyFloatsEqual(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9
}

func boxDailyRowsEqual(a, b BoxDailyBar) bool {
	return boxDailyFloatsEqual(a.Open, b.Open) &&
		boxDailyFloatsEqual(a.High, b.High) &&
		boxDailyFloatsEqual(a.Low, b.Low) &&
		boxDailyFloatsEqual(a.Close, b.Close) &&
		boxDailyFloatsEqual(a.Vol, b.Vol) &&
		boxDailyFloatsEqual(a.Amount, b.Amount)
}

func boxDailyRowError(r BoxDailyBar) string {
	if strings.TrimSpace(r.TsCode) == "" || strings.TrimSpace(r.TradeDate) == "" {
		return "empty_key"
	}
	if r.Basis == "" || r.VolumeUnit == "" || r.Source == "" {
		return "empty_axis"
	}
	return ""
}

// UpsertBoxDailyBars 单事务批量幂等写入 box_daily_bars。
func (d *DB) UpsertBoxDailyBars(boxUID string, rows []BoxDailyBar, at time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updatedAt := at.In(cntime.Loc).Format(time.RFC3339)
	for _, r := range rows {
		if why := boxDailyRowError(r); why != "" {
			return fmt.Errorf("store box_daily_bars: %s", why)
		}
		// 同源同键现有值：相同幂等、不同冲突留痕。
		var old BoxDailyBar
		err := tx.QueryRow(`SELECT COALESCE(open,0), COALESCE(high,0), COALESCE(low,0),
			COALESCE(close,0), COALESCE(vol,0), COALESCE(amount,0),
			COALESCE(box_uid,''), COALESCE(updated_at,'')
			FROM box_daily_bars
			WHERE ts_code=? AND basis=? AND volume_unit=? AND trade_date=? AND source=?`,
			r.TsCode, r.Basis, r.VolumeUnit, r.TradeDate, r.Source).
			Scan(&old.Open, &old.High, &old.Low, &old.Close, &old.Vol, &old.Amount, &old.BoxUID, &old.UpdatedAt)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && !boxDailyRowsEqual(old, r) {
			log.Printf("[store] BOX_DAILY_BARS_CONFLICT code=%s day=%s source=%s old=%.6f,%.6f,%.6f,%.6f,%.6f,%.6f new=%.6f,%.6f,%.6f,%.6f,%.6f,%.6f old_box=%s new_box=%s",
				r.TsCode, r.TradeDate, r.Source,
				old.Open, old.High, old.Low, old.Close, old.Vol, old.Amount,
				r.Open, r.High, r.Low, r.Close, r.Vol, r.Amount,
				old.BoxUID, boxUID)
		}
		// 跨源同日对比（仅观测，不改写对方行）。D9：主对照改为 qmt↔baostock；
		// hithink 为历史行，仍与 qmt 对照观测但不再作为主补缺源。
		var otherSource string
		switch r.Source {
		case "qmt":
			otherSource = "baostock"
		case "baostock":
			otherSource = "qmt"
		case "hithink":
			otherSource = "qmt"
		}
		if otherSource != "" {
			var other BoxDailyBar
			err := tx.QueryRow(`SELECT COALESCE(open,0), COALESCE(high,0), COALESCE(low,0),
				COALESCE(close,0), COALESCE(vol,0), COALESCE(amount,0)
				FROM box_daily_bars
				WHERE ts_code=? AND basis=? AND volume_unit=? AND trade_date=? AND source=?`,
				r.TsCode, r.Basis, r.VolumeUnit, r.TradeDate, otherSource).
				Scan(&other.Open, &other.High, &other.Low, &other.Close, &other.Vol, &other.Amount)
			if err == nil && !boxDailyRowsEqual(other, r) {
				log.Printf("[store] BOX_DAILY_BARS_SOURCE_DIFF code=%s day=%s source=%s other=%s close=%.6f other_close=%.6f",
					r.TsCode, r.TradeDate, r.Source, otherSource, r.Close, other.Close)
			}
		}
		if _, err := tx.Exec(`INSERT INTO box_daily_bars
			(ts_code, basis, volume_unit, trade_date, source, open, high, low, close, vol, amount, box_uid, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(ts_code, basis, volume_unit, trade_date, source) DO UPDATE SET
			 open=excluded.open, high=excluded.high, low=excluded.low, close=excluded.close,
			 vol=excluded.vol, amount=excluded.amount, box_uid=excluded.box_uid,
			 updated_at=excluded.updated_at`,
			r.TsCode, r.Basis, r.VolumeUnit, r.TradeDate, r.Source,
			r.Open, r.High, r.Low, r.Close, r.Vol, r.Amount, boxUID, updatedAt); err != nil {
			return fmt.Errorf("store box_daily_bars upsert: %w", err)
		}
	}
	return tx.Commit()
}

func scanBoxDailyRows(rows *sql.Rows) ([]BoxDailyBar, error) {
	var out []BoxDailyBar
	for rows.Next() {
		var b BoxDailyBar
		if err := rows.Scan(&b.TsCode, &b.TradeDate, &b.Basis, &b.VolumeUnit, &b.Source,
			&b.Open, &b.High, &b.Low, &b.Close, &b.Vol, &b.Amount,
			&b.BoxUID, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BoxDailyBarsByCode 返回某票在 beforeDay 之前（不含）的日线，按 trade_date DESC、
// 同日优先级 qmt > baostock > 历史 hithink > 其它、updated_at DESC 排序。
// beforeDay 为空时不做日期上界过滤；limit<=0 默认 200。
func (d *DB) BoxDailyBarsByCode(code string, basis, unit string, beforeDay string, limit int) ([]BoxDailyBar, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.db.Query(`SELECT ts_code, trade_date, basis, volume_unit, source,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0), COALESCE(box_uid,''), COALESCE(updated_at,'')
		FROM box_daily_bars
		WHERE ts_code=? AND basis=? AND volume_unit=? AND (?='' OR trade_date<?)
		ORDER BY trade_date DESC,
		         CASE source WHEN 'qmt' THEN 0 WHEN 'baostock' THEN 1 WHEN 'hithink' THEN 2 ELSE 3 END,
		         updated_at DESC
		LIMIT ?`, code, basis, unit, beforeDay, beforeDay, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBoxDailyRows(rows)
}

// BoxDailyBarsByCodeSource 按指定 source 读某票日线（排序同上，供测试/诊断）。
func (d *DB) BoxDailyBarsByCodeSource(code, source, basis, unit, beforeDay string, limit int) ([]BoxDailyBar, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.db.Query(`SELECT ts_code, trade_date, basis, volume_unit, source,
		COALESCE(open,0), COALESCE(high,0), COALESCE(low,0), COALESCE(close,0),
		COALESCE(vol,0), COALESCE(amount,0), COALESCE(box_uid,''), COALESCE(updated_at,'')
		FROM box_daily_bars
		WHERE ts_code=? AND source=? AND basis=? AND volume_unit=? AND (?='' OR trade_date<?)
		ORDER BY trade_date DESC, updated_at DESC
		LIMIT ?`, code, source, basis, unit, beforeDay, beforeDay, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBoxDailyRows(rows)
}

// BoxDailyCodesDays 返回指定交易日已由 source='qmt' 主源覆盖的 code->day 映射。
// 传入 codes 非空时仅返回这些代码中的已覆盖者；空 codes 返回全量。
func (d *DB) BoxDailyCodesDays(day string, codes []string) (map[string]string, error) {
	want := map[string]bool{}
	for _, c := range codes {
		c = strings.TrimSpace(c)
		if c != "" {
			want[c] = true
		}
	}
	rows, err := d.db.Query(`SELECT DISTINCT ts_code FROM box_daily_bars
		WHERE trade_date=? AND basis='front' AND volume_unit='share' AND source='qmt'`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		if len(want) > 0 && !want[code] {
			continue
		}
		out[code] = day
	}
	return out, rows.Err()
}

// BoxDailyExistingDays 返回 days 集合内每个 code 已被 QMT 主源覆盖的交易日集合。
// 供 export_daily_bars_need 判缺（仅 source='qmt' front/share 算主源覆盖）。
func (d *DB) BoxDailyExistingDays(codes, days []string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	if len(days) == 0 || len(codes) == 0 {
		return out, nil
	}
	wantCodes := map[string]bool{}
	for _, c := range codes {
		c = strings.TrimSpace(c)
		if c != "" {
			wantCodes[c] = true
		}
	}
	wantDays := map[string]bool{}
	placeholders := make([]string, 0, len(days))
	args := make([]any, 0, len(days))
	for _, day := range days {
		day = strings.TrimSpace(day)
		if day == "" || wantDays[day] {
			continue
		}
		wantDays[day] = true
		placeholders = append(placeholders, "?")
		args = append(args, day)
	}
	if len(placeholders) == 0 {
		return out, nil
	}
	q := `SELECT ts_code, trade_date FROM box_daily_bars
		WHERE basis='front' AND volume_unit='share' AND source='qmt'
		  AND trade_date IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var code, day string
		if err := rows.Scan(&code, &day); err != nil {
			return nil, err
		}
		if !wantCodes[code] {
			continue
		}
		if out[code] == nil {
			out[code] = map[string]bool{}
		}
		out[code][day] = true
	}
	return out, rows.Err()
}

// BoxDailyBarCodes 列出库内已有日线行的代码（可按 source 过滤，空=全部），升序。
func (d *DB) BoxDailyBarCodes(source string) ([]string, error) {
	rows, err := d.db.Query(`SELECT DISTINCT ts_code FROM box_daily_bars
		WHERE (?='' OR source=?) ORDER BY ts_code`, source, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// BoxDailyCoverage 按 source 返回行数与去重代码数（qmt/baostock 分开计数，历史 hithink 桶保留）。
func (d *DB) BoxDailyCoverage() (map[string]int, error) {
	out := map[string]int{}
	rows, err := d.db.Query(`SELECT source, COUNT(*), COUNT(DISTINCT ts_code) FROM box_daily_bars GROUP BY source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var src string
		var n, codes int
		if err := rows.Scan(&src, &n, &codes); err != nil {
			return nil, err
		}
		out[src+"_rows"] = n
		out[src+"_codes"] = codes
		keys = append(keys, src)
	}
	sort.Strings(keys)
	return out, rows.Err()
}
