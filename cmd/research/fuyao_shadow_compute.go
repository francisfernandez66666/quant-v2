// fuyao_shadow_compute.go — §FUYAO-SHADOW 16 个福耀新因子的纯计算层。
//
// 职责：
//   - 16 因子规格表（经济先验、方向、band_map、已知阻塞缺陷）；
//   - 逐日横截面观察累加（Rank IC / ICIR / t / 分层单调 / 多空扣成本 / 分位样本）；
//   - 市场级时间序列观察（Rank 相关 / 中位分组收益 / 分位样本）；
//   - 自动判定（usable / watch / insufficient_data / abstain）与 band 建议；
//   - 建议产物恒为 applied=false / owner_approval_required=true，绝不写载体参数。
//
// 本文件只做纯计算，不打开数据库、不写文件；采集与只读装配在 fuyao_shadow.go。
package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/research"
)

const (
	fuyaoShadowSchema          = "fuyao_shadow_v1"
	fuyaoShadowStatusUsable    = "usable"
	fuyaoShadowStatusWatch     = "watch"
	fuyaoShadowStatusInsuffic  = "insufficient_data"
	fuyaoShadowStatusAbstain   = "abstain"
	fuyaoShadowLevelStock      = "stock_cross_section"
	fuyaoShadowLevelMarket     = "market_time_series"
	fuyaoShadowKindFinancial   = "financial"
	fuyaoShadowKindScalarProxy = "scalar_proxy"
	fuyaoShadowKindSeries      = "series"
)

// fuyaoShadowSeriesMinSamples 对齐载体 local_executor_params.json 的
// percentile_min_samples=5（series 因子时间序列分位的最小历史样本数）。
const fuyaoShadowSeriesMinSamples = 5

// fuyaoShadowCriteria 是自动判定阈值（输出进报告，便于复核）。
type fuyaoShadowCriteria struct {
	MinStocksPerDay   int     `json:"min_stocks_per_day"`
	MinDays           int     `json:"min_days"`
	MinAbsIC          float64 `json:"min_abs_ic"`
	MinAbsIR          float64 `json:"min_abs_ir"`
	MinTStat          float64 `json:"min_t_stat"`
	MinHitRatio       float64 `json:"min_hit_ratio"`
	MinAbsRankCorr    float64 `json:"min_abs_rank_corr"`
	CostBps           float64 `json:"cost_bps"`
	Quantiles         int     `json:"quantiles"`
	SeriesMinSamples  int     `json:"series_min_samples"`
	BandSampleCap     int     `json:"band_sample_cap"`
	ObservationCutoff string  `json:"observation_cutoff"`
}

// fuyaoShadowSpec 单个福耀新因子的静态规格（经济先验/方向/载体消费口径）。
type fuyaoShadowSpec struct {
	FactorID      string // 载体 FACTOR_LIBRARY / factor_defs 的因子 id
	InputKey      string // 载体 ctx / pregen 输入键（或 fin_pit 字段说明）
	Group         string // fin | news | limit_stats | hotlist
	Level         string // stock_cross_section | market_time_series
	Kind          string // financial | scalar_proxy | series
	BandMap       string // 载体 band 表名（series 为空）
	FinField      string // financial 字段名（与 pregen _fuyao_fin_pit 同名）
	ExpectedSign  int    // +1 高值应正向预测收益 / -1 高值应负向 / 0 无先验方向
	DirectionNote string
	EconomicPrior string
	// BlockingDefects 结构性阻塞：只要非空，该因子判定恒为 abstain（仍计算数值观测）。
	BlockingDefects []string
	// SemanticsUnverified 语义未核实：即使统计显著也最高只给 watch，须 owner 确认后再审批。
	SemanticsUnverified bool
}

