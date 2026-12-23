// Package vwapcalib 实现 §VWAP-PULLBACK-DYNAMIC（2026-12-21）的纯逻辑口径：
// 用历史分钟数据统计“VWAP 到前向最低价”的回撤分布，按“时段桶 × 历史市场状态”
// 取分位数，把软回踩幅度从固定常量变成目标成交率校准值。
//
// 本包只依赖标准库：无 IO、无全局状态、不读时钟、不 import config/data/engine。
// 所有阈值由调用方通过 Config 传入（真源在 internal/config/carrier_knobs.go），
// 这样载体 Python 与云端 Go 可以逐值同式、共用同一份黄金表 fixture。
package vwapcalib

import (
	"math"
	"sort"
)

// Config 是一次校准所需的全部入参（阈值唯一真源在 Go 侧 carrier_knobs.go）。
// 云端引擎和黄金表都用同一个结构体装配，包内不写任何默认阈值。
type Config struct {
	FillProb       float64     // 目标成交率（0~1）
	CalibDays      int         // 取最近 N 个完整历史交易日（不含当日）
	MinSamples     int         // 单格最小样本数
	MinBarsPerDay  int         // 单日最少分钟根数
	PctMin         float64     // 校准值下限（百分数）
	PctMax         float64     // 校准值上限（百分数）
	MaWindow       int         // 历史 regime 的均线窗口
	SlopeLookback  int         // 均线斜率回看天数
	ScaleMinutes   int         // 校准所用分钟周期（与 minute_klines.scale 同口径）
	ForwardSec     int         // 前向成交窗口（秒）
	BucketEdges    [][2]string // 时段桶边界 [起,止) HH:MM
	UnitCandidates []float64   // 量纲候选除数（如 100 / 10000）
	SanityLo       float64     // VWAP sanity 带下界倍数
	SanityHi       float64     // VWAP sanity 带上界倍数
}

// Bar 是一根历史分钟 K 线的校准视图（时间轴为北京墙钟 HHMM）。
type Bar struct {
	HHMM   string  // bar 收盘时刻 HH:MM
	Low    float64 // 最低价
	Close  float64 // 收盘价
	Volume float64 // 成交量（上游单位，由 UnitDivisor 自适应）
	Amount float64 // 成交额（元）
}

// IndexBar 是一根指数日线（用于给历史交易日贴严格因果的 bull/range/bear 标签）。
type IndexBar struct {
	Day   string  // YYYYMMDD 或 YYYY-MM-DD，内部统一归一
	Close float64 // 收盘价
}

// Curve 是 BuildCurve 的产物：各格/各桶/全池的分位值及样本数。
type Curve struct {
	Cells         map[string]float64 // "bucket|regime" -> 分位百分数
	CellSamples   map[string]int     // "bucket|regime" -> 样本数
	BucketPooled  map[int]float64    // bucket -> 分位百分数（忽略 regime 合并）
	BucketSamples map[int]int        // bucket -> 样本数
	All           float64            // 全池分位百分数
	AllSamples    int                // 全池样本数
	HasAll        bool               // 全池样本数达到 MinSamples
}

// EffectiveResult 是 EffectivePct 的结果与留痕（来源/桶/样本数）。
type EffectiveResult struct {
	Pct     float64 // 生效回踩幅度（百分数）
	Source  string  // off / outside_session / cell / bucket / all / fallback_base
	Bucket  int     // 命中的时段桶下标；未命中为 -1
	Samples int     // 命中格的样本数；回退为 0
}

// Trace 是云端 §B6 留痕与测试断言用的完整解析结果（与盒子 priced 字段同名）。
type Trace struct {
	Base      float64 // 基础回踩幅度（百分数）
	PctEff    float64 // 生效回踩幅度（百分数）
	GapEff    float64 // 生效让价上限（百分数）
	Bucket    int     // 命中的时段桶下标；未命中为 -1
	Regime    string  // 当日市场状态（bull/bear/range）
	Source    string  // off/disabled/cell/bucket/all/fallback_base/outside_session
	Samples   int     // 命中格/桶/全池的样本数
	DynamicOn bool    // 动态校准是否开启并进入解析
}

