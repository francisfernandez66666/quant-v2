// fuyao_shadow.go — §FUYAO-SHADOW（2026-12-26）：16 个福耀新因子的每日只读观察子命令。
//
// 用法：research --db <trading.db> fuyao-shadow [--from YYYY-MM-DD] [--to YYYY-MM-DD]
//
//	[--as-of YYYYMMDD] [--horizon 5] [--min-samples 10] [--min-days 20]
//	[--min-abs-ic 0.03] [--min-ir 0.30] [--min-t 1.5] [--min-hit-ratio 0.55]
//	[--min-abs-rank-corr 0.30] [--cost-bps 20] [--quantiles 5]
//	[--news-max-age-days 1] [--hotlist-max-age-days 1] [--limit-stats-lookback 20]
//	[--series-min-samples 5] [--out .]
//
// 边界：
//  1. 只读：在 store.Open 之前分派，只以 SQLite mode=ro&_pragma=query_only(1) 打开；
//     产物只写 <out>/artifacts/research/fuyao_shadow_<asof>.json，绝不写库/载体参数；
//  2. 观测口径：signal date t = t 日收盘观测，因子仅用截至 t 可得的数据（PIT），
//     前瞻收益 = 复权收盘 t → t+h（按该票交易日前进 h 根）；
//  3. 16 因子按股票级横截面（12）与市场级时间序列（4）分层观测，自动给出
//     usable/watch/insufficient_data/abstain 与 band 建议；全部建议 applied=false、
//     owner_approval_required=true，绝不自动落 factor_rules/band map/载体静态键；
//  4. 依赖源表缺失/空/复权退化不阻断：显式写 notes 并降级，判定上封顶 watch 或 abstain。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/cntime"
)

const (
	fuyaoShadowDefaultLookbackDays = 180
	fuyaoShadowResultPrefix        = "FUYAO_SHADOW_RESULT"
	fuyaoShadowObservationCutoff   = "signal_date_t_close: 因子仅用截至 t 可得数据（news/hotlist 取 day<=t 最新快照并受年龄窗约束；limit_stats 取 trade_date<=t 最近 lookback 行；fin 取 report_date_ms 北京日 disc<=t 且 disc>period_end 的最新报告期）；前瞻收益=复权收盘 t→t+h；等价于 t+1 盘前 pregen 会烘出的快照。"
)

type fuyaoShadowOptions struct {
	From               string
	To                 string
	AsOf               string
	Horizon            int
	Quantiles          int
	MinStocks          int
	MinDays            int
	MinAbsIC           float64
	MinIR              float64
	MinTStat           float64
	MinHitRatio        float64
	MinRankCorr        float64
	CostBps            float64
	NewsMaxAgeDays     int
	HotlistMaxAgeDays  int
	LimitStatsLookback int
	SeriesMinSamples   int
	OutDir             string
}

// fuyaoShadowReport 是只读观察产物的 JSON 顶层结构；applied 恒 false、
// owner_approval_required 恒 true、factor_params_written 恒 false。
type fuyaoShadowReport struct {
	Schema                string                    `json:"schema"`
	AsOf                  string                    `json:"as_of"`
	From                  string                    `json:"from"`
	To                    string                    `json:"to"`
	Horizon               int                       `json:"horizon"`
	CostBps               float64                   `json:"cost_bps"`
	ObservationCutoff     string                    `json:"observation_cutoff"`
	SignalDays            int                       `json:"signal_days"`
	ReturnObsPairs        int                       `json:"return_obs_pairs"`
	ReturnsBasis          string                    `json:"returns_basis"`
	ReturnsDegraded       bool                      `json:"returns_degraded"`
	Criteria              fuyaoShadowCriteria       `json:"criteria"`
	Applied               bool                      `json:"applied"`
	OwnerApprovalRequired bool                      `json:"owner_approval_required"`
	FactorParamsWritten   bool                      `json:"factor_params_written"`
	Summary               map[string]int            `json:"summary"`
	Factors               []fuyaoShadowFactorReport `json:"factors"`
	Notes                 []string                  `json:"notes"`
}

