// testing_export.go — 黄金桥接测试用的 paper.Engine 构造导出（§GOLD-LINKAGE）。
//
// 本文件只新增一个导出 helper，不改 paper 包任何既有实现或配置口径。
// 由 internal/engine 的黄金桥接测试调用，避免用裸码 mock 掩盖 code 口径缺陷。
// English: test-only exported constructor for gold bridge integration tests.
package paper

import (
	"path/filepath"
	"quant-trading-v2/internal/cntime"
)

// NewGoldTestEngine 构造黄金桥接测试用的最小自动模拟盘引擎。
// Enabled/AutoSell 打开，主池 "" 就绪，初始资金 10 万，单票 1 万，持仓上限 6。
// dir 为空时不读磁盘（纯内存测试）；非空时从该目录的 paper.json 加载历史。
func NewGoldTestEngine(dir string) *Engine {
	path := ""
	if dir != "" {
		path = filepath.Join(dir, "paper.json")
	}
	return New(Config{
		Enabled:        true,
		AutoSell:       true,
		FixedAmount:    10000,
		MaxPositions:   6,
		InitialCapital: 100000,
	}, path)
}

// SeedGoldTestHolding 为卖出测试注入「昨日」持仓，绕过 T+1 当日买入限制。
// 只写测试实例，不改任何既有撮合逻辑；成交时间固定为前一天。
func (e *Engine) SeedGoldTestHolding(code, name string, qty int, price float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.positions == nil {
		e.positions = make(map[string]*Position)
	}
	yesterday := cntime.Now().AddDate(0, 0, -1)
	e.positions[code] = &Position{
		Code: code, Name: name, Qty: qty, CostPrice: price,
		Cost: float64(qty) * price, SignalPrice: price,
		SignalAt: yesterday, FilledAt: yesterday, Mark: price,
	}
}
