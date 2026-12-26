// capacity.go — B4 容量/流动性只读诊断（§5.9 基础版，仅诊断不改主指标）。
//
// 口径：入场日前 ADVWindow 个交易日的 ths_daily 原始成交额均值（停牌/无数据不计）；
// 以示例组合名义额按参与率上限估算清算天数、P90 与静态建议规模上限。
// 所有字段只进入 capacity_diagnostics / constrained.capacity，绝不参与 AvgExcess。
// English: read-only ADV capacity diagnostics; never affects selection or main return metrics.
package backtest

import (
	"fmt"
	"math"
	"sort"
)

const (
	// DefaultParticipationRate 单票单日不超过 ADV 的默认参与率（仅诊断假设）。
	DefaultParticipationRate = 0.10
	// DefaultADVWindow 默认 ADV 回看交易日数。
	DefaultADVWindow = 20
	// DefaultCapacityNotional 默认示例组合名义额（1000 万元）。
	DefaultCapacityNotional = 10000000.0
	// CapacityMinADVObs 单票 ADV 样本下限（低于此值视作样本不足 unavailable）。
	CapacityMinADVObs = 5
)

// CapacityDiag 容量/流动性诊断汇总。
type CapacityDiag struct {
	ParticipRate          float64 `json:"particip_rate"`
	ADVWindow             int     `json:"adv_window"`
	SampleNotional        float64 `json:"sample_notional"`
	MedianADV             float64 `json:"median_adv_yuan"`
	MedianDaysToLiquidate float64 `json:"median_days_to_liquidate"`
	P90DaysToLiquidate    float64 `json:"p90_days_to_liquidate"`
	EstimatedMaxNotional  float64 `json:"estimated_max_notional"`
	Available             bool    `json:"available"`
	UnavailableReason     string  `json:"unavailable_reason,omitempty"`
}

// CapacityPick 容量诊断所需的单票最小信息。
type CapacityPick struct {
	Code      string
	EntryDate string
}

// CapacityOptions 容量诊断参数（零值使用默认常量）。
type CapacityOptions struct {
	ParticipationRate float64
	ADVWindow         int
	SampleNotional    float64
}

func (o CapacityOptions) normalized() CapacityOptions {
	if o.ParticipationRate <= 0 || math.IsNaN(o.ParticipationRate) {
		o.ParticipationRate = DefaultParticipationRate
	}
	if o.ADVWindow <= 0 {
		o.ADVWindow = DefaultADVWindow
	}
	if o.SampleNotional <= 0 || math.IsNaN(o.SampleNotional) {
		o.SampleNotional = DefaultCapacityNotional
	}
	return o
}

// executionCalendar 一次读取交易日历，供诊断/模型复用（升序）。
type executionCalendar struct {
	dates []string
	idx   map[string]int
}

func loadExecutionCalendar(data ExecutionData) (*executionCalendar, error) {
	dates, err := data.TradingDates("00000000", "99999999")
	if err != nil {
		return nil, err
	}
	idx := make(map[string]int, len(dates))
	for i, d := range dates {
		idx[d] = i
	}
	return &executionCalendar{dates: dates, idx: idx}, nil
}

// priorDates 返回 day 之前（严格不含 day）最近 n 个交易日，升序返回。
func (c *executionCalendar) priorDates(day string, n int) []string {
	if c == nil || n <= 0 || len(c.dates) == 0 {
		return nil
	}
	pos := sort.SearchStrings(c.dates, day)
	if pos > len(c.dates) {
		pos = len(c.dates)
	}
	// 若 day 不在日历中，SearchStrings 仍给出首个 >= day 的位置，之前即 < day。
	start := pos - n
	if start < 0 {
		start = 0
	}
	out := make([]string, 0, pos-start)
	out = append(out, c.dates[start:pos]...)
	return out
}

