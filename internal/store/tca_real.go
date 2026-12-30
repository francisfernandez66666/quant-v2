// tca_real.go §REAL-TCA（2026-12-11）实盘当日成交 TCA（交易成本归因最小版）。
//
// 为什么单独一个文件、单独一套字段：模拟盘早就有 SlippageCalib（读 paper_trades），
// 但"实盘今天到底成交在信号价上下多少 bp、信号到成交隔了多少秒"从来没人算过。
// 本文件只做**实盘**、只读**当日**，口径与 SlippageCalib **逐字一致**（方向不许反）：
//
//	buy  = (price − signal_price)/signal_price × 1e4（买贵为正）
//	sell = (signal_price − price)/signal_price × 1e4（卖便宜为正）
//
// 数据源是 fills_effective（生效方向视图，人工勘误优先）LEFT JOIN orders：
//   - 信号价优先取成交行自带的 signal_price（§SIGNAL-ATTRIBUTION 烘焙值），
//     为 0/空时回落到对应委托行 orders.signal_price；
//   - 两处都没有 ⇒ 这笔计入 Skipped，**绝不编 0**（0 bp 会被读成"完美成交"，是假读数）。
//
// English: real-book daily TCA (minimal). Reuses SlippageCalib's bp sign convention but reads
// fills_effective JOIN orders instead of paper_trades; fills lacking a signal price are counted
// in Skipped, never silently turned into a 0 bp sample.
package store

import (
	"math"
	"sort"
	"time"
)

// RealTCA 实盘单日成交 TCA（信号价 → 实际成交价）。
//
// bp 字段用指针：无样本时序列化为「缺席」而不是 0，前端据此显式显示"今日无可用信号价样本"。
// 计数（Buys/Sells/Priced/Skipped）永远有值，是分母，0 是真实的 0。
// English: bp fields are pointers so "no sample" serializes as absent (not a fake 0 bp).
type RealTCA struct {
	Day            string   `json:"day"`
	Buys           int      `json:"buys"`  // 参与统计的买入笔数（有信号价）
	Sells          int      `json:"sells"` // 参与统计的卖出笔数（有信号价）
	BuyMedBps      *float64 `json:"buy_med_bps,omitempty"`
	SellMedBps     *float64 `json:"sell_med_bps,omitempty"`
	BuyP90Bps      *float64 `json:"buy_p90_bps,omitempty"`
	SellP90Bps     *float64 `json:"sell_p90_bps,omitempty"`
	MedianLatencyS *float64 `json:"median_latency_s,omitempty"`
	Priced         int      `json:"priced"`  // 有信号价、参与 bp 统计的笔数（分母）
	Skipped        int      `json:"skipped"` // 缺信号价被跳过的笔数
	// §TQ-TCA（2026-12-30）：扩展只读指标（Stage A 可得字段 + Stage B 未采集保持 nil）。
	Extended *ExtendedTCA `json:"extended,omitempty"`
}

// RealFillSlippage 统计某一交易日某账号的实盘成交 TCA。
//
// day 为北京时间交易日 YYYY-MM-DD（与 orders.created_at / fills.traded_at 同形态）。
// userID 为空时只看遗留全局行（user_id=”）；非空时包含本人行 + 遗留全局行，
// 与 handleQMTTrades 的可见性口径保持一致（空 user_id = 遗留全局行对所有人可见）。
//
// English: computes one day's real TCA for a user (own rows + legacy global rows, matching the
// trades-handler visibility rule).
func (d *DB) RealFillSlippage(day, userID string) (*RealTCA, error) {
	out := &RealTCA{Day: day}
	rows, err := d.db.Query(`SELECT f.side, f.price,
		COALESCE(f.signal_price,0), COALESCE(o.signal_price,0),
		f.traded_at, COALESCE(o.created_at,'')
		FROM fills_effective f
		LEFT JOIN orders o ON o.order_id = f.order_id
		WHERE (f.user_id = '' OR f.user_id = ?)
		  AND substr(f.traded_at,1,10) = ?
		  AND f.side IN ('买入','卖出')`, userID, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var buys, sells, latencies []float64
	for rows.Next() {
		var side, tradedAt, orderAt string
		var price, fillSignal, orderSignal float64
		if err := rows.Scan(&side, &price, &fillSignal, &orderSignal, &tradedAt, &orderAt); err != nil {
			continue
		}
		// 信号价：成交行自带优先，回落委托行；两处都无效 ⇒ 跳过并计 Skipped。
		sig := fillSignal
		if sig <= 0 {
			sig = orderSignal
		}
		if sig <= 0 || price <= 0 {
			out.Skipped++
			continue
		}
		// 与 SlippageCalib 同方向的 bp：
		var bps float64
		if side == "买入" {
			bps = (price - sig) / sig * 10000
			buys = append(buys, bps)
			out.Buys++
		} else {
			bps = (sig - price) / sig * 10000
			sells = append(sells, bps)
			out.Sells++
		}
		out.Priced++
		// 延迟：成交时刻 − 委托创建时刻（秒）。任一不可解析或为负（钟差）则跳过。
		if lat, ok := latencySeconds(orderAt, tradedAt); ok {
			latencies = append(latencies, lat)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out.BuyMedBps = medianBpsPtr(buys)
	out.SellMedBps = medianBpsPtr(sells)
	out.BuyP90Bps = p90BpsPtr(buys)
	out.SellP90Bps = p90BpsPtr(sells)
	out.MedianLatencyS = medianBpsPtr(latencies)
	return out, nil
}

// latencySeconds 计算 traded_at − created_at 的秒差；任一空/格式错/负差值则返回 ok=false。
func latencySeconds(createdAt, tradedAt string) (float64, bool) {
	if createdAt == "" || tradedAt == "" {
		return 0, false
	}
	const layout = "2006-01-02 15:04:05"
	c, err := time.Parse(layout, createdAt)
	if err != nil {
		return 0, false
	}
	t, err := time.Parse(layout, tradedAt)
	if err != nil {
		return 0, false
	}
	sec := t.Sub(c).Seconds()
	if sec < 0 {
		return 0, false
	}
	return sec, true
}

// medianBpsPtr 返回排序后中位数的指针；空样本返回 nil（序列化为缺席，不伪造 0）。
func medianBpsPtr(xs []float64) *float64 {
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

// p90BpsPtr 返回 90 分位（nearest-rank）的指针；空样本返回 nil。
func p90BpsPtr(xs []float64) *float64 {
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
