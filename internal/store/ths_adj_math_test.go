package store

import (
	"errors"
	"math"
	"testing"
)

func almostEq(a, b, eps float64) bool { return math.Abs(a-b) <= eps }

func TestAdjEventMultiplier(t *testing.T) {
	// 现金分红：P=10, D=0.5 → ref=9.5, m=10/9.5
	m, err := AdjEventMultiplier(10, ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", Dividend: 0.5})
	if err != nil || !almostEq(m, 10.0/9.5, 1e-12) {
		t.Fatalf("cash dividend m=%v err=%v", m, err)
	}
	// 送转：P=10, B=0.5 → ref=10/1.5, m=1.5
	m, err = AdjEventMultiplier(10, ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", BonusRatio: 0.5})
	if err != nil || !almostEq(m, 1.5, 1e-12) {
		t.Fatalf("bonus m=%v err=%v", m, err)
	}
	// 配股：P=10, R=0.3, A=5 → ref=(10+1.5)/1.3, m=10/ref
	wantAllot := 10.0 / ((10.0 + 5.0*0.3) / 1.3)
	m, err = AdjEventMultiplier(10, ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", AllotRatio: 0.3, AllotPrice: 5})
	if err != nil || !almostEq(m, wantAllot, 1e-12) {
		t.Fatalf("allot m=%v want=%v err=%v", m, wantAllot, err)
	}
	// 混合：P=10, D=.5, B=.2, R=.1, A=4 → ref=(10-.5+.4)/1.3
	wantMix := 10.0 / ((10.0 - 0.5 + 4.0*0.1) / 1.3)
	mixEv := ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", Dividend: 0.5, BonusRatio: 0.2, AllotRatio: 0.1, AllotPrice: 4}
	m, err = AdjEventMultiplier(10, mixEv)
	if err != nil || !almostEq(m, wantMix, 1e-12) {
		t.Fatalf("mixed m=%v want=%v err=%v", m, wantMix, err)
	}
	// 同日合并公式 vs 分别两次相乘必须不同（现金+送转+配股耦合项），且合并结果等于 Group 后单次计算。
	evs := []ThsAdjEvent{
		{TsCode: "600000.SH", ExDate: "20250102", Dividend: 0.5},
		{TsCode: "600000.SH", ExDate: "20250102", BonusRatio: 0.5, AllotRatio: 0.2, AllotPrice: 4},
	}
	merged, err := GroupThsAdjEvents(evs)
	if err != nil || len(merged) != 1 {
		t.Fatalf("GroupThsAdjEvents=%v err=%v", merged, err)
	}
	mMerged, err := AdjEventMultiplier(10, merged[0])
	if err != nil {
		t.Fatalf("merged multiplier: %v", err)
	}
	m1, _ := AdjEventMultiplier(10, evs[0])
	m2, _ := AdjEventMultiplier(10, evs[1])
	if math.Abs(mMerged-m1*m2) < 1e-9 {
		t.Fatalf("同日多事件应使用合并公式，merged=%v product=%v", mMerged, m1*m2)
	}
	wantMerged := 10.0 / ((10.0 - 0.5 + 4.0*0.2) / (1 + 0.5 + 0.2))
	if !almostEq(mMerged, wantMerged, 1e-12) {
		t.Fatalf("merged=%v want=%v", mMerged, wantMerged)
	}
	// 严格错误路径
	if _, err := AdjEventMultiplier(0, mixEv); err == nil {
		t.Fatal("prevClose<=0 应报错")
	} else if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "prev_close_missing" || be.Code != "600000.SH" || be.ExDate != "20250102" {
		t.Fatalf("prevClose error=%v", err)
	}
	if _, err := AdjEventMultiplier(10, ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", Dividend: 10}); err == nil {
		t.Fatal("ref<=0 应报错")
	} else if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "nonpositive_ref" {
		t.Fatalf("ref error=%v", err)
	}
	if _, err := AdjEventMultiplier(10, ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250102", AllotRatio: 1, AllotPrice: 100}); err == nil {
		t.Fatal("m<1 应报错")
	} else if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "multiplier_below_one" {
		t.Fatalf("m<1 error=%v", err)
	}
}

// TestBuildThsAdjSeriesCashDividend 现金分红事件日因子应连续且除权日相对前日下修。
func TestBuildThsAdjSeriesCashDividend(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106"}
	closes := map[string]float64{"20250102": 10, "20250103": 9.7, "20250106": 9.8}
	pts, changes, err := BuildThsAdjSeries(dates, closes, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", Dividend: 0.5}})
	if err != nil {
		t.Fatalf("BuildThsAdjSeries: %v", err)
	}
	if len(pts) != 3 || len(changes) != 1 {
		t.Fatalf("pts=%d changes=%d", len(pts), len(changes))
	}
	wantM := 10.0 / 9.5
	if pts[0].Factor != 1 || !almostEq(pts[1].Factor, wantM, 1e-12) || !almostEq(pts[2].Factor, wantM, 1e-12) {
		t.Fatalf("factors=%v %v %v want m=%v", pts[0].Factor, pts[1].Factor, pts[2].Factor, wantM)
	}
	if changes[0].Date != "20250103" || changes[0].ExDate != "20250103" || !almostEq(changes[0].Mult, wantM, 1e-12) {
		t.Fatalf("change=%+v", changes[0])
	}
}

func TestBuildThsAdjSeriesBonusAndAllot(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106"}
	closes := map[string]float64{"20250102": 10, "20250103": 6.8, "20250106": 7.1}
	ev := ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20250103", BonusRatio: 0.5}
	pts, _, err := BuildThsAdjSeries(dates, closes, []ThsAdjEvent{ev})
	if err != nil {
		t.Fatalf("bonus build: %v", err)
	}
	// hfqRet = (close_t*f_t)/(close_prev*f_prev)-1，等于 close_t / ref - 1
	ref := closes["20250102"] / (1 + 0.5)
	hfqRet := (closes["20250103"]*pts[1].Factor)/(closes["20250102"]*pts[0].Factor) - 1
	if !almostEq(hfqRet, closes["20250103"]/ref-1, 1e-12) {
		t.Fatalf("bonus hfqRet=%v want=%v", hfqRet, closes["20250103"]/ref-1)
	}
	// 配股
	dates2 := []string{"20250102", "20250103"}
	closes2 := map[string]float64{"20250102": 10, "20250103": 8.2}
	allot := ThsAdjEvent{TsCode: "000002.SZ", ExDate: "20250103", AllotRatio: 0.2, AllotPrice: 4}
	pts2, _, err := BuildThsAdjSeries(dates2, closes2, []ThsAdjEvent{allot})
	if err != nil {
		t.Fatalf("allot build: %v", err)
	}
	ref2 := (10 + 4*0.2) / 1.2
	hfqRet2 := (8.2*pts2[1].Factor)/10 - 1
	if !almostEq(hfqRet2, 8.2/ref2-1, 1e-12) {
		t.Fatalf("allot hfqRet=%v want=%v", hfqRet2, 8.2/ref2-1)
	}
}

func TestBuildThsAdjSeriesIgnoresEventsAtOrBeforeFirstDate(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106"}
	closes := map[string]float64{"20250102": 10, "20250103": 10.2, "20250106": 10.4}
	events := []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250102", Dividend: 0.5}}
	pts, changes, err := BuildThsAdjSeries(dates, closes, events)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("ex_date<=dates[0] 不应产生变化: %+v", changes)
	}
	for i, p := range pts {
		if p.Factor != 1 {
			t.Fatalf("factor[%d]=%v 应为 1", i, p.Factor)
		}
	}
	// 锚定无关性：所有因子同乘常数不改变相邻收益
	scaled := make([]float64, len(pts))
	base := make([]float64, len(pts))
	for i := range pts {
		base[i] = pts[i].Factor
		scaled[i] = pts[i].Factor * 7.25
	}
	for i := 1; i < len(pts); i++ {
		r1 := (closes[dates[i]]*base[i])/(closes[dates[i-1]]*base[i-1]) - 1
		r2 := (closes[dates[i]]*scaled[i])/(closes[dates[i-1]]*scaled[i-1]) - 1
		if !almostEq(r1, r2, 1e-12) {
			t.Fatalf("锚定缩放改变了收益: %v vs %v", r1, r2)
		}
	}
}

// TestBuildThsAdjSeriesNoEventStock 无事件股票因子应恒为 1 且无变更日。
func TestBuildThsAdjSeriesNoEventStock(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106", "20250107"}
	closes := map[string]float64{}
	for _, d := range dates {
		closes[d] = 8
	}
	pts, changes, err := BuildThsAdjSeries(dates, closes, nil)
	if err != nil || len(changes) != 0 {
		t.Fatalf("no event build: pts=%v changes=%v err=%v", pts, changes, err)
	}
	if len(pts) != len(dates) {
		t.Fatalf("points=%d dates=%d", len(pts), len(dates))
	}
	for i, p := range pts {
		if p.Date != dates[i] || p.Factor != 1 {
			t.Fatalf("pt[%d]=%+v", i, p)
		}
	}
}

func TestBuildThsAdjSeriesErrors(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106"}
	closes := map[string]float64{"20250102": 10, "20250106": 10}
	// 缺前收（20250102 存在，映射到 20250103 需要 prev=20250102，OK；构造 ex_date=20250106 且缺 20250103 前收? prev=20250103 缺失）
	ev := ThsAdjEvent{TsCode: "600000.SH", ExDate: "20250106", Dividend: 0.5}
	_, _, err := BuildThsAdjSeries(dates, closes, []ThsAdjEvent{ev})
	if err == nil {
		t.Fatal("缺前收应报错")
	} else if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "prev_close_missing" || be.Code != "600000.SH" || be.ExDate != "20250106" {
		t.Fatalf("prev_close error=%v", err)
	}
	// ref<=0
	_, _, err = BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 10}, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", Dividend: 10}})
	if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "nonpositive_ref" {
		t.Fatalf("ref error=%v", err)
	}
	// m<1
	_, _, err = BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 10}, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", AllotRatio: 1, AllotPrice: 100}})
	if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "multiplier_below_one" {
		t.Fatalf("m<1 error=%v", err)
	}
	// 非法日期
	_, _, err = BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 10}, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "2025-01-03", Dividend: 0.5}})
	if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "bad_event_date" {
		t.Fatalf("date error=%v", err)
	}
	// 负值（分红）
	_, _, err = BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 10}, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", Dividend: -1}})
	if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "bad_event_value" {
		t.Fatalf("neg error=%v", err)
	}
	// 覆盖首日之前的缩股（负 bonus_ratio）合法：入事件合并、不参与逐日因子。
	preReverse := []ThsAdjEvent{{TsCode: "000887.SZ", ExDate: "20070330", BonusRatio: -0.67335}}
	if _, gerr := GroupThsAdjEvents(preReverse); gerr != nil {
		t.Fatalf("pre-coverage reverse split must group without error: %v", gerr)
	}
	pts, _, err := BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 10}, preReverse)
	if err != nil || len(pts) != len(dates) {
		t.Fatalf("pre-coverage reverse split ignored: pts=%+v err=%v", pts, err)
	}
	for _, pt := range pts {
		if !almostEq(pt.Factor, 1, 1e-12) {
			t.Fatalf("pre-coverage reverse split must not change factors: pts=%+v", pts)
		}
	}
	// 覆盖期内缩股（负 bonus_ratio）仍 fail-closed 报 bad_event_value。
	_, _, err = BuildThsAdjSeries(dates, map[string]float64{"20250102": 10, "20250103": 20}, []ThsAdjEvent{{TsCode: "000887.SZ", ExDate: "20250103", BonusRatio: -0.5}})
	if be, ok := err.(*ThsAdjBuildError); !ok || be.Reason != "bad_event_value" {
		t.Fatalf("in-coverage reverse split error=%v", err)
	}
}

