// execution_model.go — B4 完整成交约束/冲击/借券模型（§5.15，独立二次报告口径）。
//
// 设计边界（硬不变量）：
//   - 主报告 MeanExcess/AvgExcess 与选股完全不变；本模型只在 ConstrainedReport 里产出
//     constrained_avg_excess / constrained_median_excess 等二次口径；
//   - 任何缺源（ImpactK 未标定、借券无表/无费率、ADV 样本不足、涨跌停缺行）都显式
//     Available=false + UnavailableReason，绝不用 0 冒充免费/已评估；
//   - 费用参数唯一来源是 DefaultCostModel()（佣金率/最低佣金/印花税），不写重复字面量；
//   - 冲击/借券费用只进 TradeCostBreakdown，绝不泄漏进 cost.go / 主路径。
//
// English: full execution/impact/borrow model for the independent constrained report.
// Never feeds back into selection or the main AvgExcess; missing inputs are explicitly unavailable.
package backtest

import (
	"fmt"
	"math"
	"sort"

	"quant-trading-v2/internal/store"
)

const (
	// DefaultImpactSigmaWindow 计算日收益波动率 sigma_daily 的默认回看交易日数。
	DefaultImpactSigmaWindow = 60
	// DefaultMaxDeferDays 未成交部分最多递延重试的交易日数（含入场日在内逐日尝试）。
	DefaultMaxDeferDays = 5
	// DefaultTransferFeeRate 过户费默认 0（现行 CostModel 未包含过户费，保持同源不另造）。
	DefaultTransferFeeRate = 0.0
)

// ExecutionModel 完整受约束成交模型参数（结构体，不是接口）。
// English: configurable execution model parameters (struct, not interface).
type ExecutionModel struct {
	ParticipationRate float64 `json:"participation_rate"`  // 单票单日 ≤ ADV×参与率，默认 0.10
	ADVWindow         int     `json:"adv_window"`          // ADV 回看交易日数，默认 20
	ImpactModel       string  `json:"impact_model"`        // "sqrt_sigma" | "none"
	ImpactK           float64 `json:"impact_k"`            // 平方根冲击系数；0 → unavailable，不冒充免费
	ImpactSigmaWindow int     `json:"impact_sigma_window"` // 日收益波动回看窗口，默认 60
	CommissionRate    float64 `json:"commission_rate"`     // 沿用 CostModel 佣金率
	CommissionMinYuan float64 `json:"commission_min_yuan"` // 沿用 CostModel 最低佣金
	StampTaxRate      float64 `json:"stamp_tax_rate"`      // 沿用 CostModel 卖出印花税
	TransferFeeRate   float64 `json:"transfer_fee_rate"`   // 可选过户费（默认 0，与 CostModel 同源）
	BorrowEnabled     bool    `json:"borrow_enabled"`      // 做空/融券场景：无借券表 → unavailable
	LimitPriceMode    string  `json:"limit_price_mode"`    // 默认 stk_limit
	MaxDeferDays      int     `json:"max_defer_days"`      // 未成交递延上限，默认 5
}

// DefaultExecutionModel 返回默认模型：费率/最低佣金/印花税直接读 DefaultCostModel()（单一来源）。
// ImpactK 保持 0（生产无标定值）：直接运行会得到 Available=false + missing_impact_k。
// English: default model reading fee params from DefaultCostModel(); ImpactK stays 0 (unavailable).
func DefaultExecutionModel() ExecutionModel {
	cm := DefaultCostModel()
	return ExecutionModel{
		ParticipationRate: DefaultParticipationRate,
		ADVWindow:         DefaultADVWindow,
		ImpactModel:       "sqrt_sigma",
		ImpactK:           0,
		ImpactSigmaWindow: DefaultImpactSigmaWindow,
		CommissionRate:    cm.CommissionRate,
		CommissionMinYuan: cm.MinCommission,
		StampTaxRate:      cm.StampTaxRate,
		TransferFeeRate:   DefaultTransferFeeRate,
		BorrowEnabled:     false,
		LimitPriceMode:    "stk_limit",
		MaxDeferDays:      DefaultMaxDeferDays,
	}
}

