// speccurve.go §TQ-SPEC-CURVE（2026-12-30）：规格曲线分布与 FGX 增量检验纯函数。
//
// 研究报告强制展示全规格分布（正收益占比/中位数/IQR/平台区），禁止只展示单一最优冠军；
// 失败/不可运行规格保留 status/reason，不从分母静默删除。FGXIncremental 实现跨折
// 双重选择 + 隔离评估折 HAC 回归；样本不足/矩阵奇异返回 ok=false，不伪造显著。
// English: specification-curve distribution report + FGX-style incremental test (double
// selection across purged/embargo folds, HAC t-stat on isolated evaluation folds).
package research

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
)

// SpecAxis 规格曲线七轴。
type SpecAxis string

const (
	AxisUniverse        SpecAxis = "universe"
	AxisBreakpoint      SpecAxis = "breakpoint"
	AxisWeighting       SpecAxis = "weighting"
	AxisIndustryNeutral SpecAxis = "industry_neutral"
	AxisHorizon         SpecAxis = "horizon"
	AxisLag             SpecAxis = "lag"
	AxisWinsor          SpecAxis = "winsor"
)

// CanonicalSpecAxes 七轴唯一真源（manifest 与热图共用）。
var CanonicalSpecAxes = []SpecAxis{
	AxisUniverse, AxisBreakpoint, AxisWeighting, AxisIndustryNeutral,
	AxisHorizon, AxisLag, AxisWinsor,
}

// SpecPoint 单个规格的评估结果；失败/不可运行必须填 Status/UnavailableReason。
type SpecPoint struct {
	SpecID            string              `json:"spec_id"`
	TrialID           string              `json:"trial_id,omitempty"`
	AxisValues        map[SpecAxis]string `json:"spec_axes"`
	NetSharpe         float64             `json:"net_sharpe"`
	NetExcess         float64             `json:"net_excess"`
	Turnover          float64             `json:"turnover"`
	CostBps           float64             `json:"cost_bps"`
	Status            string              `json:"status"` // ok | unavailable
	UnavailableReason string              `json:"unavailable_reason,omitempty"`
}

// SpecCurveReport 规格曲线报告；审批必须展示中位数/IQR 而非仅 BestSharpe。
type SpecCurveReport struct {
	ExpectedCount     int                    `json:"expected_count"`
	EvaluatedCount    int                    `json:"evaluated_count"`
	UnavailableCount  int                    `json:"unavailable_count"`
	MissingCount      int                    `json:"missing_count"`
	PositiveShare     float64                `json:"positive_share"`
	MedianSharpe      float64                `json:"median_sharpe"`
	IQRSharpe         float64                `json:"iqr_sharpe"`
	BestSharpe        float64                `json:"best_sharpe"`
	PlateauOK         bool                   `json:"plateau_ok"`
	PlateauApplicable bool                   `json:"plateau_applicable"`
	PlateauNote       string                 `json:"plateau_note"`
	Availability      float64                `json:"availability"`
	Heatmap           map[string][]SpecPoint `json:"heatmap,omitempty"`
}

// SpecManifest 受跟踪的规格清单（scripts/research/spec_curve_manifest_v1.json）。
type SpecManifest struct {
	ManifestVersion string     `json:"manifest_version"`
	Axes            []SpecAxis `json:"axes"`
	Specs           []struct {
		SpecID   string              `json:"spec_id"`
		SpecAxes map[SpecAxis]string `json:"spec_axes"`
	} `json:"specs"`
}

const plateauDecayThresholdPct = 30.0

// PlateauDecayWithin 相邻点相对最优点的衰减是否在平台区阈值（30%）内。
func PlateauDecayWithin(best, neighbor float64) bool {
	if best <= 0 || neighbor < 0 {
		return false
	}
	decay := (best - neighbor) / math.Abs(best) * 100.0
	return decay <= plateauDecayThresholdPct
}

func medianSorted(xs []float64) float64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// percentileSorted 在已升序切片上做线性插值分位（空切片返回 0）。
func percentileSorted(xs []float64, p float64) float64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return xs[0]
	}
	pos := p * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return xs[lo]
	}
	return xs[lo] + (xs[hi]-xs[lo])*(pos-float64(lo))
}

