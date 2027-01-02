// data_quality_metrics.go §ADJ-OPS（2026-12-26）：复权数据质量与审计 Prometheus 指标导出器。
//
// 导出器在 /api/metrics/prometheus 响应前（15s 缓存，测试可注入时钟）从 SQLite 只读派生
// ths_adj_audit_runs（只认 source='formal'）与 data_versions/trade_cal 读数，写入 internal/metrics：
//   - quant_data_source_events_total{source="ths_adj",outcome=...} 与
//     quant_data_source_last_success_timestamp_seconds{source="ths_adj"}（由指标包渲染）；
//   - quant_adj_audit_verdict{scope}、quant_adj_audit_last_success_timestamp_seconds{scope}、
//     quant_adj_audit_missing_rows/bad_rows/unverified_rows/bad_codes/max_dev_pp/p50_dev_pp/p95_dev_pp{scope}、
//     quant_adj_audit_shadow_status/shadow_mismatches{scope}、
//     quant_adj_data_lag_trading_days{dataset}、quant_adj_history_version_info{scope,version,events_hash}、
//     quant_adj_tail_seq{scope}、quant_adj_meta_mismatch_rows{scope}、quant_adj_latest_audit_ok{scope}；
//   - 进程内告警量规 adj_audit_failed_flag / adj_audit_stale_flag / adj_shadow_mismatch_flag（0/1）。
//
// 禁止在抓取时执行重型全表审计：只查最近一次审计行、轻量 count 与 trade_cal lag。
package server

import (
	"errors"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/store"
)

const (
	// adjMetricsTTL 指标导出的最小刷新间隔（避免每次抓取都打 DB）。
	adjMetricsTTL = 15 * time.Second

	// adjSourceName 数据源指标标签值（SLA 文档 §2 登记）。
	adjSourceName = "ths_adj"
	// adjSourceLastSuccessMetric 由 metrics.SetDataSourceLastSuccess 渲染的指标名，
	// 此处保留常量便于日志/测试核对口径：quant_data_source_last_success_timestamp_seconds。
	adjSourceLastSuccessMetric = "quant_data_source_last_success_timestamp_seconds"
)

// 复权质量指标名常量（与 alerts.yml 表达式逐字同源）。
const (
	metricAdjAuditVerdict     = "quant_adj_audit_verdict"
	metricAdjAuditLastSuccess = "quant_adj_audit_last_success_timestamp_seconds"
	metricAdjAuditMissingRows = "quant_adj_audit_missing_rows"
	metricAdjAuditBadRows     = "quant_adj_audit_bad_rows"
	metricAdjAuditUnverified  = "quant_adj_audit_unverified_rows"
	metricAdjAuditBadCodes    = "quant_adj_audit_bad_codes"
	metricAdjAuditMaxDevPP    = "quant_adj_audit_max_dev_pp"
	metricAdjAuditP50DevPP    = "quant_adj_audit_p50_dev_pp"
	metricAdjAuditP95DevPP    = "quant_adj_audit_p95_dev_pp"
	metricAdjShadowStatus     = "quant_adj_audit_shadow_status"
	metricAdjShadowMismatches = "quant_adj_audit_shadow_mismatches"
	metricAdjDataLag          = "quant_adj_data_lag_trading_days"
	metricAdjHistoryVersion   = "quant_adj_history_version_info"
	metricAdjTailSeq          = "quant_adj_tail_seq"
	metricAdjMetaMismatchRows = "quant_adj_meta_mismatch_rows"
	metricAdjLatestAuditOK    = "quant_adj_latest_audit_ok"
)

// adjScopes 复权审计的正式 scope 枚举。
var adjScopes = []string{"incremental", "full"}

// adjLagDatasets 需要输出交易日滞后 gauge 的数据集（§514 增 4 个 qmt 数据集；
// 导出时 qmt 数据集仅在 data_versions 有 qmt_adj_factor 时输出，避免旧部署出现 0/空读数）。
var adjLagDatasets = []string{"ths_daily", "ths_adj_factor", "adj_audit_incremental", "adj_audit_full",
	"qmt_daily_bars", "qmt_adj_factor", "qmt_audit_incremental", "qmt_audit_full"}

// adjLabeledMetricNames 每次导出前需要清空的带标签量规（防止已消失的 label 残留）。
var adjLabeledMetricNames = []string{
	metricAdjAuditVerdict, metricAdjAuditLastSuccess,
	metricAdjAuditMissingRows, metricAdjAuditBadRows, metricAdjAuditUnverified,
	metricAdjAuditBadCodes, metricAdjAuditMaxDevPP, metricAdjAuditP50DevPP, metricAdjAuditP95DevPP,
	metricAdjShadowStatus, metricAdjShadowMismatches,
	metricAdjDataLag, metricAdjHistoryVersion, metricAdjTailSeq,
	metricAdjMetaMismatchRows, metricAdjLatestAuditOK,
}

