// internal/vwapcalib/vwapcalib_test.go — §VWAP-PULLBACK-DYNAMIC 纯逻辑包单测（2026-12-21）。
//
// 覆盖：桶边界/日期归一/分位插值/量纲自适应/严格因果 regime/当日排除/回退阶梯/
// 夹取/让价上限放大条件/黄金表（与 Python 共用 fixture）。
package vwapcalib

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strconv"
	"testing"
)

const tol = 1e-9

func approx(a, b float64) bool { return math.Abs(a-b) <= tol }

// defaultTestConfig 返回单测共用配置（与真源默认值同口径，仅缩短历史窗口）。
func defaultTestConfig() Config {
	return Config{
		FillProb:       0.65,
		CalibDays:      10,
		MinSamples:     3,
		MinBarsPerDay:  3,
		PctMin:         0.15,
		PctMax:         3.0,
		MaWindow:       2,
		SlopeLookback:  1,
		ScaleMinutes:   5,
		ForwardSec:     300,
		BucketEdges:    [][2]string{{"09:30", "10:30"}, {"10:30", "11:30"}, {"13:00", "13:56"}, {"13:56", "14:52"}},
		UnitCandidates: []float64{100, 10000},
		SanityLo:       0.5,
		SanityHi:       2.0,
	}
}

// TestSplitSessionWindows 校验时段窗口对半拆分（奇数分钟向下取整、坏窗口弃权）。
func TestSplitSessionWindows(t *testing.T) {
	edges := SplitSessionWindows([][]string{{"09:30", "11:30"}, {"13:00", "14:52"}})
	want := [][2]string{{"09:30", "10:30"}, {"10:30", "11:30"}, {"13:00", "13:56"}, {"13:56", "14:52"}}
	if !reflect.DeepEqual(edges, want) {
		t.Fatalf("SplitSessionWindows = %v, want %v", edges, want)
	}
	if got := SplitSessionWindows(nil); len(got) != 0 {
		t.Fatalf("empty windows should yield nil/empty, got %v", got)
	}
	if got := SplitSessionWindows([][]string{{"11:30", "09:30"}}); len(got) != 0 {
		t.Fatalf("reversed window should yield nil/empty, got %v", got)
	}
	if got := SplitSessionWindows([][]string{{"09:30", "bad"}}); len(got) != 0 {
		t.Fatalf("bad window should yield nil/empty, got %v", got)
	}
	// 奇数分钟中点向下取整。
	odd := SplitSessionWindows([][]string{{"09:30", "11:29"}})
	if !reflect.DeepEqual(odd, [][2]string{{"09:30", "10:29"}, {"10:29", "11:29"}}) {
		t.Fatalf("odd midpoint split = %v", odd)
	}
}

// TestSplitParseHHMMAndBucketOf 校验 HH:MM 解析与半开区间桶边界。
func TestSplitParseHHMMAndBucketOf(t *testing.T) {
	edges := SplitSessionWindows([][]string{{"09:30", "11:30"}, {"13:00", "14:52"}})
	cases := []struct {
		hhmm string
		want int
	}{
		{"09:30", 0},
		{"10:29", 0},
		{"10:30", 1},
		{"11:29", 1},
		{"11:30", -1},
		{"13:00", 2},
		{"13:55", 2},
		{"13:56", 3},
		{"14:51", 3},
		{"14:52", -1},
		{"12:00", -1},
		{"9:30", -1},
		{"0930", -1},
		{"24:00", -1},
		{"10:60", -1},
		{"ab:cd", -1},
		{"", -1},
	}
	for _, c := range cases {
		if got := BucketOf(c.hhmm, edges); got != c.want {
			t.Fatalf("BucketOf(%q) = %d, want %d", c.hhmm, got, c.want)
		}
	}
	validHHMM := []string{"09:30", "11:30", "14:52", "23:59"}
	for _, s := range validHHMM {
		if _, ok := ParseHHMM(s); !ok {
			t.Fatalf("ParseHHMM(%q) should be valid", s)
		}
	}
	invalidHHMM := []string{"9:30", "0930", "24:00", "10:60", "ab:cd", "", "10:3"}
	for _, s := range invalidHHMM {
		if _, ok := ParseHHMM(s); ok {
			t.Fatalf("ParseHHMM(%q) should be invalid", s)
		}
	}
}