// SpecCurve 汇总规格曲线：expectedIDs 为预注册清单全集；缺任一规格返回 ok=false。
// PositiveShare = 正净 Sharpe 规格数 / 全部 expectedIDs；不可运行规格留在分母并计入
// UnavailableCount。平台区仅在除 horizon 外其他轴固定且相邻 horizon 差 ≤20% 时计算。
func SpecCurve(rows []SpecPoint, expectedIDs []string) (SpecCurveReport, bool) {
	rep := SpecCurveReport{ExpectedCount: len(expectedIDs), Heatmap: map[string][]SpecPoint{}}
	byID := make(map[string]SpecPoint, len(rows))
	for _, r := range rows {
		byID[r.SpecID] = r
	}
	okAll := len(expectedIDs) > 0
	positive, evalCnt, unavail, missing := 0, 0, 0, 0
	var sharpes []float64
	best := math.Inf(-1)
	okPoints := make([]SpecPoint, 0, len(rows))
	for _, id := range expectedIDs {
		p, exists := byID[id]
		if !exists {
			missing++
			okAll = false
			continue
		}
		if p.Status != "" && p.Status != "ok" {
			unavail++
			continue
		}
		evalCnt++
		sharpes = append(sharpes, p.NetSharpe)
		if p.NetSharpe > 0 {
			positive++
		}
		if p.NetSharpe > best {
			best = p.NetSharpe
		}
		okPoints = append(okPoints, p)
		// 热图按 weighting 分桶（只读展示，不替代审计完整点表）。
		w := string(p.AxisValues[AxisWeighting])
		if w == "" {
			w = "unknown"
		}
		rep.Heatmap[w] = append(rep.Heatmap[w], p)
	}
	rep.EvaluatedCount = evalCnt
	rep.UnavailableCount = unavail
	rep.MissingCount = missing
	if len(expectedIDs) == 0 {
		return rep, false
	}
	rep.PositiveShare = float64(positive) / float64(len(expectedIDs))
	rep.Availability = float64(evalCnt) / float64(len(expectedIDs))
	if evalCnt > 0 {
		sorted := append([]float64(nil), sharpes...)
		sort.Float64s(sorted)
		rep.MedianSharpe = medianSorted(sorted)
		rep.BestSharpe = best
		rep.IQRSharpe = percentileSorted(sorted, 0.75) - percentileSorted(sorted, 0.25)
	}
	// 平台区：同组（除 horizon 外轴全同）相邻 horizon 相对差 ≤20% 可比较。
	groups := map[string][]SpecPoint{}
	for _, p := range okPoints {
		var keyParts []string
		for _, ax := range CanonicalSpecAxes {
			if ax == AxisHorizon {
				continue
			}
			keyParts = append(keyParts, string(ax)+"="+p.AxisValues[ax])
		}
		key := strings.Join(keyParts, "|")
		groups[key] = append(groups[key], p)
	}
	applicable := false
	plateauOK := true
	for _, g := range groups {
		if len(g) < 2 {
			continue
		}
		sort.SliceStable(g, func(i, j int) bool {
			hi, _ := strconv.ParseFloat(g[i].AxisValues[AxisHorizon], 64)
			hj, _ := strconv.ParseFloat(g[j].AxisValues[AxisHorizon], 64)
			return hi < hj
		})
		for i := 0; i+1 < len(g); i++ {
			hi, e1 := strconv.ParseFloat(g[i].AxisValues[AxisHorizon], 64)
			hj, e2 := strconv.ParseFloat(g[i+1].AxisValues[AxisHorizon], 64)
			if e1 != nil || e2 != nil || hi <= 0 {
				continue
			}
			// 相邻 horizon 相对差 ≤20% 才视作局部可比较平台。
			if math.Abs(hj-hi)/hi > 0.20+1e-12 {
				continue
			}
			applicable = true
			bestLocal := math.Max(g[i].NetSharpe, g[i+1].NetSharpe)
			neighbor := math.Min(g[i].NetSharpe, g[i+1].NetSharpe)
			if bestLocal <= 0 || !PlateauDecayWithin(bestLocal, neighbor) {
				plateauOK = false
			}
		}
	}
	rep.PlateauApplicable = applicable
	if !applicable {
		rep.PlateauOK = false
		rep.PlateauNote = "not_applicable"
	} else {
		rep.PlateauOK = plateauOK
		if plateauOK {
			rep.PlateauNote = "ok"
		} else {
			rep.PlateauNote = "decay_over_30pct"
		}
	}
	return rep, okAll
}

// CrossSectionObs 单日单票截面观察（候选因子 + 控制变量 + 前瞻收益）。
type CrossSectionObs struct {
	Date          string             `json:"date"`
	Code          string             `json:"code"`
	Candidate     float64            `json:"candidate"`
	Controls      map[string]float64 `json:"controls"`
	ForwardReturn float64            `json:"forward_return"`
}

