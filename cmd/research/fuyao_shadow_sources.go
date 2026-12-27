// fuyao_shadow_sources.go — §FUYAO-SHADOW 只读取数/复权收益/源表装配层。
//
// 纪律：
//  1. 全部 SQL 只读（调用方以 mode=ro&_pragma=query_only(1) 打开），不建表/不迁移；
//  2. 复权优先 ths_daily × ths_adj_factor（窗口内因子缺失/非法按 fail-closed 跳过整票），
//     绝不读取已废弃的 adj_factor；复权表缺失/零覆盖时显式降级 raw close 并留痕；
//  3. 源表缺失/空不阻断报告，降级原因写入 notes，由判定层映射成 abstain/insufficient。
package main

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// ── 只读价格/前瞻收益 ─────────────────────────────────────────────────────────

type fuyaoShadowPriceSeries struct {
	dates     []string
	rawCloses []float64
	adjCloses []float64
}

type fuyaoShadowDayRet struct {
	day     string
	codes   []string
	rets    []float64
	mean    float64
	hasMean bool
}

type fuyaoShadowReturns struct {
	basis      string
	degraded   bool
	series     map[string]*fuyaoShadowPriceSeries
	signalDays []string
	dayRets    []fuyaoShadowDayRet
}

func (r *fuyaoShadowReturns) latestRawClose(code, day string) float64 {
	if r == nil {
		return 0
	}
	s := r.series[code]
	if s == nil || len(s.dates) == 0 {
		return 0
	}
	// dates 升序；取 <= day 的最后一条原始收盘（fcf_yield 市值口径同 pregen daily close）。
	idx := sort.Search(len(s.dates), func(i int) bool { return s.dates[i] > day }) - 1
	if idx < 0 {
		return 0
	}
	v := s.rawCloses[idx]
	if !fuyaoShadowFinite(v) || v <= 0 {
		return 0
	}
	return v
}

func fuyaoShadowPriceEnd(db *sql.DB, to string, horizon int, notes *[]string) string {
	// 优先 trade_cal 精确取 to 之后第 horizon 个开市日；事实表覆盖不到/无日历时用自然日保守外扩。
	hasCal, err := calibTableExists(db, "trade_cal")
	if err != nil {
		fuyaoShadowAddNote(notes, "trade_cal_check_failed:"+err.Error())
	}
	if hasCal {
		rows, err := db.Query(`SELECT cal_date, COALESCE(is_open,0) FROM trade_cal ORDER BY cal_date`)
		if err != nil {
			fuyaoShadowAddNote(notes, "trade_cal_query_failed:"+err.Error())
		} else {
			var openDays []string
			for rows.Next() {
				var d string
				var isOpen int
				if err := rows.Scan(&d, &isOpen); err != nil {
					fuyaoShadowAddNote(notes, "trade_cal_scan_failed:"+err.Error())
					break
				}
				if isOpen == 0 {
					continue
				}
				dc := cntime.CompactDay(d)
				if dc != "" {
					openDays = append(openDays, dc)
				}
			}
			rows.Close()
			sort.Strings(openDays)
			var after []string
			for _, d := range openDays {
				if d > to {
					after = append(after, d)
					if len(after) >= horizon {
						break
					}
				}
			}
			if len(after) >= horizon {
				return after[horizon-1]
			}
		}
	}
	pad := horizon * 10
	if pad < 30 {
		pad = 30
	}
	out := fuyaoShadowAddDays(to, pad)
	if out == "" {
		return to
	}
	return out
}

// fuyaoShadowCode6 归一代码为 PureCode 并校验纯 6 位数字（空/非法返回空串）。
func fuyaoShadowCode6(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	c := store.PureCode(s)
	if len(c) == 6 {
		for i := 0; i < 6; i++ {
			if c[i] < '0' || c[i] > '9' {
				return ""
			}
		}
	}
	return c
}

func fuyaoShadowIntern(pool map[string]string, s string) string {
	if v, ok := pool[s]; ok {
		return v
	}
	pool[s] = s
	return s
}

// loadFuyaoShadowHfqSeries 读 ths_daily LEFT JOIN ths_adj_factor；窗口内任一因子缺失/
// 非正/非有限即整票 fail-closed 跳过（返回 skipped 计数）。绝不查旧 adj_factor。
func loadFuyaoShadowHfqSeries(db *sql.DB, start, end string) (map[string]*fuyaoShadowPriceSeries, int, string) {
	rows, err := db.Query(`SELECT d.ts_code, d.trade_date, d.close, f.factor
		FROM ths_daily d
		LEFT JOIN ths_adj_factor f ON f.ts_code = d.ts_code AND f.trade_date = d.trade_date
		WHERE d.trade_date >= ? AND d.trade_date <= ?
		ORDER BY d.ts_code, d.trade_date`, start, end)
	if err != nil {
		return nil, 0, "ths_daily_query_failed:" + err.Error()
	}
	defer rows.Close()

	// 逐票累计日期/原始收盘/复权价并标记窗口内缺失或非法因子。
	type acc struct {
		dates    []string
		raw      []float64
		adj      []float64
		lastDate string
		invalid  bool
	}
	codePool := map[string]string{}
	datePool := map[string]string{}
	byCode := map[string]*acc{}
	for rows.Next() {
		var codeRaw, dateRaw string
		var closeVal, factorVal sql.NullFloat64
		if err := rows.Scan(&codeRaw, &dateRaw, &closeVal, &factorVal); err != nil {
			return nil, 0, "ths_daily_scan_failed:" + err.Error()
		}
		code := fuyaoShadowIntern(codePool, fuyaoShadowCode6(codeRaw))
		date := fuyaoShadowIntern(datePool, cntime.CompactDay(dateRaw))
		if code == "" || date == "" {
			continue
		}
		a := byCode[code]
		if a == nil {
			a = &acc{}
			byCode[code] = a
		}
		if date == a.lastDate {
			continue
		}
		a.lastDate = date
		a.dates = append(a.dates, date)
		cv := closeVal.Float64
		fv := factorVal.Float64
		if !closeVal.Valid || !factorVal.Valid || !fuyaoShadowFinite(cv) || cv <= 0 ||
			!fuyaoShadowFinite(fv) || fv <= 0 {
			a.invalid = true
			a.raw = append(a.raw, 0)
			a.adj = append(a.adj, 0)
			continue
		}
		a.raw = append(a.raw, cv)
		a.adj = append(a.adj, cv*fv)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, "ths_daily_rows_failed:" + err.Error()
	}
	out := make(map[string]*fuyaoShadowPriceSeries, len(byCode))
	skipped := 0
	for code, a := range byCode {
		if a.invalid || len(a.dates) == 0 {
			skipped++
			continue
		}
		out[code] = &fuyaoShadowPriceSeries{dates: a.dates, rawCloses: a.raw, adjCloses: a.adj}
	}
	return out, skipped, ""
}