// TestNormalizeDay 校验 YYYY-MM-DD / YYYYMMDD 归一与非法日期拒绝。
func TestNormalizeDay(t *testing.T) {
	cases := map[string]string{
		"2026-12-21": "20261221",
		"20261221":   "20261221",
		"":           "",
		"abc":        "",
		"2026-1-1":   "",
		"2026/12/21": "",
		"20261321":   "",
	}
	for in, want := range cases {
		if got := NormalizeDay(in); got != want {
			t.Fatalf("NormalizeDay(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestQuantileLinear 校验线性插值分位及其边界。
func TestQuantileLinear(t *testing.T) {
	if got := Quantile([]float64{0, 1, 2, 3}, 0.35); !approx(got, 1.05) {
		t.Fatalf("Quantile q=0.35 = %v, want 1.05", got)
	}
	if got := Quantile([]float64{0, 1, 2, 3}, 0); !approx(got, 0) {
		t.Fatalf("Quantile q=0 = %v, want 0", got)
	}
	if got := Quantile([]float64{0, 1, 2, 3}, 1); !approx(got, 3) {
		t.Fatalf("Quantile q=1 = %v, want 3", got)
	}
	if got := Quantile([]float64{5}, 0.3); !approx(got, 5) {
		t.Fatalf("single sample = %v, want 5", got)
	}
	if got := Quantile(nil, 0.3); got != 0 {
		t.Fatalf("empty = %v, want 0", got)
	}
	if got := Quantile([]float64{0, 2}, 1.5); !approx(got, 2) {
		t.Fatalf("q clamp high = %v, want 2", got)
	}
	// 输入不被排序修改。
	in := []float64{3, 0, 2, 1}
	_ = Quantile(in, 0.5)
	if !reflect.DeepEqual(in, []float64{3, 0, 2, 1}) {
		t.Fatalf("Quantile must not mutate input, got %v", in)
	}
}

// TestUnitDivisor 校验量纲候选除数按 sanity 带择优。
func TestUnitDivisor(t *testing.T) {
	base := func(volume, amount float64) []Bar {
		return []Bar{
			{HHMM: "09:35", Low: 9.9, Close: 10, Volume: volume, Amount: amount},
			{HHMM: "09:40", Low: 9.9, Close: 10, Volume: volume, Amount: amount},
		}
	}
	cands := []float64{100, 10000}
	if div, ok := UnitDivisor(base(1000, 10000), cands, 0.5, 2.0); !ok || !approx(div, 1.0) {
		t.Fatalf("raw shares div = %v ok=%v, want 1.0", div, ok)
	}
	if div, ok := UnitDivisor(base(10, 10000), cands, 0.5, 2.0); !ok || !approx(div, 100.0) {
		t.Fatalf("hands div = %v ok=%v, want 100", div, ok)
	}
	if div, ok := UnitDivisor(base(1, 10000), cands, 0.5, 2.0); ok {
		t.Fatalf("out of band must fail, got div=%v", div)
	}
	if div, ok := UnitDivisor(base(0, 10000), cands, 0.5, 2.0); ok {
		t.Fatalf("zero volume must fail, got div=%v", div)
	}
	if div, ok := UnitDivisor(nil, cands, 0.5, 2.0); ok {
		t.Fatalf("empty bars must fail, got div=%v", div)
	}
}

func TestRegimeOfDayCausal(t *testing.T) {
	cfg := defaultTestConfig()
	index := []IndexBar{
		{Day: "20261208", Close: 100},
		{Day: "2026-12-09", Close: 102},
		{Day: "20261210", Close: 104},
		{Day: "20261211", Close: 106},
		{Day: "20261214", Close: 108},
		{Day: "20261215", Close: 107},
		{Day: "20261216", Close: 105},
		{Day: "20261217", Close: 103},
		{Day: "20261218", Close: 101},
	}
	cases := map[string]string{
		"20261208": "range", // 样本不足
		"20261211": "bull",
		"20261214": "bull",
		"20261216": "range",
		"20261217": "bear",
		"20261218": "bear",
	}
	for day, want := range cases {
		if got := RegimeOfDay(day, index, cfg); got != want {
			t.Fatalf("RegimeOfDay(%s) = %s, want %s", day, got, want)
		}
	}
	// 严格因果：给 d 追加当日行、修改 d 当日 close、以及追加未来行，不得改变 d 的标签。
	d := "20261217"
	before := RegimeOfDay(d, index, cfg)
	mutated := append([]IndexBar{}, index...)
	mutated = append(mutated, IndexBar{Day: d, Close: 1}, IndexBar{Day: "20261221", Close: 9999})
	if got := RegimeOfDay(d, mutated, cfg); got != before {
		t.Fatalf("strict causality broken: %s -> %s", before, got)
	}
	// RegimeLabels 过滤 today 及以后、按 __ 归一、同日后者覆盖。
	withDupAndToday := append([]IndexBar{}, index...)
	withDupAndToday = append(withDupAndToday,
		IndexBar{Day: "2026-12-18", Close: 101},
		IndexBar{Day: "20261221", Close: 500},
	)
	labels := RegimeLabels(withDupAndToday, "2026-12-21", cfg)
	if _, ok := labels["20261221"]; ok {
		t.Fatalf("today must be filtered from regime labels: %v", labels)
	}
	if labels["20261217"] != "bear" || labels["20261214"] != "bull" {
		t.Fatalf("RegimeLabels mismatch: %v", labels)
	}
	if len(labels) != 9 {
		t.Fatalf("RegimeLabels len = %d, want 9", len(labels))
	}
	// 空指数：全部 range（调用方查不到时按 range 处理）。
	if got := RegimeLabels(nil, "20261221", cfg); len(got) != 0 {
		t.Fatalf("empty index should yield empty labels, got %v", got)
	}
	// 非法窗口参数不 panic，默认 range。
	badCfg := cfg
	badCfg.MaWindow = 0
	if got := RegimeOfDay("20261217", index, badCfg); got != "range" {
		t.Fatalf("invalid ma_window should be range, got %s", got)
	}
}

func flatBars(hhmms []string, lows []float64) []Bar {
	bars := make([]Bar, len(hhmms))
	for i := range hhmms {
		lowsVal := 0.0
		if i < len(lows) {
			lowsVal = lows[i]
		}
		bars[i] = Bar{HHMM: hhmms[i], Low: lowsVal, Close: 10, Volume: 1000, Amount: 10000}
	}
	return bars
}

func TestBuildCurveExcludesTodayAndClampsZero(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.MinSamples = 1
	cfg.MinBarsPerDay = 2
	cfg.CalibDays = 5
	barsByDay := map[string][]Bar{
		"20261220": flatBars([]string{"09:35", "09:40", "09:45"}, []float64{9.9, 10.1, 0}),
		// 当日（today）不得计入。
		"20261221": flatBars([]string{"09:35", "09:40", "09:45"}, []float64{5.0, 5.0, 5.0}),
		// 根数不足 min_bars_per_day 的日跳过。
		"20261219": flatBars([]string{"09:35"}, []float64{5.0}),
	}
	curve := BuildCurve(barsByDay, nil, "20261221", cfg)
	if !curve.HasAll || curve.AllSamples != 1 {
		t.Fatalf("all samples = %d has_all=%v, want 1/true (curve=%+v)", curve.AllSamples, curve.HasAll, curve)
	}
	if !approx(curve.All, 0.0) {
		t.Fatalf("forward_low >= vwap should clamp to 0, got %v", curve.All)
	}
	if len(curve.Cells) != 1 || !approx(curve.Cells["0|range"], 0.0) {
		t.Fatalf("cells = %v, want only 0|range=0", curve.Cells)
	}
	// 非法配置 → 空曲线。
	bad := cfg
	bad.FillProb = 0
	empty := BuildCurve(barsByDay, nil, "20261221", bad)
	if len(empty.Cells) != 0 || empty.HasAll {
		t.Fatalf("invalid config must yield empty curve, got %+v", empty)
	}
	// 前向窗口边界：300s 含等号，600s 不算。
	cfg2 := cfg
	cfg2.MinSamples = 1
	windowBars := map[string][]Bar{
		"20261220": flatBars([]string{"09:35", "09:45"}, []float64{9.9, 9.0}),
	}
	wcurve := BuildCurve(windowBars, nil, "20261221", cfg2)
	if wcurve.HasAll {
		t.Fatalf("bar 10 minutes ahead must be outside 300s window, got %+v", wcurve)
	}
	// low<=0 跳过前向 bar。
	zeroLow := map[string][]Bar{
		"20261220": flatBars([]string{"09:35", "09:40"}, []float64{9.9, 0}),
	}
	zcurve := BuildCurve(zeroLow, nil, "20261221", cfg2)
	if zcurve.HasAll {
		t.Fatalf("low<=0 forward bar must be skipped, got %+v", zcurve)
	}
}

func TestBuildCurveFallbackLadder(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.MinSamples = 2
	cfg.MinBarsPerDay = 2
	cfg.CalibDays = 5
	index := []IndexBar{
		{Day: "20261210", Close: 100},
		{Day: "20261211", Close: 102},
		{Day: "20261212", Close: 104},
		{Day: "20261213", Close: 103},
		{Day: "20261214", Close: 101},
		{Day: "20261215", Close: 99},
	}
	// 20261213 = bull（1 个样本，cell 不足 2）；20261215 = bear（2 个样本，cell 足）。
	barsByDay := map[string][]Bar{
		"20261213": flatBars([]string{"09:35", "09:40"}, []float64{9.9, 9.8}),
		"20261215": flatBars([]string{"09:35", "09:40", "09:45"}, []float64{9.9, 9.8, 9.7}),
	}
	curve := BuildCurve(barsByDay, index, "20261221", cfg)
	if _, ok := curve.Cells["0|bull"]; ok {
		t.Fatalf("cell 0|bull should be below min_samples: %v", curve.CellSamples)
	}
	if _, ok := curve.Cells["0|bear"]; !ok {
		t.Fatalf("cell 0|bear should exist: %v", curve.Cells)
	}
	if _, ok := curve.BucketPooled[0]; !ok {
		t.Fatalf("bucket 0 pooled should exist: %v", curve.BucketPooled)
	}
	if !curve.HasAll {
		t.Fatalf("all should exist")
	}

	// cell 命中（bear）。
	if got := EffectivePct(0.6, "09:45", "bear", curve, cfg); got.Source != "cell" || got.Bucket != 0 || got.Samples != 2 {
		t.Fatalf("bear effective = %+v, want cell/0/2", got)
	}
	// cell 不足 → bucket pooled（bull）。
	if got := EffectivePct(0.6, "09:45", "bull", curve, cfg); got.Source != "bucket" || got.Bucket != 0 || got.Samples != 3 {
		t.Fatalf("bull effective = %+v, want bucket/0/3", got)
	}
	// bucket 无样本 → all。
	if got := EffectivePct(0.6, "11:00", "bull", curve, cfg); got.Source != "all" || got.Bucket != 1 || got.Samples != 3 {
		t.Fatalf("bucket 1 effective = %+v, want all/1/3", got)
	}
	// 样本总门槛抬高 → 空曲线 → 回退 base。
	high := cfg
	high.MinSamples = 99
	emptyCurve := BuildCurve(barsByDay, index, "20261221", high)
	if got := EffectivePct(0.6, "09:45", "bull", emptyCurve, high); got.Source != "fallback_base" || !approx(got.Pct, 0.6) || got.Samples != 0 {
		t.Fatalf("empty curve effective = %+v, want fallback_base 0.6", got)
	}
	// base<=0 → off。
	if got := EffectivePct(0.0, "09:45", "bull", curve, cfg); got.Source != "off" || got.Bucket != -1 || got.Pct != 0 {
		t.Fatalf("base<=0 effective = %+v, want off", got)
	}
	// 午休/盘外 → outside_session。
	if got := EffectivePct(0.6, "12:00", "bull", curve, cfg); got.Source != "outside_session" || !approx(got.Pct, 0.6) || got.Bucket != -1 {
		t.Fatalf("outside_session effective = %+v", got)
	}
	// 非标准 regime 词表归一为 range；range 无 cell 时走同桶合并。
	if got := EffectivePct(0.6, "09:45", "sideways", curve, cfg); got.Source != "bucket" || got.Bucket != 0 || got.Samples != 3 {
		t.Fatalf("unknown regime should normalize to range -> bucket, got %+v", got)
	}
}

// TestEffectivePctClamp 校验生效回踩幅度的上下限夹取。
func TestEffectivePctClamp(t *testing.T) {
	cfg := defaultTestConfig()
	low := Curve{
		Cells:         map[string]float64{"0|bull": 0.01},
		CellSamples:   map[string]int{"0|bull": 5},
		BucketPooled:  map[int]float64{},
		BucketSamples: map[int]int{},
	}
	if got := EffectivePct(0.6, "09:45", "bull", low, cfg); !approx(got.Pct, cfg.PctMin) || got.Source != "cell" {
		t.Fatalf("low clamp = %+v, want %v", got, cfg.PctMin)
	}
	high := Curve{
		Cells:         map[string]float64{"0|bull": 9.0},
		CellSamples:   map[string]int{"0|bull": 5},
		BucketPooled:  map[int]float64{},
		BucketSamples: map[int]int{},
	}
	if got := EffectivePct(0.6, "09:45", "bull", high, cfg); !approx(got.Pct, cfg.PctMax) || got.Source != "cell" {
		t.Fatalf("high clamp = %+v, want %v", got, cfg.PctMax)
	}
	if got := ClampPct(1.5, 0.15, 3.0); !approx(got, 1.5) {
		t.Fatalf("ClampPct in-range = %v", got)
	}
}

// TestEffectiveMaxGap 校验让价上限仅在 gap_base>0 且校准命中时放大。
func TestEffectiveMaxGap(t *testing.T) {
	cases := []struct {
		name      string
		gapBase   float64
		eff       float64
		dynamicOn bool
		source    string
		want      float64
	}{
		{"cell widens", 1.0, 1.5, true, "cell", 1.5},
		{"bucket widens", 1.0, 2.0, true, "bucket", 2.0},
		{"all widens", 1.0, 1.2, true, "all", 1.2},
		{"eff below base keeps base", 1.0, 0.5, true, "cell", 1.0},
		{"gap_base zero never widens", 0.0, 2.0, true, "cell", 0.0},
		{"gap_base negative never widens", -1.0, 2.0, true, "bucket", -1.0},
		{"dynamic off keeps base", 1.0, 2.0, false, "cell", 1.0},
		{"fallback source keeps base", 1.0, 2.0, true, "fallback_base", 1.0},
		{"disabled source keeps base", 1.0, 2.0, true, "disabled", 1.0},
		{"off source keeps base", 1.0, 2.0, true, "off", 1.0},
		{"outside source keeps base", 1.0, 2.0, true, "outside_session", 1.0},
	}
	for _, c := range cases {
		if got := EffectiveMaxGap(c.gapBase, c.eff, c.dynamicOn, c.source); !approx(got, c.want) {
			t.Fatalf("%s: EffectiveMaxGap = %v, want %v", c.name, got, c.want)
		}
	}
}

type fixtureBar struct {
	HHMM   string  `json:"hhmm"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume"`
	Amount float64 `json:"amount"`
}

type fixtureIndexBar struct {
	Day   string  `json:"day"`
	Close float64 `json:"close"`
}

type fixtureCurve struct {
	Cells         map[string]float64 `json:"cells"`
	CellSamples   map[string]int     `json:"cell_samples"`
	BucketPooled  map[string]float64 `json:"bucket_pooled"`
	BucketSamples map[string]int     `json:"bucket_samples"`
	All           float64            `json:"all"`
	AllSamples    int                `json:"all_samples"`
	HasAll        bool               `json:"has_all"`
}

type fixtureQuery struct {
	HHMM           string  `json:"hhmm"`
	Regime         string  `json:"regime"`
	Base           float64 `json:"base"`
	GapBase        float64 `json:"gap_base"`
	DynamicOn      bool    `json:"dynamic_on"`
	ExpectedPct    float64 `json:"expected_pct"`
	ExpectedSource string  `json:"expected_source"`
	ExpectedBucket int     `json:"expected_bucket"`
	ExpectedSample int     `json:"expected_samples"`
	ExpectedGap    float64 `json:"expected_gap"`
}

// fixtureDoc 是 Go/Python 共用黄金表的反序列化结构。
type fixtureDoc struct {
	Cfg struct {
		FillProb       float64     `json:"fill_prob"`
		CalibDays      int         `json:"calib_days"`
		MinSamples     int         `json:"min_samples"`
		MinBarsPerDay  int         `json:"min_bars_per_day"`
		PctMin         float64     `json:"pct_min"`
		PctMax         float64     `json:"pct_max"`
		MaWindow       int         `json:"ma_window"`
		SlopeLookback  int         `json:"slope_lookback"`
		ScaleMinutes   int         `json:"scale_minutes"`
		ForwardSec     int         `json:"forward_sec"`
		BucketEdges    [][2]string `json:"bucket_edges"`
		UnitCandidates []float64   `json:"unit_candidates"`
		SanityLo       float64     `json:"sanity_lo"`
		SanityHi       float64     `json:"sanity_hi"`
	} `json:"cfg"`
	Today              string                  `json:"today"`
	EmptyCfgMinSamples int                     `json:"empty_cfg_min_samples"`
	BarsByDay          map[string][]fixtureBar `json:"bars_by_day"`
	IndexBars          []fixtureIndexBar       `json:"index_bars"`
	ExpectedLabels     map[string]string       `json:"expected_regime_labels"`
	ExpectedCurve      fixtureCurve            `json:"expected_curve"`
	Queries            []fixtureQuery          `json:"queries"`
	ExpectedEmptyQuery fixtureQuery            `json:"expected_empty_curve_query"`
}

// TestParityGoldenFixture 用共用黄金表逐值锁定 Go 与盒子 Python 同式。
func TestParityGoldenFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/parity_20261221.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var doc fixtureDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	cfg := Config{
		FillProb:       doc.Cfg.FillProb,
		CalibDays:      doc.Cfg.CalibDays,
		MinSamples:     doc.Cfg.MinSamples,
		MinBarsPerDay:  doc.Cfg.MinBarsPerDay,
		PctMin:         doc.Cfg.PctMin,
		PctMax:         doc.Cfg.PctMax,
		MaWindow:       doc.Cfg.MaWindow,
		SlopeLookback:  doc.Cfg.SlopeLookback,
		ScaleMinutes:   doc.Cfg.ScaleMinutes,
		ForwardSec:     doc.Cfg.ForwardSec,
		BucketEdges:    doc.Cfg.BucketEdges,
		UnitCandidates: doc.Cfg.UnitCandidates,
		SanityLo:       doc.Cfg.SanityLo,
		SanityHi:       doc.Cfg.SanityHi,
	}
	index := make([]IndexBar, 0, len(doc.IndexBars))
	for _, ib := range doc.IndexBars {
		index = append(index, IndexBar{Day: ib.Day, Close: ib.Close})
	}
	barsByDay := map[string][]Bar{}
	for day, bars := range doc.BarsByDay {
		cp := make([]Bar, 0, len(bars))
		for _, b := range bars {
			cp = append(cp, Bar{HHMM: b.HHMM, Low: b.Low, Close: b.Close, Volume: b.Volume, Amount: b.Amount})
		}
		barsByDay[day] = cp
	}

	labels := RegimeLabels(index, doc.Today, cfg)
	if !reflect.DeepEqual(labels, doc.ExpectedLabels) {
		t.Fatalf("regime labels = %v, want %v", labels, doc.ExpectedLabels)
	}

	curve := BuildCurve(barsByDay, index, doc.Today, cfg)
	compareCurve(t, curve, doc.ExpectedCurve)

	for i, q := range doc.Queries {
		eff := EffectivePct(q.Base, q.HHMM, q.Regime, curve, cfg)
		gap := EffectiveMaxGap(q.GapBase, eff.Pct, q.DynamicOn, eff.Source)
		if eff.Source != q.ExpectedSource || eff.Bucket != q.ExpectedBucket || eff.Samples != q.ExpectedSample || !approx(eff.Pct, q.ExpectedPct) || !approx(gap, q.ExpectedGap) {
			t.Fatalf("query[%d] %s/%s: got pct=%v source=%s bucket=%d samples=%d gap=%v; want pct=%v source=%s bucket=%d samples=%d gap=%v",
				i, q.HHMM, q.Regime, eff.Pct, eff.Source, eff.Bucket, eff.Samples, gap,
				q.ExpectedPct, q.ExpectedSource, q.ExpectedBucket, q.ExpectedSample, q.ExpectedGap)
		}
	}

	emptyCfg := cfg
	emptyCfg.MinSamples = doc.EmptyCfgMinSamples
	emptyCurve := BuildCurve(barsByDay, index, doc.Today, emptyCfg)
	if len(emptyCurve.Cells) != 0 || len(emptyCurve.BucketPooled) != 0 || emptyCurve.HasAll {
		t.Fatalf("empty cfg curve must be empty, got %+v", emptyCurve)
	}
	eq := doc.ExpectedEmptyQuery
	eff := EffectivePct(eq.Base, eq.HHMM, eq.Regime, emptyCurve, emptyCfg)
	gap := EffectiveMaxGap(eq.GapBase, eff.Pct, true, eff.Source)
	if eff.Source != eq.ExpectedSource || eff.Bucket != eq.ExpectedBucket || eff.Samples != eq.ExpectedSample || !approx(eff.Pct, eq.ExpectedPct) || !approx(gap, eq.ExpectedGap) {
		t.Fatalf("empty curve query: got %+v gap=%v, want pct=%v source=%s bucket=%d samples=%d gap=%v",
			eff, gap, eq.ExpectedPct, eq.ExpectedSource, eq.ExpectedBucket, eq.ExpectedSample, eq.ExpectedGap)
	}
}

// TestVwapAmountZeroFallback 校验 amount 全 0 时用 close*volume 回落。
func TestVwapAmountZeroFallback(t *testing.T) {
	bars := []Bar{
		{HHMM: "09:35", Low: 9.9, Close: 10, Volume: 1000, Amount: 0},
		{HHMM: "09:40", Low: 9.8, Close: 10, Volume: 2000, Amount: 0},
	}
	cands := []float64{100, 10000}
	if div, ok := UnitDivisor(bars, cands, 0.5, 2.0); !ok || !approx(div, 1.0) {
		t.Fatalf("zero amount fallback div = %v ok=%v, want 1.0", div, ok)
	}
	cfg := defaultTestConfig()
	cfg.MinSamples = 1
	cfg.MinBarsPerDay = 2
	cfg.CalibDays = 5
	barsByDay := map[string][]Bar{"20261220": bars}
	withAmount := map[string][]Bar{"20261220": {
		{HHMM: "09:35", Low: 9.9, Close: 10, Volume: 1000, Amount: 10000},
		{HHMM: "09:40", Low: 9.8, Close: 10, Volume: 2000, Amount: 20000},
	}}
	got := BuildCurve(barsByDay, nil, "20261221", cfg)
	want := BuildCurve(withAmount, nil, "20261221", cfg)
	if !got.HasAll || got.AllSamples != want.AllSamples || !approx(got.All, want.All) {
		t.Fatalf("zero amount curve = %+v, want %+v", got, want)
	}
}

// compareCurve 逐格比较构建出的曲线与黄金表期望值。
func compareCurve(t *testing.T, got Curve, want fixtureCurve) {
	t.Helper()
	if len(got.Cells) != len(want.Cells) {
		t.Fatalf("cells = %v, want %v", got.Cells, want.Cells)
	}
	for k, wv := range want.Cells {
		gv, ok := got.Cells[k]
		if !ok || !approx(gv, wv) {
			t.Fatalf("cell[%s] = %v ok=%v, want %v", k, gv, ok, wv)
		}
	}
	if !reflect.DeepEqual(got.CellSamples, want.CellSamples) {
		t.Fatalf("cell_samples = %v, want %v", got.CellSamples, want.CellSamples)
	}
	wantBucket := map[int]float64{}
	wantBucketSamples := map[int]int{}
	for k, v := range want.BucketPooled {
		i, err := strconv.Atoi(k)
		if err != nil {
			t.Fatalf("bad bucket key %q", k)
		}
		wantBucket[i] = v
	}
	for k, v := range want.BucketSamples {
		i, err := strconv.Atoi(k)
		if err != nil {
			t.Fatalf("bad bucket sample key %q", k)
		}
		wantBucketSamples[i] = v
	}
	if len(got.BucketPooled) != len(wantBucket) {
		t.Fatalf("bucket_pooled = %v, want %v", got.BucketPooled, wantBucket)
	}
	for k, wv := range wantBucket {
		gv, ok := got.BucketPooled[k]
		if !ok || !approx(gv, wv) {
			t.Fatalf("bucket_pooled[%d] = %v ok=%v, want %v", k, gv, ok, wv)
		}
	}
	if !reflect.DeepEqual(got.BucketSamples, wantBucketSamples) {
		t.Fatalf("bucket_samples = %v, want %v", got.BucketSamples, wantBucketSamples)
	}
	if got.AllSamples != want.AllSamples || got.HasAll != want.HasAll || !approx(got.All, want.All) {
		t.Fatalf("all = %v samples=%d has_all=%v, want %v %d %v", got.All, got.AllSamples, got.HasAll, want.All, want.AllSamples, want.HasAll)
	}
}
