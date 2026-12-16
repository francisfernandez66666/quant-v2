// Package combat_agent 战法引擎：8a/8b 处理信号个股打分，以及持仓/自选的持续打分。
// momentum.go 实现动量分（量价 + MACD + 走势），作为 8a/8b 打分量的一部分。
// 三个子指标均输出 0~1 的比率，按配置权重加权后映射到 0~100 分。
//
// 动量分计算逻辑：
//   - 量价比：量比 + 涨幅，量价齐升得分最高；放量下跌时量能分折半
//   - MACD比：金叉 + 水上 + 红柱，来自分钟级 MACD，三项各占 1/3
//   - 走势比：站上均线 + 多头排列 + 5日上行，来自日K，四项各占 1/4
//
// 数据来源：8a/8b 打分池行情（同花顺/新浪实时量价 + 日K + 分钟MACD）
// 数据缺失时对应子项按 0 降级，不影响整体出分
package combat_agent

import (
	"math"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy_engine"
)

// MomentumScore 计算动量分（0~100）：量价权重 + MACD权重 + 走势权重（默认 40/30/30，前端可配）。
// 数据来源为 8a/8b 打分池行情（同花顺/新浪实时量价 + 日K + 分钟MACD）。
// 数据缺失时对应子项按 0 降级，不影响整体出分；权重全 0 时回退默认 40/30/30。
//
// 参数：
//   - md: 行情数据快照
//   - w: 三子项权重配置
//
// 返回值：
//   - 四舍五入后的整数动量分（0~100）
func MomentumScore(md *strategy_engine.StockMarketData, w config.MomentumConfig, nowArgs ...time.Time) float64 {
	// 权重全 0（未配置）→ 回退默认 40/30/30
	if w.VolumePriceWeight == 0 && w.MACDWeight == 0 && w.TrendWeight == 0 {
		w = config.MomentumConfig{VolumePriceWeight: 40, MACDWeight: 30, TrendWeight: 30, SignalThreshold: 60}
	}
	if md == nil {
		return 0
	}
	now := cntime.Now()
	if len(nowArgs) > 0 && !nowArgs[0].IsZero() {
		now = nowArgs[0]
	}
	// §FIVE-STRATEGIES 2026-12-16：残差动量模式（默认关闭=旧 40/30/30 路径）
	if w.ResidualMomentumEnabled {
		return math.Round(residualMomentumScore(md, w))
	}
	s := volumePriceRatio(md, now)*w.VolumePriceWeight + macdRatio(md)*w.MACDWeight + trendRatio(md)*w.TrendWeight
	if s > 100 {
		s = 100
	}
	return math.Round(s)
}

// momentumRatioPct 把比例口径（0.07=7%）与百分点口径（7=7%）归一为百分点，
// 与 §10 的 JSON 比例约定一致；0/负值保持 0（=关闸）。
func momentumRatioPct(v float64) float64 {
	if v > 0 && v < 1 {
		return v * 100
	}
	if v <= 0 {
		return 0
	}
	return v
}

// momentumVolumeRatioNow 当日量 / 剔除今日的 20 日均量（盘中按已流逝交易分钟归一）。
func momentumVolumeRatioNow(md *strategy_engine.StockMarketData, now time.Time) float64 {
	if md == nil || md.Quote == nil || len(md.KLines) == 0 {
		return 0
	}
	kl := md.KLines
	avgV := avgVol(kl[:len(kl)-1], 20)
	if avgV <= 0 {
		return 0
	}
	return IntradayVolumeRatio(now, md.Quote.Volume, avgV)
}

// momentumAdmissionOK §4.5.3 动量准入四闸：成交额、当日涨幅、量比、追高。
// 全部默认 0=off；关闭时与今天逐字节一致。涨幅/追高按 JSON 比例口径（0.07=7%）。
func momentumAdmissionOK(md *strategy_engine.StockMarketData, w config.MomentumConfig, now time.Time) bool {
	if md == nil {
		return false
	}
	if w.MinAmount > 0 && (md.Quote == nil || md.Quote.Amount < w.MinAmount) {
		return false
	}
	if pct := momentumRatioPct(w.MaxIntradayGainPct); pct > 0 && md.ChangePct > pct {
		return false
	}
	if w.MinVolRatio > 0 && momentumVolumeRatioNow(md, now) < w.MinVolRatio {
		return false
	}
	if pct := momentumRatioPct(w.ChaseMaxGapPct); pct > 0 && md.Quote != nil {
		base := md.Quote.PrevClose
		if base <= 0 {
			base = md.Quote.Close
		}
		if base > 0 && md.Price > 0 && (md.Price-base)/base*100 > pct {
			return false
		}
	}
	return true
}

// residualMomentumScore 残差/时序/换手 z 综合动量分（0~100，§4.5.3）。
// 残差动量 = 跳过最近 skip_recent_days 的窗口累计收益 / 日收益波动（信息比）；
// 时序动量 = Close[-1]/Close[-window]-1；换手 z 用成交量对 20 日均量的 z 近似。
func residualMomentumScore(md *strategy_engine.StockMarketData, w config.MomentumConfig) float64 {
	kl := md.KLines
	if len(kl) < 10 {
		return 0
	}
	window := w.MomentumWindow
	if window <= 0 {
		window = 60
	}
	skip := w.SkipRecentDays
	if skip < 0 {
		skip = 0
	}
	if skip == 0 {
		skip = 5
	}
	score := 0.0
	weightSum := 0.0
	// 残差动量（以 0 基准的简化残差：收益/波动）
	if infoRatio, ok := residualMomentum(kl, window, skip); ok {
		score += clamp01((infoRatio+2)/4) * 50
		weightSum += 50
	}
	if w.TsMomentumEnabled {
		tw := w.TsMomentumWindow
		if tw <= 0 {
			tw = 120
		}
		if ts := tsMomentum(kl, tw); ts > 0 {
			score += clamp01(ts*4) * 30
		}
		weightSum += 30
	}
	if w.TurnoverZEnabled {
		if z := turnoverZ(kl); z > 0 {
			score += clamp01(z/3) * 20
		}
		weightSum += 20
	}
	if weightSum > 0 {
		score = score / weightSum * 100
	}
	return math.Min(score, 100)
}

