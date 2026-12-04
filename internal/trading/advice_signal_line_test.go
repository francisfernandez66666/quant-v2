// advice_signal_line_test.go — §SIGNAL-ATTRIBUTION（2026-12-03）：
// 持仓建议卡上的「什么价做」必须是**触发线**，不是轮次现价。
//
// 背景形态：旧实现写 `pa.SignalPrice = v.RefPrice` 却把 source 标成 line，
// 屏幕上是"按触发线推导 10.50"而 10.50 其实是当时的盘口价——复盘时会把追高
// 读成纪律触发。本批改为：止损/减仓按持仓成本 × 载体同源比例还原；
// 止盈（依赖当日烘参阶段/峰值）与做空战法清仓（无成本比例线）标 missing，
// 前端显示「—」，绝不拿现价或成交价顶替。
//
// English: advice cards must answer "what price does this act at" with the actual trigger
// line, never with RefPrice. Cost-based stop-loss/reduce lines come from config's single
// source; take-profit (day-baked plan) and short-tactic exits report "missing".
package trading

import (
	"math"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// TestAdviceSignalLineOfDerivesFromCost 成本比例线：止损/减仓走 config 真源，其余缺数。
func TestAdviceSignalLineOfDerivesFromCost(t *testing.T) {
	p := store.RealPosition{TsCode: "600000.SH", Qty: 100, CostPrice: 10}
	wantSL := 10 * config.CarrierStopLossRatio()
	wantRD := 10 * config.CarrierReduceRatio()

	if got, src := adviceSignalLineOf(p, "止损", nil); math.Abs(got-wantSL) > 1e-9 || src != store.SignalPriceLine {
		t.Fatalf("止损线应为 cost×CarrierStopLossRatio()=%.4f/line，实得 %.4f/%s", wantSL, got, src)
	}
	if got, src := adviceSignalLineOf(p, "减仓", nil); math.Abs(got-wantRD) > 1e-9 || src != store.SignalPriceLine {
		t.Fatalf("减仓线应为 cost×CarrierReduceRatio()=%.4f/line，实得 %.4f/%s", wantRD, got, src)
	}
	// 止盈依赖当日烘参 tp_plan（阶段/峰值/板宽），本层拿不到 ⇒ 缺数，不猜。
	if got, src := adviceSignalLineOf(p, "止盈", nil); got != 0 || src != store.SignalPriceMissing {
		t.Fatalf("止盈线在展示层无读数时必须 missing，实得 %.4f/%s", got, src)
	}
	// 成本未知（0/负）时任何比例都不成立 ⇒ missing。
	if got, src := adviceSignalLineOf(store.RealPosition{TsCode: "600000.SH", CostPrice: 0}, "止损", nil); got != 0 || src != store.SignalPriceMissing {
		t.Fatalf("成本未知时必须 missing，实得 %.4f/%s", got, src)
	}
}

// TestAdviseSellProjectionSignalPriceIsLine 投影卡接线：现价进 RefPrice，线价进 SignalPrice。
func TestAdviseSellProjectionSignalPriceIsLine(t *testing.T) {
	positions := []store.RealPosition{
		{TsCode: "600000.SH", Name: "浦发", Qty: 100, CostPrice: 10, Amount: 1000},
	}
	in := AdviceInput{
		Positions:      positions,
		SellUnifiedOn:  true,
		Cfg:            config.QMTConfig{},
		SellProjection: []UnifiedSellView{{TsCode: "600000.SH", Action: "止损", Level: "高", RefPrice: 10.5, Reason: "破线"}},
	}
	cards, _ := Advise(in)
	if len(cards) != 1 {
		t.Fatalf("期望 1 张卖出投影卡，got %d", len(cards))
	}
	card := cards[0]
	wantLine := 10 * config.CarrierStopLossRatio()
	if math.Abs(card.RefPrice-10.5) > 1e-9 {
		t.Fatalf("RefPrice 必须保留轮次现价 10.5，实得 %.4f", card.RefPrice)
	}
	if math.Abs(card.SignalPrice-wantLine) > 1e-9 || card.SignalPriceSource != store.SignalPriceLine {
		t.Fatalf("信号价应为线价 %.4f/line（不是现价 10.5），实得 %.4f/%s", wantLine, card.SignalPrice, card.SignalPriceSource)
	}
	if card.SignalPrice == card.RefPrice {
		t.Fatal("信号价与现价相同 ⇒ 又是拿现价冒充线价")
	}
}

// TestDisciplineAdviceCarriesCostLine 纪律裁决卡（sell_unified_mode=shadow 时的主产出路径）
// 也要带线价：引擎在 shadow 下走 DiscTracker.ProbeAll，旧实现那张卡没有任何 SignalPrice，
// 屏上一律「—」——等于 owner 要的"什么价做"在最常见的模式下永远空着。
func TestDisciplineAdviceCarriesCostLine(t *testing.T) {
	p := store.RealPosition{TsCode: "600000.SH", Qty: 100, CostPrice: 10}
	now := time.Now()

	trim := disciplineAdvice(&Decision{Action: ActionTrim, Line: LineReduce, Reason: "减仓线"}, p, 9.5, now, nil)
	if trim == nil || trim.Action != "减仓" {
		t.Fatalf("期望减仓卡，got %+v", trim)
	}
	if want := 10 * config.CarrierReduceRatio(); math.Abs(trim.SignalPrice-want) > 1e-9 || trim.SignalPriceSource != store.SignalPriceLine {
		t.Fatalf("减仓卡信号价应为 cost×CarrierReduceRatio()=%.4f/line，实得 %.4f/%s", want, trim.SignalPrice, trim.SignalPriceSource)
	}
	if trim.SignalPrice == trim.RefPrice {
		t.Fatal("减仓卡信号价与现价相同 ⇒ 又拿现价冒充线价")
	}

	closeSL := disciplineAdvice(&Decision{Action: ActionClose, Line: LineStopLoss, Reason: "止损"}, p, 9.0, now, nil)
	if closeSL == nil || closeSL.Action != "止损" {
		t.Fatalf("期望止损卡，got %+v", closeSL)
	}
	if want := 10 * config.CarrierStopLossRatio(); math.Abs(closeSL.SignalPrice-want) > 1e-9 || closeSL.SignalPriceSource != store.SignalPriceLine {
		t.Fatalf("止损卡信号价应为 cost×CarrierStopLossRatio()=%.4f/line，实得 %.4f/%s", want, closeSL.SignalPrice, closeSL.SignalPriceSource)
	}

	// 止盈/移动止盈依赖当日烘参阶段与峰值 ⇒ 缺数（屏上「—」），不是 0 也不是现价。
	tp := disciplineAdvice(&Decision{Action: ActionClose, Line: LineTakeProfit, Reason: "止盈"}, p, 12.0, now, nil)
	if tp == nil || tp.SignalPrice != 0 || tp.SignalPriceSource != store.SignalPriceMissing {
		t.Fatalf("止盈卡必须 missing，实得 %+v", tp)
	}
}