func TestBuildThsAdjSeriesSameDayEventsMerged(t *testing.T) {
	dates := []string{"20250102", "20250103"}
	closes := map[string]float64{"20250102": 10, "20250103": 9}
	evs := []ThsAdjEvent{
		{TsCode: "600000.SH", ExDate: "20250103", Dividend: 0.5},
		{TsCode: "600000.SH", ExDate: "20250103", BonusRatio: 0.5},
	}
	pts, changes, err := BuildThsAdjSeries(dates, closes, evs)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("同日两条事件只应产生一个变化日: %+v", changes)
	}
	want := 10.0 / ((10.0 - 0.5) / 1.5)
	if !almostEq(pts[1].Factor, want, 1e-12) {
		t.Fatalf("factor=%v want=%v", pts[1].Factor, want)
	}
	if changes[0].EventCount != 1 {
		t.Fatalf("Group 合并后同一 ex_date 仅一条事件，EventCount=%d", changes[0].EventCount)
	}
}

func TestBuildThsAdjSeriesSuspension(t *testing.T) {
	// 除权日 20250103 停牌不在 dates；复牌首日 20250106 生效，prevClose 取停牌前 20250102。
	dates := []string{"20250102", "20250106", "20250107"}
	closes := map[string]float64{"20250102": 10, "20250106": 6.8, "20250107": 7.0}
	pts, changes, err := BuildThsAdjSeries(dates, closes, []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", BonusRatio: 0.5}})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(changes) != 1 || changes[0].Date != "20250106" || changes[0].ExDate != "20250103" {
		t.Fatalf("停牌除权应在复牌首日生效: %+v", changes)
	}
	if !almostEq(pts[1].Factor, 1.5, 1e-12) {
		t.Fatalf("factor=%v", pts[1].Factor)
	}
}

