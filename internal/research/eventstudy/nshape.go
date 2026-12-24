// nshape.go — §NSHAPE-EVENT-QUANT P1（2026-12-24）N 形事件研究纯函数。
//
// 本文件只做纯计算：不读库、不写库、不读钟。输入由 cmd/research/nshape-calib 从只读库装配，
// 结果只进离线报告（applied 恒为 false，参数是否生效由 owner 人工评审后决定）。
package eventstudy

import (
	"math"
	"sort"
)

// GroupByState 按 D1 状态把标签分组（positive/neutral/negative/pending/absent；空状态归 absent）。
func GroupByState(labels []Label) map[string][]Label {
	out := map[string][]Label{}
	for _, l := range labels {
		st := l.Event.State
		if st == "" {
			st = "absent"
		}
		out[st] = append(out[st], l)
	}
	return out
}

// RankPct 给一批事件补横截面分位（tie 取上界秩，与 rules_guards.pg_cross_sectional_rank 同式）：
// 按 (Strategy, Day) 分组，组内 n=1 返回 1.0，否则 (count(score<=v)-1)/(n-1)。
// 返回新切片，不修改入参；结果保留入参顺序。
func RankPct(events []Event) []Event {
	out := make([]Event, len(events))
	copy(out, events)
	type key struct{ strategy, day string }
	groups := map[key][]int{}
	for i, e := range out {
		k := key{e.Strategy, e.Day.Format("2006-01-02")}
		groups[k] = append(groups[k], i)
	}
	for _, idxs := range groups {
		n := len(idxs)
		if n == 0 {
			continue
		}
		if n == 1 {
			out[idxs[0]].Rank = 1.0
			continue
		}
		for _, i := range idxs {
			score := out[i].Score
			count := 0
			for _, j := range idxs {
				if out[j].Score <= score {
					count++
				}
			}
			out[i].Rank = float64(count-1) / float64(n-1)
		}
	}
	return out
}

// CalibBin 等频分箱一行（由 BinnedCalib 产出，只用于报告与阈值建议）。
type CalibBin struct {
	Bin       int     `json:"bin"`
	Lo        float64 `json:"lo"`
	Hi        float64 `json:"hi"`
	N         int     `json:"n"`
	MeanScore float64 `json:"mean_score"`
	MeanRet   float64 `json:"mean_ret"`
	HitRate   float64 `json:"hit_rate"`
}

// BinnedCalib 把 (score, ret) 按分数升序等频分箱（bins 箱），返回每箱均值与命中率。
// 空样本返回长度为 bins 的零值箱（Bin 仍从 1 编号）；长度不等时按较短者截断；
// bins<=0 返回 nil。非有限分数/收益跳过，不参与分箱。
func BinnedCalib(scores []float64, rets []float64, bins int) []CalibBin {
	if bins <= 0 {
		return nil
	}
	out := make([]CalibBin, bins)
	for i := range out {
		out[i].Bin = i + 1
	}
	type pair struct{ s, r float64 }
	n := len(scores)
	if len(rets) < n {
		n = len(rets)
	}
	ps := make([]pair, 0, n)
	for i := 0; i < n; i++ {
		if math.IsNaN(scores[i]) || math.IsInf(scores[i], 0) ||
			math.IsNaN(rets[i]) || math.IsInf(rets[i], 0) {
			continue
		}
		ps = append(ps, pair{scores[i], rets[i]})
	}
	if len(ps) == 0 {
		return out
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].s < ps[j].s })
	sumScore := make([]float64, bins)
	sumRet := make([]float64, bins)
	wins := make([]int, bins)
	for i, p := range ps {
		b := i * bins / len(ps)
		if b >= bins {
			b = bins - 1
		}
		sumScore[b] += p.s
		sumRet[b] += p.r
		if p.r > 0 {
			wins[b]++
		}
		out[b].N++
		if out[b].Lo == 0 && out[b].N == 1 {
			out[b].Lo = p.s
		}
		out[b].Hi = p.s
	}
	for i := range out {
		if out[i].N > 0 {
			out[i].MeanScore = sumScore[i] / float64(out[i].N)
			out[i].MeanRet = sumRet[i] / float64(out[i].N)
			out[i].HitRate = float64(wins[i]) / float64(out[i].N)
		}
	}
	return out
}

// CostAdjustedMean 返回 labels 的 5 日相对超额均值扣除往返交易成本（bps/10000）后的值。
// 空标签返回 0；成本只做减法（收益为正时下降、为负时更负）。
func CostAdjustedMean(labels []Label, bps float64) float64 {
	if len(labels) == 0 {
		return 0
	}
	cost := bps / 10000.0
	sum := 0.0
	for _, l := range labels {
		sum += l.Fwd5Excess
	}
	return sum/float64(len(labels)) - cost
}

// SampleGuard 样本量是否达到最小样本门槛（minN<=0 时仅要求 n>0）。
func SampleGuard(n, minN int) bool {
	if minN <= 0 {
		return n > 0
	}
	return n >= minN
}
