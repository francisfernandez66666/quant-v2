// 从研究 SQLite 库装配单只股票的 StockSeries（B3/B4 的数据入口）。
// 财务字段做点对时对齐（取 ann_date ≤ 当日 的最新报告），避免未来函数。
// English: assembles a single stock's StockSeries from the research SQLite DB (the data entry for B3/B4).
// Financial fields are point-in-time aligned (the latest report with ann_date <= today) to avoid look-ahead.
package research

import (
	"fmt"
	"math"
	"sort"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/store"
)

// Assemble 从 store 装配单只股票 [start,end] 区间的研究序列。
// 区间内无行情返回错误；行情存在但某类数据缺失时对应字段为 0/NaN（由因子层过滤）。
// English: Assemble builds one stock's research series over [start,end] from the store DB.
// It returns an error when there is no market data; when bars exist but some data type is missing,
// the corresponding fields are 0/NaN (filtered by the factor layer).
// （Assemble builds one stock's research series over [start,end] from the store DB.
// Financial fields are point-in-time aligned to each bar via ann_date.）
func Assemble(db *store.DB, code, start, end string) (*factor.StockSeries, error) {
	return AssembleWithPanels(db, code, start, end, nil)
}

// AssembleWithPanels 带市场级面板的装配（§REPLAY-INPUTS 2026-11-28）。
//
// 与 `Assemble` 的唯一区别是末尾多一段 `fillMarketLegs`：把 D1 / 指数涨跌幅 /
// 个股资金流双分母 / 板块净流入分位 / 龙头代理分位填进 StockSeries 的八个新列。
// 为什么不直接改 `Assemble` 的签名：它还有三个既有调用方（B3 扫参、IC 计算、咨询富化），
// 改签名等于逼这些调用方去装面板——它们只需要价量与财务。
// 传 nil 面板是合法形态：价量财务照装，市场级八列保持 NaN，相关因子腿按弃权运行（fail-closed）。
//
// English: same assembly plus the eight market-level columns; a nil panel leaves them NaN
// so the dependent factor legs abstain instead of scoring a fabricated neutral value.
func AssembleWithPanels(db *store.DB, code, start, end string, p *Panels) (*factor.StockSeries, error) {
	hfq, err := db.HfqBars(code, start, end)
	if err != nil {
		return nil, err
	}
	if len(hfq) == 0 {
		return nil, fmt.Errorf("%s 区间 %s-%s 无行情", code, start, end)
	}
	// 加载该股区间全部数据：前复权日K、原始K、每日基本面、历史财务与利润表。
	raw, err := db.RawBars(code, start, end)
	if err != nil {
		return nil, err
	}
	basic, err := db.DailyBasicRange(code, start, end)
	if err != nil {
		return nil, err
	}
	// §PIT-FIN（pit_fin=true）：财务/利润表统一走公告日截断的 PIT 读接口，不再读全量快照。
	// English: financials/income go through announcement-date PIT readers (pit_fin=true).
	finaPts, err := db.FinaHistoryPIT(code, end)
	if err != nil {
		return nil, err
	}
	if len(finaPts) == 0 {
		if alt, aerr := db.ThsFinIncomePIT(code, end); aerr == nil && len(alt) > 0 {
			finaPts = alt
		}
	}
	incomePts, _, err := db.IncomeHistoryPIT(code, end)
	if err != nil {
		return nil, err
	}
	if len(incomePts) == 0 {
		if alt, aerr := db.ThsFinIncomePIT(code, end); aerr == nil && len(alt) > 0 {
			incomePts = alt
		}
	}

	s := &factor.StockSeries{Dates: make([]string, len(hfq))}
	fillSlices(s, len(hfq))
	for i, b := range hfq {
		s.Dates[i] = b.Date
		s.Open[i], s.High[i], s.Low[i], s.CloseHfq[i] = b.Open, b.High, b.Low, b.Close
		s.Vol[i], s.Amount[i] = b.Vol, b.Amount
	}

	// §Phase2 情绪因子入池：预取区间内逐日市场情绪统计，按日期回填（全体标的一致）。
	// 缺失日（涨停池未收录）保留 NaN，由因子层过滤。
	// English: Phase-2 sentiment factors — preload per-day market sentiment stats over [start,end]
	// and backfill by date (uniform across the universe); days without pool data stay NaN.
	if emos, err := db.EmotionStatsRange(start, end); err == nil {
		emoByDate := make(map[string]store.EmotionStat, len(emos))
		for _, e := range emos {
			emoByDate[e.Date] = e
		}
		for i, d := range s.Dates {
			if e, ok := emoByDate[d]; ok {
				s.EmoLimitUp[i] = float64(e.LimitUp)
				s.EmoBreakCnt[i] = float64(e.BreakCnt)
				s.EmoMaxBoard[i] = float64(e.MaxBoard)
				s.EmoBlastRate[i] = e.BlastRate
			}
		}
	}

	// 原始价（规模因子用）
	// English: raw price (used by the size factor).
	rawByDate := make(map[string]float64, len(raw))
	for _, b := range raw {
		rawByDate[b.Date] = b.Close
	}
	// 每日指标
	// English: daily metrics.
	basicByDate := make(map[string]store.DailyBasic, len(basic))
	for _, b := range basic {
		basicByDate[b.Date] = b
	}
	for i, d := range s.Dates {
		if c, ok := rawByDate[d]; ok {
			s.CloseRaw[i] = c
		}
		if b, ok := basicByDate[d]; ok {
			s.Turnover[i] = b.TurnoverRate
			s.PeTTM[i] = b.PETTM
			s.Pb[i] = b.PB
			s.PsTTM[i] = b.PSTTM
			s.PcfTTM[i] = b.PcfTTM
			s.DvTTM[i] = b.DVTTM
			s.TotalShare[i] = b.TotalShare
			s.IsST[i] = float64(b.IsST)
		}
	}

	// 财务点对时：按 (end_date, ann_date) 排序后对每个交易日取 ann_date ≤ 当日 的最新报告
	// English: point-in-time financials: after sorting by (end_date, ann_date), take for each trading day the latest report with ann_date <= that day.
	finaPIT := alignFinaPIT(finaPts, incomePts, s.Dates)
	for i := range s.Dates {
		if f, ok := finaPIT[i]; ok {
			s.Roe[i] = f.roe
			s.GrossMargin[i] = f.grossMargin
			s.NetMargin[i] = f.netMargin
			s.DebtToAssets[i] = f.debtToAssets
			s.YoyNetProfit[i] = f.yoyNetProfit
			s.SingleQuarterNIYoy[i] = f.sue
		}
	}
	// §ENH-A 单票涨停微结构装载：ths 三池按 (ts_code, trade_date) 索引 seek 取该股事件行，
	// 按日对齐进 StockSeries（非涨停日 连板数/炸板次数/封单比=0、首封=NaN）。
	// 面板逐股每窗一次查询、行数=该股涨停事件数（几十行），成本可忽略。
	luEvents, luErr := db.LimitUpsForCode(code, start, end)
	breakCntByDate, bkErr := db.BreakCntForCode(code, start, end)
	if luErr == nil || bkErr == nil {
		dateIdx := make(map[string]int, len(s.Dates))
		for i, d := range s.Dates {
			dateIdx[d] = i
		}
		for i, d := range s.Dates {
			s.LimitBoard[i], s.SealAmtRatio[i], s.BreakCnt[i] = 0, 0, math.NaN()
			s.FirstSealMin[i] = math.NaN()
			if n, ok := breakCntByDate[d]; ok {
				s.BreakCnt[i] = float64(n)
			}
		}
		for _, ev := range luEvents {
			i, ok := dateIdx[ev.TradeDate]
			if !ok {
				continue
			}
			s.LimitBoard[i] = float64(ev.ContinueCnt)
			s.FirstSealMin[i] = parseHHMMToMin(ev.FirstSealTime)
			// 封单比 = 峰值封单额 / 流通市值（daily_basic 万元口径 ×1e4 归元）；
			// 流通市值缺失记 NaN（不能折算成 0——那会把"缺数据"误判成"无封单"）。
			if cmv := basicByDate[ev.TradeDate].CircMV; cmv > 0 && ev.MaxSealMoney > 0 {
				s.SealAmtRatio[i] = ev.MaxSealMoney / (cmv * 1e4)
			} else if ev.MaxSealMoney > 0 {
				s.SealAmtRatio[i] = math.NaN()
			} else {
				s.SealAmtRatio[i] = 0
			}
		}
	}
	// §REPLAY-INPUTS 2026-11-28：市场级八列（档 2/档 3）。读不到就留 NaN，由因子层弃权。
	fillMarketLegs(db, s, code, start, end, p)
	return s, nil
}