func TestCheckThsAdjSeries(t *testing.T) {
	dates := []string{"20250102", "20250103", "20250106"}
	closes := map[string]float64{"20250102": 10, "20250103": 9.7, "20250106": 9.8}
	events := []ThsAdjEvent{{TsCode: "600000.SH", ExDate: "20250103", Dividend: 0.5}}
	pts, _, err := BuildThsAdjSeries(dates, closes, events)
	if err != nil {
		t.Fatal(err)
	}
	factors := make([]float64, len(pts))
	for i := range pts {
		factors[i] = pts[i].Factor
	}
	if issues := CheckThsAdjSeries("600000.SH", dates, closes, factors, events); len(issues) != 0 {
		t.Fatalf("合法序列应无 issue: %+v", issues)
	}
	hasReason := func(issues []ThsAdjIssue, reason string) bool {
		for _, is := range issues {
			if is.Reason == reason {
				return true
			}
		}
		return false
	}
	// 删一天（点数不一致）
	if got := CheckThsAdjSeries("600000.SH", dates, closes, factors[:2], events); !hasReason(got, "missing_factor") {
		t.Fatalf("删一天应报 missing_factor: %+v", got)
	}
	// 非事件日改因子
	mod := append([]float64(nil), factors...)
	mod[2] = factors[2] * 1.1
	if got := CheckThsAdjSeries("600000.SH", dates, closes, mod, events); !hasReason(got, "unexpected_change") {
		t.Fatalf("非事件日改因子应报 unexpected_change: %+v", got)
	}
	// 事件日乘数不符（改了但不对）
	mod2 := append([]float64(nil), factors...)
	mod2[1] = 1.2
	mod2[2] = 1.2
	if got := CheckThsAdjSeries("600000.SH", dates, closes, mod2, events); !hasReason(got, "multiplier_mismatch") {
		t.Fatalf("乘数不符应报 multiplier_mismatch: %+v", got)
	}
	// 因子下降
	desc := []float64{1.0, 1.5, 1.2}
	if got := CheckThsAdjSeries("600000.SH", dates, closes, desc, events); !hasReason(got, "factor_decrease") {
		t.Fatalf("因子下降应报 factor_decrease: %+v", got)
	}
	// 检查 errors 包引用（保证 err 类型可直接断言）
	var be *ThsAdjBuildError
	if errors.As(err, &be) && be != nil {
		t.Fatal("unexpected build error")
	}
}