// TradeCostBreakdown 单笔受约束成交的费用明细（金额单位：元；TotalBps 为占成交名义额基点）。
type TradeCostBreakdown struct {
	Commission  float64 `json:"commission"`
	StampTax    float64 `json:"stamp_tax"`
	TransferFee float64 `json:"transfer_fee"`
	ImpactCost  float64 `json:"impact_cost"`
	BorrowFee   float64 `json:"borrow_fee"`
	TotalBps    float64 `json:"total_bps"`
}

// ExecutionResult 单笔委托在受约束模型下的成交结果。
type ExecutionResult struct {
	Status         string             `json:"status"` // filled | partial | unfilled | blocked
	FillRatio      float64            `json:"fill_ratio"`
	FilledNotional float64            `json:"filled_notional"`
	DeferredQty    float64            `json:"deferred_qty"`
	Cost           TradeCostBreakdown `json:"cost"`
	Reason         string             `json:"reason,omitempty"`
}

// ConstrainedOrder 受约束模拟的单笔委托输入。
type ConstrainedOrder struct {
	Code             string
	EntryDate        string
	Notional         float64
	GrossExcess      float64 // 主口径 pick 的 horizon 超额（已扣基础成本）
	HoldingDays      int
	BorrowRateAnnual float64 // BorrowEnabled 且外部提供时的年化费率
}

// ConstrainedSample 单个 pick 的受约束模拟样本。
type ConstrainedSample struct {
	EventDate         string  `json:"event_date,omitempty"`
	Industry          string  `json:"industry,omitempty"`
	Code              string  `json:"code"`
	EntryDate         string  `json:"entry_date"`
	Horizon           int     `json:"horizon"`
	Status            string  `json:"status"`
	Reason            string  `json:"reason,omitempty"`
	FillRatio         float64 `json:"fill_ratio"`
	GrossExcess       float64 `json:"gross_excess"`
	ConstrainedExcess float64 `json:"constrained_excess"`
	CostBps           float64 `json:"cost_bps"`
}

// ConstrainedReport 受约束二次口径报告（字段名隔离：constrained_avg_excess，绝不叫 AvgExcess）。
type ConstrainedReport struct {
	AdjBasisTag             string              `json:"adj_basis"`
	AdjDataVersion          string              `json:"data_version"`
	AuditRunID              string              `json:"audit_run_id"`
	Horizon                 int                 `json:"horizon"`
	Model                   ExecutionModel      `json:"model"`
	Available               bool                `json:"available"`
	UnavailableReason       string              `json:"unavailable_reason,omitempty"`
	ConstrainedAvgExcess    float64             `json:"constrained_avg_excess"`
	ConstrainedMedianExcess float64             `json:"constrained_median_excess"`
	UnfilledRate            float64             `json:"unfilled_rate"`
	AvgCostBps              float64             `json:"avg_cost_bps"`
	Turnover                float64             `json:"turnover"`
	Capacity                CapacityDiag        `json:"capacity"`
	Samples                 []ConstrainedSample `json:"samples,omitempty"`
}

// normalizeModel 填充零值默认（费率仍取 DefaultCostModel，不另设字面量）。
func normalizeModel(m ExecutionModel) ExecutionModel {
	def := DefaultExecutionModel()
	if m.ParticipationRate <= 0 || math.IsNaN(m.ParticipationRate) {
		m.ParticipationRate = def.ParticipationRate
	}
	if m.ADVWindow <= 0 {
		m.ADVWindow = def.ADVWindow
	}
	if m.ImpactModel == "" {
		m.ImpactModel = def.ImpactModel
	}
	if m.ImpactSigmaWindow <= 0 {
		m.ImpactSigmaWindow = def.ImpactSigmaWindow
	}
	if m.CommissionRate <= 0 {
		m.CommissionRate = def.CommissionRate
	}
	if m.CommissionMinYuan <= 0 {
		m.CommissionMinYuan = def.CommissionMinYuan
	}
	if m.StampTaxRate <= 0 {
		m.StampTaxRate = def.StampTaxRate
	}
	if m.LimitPriceMode == "" {
		m.LimitPriceMode = def.LimitPriceMode
	}
	if m.MaxDeferDays <= 0 {
		m.MaxDeferDays = def.MaxDeferDays
	}
	return m
}

