// gate_amount_cap_20261231_test.go — §P2-GW-CAP 金额有限性与名义额重算锁（2026-12-31）。
package risk

import (
	"math"
	"strings"
	"testing"

	"quant-trading-v2/internal/config"
)

func TestCheckMaxOrderAmountFiniteAndNotional(t *testing.T) {
	g := &Gate{}
	cfg := config.DefaultQMTConfig()
	cfg.RiskGate.MaxOrderAmount = 10000
	cases := []struct {
		name string
		amt  float64
		px   float64
		qty  int
		want string // 非空=必须拒单
	}{
		{"normal", 9000, 10, 900, ""},
		{"declared_low_but_notional_high", 9000, 10, 1500, "超限"},
		{"nan_declared", math.NaN(), 10, 100, "非有限"},
		{"inf_price", 100, math.Inf(1), 100, "非有限"},
		{"nan_notional", 100, math.NaN(), 100, "非有限"},
	}
	for _, c := range cases {
		o := LiveOrder{Side: "买入", Code: "600519.SH", Qty: c.qty, Price: c.px, Amount: c.amt}
		got := g.checkMaxOrderAmount(cfg, o)
		if c.want == "" && got != "" {
			t.Fatalf("%s: unexpected reject %s", c.name, got)
		}
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Fatalf("%s: want %q in %q", c.name, c.want, got)
		}
	}
}