// fuyaoShadowSpecs 16 个福耀新因子规格（与 qmt_gateway/rules_factor.py 的 16 条定义一一对应）。
func fuyaoShadowSpecs() []fuyaoShadowSpec {
	return []fuyaoShadowSpec{
		{FactorID: "RDRatio", InputKey: "fin_pit.rd_ratio", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "rd_ratio",
			ExpectedSign: 1, EconomicPrior: "研发投入强度（研发费用/营业收入）越高，技术投入与成长预期越强，预期正向预测未来收益。"},
		{FactorID: "FCF", InputKey: "fin_pit.fcf", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "fcf",
			ExpectedSign: 1, EconomicPrior: "自由现金流绝对额（经营现金流净额 - 购建固定资产等支出）；正向但含规模混杂，横截面解释需谨慎。"},
		{FactorID: "FCFYield", InputKey: "fin_pit.fcf_yield", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "fcf_yield",
			ExpectedSign: 1, EconomicPrior: "自由现金流收益率（FCF / 流通市值）越高，现金创造/估值性价比越高，预期正向。"},
		{FactorID: "Accruals", InputKey: "fin_pit.accruals", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "accruals",
			ExpectedSign: -1, EconomicPrior: "应计利润（(净利润 - 经营现金流) / 总资产）越高，盈利现金含量越差，预期负向。"},
		{FactorID: "DebtRatioQ", InputKey: "fin_pit.debt_ratio", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "debt_ratio",
			ExpectedSign: -1, EconomicPrior: "资产负债率越高财务杠杆/偿债风险越高，预期负向。"},
		{FactorID: "EquityMultiplier", InputKey: "fin_pit.equity_multiplier", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "equity_multiplier",
			ExpectedSign: -1, EconomicPrior: "权益乘数（总资产/股东权益）越高杠杆越高，预期负向。"},
		{FactorID: "GrossMarginQ", InputKey: "fin_pit.gross_margin_q", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "gross_margin_q",
			ExpectedSign: 1, EconomicPrior: "毛利率越高定价权/成本优势越强，预期正向。"},
		{FactorID: "NetMarginQ", InputKey: "fin_pit.net_margin_q", Group: "fin", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindFinancial, BandMap: "fuyao_fin_bands", FinField: "net_margin_q",
			ExpectedSign: 1, EconomicPrior: "净利率越高盈利能力越强，预期正向。"},
		{FactorID: "NoticeNeg", InputKey: "fuyao_news_neg", Group: "news", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_news_bands",
			ExpectedSign: -1, EconomicPrior: "负向公告/快讯计数越高，利空密度越大，预期负向。"},
		{FactorID: "NoticeHeat", InputKey: "fuyao_news_count", Group: "news", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_news_bands",
			ExpectedSign: 0, DirectionNote: "方向双向：关注度动量 vs 拥挤度反转，无先验方向，由实证决定并须 owner 确认。",
			EconomicPrior: "公告+快讯总计数代表信息关注度；高关注既可能延续也可能拥挤反转，因此不预设方向。"},
		{FactorID: "emo_seal_rate", InputKey: "fuyao_seal_rate_history", Group: "limit_stats", Level: fuyaoShadowLevelMarket,
			Kind:         fuyaoShadowKindSeries,
			ExpectedSign: 1, DirectionNote: "载体按 time_series_percentile 打分（最新值在近最多 20 行历史中的分位）。",
			EconomicPrior: "涨停封板率（封住涨停/触及涨停）越高，短线赚钱效应与风险偏好越强，预期市场前瞻收益正向。"},
		{FactorID: "emo_promo_two", InputKey: "fuyao_promo_two_history", Group: "limit_stats", Level: fuyaoShadowLevelMarket,
			Kind:         fuyaoShadowKindSeries,
			ExpectedSign: 1, DirectionNote: "载体按 time_series_percentile 打分。",
			EconomicPrior: "二板晋级率越高，接力情绪/风险偏好越强，预期市场前瞻收益正向。"},
		{FactorID: "emo_promo_three", InputKey: "fuyao_promo_three_history", Group: "limit_stats", Level: fuyaoShadowLevelMarket,
			Kind:         fuyaoShadowKindSeries,
			ExpectedSign: 1, DirectionNote: "载体按 time_series_percentile 打分。",
			EconomicPrior: "三板晋级率越高，高位接力情绪越强，预期市场前瞻收益正向。"},
		// §FUYAO-EMO-SEAL-NOW（2026-12-27）：云端 pregen 新增数值键 fuyao_seal_rate_now，
		// 载体 spec 同步改读该数值（日期串 fuyao_seal_rate_day 仅保留作出处）；本因子不再结构性阻塞。
		// BlockingDefects 机制仍保留用于其它因子/合成用例；band 与开关仍待审批落盘（默认 {} / false）。
		{FactorID: "emo_seal_rate_now", InputKey: "fuyao_seal_rate_now", Group: "limit_stats", Level: fuyaoShadowLevelMarket,
			Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_limit_stats_bands",
			ExpectedSign: 1, EconomicPrior: "最新涨停封板率数值，情绪强度代理，预期市场前瞻收益正向。"},
		{FactorID: "HotRank", InputKey: "fuyao_hot_rank", Group: "hotlist", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_hotlist_bands",
			ExpectedSign: -1, DirectionNote: "排名数值越小越热；按热度延续假设，排名与未来收益负相关（方向假设须 owner 确认）。",
			EconomicPrior: "日频热榜排名（1=最热）；若注意力/热度延续则低排名（更热）未来收益更高 ⇒ 原始排名值预期负向。"},
		{FactorID: "HotRankChg", InputKey: "fuyao_hot_rank_chg", Group: "hotlist", Level: fuyaoShadowLevelStock,
			Kind: fuyaoShadowKindScalarProxy, BandMap: "fuyao_hotlist_bands",
			ExpectedSign: 0, DirectionNote: "上游 rank_change 正负语义未核实（正数=排名上升还是名次数值变大未知），不预设方向。",
			EconomicPrior:       "热榜排名变化代理关注度边际变化；正负语义未确认前只能观察，不能定方向。",
			SemanticsUnverified: true},
	}
}

// fuyaoShadowPair 单日单票的（因子值, 前瞻收益）配对。
type fuyaoShadowPair struct {
	v float64
	r float64
}

