// gen_robust_test.go §GEN-ROBUST（2026-12-26）：反推日截面 winsorize、窗口断点 raw 诊断、
// 装配质量统计与运行清单数据版本字段的回归测试。
// English: regression tests for daily cross-section winsorization in reverse extension,
// raw diagnostic fields in window checkpoints, panel assembly quality and manifest data versions.
package research

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/testutil"
)

// genTestDates 生成 n 个连续自然交易日字符串（YYYYMMDD）。
// English: generates n consecutive calendar date strings (YYYYMMDD).
func genTestDates(n int) []string {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	out := make([]string, n)
	for i := range out {
		out[i] = start.AddDate(0, 0, i).Format("20060102")
	}
	return out
}

// seedGenWindowDB 建 nStocks 只股票 × nDates 天的合成库；k 越大日收益越高，
// 最后一只股票收益为 5%/日（极端离群，用于验证 99.5% 分位截尾确实生效）。
// English: seeds a synthetic DB with nStocks stocks over nDates days; higher k gives higher
// daily return and the last stock gets a 5%/day outlier to exercise 99.5% winsorization.
func seedGenWindowDB(t *testing.T, nStocks, nDates int) (*store.DB, []string, []string) {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/gen.db")
	if err != nil {
		t.Fatalf("打开临时库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	dates := genTestDates(nDates)
	rows := make([]store.ThsDailyRow, 0, nStocks*nDates)
	codes := make([]string, 0, nStocks)
	for k := 0; k < nStocks; k++ {
		code := fmt.Sprintf("%06d.SZ", k+1)
		codes = append(codes, code)
		ret := 0.0001 * float64(k)
		if k == nStocks-1 {
			ret = 0.05
		}
		closePx := 10.0
		for i, d := range dates {
			if i > 0 {
				closePx *= 1 + ret
			}
			rows = append(rows, store.ThsDailyRow{
				TsCode: code, TradeDate: d,
				Open: closePx, High: closePx, Low: closePx, Close: closePx,
				Vol: 1000, Amount: closePx * 1000,
			})
		}
	}
	testutil.SeedThsAdjFixture(t, db, rows, nil, "adj-gen-window-001")
	return db, codes, dates
}

// TestReverseExtensionWinsorized 大截面（>200 只）下日收益按 0.5%/99.5% 截尾：
// 稳健超额小于未截尾诊断超额，且 WinsorLo/WinsorHi 为有限值。
func TestReverseExtensionWinsorized(t *testing.T) {
	dates := makeDates(12)
	var panels []*Panel
	for k := 0; k < 220; k++ {
		datesSlice := dates
		idx := make(map[string]int, len(datesSlice))
		for i, d := range datesSlice {
			idx[d] = i
		}
		closes := make([]float64, len(datesSlice))
		closes[0] = 100
		ret := 0.002 * float64(k)
		if k == 219 {
			ret = 0.5
		}
		for j := 1; j < len(datesSlice); j++ {
			closes[j] = closes[j-1] * (1 + ret)
		}
		panels = append(panels, &Panel{
			Code:    fmt.Sprintf("%06d.SZ", k+1),
			Series:  &factor.StockSeries{Dates: datesSlice, CloseHfq: closes},
			DateIdx: idx,
			Factors: map[string][]float64{"f1": rep(float64(k), len(datesSlice))},
		})
	}
	gs := reverseExtension(panels, []string{"f1"}, map[string]int{"f1": 1}, map[string]float64{"f1": 1},
		DiscoverOpts{Horizon: 1, MinStocks: 50}, "", "")
	if math.IsInf(gs.WinsorLo, 0) || math.IsInf(gs.WinsorHi, 0) || math.IsNaN(gs.WinsorHi) {
		t.Fatalf("大截面应得到有限截尾分位: lo=%v hi=%v", gs.WinsorLo, gs.WinsorHi)
	}
	if gs.Excess <= 0 {
		t.Fatalf("稳健超额=%.6f 应为正", gs.Excess)
	}
	if gs.RawExcess <= gs.Excess {
		t.Fatalf("未截尾诊断超额=%.6f 应大于截尾稳健超额=%.6f", gs.RawExcess, gs.Excess)
	}
}

// TestWindowReverseExtensionWinsorized 窗口分块版反推与大截面截尾口径一致：
// 稳健超额小于 raw 诊断，且 raw 字段独立保存未截尾收益影响。
func TestWindowReverseExtensionWinsorized(t *testing.T) {
	const nStocks = 205
	const nDates = 46
	db, codes, dates := seedGenWindowDB(t, nStocks, nDates)
	w := [2]string{dates[40], dates[nDates-1]}
	chunks := [][2]string{w}
	opts := DiscoverOpts{Horizon: 1, MinStocks: 50}
	gs := windowReverseExtension(db, codes, []string{"Mom20"},
		map[string]int{"Mom20": 1}, map[string]float64{"Mom20": 1}, opts, chunks, dates, "gen-window-winsor-test")
	if gs.Excess <= 0 {
		t.Fatalf("窗口反推稳健超额=%.6f 应为正", gs.Excess)
	}
	if gs.RawExcess <= gs.Excess {
		t.Fatalf("窗口 raw 超额=%.6f 应大于稳健超额=%.6f", gs.RawExcess, gs.Excess)
	}
}

// TestWindowGenCkptStoresWinsorized 窗口反推断点 JSON 必须同时含 top/rest 与 raw_top/raw_rest，
// 且 top/rest 为截尾后收益、raw_* 保留未截尾收益。
func TestWindowGenCkptStoresWinsorized(t *testing.T) {
	const nStocks = 205
	const nDates = 46
	db, codes, dates := seedGenWindowDB(t, nStocks, nDates)
	w := [2]string{dates[40], dates[nDates-1]}
	chunks := [][2]string{w}
	opts := DiscoverOpts{Horizon: 1, MinStocks: 50}
	rk := "gen-window-ckpt-test"
	_ = windowReverseExtension(db, codes, []string{"Mom20"},
		map[string]int{"Mom20": 1}, map[string]float64{"Mom20": 1}, opts, chunks, dates, rk)
	js, ok, err := db.GetWindowCkpt(rk, "gen", w[0], w[1])
	if err != nil || !ok {
		t.Fatalf("未找到 gen 断点: ok=%v err=%v", ok, err)
	}
	for _, key := range []string{`"top"`, `"rest"`, `"raw_top"`, `"raw_rest"`} {
		if !strings.Contains(js, key) {
			t.Fatalf("断点 JSON 缺字段 %s: %.200s", key, js)
		}
	}
	var payload struct {
		Top     []float64 `json:"top"`
		Rest    []float64 `json:"rest"`
		RawTop  []float64 `json:"raw_top"`
		RawRest []float64 `json:"raw_rest"`
	}
	if err := json.Unmarshal([]byte(js), &payload); err != nil {
		t.Fatalf("断点解析失败: %v", err)
	}
	if len(payload.Top) == 0 || len(payload.RawTop) == 0 || len(payload.Top) != len(payload.RawTop) {
		t.Fatalf("top/raw_top 长度异常: %d/%d", len(payload.Top), len(payload.RawTop))
	}
	diff := false
	for i := range payload.Top {
		if payload.Top[i] != payload.RawTop[i] {
			diff = true
			break
		}
	}
	if !diff {
		t.Fatalf("top 应经截尾与 raw_top 不同: top[0]=%v raw_top[0]=%v", payload.Top[0], payload.RawTop[0])
	}
}

// TestAdjQuality 装配质量统计：正常股计入 Built，缺因子股（新插日线但未重建因子）
// 必须被识别为 BadAdjStocks；AdjQualitySnapshot 透出版本与交易日滞后读数。
func TestAdjQuality(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/q.db")
	if err != nil {
		t.Fatalf("打开临时库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	dates := []string{"20240102", "20240103", "20240104"}
	rows := make([]store.ThsDailyRow, 0, len(dates))
	for _, d := range dates {
		rows = append(rows, store.ThsDailyRow{
			TsCode: "600519.SH", TradeDate: d,
			Open: 100, High: 101, Low: 99, Close: 100, Vol: 1000, Amount: 100000,
		})
	}
	testutil.SeedThsAdjFixture(t, db, rows, nil, "adj-quality-gen-001")
	// 给第二只股票插入日线但不重建因子/meta ⇒ 读侧缺因子 fail-closed 计入坏复权股。
	if _, err := db.UpsertThsDailyRows([]store.ThsDailyRow{{
		TsCode: "000001.SZ", TradeDate: "20240102",
		Open: 10, High: 11, Low: 9, Close: 10, Vol: 100, Amount: 1000,
	}}); err != nil {
		t.Fatalf("seed bad stock: %v", err)
	}
	stats := CheckPanelAssemblyQuality(db, []string{"600519.SH", "000001.SZ"}, "20240102", "20240104")
	if stats.Total != 2 || stats.Built != 1 || stats.BadAdjStocks != 1 {
		t.Fatalf("质量统计不符: %+v", stats)
	}
	if len(stats.BadCodes) != 1 || stats.BadCodes[0] != "000001.SZ" {
		t.Fatalf("坏复权码不符: %+v", stats.BadCodes)
	}
	snap, err := db.AdjQualitySnapshot("20240104")
	if err != nil {
		t.Fatalf("AdjQualitySnapshot: %v", err)
	}
	if snap.SchemaVersion != "adj-quality/v1" || snap.HistoryVersion != "adj-quality-gen-001" {
		t.Fatalf("快照头部不符: %+v", snap)
	}
	if _, ok := snap.DataLagTradingDays["ths_daily"]; !ok {
		t.Fatalf("快照缺少 ths_daily 滞后读数: %+v", snap.DataLagTradingDays)
	}
}

// TestReverseExtensionSmallSampleWinsor 小样本（len(day)<20）不截尾，clamp 恒等；
// 20 只及以上才产出有限分位并真正夹取极端值。
func TestReverseExtensionSmallSampleWinsor(t *testing.T) {
	mkDay := func(n int) []dayRet {
		out := make([]dayRet, 0, n)
		for i := 0; i < n; i++ {
			r := float64(i) / 1000.0
			if i == n-1 {
				r = 9.9 // 极端离群
			}
			out = append(out, dayRet{code: fmt.Sprintf("%06d.SZ", i+1), r: r})
		}
		return out
	}
	lo, hi := winsorizeDayReturns(mkDay(19))
	if !math.IsInf(lo, -1) || !math.IsInf(hi, 1) {
		t.Fatalf("小样本(<20)不应截尾: lo=%v hi=%v", lo, hi)
	}
	if clampDayRet(9.9, lo, hi) != 9.9 {
		t.Fatalf("小样本 clamp 应恒等")
	}
	lo, hi = winsorizeDayReturns(mkDay(20))
	if math.IsInf(lo, 0) || math.IsInf(hi, 0) || math.IsNaN(hi) {
		t.Fatalf("20 只应产出有限分位: lo=%v hi=%v", lo, hi)
	}
	if clampDayRet(1e9, lo, hi) != hi || clampDayRet(-1e9, lo, hi) != lo {
		t.Fatalf("clamp 应夹到 [%v,%v]", lo, hi)
	}
	// 201 只时 99.5% 分位落在倒数第二个而非末位离群值 ⇒ 极端值必须被压低。
	lo, hi = winsorizeDayReturns(mkDay(201))
	if got := clampDayRet(9.9, lo, hi); got >= 9.9 || got < lo || got > hi {
		t.Fatalf("极端离群应被夹入 [%v,%v], got %v", lo, hi, got)
	}
}

// TestAdjQualityBadStockIsolated 造 1 只坏复权股：BuildPanelsWithStats 隔离并计数、
// 坏股不进面板；DiscoverFactorsWindowed 结果 GenBadAdjStocks>=1 且 Reason 含
// 反推数据质量不足；HfqBars 直接对该坏股返回 *store.ThsAdjSanityError。
func TestAdjQualityBadStockIsolated(t *testing.T) {
	db := seedWindowDB(t)
	// 新增一只"坏复权"股（有日线、无因子/adj meta）：不破坏原有 6 只有效股的横截面。
	const badCode = "999999.SZ"
	if _, err := db.InsertRows("stocks", []string{"ts_code", "name", "industry"}, []map[string]any{
		{"ts_code": badCode, "name": "坏股", "industry": "测试"},
	}); err != nil {
		t.Fatalf("seed bad stock: %v", err)
	}
	if _, err := db.UpsertThsDailyRows([]store.ThsDailyRow{{
		TsCode: badCode, TradeDate: "20230105",
		Open: 10, High: 11, Low: 9, Close: 10, Vol: 1000, Amount: 10000,
	}}); err != nil {
		t.Fatalf("seed bad row: %v", err)
	}
	codes, err := db.StockCodes()
	if err != nil || len(codes) < 2 {
		t.Fatalf("StockCodes: %v len=%d", err, len(codes))
	}
	start, end := "20230101", datesEnd(db)
	var adjErr *store.ThsAdjSanityError
	if _, err := db.HfqBars(badCode, start, end); err == nil || (!errors.Is(err, store.ErrAdjMissing) && !errors.As(err, &adjErr)) {
		t.Fatalf("坏股 HfqBars 应 fail-closed (ErrAdjMissing/*ThsAdjSanityError), got %v", err)
	}
	mp := LoadPanels(db, start, end)
	panels, stats, err := BuildPanelsWithStats(db, codes, start, end, factor.All(), mp)
	if err != nil {
		t.Fatalf("BuildPanelsWithStats: %v", err)
	}
	if stats.Total != len(codes) || stats.Built != len(codes)-1 || stats.BadAdjStocks != 1 {
		t.Fatalf("质量统计不符: %+v", stats)
	}
	if len(stats.BadCodes) != 1 || stats.BadCodes[0] != badCode {
		t.Fatalf("坏码不符: %v", stats.BadCodes)
	}
	for _, p := range panels {
		if p.Code == badCode {
			t.Fatalf("坏股 %s 不应进入面板", badCode)
		}
	}
	opts := DiscoverOpts{
		Factors: []string{"Mom20", "STO20", "Brk20", "RSI14", "AtrRatio14"},
		Horizon: 5, MinStocks: 3, MaxFactors: 4, SplitPct: 0.7, MinIR: 0.1, MinDays: 5,
	}
	res := DiscoverFactorsWindowed(db, codes, start, end, opts)
	if res.GenBadAdjStocks < 1 {
		t.Fatalf("GenBadAdjStocks=%d 应 >=1 (reason=%q)", res.GenBadAdjStocks, res.Reason)
	}
	if !strings.Contains(res.Reason, "反推数据质量不足") {
		t.Fatalf("Reason 应包含质量不足标注: %q", res.Reason)
	}
}

// TestManifestIncludesDataVersions 清单必须带 ths_daily 版本号；缺版本/缺口径时写
// ManifestWarnings 而不是静默省略。
func TestManifestIncludesDataVersions(t *testing.T) {
	basis, err := NewAdjBasis(AdjBaselineVersion, "dv-20261226-001", "abcdef0123456789")
	if err != nil {
		t.Fatalf("NewAdjBasis: %v", err)
	}
	in := ManifestInput{
		RunID:         "run-20261226-001",
		CreatedAt:     time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC),
		CodeCommit:    "deadbeef",
		Config:        map[string]any{"max_positions": 5},
		Dataset:       map[string]any{"range": "20250101-20261225"},
		FactorSet:     map[string]any{"factors": []string{"mom20"}},
		Seed:          7,
		AdjBasis:      basis,
		AdjTailSeq:    3,
		AdjAuditRunID: "audit-run-1",
		DataVersions:  map[string]string{"ths_daily": "dv-daily-20261226", "ths_adj_factor": basis.DataVersion},
	}
	m, err := BuildResearchRunManifest(in)
	if err != nil {
		t.Fatalf("BuildResearchRunManifest: %v", err)
	}
	if m.ThsDailyVersion != "dv-daily-20261226" {
		t.Fatalf("ThsDailyVersion=%q 期望 dv-daily-20261226", m.ThsDailyVersion)
	}
	if m.AdjBaseline != AdjBaselineVersion || m.AdjBasisTag != basis.Tag || m.AdjDataVersion != basis.DataVersion {
		t.Fatalf("口径字段不符: %+v", m)
	}
	if len(m.ManifestWarnings) != 0 {
		t.Fatalf("完整输入不应有告警: %v", m.ManifestWarnings)
	}
	// 缺数据版本与口径 ⇒ 告警显式登记。
	bad, err := BuildResearchRunManifest(ManifestInput{RunID: "run-bad", CreatedAt: in.CreatedAt})
	if err != nil {
		t.Fatalf("BuildResearchRunManifest bad: %v", err)
	}
	joined := strings.Join(bad.ManifestWarnings, ",")
	for _, want := range []string{"adj_basis_missing", "adj_audit_run_id_missing", "ths_daily_version_missing"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺告警 %s: %v", want, bad.ManifestWarnings)
		}
	}
}