// residualMomentum 计算窗口内跳过最近 skip 日的累计收益/日收益波动（信息比）。
func residualMomentum(kl []data.KLine, window, skip int) (float64, bool) {
	n := len(kl)
	end := n - 1 - skip
	start := end - window
	if start < 0 {
		start = 0
	}
	if end-start < 5 {
		return 0, false
	}
	rets := make([]float64, 0, end-start)
	cum := 1.0
	for i := start + 1; i <= end; i++ {
		prev := kl[i-1].Close
		if prev <= 0 {
			continue
		}
		r := kl[i].Close/prev - 1
		rets = append(rets, r)
		cum *= 1 + r
	}
	if len(rets) < 5 {
		return 0, false
	}
	mean := 0.0
	for _, r := range rets {
		mean += r
	}
	mean /= float64(len(rets))
	varSum := 0.0
	for _, r := range rets {
		d := r - mean
		varSum += d * d
	}
	std := math.Sqrt(varSum / float64(len(rets)))
	if std <= 0 {
		return 0, false
	}
	return (cum - 1) / std, true
}

// tsMomentum 时序动量：Close[-1]/Close[-window]-1（不足窗口用首根）。
func tsMomentum(kl []data.KLine, window int) float64 {
	n := len(kl)
	if n < 2 || window <= 0 {
		return 0
	}
	idx := n - 1 - window
	if idx < 0 {
		idx = 0
	}
	base := kl[idx].Close
	if base <= 0 {
		return 0
	}
	return kl[n-1].Close/base - 1
}

// turnoverZ 换手/量能 z 近似：最近一日成交量相对 20 日均量的标准化偏离。
func turnoverZ(kl []data.KLine) float64 {
	n := len(kl)
	if n < 21 {
		return 0
	}
	vols := make([]float64, 0, 20)
	for i := n - 21; i < n-1; i++ {
		vols = append(vols, kl[i].Volume)
	}
	mean := 0.0
	for _, v := range vols {
		mean += v
	}
	mean /= float64(len(vols))
	if mean <= 0 {
		return 0
	}
	varSum := 0.0
	for _, v := range vols {
		d := v - mean
		varSum += d * d
	}
	std := math.Sqrt(varSum / float64(len(vols)))
	if std <= 0 {
		return 0
	}
	return (kl[n-1].Volume - mean) / std
}

// volumePriceRatio 量价比（0~1）：量比 + 涨幅，量价齐升得分最高；放量下跌时量能分折半。
func volumePriceRatio(md *strategy_engine.StockMarketData, now time.Time) float64 {
	q := md.Quote
	if q == nil || q.Price <= 0 || q.Volume <= 0 {
		return 0
	}
	kl := md.KLines
	if len(kl) == 0 {
		return 0
	}
	avgV := avgVol(kl[:len(kl)-1], 20)
	volScore := 0.0
	if avgV > 0 {
		ratio := IntradayVolumeRatio(now, q.Volume, avgV)
		switch {
		case ratio >= 2:
			volScore = 1.0
		case ratio >= 1.5:
			volScore = 0.75
		case ratio >= 1.2:
			volScore = 0.5
		case ratio >= 1:
			volScore = 0.25
		}
	}
	chg := md.ChangePct
	priceScore := 0.0
	switch {
	case chg >= 5:
		priceScore = 1.0
	case chg >= 3:
		priceScore = 0.75
	case chg >= 1:
		priceScore = 0.5
	case chg >= 0:
		priceScore = 0.25
	}
	if chg < 0 {
		volScore *= 0.5
	}
	return (volScore + priceScore) / 2
}

// macdRatio MACD 比（0~1）：金叉 + 水上 + 红柱，来自分钟级 MACD，三项各占 1/3。
func macdRatio(md *strategy_engine.StockMarketData) float64 {
	m := md.MinuteMACD
	if m.DIF == 0 && m.DEA == 0 {
		return 0
	}
	s := 0.0
	if m.DIF > m.DEA {
		s += 1
	}
	if m.DIF > 0 {
		s += 1
	}
	if m.Bar > 0 {
		s += 1
	}
	return s / 3
}

// trendRatio 走势比（0~1）：站上均线 + 多头排列 + 5日上行，来自日K，四项各占 1/4。
func trendRatio(md *strategy_engine.StockMarketData) float64 {
	kl := md.KLines
	if len(kl) < 5 {
		return 0
	}
	last := kl[len(kl)-1]
	ma5 := ma(kl, 5)
	ma10 := ma(kl, 10)
	s := 0.0
	if last.Close > ma5 {
		s += 1
	}
	if last.Close > ma10 {
		s += 1
	}
	if ma5 > ma10 {
		s += 1
	}
	if len(kl) >= 6 {
		prev5 := kl[len(kl)-6].Close
		if prev5 > 0 && (last.Close-prev5)/prev5*100 > 0 {
			s += 1
		}
	}
	return s / 4
}