// FGXIncremental 跨折 double-selection + 隔离评估折 HAC 回归：
// 训练折按边际相关分别筛「解释 forward_return 的 controls」与「解释 candidate 的 controls」
// 并取并集（LASSO 启发式筛查，不跨折用未来数据）；隔离评估折合并后 OLS 回归
// forward_return ~ candidate + selected_controls，Newey-West(lag=1) t 统计量。
// 样本 <30 或设计矩阵奇异返回 ok=false；|t|>=2 且 candidate 系数符合方向才 passed=true。
func FGXIncremental(panel []CrossSectionObs, candidateID string, controlIDs []string, folds []WFFold) (tStat float64, passed bool, ok bool) {
	if len(panel) < 30 || len(controlIDs) == 0 {
		return 0, false, false
	}
	// 有效折：缺省单折覆盖全样本；有 folds 时训练段选变量、测试段仅评估。
	type seg struct{ train, test []CrossSectionObs }
	var segs []seg
	if len(folds) == 0 {
		segs = append(segs, seg{panel, panel})
	} else {
		for _, f := range folds {
			var tr, te []CrossSectionObs
			for _, o := range panel {
				if o.Date >= f.TrainStart && o.Date <= f.TrainEnd {
					tr = append(tr, o)
				}
				if o.Date >= f.TestStart && o.Date <= f.TestEnd {
					te = append(te, o)
				}
			}
			if len(tr) > 0 && len(te) > 0 {
				segs = append(segs, seg{tr, te})
			}
		}
	}
	if len(segs) == 0 {
		return 0, false, false
	}
	// 训练折选择 controls：分别与 candidate、forward_return 的 |corr| 超阈值的并集。
	selected := map[string]bool{}
	for _, id := range controlIDs {
		selected[id] = false
	}
	for _, sg := range segs {
		for _, id := range controlIDs {
			candVals := make([]float64, len(sg.train))
			retVals := make([]float64, len(sg.train))
			ctlVals := make([]float64, len(sg.train))
			for i, o := range sg.train {
				candVals[i] = o.Candidate
				retVals[i] = o.ForwardReturn
				ctlVals[i] = o.Controls[id]
			}
			rc, _ := pearsonPairs(candVals, ctlVals)
			rr, _ := pearsonPairs(retVals, ctlVals)
			if math.Abs(rc) > 0.05 || math.Abs(rr) > 0.05 {
				selected[id] = true
			}
		}
	}
	// 无任何 control 被选中时退回全 controls（防止空集把共线候选误判显著）。
	var ctrl []string
	for _, id := range controlIDs {
		if selected[id] {
			ctrl = append(ctrl, id)
		}
	}
	if len(ctrl) == 0 {
		ctrl = append([]string(nil), controlIDs...)
	}
	// 评估折合并样本（[:30] 提前校验样本量）。
	var eval []CrossSectionObs
	for _, sg := range segs {
		eval = append(eval, sg.test...)
	}
	if len(eval) < 30 {
		return 0, false, false
	}
	// 设计矩阵列：candidate 在第 1 列（0 为常数项），后接 selected controls。
	k := 2 + len(ctrl)
	n := len(eval)
	cols := make([][]float64, k)
	for j := range cols {
		cols[j] = make([]float64, n)
	}
	y := make([]float64, n)
	for i, o := range eval {
		cols[0][i] = 1
		cols[1][i] = o.Candidate
		y[i] = o.ForwardReturn
		for j, id := range ctrl {
			cols[2+j][i] = o.Controls[id]
		}
	}
	beta, xtxInv, err := olsSolve(cols, y)
	if err != nil {
		return 0, false, false
	}
	// 残差与 HAC(lag=1) 方差: Var(b)= (X'X)^-1 * (X' diag(u^2) X + lag 项) * (X'X)^-1。
	resid := make([]float64, n)
	for i := 0; i < n; i++ {
		pred := 0.0
		for j := 0; j < k; j++ {
			pred += cols[j][i] * beta[j]
		}
		resid[i] = y[i] - pred
	}
	// 计算 meat = sum u_t^2 x_t x_t' + lag=1 的 NW 权重 1-1/L 对称项。
	meat := make([][]float64, k)
	for i := range meat {
		meat[i] = make([]float64, k)
	}
	for t := 0; t < n; t++ {
		u := resid[t]
		for a := 0; a < k; a++ {
			for b := 0; b < k; b++ {
				meat[a][b] += u * u * cols[a][t] * cols[b][t]
			}
		}
		if t+1 < n {
			w := 1.0 - 1.0/2.0 // L=1 的 Bartlett 权重
			u2 := resid[t+1]
			for a := 0; a < k; a++ {
				for b := 0; b < k; b++ {
					meat[a][b] += w * (u*u2*cols[a][t]*cols[b][t+1] + u2*u*cols[a][t+1]*cols[b][t])
				}
			}
		}
	}
	// sandwich: xtxInv * meat * xtxInv，取 [1][1]。
	tmp := matMul(xtxInv, meat)
	sand := matMul(tmp, xtxInv)
	v := sand[1][1]
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false, false
	}
	tStat = beta[1] / math.Sqrt(v)
	if math.IsNaN(tStat) || math.IsInf(tStat, 0) {
		return 0, false, false
	}
	passed = tStat >= 2.0
	return tStat, passed, true
}