// fuyaoShadowStockMetrics 股票级横截面因子的观测读数。
type fuyaoShadowStockMetrics struct {
	DaysWithData  int              `json:"days_with_data"`
	DaysWithIC    int              `json:"days_with_ic"`
	ObsPairs      int              `json:"obs_pairs"`
	MeanIC        *float64         `json:"mean_ic,omitempty"`
	ICStd         *float64         `json:"ic_std,omitempty"`
	IR            *float64         `json:"ir,omitempty"`
	TStat         *float64         `json:"t_stat,omitempty"`
	PosICRatio    *float64         `json:"pos_ic_ratio,omitempty"`
	ICSeries      []research.ICRow `json:"ic_series,omitempty"`
	LayerMeans    []*float64       `json:"layer_means,omitempty"`
	LayerCounts   []int            `json:"layer_counts,omitempty"`
	Monotonic     bool             `json:"monotonic"`
	MonotonicDir  int              `json:"monotonic_dir"`
	LongShortMean *float64         `json:"long_short_mean,omitempty"`
	CostBps       float64          `json:"cost_bps"`
	NetSpread     *float64         `json:"net_spread_after_cost,omitempty"`
	BandSampleN   int              `json:"band_sample_n"`
	Q05           *float64         `json:"q05,omitempty"`
	Q50           *float64         `json:"q50,omitempty"`
	Q95           *float64         `json:"q95,omitempty"`
}

// fuyaoShadowMarketMetrics 市场级时间序列因子的观测读数。
type fuyaoShadowMarketMetrics struct {
	Days               int      `json:"days"`
	SeriesPairs        int      `json:"series_pairs"`
	Spearman           *float64 `json:"spearman,omitempty"`
	TStat              *float64 `json:"t_stat,omitempty"`
	AboveMedianMeanRet *float64 `json:"above_median_mean_ret,omitempty"`
	BelowMedianMeanRet *float64 `json:"below_median_mean_ret,omitempty"`
	MedianSplitSpread  *float64 `json:"median_split_spread,omitempty"`
	Q05                *float64 `json:"q05,omitempty"`
	Q50                *float64 `json:"q50,omitempty"`
	Q95                *float64 `json:"q95,omitempty"`
}

// fuyaoShadowUsageProposal 自动生成的 "怎么用" 建议（恒不落载体参数）。
type fuyaoShadowUsageProposal struct {
	Action                 string                 `json:"action"` // candidate_band | series_percentile_only | blocked | no_band_variation
	BandMap                string                 `json:"band_map,omitempty"`
	FactorID               string                 `json:"factor_id,omitempty"`
	BandEntry              map[string]interface{} `json:"band_entry,omitempty"`
	SuggestedRuleDirection int                    `json:"suggested_rule_direction,omitempty"`
	Rationale              string                 `json:"rationale"`
	Notes                  []string               `json:"notes,omitempty"`
	Applied                bool                   `json:"applied"`
	OwnerApprovalRequired  bool                   `json:"owner_approval_required"`
}

// fuyaoShadowFactorReport 单个因子的完整观察结论。
type fuyaoShadowFactorReport struct {
	FactorID              string                    `json:"factor_id"`
	InputKey              string                    `json:"input_key"`
	Group                 string                    `json:"group"`
	Level                 string                    `json:"level"`
	Kind                  string                    `json:"kind"`
	BandMap               string                    `json:"band_map,omitempty"`
	ExpectedSign          int                       `json:"expected_sign"`
	DirectionNote         string                    `json:"direction_note,omitempty"`
	EconomicPrior         string                    `json:"economic_prior"`
	BlockingDefects       []string                  `json:"blocking_defects,omitempty"`
	SemanticsUnverified   bool                      `json:"semantics_unverified,omitempty"`
	Status                string                    `json:"status"`
	Usable                bool                      `json:"usable"`
	Reason                string                    `json:"reason"`
	StockMetrics          *fuyaoShadowStockMetrics  `json:"stock_metrics,omitempty"`
	MarketMetrics         *fuyaoShadowMarketMetrics `json:"market_metrics,omitempty"`
	ProposedUsage         *fuyaoShadowUsageProposal `json:"proposed_usage,omitempty"`
	Applied               bool                      `json:"applied"`
	OwnerApprovalRequired bool                      `json:"owner_approval_required"`
}

// fuyaoShadowStockAccum 单因子逐日股票级累加器。
type fuyaoShadowStockAccum struct {
	daysWithData int
	obsPairs     int
	icRows       []research.ICRow
	layerSums    []float64
	layerCounts  []int
	lsDaily      []float64
	sample       []float64
	sampleCap    int
	quantiles    int
}

func newFuyaoShadowStockAccum(quantiles, sampleCap int) *fuyaoShadowStockAccum {
	if quantiles < 2 {
		quantiles = 2
	}
	if sampleCap <= 0 {
		sampleCap = 200000
	}
	return &fuyaoShadowStockAccum{
		layerSums:   make([]float64, quantiles),
		layerCounts: make([]int, quantiles),
		sampleCap:   sampleCap,
		quantiles:   quantiles,
	}
}

func fuyaoShadowFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func fuyaoShadowRound6(v float64) float64 {
	// 与 pregen Python round(x, 6) 同口径（就近偶数），避免 7 位小数半点方向漂移。
	return math.RoundToEven(v*1e6) / 1e6
}

func fuyaoShadowPtr(v float64) *float64 {
	if !fuyaoShadowFinite(v) {
		return nil
	}
	r := v
	return &r
}

// sampleAppend 有界抽样：达到上限后按隔点减半，保证内存有界且保持确定性近似分位。
func (a *fuyaoShadowStockAccum) sampleAppend(vals []float64) {
	if a.sampleCap <= 0 {
		return
	}
	for _, v := range vals {
		if !fuyaoShadowFinite(v) {
			continue
		}
		if len(a.sample) >= a.sampleCap {
			kept := make([]float64, 0, a.sampleCap/2+1)
			for i := 0; i < len(a.sample); i += 2 {
				kept = append(kept, a.sample[i])
			}
			a.sample = kept
		}
		a.sample = append(a.sample, v)
	}
}

