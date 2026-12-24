// execquality_test.go — §NSHAPE-EVENT-QUANT P2-② 执行质量纯函数单测：
// 滑点符号/缺价跳过、延迟非法与负值跳过、北京 30 分钟桶（宿主时区无关）、
// box log 解析、空样本 FillProbability/Median/P90 返回 nil、不改入参。
package eventstudy

import (
	"math"
	"testing"
)

func TestExecQualitySlippageSignAndSkip(t *testing.T) {
	if got, ok := SlippageBps("买入", 10.2, 10.0); !ok || math.Abs(got-200.0) > 1e-9 {
		t.Fatalf("买入滑点应为 +200bp: %v %v", got, ok)
	}
	if got, ok := SlippageBps("卖出", 9.9, 10.0); !ok || math.Abs(got-100.0) > 1e-9 {
		t.Fatalf("卖出滑点应为 +100bp: %v %v", got, ok)
	}
	for _, c := range []struct {
		side  string
		price float64
		sig   float64
	}{
		{"买入", 0, 10},
		{"买入", 10, 0},
		{"买入", -1, 10},
		{"卖出", 10, -1},
		{"hold", 10, 10},
		{"", 10, 10},
	} {
		if _, ok := SlippageBps(c.side, c.price, c.sig); ok {
			t.Fatalf("非法输入应跳过: %+v", c)
		}
	}
	if got, ok := VWAPGapBps(10.2, 10.0); !ok || math.Abs(got-200.0) > 1e-9 {
		t.Fatalf("VWAP gap 应为 +200bp: %v %v", got, ok)
	}
	if _, ok := VWAPGapBps(0, 10); ok {
		t.Fatal("orderPrice<=0 应返回 false")
	}
	if _, ok := VWAPGapBps(10, 0); ok {
		t.Fatal("vwap<=0 应返回 false")
	}
}

func TestExecQualityLatencySkipsInvalidAndNegative(t *testing.T) {
	if got, ok := LatencySeconds("2026-12-01 09:30:00", "2026-12-01 09:30:05"); !ok || got != 5 {
		t.Fatalf("延迟应为 5 秒: %v %v", got, ok)
	}
	if got, ok := LatencySeconds("2026-12-01 09:30:00", "2026-12-01 09:30:00"); !ok || got != 0 {
		t.Fatalf("同时刻延迟应为 0: %v %v", got, ok)
	}
	if _, ok := LatencySeconds("", "2026-12-01 09:30:05"); ok {
		t.Fatal("空 created_at 应跳过")
	}
	if _, ok := LatencySeconds("2026-12-01 09:30:00", ""); ok {
		t.Fatal("空 traded_at 应跳过")
	}
	if _, ok := LatencySeconds("bad", "2026-12-01 09:30:05"); ok {
		t.Fatal("非法格式应跳过")
	}
	if _, ok := LatencySeconds("2026-12-01 09:30:05", "2026-12-01 09:30:00"); ok {
		t.Fatal("负延迟应跳过")
	}
}

// TestExecQualityBucketsBeijing 校验北京时间半小时桶边界（午休/收盘后为 unknown，UTC 口径一致）。
func TestExecQualityBucketsBeijing(t *testing.T) {
	cases := []struct {
		ts   string
		want string
		ok   bool
	}{
		{"2026-12-01 09:30:00", "09:30-10:00", true},
		{"2026-12-01 09:59:59", "09:30-10:00", true},
		{"2026-12-01 10:00:00", "10:00-10:30", true},
		{"2026-12-01 11:29:59", "11:00-11:30", true},
		{"2026-12-01 11:30:00", "", false},
		{"2026-12-01 12:15:00", "", false},
		{"2026-12-01 13:00:00", "13:00-13:30", true},
		{"2026-12-01 14:59:59", "14:30-15:00", true},
		{"2026-12-01 15:00:00", "", false},
		// UTC 01:30 = 北京时间 09:30：固定 UTC+8，不受宿主 TZ 影响。
		{"2026-12-01T01:30:00Z", "09:30-10:00", true},
		{"", "", false},
		{"not-a-time", "", false},
	}
	for _, c := range cases {
		got, ok := BucketsTimeHHMM(c.ts)
		if ok != c.ok || got != c.want {
			t.Fatalf("BucketsTimeHHMM(%q) = (%q,%v)，期望 (%q,%v)", c.ts, got, ok, c.want, c.ok)
		}
	}
}