func cmdFuyaoShadow(dbPath string, args []string) error {
	_, _, err := runFuyaoShadow(dbPath, args, os.Stdout)
	return err
}

func parseFuyaoShadowOptions(args []string) (*fuyaoShadowOptions, error) {
	fs := flag.NewFlagSet("fuyao-shadow", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	from := fs.String("from", "", "起始信号日 YYYY-MM-DD（缺省=to-180 自然日）")
	to := fs.String("to", "", "结束信号日 YYYY-MM-DD（缺省=as-of 或今天）")
	asOf := fs.String("as-of", "", "产物日期戳 YYYYMMDD（缺省=to 或今天；仅用于文件名，不改变 --to 窗口）")
	horizon := fs.Int("horizon", 5, "前瞻交易日数 h（默认 5）")
	quantiles := fs.Int("quantiles", 5, "分层数（默认 5）")
	minSamples := fs.Int("min-samples", 10, "每日横截面最小样本数（与 --min-stocks 同义）")
	minStocksFlag := fs.Int("min-stocks", 0, "每日横截面最小样本数（>0 覆盖 --min-samples）")
	minDays := fs.Int("min-days", 20, "自动 usable 所需最少 IC 日/市场观测日")
	minAbsIC := fs.Float64("min-abs-ic", 0.03, "usable 所需 |MeanIC| 下限")
	minIR := fs.Float64("min-ir", 0.30, "usable 所需 |ICIR| 下限")
	minT := fs.Float64("min-t", 1.50, "usable 所需 |t| 下限")
	minHit := fs.Float64("min-hit-ratio", 0.55, "usable 所需同向 IC 占比下限（0..1）")
	minRank := fs.Float64("min-abs-rank-corr", 0.30, "usable 所需市场级 |Spearman| 下限")
	costBps := fs.Float64("cost-bps", 20.0, "多空往返交易成本（基点）")
	newsMaxAge := fs.Int("news-max-age-days", 1, "新闻快照最大年龄（自然日；0=拒用）")
	hotMaxAge := fs.Int("hotlist-max-age-days", 1, "热榜快照最大年龄（自然日；0=拒用）")
	limitLookback := fs.Int("limit-stats-lookback", 20, "涨停统计历史回看行数")
	seriesMin := fs.Int("series-min-samples", fuyaoShadowSeriesMinSamples, "series 因子时间序列分位最小样本数")
	outDir := fs.String("out", ".", "产物根目录（写 artifacts/research/）")
	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("参数解析失败: %w", err)
	}
	// 汇总 CLI 参数到选项结构后再统一校验边界；--min-stocks 显式 >0 覆盖 --min-samples。
	opts := &fuyaoShadowOptions{
		From:               strings.TrimSpace(*from),
		To:                 strings.TrimSpace(*to),
		AsOf:               strings.TrimSpace(*asOf),
		Horizon:            *horizon,
		Quantiles:          *quantiles,
		MinStocks:          *minSamples,
		MinDays:            *minDays,
		MinAbsIC:           *minAbsIC,
		MinIR:              *minIR,
		MinTStat:           *minT,
		MinHitRatio:        *minHit,
		MinRankCorr:        *minRank,
		CostBps:            *costBps,
		NewsMaxAgeDays:     *newsMaxAge,
		HotlistMaxAgeDays:  *hotMaxAge,
		LimitStatsLookback: *limitLookback,
		SeriesMinSamples:   *seriesMin,
		OutDir:             strings.TrimSpace(*outDir),
	}
	if *minStocksFlag > 0 {
		opts.MinStocks = *minStocksFlag
	}
	if opts.Horizon < 1 {
		return nil, fmt.Errorf("--horizon 必须 >= 1")
	}
	if opts.Quantiles < 2 {
		return nil, fmt.Errorf("--quantiles 必须 >= 2")
	}
	if opts.MinStocks < 3 {
		return nil, fmt.Errorf("--min-samples/--min-stocks 必须 >= 3")
	}
	if opts.MinDays < 1 {
		return nil, fmt.Errorf("--min-days 必须 >= 1")
	}
	if opts.MinAbsIC < 0 || opts.MinIR < 0 || opts.MinTStat < 0 || opts.MinRankCorr < 0 {
		return nil, fmt.Errorf("阈值下限不能为负")
	}
	if opts.MinHitRatio < 0 || opts.MinHitRatio > 1 {
		return nil, fmt.Errorf("--min-hit-ratio 必须在 [0,1]")
	}
	if opts.CostBps < 0 {
		return nil, fmt.Errorf("--cost-bps 不能为负")
	}
	if opts.NewsMaxAgeDays < 0 || opts.HotlistMaxAgeDays < 0 {
		return nil, fmt.Errorf("快照年龄窗不能为负")
	}
	if opts.LimitStatsLookback < 1 {
		return nil, fmt.Errorf("--limit-stats-lookback 必须 >= 1")
	}
	if opts.SeriesMinSamples < 2 {
		return nil, fmt.Errorf("--series-min-samples 必须 >= 2")
	}
	if opts.OutDir == "" {
		opts.OutDir = "."
	}
	return opts, nil
}