// loadFuyaoShadowRawSeries 降级路径：daily（优先）或 ths_daily 原始收盘。
func loadFuyaoShadowRawSeries(db *sql.DB, table, start, end string) (map[string]*fuyaoShadowPriceSeries, int, string) {
	rows, err := db.Query(`SELECT ts_code, trade_date, close FROM `+table+`
		WHERE trade_date >= ? AND trade_date <= ? ORDER BY ts_code, trade_date`, start, end)
	if err != nil {
		return nil, 0, table + "_query_failed:" + err.Error()
	}
	defer rows.Close()
	type acc struct {
		dates    []string
		raw      []float64
		lastDate string
		invalid  bool
	}
	codePool := map[string]string{}
	datePool := map[string]string{}
	byCode := map[string]*acc{}
	for rows.Next() {
		var codeRaw, dateRaw string
		var closeVal sql.NullFloat64
		if err := rows.Scan(&codeRaw, &dateRaw, &closeVal); err != nil {
			return nil, 0, table + "_scan_failed:" + err.Error()
		}
		code := fuyaoShadowIntern(codePool, fuyaoShadowCode6(codeRaw))
		date := fuyaoShadowIntern(datePool, cntime.CompactDay(dateRaw))
		if code == "" || date == "" {
			continue
		}
		a := byCode[code]
		if a == nil {
			a = &acc{}
			byCode[code] = a
		}
		if date == a.lastDate {
			continue
		}
		a.lastDate = date
		a.dates = append(a.dates, date)
		cv := closeVal.Float64
		if !closeVal.Valid || !fuyaoShadowFinite(cv) || cv <= 0 {
			a.invalid = true
			a.raw = append(a.raw, 0)
			continue
		}
		a.raw = append(a.raw, cv)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, table + "_rows_failed:" + err.Error()
	}
	out := make(map[string]*fuyaoShadowPriceSeries, len(byCode))
	skipped := 0
	for code, a := range byCode {
		if a.invalid || len(a.dates) == 0 {
			skipped++
			continue
		}
		// 原始路径 adjCloses 与 rawCloses 同值；本身已标记 degraded。
		out[code] = &fuyaoShadowPriceSeries{dates: a.dates, rawCloses: a.raw, adjCloses: a.raw}
	}
	return out, skipped, ""
}