// ParseHHMM 把严格的 "HH:MM" 解析成当日分钟数；非法返回 (0,false)。
func ParseHHMM(text string) (int, bool) {
	if len(text) != 5 || text[2] != ':' {
		return 0, false
	}
	h0, h1, m0, m1 := text[0], text[1], text[3], text[4]
	if h0 < '0' || h0 > '9' || h1 < '0' || h1 > '9' || m0 < '0' || m0 > '9' || m1 < '0' || m1 > '9' {
		return 0, false
	}
	hour := int(h0-'0')*10 + int(h1-'0')
	minute := int(m0-'0')*10 + int(m1-'0')
	if hour > 23 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}

func formatHHMM(total int) string {
	h := total / 60
	m := total % 60
	return string([]byte{byte('0' + h/10), byte('0' + h%10), ':', byte('0' + m/10), byte('0' + m%10)})
}

// SplitSessionWindows 把每个交易时段 [start,end] 从中点对半拆成两段 [start,mid)、[mid,end)。
// 空列表或任一窗口非法（不可解析 / start>=end）时返回 nil（调用方按无效配置回退）。
func SplitSessionWindows(windows [][]string) [][2]string {
	if len(windows) == 0 {
		return nil
	}
	out := make([][2]string, 0, len(windows)*2)
	for _, win := range windows {
		if len(win) < 2 {
			return nil
		}
		start, ok1 := ParseHHMM(win[0])
		end, ok2 := ParseHHMM(win[1])
		if !ok1 || !ok2 || start >= end {
			return nil
		}
		mid := (start + end) / 2
		out = append(out, [2]string{win[0], formatHHMM(mid)})
		out = append(out, [2]string{formatHHMM(mid), win[1]})
	}
	return out
}

// BucketOf 返回 hhmm 落在哪个时段桶（半开区间 [起,止)）；不在任何桶返回 -1。
func BucketOf(hhmm string, edges [][2]string) int {
	minute, ok := ParseHHMM(hhmm)
	if !ok {
		return -1
	}
	for i, edge := range edges {
		start, ok1 := ParseHHMM(edge[0])
		end, ok2 := ParseHHMM(edge[1])
		if !ok1 || !ok2 || start >= end {
			continue
		}
		if minute >= start && minute < end {
			return i
		}
	}
	return -1
}

// NormalizeDay 把 YYYY-MM-DD / YYYYMMDD 归一为紧凑 YYYYMMDD；非法返回空串。
// 纯字符串校验，不调用任何时区/日期库。
func NormalizeDay(s string) string {
	var compact string
	switch len(s) {
	case 8:
		compact = s
	case 10:
		if s[4] != '-' || s[7] != '-' {
			return ""
		}
		compact = s[0:4] + s[5:7] + s[8:10]
	default:
		return ""
	}
	for i := 0; i < len(compact); i++ {
		if compact[i] < '0' || compact[i] > '9' {
			return ""
		}
	}
	year := int(compact[0]-'0')*1000 + int(compact[1]-'0')*100 + int(compact[2]-'0')*10 + int(compact[3]-'0')
	month := int(compact[4]-'0')*10 + int(compact[5]-'0')
	day := int(compact[6]-'0')*10 + int(compact[7]-'0')
	if year < 1900 || year > 2999 || month < 1 || month > 12 || day < 1 || day > 31 {
		return ""
	}
	return compact
}

// Quantile 计算线性插值分位数（与 numpy 默认口径一致）；q 夹取到 [0,1]。
func Quantile(samples []float64, q float64) float64 {
	n := len(samples)
	if n == 0 {
		return 0
	}
	cp := make([]float64, n)
	copy(cp, samples)
	sort.Float64s(cp)
	if q < 0 {
		q = 0
	}
	if q > 1 {
		q = 1
	}
	pos := q * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo < 0 {
		lo = 0
	}
	if hi > n-1 {
		hi = n - 1
	}
	if lo == hi {
		return cp[lo]
	}
	return cp[lo] + (cp[hi]-cp[lo])*(pos-float64(lo))
}

