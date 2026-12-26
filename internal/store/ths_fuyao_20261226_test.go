// ths_fuyao_20261226_test.go — §FUYAO-LLM-WIRING 风险评分按 src 过滤读取测试。
package store

import "testing"

// TestFuyaoStoreRiskSrcFilter 验证 WithSrc 只返回指定来源，旧接口口径不变。
func TestFuyaoStoreRiskSrcFilter(t *testing.T) {
	db := testDB(t)
	rows := []ThsStockNewsRiskRow{
		{Day: "20261226", TsCode: "600519.SH", AbsScore: 0.9, Src: "llm", ModelVersion: strPtrStore("m1"), FetchedDay: "20261226"},
		{Day: "20261226", TsCode: "000001.SZ", AbsScore: 0.95, Src: "rule", FetchedDay: "20261226"},
		{Day: "20261226", TsCode: "300750.SZ", AbsScore: 0.5, Src: "llm", ModelVersion: strPtrStore("m2"), FetchedDay: "20261226"},
	}
	if _, err := db.UpsertThsStockNewsRisk(rows); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	llm, err := db.ThsStockNewsRiskOnDayWithSrc("20261226", 0.7, "llm")
	if err != nil {
		t.Fatalf("WithSrc: %v", err)
	}
	if len(llm) != 1 || llm[0].TsCode != "600519.SH" {
		t.Fatalf("src=llm 应只返回 600519.SH，实得 %+v", llm)
	}
	all, err := db.ThsStockNewsRiskOnDay("20261226", 0.7)
	if err != nil {
		t.Fatalf("旧接口: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("旧接口不限来源应返回 2 行，实得 %+v", all)
	}
	rule, err := db.ThsStockNewsRiskOnDayWithSrc("20261226", 0.7, "rule")
	if err != nil {
		t.Fatalf("WithSrc rule: %v", err)
	}
	if len(rule) != 1 || rule[0].TsCode != "000001.SZ" {
		t.Fatalf("src=rule 应只返回 000001.SZ，实得 %+v", rule)
	}
}
