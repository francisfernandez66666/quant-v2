// exposure.go §TQ-RISKMODEL（2026-12-30）：本地透明 6 风格暴露（非 Barra CNE6，6 近似暴露）。
//
// 6 个暴露：Size=ln(流通市值近似=CloseRaw×TotalShare)、NonlinearSize=Size³ 对 [1,Size] 横截面
// 回归残差后标准化、Liquidity=ln(ADV20)、Volatility=60d 日收益标准差、Momentum=过去 252→21 日
// 收益（231 日区间）、Beta=对指数 252 日回归。任一缺失/停牌一律 NaN 弃权，绝不填 0。
// English: transparent 6-factor exposure approximation (not Barra CNE6). Missing/suspended
// observations are NaN (abstain), never zero-filled.
package riskmodel

import (
	"math"

	"quant-trading-v2/internal/factor"
)

// NumFactors 暴露维度数（6）。
const NumFactors = 6

// FactorNames 因子名唯一顺序（与 Exposure.Values 对齐）。
var FactorNames = []string{
	"size", "nonlinear_size", "liquidity", "volatility", "momentum", "beta",
}

// Exposure 单只股票/组合的 6 风格暴露；NaN 表示缺失弃权。
type Exposure struct {
	Size          float64 `json:"size"`
	NonlinearSize float64 `json:"nonlinear_size"`
	Liquidity     float64 `json:"liquidity"`
	Volatility    float64 `json:"volatility"`
	Momentum      float64 `json:"momentum"`
	Beta          float64 `json:"beta"`
}

// Values 按 FactorNames 顺序返回暴露切片（NaN 原样保留）。
func (e Exposure) Values() []float64 {
	return []float64{e.Size, e.NonlinearSize, e.Liquidity, e.Volatility, e.Momentum, e.Beta}
}

// ExposureFromValues 按 FactorNames 顺序还原 Exposure。
func ExposureFromValues(v []float64) Exposure {
	get := func(i int) float64 {
		if i < len(v) {
			return v[i]
		}
		return math.NaN()
	}
	return Exposure{
		Size: get(0), NonlinearSize: get(1), Liquidity: get(2),
		Volatility: get(3), Momentum: get(4), Beta: get(5),
	}
}

func finitePositive(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && x > 0
}

func finite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0)
}

// ComputeExposure 从单票 StockSeries 与指数字段计算 6 暴露（NonlinearSize 需横截面，此处 NaN，
// 由 NonlinearSizeStandardized 统一填）。数据不足/缺失一律 NaN，不补 0。
func ComputeExposure(s factor.StockSeries, indexDates []string, indexClose []float64) Exposure {
	out := Exposure{
		Size: math.NaN(), NonlinearSize: math.NaN(), Liquidity: math.NaN(),
		Volatility: math.NaN(), Momentum: math.NaN(), Beta: math.NaN(),
	}
	n := len(s.Dates)
	if n == 0 {
		return out
	}
	// Size：最后一个 CloseRaw>0 且 TotalShare>0 同日有效的 ln(CloseRaw*TotalShare)。
	for i := n - 1; i >= 0; i-- {
		cr := sliceAt(s.CloseRaw, i)
		ts := sliceAt(s.TotalShare, i)
		if finitePositive(cr) && finitePositive(ts) {
			out.Size = math.Log(cr * ts)
			break
		}
	}
	// Liquidity：近 20 个 Amount>0 的均值取 ln；不足 20 个 NaN。
	var amts []float64
	for i := n - 1; i >= 0 && len(amts) < 20; i-- {
		a := sliceAt(s.Amount, i)
		if finitePositive(a) {
			amts = append(amts, a)
		}
	}
	if len(amts) == 20 {
		sum := 0.0
		for _, a := range amts {
			sum += a
		}
		out.Liquidity = math.Log(sum / float64(len(amts)))
	}
	// Volatility：60d 日收益标准差；任一价格缺失的相邻对跳过，不补 0。
	rets := make([]float64, 0, 60)
	for i := n - 1; i >= 1 && len(rets) < 60; i-- {
		p0 := sliceAt(s.CloseHfq, i-1)
		p1 := sliceAt(s.CloseHfq, i)
		if !finitePositive(p0) || !finitePositive(p1) {
			continue
		}
		rets = append(rets, p1/p0-1)
	}
	if len(rets) >= 20 {
		mean := 0.0
		for _, r := range rets {
			mean += r
		}
		mean /= float64(len(rets))
		v := 0.0
		for _, r := range rets {
			d := r - mean
			v += d * d
		}
		if len(rets) > 1 {
			out.Volatility = math.Sqrt(v / float64(len(rets)-1))
		}
	}
	// Momentum：过去 231 日剔最近 21 日：CloseHfq[t-21]/CloseHfq[t-252]-1。
	if n >= 253 {
		a := sliceAt(s.CloseHfq, n-1-21)
		b := sliceAt(s.CloseHfq, n-1-252)
		if finitePositive(a) && finitePositive(b) {
			out.Momentum = a/b - 1
		}
	}
	// Beta：与指数 252 日对齐回归；只取两边都有效的日收益对（停牌缺日不补 0）。
	if len(indexDates) > 0 && len(indexClose) >= len(indexDates) {
		idxByDate := make(map[string]float64, len(indexDates))
		for i, d := range indexDates {
			idxByDate[d] = indexClose[i]
		}
		var xs, ys []float64
		for i := n - 1; i >= 1 && len(xs) < 252; i-- {
			d1, d0 := s.Dates[i], s.Dates[i-1]
			p1, p0 := sliceAt(s.CloseHfq, i), sliceAt(s.CloseHfq, i-1)
			ip1, ok1 := idxByDate[d1]
			ip0, ok0 := idxByDate[d0]
			if !finitePositive(p1) || !finitePositive(p0) || !ok1 || !ok0 || !finitePositive(ip1) || !finitePositive(ip0) {
				continue
			}
			xs = append(xs, ip1/ip0-1)
			ys = append(ys, p1/p0-1)
		}
		if len(xs) >= 60 {
			mx, my := meanSlice(xs), meanSlice(ys)
			cov, varx := 0.0, 0.0
			for i := range xs {
				dx, dy := xs[i]-mx, ys[i]-my
				cov += dx * dy
				varx += dx * dx
			}
			if varx > 0 {
				out.Beta = cov / varx
			}
		}
	}
	return out
}

