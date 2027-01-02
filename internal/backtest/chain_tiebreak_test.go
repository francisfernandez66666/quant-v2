// 并列分确定性修复回归测试（§459）。
// English: determinism fixes for tied candidate scores and cache fingerprint salt.
package backtest

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"testing"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// tiebreakSeries 构造确定性的测试行情序列（日期 + 线性抬升收盘价）。
func tiebreakSeries(dates []string, base float64) *factor.StockSeries {
	s := &factor.StockSeries{}
	for i, d := range dates {
		s.Dates = append(s.Dates, d)
		px := base + float64(i)*0.01
		s.Open = append(s.Open, px)
		s.CloseHfq = append(s.CloseHfq, px)
		s.High = append(s.High, px)
		s.Low = append(s.Low, px)
		s.CloseRaw = append(s.CloseRaw, px)
		s.Vol = append(s.Vol, 10000)
		s.Amount = append(s.Amount, px*1000000)
		s.IsST = append(s.IsST, 0)
	}
	return s
}

func tiebreakPanels(codes []string, eventDate string) (map[string]*stockData, []store.Bar, map[string]int) {
	dates := []string{"20240102", "20240103", "20240104", "20240105", "20240108", "20240109", "20240110", "20240111", "20240112"}
	panels := make(map[string]*stockData, len(codes))
	evIdx := 5
	for i, code := range codes {
		s := tiebreakSeries(dates, 10.0+float64(i)*0.1)
		fvals := make([]float64, len(dates))
		for j := range dates {
			// 全历史恒定 => 分位 0，所有股票同分。
			fvals[j] = 1.0
		}
		panels[code] = &stockData{
			Series:     s,
			DateIdx:    map[string]int{eventDate: evIdx},
			FactorVals: map[string][]float64{"EP_ttm": fvals},
		}
	}
	var bench []store.Bar
	benchIdx := map[string]int{}
	for i, d := range dates {
		bench = append(bench, store.Bar{Date: d, Open: 4000 + float64(i), Close: 4010 + float64(i)})
		benchIdx[d] = i
	}
	return panels, bench, benchIdx
}

// TestEvalEventTieBreakDeterministic 同分候选连续 32 次调用必须输出完全一致且按 code 升序。
func TestEvalEventTieBreakDeterministic(t *testing.T) {
	codes := []string{"300009.SZ", "000002.SZ", "600001.SH", "300001.SZ", "000001.SZ", "600003.SH", "300003.SH", "000009.SZ"}
	panels, bench, benchIdx := tiebreakPanels(codes, "20240109")
	rule := SignalRule{Factors: []string{"EP_ttm"}, TopK: 5, MinStocks: 3, MinCover: 0.5}
	ev := SectorEvent{Date: "20240109", Industry: "芯片", LimitUpCount: 3, Constituents: len(codes)}
	var first string
	for i := 0; i < 32; i++ {
		er := evalEvent(panels, bench, benchIdx, ev, rule, []int{1}, DefaultCostModel())
		if len(er.Picks) != 5 {
			t.Fatalf("Picks=%d 期望 5", len(er.Picks))
		}
		for j := 1; j < len(er.Picks); j++ {
			if er.Picks[j-1].Code >= er.Picks[j].Code {
				t.Fatalf("同分必须按 code 升序: %v", er.Picks)
			}
		}
		if er.Picks[0].Code != "000001.SZ" || er.Picks[4].Code != "300003.SH" {
			t.Fatalf("同分选股顺序不合预期: %v", er.Picks)
		}
		js, _ := json.Marshal(er)
		if i == 0 {
			first = string(js)
		} else if string(js) != first {
			t.Fatalf("第 %d 次输出与首次不一致:\n%s\n%s", i, first, string(js))
		}
	}
	// 严格弱序：候选集合按比较器排序后去掉重复仍应得到单一线性顺序。
	type pair struct {
		score float64
		code  string
	}
	var ps []pair
	for _, c := range codes {
		ps = append(ps, pair{0, c})
	}
	less := func(i, j int) bool {
		if ps[i].score != ps[j].score {
			return ps[i].score > ps[j].score
		}
		return ps[i].code < ps[j].code
	}
	sort.Slice(ps, less)
	for i := 1; i < len(ps); i++ {
		if less(i, i-1) && less(i-1, i) {
			t.Fatal("比较器违反反对称")
		}
		if ps[i-1].code > ps[i].code {
			t.Fatal("比较器未按 code 升序")
		}
	}
}

