// §W10 板块四象限：观测 → 评估 → 优化 → 候选（2026-12-08）。
//
// 四层链路的分工（方案 docs/PLAN_TREND_T_AND_PAPER_PARITY_20261208.md W10）：
//   - 观测：scripts/carrier_hot_reload_gz.py 与载体同一次计算写 live.db.sector_quadrant_obs
//     （含四维读数与当日象限）。本文件只补它算不出来的前瞻收益/振幅（要日线与成分表）。
//   - 评估：按象限统计前瞻 5 日收益均值、胜率、最大回撤、做 T 可行率，套死目标函数。
//   - 优化：只搜真正影响分类的三个阈值（rps_strong / crowd_hot / breadth_line）。
//     min_members 是成组下限、momentum 阈值未接入四象限分类（如实说明，不假装能调）。
//   - 候选：最优阈值落 research_candidates(kind='sector_quadrant')，走既有审批流；
//     审批后只写影子参数 JSON，不直接改实盘（切硬要改常量并重烘，属于人工动作）。
//
// 阈值默认值的唯一真源仍是 internal/config/carrier_knobs.go；本文件不复制判据数值，
// 只从那里取一份当搜索起点（否则两处会漂）。
// English: sector-quadrant observation/evaluation/optimization/candidate pipeline. Observation rows
// are written by the same calculation the carrier uses; this file backfills forward returns,
// evaluates quadrants against the frozen objective, searches the three classification thresholds,
// and emits a candidate through the existing approval flow. Threshold defaults come from
// internal/config/carrier_knobs.go — no duplicated constants here.
package research

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"sort"
	"strconv"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// SectorQuadrantKind 候选类型（research_candidates.kind）。
// English: candidate kind for quadrant-threshold proposals.
const SectorQuadrantKind = "sector_quadrant"

// 象限名（与 Python 侧 _sector_trend_of 的返回值逐字一致，载体按这四个词分支）。
const (
	QuadOffense  = "offense"
	QuadOverheat = "overheat"
	QuadLatent   = "latent"
	QuadRetreat  = "retreat"
	QuadUnknown  = "unknown"
)

// 目标函数默认系数（W10.4 写死，owner 已裁）。
// 权重对 retreat 取 -1：它衡量的是"该避开的板块真的在跌吗"，避开亏损本身就是收益。
const (
	sqDefaultLambda = 0.5
	sqDefaultMu     = 0.2
	// sqTRFeasibleAmp 做 T 可行率的振幅门槛（%）：低于它当天几乎没有回转空间。
	sqTRFeasibleAmp = 2.0
	// sqMinQuadRows 每个象限至少这么多观测才参与打分（样本太薄的目标函数没有意义）。
	sqMinQuadRows = 3
	// sqDefaultWindowDays 默认回看多少个观测日（约半年交易日）。
	sqDefaultWindowDays = 120
	// sqShadowObserveDays 审批后影子观察的交易日数（跑满再谈切硬）。
	sqShadowObserveDays = 5
)

// SectorQuadrantParams 一次评估/搜索用的阈值与目标函数系数。
// English: thresholds and objective coefficients for one evaluation/search round.
type SectorQuadrantParams struct {
	RpsStrong   float64            `json:"rps_strong"`
	CrowdHot    float64            `json:"crowd_hot"`
	BreadthLine float64            `json:"breadth_line"`
	MinMembers  int                `json:"min_members"`
	Lambda      float64            `json:"lambda"`
	Mu          float64            `json:"mu"`
	Weights     map[string]float64 `json:"weights"`
}

// DefaultSectorQuadrantParams 出厂参数（阈值取自 carrier_knobs.go，系数按 owner 裁决）。
// English: factory params — thresholds from carrier_knobs.go, coefficients per owner decision.
func DefaultSectorQuadrantParams() SectorQuadrantParams {
	return SectorQuadrantParams{
		RpsStrong:   config.CarrierSectorRpsStrong(),
		CrowdHot:    config.CarrierSectorCrowdHot(),
		BreadthLine: config.CarrierSectorBreadthLine(),
		MinMembers:  config.CarrierSectorMinMembers(),
		Lambda:      sqDefaultLambda,
		Mu:          sqDefaultMu,
		Weights: map[string]float64{
			QuadOffense:  1.0,
			QuadOverheat: 0.5,
			QuadLatent:   0.3,
			QuadRetreat:  -1.0,
		},
	}
}

