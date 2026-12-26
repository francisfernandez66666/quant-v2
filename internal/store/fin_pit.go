package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// §5.16 财务 PIT：公告日（ann_date / report_date_ms）截断与同报告期修订选择。
// 约定（测试锁定）：
//   - 披露日当日可得：ann_date <= asOf（含 ==）；
//   - ann_date 为空的行不进入 PIT（计入 MissingAnnRows），绝不猜日期；
//   - 同一 end_date 若有多条公告（修订/更正），取 ann_date 最大且 <= asOf 的一条；
//   - ths_fin_income.report_date_ms 统一按北京时间（cntime.Loc，固定 UTC+8）转 YYYYMMDD；
//     禁止依赖宿主机 time.Local（TZ=UTC 必须得到同一结果）。

// FinPoint 统一财务 PIT 点（fina_indicator 或 ths_fin_income）。
type FinPoint struct {
	EndDate      string             `json:"end_date"`
	AnnDate      string             `json:"ann_date"`
	Source       string             `json:"source"`
	ReportDateMs int64              `json:"report_date_ms,omitempty"`
	Metrics      map[string]float64 `json:"metrics"`
}

// FinPITStats 财务 PIT 统计读数。
type FinPITStats struct {
	TotalRows      int `json:"total_rows"`
	MissingAnnRows int `json:"missing_ann_rows"`
	FutureRows     int `json:"future_rows"`
	IncludedPoints int `json:"included_points"`
}

// finAnnDayFromMS 把 hithink 毫秒时间戳按北京日历转 YYYYMMDD（固定 UTC+8，与宿主时区无关）。
func finAnnDayFromMS(ms int64) string {
	return time.UnixMilli(ms).In(cntime.Loc).Format("20060102")
}

// FinaHistoryPITWithStats 读取 fina_indicator 的 PIT 切片 + 缺失公告日统计。
func (d *DB) FinaHistoryPITWithStats(tsCode, asOf string) ([]FinPoint, FinPITStats, error) {
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		return nil, FinPITStats{}, fmt.Errorf("FinaHistoryPIT: asOf 为空")
	}
	// 按公告日截断并去重同报告期修订：只保留 ann_date <= asOf 的最新一条。
	rows, err := d.db.Query(`SELECT end_date, COALESCE(ann_date,''), COALESCE(ann_date_source,''),
		COALESCE(eps,0), COALESCE(roe,0), COALESCE(roe_waa,0), COALESCE(roa,0), COALESCE(roe_dt,0),
		COALESCE(grossprofit_margin,0), COALESCE(netprofit_margin,0), COALESCE(debt_to_assets,0),
		COALESCE(yoy_or,0), COALESCE(yoy_net_profit,0), COALESCE(or_yoy,0), COALESCE(netprofit_yoy,0)
		FROM fina_indicator WHERE ts_code=? ORDER BY end_date, ann_date`, tsCode)
	if err != nil {
		return nil, FinPITStats{}, err
	}
	defer rows.Close()
	var st FinPITStats
	byEnd := map[string]FinPoint{}
	for rows.Next() {
		var end, ann, src string
		var eps, roe, roeWaa, roa, roeDt, gross, net, debt, yoyOr, yoyNet, orYoy, npYoy float64
		if err := rows.Scan(&end, &ann, &src, &eps, &roe, &roeWaa, &roa, &roeDt,
			&gross, &net, &debt, &yoyOr, &yoyNet, &orYoy, &npYoy); err != nil {
			return nil, st, err
		}
		st.TotalRows++
		end = normalizePITDate(end)
		ann = normalizePITDate(ann)
		if ann == "" {
			st.MissingAnnRows++
			continue
		}
		if ann > asOf {
			st.FutureRows++
			continue
		}
		if end == "" {
			continue
		}
		if src == "" {
			src = "fina_indicator"
		}
		pt := FinPoint{
			EndDate: end, AnnDate: ann, Source: src,
			Metrics: map[string]float64{
				"eps": eps, "roe": roe, "roe_waa": roeWaa, "roa": roa, "roe_dt": roeDt,
				"grossprofit_margin": gross, "netprofit_margin": net, "debt_to_assets": debt,
				"yoy_or": yoyOr, "yoy_net_profit": yoyNet, "or_yoy": orYoy, "netprofit_yoy": npYoy,
			},
		}
		cur, ok := byEnd[end]
		if !ok || pt.AnnDate > cur.AnnDate {
			byEnd[end] = pt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, st, err
	}
	out := make([]FinPoint, 0, len(byEnd))
	for _, pt := range byEnd {
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EndDate != out[j].EndDate {
			return out[i].EndDate < out[j].EndDate
		}
		return out[i].AnnDate < out[j].AnnDate
	})
	st.IncludedPoints = len(out)
	return out, st, nil
}

