// 合成事件：板块涨停潮检测。
// English: synthetic events: sector limit-up surge detection.
package backtest

import (
	"errors"
	"fmt"
	"sort"

	"quant-trading-v2/internal/store"
)

// PITEventReport 事件日 PIT 契约读数（WQ4 / §493）。
// 只有 universe_ok 与 historical_industry_ok 同时为真、且没有降级时才允许 promotable。
type PITEventReport struct {
	Contract             string `json:"contract"`
	AsOf                 string `json:"as_of"`
	UniverseOK           bool   `json:"universe_ok"`
	HistoricalIndustryOK bool   `json:"historical_industry_ok"`
	Degraded             bool   `json:"degraded"`
	Reason               string `json:"reason"`
	Promotable           bool   `json:"promotable"`
	Events               int    `json:"events"`
	IndustryTable        string `json:"industry_table,omitempty"`
	CoveredRows          int    `json:"covered_rows,omitempty"`
	MissingRows          int    `json:"missing_rows,omitempty"`
}

// PITDegradedError 事件日 PIT 无法成立（缺历史行业映射/池覆盖不足/日历断档）时的 fail-closed 错误。
// 携带报告供调用方落审计读数；调用方不得把它当普通错误吞掉后继续发布 B4 结果。
type PITDegradedError struct {
	Report PITEventReport
}

// Error 返回可读的 PIT 降级原因。
func (e *PITDegradedError) Error() string {
	return fmt.Sprintf("§B4-PIT degraded: reason=%s universe_ok=%v industry_ok=%v as_of=%s",
		e.Report.Reason, e.Report.UniverseOK, e.Report.HistoricalIndustryOK, e.Report.AsOf)
}

// IsPITDegraded 判断错误是否为事件日 PIT 降级（含包装）。
func IsPITDegraded(err error) bool {
	var pe *PITDegradedError
	return errors.As(err, &pe)
}

// CalendarDegradedError 交易日历覆盖断档 / warmup 交易日不足时的 fail-closed 错误（WQ4 / §493）。
type CalendarDegradedError struct {
	Reason string
}

// Error 返回可读的日历覆盖/warmup 降级原因。
func (e *CalendarDegradedError) Error() string {
	return "§B4-CALENDAR degraded: " + e.Reason
}

// SynthesizeEventsPIT WQ4 / §493 事件日 PIT 守门 + 历史行业事件合成：
//  1. PITUniverseGuard（上市/退市时点覆盖）不通过 → 零事件 + degraded；
//  2. 必须有历史行业映射表（stock_industry_history），且事件区间内在市股票-交易日
//     全部有映射；缺表/有缺行都返回 degraded、零事件、promotable=false；
//  3. 全部覆盖才按事件日历史行业统计涨停潮并用事件日历史行业取成分股。
//
// 任何路径都绝不回落 stocks.industry（当前行业）冒充历史行业。
func SynthesizeEventsPIT(db *store.DB, start, end string, minLimitUps, maxPerDay int) ([]SectorEvent, PITEventReport, error) {
	rep := PITEventReport{Contract: "b4-event-pit-v1", AsOf: start, Degraded: true, Promotable: false}
	if err := db.PITUniverseGuard(start); err != nil {
		rep.Reason = "pit_universe_incomplete"
		if !errors.Is(err, store.ErrPITUniverseIncomplete) {
			rep.Reason = "pit_universe_error"
		}
		return nil, rep, err
	}
	rep.UniverseOK = true
	table, err := db.HistoricalIndustryTable()
	if err != nil {
		rep.Reason = "historical_industry_table_error"
		return nil, rep, err
	}
	if table == "" {
		rep.Reason = "historical_industry_unavailable"
		return nil, rep, nil
	}
	rep.IndustryTable = table
	stats, err := db.HistoricalIndustryCoverage(start, end)
	if err != nil {
		rep.Reason = "historical_industry_coverage_error"
		return nil, rep, err
	}
	rep.CoveredRows = stats.Total - stats.Missing
	rep.MissingRows = stats.Missing
	if stats.Total == 0 {
		rep.Reason = "historical_industry_empty_window"
		return nil, rep, nil
	}
	if stats.Missing > 0 {
		rep.Reason = "historical_industry_coverage_incomplete"
		return nil, rep, nil
	}
	rows, err := db.LimitUpCountsRangePIT(start, end)
	if err != nil {
		rep.Reason = "historical_industry_query_error"
		return nil, rep, err
	}
	if minLimitUps <= 0 {
		minLimitUps = 3
	}
	var out []SectorEvent
	i := 0
	for i < len(rows) {
		d := rows[i].Date
		type pair struct {
			industry string
			count    int
		}
		var hits []pair
		for i < len(rows) && rows[i].Date == d {
			if rows[i].Count >= minLimitUps && rows[i].Industry != "" {
				hits = append(hits, pair{rows[i].Industry, rows[i].Count})
			}
			i++
		}
		sort.Slice(hits, func(j, k int) bool {
			if hits[j].count != hits[k].count {
				return hits[j].count > hits[k].count
			}
			return hits[j].industry < hits[k].industry
		})
		if maxPerDay > 0 && len(hits) > maxPerDay {
			hits = hits[:maxPerDay]
		}
		for _, h := range hits {
			cons, err := db.IndustryConstituentsPIT(h.industry, d)
			if err != nil {
				rep.Reason = "historical_industry_constituents_error"
				return nil, rep, err
			}
			out = append(out, SectorEvent{
				Date: d, Industry: h.industry, LimitUpCount: h.count,
				Constituents: len(cons),
			})
		}
	}
	rep.HistoricalIndustryOK = true
	rep.Degraded = false
	rep.Reason = ""
	rep.Promotable = true
	rep.Events = len(out)
	return out, rep, nil
}