func sliceAt(xs []float64, i int) float64 {
	if i < 0 || i >= len(xs) {
		return math.NaN()
	}
	return xs[i]
}

func meanSlice(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

// ResidualizeNonlinear 横截面 OLS：y=Size³ 对 [1, Size] 回归后的残差（NaN/非有限 Size 保持 NaN）。
// 合成残差与 Size 正交（数值误差内）。
func ResidualizeNonlinear(sizes []float64) []float64 {
	out := make([]float64, len(sizes))
	for i, s := range sizes {
		if !finite(s) {
			out[i] = math.NaN()
			continue
		}
		out[i] = s * s * s
	}
	// 有效对。
	var xs, ys []float64
	for i, s := range sizes {
		if finite(s) && finite(out[i]) {
			xs = append(xs, s)
			ys = append(ys, out[i])
		}
	}
	if len(xs) < 3 {
		for i := range out {
			out[i] = math.NaN()
		}
		return out
	}
	// 正规方程：X=[1, x]，2x2 求解。
	n := float64(len(xs))
	var sx, sxx, sy, sxy float64
	for i := range xs {
		sx += xs[i]
		sxx += xs[i] * xs[i]
		sy += ys[i]
		sxy += xs[i] * ys[i]
	}
	det := n*sxx - sx*sx
	if math.Abs(det) < 1e-18 {
		for i := range out {
			out[i] = math.NaN()
		}
		return out
	}
	b0 := (sy*sxx - sx*sxy) / det
	b1 := (n*sxy - sx*sy) / det
	for i, s := range sizes {
		if finite(s) && finite(out[i]) {
			out[i] = out[i] - (b0 + b1*s)
		}
	}
	return out
}

// Standardize 横截面 z-score（NaN 保持 NaN；有效样本 <2 或方差 0 时有效位全 NaN）。
func Standardize(xs []float64) []float64 {
	out := make([]float64, len(xs))
	var valid []float64
	for _, x := range xs {
		if finite(x) {
			valid = append(valid, x)
		}
	}
	if len(valid) < 2 {
		for i := range out {
			out[i] = math.NaN()
		}
		return out
	}
	m := meanSlice(valid)
	v := 0.0
	for _, x := range valid {
		d := x - m
		v += d * d
	}
	sd := math.Sqrt(v / float64(len(valid)-1))
	for i, x := range xs {
		if !finite(x) || sd <= 0 {
			out[i] = math.NaN()
		} else {
			out[i] = (x - m) / sd
		}
	}
	return out
}

// NonlinearSizeStandardized 先对 Size³ 去 Size/常数残差，再标准化。
func NonlinearSizeStandardized(sizes []float64) []float64 {
	return Standardize(ResidualizeNonlinear(sizes))
}