func TestExecQualityParseBoxGateLog(t *testing.T) {
	kind, counts, total, ok := ParseBoxGateLog(
		"2026-12-24 10:00:00 [STRATEGY] ns_buy_gates total=4 vwap_pullback_passed=1 confirm_rounds=2 vwap_premium=1 bad=xx")
	if !ok || kind != "ns_buy_gates" || total != 4 {
		t.Fatalf("ns_buy_gates 解析失败: kind=%q total=%d ok=%v", kind, total, ok)
	}
	if counts["vwap_pullback_passed"] != 1 || counts["confirm_rounds"] != 2 ||
		counts["vwap_premium"] != 1 || counts["total"] != 4 {
		t.Fatalf("ns_buy_gates counts 不符: %+v", counts)
	}
	if _, hasBad := counts["bad"]; hasBad {
		t.Fatalf("非数值 token 不应入 counts: %+v", counts)
	}

	kind, counts, total, ok = ParseBoxGateLog(
		"rule_state kind=n_shape total=3 positive=1 neutral=1 negative=0 pending=0 absent=1 not_evaluated=0 macd_present=1 macd_absent=1 macd_insufficient=1")
	if !ok || kind != "rule_state" || total != 3 {
		t.Fatalf("rule_state 解析失败: kind=%q total=%d ok=%v", kind, total, ok)
	}
	if counts["positive"] != 1 || counts["absent"] != 1 || counts["macd_insufficient"] != 1 {
		t.Fatalf("rule_state counts 不符: %+v", counts)
	}
	if _, _, _, ok := ParseBoxGateLog("rule_state kind=dragon total=1"); ok {
		t.Fatal("非 n_shape rule_state 不应命中")
	}
	if _, _, _, ok := ParseBoxGateLog("random line total=1"); ok {
		t.Fatal("无关行不应命中")
	}
	if _, _, _, ok := ParseBoxGateLog(""); ok {
		t.Fatal("空行不应命中")
	}
}

func TestExecQualityFillProbabilityNilOnEmpty(t *testing.T) {
	if FillProbability(0, 0) != nil || FillProbability(1, 0) != nil {
		t.Fatal("无样本应返回 nil")
	}
	if FillProbability(-1, 2) != nil || FillProbability(3, 2) != nil {
		t.Fatal("非法计数应返回 nil")
	}
	if v := FillProbability(1, 2); v == nil || *v != 0.5 {
		t.Fatalf("1/2 应为 0.5: %v", v)
	}
	if v := FillProbability(0, 2); v == nil || *v != 0 {
		t.Fatalf("0/2 应为真实的 0.0: %v", v)
	}
	if MedianPtr(nil) != nil || P90Ptr(nil) != nil || MedianPtr([]float64{}) != nil {
		t.Fatal("空样本 Median/E90 应返回 nil")
	}
	in := []float64{3, 1, 2}
	if got := MedianPtr(in); got == nil || *got != 2 {
		t.Fatalf("中位数应为 2: %v", got)
	}
	if in[0] != 3 || in[1] != 1 || in[2] != 2 {
		t.Fatalf("MedianPtr 不得改入参: %v", in)
	}
	even := []float64{4, 1, 3, 2}
	if got := MedianPtr(even); got == nil || *got != 2.5 {
		t.Fatalf("偶数样本中位数应为 2.5: %v", got)
	}
	ten := []float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	if got := P90Ptr(ten); got == nil || *got != 9 {
		t.Fatalf("P90 nearest-rank 应为 9: %v", got)
	}
	if ten[0] != 10 {
		t.Fatalf("P90Ptr 不得改入参: %v", ten)
	}
}
