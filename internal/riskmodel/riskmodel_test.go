// riskmodel_test.go §TQ-RISKMODEL（2026-12-30）：协方差收缩/非线性市值正交/压力混合/CVaR/只读边界。
package riskmodel

import (
	"encoding/json"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/factor"
)

// TestShrinkageCovariancePSD：共线病态因子收益经 OAS 收缩后对称、对角>0、Cholesky 成功；
// 样本不足时 unavailable；未收缩的原样本协方差 Cholesky 失败（证明收缩真的起作用）。
func TestShrinkageCovariancePSD(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	rows := make([][]float64, 0, 80)
	for i := 0; i < 80; i++ {
		a := rng.NormFloat64()
		rows = append(rows, []float64{a, 2 * a}) // 完全共线
	}
	// 原样本协方差（未收缩）秩 1，Cholesky 必须失败。
	mean := [2]float64{}
	for _, r := range rows {
		mean[0] += r[0]
		mean[1] += r[1]
	}
	mean[0] /= 80
	mean[1] /= 80
	var s00, s01, s11 float64
	for _, r := range rows {
		d0, d1 := r[0]-mean[0], r[1]-mean[1]
		s00 += d0 * d0
		s01 += d0 * d1
		s11 += d1 * d1
	}
	raw := [][]float64{{s00 / 79, s01 / 79}, {s01 / 79, s11 / 79}}
	if _, ok := Cholesky(raw); ok {
		t.Fatal("病态共线原样本协方差不应通过 Cholesky（否则本用例失去意义）")
	}
	cov, ok := EstimateFactorCovariance(rows, 60)
	if !ok {
		t.Fatal("OAS 收缩后应可用")
	}
	if cov.Shrinkage <= 0 || cov.Shrinkage > 1 {
		t.Fatalf("收缩强度应在 (0,1]: %v", cov.Shrinkage)
	}
	for i := range cov.Matrix {
		if cov.Matrix[i][i] <= 0 {
			t.Fatalf("收缩后对角必须 >0: %v", cov.Matrix[i][i])
		}
		for j := range cov.Matrix[i] {
			if math.Abs(cov.Matrix[i][j]-cov.Matrix[j][i]) > 1e-12 {
				t.Fatalf("收缩后矩阵必须对称: %v vs %v", cov.Matrix[i][j], cov.Matrix[j][i])
			}
		}
	}
	if _, ok := Cholesky(cov.Matrix); !ok {
		t.Fatal("收缩后矩阵应正定（Cholesky 成功）")
	}
	if _, ok := EstimateFactorCovariance(rows[:40], 60); ok {
		t.Fatal("样本 <60 必须 unavailable")
	}
}

// TestNonlinearSizeOrthogonal：逐日横截面 OLS 去 Size 与常数后，合成残差与 Size 的 |ρ|<1e-6。
func TestNonlinearSizeOrthogonal(t *testing.T) {
	sizes := []float64{1.2, 2.5, 3.1, 4.8, 5.5, 6.2, 7.9, 8.4}
	resid := ResidualizeNonlinear(sizes)
	if len(resid) != len(sizes) {
		t.Fatalf("长度不符")
	}
	var mx, my float64
	for i := range sizes {
		if math.IsNaN(resid[i]) {
			t.Fatalf("有效输入残差不应 NaN: %v", resid)
		}
		mx += sizes[i]
		my += resid[i]
	}
	mx /= float64(len(sizes))
	my /= float64(len(sizes))
	var cov, vx, vy float64
	for i := range sizes {
		dx, dy := sizes[i]-mx, resid[i]-my
		cov += dx * dy
		vx += dx * dx
		vy += dy * dy
	}
	rho := cov / math.Sqrt(vx*vy)
	if math.Abs(rho) >= 1e-6 {
		t.Fatalf("非线性市值残差须与 Size 正交: rho=%v", rho)
	}
	std := NonlinearSizeStandardized(sizes)
	var sxc, sxv float64
	var sx, sy float64
	for i := range sizes {
		sx += std[i]
		sy += sizes[i]
	}
	sx /= float64(len(sizes))
	sy /= float64(len(sizes))
	for i := range sizes {
		dx, dy := sizes[i]-sy, std[i]-sx
		sxc += dx * dy
		sxv += dx * dx
	}
	var syv float64
	for i := range sizes {
		dy := std[i] - sx
		syv += dy * dy
	}
	if math.Abs(sxc/math.Sqrt(sxv*syv)) >= 1e-6 {
		t.Fatalf("标准化后残差仍应与 Size 正交")
	}
	withNaN := append([]float64{math.NaN()}, sizes...)
	r2 := ResidualizeNonlinear(withNaN)
	if !math.IsNaN(r2[0]) {
		t.Fatal("NaN Size 必须保持 NaN（不补 0）")
	}
}