// TestEvalEventScoreDominatesTieBreak 不同分仍按 score 降序，tie-break 只作用于相等分。
func TestEvalEventScoreDominatesTieBreak(t *testing.T) {
	dates := []string{"20240102", "20240103", "20240104", "20240105", "20240108", "20240109", "20240110", "20240111", "20240112"}
	panels := map[string]*stockData{}
	for _, code := range []string{"000001.SZ", "999999.SH"} {
		s := tiebreakSeries(dates, 10.0)
		fvals := make([]float64, len(dates))
		for j := range dates {
			fvals[j] = 1.0
		}
		if code == "999999.SH" {
			// 历史 6 个值中 2 个严格小于 current => 分位 2/5 = 0.4。
			for j := 0; j < 6; j++ {
				fvals[j] = 0.0
			}
			fvals[0], fvals[1] = 2.0, 3.0
			fvals[5] = 1.0
		}
		panels[code] = &stockData{
			Series:     s,
			DateIdx:    map[string]int{"20240109": 5},
			FactorVals: map[string][]float64{"EP_ttm": fvals},
		}
	}
	var bench []store.Bar
	benchIdx := map[string]int{}
	for i, d := range dates {
		bench = append(bench, store.Bar{Date: d, Open: 4000 + float64(i), Close: 4010 + float64(i)})
		benchIdx[d] = i
	}
	rule := SignalRule{Factors: []string{"EP_ttm"}, TopK: 1, MinStocks: 1, MinCover: 0.5}
	er := evalEvent(panels, bench, benchIdx, SectorEvent{Date: "20240109", Industry: "芯片"}, rule, []int{1}, DefaultCostModel())
	if len(er.Picks) != 1 || er.Picks[0].Code != "999999.SH" {
		t.Fatalf("高分必须优先于 code 更小的零分股: %+v", er.Picks)
	}
}

// unsaltedFingerprint 复算不含 bt_tiebreak_v=1 版本盐的旧指纹，用于验证缓存失效。
func unsaltedFingerprint(r SignalRule) string {
	factors := append([]string(nil), r.Factors...)
	sort.Strings(factors)
	keys := make([]string, 0, len(r.Directions)+len(r.Weights))
	dirs := make(map[string]int, len(r.Directions))
	wts := make(map[string]float64, len(r.Weights))
	for k, v := range r.Directions {
		keys = append(keys, "d:"+k)
		dirs[k] = v
	}
	for k, v := range r.Weights {
		keys = append(keys, "w:"+k)
		wts[k] = v
	}
	sort.Strings(keys)
	h := fnv.New64a()
	fmt.Fprintf(h, "f=%v;", factors)
	for _, k := range keys {
		if k[0] == 'd' {
			fmt.Fprintf(h, "%s=%d;", k, dirs[k[2:]])
		} else {
			fmt.Fprintf(h, "%s=%.6f;", k, wts[k[2:]])
		}
	}
	fmt.Fprintf(h, "topk=%d;minstocks=%d;mincover=%.4f", r.TopK, r.MinStocks, r.MinCover)
	return fmt.Sprintf("%016x", h.Sum64())
}