// fill 补齐零值（读取候选 JSON 时缺键走出厂；显式 0 的 min_members 也视为缺省，
// 因为 0 个成员成立不了板块，不可能是有效配置）。
func (p *SectorQuadrantParams) fill() {
	d := DefaultSectorQuadrantParams()
	if p.RpsStrong <= 0 {
		p.RpsStrong = d.RpsStrong
	}
	if p.CrowdHot <= 0 {
		p.CrowdHot = d.CrowdHot
	}
	if p.BreadthLine <= 0 {
		p.BreadthLine = d.BreadthLine
	}
	if p.MinMembers <= 0 {
		p.MinMembers = d.MinMembers
	}
	if p.Lambda <= 0 {
		p.Lambda = d.Lambda
	}
	if p.Mu <= 0 {
		p.Mu = d.Mu
	}
	if len(p.Weights) == 0 {
		p.Weights = d.Weights
	}
}

// QuadrantStat 单象限统计。
// English: per-quadrant statistics.
type QuadrantStat struct {
	Rows    int     `json:"rows"`
	RetMean float64 `json:"ret_mean_pct"` // 前瞻 5 日收益均值（百分点）
	WinRate float64 `json:"win_rate"`     // 前瞻 5 日为正的比例
}

// SectorQuadrantEval 一次评估结果（含影子/生效两组参数，W10.6 归因）。
// English: one evaluation result, carrying both the shadow and effective parameter sets.
type SectorQuadrantEval struct {
	Params    SectorQuadrantParams    `json:"params"`
	Quadrants map[string]QuadrantStat `json:"quadrants"`
	Samples   int                     `json:"samples"`
	Days      int                     `json:"days"`
	TRate     float64                 `json:"t_feasible_rate"`
	MaxDD     float64                 `json:"max_dd_pct"`
	Objective float64                 `json:"objective"`
	// Baseline 是"生效阈值"跑出来的同一套读数：只有影子确实更好才值得提候选。
	BaselineObjective float64 `json:"baseline_objective"`
	ImprovementPct    float64 `json:"improvement_pct"`
}

// ClassifySectorQuadrant 用给定阈值给一行观测分类（对外只读入口）。
//
// 存在的理由（W10.6 归因）：灰度期要能回答"同一天同一板块，影子阈值会判成什么"。
// obs 表里存的是**原始横截面读数**（rps20/crowd_pct/breadth），分类只依赖这三个数与阈值，
// 所以读面拿影子参数重算一遍就能得到影子象限，不需要另开一列（表结构按方案"只增不改"）。
// English: exported classifier so the read layer can recompute the shadow quadrant from the
// stored raw readings during the grayscale window (W10.6 attribution), without a schema change.
func ClassifySectorQuadrant(o store.SectorQuadrantObs, p SectorQuadrantParams) string {
	p.fill()
	return classSectorQuadrant(o, p)
}

// classSectorQuadrant 四象限分类（与 Python 侧逐字同形，改一处必须同批改另一处）。
// English: classifies one observation; mirrors the Python implementation exactly.
func classSectorQuadrant(o store.SectorQuadrantObs, p SectorQuadrantParams) string {
	if o.RPS20 >= p.RpsStrong && o.CrowdPct < p.CrowdHot {
		return QuadOffense
	}
	if o.RPS20 >= p.RpsStrong {
		return QuadOverheat
	}
	if o.CrowdPct < p.CrowdHot && o.Breadth >= p.BreadthLine {
		return QuadLatent
	}
	return QuadRetreat
}

