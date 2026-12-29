// cmd/derive_carrier_params/daily_bars_pump_derive_test.go — 日 K 泵吞吐键派生同源锁（2026-12-29）。
//
// 锁三件事：collectDailyBarsPump 恰好打出两枚静态键、值与 internal/config 访问器同源、
// source 标签唯一指向 carrier_knobs.go 的 CarrierDailyBarsPump* 族，避免派生层出现阈值字面量。
//
// English: locks the two daily-K pump throughput derived keys and their single source of truth.
package main

import (
	"math"
	"testing"

	cfg "quant-trading-v2/internal/config"
)

// TestCollectDailyBarsPump 校验两键派生值、类型与来源标签。
func TestCollectDailyBarsPump(t *testing.T) {
	const pumpSrc = "internal/config/carrier_knobs.go:CarrierDailyBarsPump*"
	c := newCollector()
	collectDailyBarsPump(c)
	if len(c.params) != 2 || len(c.prov) != 2 {
		t.Fatalf("collectDailyBarsPump key count = %d/%d, want 2/2", len(c.params), len(c.prov))
	}
	rawBudget, ok := c.params["daily_bars_pump_budget_sec"]
	if !ok {
		t.Fatal("缺少 daily_bars_pump_budget_sec")
	}
	budget, ok := rawBudget.(float64)
	if !ok || math.Abs(budget-cfg.CarrierDailyBarsPumpBudgetSec()) > 1e-9 {
		t.Fatalf("daily_bars_pump_budget_sec 值/类型不符: %v (%T)", rawBudget, rawBudget)
	}
	if c.prov["daily_bars_pump_budget_sec"] != pumpSrc {
		t.Fatalf("daily_bars_pump_budget_sec 来源不符: %s", c.prov["daily_bars_pump_budget_sec"])
	}
	rawItems, ok := c.params["daily_bars_pump_max_items"]
	if !ok {
		t.Fatal("缺少 daily_bars_pump_max_items")
	}
	items, ok := rawItems.(int)
	if !ok || items != cfg.CarrierDailyBarsPumpMaxItems() {
		t.Fatalf("daily_bars_pump_max_items 值/类型不符: %v (%T)", rawItems, rawItems)
	}
	if c.prov["daily_bars_pump_max_items"] != pumpSrc {
		t.Fatalf("daily_bars_pump_max_items 来源不符: %s", c.prov["daily_bars_pump_max_items"])
	}
}
