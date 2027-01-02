// §502 §LIVE-PRUNE-EMPTY-FEED：全量链空买入集也必须执行探针清理，
// 子集链（prune=false）保持提前返回，防止 5s 子集误清全量探针。
package engine

import (
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

// TestDispatchLiveEmptyFeedPrunesProbes 建 A 探针后全量链连续喂空买入集，
// 超过确认窗后 A 重现时首次 Admit 必须是 hold（不能直接满窗放行）。
func TestDispatchLiveEmptyFeedPrunesProbes(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	a := combat_agent.Signal{ID: "A", Code: "600000", Name: "A", Strategy: "龙头",
		StrategyType: "dragon", Direction: "做多", Action: "buy", Price: 10}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}
	now := liveTestNow()

	e.dispatchLive([]combat_agent.Signal{a}, live, true, now) // 建首探针
	// 连续空买入集（超过 5 分钟确认窗）：旧实现直接 return，探针永不清。
	for i := 1; i <= 8; i++ {
		e.dispatchLive(nil, live, true, now.Add(time.Duration(i)*time.Minute))
	}
	// A 重现：若空喂清理生效，必须从首探针重新计窗 → hold、零下单。
	e.dispatchLive([]combat_agent.Signal{a}, live, true, now.Add(9*time.Minute))
	if len(*orders) != 0 {
		t.Fatalf("空全量喂入应已清理探针，A 重现不得即刻下单, got %+v", *orders)
	}
	if d := e.liveDecisionOf(a); d == nil || d.Verdict != signalctl.VerdictHold {
		t.Fatalf("A 重现首次 Admit 应为 hold, got %+v", d)
	}
}

// TestDispatchLiveEmptyFeedSubsetNoPrune prune=false 空买入集仍提前返回，不触碰 Evaluate。
func TestDispatchLiveEmptyFeedSubsetNoPrune(t *testing.T) {
	e, _, _, orders := newQMTEngine(t, nil)
	a := combat_agent.Signal{ID: "A", Code: "600000", Name: "A", Strategy: "龙头",
		StrategyType: "dragon", Direction: "做多", Action: "buy", Price: 10}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}
	now := liveTestNow()

	e.dispatchLive([]combat_agent.Signal{a}, live, true, now)                    // 全量建探针
	e.dispatchLiveSource(nil, live, false, now.Add(8*time.Minute), false)        // 子集空喂不清理
	e.dispatchLive([]combat_agent.Signal{a}, live, true, now.Add(8*time.Minute)) // 满窗放行
	if len(*orders) != 1 {
		t.Fatalf("子集空喂不得清理探针，满窗应放行 1 单, got %+v", *orders)
	}
}