// UnitDivisor 按量纲候选除数自适应找出当日的 amount/volume 换算因子。
// 返回 (div, true) 当且仅当存在候选使 VWAP 落在 sanity 带内；否则 false（该日跳过，不伪造）。
func UnitDivisor(bars []Bar, candidates []float64, sanityLo, sanityHi float64) (float64, bool) {
	if len(bars) == 0 || sanityLo <= 0 || sanityHi <= sanityLo {
		return 0, false
	}
	totAmt, totVol := 0.0, 0.0
	for _, b := range bars {
		amt := b.Amount
		if amt <= 0 && b.Close > 0 && b.Volume > 0 {
			// Upstream minute tables often store amount=0 while vol is valid
			// (same fallback as internal/tcalib). Without it VWAP collapses to 0.
			// 金额缺失时用 收盘价×成交量 兜底（与 internal/tcalib 同口径），否则 VWAP 恒 0。
			amt = b.Close * b.Volume
		}
		if amt > 0 {
			totAmt += amt
		}
		if b.Volume > 0 {
			totVol += b.Volume
		}
	}
	if totAmt <= 0 || totVol <= 0 {
		return 0, false
	}
	ref := bars[len(bars)-1].Close
	if ref <= 0 {
		return 0, false
	}
	seen := map[float64]bool{}
	divs := make([]float64, 0, len(candidates)+1)
	for _, d := range append([]float64{1.0}, candidates...) {
		if d <= 0 || math.IsNaN(d) || math.IsInf(d, 0) || seen[d] {
			continue
		}
		seen[d] = true
		divs = append(divs, d)
	}
	raw := totAmt / totVol
	for _, div := range divs {
		v := raw / div
		if v >= sanityLo*ref && v <= sanityHi*ref {
			return div, true
		}
	}
	return 0, false
}

func meanClose(rows []IndexBar, from, to int) float64 {
	sum := 0.0
	for i := from; i < to; i++ {
		sum += rows[i].Close
	}
	return sum / float64(to-from)
}

// normalizeIndexRows 过滤非法/当日及之后的指数行，同日重复取后者，按日升序返回。
func normalizeIndexRows(indexBars []IndexBar, today string) []IndexBar {
	upper := ""
	if t := NormalizeDay(today); t != "" {
		upper = t
	}
	byDay := map[string]float64{}
	for _, ib := range indexBars {
		day := NormalizeDay(ib.Day)
		if day == "" || ib.Close <= 0 {
			continue
		}
		if upper != "" && day >= upper {
			continue
		}
		byDay[day] = ib.Close
	}
	days := make([]string, 0, len(byDay))
	for day := range byDay {
		days = append(days, day)
	}
	sort.Strings(days)
	rows := make([]IndexBar, 0, len(days))
	for _, day := range days {
		rows = append(rows, IndexBar{Day: day, Close: byDay[day]})
	}
	return rows
}

// labelFromRows 用严格早于 day 的指数行给 day 贴标签（严格因果，绝不看 day 当日/未来）。
func labelFromRows(day string, rows []IndexBar, maWindow, slopeLookback int) string {
	if maWindow <= 0 || slopeLookback <= 0 {
		return "range"
	}
	// pre = 所有 day < 目标日的指数行（rows 已按日升序）
	cut := sort.Search(len(rows), func(i int) bool { return rows[i].Day >= day })
	pre := rows[:cut]
	if len(pre) < maWindow+slopeLookback {
		return "range"
	}
	refIdx := len(pre) - 1
	maRef := meanClose(pre, refIdx-maWindow+1, refIdx+1)
	maPrev := meanClose(pre, refIdx-maWindow-slopeLookback+1, refIdx-slopeLookback+1)
	closeRef := pre[refIdx].Close
	if closeRef > maRef && maRef > maPrev {
		return "bull"
	}
	if closeRef < maRef && maRef < maPrev {
		return "bear"
	}
	return "range"
}

// RegimeLabels 返回每个指数交易日 d（< today）的历史 regime 标签（严格因果）。
// 指数日不存在于序列中的日期查不到 → 调用方按 range 处理。
func RegimeLabels(indexBars []IndexBar, today string, cfg Config) map[string]string {
	rows := normalizeIndexRows(indexBars, today)
	labels := make(map[string]string, len(rows))
	for _, row := range rows {
		labels[row.Day] = labelFromRows(row.Day, rows, cfg.MaWindow, cfg.SlopeLookback)
	}
	return labels
}

// RegimeOfDay 返回单个历史交易日的严格因果 regime 标签（bull/bear/range）。
func RegimeOfDay(day string, indexBars []IndexBar, cfg Config) string {
	target := NormalizeDay(day)
	if target == "" {
		return "range"
	}
	rows := normalizeIndexRows(indexBars, "")
	return labelFromRows(target, rows, cfg.MaWindow, cfg.SlopeLookback)
}

