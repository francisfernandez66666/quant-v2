// signal_live_20261216.go — §SIGNAL-WATCH（2026-12-16）键空间。
//
// 活性表里存的**就是委托幂等键本身**（不另造拼法）：买侧用 book.KeyFor(NsBuy,…)，
// 卖侧用 realSellSignalID(...)，与落单同一把尺子。读侧只做归一（剥 `:r<n>` 重试后缀、
// 比对日键、取前缀定方向），不做任何战法名归一。
// English: key-space helpers for signal_live — normalise an order idempotency key,
// strip the sell retry suffix, and reject day mismatches / non-order keys.
package trading

import "strings"

const (
	// SignalLiveChainKey 心跳：整链本轮还活着（与任何委托键不相交）。
	SignalLiveChainKey = "@chain"
	// signalLiveBearPfx 反向读数键前缀：bear:<纯码>（只服务"反转"，不参与委托键解析）。
	signalLiveBearPfx = "bear:"
)

const (
	// SignalScopeBuy 买入方向键空间（buy:）。
	SignalScopeBuy = "buy"
	// SignalScopeSell 卖出方向键空间（sell:）。
	SignalScopeSell = "sell"
)

// SignalLiveBearKey 反向读数键："bear:" + 纯码。
func SignalLiveBearKey(code string) string {
	return signalLiveBearPfx + code
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizeOrderSignalID 把一张委托的幂等键归一成活性表的键。ok=false ⇒ 不知道（绝不撤）。
//
// 三种形态都要处理，都是现网真实存在的：
//  1. 买入键   buy:<裸码>:<战法键>:<YYYYMMDD>
//  2. 卖出键   sell:<纯码>:<类别>:<YYYYMMDD>
//  3. 卖出重试 sell:<纯码>:<类别>:<YYYYMMDD>:r<股数>
//
// 归一 = 剥掉末尾 `:r<数字>`；日键必须等于本轮 day（紧凑八位），否则 ok=false。
// 横线日（回填/`KeyForDay` 原文形态）一律 ok=false：那不是今天的单，不归这条腿管。
func NormalizeOrderSignalID(signalID, day string) (key, scope string, ok bool) {
	day = strings.TrimSpace(day)
	if len(day) != 8 || !isAllDigits(day) {
		return "", "", false
	}
	s := strings.TrimSpace(signalID)
	if s == "" {
		return "", "", false
	}
	switch {
	case strings.HasPrefix(s, "buy:"):
		scope = SignalScopeBuy
	case strings.HasPrefix(s, "sell:"):
		scope = SignalScopeSell
	default:
		return "", "", false
	}
	if scope == SignalScopeSell {
		// 重试后缀只在末尾（在日键之后）：:r<正整数>。按月切不行——先把末尾 :rN 剥掉再看日键。
		if i := strings.LastIndex(s, ":r"); i > 0 && i+2 < len(s) && isAllDigits(s[i+2:]) {
			s = s[:i]
		}
	}
	i := strings.LastIndex(s, ":")
	if i <= 0 {
		return "", "", false
	}
	dayPart := s[i+1:]
	if len(dayPart) != 8 || !isAllDigits(dayPart) || dayPart != day {
		return "", "", false
	}
	head := s[:i]
	parts := strings.SplitN(head, ":", 3)
	if len(parts) < 3 {
		return "", "", false
	}
	code := parts[1]
	label := parts[2]
	if code == "" || label == "" {
		return "", "", false
	}
	return s, scope, true
}
