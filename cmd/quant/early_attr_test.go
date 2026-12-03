// early_attr_test.go §EARLY-NEWS-ATTRIB 早归因窗口测试（2026-12-03）
//
// 锁住三件事：
//  1. 窗口边界 06:30 开 / 08:30 关，非交易日不开；
//  2. previousDay1500 与 sinceForSession(SessionPreMarket) 逐值相等（单点同源）；
//  3. 窗口判据用北京时间（cntime.In），不受宿主时区影响。
package main

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

// TestIsEarlyAttributionWindow 边界：06:30 含、08:30 不含；周末不开。
// 选 2026-12-03（周四，交易日）与 2026-12-05（周六）做样本。
func TestIsEarlyAttributionWindow(t *testing.T) {
	cases := []struct {
		name string
		in   time.Time
		want bool
	}{
		{"06:29 不开", atBeijing(2026, 12, 3, 6, 29), false},
		{"06:30 开", atBeijing(2026, 12, 3, 6, 30), true},
		{"08:29 开", atBeijing(2026, 12, 3, 8, 29), true},
		{"08:30 关（接盘前）", atBeijing(2026, 12, 3, 8, 30), false},
		{"12:00 不开", atBeijing(2026, 12, 3, 12, 0), false},
		{"周六 07:00 不开", atBeijing(2026, 12, 5, 7, 0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEarlyAttributionWindow(tc.in); got != tc.want {
				t.Fatalf("isEarlyAttributionWindow(%s)=%v want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestIsEarlyAttributionWindowBeijingClock 验证时区归一：
// 传入 UTC 时刻 2026-12-02 22:30Z（=北京 12-03 06:30）应判为窗口内。
func TestIsEarlyAttributionWindowBeijingClock(t *testing.T) {
	utc := time.Date(2026, 12, 2, 22, 30, 0, 0, time.UTC)
	if !isEarlyAttributionWindow(utc) {
		t.Fatal("UTC 22:30 (=北京 06:30) 应落在窗口内")
	}
}

// TestPreviousDay1500MatchesPremarket 锁死追回起点单点同源：
// previousDay1500 与 sinceForSession(SessionPreMarket) 对普通日/周一都逐值相等。
func TestPreviousDay1500MatchesPremarket(t *testing.T) {
	cases := []time.Time{
		atBeijing(2026, 12, 3, 7, 0),  // 周四
		atBeijing(2026, 12, 7, 7, 0),  // 周一（追周五）
		atBeijing(2026, 12, 31, 7, 0), // 年末
	}
	for _, now := range cases {
		got := previousDay1500(now)
		want, ok := sinceForSession(data.SessionPreMarket, now)
		if !ok {
			t.Fatalf("sinceForSession(PreMarket, %s) 返回 ok=false", now)
		}
		if !got.Equal(want) {
			t.Fatalf("previousDay1500(%s)=%s sinceForSession=%s", now, got, want)
		}
	}
}

// atBeijing 用 cntime.Loc 构造北京时间，避免宿主 TZ 影响断言。
func atBeijing(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, cntime.Loc)
}
