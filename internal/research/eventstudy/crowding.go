// crowding.go — §NSHAPE-EVENT-QUANT P2-③（2026-12-24）拥挤度只读研究纯函数。
//
// 本文件只做描述性代理聚合：不读库、不写库、不读钟。历史 T 池逐轮余额没有落库，
// 因此用 orders/fills_effective 同 30 分钟时间桶的"特权战法买单并发数/金额/成交质量"
// 作代理（proxy=true），不冒充精确 T 池占用，也不做因果宣称。
package eventstudy

import (
	"sort"
	"strings"
)

// CrowdingOrder 拥挤度聚合的一条委托输入（由调用方从只读库装配）。
type CrowdingOrder struct {
	UserID      string
	OrderID     string
	Day         string   // 北京交易日 YYYY-MM-DD
	TimeBucket  string   // 30 分钟桶标签或 "unknown"
	CreatedAt   string   // 原始委托创建时刻（北京时间墙钟或 RFC3339）
	Strategy    string   // 已识别战法键；""=无法归因（计入 unattributed_orders）
	Notional    float64  // price * qty
	Filled      bool     // 是否有成交量 > 0 的买入成交
	FillRatio   *float64 // 成交量/委托量；无 qty 或样本缺失 nil
	SlippageBps *float64 // 该委托成交滑点中位数；无有效信号价样本 nil
}

// CrowdingRow 一个 (day, time_bucket_30m) 或跨日桶汇总的描述性读数。
// by_day 行带具体 day；summary 行 day="all"。
type CrowdingRow struct {
	Day                  string   `json:"day"`
	TimeBucket           string   `json:"time_bucket"`
	PrivilegedOrders     int      `json:"privileged_orders"`
	NShapeOrders         int      `json:"n_shape_orders"`
	NShapeShare          *float64 `json:"n_shape_share"`
	PrivilegedNotional   float64  `json:"privileged_notional"`
	NShapeNotional       float64  `json:"n_shape_notional"`
	FillRate             *float64 `json:"fill_rate"`
	NShapeFillRate       *float64 `json:"n_shape_fill_rate"`
	SlippageBps          *float64 `json:"slippage_bps"`
	ConcurrentPeakOrders int      `json:"concurrent_peak_orders"`
	SampleOK             bool     `json:"sample_ok"`
}

// CrowdingBlock 报告顶层 crowding 块（applied 由调用方恒置 false）。
type CrowdingBlock struct {
	Proxy              bool          `json:"proxy"`
	PrivilegedKinds    []string      `json:"privileged_kinds"`
	UnattributedOrders int           `json:"unattributed_orders"`
	ByDay              []CrowdingRow `json:"by_day"`
	Summary            []CrowdingRow `json:"summary"`
	Source             string        `json:"source"`
	Note               string        `json:"note"`
}

// PeakConcurrentOrders 同桶内 5 分钟子窗最大并发委托数：给定 epoch 秒时间戳与窗口秒数，
// 排序后滑动窗口计数（[t, t+window) 内的最大条数）。空输入返回 0，不修改入参。
func PeakConcurrentOrders(times []float64, windowSec float64) int {
	if len(times) == 0 || windowSec <= 0 {
		return 0
	}
	cp := make([]float64, len(times))
	copy(cp, times)
	sort.Float64s(cp)
	peak := 0
	left := 0
	for right := range cp {
		for left <= right && cp[right]-cp[left] >= windowSec {
			left++
		}
		if n := right - left + 1; n > peak {
			peak = n
		}
	}
	return peak
}

// AnalyzeCrowding 按 (day, time_bucket_30m) 聚合拥挤度代理，并给出跨日同桶汇总 summary。
// 特权战法由 privileged 列表判定；无法识别战法的委托只计入 unattributed_orders，不猜。
// 所有缺失/样本不足读数保持 nil（绝不伪造 0）。
func AnalyzeCrowding(orders []CrowdingOrder, privileged []string, minSamples int) CrowdingBlock {
	kinds := make([]string, 0, len(privileged))
	seenKind := map[string]bool{}
	for _, k := range privileged {
		k = strings.TrimSpace(k)
		if k == "" || seenKind[k] {
			continue
		}
		seenKind[k] = true
		kinds = append(kinds, k)
	}
	out := CrowdingBlock{
		Proxy:           true,
		PrivilegedKinds: kinds,
		ByDay:           []CrowdingRow{},
		Summary:         []CrowdingRow{},
		Source:          "orders+fills_effective",
		Note:            "descriptive proxy; not exact T-pool occupancy; null when no sample",
	}
	unattributed := 0
	byKey := map[string][]CrowdingOrder{}
	summaryKey := map[string][]CrowdingOrder{}
	for _, o := range orders {
		if strings.TrimSpace(o.Strategy) == "" {
			unattributed++
			continue
		}
		day := strings.TrimSpace(o.Day)
		if day == "" {
			day = "unknown"
		}
		bucket := strings.TrimSpace(o.TimeBucket)
		if bucket == "" {
			bucket = "unknown"
		}
		key := day + "|" + bucket
		o.Day = day
		o.TimeBucket = bucket
		byKey[key] = append(byKey[key], o)
		summaryKey[bucket] = append(summaryKey[bucket], o)
	}
	out.UnattributedOrders = unattributed

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		group := byKey[k]
		out.ByDay = append(out.ByDay, crowdingRow(group[0].Day, group[0].TimeBucket, group, seenKind, minSamples))
	}

	buckets := make([]string, 0, len(summaryKey))
	for b := range summaryKey {
		buckets = append(buckets, b)
	}
	sort.Strings(buckets)
	for _, b := range buckets {
		out.Summary = append(out.Summary, crowdingRow("all", b, summaryKey[b], seenKind, minSamples))
	}
	return out
}

// crowdingRow 聚合单日单时间桶的拥挤度：并发峰值、特权/非特权成交率与滑点中位数。
func crowdingRow(day, bucket string, group []CrowdingOrder, privileged map[string]bool, minSamples int) CrowdingRow {
	row := CrowdingRow{Day: day, TimeBucket: bucket}
	privFilled := 0
	nsFilled := 0
	var slipVals []float64
	var times []float64
	for _, o := range group {
		if t, ok := parseBeijingTime(o.CreatedAt); ok {
			times = append(times, float64(t.UnixNano())/1e9)
		}
		if !privileged[o.Strategy] {
			continue
		}
		row.PrivilegedOrders++
		row.PrivilegedNotional += o.Notional
		if o.Filled {
			privFilled++
		}
		if o.Strategy == "n_shape" {
			row.NShapeOrders++
			row.NShapeNotional += o.Notional
			if o.Filled {
				nsFilled++
			}
		}
		if o.SlippageBps != nil {
			slipVals = append(slipVals, *o.SlippageBps)
		}
	}
	if row.PrivilegedOrders > 0 {
		v := float64(row.NShapeOrders) / float64(row.PrivilegedOrders)
		row.NShapeShare = &v
		fr := float64(privFilled) / float64(row.PrivilegedOrders)
		row.FillRate = &fr
	}
	if row.NShapeOrders > 0 {
		v := float64(nsFilled) / float64(row.NShapeOrders)
		row.NShapeFillRate = &v
	}
	if SampleGuard(len(slipVals), minSamples) {
		row.SlippageBps = MedianPtr(slipVals)
	}
	row.ConcurrentPeakOrders = PeakConcurrentOrders(times, 300.0)
	row.SampleOK = SampleGuard(row.PrivilegedOrders, minSamples)
	return row
}
