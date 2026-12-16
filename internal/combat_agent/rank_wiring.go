// rank_wiring.go §3.3 组合层横截面分位接线（2026-12-16 五战法统一优化）。
//
// patternlib.CrossSectionalRank 是唯一的 rank_score 出口：战法包仍写自己的绝对分
// （Details["rank_score"]，兼容层），组合层在当日信号池上**只算一次**分位并写回
// Meta["rank_score"]（0~1），绝对分保留到 Meta["absolute_rank_score"]。
// 全局 rules.strategy.rank_min_pct 缺省 0=off：本文件直接返回原切片，字节行为同今天。
package combat_agent

import (
	"quant-trading-v2/internal/strategies/patternlib"
)

// rankMinPct 读取组合层分位闸下限；负数/缺省 0=关，>1 夹到 1。
func (a *Agent) rankMinPct() float64 {
	if a == nil || a.strategyCfg == nil {
		return 0
	}
	v := a.strategyCfg.RankMinPct
	if v <= 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// applyCrossSectionalRank 在当日候选信号池上一次性写分位；minPct<=0 时原样返回。
// 买入信号分位低于下限时降为 watch 并打 rank_block 读数（不出单、不丢信号）。
func applyCrossSectionalRank(sigs []Signal, minPct float64) []Signal {
	if minPct <= 0 || len(sigs) == 0 {
		return sigs
	}
	scores := make([]float64, len(sigs))
	scored := make([]bool, len(sigs))
	for i := range sigs {
		s := 0.0
		if sigs[i].Meta != nil {
			s = sigs[i].Meta["rank_score"]
		}
		if s <= 0 {
			s = sigs[i].Confidence * 100
		}
		if s > 100 {
			s = 100
		}
		if s > 0 {
			scores[i] = s
			scored[i] = true
		}
	}
	ranks := patternlib.CrossSectionalRank(scores)
	for i := range sigs {
		if !scored[i] {
			continue
		}
		if sigs[i].Meta == nil {
			sigs[i].Meta = make(map[string]float64)
		}
		sigs[i].Meta["absolute_rank_score"] = scores[i]
		sigs[i].Meta["rank_score"] = ranks[i]
		isBuy := sigs[i].Action == "buy" || sigs[i].Action == "买入"
		if isBuy && ranks[i] < minPct {
			sigs[i].Action = "watch"
			sigs[i].Meta["rank_block"] = 1
			sigs[i].Reason = "rank_block:" + sigs[i].Reason
		}
	}
	return sigs
}

// applyRankGate ScanLong 尾部唯一调用点：当日池只在这里排序一次。
func (a *Agent) applyRankGate(sigs []Signal) []Signal {
	return applyCrossSectionalRank(sigs, a.rankMinPct())
}