// EvaluateSectorQuadrants 按给定阈值统计四象限并算目标函数。
//
// 口径（写死在这里，别处不要另算一份）：
//   - 收益是**百分点**：obs.fwd5 是小数涨幅，显示层乘 100；
//   - 最大回撤用各观测日全部样本的前瞻 1 日收益等权链式净值算出（日频再平衡近似），
//     没有 fwd1 的日子跳过——它不是"板块指数的真实回撤"，是一个同口径可比的代理值；
//   - 做 T 可行率只统计 offense 象限（做 T 的对象是持仓，而持仓来自进攻池），
//     定义是振幅 ≥ sqTRFeasibleAmp% 的观测占比。
//
// English: computes per-quadrant forward-5d statistics, max drawdown (equal-weight daily fwd1
// chained) and the T-feasibility rate over the offense quadrant.
func EvaluateSectorQuadrants(obs []store.SectorQuadrantObs, p SectorQuadrantParams) SectorQuadrantEval {
	p.fill()
	ev := SectorQuadrantEval{Params: p, Quadrants: map[string]QuadrantStat{}}
	type acc struct {
		rows, wins int
		sumRet     float64
	}
	perQ := map[string]*acc{}
	dayRet := map[string][]float64{}
	offAmp, offAmpFeasible := 0, 0
	days := map[string]bool{}
	for _, o := range obs {
		q := classSectorQuadrant(o, p)
		if o.HasFwd5 {
			a := perQ[q]
			if a == nil {
				a = &acc{}
				perQ[q] = a
			}
			a.rows++
			a.sumRet += o.Fwd5
			if o.Fwd5 > 0 {
				a.wins++
			}
			ev.Samples++
			days[o.Day] = true
		}
		if o.HasFwd1 {
			dayRet[o.Day] = append(dayRet[o.Day], o.Fwd1)
		}
		if q == QuadOffense && o.HasAmpPct {
			offAmp++
			if o.AmpPct*100.0 >= sqTRFeasibleAmp {
				offAmpFeasible++
			}
		}
	}
	for _, q := range []string{QuadOffense, QuadOverheat, QuadLatent, QuadRetreat} {
		a := perQ[q]
		if a == nil {
			ev.Quadrants[q] = QuadrantStat{}
			continue
		}
		stat := QuadrantStat{Rows: a.rows}
		if a.rows > 0 {
			stat.RetMean = a.sumRet / float64(a.rows) * 100.0
			stat.WinRate = float64(a.wins) / float64(a.rows)
		}
		ev.Quadrants[q] = stat
	}
	ev.Days = len(days)
	if offAmp > 0 {
		ev.TRate = float64(offAmpFeasible) / float64(offAmp)
	}
	ev.MaxDD = maxDrawdownPct(dayRet)
	ev.Objective = objectiveOf(ev, p)
	return ev
}

// maxDrawdownPct 等权日频净值路径的最大回撤（百分点）。
// English: max drawdown of the equal-weight daily equity path, in percentage points.
func maxDrawdownPct(dayRet map[string][]float64) float64 {
	if len(dayRet) == 0 {
		return 0
	}
	days := make([]string, 0, len(dayRet))
	for d := range dayRet {
		days = append(days, d)
	}
	sort.Strings(days)
	equity, peak, maxDD := 1.0, 1.0, 0.0
	for _, d := range days {
		rs := dayRet[d]
		if len(rs) == 0 {
			continue
		}
		var sum float64
		for _, r := range rs {
			sum += r
		}
		mean := sum / float64(len(rs))
		equity *= 1.0 + mean
		if equity > peak {
			peak = equity
		}
		if peak > 0 {
			if dd := (peak - equity) / peak; dd > maxDD {
				maxDD = dd
			}
		}
	}
	return maxDD * 100.0
}

// objectiveOf 目标函数（W10.4 写死）：Σ w_象限 × 前瞻5日收益均值 − λ×最大回撤 + μ×做T可行率。
// 恒等项之外不加任何"看起来更聪明"的修正——目标函数一旦偷偷加了项，历史评估就不可比了。
// English: the frozen objective function; no extra terms so historical evaluations stay comparable.
func objectiveOf(ev SectorQuadrantEval, p SectorQuadrantParams) float64 {
	score := 0.0
	for q, stat := range ev.Quadrants {
		if w, ok := p.Weights[q]; ok {
			score += w * stat.RetMean
		}
	}
	score -= p.Lambda * ev.MaxDD
	score += p.Mu * ev.TRate
	return score
}

// SectorQuadrantSearchResult 搜索产出（最优 + 生效基线 + 实际评估次数）。
// English: search outcome — best set, effective baseline, and the number of combos evaluated.
type SectorQuadrantSearchResult struct {
	Best     SectorQuadrantEval
	Baseline SectorQuadrantEval
	Evals    int
}

