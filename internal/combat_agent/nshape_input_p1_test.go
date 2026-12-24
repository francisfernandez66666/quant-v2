// nshape_input_p1_test.go — §NSHAPE-EVENT-QUANT（2026-12-24）buildCtx 四态映射与 MACD 透传。
package combat_agent

import (
	"testing"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy_engine"
)

// TestBuildCtxD1StateMapping D1 对象五态映射：
// RetryPending→pending、<0→negative、>0→positive、0→neutral、nil→absent；
// 同时保留 EventDesc/StockPE/LLMD1Score 旧语义不变。
func TestBuildCtxD1StateMapping(t *testing.T) {
	cases := []struct {
		name string
		d1   *D1Score
		want string
		llm  float64
	}{
		{"pending", &D1Score{Score: 0, RetryPending: true}, "pending", 0},
		{"negative", &D1Score{Score: -17}, "negative", -17},
		{"positive", &D1Score{Score: 32, Reason: "利好在手"}, "positive", 32},
		{"neutral", &D1Score{Score: 0}, "neutral", 0},
		{"absent", nil, "absent", 0},
	}
	for _, c := range cases {
		ctx := buildCtx(&strategy_engine.StockMarketData{Code: "600000"}, "启动", c.d1, "利好", 18.5)
		if ctx.D1State != c.want {
			t.Fatalf("%s: D1State=%q 期望 %q", c.name, ctx.D1State, c.want)
		}
		if ctx.LLMD1Score != c.llm {
			t.Fatalf("%s: LLMD1Score=%v 期望 %v", c.name, ctx.LLMD1Score, c.llm)
		}
		if ctx.EventDesc != "利好" || ctx.StockPE != 18.5 || ctx.EmotionPhase != "启动" {
			t.Fatalf("%s: 旧字段语义被改动: %+v", c.name, ctx)
		}
	}
	// RetryPending 优先于分数符号：即使 Score>0 也先标 pending（失败占位不得当正向）。
	pendingWithScore := buildCtx(nil, "启动", &D1Score{Score: 30, RetryPending: true}, "", 0)
	if pendingWithScore.D1State != "pending" || pendingWithScore.LLMD1Score != 30 {
		t.Fatalf("RetryPending 应优先映 pending 且保留 LLM 分: %+v", pendingWithScore)
	}
}

// TestBuildIntradayBMinuteMACD 分钟 MACD 三值透传 + 空 K 线不 panic。
func TestBuildIntradayBMinuteMACD(t *testing.T) {
	md := &strategy_engine.StockMarketData{
		Code:       "600000",
		Price:      11.2,
		MinuteMACD: data.MACD{DIF: 0.12, DEA: 0.08, Bar: 0.08},
	}
	ib := buildIntradayB(md)
	if ib.MinuteMACDDIF != 0.12 || ib.MinuteMACDDEA != 0.08 || ib.MinuteMACDBar != 0.08 {
		t.Fatalf("分钟 MACD 未透传: %+v", ib)
	}
	// 空 K 线不得越界切片（旧 panic 点）。
	_ = buildIntradayB(&strategy_engine.StockMarketData{})
}