// FinaHistoryPIT 读取某股票截至 asOf 的财务 PIT 序列（按 end_date 升序）。
func (d *DB) FinaHistoryPIT(tsCode, asOf string) ([]FinPoint, error) {
	pts, _, err := d.FinaHistoryPITWithStats(tsCode, asOf)
	return pts, err
}

// ThsFinIncomePITWithStats 读取 ths_fin_income 的 PIT 切片（report_date_ms 固定 UTC+8 转日）。
func (d *DB) ThsFinIncomePITWithStats(tsCode, asOf string) ([]FinPoint, FinPITStats, error) {
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		return nil, FinPITStats{}, fmt.Errorf("ThsFinIncomePIT: asOf 为空")
	}
	// 同花顺利润表按 report_date_ms（北京时间）截断并选择同报告期最新公告。
	rows, err := d.db.Query(`SELECT period_end, report_date_ms,
		COALESCE(operating_income,0), COALESCE(operating_costs,0), COALESCE(operating_profit,0),
		COALESCE(profit_total,0), COALESCE(net_profit,0), COALESCE(parent_holder_net_profit,0),
		COALESCE(basic_eps,0)
		FROM ths_fin_income WHERE ts_code=? ORDER BY period_end, report_date_ms`, tsCode)
	if err != nil {
		return nil, FinPITStats{}, err
	}
	defer rows.Close()
	var st FinPITStats
	byEnd := map[string]FinPoint{}
	for rows.Next() {
		var end string
		var ms sql.NullInt64
		var opIncome, opCosts, opProfit, profitTotal, netProfit, parentNP, eps float64
		if err := rows.Scan(&end, &ms, &opIncome, &opCosts, &opProfit, &profitTotal,
			&netProfit, &parentNP, &eps); err != nil {
			return nil, st, err
		}
		st.TotalRows++
		if !ms.Valid || ms.Int64 <= 0 {
			st.MissingAnnRows++
			continue
		}
		ann := finAnnDayFromMS(ms.Int64)
		if ann > asOf {
			st.FutureRows++
			continue
		}
		end = normalizePITDate(end)
		if end == "" {
			continue
		}
		pt := FinPoint{
			EndDate: end, AnnDate: ann, Source: "ths_fin_income", ReportDateMs: ms.Int64,
			Metrics: map[string]float64{
				"operating_income": opIncome, "operating_costs": opCosts,
				"operating_profit": opProfit, "profit_total": profitTotal,
				"net_profit": netProfit, "parent_holder_net_profit": parentNP,
				"basic_eps": eps,
			},
		}
		cur, ok := byEnd[end]
		if !ok || pt.AnnDate > cur.AnnDate || (pt.AnnDate == cur.AnnDate && pt.ReportDateMs > cur.ReportDateMs) {
			byEnd[end] = pt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, st, err
	}
	out := make([]FinPoint, 0, len(byEnd))
	for _, pt := range byEnd {
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EndDate != out[j].EndDate {
			return out[i].EndDate < out[j].EndDate
		}
		return out[i].AnnDate < out[j].AnnDate
	})
	st.IncludedPoints = len(out)
	return out, st, nil
}

// ThsFinIncomePIT 读取某股票截至 asOf 的同花顺利润表 PIT 序列。
func (d *DB) ThsFinIncomePIT(tsCode, asOf string) ([]FinPoint, error) {
	pts, _, err := d.ThsFinIncomePITWithStats(tsCode, asOf)
	return pts, err
}

// NormalizeIncomeAnnDate 固定 loader 口径：ann_date 非空用 ann_date，否则用 f_ann_date；
// 两者都空保持空串且 source 为空（调用方计入 missing_ann_rows，不猜日期）。
func NormalizeIncomeAnnDate(annDate, fAnnDate string) (string, string) {
	a := normalizePITDate(annDate)
	if a != "" {
		return a, "ann_date"
	}
	f := normalizePITDate(fAnnDate)
	if f != "" {
		return f, "f_ann_date"
	}
	return "", ""
}

// pitStrVal 把 map 单元格转字符串（兼容 string / []byte / json.Number / 其它）。
func pitStrVal(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []byte:
		return string(t)
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// pitFloatVal 把 map 单元格转 float64（兼容字符串/JSON 数字；无法解析返回 0）。
func pitFloatVal(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case float64:
		return t
	case float32:
		return float64(t)
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f
	default:
		return 0
	}
}

