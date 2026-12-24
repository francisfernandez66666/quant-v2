// execquality.go — §NSHAPE-EVENT-QUANT P2-②（2026-12-24）执行质量研究纯函数。
//
// 本文件不读库、不写库、不读钟（便于单测）；输入由 cmd/research/nshape-exec 从只读库
// 装配，结果只进离线报告（applied 恒为 false，不自动写回任何生产参数）。
//
// 滑点与延迟口径与 internal/store/tca_real.go 逐字同式：
//
//	buy  = (price - signal_price) / signal_price * 1e4（买贵为正）
//	sell = (signal_price - price) / signal_price * 1e4（卖便宜为正）
//
// 时间解析固定北京时间（cntime.Loc），绝不依赖宿主时区。
package eventstudy

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// SlippageBps 计算成交相对信号价的滑点（bp）：买入买贵为正、卖出卖便宜为正。
// signalPrice<=0 / price<=0 / 未知 side 返回 false（调用方计入 skipped，不伪造 0bp）。
func SlippageBps(side string, price, signalPrice float64) (float64, bool) {
	if price <= 0 || signalPrice <= 0 {
		return 0, false
	}
	switch strings.TrimSpace(side) {
	case "买入":
		return (price - signalPrice) / signalPrice * 10000.0, true
	case "卖出":
		return (signalPrice - price) / signalPrice * 10000.0, true
	}
	return 0, false
}

// LatencySeconds 计算 traded_at - created_at 秒差（与 tca_real.go 同布局、同北京墙钟）。
// 任一为空、格式非法或差值为负（钟差）返回 false。
func LatencySeconds(createdAt, tradedAt string) (float64, bool) {
	c := strings.TrimSpace(createdAt)
	t := strings.TrimSpace(tradedAt)
	if c == "" || t == "" {
		return 0, false
	}
	const layout = "2006-01-02 15:04:05"
	ct, err := time.ParseInLocation(layout, c, cntime.Loc)
	if err != nil {
		return 0, false
	}
	tt, err := time.ParseInLocation(layout, t, cntime.Loc)
	if err != nil {
		return 0, false
	}
	sec := tt.Sub(ct).Seconds()
	if sec < 0 {
		return 0, false
	}
	return sec, true
}

// VWAPGapBps 计算委托价相对当日累计 VWAP 的偏离（bp）：(orderPrice-vwap)/vwap*1e4。
// 任一非正返回 false（缺失不猜 0）。
func VWAPGapBps(orderPrice, vwap float64) (float64, bool) {
	if orderPrice <= 0 || vwap <= 0 {
		return 0, false
	}
	return (orderPrice - vwap) / vwap * 10000.0, true
}

// parseBeijingTime 把北京时间墙钟字面量或 RFC3339 解析为北京时间 time.Time。
// 无偏移的墙钟一律按 cntime.Loc 解释（TZ=UTC 宿主下语义不变）；无效返回 false。
func parseBeijingTime(ts string) (time.Time, bool) {
	raw := strings.TrimSpace(ts)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.In(cntime.Loc), true
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"20060102 15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, raw, cntime.Loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// beijingBucketLabel 把北京时间映射到 A 股 30 分钟桶（09:30-11:30、13:00-15:00 连续竞价，
// 半开区间；午休与盘外返回 false）。桶标签形如 09:30-10:00，与 signal_live 桶同式。
func beijingBucketLabel(t time.Time) (string, bool) {
	if t.IsZero() {
		return "", false
	}
	loc := t.In(cntime.Loc)
	mins := loc.Hour()*60 + loc.Minute()
	if mins < 570 || (mins >= 690 && mins < 780) || mins >= 900 {
		return "", false
	}
	idx := (mins - 570) / 30
	if idx < 0 {
		idx = 0
	}
	if idx > 10 {
		idx = 10
	}
	start := 570 + idx*30
	end := start + 30
	return formatHHMM(start) + "-" + formatHHMM(end), true
}

func formatHHMM(mins int) string {
	h := mins / 60
	m := mins % 60
	hs := strconv.Itoa(h)
	if len(hs) < 2 {
		hs = "0" + hs
	}
	ms := strconv.Itoa(m)
	if len(ms) < 2 {
		ms = "0" + ms
	}
	return hs + ":" + ms
}

// BucketsTimeHHMM 把时间字符串归入北京 30 分钟桶（固定 UTC+8，禁止宿主时区/parse 本地时区）。
// 无效时间或盘外返回 "", false。
func BucketsTimeHHMM(ts string) (string, bool) {
	t, ok := parseBeijingTime(ts)
	if !ok {
		return "", false
	}
	return beijingBucketLabel(t)
}

// ParseBoxGateLog 纯解析盒端策略日志一行：
//
//	ns_buy_gates total=N k=v ...      → kind="ns_buy_gates"
//	rule_state kind=n_shape k=v ...   → kind="rule_state"
//
// 所有 key=value 整数项收进 counts（含 total），total 单独返回；非数值 token 忽略。
// 行不匹配返回 ok=false。不读全局状态、不依赖固定键顺序。
func ParseBoxGateLog(line string) (kind string, counts map[string]int, total int, ok bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return "", nil, 0, false
	}
	var body string
	if idx := strings.Index(s, "ns_buy_gates "); idx >= 0 {
		kind = "ns_buy_gates"
		body = s[idx+len("ns_buy_gates "):]
	} else if idx := strings.Index(s, "rule_state "); idx >= 0 {
		rest := s[idx+len("rule_state "):]
		trimmed := strings.TrimSpace(rest)
		if !strings.HasPrefix(trimmed, "kind=n_shape ") && trimmed != "kind=n_shape" {
			return "", nil, 0, false
		}
		kind = "rule_state"
		body = rest
	} else {
		return "", nil, 0, false
	}
	counts = map[string]int{}
	parsedAny := false
	for _, tok := range strings.Fields(body) {
		eq := strings.Index(tok, "=")
		if eq <= 0 || eq == len(tok)-1 {
			continue
		}
		k := tok[:eq]
		v, err := strconv.Atoi(tok[eq+1:])
		if err != nil {
			continue
		}
		if k == "kind" {
			continue
		}
		counts[k] = v
		parsedAny = true
		if k == "total" {
			total = v
		}
	}
	if !parsedAny {
		return "", nil, 0, false
	}
	return kind, counts, total, true
}

// FillProbability 返回 filled/total；total<=0 或 filled<0 或 filled>total 返回 nil
// （无样本/非法不返回 0.0，避免把"没样本"读成"必不成交"）。
func FillProbability(filled, total int) *float64 {
	if total <= 0 || filled < 0 || filled > total {
		return nil
	}
	v := float64(filled) / float64(total)
	return &v
}

// MedianPtr 返回中位数指针；空样本返回 nil，不修改入参切片。
func MedianPtr(xs []float64) *float64 {
	if len(xs) == 0 {
		return nil
	}
	cp := make([]float64, len(xs))
	copy(cp, xs)
	sort.Float64s(cp)
	m := len(cp) / 2
	var v float64
	if len(cp)%2 == 1 {
		v = cp[m]
	} else {
		v = (cp[m-1] + cp[m]) / 2
	}
	return &v
}

// P90Ptr 返回 90 分位（nearest-rank）指针；空样本返回 nil，不修改入参切片。
func P90Ptr(xs []float64) *float64 {
	if len(xs) == 0 {
		return nil
	}
	cp := make([]float64, len(xs))
	copy(cp, xs)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.9*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	v := cp[idx]
	return &v
}