func fuyaoShadowResolveDays(opts *fuyaoShadowOptions) (fromC, toC, asOfC string, err error) {
	todayC := cntime.Now().Format("20060102")
	if opts.To != "" {
		toC = cntime.CompactDay(opts.To)
		if toC == "" {
			return "", "", "", fmt.Errorf("--to 日期非法: %q", opts.To)
		}
	}
	if opts.AsOf != "" {
		asOfC = cntime.CompactDay(opts.AsOf)
		if asOfC == "" {
			return "", "", "", fmt.Errorf("--as-of 日期非法: %q", opts.AsOf)
		}
	}
	// to 缺省回落 as-of/今天；as-of 缺省取 to；from 缺省 to-180 自然日，非法日期直接拒绝。
	if toC == "" {
		if asOfC != "" {
			toC = asOfC
		} else {
			toC = todayC
		}
	}
	if asOfC == "" {
		asOfC = toC
	}
	if opts.From != "" {
		fromC = cntime.CompactDay(opts.From)
		if fromC == "" {
			return "", "", "", fmt.Errorf("--from 日期非法: %q", opts.From)
		}
	} else {
		fromC = fuyaoShadowAddDays(toC, -fuyaoShadowDefaultLookbackDays)
		if fromC == "" {
			return "", "", "", fmt.Errorf("无法从 --to 推算 --from: %q", toC)
		}
	}
	if fromC > toC {
		return "", "", "", fmt.Errorf("--from(%s) 不能晚于 --to(%s)", fromC, toC)
	}
	return fromC, toC, asOfC, nil
}

func fuyaoShadowAddNote(notes *[]string, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	for _, existing := range *notes {
		if existing == msg {
			return
		}
	}
	*notes = append(*notes, msg)
}

