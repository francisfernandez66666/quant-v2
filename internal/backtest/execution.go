// execution.go — B4 成交约束只读诊断（§5.9）。
//
// 只做已有数据能够证明的检查：stk_limit 涨跌停、ths_daily 原始行情（停牌/零量）、
// 最低成交额。缺源一律显式 missing/unavailable，绝不猜测涨停或以 0 冒充数据。
// 本文件只产出诊断结果，不参与选股和主收益计算。
// English: read-only execution-constraint diagnostics (§5.9) — never guesses limits,
// never feeds back into selection or the main return metrics.
package backtest

import (
	"fmt"
	"math"

	"quant-trading-v2/internal/store"
)

const (
	// ExecutionLimitCoverageMin 入场日 stk_limit 覆盖率下限（低于此值诊断标不可用）。
	ExecutionLimitCoverageMin = 0.98
	// ExecutionMinAmountYuan 入场日最低成交额默认阈值（元），可被 CheckExecution 入参覆盖。
	ExecutionMinAmountYuan = 5000000.0
	// executionSampleLimit 每类状态最多保留的样本条数。
	executionSampleLimit = 5
)

// ExecutionData 是可注入的只读数据接口（测试用 fake，生产用 store 适配器）。
// English: injectable read-only data source for execution diagnostics.
type ExecutionData interface {
	LimitOn(code, date string) (store.LimitRow, bool, error)
	BarOn(code, date string) (store.Bar, bool, error)
	TradingDates(from, to string) ([]string, error)
}

// ExecutionCheck 单只入选股票的成交约束检查结果。
type ExecutionCheck struct {
	EntryDate   string  `json:"entry_date"`
	ExitDate    string  `json:"exit_date,omitempty"`
	TsCode      string  `json:"ts_code"`
	Status      string  `json:"status"` // tradable | limit_up_blocked | limit_down_blocked | suspended | zero_volume | illiquid | missing_limit | missing_bar | not_applicable
	EntryOpen   float64 `json:"entry_open,omitempty"`
	PrevClose   float64 `json:"prev_close,omitempty"`
	UpLimit     float64 `json:"up_limit,omitempty"`
	DownLimit   float64 `json:"down_limit,omitempty"`
	EntryVol    float64 `json:"entry_vol,omitempty"`
	EntryAmount float64 `json:"entry_amount,omitempty"`
	LimitSource string  `json:"limit_source,omitempty"` // stk_limit | pre_close_rule | missing
	Reason      string  `json:"reason,omitempty"`
}

// ExecutionDiag 全部入选股票的成交约束诊断汇总。
type ExecutionDiag struct {
	TotalPicks        int              `json:"total_picks"`
	TradablePicks     int              `json:"tradable_picks"`
	BlockedPicks      int              `json:"blocked_picks"`
	BlockedBy         map[string]int   `json:"blocked_by"`
	MissingLimitRows  int              `json:"missing_limit_rows"`
	SuspendedRows     int              `json:"suspended_rows"`
	Sample            []ExecutionCheck `json:"samples,omitempty"`
	Available         bool             `json:"available"`
	UnavailableReason string           `json:"unavailable_reason,omitempty"`
}

// storeExecutionData 把 *store.DB 适配为 ExecutionData。
type storeExecutionData struct {
	db *store.DB
}

// NewStoreExecutionData 返回基于 store 只读查询的 ExecutionData 适配器。
func NewStoreExecutionData(db *store.DB) ExecutionData {
	return storeExecutionData{db: db}
}

// LimitOn 返回指定股票在日期的涨跌停价行（委托 store 查询）。
// English: LimitOn returns the limit row for a stock on a date via the store.
func (s storeExecutionData) LimitOn(code, date string) (store.LimitRow, bool, error) {
	if s.db == nil {
		return store.LimitRow{}, false, fmt.Errorf("execution data: nil db")
	}
	return s.db.LimitOnDate(code, date)
}

// BarOn 返回指定股票在日期的原始行情 bar（委托 store 查询）。
// English: BarOn returns the raw bar for a stock on a date via the store.
func (s storeExecutionData) BarOn(code, date string) (store.Bar, bool, error) {
	if s.db == nil {
		return store.Bar{}, false, fmt.Errorf("execution data: nil db")
	}
	return s.db.RawBarOnDate(code, date)
}

// TradingDates 返回区间内的交易日列表（委托 store 查询）。
// English: TradingDates returns the trading dates in [from,to] via the store.
func (s storeExecutionData) TradingDates(from, to string) ([]string, error) {
	if s.db == nil {
		return nil, fmt.Errorf("execution data: nil db")
	}
	return s.db.TradingDates(from, to)
}

