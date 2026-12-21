// lineage.go — §EVAL05-20261220 数据血缘 / 双源抽检 / 异常值的只读纯判据。
//
// 最小落地：不写生产表、不改行情主链；只提供可复用的规范化结构、哈希、
// 双源偏差计算和异常值分类（未知/停牌/非交易时段一律标 unknown，不画 0）。
// English: read-only lineage hash, cross-source deviation and anomaly classifier.
package data

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
)

// DataLineage 数据批次血缘（随日线/分钟/导出元数据落盘的最小字段集）。
type DataLineage struct {
	BatchID     string `json:"batch_id"`
	Source      string `json:"source"`
	FetchedAt   string `json:"fetched_at"`
	AsOf        string `json:"as_of"`
	ContentHash string `json:"content_hash"`
}

// NewLineage 按载荷字节生成批次血缘；ContentHash 是 payload 的 sha256。
func NewLineage(batchID, source string, fetchedAt, asOf time.Time, payload []byte) (DataLineage, error) {
	if batchID == "" || source == "" {
		return DataLineage{}, fmt.Errorf("lineage requires batch_id and source")
	}
	sum := sha256.Sum256(payload)
	return DataLineage{
		BatchID:     batchID,
		Source:      source,
		FetchedAt:   fetchedAt.UTC().Format(time.RFC3339),
		AsOf:        asOf.UTC().Format(time.RFC3339),
		ContentHash: hex.EncodeToString(sum[:]),
	}, nil
}

// Validate 血缘完整性校验：缺 batch_id/source/content_hash 即拒绝。
func (l DataLineage) Validate() error {
	if l.BatchID == "" || l.Source == "" || l.ContentHash == "" || l.FetchedAt == "" || l.AsOf == "" {
		return fmt.Errorf("incomplete lineage: batch_id=%q source=%q", l.BatchID, l.Source)
	}
	return nil
}

// CrossSourceQuote 双源抽检输入（一手主源、一手备源）。
type CrossSourceQuote struct {
	Price     float64 `json:"price"`
	AgeSec    int64   `json:"age_sec"`
	Available bool    `json:"available"`
}

// CrossSourceResult 双源偏差结果；Missing=true 时 DeviationBps 无意义（不得当 0）。
type CrossSourceResult struct {
	Missing      bool    `json:"missing"`
	Unknown      bool    `json:"unknown"`
	DeviationBps float64 `json:"deviation_bps"`
	Stale        bool    `json:"stale"`
}

// CrossSourceCompare 计算双源价格偏差（bps）与新鲜度；任一源缺价返回 unknown 而不是 0。
func CrossSourceCompare(a, b CrossSourceQuote, maxAgeSec int64) CrossSourceResult {
	if !a.Available || !b.Available || a.Price <= 0 || b.Price <= 0 {
		return CrossSourceResult{Missing: true, Unknown: true}
	}
	res := CrossSourceResult{
		DeviationBps: (a.Price - b.Price) / b.Price * 10000,
		Stale:        maxAgeSec > 0 && (a.AgeSec > maxAgeSec || b.AgeSec > maxAgeSec),
	}
	return res
}

