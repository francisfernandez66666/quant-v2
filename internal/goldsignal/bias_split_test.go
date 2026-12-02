// bias_split_test.go —— §GOLD-BIAS-SPLIT（2026-12-03）判断条与技术面分栏的回归锁。
//
// 锁的核心是**两栏可以不一致**：宏观降级（Bias=neutral）时，盘面站上基准且距压力够，
// 技术面必须给 bullish，而判断条（InstrumentBias）仍然 neutral —— 这正是用户看到的
// "一直观望但盘面在涨"的成因。任何把两者合并的改动都会让这条红。
package goldsignal

import (
	"testing"
)

func techQuote(price, prev float64) Quote {
	return Quote{Symbol: SymbolAU0, Price: price, PrevRef: prev, Valid: true}
}

func TestTechnicalDirectionBullishWhileBiasNeutral(t *testing.T) {
	q := techQuote(783.62, 776.82) // +0.88%
	sr := SupportResistance{Support: 737.92, Resistance: 795.60, OK: true}
	tech, reason := TechnicalDirection(q, sr)
	if tech != "bullish" || reason != "above_ref_room" {
		t.Fatalf("技术面应偏多（站上基准且距压力 %.2f%%），实得 %s/%s",
			(sr.Resistance/q.Price-1)*100, tech, reason)
	}
	macro := MacroSnapshot{Bias: "neutral"}
	if got := InstrumentBias(q, sr, macro); got != "neutral" {
		t.Fatalf("判断条在宏观 neutral 时必须仍是 neutral（多空不对称是设计），实得 %s", got)
	}
}

func TestTechnicalDirectionBrokeSupport(t *testing.T) {
	q := techQuote(730.0, 737.0)
	sr := SupportResistance{Support: 737.92, Resistance: 795.60, OK: true}
	tech, reason := TechnicalDirection(q, sr)
	if tech != "bearish" || reason != "broke_support" {
		t.Fatalf("跌破支撑×0.99 应偏空，实得 %s/%s", tech, reason)
	}
}

func TestTechnicalDirectionDropTwoPct(t *testing.T) {
	q := techQuote(97.0, 100.0) // -3%
	sr := SupportResistance{Support: 90.0, Resistance: 120.0, OK: true}
	tech, reason := TechnicalDirection(q, sr)
	if tech != "bearish" || reason != "drop_2pct" {
		t.Fatalf("较基准跌 2%% 以上应偏空，实得 %s/%s", tech, reason)
	}
}

func TestTechnicalDirectionNoSRIsNeutral(t *testing.T) {
	q := techQuote(100, 99)
	tech, reason := TechnicalDirection(q, SupportResistance{})
	if tech != "neutral" || reason != "none" {
		t.Fatalf("支撑压力不可用时技术面只能 neutral（不臆造），实得 %s/%s", tech, reason)
	}
}

// 降级子因：没配 LLM 必须写 llm_nil（旧实现只写"资讯判断暂不可用"，四种故障同脸）。
func TestJudgeMacroDegradedReasonLLMNil(t *testing.T) {
	m := JudgeMacro(nil, nil, nil)
	if m.DegradedReason != "llm_nil" {
		t.Fatalf("未配置 LLM 时降级原因应为 llm_nil，实得 %q", m.DegradedReason)
	}
	if m.Bias != "neutral" {
		t.Fatalf("降级时 Bias 必须 neutral（不臆造方向），实得 %q", m.Bias)
	}
}