// CheckExecution 检查一只股票在入场日是否可买、退出口径是否存在跌停提示。
//
// 判定顺序（入场主检查只判可买性）：
//  1. 无 bar → suspended（reason=missing_bar）；vol<=0 → suspended（reason=zero_volume）；
//     amount<=0 → zero_volume（reason=zero_amount）；
//  2. 缺 stk_limit 行 → missing_limit（绝不猜测涨停，LimitSource=missing）；
//  3. open >= up_limit（容差 1e-6）→ limit_up_blocked（不可买）；
//  4. amount < minAmount（minAmount<=0 用默认 500 万；传负数可关闭流动性阈值）→ illiquid；
//  5. 退出日若有 bar 且 open <= down_limit → 仅诊断提示 limit_down_blocked（不计入入场阻断）；
//  6. 否则 tradable。
//
// English: distinct entry-buyability and advisory exit-down-limit checks; missing sources are explicit.
func CheckExecution(data ExecutionData, code, entryDate, exitDate string, minAmount float64) (ExecutionCheck, error) {
	chk := ExecutionCheck{EntryDate: entryDate, ExitDate: exitDate, TsCode: code}
	if data == nil {
		chk.Status = "not_applicable"
		chk.Reason = "nil_data"
		return chk, nil
	}
	if minAmount == 0 {
		minAmount = ExecutionMinAmountYuan
	}
	bar, ok, err := data.BarOn(code, entryDate)
	if err != nil {
		return chk, err
	}
	if !ok {
		chk.Status = "suspended"
		chk.Reason = "missing_bar"
		return chk, nil
	}
	chk.EntryOpen = bar.Open
	chk.EntryVol = bar.Vol
	chk.EntryAmount = bar.Amount
	if bar.Vol <= 0 {
		chk.Status = "suspended"
		chk.Reason = "zero_volume"
		return chk, nil
	}
	if bar.Amount <= 0 {
		chk.Status = "zero_volume"
		chk.Reason = "zero_amount"
		return chk, nil
	}
	lim, lok, err := data.LimitOn(code, entryDate)
	if err != nil {
		return chk, err
	}
	if !lok {
		chk.Status = "missing_limit"
		chk.LimitSource = "missing"
		chk.Reason = "no_stk_limit_row"
		return chk, nil
	}
	chk.LimitSource = "stk_limit"
	chk.UpLimit = lim.Up
	chk.DownLimit = lim.Down
	if lim.Up > 0 && bar.Open >= lim.Up*(1-1e-6) {
		chk.Status = "limit_up_blocked"
		chk.Reason = "entry_open_at_limit_up"
		return chk, nil
	}
	if minAmount > 0 && bar.Amount < minAmount {
		chk.Status = "illiquid"
		chk.Reason = fmt.Sprintf("entry_amount_below_min:%.0f<%.0f", bar.Amount, minAmount)
		return chk, nil
	}
	// 退出日跌停只作提示，不作为入场阻断原因（plan §5.9）。
	if exitDate != "" && exitDate != entryDate {
		xbar, xok, xerr := data.BarOn(code, exitDate)
		if xerr != nil {
			return chk, xerr
		}
		if xok {
			xlim, xlok, xlerr := data.LimitOn(code, exitDate)
			if xlerr != nil {
				return chk, xlerr
			}
			if xlok && xlim.Down > 0 && xbar.Open <= xlim.Down*(1+1e-6) {
				chk.Status = "limit_down_blocked"
				chk.Reason = "exit_open_at_limit_down"
				return chk, nil
			}
		}
	}
	chk.Status = "tradable"
	chk.Reason = "ok"
	return chk, nil
}

// entryBlockedStatus 返回该状态是否属于入场不可买（跌停退出提示不算入场阻断）。
func entryBlockedStatus(status string) bool {
	switch status {
	case "limit_up_blocked", "suspended", "zero_volume", "illiquid", "missing_limit", "missing_bar":
		return true
	}
	return false
}

// SummarizeExecution 汇总逐票检查为事件/报告级诊断，样本按状态每类至多 5 条。
func SummarizeExecution(checks []ExecutionCheck) ExecutionDiag {
	d := ExecutionDiag{
		BlockedBy: map[string]int{},
		Sample:    []ExecutionCheck{},
	}
	if len(checks) == 0 {
		d.Available = false
		d.UnavailableReason = "no_picks"
		return d
	}
	d.TotalPicks = len(checks)
	seen := map[string]int{}
	evaluatedLimit := 0
	for _, c := range checks {
		if c.LimitSource == "stk_limit" || c.LimitSource == "missing" {
			evaluatedLimit++
		}
		if c.Status == "missing_limit" {
			d.MissingLimitRows++
		}
		if c.Status == "suspended" {
			d.SuspendedRows++
		}
		if entryBlockedStatus(c.Status) {
			d.BlockedPicks++
			if c.Status != "" {
				d.BlockedBy[c.Status]++
			}
		} else {
			d.TradablePicks++
		}
		key := c.Status
		if seen[key] < executionSampleLimit {
			d.Sample = append(d.Sample, c)
			seen[key]++
		}
	}
	if evaluatedLimit == 0 {
		d.Available = false
		d.UnavailableReason = "no_limit_evaluated"
		return d
	}
	coverage := float64(evaluatedLimit-d.MissingLimitRows) / float64(evaluatedLimit)
	if coverage+math.SmallestNonzeroFloat64 < ExecutionLimitCoverageMin {
		d.Available = false
		d.UnavailableReason = "limit_coverage_below_threshold"
		return d
	}
	d.Available = true
	return d
}
