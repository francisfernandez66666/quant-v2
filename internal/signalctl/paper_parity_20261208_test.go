// paper_parity_20261208_test.go — §PAPER-PARITY 行为腿（2026-12-08）。
//
// 模拟盘卖出阶梯与实盘载体对齐后，必须能证明四件事：
//  1. 尾随清仓线在"峰值武装 + 回撤够深"时成立，**且不要求浮盈**（跌破成本也照走）；
//  2. 峰值没武装（未达成本 +PeakArmPct）时不许触发——否则新建仓一次小回撤就清仓；
//  3. 止盈成本闸：现价在成本附近时止盈线不成立（平价出货＝倒贴手续费）；
//  4. 同轮同时满足"尾随清仓"与"止盈"时，整仓离场优先（2026-12-08 的教训是该走没走掉）。
//
// 为什么单独一个文件：这是纸面通道与实盘通道"同一把尺子"的判据，混进 sell_test.go
// 会让"哪一批改动坏了"在失败信息里读不出来。
package signalctl

import (
	"testing"
	"time"
)

// parityCtl 构造一个只跑纸面通道的控制器（默认纪律：7% 止损 / 4% 减仓 / 15% 止盈 / 7% 回撤）。
func parityCtl() *Controller {
	return New()
}

// TestPaperParityClearFiresBelowCost 跌破成本时尾随清仓成立（本批的核心）。
//
// 直接喂"峰值已到位"的状态：走 judge 时移动止盈会先锁线（+10% 回撤 8% 就够），
// 那样测到的是移动止盈，不是这条补洞的腿。
func TestPaperParityClearFiresBelowCost(t *testing.T) {
	now := st(10, 0)
	// 成本 10、峰值 11（已武装 3%）、现价 9.9（跌破成本 1%，自峰值回撤 10%）。
	in := SellInput{Code: "000995.SZ", EntryPrice: 10, CurPrice: 9.9}
	state := &sellState{HighPrice: 11.0}
	p := sellParams{sl: 7, reduce: 4, tp: 15, pb: 7, dm: 2, exitMin: 0,
		clearRetr: 7, peakArm: 3, costGate: true}
	got, _, why := sellProbe(state, in, now, p)
	if got == nil || got.Line != SellLineClear {
		t.Fatalf("锁定线 = %v, want clear（why=%s）", got.Line, why)
	}
}

// TestPaperParityPeakArmGate 峰值没武装时不许清仓。
func TestPaperParityPeakArmGate(t *testing.T) {
	c := parityCtl()
	now := st(10, 0)
	// 峰值只到 10.1（+1% < PeakArmPct 3%），随后回撤 7% 到 9.39。
	in := SellInput{Code: "000001.SZ", EntryPrice: 10, CurPrice: 10.1}
	_ = judge(c, "000001.SZ", in, now)
	in.CurPrice = 9.39
	d := judge(c, "000001.SZ", in, now.Add(20*time.Minute))
	if d != nil && d.Line == SellLineClear {
		t.Fatalf("峰值未武装却触发了尾随清仓: %+v", d)
	}
}

// TestPaperParityCostGateBlocksBreakevenTakeProfit 成本闸：平价不许走止盈。
func TestPaperParityCostGateBlocksBreakevenTakeProfit(t *testing.T) {
	now := st(10, 0)
	// 止盈线默认 +15%，这里把止盈点压到 0.05% 以制造"平价止盈"的形态。
	in := SellInput{Code: "000002.SZ", EntryPrice: 10, CurPrice: 10.005}
	state := &sellState{HighPrice: 10.005}
	p := sellParams{sl: 7, reduce: 4, tp: 0.01, pb: 7, dm: 2, exitMin: 0,
		clearRetr: 7, peakArm: 3, costGate: true}
	got, d, why := sellProbe(state, in, now, p)
	if d != nil && d.Line == SellLineTakeProfit {
		t.Fatalf("平价止盈没有被成本闸挡住: %+v (why=%s)", d, why)
	}
	_ = got
}

// TestPaperParityProfitStillOwnedByTakeProfit 有浮盈时不抢止盈/移动止盈的活。
//
// 尾随清仓只补"跌破成本后没有任何腿"的那个洞；+20% 回撤 7% 仍应交给移动止盈，
// 否则"卖一半让利润跑"会被整仓清仓顶掉（另一个方向的错）。
func TestPaperParityProfitStillOwnedByTakeProfit(t *testing.T) {
	now := st(10, 0)
	in := SellInput{Code: "000003.SZ", EntryPrice: 10, CurPrice: 12.0}
	state := &sellState{HighPrice: 13.0}
	p := sellParams{sl: 7, reduce: 4, tp: 15, pb: 7, dm: 2, exitMin: 0,
		clearRetr: 7, peakArm: 3, costGate: true}
	got, _, why := sellProbe(state, in, now, p)
	if got == nil || got.Line == SellLineClear {
		t.Fatalf("有浮盈时不该由尾随清仓接管（line=%v why=%s）", got.Line, why)
	}
}
