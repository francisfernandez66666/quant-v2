// carrier_knobs_fuyao_stage3_test.go — §FUYAO-STAGE3-BANDS（§435）真源常量与访问器隔离测试。
package config

import "testing"

func TestCarrierFuyaoStage3(t *testing.T) {
	if !CarrierFuyaoFinEnabled() {
		t.Fatal("阶段 3 批准后 fuyao_fin_enabled 必须为 true")
	}
	want := map[string]map[string]float64{
		"RDRatio":          {"scale": 0.190081},
		"FCF":              {"scale": 4518140605.710001},
		"FCFYield":         {"scale": 0.180138},
		"Accruals":         {"offset": 0.12334, "scale": 0.194028},
		"DebtRatioQ":       {"offset": 0.882562, "scale": 0.76221},
		"EquityMultiplier": {"offset": 7.31165, "scale": 6.191618},
		"GrossMarginQ":     {"scale": 0.625614},
		"NetMarginQ":       {"scale": 0.380078},
	}
	got := CarrierFuyaoFinBands()
	if len(got) != len(want) {
		t.Fatalf("fin bands 键数=%d, 期望 %d", len(got), len(want))
	}
	for k, wb := range want {
		gb, ok := got[k].(map[string]interface{})
		if !ok {
			t.Fatalf("%s band 类型异常: %T", k, got[k])
		}
		if len(gb) != len(wb) {
			t.Fatalf("%s band 字段数=%d, 期望 %d", k, len(gb), len(wb))
		}
		for fk, wv := range wb {
			gv, ok := gb[fk].(float64)
			if !ok || gv != wv {
				t.Fatalf("%s.%s=%v(%v), 期望 %v", k, fk, gb[fk], ok, wv)
			}
		}
	}
	// 拷贝隔离：改返回值不得污染真源
	gb0 := got["FCFYield"].(map[string]interface{})
	gb0["scale"] = 999.0
	delete(got, "RDRatio")
	again := CarrierFuyaoFinBands()
	if again["FCFYield"].(map[string]interface{})["scale"].(float64) != 0.180138 || len(again) != 8 {
		t.Fatal("CarrierFuyaoFinBands 未做深拷贝隔离")
	}
	// 未批准三族仍关闭且 band 为空
	if CarrierFuyaoNewsEnabled() || len(CarrierFuyaoNewsBands()) != 0 {
		t.Fatal("fuyao_news 阶段 3 不得开启或写入 band")
	}
	if CarrierFuyaoLimitStatsEnabled() || len(CarrierFuyaoLimitStatsBands()) != 0 {
		t.Fatal("fuyao_limit_stats 阶段 3 不得开启或写入 band")
	}
	if CarrierFuyaoHotlistEnabled() || len(CarrierFuyaoHotlistBands()) != 0 {
		t.Fatal("fuyao_hotlist 阶段 3 不得开启或写入 band")
	}
	// 阶段 1 新闻风险键与 meta 开关不受阶段 3 影响
	if !CarrierFuyaoNewsRiskEnabled() || CarrierFuyaoNewsRiskMinAbsScore() != 0.7 {
		t.Fatal("阶段 1 fuyao_news_risk 配置被改动")
	}
}
