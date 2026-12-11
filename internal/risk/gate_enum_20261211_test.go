// gate_enum_20261211_test.go — §RISK-GATES-EXPLICIT 行为腿（2026-12-11）。
//
// 守两件事：
//  1. 闸名清单 AllRiskGates() 与实际下单前置闸表 liveOrderChecks() **严格同源同序**
//     （side_unknown 在最前 + 15 道 checks）——以后新增/删除一道闸却漏登记一处，这条会红，
//     不用再靠人肉数代码。
//  2. 闸名全部非空且互不重复（重名会让 risk_gates 表的 gate 列聚合串账，读面排行失真）。
//
// English: behaviour tests for the typed risk-gate identifiers — the authoritative list
// AllRiskGates() must match the actual gate table liveOrderChecks() exactly in length and order,
// and every name must be non-empty and unique.
package risk

import (
	"testing"

	"quant-trading-v2/internal/config"
)

// TestAllRiskGatesMatchesChecks 闸名清单与闸表必须逐项一致（数量 + 顺序）。
// English: the authoritative gate list must equal the live check table in count and order.
func TestAllRiskGatesMatchesChecks(t *testing.T) {
	g := NewGate(nil, "", nil)
	var clamp int
	checks := g.liveOrderChecks(config.QMTConfig{}, LiveOrder{}, &clamp)
	all := AllRiskGates()

	// side_unknown 是入口前置闸，不在 checks 表里，故名单比 checks 多 1。
	if len(all) != len(checks)+1 {
		t.Fatalf("AllRiskGates 数量=%d，期望 liveOrderChecks 数量(=%d)+1（含入口 side_unknown）", len(all), len(checks))
	}
	if all[0] != GateSideUnknown {
		t.Fatalf("AllRiskGates 首项应为入口闸 %q，实际 %q", GateSideUnknown, all[0])
	}
	for i, c := range checks {
		if got, want := all[i+1], c.gate; got != want {
			t.Fatalf("第 %d 道闸名单=%q 与 checks=%q 不一致（顺序或登记漂移）", i+1, got, want)
		}
	}
}

// TestAllRiskGatesUniqueNonEmpty 闸名必须非空且互不重复。
// English: every gate name must be non-empty and unique.
func TestAllRiskGatesUniqueNonEmpty(t *testing.T) {
	seen := map[string]int{}
	for i, name := range AllRiskGates() {
		if name == "" {
			t.Fatalf("第 %d 道闸名为空", i)
		}
		if prev, dup := seen[name]; dup {
			t.Fatalf("闸名重复：%q 同时出现在第 %d 与第 %d 位", name, prev, i)
		}
		seen[name] = i
	}
}

// TestGateConstantValuesFrozen 闸常量值锁死在历史字符串上（改值会破坏 risk_gates 历史留痕聚合）。
// English: gate constant values are frozen to the historical literals so recorded rows keep aggregating.
func TestGateConstantValuesFrozen(t *testing.T) {
	want := map[string]string{
		GateSideUnknown:     "side_unknown",
		GateST:              "st",
		GateQuadrantBlock:   "quadrant_block",
		GateBlacklist:       "blacklist",
		GateMaxOrderAmount:  "max_order_amount",
		GateT1Sellable:      "t1_sellable",
		GateLimitUpDown:     "limit_up_down",
		GateStaleQuote:      "stale_quote",
		GatePriceCrossCheck: "price_cross_check",
		GateDayLoss:         "day_loss",
		GateConcentration:   "concentration",
		GateSectorExposure:  "sector_exposure",
		GateConceptExposure: "concept_exposure",
		GateBuyDiscipline:   "buy_discipline",
		GateWhitelist:       "whitelist",
		GateMaxPositions:    "max_positions",
	}
	for got, exp := range want {
		if got != exp {
			t.Fatalf("闸常量值被改：实际 %q，期望 %q", got, exp)
		}
	}
}