// validateModel 检查模型自身可用性（不触库的数据源可用性由 RunConstrained 检查）。
// English: model-only availability validation (data-source availability checked separately).
func validateModel(m ExecutionModel) (string, bool) {
	switch m.ImpactModel {
	case "none":
		// 明确关闭冲击：无冲击费用是模型选择，不是缺源。
	case "sqrt_sigma":
		if m.ImpactK <= 0 || math.IsNaN(m.ImpactK) {
			return "missing_impact_k", false
		}
	default:
		return "unsupported_impact_model", false
	}
	if m.LimitPriceMode != "stk_limit" {
		return "unsupported_limit_price_mode", false
	}
	if m.ParticipationRate <= 0 || m.ADVWindow <= 0 {
		return "invalid_model_params", false
	}
	return "", true
}

// impactBps 平方根冲击成本：impact_bps = ImpactK * sigma_daily * sqrt(participation) * 1e4。
// sigma_daily 为日收益小数（如 0.02），participation 为委托名义/ADV 的比例。
// English: square-root impact in bps; monotone increasing in both sigma and participation.
func impactBps(model ExecutionModel, sigmaDaily, participation float64) float64 {
	if model.ImpactModel == "none" || model.ImpactK <= 0 {
		return 0
	}
	if sigmaDaily <= 0 || math.IsNaN(sigmaDaily) {
		return 0
	}
	if participation <= 0 {
		return 0
	}
	return model.ImpactK * sigmaDaily * math.Sqrt(participation) * 10000
}

// computeTradeCost 计算单笔往返费用（佣金双边取 max(费率×名义, 最低佣金)、印花税卖出单边、
// 过户费双边、冲击、借券）。冲击与借券只进本结构，不进主 CostModel。
// English: round-trip cost breakdown; impact/borrow live only here.
func computeTradeCost(model ExecutionModel, notional, impactCost, borrowFee, transferFee float64) TradeCostBreakdown {
	var c TradeCostBreakdown
	if notional <= 0 {
		return c
	}
	commEach := model.CommissionRate * notional
	if min := model.CommissionMinYuan; min > 0 && commEach < min {
		commEach = min
	}
	c.Commission = 2 * commEach
	c.StampTax = model.StampTaxRate * notional
	c.TransferFee = transferFee
	c.ImpactCost = impactCost
	c.BorrowFee = borrowFee
	c.TotalBps = (c.Commission + c.StampTax + c.TransferFee + c.ImpactCost + c.BorrowFee) / notional * 10000
	return c
}

// dailySigma 计算入场日前 window 个交易日基于原始 ths_daily 收盘的对数/简单日收益标准差。
// 未复权价在日尺度近似（除权日会有跳空，文档已声明此近似）；有效收益样本 <2 返回 ok=false。
// English: daily return stdev from raw bars over the prior window; <2 samples = unavailable.
func dailySigma(data ExecutionData, cal *executionCalendar, code, day string, window int) (float64, bool, error) {
	dates := cal.priorDates(day, window+1)
	if len(dates) < 3 {
		return 0, false, nil
	}
	closes := make([]float64, 0, len(dates))
	for _, d := range dates {
		b, ok, err := data.BarOn(code, d)
		if err != nil {
			return 0, false, err
		}
		if !ok || b.Close <= 0 {
			continue
		}
		closes = append(closes, b.Close)
	}
	if len(closes) < 3 {
		return 0, false, nil
	}
	rets := make([]float64, 0, len(closes)-1)
	for i := 1; i < len(closes); i++ {
		rets = append(rets, closes[i]/closes[i-1]-1)
	}
	mean := 0.0
	for _, r := range rets {
		mean += r
	}
	mean /= float64(len(rets))
	var ss float64
	for _, r := range rets {
		dd := r - mean
		ss += dd * dd
	}
	v := ss / float64(len(rets)-1)
	return math.Sqrt(v), true, nil
}

