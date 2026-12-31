// vwapfill_study_test.go — §VWAP-FILL-OFFLINE-STUDY 纯函数锁（2026-12-31）。
package research

import "testing"

func TestVwapFillStudyPITNoLookAhead(t *testing.T) {
	// 所有样本的决策时刻均固定；结果只依赖决策时点冻结的 ask1/target/vwap，
	// 不读取未来成交价（纯函数无时间读取路径）。
	samples := make([]VwapFillSample, 0, 100)
	for i := 0; i < 100; i++ {
		samples = append(samples, VwapFillSample{
			Symbol: "000513.SZ", Day: "20261231", DecisionAt: "2026-12-31 10:00:00",
			Target: 10.0, Ask1: 10.02, Bid1: 10.00, Last: 10.01, VWAP: 10.0,
			Outcome: "filled", ShortfallBps: -2.0, GivebackBps: 1.0, HoldSec: 600,
		})
	}
	a := VwapFillStudy(samples, 0.3, 60)
	b := VwapFillStudy(samples, 0.3, 60)
	if a.FillRate == nil || b.FillRate == nil || *a.FillRate != *b.FillRate {
		t.Fatal("study not deterministic")
	}
	if a.Samples != 100 || a.Buckets["filled"] != 100 || a.ProposedParams == nil {
		t.Fatalf("expected sufficient samples with proposal, got %+v", a)
	}
	// 0.1% cap 够不着 10.02 => 无可达成交，不出 proposed_params。
	c := VwapFillStudy(samples, 0.1, 60)
	if c.ProposedParams != nil {
		t.Fatalf("unreachable cap must not propose params: %+v", c)
	}
}

func TestVwapFillStudyInsufficientSamplesNoProposal(t *testing.T) {
	samples := []VwapFillSample{{
		Symbol: "000513.SZ", Day: "20261231", DecisionAt: "2026-12-31 10:00:00",
		Target: 10.0, Ask1: 10.02, Bid1: 10.0, Last: 10.01, VWAP: 10.0,
		Outcome: "cancelled", ShortfallBps: 0, GivebackBps: 0, HoldSec: 60,
	}}
	r := VwapFillStudy(samples, 0.3, 60)
	if r.SampleOK || r.ProposedParams != nil || r.FillRate != nil {
		t.Fatalf("small sample must be null and no proposal: %+v", r)
	}
}
