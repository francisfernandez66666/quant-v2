// stress.go §TQ-RISKMODEL（2026-12-30）：协方差凸混合、PSD 投影、固定情景损失与经验 CVaR95。
//
// Σ_mix=(1-w)Σ_daily+wΣ_stress 仅用于预测协方差/TE；stress 协方差先经 PSD 投影。
// 固定情景参数为待评审默认值（只读报告），CVaR95 独立用滚动历史组合日收益经验尾部
// （至少 252 个有效观测）计算。English: covariance convex mix, PSD projection, fixed scenario
// PnL and empirical CVaR95 (>=252 valid returns; missing returns excluded, never zero-filled).
package riskmodel

import (
	"math"
	"sort"
)

// Scenario 固定压力情景（shock 为因子收益冲击）。
type Scenario struct {
	Name   string             `json:"name"`
	Shocks map[string]float64 `json:"shocks"`
}

// StressScenarios 三情景默认参数（待评审，不冒称 CVaR）。
var StressScenarios = []Scenario{
	{Name: "2024.2 微盘", Shocks: map[string]float64{
		"nonlinear_size": -0.08, "liquidity": 0.06, "size": -0.02,
	}},
	{Name: "2026.7 共振", Shocks: map[string]float64{
		"size": -0.05, "momentum": -0.07, "volatility": 0.06, "beta": -0.04,
	}},
	{Name: "2024.8.5 去杠杆", Shocks: map[string]float64{
		"beta": -0.09, "volatility": 0.08, "liquidity": 0.07, "momentum": -0.05,
	}},
}

// ScenarioByName 按名称取情景。
func ScenarioByName(name string) (Scenario, bool) {
	for _, s := range StressScenarios {
		if s.Name == name {
			return s, true
		}
	}
	return Scenario{}, false
}

// ScenarioPnL 计算组合在指定情景下的因子冲击 PnL（权重×暴露×shock）。
// 情景 "base" 返回 0（无冲击基线）；权重长度不匹配/任一暴露 NaN/未知情景 ⇒ false（不补 0）。
func ScenarioPnL(weights []float64, exps []Exposure, scenarioName string) (float64, bool) {
	if scenarioName == "base" {
		if len(weights) != len(exps) {
			return 0, false
		}
		return 0, true
	}
	sc, ok := ScenarioByName(scenarioName)
	if !ok || len(weights) != len(exps) {
		return 0, false
	}
	pnl := 0.0
	for i, w := range weights {
		if !finite(w) {
			return 0, false
		}
		vals := exps[i].Values()
		shock := 0.0
		for fi, name := range FactorNames {
			v := vals[fi]
			if !finite(v) {
				return 0, false
			}
			shock += v * sc.Shocks[name]
		}
		pnl += w * shock
	}
	if !finite(pnl) {
		return 0, false
	}
	return pnl, true
}

// CVaR95 经验尾部均值：有效组合日收益至少 252 个；缺失（NaN/Inf）不计入样本而非补 0。
// 升序排序后取最差 ceil(5%×N) 个收益的均值（负值=尾部亏损）。不足 252 返回 false。
func CVaR95(returns []float64) (float64, bool) {
	valid := make([]float64, 0, len(returns))
	for _, r := range returns {
		if finite(r) {
			valid = append(valid, r)
		}
	}
	if len(valid) < 252 {
		return 0, false
	}
	sort.Float64s(valid)
	n := len(valid)
	k := int(math.Ceil(0.05 * float64(n)))
	if k < 1 {
		k = 1
	}
	sum := 0.0
	for i := 0; i < k; i++ {
		sum += valid[i]
	}
	return sum / float64(k), true
}