func loadFuyaoShadowReturns(db *sql.DB, from, to string, horizon int, notes *[]string) *fuyaoShadowReturns {
	res := &fuyaoShadowReturns{basis: "unavailable_degraded", degraded: true}
	priceEnd := fuyaoShadowPriceEnd(db, to, horizon, notes)

	// 检查 THS 日线与复权表是否同时可用；任一缺失走显式降级路径并留痕。
	hasThs, err := calibTableExists(db, "ths_daily")
	if err != nil {
		fuyaoShadowAddNote(notes, "ths_daily_check_failed:"+err.Error())
	}
	hasAdj, err := calibTableExists(db, "ths_adj_factor")
	if err != nil {
		fuyaoShadowAddNote(notes, "ths_adj_factor_check_failed:"+err.Error())
	}
	if hasThs && hasAdj {
		series, skipped, qerr := loadFuyaoShadowHfqSeries(db, from, priceEnd)
		if qerr != "" {
			fuyaoShadowAddNote(notes, "hfq_returns_unavailable:"+qerr)
		} else if len(series) == 0 {
			fuyaoShadowAddNote(notes, "hfq_returns_zero_coverage_degrade")
		} else {
			res.basis = "ths_hfq"
			res.degraded = false
			res.series = series
			if skipped > 0 {
				fuyaoShadowAddNote(notes, fmt.Sprintf("hfq_factor_missing_or_invalid_skipped_codes=%d", skipped))
			}
		}
	} else {
		if !hasThs {
			fuyaoShadowAddNote(notes, "missing_source_table:ths_daily")
		}
		if !hasAdj {
			fuyaoShadowAddNote(notes, "missing_source_table:ths_adj_factor")
		}
	}

	// 复权不可用/零覆盖：优先降级 daily 原始收盘，再退 ths_daily 原始收盘并标记 degraded。
	if len(res.series) == 0 {
		hasDaily, err := calibTableExists(db, "daily")
		if err != nil {
			fuyaoShadowAddNote(notes, "daily_check_failed:"+err.Error())
		}
		if hasDaily {
			series, skipped, qerr := loadFuyaoShadowRawSeries(db, "daily", from, priceEnd)
			if qerr != "" {
				fuyaoShadowAddNote(notes, "daily_raw_returns_unavailable:"+qerr)
			} else if len(series) > 0 {
				res.basis = "daily_raw_degraded"
				res.degraded = true
				res.series = series
				if skipped > 0 {
					fuyaoShadowAddNote(notes, fmt.Sprintf("daily_raw_invalid_skipped_codes=%d", skipped))
				}
				fuyaoShadowAddNote(notes, "returns_basis_degraded:daily_raw (hfq unavailable; factor verdict capped at watch)")
			}
		}
	}
	if len(res.series) == 0 && hasThs {
		series, skipped, qerr := loadFuyaoShadowRawSeries(db, "ths_daily", from, priceEnd)
		if qerr != "" {
			fuyaoShadowAddNote(notes, "ths_daily_raw_returns_unavailable:"+qerr)
		} else if len(series) > 0 {
			res.basis = "ths_daily_raw_degraded"
			res.degraded = true
			res.series = series
			if skipped > 0 {
				fuyaoShadowAddNote(notes, fmt.Sprintf("ths_daily_raw_invalid_skipped_codes=%d", skipped))
			}
			fuyaoShadowAddNote(notes, "returns_basis_degraded:ths_daily_raw (hfq unavailable; factor verdict capped at watch)")
		}
	}
	if len(res.series) == 0 {
		fuyaoShadowAddNote(notes, "returns_unavailable:no_ths_daily_or_daily")
		return res
	}

	// 信号日 = 价格序列在 [from,to] 内出现过的日期并集（按升序）；前瞻收益按该票自身
	// 交易日序列前进 horizon 根（t → t+h 复权收盘），缺尾/非法跳过该票该日。
	daySet := map[string]struct{}{}
	for _, s := range res.series {
		for _, d := range s.dates {
			if d >= from && d <= to {
				daySet[d] = struct{}{}
			}
		}
	}
	days := make([]string, 0, len(daySet))
	for d := range daySet {
		days = append(days, d)
	}
	sort.Strings(days)
	res.signalDays = days
	dayRets := make([]fuyaoShadowDayRet, len(days))
	idxByDay := make(map[string]int, len(days))
	for i, d := range days {
		dayRets[i].day = d
		idxByDay[d] = i
	}
	codes := make([]string, 0, len(res.series))
	for c := range res.series {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, code := range codes {
		s := res.series[code]
		for i, d := range s.dates {
			j, ok := idxByDay[d]
			if !ok || i+horizon >= len(s.dates) {
				continue
			}
			p0 := s.adjCloses[i]
			p1 := s.adjCloses[i+horizon]
			if !fuyaoShadowFinite(p0) || !fuyaoShadowFinite(p1) || p0 <= 0 || p1 <= 0 {
				continue
			}
			r := p1/p0 - 1
			if !fuyaoShadowFinite(r) {
				continue
			}
			dayRets[j].codes = append(dayRets[j].codes, code)
			dayRets[j].rets = append(dayRets[j].rets, r)
		}
	}
	for i := range dayRets {
		if len(dayRets[i].rets) == 0 {
			continue
		}
		sum := 0.0
		for _, r := range dayRets[i].rets {
			sum += r
		}
		dayRets[i].mean = sum / float64(len(dayRets[i].rets))
		dayRets[i].hasMean = fuyaoShadowFinite(dayRets[i].mean)
	}
	res.dayRets = dayRets
	return res
}

// ── 财务 PIT 三表 ─────────────────────────────────────────────────────────────

type fuyaoShadowIncomeRow struct {
	ReportDateMs sql.NullInt64
	OpInc        sql.NullFloat64
	OpCost       sql.NullFloat64
	Rd           sql.NullFloat64
	NetProfit    sql.NullFloat64
}

type fuyaoShadowBalanceRow struct {
	ReportDateMs sql.NullInt64
	AssetsTotal  sql.NullFloat64
	TotalDebt    sql.NullFloat64
	Equity       sql.NullFloat64
}

type fuyaoShadowCashflowRow struct {
	ReportDateMs sql.NullInt64
	CfNet        sql.NullFloat64
	PayFixed     sql.NullFloat64
}

type fuyaoShadowFinPeriod struct {
	PeriodEnd string
	ReportMs  sql.NullInt64
	HasInc    bool
	Inc       fuyaoShadowIncomeRow
	HasBal    bool
	Bal       fuyaoShadowBalanceRow
	HasCsh    bool
	Csh       fuyaoShadowCashflowRow
}

func fuyaoShadowMsToBeijingDay(ms sql.NullInt64) string {
	if !ms.Valid || ms.Int64 <= 0 {
		return ""
	}
	return time.UnixMilli(ms.Int64).In(cntime.Loc).Format("20060102")
}

// pruneFuyaoShadowFinMap 每票仅保留最新 20 个报告期（按 period_end 降序），控制内存占用。
func pruneFuyaoShadowFinMap[T any](m map[string]map[string]T) {
	for code, periods := range m {
		if len(periods) <= 20 {
			continue
		}
		keys := make([]string, 0, len(periods))
		for pe := range periods {
			keys = append(keys, pe)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(keys)))
		keep := make(map[string]T, 20)
		for _, pe := range keys[:20] {
			keep[pe] = periods[pe]
		}
		m[code] = keep
	}
}

func loadFuyaoShadowFinTableExists(db *sql.DB, table string, notes *[]string) bool {
	ok, err := calibTableExists(db, table)
	if err != nil {
		fuyaoShadowAddNote(notes, table+"_check_failed:"+err.Error())
		return false
	}
	if !ok {
		fuyaoShadowAddNote(notes, "missing_source_table:"+table)
	}
	return ok
}

