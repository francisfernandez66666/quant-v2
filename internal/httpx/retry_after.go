// Package httpx 存放跨上游共享的 HTTP 协议小工具。
//
// §ADAPTIVE-THROTTLE（2026-12-12）：`Retry-After` 的解析此前只存在于 `internal/llm`
// （`parseRetryAfter`），东财/资金流/载体这几条腿虽然也收 429，却从来没读过这个头——
// 上游说"60 秒后再来"，我们 0.4 秒后又去，等于把一次限流升级成一段封禁。
// 本文件是**唯一**解析点：任何腿要读 `Retry-After` 都必须转调这里，禁止各写一份
// （两份解析迟早对"HTTP-date 带不带 GMT"给出不同答案）。
//
// English: package httpx hosts shared HTTP protocol helpers. ParseRetryAfter is the single
// parser for the Retry-After header so every upstream leg agrees on the same semantics.
package httpx

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ParseRetryAfter 解析 Retry-After 头（RFC 7231：delta-seconds 或 HTTP-date 两种形态）。
//
// 返回值语义只有一种：**正整数时长**；0 表示"上游没给 / 无法解析 / 已经过期"，
// 调用方必须按自己的缺省冷却兜底。**绝不返回负数**——负数会被 `time.After` 当成立即触发，
// 把"等一会儿"悄悄变成"立刻重拨"，那是本文件存在的理由反着用。
//
// 口径细节：
//   - 秒数形态允许前后空白（上游/中间件常带一个尾随空格），`-1` 之类的负数按"没给"处理；
//   - HTTP-date 形态先按 `http.TimeFormat`（RFC1123 GMT，Retry-After 实际会发的唯一一种）解析，
//     再退回 `http.ParseTime`（它额外认 RFC850 / ANSIC 两种历史写法）；
//   - `now` 由调用方传入，便于用例注入时钟；传零值等价于 `time.Now()`。
//
// English: parses Retry-After (delta-seconds or HTTP-date). 0 means absent/unparseable/already
// expired; never negative. `now` is injected so tests can pin the clock.
func ParseRetryAfter(h string, now time.Time) time.Duration {
	v := strings.TrimSpace(h)
	if v == "" {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	// delta-seconds：先试整数，负数/零按"没给"处理（0 秒迟延没有动作意义）。
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	// HTTP-date：标准形态是 RFC1123 GMT。
	if t, err := time.Parse(http.TimeFormat, v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
		return 0
	}
	// 历史形态（RFC850 / ANSIC）兜底。
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