// addDay 记录一个交易日的横截面观测（values 只在 retByCode 有前瞻收益时进入统计）。
func (a *fuyaoShadowStockAccum) addDay(day string, values map[string]float64, retByCode map[string]float64,
	retCodes []string, crit fuyaoShadowCriteria) {
	if len(values) == 0 || len(retByCode) == 0 {
		return
	}
	pairs := make([]fuyaoShadowPair, 0, len(values))
	fv := make([]float64, 0, len(values))
	fr := make([]float64, 0, len(values))
	for _, code := range retCodes {
		v, ok := values[code]
		if !ok || !fuyaoShadowFinite(v) {
			continue
		}
		r, ok := retByCode[code]
		if !ok || !fuyaoShadowFinite(r) {
			continue
		}
		pairs = append(pairs, fuyaoShadowPair{v: v, r: r})
		fv = append(fv, v)
		fr = append(fr, r)
	}
	if len(pairs) == 0 {
		return
	}
	a.daysWithData++
	a.obsPairs += len(pairs)
	a.sampleAppend(fv)
	minStocks := crit.MinStocksPerDay
	if minStocks < 3 {
		minStocks = 3
	}
	if len(pairs) < minStocks {
		return
	}
	ic := research.SpearmanIC(fv, fr)
	if fuyaoShadowFinite(ic) {
		a.icRows = append(a.icRows, research.ICRow{Date: day, N: len(pairs), IC: ic})
	}
	// 分层（与 internal/research.LayerReturns 相同切分：余数分给靠前层）。
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].v < pairs[j].v })
	q := a.quantiles
	base := len(pairs) / q
	extra := len(pairs) % q
	idx := 0
	layerMeans := make([]float64, q)
	layerN := make([]int, q)
	for layer := 0; layer < q; layer++ {
		size := base
		if layer < extra {
			size++
		}
		sum := 0.0
		for k := 0; k < size; k++ {
			sum += pairs[idx].r
			idx++
		}
		layerN[layer] = size
		if size > 0 {
			layerMeans[layer] = sum / float64(size)
			a.layerSums[layer] += sum
			a.layerCounts[layer] += size
		}
	}
	if layerN[0] > 0 && layerN[q-1] > 0 {
		a.lsDaily = append(a.lsDaily, layerMeans[q-1]-layerMeans[0])
	}
}

// fuyaoShadowQuantiles 计算 q05/q50/q95（线性插值；samples 需为非空升序拷贝由本函数内部排序）。
func fuyaoShadowQuantiles(samples []float64) (q05, q50, q95 float64, ok bool) {
	if len(samples) == 0 {
		return 0, 0, 0, false
	}
	cp := append([]float64(nil), samples...)
	sort.Float64s(cp)
	return fuyaoShadowQuantileSorted(cp, 0.05), fuyaoShadowQuantileSorted(cp, 0.50),
		fuyaoShadowQuantileSorted(cp, 0.95), true
}