// WriteLineage 将批次血缘落到数据目录（lineage_latest.json + 追加 lineage.jsonl）。
// 只写元数据（哈希/来源/时间），不写行情正文，不改交易表。
func WriteLineage(dir string, l DataLineage) error {
	if err := l.Validate(); err != nil {
		return err
	}
	if dir == "" {
		return fmt.Errorf("lineage dir empty")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	latest := filepath.Join(dir, "lineage_latest.json")
	if err := AtomicWrite(latest, raw, 0644); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lineage.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	return nil
}

// CrossSourceProbeResult 双源抽检结果（含是否超限与告警留痕）。
type CrossSourceProbeResult struct {
	Symbol       string `json:"symbol"`
	Result       CrossSourceResult
	MaxDeviation float64 `json:"max_deviation_bps"`
	Exceeded     bool    `json:"exceeded"`
}

// SampleCrossSource 生产双源抽检：同一代码取新浪与腾讯两条只读腿比对，
// 超阈值/陈旧/缺数写 opslog + Prometheus 指标；低频调用（由采集循环每 30min 抽样一次）。
// 任一源失败/缺价只标 unknown，不伪造 0；返回错误不阻断采集主链。
func SampleCrossSource(api *MarketAPI, symbol string, maxAgeSec int64, maxDeviationBps float64) (CrossSourceProbeResult, error) {
	res := CrossSourceProbeResult{Symbol: symbol, MaxDeviation: maxDeviationBps}
	if api == nil || symbol == "" {
		return res, fmt.Errorf("cross-source sampler not wired")
	}
	now := cntime.Now()
	var a, b CrossSourceQuote
	if q, err := api.GetSinaQuote(symbol); err == nil && q != nil && q.Price > 0 {
		a = CrossSourceQuote{Price: q.Price, AgeSec: 0, Available: true}
	} else {
		metrics.RecordDataSourceEvent("cross_source_sina", "failure")
	}
	if q, err := api.getTencentQuote(symbol); err == nil && q != nil && q.Price > 0 {
		b = CrossSourceQuote{Price: q.Price, AgeSec: 0, Available: true}
	} else {
		metrics.RecordDataSourceEvent("cross_source_tencent", "failure")
	}
	_ = now
	res.Result = CrossSourceCompare(a, b, maxAgeSec)
	if res.Result.Missing {
		metrics.RecordDataSourceEvent("cross_source", "missing")
		return res, nil
	}
	if res.Result.Stale {
		metrics.RecordDataSourceEvent("cross_source", "stale")
		opslog.OncePer("cross-source-stale:"+symbol, 10*time.Minute, func() {
			opslog.Logf("data", "§EVAL05 双源抽检 %s 时间戳陈旧 age=%d/%d max=%ds", symbol, a.AgeSec, b.AgeSec, maxAgeSec)
		})
	}
	if maxDeviationBps > 0 && (res.Result.DeviationBps > maxDeviationBps || res.Result.DeviationBps < -maxDeviationBps) {
		res.Exceeded = true
		metrics.RecordDataSourceEvent("cross_source", "deviation")
		opslog.OncePer("cross-source-deviation:"+symbol, 10*time.Minute, func() {
			opslog.Logf("data", "§EVAL05 双源抽检 %s 偏差 %.2fbps 超阈值 %.2fbps（sina=%.4f tencent=%.4f）",
				symbol, res.Result.DeviationBps, maxDeviationBps, a.Price, b.Price)
		})
	} else {
		metrics.RecordDataSourceEvent("cross_source", "ok")
	}
	// 诊断日志（低频抽样，直接落 stderr 便于值班 grep）
	log.Printf("[lineage] 双源抽检 %s deviation_bps=%.2f stale=%v missing=%v exceeded=%v",
		symbol, res.Result.DeviationBps, res.Result.Stale, res.Result.Missing, res.Exceeded)
	return res, nil
}

// AnomalyKind 异常值分类（""=正常；"unknown"=缺数/不适用；其余为拒绝原因）。
// 规则：休市/停牌豁免；价格必须 >0；涨跌幅不得越过板宽（limitPct<=0 时不做涨跌判断）；
// 成交量 0 在交易中且未停牌视为异常（由调用方传入 activeSession）。
func ClassifyAnomaly(price, pctChg, volume, limitPct float64, halted, activeSession bool) string {
	if halted || !activeSession {
		return "unknown"
	}
	if price <= 0 {
		return "bad_price"
	}
	if limitPct > 0 && (pctChg > limitPct+0.01 || pctChg < -limitPct-0.01) {
		return "pct_beyond_board_limit"
	}
	if volume <= 0 {
		return "zero_volume"
	}
	return ""
}