// nextDates 返回 day 起（含 day 若在日历中）连续 n 个交易日。
func (c *executionCalendar) nextDates(day string, n int) []string {
	if c == nil || n <= 0 || len(c.dates) == 0 {
		return nil
	}
	pos := sort.SearchStrings(c.dates, day)
	if pos >= len(c.dates) || c.dates[pos] != day {
		// day 不是交易日：从首个 > day 开始。
		pos = sort.Search(len(c.dates), func(i int) bool { return c.dates[i] > day })
	}
	end := pos + n
	if end > len(c.dates) {
		end = len(c.dates)
	}
	if pos >= end {
		return nil
	}
	return append([]string(nil), c.dates[pos:end]...)
}

// calcADV 计算某票某日之前基于原始 ths_daily.amount 的窗口 ADV。
// 只统计窗口内有效 bar（vol>0 且 amount>0）；有效样本 < minObs 返回 ok=false。
func calcADV(data ExecutionData, cal *executionCalendar, code, day string, window, minObs int) (float64, int, bool, error) {
	if window <= 0 {
		window = DefaultADVWindow
	}
	dates := cal.priorDates(day, window)
	if len(dates) == 0 {
		return 0, 0, false, nil
	}
	var sum float64
	n := 0
	for _, d := range dates {
		b, ok, err := data.BarOn(code, d)
		if err != nil {
			return 0, 0, false, err
		}
		if !ok || b.Vol <= 0 || b.Amount <= 0 {
			continue
		}
		sum += b.Amount
		n++
	}
	if n < minObs || n == 0 {
		return 0, n, false, nil
	}
	return sum / float64(n), n, true, nil
}

func sortedFloat64(vals []float64) []float64 {
	out := append([]float64(nil), vals...)
	sort.Float64s(out)
	return out
}

func medianSorted(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func percentileSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	// 最近秩法：ceil(p*n)-1，确定性且对 P90 样本边界可单测。
	pos := int(math.Ceil(p*float64(n))) - 1
	if pos < 0 {
		pos = 0
	}
	if pos >= n {
		pos = n - 1
	}
	return sorted[pos]
}

// ComputeCapacity 根据入选票与入场日前 ADV 计算容量诊断。
func ComputeCapacity(data ExecutionData, picks []CapacityPick, opts CapacityOptions) (CapacityDiag, error) {
	o := opts.normalized()
	d := CapacityDiag{
		ParticipRate:   o.ParticipationRate,
		ADVWindow:      o.ADVWindow,
		SampleNotional: o.SampleNotional,
	}
	if data == nil {
		d.UnavailableReason = "nil_data"
		return d, nil
	}
	if len(picks) == 0 {
		d.UnavailableReason = "no_picks"
		return d, nil
	}
	cal, err := loadExecutionCalendar(data)
	if err != nil {
		return d, err
	}
	advs := make([]float64, 0, len(picks))
	for _, p := range picks {
		adv, _, ok, err := calcADV(data, cal, p.Code, p.EntryDate, o.ADVWindow, CapacityMinADVObs)
		if err != nil {
			return d, err
		}
		if !ok {
			d.Available = false
			d.UnavailableReason = fmt.Sprintf("insufficient_adv_samples:%s", p.Code)
			return d, nil
		}
		advs = append(advs, adv)
	}
	perPick := o.SampleNotional / float64(len(picks))
	days := make([]float64, 0, len(picks))
	minADV := advs[0]
	for _, adv := range advs {
		if adv < minADV {
			minADV = adv
		}
		days = append(days, perPick/(o.ParticipationRate*adv))
	}
	sortedADV := sortedFloat64(advs)
	sortedDays := sortedFloat64(days)
	d.MedianADV = medianSorted(sortedADV)
	d.MedianDaysToLiquidate = medianSorted(sortedDays)
	d.P90DaysToLiquidate = percentileSorted(sortedDays, 0.9)
	// 保守静态上限：等权组合下最差单票也能在 1 日内按参与率上限清算。
	d.EstimatedMaxNotional = minADV * o.ParticipationRate * float64(len(picks))
	d.Available = true
	return d, nil
}