func loadFuyaoShadowFinByCode(db *sql.DB, notes *[]string) (map[string][]fuyaoShadowFinPeriod, string, string, string) {
	incRows := map[string]map[string]fuyaoShadowIncomeRow{}
	balRows := map[string]map[string]fuyaoShadowBalanceRow{}
	cshRows := map[string]map[string]fuyaoShadowCashflowRow{}
	incMissing, balMissing, cshMissing := "", "", ""

	// 装载利润表：只读扫描并规范化代码/报告期，失败记 missing。
	if loadFuyaoShadowFinTableExists(db, "ths_fin_income", notes) {
		rows, err := db.Query(`SELECT ts_code, period_end, report_date_ms, operating_income,
			operating_costs, research_and_development_expenses, net_profit FROM ths_fin_income`)
		if err != nil {
			incMissing = "ths_fin_income_query_failed"
			fuyaoShadowAddNote(notes, incMissing+":"+err.Error())
		} else {
			bad := false
			for rows.Next() {
				var codeRaw, peRaw string
				var row fuyaoShadowIncomeRow
				if err := rows.Scan(&codeRaw, &peRaw, &row.ReportDateMs, &row.OpInc, &row.OpCost, &row.Rd, &row.NetProfit); err != nil {
					bad = true
					incMissing = "ths_fin_income_scan_failed"
					fuyaoShadowAddNote(notes, incMissing+":"+err.Error())
					break
				}
				code := fuyaoShadowCode6(codeRaw)
				pe := cntime.CompactDay(peRaw)
				if code == "" || pe == "" {
					continue
				}
				if incRows[code] == nil {
					incRows[code] = map[string]fuyaoShadowIncomeRow{}
				}
				incRows[code][pe] = row
			}
			if !bad {
				if err := rows.Err(); err != nil {
					incMissing = "ths_fin_income_rows_failed"
					fuyaoShadowAddNote(notes, incMissing+":"+err.Error())
				}
			}
			rows.Close()
			if incMissing == "" {
				pruneFuyaoShadowFinMap(incRows)
			}
		}
	} else {
		incMissing = "ths_fin_income"
	}

	// 装载资产负债表：读取资产/负债/权益字段，供 debt_ratio、equity_multiplier 与 accruals。
	if loadFuyaoShadowFinTableExists(db, "ths_fin_balance", notes) {
		rows, err := db.Query(`SELECT ts_code, period_end, report_date_ms, assets_total,
			total_debt, holder_equity_total FROM ths_fin_balance`)
		if err != nil {
			balMissing = "ths_fin_balance_query_failed"
			fuyaoShadowAddNote(notes, balMissing+":"+err.Error())
		} else {
			bad := false
			for rows.Next() {
				var codeRaw, peRaw string
				var row fuyaoShadowBalanceRow
				if err := rows.Scan(&codeRaw, &peRaw, &row.ReportDateMs, &row.AssetsTotal, &row.TotalDebt, &row.Equity); err != nil {
					bad = true
					balMissing = "ths_fin_balance_scan_failed"
					fuyaoShadowAddNote(notes, balMissing+":"+err.Error())
					break
				}
				code := fuyaoShadowCode6(codeRaw)
				pe := cntime.CompactDay(peRaw)
				if code == "" || pe == "" {
					continue
				}
				if balRows[code] == nil {
					balRows[code] = map[string]fuyaoShadowBalanceRow{}
				}
				balRows[code][pe] = row
			}
			if !bad {
				if err := rows.Err(); err != nil {
					balMissing = "ths_fin_balance_rows_failed"
					fuyaoShadowAddNote(notes, balMissing+":"+err.Error())
				}
			}
			rows.Close()
			if balMissing == "" {
				pruneFuyaoShadowFinMap(balRows)
			}
		}
	} else {
		balMissing = "ths_fin_balance"
	}

	// 装载现金流量表：读取经营现金流与购建固定资产支出，供 fcf、fcf_yield 与 accruals。
	if loadFuyaoShadowFinTableExists(db, "ths_fin_cashflow", notes) {
		rows, err := db.Query(`SELECT ts_code, period_end, report_date_ms, act_cash_flow_net,
			pay_fixed_assets_etc_cash FROM ths_fin_cashflow`)
		if err != nil {
			cshMissing = "ths_fin_cashflow_query_failed"
			fuyaoShadowAddNote(notes, cshMissing+":"+err.Error())
		} else {
			bad := false
			for rows.Next() {
				var codeRaw, peRaw string
				var row fuyaoShadowCashflowRow
				if err := rows.Scan(&codeRaw, &peRaw, &row.ReportDateMs, &row.CfNet, &row.PayFixed); err != nil {
					bad = true
					cshMissing = "ths_fin_cashflow_scan_failed"
					fuyaoShadowAddNote(notes, cshMissing+":"+err.Error())
					break
				}
				code := fuyaoShadowCode6(codeRaw)
				pe := cntime.CompactDay(peRaw)
				if code == "" || pe == "" {
					continue
				}
				if cshRows[code] == nil {
					cshRows[code] = map[string]fuyaoShadowCashflowRow{}
				}
				cshRows[code][pe] = row
			}
			if !bad {
				if err := rows.Err(); err != nil {
					cshMissing = "ths_fin_cashflow_rows_failed"
					fuyaoShadowAddNote(notes, cshMissing+":"+err.Error())
				}
			}
			rows.Close()
			if cshMissing == "" {
				pruneFuyaoShadowFinMap(cshRows)
			}
		}
	} else {
		cshMissing = "ths_fin_cashflow"
	}

	// 合并三表股票集合与报告期集合，按 period_end 降序装配每票的 PIT 报告期列表。
	codeSet := map[string]struct{}{}
	for code := range incRows {
		codeSet[code] = struct{}{}
	}
	for code := range balRows {
		codeSet[code] = struct{}{}
	}
	for code := range cshRows {
		codeSet[code] = struct{}{}
	}
	byCode := make(map[string][]fuyaoShadowFinPeriod, len(codeSet))
	for code := range codeSet {
		periodSet := map[string]struct{}{}
		for pe := range incRows[code] {
			periodSet[pe] = struct{}{}
		}
		for pe := range balRows[code] {
			periodSet[pe] = struct{}{}
		}
		for pe := range cshRows[code] {
			periodSet[pe] = struct{}{}
		}
		pes := make([]string, 0, len(periodSet))
		for pe := range periodSet {
			pes = append(pes, pe)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(pes)))
		list := make([]fuyaoShadowFinPeriod, 0, len(pes))
		for _, pe := range pes {
			fp := fuyaoShadowFinPeriod{PeriodEnd: pe}
			if row, ok := incRows[code][pe]; ok {
				fp.HasInc = true
				fp.Inc = row
				if !fp.ReportMs.Valid && row.ReportDateMs.Valid {
					fp.ReportMs = row.ReportDateMs
				}
			}
			if row, ok := balRows[code][pe]; ok {
				fp.HasBal = true
				fp.Bal = row
				if !fp.ReportMs.Valid && row.ReportDateMs.Valid {
					fp.ReportMs = row.ReportDateMs
				}
			}
			if row, ok := cshRows[code][pe]; ok {
				fp.HasCsh = true
				fp.Csh = row
				if !fp.ReportMs.Valid && row.ReportDateMs.Valid {
					fp.ReportMs = row.ReportDateMs
				}
			}
			list = append(list, fp)
		}
		byCode[code] = list
	}
	return byCode, incMissing, balMissing, cshMissing
}

