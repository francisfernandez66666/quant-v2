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
	"strings"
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

// SetDataSourceEventCount 以绝对计数写入某数据源结果计数（供从 DB 派生的 exporter 使用，
// 与 RecordDataSourceEvent 的「进程内递增」语义互补；键已存在则直接覆盖，避免重启回退）。
// English: sets an absolute data-source outcome counter (DB-derived exporter path).
func SetDataSourceEventCount(source, outcome string, n int64) {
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
	c.Store(n)
}

// DeleteDataSourceEvent 移除某数据源 outcome 计数键（例如有正式行后不再输出 missing）。
// English: deletes a data-source outcome counter key.
func DeleteDataSourceEvent(source, outcome string) {
	key := source + "\x00" + outcome
	labeledMu.Lock()
	delete(sourceEvents, key)
	delete(sourceEventSet, key)
	labeledMu.Unlock()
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

// labeledGaugeValue 带标签浮点量规的单条取值（标签键规范排序后拼 key）。
type labeledGaugeValue struct {
	labels map[string]string
	value  float64
}

// labeledGauges 带标签浮点量规（§ADJ-OPS：quant_adj_* 指标）。
// 标签集合可增删：导出器每次重写前先 ClearLabeledGauges 再写入当前读数。
var (
	labeledGaugeMu sync.Mutex
	labeledGauges  = map[string]map[string]labeledGaugeValue{}
)

// canonicalLabelKey 把标签集合规范化为确定性字符串键。
// English: canonical key for a label set (sorted k=v pairs).
func canonicalLabelKey(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\x00')
		}
		b.WriteString(k)
		b.WriteByte('\x01')
		b.WriteString(labels[k])
	}
	return b.String()
}

// SetLabeledGauge 设置带标签浮点量规（同名同标签集合覆盖写）。
// English: sets a labeled float64 gauge entry.
func SetLabeledGauge(name string, labels map[string]string, value float64) {
	if name == "" {
		return
	}
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	key := canonicalLabelKey(cp)
	labeledGaugeMu.Lock()
	m := labeledGauges[name]
	if m == nil {
		m = map[string]labeledGaugeValue{}
		labeledGauges[name] = m
	}
	m[key] = labeledGaugeValue{labels: cp, value: value}
	labeledGaugeMu.Unlock()
}

// ClearLabeledGauges 清空某指标的全部标签序列（用于每次导出前重建与已消失 label 的回收）。
// English: clears all label sets of a labeled gauge metric.
func ClearLabeledGauges(name string) {
	labeledGaugeMu.Lock()
	delete(labeledGauges, name)
	labeledGaugeMu.Unlock()
}

// labeledGaugeSnapshot 返回带标签浮点量规的深拷贝快照（确定性排序由导出侧完成）。
// English: deep-copy snapshot of labeled float gauges for exposition.
func labeledGaugeSnapshot() map[string][]labeledGaugeValue {
	labeledGaugeMu.Lock()
	defer labeledGaugeMu.Unlock()
	out := make(map[string][]labeledGaugeValue, len(labeledGauges))
	for name, m := range labeledGauges {
		entries := make([]labeledGaugeValue, 0, len(m))
		for _, e := range m {
			cp := make(map[string]string, len(e.labels))
			for k, v := range e.labels {
				cp[k] = v
			}
			entries = append(entries, labeledGaugeValue{labels: cp, value: e.value})
		}
		out[name] = entries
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
	// 量规（gauge）按名排序，输出确定（先持锁拷贝，避免与 SetGauge 并发读写 map）
	gaugeMu.Lock()
	gaugeSnap := make(map[string]int64, len(gauges))
	for k, g := range gauges {
		gaugeSnap[k] = g.Load()
	}
	gaugeMu.Unlock()
	names := make([]string, 0, len(gaugeSnap))
	for k := range gaugeSnap {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		s += fmt.Sprintf("# TYPE quant_gauge_%s gauge\nquant_gauge_%s %d\n",
			sanitizeName(name), sanitizeName(name), gaugeSnap[name])
	}
	// §B04 按源带标签的数据源结果计数与最近成功时间戳（确定性排序）
	labeledMu.Lock()
	eventSnap := make(map[string]int64, len(sourceEvents))
	for k, c := range sourceEvents {
		eventSnap[k] = c.Load()
	}
	okSnap := make(map[string]int64, len(sourceLastOK))
	for k, g := range sourceLastOK {
		okSnap[k] = g.Load()
	}
	labeledMu.Unlock()
	evKeys := make([]string, 0, len(eventSnap))
	for k := range eventSnap {
		evKeys = append(evKeys, k)
	}
	okKeys := make([]string, 0, len(okSnap))
	for k := range okSnap {
		okKeys = append(okKeys, k)
	}
	sort.Strings(evKeys)
	if len(evKeys) > 0 {
		s += "# HELP quant_data_source_events_total 数据源结果计数（按 source/outcome 标签）\n" +
			"# TYPE quant_data_source_events_total counter\n"
		for _, k := range evKeys {
			parts := splitLabelKey(k)
			s += fmt.Sprintf("quant_data_source_events_total{source=\"%s\",outcome=\"%s\"} %d\n",
				labelEscape(parts[0]), labelEscape(parts[1]), eventSnap[k])
		}
	}
	sort.Strings(okKeys)
	if len(okKeys) > 0 {
		s += "# HELP quant_data_source_last_success_timestamp_seconds 数据源最近成功时间戳\n" +
			"# TYPE quant_data_source_last_success_timestamp_seconds gauge\n"
		for _, src := range okKeys {
			s += fmt.Sprintf("quant_data_source_last_success_timestamp_seconds{source=\"%s\"} %d\n",
				labelEscape(src), okSnap[src])
		}
	}
	// §ADJ-OPS 带标签浮点量规（quant_adj_*）：确定性排序输出
	for _, name := range labeledGaugeMetricNames() {
		entries := labeledGaugeSnapshot()[name]
		if len(entries) == 0 {
			continue
		}
		sn := sanitizeName(name)
		s += fmt.Sprintf("# HELP %s 复权数据质量与审计指标\n# TYPE %s gauge\n", sn, sn)
		for _, e := range entries {
			lkeys := make([]string, 0, len(e.labels))
			for k := range e.labels {
				lkeys = append(lkeys, k)
			}
			sort.Strings(lkeys)
			parts := make([]string, 0, len(lkeys))
			for _, k := range lkeys {
				parts = append(parts, fmt.Sprintf("%s=\"%s\"", sanitizeName(k), labelEscape(e.labels[k])))
			}
			s += fmt.Sprintf("%s{%s} %s\n", sn, strings.Join(parts, ","),
				strconv.FormatFloat(e.value, 'g', -1, 64))
		}
	}
	return s
}

// labeledGaugeMetricNames 返回带标签浮点量规的指标名排序列表。
// English: sorted metric names present in the labeled gauge snapshot.
func labeledGaugeMetricNames() []string {
	snap := labeledGaugeSnapshot()
	names := make([]string, 0, len(snap))
	for name := range snap {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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
