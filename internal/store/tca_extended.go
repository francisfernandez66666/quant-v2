// tca_extended.go §TQ-TCA（2026-12-30）：三基准扩展 TCA、Implementation Shortfall 与 markout。
//
// Stage A 只读现有 fills_effective/orders/minute_klines 可得字段（信号价滑点/窗口 VWAP 等）；
// ArrivalBps/Markout30sBps/Markout5mBps 需要盒端报价快照（Stage B，未获 owner 授权前不采集），
// 缺数据一律 nil（omitempty），绝不序列化 0 冒充 0bp。所有扩展字段均为指针。
// English: extended TCA (Stage A existing fields; Stage B quote-derived fields stay nil until
// authorized capture exists). Perold implementation shortfall and markout pure functions.
package store

import (
	"database/sql"
)

// Stage B 覆盖率门槛：采集覆盖 <80% 则该统计 unavailable（不外推全体成交）。
const QuoteCoverageMin = 0.80

// QuoteCoverage 成交报价快照覆盖率。
type QuoteCoverage struct {
	FillsTotal       int      `json:"fills_total"`
	FillsWithQuote   int      `json:"fills_with_quote"`
	Coverage         *float64 `json:"coverage,omitempty"`
	MinRequired      float64  `json:"min_required"`
	MarkoutAvailable bool     `json:"markout_available"`
	Note             string   `json:"note,omitempty"`
}

// FillQuote Stage B 每笔成交的紧凑报价快照（到达 mid/成交 mid/30s/5m mid）。
type FillQuote struct {
	FillID     string
	Side       string
	FillPrice  float64
	ArrivalMid *float64
	Mid30s     *float64
	Mid5m      *float64
	ObservedAt string
	Source     string
	// 可选母单字段（仅当已有显式父单/剩余量读数时填；缺则 IS 缺席，不伪造 0）。
	FilledQty     int
	UnfilledQty   int
	FillAvgPrice  float64
	DecisionPrice float64
	ExplicitFee   float64
}

// ExtendedTCA 扩展 TCA（旧 RealTCA 字段全部保留；新字段皆指针，缺样缺席）。
type ExtendedTCA struct {
	// Stage A 可得字段。
	SignalPriceBps     *float64 `json:"signal_price_bps,omitempty"`
	IntervalVWAPBps    *float64 `json:"interval_vwap_bps,omitempty"`
	UnfilledOppCostBps *float64 `json:"unfilled_opp_cost_bps,omitempty"`
	// Stage B 可得字段（未采集保持 nil）。
	ArrivalBps                 *float64       `json:"arrival_bps,omitempty"`
	Markout30sBps              *float64       `json:"markout_30s_bps,omitempty"`
	Markout5mBps               *float64       `json:"markout_5m_bps,omitempty"`
	ImplementationShortfallBps *float64       `json:"implementation_shortfall_bps,omitempty"`
	Source                     string         `json:"source,omitempty"`
	Quality                    string         `json:"quality,omitempty"`
	ObservedAt                 string         `json:"observed_at,omitempty"`
	Coverage                   *QuoteCoverage `json:"coverage,omitempty"`
	Stage                      string         `json:"stage,omitempty"`
}

// ImplementationShortfall Perold 实现缺口（bp）：
// side_sign=BUY:+1/SELL:-1；
// IS = side_sign×[(fillAvg−decision)×filledQty + (end−decision)×unfilledQty] + explicitFee；
// 除以 decisionPrice×(filledQty+unfilledQty) 再 ×1e4 得 bp。
// 缺方向、任一价格<=0、负数量或总量=0 返回 ok=false（不伪造 0）。
func ImplementationShortfall(side string, filledQty, unfilledQty, fillAvgPrice, decisionPrice, endPrice, explicitFee float64) (isBps float64, ok bool) {
	sign := 0.0
	switch side {
	case "买入", "BUY", "buy":
		sign = 1.0
	case "卖出", "SELL", "sell":
		sign = -1.0
	default:
		return 0, false
	}
	// 非法数量/价格一律弃权（返回 ok=false），绝不把缺失写成 0bp。
	if filledQty < 0 || unfilledQty < 0 || filledQty+unfilledQty <= 0 {
		return 0, false
	}
	if decisionPrice <= 0 || endPrice <= 0 {
		return 0, false
	}
	if filledQty > 0 && fillAvgPrice <= 0 {
		return 0, false
	}
	if explicitFee < 0 {
		return 0, false
	}
	// 已成交价差与未成交机会成本都按决策价计，显式费用加在分子（与方向无关）。
	num := sign*((fillAvgPrice-decisionPrice)*filledQty+(endPrice-decisionPrice)*unfilledQty) + explicitFee
	den := decisionPrice * (filledQty + unfilledQty)
	if den <= 0 {
		return 0, false
	}
	return num / den * 10000.0, true
}