// fuyaoShadowFinPick 对齐 pregen _fuyao_fin_pit：period_end 降序找首个披露日
// 严格晚于期末且 <= 信号日 t 的可见报告期（report_date_ms 固定 UTC+8 转日）。
func fuyaoShadowFinPick(periods []fuyaoShadowFinPeriod, day string) *fuyaoShadowFinPeriod {
	for i := range periods {
		p := &periods[i]
		disc := fuyaoShadowMsToBeijingDay(p.ReportMs)
		if disc == "" || disc <= p.PeriodEnd || disc > day {
			continue
		}
		return p
	}
	return nil
}

// fuyaoShadowFinValues 按 PIT 报告期计算 8 个财务字段并做 6 位小数舍入；输入缺失则字段缺席。
func fuyaoShadowFinValues(p *fuyaoShadowFinPeriod, shares, closeVal float64) map[string]float64 {
	out := map[string]float64{}
	if p == nil {
		return out
	}
	if p.HasInc {
		inc := p.Inc
		if inc.Rd.Valid && inc.OpInc.Valid && inc.OpInc.Float64 != 0 {
			out["rd_ratio"] = fuyaoShadowRound6(inc.Rd.Float64 / inc.OpInc.Float64)
		}
		if inc.OpInc.Valid && inc.OpInc.Float64 != 0 && inc.OpCost.Valid {
			out["gross_margin_q"] = fuyaoShadowRound6((inc.OpInc.Float64 - inc.OpCost.Float64) / inc.OpInc.Float64)
		}
		if inc.OpInc.Valid && inc.OpInc.Float64 != 0 && inc.NetProfit.Valid {
			out["net_margin_q"] = fuyaoShadowRound6(inc.NetProfit.Float64 / inc.OpInc.Float64)
		}
	}
	if p.HasBal {
		bal := p.Bal
		if bal.AssetsTotal.Valid && bal.AssetsTotal.Float64 != 0 && bal.TotalDebt.Valid {
			out["debt_ratio"] = fuyaoShadowRound6(bal.TotalDebt.Float64 / bal.AssetsTotal.Float64)
		}
		if bal.AssetsTotal.Valid && bal.AssetsTotal.Float64 != 0 && bal.Equity.Valid && bal.Equity.Float64 != 0 {
			out["equity_multiplier"] = fuyaoShadowRound6(bal.AssetsTotal.Float64 / bal.Equity.Float64)
		}
	}
	if p.HasCsh {
		csh := p.Csh
		if csh.CfNet.Valid && csh.PayFixed.Valid {
			fcf := csh.CfNet.Float64 - csh.PayFixed.Float64
			out["fcf"] = fuyaoShadowRound6(fcf)
			if shares > 0 && closeVal > 0 {
				cap := shares * closeVal
				if cap > 0 {
					out["fcf_yield"] = fuyaoShadowRound6(fcf / cap)
				}
			}
		}
	}
	if p.HasInc && p.HasBal && p.HasCsh &&
		p.Inc.NetProfit.Valid && p.Csh.CfNet.Valid && p.Bal.AssetsTotal.Valid && p.Bal.AssetsTotal.Float64 != 0 {
		out["accruals"] = fuyaoShadowRound6((p.Inc.NetProfit.Float64 - p.Csh.CfNet.Float64) / p.Bal.AssetsTotal.Float64)
	}
	return out
}

// ── 股本（fcf_yield 分母）────────────────────────────────────────────────────

type fuyaoShadowSharePoint struct {
	Day   string
	Value float64
}