// TestStressMixPSD：非 PSD 压力协方差投影后与日常协方差混合仍 PSD；非法 w/维度返回 false。
func TestStressMixPSD(t *testing.T) {
	daily := [][]float64{{0.04, 0.01}, {0.01, 0.03}}
	stress := [][]float64{{1, 2}, {2, 1}} // 非 PSD（特征值 3, -1）
	if IsPSD(stress) {
		t.Fatal("夹具 stress 应非 PSD")
	}
	mix, ok := StressMix(daily, stress, 0.5)
	if !ok {
		t.Fatal("StressMix 应成功")
	}
	if !IsPSD(mix) {
		t.Fatalf("混合后必须 PSD: %v", mix)
	}
	if _, ok := StressMix(daily, stress, 1.5); ok {
		t.Fatal("w>1 必须 false")
	}
	if _, ok := StressMix(daily, [][]float64{{1}}, 0.5); ok {
		t.Fatal("维度不符必须 false")
	}
}

// TestStressScenarioLossWorsensTargetedPortfolio：正 Size³/低流动性组合在 2024.2 stress 下损失
// 严格大于 base（base=0）。
func TestStressScenarioLossWorsensTargetedPortfolio(t *testing.T) {
	weights := []float64{0.6, 0.4}
	exps := []Exposure{
		{Size: -1.0, NonlinearSize: 1.5, Liquidity: -1.0, Volatility: 0.2, Momentum: 0.1, Beta: 1.0},
		{Size: -0.5, NonlinearSize: 1.2, Liquidity: -0.8, Volatility: 0.3, Momentum: 0.0, Beta: 0.9},
	}
	base, ok := ScenarioPnL(weights, exps, "base")
	if !ok || base != 0 {
		t.Fatalf("base 应为 0: %v ok=%v", base, ok)
	}
	loss, ok := ScenarioPnL(weights, exps, "2024.2 微盘")
	if !ok {
		t.Fatal("2024.2 情景应可算")
	}
	if !(loss < base) {
		t.Fatalf("定向组合 stress 损失应更差: loss=%v base=%v", loss, base)
	}
	// 暴露 NaN 必须 false（不补 0）。
	bad := []Exposure{{Size: math.NaN()}}
	if _, ok := ScenarioPnL([]float64{1}, bad, "2024.2 微盘"); ok {
		t.Fatal("NaN 暴露应 false")
	}
}

// TestCVaR95Requires252Observations：251 日返回 unavailable；252 日按最差 5% 日收益算经验 CVaR95；
// NaN 缺失不计入样本（251 有效 + NaN 仍 unavailable）。
func TestCVaR95Requires252Observations(t *testing.T) {
	mk := func(n int) []float64 {
		out := make([]float64, n)
		for i := 0; i < n; i++ {
			out[i] = float64(i-n) / 1000.0 // 最差为 -n/1000
		}
		return out
	}
	if _, ok := CVaR95(mk(251)); ok {
		t.Fatal("251 日必须 unavailable")
	}
	rets := mk(252)
	got, ok := CVaR95(rets)
	if !ok {
		t.Fatal("252 日应可用")
	}
	sorted := append([]float64(nil), rets...)
	// 手工计算最差 ceil(5%*252)=13 个均值
	k := int(math.Ceil(0.05 * 252))
	sum := 0.0
	for i := 0; i < k; i++ {
		minIdx := i
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j] < sorted[minIdx] {
				minIdx = j
			}
		}
		sorted[i], sorted[minIdx] = sorted[minIdx], sorted[i]
		sum += sorted[i]
	}
	want := sum / float64(k)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("CVaR95=%v 期望 %v", got, want)
	}
	withNaN := append(mk(251), math.NaN())
	if _, ok := CVaR95(withNaN); ok {
		t.Fatal("NaN 不计入样本，251 有效必须 unavailable")
	}
	withNaN2 := append(mk(252), math.NaN())
	got2, ok2 := CVaR95(withNaN2)
	if !ok2 || math.Abs(got2-want) > 1e-12 {
		t.Fatal("NaN 不得补 0 稀释尾部")
	}
}