// parseHHMMToMin "HH:MM" → 当日 0 点起分钟数（"09:35"=575）；空/非法返回 NaN。
// English: "HH:MM" to minutes-from-midnight; empty/invalid → NaN.
func parseHHMMToMin(hhmm string) float64 {
	if len(hhmm) < 4 {
		return math.NaN()
	}
	var h, m int
	if _, err := fmt.Sscanf(hhmm[:5], "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return math.NaN()
	}
	return float64(h*60 + m)
}

// finaPITValue 点对时后的财务值。
// English: finaPITValue is the financial values after point-in-time alignment.
type finaPITValue struct {
	roe, grossMargin, netMargin, debtToAssets, yoyNetProfit, sue float64
}

// alignFinaPIT 把公告日截断后的 PIT 点对齐到每个交易日（只取 AnnDate<=当日的最新点）。
// SUE 序列按 income PIT 点映射（ths_fin_income 用 parent_holder_net_profit，income 用 n_income_attr_p）。
func alignFinaPIT(fina []store.FinPoint, income []store.FinPoint, dates []string) map[int]finaPITValue {
	rows := make([]store.IncomeRow, 0, len(income))
	for _, pt := range income {
		ni := pt.Metrics["n_income_attr_p"]
		if v, ok := pt.Metrics["parent_holder_net_profit"]; ok {
			ni = v
		}
		rows = append(rows, store.IncomeRow{EndDate: pt.EndDate, NIncomeAttrP: ni})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].EndDate < rows[j].EndDate })
	sueByEnd := make(map[string]float64, len(rows))
	if len(rows) > 0 {
		sues := SingleQuarterNetProfitYoy(rows)
		for i, r := range rows {
			if i < len(sues) {
				sueByEnd[r.EndDate] = sues[i]
			}
		}
	}
	type rec struct {
		ann string
		pt  store.FinPoint
	}
	recs := make([]rec, 0, len(fina))
	for _, pt := range fina {
		if pt.AnnDate == "" {
			continue
		}
		recs = append(recs, rec{ann: pt.AnnDate, pt: pt})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].ann < recs[j].ann })
	out := make(map[int]finaPITValue)
	var best *rec
	j := 0
	for i, d := range dates {
		for j < len(recs) && recs[j].ann <= d {
			best = &recs[j]
			j++
		}
		if best == nil {
			continue
		}
		m := best.pt.Metrics
		val := finaPITValue{
			roe:          m["roe"],
			grossMargin:  m["grossprofit_margin"],
			netMargin:    m["netprofit_margin"],
			debtToAssets: m["debt_to_assets"],
			yoyNetProfit: m["yoy_net_profit"],
			sue:          sueByEnd[best.pt.EndDate],
		}
		// ths_fin_income 兜底：无 fina_indicator 时 roe 等字段缺，仍映射净利同比。
		if best.pt.Source == "ths_fin_income" {
			val.sue = sueByEnd[best.pt.EndDate]
		}
		out[i] = val
	}
	return out
}

