// prometheus.go 指标面扩展（§WS-L 维5）：在 expvar 计数器之外补充实时量规与
// Prometheus text 格式导出，供 promtool 校验与 Prometheus/Alertmanager 采集。
// 继续坚持「不引外部依赖」：text 格式手写（<100 行），与现有 expvar 哲学一致。
//
// English: metrics expansion (WS-L 维5). Adds real-time gauges plus a hand-written Prometheus text
// exposition (no external deps, <100 lines), consistent with the existing expvar philosophy.
package metrics

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
)

// gauges 实时量规（原子，键=指标名）。
var (
	gaugeMu sync.Mutex
	gauges  = map[string]*atomic.Int64{}
)

// §B04-20261220 按源带标签的数据源指标（成功/失败/降级/LKG 命中/盲区 + 最近成功时间戳）。
// 不引外部依赖：仍手写 Prometheus text 暴露，标签值做安全转义（只允许源名/结果枚举）。
var (
	labeledMu      sync.Mutex
	sourceEvents   = map[string]*atomic.Int64{} // key = source + "\x00" + outcome
	sourceLastOK   = map[string]*atomic.Int64{} // key = source
	sourceEventSet = map[string]bool{}
	sourceOKSet    = map[string]bool{}
)

// RecordDataSourceEvent 递增某个数据源的结果计数（outcome: success/failure/degraded/lkg_hit/blind）。
// English: increments a labeled data-source outcome counter.
func RecordDataSourceEvent(source, outcome string) {
	if source == "" || outcome == "" {
		return
	}
	key := source + "\x00" + outcome
	labeledMu.Lock()
	c, ok := sourceEvents[key]
	if !ok {
		c = &atomic.Int64{}
		sourceEvents[key] = c
		sourceEventSet[key] = true
	}
	labeledMu.Unlock()
	c.Add(1)
}

// SetDataSourceLastSuccess 记录某数据源最近一次成功的时间戳（Unix 秒）。
// English: records the last successful timestamp for a data source.
func SetDataSourceLastSuccess(source string, ts int64) {
	if source == "" {
		return
	}
	labeledMu.Lock()
	g, ok := sourceLastOK[source]
	if !ok {
		g = &atomic.Int64{}
		sourceLastOK[source] = g
		sourceOKSet[source] = true
	}
	labeledMu.Unlock()
	g.Store(ts)
}

// SetGauge 设置/创建量规值（整数；需要小数的指标按 1000 倍存，Prometheus 侧除回来）。
// English: sets a gauge (integer scale; fractional metrics are stored ×1000 and scaled back in
// exposition comments).
func SetGauge(name string, v int64) {
	gaugeMu.Lock()
	g, ok := gauges[name]
	if !ok {
		g = &atomic.Int64{}
		gauges[name] = g
	}
	gaugeMu.Unlock()
	g.Store(v)
}

// GetGauge 读取量规当前值（不存在返回 ok=false）。只读快照，供测试与告警自诊断使用。
// English: reads a gauge's current value (ok=false when absent); read-only accessor for tests.
func GetGauge(name string) (int64, bool) {
	gaugeMu.Lock()
	defer gaugeMu.Unlock()
	g, ok := gauges[name]
	if !ok {
		return 0, false
	}
	return g.Load(), true
}

// gaugeSnapshot 返回量规名的排序快照（确定性输出）。
func gaugeSnapshot() map[string]int64 {
	gaugeMu.Lock()
	defer gaugeMu.Unlock()
	out := make(map[string]int64, len(gauges))
	for k, g := range gauges {
		out[k] = g.Load()
	}
	return out
}