// fuyaoShadowLoadShares 读取股本序列：stock_float_share_daily 优先，daily_basic.float_share(万股) 兜底。
func fuyaoShadowLoadShares(db *sql.DB, from, to string, notes *[]string) (map[string][]fuyaoShadowSharePoint, map[string][]fuyaoShadowSharePoint) {
	primary := map[string][]fuyaoShadowSharePoint{}
	secondary := map[string][]fuyaoShadowSharePoint{}
	start := fuyaoShadowAddDays(from, -90)
	if start == "" {
		start = from
	}
	if ok, err := calibTableExists(db, "stock_float_share_daily"); err == nil && ok {
		rows, err := db.Query(`SELECT ts_code, trade_date, float_share FROM stock_float_share_daily
			WHERE trade_date >= ? AND trade_date <= ? ORDER BY ts_code, trade_date`, start, to)
		if err != nil {
			fuyaoShadowAddNote(notes, "stock_float_share_daily_query_failed:"+err.Error())
		} else {
			for rows.Next() {
				var codeRaw, dayRaw string
				var v sql.NullFloat64
				if err := rows.Scan(&codeRaw, &dayRaw, &v); err != nil {
					fuyaoShadowAddNote(notes, "stock_float_share_daily_scan_failed:"+err.Error())
					break
				}
				code := fuyaoShadowCode6(codeRaw)
				day := cntime.CompactDay(dayRaw)
				if code == "" || day == "" || !v.Valid || !fuyaoShadowFinite(v.Float64) || v.Float64 <= 0 {
					continue
				}
				primary[code] = append(primary[code], fuyaoShadowSharePoint{Day: day, Value: v.Float64})
			}
			rows.Close()
		}
	} else if err != nil {
		fuyaoShadowAddNote(notes, "stock_float_share_daily_check_failed:"+err.Error())
	}
	if ok, err := calibTableExists(db, "daily_basic"); err == nil && ok {
		rows, err := db.Query(`SELECT ts_code, trade_date, float_share FROM daily_basic
			WHERE trade_date >= ? AND trade_date <= ? AND float_share IS NOT NULL
			ORDER BY ts_code, trade_date`, start, to)
		if err != nil {
			fuyaoShadowAddNote(notes, "daily_basic_query_failed:"+err.Error())
		} else {
			for rows.Next() {
				var codeRaw, dayRaw string
				var v sql.NullFloat64
				if err := rows.Scan(&codeRaw, &dayRaw, &v); err != nil {
					fuyaoShadowAddNote(notes, "daily_basic_scan_failed:"+err.Error())
					break
				}
				code := fuyaoShadowCode6(codeRaw)
				day := cntime.CompactDay(dayRaw)
				if code == "" || day == "" || !v.Valid || !fuyaoShadowFinite(v.Float64) || v.Float64 <= 0 {
					continue
				}
				// daily_basic.float_share 单位为万股，统一换算为股与 stock_float_share_daily 同尺度。
				secondary[code] = append(secondary[code], fuyaoShadowSharePoint{Day: day, Value: v.Float64 * 10000})
			}
			rows.Close()
		}
	} else if err != nil {
		fuyaoShadowAddNote(notes, "daily_basic_check_failed:"+err.Error())
	}
	sortShares := func(m map[string][]fuyaoShadowSharePoint) {
		for code, pts := range m {
			sort.Slice(pts, func(i, j int) bool { return pts[i].Day < pts[j].Day })
			m[code] = pts
		}
	}
	sortShares(primary)
	sortShares(secondary)
	return primary, secondary
}

func fuyaoShadowShareLookup(pts []fuyaoShadowSharePoint, day string) (float64, bool) {
	if len(pts) == 0 {
		return 0, false
	}
	idx := sort.Search(len(pts), func(i int) bool { return pts[i].Day > day }) - 1
	if idx < 0 {
		return 0, false
	}
	// 最新一行无效不回退到更早旧值（避免陈旧股本冒充当日口径）。
	v := pts[idx].Value
	if !fuyaoShadowFinite(v) || v <= 0 {
		return 0, false
	}
	return v, true
}

func fuyaoShadowSharesAt(primary, secondary map[string][]fuyaoShadowSharePoint, code, day string) float64 {
	if v, ok := fuyaoShadowShareLookup(primary[code], day); ok {
		return v
	}
	if v, ok := fuyaoShadowShareLookup(secondary[code], day); ok {
		return v
	}
	return 0
}

// ── 新闻/热榜快照 ─────────────────────────────────────────────────────────────

type fuyaoShadowNewsRow struct {
	Notice sql.NullInt64
	Flash  sql.NullInt64
	Neg    sql.NullInt64
}

type fuyaoShadowHotRow struct {
	Rank       int64
	RankChange sql.NullInt64
}

// loadFuyaoShadowNews 读取新闻日快照（day 范围+年龄窗由调用方回溯），建 day→code 索引。
func loadFuyaoShadowNews(db *sql.DB, from, to string, maxAge int, notes *[]string) (map[string]map[string]fuyaoShadowNewsRow, []string, string) {
	exists, err := calibTableExists(db, "ths_stock_news_daily")
	if err != nil {
		return nil, nil, "ths_stock_news_daily_check_failed"
	}
	if !exists {
		fuyaoShadowAddNote(notes, "missing_source_table:ths_stock_news_daily")
		return nil, nil, "ths_stock_news_daily"
	}
	if maxAge <= 0 {
		fuyaoShadowAddNote(notes, "news_source_disabled:fuyao_news_max_age_days<=0")
		return nil, nil, "fuyao_news_max_age_days=0"
	}
	start := fuyaoShadowAddDays(from, -(maxAge + 7))
	if start == "" {
		start = from
	}
	rows, err := db.Query(`SELECT day, ts_code, notice_cnt, flash_cnt, neg_cnt FROM ths_stock_news_daily
		WHERE day >= ? AND day <= ? ORDER BY day, ts_code`, start, to)
	if err != nil {
		fuyaoShadowAddNote(notes, "ths_stock_news_daily_query_failed:"+err.Error())
		return nil, nil, "ths_stock_news_daily_query_failed"
	}
	defer rows.Close()
	byDay := map[string]map[string]fuyaoShadowNewsRow{}
	for rows.Next() {
		var dayRaw, codeRaw string
		var row fuyaoShadowNewsRow
		if err := rows.Scan(&dayRaw, &codeRaw, &row.Notice, &row.Flash, &row.Neg); err != nil {
			fuyaoShadowAddNote(notes, "ths_stock_news_daily_scan_failed:"+err.Error())
			return nil, nil, "ths_stock_news_daily_scan_failed"
		}
		day := cntime.CompactDay(dayRaw)
		code := fuyaoShadowCode6(codeRaw)
		if day == "" || code == "" {
			continue
		}
		if byDay[day] == nil {
			byDay[day] = map[string]fuyaoShadowNewsRow{}
		}
		byDay[day][code] = row
	}
	if err := rows.Err(); err != nil {
		fuyaoShadowAddNote(notes, "ths_stock_news_daily_rows_failed:"+err.Error())
		return nil, nil, "ths_stock_news_daily_rows_failed"
	}
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	return byDay, days, ""
}

