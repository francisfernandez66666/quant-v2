// exactcost.go §TQ-COST-OPT（2026-12-30）：精确非凸双边成本与整手邻域修复纯函数。
//
// 本文件只被 ordbudget.Compute 在 NoTradeGateSet=true（默认关）时调用；关态零行为漂移、
// 不接线 engine_order.go。成本缺参（ImpactCalibrated=false / 价格<=0）返回 ok=false，
// 绝不返回 0 冒充零成本。English: exact non-convex round-trip cost + integer lot repair.
package ordbudget

import "math"

// ExactCostRates 精确双边成本费率；CommissionRate/StampSellRate 为小数费率，
// SpreadRoundTripBps/ImpactRoundTripBps 已是往返 bp（避免双倍计算）。
type ExactCostRates struct {
	CommissionRate     float64
	MinCommission      float64
	StampSellRate      float64
	SpreadRoundTripBps float64
	ImpactRoundTripBps float64
	ImpactCalibrated   bool
}

// ExactRoundTripCostBps 计算往返总成本（bp）：佣金双边（每边最低佣金非凸跳跃）+ 卖出印花税 +
// 往返价差 + 往返冲击。任一费率负、名义额<=0 或 ImpactCalibrated=false 返回 (0,false)。
func ExactRoundTripCostBps(notional float64, rates ExactCostRates) (bps float64, ok bool) {
	if notional <= 0 || !rates.ImpactCalibrated {
		return 0, false
	}
	if rates.CommissionRate < 0 || rates.MinCommission < 0 || rates.StampSellRate < 0 ||
		rates.SpreadRoundTripBps < 0 || rates.ImpactRoundTripBps < 0 {
		return 0, false
	}
	commissionYuan := 2 * math.Max(notional*rates.CommissionRate, rates.MinCommission)
	stampYuan := notional * rates.StampSellRate
	spreadYuan := notional * rates.SpreadRoundTripBps / 10000.0
	impactYuan := notional * rates.ImpactRoundTripBps / 10000.0
	total := commissionYuan + stampYuan + spreadYuan + impactYuan
	return total / notional * 10000.0, true
}

// IntegerRepair 仅枚举 {baseQty, baseQty-lot}（不得抬高已算预算），并约束 qty<=existingMaxQty；
// 按净额（alpha 收益 − 往返成本元）选优。缺 alpha（nil）/成本不可得/无有效候选返回 ok=false。
func IntegerRepair(baseQty, lot, existingMaxQty int, price, budget float64, alphaBps *float64, rates ExactCostRates) (qty int, netValue float64, ok bool) {
	if alphaBps == nil || lot <= 0 || price <= 0 || budget <= 0 || baseQty < 0 {
		return 0, 0, false
	}
	if !rates.ImpactCalibrated {
		return 0, 0, false
	}
	candidates := []int{baseQty, baseQty - lot}
	bestQty := 0
	bestNet := math.Inf(-1)
	for _, q := range candidates {
		if q <= 0 {
			continue
		}
		if q%lot != 0 {
			continue
		}
		if existingMaxQty > 0 && q > existingMaxQty {
			continue
		}
		notional := float64(q) * price
		if notional > budget+moneyEpsilon {
			continue
		}
		costBps, cok := ExactRoundTripCostBps(notional, rates)
		if !cok {
			continue
		}
		net := (*alphaBps/10000.0 - costBps/10000.0) * notional
		if net > bestNet {
			bestNet = net
			bestQty = q
		}
	}
	if bestQty <= 0 {
		return 0, 0, false
	}
	return bestQty, bestNet, true
}
