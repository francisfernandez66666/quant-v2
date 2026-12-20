// lineage.go — §EVAL05-20261220 数据血缘 / 双源抽检 / 异常值的只读纯判据。
//
// 最小落地：不写生产表、不改行情主链；只提供可复用的规范化结构、哈希、
// 双源偏差计算和异常值分类（未知/停牌/非交易时段一律标 unknown，不画 0）。
// English: read-only lineage hash, cross-source deviation and anomaly classifier.
package data

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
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
