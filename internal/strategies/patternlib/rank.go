package patternlib

import "sort"

// CrossSectionalRank 返回每个输入在当日候选池中的分位（0~1，越大越好）。
//
// 定义：rank_i = 严格小于 score_i 的个数 / (n-1)；并列取同一分位；n==1 返回 1.0。
// 只在 combat_agent 的当日池调用一次，战法包不自己排序（§3.3）。
func CrossSectionalRank(scores []float64) []float64 {
	n := len(scores)
	out := make([]float64, n)
	if n == 0 {
		return out
	}
	if n == 1 {
		out[0] = 1.0
		return out
	}
	sorted := make([]float64, n)
	copy(sorted, scores)
	sort.Float64s(sorted)
	for i, v := range scores {
		less := sort.SearchFloat64s(sorted, v)
		out[i] = float64(less) / float64(n-1)
	}
	return out
}

// ZScore 返回稳健 z（中位数/MAD）：z_i = (x_i - median) / (1.4826*MAD)；MAD=0 时返回全 0。
func ZScore(scores []float64) []float64 {
	n := len(scores)
	out := make([]float64, n)
	if n == 0 {
		return out
	}
	sorted := make([]float64, n)
	copy(sorted, scores)
	sort.Float64s(sorted)
	var median float64
	if n%2 == 1 {
		median = sorted[n/2]
	} else {
		median = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	dev := make([]float64, n)
	for i, v := range scores {
		d := v - median
		if d < 0 {
			d = -d
		}
		dev[i] = d
	}
	sort.Float64s(dev)
	var mad float64
	if n%2 == 1 {
		mad = dev[n/2]
	} else {
		mad = (dev[n/2-1] + dev[n/2]) / 2
	}
	if mad == 0 {
		return out
	}
	scale := 1.4826 * mad
	for i, v := range scores {
		out[i] = (v - median) / scale
	}
	return out
}