// loadFuyaoShadowHotlist 读取热榜日快照并按来源优先级（hot24>skyrocket_day>history）取每票每行。
func loadFuyaoShadowHotlist(db *sql.DB, from, to string, maxAge int, notes *[]string) (map[string]map[string]fuyaoShadowHotRow, []string, string) {
	exists, err := calibTableExists(db, "ths_hot_rank_daily")
	if err != nil {
		return nil, nil, "ths_hot_rank_daily_check_failed"
	}
	if !exists {
		fuyaoShadowAddNote(notes, "missing_source_table:ths_hot_rank_daily")
		return nil, nil, "ths_hot_rank_daily"
	}
	if maxAge <= 0 {
		fuyaoShadowAddNote(notes, "hotlist_source_disabled:fuyao_hotlist_max_age_days<=0")
		return nil, nil, "fuyao_hotlist_max_age_days=0"
	}
	start := fuyaoShadowAddDays(from, -(maxAge + 7))
	if start == "" {
		start = from
	}
	rows, err := db.Query(`SELECT day, ts_code, source, rank, rank_change FROM ths_hot_rank_daily
		WHERE day >= ? AND day <= ? AND source IN ('hot24','skyrocket_day','history')
		ORDER BY day, ts_code, source`, start, to)
	if err != nil {
		fuyaoShadowAddNote(notes, "ths_hot_rank_daily_query_failed:"+err.Error())
		return nil, nil, "ths_hot_rank_daily_query_failed"
	}
	defer rows.Close()
	priority := map[string]int{"hot24": 0, "skyrocket_day": 1, "history": 2}
	type picked struct {
		key int
		src string
		row fuyaoShadowHotRow
	}
	best := map[string]map[string]picked{}
	for rows.Next() {
		var dayRaw, codeRaw, source string
		var rank, rankChange sql.NullInt64
		if err := rows.Scan(&dayRaw, &codeRaw, &source, &rank, &rankChange); err != nil {
			fuyaoShadowAddNote(notes, "ths_hot_rank_daily_scan_failed:"+err.Error())
			return nil, nil, "ths_hot_rank_daily_scan_failed"
		}
		day := cntime.CompactDay(dayRaw)
		code := fuyaoShadowCode6(codeRaw)
		if day == "" || code == "" || !rank.Valid {
			continue
		}
		p, ok := priority[source]
		if !ok {
			continue
		}
		if best[day] == nil {
			best[day] = map[string]picked{}
		}
		cur, exists := best[day][code]
		if exists && (p > cur.key || (p == cur.key && source >= cur.src)) {
			continue
		}
		best[day][code] = picked{key: p, src: source, row: fuyaoShadowHotRow{Rank: rank.Int64, RankChange: rankChange}}
	}
	if err := rows.Err(); err != nil {
		fuyaoShadowAddNote(notes, "ths_hot_rank_daily_rows_failed:"+err.Error())
		return nil, nil, "ths_hot_rank_daily_rows_failed"
	}
	byDay := make(map[string]map[string]fuyaoShadowHotRow, len(best))
	for d, m := range best {
		byDay[d] = make(map[string]fuyaoShadowHotRow, len(m))
		for c, p := range m {
			byDay[d][c] = p.row
		}
	}
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	return byDay, days, ""
}

func fuyaoShadowLatestDayIndex(days []string, day string) int {
	return sort.Search(len(days), func(i int) bool { return days[i] > day }) - 1
}

// fuyaoShadowNewsAt 取不晚于 day 的最近快照；快照年龄超过 maxAge 或早于信号日则返回 false。
func fuyaoShadowNewsAt(days []string, byDay map[string]map[string]fuyaoShadowNewsRow, day string, maxAge int) (map[string]fuyaoShadowNewsRow, bool) {
	idx := fuyaoShadowLatestDayIndex(days, day)
	if idx < 0 {
		return nil, false
	}
	snap := days[idx]
	age, ok := fuyaoShadowDayDiff(snap, day)
	if !ok || age < 0 || age > maxAge {
		return nil, false
	}
	m := byDay[snap]
	if len(m) == 0 {
		return nil, false
	}
	return m, true
}

// fuyaoShadowHotAt 取不晚于 day 的最近热榜快照；快照年龄超过 maxAge 或早于信号日则返回 false。
func fuyaoShadowHotAt(days []string, byDay map[string]map[string]fuyaoShadowHotRow, day string, maxAge int) (map[string]fuyaoShadowHotRow, bool) {
	idx := fuyaoShadowLatestDayIndex(days, day)
	if idx < 0 {
		return nil, false
	}
	snap := days[idx]
	age, ok := fuyaoShadowDayDiff(snap, day)
	if !ok || age < 0 || age > maxAge {
		return nil, false
	}
	m := byDay[snap]
	if len(m) == 0 {
		return nil, false
	}
	return m, true
}

// ── 涨停统计（市场情绪历史）──────────────────────────────────────────────────

type fuyaoShadowLimitRow struct {
	Day      string
	SealRate sql.NullFloat64
	PromoTwo sql.NullFloat64
	Promo3   sql.NullFloat64
}

