// distinct_cap_test.go — 第 2 步验收：持有股票种类数硬上限在撮合层的拦截。
//
// 核心验收点（本需求的靶心）：dynamic 预算模式下 MaxPositions 退场，但 MaxDistinctStocks
// 作为独立硬上限必须照常生效——否则这个字段就白加了。
// 另外锁定：0=不设限（向后兼容）、加仓不增加种类数因此不受限、手动/自动两条路径都拦。
package paper

import (
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
)

// distinctCapCfg 造一个 dynamic 模式的引擎配置：MaxPositions=1（该模式下会退场），
// MaxDistinctStocks=1（独立硬上限，必须生效）。
func distinctCapCfg(cap int) Config {
	return Config{
		Enabled: true, InitialCapital: 100000, FixedAmount: 9999,
		MaxPositions: 1, MaxDistinctStocks: cap,
		BudgetMode: "dynamic", SizingEnabled: true, SizingShadow: false,
		SingleStockCapPct: 35,
	}
}

// TestDistinctCapBindsUnderDynamic 核心验收：dynamic 下种类上限照常拦截新开仓。
// 第一只票买入成功；第二只不同票在 MaxDistinctStocks=1 时必须被拒（errMaxDistinct）。
func TestDistinctCapBindsUnderDynamic(t *testing.T) {
	pe := New(distinctCapCfg(1), "")
	pe.SetSizingContext(1.0, 1.0, 1.0, 1.0, false, nil, 1.0, 1.0)
	if err := pe.BuyExInPool("600000.SH", "浦发", "龙头", "", 10, 0, 100, dynQuotes("600000.SH")); err != nil {
		t.Fatalf("第一只票应买入成功: %v", err)
	}
	// 第二只不同票：MaxPositions=1 已退场（见 dynbudget_v3_test），但种类上限=1 必须拦住。
	if err := pe.BuyExInPool("600001.SH", "华夏", "龙头", "", 10, 0, 100, dynQuotes("600001.SH")); err == nil {
		t.Fatal("dynamic 下 MaxDistinctStocks=1 应拒绝第二只票")
	}
	if got := len(pe.Positions()); got != 1 {
		t.Fatalf("种类上限应把持仓停留在 1 只, got %d", got)
	}
}

// TestDistinctCapZeroUnlimited 零值=不设限：老账号行为不变，dynamic 下可开多只票。
func TestDistinctCapZeroUnlimited(t *testing.T) {
	pe := New(distinctCapCfg(0), "")
	pe.SetSizingContext(1.0, 1.0, 1.0, 1.0, false, nil, 1.0, 1.0)
	for _, code := range []string{"600000.SH", "600001.SH"} {
		if err := pe.BuyExInPool(code, "测试", "龙头", "", 10, 0, 100, dynQuotes(code)); err != nil {
			t.Fatalf("不设限时买入 %s 应成功: %v", code, err)
		}
	}
	if got := len(pe.Positions()); got != 2 {
		t.Fatalf("不设限应可持有 2 只, got %d", got)
	}
}

// TestDistinctCapAllowsAddToHeld 加仓不增加种类数：已持有该票时，即便种类已满也应允许加仓。
// 这条锁住"只拦新开仓（addPos==nil / !held）"的口径，避免误伤加仓。
func TestDistinctCapAllowsAddToHeld(t *testing.T) {
	pe := New(distinctCapCfg(1), "")
	pe.SetSizingContext(1.0, 1.0, 1.0, 1.0, false, nil, 1.0, 1.0)
	quotes := dynQuotes("600000.SH")
	if err := pe.BuyExInPool("600000.SH", "浦发", "龙头", "", 10, 0, 100, quotes); err != nil {
		t.Fatalf("首笔买入失败: %v", err)
	}
	before := pe.positions["600000.SH"].Qty
	// 同一只票再加仓：种类数未增加，应放行。
	if err := pe.BuyExInPool("600000.SH", "浦发", "龙头", "", 10, 0, 100, quotes); err != nil {
		t.Fatalf("已持仓加仓不应被种类上限拦截: %v", err)
	}
	if after := pe.positions["600000.SH"].Qty; after <= before {
		t.Fatalf("加仓应增加股数, before=%d after=%d", before, after)
	}
	if got := len(pe.Positions()); got != 1 {
		t.Fatalf("加仓不应增加种类数, got %d", got)
	}
}

// TestDistinctCapBlocksAutoSignal 自动撮合路径（OnSignals）同样受种类上限约束，且留拒绝痕迹。
func TestDistinctCapBlocksAutoSignal(t *testing.T) {
	pe := New(distinctCapCfg(1), "")
	pe.SetSizingContext(1.0, 1.0, 1.0, 1.0, false, nil, 1.0, 1.0)
	pe.SetStrategyPools([]string{"dragon"})
	now := time.Now()
	quotes := map[string]*data.StockInfo{
		"600000.SH": {Code: "600000.SH", Price: 10, ChangePct: 1},
		"600001.SH": {Code: "600001.SH", Price: 10, ChangePct: 1},
	}
	buy := func(code string) combat_agent.Signal {
		return combat_agent.Signal{Code: code, Name: "测试", Strategy: "龙头", StrategyType: "dragon",
			Direction: "做多", Action: "buy", Price: 10, GeneratedAt: now}
	}
	pe.OnSignals([]combat_agent.Signal{buy("600000.SH")}, quotes) // 第一只成交
	pe.OnSignals([]combat_agent.Signal{buy("600001.SH")}, quotes) // 第二只应被种类上限拒
	if got := len(pe.Positions()); got != 1 {
		t.Fatalf("自动撮合种类上限应停留在 1 只, got %d", got)
	}
}
