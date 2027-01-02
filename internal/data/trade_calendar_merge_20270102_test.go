// trade_calendar_merge_20270102_test.go — §513 supplement 并集与有效覆盖窗口行为锁。
package data

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

func calTime(y, m, d int, h ...int) time.Time {
	hh := 0
	if len(h) > 0 {
		hh = h[0]
	}
	return time.Date(y, time.Month(m), d, hh, 0, 0, 0, cntime.Loc)
}

func TestTradingCalendarMerge2027(t *testing.T) {
	defer SetClosedDaysSupplement(nil, "") // 复位全局 supplement，避免污染同包其它用例
	// THS 刷新（窗口 20260105..20261231）与 trade_cal supplement（2027 休市日）并集。
	SetClosedDaysSupplement([]string{"20270101", "20270405"}, "20271231")
	SetClosedDays([]string{"20261001", "20261002"})
	if !isClosedDay("20261001") {
		t.Fatal("THS 集合应保留")
	}
	if !isClosedDay("20270101") || !isClosedDay("20270405") {
		t.Fatal("THS 刷新后 2027 supplement 休市日必须仍在（并集语义）")
	}
	if IsTradingDay(calTime(2027, 1, 1)) {
		t.Fatal("20270101 应判休市")
	}
	if !IsTradingDay(calTime(2027, 1, 4)) {
		t.Fatal("20270104 应判交易日")
	}
	if IsTradingWindow(calTime(2027, 1, 1, 10)) {
		t.Fatal("2027-01-01 10:00 不应是交易窗口")
	}
	if !IsTradingWindow(calTime(2027, 1, 4, 10)) {
		t.Fatal("2027-01-04 10:00 应是交易窗口")
	}
	// 健康读数：有效覆盖末日取 supplement 的 20271231，不误报停更。
	health := TradingCalendarHealth()
	if strings.Contains(health, "覆盖未到今日") {
		t.Fatalf("supplement 覆盖到 20271231 不应报停更: %s", health)
	}
	if d := CalendarForwardCoverageDays(); d <= 15 {
		t.Fatalf("前向覆盖应 >15 天, got %d", d)
	}
	if d := CalendarForwardCoverageDays(); d < 300 {
		t.Fatalf("effMax 应取 supplement 20271231, got coverage=%d", d)
	}
}
