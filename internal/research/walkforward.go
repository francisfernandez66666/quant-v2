// walkforward.go §WALK-FORWARD 2026-12-07：滚动前向验证（rolling + purge + embargo）。
//
// 背景：现状只有一次 70/30 切分，样本外只得到一个数字，看不出"每折是否都成立"。
// 更隐蔽的是"回测好看实盘不成立"的经典错法——把 K 折净值首尾相接画成一条平滑曲线：
// 那会制造虚假的连续性，掩盖跨折断点。本文件的做法是**每折独立算 IR，再报均值±标准差
// 与正折率**，绝不做跨折拼接（§308 ⑨ 有负锁盯着）。
//
// English: true walk-forward analysis. Each fold is evaluated independently (IS IR on the
// purged training tail, OOS IR on the post-embargo test segment); we aggregate mean/std/positive
// ratio and a decay percentage — never concatenate fold returns into one smoothed curve.
package research

import (
	"math"
	"sort"
)

// WFFold 一折的四个边界日期（闭区间，YYYYMMDD）。
// TrainEnd 已去掉 purge（训练尾部隔开 horizon 日前瞻重叠），TestStart 已后移 embargo。
// English: one fold's inclusive date boundaries; TrainEnd is purge-clipped, TestStart embargo-shifted.
type WFFold struct {
	TrainStart string
	TrainEnd   string
	TestStart  string
	TestEnd    string
}

// FoldEval 一折的评估行：上层用 windowCompositeIC 按折区间算好再传入（便于单测与缓存复用）。
// English: per-fold IC rows computed by the caller so evaluation stays a pure function.
type FoldEval struct {
	TrainRows []ICRow // 该折训练段复合 IC 行（用于算 IS IR）
	TestRows  []ICRow // 该折测试段复合 IC 行（用于算 OOS IR）
}

// WFResult 滚动验证的聚合结果。
type WFResult struct {
	FoldIRs        []float64 // 每折 OOS IR（丢弃 NaN 折）
	MeanOOSIR      float64   // 各折 OOS IR 的均值
	StdOOSIR       float64   // 各折 OOS IR 的标准差（总体口径，分母 N）
	MinFoldIR      float64   // 各折 OOS IR 的最小值
	PositiveFolds  int       // OOS IR > 0 的折数
	TotalFolds     int       // 有效折数（IR 可算的折）
	DecayPct       float64   // (全段 IS IR − MeanOOSIR)/|全段 IS IR| × 100（**百分数**）
	OverfitSuspect bool      // DecayPct > 50（百分数口径；用比值会恒假）
}

// WalkForwardFolds 纯函数：按 trainDays/testDays/stepDays 生成滚动折。
//
// 语义（索引均对升序 dates）：
//   - 训练段原始终点 = w + trainDays；尾部去掉 purgeDays 得到 TrainEnd（消除 horizon 前瞻重叠）；
//   - 测试段起点 = w + trainDays + embargoDays，长度 testDays；
//   - 以 stepDays 向前滑动，测试段越界即停（尾部不足 testDays 不产生半折）。
//
// English: rolling folds with a purge-clipped training tail and an embargo-shifted test head;
// the window never emits a partial fold at the tail.
func WalkForwardFolds(dates []string, trainDays, testDays, stepDays, purgeDays, embargoDays int) []WFFold {
	if trainDays <= 0 || testDays <= 0 || stepDays <= 0 || len(dates) == 0 {
		return nil
	}
	if purgeDays < 0 {
		purgeDays = 0
	}
	if embargoDays < 0 {
		embargoDays = 0
	}
	// 训练段去掉 purge 后至少要剩一天可用，否则这一折没有 IS 可算。
	if trainDays-purgeDays <= 0 {
		return nil
	}
	var folds []WFFold
	for w := 0; ; w += stepDays {
		trainEndIdx := w + trainDays - purgeDays - 1 // 闭区间
		testStartIdx := w + trainDays + embargoDays
		testEndIdx := testStartIdx + testDays - 1
		if trainEndIdx < 0 || testStartIdx >= len(dates) || testEndIdx >= len(dates) {
			break
		}
		folds = append(folds, WFFold{
			TrainStart: dates[w],
			TrainEnd:   dates[trainEndIdx],
			TestStart:  dates[testStartIdx],
			TestEnd:    dates[testEndIdx],
		})
	}
	return folds
}

// datesInRange 返回 [lo, hi] 闭区间内的交易日（dates 已升序）。
// lo>hi 或区间内无交易日返回 nil。English: inclusive slice of ascending dates in [lo, hi].
func datesInRange(dates []string, lo, hi string) []string {
	if lo > hi {
		return nil
	}
	i := sort.SearchStrings(dates, lo)
	j := sort.SearchStrings(dates, hi)
	// SearchStrings 返回第一个 >= hi 的位置；hi 仍在区间内则把它包进来。
	if j < len(dates) && dates[j] == hi {
		j++
	}
	if i >= j {
		return nil
	}
	return dates[i:j]
}

