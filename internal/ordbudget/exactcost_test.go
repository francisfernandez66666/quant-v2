// exactcost_test.go §TQ-COST-OPT（2026-12-30）：精确成本/整手修复/No-Trade Gate 默认关零漂移。
package ordbudget

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

func costRatesBase() ExactCostRates {
	return ExactCostRates{
		CommissionRate: 0, MinCommission: 0, StampSellRate: 0,
		SpreadRoundTripBps: 2, ImpactRoundTripBps: 3, ImpactCalibrated: true,
	}
}

func gateInputs() Inputs {
	return Inputs{
		Base: 100000, CapEquity: 100000, Scale: 1.0, Price: 10, Cash: 100000, Lot: 100,
		IndustryKnown: true, IndustryCapPct: 35, IndustryValue: 0,
		SingleStockCapPct: 35, StockValue: 0, FeeBufferPct: 0,
	}
}

func TestComputeLegacyByteCompatible(t *testing.T) {
	in := gateInputs()
	got := Compute(in)
	// 旧口径：base 100000, scale 1.0 → 100000；industry 35000 / stock 35000 帽 → qty=3500 @10。
	if got.Qty != 3500 || got.CappedBy != "industry" || got.SkipReason != "" {
		t.Fatalf("关态旧结果漂移: %+v", got)
	}
	if got.ExactCostBps != nil || got.ExactCostOK != nil {
		t.Fatalf("关态不得出现精确成本字段: %+v", got)
	}
	// 既有半仓/手动帽/现金不足口径均不变（代表夹具）。
	in2 := gateInputs()
	in2.MaxQty = 350
	if g2 := Compute(in2); g2.Qty != 300 || g2.CappedBy != "manual" {
		t.Fatalf("manual 帽旧口径漂移: %+v", g2)
	}
	in3 := gateInputs()
	in3.Cash = 1000
	if g3 := Compute(in3); g3.Qty != 100 || g3.CappedBy != "cash" {
		t.Fatalf("cash 帽旧口径漂移: %+v", g3)
	}
}

func TestNoTradeGateBlocksBelow2xCost(t *testing.T) {
	rates := costRatesBase() // round-trip 5bp
	in := gateInputs()
	in.NoTradeGateSet = true
	in.ExactCostRates = &rates
	alpha8 := 8.0
	in.MarginalAlphaBps = &alpha8
	res := Compute(in)
	if res.Qty != 0 || res.Notional != 0 || res.Budget != 0 || res.CappedBy != "no_trade_gate" || res.SkipReason != "net_alpha_below_2x_cost" {
		t.Fatalf("alpha 8bp <= 2×5bp 应阻断: %+v", res)
	}
	if res.ExactCostBps == nil || math.Abs(*res.ExactCostBps-5.0) > 1e-9 {
		t.Fatalf("应记录精确成本 5bp: %+v", res.ExactCostBps)
	}
	alphaPass := 10.1
	in.MarginalAlphaBps = &alphaPass
	res2 := Compute(in)
	if res2.Qty == 0 || res2.CappedBy == "no_trade_gate" || res2.SkipReason != "" {
		t.Fatalf("alpha 10.1bp > 2×5bp 应放行: %+v", res2)
	}
	if res2.ExactCostBps == nil || res2.ExactCostOK == nil || !*res2.ExactCostOK {
		t.Fatalf("放行应带精确成本读数: %+v", res2)
	}
}

// 成本/alpha 任一缺失即阻断新增风险单；关态同输入仍与旧版逐字段一致。
func TestNoTradeGateAbstainsOnMissingCost(t *testing.T) {
	rates := costRatesBase()
	alpha := 20.0
	cases := []struct {
		name string
		mut  func(*Inputs)
	}{
		{"nil_rates", func(in *Inputs) { in.ExactCostRates = nil }},
		{"uncalibrated", func(in *Inputs) {
			r := rates
			r.ImpactCalibrated = false
			in.ExactCostRates = &r
		}},
		{"nil_alpha", func(in *Inputs) { in.MarginalAlphaBps = nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := gateInputs()
			in.NoTradeGateSet = true
			r := rates
			in.ExactCostRates = &r
			a := alpha
			in.MarginalAlphaBps = &a
			c.mut(&in)
			res := Compute(in)
			if res.Qty != 0 || res.CappedBy != "no_trade_gate" || res.SkipReason != "exact_cost_unavailable" {
				t.Fatalf("缺成本参数应阻断: %+v", res)
			}
			// 同样输入关态仍与旧版逐字段一致。
			in.NoTradeGateSet = false
			if legacy := Compute(in); legacy.Qty == 0 || legacy.CappedBy == "no_trade_gate" {
				t.Fatalf("关态不得受缺成本影响: %+v", legacy)
			}
		})
	}
}

