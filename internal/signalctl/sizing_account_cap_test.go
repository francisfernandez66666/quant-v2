package signalctl

import (
	"math"
	"testing"

	"quant-trading-v2/internal/config"
)

// TestSizingMarketFactorImmuneToAccountCaps 账户回撤只改 AccountScale，不改 MarketFactor/MarketScale/Scale。
func TestSizingMarketFactorImmuneToAccountCaps(t *testing.T) {
	a := baseRegime()
	a.SizeCfg.Mode = "power_mean"
	a.EmotionPhase = "退潮"
	b := a
	b.Account.EquityDrawdown = 0.20 // 0.10/0.20 = 0.5
	ra := ComputeSizing(a, baseSig())
	rb := ComputeSizing(b, baseSig())
	if math.Abs(ra.MarketFactor-rb.MarketFactor) > 1e-12 {
		t.Fatalf("MarketFactor 不得随回撤变化: %.6f vs %.6f", ra.MarketFactor, rb.MarketFactor)
	}
	if math.Abs(ra.MarketScale-rb.MarketScale) > 1e-12 {
		t.Fatalf("MarketScale 不得随回撤变化: %.6f vs %.6f", ra.MarketScale, rb.MarketScale)
	}
	if math.Abs(ra.Scale-rb.Scale) > 1e-12 {
		t.Fatalf("Scale 不得随回撤变化: %.6f vs %.6f", ra.Scale, rb.Scale)
	}
	if math.Abs(rb.AccountScale-0.5) > 1e-12 {
		t.Fatalf("AccountScale 期望 0.5，got %.6f", rb.AccountScale)
	}
	if ra.AccountScale != 0 {
		t.Fatalf("无回撤读数 AccountScale 应为 0（弃权），got %.6f", ra.AccountScale)
	}
}

// TestRiskBudgetCapStillCapsMarketScale riskBudgetCap 仍作为动态仓位上限制约 MarketScale/Scale，
// 不进入纯 MarketFactor，也不改 AccountScale。
func TestRiskBudgetCapStillCapsMarketScale(t *testing.T) {
	r := baseRegime()
	r.SizeCfg.Mode = "power_mean"
	r.BaseStopLossPct = 6
	r.StopLossOffsetPct = 3 // 6/9 = 0.6667
	res := ComputeSizing(r, baseSig())
	if math.Abs(res.MarketScale-6.0/9.0) > 1e-9 {
		t.Fatalf("MarketScale 应按 base/(base+offset) 缩小，got %.6f", res.MarketScale)
	}
	if math.Abs(res.MarketFactor-1.0) > 1e-12 {
		t.Fatalf("MarketFactor 不应含 riskBudgetCap，got %.6f", res.MarketFactor)
	}
	if res.AccountScale != 0 {
		t.Fatalf("AccountScale 不受 riskBudgetCap 影响，got %.6f", res.AccountScale)
	}
}

// TestDrawdownCapExplicitZeroDisables 显式 0 关闭 drawdownCap；缺键 nil 默认 0.10 生效。
func TestDrawdownCapExplicitZeroDisables(t *testing.T) {
	zero := 0.0
	r := baseRegime()
	r.Account.EquityDrawdown = 0.5
	r.SizeCfg.MaxDrawdownPct = &zero
	res := ComputeSizing(r, baseSig())
	if res.AccountScale != 0 {
		t.Fatalf("显式 0 应关闭 drawdownCap，AccountScale=0，got %.6f", res.AccountScale)
	}
	if res.MarketFactor <= 0 || math.Abs(res.MarketFactor-res.MarketScale) > 1e-12 {
		t.Fatalf("关闭 drawdownCap 不影响 MarketFactor/MarketScale: mf=%.6f ms=%.6f", res.MarketFactor, res.MarketScale)
	}
	// nil → 默认 0.10 → 0.10/0.5 = 0.2
	r2 := baseRegime()
	r2.Account.EquityDrawdown = 0.5
	r2.SizeCfg.MaxDrawdownPct = nil
	res2 := ComputeSizing(r2, baseSig())
	if math.Abs(res2.AccountScale-0.2) > 1e-12 {
		t.Fatalf("nil 应回默认 0.10，AccountScale 期望 0.2，got %.6f", res2.AccountScale)
	}
	// WithDefaults 不覆盖显式 0
	cfg := config.SizingConfig{MaxDrawdownPct: &zero}.WithDefaults()
	if cfg.MaxDrawdownPctOf() != 0 {
		t.Fatalf("WithDefaults 不得覆盖显式 0，got %v", cfg.MaxDrawdownPctOf())
	}
}

// TestDrawdownCapNegativeAbstains 负值 max_drawdown_pct 由 drawdownCap 当 <=0 弃权：
// AccountScale=0，且不影响 MarketFactor/MarketScale/Scale。
func TestDrawdownCapNegativeAbstains(t *testing.T) {
	neg := -0.05
	r := baseRegime()
	r.SizeCfg.Mode = "power_mean"
	r.Account.EquityDrawdown = 0.5
	r.SizeCfg.MaxDrawdownPct = &neg
	res := ComputeSizing(r, baseSig())
	if res.AccountScale != 0 {
		t.Fatalf("负值 max_drawdown_pct 应弃权 AccountScale=0, got %.6f", res.AccountScale)
	}
	noDD := baseRegime()
	noDD.SizeCfg.Mode = "power_mean"
	base := ComputeSizing(noDD, baseSig())
	if math.Abs(res.MarketFactor-base.MarketFactor) > 1e-12 ||
		math.Abs(res.MarketScale-base.MarketScale) > 1e-12 ||
		math.Abs(res.Scale-base.Scale) > 1e-12 {
		t.Fatalf("负值回撤不得影响 MarketFactor/MarketScale/Scale: %+v vs %+v", res, base)
	}
}