// evaluateFuyaoShadow 遍历信号日，计算 16 因子观察并给出判定与使用建议。
func evaluateFuyaoShadow(returns *fuyaoShadowReturns, src *fuyaoShadowSources, crit fuyaoShadowCriteria,
	newsMaxAge, hotMaxAge, limitLookback, seriesMin int) ([]fuyaoShadowFactorReport, map[string]int) {
	specs := fuyaoShadowSpecs()
	stockAcc := map[string]*fuyaoShadowStockAccum{}
	marketAcc := map[string]*fuyaoShadowMarketAccum{}
	for _, spec := range specs {
		if spec.Level == fuyaoShadowLevelStock {
			stockAcc[spec.FactorID] = newFuyaoShadowStockAccum(crit.Quantiles, crit.BandSampleCap)
		} else {
			marketAcc[spec.FactorID] = &fuyaoShadowMarketAccum{}
		}
	}
	finFieldToID := map[string]string{}
	for _, spec := range specs {
		if spec.Kind == fuyaoShadowKindFinancial {
			finFieldToID[spec.FinField] = spec.FactorID
		}
	}
	if returns != nil {
		for di := range returns.dayRets {
			dr := &returns.dayRets[di]
			if len(dr.codes) == 0 {
				continue
			}
			retMap := make(map[string]float64, len(dr.codes))
			for i, code := range dr.codes {
				retMap[code] = dr.rets[i]
			}
			values := map[string]map[string]float64{}
			setVal := func(fid, code string, v float64) {
				if !fuyaoShadowFinite(v) {
					return
				}
				m := values[fid]
				if m == nil {
					m = map[string]float64{}
					values[fid] = m
				}
				m[code] = v
			}

			// 财务因子：按 PIT 选期并计算 8 个财务字段，缺股本/收盘价时 fcf_yield 自然缺席。
			if src != nil && len(src.finByCode) > 0 {
				for _, code := range dr.codes {
					periods := src.finByCode[code]
					if len(periods) == 0 {
						continue
					}
					p := fuyaoShadowFinPick(periods, dr.day)
					if p == nil {
						continue
					}
					shares := fuyaoShadowSharesAt(src.sharePrimary, src.shareSecondary, code, dr.day)
					closeVal := returns.latestRawClose(code, dr.day)
					for field, v := range fuyaoShadowFinValues(p, shares, closeVal) {
						if fid, ok := finFieldToID[field]; ok {
							setVal(fid, code, v)
						}
					}
				}
			}
			if src != nil && src.newsMissing == "" {
				if snap, ok := fuyaoShadowNewsAt(src.newsDays, src.newsByDay, dr.day, newsMaxAge); ok {
					for code, row := range snap {
						if _, ok := retMap[code]; !ok {
							continue
						}
						if row.Notice.Valid || row.Flash.Valid {
							cnt := 0.0
							if row.Notice.Valid {
								cnt += float64(row.Notice.Int64)
							}
							if row.Flash.Valid {
								cnt += float64(row.Flash.Int64)
							}
							setVal("NoticeHeat", code, cnt)
						}
						if row.Neg.Valid {
							setVal("NoticeNeg", code, float64(row.Neg.Int64))
						}
					}
				}
			}
			if src != nil && src.hotMissing == "" {
				if snap, ok := fuyaoShadowHotAt(src.hotDays, src.hotByDay, dr.day, hotMaxAge); ok {
					for code, row := range snap {
						if _, ok := retMap[code]; !ok {
							continue
						}
						setVal("HotRank", code, float64(row.Rank))
						if row.RankChange.Valid {
							setVal("HotRankChg", code, float64(row.RankChange.Int64))
						}
					}
				}
			}

			for _, spec := range specs {
				if spec.Level != fuyaoShadowLevelStock {
					continue
				}
				vals := values[spec.FactorID]
				if len(vals) == 0 {
					continue
				}
				if acc := stockAcc[spec.FactorID]; acc != nil {
					acc.addDay(dr.day, vals, retMap, dr.codes, crit)
				}
			}

			// 市场级 emo_* 序列：取 trade_date<=t 最近 lookback 行，滚动历史做分位后再记录观察。
			if src != nil && src.limitMissing == "" && dr.hasMean {
				seal, p2, p3, latestSeal, hasSeal, hasRow :=
					fuyaoShadowLimitWindow(src.limitRows, dr.day, limitLookback)
				if hasRow {
					if p, ok := fuyaoShadowSeriesPercentile(seal, seriesMin); ok {
						marketAcc["emo_seal_rate"].addDay(dr.day, p, dr.mean)
					}
					if p, ok := fuyaoShadowSeriesPercentile(p2, seriesMin); ok {
						marketAcc["emo_promo_two"].addDay(dr.day, p, dr.mean)
					}
					if p, ok := fuyaoShadowSeriesPercentile(p3, seriesMin); ok {
						marketAcc["emo_promo_three"].addDay(dr.day, p, dr.mean)
					}
					if hasSeal {
						marketAcc["emo_seal_rate_now"].addDay(dr.day, latestSeal, dr.mean)
					}
				}
			}
		}
	}

	// 汇总各因子状态：降级/语义未核实只把 usable 降为 watch，其余保持原判定。
	degraded := returns != nil && returns.degraded
	summary := map[string]int{"total": len(specs)}
	reports := make([]fuyaoShadowFactorReport, 0, len(specs))
	for _, spec := range specs {
		rep := fuyaoShadowFactorReport{
			FactorID:              spec.FactorID,
			InputKey:              spec.InputKey,
			Group:                 spec.Group,
			Level:                 spec.Level,
			Kind:                  spec.Kind,
			BandMap:               spec.BandMap,
			ExpectedSign:          spec.ExpectedSign,
			DirectionNote:         spec.DirectionNote,
			EconomicPrior:         spec.EconomicPrior,
			BlockingDefects:       append([]string(nil), spec.BlockingDefects...),
			SemanticsUnverified:   spec.SemanticsUnverified,
			Applied:               false,
			OwnerApprovalRequired: true,
		}
		missing := fuyaoShadowSourceMissing(spec, src)
		if spec.Level == fuyaoShadowLevelStock {
			acc := stockAcc[spec.FactorID]
			var m *fuyaoShadowStockMetrics
			if acc != nil {
				m = acc.finalize(spec.FactorID, crit)
			}
			rep.StockMetrics = m
			status, usable, reason := judgeStock(spec, m, crit, missing, degraded)
			rep.Status, rep.Usable, rep.Reason = status, usable, reason
			rep.ProposedUsage = buildStockProposal(spec, m, status)
		} else {
			acc := marketAcc[spec.FactorID]
			var m *fuyaoShadowMarketMetrics
			if acc != nil {
				m = acc.finalize(crit)
			}
			rep.MarketMetrics = m
			status, usable, reason := judgeMarket(spec, m, crit, missing, degraded)
			rep.Status, rep.Usable, rep.Reason = status, usable, reason
			rep.ProposedUsage = buildMarketProposal(spec, m, status)
		}
		summary[rep.Status]++
		reports = append(reports, rep)
	}
	// summary 中 usable 由循环累加生成；确保四类计数键始终存在（无则 0，不隐藏字段）。
	for _, k := range []string{fuyaoShadowStatusUsable, fuyaoShadowStatusWatch,
		fuyaoShadowStatusInsuffic, fuyaoShadowStatusAbstain} {
		if _, ok := summary[k]; !ok {
			summary[k] = 0
		}
	}
	return reports, summary
}