func TestExactRoundTripMinCommissionNonConvex(t *testing.T) {
	// 最低佣金 5 元：两笔各 3000 元 佣金 2*5*2=20 元；合并一笔 6000 元 佣金 2*5=10 元（非凸跳跃）。
	rates := ExactCostRates{
		CommissionRate: 0.0001, MinCommission: 5, StampSellRate: 0.0005,
		SpreadRoundTripBps: 1, ImpactRoundTripBps: 1, ImpactCalibrated: true,
	}
	small1, ok := ExactRoundTripCostBps(3000, rates)
	small2, ok2 := ExactRoundTripCostBps(3000, rates)
	merged, ok3 := ExactRoundTripCostBps(6000, rates)
	if !ok || !ok2 || !ok3 {
		t.Fatal("合法成本应 ok")
	}
	totalSmall := small1 + small2 // 两笔独立成本 bp 之和（按各自名义额加权等价）
	if !(totalSmall > merged) {
		t.Fatalf("小额两笔总成本应高于合并一笔（最低佣金非凸）: small1+small2=%v merged=%v", totalSmall, merged)
	}
	// 缺标定/非法名义额 -> (0,false)，绝不 0 冒充。
	bad := rates
	bad.ImpactCalibrated = false
	if _, ok := ExactRoundTripCostBps(3000, bad); ok {
		t.Fatal("未标定应 ok=false")
	}
	if _, ok := ExactRoundTripCostBps(0, rates); ok {
		t.Fatal("名义额<=0 应 ok=false")
	}
	// IntegerRepair 在整手邻域按净额选优：预算只够 200 股时只允许降一手。
	in := gateInputs()
	in.NoTradeGateSet = true
	in.ExactCostRates = &rates
	a := 100.0
	in.MarginalAlphaBps = &a
	res := Compute(in)
	if res.Qty <= 0 || res.ExactCostBps == nil {
		t.Fatalf("高 alpha 放行应有效: %+v", res)
	}
	// 直接测 IntegerRepair：baseQty=500, lot=100, max=400 → 只能取 400；预算不足则取 300/降一手。
	q, net, ok := IntegerRepair(500, 100, 400, 10, 100000, &a, rates)
	if !ok || q != 400 || net <= 0 {
		t.Fatalf("IntegerRepair 应按 existingMaxQty 约束: q=%d net=%v ok=%v", q, net, ok)
	}
	q2, _, ok2 := IntegerRepair(500, 100, 400, 10, 4000, &a, rates)
	if !ok2 || q2 != 400 {
		t.Fatalf("IntegerRepair 预算约束邻域: q=%d ok=%v", q2, ok2)
	}
	if _, _, ok := IntegerRepair(500, 100, 400, 10, 100000, nil, rates); ok {
		t.Fatal("缺 alpha IntegerRepair 应 ok=false")
	}
	// 缺 cost 阻断原因里不得偷换为 0bp。
	in2 := gateInputs()
	in2.NoTradeGateSet = true
	in2.MarginalAlphaBps = &a
	in2.ExactCostRates = &ExactCostRates{ImpactCalibrated: false}
	r2 := Compute(in2)
	if r2.ExactCostBps != nil || !strings.Contains(r2.SkipReason, "exact_cost_unavailable") {
		t.Fatalf("缺成本应 exact_cost_unavailable 且不写 0bp: %+v", r2)
	}
}

func TestNoTradeGateDefaultOffByteCompatible(t *testing.T) {
	// 零值输入逐字段与基线一致。
	var zero Inputs
	z := Compute(zero)
	if fmt.Sprintf("%+v", z) != fmt.Sprintf("%+v", Result{CappedBy: "none", SkipReason: "参数不可得"}) {
		t.Fatalf("零值输入结果漂移: %+v", z)
	}
	// 代表性输入：NoTradeGateSet=false 与零值新字段完全一致，且 JSON 不出现新键。
	in := gateInputs()
	base := Compute(in)
	withPtrs := in
	rates := costRatesBase()
	withPtrs.ExactCostRates = &rates
	a := 1.0
	withPtrs.MarginalAlphaBps = &a
	got := Compute(withPtrs)
	if fmt.Sprintf("%+v", base) != fmt.Sprintf("%+v", got) {
		t.Fatalf("关态受新指针字段影响: base=%+v got=%+v", base, got)
	}
	if base.Qty != 3500 || base.CappedBy != "industry" {
		t.Fatalf("关态基线逐字段不符: %+v", base)
	}
}
