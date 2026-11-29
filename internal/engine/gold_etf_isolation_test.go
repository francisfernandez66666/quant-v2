package engine

import (
	"strings"
	"testing"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/goldsignal"
	"quant-trading-v2/internal/notify"
)

// TestFilterLiveEligibleBuysIdentity 验证个股分发恒等与黄金ETF剔除。
// 断言 5：纯个股输入逐元素相同；混合输入只剔除黄金ETF（含黄金股ETF）。
func TestFilterLiveEligibleBuysIdentity(t *testing.T) {
	stock := combat_agent.Signal{ID: "SIG1", Code: "600000", Name: "浦发"}
	physical := combat_agent.Signal{ID: "SIG2", Code: "518880", Name: "华安黄金ETF"}
	equity := combat_agent.Signal{ID: "SIG3", Code: "159562", Name: "华夏黄金股ETF"}
	other := combat_agent.Signal{ID: "SIG4", Code: "510300", Name: "沪深300ETF"}

	// 纯个股：逐元素相同（含顺序）。
	in := []combat_agent.Signal{stock, other}
	out := filterLiveEligibleBuys(in)
	if len(out) != len(in) {
		t.Fatalf("个股恒等失败：len=%d want=%d", len(out), len(in))
	}
	for i := range in {
		// Signal 含 map 字段不可直接比较，逐字段断言 ID/Code/Name。
		if out[i].ID != in[i].ID || out[i].Code != in[i].Code || out[i].Name != in[i].Name {
			t.Errorf("个股信号 %d 被改变：%+v want %+v", i, out[i], in[i])
		}
	}

	// 混合输入：只剔除两只黄金ETF，个股与非黄金基金顺序不变。
	in = []combat_agent.Signal{stock, physical, equity, other}
	out = filterLiveEligibleBuys(in)
	if len(out) != 2 {
		t.Fatalf("混合输入应剩2条，实到%d：%+v", len(out), out)
	}
	if out[0].Code != "600000" || out[1].Code != "510300" {
		t.Fatalf("剩余信号顺序/内容错误：%+v", out)
	}

	// 空切片：原样返回。
	if got := filterLiveEligibleBuys(nil); len(got) != 0 {
		t.Fatalf("空输入应为空，实到 %+v", got)
	}
}

// mockPaper 只实现 buildGoldSignals 需要的 Holds 判定，避免依赖真实 paper 引擎。
type mockPaper struct{ held map[string]bool }

func (m *mockPaper) Holds(code string) bool { return m.held[code] }

// TestGoldBridgeBypassesStrategyGate 验证 Event→Signal 映射：走主池、绕过 signalctl。
func TestGoldBridgeBypassesStrategyGate(t *testing.T) {
	buy := goldsignal.Event{
		ID: "gold@buy@20261129", Direction: "buy", Code: "518880", Market: "SH",
		Name: "华安黄金ETF", Level: "medium", Price: 8.5, Text: "支撑位共振",
	}
	pe := &mockPaper{held: map[string]bool{}}
	sigs := buildGoldSignals([]goldsignal.Event{buy}, pe)
	if len(sigs) != 1 {
		t.Fatalf("应产生1条买入信号，实到%d", len(sigs))
	}
	s := sigs[0]
	if s.StrategyType != "" {
		t.Errorf("黄金信号须走主池（StrategyType 空），实到 %q", s.StrategyType)
	}
	if s.Confidence != 1.0 {
		t.Errorf("Confidence 应为 1.0，实到 %.2f", s.Confidence)
	}
	if s.Code != "518880.SH" || s.Action != "买入" {
		t.Errorf("代码/动作错误：%s %s", s.Code, s.Action)
	}
	if !strings.Contains(s.Reason, "黄金信号不参与个股评分") {
		t.Error("文案须标注黄金信号不参与个股评分")
	}

	// 卖出事件：仅投递给持有该标的的账号。
	sell := goldsignal.Event{
		ID: "gold@bear@20261129", Direction: "bear", Code: "518880", Market: "SH",
		Name: "华安黄金ETF", Level: "high", Price: 8.0, Text: "长期看空",
	}
	if got := buildGoldSignals([]goldsignal.Event{sell}, &mockPaper{held: map[string]bool{}}); len(got) != 0 {
		t.Fatal("无持仓时卖出信号不得下发")
	}
	got := buildGoldSignals([]goldsignal.Event{sell}, &mockPaper{held: map[string]bool{"518880": true}})
	if len(got) != 1 || got[0].Action != "卖出" || got[0].AlertType != "清仓" {
		t.Fatalf("有持仓时应下发清仓卖出：%+v", got)
	}
}

// TestGoldEventLevelMapping 验证 Event.Level 三档映射。
func TestGoldEventLevelMapping(t *testing.T) {
	if goldEventLevel("high") != notify.LevelHigh || goldEventLevel("medium") != notify.LevelMedium || goldEventLevel("low") != notify.LevelLow {
		t.Fatal("Level 映射错误")
	}
}
