// execlabel_test.go §TQ-EXEC-LABEL（2026-12-30）：可执行标签 T+1 入场/退出、隔夜日内拆分、一字板排除、旧 Label 不变。
package eventstudy

import (
	"math"
	"reflect"
	"testing"
	"time"
)

// TestExecLabelNeverUsesSignalDayClose 信号日收盘 10、T+1 StockVWAP=12、T+2 可卖 VWAP=11：
// EntryVWAP=12；SignalToEntryGapPct=20%；ExecExcessPct 只算 12→11（不加收盘 10→12 的 20% gap）。
func TestExecLabelNeverUsesSignalDayClose(t *testing.T) {
	future := []ExecBar{
		{Day: "2026-12-02", Open: 11, Close: 11.5, StockVWAP: 12, BenchVWAP: 10, Buyable: true, Sellable: false},
		{Day: "2026-12-03", Open: 11.2, Close: 11.0, StockVWAP: 11, BenchVWAP: 10, Buyable: true, Sellable: true},
	}
	lb := BuildExecLabel("600000.SH", 10, future, 1)
	if !lb.Executable {
		t.Fatalf("应可执行: %+v", lb)
	}
	if lb.EntryVWAP != 12 || lb.ExitVWAP != 11 || lb.EntryDay != "2026-12-02" || lb.ExitDay != "2026-12-03" {
		t.Fatalf("入场/退出价不对: %+v", lb)
	}
	if math.Abs(lb.SignalToEntryGapPct-20) > 1e-9 {
		t.Fatalf("SignalToEntryGapPct=%v 期望 20", lb.SignalToEntryGapPct)
	}
	// 基准同价 10→10（基准收益 0）：持仓超额应约为 11/12-1 = -8.333%，不是从信号日 10 起的收益。
	want := (11.0/12.0 - 1) * 100
	if math.Abs(lb.ExecExcessPct-want) > 1e-6 {
		t.Fatalf("ExecExcessPct=%v 期望 %v（不得含信号日收盘 gap）", lb.ExecExcessPct, want)
	}
	if lb.SignalDay == "2026-12-01" {
		t.Fatalf("SignalDay 由调用方补充，构建器不应把信号日当入场日: %+v", lb)
	}
}

// TestExecLabelTPlusOneEarliestExit T+1 买入当天 Sellable=false，最早 T+2 退出。
func TestExecLabelTPlusOneEarliestExit(t *testing.T) {
	future := []ExecBar{
		{Day: "2026-12-02", Open: 10, Close: 10.5, StockVWAP: 10, BenchVWAP: 10, Buyable: true, Sellable: true, LimitLocked: false},
		{Day: "2026-12-03", Open: 10.6, Close: 10.8, StockVWAP: 10.7, BenchVWAP: 10, Buyable: true, Sellable: true},
	}
	// 即便 holdDays=0，T+1 买入最早也只能 T+2 卖。
	lb := BuildExecLabel("600000.SH", 9.5, future, 0)
	if !lb.Executable || lb.ExitDay != "2026-12-03" {
		t.Fatalf("T+1 最早退出日应为 T+2: %+v", lb)
	}
}

// TestOvernightIntradaySumEqualsTotal 多组 heldWindows：隔夜+日内对数超额相加等于总对数超额（<1e-9）。
func TestOvernightIntradaySumEqualsTotal(t *testing.T) {
	ws := []ExecWindow{
		{Day: "d1", Kind: "intraday", StockEntry: 10, StockExit: 10.5, BenchEntry: 100, BenchExit: 100.2},
		{Day: "d2", Kind: "overnight", StockEntry: 10.5, StockExit: 10.8, BenchEntry: 100.2, BenchExit: 100.1},
		{Day: "d2", Kind: "intraday", StockEntry: 10.8, StockExit: 11.0, BenchEntry: 100.1, BenchExit: 100.4},
	}
	on, intra, total, ok := SplitOvernightIntraday(ws)
	if !ok {
		t.Fatal("合法窗口应 ok")
	}
	if math.Abs((on+intra)-total) > 1e-9 {
		t.Fatalf("overnight(%v)+intraday(%v) != total(%v)", on, intra, total)
	}
	want := 0.0
	for _, w := range ws {
		want += math.Log(w.StockExit/w.StockEntry) - math.Log(w.BenchExit/w.BenchEntry)
	}
	if math.Abs(total-want) > 1e-9 {
		t.Fatalf("total=%v want=%v", total, want)
	}
	// 缺基准/非正价格 → ok=false，不伪造 0。
	if _, _, _, ok := SplitOvernightIntraday([]ExecWindow{{Day: "d", Kind: "intraday", StockEntry: 1, StockExit: 1, BenchEntry: 0, BenchExit: 1}}); ok {
		t.Fatal("基准缺失应 ok=false")
	}
	if _, _, _, ok := SplitOvernightIntraday([]ExecWindow{{Day: "d", Kind: "bad", StockEntry: 1, StockExit: 1, BenchEntry: 1, BenchExit: 1}}); ok {
		t.Fatal("未知窗口类型应 ok=false")
	}
}