// adjMetricsExporter 带 TTL 缓存的指标导出器（挂在 Server 上，随研究库切换失效）。
type adjMetricsExporter struct {
	mu     sync.Mutex
	lastAt time.Time
	ttl    time.Duration
	now    func() time.Time
}

// clock 返回当前时间（测试可注入 now；生产走 UTC+8 墙钟）。
func (e *adjMetricsExporter) clock() time.Time {
	if e != nil && e.now != nil {
		return e.now()
	}
	return cntime.Now()
}

// effectiveTTL 返回缓存 TTL（缺省 15s）。
func (e *adjMetricsExporter) effectiveTTL() time.Duration {
	if e != nil && e.ttl > 0 {
		return e.ttl
	}
	return adjMetricsTTL
}

// invalidate 清空缓存（SetResearch 切换研究库时调用，确保下一次抓取立即重算）。
func (e *adjMetricsExporter) invalidate() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.lastAt = time.Time{}
	e.mu.Unlock()
}

// refresh 在 TTL 内复用上次导出结果；过期则从 DB 只读重算并写指标。
func (e *adjMetricsExporter) refresh(db *store.DB, asOf string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock()
	if !e.lastAt.IsZero() && now.Sub(e.lastAt) < e.effectiveTTL() {
		return
	}
	_ = exportAdjMetrics(db, asOf)
	e.lastAt = now
}

// adjParseFinishedEpoch 把审计 finished_at（北京墙钟 "YYYY-MM-DD HH:MM:SS" 或 RFC3339）
// 转成 Unix 秒；空/非法返回 0（不伪造当前时间）。
func adjParseFinishedEpoch(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "20060102150405"} {
		if t, err := time.ParseInLocation(layout, s, cntime.Loc); err == nil {
			return t.Unix()
		}
	}
	if d := cntime.CompactDay(s); len(d) == 8 {
		if t, err := time.ParseInLocation("20060102", d, cntime.Loc); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// adjVerdictValue 把 verdict 字符串映射为 gauge 数值（ok=1 / warn=0.5 / fail=0 / 未知=-1）。
func adjVerdictValue(v string) float64 {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "ok":
		return 1
	case "warn":
		return 0.5
	case "fail":
		return 0
	default:
		return -1
	}
}

// adjShadowStatusValue 把影子状态映射为 gauge 数值（ok=1 / mismatch=0 / unavailable=-1）。
func adjShadowStatusValue(s string) float64 {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ok":
		return 1
	case "mismatch":
		return 0
	case "unavailable":
		return -1
	default:
		return -1
	}
}

