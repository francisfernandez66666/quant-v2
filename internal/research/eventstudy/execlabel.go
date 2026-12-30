// execlabel.go §TQ-EXEC-LABEL（2026-12-30）：可执行窗口标签与隔夜/日内收益拆分。
//
// 旧 eventstudy.Label 的 close→close 前瞻标签保持逐字节不变（§401–§406 事件研究契约）；
// 本文件新增纯函数标签：入场为 T+1 预注册买入窗口 VWAP，A 股 T+1 下最早下一有效交易日退出，
// 停牌/跌停顺延，不按不可成交价结算；信号日收盘到入场 VWAP 的差距单独记为未持仓机会差，
// 不计入策略持仓收益。全部不读钟、不写库（离线报告只读消费）。
// English: executable-window labels (T+1 entry VWAP, T+1 sale restriction, delayed exits,
// overnight/intraday log-excess decomposition); legacy Label untouched.
package eventstudy

import (
	"math"
	"strings"
)

// ExecBar 可执行窗口单日行情切片；StockVWAP/BenchVWAP<=0 表示缺失（调用方标 Approx）。
type ExecBar struct {
	Day         string  `json:"day"`
	Open        float64 `json:"open"`
	Close       float64 `json:"close"`
	StockVWAP   float64 `json:"stock_vwap"`
	BenchVWAP   float64 `json:"bench_vwap"`
	Buyable     bool    `json:"buyable"`
	Sellable    bool    `json:"sellable"`
	LimitLocked bool    `json:"limit_locked"`
}

// ExecWindow 持仓窗口的一段（intraday 或 overnight），用于可加的对数超额拆分。
type ExecWindow struct {
	Day        string  `json:"day"`
	Kind       string  `json:"kind"` // intraday | overnight
	StockEntry float64 `json:"stock_entry"`
	StockExit  float64 `json:"stock_exit"`
	BenchEntry float64 `json:"bench_entry"`
	BenchExit  float64 `json:"bench_exit"`
}

// ExecLabel 可执行窗口标签结果（新旧字段并存时由报告单独成段，不覆盖旧 Label）。
type ExecLabel struct {
	Code                string  `json:"code"`
	SignalDay           string  `json:"signal_day,omitempty"`
	EntryDay            string  `json:"entry_day"`
	ExitDay             string  `json:"exit_day"`
	EntryVWAP           float64 `json:"entry_vwap"`
	ExitVWAP            float64 `json:"exit_vwap"`
	SignalToEntryGapPct float64 `json:"signal_to_entry_gap_pct"`
	ExecExcessPct       float64 `json:"exec_excess_pct"`
	OvernightLogExcess  float64 `json:"overnight_log_excess"`
	IntradayLogExcess   float64 `json:"intraday_log_excess"`
	TotalLogExcess      float64 `json:"total_log_excess"`
	Executable          bool    `json:"executable"`
	Approx              bool    `json:"approx"`
	Reason              string  `json:"reason,omitempty"`
	ExitDelayed         bool    `json:"exit_delayed,omitempty"`
}

// OvernightPct 隔夜跳空简单收益率（前收→次开）；任一价格<=0 返回 (0,false)。
func OvernightPct(prevClose, nextOpen float64) (float64, bool) {
	if prevClose <= 0 || nextOpen <= 0 {
		return 0, false
	}
	return (nextOpen - prevClose) / prevClose, true
}

// SplitOvernightIntraday 把持仓窗口拆成隔夜/日内对数超额之和。
// 任一段价格<=0 或窗口类型非法返回 ok=false（不伪造 0）。totalLog 恒等于两者之和。
func SplitOvernightIntraday(heldWindows []ExecWindow) (overnightLog, intradayLog, totalLog float64, ok bool) {
	if len(heldWindows) == 0 {
		return 0, 0, 0, false
	}
	for _, w := range heldWindows {
		if w.StockEntry <= 0 || w.StockExit <= 0 || w.BenchEntry <= 0 || w.BenchExit <= 0 {
			return 0, 0, 0, false
		}
		ex := math.Log(w.StockExit/w.StockEntry) - math.Log(w.BenchExit/w.BenchEntry)
		switch strings.TrimSpace(w.Kind) {
		case "overnight":
			overnightLog += ex
		case "intraday":
			intradayLog += ex
		default:
			return 0, 0, 0, false
		}
	}
	totalLog = overnightLog + intradayLog
	return overnightLog, intradayLog, totalLog, true
}