// normalizeRegime 只认精确的 bull / bear，其余一律归 range（防词表漂移）。
func normalizeRegime(regime string) string {
	if regime == "bull" || regime == "bear" {
		return regime
	}
	return "range"
}

// validConfig 校验两侧共同门槛；任一失败视为禁用/回退基础值。
func validConfig(cfg Config) bool {
	if !(cfg.FillProb > 0 && cfg.FillProb < 1) {
		return false
	}
	if cfg.CalibDays <= 0 || cfg.MinSamples <= 0 || cfg.MinBarsPerDay <= 0 {
		return false
	}
	if !(cfg.PctMin > 0) || cfg.PctMax < cfg.PctMin {
		return false
	}
	if cfg.MaWindow <= 0 || cfg.SlopeLookback <= 0 || cfg.ScaleMinutes <= 0 || cfg.ForwardSec <= 0 {
		return false
	}
	if len(cfg.BucketEdges) == 0 {
		return false
	}
	for _, edge := range cfg.BucketEdges {
		start, ok1 := ParseHHMM(edge[0])
		end, ok2 := ParseHHMM(edge[1])
		if !ok1 || !ok2 || start >= end {
			return false
		}
	}
	if len(cfg.UnitCandidates) == 0 {
		return false
	}
	for _, d := range cfg.UnitCandidates {
		if d <= 0 || math.IsNaN(d) || math.IsInf(d, 0) {
			return false
		}
	}
	if !(cfg.SanityLo > 0) || !(cfg.SanityHi > cfg.SanityLo) {
		return false
	}
	return true
}

// EmptyCurve 返回一张全空曲线（含已初始化的 map，避免调用方 nil 判空）。
func EmptyCurve() Curve {
	return Curve{
		Cells:         map[string]float64{},
		CellSamples:   map[string]int{},
		BucketPooled:  map[int]float64{},
		BucketSamples: map[int]int{},
	}
}

// BuildCurve 用历史完整交易日的 5 分钟明细构造分位曲线（不含当日、不含未来）。
func BuildCurve(barsByDay map[string][]Bar, indexBars []IndexBar, today string, cfg Config) Curve {
	curve := EmptyCurve()
	if !validConfig(cfg) {
		return curve
	}
	todayCompact := NormalizeDay(today)
	if todayCompact == "" {
		return curve
	}
	days := make([]string, 0, len(barsByDay))
	byDay := map[string][]Bar{}
	for rawDay, bars := range barsByDay {
		day := NormalizeDay(rawDay)
		if day == "" || day >= todayCompact || len(bars) < cfg.MinBarsPerDay {
			continue
		}
		cp := make([]Bar, len(bars))
		copy(cp, bars)
		sort.SliceStable(cp, func(i, j int) bool { return cp[i].HHMM < cp[j].HHMM })
		byDay[day] = cp
		days = append(days, day)
	}
	sort.Strings(days)
	unique := days[:0]
	for i, day := range days {
		if i > 0 && day == days[i-1] {
			continue
		}
		unique = append(unique, day)
	}
	days = unique
	if len(days) > cfg.CalibDays {
		days = days[len(days)-cfg.CalibDays:]
	}
	if len(days) == 0 {
		return curve
	}
	labels := RegimeLabels(indexBars, todayCompact, cfg)
	cellSamples := map[string][]float64{}
	bucketSamples := map[int][]float64{}
	var all []float64
	cellKey := func(bucket int, regime string) string {
		return itoa(bucket) + "|" + regime
	}
	for _, day := range days {
		bars := byDay[day]
		div, ok := UnitDivisor(bars, cfg.UnitCandidates, cfg.SanityLo, cfg.SanityHi)
		if !ok {
			continue
		}
		minutes := make([]int, len(bars))
		for i, b := range bars {
			if mm, ok := ParseHHMM(b.HHMM); ok {
				minutes[i] = mm
			} else {
				minutes[i] = -1
			}
		}
		regime := normalizeRegime(labels[day])
		cumAmt, cumVol := 0.0, 0.0
		for i, b := range bars {
			amt := b.Amount
			if amt <= 0 && b.Close > 0 && b.Volume > 0 {
				amt = b.Close * b.Volume
			}
			if amt > 0 {
				cumAmt += amt
			}
			if b.Volume > 0 {
				cumVol += b.Volume
			}
			if minutes[i] < 0 {
				continue
			}
			if amt <= 0 || b.Volume <= 0 || b.Close <= 0 || b.Low <= 0 || cumVol <= 0 {
				continue
			}
			vwap := (cumAmt / cumVol) / div
			if vwap <= 0 {
				continue
			}
			forwardLow := 0.0
			found := false
			for j := i + 1; j < len(bars); j++ {
				if minutes[j] < 0 {
					continue
				}
				diffSec := (minutes[j] - minutes[i]) * 60
				if diffSec <= 0 {
					continue
				}
				if diffSec > cfg.ForwardSec {
					break
				}
				if bars[j].Low <= 0 {
					continue
				}
				if !found || bars[j].Low < forwardLow {
					forwardLow = bars[j].Low
					found = true
				}
			}
			if !found {
				continue
			}
			dd := (vwap - forwardLow) / vwap * 100.0
			if dd < 0 {
				dd = 0
			}
			bucket := BucketOf(b.HHMM, cfg.BucketEdges)
			if bucket < 0 {
				continue
			}
			key := cellKey(bucket, regime)
			cellSamples[key] = append(cellSamples[key], dd)
			bucketSamples[bucket] = append(bucketSamples[bucket], dd)
			all = append(all, dd)
		}
	}
	q := 1.0 - cfg.FillProb
	for key, samples := range cellSamples {
		if len(samples) >= cfg.MinSamples {
			curve.Cells[key] = Quantile(samples, q)
			curve.CellSamples[key] = len(samples)
		}
	}
	for bucket, samples := range bucketSamples {
		if len(samples) >= cfg.MinSamples {
			curve.BucketPooled[bucket] = Quantile(samples, q)
			curve.BucketSamples[bucket] = len(samples)
		}
	}
	if len(all) >= cfg.MinSamples {
		curve.All = Quantile(all, q)
		curve.AllSamples = len(all)
		curve.HasAll = true
	}
	return curve
}