// OptimizeSectorQuadrant 三阈值网格搜索（只调真正影响分类的三项）。
//
// 网格刻意取得窄：rps 60–85 每 5 一格、crowd 70–90 每 5 一格、breadth 0.40–0.60 每 0.05 一格。
// 阈值是**分位数**，超出这个范围在现网样本里等于把某一象限清空，搜索会退化成"永远 retreat"，
// 那种"最优"没有意义。MaxEvals 是防御性上限（默认 200），命中上限按网格遍历顺序截断并留痕。
//
// English: narrow 3-threshold grid search over the classification cut-offs; quantile thresholds
// outside this range would empty a quadrant and degenerate into "always retreat".
func OptimizeSectorQuadrant(obs []store.SectorQuadrantObs, base SectorQuadrantParams, maxEvals int) SectorQuadrantSearchResult {
	base.fill()
	res := SectorQuadrantSearchResult{Baseline: EvaluateSectorQuadrants(obs, base)}
	res.Best = res.Baseline
	if maxEvals <= 0 {
		maxEvals = 200
	}
	rpsVals := []float64{60, 65, 70, 75, 80, 85}
	crowdVals := []float64{70, 75, 80, 85, 90}
	breadthVals := []float64{0.40, 0.45, 0.50, 0.55, 0.60}
	evaluated := 0
	for _, rps := range rpsVals {
		for _, crowd := range crowdVals {
			for _, breadth := range breadthVals {
				if evaluated >= maxEvals {
					log.Printf("[sector-quadrant] 搜索命中上限 max_evals=%d，网格截断（保留已评估的最优）", maxEvals)
					res.Evals = evaluated
					return res
				}
				p := base
				p.RpsStrong, p.CrowdHot, p.BreadthLine = rps, crowd, breadth
				ev := EvaluateSectorQuadrants(obs, p)
				evaluated++
				// 四象限都必须有足够样本，否则目标函数只是"某一格碰巧多/少几只票"的噪声。
				if !quadrantSamplesOK(ev) {
					continue
				}
				if ev.Objective > res.Best.Objective {
					res.Best = ev
				}
			}
		}
	}
	res.Evals = evaluated
	if res.Baseline.Objective > 0 {
		res.Best.ImprovementPct = (res.Best.Objective - res.Baseline.Objective) / math.Abs(res.Baseline.Objective) * 100.0
	}
	res.Best.BaselineObjective = res.Baseline.Objective
	return res
}

// quadrantSamplesOK 四象限样本量校验（样本不足的组合不参与比较）。
// English: guards against combos that starve a quadrant.
func quadrantSamplesOK(ev SectorQuadrantEval) bool {
	for _, q := range []string{QuadOffense, QuadOverheat, QuadLatent, QuadRetreat} {
		if ev.Quadrants[q].Rows < sqMinQuadRows {
			return false
		}
	}
	return true
}

// SectorQuadrantRunOptions 一次优化任务的入参。
// English: arguments for one optimization task run.
type SectorQuadrantRunOptions struct {
	LiveDB         *store.DB // live.db：观测/评估/成分表
	MarketDB       *store.DB // trading.db：全市场日线（回填前瞻收益用）；nil 则退回 LiveDB
	ResearchDB     *store.DB // trading.db：候选表
	TaskID         int64
	Until          string // 截止日（紧凑 YYYYMMDD，通常=今日）
	MaxEvals       int
	BackfillDays   int
	WriteCandidate bool
	WindowDays     int
}

// SectorQuadrantReport 任务产出（日志与 result_text 用）。
// English: task output summary.
type SectorQuadrantReport struct {
	Backfill    store.SectorQuadrantBackfillStats
	Baseline    SectorQuadrantEval
	Best        SectorQuadrantEval
	Evals       int
	CandidateID int64
	ObsRows     int
	Days        int
	EvalID      int64
}

