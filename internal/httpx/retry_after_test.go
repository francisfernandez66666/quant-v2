// retry_after_test.go — §ADAPTIVE-THROTTLE §3.4：Retry-After 单点解析的口径锁。
//
// 为什么单列（llm 包里已有一条旧用例）：旧用例只覆盖"30 / HTTP-date / junk"三种，
// 而这份解析是全仓唯一实现，被东财、资金流、新闻四腿、LLM 五处共用——它一旦把
// 负数/过期时间解析成"立刻重拨"，四处会同时把一次限流升级成一段封禁。
package httpx

import (
	"net/http"
	"testing"
	"time"
)

// TestParseRetryAfterSemantics 四种形态 + 三条边界（空白、负数、已过期）。
func TestParseRetryAfterSemantics(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"秒数", "30", 30 * time.Second},
		{"秒数带空白", "  45 ", 45 * time.Second},
		{"空串", "", 0},
		{"负数", "-5", 0},
		{"零", "0", 0},
		{"垃圾", "junk", 0},
		{"HTTP-date 未来 90s", now.Add(90 * time.Second).UTC().Format(http.TimeFormat), 90 * time.Second},
		{"HTTP-date 已过期", now.Add(-30 * time.Second).UTC().Format(http.TimeFormat), 0},
	}
	for _, c := range cases {
		if got := ParseRetryAfter(c.in, now); got != c.want {
			t.Fatalf("%s: ParseRetryAfter(%q) = %v，期望 %v", c.name, c.in, got, c.want)
		}
	}
}

// TestParseRetryAfterNeverNegative 任何输入都不许返回负数。
//
// 负数在 `time.After` 里等价于"立即触发"，调用方据此把"等 60 秒"变成"马上再打"——
// 那正是本文件要消灭的形态，所以把它钉成显式不变量。
func TestParseRetryAfterNeverNegative(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for _, in := range []string{"-1", "-3600", now.Add(-time.Hour).UTC().Format(http.TimeFormat), "Mon, 02 Jan 2006 15:04:05 GMT"} {
		if got := ParseRetryAfter(in, now); got < 0 {
			t.Fatalf("ParseRetryAfter(%q) = %v，期望非负（负数会让调用方立刻重拨）", in, got)
		}
	}
}

// TestParseRetryAfterZeroClock 传零值时钟等价于 time.Now（调用方忘了传也要正确）。
func TestParseRetryAfterZeroClock(t *testing.T) {
	if got := ParseRetryAfter("12", time.Time{}); got != 12*time.Second {
		t.Fatalf("零值时钟下 ParseRetryAfter(\"12\") = %v，期望 12s", got)
	}
}
