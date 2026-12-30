// tca_extended_test.go §TQ-TCA（2026-12-30）：IS/markout/缺数 nil/覆盖率门槛/旧契约不变。
package store

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// TestISIncludesUnfilledOpportunityCost 已成交与未成交两项都计入 IS；卖买方向翻转符号按定义翻转。
func TestISIncludesUnfilledOpportunityCost(t *testing.T) {
	// BUY: decision=10, fill=10.2, end=10.5, filled=100, unfilled=50, fee=5
	// [(0.2*100)+(0.5*50)] + 5 = 20+25+5=50; denom=10*150=1500 => 50/1500*1e4=333.3333bp
	is, ok := ImplementationShortfall("买入", 100, 50, 10.2, 10, 10.5, 5)
	if !ok {
		t.Fatal("合法买入 IS 应 ok")
	}
	want := (20.0 + 25.0 + 5.0) / (10.0 * 150.0) * 10000.0
	if math.Abs(is-want) > 1e-9 {
		t.Fatalf("BUY IS=%v 期望 %v", is, want)
	}
	// 未成交项单独变化必须影响 IS（不能只算已成交）。
	is2, _ := ImplementationShortfall("买入", 100, 0, 10.2, 10, 10.5, 5)
	if math.Abs(is2-is) < 1e-6 {
		t.Fatalf("未成交机会成本未计入: is=%v is2=%v", is, is2)
	}
	// SELL 方向对称翻转：decision=10, fill=9.8, end=9.5, filled=100, unfilled=50, fee=5
	// sign=-1: -[(−0.2*100)+(−0.5*50)]+5=45+5=50 => 同正值 333.3333bp。
	sell, ok := ImplementationShortfall("卖出", 100, 50, 9.8, 10, 9.5, 5)
	if !ok || math.Abs(sell-want) > 1e-9 {
		t.Fatalf("SELL IS=%v ok=%v 期望 %v", sell, ok, want)
	}
	// 缺方向/非法价格/负数量 => ok=false（不伪造 0）。
	for _, c := range []struct {
		side                 string
		fq, uq, f, d, e, fee float64
	}{
		{"", 1, 1, 10, 10, 10, 0},
		{"买入", 1, 1, 10, 0, 10, 0},
		{"买入", -1, 1, 10, 10, 10, 0},
		{"买入", 0, 0, 10, 10, 10, 0},
		{"买入", 1, 1, 10, 10, 10, -1},
	} {
		if _, ok := ImplementationShortfall(c.side, c.fq, c.uq, c.f, c.d, c.e, c.fee); ok {
			t.Fatalf("非法输入应 ok=false: %+v", c)
		}
	}
}

// TestMarkoutAdverseSelectionSign 成交后 mid 下跌的被动买单 markout<0；卖单方向对称（mid 上涨时 <0）。
func TestMarkoutAdverseSelectionSign(t *testing.T) {
	buy, ok := MarkoutBps("买入", 10.0, 9.9, 10.0)
	if !ok || buy >= 0 {
		t.Fatalf("mid 下跌的被动买单 markout 应 <0: %v ok=%v", buy, ok)
	}
	sell, ok := MarkoutBps("卖出", 10.0, 10.1, 10.0)
	if !ok || sell >= 0 {
		t.Fatalf("mid 上涨的被动卖单 markout 应 <0: %v ok=%v", sell, ok)
	}
	if math.Abs(buy-sell) > 1e-12 {
		t.Fatalf("买卖对称幅度应相等: buy=%v sell=%v", buy, sell)
	}
}

// TestExtendedTCAMissingStaysNil 无 BBO/无 30s/5m/无覆盖率时对应字段保持 nil（不序列化 0）；
// Stage A 不得生成 ArrivalBps/Markout30sBps/Markout5mBps。
func TestExtendedTCAMissingStaysNil(t *testing.T) {
	base := &RealTCA{Day: "2026-12-30", Buys: 1, Priced: 1, Skipped: 2}
	med := 12.5
	base.BuyMedBps = &med
	ext := BuildExtendedTCA(base, nil, QuoteCoverage{FillsTotal: 3, FillsWithQuote: 0})
	if ext == nil || ext.SignalPriceBps == nil || *ext.SignalPriceBps != 12.5 {
		t.Fatalf("Stage A SignalPriceBps 应从 base 派生: %+v", ext)
	}
	for name, p := range map[string]*float64{
		"ArrivalBps": ext.ArrivalBps, "Markout30sBps": ext.Markout30sBps, "Markout5mBps": ext.Markout5mBps,
	} {
		if p != nil {
			t.Fatalf("缺采集字段 %s 必须 nil（不得 0）: %v", name, *p)
		}
	}
	raw, _ := json.Marshal(ext)
	s := string(raw)
	for _, banned := range []string{`"arrival_bps":0`, `"markout_30s_bps":0`, `"markout_5m_bps":0`} {
		if strings.Contains(s, banned) {
			t.Fatalf("缺数不得序列化 0: %s", s)
		}
	}
	// 无覆盖信息（FillsTotal=0）也不得产出 Stage B。
	ext2 := BuildExtendedTCA(base, nil, QuoteCoverage{})
	if ext2.ArrivalBps != nil || ext2.Markout30sBps != nil || ext2.Markout5mBps != nil {
		t.Fatalf("无覆盖信息 Stage B 必须 nil: %+v", ext2)
	}
	if AttachExtended(base, ext); base.Extended != ext {
		t.Fatal("AttachExtended 未挂载")
	}
	if BuildExtendedTCA(nil, nil, QuoteCoverage{}) != nil {
		t.Fatal("nil base 应 nil")
	}
}