// fuyaoShadowQuantileSorted 在已升序样本上按线性插值取分位（p∈[0,1]）。
func fuyaoShadowQuantileSorted(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	pos := p * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

// finalize 汇总股票级因子指标（不合规/不足时对应指针为 null/omitempty，不画 0）。
func (a *fuyaoShadowStockAccum) finalize(name string, crit fuyaoShadowCriteria) *fuyaoShadowStockMetrics {
	m := &fuyaoShadowStockMetrics{
		DaysWithData: a.daysWithData,
		DaysWithIC:   len(a.icRows),
		ObsPairs:     a.obsPairs,
		CostBps:      crit.CostBps,
		BandSampleN:  len(a.sample),
		ICSeries:     a.icRows,
	}
	if len(a.icRows) > 0 {
		var sum float64
		pos := 0
		for _, r := range a.icRows {
			sum += r.IC
			if r.IC > 0 {
				pos++
			}
		}
		mean := sum / float64(len(a.icRows))
		var v float64
		for _, r := range a.icRows {
			d := r.IC - mean
			v += d * d
		}
		std := math.Sqrt(v / float64(len(a.icRows)))
		ir := math.NaN()
		if std > 0 {
			ir = mean / std
		}
		tstat := math.NaN()
		if fuyaoShadowFinite(ir) {
			tstat = ir * math.Sqrt(float64(len(a.icRows)))
		}
		m.MeanIC = fuyaoShadowPtr(mean)
		m.ICStd = fuyaoShadowPtr(std)
		m.IR = fuyaoShadowPtr(ir)
		m.TStat = fuyaoShadowPtr(tstat)
		m.PosICRatio = fuyaoShadowPtr(float64(pos) / float64(len(a.icRows)))
	}
	q := a.quantiles
	m.LayerMeans = make([]*float64, q)
	m.LayerCounts = make([]int, q)
	layers := make([]research.LayerSummary, q)
	for i := 0; i < q; i++ {
		m.LayerCounts[i] = a.layerCounts[i]
		mean := math.NaN()
		if a.layerCounts[i] > 0 {
			mean = a.layerSums[i] / float64(a.layerCounts[i])
			m.LayerMeans[i] = fuyaoShadowPtr(mean)
		}
		layers[i] = research.LayerSummary{Layer: i, N: a.layerCounts[i], MeanReturn: mean}
	}
	mono, dir := research.Monotonic(layers)
	m.Monotonic = mono
	m.MonotonicDir = dir
	if len(a.lsDaily) > 0 {
		sum := 0.0
		for _, v := range a.lsDaily {
			sum += v
		}
		ls := sum / float64(len(a.lsDaily))
		m.LongShortMean = fuyaoShadowPtr(ls)
		// NetSpread 按观察到的 IC 方向对齐多空腿（高因子层减低因子层或反向），再扣一次往返成本。
		net := ls - crit.CostBps/10000.0
		if m.MeanIC != nil {
			if dir := fuyaoShadowSign(*m.MeanIC); dir != 0 {
				net = float64(dir)*ls - crit.CostBps/10000.0
			}
		}
		m.NetSpread = fuyaoShadowPtr(net)
	}
	if q05, q50, q95, ok := fuyaoShadowQuantiles(a.sample); ok {
		m.Q05 = fuyaoShadowPtr(q05)
		m.Q50 = fuyaoShadowPtr(q50)
		m.Q95 = fuyaoShadowPtr(q95)
	}
	_ = name
	return m
}

// fuyaoShadowMarketAccum 市场级时间序列累加器。
type fuyaoShadowMarketAccum struct {
	days   []string
	values []float64
	rets   []float64
}

func (a *fuyaoShadowMarketAccum) addDay(day string, value, marketRet float64) {
	if !fuyaoShadowFinite(value) || !fuyaoShadowFinite(marketRet) {
		return
	}
	a.days = append(a.days, day)
	a.values = append(a.values, value)
	a.rets = append(a.rets, marketRet)
}

// finalize 汇总市场级时间序列观察：分位、Spearman 相关与中位切分多空收益。
func (a *fuyaoShadowMarketAccum) finalize(crit fuyaoShadowCriteria) *fuyaoShadowMarketMetrics {
	n := len(a.values)
	m := &fuyaoShadowMarketMetrics{Days: n, SeriesPairs: n}
	if q05, q50, q95, ok := fuyaoShadowQuantiles(a.values); ok {
		m.Q05 = fuyaoShadowPtr(q05)
		m.Q50 = fuyaoShadowPtr(q50)
		m.Q95 = fuyaoShadowPtr(q95)
	}
	if n >= 3 {
		r := research.SpearmanIC(a.values, a.rets)
		m.Spearman = fuyaoShadowPtr(r)
		if fuyaoShadowFinite(r) && n > 2 {
			t := math.NaN()
			if math.Abs(r) >= 1 {
				t = math.Copysign(math.Sqrt(float64(n-2))*1e6, r)
			} else if math.Abs(r) < 1 {
				t = r * math.Sqrt(float64(n-2)/math.Max(1e-12, 1-r*r))
			}
			m.TStat = fuyaoShadowPtr(t)
		}
	}
	if n > 0 {
		med := fuyaoShadowQuantileSorted(sortedCopy(a.values), 0.5)
		var aboveSum, belowSum float64
		aboveN, belowN := 0, 0
		for i, v := range a.values {
			if v >= med {
				aboveSum += a.rets[i]
				aboveN++
			} else {
				belowSum += a.rets[i]
				belowN++
			}
		}
		if aboveN > 0 {
			m.AboveMedianMeanRet = fuyaoShadowPtr(aboveSum / float64(aboveN))
		}
		if belowN > 0 {
			m.BelowMedianMeanRet = fuyaoShadowPtr(belowSum / float64(belowN))
		}
		if aboveN > 0 && belowN > 0 {
			m.MedianSplitSpread = fuyaoShadowPtr(aboveSum/float64(aboveN) - belowSum/float64(belowN))
		}
	}
	_ = crit
	return m
}

func sortedCopy(in []float64) []float64 {
	cp := append([]float64(nil), in...)
	sort.Float64s(cp)
	return cp
}

// fuyaoShadowSeriesPercentile 与载体 time_series_percentile 同口径：
// samples 为升序历史值（最后一个是当日最新值）；总数不足 minSamples 或历史为空返回 false。
func fuyaoShadowSeriesPercentile(values []float64, minSamples int) (float64, bool) {
	if minSamples <= 0 {
		minSamples = 1
	}
	if len(values) < minSamples || len(values) < 2 {
		return 0, false
	}
	last := values[len(values)-1]
	if !fuyaoShadowFinite(last) {
		return 0, false
	}
	history := make([]float64, 0, len(values)-1)
	for _, v := range values[:len(values)-1] {
		if fuyaoShadowFinite(v) {
			history = append(history, v)
		}
	}
	if len(history) == 0 {
		return 0, false
	}
	below := 0
	for _, v := range history {
		if v < last {
			below++
		}
	}
	return float64(below) / float64(len(history)), true
}

// fuyaoShadowSign 返回 -1/0/+1。
func fuyaoShadowSign(v float64) int {
	if !fuyaoShadowFinite(v) || v == 0 {
		return 0
	}
	if v > 0 {
		return 1
	}
	return -1
}

// fuyaoShadowDirection 取生效方向：有先验用先验，无先验用实证符号（无实证则 0）。
func fuyaoShadowDirection(expectedSign int, observed *float64) int {
	if expectedSign != 0 {
		return expectedSign
	}
	if observed != nil {
		return fuyaoShadowSign(*observed)
	}
	return 0
}

// buildStockProposal 根据是否通过统计闸与分位样本生成 band 建议（不落盘载体）。
func buildStockProposal(spec fuyaoShadowSpec, m *fuyaoShadowStockMetrics, status string) *fuyaoShadowUsageProposal {
	p := &fuyaoShadowUsageProposal{
		FactorID:              spec.FactorID,
		BandMap:               spec.BandMap,
		Applied:               false,
		OwnerApprovalRequired: true,
	}
	if status == fuyaoShadowStatusAbstain || status == fuyaoShadowStatusInsuffic {
		if len(spec.BlockingDefects) > 0 {
			p.Action = "blocked"
			p.Rationale = "结构性阻塞未解除前不可生成可执行 band；仅保留观察读数。"
			p.Notes = append(p.Notes, spec.BlockingDefects...)
		} else {
			p.Action = "no_band_variation"
			p.Rationale = "样本不足或状态为弃权/数据不足，不生成 band 建议。"
		}
		return p
	}
	obsDir := 0
	if m != nil && m.MeanIC != nil {
		obsDir = fuyaoShadowSign(*m.MeanIC)
	}
	dir := fuyaoShadowDirection(spec.ExpectedSign, mMeanIC(m))
	if spec.Kind == fuyaoShadowKindSeries {
		p.Action = "series_percentile_only"
		p.SuggestedRuleDirection = dir
		p.Rationale = "series 因子不走 band：载体按 time_series_percentile 在近端历史中给最新值打分（percentile_min_samples=5）。"
		if spec.ExpectedSign == 0 && obsDir != 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("无先验方向；实证 IC 符号为 %+d，须 owner 确认后才可用于 rule direction。", obsDir))
		}
		return p
	}
	if m == nil || m.Q05 == nil || m.Q95 == nil || *m.Q95 <= *m.Q05 {
		p.Action = "no_band_variation"
		p.Rationale = "分位样本无变差（q05==q95）或为空，无法构造有意义的 band。"
		return p
	}
	q05, q95 := *m.Q05, *m.Q95
	if spec.Kind == fuyaoShadowKindFinancial {
		entry := map[string]interface{}{}
		switch dir {
		case 1:
			if q95 > 0 {
				entry["scale"] = fuyaoShadowRound6(q95)
			} else {
				scale := fuyaoShadowRound6(q05 - q95)
				if scale == 0 {
					p.Action = "no_band_variation"
					p.Rationale = "q05==q95 使 scale 为 0，无法构造 _banded_score band。"
					return p
				}
				entry["offset"] = fuyaoShadowRound6(q05)
				entry["scale"] = scale
			}
		case -1:
			scale := fuyaoShadowRound6(q95 - q05)
			if scale == 0 {
				p.Action = "no_band_variation"
				p.Rationale = "q05==q95 使 scale 为 0，无法构造 _banded_score band。"
				return p
			}
			entry["offset"] = fuyaoShadowRound6(q95)
			entry["scale"] = scale
		default:
			dir = -1
			scale := fuyaoShadowRound6(q95 - q05)
			if scale == 0 {
				p.Action = "no_band_variation"
				p.Rationale = "无有效方向且分位退化，无法构造 band。"
				return p
			}
			entry["offset"] = fuyaoShadowRound6(q95)
			entry["scale"] = scale
			p.Notes = append(p.Notes, "无先验/实证方向，默认按 offset=q95 的负向 band 示例；上线前必须确认方向。")
		}
		p.Action = "candidate_band"
		p.BandEntry = entry
		p.SuggestedRuleDirection = 1 // _banded_score 的 offset/scale 已编码方向，rule direction 保持 1
		p.Rationale = fmt.Sprintf(
			"按 _banded_score 语义用样本 q05=%.6g/q95=%.6g 生成方向=%+d 的绝对区间 band；仅建议，需 owner 审批。",
			q05, q95, dir)
		return p
	}
	// scalar_proxy: _scalar_score 需同时有 min/max；线性模式保留幅度（方向由 rule direction 处理）。
	if !(q95 > q05) {
		p.Action = "no_band_variation"
		p.Rationale = "q95<=q05，无法构造 _scalar_score 线性 band。"
		return p
	}
	p.Action = "candidate_band"
	p.BandEntry = map[string]interface{}{
		"min":  fuyaoShadowRound6(q05),
		"max":  fuyaoShadowRound6(q95),
		"mode": "linear",
	}
	if dir == 0 {
		dir = 1
		p.Notes = append(p.Notes, "无先验方向：建议先按 direction=1（高值加分）观察；若经济含义应为高值扣分须改 rule direction=-1。")
	}
	p.SuggestedRuleDirection = dir
	p.Rationale = fmt.Sprintf(
		"按 _scalar_score 线性模式用样本 q05=%.6g/q95=%.6g 构造 min/max band（方向 %+d 由 factor rule direction 编码）；仅建议，需 owner 审批。",
		q05, q95, dir)
	if spec.SemanticsUnverified {
		p.Notes = append(p.Notes, "语义未核实（semantics_unverified=true）：即使统计显著也须 owner 先确认字段正负/量纲语义。")
	}
	return p
}