// itoa 是包内最小整数转字符串，避免引入 fmt 之外的格式依赖。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ClampPct 把校准值夹到 [pctMin, pctMax]。
func ClampPct(v, pctMin, pctMax float64) float64 {
	if v < pctMin {
		return pctMin
	}
	if v > pctMax {
		return pctMax
	}
	return v
}

// EffectivePct 按 cell → bucket → all → 基础值 的顺序解析生效回踩幅度。
func EffectivePct(base float64, hhmm string, regime string, curve Curve, cfg Config) EffectiveResult {
	if base <= 0 {
		return EffectiveResult{Pct: base, Source: "off", Bucket: -1, Samples: 0}
	}
	bucket := BucketOf(hhmm, cfg.BucketEdges)
	if bucket < 0 {
		return EffectiveResult{Pct: base, Source: "outside_session", Bucket: -1, Samples: 0}
	}
	reg := normalizeRegime(regime)
	key := itoa(bucket) + "|" + reg
	if v, ok := curve.Cells[key]; ok {
		return EffectiveResult{Pct: ClampPct(v, cfg.PctMin, cfg.PctMax), Source: "cell", Bucket: bucket, Samples: curve.CellSamples[key]}
	}
	if v, ok := curve.BucketPooled[bucket]; ok {
		return EffectiveResult{Pct: ClampPct(v, cfg.PctMin, cfg.PctMax), Source: "bucket", Bucket: bucket, Samples: curve.BucketSamples[bucket]}
	}
	if curve.HasAll {
		return EffectiveResult{Pct: ClampPct(curve.All, cfg.PctMin, cfg.PctMax), Source: "all", Bucket: bucket, Samples: curve.AllSamples}
	}
	return EffectiveResult{Pct: base, Source: "fallback_base", Bucket: bucket, Samples: 0}
}

// EffectiveMaxGap 只在“动态开启 + 校准命中(cell/bucket/all) + 基础让价上限>0 + 校准值更大”
// 时放大让价上限；gap_base<=0 是显式下限语义，绝不因动态值更大而重新打开。
func EffectiveMaxGap(gapBase, effPct float64, dynamicOn bool, source string) float64 {
	if gapBase > 0 && dynamicOn && (source == "cell" || source == "bucket" || source == "all") && effPct > gapBase {
		return effPct
	}
	return gapBase
}