// SimulateConstrainedOrder 模拟单笔委托在受约束模型下的成交/费用/递延。
// 规则：
//   - 入场日无 bar / vol<=0 / amount<=0 → suspended（不可成交，递延到后续交易日重试）；
//   - 缺 stk_limit 行 → missing_limit（不猜测涨停，按不可成交处理并记录原因）；
//   - 开盘价 >= 涨停价 → limit_up_blocked（不可买，递延重试）；
//   - 单日可成交比例 = min(1, ParticipationRate*ADV/order_notional)；未成交部分递延至
//     下一交易日重试，最多 MaxDeferDays 个交易日（含入场日）；仍未成交的部分不制造收益；
//   - 费用按已成交名义额计算；借券费 = notional * annual_rate * holding_days / 365。
//
// English: simulate fill/deferral/cost for one constrained order; unfilled never earns return.
func SimulateConstrainedOrder(data ExecutionData, cal *executionCalendar, order ConstrainedOrder, model ExecutionModel) (ExecutionResult, error) {
	model = normalizeModel(model)
	res := ExecutionResult{Status: "unfilled"}
	if order.Notional <= 0 {
		return res, fmt.Errorf("constrained order notional must be > 0")
	}
	if data == nil || cal == nil {
		res.Status = "blocked"
		res.Reason = "nil_data"
		return res, nil
	}
	days := cal.nextDates(order.EntryDate, model.MaxDeferDays)
	if len(days) == 0 {
		// 入场日不在日历里也尝试当日一次
		days = []string{order.EntryDate}
	}
	remaining := order.Notional
	filled := 0.0
	var firstFillDay string
	var lastReason string
	var weightImpact float64
	weightedBps := 0.0
	totalWeight := 0.0
	for attempt, day := range days {
		if remaining <= 1e-9 {
			break
		}
		bar, ok, err := data.BarOn(order.Code, day)
		if err != nil {
			return res, err
		}
		if !ok {
			lastReason = "suspended"
			continue
		}
		if bar.Vol <= 0 {
			lastReason = "zero_volume"
			continue
		}
		if bar.Amount <= 0 {
			lastReason = "zero_amount"
			continue
		}
		lim, lok, err := data.LimitOn(order.Code, day)
		if err != nil {
			return res, err
		}
		if !lok {
			lastReason = "missing_limit"
			continue
		}
		if lim.Up > 0 && bar.Open >= lim.Up*(1-1e-6) {
			lastReason = "limit_up_blocked"
			continue
		}
		adv, _, aok, err := calcADV(data, cal, order.Code, day, model.ADVWindow, CapacityMinADVObs)
		if err != nil {
			return res, err
		}
		if !aok {
			lastReason = "insufficient_adv_samples"
			continue
		}
		dayCap := model.ParticipationRate * adv
		if dayCap <= 0 {
			lastReason = "zero_adv_capacity"
			continue
		}
		take := remaining
		if take > dayCap {
			take = dayCap
		}
		// 入场日当日优先按模型冲击/费用；递延日按该日重算参与率与波动。
		part := take / adv
		if part > model.ParticipationRate {
			part = model.ParticipationRate
		}
		sigma, sok, err := dailySigma(data, cal, order.Code, day, model.ImpactSigmaWindow)
		if err != nil {
			return res, err
		}
		if !sok {
			lastReason = "insufficient_sigma_samples"
			continue
		}
		bps := impactBps(model, sigma, part)
		weightedBps += bps * take
		totalWeight += take
		if firstFillDay == "" {
			firstFillDay = day
		}
		filled += take
		remaining -= take
		if attempt == 0 && lastReason == "" {
			lastReason = ""
		}
	}
	res.FilledNotional = filled
	res.FillRatio = filled / order.Notional
	res.DeferredQty = remaining / order.Notional
	if filled <= 1e-9 {
		res.Status = "blocked"
		if lastReason == "" {
			lastReason = "unfilled_max_defer_days"
		}
		res.Reason = lastReason
		return res, nil
	}
	if remaining > 1e-9 {
		res.Status = "partial"
		if lastReason != "" {
			res.Reason = lastReason
		} else {
			res.Reason = "max_defer_days"
		}
	} else {
		res.Status = "filled"
	}
	avgImpact := 0.0
	if totalWeight > 0 {
		avgImpact = weightedBps / totalWeight
	}
	impactCost := filled * avgImpact / 10000
	transfer := filled * model.TransferFeeRate * 2
	borrowFee := 0.0
	if model.BorrowEnabled && order.BorrowRateAnnual > 0 {
		hold := order.HoldingDays
		if hold < 1 {
			hold = 1
		}
		borrowFee = filled * order.BorrowRateAnnual * float64(hold) / 365
	}
	res.Cost = computeTradeCost(model, filled, impactCost, borrowFee, transfer)
	res.Cost.TotalBps = res.Cost.TotalBps
	_ = weightImpact
	_ = firstFillDay
	return res, nil
}