// jacobiEigen 对称矩阵 Jacobi 特征分解（小维度足够）。
func jacobiEigen(a [][]float64) ([]float64, [][]float64, bool) {
	n := len(a)
	if n == 0 {
		return nil, nil, false
	}
	A := make([][]float64, n)
	V := make([][]float64, n)
	for i := 0; i < n; i++ {
		if len(a[i]) != n {
			return nil, nil, false
		}
		A[i] = make([]float64, n)
		V[i] = make([]float64, n)
		for j := 0; j < n; j++ {
			A[i][j] = a[i][j]
			if !finite(A[i][j]) {
				return nil, nil, false
			}
			if i == j {
				V[i][j] = 1
			}
		}
	}
	// 对称化。
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			m := 0.5 * (A[i][j] + A[j][i])
			A[i][j], A[j][i] = m, m
		}
	}
	for sweep := 0; sweep < 100; sweep++ {
		off := 0.0
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				off += A[i][j] * A[i][j]
			}
		}
		if off < 1e-24 {
			break
		}
		for p := 0; p < n; p++ {
			for q := p + 1; q < n; q++ {
				if math.Abs(A[p][q]) < 1e-18 {
					continue
				}
				theta := 0.5 * math.Atan2(2*A[p][q], A[q][q]-A[p][p])
				c, s := math.Cos(theta), math.Sin(theta)
				for k := 0; k < n; k++ {
					akp, akq := A[k][p], A[k][q]
					A[k][p] = c*akp - s*akq
					A[k][q] = s*akp + c*akq
				}
				for k := 0; k < n; k++ {
					apk, aqk := A[p][k], A[q][k]
					A[p][k] = c*apk - s*aqk
					A[q][k] = s*apk + c*aqk
				}
				for k := 0; k < n; k++ {
					vkp, vkq := V[k][p], V[k][q]
					V[k][p] = c*vkp - s*vkq
					V[k][q] = s*vkp + c*vkq
				}
			}
		}
	}
	vals := make([]float64, n)
	for i := 0; i < n; i++ {
		vals[i] = A[i][i]
	}
	return vals, V, true
}

// PSDProject 对称化并投影到 PSD 锥（负特征值截断为 0）。非方阵/含 NaN ⇒ false。
func PSDProject(m [][]float64) ([][]float64, bool) {
	n := len(m)
	if n == 0 {
		return nil, false
	}
	for i := 0; i < n; i++ {
		if len(m[i]) != n {
			return nil, false
		}
	}
	sym := make([][]float64, n)
	for i := 0; i < n; i++ {
		sym[i] = make([]float64, n)
		for j := 0; j < n; j++ {
			sym[i][j] = 0.5 * (m[i][j] + m[j][i])
		}
	}
	vals, V, ok := jacobiEigen(sym)
	if !ok {
		return nil, false
	}
	out := make([][]float64, n)
	for i := range out {
		out[i] = make([]float64, n)
	}
	for k := 0; k < n; k++ {
		lam := vals[k]
		if lam < 0 || math.IsNaN(lam) {
			lam = 0
		}
		for i := 0; i < n; i++ {
			for j := 0; j < n; j++ {
				out[i][j] += lam * V[i][k] * V[j][k]
			}
		}
	}
	return out, true
}

// IsPSD 判断对称矩阵是否 PSD（特征值下界容忍 -1e-8×尺度）。
func IsPSD(m [][]float64) bool {
	n := len(m)
	if n == 0 {
		return false
	}
	for i := 0; i < n; i++ {
		if len(m[i]) != n {
			return false
		}
	}
	vals, _, ok := jacobiEigen(m)
	if !ok {
		return false
	}
	scale := 1.0
	for _, v := range vals {
		if math.Abs(v) > scale {
			scale = math.Abs(v)
		}
	}
	for _, v := range vals {
		if v < -1e-8*scale {
			return false
		}
	}
	return true
}

// StressMix 计算 Σ_mix=(1-w)Σ_daily+wΣ_stress；两侧与结果均投影到 PSD，w∉[0,1] 或维度不符 false。
func StressMix(daily, stress [][]float64, w float64) ([][]float64, bool) {
	if !finite(w) || w < 0 || w > 1 {
		return nil, false
	}
	n := len(daily)
	if n == 0 || len(stress) != n {
		return nil, false
	}
	dp, ok := PSDProject(daily)
	if !ok {
		return nil, false
	}
	sp, ok := PSDProject(stress)
	if !ok {
		return nil, false
	}
	mix := make([][]float64, n)
	for i := range mix {
		mix[i] = make([]float64, n)
		for j := range mix[i] {
			mix[i][j] = (1-w)*dp[i][j] + w*sp[i][j]
		}
	}
	out, ok := PSDProject(mix)
	if !ok {
		return nil, false
	}
	return out, true
}
