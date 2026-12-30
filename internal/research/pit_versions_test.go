// pit_versions_test.go §TQ-PIT-VERSION（2026-12-30）：研究侧 PIT 覆盖摘要双时点口径。
package research

import (
	"testing"
	"time"

	"quant-trading-v2/internal/store"
)

// 双时点版本摘要只读测试：确认知识时点与入库时点分别计数。
func TestSummarizePITVersionsDoubleTime(t *testing.T) {
	decision := time.Date(2026, 12, 30, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	rows := []store.FinaPITVersion{
		{TsCode: "600000.SH", EndDate: "20260930", RevisionSeq: 1,
			KnowledgeTime: "2026-10-25T08:00:00+08:00", IngestTime: "2026-10-25T09:00:00+08:00"},
		{TsCode: "600000.SH", EndDate: "20260930", RevisionSeq: 2,
			KnowledgeTime: "2026-12-30 09:00:00", IngestTime: "2026-12-30 09:30:00"},
		{TsCode: "600000.SH", EndDate: "20261231", RevisionSeq: 1,
			KnowledgeTime: "2026-12-31 08:00:00", IngestTime: "2026-12-31 09:00:00"},
		{TsCode: "600000.SH", EndDate: "20260630", RevisionSeq: 1,
			KnowledgeTime: "2026-08-20 08:00:00", IngestTime: "2026-12-31 09:00:00"},
		{TsCode: "600000.SH", EndDate: "20260331", RevisionSeq: 1,
			KnowledgeTime: "bad-time", IngestTime: "2026-04-30 09:00:00"},
	}
	s := SummarizePITVersions(rows, decision)
	if s.TotalRows != 5 || s.VisibleRows != 2 || s.NotYetVisibleRows != 2 || s.InvalidTimeRows != 1 {
		t.Fatalf("计数不符: %+v", s)
	}
	if s.DistinctEndDates != 1 || s.LatestVisibleEnd != "20260930" || s.RevisionCount != 1 {
		t.Fatalf("修订/期间摘要不符: %+v", s)
	}
	if empty := SummarizePITVersions(nil, decision); empty.TotalRows != 0 || empty.VisibleRows != 0 {
		t.Fatalf("空输入应全零: %+v", empty)
	}
}
