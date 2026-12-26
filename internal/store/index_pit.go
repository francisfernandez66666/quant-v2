package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// §5.16 指数成分/权重 PIT。
//   - 优先使用规范化历史区间表 index_member_pit(index_code, ts_code, in_date, out_date, ...)；
//   - 无历史区间表数据时退回 ths_index_members 日快照：取 day<=asOf 的最近快照，
//     与 asOf 的交易日差必须 <= maxStaleDays（默认 5），否则 ErrIndexMembersStale；
//   - 绝不用未来快照或用最新成分回填历史（仅快照时明确标 degraded/history_available=false）；
//   - 权重只认显式权重（index_weight 或 index_member_pit.weight>0），缺权重返回
//     ErrIndexWeightUnavailable，绝不把等权冒充市值权重。

const pitIndexMaxStaleDaysDefault = 5

// ErrIndexMembersStale 指数成分快照不存在/过期（超过 maxStaleDays 交易日）。
var ErrIndexMembersStale = errors.New("index members snapshot stale or unavailable")

// ErrIndexWeightUnavailable 无显式指数权重数据（不得用等权冒充）。
var ErrIndexWeightUnavailable = errors.New("index weight unavailable")

// IndexMember 指数成分 PIT 行（区间或快照降级形态）。
type IndexMember struct {
	IndexCode string
	TsCode    string
	InDate    string
	OutDate   string
	Weight    float64
	Source    string
}

// IndexMembersStatus 指数成分 PIT 查询的状态读数（供报告写 index_pit_status）。
type IndexMembersStatus struct {
	IndexCode        string `json:"index_code"`
	AsOf             string `json:"as_of"`
	Source           string `json:"source"`
	SnapshotDay      string `json:"snapshot_day,omitempty"`
	StaleDays        int    `json:"stale_days"`
	Degraded         bool   `json:"degraded"`
	HistoryAvailable bool   `json:"index_members_history_available"`
	MemberCount      int    `json:"member_count"`
	Reason           string `json:"reason,omitempty"`
}