// RunSectorQuadrant 执行整条链路：回填 → 读观测 → 评估/搜索 → 落评估 → 提候选。
//
// 任何一步失败都直接返回错误（由 run-task 判任务红），不做"降级成空结果"——
// 一份看起来成功的空评估会让审批人以为阈值已经验证过。
// English: runs backfill → load → evaluate/search → persist evaluation → emit candidate. Failures
// surface as task errors instead of silently degrading to an empty "success".
func RunSectorQuadrant(o SectorQuadrantRunOptions) (SectorQuadrantReport, error) {
	var rep SectorQuadrantReport
	if o.LiveDB == nil {
		return rep, fmt.Errorf("四象限任务缺少 live.db")
	}
	if o.Until == "" {
		o.Until = cntime.Now().Format("20060102")
	}
	if o.WindowDays <= 0 {
		o.WindowDays = sqDefaultWindowDays
	}
	// 观测行在 live.db，全市场日线只装在 trading.db（live.db 的 daily 只有几十只持仓/估值票）。
	// 回填必须"写 live.db、读 MarketDB"，否则每一天都判成无日历、fwd1/3/5 结构性全 NULL。
	// English: write observations to live.db but read daily bars from MarketDB (trading.db).
	st, err := o.LiveDB.BackfillSectorQuadrantForwardWith(o.MarketDB, o.Until, o.BackfillDays)
	if err != nil {
		return rep, fmt.Errorf("回填前瞻收益失败: %w", err)
	}
	rep.Backfill = st
	log.Printf("[sector-quadrant] SECTOR_QUADRANT_BACKFILL days=%d filled=%d rows=%d no_calendar=%d until=%s",
		st.ScannedDays, st.FilledDays, st.Rows, st.NoCalendar, o.Until)

	obs, err := o.LiveDB.SectorQuadrantObsRange("", o.Until)
	if err != nil {
		return rep, fmt.Errorf("读取四象限观测失败: %w", err)
	}
	obs = trimToLastDays(obs, o.WindowDays)
	rep.ObsRows = len(obs)
	rep.Days = countDistinctDays(obs)
	if len(obs) == 0 {
		return rep, fmt.Errorf("sector_quadrant_obs 在 %s 之前没有任何观测行", o.Until)
	}

	base := DefaultSectorQuadrantParams()
	search := OptimizeSectorQuadrant(obs, base, o.MaxEvals)
	rep.Baseline, rep.Best, rep.Evals = search.Baseline, search.Best, search.Evals

	// 评估与观测同库（live.db），候选走 researchDB（trading.db）——与前端读面、审批面同源。
	paramsJSON := map[string]any{
		"params":            rep.Best.Params,
		"baseline":          rep.Baseline,
		"shadow":            rep.Best,
		"baseline_params":   base,
		"window_days":       o.WindowDays,
		"search_evals":      rep.Evals,
		"quadrant_min_rows": sqMinQuadRows,
	}
	pj, _ := json.Marshal(paramsJSON)
	row := store.SectorQuadrantEvalRow{
		TaskID:       o.TaskID,
		ParamsJSON:   string(pj),
		OffenseRet:   rep.Best.Quadrants[QuadOffense].RetMean,
		OverheatRet:  rep.Best.Quadrants[QuadOverheat].RetMean,
		LatentRet:    rep.Best.Quadrants[QuadLatent].RetMean,
		RetreatRet:   rep.Best.Quadrants[QuadRetreat].RetMean,
		OffenseTRate: rep.Best.TRate,
		MaxDD:        rep.Best.MaxDD,
		Objective:    rep.Best.Objective,
		CreatedAt:    cntime.Now().Format("2006-01-02 15:04:05"),
	}
	id, err := o.LiveDB.SaveSectorQuadrantEval(row)
	if err != nil {
		return rep, fmt.Errorf("写四象限评估失败: %w", err)
	}
	rep.EvalID = id
	log.Printf("[sector-quadrant] SECTOR_QUADRANT_EVAL rows=%d days=%d samples=%d evals=%d baseline_obj=%.4f best_obj=%.4f improve=%.2f%% max_dd=%.2f t_rate=%.2f",
		rep.ObsRows, rep.Days, rep.Best.Samples, rep.Evals, rep.Baseline.Objective,
		rep.Best.Objective, rep.Best.ImprovementPct, rep.Best.MaxDD, rep.Best.TRate)
	for _, q := range []string{QuadOffense, QuadOverheat, QuadLatent, QuadRetreat} {
		s := rep.Best.Quadrants[q]
		log.Printf("[sector-quadrant]   %-8s rows=%d ret5=%.2f%% win=%.0f%%", q, s.Rows, s.RetMean, s.WinRate*100)
	}

	if !o.WriteCandidate || o.ResearchDB == nil {
		return rep, nil
	}
	// 与生效阈值逐项相同（或更差）就不生成候选：一份"改动为零"的候选只会消耗一次审批。
	if rep.Best.ImprovementPct <= 0 || sameThresholds(rep.Best.Params, base) {
		log.Printf("[sector-quadrant] SECTOR_QUADRANT_CANDIDATE skipped reason=no_improvement improve=%.2f%%",
			rep.Best.ImprovementPct)
		return rep, nil
	}
	dup, err := hasRecentSectorQuadrantCandidate(o.ResearchDB, rep.Best.Params, o.Until)
	if err != nil {
		return rep, fmt.Errorf("检查重复候选失败: %w", err)
	}
	if dup {
		log.Printf("[sector-quadrant] SECTOR_QUADRANT_CANDIDATE skipped reason=duplicate")
		return rep, nil
	}
	paramsBytes, _ := json.Marshal(rep.Best.Params)
	cand := &store.Candidate{
		Kind:      SectorQuadrantKind,
		Status:    store.CandProposed,
		Factors:   "[]",
		Weights:   "{}",
		Metric:    rep.Best.Objective,
		AvgExcess: rep.Best.ImprovementPct,
		Horizon:   5,
		Reason: fmt.Sprintf("板块四象限阈值：RPS20≥%.0f / 拥挤<%.0f / 宽度≥%.2f（样本 %d 行 / %d 日，目标函数 %.2f→%.2f，%+.1f%%）",
			rep.Best.Params.RpsStrong, rep.Best.Params.CrowdHot, rep.Best.Params.BreadthLine,
			rep.Best.Samples, rep.Days, rep.Baseline.Objective, rep.Best.Objective, rep.Best.ImprovementPct),
		Guard:  quadrantGuard(rep.Best.ImprovementPct),
		Params: string(paramsBytes),
		Fidelity: "近似输入：日K回放 + 板块成员中位数。前瞻收益是成员收盘价中位数涨幅，" +
			"不是可交易指数；做T可行率按当日振幅代理，未计入滑点与流动性。审批只写影子参数，切硬需改常量并重烘。",
	}
	cid, err := o.ResearchDB.SaveCandidate(cand)
	if err != nil {
		return rep, fmt.Errorf("写候选失败: %w", err)
	}
	rep.CandidateID = cid
	log.Printf("[sector-quadrant] SECTOR_QUADRANT_CANDIDATE id=%d rps=%.0f crowd=%.0f breadth=%.2f miner=%d obj=%.4f improve=%.2f%% eval_id=%d",
		cid, rep.Best.Params.RpsStrong, rep.Best.Params.CrowdHot, rep.Best.Params.BreadthLine,
		rep.Best.Params.MinMembers, rep.Best.Objective, rep.Best.ImprovementPct, rep.EvalID)
	return rep, nil
}