func mMeanIC(m *fuyaoShadowStockMetrics) *float64 {
	if m == nil {
		return nil
	}
	return m.MeanIC
}

// judgeStock 股票级因子自动判定（返回 status/usable/reason）。
func judgeStock(spec fuyaoShadowSpec, m *fuyaoShadowStockMetrics, crit fuyaoShadowCriteria,
	sourceMissing string, degraded bool) (string, bool, string) {
	if sourceMissing != "" {
		return fuyaoShadowStatusAbstain, false, fuyaoShadowMissingReason(sourceMissing)
	}
	if len(spec.BlockingDefects) > 0 {
		return fuyaoShadowStatusAbstain, false, "blocked_input_defect:" + spec.BlockingDefects[0]
	}
	if m == nil || m.DaysWithData == 0 {
		return fuyaoShadowStatusInsuffic, false, "no_cross_section_observations"
	}
	if m.DaysWithIC == 0 {
		return fuyaoShadowStatusInsuffic, false, "no_ic_observations (valid pairs below min_stocks or zero variance)"
	}
	if m.DaysWithIC < crit.MinDays {
		return fuyaoShadowStatusInsuffic, false,
			fmt.Sprintf("insufficient_ic_days:%d<%d", m.DaysWithIC, crit.MinDays)
	}
	if m.MeanIC == nil || m.IR == nil || m.TStat == nil || m.PosICRatio == nil {
		return fuyaoShadowStatusInsuffic, false, "metrics_unavailable"
	}
	var fails []string
	meanIC := *m.MeanIC
	absIC := math.Abs(meanIC)
	if absIC < crit.MinAbsIC {
		fails = append(fails, fmt.Sprintf("abs_mean_ic=%.4f<%.4f", absIC, crit.MinAbsIC))
	}
	if math.Abs(*m.IR) < crit.MinAbsIR {
		fails = append(fails, fmt.Sprintf("abs_ir=%.4f<%.4f", math.Abs(*m.IR), crit.MinAbsIR))
	}
	if math.Abs(*m.TStat) < crit.MinTStat {
		fails = append(fails, fmt.Sprintf("abs_t=%.3f<%.3f", math.Abs(*m.TStat), crit.MinTStat))
	}
	hit := *m.PosICRatio
	if meanIC >= 0 {
		if hit < crit.MinHitRatio {
			fails = append(fails, fmt.Sprintf("pos_ic_ratio=%.3f<%.3f", hit, crit.MinHitRatio))
		}
	} else if (1 - hit) < crit.MinHitRatio {
		fails = append(fails, fmt.Sprintf("neg_ic_ratio=%.3f<%.3f", 1-hit, crit.MinHitRatio))
	}
	if spec.ExpectedSign != 0 && fuyaoShadowSign(meanIC) != spec.ExpectedSign {
		fails = append(fails, fmt.Sprintf("sign_mismatch_prior(expect=%+d,obs=%+d)", spec.ExpectedSign, fuyaoShadowSign(meanIC)))
	}
	if !m.Monotonic || m.MonotonicDir != fuyaoShadowSign(meanIC) {
		fails = append(fails, fmt.Sprintf("layer_monotonic=%v dir=%+d", m.Monotonic, m.MonotonicDir))
	}
	if m.NetSpread == nil || *m.NetSpread <= 0 {
		spread := math.NaN()
		if m.NetSpread != nil {
			spread = *m.NetSpread
		}
		fails = append(fails, fmt.Sprintf("net_spread_after_cost=%v not positive", spread))
	}
	if degraded {
		fails = append(fails, "returns_basis_degraded")
	}
	if spec.SemanticsUnverified {
		fails = append(fails, "semantics_unverified")
	}
	if len(fails) == 0 {
		return fuyaoShadowStatusUsable, true, "ok"
	}
	return fuyaoShadowStatusWatch, false, strings.Join(fails, "; ")
}