// BuildExecLabel 由信号日收盘与 T+1 起的日窗口序列构造可执行标签：
//   - 入场在 T+1 预注册买入窗口 VWAP；一字涨停/不可买返回 Executable=false, Reason=limit_locked_entry；
//   - VWAP 缺失时用 (Open+Close)/2 近似并置 Approx=true（不得混入 exact-only 汇总）；
//   - 目标退出日 entry+max(1,holdDays) 起第一个 Sellable 且非跌停停牌窗口，卖不出顺延并置 ExitDelayed；
//   - 持仓对数超额 = 各段（stock/bench 同窗口）对数超额之和，ExecExcessPct=expm1(total)*100。
func BuildExecLabel(code string, signalClose float64, future []ExecBar, holdDays int) ExecLabel {
	lb := ExecLabel{Code: code}
	if len(future) == 0 {
		lb.Reason = "no_future_bars"
		return lb
	}
	entry := future[0]
	lb.SignalDay = entry.Day
	if signalClose > 0 {
		// 信号日收盘仅用于计算未持仓机会差；绝不作为入场价。
	}
	if entry.LimitLocked || !entry.Buyable {
		lb.Reason = "limit_locked_entry"
		if !entry.LimitLocked {
			lb.Reason = "entry_not_buyable"
		}
		lb.Approx = true
		return lb
	}
	approx := false
	entryVWAP := entry.StockVWAP
	if entryVWAP <= 0 {
		if entry.Open > 0 && entry.Close > 0 {
			entryVWAP = (entry.Open + entry.Close) / 2
			approx = true
		} else {
			lb.Reason = "entry_vwap_missing"
			lb.Approx = true
			return lb
		}
	}
	lb.EntryDay = entry.Day
	lb.EntryVWAP = entryVWAP
	if signalClose > 0 {
		lb.SignalToEntryGapPct = (entryVWAP - signalClose) / signalClose * 100.0
	}
	hold := holdDays
	if hold < 1 {
		hold = 1
	}
	exitIdx := -1
	target := hold
	if target < 1 {
		target = 1
	}
	for j := target; j < len(future); j++ {
		b := future[j]
		if b.Sellable && !b.LimitLocked {
			if b.StockVWAP > 0 {
				exitIdx = j
				break
			}
			if b.Open > 0 && b.Close > 0 {
				exitIdx = j
				approx = true
				break
			}
		}
	}
	if exitIdx < 0 {
		lb.Reason = "no_sellable_exit"
		lb.Approx = true
		return lb
	}
	if exitIdx > target {
		lb.ExitDelayed = true
	}
	exitBar := future[exitIdx]
	exitVWAP := exitBar.StockVWAP
	if exitVWAP <= 0 {
		exitVWAP = (exitBar.Open + exitBar.Close) / 2
	}
	lb.ExitDay = exitBar.Day
	lb.ExitVWAP = exitVWAP
	benchOf := func(b ExecBar) float64 {
		if b.BenchVWAP > 0 {
			return b.BenchVWAP
		}
		// 基准缺失：标记近似，并以 0 超额基准（1,1）处理，不伪造基准收益。
		approx = true
		return 1
	}
	var windows []ExecWindow
	if exitIdx == 0 {
		be, bx := benchOf(entry), benchOf(exitBar)
		windows = append(windows, ExecWindow{Day: entry.Day, Kind: "intraday", StockEntry: entryVWAP, StockExit: exitVWAP, BenchEntry: be, BenchExit: bx})
	} else {
		// 入场日 VWAP→收盘 的日内段。
		if entry.Close > 0 {
			be := benchOf(entry)
			windows = append(windows, ExecWindow{Day: entry.Day, Kind: "intraday", StockEntry: entryVWAP, StockExit: entry.Close, BenchEntry: be, BenchExit: be})
		} else {
			approx = true
		}
		prevClose := entry.Close
		prevBench := benchOf(entry)
		for j := 1; j <= exitIdx; j++ {
			b := future[j]
			benchJ := benchOf(b)
			// 隔夜段：前收→当日开盘（用前一日对应的基准收盘/当日基准开盘近似）。
			if prevClose > 0 && b.Open > 0 {
				if _, ok := OvernightPct(prevClose, b.Open); ok {
					bEx := benchJ
					// 基准无开收盘字段时，以日基准 VWAP 代表该日基准水平。
					windows = append(windows, ExecWindow{Day: b.Day, Kind: "overnight", StockEntry: prevClose, StockExit: b.Open, BenchEntry: prevBench, BenchExit: bEx})
				}
			} else {
				approx = true
			}
			if j == exitIdx {
				if b.Open > 0 && exitVWAP > 0 {
					windows = append(windows, ExecWindow{Day: b.Day, Kind: "intraday", StockEntry: b.Open, StockExit: exitVWAP, BenchEntry: benchJ, BenchExit: benchJ})
				} else {
					approx = true
				}
			} else if b.Open > 0 && b.Close > 0 {
				windows = append(windows, ExecWindow{Day: b.Day, Kind: "intraday", StockEntry: b.Open, StockExit: b.Close, BenchEntry: benchJ, BenchExit: benchJ})
			} else {
				approx = true
			}
			if b.Close > 0 {
				prevClose = b.Close
			}
			prevBench = benchJ
		}
	}
	on, intra, total, ok := SplitOvernightIntraday(windows)
	if !ok {
		lb.Reason = "window_prices_missing"
		lb.Approx = true
		return lb
	}
	lb.OvernightLogExcess = on
	lb.IntradayLogExcess = intra
	lb.TotalLogExcess = total
	lb.ExecExcessPct = math.Expm1(total) * 100.0
	lb.Executable = true
	lb.Approx = approx
	return lb
}