// alignFina 把财务快照（按 ann_date 排序）对齐到每个交易日的点对时值。
// English: alignFina aligns the financial snapshots (sorted by ann_date) to each trading day's point-in-time value.
func alignFina(fina []store.FinaRow, income []store.IncomeRow, dates []string) map[int]finaPITValue {
	// SUE 序列（按 end_date 对齐）与公告日（fina 提供）
	// English: SUE series (aligned by end_date) and announcement dates (provided by fina).
	sueByEnd := make(map[string]float64)
	for i, r := range income {
		sueByEnd[r.EndDate] = SingleQuarterNetProfitYoy(income)[i]
	}
	annByEnd := make(map[string]string)
	for _, f := range fina {
		annByEnd[f.EndDate] = f.AnnDate
	}

	// rec 单条财务记录：公告日期 + 原始财务行（用于按公告日对齐）。
	type rec struct {
		ann string
		f   store.FinaRow
	}
	recs := make([]rec, 0, len(fina))
	for _, f := range fina {
		ann := f.AnnDate
		if ann == "" {
			ann = f.EndDate // 公告日缺失时保守按报告期末日（实际更晚，宁可晚不可早）
			// English: when the announcement date is missing, conservatively use the reporting-period end date (actually later; better late than early).
		}
		recs = append(recs, rec{ann: ann, f: f})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].ann < recs[j].ann })

	out := make(map[int]finaPITValue)
	var best *rec // 跨日期携带：单调推进后保持"最近已披露"
	// English: carried across dates: keeps the "most recently disclosed" one as it advances monotonically.
	j := 0
	for i, d := range dates {
		for j < len(recs) && recs[j].ann <= d {
			best = &recs[j]
			j++
		}
		if best == nil {
			continue
		}
		out[i] = finaPITValue{
			roe:          best.f.ROE,
			grossMargin:  best.f.GrossMargin,
			netMargin:    best.f.NetMargin,
			debtToAssets: best.f.DebtToAssets,
			yoyNetProfit: best.f.YoyNetProfit,
			sue:          sueByEnd[best.f.EndDate],
		}
	}
	return out
}

