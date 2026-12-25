// news_gate_cumulate_test.go §EARLY-NEWS-CUMULATE（owner 2026-12-03）
//
// 锁住跨轮累积语义：快照以"上一轮内存快照"为基底，本轮分覆盖同码，
// 本轮没重算的旧票保留；正翻负/负翻正/转中性必须对称清理，避免盒子同时看到利好与利空。
// 全部内存装配，不依赖库与网络（d1_scores 表无 user_id，本批刻意不读库）。
package engine

import (
	"testing"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
)

// cumulateEngine 造一个带"上一轮快照"的最小引擎（同日基底）。
func cumulateEngine(t *testing.T, base *NewsGateSnapshot) *Engine {
	t.Helper()
	e := mkNewsGateEngine(t)
	e.newsGate = base
	return e
}

// todayKey 与生产 buildNewsGateSnapshot 的 Day 格式一致（带横杠）。
func todayKey() string { return cntime.Now().Format("2006-01-02") } // 与 buildNewsGateSnapshot 同源北京日

// TestNewsGateCumulatesPriorRounds 基底 A(+30)/B(+20)，本轮只算 C(+25)
// ⇒ 快照 positive 含 A/B/C 三只：本轮没重算的旧票不丢。
func TestNewsGateCumulatesPriorRounds(t *testing.T) {
	e := cumulateEngine(t, &NewsGateSnapshot{
		Day:           todayKey(),
		PositiveCodes: map[string]float64{"600001": 30, "600002": 20},
		NegativeCodes: map[string]string{},
	})
	in := map[string]combat_agent.D1Score{
		"600003": {Score: 25},
	}
	snap := e.buildNewsGateSnapshot(in, nil, nil, e.newsGateCfg())
	for _, code := range []string{"600001", "600002", "600003"} {
		if _, ok := snap.PositiveCodes[code]; !ok {
			t.Fatalf("累积快照应含 %s, got %+v", code, snap.PositiveCodes)
		}
	}
	if len(snap.NegativeCodes) != 0 {
		t.Fatalf("无利空票, got %+v", snap.NegativeCodes)
	}
}

// TestNewsGateReversalOverridesPrior 基底 A(+30)，本轮 A(−20)
// ⇒ negative 含 A、positive **不含** A（正翻负必须清旧利好，否则盒子双账）。
func TestNewsGateReversalOverridesPrior(t *testing.T) {
	e := cumulateEngine(t, &NewsGateSnapshot{
		Day:           todayKey(),
		PositiveCodes: map[string]float64{"600001": 30},
		NegativeCodes: map[string]string{},
	})
	in := map[string]combat_agent.D1Score{
		"600001": {Score: -20, Reason: "利空公告"},
	}
	snap := e.buildNewsGateSnapshot(in, nil, nil, e.newsGateCfg())
	if _, ok := snap.PositiveCodes["600001"]; ok {
		t.Fatal("正翻负后旧利好必须移除")
	}
	if _, ok := snap.NegativeCodes["600001"]; !ok {
		t.Fatal("正翻负后应进利空表")
	}
}

// TestNewsGateBackToNeutral 基底 A(+30)，本轮 A(+10)
// ⇒ positive/negative 都不含 A（中性档清理）。
func TestNewsGateBackToNeutral(t *testing.T) {
	e := cumulateEngine(t, &NewsGateSnapshot{
		Day:           todayKey(),
		PositiveCodes: map[string]float64{"600001": 30},
		NegativeCodes: map[string]string{},
	})
	in := map[string]combat_agent.D1Score{"600001": {Score: 10}}
	snap := e.buildNewsGateSnapshot(in, nil, nil, e.newsGateCfg())
	if _, ok := snap.PositiveCodes["600001"]; ok {
		t.Fatal("转到 0~16 中性档应清旧利好")
	}
	if _, ok := snap.NegativeCodes["600001"]; ok {
		t.Fatal("中性档不应进利空表")
	}
}

// TestNewsGateRetryPendingKeepsBase 基底 A(+30)，本轮 A 标 RetryPending
// ⇒ positive 仍含 A（LLM 失败不抹旧分，待下轮重试）。
func TestNewsGateRetryPendingKeepsBase(t *testing.T) {
	e := cumulateEngine(t, &NewsGateSnapshot{
		Day:           todayKey(),
		PositiveCodes: map[string]float64{"600001": 30},
		NegativeCodes: map[string]string{},
	})
	in := map[string]combat_agent.D1Score{
		"600001": {Score: 0, RetryPending: true},
	}
	snap := e.buildNewsGateSnapshot(in, nil, nil, e.newsGateCfg())
	if got := snap.PositiveCodes["600001"]; got != 30 {
		t.Fatalf("RetryPending 不抹基底旧分, got %v want 30", got)
	}
}

// TestNewsGateCrossDayStartsEmpty 基底是昨日快照 ⇒ 不沿用，只含本轮分。
func TestNewsGateCrossDayStartsEmpty(t *testing.T) {
	yesterday := cntime.Now().AddDate(0, 0, -1).Format("2006-01-02")
	e := cumulateEngine(t, &NewsGateSnapshot{
		Day:           yesterday,
		PositiveCodes: map[string]float64{"600001": 30},
		NegativeCodes: map[string]string{},
	})
	in := map[string]combat_agent.D1Score{"600002": {Score: 25}}
	snap := e.buildNewsGateSnapshot(in, nil, nil, e.newsGateCfg())
	if _, ok := snap.PositiveCodes["600001"]; ok {
		t.Fatal("跨日基底不得沿用昨日票")
	}
	if _, ok := snap.PositiveCodes["600002"]; !ok {
		t.Fatal("本轮票应正常入池")
	}
	if snap.Day != todayKey() {
		t.Fatalf("snap.Day 应为当日带横杠格式, got %s", snap.Day)
	}
}