// UpsertIndexMemberPIT 幂等写入规范化历史成分区间（loader/人工回填用）。
// Weight<=0 时写 NULL，避免把 0 权重当成显式市值权重。
func (d *DB) UpsertIndexMemberPIT(rows []IndexMember) (int64, error) {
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
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO index_member_pit
		(index_code, ts_code, in_date, out_date, weight, source, updated_at)
		VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := cntime.Now().Format("2006-01-02 15:04:05")
	var n int64
	for _, r := range rows {
		if strings.TrimSpace(r.IndexCode) == "" || strings.TrimSpace(r.TsCode) == "" {
			continue
		}
		var weight any // nil -> SQL NULL
		// 权重为 0 时写 NULL（表示未知而非真实 0 权重），避免误判有效权重。
		if r.Weight > 0 {
			weight = r.Weight
		}
		src := r.Source
		if src == "" {
			src = "index_member_pit"
		}
		if _, err := stmt.Exec(r.IndexCode, r.TsCode, normalizePITDate(r.InDate),
			normalizePITDate(r.OutDate), weight, src, now); err != nil {
			return n, fmt.Errorf("store upsert index_member_pit %s %s: %w", r.IndexCode, r.TsCode, err)
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// pitTradingDaysBetween 计算 (from, to] 的交易日数；trade_cal 在该区间无覆盖时退回北京日历日差。
func (d *DB) pitTradingDaysBetween(from, to string) int {
	from = normalizePITDate(from)
	to = normalizePITDate(to)
	if from == "" || to == "" || to <= from {
		return 0
	}
	exists, err := d.tableExists("trade_cal")
	if err == nil && exists {
		// 仅当日历表已覆盖到 to（含周末/节假日行）时才用交易日计数；覆盖不全退回保守日历日差，
		// 避免半截日历把长间隔误判为 0 个交易日而放行过期快照。
		var maxCal sql.NullString
		if cerr := d.db.QueryRow(`SELECT MAX(cal_date) FROM trade_cal`).Scan(&maxCal); cerr == nil && maxCal.Valid && maxCal.String >= to {
			var openDays, rows int
			if qerr := d.db.QueryRow(`SELECT
				COALESCE(SUM(CASE WHEN is_open=1 THEN 1 ELSE 0 END),0), COUNT(*)
				FROM trade_cal WHERE cal_date > ? AND cal_date <= ?`, from, to).Scan(&openDays, &rows); qerr == nil && rows > 0 {
				return openDays
			}
		}
	}
	tf, err1 := time.ParseInLocation("20060102", from, cntime.Loc)
	tt, err2 := time.ParseInLocation("20060102", to, cntime.Loc)
	if err1 != nil || err2 != nil {
		return 0
	}
	days := int(tt.Sub(tf).Hours() / 24)
	if days < 0 {
		return 0
	}
	return days
}

// IndexMembersPITWithStatus 查询指数成分 PIT + 状态读数。
// maxStaleDays 可省略（默认 5 个交易日）。
func (d *DB) IndexMembersPITWithStatus(indexCode, asOf string, maxStaleDays ...int) ([]IndexMember, IndexMembersStatus, error) {
	asOf = normalizePITDate(asOf)
	indexCode = strings.TrimSpace(indexCode)
	st := IndexMembersStatus{IndexCode: indexCode, AsOf: asOf}
	if indexCode == "" || asOf == "" {
		return nil, st, fmt.Errorf("%w: index_code/asOf 不能为空", ErrIndexMembersStale)
	}
	limit := pitIndexMaxStaleDaysDefault
	if len(maxStaleDays) > 0 && maxStaleDays[0] > 0 {
		limit = maxStaleDays[0]
	}
	// 1) 规范化历史区间表优先（显式 in/out 区间，不做"最新成分反推"）。
	rangeExists := false
	if ok, err := d.tableExists("index_member_pit"); err != nil {
		return nil, st, err
	} else if ok {
		rangeExists = true
	}
	if rangeExists {
		rows, err := d.db.Query(`SELECT ts_code, COALESCE(in_date,''), COALESCE(out_date,''),
			COALESCE(weight,0), COALESCE(source,'')
			FROM index_member_pit WHERE index_code=? ORDER BY ts_code, in_date`, indexCode)
		if err != nil {
			return nil, st, err
		}
		type activeRow struct {
			m      IndexMember
			inDate string
		}
		byCode := map[string]activeRow{}
		total := 0
		for rows.Next() {
			var code, inD, outD, src string
			var weight float64
			if err := rows.Scan(&code, &inD, &outD, &weight, &src); err != nil {
				rows.Close()
				return nil, st, err
			}
			total++
			inD = normalizePITDate(inD)
			outD = normalizePITDate(outD)
			// 区间语义：in_date<=asOf（空=更早）且 out_date 为空或 > asOf（out_date 当日已剔除）。
			if inD != "" && inD > asOf {
				continue
			}
			if outD != "" && outD <= asOf {
				continue
			}
			if src == "" {
				src = "index_member_pit"
			}
			m := IndexMember{
				IndexCode: indexCode, TsCode: code, InDate: inD, OutDate: outD,
				Weight: weight, Source: src,
			}
			cur, ok := byCode[code]
			if !ok || inD > cur.inDate {
				byCode[code] = activeRow{m: m, inDate: inD}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, st, err
		}
		rows.Close()
		if total > 0 {
			out := make([]IndexMember, 0, len(byCode))
			for _, a := range byCode {
				out = append(out, a.m)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].TsCode < out[j].TsCode })
			st.Source = "index_member_pit"
			st.HistoryAvailable = true
			st.Degraded = false
			st.MemberCount = len(out)
			return out, st, nil
		}
	}
	// 2) 退回 ths_index_members 日快照（只取 <=asOf 最近快照，禁止未来泄漏）。
	snapExists, err := d.tableExists("ths_index_members")
	if err != nil {
		return nil, st, err
	}
	if !snapExists {
		return nil, st, fmt.Errorf("%w: 无 ths_index_members 表 index=%s asOf=%s", ErrIndexMembersStale, indexCode, asOf)
	}
	var snap sql.NullString
	if err := d.db.QueryRow(`SELECT MAX(day) FROM ths_index_members
		WHERE index_code=? AND day != '' AND day <= ?`, indexCode, asOf).Scan(&snap); err != nil {
		return nil, st, err
	}
	if !snap.Valid || snap.String == "" {
		st.Degraded = true
		st.Reason = "无 <=asOf 的指数成分快照（禁止泄漏未来快照/用最新成分回填历史）"
		return nil, st, fmt.Errorf("%w: index=%s asOf=%s 无 <=asOf 快照", ErrIndexMembersStale, indexCode, asOf)
	}
	snapDay := normalizePITDate(snap.String)
	st.SnapshotDay = snapDay
	st.StaleDays = d.pitTradingDaysBetween(snapDay, asOf)
	if st.StaleDays > limit {
		st.Degraded = true
		st.Reason = fmt.Sprintf("快照 %s 距 asOf %s 已 %d 个交易日 > maxStaleDays=%d", snapDay, asOf, st.StaleDays, limit)
		return nil, st, fmt.Errorf("%w: index=%s snapshot=%s asOf=%s stale_days=%d max=%d",
			ErrIndexMembersStale, indexCode, snapDay, asOf, st.StaleDays, limit)
	}
	rows, err := d.db.Query(`SELECT stock_code FROM ths_index_members
		WHERE day=? AND index_code=? ORDER BY stock_code`, snapDay, indexCode)
	if err != nil {
		return nil, st, err
	}
	defer rows.Close()
	var out []IndexMember
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, st, err
		}
		out = append(out, IndexMember{
			IndexCode: indexCode, TsCode: code,
			// 快照日只作为 in_date 下界（无法知道真实历史进入日），整指数标 degraded。
			InDate: snapDay, OutDate: "", Weight: 0, Source: "ths_index_members_snapshot",
		})
	}
	if err := rows.Err(); err != nil {
		return nil, st, err
	}
	st.Source = "ths_index_members_snapshot"
	st.Degraded = true
	st.HistoryAvailable = false
	st.MemberCount = len(out)
	st.Reason = "仅有日快照，历史进出不可知（index_members_history_available=false，不得当完整历史成分）"
	return out, st, nil
}