// fillSlices 初始化 StockSeries 数值切片为 NaN（缺失语义），并补日期切片长度。
// English: fillSlices initializes the StockSeries numeric slices to NaN (missing semantics) and fills the date slice length.
func fillSlices(s *factor.StockSeries, n int) {
	s.Open = make([]float64, n)
	s.High = make([]float64, n)
	s.Low = make([]float64, n)
	s.CloseHfq = make([]float64, n)
	s.CloseRaw = make([]float64, n)
	s.Vol = make([]float64, n)
	s.Amount = make([]float64, n)
	s.EmoLimitUp = make([]float64, n)
	s.EmoBreakCnt = make([]float64, n)
	s.EmoMaxBoard = make([]float64, n)
	s.EmoBlastRate = make([]float64, n)
	// §ENH-A 涨停微结构四列（默认 NaN，Assemble 装载后非事件日为 0/NaN 语义）。
	s.LimitBoard = make([]float64, n)
	s.SealAmtRatio = make([]float64, n)
	s.BreakCnt = make([]float64, n)
	s.FirstSealMin = make([]float64, n)
	s.Turnover = make([]float64, n)
	s.PeTTM = make([]float64, n)
	s.Pb = make([]float64, n)
	s.PsTTM = make([]float64, n)
	s.PcfTTM = make([]float64, n)
	s.DvTTM = make([]float64, n)
	s.TotalShare = make([]float64, n)
	s.IsST = make([]float64, n)
	s.Roe = make([]float64, n)
	s.GrossMargin = make([]float64, n)
	s.NetMargin = make([]float64, n)
	s.DebtToAssets = make([]float64, n)
	s.YoyNetProfit = make([]float64, n)
	s.SingleQuarterNIYoy = make([]float64, n)
	// §REPLAY-INPUTS 2026-11-28 新增七列 + D1 列必须在这里分配并**先填 NaN**。
	// 为什么强调"先填 NaN"：Go 的 make 给出的是 0，而 0 在这七列里都是一条真读数
	// （涨跌幅 0＝平盘、分位 0＝最弱、净流入 0＝中性）。装配层只写有读数的格子，
	// 剩下的必须是 NaN，否则"腿没接上"会被读成"今天全是中性"。
	s.D1 = make([]float64, n)
	s.IndexChange = make([]float64, n)
	s.FlowToday = make([]float64, n)
	s.Flow5d = make([]float64, n)
	s.FlowCapToday = make([]float64, n)
	s.FlowCap5d = make([]float64, n)
	s.SectorFlowQuantile = make([]float64, n)
	s.SectorGainRank = make([]float64, n)
	for i := 0; i < n; i++ {
		s.Open[i], s.High[i], s.Low[i], s.CloseHfq[i] = math.NaN(), math.NaN(), math.NaN(), math.NaN()
		s.CloseRaw[i] = math.NaN()
		s.Vol[i], s.Amount[i] = math.NaN(), math.NaN()
		s.Turnover[i] = math.NaN()
		s.PeTTM[i], s.Pb[i], s.PsTTM[i], s.PcfTTM[i], s.DvTTM[i] = math.NaN(), math.NaN(), math.NaN(), math.NaN(), math.NaN()
		s.TotalShare[i] = math.NaN()
		s.IsST[i] = math.NaN()
		s.Roe[i], s.GrossMargin[i], s.NetMargin[i], s.DebtToAssets[i] = math.NaN(), math.NaN(), math.NaN(), math.NaN()
		s.YoyNetProfit[i], s.SingleQuarterNIYoy[i] = math.NaN(), math.NaN()
		s.EmoLimitUp[i], s.EmoBreakCnt[i] = math.NaN(), math.NaN()
		s.EmoMaxBoard[i], s.EmoBlastRate[i] = math.NaN(), math.NaN()
		// §REPLAY-INPUTS 八列市场级输入同样先铺 NaN（缺数＝弃权，不是中性）。
		s.D1[i] = math.NaN()
		s.IndexChange[i] = math.NaN()
		s.FlowToday[i], s.Flow5d[i] = math.NaN(), math.NaN()
		s.FlowCapToday[i], s.FlowCap5d[i] = math.NaN(), math.NaN()
		s.SectorFlowQuantile[i], s.SectorGainRank[i] = math.NaN(), math.NaN()
	}
}
