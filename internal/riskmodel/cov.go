// cov.go §TQ-RISKMODEL（2026-12-30）：多因子协方差（OAS 收缩）与资产协方差组装。
//
// 明确多因子模型：日截面回归得因子收益 f_t，OAS 闭式估计 Ω_f；D_i=max(var(ε_i), floor)；
// Σ_asset = B Ω_f Bᵀ + diag(D)。样本不足 / 缺失 / 非正定一律 available=false，
// 绝不自动退回单位阵或全 0。English: OAS-shrunk factor covariance + asset covariance assembly.
package riskmodel

import "math"

// MinCovObs 因子协方差最小样本日数（60 日）。
const MinCovObs = 60

// FactorCov 收缩后的因子协方差。
type FactorCov struct {
	Dim       int         `json:"dim"`
	Samples   int         `json:"samples"`
	Shrinkage float64     `json:"shrinkage"`
	Mean      []float64   `json:"mean"`
	Matrix    [][]float64 `json:"matrix"`
}

// EstimateFactorCovariance 用 OAS（Oracle Approximating Shrinkage）闭式估计因子协方差。
// 含 NaN 的样本行整个丢弃（不补 0）；有效样本 < minObs（<=0 时用 MinCovObs）⇒ false。
// 输出对称、对角>0、通过 Cholesky 正定校验。
func EstimateFactorCovariance(returns [][]float64, minObs int) (FactorCov, bool) {
	if minObs <= 0 {
		minObs = MinCovObs
	}
	if len(returns) == 0 {
		return FactorCov{}, false
	}
	dim := len(returns[0])
	if dim <= 0 {
		return FactorCov{}, false
	}
	var rows [][]float64
	for _, r := range returns {
		if len(r) != dim {
			return FactorCov{}, false
		}
		ok := true
		for _, v := range r {
			if !finite(v) {
				ok = false
				break
			}
		}
		if ok {
			rows = append(rows, r)
		}
	}
	n := len(rows)
	if n < minObs || n < 2 {
		return FactorCov{}, false
	}
	mean := make([]float64, dim)
	for _, r := range rows {
		for j := 0; j < dim; j++ {
			mean[j] += r[j]
		}
	}
	for j := range mean {
		mean[j] /= float64(n)
	}
	// 样本协方差（无偏 n-1）。
	S := make([][]float64, dim)
	for i := range S {
		S[i] = make([]float64, dim)
	}
	for _, r := range rows {
		for i := 0; i < dim; i++ {
			di := r[i] - mean[i]
			for j := 0; j < dim; j++ {
				S[i][j] += di * (r[j] - mean[j])
			}
		}
	}
	denS := float64(n - 1)
	for i := 0; i < dim; i++ {
		for j := 0; j < dim; j++ {
			S[i][j] /= denS
		}
	}
	// OAS 收缩强度。
	p := float64(dim)
	trS, trS2 := 0.0, 0.0
	for i := 0; i < dim; i++ {
		trS += S[i][i]
		for j := 0; j < dim; j++ {
			trS2 += S[i][j] * S[i][j]
		}
	}
	if trS <= 0 || math.IsNaN(trS) {
		return FactorCov{}, false
	}
	mu := trS / p
	num := (1-2/p)*trS2 + trS*trS
	den := (float64(n) + 1 - 2/p) * (trS2 - trS*trS/p)
	alpha := 1.0
	if den > 1e-18 && finite(num) && finite(den) {
		alpha = num / den
		if alpha < 0 {
			alpha = 0
		}
		if alpha > 1 {
			alpha = 1
		}
	}
	sigma := make([][]float64, dim)
	for i := range sigma {
		sigma[i] = make([]float64, dim)
		for j := range sigma[i] {
			sigma[i][j] = (1 - alpha) * S[i][j]
			if i == j {
				sigma[i][j] += alpha * mu
			}
		}
	}
	// OAS 理论保证正定，但数值尾部仍需校验；失败直接 unavailable（不兜底）。
	if _, ok := Cholesky(sigma); !ok {
		return FactorCov{}, false
	}
	return FactorCov{
		Dim: dim, Samples: n, Shrinkage: alpha, Mean: mean, Matrix: sigma,
	}, true
}

// Cholesky 下三角 Cholesky 分解；对称且严格正定返回 true（对角阈值 1e-12）。
func Cholesky(m [][]float64) ([][]float64, bool) {
	n := len(m)
	if n == 0 {
		return nil, false
	}
	for i := 0; i < n; i++ {
		if len(m[i]) != n {
			return nil, false
		}
	}
	L := make([][]float64, n)
	for i := range L {
		L[i] = make([]float64, n)
	}
	for i := 0; i < n; i++ {
		for j := 0; j <= i; j++ {
			sum := m[i][j]
			if !finite(sum) {
				return nil, false
			}
			if math.Abs(m[i][j]-m[j][i]) > 1e-9*(1+math.Abs(m[i][j])) {
				return nil, false
			}
			for k := 0; k < j; k++ {
				sum -= L[i][k] * L[j][k]
			}
			if i == j {
				if sum <= 1e-12 || !finite(sum) {
					return nil, false
				}
				L[i][j] = math.Sqrt(sum)
			} else {
				L[i][j] = sum / L[j][j]
			}
		}
	}
	return L, true
}

// AssetCovariance 组装资产协方差 Σ = B Ω Bᵀ + diag(D)，D_i=max(var(ε_i), floor)。
// floor<=0 视为未标定 ⇒ false；B/omega 含 NaN 或非正定 ⇒ false（不自动兜底）。
func AssetCovariance(B [][]float64, omega [][]float64, residVar []float64, floor float64) ([][]float64, bool) {
	if len(B) == 0 || floor <= 0 || !finite(floor) {
		return nil, false
	}
	k := len(omega)
	if k == 0 || len(residVar) != len(B) {
		return nil, false
	}
	for i := range omega {
		if len(omega[i]) != k {
			return nil, false
		}
		for _, v := range omega[i] {
			if !finite(v) {
				return nil, false
			}
		}
	}
	// 校验 omega 正定。
	if _, ok := Cholesky(omega); !ok {
		return nil, false
	}
	n := len(B)
	for i := range B {
		if len(B[i]) != k {
			return nil, false
		}
		for _, v := range B[i] {
			if !finite(v) {
				return nil, false
			}
		}
		if !finite(residVar[i]) {
			return nil, false
		}
	}
	sigma := make([][]float64, n)
	for i := range sigma {
		sigma[i] = make([]float64, n)
	}
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			s := 0.0
			for a := 0; a < k; a++ {
				for b := 0; b < k; b++ {
					s += B[i][a] * omega[a][b] * B[j][b]
				}
			}
			sigma[i][j] = s
		}
		d := residVar[i]
		if d < floor {
			d = floor
		}
		sigma[i][i] += d
	}
	if _, ok := Cholesky(sigma); !ok {
		return nil, false
	}
	return sigma, true
}