// TestRiskReportNeverTouchesOrderPath：静态代码锁 internal/riskmodel/ 不含下单调用；
// 且 risk/gate.go 的既有判定行保留。
func TestRiskReportNeverTouchesOrderPath(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatalf("read %s: %v", f.Name(), err)
		}
		s := string(raw)
		for _, banned := range []string{"CheckLiveOrder(", "placeOrder(", "Executor"} {
			if strings.Contains(s, banned) {
				t.Fatalf("riskmodel 非测试文件 %s 不得包含 %q", f.Name(), banned)
			}
		}
	}
	gate, err := os.ReadFile(filepath.Join("..", "risk", "gate.go"))
	if err != nil {
		t.Fatalf("read risk/gate.go: %v", err)
	}
	gs := string(gate)
	for _, want := range []string{"CheckLiveOrder(", "GateConcentration"} {
		if !strings.Contains(gs, want) {
			t.Fatalf("risk/gate.go 既有判定行缺失: %s", want)
		}
	}
	// reports 构建函数亦不得被引擎下单路径调用（静态：仅本包与 cmd/research 使用）。
	rep, _ := os.ReadFile("report.go")
	if strings.Contains(string(rep), "PlaceOrder(") {
		t.Fatal("report.go 不得含 PlaceOrder")
	}
}

// TestRiskModelMissingNaNNotZero：停牌/缺失收益不计入样本而非补 0；缺数保持 nil（不写 0）。
func TestRiskModelMissingNaNNotZero(t *testing.T) {
	// 1) 缺失价格 ⇒ Volatility NaN（不补 0）。
	s := factor.StockSeries{
		Dates:      []string{"2026-12-01", "2026-12-02", "2026-12-03"},
		CloseHfq:   []float64{10, math.NaN(), 11},
		CloseRaw:   []float64{10, math.NaN(), 11},
		Amount:     []float64{math.NaN(), 0, math.NaN()},
		TotalShare: []float64{math.NaN(), math.NaN(), math.NaN()},
	}
	e := ComputeExposure(s, nil, nil)
	if !math.IsNaN(e.Volatility) || !math.IsNaN(e.Liquidity) || !math.IsNaN(e.Size) || !math.IsNaN(e.Momentum) {
		t.Fatalf("缺失数据必须 NaN 而非 0: %+v", e)
	}
	// 2) 含 NaN 的因子收益行整行丢弃，不补 0（Samples 只计完整行）。
	rng := rand.New(rand.NewSource(11))
	rows := make([][]float64, 0, 61)
	for i := 0; i < 60; i++ {
		rows = append(rows, []float64{rng.NormFloat64(), rng.NormFloat64()})
	}
	rows = append(rows, []float64{math.NaN(), 1.0})
	cov, ok := EstimateFactorCovariance(rows, 60)
	if !ok || cov.Samples != 60 {
		t.Fatalf("NaN 行必须整行丢弃而非补 0: ok=%v samples=%d", ok, cov.Samples)
	}
	// 3) 残差方差 NaN ⇒ AssetCovariance false（不写 0）。
	if _, ok := AssetCovariance([][]float64{{1, 0}}, cov.Matrix, []float64{math.NaN()}, 1e-6); ok {
		t.Fatal("NaN 残差方差必须 false")
	}
	// 4) 空输入报告：缺数字段 nil，JSON 不出现 0 冒充。
	rep := BuildReport(ReportInput{TradeDate: "20261230", UserID: "u_missing"})
	if rep.Available || rep.PredVol != nil || rep.CVaR95 != nil || rep.ScenarioLoss2024_2 != nil || rep.Coverage != nil {
		t.Fatalf("缺样本字段必须 nil/absent: %+v", rep)
	}
	raw, _ := json.Marshal(rep)
	for _, banned := range []string{`"pred_vol":0`, `"cvar95":0`, `"coverage":0`, `"scenario_loss_2024_2":0`} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("缺数不得序列化 0: %s", raw)
		}
	}
	if !strings.Contains(string(raw), "样本不足") {
		t.Fatalf("缺样本应显式标注: %s", raw)
	}
	// 5) 停牌日收益缺失不补 0：ComputeExposure 跳过缺失对后有效样本不足仍 NaN。
	s2 := factor.StockSeries{
		Dates:    []string{"d1", "d2", "d3", "d4"},
		CloseHfq: []float64{10, math.NaN(), math.NaN(), 11},
	}
	if v := ComputeExposure(s2, nil, nil).Volatility; !math.IsNaN(v) {
		t.Fatalf("仅 2 个有效相邻对不应产出波动率: %v", v)
	}
}
