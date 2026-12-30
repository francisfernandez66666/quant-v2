// fina_pit_shadow_20261230_test.go §TQ-PIT-VERSION（2026-12-30）：回放版本化财务 shadow 对拍读数。
package btreplay

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/store"
)

// TestPITVersionShadowCounters 版本表空走 fallback；补版本行后命中且一致无 mismatch；
// 旧 legacy 可见性语义不变（shadow 只读不改消费结果）。
func TestPITVersionShadowCounters(t *testing.T) {
	db := finaInputDB(t) // fina_indicator 600000.SH Q1(20210430,ROE=5)/H1(20210930,ROE=95)
	day := time.Date(2021, 6, 15, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	p := newFinaProvider(db)
	leg := p.visibleFina("600000.SH", day)
	if leg == nil || leg.Roe != 5 {
		t.Fatalf("legacy 应可见 Q1 ROE=5: %+v", leg)
	}
	if !strings.Contains(p.String(), "pit_version_fallback=1") || !strings.Contains(p.String(), "pit_version_hits=0") {
		t.Fatalf("空版本表应记 fallback: %s", p.String())
	}
	if _, err := db.InsertRows("fina_pit_versions", store.TableColumns("fina_pit_versions"), []map[string]any{
		{"ts_code": "600000.SH", "end_date": "20210331", "revision_seq": 1, "ann_date": "20210430",
			"knowledge_time": "2021-04-30T16:00:00+08:00", "ingest_time": "2021-04-30T17:00:00+08:00",
			"source": "test", "source_hash": "q1", "report_type": "Q1", "roe": 5.0},
	}); err != nil {
		t.Fatalf("seed versions: %v", err)
	}
	p2 := newFinaProvider(db)
	leg2 := p2.visibleFina("600000.SH", day)
	if leg2 == nil || leg2.Roe != 5 {
		t.Fatalf("shadow 不得改变 legacy 读数: %+v", leg2)
	}
	s := p2.String()
	if !strings.Contains(s, "pit_version_hits=1") || !strings.Contains(s, "validity_mask_mismatch=0") {
		t.Fatalf("版本行已可见应命中且一致: %s", s)
	}
}