// TestBuildThsAdjSeriesSkipsNoopEvent 全零无操作事件不得产生 changeSet 或
// missing_event_change；事件仍由 GroupThsAdjEvents/事件哈希保留（不丢弃事件行）。
func TestBuildThsAdjSeriesSkipsNoopEvent(t *testing.T) {
	dates := []string{"20260105", "20260106"}
	closes := map[string]float64{"20260105": 10, "20260106": 10}
	noop := ThsAdjEvent{TsCode: "000001.SZ", ExDate: "20260106"}
	// 合并后事件仍保留在事件集合里（可观测性）
	merged, err := GroupThsAdjEvents([]ThsAdjEvent{noop})
	if err != nil || len(merged) != 1 || !thsAdjEventNoop(merged[0]) {
		t.Fatalf("noop event must stay in merged events: %+v err=%v", merged, err)
	}
	pts, changes, err := BuildThsAdjSeries(dates, closes, []ThsAdjEvent{noop})
	if err != nil {
		t.Fatalf("build noop: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("noop event must not create change date: %+v", changes)
	}
	factors := make([]float64, len(pts))
	for i := range pts {
		factors[i] = pts[i].Factor
		if !almostEq(factors[i], 1, 1e-12) {
			t.Fatalf("noop event must keep factor=1: %+v", pts)
		}
	}
	if issues := CheckThsAdjSeries("000001.SZ", dates, closes, factors, []ThsAdjEvent{noop}); len(issues) != 0 {
		t.Fatalf("noop event must not report missing_event_change: %+v", issues)
	}
	// 事件哈希仍包含该事件（与空事件集合哈希不同）。
	hNoop, err := thsAdjEventsHash([]ThsAdjEvent{noop})
	if err != nil {
		t.Fatalf("hash noop: %v", err)
	}
	hEmpty, err := thsAdjEventsHash(nil)
	if err != nil {
		t.Fatalf("hash empty: %v", err)
	}
	if hNoop == hEmpty {
		t.Fatalf("noop event must be hashed for observability: %s", hNoop)
	}
}