// runFuyaoShadow 解析参数、只读装配、评估并落盘 JSON 产物。
func runFuyaoShadow(dbPath string, args []string, out io.Writer) (string, *fuyaoShadowReport, error) {
	opts, err := parseFuyaoShadowOptions(args)
	if err != nil {
		return "", nil, err
	}
	fromC, toC, asOfC, err := fuyaoShadowResolveDays(opts)
	if err != nil {
		return "", nil, err
	}
	roDB, err := openCalibRO(dbPath)
	if err != nil {
		return "", nil, err
	}
	defer roDB.Close()

	notes := []string{}
	returns := loadFuyaoShadowReturns(roDB, fromC, toC, opts.Horizon, &notes)
	src := loadFuyaoShadowSources(roDB, fromC, toC, opts.NewsMaxAgeDays, opts.HotlistMaxAgeDays, &notes)
	fuyaoShadowAddNote(&notes, "no_writes: 只读查询，未写 factor_rules/fuyao_*_bands/载体静态键；17 个福耀静态键与四张 band 表保持基线（默认关/空）")
	fuyaoShadowAddNote(&notes, "observation_cutoff: "+fuyaoShadowObservationCutoff)
	fuyaoShadowAddNote(&notes, "factor_consumption_map: financial→_banded_score(fuyao_fin_bands)；scalar_proxy→_scalar_score(fuyao_news/hotlist/limit_stats_bands)；series→time_series_percentile（无 band）")
	// §FUYAO-EMO-SEAL-NOW（2026-12-27）：旧日期串缺陷已修，改写事实说明（不再保留旧 known_defect 文字）。
	fuyaoShadowAddNote(&notes, "emo_seal_rate_now_input_fixed: 云端 pregen 产出数值键 fuyao_seal_rate_now（保留 fuyao_seal_rate_day 作出处），载体 spec 已改读数值；旧快照缺新键时仍 fail-closed 弃权；band/开关按 owner 2026-12-27 已批方向待 §4 精确值与证据按审批模板落盘，未落盘前保持 {}/false")

	crit := fuyaoShadowCriteria{
		MinStocksPerDay:   opts.MinStocks,
		MinDays:           opts.MinDays,
		MinAbsIC:          opts.MinAbsIC,
		MinAbsIR:          opts.MinIR,
		MinTStat:          opts.MinTStat,
		MinHitRatio:       opts.MinHitRatio,
		MinAbsRankCorr:    opts.MinRankCorr,
		CostBps:           opts.CostBps,
		Quantiles:         opts.Quantiles,
		SeriesMinSamples:  opts.SeriesMinSamples,
		BandSampleCap:     200000,
		ObservationCutoff: fuyaoShadowObservationCutoff,
	}
	reports, summary := evaluateFuyaoShadow(returns, src, crit,
		opts.NewsMaxAgeDays, opts.HotlistMaxAgeDays, opts.LimitStatsLookback, opts.SeriesMinSamples)
	report := &fuyaoShadowReport{
		Schema:                fuyaoShadowSchema,
		AsOf:                  asOfC,
		From:                  fromC,
		To:                    toC,
		Horizon:               opts.Horizon,
		CostBps:               opts.CostBps,
		ObservationCutoff:     fuyaoShadowObservationCutoff,
		SignalDays:            len(returns.signalDays),
		ReturnObsPairs:        fuyaoShadowNowRows(returns),
		ReturnsBasis:          returns.basis,
		ReturnsDegraded:       returns.degraded,
		Criteria:              crit,
		Applied:               false,
		OwnerApprovalRequired: true,
		FactorParamsWritten:   false,
		Summary:               summary,
		Factors:               reports,
		Notes:                 notes,
	}
	artifact := filepath.Join(opts.OutDir, "artifacts", "research", "fuyao_shadow_"+asOfC+".json")
	if err := os.MkdirAll(filepath.Dir(artifact), 0o755); err != nil {
		return "", nil, fmt.Errorf("创建产物目录失败: %w", err)
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("序列化产物失败: %w", err)
	}
	body = append(body, '\n')
	if err := os.WriteFile(artifact, body, 0o644); err != nil {
		return "", nil, fmt.Errorf("写入产物失败: %w", err)
	}
	if out != nil {
		fmt.Fprintf(out,
			"%s path=%s as_of=%s from=%s to=%s basis=%s degraded=%v applied=false owner_approval_required=true usable=%d watch=%d insufficient_data=%d abstain=%d total=%d\n",
			fuyaoShadowResultPrefix, artifact, asOfC, fromC, toC, returns.basis, returns.degraded,
			summary[fuyaoShadowStatusUsable], summary[fuyaoShadowStatusWatch],
			summary[fuyaoShadowStatusInsuffic], summary[fuyaoShadowStatusAbstain], summary["total"])
	}
	return artifact, report, nil
}