// MarkoutBps 成交后 markout：side_sign × (futureMid − fillPrice) / midAtFill × 1e4。
// 买卖方向对称：被动买成交后 mid 下跌为负、被动卖成交后 mid 上涨为负（不利选择）。
func MarkoutBps(side string, midAtFill, futureMid, fillPrice float64) (float64, bool) {
	// 分母是成交时 mid，方向系数买入 +1 / 卖出 -1（不利选择恒为负）。
	if midAtFill <= 0 || futureMid <= 0 || fillPrice <= 0 {
		return 0, false
	}
	sign := 0.0
	switch side {
	case "买入", "BUY", "buy":
		sign = 1.0
	case "卖出", "SELL", "sell":
		sign = -1.0
	default:
		return 0, false
	}
	return sign * (futureMid - fillPrice) / midAtFill * 10000.0, true
}

// CoverageAvailable 覆盖率门槛判定：<80% 或分母<=0 返回 unavailable（false）。
func CoverageAvailable(cov QuoteCoverage) bool {
	if cov.FillsTotal <= 0 || cov.FillsWithQuote < 0 {
		return false
	}
	ratio := float64(cov.FillsWithQuote) / float64(cov.FillsTotal)
	return ratio >= QuoteCoverageMin-1e-12
}

// BuildExtendedTCA 由基础 RealTCA 与可选的 Stage B 报价快照构造扩展读数。
// Stage A 字段从 RealTCA 派生；Stage B 字段仅在覆盖率达标且有有效 mid 时产出，
// 否则保持 nil（不把缺采集写成 0bp）。
func BuildExtendedTCA(base *RealTCA, quotes []FillQuote, cov QuoteCoverage) *ExtendedTCA {
	if base == nil {
		return nil
	}
	ext := &ExtendedTCA{Stage: "A", Source: "fills_effective+orders", Quality: "stage_a_only"}
	// Stage A：信号价滑点优先取买/卖样本合并的中位（有则填，无则 nil）。
	ext.SignalPriceBps = mergeSideMedians(base.BuyMedBps, base.SellMedBps)
	if base.Priced > 0 {
		q := "ok"
		ext.Quality = "stage_a_" + q
	}
	if cov.FillsTotal > 0 {
		ratio := float64(cov.FillsWithQuote) / float64(cov.FillsTotal)
		c := cov
		c.MinRequired = QuoteCoverageMin
		c.Coverage = &ratio
		if CoverageAvailable(cov) {
			c.MarkoutAvailable = true
			c.Note = "ok"
		} else {
			c.MarkoutAvailable = false
			c.Note = "coverage_below_80pct"
		}
		ext.Coverage = &c
	}
	// Stage B：仅覆盖率达标时计算 markout/arrival；否则 Stage B 字段保持 nil。
	if cov.FillsTotal > 0 && CoverageAvailable(cov) {
		var arr, m30, m5, isVals []float64
		obsAt := ""
		for _, q := range quotes {
			if q.ObservedAt > obsAt {
				obsAt = q.ObservedAt
			}
			if q.ArrivalMid != nil && *q.ArrivalMid > 0 && q.FillPrice > 0 {
				// ArrivalBps 口径：sign × (fillPrice − arrivalMid)/arrivalMid × 1e4（到达 mid 到成交的滑点）。
				sign := 1.0
				if q.Side == "卖出" || q.Side == "SELL" || q.Side == "sell" {
					sign = -1.0
				}
				arr = append(arr, sign*(q.FillPrice-*q.ArrivalMid)/(*q.ArrivalMid)*10000.0)
			}
			if q.Mid30s != nil && q.FillPrice > 0 {
				if v, ok := MarkoutBps(q.Side, q.FillPrice, *q.Mid30s, q.FillPrice); ok {
					m30 = append(m30, v)
				}
			}
			if q.Mid5m != nil && q.FillPrice > 0 {
				if v, ok := MarkoutBps(q.Side, q.FillPrice, *q.Mid5m, q.FillPrice); ok {
					m5 = append(m5, v)
				}
			}
			// 仅当有显式决策价与已成交量时计算 Perold IS；缺读数保持 nil（不补 0）。
			if q.DecisionPrice > 0 && q.FilledQty > 0 {
				avg := q.FillAvgPrice
				if avg <= 0 {
					avg = q.FillPrice
				}
				if v, ok := ImplementationShortfall(q.Side, float64(q.FilledQty), float64(q.UnfilledQty),
					avg, q.DecisionPrice, q.FillPrice, q.ExplicitFee); ok {
					isVals = append(isVals, v)
				}
			}
		}
		ext.ArrivalBps = medianBpsPtr(arr)
		ext.Markout30sBps = medianBpsPtr(m30)
		ext.Markout5mBps = medianBpsPtr(m5)
		ext.ImplementationShortfallBps = medianBpsPtr(isVals)
		ext.ObservedAt = obsAt
		ext.Stage = "B"
		if len(m30)+len(m5) > 0 {
			ext.Source = "fills_effective+orders+tca_fill_quotes"
			ext.Quality = "stage_b_observed"
		} else {
			ext.Quality = "stage_b_no_markout"
		}
	}
	return ext
}

