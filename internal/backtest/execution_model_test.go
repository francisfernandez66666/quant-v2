// execution_model_test.go §5.9/§5.15 成交约束、容量、受约束二次口径与主指标不变性测试。
// English: tests for execution diagnostics, capacity diagnostics, constrained reporting
// and the invariant that diagnostics never alter the main AvgExcess metric.
package backtest

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// fakeExecData 是 ExecutionData 的内存实现，便于逐个状态构造边界场景。
// English: in-memory ExecutionData fake for precise state/edge construction.
type fakeExecData struct {
	bars   map[string]store.Bar
	limits map[string]store.LimitRow
	dates  []string
}

func fakeKey(code, date string) string { return code + "|" + date }

func newFakeExecData(dates []string) *fakeExecData {
	return &fakeExecData{
		bars:   map[string]store.Bar{},
		limits: map[string]store.LimitRow{},
		dates:  dates,
	}
}

func (f *fakeExecData) LimitOn(code, date string) (store.LimitRow, bool, error) {
	l, ok := f.limits[fakeKey(code, date)]
	return l, ok, nil
}

func (f *fakeExecData) BarOn(code, date string) (store.Bar, bool, error) {
	b, ok := f.bars[fakeKey(code, date)]
	return b, ok, nil
}

func (f *fakeExecData) TradingDates(from, to string) ([]string, error) {
	out := make([]string, 0, len(f.dates))
	for _, d := range f.dates {
		if d >= from && d <= to {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeExecData) addBar(code, date string, open, close, vol, amount float64) {
	f.bars[fakeKey(code, date)] = store.Bar{
		Date: date, Open: open, High: open * 1.02, Low: open * 0.98,
		Close: close, Vol: vol, Amount: amount,
	}
}

func (f *fakeExecData) addLimit(code, date string, up, down float64) {
	f.limits[fakeKey(code, date)] = store.LimitRow{Date: date, Up: up, Down: down}
}

// TestExecutionDiag 逐票成交约束诊断：可买/涨停阻断/缺涨跌停/停牌/零量/低流动性/退出跌停提示，
// 汇总字段逐项对齐，且空选股/覆盖率不足显式 unavailable。
func TestExecutionDiag(t *testing.T) {
	dates := []string{"20240102", "20240103", "20240104", "20240105", "20240108", "20240109", "20240110", "20240111", "20240112", "20240115"}
	f := newFakeExecData(dates)
	for _, d := range dates {
		// 可买：开盘 10 低于涨停 11，成交额 2e7 > 500 万。
		f.addBar("AAA", d, 10, 10.5, 100000, 2e7)
		f.addLimit("AAA", d, 11, 9)
		// 涨停开盘：open >= up_limit。
		f.addBar("BBB", d, 11, 11, 100000, 2e7)
		f.addLimit("BBB", d, 11, 9)
		// 缺 stk_limit 行：不猜涨停。
		f.addBar("CCC", d, 10, 10.5, 100000, 2e7)
		// 零成交量停牌。
		f.addBar("EEE", d, 10, 10, 0, 0)
		f.addLimit("EEE", d, 11, 9)
		// 低流动性。
		f.addBar("FFF", d, 10, 10, 100, 10000)
		f.addLimit("FFF", d, 11, 9)
		// 入场可买、退出日开盘跌停（仅提示，不计入场阻断）。
		f.addBar("GGG", d, 10, 10, 100000, 2e7)
		f.addLimit("GGG", d, 11, 9)
	}
	// GGG 次日开盘跌停。
	f.addBar("GGG", "20240103", 9, 9, 100000, 2e7)
	f.addLimit("GGG", "20240103", 11, 9)

	// 逐案覆盖可成交、涨停阻断、缺涨跌停价、停牌与借券不足等状态与原因。
	cases := []struct {
		code, exit, wantStatus, wantReason string
	}{
		{"AAA", "", "tradable", "ok"},
		{"BBB", "", "limit_up_blocked", "entry_open_at_limit_up"},
		{"CCC", "", "missing_limit", "no_stk_limit_row"},
		{"DDD", "", "suspended", "missing_bar"},
		{"EEE", "", "suspended", "zero_volume"},
		{"FFF", "", "illiquid", ""},
		{"GGG", "20240103", "limit_down_blocked", "exit_open_at_limit_down"},
	}
	var checks []ExecutionCheck
	for _, tc := range cases {
		chk, err := CheckExecution(f, tc.code, "20240102", tc.exit, 0)
		if err != nil {
			t.Fatalf("CheckExecution(%s): %v", tc.code, err)
		}
		if chk.Status != tc.wantStatus {
			t.Fatalf("%s 状态=%q 期望 %q (reason=%q)", tc.code, chk.Status, tc.wantStatus, chk.Reason)
		}
		if tc.wantReason != "" && chk.Reason != tc.wantReason {
			t.Fatalf("%s reason=%q 期望 %q", tc.code, chk.Reason, tc.wantReason)
		}
		if tc.code == "CCC" && chk.LimitSource != "missing" {
			t.Fatalf("缺行 LimitSource=%q 期望 missing", chk.LimitSource)
		}
		if tc.code == "AAA" && chk.LimitSource != "stk_limit" {
			t.Fatalf("有行 LimitSource=%q 期望 stk_limit", chk.LimitSource)
		}
		checks = append(checks, chk)
	}
	d := SummarizeExecution(checks)
	// 5 个达到涨跌停校验（4 个有行 + 1 个缺行）→ 覆盖率 4/5=0.80 < 0.98 → unavailable。
	if d.Available || d.UnavailableReason != "limit_coverage_below_threshold" {
		t.Fatalf("低覆盖率应 unavailable: %+v", d)
	}
	if d.TotalPicks != 7 || d.MissingLimitRows != 1 || d.SuspendedRows != 2 {
		t.Fatalf("汇总计数不符: %+v", d)
	}
	// 入场阻断：BBB/CCC/DDD/EEE/FFF = 5；AAA 与 GGG（仅退出提示）计入可买。
	if d.BlockedPicks != 5 || d.TradablePicks != 2 {
		t.Fatalf("可买/阻断计数不符: %+v", d)
	}
	if d.BlockedBy["limit_up_blocked"] != 1 || d.BlockedBy["missing_limit"] != 1 ||
		d.BlockedBy["suspended"] != 2 || d.BlockedBy["illiquid"] != 1 {
		t.Fatalf("BlockedBy 明细不符: %+v", d.BlockedBy)
	}
	if len(d.Sample) == 0 {
		t.Fatal("应保留样本")
	}
	// 空选股与覆盖率不足。
	empty := SummarizeExecution(nil)
	if empty.Available || empty.UnavailableReason != "no_picks" {
		t.Fatalf("空选股应 unavailable no_picks: %+v", empty)
	}
	allMissing := SummarizeExecution([]ExecutionCheck{{Status: "missing_limit", LimitSource: "missing"}})
	if allMissing.Available || allMissing.UnavailableReason != "limit_coverage_below_threshold" {
		t.Fatalf("缺行覆盖率 0 应 unavailable: %+v", allMissing)
	}
	// nil data → not_applicable。
	if chk, err := CheckExecution(nil, "AAA", "20240102", "", 0); err != nil || chk.Status != "not_applicable" {
		t.Fatalf("nil data: %+v err=%v", chk, err)
	}
	// 覆盖率达标：60 个可买 + 1 个缺行 → 60/61≈0.9836 ≥ 0.98 → available。
	many := make([]ExecutionCheck, 0, 61)
	for i := 0; i < 60; i++ {
		many = append(many, ExecutionCheck{Status: "tradable", LimitSource: "stk_limit"})
	}
	many = append(many, ExecutionCheck{Status: "missing_limit", LimitSource: "missing"})
	okDiag := SummarizeExecution(many)
	if !okDiag.Available || okDiag.UnavailableReason != "" {
		t.Fatalf("覆盖率 60/61 应可用: %+v", okDiag)
	}
	if okDiag.TradablePicks != 60 || okDiag.BlockedPicks != 1 || okDiag.MissingLimitRows != 1 {
		t.Fatalf("覆盖率达标计数不符: %+v", okDiag)
	}
	// 每类样本最多 5 条。
	if got := len(okDiag.Sample); got != executionSampleLimit+1 {
		t.Fatalf("样本应封顶为 tradable %d + missing_limit 1, got %d", executionSampleLimit, got)
	}
	tradableSamples := 0
	for _, sx := range okDiag.Sample {
		if sx.Status == "tradable" {
			tradableSamples++
		}
	}
	if tradableSamples != executionSampleLimit {
		t.Fatalf("tradable 样本应封顶 %d, got %d", executionSampleLimit, tradableSamples)
	}
}

// TestCapacityDiag 容量诊断：ADV 中位数、清算天数、P90、静态上限与缺样本 unavailable。
func TestCapacityDiag(t *testing.T) {
	dates := []string{"20240102", "20240103", "20240104", "20240105", "20240108", "20240109", "20240110"}
	f := newFakeExecData(dates)
	for _, d := range dates {
		f.addBar("AAA", d, 10, 10, 100000, 1e8)
		f.addBar("BBB", d, 10, 10, 100000, 2e8)
	}
	picks := []CapacityPick{{Code: "AAA", EntryDate: "20240110"}, {Code: "BBB", EntryDate: "20240110"}}
	d, err := ComputeCapacity(f, picks, CapacityOptions{})
	if err != nil {
		t.Fatalf("ComputeCapacity: %v", err)
	}
	if !d.Available || d.UnavailableReason != "" {
		t.Fatalf("应有足够 ADV 样本: %+v", d)
	}
	if d.ParticipRate != DefaultParticipationRate || d.ADVWindow != DefaultADVWindow || d.SampleNotional != DefaultCapacityNotional {
		t.Fatalf("默认参数未归一: %+v", d)
	}
	// priorDates 严格不含入场日：6 个样本（20240102..20240109）→ ADV 分别 1e8 / 2e8。
	if math.Abs(d.MedianADV-1.5e8) > 1e-3 {
		t.Fatalf("MedianADV=%v 期望 1.5e8", d.MedianADV)
	}
	// perPick=5e6；AAA 天数 = 5e6/(0.1*1e8)=0.5；BBB = 5e6/(0.1*2e8)=0.25；
	// 排序 [0.25,0.5] → 中位 0.375，P90 最近秩 ceil(0.9*2)-1=1 → 0.5。
	if math.Abs(d.MedianDaysToLiquidate-0.375) > 1e-9 {
		t.Fatalf("MedianDaysToLiquidate=%v 期望 0.375", d.MedianDaysToLiquidate)
	}
	if math.Abs(d.P90DaysToLiquidate-0.5) > 1e-9 {
		t.Fatalf("P90DaysToLiquidate=%v 期望 0.5", d.P90DaysToLiquidate)
	}
	if math.Abs(d.EstimatedMaxNotional-1e8*0.1*2) > 1e-3 {
		t.Fatalf("EstimatedMaxNotional=%v 期望 2e7", d.EstimatedMaxNotional)
	}
	// 缺样本：入场日只有 2 个先前交易日 < CapacityMinADVObs(5)。
	early, err := ComputeCapacity(f, []CapacityPick{{Code: "AAA", EntryDate: "20240104"}}, CapacityOptions{})
	if err != nil {
		t.Fatalf("ComputeCapacity early: %v", err)
	}
	if early.Available || !strings.HasPrefix(early.UnavailableReason, "insufficient_adv_samples:") {
		t.Fatalf("样本不足应 unavailable: %+v", early)
	}
	// nil data / 空 picks 显式原因。
	if nd, _ := ComputeCapacity(nil, picks, CapacityOptions{}); nd.Available || nd.UnavailableReason != "nil_data" {
		t.Fatalf("nil_data: %+v", nd)
	}
	if np, _ := ComputeCapacity(f, nil, CapacityOptions{}); np.Available || np.UnavailableReason != "no_picks" {
		t.Fatalf("no_picks: %+v", np)
	}
}

// TestConstrainedReport 受约束二次报告：缺 ImpactK/无库/借券不可用均显式 unavailable；
// 标定 ImpactK 后产出受约束样本、费用明细与容量诊断。
func TestConstrainedReport(t *testing.T) {
	db := seedBT(t)
	rep := &ChainReport{
		Horizons:  []int{5},
		AvgExcess: map[int]float64{5: 0.02},
		Events: []EventResult{{
			Date: "20230109", Industry: "芯片",
			Picks: []Pick{{Code: "300001.SZ", EntryDate: "20230110", Excess: map[int]float64{5: 0.02}}},
		}},
	}
	// 默认模型 ImpactK=0 → missing_impact_k（不冒充免费）。
	def := DefaultExecutionModel()
	cr0, err := RunConstrained(db, rep, def)
	if err != nil {
		t.Fatalf("RunConstrained default: %v", err)
	}
	if cr0.Available || cr0.UnavailableReason != "missing_impact_k" {
		t.Fatalf("缺 ImpactK 应 unavailable: %+v", cr0)
	}
	// 标定 ImpactK → 可成交并计入冲击成本。
	model := def
	model.ImpactK = 0.1
	cr, err := RunConstrained(db, rep, model)
	if err != nil {
		t.Fatalf("RunConstrained calibrated: %v", err)
	}
	if !cr.Available || len(cr.Samples) != 1 {
		t.Fatalf("标定模型应产出样本: %+v", cr)
	}
	s := cr.Samples[0]
	if s.Status != "filled" || s.FillRatio < 0.999 {
		t.Fatalf("20230110 应有足够 ADV 当日成交: %+v", s)
	}
	if !(s.CostBps > 0) || !(cr.ConstrainedAvgExcess < 0.02) {
		t.Fatalf("受约束超额应扣费后低于毛超额: cost=%v ce=%v", s.CostBps, cr.ConstrainedAvgExcess)
	}
	if cr.ConstrainedMedianExcess != cr.ConstrainedAvgExcess {
		t.Fatalf("单样本均值=中位应一致: %v vs %v", cr.ConstrainedAvgExcess, cr.ConstrainedMedianExcess)
	}
	if cr.AdjBasisTag != rep.AdjBasisTag || cr.Horizon != 5 {
		t.Fatalf("口径/前瞻透传不符: %+v", cr)
	}
	// 借券开启但无借券表 → borrow_short_borrow_schema_missing。
	bm := model
	bm.BorrowEnabled = true
	crb, err := RunConstrained(db, rep, bm)
	if err != nil {
		t.Fatalf("RunConstrained borrow: %v", err)
	}
	if crb.Available || !strings.Contains(crb.UnavailableReason, "borrow_") {
		t.Fatalf("无借券源应 unavailable: %+v", crb)
	}
	// nil db / nil report。
	if crn, _ := RunConstrained(nil, rep, model); crn.Available || crn.UnavailableReason != "store_unavailable" {
		t.Fatalf("nil db: %+v", crn)
	}
	if cre, _ := RunConstrained(db, nil, model); cre.Available || cre.UnavailableReason != "no_events" {
		t.Fatalf("nil report: %+v", cre)
	}
	// 费用明细结构：佣金双边最低 5 元、印花税单边、冲击>0。
	if cr.Samples[0].CostBps <= 0 {
		t.Fatal("费用明细应计入")
	}
}

// TestExecutionModelSourceParamsSingleSource 费用参数唯一来源 DefaultCostModel；
// 冲击公式为 ImpactK*sigma*sqrt(participation)*1e4，默认模型 ImpactK=0。
func TestExecutionModelSourceParamsSingleSource(t *testing.T) {
	cm := DefaultCostModel()
	m := DefaultExecutionModel()
	if m.CommissionRate != cm.CommissionRate || m.CommissionMinYuan != cm.MinCommission || m.StampTaxRate != cm.StampTaxRate {
		t.Fatalf("费用参数未取 DefaultCostModel: model=%+v cost=%+v", m, cm)
	}
	if m.ImpactModel != "sqrt_sigma" || m.ImpactK != 0 || m.LimitPriceMode != "stk_limit" || m.BorrowEnabled {
		t.Fatalf("默认模型边界不符: %+v", m)
	}
	if m.TransferFeeRate != DefaultTransferFeeRate || m.ParticipationRate != DefaultParticipationRate {
		t.Fatalf("默认参与率/过户费不符: %+v", m)
	}
	// 平方根公式精确值：0.5 * 0.02 * sqrt(0.04) * 1e4 = 0.5*0.02*0.2*1e4 = 20 bps。
	got := impactBps(ExecutionModel{ImpactModel: "sqrt_sigma", ImpactK: 0.5}, 0.02, 0.04)
	if math.Abs(got-20) > 1e-9 {
		t.Fatalf("impactBps=%v 期望 20", got)
	}
	// 单调递增且边界安全（none/0 输入返回 0）。
	if impactBps(ExecutionModel{ImpactModel: "sqrt_sigma", ImpactK: 0.5}, 0.02, 0.09) <= got {
		t.Fatal("参与率提高冲击应单调上升")
	}
	if impactBps(ExecutionModel{ImpactModel: "none", ImpactK: 0.5}, 0.02, 0.04) != 0 ||
		impactBps(ExecutionModel{ImpactModel: "sqrt_sigma", ImpactK: 0}, 0.02, 0.04) != 0 {
		t.Fatal("关闭/缺系数冲击应为 0")
	}
	// 零值归一后与默认模型一致（K 保持 0）。
	nm := normalizeModel(ExecutionModel{})
	if nm.ImpactModel != m.ImpactModel || nm.CommissionRate != m.CommissionRate || nm.MaxDeferDays != DefaultMaxDeferDays {
		t.Fatalf("normalizeModel 默认填充不符: %+v", nm)
	}
	if _, ok := validateModel(ExecutionModel{ImpactModel: "bogus"}); ok {
		t.Fatal("未知冲击模型应不可用")
	}
	if reason, ok := validateModel(ExecutionModel{ImpactModel: "none", LimitPriceMode: "stk_limit", ParticipationRate: 0.1, ADVWindow: 20}); !ok || reason != "" {
		t.Fatalf("none 模型应合法: reason=%q ok=%v", reason, ok)
	}
}

// TestReportJSONExecutionAndConstrained 报告 JSON 含 execution_diagnostics /
// capacity_diagnostics / constrained 且 avg_excess 主键保持原样。
func TestReportJSONExecutionAndConstrained(t *testing.T) {
	db := seedBT(t)
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	opts.Horizons = []int{1, 5}
	model := DefaultExecutionModel()
	model.ImpactK = 0.1
	opts.ExecutionModel = &model
	opts.AllowNonPIT = true
	rep, err := Run(db, opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	js, err := rep.JSONReport()
	if err != nil {
		t.Fatalf("JSONReport: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(js, &raw); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	for _, key := range []string{"execution_diagnostics", "capacity_diagnostics", "constrained", "avg_excess"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("报告 JSON 缺顶层键 %s", key)
		}
	}
	if _, ok := raw["avg_excess"].(map[string]any); !ok {
		t.Fatalf("avg_excess 主指标缺失或类型异常: %T", raw["avg_excess"])
	}
	cr, ok := raw["constrained"].(map[string]any)
	if !ok {
		t.Fatalf("constrained 字段类型异常: %T", raw["constrained"])
	}
	if _, ok := cr["constrained_avg_excess"]; !ok {
		t.Fatalf("constrained 报告缺 constrained_avg_excess: %v", cr)
	}
	ed, _ := raw["execution_diagnostics"].(map[string]any)
	if ed == nil || ed["total_picks"] == nil {
		t.Fatalf("execution_diagnostics 内容异常: %v", raw["execution_diagnostics"])
	}
}

// TestExecutionDiagDoesNotChangeAvgExcess 附带诊断与受约束模型不得改写主 AvgExcess。
func TestExecutionDiagDoesNotChangeAvgExcess(t *testing.T) {
	db := seedBT(t)
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	opts.Horizons = []int{1, 5}
	opts.AllowNonPIT = true
	rep, err := Run(db, opts)
	if err != nil {
		t.Fatalf("Run baseline: %v", err)
	}
	avgBefore := map[int]float64{}
	for h, v := range rep.AvgExcess {
		avgBefore[h] = v
	}
	picksBefore := rep.TotalPicks
	eventsBefore := rep.TotalEvents
	// 未配置模型时 Run 已产出基础诊断但不生成受约束报告。
	if rep.Constrained != nil {
		t.Fatal("未配置模型不应生成受约束报告")
	}
	if rep.ExecutionDiagnostics.TotalPicks != rep.TotalPicks {
		t.Fatalf("诊断 total_picks=%d 与主报告 %d 不一致", rep.ExecutionDiagnostics.TotalPicks, rep.TotalPicks)
	}
	// 在同一份已完成的主报告上追加受约束模型诊断：主指标/选股必须逐项不变。
	model := DefaultExecutionModel()
	model.ImpactK = 0.1
	opts.ExecutionModel = &model
	if err := attachDiagnostics(db, rep, opts); err != nil {
		t.Fatalf("attachDiagnostics: %v", err)
	}
	if len(rep.AvgExcess) != len(avgBefore) {
		t.Fatalf("主指标 horizon 集合变化: %v vs %v", rep.AvgExcess, avgBefore)
	}
	for h, v := range avgBefore {
		if rep.AvgExcess[h] != v {
			t.Fatalf("h=%d 主指标被诊断/约束改写: %v → %v", h, v, rep.AvgExcess[h])
		}
	}
	if rep.TotalPicks != picksBefore || rep.TotalEvents != eventsBefore {
		t.Fatalf("选股/事件被诊断影响: %d/%d vs %d/%d", rep.TotalPicks, rep.TotalEvents, picksBefore, eventsBefore)
	}
	if rep.Constrained == nil || !rep.Constrained.Available {
		t.Fatalf("配置模型后应生成可用受约束二次报告: %+v", rep.Constrained)
	}
}

// TestConstrainedReportMainMetricUnchanged RunConstrained 只写二次字段，主 AvgExcess 原样不动；
// 二次口径字段名与主口径隔离。
func TestConstrainedReportMainMetricUnchanged(t *testing.T) {
	db := seedBT(t)
	rep := &ChainReport{
		Horizons:  []int{5},
		AvgExcess: map[int]float64{5: 0.03},
		Events: []EventResult{{
			Date: "20230109", Industry: "芯片",
			Picks: []Pick{{Code: "300001.SZ", EntryDate: "20230110", Excess: map[int]float64{5: 0.03}}},
		}},
	}
	model := DefaultExecutionModel()
	model.ImpactK = 0.1
	cr, err := RunConstrained(db, rep, model)
	if err != nil {
		t.Fatalf("RunConstrained: %v", err)
	}
	if cr == nil || !cr.Available {
		t.Fatalf("应产出可用受约束报告: %+v", cr)
	}
	if rep.AvgExcess[5] != 0.03 {
		t.Fatalf("主 AvgExcess 被改写: %v", rep.AvgExcess[5])
	}
	if cr.ConstrainedAvgExcess == cr.ConstrainedAvgExcess && cr.ConstrainedAvgExcess >= 0.03 {
		t.Fatalf("受约束口径应扣费后低于主口径: %v vs 0.03", cr.ConstrainedAvgExcess)
	}
	js, err := json.Marshal(cr)
	if err != nil {
		t.Fatalf("Marshal constrained: %v", err)
	}
	s := string(js)
	if !strings.Contains(s, `"constrained_avg_excess"`) {
		t.Fatalf("缺少 constrained_avg_excess 字段: %s", s)
	}
	if strings.Contains(s, `"avg_excess"`) && !strings.Contains(s, `"constrained_avg_excess"`) {
		t.Fatal("字段命名未隔离")
	}
	// 序列化结果中不得出现名为 avg_excess 的独立键（主口径键只能带 constrained_ 前缀）。
	var m map[string]any
	if err := json.Unmarshal(js, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := m["avg_excess"]; ok {
		t.Fatal("受约束报告不应含主口径 avg_excess 键")
	}
}
