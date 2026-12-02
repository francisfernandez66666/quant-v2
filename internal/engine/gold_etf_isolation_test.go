package engine

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/goldsignal"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/paper"
)

// TestFilterLiveEligibleBuysIdentity 验证个股分发恒等与黄金ETF剔除。
// 断言 5：纯个股输入逐元素相同；混合输入只剔除黄金ETF（含黄金股ETF）。
func TestFilterLiveEligibleBuysIdentity(t *testing.T) {
	stock := combat_agent.Signal{ID: "SIG1", Code: "600000", Name: "浦发"}
	physical := combat_agent.Signal{ID: "SIG2", Code: "518880", Name: "华安黄金ETF"}
	equity := combat_agent.Signal{ID: "SIG3", Code: "159562", Name: "华夏黄金股ETF"}
	other := combat_agent.Signal{ID: "SIG4", Code: "510300", Name: "沪深300ETF"}

	// 纯个股：逐元素相同（含顺序）。§A6-5 起判据是"资产门"（按账号传谓词）；
	// 这里用 nil（＝全放行）保持"个股恒等"这条断言的原意不变。
	in := []combat_agent.Signal{stock, other}
	out := filterLiveEligibleBuys(in, nil)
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
	out = filterLiveEligibleBuys(in, func(code, name string) bool {
		return !assetclass.IsGoldETF(code, name)
	})
	if len(out) != 2 {
		t.Fatalf("混合输入应剩2条，实到%d：%+v", len(out), out)
	}
	if out[0].Code != "600000" || out[1].Code != "510300" {
		t.Fatalf("剩余信号顺序/内容错误：%+v", out)
	}

	// 空切片：原样返回。
	if got := filterLiveEligibleBuys(nil, nil); len(got) != 0 {
		t.Fatalf("空输入应为空，实到 %+v", got)
	}
}

// mockPaper 只实现 buildGoldSignals 需要的 Holds 判定，避免依赖真实 paper 引擎。
type mockPaper struct{ held map[string]bool }

// Holds 只回报测试预设的裸码持仓，避免依赖真实 paper 引擎状态。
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
	if s.Code != "518880" || s.Action != "buy" {
		t.Errorf("代码须为裸码、动作须为英文 buy（paper 执行器口径），实到 %s %s", s.Code, s.Action)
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
	if len(got) != 1 || got[0].Action != "sell" || got[0].AlertType != "清仓" || got[0].Direction == "做空" {
		t.Fatalf("有持仓时应下发清仓卖出（英文 sell + 非做空方向）：%+v", got)
	}
}

// TestGoldEventLevelMapping 验证 Event.Level 三档映射。
func TestGoldEventLevelMapping(t *testing.T) {
	if goldEventLevel("high") != notify.LevelHigh || goldEventLevel("medium") != notify.LevelMedium || goldEventLevel("low") != notify.LevelLow {
		t.Fatal("Level 映射错误")
	}
}

// TestGoldBridgeUsesBareCodeAgainstRealPaper 用真实 paper.Engine 验证裸码口径能撮合。
// 不用裸码 mock——mock 正是掩盖「518880.SH 查不到裸码行情」这个缺陷的原因。
func TestGoldBridgeUsesBareCodeAgainstRealPaper(t *testing.T) {
	pe := paper.NewGoldTestEngine("")
	quotes := map[string]*data.StockInfo{
		"518880": {Code: "518880", Name: "华安黄金ETF", Price: 8.5},
	}
	buy := goldsignal.Event{
		ID: "gold@buy@20261130", Direction: "buy", Code: "518880", Market: "SH",
		Name: "华安黄金ETF", Price: 8.5, Time: time.Now(),
	}
	sigs := buildGoldSignals([]goldsignal.Event{buy}, pe)
	if len(sigs) != 1 || sigs[0].Code != "518880" {
		t.Fatalf("桥接必须输出裸码：%+v", sigs)
	}
	pe.OnSignals(sigs, quotes)
	if got := len(pe.Trades()); got != 1 {
		t.Fatalf("真实撮合应成交 1 笔，实到 %d（裸码口径断裂会在这里暴露）", got)
	}
}

// TestGoldBridgeSellsAllHoldingsRealPaper 用真实 paper.Engine 验证两只不同 ETF 都能被卖出。
func TestGoldBridgeSellsAllHoldingsRealPaper(t *testing.T) {
	pe := paper.NewGoldTestEngine("")
	quotes := map[string]*data.StockInfo{
		"518880": {Code: "518880", Name: "实物黄金ETF", Price: 8.5},
		"159562": {Code: "159562", Name: "黄金股ETF", Price: 1.5},
	}
	now := time.Now()
	// 注入昨日持仓（T+1：当日买入不可卖，卖出链路测试须用隔夜仓）。
	pe.SeedGoldTestHolding("518880", "实物黄金ETF", 1100, 8.5)
	pe.SeedGoldTestHolding("159562", "黄金股ETF", 6600, 1.5)
	sells := []goldsignal.Event{
		{ID: "gold@bear@20261130", Direction: "bear", Code: "518880", Market: "SH", Name: "实物黄金ETF", Price: 8.5, Time: now},
		{ID: "gold@bear@20261130", Direction: "bear", Code: "159562", Market: "SZ", Name: "黄金股ETF", Price: 1.5, Time: now},
	}
	sigs := buildGoldSignals(sells, pe)
	if len(sigs) != 2 {
		t.Fatalf("两只持仓应各出一条卖单，实到 %d", len(sigs))
	}
	pe.OnSignals(sigs, quotes)
	if pe.Holds("518880") || pe.Holds("159562") {
		t.Fatal("两只持仓都应被清仓（Direction=做空 会导致 SellAction 返回空）")
	}
}