// judgeMarket 市场级时间序列因子自动判定。
func judgeMarket(spec fuyaoShadowSpec, m *fuyaoShadowMarketMetrics, crit fuyaoShadowCriteria,
	sourceMissing string, degraded bool) (string, bool, string) {
	if sourceMissing != "" {
		return fuyaoShadowStatusAbstain, false, fuyaoShadowMissingReason(sourceMissing)
	}
	if len(spec.BlockingDefects) > 0 {
		return fuyaoShadowStatusAbstain, false, "blocked_input_defect:" + spec.BlockingDefects[0]
	}
	if m == nil || m.Days == 0 {
		return fuyaoShadowStatusInsuffic, false, "no_market_time_series_observations"
	}
	if m.Days < crit.MinDays {
		return fuyaoShadowStatusInsuffic, false,
			fmt.Sprintf("insufficient_days:%d<%d", m.Days, crit.MinDays)
	}
	if m.Spearman == nil || m.TStat == nil || m.MedianSplitSpread == nil {
		return fuyaoShadowStatusWatch, false, "no_cross_time_rank_corr (constant/degenerate series or return)"
	}
	var fails []string
	r := *m.Spearman
	if math.Abs(r) < crit.MinAbsRankCorr {
		fails = append(fails, fmt.Sprintf("abs_spearman=%.4f<%.4f", math.Abs(r), crit.MinAbsRankCorr))
	}
	if math.Abs(*m.TStat) < crit.MinTStat {
		fails = append(fails, fmt.Sprintf("abs_t=%.3f<%.3f", math.Abs(*m.TStat), crit.MinTStat))
	}
	if spec.ExpectedSign != 0 && fuyaoShadowSign(r) != spec.ExpectedSign {
		fails = append(fails, fmt.Sprintf("sign_mismatch_prior(expect=%+d,obs=%+d)", spec.ExpectedSign, fuyaoShadowSign(r)))
	}
	if *m.MedianSplitSpread != 0 && fuyaoShadowSign(*m.MedianSplitSpread) != fuyaoShadowSign(r) {
		fails = append(fails, fmt.Sprintf("median_split_spread=%v mismatches spearman sign %+d", *m.MedianSplitSpread, fuyaoShadowSign(r)))
	}
	if *m.MedianSplitSpread == 0 {
		fails = append(fails, "median_split_spread=0")
	}
	if degraded {
		fails = append(fails, "returns_basis_degraded")
	}
	if spec.SemanticsUnverified {
		fails = append(fails, "semantics_unverified")
	}
	if len(fails) == 0 {
		return fuyaoShadowStatusUsable, true, "ok"
	}
	return fuyaoShadowStatusWatch, false, strings.Join(fails, "; ")
}