// IndexMembersPIT 查询截至 asOf 的指数成分（PIT）。
func (d *DB) IndexMembersPIT(indexCode, asOf string, maxStaleDays ...int) ([]IndexMember, error) {
	ms, _, err := d.IndexMembersPITWithStatus(indexCode, asOf, maxStaleDays...)
	return ms, err
}

// IndexWeightPIT 查询截至 asOf 最近可用日的显式权重（市值/官方权重）。
// 数据源：index_weight(index_code, trade_date, con_code(或 ts_code), weight)；
// 若无表/无可用权重，再尝试 index_member_pit 中显式 weight>0 的区间行；
// 仍无则返回 ErrIndexWeightUnavailable（绝不返回等权伪权重）。
func (d *DB) IndexWeightPIT(indexCode, asOf string) (map[string]float64, error) {
	indexCode = strings.TrimSpace(indexCode)
	asOf = normalizePITDate(asOf)
	if indexCode == "" || asOf == "" {
		return nil, fmt.Errorf("%w: index_code/asOf 不能为空", ErrIndexWeightUnavailable)
	}
	exists, err := d.tableExists("index_weight")
	if err != nil {
		return nil, err
	}
	if exists {
		codeCol := ""
		for _, cand := range []string{"con_code", "ts_code", "stock_code"} {
			ok, cerr := d.hasColumn("index_weight", cand)
			if cerr != nil {
				return nil, cerr
			}
			if ok {
				codeCol = cand
				break
			}
		}
		if codeCol != "" {
			var day sql.NullString
			if err := d.db.QueryRow(`SELECT MAX(trade_date) FROM index_weight
				WHERE index_code=? AND trade_date != '' AND trade_date <= ?`, indexCode, asOf).Scan(&day); err == nil && day.Valid && day.String != "" {
				rows, err := d.db.Query(fmt.Sprintf(`SELECT %s, weight FROM index_weight
					WHERE index_code=? AND trade_date=? AND weight IS NOT NULL AND weight > 0`, codeCol), indexCode, day.String)
				if err != nil {
					return nil, err
				}
				out := map[string]float64{}
				for rows.Next() {
					var code string
					var w float64
					if err := rows.Scan(&code, &w); err != nil {
						rows.Close()
						return nil, err
					}
					if code != "" && w > 0 {
						out[code] = w
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return nil, err
				}
				rows.Close()
				if len(out) > 0 {
					return out, nil
				}
			}
		}
	}
	// 退路：规范化历史表里的显式权重（仅 weight>0；NULL/0 不算显式权重）。
	if ok, err := d.tableExists("index_member_pit"); err != nil {
		return nil, err
	} else if ok {
		rows, err := d.db.Query(`SELECT ts_code, weight FROM index_member_pit
			WHERE index_code=? AND weight IS NOT NULL AND weight > 0
			  AND (in_date='' OR in_date<=?)
			  AND (out_date='' OR out_date>?)`, indexCode, asOf, asOf)
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for rows.Next() {
			var code string
			var w float64
			if err := rows.Scan(&code, &w); err != nil {
				rows.Close()
				return nil, err
			}
			if code != "" && w > 0 {
				out[code] = w
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("%w: index=%s asOf=%s（无 index_weight 表或无显式权重；禁止等权冒充市值权重）",
		ErrIndexWeightUnavailable, indexCode, asOf)
}
