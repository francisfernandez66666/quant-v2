// 合成事件：板块涨停潮检测。
// English: synthetic events: sector limit-up surge detection.
package backtest

import (
	"errors"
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
}

// SynthesizeEventsPIT WQ4 / §493 事件日 PIT 守门：
// 先做 PITUniverseGuard（上市/退市时点覆盖），再检查是否存在历史行业映射表
// （stock_industry_history / industry_pit_map）。缺任一证据一律返回
// degraded/unavailable、零事件、promotable=false，绝不用当前 stocks.industry 冒充历史行业。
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
	hist, err := db.TableExists("stock_industry_history")
	if err != nil {
		return nil, rep, err
	}
	if !hist {
		hist, err = db.TableExists("industry_pit_map")
		if err != nil {
			return nil, rep, err
		}
	}
	if !hist {
		rep.Reason = "historical_industry_unavailable"
		return nil, rep, nil
	}
	// 历史行业映射表已落位，但仍缺经 owner 批准的逐事件成分股重建合同：
	// 不得回落到当前 stocks.industry 伪装通过，显式报告 degraded。
	rep.HistoricalIndustryOK = false
	rep.Reason = "event_date_industry_rebuild_unproven"
	return nil, rep, nil
}

// SynthesizeEvents 合成"板块涨停潮"事件：逐交易日统计各行业涨停家数，
// 超过 minLimitUps 即触发；每日最多保留 maxPerDay 个（按涨停家数降序）。
// English: SynthesizeEvents builds sector limit-up surge events: per trade day it counts limit-ups in
// each industry, firing when they exceed minLimitUps; at most maxPerDay are kept per day, sorted by count desc.
// （SynthesizeEvents detects sector limit-up surge events day by day.）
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
