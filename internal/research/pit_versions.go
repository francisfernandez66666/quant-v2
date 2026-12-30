// pit_versions.go §TQ-PIT-VERSION（2026-12-30）：研究侧 PIT 版本覆盖只读摘要。
//
// 只统计调用方显式传入的版本行（不读库、不读钟），用于研究报告对表与 shadow 读数；
// 可见性判定与 strategy_engine.LatestVisibleFinaVersioned 同口径（双时点 + 严格时间解析）。
// English: read-only summary of versioned financial rows for research reports.
package research

import (
	"time"

	"quant-trading-v2/internal/store"
)

// PITVersionSummary 版本化财务行覆盖摘要（缺数如实计数，不补 0 收益）。
type PITVersionSummary struct {
	TotalRows         int    `json:"total_rows"`
	VisibleRows       int    `json:"visible_rows"`
	NotYetVisibleRows int    `json:"not_yet_visible_rows"`
	InvalidTimeRows   int    `json:"invalid_time_rows"`
	RevisionCount     int    `json:"revision_count"`
	DistinctEndDates  int    `json:"distinct_end_dates"`
	LatestVisibleEnd  string `json:"latest_visible_end_date,omitempty"`
}

// SummarizePITVersions 统计单票版本行在 decisionTime 的双时点可见性，口径与
// store.LoadFinaPITVersions / strategy_engine.LatestVisibleFinaVersioned 严格一致。
func SummarizePITVersions(rows []store.FinaPITVersion, decisionTime time.Time) PITVersionSummary {
	sum := PITVersionSummary{TotalRows: len(rows)}
	if len(rows) == 0 {
		return sum
	}
	ends := map[string]bool{}
	revs := map[string]int{}
	for _, r := range rows {
		kt, kerr := time.Parse(time.RFC3339Nano, r.KnowledgeTime)
		if kerr != nil {
			kt, kerr = time.ParseInLocation("2006-01-02 15:04:05", r.KnowledgeTime, time.FixedZone("CST", 8*3600))
		}
		it, ierr := time.Parse(time.RFC3339Nano, r.IngestTime)
		if ierr != nil {
			it, ierr = time.ParseInLocation("2006-01-02 15:04:05", r.IngestTime, time.FixedZone("CST", 8*3600))
		}
		if kerr != nil || ierr != nil {
			sum.InvalidTimeRows++
			continue
		}
		if kt.After(decisionTime) || it.After(decisionTime) {
			sum.NotYetVisibleRows++
			continue
		}
		sum.VisibleRows++
		ends[r.EndDate] = true
		key := r.TsCode + "|" + r.EndDate
		if r.RevisionSeq > revs[key] {
			revs[key] = r.RevisionSeq
		}
		if r.EndDate > sum.LatestVisibleEnd {
			sum.LatestVisibleEnd = r.EndDate
		}
	}
	sum.DistinctEndDates = len(ends)
	for _, v := range revs {
		if v > 1 {
			sum.RevisionCount += v - 1
		}
	}
	return sum
}