// quadrantGuard 按改进幅度分档（与既有候选的 strong/standard/weak 词表同形）。
// English: maps the improvement to the existing guard vocabulary.
func quadrantGuard(improvePct float64) string {
	switch {
	case improvePct >= 15:
		return "strong"
	case improvePct >= 5:
		return "standard"
	default:
		return "weak"
	}
}

// sameThresholds 三个可调阈值是否与基线一致（系数不算"改动"）。
// English: reports whether the three tunable thresholds equal the baseline.
func sameThresholds(a, b SectorQuadrantParams) bool {
	return a.RpsStrong == b.RpsStrong && a.CrowdHot == b.CrowdHot && a.BreadthLine == b.BreadthLine
}

// hasRecentSectorQuadrantCandidate 近 7 天是否已有相同阈值的待审候选（避免每晚重复堆积）。
// English: dedupes against recent proposed quadrant candidates with identical thresholds.
func hasRecentSectorQuadrantCandidate(db *store.DB, p SectorQuadrantParams, until string) (bool, error) {
	list, err := db.ListCandidates(store.CandProposed)
	if err != nil {
		return false, err
	}
	cutoff, err := tradeDayOffset(until, -7)
	if err != nil {
		cutoff = ""
	}
	for _, c := range list {
		if c.Kind != SectorQuadrantKind {
			continue
		}
		if cutoff != "" && c.CreatedAt < cutoff {
			continue
		}
		var got SectorQuadrantParams
		if json.Unmarshal([]byte(c.Params), &got) != nil {
			continue
		}
		if sameThresholds(got, p) {
			return true, nil
		}
	}
	return false, nil
}

// tradeDayOffset 按自然日近似偏移（去重的粗粒度窗口，不要求是交易日）。
// English: coarse calendar offset for the dedupe window.
func tradeDayOffset(day string, deltaDays int) (string, error) {
	t, err := time.Parse("20060102", day)
	if err != nil {
		return "", err
	}
	return t.AddDate(0, 0, deltaDays).Format("20060102"), nil
}

