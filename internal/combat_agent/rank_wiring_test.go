package combat_agent

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestRankGateOffIsByteIdentical rank_min_pct=0 时不得改写动作与 Meta（关闭态零行为变更）。
func TestRankGateOffIsByteIdentical(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
		{Code: "600002.SH", Action: "buy", Confidence: 0.1, Meta: map[string]float64{"rank_score": 10}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 0}}
	got := a.applyRankGate(sigs)
	if len(got) != 2 || got[0].Action != "buy" || got[1].Action != "buy" {
		t.Fatalf("rank_min_pct=0 必须零行为变更, got %+v", got)
	}
	if _, ok := got[0].Meta["rank_block"]; ok {
		t.Fatal("关闭态不得写 rank_block")
	}
	if got[0].Meta["rank_score"] != 90 {
		t.Fatalf("关闭态不得改写绝对分, got %v", got[0].Meta["rank_score"])
	}
}

// TestRankGateCrossSectionalAndFilter 横截面分位只算一次，低于下限的买入降为 watch 并留读数。
func TestRankGateCrossSectionalAndFilter(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.1, Meta: map[string]float64{"rank_score": 10}},
		{Code: "600002.SH", Action: "buy", Confidence: 0.5, Meta: map[string]float64{"rank_score": 50}},
		{Code: "600003.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 0.8}}
	got := a.applyRankGate(sigs)
	wantAction := []string{"watch", "watch", "buy"}
	for i, s := range got {
		if s.Action != wantAction[i] {
			t.Errorf("%s action=%s want %s", s.Code, s.Action, wantAction[i])
		}
	}
	if got[0].Meta["absolute_rank_score"] != 10 || got[2].Meta["absolute_rank_score"] != 90 {
		t.Fatalf("绝对分必须保留: %+v", got[0].Meta)
	}
	if got[0].Meta["rank_score"] != 0 || got[1].Meta["rank_score"] != 0.5 || got[2].Meta["rank_score"] != 1 {
		t.Fatalf("横截面分位写回错误: %v/%v/%v",
			got[0].Meta["rank_score"], got[1].Meta["rank_score"], got[2].Meta["rank_score"])
	}
	if got[0].Meta["rank_block"] != 1 || got[2].Meta["rank_block"] != 0 {
		t.Fatal("rank_block 读数与降档不一致")
	}
}

// TestRankGateConfidenceFallback 无 rank_score 的战法回退 Confidence*100 作绝对分。
func TestRankGateConfidenceFallback(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.2},
		{Code: "600002.SH", Action: "buy", Confidence: 0.8},
	}
	got := applyCrossSectionalRank(sigs, 0.8)
	if got[0].Action != "watch" || got[1].Action != "buy" {
		t.Fatalf("无 Meta 时应回退 Confidence*100, got %+v", got)
	}
	if got[0].Meta["absolute_rank_score"] != 20 || got[1].Meta["absolute_rank_score"] != 80 {
		t.Fatalf("回退绝对分错误: %+v", got[0].Meta)
	}
}
