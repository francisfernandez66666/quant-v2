// gold_window_test.go — 黄金交易窗口的北京时间口径断言（§GOLD-LINKAGE）。
// 新增文件，不改 main.go 既有测试；验证 inGoldTradingWindow 接收 cntime 视图时刻。
package main

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// TestGoldTradingWindowBeijing 验证 UTC 时刻转北京视图后窗口判定正确。
func TestGoldTradingWindowBeijing(t *testing.T) {
	cases := []struct {
		utc  time.Time
		want bool
		desc string
	}{
		{time.Date(2026, 11, 30, 1, 30, 0, 0, time.UTC), true, "UTC 01:30 = 北京 09:30 日盘"},
		{time.Date(2026, 11, 30, 13, 30, 0, 0, time.UTC), true, "UTC 13:30 = 北京 21:30 夜盘"},
		{time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), false, "UTC 09:00 = 北京 17:00 空档"},
	}
	for _, c := range cases {
		if got := inGoldTradingWindow(cntime.In(c.utc)); got != c.want {
			t.Errorf("%s: got %v want %v", c.desc, got, c.want)
		}
	}
}