// TestQuoteSnapshotCoverageGate 覆盖率 <80% 时 markout unavailable；>=80% 报告有效 fills 分母、
// 采集分母与 coverage，并计算 30s/5m markout。
func TestQuoteSnapshotCoverageGate(t *testing.T) {
	base := &RealTCA{Day: "2026-12-30", Buys: 2, Priced: 5}
	low := QuoteCoverage{FillsTotal: 10, FillsWithQuote: 7} // 70%
	if CoverageAvailable(low) || !strings.Contains(string(mustJSON(BuildExtendedTCA(base, nil, low))), "coverage_below_80pct") {
		t.Fatal("70% 覆盖应 unavailable")
	}
	if BuildExtendedTCA(base, nil, low).Markout30sBps != nil {
		t.Fatal("低覆盖不得产出 markout")
	}
	hi := QuoteCoverage{FillsTotal: 10, FillsWithQuote: 8} // 80%
	if !CoverageAvailable(hi) {
		t.Fatal("80% 覆盖应 available")
	}
	m30a, m30b := 9.9, 9.85
	q := []FillQuote{
		{FillID: "f1", Side: "买入", FillPrice: 10.0, Mid30s: &m30a, ObservedAt: "2026-12-30 10:00:00", Source: "box"},
		{FillID: "f2", Side: "买入", FillPrice: 10.0, Mid30s: &m30b, ObservedAt: "2026-12-30 10:01:00", Source: "box"},
	}
	ext := BuildExtendedTCA(base, q, hi)
	if ext.Markout30sBps == nil || *ext.Markout30sBps >= 0 {
		t.Fatalf("80%% 覆盖应产出负 markout: %+v", ext.Markout30sBps)
	}
	if ext.Coverage == nil || ext.Coverage.Coverage == nil || math.Abs(*ext.Coverage.Coverage-0.8) > 1e-9 ||
		ext.Coverage.FillsTotal != 10 || ext.Coverage.FillsWithQuote != 8 || !ext.Coverage.MarkoutAvailable {
		t.Fatalf("覆盖率读数不符: %+v", ext.Coverage)
	}
	if ext.ImplementationShortfallBps != nil {
		t.Fatal("缺母单决策价时 IS 必须缺席（不伪造 0）")
	}
	// 有显式母单决策价/成交量时计算 Perold IS（真实消费点）。
	q2 := []FillQuote{{FillID: "f3", Side: "买入", FillPrice: 10.0,
		DecisionPrice: 10.0, FilledQty: 100, UnfilledQty: 50, ExplicitFee: 5}}
	ext2 := BuildExtendedTCA(base, q2, hi)
	if ext2.ImplementationShortfallBps == nil || *ext2.ImplementationShortfallBps <= 0 {
		t.Fatalf("显式母单 IS 应为正成本: %+v", ext2.ImplementationShortfallBps)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// TestLegacyRealTCAContractIntact 旧 RealTCA JSON 契约（字段名/省略语义）与 Skipped 口径保持改动前。
func TestLegacyRealTCAContractIntact(t *testing.T) {
	tca := &RealTCA{Day: "2026-12-30", Buys: 1, Sells: 2, Priced: 3, Skipped: 4}
	raw, _ := json.Marshal(tca)
	s := string(raw)
	for _, key := range []string{`"day":"2026-12-30"`, `"buys":1`, `"sells":2`, `"priced":3`, `"skipped":4`} {
		if !strings.Contains(s, key) {
			t.Fatalf("旧 RealTCA JSON 缺键 %s: %s", key, s)
		}
	}
	if strings.Contains(s, `"extended"`) {
		t.Fatalf("无扩展时不得输出 extended 键: %s", s)
	}
	if strings.Contains(s, `"buy_med_bps":0`) || strings.Contains(s, `"sell_med_bps":0`) {
		t.Fatalf("无样本字段不得补 0: %s", s)
	}
	// 旧字段 bp 指针空样本=缺席；有样本时中位/p90 口径不变。
	if v := medianBpsPtr(nil); v != nil {
		t.Fatal("空样本中位必须 nil")
	}
	xs := []float64{3, 1, 2}
	if v := medianBpsPtr(xs); v == nil || *v != 2 {
		t.Fatalf("中位口径漂移: %v", v)
	}
	if v := p90BpsPtr([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}); v == nil || *v != 9 {
		t.Fatalf("p90 口径漂移: %v", v)
	}
}
