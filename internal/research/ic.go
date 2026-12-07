// IC/IR 计算：每个重平衡日期的横截面秩相关。
package research

import (
	"math"
	"sort"
)

// nan 返回 NaN。
func nan() float64 { return math.NaN() }

// isNaN 判断是否为 NaN（缺失/无效值统一标记）。
func isNaN(v float64) bool { return math.IsNaN(v) }

// FactorDayStats 某因子在面板上的日级覆盖与横截面变差（诊断读数，不做判定）。
//
// ValueDays=0 ⇒ 装配里根本没有输入（全 NaN）；VaryingDays=0 且 ValueDays>0 ⇒
// 有值但当日常数 ⇒ 横截面 IC 结构性为 0（IndexChange 这类市场级常量就是这一档）。
type FactorDayStats struct {
	ValueDays   int // 至少有一个非 NaN 值的日数
	VaryingDays int // 当日出现 ≥2 个不同非 NaN 值的日数
	// FirstDate/LastDate 诊断用：装配窗口内最早/最晚有非 NaN 值的日期（YYYYMMDD）。
	// **只作诊断，不参与对齐**——对齐用的是 SQL 探测源表最早日期（见 availability.go），
	// 因为窗口早于数据起点时装配列全 NaN，这里拿不到真实起点。窗口外不可见。
	// English: diagnostic only (first/last date with a non-NaN value inside the assembled window);
	// NOT used for alignment (alignment probes source tables via SQL).
	FirstDate string
	LastDate  string
}

// ICRow 单日横截面 IC 结果。
type ICRow struct {
	Date string  // 重平衡日期
	N    int     // 有效股票数
	IC   float64 // Spearman 秩相关
}

// IR IC 均值 / IC 标准差（比率）。无有效 IC 返回 NaN。
// （IR is the information ratio: mean(IC)/std(IC).）
func IR(rows []ICRow) float64 {
	if len(rows) < 2 {
		return nan()
	}
	mean := 0.0
	for _, r := range rows {
		mean += r.IC
	}
	mean /= float64(len(rows))
	var v float64
	for _, r := range rows {
		d := r.IC - mean
		v += d * d
	}
	std := math.Sqrt(v / float64(len(rows)))
	if std == 0 {
		return nan()
	}
	return mean / std
}

// pair 因子值与前瞻收益的配对。
type pair struct {
	f float64 // 因子值
	r float64 // 前瞻收益
}

// SpearmanIC 计算两组序列的 Spearman 秩相关。
// 任一对含 NaN 跳过；有效对数 < 3 或某序列无变差返回 NaN。
// （SpearmanIC computes rank correlation between two aligned series, dropping NaN pairs.）
func SpearmanIC(f, r []float64) float64 {
	var pairs []pair
	n := len(f)
	if len(r) < n {
		n = len(r)
	}
	for i := 0; i < n; i++ {
		if isNaN(f[i]) || isNaN(r[i]) {
			continue
		}
		pairs = append(pairs, pair{f[i], r[i]})
	}
	if len(pairs) < 3 {
		return nan()
	}
	rf := rank(pairsF(pairs))
	rr := rank(pairsR(pairs))
	return pearson(rf, rr)
}

// pairsF 抽出配对的因子值序列（保持与 pairsR 对齐，供 rank 排序）。
// （pairsF extracts the factor-value series from aligned pairs.）
func pairsF(p []pair) []float64 {
	out := make([]float64, len(p))
	for i := range p {
		out[i] = p[i].f
	}
	return out
}

// pairsR 抽出配对的前瞻收益序列（与 pairsF 同序对齐）。
// （pairsR extracts the forward-return series from aligned pairs.）
func pairsR(p []pair) []float64 {
	out := make([]float64, len(p))
	for i := range p {
		out[i] = p[i].r
	}
	return out
}

// rank 计算平均秩（并列取平均）。
func rank(xs []float64) []float64 {
	// idx 带原始位置的取值对（用于计算平均秩时保留序号）。
	type idx struct {
		v   float64
		pos int
	}
	arr := make([]idx, len(xs))
	for i, v := range xs {
		arr[i] = idx{v, i}
	}
	sort.Slice(arr, func(i, j int) bool { return arr[i].v < arr[j].v })
	out := make([]float64, len(xs))
	for i := 0; i < len(arr); {
		j := i
		for j < len(arr) && arr[j].v == arr[i].v {
			j++
		}
		avg := float64(i+j+1) / 2 // 平均秩（1-based）
		for k := i; k < j; k++ {
			out[arr[k].pos] = avg
		}
		i = j
	}
	return out
}

// pearson 皮尔逊相关（任一侧无变差返回 NaN）。
func pearson(x, y []float64) float64 {
	if len(x) != len(y) || len(x) == 0 {
		return nan()
	}
	mx, my := 0.0, 0.0
	for i := range x {
		mx += x[i]
		my += y[i]
	}
	mx /= float64(len(x))
	my /= float64(len(y))
	var sxx, syy, sxy float64
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxx += dx * dx
		syy += dy * dy
		sxy += dx * dy
	}
	if sxx == 0 || syy == 0 {
		return nan()
	}
	return sxy / math.Sqrt(sxx*syy)
}