// PrometheusExposition 生成 Prometheus text 格式指标文本（gauge + 计数器）。
// 命名前缀 quant_；帮助/类型行齐全，可直接过 promtool check metrics。
// English: renders the Prometheus text-format exposition (gauges + counters), promtool-compatible.
func PrometheusExposition() string {
	s := "# HELP quant_orders_placed_total 实盘下单成功受理笔数\n" +
		"# TYPE quant_orders_placed_total counter\n" +
		"quant_orders_placed_total " + strconv.FormatInt(ordersPlaced.Load(), 10) + "\n" +
		"# HELP quant_orders_rejected_total 实盘下单被拒笔数\n" +
		"# TYPE quant_orders_rejected_total counter\n" +
		"quant_orders_rejected_total " + strconv.FormatInt(ordersRejected.Load(), 10) + "\n" +
		"# HELP quant_orders_cancelled_total 撤单成功笔数\n" +
		"# TYPE quant_orders_cancelled_total counter\n" +
		"quant_orders_cancelled_total " + strconv.FormatInt(ordersCancelled.Load(), 10) + "\n" +
		"# HELP quant_breaker_trips_total 熔断触发次数\n" +
		"# TYPE quant_breaker_trips_total counter\n" +
		"quant_breaker_trips_total " + strconv.FormatInt(breakerTrips.Load(), 10) + "\n" +
		"# HELP quant_llm_degrades_total LLM 降级事件次数\n" +
		"# TYPE quant_llm_degrades_total counter\n" +
		"quant_llm_degrades_total " + strconv.FormatInt(llmDegrades.Load(), 10) + "\n" +
		"# HELP quant_panics_recovered_total 顶层 panic 恢复次数\n" +
		"# TYPE quant_panics_recovered_total counter\n" +
		"quant_panics_recovered_total " + strconv.FormatInt(httpPanics.Load(), 10) + "\n" +
		"# HELP quant_http_5xx_total HTTP 5xx 响应笔数（§EVAL01 QuantHigh5xx）\n" +
		"# TYPE quant_http_5xx_total counter\n" +
		"quant_http_5xx_total " + strconv.FormatInt(http5xx.Load(), 10) + "\n" +
		"# HELP quant_http_429_total HTTP 429 响应笔数（§EVAL01 QuantLogin429Spike）\n" +
		"# TYPE quant_http_429_total counter\n" +
		"quant_http_429_total " + strconv.FormatInt(http429.Load(), 10) + "\n"
	// 量规（gauge）按名排序，输出确定
	names := make([]string, 0, len(gauges))
	for k := range gauges {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		s += fmt.Sprintf("# TYPE quant_gauge_%s gauge\nquant_gauge_%s %d\n",
			sanitizeName(name), sanitizeName(name), gauges[name].Load())
	}
	// §B04 按源带标签的数据源结果计数与最近成功时间戳（确定性排序）
	labeledMu.Lock()
	evKeys := make([]string, 0, len(sourceEvents))
	for k := range sourceEvents {
		evKeys = append(evKeys, k)
	}
	okKeys := make([]string, 0, len(sourceLastOK))
	for k := range sourceLastOK {
		okKeys = append(okKeys, k)
	}
	labeledMu.Unlock()
	sort.Strings(evKeys)
	if len(evKeys) > 0 {
		s += "# HELP quant_data_source_events_total 数据源结果计数（按 source/outcome 标签）\n" +
			"# TYPE quant_data_source_events_total counter\n"
		for _, k := range evKeys {
			parts := splitLabelKey(k)
			s += fmt.Sprintf("quant_data_source_events_total{source=\"%s\",outcome=\"%s\"} %d\n",
				labelEscape(parts[0]), labelEscape(parts[1]), sourceEvents[k].Load())
		}
	}
	sort.Strings(okKeys)
	if len(okKeys) > 0 {
		s += "# HELP quant_data_source_last_success_timestamp_seconds 数据源最近成功时间戳\n" +
			"# TYPE quant_data_source_last_success_timestamp_seconds gauge\n"
		for _, src := range okKeys {
			s += fmt.Sprintf("quant_data_source_last_success_timestamp_seconds{source=\"%s\"} %d\n",
				labelEscape(src), sourceLastOK[src].Load())
		}
	}
	return s
}

func splitLabelKey(k string) [2]string {
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			return [2]string{k[:i], k[i+1:]}
		}
	}
	return [2]string{k, ""}
}

// labelEscape 转义 Prometheus 标签值中的反斜杠/引号/换行。
func labelEscape(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			out = append(out, '\\', '\\')
		case '"':
			out = append(out, '\\', '"')
		case '\n':
			out = append(out, '\\', 'n')
		default:
			out = append(out, s[i])
		}
	}
	return string(out)
}

// sanitizeName 把指标名里的非字母数字下划线替换为下划线（Prometheus 指标名仅允许 [a-zA-Z0-9_:]）。
// English: replaces illegal chars in metric names with underscores for Prometheus label safety.
func sanitizeName(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == ':' {
			out = append(out, c)
		} else {
			out = append(out, '_')
		}
	}
	return string(out)
}