// TestSignalRuleFingerprintTieBreakSalt 版本盐使指纹与旧算法不同，且保持既有参数敏感性。
func TestSignalRuleFingerprintTieBreakSalt(t *testing.T) {
	base := SignalRule{
		Factors:    []string{"EP_ttm", "ROE", "Mom20"},
		Directions: map[string]int{"EP_ttm": 1},
		Weights:    map[string]float64{"ROE": 1.5},
		TopK:       5, MinStocks: 10, MinCover: 0.5,
	}
	fp := base.Fingerprint()
	if fp == unsaltedFingerprint(base) {
		t.Fatal("新指纹必须与不含版本盐的旧哈希不同")
	}
	if fp != base.Fingerprint() {
		t.Fatal("同参数指纹应稳定")
	}
	reordered := base
	reordered.Factors = []string{"Mom20", "EP_ttm", "ROE"}
	if reordered.Fingerprint() != fp {
		t.Fatal("因子顺序不应影响指纹")
	}
	for name, mut := range map[string]func(SignalRule) SignalRule{
		"factor": func(x SignalRule) SignalRule { x.Factors = []string{"EP_ttm", "ROE"}; return x },
		"dir":    func(x SignalRule) SignalRule { x.Directions = map[string]int{"EP_ttm": -1}; return x },
		"weight": func(x SignalRule) SignalRule { x.Weights = map[string]float64{"ROE": 2.0}; return x },
		"topk":   func(x SignalRule) SignalRule { x.TopK = 10; return x },
		"min":    func(x SignalRule) SignalRule { x.MinStocks = 20; return x },
		"cover":  func(x SignalRule) SignalRule { x.MinCover = 0.8; return x },
	} {
		if mut(base).Fingerprint() == fp {
			t.Fatalf("%s 变化后指纹必须变化", name)
		}
	}
}

// TestRunChainTieBreakCacheInvalidation 旧 rule_fp 行不命中并被新确定性结果覆盖，adj_basis 不变。
func TestRunChainTieBreakCacheInvalidation(t *testing.T) {
	db := seedBT(t)
	basis, err := research.ResolveAdjBasis(db)
	if err != nil {
		t.Fatalf("resolve basis: %v", err)
	}
	evs, err := SynthesizeEvents(db, "20230103", "20230109", 3, 3)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %v %v", evs, err)
	}
	oldFP := unsaltedFingerprint(DefaultRule())
	oldJSON := `{"date":"` + evs[0].Date + `","industry":"` + evs[0].Industry + `","picks":[]}`
	if err := db.UpsertBacktestEventResult(1, evs[0].Date, evs[0].Industry, oldFP, basis.Tag, oldJSON); err != nil {
		t.Fatalf("seed old row: %v", err)
	}
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	opts.Horizons = []int{1, 5}
	opts.CandidateID = 1
	opts.AllowNonPIT = true
	rep, err := Run(db, opts)
	if err != nil {
		t.Fatalf("run chain: %v", err)
	}
	if rep.AdjBasisTag != basis.Tag {
		t.Fatalf("adj_basis 不应改变: got=%s want=%s", rep.AdjBasisTag, basis.Tag)
	}
	if _, ok, err := db.GetBacktestEventResult(1, evs[0].Date, evs[0].Industry, oldFP, basis.Tag); err != nil {
		t.Fatalf("query old: %v", err)
	} else if ok {
		t.Fatal("旧 rule_fp 行不应再命中（同一主键已被新指纹覆盖）")
	}
	newFP := opts.Rule.Fingerprint()
	got, ok, err := db.GetBacktestEventResult(1, evs[0].Date, evs[0].Industry, newFP, basis.Tag)
	if err != nil || !ok {
		t.Fatalf("新 rule_fp 行应存在: ok=%v err=%v", ok, err)
	}
	if strings.Contains(got, `"picks":[]`) && !strings.Contains(got, `"picks":[{`) {
		t.Fatalf("结果仍像是旧的空缓存: %s", got)
	}
}

