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

// TestRankGateTopTiesPass 最高分并列都拿上界 1，均保持 buy；仅低分被降档并写 rank_block。
func TestRankGateTopTiesPass(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
		{Code: "600002.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
		{Code: "600003.SH", Action: "buy", Confidence: 0.1, Meta: map[string]float64{"rank_score": 10}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 0.8}}
	got := a.applyRankGate(sigs)
	wantAction := []string{"buy", "buy", "watch"}
	wantRank := []float64{1, 1, 0}
	for i, s := range got {
		if s.Action != wantAction[i] {
			t.Errorf("%s action=%s want %s", s.Code, s.Action, wantAction[i])
		}
		if s.Meta["rank_score"] != wantRank[i] {
			t.Errorf("%s rank_score=%v want %v", s.Code, s.Meta["rank_score"], wantRank[i])
		}
	}
	if _, ok := got[0].Meta["rank_block"]; ok {
		t.Fatal("最高并列第一枚不应写 rank_block")
	}
	if _, ok := got[1].Meta["rank_block"]; ok {
		t.Fatal("最高并列第二枚不应写 rank_block")
	}
	if got[2].Meta["rank_block"] != 1 {
		t.Fatalf("低分应写 rank_block=1, got %v", got[2].Meta["rank_block"])
	}
	if got[0].Meta["absolute_rank_score"] != 90 || got[1].Meta["absolute_rank_score"] != 90 || got[2].Meta["absolute_rank_score"] != 10 {
		t.Fatalf("绝对分必须保留 [90,90,10]: %+v %+v %+v", got[0].Meta, got[1].Meta, got[2].Meta)
	}
}

// TestRankGateAllTiesPass 全池同分时全部 rank=1，全部保持 buy 且无 rank_block。
func TestRankGateAllTiesPass(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.5, Meta: map[string]float64{"rank_score": 50}},
		{Code: "600002.SH", Action: "buy", Confidence: 0.5, Meta: map[string]float64{"rank_score": 50}},
		{Code: "600003.SH", Action: "buy", Confidence: 0.5, Meta: map[string]float64{"rank_score": 50}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 0.8}}
	got := a.applyRankGate(sigs)
	for _, s := range got {
		if s.Action != "buy" {
			t.Errorf("%s action=%s want buy", s.Code, s.Action)
		}
		if s.Meta["rank_score"] != 1 {
			t.Errorf("%s rank_score=%v want 1", s.Code, s.Meta["rank_score"])
		}
		if _, ok := s.Meta["rank_block"]; ok {
			t.Errorf("%s 不应写 rank_block", s.Code)
		}
	}
}

// TestRankGateThresholdTieBoundary 阈值边界并列组取上界 3/4=0.75，minPct=0.75 时 >= 通过。
func TestRankGateThresholdTieBoundary(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.1, Meta: map[string]float64{"rank_score": 10}},
		{Code: "600002.SH", Action: "buy", Confidence: 0.2, Meta: map[string]float64{"rank_score": 20}},
		{Code: "600003.SH", Action: "buy", Confidence: 0.3, Meta: map[string]float64{"rank_score": 30}},
		{Code: "600004.SH", Action: "buy", Confidence: 0.3, Meta: map[string]float64{"rank_score": 30}},
		{Code: "600005.SH", Action: "buy", Confidence: 0.4, Meta: map[string]float64{"rank_score": 40}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 0.75}}
	got := a.applyRankGate(sigs)
	wantAction := []string{"watch", "watch", "buy", "buy", "buy"}
	wantRank := []float64{0, 0.25, 0.75, 0.75, 1}
	for i, s := range got {
		if s.Action != wantAction[i] {
			t.Errorf("%s action=%s want %s", s.Code, s.Action, wantAction[i])
		}
		if s.Meta["rank_score"] != wantRank[i] {
			t.Errorf("%s rank_score=%v want %v", s.Code, s.Meta["rank_score"], wantRank[i])
		}
	}
}

// TestRankGateOneSignalPass 单信号 rank=1；minPct 夹取发生在 rankMinPct()，2 夹到 1 后仍通过。
func TestRankGateOneSignalPass(t *testing.T) {
	sigs := []Signal{
		{Code: "600001.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
	}
	a := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 1.0}}
	got := a.applyRankGate(sigs)
	if got[0].Action != "buy" || got[0].Meta["rank_score"] != 1 {
		t.Fatalf("单信号 rank=1 应通过: %+v", got[0])
	}
	a2 := &Agent{strategyCfg: &config.StrategyConfig{RankMinPct: 2}}
	got2 := a2.applyRankGate([]Signal{
		{Code: "600002.SH", Action: "buy", Confidence: 0.9, Meta: map[string]float64{"rank_score": 90}},
	})
	if got2[0].Action != "buy" || got2[0].Meta["rank_score"] != 1 {
		t.Fatalf("minPct>1 应夹到 1 后通过: %+v", got2[0])
	}
}