// SynthesizeEvents 合成"板块涨停潮"事件：逐交易日统计各行业涨停家数，
// 超过 minLimitUps 即触发；每日最多保留 maxPerDay 个（按涨停家数降序）。
//
// Deprecated: legacy NON-PIT path. 它按当前 stocks.industry 统计、不做上市/退市时点过滤，
// 只用于显式声明降级的离线回放（backtest.Options.AllowNonPIT / cmd/replay --allow-non-pit）。
// 生产 B4 与任何可晋级证据链必须走 SynthesizeEventsPIT。
// English: legacy non-PIT path kept only for explicit degraded offline replay.
func SynthesizeEvents(db *store.DB, start, end string, minLimitUps, maxPerDay int) ([]SectorEvent, error) {
	if minLimitUps <= 0 {
		minLimitUps = 3
	}
	// 区间一次扫描（性能关键，§8.6）：旧实现逐日查询，742 个交易日 × ~8.8s 随机 I/O
	// ≈ 合成阶段近 2 小时且零输出；区间版单条 SQL 顺序扫 + GROUP BY，秒级。
	// English: one range query replaces the per-day loop (742 × 8.8s random I/O ≈ 2h of silent
	// synthesis); semantics preserved — per day, filter by minLimitUps, sort desc, cap maxPerDay.
	rows, err := db.LimitUpCountsRange(start, end)
	if err != nil {
		return nil, err
	}
	var out []SectorEvent
	i := 0
	for i < len(rows) {
		d := rows[i].Date
		// pair 单日涨停行业命中：行业名 + 涨停家数。
		type pair struct {
			industry string
			count    int
		}
		var hits []pair
		for i < len(rows) && rows[i].Date == d {
			// 未归类股票（industry IS NULL → COALESCE 空串）不构成板块事件；
			// 放行会让 IndustryConstituents 查不到成分股，产出一个恒零入选的假事件。
			if rows[i].Count >= minLimitUps && rows[i].Industry != "" {
				hits = append(hits, pair{rows[i].Industry, rows[i].Count})
			}
			i++
		}
		sort.Slice(hits, func(j, k int) bool {
			if hits[j].count != hits[k].count {
				return hits[j].count > hits[k].count
			}
			return hits[j].industry < hits[k].industry
		})
		if maxPerDay > 0 && len(hits) > maxPerDay {
			hits = hits[:maxPerDay]
		}
		for _, h := range hits {
			cons, err := db.IndustryConstituents(h.industry, d)
			if err != nil {
				return nil, err
			}
			out = append(out, SectorEvent{
				Date: d, Industry: h.industry, LimitUpCount: h.count,
				Constituents: len(cons),
			})
		}
	}
	return out, nil
}