// EvaluateWalkForward 纯函数：把每折的 OOS IR 独立算出再聚合（**不做跨折拼接**）。
//
// overallISIR 是全段样本内 IR（inRows 的 IR），用于算衰减：
// DecayPct = (overallISIR − MeanOOSIR)/|overallISIR| × 100（百分数，与 50% 阈值同量纲）。
// 只统计 IR 可算（非 NaN）的折；一折都没有则返回零值（TotalFolds=0 表示无可判数据）。
// English: aggregate per-fold OOS IRs (no concatenation); DecayPct is a percentage.
func EvaluateWalkForward(folds []FoldEval, overallISIR float64) WFResult {
	r := WFResult{}
	for _, f := range folds {
		ir := IR(f.TestRows)
		if isNaN(ir) {
			continue
		}
		r.FoldIRs = append(r.FoldIRs, ir)
		if ir > 0 {
			r.PositiveFolds++
		}
	}
	r.TotalFolds = len(r.FoldIRs)
	if r.TotalFolds == 0 {
		return r
	}
	// 均值
	sum := 0.0
	for _, v := range r.FoldIRs {
		sum += v
	}
	r.MeanOOSIR = sum / float64(r.TotalFolds)
	// 最小值
	r.MinFoldIR = r.FoldIRs[0]
	for _, v := range r.FoldIRs {
		if v < r.MinFoldIR {
			r.MinFoldIR = v
		}
	}
	// 总体标准差（分母 N，与 IR() 的口径一致）
	var vsum float64
	for _, v := range r.FoldIRs {
		d := v - r.MeanOOSIR
		vsum += d * d
	}
	r.StdOOSIR = math.Sqrt(vsum / float64(r.TotalFolds))
	// 衰减（百分数）：全段 IS IR 与滚动 OOS 均值之差，按 |IS IR| 归一；IS≈0 时无法归一则不判。
	if !isNaN(overallISIR) && overallISIR != 0 {
		r.DecayPct = (overallISIR - r.MeanOOSIR) / math.Abs(overallISIR) * 100
		r.OverfitSuspect = r.DecayPct > 50
	}
	return r
}

// CPCVFolds 组合式前向验证（第二期接口，首版不接判据）。
// 把 dates 等分成 n 块，枚举 C(n,k) 个"测试块组合"；每个组合返回一条 WFFold（测试段为所选块
// 的最小/最大边界，训练段为其余区间），outer 长度即组合数 C(n,k)。
// 仅落接口与单测，避免一次改动过大。English: CPCV folds (phase-2 interface, not wired).
func CPCVFolds(dates []string, n, k int) [][]WFFold {
	if n <= 0 || k <= 0 || k > n || len(dates) == 0 {
		return nil
	}
	// 等分 n 块（最后一块吃掉余数），记录每块的首尾索引。
	blocks := make([][2]int, n)
	size := len(dates) / n
	for i := 0; i < n; i++ {
		lo := i * size
		hi := lo + size - 1
		if i == n-1 {
			hi = len(dates) - 1
		}
		blocks[i] = [2]int{lo, hi}
	}
	// 枚举 C(n,k) 组合。
	var combos [][]int
	var pick func(start int, cur []int)
	pick = func(start int, cur []int) {
		if len(cur) == k {
			cp := append([]int{}, cur...)
			combos = append(combos, cp)
			return
		}
		for i := start; i < n; i++ {
			pick(i+1, append(cur, i))
		}
	}
	pick(0, nil)

	out := make([][]WFFold, 0, len(combos))
	for _, c := range combos {
		testLo := blocks[c[0]][0]
		testHi := blocks[c[len(c)-1]][1]
		// 训练段取所选测试块之外的全区间（首块之前 + 末块之后），本接口仅表达边界。
		// 越界一律裁剪；两端都被测试块占满（无训练段）时跳过该组合，绝不越界索引。
		trainLo, trainHi := 0, len(dates)-1
		if c[0] == 0 {
			trainLo = blocks[c[len(c)-1]][1] + 1
		}
		if c[len(c)-1] == n-1 {
			trainHi = blocks[c[0]][0] - 1
		}
		if trainLo > trainHi || trainLo >= len(dates) || trainHi < 0 {
			// 所选测试块占满全段（如 n=10,k=2 的 {0,9}）：没有可用的训练区间。
			// 仍然产出该组合（组合数恒为 C(n,k)），但把训练边界留空，调用方据此跳过。
			out = append(out, []WFFold{{TestStart: dates[testLo], TestEnd: dates[testHi]}})
			continue
		}
		fold := WFFold{
			TrainStart: dates[trainLo],
			TrainEnd:   dates[trainHi],
			TestStart:  dates[testLo],
			TestEnd:    dates[testHi],
		}
		out = append(out, []WFFold{fold})
	}
	return out
}