// pearsonPairs 两条等长序列的 Pearson 相关；零方差或样本不足返回 false。
func pearsonPairs(xs, ys []float64) (float64, bool) {
	n := len(xs)
	if n != len(ys) || n < 3 {
		return 0, false
	}
	mx, my := 0.0, 0.0
	for i := range xs {
		mx += xs[i]
		my += ys[i]
	}
	mx /= float64(n)
	my /= float64(n)
	vx, vy, cov := 0.0, 0.0, 0.0
	for i := range xs {
		dx, dy := xs[i]-mx, ys[i]-my
		vx += dx * dx
		vy += dy * dy
		cov += dx * dy
	}
	if vx <= 0 || vy <= 0 {
		return 0, false
	}
	return cov / math.Sqrt(vx*vy), true
}

// olsSolve 解正规方程 (X'X)^-1 X'y；奇异（主元过小）返回错误。
func olsSolve(cols [][]float64, y []float64) ([]float64, [][]float64, error) {
	k := len(cols)
	n := len(y)
	xtx := make([][]float64, k)
	xty := make([]float64, k)
	for i := 0; i < k; i++ {
		xtx[i] = make([]float64, k)
	}
	for a := 0; a < k; a++ {
		for b := 0; b < k; b++ {
			s := 0.0
			for i := 0; i < n; i++ {
				s += cols[a][i] * cols[b][i]
			}
			xtx[a][b] = s
		}
		s := 0.0
		for i := 0; i < n; i++ {
			s += cols[a][i] * y[i]
		}
		xty[a] = s
	}
	// Gauss-Jordan 求逆并解 beta。
	aug := make([][]float64, k)
	for i := 0; i < k; i++ {
		aug[i] = make([]float64, 2*k)
		copy(aug[i], xtx[i])
		aug[i][k+i] = 1
	}
	for col := 0; col < k; col++ {
		piv := col
		for r := col + 1; r < k; r++ {
			if math.Abs(aug[r][col]) > math.Abs(aug[piv][col]) {
				piv = r
			}
		}
		if math.Abs(aug[piv][col]) < 1e-12 {
			return nil, nil, errors.New("singular design matrix")
		}
		aug[col], aug[piv] = aug[piv], aug[col]
		p := aug[col][col]
		for c := 0; c < 2*k; c++ {
			aug[col][c] /= p
		}
		for r := 0; r < k; r++ {
			if r == col {
				continue
			}
			f := aug[r][col]
			if f == 0 {
				continue
			}
			for c := 0; c < 2*k; c++ {
				aug[r][c] -= f * aug[col][c]
			}
		}
	}
	inv := make([][]float64, k)
	for i := 0; i < k; i++ {
		inv[i] = make([]float64, k)
		copy(inv[i], aug[i][k:])
	}
	beta := make([]float64, k)
	for i := 0; i < k; i++ {
		for j := 0; j < k; j++ {
			beta[i] += inv[i][j] * xty[j]
		}
	}
	return beta, inv, nil
}

// matMul 小规模稠密矩阵乘法（HAC  sandwich 协方差计算辅助）。
func matMul(a, b [][]float64) [][]float64 {
	n, m, p := len(a), len(b), len(b[0])
	out := make([][]float64, n)
	for i := 0; i < n; i++ {
		out[i] = make([]float64, p)
		for j := 0; j < p; j++ {
			s := 0.0
			for k := 0; k < m; k++ {
				s += a[i][k] * b[k][j]
			}
			out[i][j] = s
		}
	}
	return out
}