// exportAdjMetrics 从只读查询派生所有 §ADJ-OPS 指标并写入 metrics 包。
// 数据库为 nil 或表缺失时仍写出 verdict=-1 / outcome=missing，绝不伪造健康读数。
func exportAdjMetrics(db *store.DB, asOf string) error {
	for _, name := range adjLabeledMetricNames {
		metrics.ClearLabeledGauges(name)
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	byScope := map[string]store.AdjAuditRunView{}
	shadowByScope := map[string]store.AdjAuditRunView{}
	counts := map[string]int64{}
	lags := map[string]int{}

	// 读取最新正式审计行与影子对账行；db 为空或读取失败时 fail-closed 记错误并继续导出已知读数。
	if db != nil {
		if m, err := db.LatestAdjAuditByScope(); err == nil {
			byScope = m
		} else {
			recordErr(err)
		}
		if m, err := db.LatestAdjShadowByScope(); err == nil {
			shadowByScope = m
		} else {
			recordErr(err)
		}
		counts = db.AdjAuditRunCounts()
		_, qmtVerErr := db.ActiveDataVersion("qmt_adj_factor")
		qmtReady := qmtVerErr == nil
		for _, ds := range adjLagDatasets {
			if strings.HasPrefix(ds, "qmt_") && !qmtReady {
				continue // §514：未导入盒端主源时不输出 qmt 数据集读数
			}
			if lag, err := db.AdjDatasetLagTradingDays(ds, asOf, nil); err == nil {
				lags[ds] = lag
				metrics.SetLabeledGauge(metricAdjDataLag, map[string]string{"dataset": ds}, float64(lag))
			} else {
				recordErr(err)
			}
		}
	}

	failedFlag := int64(0)
	shadowMismatchFlag := int64(0)
	staleFlag := int64(0)
	if lags["adj_audit_incremental"] > 1 || lags["adj_audit_full"] > 5 {
		staleFlag = 1
	}

	// 逐 scope 输出 verdict/计数/偏差/影子指标，并汇总最近成功审计时间。
	maxLastOK := int64(0)
	for _, scope := range adjScopes {
		labels := map[string]string{"scope": scope}
		v, ok := byScope[scope]
		verdict := -1.0
		latestOK := 0.0
		if ok {
			verdict = adjVerdictValue(v.Verdict)
			if strings.EqualFold(v.Verdict, "ok") {
				latestOK = 1
			}
			if strings.EqualFold(v.Verdict, "fail") {
				failedFlag = 1
			}
		}
		metrics.SetLabeledGauge(metricAdjAuditVerdict, labels, verdict)
		metrics.SetLabeledGauge(metricAdjLatestAuditOK, labels, latestOK)

		// 最近一次成功审计时间戳：单独取该 scope 最新 verdict=ok 的正式行。
		lastOK := int64(0)
		if db != nil {
			if fin, err := db.LatestAdjOkAuditFinished(scope); err == nil {
				lastOK = adjParseFinishedEpoch(fin)
			} else {
				recordErr(err)
			}
		}
		if lastOK > maxLastOK {
			maxLastOK = lastOK
		}
		metrics.SetLabeledGauge(metricAdjAuditLastSuccess, labels, float64(lastOK))

		if ok {
			metrics.SetLabeledGauge(metricAdjAuditMissingRows, labels, float64(v.MissingRows))
			metrics.SetLabeledGauge(metricAdjAuditBadRows, labels, float64(v.BadRows))
			metrics.SetLabeledGauge(metricAdjAuditUnverified, labels, float64(v.UnverifiedRows))
			metrics.SetLabeledGauge(metricAdjAuditBadCodes, labels, float64(v.BadCodes))
			metrics.SetLabeledGauge(metricAdjAuditMaxDevPP, labels, v.MaxDevPP)
			metrics.SetLabeledGauge(metricAdjAuditP50DevPP, labels, v.P50DevPP)
			metrics.SetLabeledGauge(metricAdjAuditP95DevPP, labels, v.P95DevPP)
		}

		// 影子指标：只认最近一条 shadow_status 非空的正式行；无影子记录时不输出该 scope。
		if sv, sok := shadowByScope[scope]; sok {
			metrics.SetLabeledGauge(metricAdjShadowStatus, labels, adjShadowStatusValue(sv.ShadowStatus))
			mism := float64(sv.ShadowExDateMismatches + sv.ShadowFactorMismatch)
			metrics.SetLabeledGauge(metricAdjShadowMismatches, labels, mism)
			if strings.EqualFold(sv.ShadowStatus, "mismatch") {
				shadowMismatchFlag = 1
			}
		}
	}

	// 输出版本、尾部序号与已注册数据源统计；db 为空时跳过版本探测。
	if db != nil {
		if dv, err := db.ActiveDataVersion("ths_adj_factor"); err == nil && strings.TrimSpace(dv.Version) != "" {
			metrics.SetLabeledGauge(metricAdjHistoryVersion, map[string]string{
				"scope":       "ths_adj_factor",
				"version":     dv.Version,
				"events_hash": dv.EventsHash,
			}, 1)
			metrics.SetLabeledGauge(metricAdjTailSeq, map[string]string{"scope": "ths_adj_factor"}, float64(dv.TailSeq))
		} else if err != nil && !errors.Is(err, store.ErrDataVersionMissing) {
			recordErr(err)
		}
		if mm, err := db.AdjMetaMismatchCount(); err == nil {
			for _, scope := range adjScopes {
				metrics.SetLabeledGauge(metricAdjMetaMismatchRows, map[string]string{"scope": scope}, float64(mm))
			}
		} else {
			recordErr(err)
		}
	}

	// 数据源结果计数（DB 派生、绝对写，单调不回退）；零条正式行才输出 outcome="missing"=1。
	total := counts["total"]
	if total == 0 {
		for _, outcome := range []string{"success", "deviation", "failure", "degraded"} {
			metrics.DeleteDataSourceEvent(adjSourceName, outcome)
		}
		metrics.SetDataSourceEventCount(adjSourceName, "missing", 1)
	} else {
		metrics.DeleteDataSourceEvent(adjSourceName, "missing")
		for _, outcome := range []string{"success", "deviation", "failure", "degraded"} {
			metrics.SetDataSourceEventCount(adjSourceName, outcome, counts[outcome])
		}
	}
	// 对应指标 quant_data_source_last_success_timestamp_seconds{source="ths_adj"}。
	metrics.SetDataSourceLastSuccess(adjSourceName, maxLastOK)

	// 进程内告警量规（对应 alerter.go 第 32-34 条规则）。
	metrics.SetGauge("adj_audit_failed_flag", failedFlag)
	metrics.SetGauge("adj_audit_stale_flag", staleFlag)
	metrics.SetGauge("adj_shadow_mismatch_flag", shadowMismatchFlag)

	return firstErr
}

// 编译期确认常量未被误删（供静态门禁与测试引用）。
var _ = adjSourceLastSuccessMetric
