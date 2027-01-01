// chain_robust_test.go §GEN-ROBUST / §ADJ-DYN-BASIS / §EXEC-MODEL 的 B4 全链路回归测试。
// English: full-chain backtest regression tests for robustness diagnostics, dynamic
// adjustment basis fail-closed behavior and isolated bad-adjustment reporting.
package backtest

import (
	"errors"
	"strings"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// corruptStockAdj 给某只股票追加一条未重建因子的日线，令其 meta 行数与实际行数不一致，
// 从而在 HfqBars 读侧触发 fail-closed 坏复权判定。
// English: appends an un-rebuilt daily row for a stock so its meta row count mismatches the
// actual row count, triggering fail-closed bad-adjustment detection in HfqBars.
func corruptStockAdj(t *testing.T, db *store.DB, code string) {
	t.Helper()
	if _, err := db.UpsertThsDailyRows([]store.ThsDailyRow{{
		TsCode: code, TradeDate: "20230120",
		Open: 10, High: 10, Low: 10, Close: 10, Vol: 1000, Amount: 10000,
	}}); err != nil {
		t.Fatalf("corrupt %s: %v", code, err)
	}
}

// TestRunChainAdjFailureIsolatedAndReported 单只坏复权股被隔离而不拖垮整窗；
// 全行业成分均坏时事件被跳过并计入 SkippedEventsBadAdj。
func TestRunChainAdjFailureIsolatedAndReported(t *testing.T) {
	db := seedBT(t)
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	opts.Horizons = []int{1, 5}

	// 只污染一只芯片股：其余股票仍能正常选股。
	corruptStockAdj(t, db, "300006.SZ")
	opts.AllowNonPIT = true
	rep1, err := Run(db, opts)
	if err != nil {
		t.Fatalf("首轮回测失败: %v", err)
	}
	if rep1.BadAdjStocks == 0 {
		t.Fatal("应报告坏复权股")
	}
	if !containsStr(rep1.BadAdjCodes, "300006.SZ") {
		t.Fatalf("坏复权码缺少 300006.SZ: %v", rep1.BadAdjCodes)
	}
	if rep1.TotalPicks == 0 {
		t.Fatal("单只坏复权股不应令整窗无选股")
	}

	// 污染剩余全部芯片成分：该行业事件均应无选股并计入 SkippedEventsBadAdj。
	for _, c := range []string{"300001.SZ", "300002.SZ", "300003.SZ", "300004.SZ", "300005.SZ"} {
		corruptStockAdj(t, db, c)
	}
	opts.AllowNonPIT = true
	rep2, err := Run(db, opts)
	if err != nil {
		t.Fatalf("次轮回测失败: %v", err)
	}
	if rep2.SkippedEventsBadAdj == 0 {
		t.Fatalf("全行业坏复权事件应计入 SkippedEventsBadAdj: %+v", rep2.Events)
	}
}

// TestSummarizeDiagnostics 稳健诊断：中位数、10% 截尾（n>=20 才启用）、正比例、
// 头部贡献与最大事件字段；主 MeanExcess 原样透传。
func TestSummarizeDiagnostics(t *testing.T) {
	var vals []HorizonEventPoint
	for i := 1; i <= 25; i++ {
		vals = append(vals, HorizonEventPoint{
			Value:    float64(i) * 0.01,
			Date:     "202301" + string(rune('A'+i%20)),
			Industry: "行业A",
		})
	}
	d := SummarizeHorizonDiagnostics(vals, 0.13)
	if d.N != 25 || d.MeanExcess != 0.13 {
		t.Fatalf("N/MeanExcess 不符: %+v", d)
	}
	if d.MedianExcess != 0.13 {
		t.Fatalf("Median=%v 期望 0.13", d.MedianExcess)
	}
	if !d.TrimmedSet {
		t.Fatal("n>=20 必须启用截尾均值")
	}
	// 25 个值去两侧各 2 个后剩 21 个（0.03 .. 0.23），均值 0.13。
	if !almostEq(d.TrimmedExcess, 0.13) {
		t.Fatalf("TrimmedExcess=%v 期望 0.13", d.TrimmedExcess)
	}
	if !almostEq(d.PositiveRatio, 1) {
		t.Fatalf("PositiveRatio=%v 期望 1", d.PositiveRatio)
	}
	if d.MaxEventExcess != 0.25 || d.MaxEventIndustry != "行业A" {
		t.Fatalf("最大事件字段不符: %+v", d)
	}
	sum := 0.0
	for i := 1; i <= 25; i++ {
		sum += float64(i) * 0.01
	}
	if !almostEq(d.Top1Contribution, 0.25/sum) || !almostEq(d.Top3Contribution, (0.25+0.24+0.23)/sum) {
		t.Fatalf("头部贡献不符: top1=%v top3=%v", d.Top1Contribution, d.Top3Contribution)
	}
	small := SummarizeHorizonDiagnostics(vals[:10], 0.055)
	if small.TrimmedSet || small.TrimmedExcess != 0 {
		t.Fatalf("n<20 不应启用截尾: %+v", small)
	}
}

// TestRunChainManifestCarriesDataVersions 报告清单必须带动态口径、审计 run id 与
// ths_daily/ths_adj_factor 数据版本，且缺项写 ManifestWarnings 显式暴露。
func TestRunChainManifestCarriesDataVersions(t *testing.T) {
	db := seedBT(t)
	if err := db.UpsertDataVersion(store.DataVersion{
		Scope: "ths_daily", Version: "ths-daily-bt-001",
		BuiltAt: "2026-12-26 00:00:00", RowCount: 14,
	}); err != nil {
		t.Fatalf("seed ths_daily data version: %v", err)
	}
	arep, err := db.AuditThsAdjFactor(nil, "", "", store.AdjSanityTolerance)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	// 合成夹具的 daily 行缺 pct_chg/pre_close 会令审计判 warn；此处模拟正式 full ok 审计留档。
	arep.UnverifiedRows = 0
	arep.Verdict = "ok"
	if _, err := db.RecordAuditRun(arep, "full"); err != nil {
		t.Fatalf("record audit: %v", err)
	}
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.Rule.TopK, opts.Rule.MinStocks = 2, 3
	opts.Horizons = []int{1, 5}
	opts.AllowNonPIT = true
	rep, err := Run(db, opts)
	if err != nil {
		t.Fatalf("回测失败: %v", err)
	}
	if rep.Manifest == nil {
		t.Fatal("报告缺少清单")
	}
	if rep.Manifest.ThsDailyVersion != "ths-daily-bt-001" {
		t.Fatalf("ThsDailyVersion=%q", rep.Manifest.ThsDailyVersion)
	}
	basis, err := research.ResolveAdjBasis(db)
	if err != nil {
		t.Fatalf("ResolveAdjBasis: %v", err)
	}
	if rep.Manifest.AdjBasisTag != basis.Tag || rep.Manifest.AdjBaseline != basis.Baseline || rep.Manifest.AdjDataVersion != basis.DataVersion {
		t.Fatalf("清单口径字段不符: %+v basis=%+v", rep.Manifest, basis)
	}
	if rep.AdjBasisTag != basis.Tag || rep.AdjDataVersion != basis.DataVersion {
		t.Fatalf("报告口径字段不符: %+v", rep)
	}
	// 该夹具显式走 legacy 非 PIT 路径（AllowNonPIT），清单必须显式带 pit_degraded 告警；
	// 其余输入完整性告警仍必须为 0（WQ4 / §493）。
	if len(rep.Manifest.ManifestWarnings) != 1 || rep.Manifest.ManifestWarnings[0] != "pit_degraded" {
		t.Fatalf("仅应保留 pit_degraded 告警: %v", rep.Manifest.ManifestWarnings)
	}
	if rep.Promotable || rep.PIT == nil || !rep.PIT.Degraded {
		t.Fatalf("legacy 非 PIT 跑批不得标可晋级: promotable=%v pit=%+v", rep.Promotable, rep.PIT)
	}
}

// TestRunChainFailsWhenAdjBasisUnavailable 空库（无 data_versions）时 B4 必须
// fail-closed 返回 ErrAdjBasisUnavailable，不得降级用静态串继续跑。
func TestRunChainFailsWhenAdjBasisUnavailable(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/empty.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	opts := DefaultOptions()
	opts.Start, opts.End = "20230103", "20230109"
	opts.AllowNonPIT = true
	_, err = Run(db, opts)
	if err == nil {
		t.Fatal("缺 data_versions 必须失败")
	}
	if !errors.Is(err, research.ErrAdjBasisUnavailable) {
		t.Fatalf("错误应含 ErrAdjBasisUnavailable: %v", err)
	}
	if strings.Contains(err.Error(), "无合成事件") {
		t.Fatalf("应先在口径解析处失败: %v", err)
	}
}

func containsStr(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func almostEq(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}
