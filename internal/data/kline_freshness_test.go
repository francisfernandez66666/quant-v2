// Package data — §KLINE-ASOF 落日校验纯函数单测。全程离线：不触网、不依赖交易日历加载状态。
// English: offline unit tests for the §KLINE-ASOF freshness helpers.
package data

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// klineAt 构造一根指定日期（YYYY-MM-DD，北京时区）的日K，只填 Date，足够落日判据用。
func klineAt(t *testing.T, day string) KLine {
	t.Helper()
	d, err := time.ParseInLocation("2006-01-02", day, cntime.Loc)
	if err != nil {
		t.Fatalf("夹具日期非法 %q: %v", day, err)
	}
	return KLine{Date: d, Close: 10}
}

// TestKLineFreshnessExpectedDay 期望日按时段分家：盘中取上一交易日，盘后取当日，周末回退周五。
func TestKLineFreshnessExpectedDay(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		want string
	}{
		{"周一盘中取上周五", time.Date(2026, 9, 14, 10, 0, 0, 0, cntime.Loc), "20260911"},
		{"周一盘后取当日", time.Date(2026, 9, 14, 16, 0, 0, 0, cntime.Loc), "20260914"},
		{"周六回退周五", time.Date(2026, 9, 12, 16, 0, 0, 0, cntime.Loc), "20260911"},
	}
	for _, c := range cases {
		if got := ExpectedKLineDay(c.now); got != c.want {
			t.Errorf("%s: ExpectedKLineDay=%s，期望 %s", c.name, got, c.want)
		}
	}
	// 国庆休市日：不把日历加载状态绑进单测，只断言绝不把休市日本身当期望交易日。
	if got := ExpectedKLineDay(time.Date(2026, 10, 1, 10, 0, 0, 0, cntime.Loc)); got == "20261001" {
		t.Errorf("休市日 2026-10-01 不得成为期望日，got %s", got)
	}
}

// TestKLineFreshnessLastAndNote 最后一根取最大日期（抗倒序）、空序列弃权、标注只给原因不带日期。
func TestKLineFreshnessLastAndNote(t *testing.T) {
	if got := KLineLastDate(nil); got != "" {
		t.Errorf("空序列 KLineLastDate 应为空，got %q", got)
	}
	if KLineIsAsOf(nil, "20261211") {
		t.Error("空序列不应等于任意交易日")
	}
	if got := KLineCutNote(nil, "20261211"); got != "日K数据不可用" {
		t.Errorf("空序列标注应为『日K数据不可用』，got %q", got)
	}

	// 乱序入参：12-10、12-11、12-09 —— 必须取 12-11，不取末元素 12-09。
	kl := []KLine{klineAt(t, "2026-12-10"), klineAt(t, "2026-12-11"), klineAt(t, "2026-12-09")}
	if got := KLineLastDate(kl); got != "20261211" {
		t.Errorf("乱序应取最大日期 20261211，got %s", got)
	}
	if !KLineIsAsOf(kl, "20261211") {
		t.Error("最新一根应与 20261211 一致")
	}
	if got := KLineCutNote(kl, "20261211"); got != "" {
		t.Errorf("一致时标注应为空，got %q", got)
	}
	if got := KLineCutNote(kl, "20261210"); got != "非当日线，数据源未落库" {
		t.Errorf("不一致标注应为原因短语，got %q", got)
	}
	// 防"同一串两遍日期"复活：标注里不许出现任何日期数字。
	if got := KLineCutNote(kl, "20261210"); got != "" && containsDigit(got) {
		t.Errorf("标注不应携带日期数字，got %q", got)
	}
}

// TestKLineFreshnessFormatDay 展示格式转换：合法 8 位转横线格式，空/非法形状原样弃权。
func TestKLineFreshnessFormatDay(t *testing.T) {
	if got := FormatKLineDay("20261210"); got != "2026-12-10" {
		t.Errorf("FormatKLineDay(20261210)=%s，期望 2026-12-10", got)
	}
	for _, bad := range []string{"", "2026121", "202612101", "2026-12-10", "abcdefgh"} {
		if got := FormatKLineDay(bad); got != "" {
			t.Errorf("FormatKLineDay(%q) 应为空串，got %q", bad, got)
		}
	}
}

// containsDigit 测试辅助：串里是否含数字（用于防日期泄漏进原因短语）。
func containsDigit(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}
