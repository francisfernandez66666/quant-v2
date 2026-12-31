// fill_attr.go — 成交回报备注归因的纯函数单一真源（§FILL-ATTRIB-T0）。
//
// 所有短码表、腿映射、signal_id 拼装都在本文件维护；server 层只保留同名 wrapper
// 与受门禁锁定的字面映射表（TestCarrierSignalCodesMatchBook 防漂移）。
// 本文件无 DB/HTTP/文件 IO 依赖。
package book

import (
	"strings"

	"quant-trading-v2/internal/cntime"
)

// SignalCodes 载体信号短码 → 战法名/中文腿名（真源 = local_executor_params.json 的
// signal_codes）。T 短码的中文值是历史识别值，禁止再被当作策略名写进 buy: 键。
var SignalCodes = map[string]string{
	"BD": "break_down", "BK": "breakdown_sell", "DB": "double_bump",
	"D": "dragon", "DR": "dragon_return", "GN": "good_news_fade",
	"HC": "high_churn", "LD": "leader_decay", "LD1": "leader_decay_v2",
	"PT": "pattern_template", "PB": "pullback_buy", "SL": "stop_loss",
	"TP": "take_profit", "TT": "take_profit_clear", "TPR": "take_profit",
	"FC": "factor_composite", "NS": "n_shape",
	"IX": "idle_exit", "RD": "reduce_position",
	"TB": "做T买入腿", "TS": "做T卖出腿", "XB": "做T卖出腿", "XS": "做T买入腿", "TC": "做T收盘清",
}

// TShortDir 做 T 短码 → t0 的"首腿方向"。
func TShortDir(short string) (string, bool) {
	code := strings.ToUpper(strings.TrimSpace(short))
	if len(code) < 2 {
		return "", false
	}
	switch code[:2] {
	case "TB", "TS", "TC":
		return "buy_first", true
	case "XB", "XS":
		return "sell_first", true
	}
	return "", false
}

// isTShort 判断短码是否属于 T 短码族。
func isTShort(short string) bool {
	_, ok := TShortDir(short)
	return ok
}

// remarkRuleTag 备注中段的因子规则号（`fac_160`），没有则空串。
func remarkRuleTag(remark string) string {
	for _, seg := range strings.Split(remark, "-") {
		if !strings.HasPrefix(seg, "fac_") {
			continue
		}
		digits := seg[4:]
		if digits == "" {
			continue
		}
		ok := true
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return seg
		}
	}
	return ""
}

// RemarkShortCode 从委托备注里取信号短码（`v168-20261124-TP600519` → `TP600519`）。
func RemarkShortCode(remark string) string {
	text := strings.TrimSpace(remark)
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		best := ""
		for code := range SignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(best) {
				best = code
			}
		}
		if best == "" {
			continue
		}
		rest := tail[len(best):]
		if rest == "" {
			continue
		}
		ok := true
		for j := 0; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return tail
		}
	}
	return ""
}

// RemarkStrategy 从委托备注反解战法名；T 短码永远返回空（中文腿名不是战法）。
func RemarkStrategy(remark string) string {
	text := strings.TrimSpace(remark)
	if tag := remarkRuleTag(text); tag != "" {
		return tag
	}
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		cand := ""
		for code := range SignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(cand) {
				cand = code
			}
		}
		if cand == "" {
			continue
		}
		if isTShort(cand) {
			return ""
		}
		return SignalCodes[cand]
	}
	return ""
}

// shortMatches 判断 short 是否以 code 开头且剩余全为数字。
func shortMatches(short, code string) bool {
	if code == "" || !strings.HasPrefix(short, code) {
		return false
	}
	rest := short[len(code):]
	if rest == "" {
		return false
	}
	for j := 0; j < len(rest); j++ {
		if rest[j] < '0' || rest[j] > '9' {
			return false
		}
	}
	return true
}

// SellLegOfShort 卖出腿短码 → 归因腿：tp/tt/sl/rd/idle_exit/hc；T 短码不在此列（走 t0）。
// §P2-ATTR：HC（high_churn）自动卖出成交也必须有稳定卖出腿身份，不再落到空腿。
// §IDLE-EXIT：IX<stage><attempt><code> 归到 idle_exit 腿，供成交/腿表稳定归因。
func SellLegOfShort(short string) string {
	for code, name := range SignalCodes {
		if !shortMatches(short, code) {
			continue
		}
		switch name {
		case "take_profit":
			return "tp"
		case "take_profit_clear":
			return "tt"
		case "stop_loss":
			return "sl"
		case "reduce_position":
			return "rd"
		case "idle_exit":
			return "idle_exit"
		case "high_churn":
			return "hc"
		}
	}
	return ""
}

func tradeDayOfTradedAt(tradedAt string) string {
	if len(tradedAt) >= 10 {
		return tradedAt[:10]
	}
	return tradedAt
}

// SellFillSignalID 拼 `sell:<码>:<tp|tt|sl|rd>:<YYYY-MM-DD>`；坏日期返空（fail-closed）。
func SellFillSignalID(code, leg, tradedAt string) string {
	if code == "" || leg == "" {
		return ""
	}
	day := tradeDayOfTradedAt(tradedAt)
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return ""
	}
	return KeyForDay(NsSell, code, leg, day, 0)
}

// fnv32a 返回 FNV-1a 32 位哈希。
func fnv32a(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// T0FillSeq 为成交生成高位 seq（100000..899099999），避开引擎 t0 轮次低段；
// 同委托多笔部成共享同键，只依赖 orderID（空则 tradeID）。
func T0FillSeq(orderID, tradeID string) int {
	key := strings.TrimSpace(orderID)
	if key == "" {
		key = strings.TrimSpace(tradeID)
	}
	if key == "" {
		return 0
	}
	h := fnv32a(key)
	return 100000 + int(h%899000000)
}

// T0FillSignalID 按成交实际方向拼 t0 归因键（完整 TS 码 + 紧凑日 + 高位 seq）。
func T0FillSignalID(code, tradeSide, tradedAt, orderID, tradeID string) string {
	code = strings.TrimSpace(code)
	if code == "" || strings.TrimSpace(tradedAt) == "" {
		return ""
	}
	var dir string
	switch strings.TrimSpace(tradeSide) {
	case "买入":
		dir = "buy_first"
	case "卖出":
		dir = "sell_first"
	default:
		return ""
	}
	if strings.TrimSpace(orderID) == "" && strings.TrimSpace(tradeID) == "" {
		return ""
	}
	day := cntime.CompactDay(tradeDayOfTradedAt(tradedAt))
	if len(day) != 8 {
		return ""
	}
	seq := T0FillSeq(orderID, tradeID)
	if seq <= 0 {
		return ""
	}
	return KeyForDay(NsT0, code, dir, day, seq)
}