// ICByDate 对每个有足够样本的日期计算因子（factorID）相对未来 h 日收益的横截面 IC。
// 日期取自各股票面板的交集并集（按全局日期序），同一天多股票交叉截取。
// （ICByDate computes per-date cross-sectional IC of a factor vs h-day forward returns.）
func ICByDate(panels []*Panel, factorID string, h, minStocks int) []ICRow {
	dates := unionDates(panels)
	var rows []ICRow
	for _, d := range dates {
		var fv, rv []float64
		for _, p := range panels {
			i, ok := p.DateIdx[d]
			if !ok {
				continue
			}
			col, ok := p.Factors[factorID]
			if !ok || i >= len(col) {
				continue
			}
			f := col[i]
			if isNaN(f) {
				continue
			}
			r := forwardReturn(p.Series, i, h)
			if isNaN(r) {
				continue
			}
			fv = append(fv, f)
			rv = append(rv, r)
		}
		if len(fv) < minStocks {
			continue
		}
		ic := SpearmanIC(fv, rv)
		if isNaN(ic) {
			continue
		}
		rows = append(rows, ICRow{Date: d, N: len(fv), IC: ic})
	}
	return rows
}

// CompositeIC 计算因子加权复合的逐日横截面 IC。
// 每个交易日先对各因子做横截面 z 标准化，复合分 = Σ w·z（缺失因子贡献 0），
// 再与前瞻收益做 Spearman 相关。返回逐日 IC 行（供优化器/护栏用）。
// （CompositeIC computes per-date cross-sectional IC of a weighted factor composite
// against forward returns; missing factor values contribute 0.）
//
// §B3 口径标注（owner 裁决 2026-09-26「保留三套但各自标注清楚」）：本函数是**口径 A「截面 z 后求和」**
// ——因子发现预筛专用。它与口径 B（discover.compositeScore 原始值加权和，候选超额证据）、
// 口径 C（scoring 包时序分位×权重，实盘/回放下单）互不等价：这里 IC 高的因子组合，
// 不代表按实盘机制下单能复现同样排序。中文总述见 scoring 包头的 §B3 三套并存声明。
// English: §B3 label — this is scoring-口径 A (cross-sectional z then weighted sum), used only by
// factor-discovery pre-screening; it is NOT equivalent to the live time-series-percentile 口径 C.
func CompositeIC(panels []*Panel, factors []string, weights map[string]float64, h, minStocks int) []ICRow {
	return CompositeICRange(panels, factors, weights, h, minStocks, "", "")
}

// CompositeICRange 与 CompositeIC 相同，但仅统计 [start,end] 日期范围内的 IC 行。
// start/end 为空串表示不设界限（全区间）。供 E3 时间分段（样本内/样本外）验证使用。
// English: like CompositeIC but only includes IC rows whose date falls within [start,end].
// Empty start/end means no bound (full range). Used by E3 train/test time-split validation.
func CompositeICRange(panels []*Panel, factors []string, weights map[string]float64, h, minStocks int, start, end string) []ICRow {
	if len(factors) == 0 {
		return nil
	}
	var rows []ICRow
	for _, d := range unionDates(panels) {
		if start != "" && d < start {
			continue
		}
		if end != "" && d > end {
			continue
		}
		// 每因子截面值
		vals := make(map[string]map[string]float64, len(factors)) // fid → code → value
		// 逐个面板取当日截面：面板没有该日（未上市/区间外）或因子值为 NaN 时直接跳过，
		// 缺失值不参与后面的加权合成，等价于「缺一项计 0」。
		for _, p := range panels {
			idx, ok := p.DateIdx[d]
			if !ok {
				continue
			}
			for _, fid := range factors {
				fv, ok := p.Factors[fid]
				if !ok || idx >= len(fv) || isNaN(fv[idx]) {
					continue
				}
				if vals[fid] == nil {
					vals[fid] = make(map[string]float64)
				}
				vals[fid][p.Code] = fv[idx]
			}
		}
		// 截面 z 标准化（按 factor 缓存 mean/std）——§B3 口径 A：逐因子截面 z 后 Σw·z（仅预筛）。
		type zs struct{ mean, std float64 }
		zstats := make(map[string]zs, len(factors))
		for fid, m := range vals {
			if len(m) < 2 {
				continue
			}
			var sum, sum2 float64
			for _, v := range m {
				sum += v
				sum2 += v * v
			}
			mean := sum / float64(len(m))
			std := math.Sqrt(sum2/float64(len(m)) - mean*mean)
			if std > 0 {
				zstats[fid] = zs{mean, std}
			}
		}
		if len(zstats) == 0 {
			continue
		}
		// 复合分 + 前瞻收益配对
		type pair struct{ c, r float64 }
		var pairs []pair
		for _, p := range panels {
			idx, ok := p.DateIdx[d]
			if !ok {
				continue
			}
			comp := 0.0
			used := 0
			for _, fid := range factors {
				zs, has := zstats[fid]
				if !has {
					continue
				}
				v, ok := vals[fid][p.Code]
				if !ok {
					continue
				}
				w := 1.0
				if weights != nil {
					if wv, ok := weights[fid]; ok {
						w = wv
					}
				}
				comp += w * (v - zs.mean) / zs.std
				used++
			}
			if used == 0 {
				continue
			}
			r := forwardReturn(p.Series, idx, h)
			if isNaN(r) {
				continue
			}
			pairs = append(pairs, pair{comp, r})
		}
		if len(pairs) < minStocks {
			continue
		}
		cf := make([]float64, len(pairs))
		cr := make([]float64, len(pairs))
		for i, pr := range pairs {
			cf[i], cr[i] = pr.c, pr.r
		}
		ic := SpearmanIC(cf, cr)
		if isNaN(ic) {
			continue
		}
		rows = append(rows, ICRow{Date: d, N: len(pairs), IC: ic})
	}
	return rows
}

// unionDates 收集各面板日期并集并排序。
func unionDates(panels []*Panel) []string {
	seen := make(map[string]bool)
	for _, p := range panels {
		for _, d := range p.Series.Dates {
			seen[d] = true
		}
	}
	dates := make([]string, 0, len(seen))
	for d := range seen {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	return dates
}
