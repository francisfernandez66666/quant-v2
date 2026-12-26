package main

import (
	"errors"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// TestAutoB4UsesPITUniverse §5.10：B4 自动研究默认入口必须经 research.PITUniverse
// （时点池含历史退市样本、报告带覆盖率/退市样本数；外部池在生产入口被拒）。
// 注：cmd/research/auto.go 的 B4 Codes 装配接线由主代理完成；本用例锁定其调用的
// research PIT API 契约，接线后在 B4 报告/manifest 直接复用同一组字段。
func TestAutoB4UsesPITUniverse(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.InsertRows("stocks", store.TableColumns("stocks"), []map[string]any{
		{"ts_code": "600001.SH", "name": "历史后退市", "list_date": "20150101", "delist_date": "20220630"},
		{"ts_code": "600002.SH", "name": "一直在市", "list_date": "20150101", "delist_date": ""},
		{"ts_code": "600003.SH", "name": "晚上市", "list_date": "20210101", "delist_date": ""},
	}); err != nil {
		t.Fatalf("seed stocks: %v", err)
	}
	// B4 样本起点作为 asOf：20210601 含 2022 才退市的 600001，退市样本数=1。
	rep, err := research.PITUniverse(db, "20210601", research.PITUniverseOptions{ProductionEntry: true})
	if err != nil {
		t.Fatalf("B4 PITUniverse: %v", err)
	}
	if rep.Source != "pit" || rep.Degraded {
		t.Fatalf("B4 默认必须使用完整 PIT 池: %+v", rep)
	}
	got := map[string]bool{}
	for _, c := range rep.Codes {
		got[c] = true
	}
	if len(rep.Codes) != 3 || !got["600001.SH"] || !got["600002.SH"] || !got["600003.SH"] {
		t.Fatalf("B4 时点池应含历史退市样本 600001 与 600002/600003，实得 %v", rep.Codes)
	}
	if rep.DelistedInPool != 1 || rep.ListCoverage < 0.999 || rep.DelistCoverage < 0.999 {
		t.Fatalf("B4 报告统计不符: delisted_in_pool=%d list=%.4f delist=%.4f",
			rep.DelistedInPool, rep.ListCoverage, rep.DelistCoverage)
	}
	if !strings.Contains(rep.Reason, "退市样本数=") {
		t.Fatalf("B4 report reason 应写退市样本数=: %q", rep.Reason)
	}
	for _, k := range []string{"pit_source", "pit_list_coverage", "pit_delist_coverage", "delisted_in_pool", "pit_degraded"} {
		if _, ok := rep.ReportFields()[k]; !ok {
			t.Fatalf("B4 report/manifest 字段缺 %s: %+v", k, rep.ReportFields())
		}
	}
	// 生产入口显式外部池必须拒绝（非诊断路径不得把外部清单当完整 PIT 结论）。
	_, err = research.PITUniverse(db, "20210601", research.PITUniverseOptions{
		ExternalCodes: []string{"600002.SH"}, ProductionEntry: true,
	})
	if !errors.Is(err, research.ErrExternalPoolRejected) || !errors.Is(err, store.ErrPITUniverseIncomplete) {
		t.Fatalf("B4 生产入口外部池必须被拒，实得 %v", err)
	}
}