// trimToLastDays 只保留最后 n 个观测日的行（升序数据，从尾部往回数）。
// English: keeps only the last n observation days.
func trimToLastDays(obs []store.SectorQuadrantObs, n int) []store.SectorQuadrantObs {
	if n <= 0 || len(obs) == 0 {
		return obs
	}
	seen := map[string]bool{}
	seenCount := 0
	cut := 0
	for i := len(obs) - 1; i >= 0; i-- {
		if !seen[obs[i].Day] {
			seen[obs[i].Day] = true
			seenCount++
			if seenCount > n {
				cut = i + 1
				break
			}
		}
	}
	if cut > 0 {
		return obs[cut:]
	}
	return obs
}

func countDistinctDays(obs []store.SectorQuadrantObs) int {
	seen := map[string]bool{}
	for _, o := range obs {
		seen[o.Day] = true
	}
	return len(seen)
}

// ---------------------------------------------------------------------------
// 影子参数（审批后的第一步：只写 JSON，不碰实盘常量）
// ---------------------------------------------------------------------------

// SectorQuadrantShadow 影子参数文件结构（审批后写，观察期内用于归因对比）。
// English: shadow-parameter file written after approval, used for attribution during observation.
type SectorQuadrantShadow struct {
	CandidateID int64                `json:"candidate_id"`
	AppliedAt   string               `json:"applied_at"`
	Status      string               `json:"status"` // shadow
	ObserveDays int                  `json:"observe_days"`
	Shadow      SectorQuadrantParams `json:"shadow"`
	Effective   SectorQuadrantParams `json:"effective"`
	Note        string               `json:"note"`
}

// SectorQuadrantShadowPath 影子参数文件路径（与 grayscale_rules.json 同目录）。
// English: path of the shadow-parameter file.
func SectorQuadrantShadowPath(dataDir string) string {
	return filepath.Join(dataDir, "sector_quadrant_shadow.json")
}

// ApplySectorQuadrantShadow 审批通过后写影子参数（幂等：同候选不重复写）。
//
// 刻意不 import config 之外的任何落点：切硬要改 carrier_knobs.go 常量 → derive → 重烘，
// 那一步必须人工完成并留痕；本函数只负责把"准备切的这套阈值"记在盘上供观察期归因。
// English: writes the shadow parameter set after approval. Switching live requires editing the
// constant source and re-baking — a deliberate manual step, not something this function does.
func ApplySectorQuadrantShadow(dataDir string, c *store.Candidate) error {
	if c.Kind != SectorQuadrantKind {
		return fmt.Errorf("影子参数仅支持 %s 候选，实际 kind=%s", SectorQuadrantKind, c.Kind)
	}
	var p SectorQuadrantParams
	if err := json.Unmarshal([]byte(c.Params), &p); err != nil {
		return fmt.Errorf("候选参数不是合法 JSON: %w", err)
	}
	p.fill()
	pth := SectorQuadrantShadowPath(dataDir)
	if b, err := os.ReadFile(pth); err == nil {
		var prev SectorQuadrantShadow
		if json.Unmarshal(b, &prev) == nil && prev.CandidateID == c.ID {
			return nil // 幂等：同一候选已写过
		}
	}
	snapshotBeforeWrite(dataDir)
	doc := SectorQuadrantShadow{
		CandidateID: c.ID,
		AppliedAt:   cntime.Now().Format("2006-01-02 15:04:05"),
		Status:      "shadow",
		ObserveDays: sqShadowObserveDays,
		Shadow:      p,
		Effective:   DefaultSectorQuadrantParams(),
		Note: "审批只写影子参数；观察满 " + strconv.Itoa(sqShadowObserveDays) +
			" 个交易日后由人工决定是否改 carrier_knobs.go 常量并重烘（载体不读本文件）",
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return data.AtomicWrite(pth, b, 0o644)
}

// LoadSectorQuadrantShadow 读影子参数（不存在时返回 nil，读面据此报"无影子"）。
// English: loads the shadow file, nil when absent.
func LoadSectorQuadrantShadow(dataDir string) (*SectorQuadrantShadow, error) {
	b, err := os.ReadFile(SectorQuadrantShadowPath(dataDir))
	if err != nil {
		return nil, nil
	}
	var doc SectorQuadrantShadow
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	doc.Shadow.fill()
	doc.Effective.fill()
	return &doc, nil
}