// AnnotateIncomeRowPIT 给单条 loader 行补 ann_date/ann_date_source（就地写 map）。
// 返回 true 表示两者都空（缺公告日，调用方计 missing）。
func AnnotateIncomeRowPIT(row map[string]any) bool {
	if row == nil {
		return true
	}
	date, src := NormalizeIncomeAnnDate(pitStrVal(row["ann_date"]), pitStrVal(row["f_ann_date"]))
	row["ann_date"] = date
	row["ann_date_source"] = src
	return date == ""
}

// AnnotateIncomeRowsPIT 批量标注 loader 行，返回缺公告日行数。
func AnnotateIncomeRowsPIT(rows []map[string]any) int {
	missing := 0
	for _, r := range rows {
		if AnnotateIncomeRowPIT(r) {
			missing++
		}
	}
	return missing
}

// UpsertIncomeRowsPIT 供 Tushare/baostock 财务 loader 使用（在 store_query.go 的 TableColumns/income
// 补列之前由本函数直接带 ann_date/ann_date_source 写库）。返回写入行数、缺公告日行数。
func (d *DB) UpsertIncomeRowsPIT(rows []map[string]any) (int64, int64, error) {
	if len(rows) == 0 {
		return 0, 0, nil
	}
	if err := d.ensurePITSchema(); err != nil {
		return 0, 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO income
		(ts_code, end_date, n_income_attr_p, revenue, total_revenue, ann_date, ann_date_source)
		VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, 0, err
	}
	defer stmt.Close()
	var missing int64
	var written int64
	for _, r := range rows {
		ts := pitStrVal(r["ts_code"])
		end := normalizePITDate(pitStrVal(r["end_date"]))
		if ts == "" || end == "" {
			continue
		}
		if AnnotateIncomeRowPIT(r) {
			missing++
		}
		if _, err := stmt.Exec(ts, end,
			pitFloatVal(r["n_income_attr_p"]), pitFloatVal(r["revenue"]), pitFloatVal(r["total_revenue"]),
			pitStrVal(r["ann_date"]), pitStrVal(r["ann_date_source"])); err != nil {
			return written, missing, fmt.Errorf("store upsert income PIT %s %s: %w", ts, end, err)
		}
		written++
	}
	if err := tx.Commit(); err != nil {
		return 0, missing, err
	}
	return written, missing, nil
}

// IncomeHistoryPIT 读取 income 表截至 asOf 的利润表 PIT 点（ann_date<=asOf，同报告期取最新公告）。
// 缺 ann_date 的旧行不进 PIT（计入 MissingAnnRows），绝不猜测公告日。
func (d *DB) IncomeHistoryPIT(tsCode, asOf string) ([]FinPoint, FinPITStats, error) {
	asOf = normalizePITDate(asOf)
	if asOf == "" {
		return nil, FinPITStats{}, fmt.Errorf("IncomeHistoryPIT: asOf 为空")
	}
	rows, err := d.db.Query(`SELECT end_date, COALESCE(ann_date,''), COALESCE(ann_date_source,''),
		COALESCE(n_income_attr_p,0), COALESCE(revenue,0), COALESCE(total_revenue,0)
		FROM income WHERE ts_code=? ORDER BY end_date, ann_date`, tsCode)
	if err != nil {
		return nil, FinPITStats{}, err
	}
	defer rows.Close()
	var st FinPITStats
	byEnd := map[string]FinPoint{}
	for rows.Next() {
		var end, ann, src string
		var ni, rev, trev float64
		if err := rows.Scan(&end, &ann, &src, &ni, &rev, &trev); err != nil {
			return nil, st, err
		}
		st.TotalRows++
		end = normalizePITDate(end)
		ann = normalizePITDate(ann)
		if ann == "" {
			st.MissingAnnRows++
			continue
		}
		if ann > asOf {
			st.FutureRows++
			continue
		}
		if end == "" {
			continue
		}
		pt := FinPoint{
			EndDate: end, AnnDate: ann, Source: src,
			Metrics: map[string]float64{
				"n_income_attr_p": ni, "revenue": rev, "total_revenue": trev,
			},
		}
		cur, ok := byEnd[end]
		if !ok || pt.AnnDate > cur.AnnDate {
			byEnd[end] = pt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, st, err
	}
	out := make([]FinPoint, 0, len(byEnd))
	for _, pt := range byEnd {
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EndDate != out[j].EndDate {
			return out[i].EndDate < out[j].EndDate
		}
		return out[i].AnnDate < out[j].AnnDate
	})
	st.IncludedPoints = len(out)
	return out, st, nil
}
