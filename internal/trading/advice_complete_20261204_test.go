// advice_complete_20261204_test.go — §ADVICE-COMPLETE（2026-12-04）建议卡四列补齐。
//
// 覆盖方案 §301 的第 2/6/10/11/12/16 条里**不依赖引擎**的那一半：
//   - baseAdvice 一次补齐战法名（四条生产者共同受益）；
//   - attachAttribution 只补空位（统一投影填过的不覆盖）；
//   - 卖出方向建议量：减仓=半仓整手、止盈/止损=全部、零股行缺席；
//   - 加仓「什么价做」取信号决策价，缺则 missing（绝不用现价顶替）；
//   - SignalPricesFromLogs 只认当日最后一笔有价信号。
package trading

import (
	"math"
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// TestProfitPctSelfConsistentWithReplayedCost §304⑩：屏上 profit_pct 必须与"重放后的成本"
// 自洽。方案 §5.1 的 000995 取证三笔（1500@15.97 含费 5 / 卖 500@17 / 2500@16.98 含费 5）
// 回放出的每股成本由 store.TestRecomputeCostBasisReplay 逐分锁定（夹具来源见那条测试的 fills 顺序），
// 这里只锁展示层拿到这个成本后不再另算一份：现价 17.00 ⇒ (17-cost)/cost*100，逐值相等。
func TestProfitPctSelfConsistentWithReplayedCost(t *testing.T) {
	// 由 fills 回放公式得出：((1500*15.97+5)*(1000/1500) + 2500*16.98+5)/3500
	replayed := ((1500*15.97+5)*(1000.0/1500.0) + 2500*16.98 + 5) / 3500
	p := store.RealPosition{TsCode: "000995.SZ", Qty: 3500, CostPrice: replayed}
	const price = 17.00
	pa := baseAdvice(p, price, time.Now())
	want := (price - replayed) / replayed * 100
	if math.Abs(pa.ProfitPct-want) > 1e-9 {
		t.Fatalf("profit_pct 必须按重放成本自洽：got %.6f want %.6f (cost=%.6f)", pa.ProfitPct, want, replayed)
	}
}

func TestBaseAdviceFillsStrategyName(t *testing.T) {
	p := store.RealPosition{TsCode: "600580.SH", Name: "卧龙", Qty: 100, CostPrice: 10, Strategy: "dragon"}
	pa := baseAdvice(p, 11, time.Now())
	if pa.Strategy != "dragon" {
		t.Fatalf("原始战法键必须保留（白名单/归因都读它），got %q", pa.Strategy)
	}
	if pa.StrategyName == "" || pa.StrategyName == "dragon" {
		t.Fatalf("展示名应被翻译成中文（或 fac_ 原样），got %q", pa.StrategyName)
	}
}

func TestAttachAttributionFillsBlanksOnly(t *testing.T) {
	rows := []PositionAdvice{
		{Action: "减仓", Strategy: "double_bump"},                                        // 旧五路：两列都空
		{Action: "止盈", Strategy: "dragon", StrategyName: "已填名", SignalKind: "sell_tp"}, // 统一投影：已填
		{Action: "持有"}, // 没有腿
	}
	attachAttribution(rows)
	if rows[0].StrategyName == "" || rows[0].SignalKind == "" {
		t.Fatalf("旧五路行应被补齐：%+v", rows[0])
	}
	if rows[1].StrategyName != "已填名" || rows[1].SignalKind != "sell_tp" {
		t.Fatalf("已填的列不许被覆盖：%+v", rows[1])
	}
	if rows[2].StrategyName != "" || rows[2].SignalKind != "" {
		t.Fatalf("持有行没有战法也没有腿，不许凭空补：%+v", rows[2])
	}
}

func TestAttachSuggestedSellSizing(t *testing.T) {
	rows := []PositionAdvice{
		{Action: "减仓", Qty: 1000},
		{Action: "止盈", Qty: 800},
		{Action: "止损", Qty: 300},
		{Action: "减仓", Qty: 50}, // 零股行：半仓不足一手 ⇒ 缺席
		{Action: "持有", Qty: 500},
	}
	attachSuggestedSellSizing(rows)
	if rows[0].SuggestQty != 500 {
		t.Fatalf("减仓应为半仓整手 500，got %d", rows[0].SuggestQty)
	}
	if rows[1].SuggestQty != 800 {
		t.Fatalf("止盈是全部（§TP-LADDER 的卖半是载体另一条腿），got %d", rows[1].SuggestQty)
	}
	if rows[2].SuggestQty != 300 {
		t.Fatalf("止损是全部，got %d", rows[2].SuggestQty)
	}
	if rows[3].SuggestQty != 0 {
		t.Fatalf("不足一手应缺席（0=omitempty），got %d", rows[3].SuggestQty)
	}
	if rows[4].SuggestQty != 0 {
		t.Fatalf("持有行不该有建议量，got %d", rows[4].SuggestQty)
	}
	// 恰好 1 手：半仓 0.5 手不足一手 ⇒ 补一手（执行侧既有语义）。
	one := []PositionAdvice{{Action: "减仓", Qty: 100}}
	attachSuggestedSellSizing(one)
	if one[0].SuggestQty != 100 {
		t.Fatalf("1 手减仓应补一手=100，got %d", one[0].SuggestQty)
	}
}

func TestAdviceSignalLineOfAddUsesSignalPrice(t *testing.T) {
	p := store.RealPosition{TsCode: "600580.SH", Qty: 100, CostPrice: 10}
	got, src := adviceSignalLineOf(p, adviceActionAdd, map[string]float64{"600580": 9.87})
	if math.Abs(got-9.87) > 1e-9 || src != store.SignalPriceSignal {
		t.Fatalf("加仓「什么价做」应取信号决策价 9.87/signal，got %.4f/%s", got, src)
	}
	if got, src := adviceSignalLineOf(p, adviceActionAdd, nil); got != 0 || src != store.SignalPriceMissing {
		t.Fatalf("无信号记录时必须 missing（不许拿现价/成本顶替），got %.4f/%s", got, src)
	}
	// 止损/减仓仍走成本线，不受信号价影响。
	sl, srcSL := adviceSignalLineOf(p, "止损", map[string]float64{"600580": 9.87})
	if sl == 9.87 || srcSL != store.SignalPriceLine {
		t.Fatalf("止损线必须仍是成本线（signal 档不许串到止损），got %.4f/%s", sl, srcSL)
	}
}

func TestSignalPricesFromLogs(t *testing.T) {
	now := time.Now()
	logs := []combat_agent.SignalLog{
		{ProcessTime: now.Add(-2 * time.Minute), Signals: []combat_agent.Signal{
			{Code: "600580", Price: 9.5}, {Code: "000001", Price: 0},
		}},
		{ProcessTime: now.Add(-1 * time.Minute), Signals: []combat_agent.Signal{
			{Code: "600580.SH", Price: 9.87}, {Code: "000001", Price: 11.2},
		}},
	}
	got := SignalPricesFromLogs(logs)
	if len(got) != 2 {
		t.Fatalf("应只留两只有价票，got %+v", got)
	}
	if got["600580"] != 9.87 {
		t.Fatalf("同票应后写覆盖前写（最后一笔），got %.2f", got["600580"])
	}
	if got["000001"] != 11.2 {
		t.Fatalf("Price=0 的批次不许写 0，后续有价应生效，got %.2f", got["000001"])
	}
	if SignalPricesFromLogs(nil) != nil {
		t.Fatalf("空输入应返回 nil（缺席不是空 map 的语义差别留给调用方判 len）")
	}
}

// TestAdviseAddRowCarriesSignalPrice §ADVICE-COMPLETE D 的**接线腿**（不是纯函数腿）：
// 加仓行的「什么价做」必须在 Advise 的装配点真的被填上。
// 背景：adviceSignalLineOf 有 case adviceActionAdd 分支，但 addAdvice 只判"该不该加"、
// 从不调用它 ⇒ 只加分支不接装配点，加仓行永远「—」，分支变成死码（本批实查到的缺陷形状）。
func TestAdviseAddRowCarriesSignalPrice(t *testing.T) {
	positions := []store.RealPosition{
		{TsCode: "600580.SH", Name: "卧龙", Qty: 100, CostPrice: 10, HighestPrice: 10},
	}
	mk := func(sigPrices map[string]float64) PositionAdvice {
		in := AdviceInput{
			Positions:    positions,
			Cfg:          config.QMTConfig{},
			Quotes:       map[string]*data.StockInfo{"600580": {Price: 11}},
			SignalPrices: sigPrices,
		}
		cards, _ := Advise(in)
		for _, c := range cards {
			if c.Action == adviceActionAdd {
				return c
			}
		}
		t.Fatalf("夹具应产出一张加仓卡，实得 %+v", cards)
		return PositionAdvice{}
	}
	got := mk(map[string]float64{"600580": 10.42})
	if math.Abs(got.SignalPrice-10.42) > 1e-9 || got.SignalPriceSource != store.SignalPriceSignal {
		t.Fatalf("加仓行必须带当日决策价 10.42/signal（装配点没接 ⇒ 屏上恒「—」），实得 %.4f/%s",
			got.SignalPrice, got.SignalPriceSource)
	}
	if math.Abs(got.RefPrice-11) > 1e-9 {
		t.Fatalf("现价 11 必须留在 RefPrice，不许被信号价顶掉，实得 %.4f", got.RefPrice)
	}
	// 没有 signal_records 时如实 missing（不是 0 价、更不是拿现价顶替）。
	miss := mk(nil)
	if miss.SignalPrice != 0 || miss.SignalPriceSource != store.SignalPriceMissing {
		t.Fatalf("无决策价时必须 missing，实得 %.4f/%s", miss.SignalPrice, miss.SignalPriceSource)
	}
}

// TestAttachSuggestedSellSizingExportedForExtraCards §ADVICE-COMPLETE C 的**追加卡**腿（2026-12-04 六查补）。
//
// 做空战法清仓卡在 engine/scoring_loop 里是 Advise 返回之后才追加的，走不到 Advise 内那次收口，
// 旧实现「做多少」恒「未计算」。导出同一个函数体给引擎补一次，判据仍只有一处。
func TestAttachSuggestedSellSizingExportedForExtraCards(t *testing.T) {
	extra := []PositionAdvice{
		{Action: "止损", Qty: 700}, // 做空战法清仓
		{Action: "减仓", Qty: 1000},
	}
	AttachSuggestedSellSizing(extra)
	if extra[0].SuggestQty != 700 {
		t.Fatalf("追加的止损卡必须给全部 700，实得 %d（屏上会显示「未计算」）", extra[0].SuggestQty)
	}
	if extra[1].SuggestQty != 500 {
		t.Fatalf("减仓仍走半仓整手 500，实得 %d", extra[1].SuggestQty)
	}
}