// TestExecLabelLimitLockedExcluded 一字涨停不可买 => Executable=false, Reason=limit_locked_entry；
// 持仓后跌停仅顺延退出；SignalToEntryGapPct 用简单收益，隔夜拆分用对数可加。
func TestExecLabelLimitLockedExcluded(t *testing.T) {
	locked := []ExecBar{{Day: "2026-12-02", Open: 11, Close: 11, StockVWAP: 11, BenchVWAP: 10, Buyable: false, Sellable: true, LimitLocked: true}}
	lb := BuildExecLabel("600000.SH", 10, locked, 1)
	if lb.Executable || lb.Reason != "limit_locked_entry" {
		t.Fatalf("一字板应排除: %+v", lb)
	}
	// 持仓后 T+2 跌停，T+3 开板卖出 => 顺延且 ExitDelayed。
	delayed := []ExecBar{
		{Day: "2026-12-02", Open: 10, Close: 10.5, StockVWAP: 10, BenchVWAP: 10, Buyable: true, Sellable: false},
		{Day: "2026-12-03", Open: 9.45, Close: 9.45, StockVWAP: 9.45, BenchVWAP: 10, Buyable: true, Sellable: false, LimitLocked: true},
		{Day: "2026-12-04", Open: 9.6, Close: 9.7, StockVWAP: 9.65, BenchVWAP: 10, Buyable: true, Sellable: true},
	}
	lb2 := BuildExecLabel("600000.SH", 9.9, delayed, 1)
	if !lb2.Executable || lb2.ExitDay != "2026-12-04" || !lb2.ExitDelayed {
		t.Fatalf("跌停应顺延到 T+3: %+v", lb2)
	}
	// 隔夜跳空简单收益辅助函数。
	if p, ok := OvernightPct(10, 10.5); !ok || math.Abs(p-0.05) > 1e-9 {
		t.Fatalf("OvernightPct=%v ok=%v", p, ok)
	}
	// 无任何可卖窗口 => Executable=false。
	noExit := []ExecBar{{Day: "2026-12-02", Open: 10, Close: 10.5, StockVWAP: 10, BenchVWAP: 10, Buyable: true, Sellable: false}}
	if l := BuildExecLabel("600000.SH", 9.9, noExit, 1); l.Executable || l.Reason != "no_sellable_exit" {
		t.Fatalf("无可卖窗口应不可执行: %+v", l)
	}
}

// TestExecLabelLegacyLabelUnchanged 旧 ForwardExcess/Label 输出逐字节保持改前口径。
// 夹具：事件日 = bars[0]（Close=10），5 日后 Close=15.5 → Fwd5=0.55；
// 5 日区间 High 最高 16 / Low 最低 9 → MFE=0.6 / MAE=-0.1；板块 5 日 Close=11 → Fwd5Excess=0.55-0.1=0.45。
func TestExecLabelLegacyLabelUnchanged(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ev := Event{Strategy: "n_shape", Code: "600000.SH", Day: day, Score: 88}
	var stock []Bar
	closes := []float64{10, 10.5, 11, 12, 13, 15.5}
	highs := []float64{10.1, 10.8, 11.2, 15, 16, 15.6}
	lows := []float64{10, 10.2, 9, 11.5, 12.5, 15}
	for i := range closes {
		stock = append(stock, Bar{Day: day.AddDate(0, 0, i), Open: closes[i], High: highs[i], Low: lows[i], Close: closes[i]})
	}
	var sector []Bar
	for i := 0; i < 6; i++ {
		c := 10.0
		if i == 5 {
			c = 11.0
		}
		sector = append(sector, Bar{Day: day.AddDate(0, 0, i), Close: c})
	}
	lb := ForwardExcess(ev, stock, sector)
	if lb.Fwd1 != 0.05 || lb.Fwd3 != 0.2 || lb.Fwd5 != 0.55 || lb.Fwd10 != 0 {
		t.Fatalf("旧 Fwd 标签漂移: %+v", lb)
	}
	if math.Abs(lb.Fwd5Excess-0.45) > 1e-12 {
		t.Fatalf("旧 Fwd5Excess=%v 期望 0.45", lb.Fwd5Excess)
	}
	if math.Abs(lb.MFE-0.6) > 1e-12 || math.Abs(lb.MAE+0.1) > 1e-12 {
		t.Fatalf("旧 MFE/MAE 漂移: %+v", lb)
	}
	// 结构不带任何新字段（新标签在独立 ExecLabel 类型，不改旧 Label 的 JSON 契约）。
	wantKeys := []string{"Event", "Fwd1", "Fwd3", "Fwd5", "Fwd10", "Fwd5Excess", "MFE", "MAE"}
	typ := reflect.TypeOf(Label{})
	if typ.NumField() != len(wantKeys) {
		t.Fatalf("旧 Label 字段数=%d 期望 %d", typ.NumField(), len(wantKeys))
	}
	for i, k := range wantKeys {
		if typ.Field(i).Name != k {
			t.Fatalf("旧 Label 字段[%d]=%s 期望 %s", i, typ.Field(i).Name, k)
		}
	}
}