// buildMarketProposal 市场级因子使用建议（series 无 band；scalar 给线性 band 候选）。
func buildMarketProposal(spec fuyaoShadowSpec, m *fuyaoShadowMarketMetrics, status string) *fuyaoShadowUsageProposal {
	p := &fuyaoShadowUsageProposal{
		FactorID:              spec.FactorID,
		BandMap:               spec.BandMap,
		Applied:               false,
		OwnerApprovalRequired: true,
	}
	if len(spec.BlockingDefects) > 0 {
		p.Action = "blocked"
		p.Rationale = "结构性阻塞未解除前不可生成可执行 band；仅保留数值候选观察。"
		p.Notes = append(p.Notes, spec.BlockingDefects...)
		return p
	}
	if spec.Kind == fuyaoShadowKindSeries {
		p.Action = "series_percentile_only"
		obsDir := 0
		if m != nil && m.Spearman != nil {
			obsDir = fuyaoShadowSign(*m.Spearman)
		}
		p.SuggestedRuleDirection = fuyaoShadowDirection(spec.ExpectedSign, mSpearman(m))
		p.Rationale = "series 因子无 band，载体按 time_series_percentile 打分；建议方向来自先验或实证符号，须 owner 审批。"
		if spec.ExpectedSign == 0 && obsDir != 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("无先验方向；实证 Spearman 符号为 %+d。", obsDir))
		}
		if status == fuyaoShadowStatusAbstain || status == fuyaoShadowStatusInsuffic {
			p.Notes = append(p.Notes, "样本不足/弃权：当前不具备审批条件。")
		}
		return p
	}
	if status == fuyaoShadowStatusAbstain || status == fuyaoShadowStatusInsuffic {
		p.Action = "no_band_variation"
		p.Rationale = "状态为弃权/数据不足，不生成 band 建议。"
		return p
	}
	if m == nil || m.Q05 == nil || m.Q95 == nil || *m.Q95 <= *m.Q05 {
		p.Action = "no_band_variation"
		p.Rationale = "分位样本无变差或为空，无法构造 _scalar_score 线性 band。"
		return p
	}
	dir := fuyaoShadowDirection(spec.ExpectedSign, mSpearman(m))
	if dir == 0 {
		dir = 1
		p.Notes = append(p.Notes, "无先验/实证方向，默认 direction=1，上线前须 owner 确认。")
	}
	p.Action = "candidate_band"
	p.BandEntry = map[string]interface{}{
		"min":  fuyaoShadowRound6(*m.Q05),
		"max":  fuyaoShadowRound6(*m.Q95),
		"mode": "linear",
	}
	p.SuggestedRuleDirection = dir
	p.Rationale = fmt.Sprintf(
		"按 _scalar_score 线性模式用样本 q05=%.6g/q95=%.6g 构造 min/max band（方向 %+d 由 rule direction 编码）；仅建议，需 owner 审批。",
		*m.Q05, *m.Q95, dir)
	if spec.SemanticsUnverified {
		p.Notes = append(p.Notes, "语义未核实（semantics_unverified=true）：须 owner 先确认语义。")
	}
	return p
}

func mSpearman(m *fuyaoShadowMarketMetrics) *float64 {
	if m == nil {
		return nil
	}
	return m.Spearman
}

// fuyaoShadowParseDay / DayDiff / AddDays 使用固定北京时区（cntime.Loc），不依赖宿主机时区。
func fuyaoShadowParseDay(compact string) (time.Time, bool) {
	compact = strings.TrimSpace(compact)
	if len(compact) != 8 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("20060102", compact, cntime.Loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// fuyaoShadowDayDiff 返回 (to - from) 的自然日差；非法日期返回 false。
func fuyaoShadowDayDiff(from, to string) (int, bool) {
	tf, ok1 := fuyaoShadowParseDay(from)
	tt, ok2 := fuyaoShadowParseDay(to)
	if !ok1 || !ok2 {
		return 0, false
	}
	return int(tt.Sub(tf).Hours() / 24), true
}

// fuyaoShadowAddDays 北京日历加减自然日，返回紧凑 YYYYMMDD；非法输入返回空串。
func fuyaoShadowAddDays(compact string, days int) string {
	t, ok := fuyaoShadowParseDay(compact)
	if !ok {
		return ""
	}
	return t.AddDate(0, 0, days).Format("20060102")
}