// TestSynthesizeEventsDeterministicOnCountTie 同日涨停数并列按 industry 升序截断。
func TestSynthesizeEventsDeterministicOnCountTie(t *testing.T) {
	db := seedBT(t)
	stkCols := []string{"ts_code", "name", "area", "industry", "market", "list_date", "delist_date"}
	var stkRows []map[string]any
	for i := 0; i < 3; i++ {
		code := fmt.Sprintf("90000%d.SH", i)
		stkRows = append(stkRows, map[string]any{
			"ts_code": code, "name": code, "area": "", "industry": "AAA行业",
			"market": "主板", "list_date": "20150101", "delist_date": nil,
		})
	}
	if _, err := db.InsertRows("stocks", stkCols, stkRows); err != nil {
		t.Fatalf("insert stocks: %v", err)
	}
	var daily, lim []map[string]any
	for i := 0; i < 3; i++ {
		code := fmt.Sprintf("90000%d.SH", i)
		daily = append(daily, map[string]any{"ts_code": code, "trade_date": "20230103", "open": 10, "high": 11, "low": 9.8, "close": 11, "vol": 1000, "amount": 11000})
		lim = append(lim, map[string]any{"ts_code": code, "trade_date": "20230103", "up_limit": 11, "down_limit": 9})
	}
	if _, err := db.InsertRows("daily", []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}, daily); err != nil {
		t.Fatalf("insert daily: %v", err)
	}
	// §514：事件合成日线表随当前 K 线源（seedBT 装配 hithink → ths_daily），同批镜像进 ths_daily。
	if _, err := db.InsertRows("ths_daily", []string{"ts_code", "trade_date", "open", "high", "low", "close", "vol", "amount"}, daily); err != nil {
		t.Fatalf("insert ths_daily: %v", err)
	}
	if _, err := db.InsertRows("stk_limit", []string{"ts_code", "trade_date", "up_limit", "down_limit"}, lim); err != nil {
		t.Fatalf("insert limit: %v", err)
	}
	var got []string
	for i := 0; i < 16; i++ {
		evs, err := SynthesizeEvents(db, "20230103", "20230103", 3, 1)
		if err != nil {
			t.Fatalf("synth: %v", err)
		}
		if len(evs) != 1 {
			t.Fatalf("maxPerDay=1 应只留 1 个事件，实得 %d", len(evs))
		}
		if evs[0].Industry != "AAA行业" {
			t.Fatalf("并列应按 industry 升序取第一个: got=%s", evs[0].Industry)
		}
		got = append(got, evs[0].Industry)
	}
}

// TestBacktestReportDeterministicOnMeanTie 并行 Mean5 事件报告行序稳定。
func TestBacktestReportDeterministicOnMeanTie(t *testing.T) {
	mk := func(rev bool) string {
		evs := []EventResult{
			{Date: "20240103", Industry: "B行业", MeanExcess: map[int]float64{5: 0.1}},
			{Date: "20240102", Industry: "C行业", MeanExcess: map[int]float64{5: 0.1}},
			{Date: "20240102", Industry: "A行业", MeanExcess: map[int]float64{5: 0.1}},
		}
		if rev {
			evs[0], evs[2] = evs[2], evs[0]
		}
		r := &ChainReport{Start: "20240102", End: "20240103", Benchmark: "000300.SH",
			Horizons: []int{5}, Events: evs, AvgExcess: map[int]float64{5: 0.1},
			OverallHit: map[int]float64{5: 0.5}}
		b, err := r.HTMLReport()
		if err != nil {
			t.Fatalf("html: %v", err)
		}
		return string(b)
	}
	if mk(false) != mk(true) {
		t.Fatal("Mean5 并列时报告输出应确定（不随输入事件顺序变化）")
	}
	out := mk(false)
	iA := strings.Index(out, "20240102")
	iB := strings.Index(out, "20240103")
	if iA < 0 || iB < 0 || iA > iB {
		t.Fatal("报告事件应按 Date 升序")
	}
}
