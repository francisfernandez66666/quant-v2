package combat_agent

import (
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy"
	strategy_engine "quant-trading-v2/internal/strategy_engine"
)

// momentumTestMD 构造有完整日 K 与行情快照的动量判据夹具。
func momentumTestMD() *strategy_engine.StockMarketData {
	kl := make([]data.KLine, 30)
	for i := range kl {
		kl[i] = data.KLine{Open: 10, High: 11, Low: 9, Close: 10 + float64(i)/100, Volume: 100000, Amount: 1000000}
	}
	return &strategy_engine.StockMarketData{
		Price: 10.5, ChangePct: 2,
		KLines: kl,
		Quote:  &data.StockInfo{Price: 10.5, Open: 10, PrevClose: 10, Close: 10, Volume: 100000, Amount: 100000000, ChangePct: 2},
	}
}

// TestMomentumAdmissionDefaultOff 新键全 0=off 时四道准入闸必须全放行。
func TestMomentumAdmissionDefaultOff(t *testing.T) {
	if !momentumAdmissionOK(momentumTestMD(), config.MomentumConfig{}, time.Now()) {
		t.Fatal("新键全 0=off 时必须放行（零行为变更）")
	}
}

// TestMomentumAdmissionGates 成交额/当日涨幅/量比/追高四闸逐条可拦可放。
func TestMomentumAdmissionGates(t *testing.T) {
	md := momentumTestMD()
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		cfg  config.MomentumConfig
		want bool
	}{
		{"min_amount", config.MomentumConfig{MinAmount: 2e8}, false},
		{"max_intraday_gain_ratio", config.MomentumConfig{MaxIntradayGainPct: 0.01}, false},
		{"min_vol_ratio", config.MomentumConfig{MinVolRatio: 1000}, false},
		{"chase_gap", config.MomentumConfig{ChaseMaxGapPct: 0.01}, false},
		{"all_pass", config.MomentumConfig{MinAmount: 5e7, MaxIntradayGainPct: 0.05, MinVolRatio: 0.1, ChaseMaxGapPct: 0.1}, true},
	}
	for _, tc := range cases {
		if got := momentumAdmissionOK(md, tc.cfg, now); got != tc.want {
			t.Errorf("%s got=%v want=%v", tc.name, got, tc.want)
		}
	}
}

// TestMomentumExitGates 动量失败退出三条腿（分数回落/时间止损/MA10）各自可拦。
func TestMomentumExitGates(t *testing.T) {
	kl := make([]strategy.KLine, 12)
	for i := range kl {
		kl[i] = strategy.KLine{Close: 10}
	}
	ctx := &strategy.ExitContext{
		CurPrice:  9.5,
		EntryAt:   "2026-01-02",
		EntryMeta: map[string]float64{"momentum_score": 80},
		DailyK:    kl,
	}
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	if r := momentumExit(ctx, now, config.MomentumConfig{}); r != nil {
		t.Fatalf("全关时不得退出, got %+v", r)
	}
	if r := momentumExit(ctx, now, config.MomentumConfig{ExitScoreDrop: 85}); r == nil || r.Priority != strategy.P2 {
		t.Fatalf("分数回落应减半, got %+v", r)
	}
	ctx.CurPrice = 10.5 // 站上 MA10，专测时间止损
	if r := momentumExit(ctx, now, config.MomentumConfig{FailExitDays: 2}); r == nil || r.Priority != strategy.P3 {
		t.Fatalf("时间止损应触发, got %+v", r)
	}
	ctx.EntryMeta["momentum_score"] = 95
	ctx.CurPrice = 9.0 // 10 日均线=10，跌破；任一新键打开才启用整条动量退出腿
	kl2 := make([]strategy.KLine, 12)
	for i := range kl2 {
		kl2[i] = strategy.KLine{Close: 10}
	}
	ctx.DailyK = kl2
	if r := momentumExit(ctx, now, config.MomentumConfig{ExitScoreDrop: 85}); r == nil || r.Priority != strategy.P1 {
		t.Fatalf("跌破 MA10 应清仓, got %+v", r)
	}
}