// loadFuyaoShadowLimitStats 读取涨停统计历史（trade_date<=to），按日去重升序返回。
func loadFuyaoShadowLimitStats(db *sql.DB, to string, notes *[]string) ([]fuyaoShadowLimitRow, string) {
	exists, err := calibTableExists(db, "ths_limit_up_stats_daily")
	if err != nil {
		return nil, "ths_limit_up_stats_daily_check_failed"
	}
	if !exists {
		fuyaoShadowAddNote(notes, "missing_source_table:ths_limit_up_stats_daily")
		return nil, "ths_limit_up_stats_daily"
	}
	rows, err := db.Query(`SELECT trade_date, seal_rate, promo_two, promo_three
		FROM ths_limit_up_stats_daily WHERE trade_date <= ? ORDER BY trade_date`, to)
	if err != nil {
		fuyaoShadowAddNote(notes, "ths_limit_up_stats_daily_query_failed:"+err.Error())
		return nil, "ths_limit_up_stats_daily_query_failed"
	}
	defer rows.Close()
	var out []fuyaoShadowLimitRow
	seen := map[string]struct{}{}
	for rows.Next() {
		var dayRaw string
		var row fuyaoShadowLimitRow
		if err := rows.Scan(&dayRaw, &row.SealRate, &row.PromoTwo, &row.Promo3); err != nil {
			fuyaoShadowAddNote(notes, "ths_limit_up_stats_daily_scan_failed:"+err.Error())
			return nil, "ths_limit_up_stats_daily_scan_failed"
		}
		day := cntime.CompactDay(dayRaw)
		if day == "" {
			continue
		}
		if _, dup := seen[day]; dup {
			continue
		}
		seen[day] = struct{}{}
		row.Day = day
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		fuyaoShadowAddNote(notes, "ths_limit_up_stats_daily_rows_failed:"+err.Error())
		return nil, "ths_limit_up_stats_daily_rows_failed"
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return out, ""
}

// fuyaoShadowLimitWindow 取 trade_date<=day 最近 lookback 行，逐列去空不补 0，并保留最新 seal_rate。
func fuyaoShadowLimitWindow(rows []fuyaoShadowLimitRow, day string, lookback int) (seal []float64, p2 []float64, p3 []float64, latestSeal float64, hasSeal bool, hasRow bool) {
	if len(rows) == 0 || lookback <= 0 {
		return nil, nil, nil, 0, false, false
	}
	idx := sort.Search(len(rows), func(i int) bool { return rows[i].Day > day }) - 1
	if idx < 0 {
		return nil, nil, nil, 0, false, false
	}
	start := idx - lookback + 1
	if start < 0 {
		start = 0
	}
	for i := start; i <= idx; i++ {
		r := rows[i]
		if r.SealRate.Valid && fuyaoShadowFinite(r.SealRate.Float64) {
			seal = append(seal, r.SealRate.Float64)
			latestSeal = r.SealRate.Float64
			hasSeal = true
		}
		if r.PromoTwo.Valid && fuyaoShadowFinite(r.PromoTwo.Float64) {
			p2 = append(p2, r.PromoTwo.Float64)
		}
		if r.Promo3.Valid && fuyaoShadowFinite(r.Promo3.Float64) {
			p3 = append(p3, r.Promo3.Float64)
		}
	}
	return seal, p2, p3, latestSeal, hasSeal, true
}

// ── 源数据总装 ───────────────────────────────────────────────────────────────

type fuyaoShadowSources struct {
	finByCode          map[string][]fuyaoShadowFinPeriod
	finIncomeMissing   string
	finBalanceMissing  string
	finCashflowMissing string

	newsByDay   map[string]map[string]fuyaoShadowNewsRow
	newsDays    []string
	newsMissing string

	hotByDay   map[string]map[string]fuyaoShadowHotRow
	hotDays    []string
	hotMissing string

	limitRows    []fuyaoShadowLimitRow
	limitMissing string

	sharePrimary   map[string][]fuyaoShadowSharePoint
	shareSecondary map[string][]fuyaoShadowSharePoint
}

func loadFuyaoShadowSources(db *sql.DB, from, to string, newsMaxAge, hotMaxAge int, notes *[]string) *fuyaoShadowSources {
	src := &fuyaoShadowSources{}
	src.finByCode, src.finIncomeMissing, src.finBalanceMissing, src.finCashflowMissing =
		loadFuyaoShadowFinByCode(db, notes)
	src.newsByDay, src.newsDays, src.newsMissing = loadFuyaoShadowNews(db, from, to, newsMaxAge, notes)
	src.hotByDay, src.hotDays, src.hotMissing = loadFuyaoShadowHotlist(db, from, to, hotMaxAge, notes)
	src.limitRows, src.limitMissing = loadFuyaoShadowLimitStats(db, to, notes)
	src.sharePrimary, src.shareSecondary = fuyaoShadowLoadShares(db, from, to, notes)
	return src
}

// fuyaoShadowSourceMissing 按因子组判定所需源表是否缺失；失败原因用于规范化 abstain reason。
func fuyaoShadowSourceMissing(spec fuyaoShadowSpec, src *fuyaoShadowSources) string {
	if src == nil {
		return "source_unavailable:sources_unavailable"
	}
	switch spec.Group {
	case "fin":
		needIncome := spec.FinField == "rd_ratio" || spec.FinField == "gross_margin_q" ||
			spec.FinField == "net_margin_q" || spec.FinField == "accruals"
		needBalance := spec.FinField == "debt_ratio" || spec.FinField == "equity_multiplier" || spec.FinField == "accruals"
		needCash := spec.FinField == "fcf" || spec.FinField == "fcf_yield" || spec.FinField == "accruals"
		if needIncome && src.finIncomeMissing != "" {
			return src.finIncomeMissing
		}
		if needBalance && src.finBalanceMissing != "" {
			return src.finBalanceMissing
		}
		if needCash && src.finCashflowMissing != "" {
			return src.finCashflowMissing
		}
	case "news":
		return src.newsMissing
	case "hotlist":
		return src.hotMissing
	case "limit_stats":
		return src.limitMissing
	}
	return ""
}

// fuyaoShadowMissingReason 把源不可用标记规范成可读 reason（缺表 / 查询失败 / 开关或窗口关闭）。
func fuyaoShadowMissingReason(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(v, "missing_source_table:"),
		strings.HasPrefix(v, "source_query_failed:"),
		strings.HasPrefix(v, "source_unavailable:"),
		strings.HasPrefix(v, "fuyao_news_max_age_days="),
		strings.HasPrefix(v, "fuyao_hotlist_max_age_days="),
		strings.HasPrefix(v, "no_"):
		return v
	case strings.HasSuffix(v, "_failed"):
		return "source_query_failed:" + v
	default:
		return "missing_source_table:" + v
	}
}

func fuyaoShadowNowRows(r *fuyaoShadowReturns) int {
	if r == nil {
		return 0
	}
	n := 0
	for _, d := range r.dayRets {
		n += len(d.rets)
	}
	return n
}

func fuyaoShadowMin(a, b int) int {
	if a < b {
		return a
	}
	return b
}