// mergeSideMedians 合并买卖两侧中位（缺失侧取另一侧；都缺返回 nil）。
func mergeSideMedians(buy, sell *float64) *float64 {
	if buy == nil && sell == nil {
		return nil
	}
	if buy == nil {
		v := *sell
		return &v
	}
	if sell == nil {
		v := *buy
		return &v
	}
	v := (*buy * 0.5) + (*sell * 0.5)
	return &v
}

// AttachExtended 把扩展读数挂到 RealTCA（旧字段不动）。
func AttachExtended(base *RealTCA, ext *ExtendedTCA) {
	if base == nil {
		return
	}
	base.Extended = ext
}

// ExtendedFillTCA Stage A 扩展入口：按 base 当日、同账号可见性读取可选 tca_fill_quotes
// （表不存在/读失败按无快照处理，Stage B 保持 nil），构造并挂载扩展读数。
func (d *DB) ExtendedFillTCA(base *RealTCA) *ExtendedTCA {
	if base == nil {
		return nil
	}
	quotes, total := d.loadFillQuotesBestEffort(base.Day, base.Priced+base.Skipped)
	cov := QuoteCoverage{FillsTotal: total, FillsWithQuote: len(quotes)}
	ext := BuildExtendedTCA(base, quotes, cov)
	AttachExtended(base, ext)
	return ext
}

// loadFillQuotesBestEffort 读取可选报价快照表；缺表/缺列一律返回空（Stage B unavailable）。
func (d *DB) loadFillQuotesBestEffort(day string, fallbackTotal int) ([]FillQuote, int) {
	var exists int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='tca_fill_quotes'`).Scan(&exists); err != nil || exists == 0 {
		return nil, fallbackTotal
	}
	rows, err := d.db.Query(`SELECT fill_id, side, fill_price, arrival_mid, mid_30s, mid_5m,
		COALESCE(observed_at,''), COALESCE(source,'') FROM tca_fill_quotes
		WHERE substr(COALESCE(observed_at,''),1,10)=?`, day)
	if err != nil {
		return nil, fallbackTotal
	}
	defer rows.Close()
	var out []FillQuote
	for rows.Next() {
		var q FillQuote
		var arr, m30, m5 sql.NullFloat64
		if err := rows.Scan(&q.FillID, &q.Side, &q.FillPrice, &arr, &m30, &m5, &q.ObservedAt, &q.Source); err != nil {
			continue
		}
		if arr.Valid {
			v := arr.Float64
			q.ArrivalMid = &v
		}
		if m30.Valid {
			v := m30.Float64
			q.Mid30s = &v
		}
		if m5.Valid {
			v := m5.Float64
			q.Mid5m = &v
		}
		out = append(out, q)
	}
	total := fallbackTotal
	if len(out) > total {
		total = len(out)
	}
	return out, total
}