// RunConstrained 基于已完成的 ChainReport（主口径）生成受约束二次报告。
// 缺源/缺参数时返回 Available=false + UnavailableReason（不报错、不伪造 0 已评估）。
// English: build the independent constrained report from a finished ChainReport.
func RunConstrained(db *store.DB, rep *ChainReport, model ExecutionModel) (*ConstrainedReport, error) {
	model = normalizeModel(model)
	cr := &ConstrainedReport{Model: model}
	if rep != nil {
		cr.AdjBasisTag = rep.AdjBasisTag
		cr.AdjDataVersion = rep.AdjDataVersion
		cr.AuditRunID = rep.AdjAuditRunID
	}
	if reason, ok := validateModel(model); !ok {
		cr.Available = false
		cr.UnavailableReason = reason
		return cr, nil
	}
	if db == nil {
		cr.Available = false
		cr.UnavailableReason = "store_unavailable"
		return cr, nil
	}
	if model.BorrowEnabled {
		ok, reason, err := db.ShortBorrowAvailability()
		if err != nil {
			return nil, err
		}
		if !ok {
			cr.Available = false
			cr.UnavailableReason = "borrow_" + reason
			return cr, nil
		}
	}
	horizon := 0
	if rep != nil {
		if _, ok := rep.AvgExcess[5]; ok {
			horizon = 5
		} else if len(rep.Horizons) > 0 {
			horizon = rep.Horizons[0]
		}
	}
	cr.Horizon = horizon
	if rep == nil || len(rep.Events) == 0 {
		cr.Available = false
		cr.UnavailableReason = "no_events"
		return cr, nil
	}
	data := NewStoreExecutionData(db)
	cal, err := loadExecutionCalendar(data)
	if err != nil {
		return nil, err
	}
	var samples []ConstrainedSample
	var picks []CapacityPick
	var excesses []float64
	var sumUnfilled, sumCostBps float64
	notionalTotal := 0.0
	for _, ev := range rep.Events {
		for _, p := range ev.Picks {
			ge, ok := p.Excess[horizon]
			if !ok {
				continue
			}
			order := ConstrainedOrder{
				Code: p.Code, EntryDate: p.EntryDate,
				Notional: DefaultCapacityNotional / 5.0, GrossExcess: ge, HoldingDays: horizon,
			}
			if model.BorrowEnabled {
				rate, borrowable, bok, berr := db.BorrowOn(p.Code, p.EntryDate)
				if berr != nil {
					return nil, berr
				}
				if !bok {
					cr.Available = false
					cr.UnavailableReason = "borrow_unavailable:" + p.Code
					return cr, nil
				}
				order.BorrowRateAnnual = rate
				_ = borrowable
			}
			res, err := SimulateConstrainedOrder(data, cal, order, model)
			if err != nil {
				return nil, err
			}
			ce := res.FillRatio*ge - res.Cost.TotalBps/10000
			samples = append(samples, ConstrainedSample{
				EventDate: ev.Date, Industry: ev.Industry, Code: p.Code, EntryDate: p.EntryDate,
				Horizon: horizon, Status: res.Status, Reason: res.Reason,
				FillRatio: res.FillRatio, GrossExcess: ge, ConstrainedExcess: ce, CostBps: res.Cost.TotalBps,
			})
			excesses = append(excesses, ce)
			picks = append(picks, CapacityPick{Code: p.Code, EntryDate: p.EntryDate})
			sumUnfilled += res.DeferredQty
			sumCostBps += res.Cost.TotalBps
			notionalTotal += res.FilledNotional
		}
	}
	if len(samples) == 0 {
		cr.Available = false
		cr.UnavailableReason = "no_picks"
		return cr, nil
	}
	cr.Samples = samples
	sort.Float64s(excesses)
	sum := 0.0
	for _, v := range excesses {
		sum += v
	}
	cr.ConstrainedAvgExcess = sum / float64(len(excesses))
	if n := len(excesses); n%2 == 1 {
		cr.ConstrainedMedianExcess = excesses[n/2]
	} else {
		cr.ConstrainedMedianExcess = (excesses[n/2-1] + excesses[n/2]) / 2
	}
	cr.UnfilledRate = sumUnfilled / float64(len(samples))
	cr.AvgCostBps = sumCostBps / float64(len(samples))
	if notionalTotal > 0 {
		cr.Turnover = 2 * notionalTotal / float64(len(samples))
	}
	capDiag, err := ComputeCapacity(data, picks, CapacityOptions{})
	if err != nil {
		return nil, err
	}
	cr.Capacity = capDiag
	cr.Available = true
	return cr, nil
}
