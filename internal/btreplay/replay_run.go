// replay_run.go：自 replay.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package btreplay

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy"
)

// adapterID 返回 adapter 的稳定英文 ID：库规则取 ruleID（fac_*/pat_*），
// 内置战法按类型映射（double_bump/dragon/dragon_return/n_shape）。
// English: stable ASCII ID per adapter (rule ID for library entries, registry name for builtins).

// replayWorkers §BATCH-BT-PARALLEL：回放适配器并发的生效值——
// 请求 <2 或适配器 <2 一律 1（旧行为）；>3 硬钳 3。
func replayWorkers(requested, adapters int) int {
	if requested < 2 || adapters < 2 {
		return 1
	}
	if requested > 3 {
		return 3
	}
	return requested
}

// mergeFrom §BATCH-BT-PARALLEL 收尾聚合：把 per-worker 分钟源并回父级
// （缓存取并集、计数器求和），聚合口径 = 串行逐字节一致。
func (s *storeMinuteMACD) mergeFrom(q *storeMinuteMACD) {
	if s == nil || q == nil {
		return
	}
	s.looks += q.looks
	s.hits += q.hits
	s.queries += q.queries
	for k, v := range q.cache {
		if _, ok := s.cache[k]; !ok {
			s.cache[k] = v
		}
	}
}

// mergeFrom §BATCH-BT-PARALLEL 收尾聚合：财务源按票归集（visible 粘滞规则同 mark）。
func (p *finaProvider) mergeFrom(q *finaProvider) {
	if p == nil || q == nil {
		return
	}
	for ts, rows := range q.rows {
		if _, ok := p.rows[ts]; !ok {
			p.rows[ts] = rows
		}
	}
	for ts := range q.failed {
		p.failed[ts] = true
	}
	for ts, st := range q.status {
		p.mark(ts, st)
	}
	for ts := range q.futureHit {
		p.futureHit[ts] = true
	}
}

// mergeFrom §BATCH-BT-PARALLEL 收尾聚合：序列源只聚合计数器（面板/闸读数是父级一次装配的常量）。
func (s *seriesSource) mergeFrom(q *seriesSource) {
	if s == nil || q == nil {
		return
	}
	s.assemblies += q.assemblies
	s.assembleFallback += q.assembleFallback
	s.hits += q.hits
	s.skips += q.skips
}

// cloneStoreMinuteMACD §BATCH-BT-PARALLEL：给并发 worker 一份独立缓存/计数器的分钟源
// （db 与裸代码反查表共享——反查表装配后只读）。
func cloneStoreMinuteMACD(src *storeMinuteMACD) *storeMinuteMACD {
	if src == nil {
		return nil
	}
	w := &storeMinuteMACD{db: src.db, scale: src.scale, window: src.window,
		cache: map[string]minuteMACDEntry{}, byBare: make(map[string]string, len(src.byBare))}
	for k, v := range src.byBare {
		w.byBare[k] = v
	}
	return w
}

// runOneAdapter 单个适配器的全池回放循环（串行/并发 worker 共用同一份实现）。
// 返回 (汇总, 适配器ID, Risk-1 千元口径归一计数)。
func (o *Options) runOneAdapter(db *store.DB, ad adapter, codes []string, industryChg map[string]map[string]float64) (*summary, string, int) {
	// §回测自动增强：每战法装配一次动态滑点上下文（含 paper_trades 校准合并；
	// 增强关闭 = nil = 全部旧行为）。
	kind := ""
	if kp, ok := ad.(kindProvider); ok {
		kind = kp.Kind()
	}
	o.slip, _ = o.buildSlipCtx(db, ad.Name(), kind)
	adID := adapterID(ad)
	var trades []trade
	lastPct := -10
	fixed := 0
	for ci2, tsCode := range codes {
		if pct := ci2 * 100 / len(codes); pct >= lastPct+10 && len(codes) > 0 {
			lastPct = pct
			fmt.Printf("回测进度 %d%% [%s]\n", pct, adID)
		}
		code := strings.Split(tsCode, ".")[0] // 000001.SZ -> 000001
		// §GAP4 复权价回放：HfqBars 后复权序列——除权缺口不再被误判为真实暴跌
		// （RawBars 口径下移动止损/破位在除权日假触发、盈亏被扭曲）。
		bars, err := db.HfqBars(tsCode, o.Start, o.End)
		if err != nil {
			continue
		}
		if len(bars) < 15 {
			continue
		}
		klines := toDataKLine(bars)
		// §MINUTE-K 逐股注入分钟口径来源（动量适配器认它，其它适配器跳过）。
		o.applyMinuteScope(ad, tsCode)
		// §B2 财务输入逐股注入（含兜底兄弟，见 applyFinaScope 的 B6 教训注释）。
		o.applyFinaScope(ad, tsCode)
		// §REPLAY-INPUTS 档 1：与财务同一个注入点（含兜底兄弟），换票时取该票整段序列。
		o.applySeriesScope(ad, tsCode)
		// §Risk-1 单位自校：tushare 口径库 amount=千元，均价带判定后归一（仅增强模式）
		if o.slip != nil && fixAmountScale(klines) {
			fixed++
		}
		trades = append(trades, o.backtestStock(code, klines, ad, industryChg[code])...)
		// §节流：每处理完一只股票 sleep 指定毫秒（并发 worker 各自节流，语义不变）。
		if o.ThrottleMs > 0 {
			time.Sleep(time.Duration(o.ThrottleMs) * time.Millisecond)
		}
	}
	sm := summarize(trades, o.RiskFreeRate)
	if sm.Name == "" {
		// 零触发时 summarize 拿不到交易行，名字会空——报告头变成"战法历史回测: （N 只股票）"。
		sm.Name = ad.Name()
	}
	sm.Approx = o.approxNote(adID)
	return sm, adID, fixed
}

// adapterID 报告/诊断用的适配器稳定标识：库规则用 Kind()（fac_*/pat_*），
// 内置形态按类型枚举回退，动量恒 "momentum"。§BATCH-BT-PARALLEL 的 worker 内
// 适配器重建表（workerAds）也以它为键——新增适配器类型必须在此登记，否则并发
// worker 找不到自己的实例。
func adapterID(ad adapter) string {
	if kp, ok := ad.(kindProvider); ok {
		if k := kp.Kind(); k != "" {
			return k
		}
	}
	switch ad.(type) {
	case *doubleBumpAdapter:
		return "double_bump"
	case *dragonAdapter:
		return "dragon"
	case *dragonReturnAdapter:
		return "dragon_return"
	case *nShapeAdapter:
		return "n_shape"
	case *momentumAdapter:
		return "momentum"
	}
	return ""
}

// BuiltinDisplayName 返回内置战法的显示名（"动量"/"双响炮"…），取处就是适配器自己的 Name()——
// 同一字面，不存在第二份名字清单。
// 为什么单独导出：排摸记录行的名称不能依赖"这一轮回放跑出了交易"（区间内 0 笔的战法很多，
// 名字若从交易行反查就会是空串，一行没有名字的记录会被读成坏数据而不是"这轮没机会"）。
// English: display name straight from the adapter (the single source of the label), so a strategy
// that replays zero trades still gets a correctly named row.
func BuiltinDisplayName(id string) string {
	ad, err := newAdapter(id, false, 0)
	if err != nil {
		return ""
	}
	return ad.Name()
}

// approxNote 出门文本 = 静态近似说明 + 本轮**实测**的分钟口径覆盖率 + 本轮**实测**的兜底互斥兄弟集。
// 为什么必须拼实测值而不是把那句话改写成"已经用真 5 分钟了"：同一句声明在"回填跑完"和
// "库是空的"两种运行里长得不一样，但报告上看起来一样——本仓反复出事的"降级报成功"形态。
// §LIB-GATE 追加兄弟集尺寸：动量是兜底档，兄弟集（同批非兜底档战法，含库规则 fac_*/pat_*）当日
// 出过信号它就不入场，所以**兄弟越多动量越少**。2026-09-25 两次 all 回放的动量触发数差 2.1×，
// 根因就在这条判据吃到的战法集合不同（0 条库规则 vs 3 条）。数字出门口径必须自带"当时有几条兄弟"，
// 否则两张表的动量行会被当成同一件事。覆盖率读数来自 storeMinuteMACD 的观测计数（不参与判红）。
func (o *Options) approxNote(id string) string {
	note := ReplayApproxNote(id)
	if id != "momentum" || note == "" {
		return note
	}
	// 兄弟集实测尺寸（运行期装配，非配置项）：库规则条数 + 内置非兜底档数一起写，读者能反推口径。
	note += fmt.Sprintf("; sibling set actually loaded this run: %d non-fallback adapter(s) = library {factor=%d pattern=%d} + builtins (%s gate=%s)",
		len(o.fallbackPeers), o.Library.RulesF, o.Library.RulesP, o.Library.Dir, o.Library.Gate)
	if o.minuteSrc == nil {
		return note + "; minute-basis coverage: NONE (research DB has no minute_klines rows -> every judgement day used the daily MACD approximation above)"
	}
	looks, hits, queries, pct := o.minuteSrc.coverageStats()
	return fmt.Sprintf("%s; minute-basis coverage: %d/%d judgement days used real 5-minute MACD (%.1f%%, %d DB queries), the rest fell back to the daily approximation above",
		note, hits, looks, pct, queries)
}

// ReplayApproxNote 返回某内置战法回放适配器的**近似口径说明**（空串＝无近似/非内置）。
// 用途：排摸/回测读者必须能看见"这一行是近似量出来的"——纯日K完整回放与靠日内快照的
// 近似回放混在一张表里不加标注，读出来同名的数字其实不是一回事。
// survey 产物侧的挂法是把本说明写进 records[].notes（cmd/research/survey.go 内置战法分支），
// 生产回测报告侧由 printReport 直接打在战法名下。
// English: per-strategy approximation note so a survey reader can tell a full-daily replay apart
// from an approximated one (momentum/n_shape/dragon/dragon_return are not exact).
func ReplayApproxNote(id string) string {
	switch id {
	case "momentum":
		// 动量数字出门时必须带着这四句：判据已按实盘语义重写（兜底互斥/当日收盘撮合/买入档），
		// 剩下量不了的只有"日K粒度看不到盘中"这一件事。读者若把这一行当成"5 分钟动量的精确回放"
		// 就会高估它的可比性。
		return "approx replay (criteria rewritten to live semantics 2026-09-24): fallback exclusivity honored (blocked whenever a sibling strategy signaled the same stock the same day, mirroring agent.go's `len(sigs)==0`) and entry at the SIGNAL DAY CLOSE (live matches the momentum pool the same tick), trade only at the live BUY threshold; still approximated -- 5-minute MACD replaced by daily MACD on the days the research DB has no minute bars (see the coverage figure appended at runtime), one judgement per day instead of N intraday rounds (can only miss triggers, not invent them), and the intraday round-to-round momentum-improvement gate is not reproducible (peers are probed with raw triggers, so the blocked-day set is larger than live's -> momentum entries skew LOW)"
	case "n_shape":
		return "approx replay: intraday snapshot approximated from daily bars; D1 injected via -d1 rule score (no LLM/event context)"
	case "dragon":
		return "approx replay: sector resonance (F2/F3) approximated by the stock's industry change; degraded when industry data is missing"
	case "dragon_return":
		return "approx replay: sector leadership (IsSectorTop2/SectorRPS20) relaxed by the -industry switch"
	case "double_bump":
		return "" // 纯日K完整回放，与实盘同源，无近似口径
	}
	return ""
}

// ReplayStat 单策略回放结果（strategy-survey 的对外契约）。字段与内部 summary 同源，
// 刻意**不含**夏普/年化/卡玛——逐笔采样口径下这些风险调整指标无意义（排摸输出曾因此
// 出现"年化 -1e14%"级别的噪声列）。
// English: per-strategy replay stats for the survey; intentionally excludes Sharpe/annual/Calmar,
// which are meaningless under the sampled-trade basis.
type ReplayStat struct {
	ID            string  // 稳定 ASCII ID（内置名 / fac_* / pat_*）
	Name          string  // 显示名（中文，仅供人看）
	Approx        string  // 近似回放说明（空＝完整回放；见 ReplayApproxNote）
	Signals       int     // 触发信号数
	Win           int     // 盈利笔数
	Loss          int     // 亏损笔数
	WinRate       float64 // 胜率%
	AvgWinPct     float64 // 平均盈利%
	AvgLossPct    float64 // 平均亏损%
	ProfitFactor  float64 // 盈亏比
	ExpectancyPct float64 // 期望收益%（每笔）
	AvgHoldDays   float64 // 平均持仓天数
}

// RunCollect 执行回放但以结构化结果返回（不打印汇总报告）——strategy-survey 专用。
// 与 Run 共用 collect() 同一执行路径：排摸数字与生产回测逐字同源，杜绝第二套口径。
// English: runs the same pipeline as Run but returns structured per-adapter stats.
func (o *Options) RunCollect() ([]ReplayStat, error) {
	sums, ids, _, err := o.collect()
	if err != nil {
		return nil, err
	}
	out := make([]ReplayStat, 0, len(sums))
	for i, s := range sums {
		id := ""
		if i < len(ids) {
			id = ids[i]
		}
		out = append(out, ReplayStat{
			ID: id, Name: s.Name, Approx: s.Approx, Signals: s.Count, Win: s.Win, Loss: s.Loss,
			WinRate: s.WinRate, AvgWinPct: s.AvgWinPct, AvgLossPct: s.AvgLossPct,
			ProfitFactor: s.ProfitFactor, ExpectancyPct: s.Expectancy, AvgHoldDays: s.AvgHold,
		})
	}
	return out, nil
}

// Run 执行回放回测主流程（汇总报告打印到 stdout，供 worker 解析 result_text）。
// §LIB-GATE：战法库读数打在报告**第一行**——引用数字的人读的是这份出门文本，不是 stderr 日志；
// 前提不进 stdout 就等于前提没出门（2026-09-25 那次误用的正是只写在日志首行的一句话）。
func (o *Options) Run() error {
	summaries, _, stockCount, err := o.collect()
	if err != nil {
		return err
	}
	fmt.Printf("%s\n", o.Library.String())
	// §B4-PIT：池口径读数与库读数同出口出门——"这组数字跑在什么股票池上"是引用数字的人
	// 必须先看到的前提（缺它=幸存者偏差静默在体）。
	if o.poolNote != "" {
		fmt.Printf("%s\n", o.poolNote)
	}
	// §REPLAY-INPUTS：市场级输入的前提与代理身份与池口径同出口（不新开一段读者要翻的说明）。
	if o.marketNote != "" {
		fmt.Printf("%s\n", o.marketNote)
	}
	printReports(summaries, stockCount)
	// §NONFACTOR-CORE-METRIC（§445）：候选形态回放输出机器可读证据包（EVIDENCE_JSON 单行），
	// 由 scheduler 完成回调补齐 candidate_id/adj_basis_current/窗口后落 research_tasks.result_text。
	// 非候选回放（夜间 library_replay 等）不输出，保持既有输出形状逐字节不变。
	if o.CandidateID > 0 && len(summaries) == 1 && summaries[0] != nil {
		ev := evidenceFromSummary(summaries[0])
		ev.CandidateID = o.CandidateID
		ev.WindowStart = normalizeDateStr(o.Start)
		ev.WindowEnd = normalizeDateStr(o.End)
		ok := true
		ev.VerifyOK = &ok
		ev.ParetoOK = &ok
		if line := marshalEvidenceLine(ev); line != "" {
			fmt.Printf("EVIDENCE_JSON:%s\n", line)
		}
	}
	return nil
}

// collect 回放主流程本体（不含打印）：返回按 adapter 分组的 summary、对应的稳定 ID 列表
// 与股票池规模。Run 与 RunCollect 都走这里（见 RunCollect 注释：单一口径）。
func (o *Options) collect() ([]*summary, []string, int, error) {
	db := o.DB
	if db == nil {
		var err error
		db, err = store.Open(o.DBPath)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("打开数据库: %w", err)
		}
		defer db.Close()
	}

	// §质控筛选：Screen 非空时用质控池（剔 ST/退市/多年亏损/地量股）替代全量 StockCodes()，
	// 再叠加 MaxStocks 截断——全量回测不再是 maxstocks=300 的字母序傻截。
	// §B4-PIT（owner 裁决 2026-09-26「幸存者偏差开关：开，默认打开」）：时点股票池缺省生效，
	// 池=回测起始日"已上市且未退市"（store.UniverseAt(Start)，含退市样本消除幸存者偏差）。
	// 与质控叠加时两轴正交：退市时点统一交给时点池裁决（质控腿的 ExcludeDelist 置假——它按
	// "今天还退市与否"一刀切，正是幸存者偏差的来源；Start 之后才退市的票必须在池内）。
	// 降级可见：元数据覆盖为 0（dataload §B4-META 未回填）或 Start 为空时建不出时点池，
	// 不静默按旧口径跑——poolNote 抬出"本轮非时点口径（幸存者偏差在体）"读数，随报告首行出门
	// （与 minuteCoverageNote 同姿势：前提与数字同屏）。
	// English: §B4-PIT — point-in-time universe is the default; screen and PIT compose orthogonally
	// (delisting timing owned by PIT, quality by screen); unbuildable PIT degrades LOUDLY via the
	// report's first-line pool-basis note, never silently.
	var codes []string
	var err error
	pitOn := o.PITEnabled()
	pitDegraded := false
	var pitList []string
	var pitSet map[string]bool
	var pitStats *store.UniverseStats
	switch {
	case pitOn && len(o.Codes) > 0:
		// 显式池（strategy-survey 面板清单）：时点裁决归清单作者，本处只把读数抬出来不越权代办。
		o.poolNote = fmt.Sprintf("池口径=显式清单 %d 只（§B4-PIT 不接管——清单若不是时点名单，幸存者偏差风险随清单出门）", len(o.Codes))
		log.Printf("回放 %s", o.poolNote)
		codes = o.Codes
	case pitOn:
		// §5.10 PIT 覆盖率强制：StockMetaPITStats 读取失败/覆盖率不足（list<99% 或行情代码无
		// stocks 记录）直接返回错误；仅保留"元数据全空（WithList==0，尚未回填）"的可见降级读数，
		// 避免旧测试/旧库静默空池或静默幸存者偏差。
		stats, serr := db.StockMetaPITStats(o.Start)
		if serr != nil {
			return nil, nil, 0, fmt.Errorf("§B4-PIT 覆盖率探针: %w", serr)
		}
		switch {
		case o.Start == "":
			pitOn = false
			pitDegraded = true
			o.poolNote = "池口径=非时点（§B4-PIT 降级：回放起始日为空，时点池无从建起）——幸存者偏差在体"
		case stats.WithList == 0:
			pitOn = false
			pitDegraded = true
			o.poolNote = fmt.Sprintf("池口径=非时点（§B4-PIT 降级：stocks.list_date 覆盖 0/%d，未跑 dataload meta-dates 回填）——幸存者偏差在体", stats.Total)
		default:
			if gerr := db.PITUniverseGuard(o.Start); gerr != nil {
				return nil, nil, 0, fmt.Errorf("§B4-PIT 池覆盖率守卫(%s): %w", o.Start, gerr)
			}
			var ustats store.UniverseStats
			pitList, ustats, err = db.UniverseAtWithStats(o.Start)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("时点股票池(%s): %w", o.Start, err)
			}
			pitStats = &ustats
			pitSet = make(map[string]bool, len(pitList))
			for _, ts := range pitList {
				pitSet[ts] = true
			}
			o.poolNote = fmt.Sprintf("池口径=时点（§B4-PIT）：截至 %s 在市 %d 只；元数据 list_date 覆盖 %d/%d、退市样本 %d；"+
				"pit_list_coverage=%.4f pit_delist_coverage=%.4f delisted_in_pool=%d",
				o.Start, len(pitList), stats.WithList, stats.Total, stats.WithDelist,
				ustats.ListCoverage, ustats.DelistCoverage, ustats.DelistedInPool)
		}
		if o.poolNote != "" {
			log.Printf("回放 %s", o.poolNote)
		}
		switch {
		case pitOn && o.Screen != nil:
			sc := *o.Screen
			if sc.End == "" && o.End != "" {
				sc.End = o.End // 质控窗口结束日对齐回测区间，避免用"今天"跨出回测区间
			}
			sc.ExcludeDelist = false // 退市时点由时点池裁决（见上：按今天一刀切正是偏差来源）
			codes, err = db.ScreenedCodes(sc)
			if err == nil {
				before := len(codes)
				kept := make([]string, 0, before)
				for _, ts := range codes {
					if pitSet[ts] {
						kept = append(kept, ts)
					}
				}
				codes = kept
				log.Printf("回放股票池：质控 %d → ∩时点池 %d 只（退市按 %s 时点裁决）", before, len(codes), o.Start)
			}
		case pitOn:
			codes = pitList
		case o.Screen != nil:
			sc := *o.Screen
			if sc.End == "" && o.End != "" {
				sc.End = o.End
			}
			codes, err = db.ScreenedCodes(sc)
		default:
			codes, err = db.StockCodes()
		}
	case len(o.Codes) > 0:
		// 显式池（strategy-survey）：与调用方研究面板用同一份清单。
		// WQ4/§493：显式 PointInTime=false 与显式清单同时出现仍是明确的非 PIT
		// 风险声明（此前该分支先于关闭默认分支命中而没有任何降级标记）。
		pitDegraded = true
		o.poolNote = fmt.Sprintf("池口径=显式清单 %d 只且 PointInTime=false（§B4-PIT 显式降级——清单作者自负时点口径，幸存者偏差在体）", len(o.Codes))
		log.Printf("回放 %s", o.poolNote)
		codes = o.Codes
	case o.Screen != nil:
		sc := *o.Screen
		if sc.End == "" && o.End != "" {
			sc.End = o.End // 质控窗口结束日对齐回测区间，避免用"今天"跨出回测区间
		}
		codes, err = db.ScreenedCodes(sc)
	default:
		pitDegraded = true
		o.poolNote = "池口径=非时点（§B4-PIT 显式关闭 PointInTime=false）——按今天在市名单回测，幸存者偏差在体"
		log.Printf("回放 %s", o.poolNote)
		codes, err = db.StockCodes()
	}
	if err != nil {
		return nil, nil, 0, err
	}
	o.pitDegraded = pitDegraded
	if o.MaxStocks > 0 && len(codes) > o.MaxStocks {
		codes = codes[:o.MaxStocks]
	}
	log.Printf("回放股票池 %d 只（质控筛选=%v）", len(codes), o.Screen != nil)

	// 阶段3.4：factor/pattern → 从战法库加载全部启用规则（每条规则一个 adapter，分组统计）。
	// "all"（子系统统一改造新增）：因子+形态启用规则一起回放——夜间 library_replay 步骤用，
	// 让自动研究每晚对现行战法做一次实盘口径的胜率/盈亏比回归验证。
	// English: "all" replays every enabled factor AND pattern rule in one pass — used by the nightly
	// library_replay step so auto-research regression-tests live strategies nightly.
	ads, useIndustry, berr := o.buildAdapters(db)
	if berr != nil {
		return nil, nil, 0, berr
	}
	// §LIB-GATE：库读数随日志出门（Run 另外把它打进 stdout 报告首行，survey 打进产物 JSON 的
	// library 字段——三条出口共用同一个 String()，不各处重写一句话）。
	log.Printf("§LIB-GATE %s", o.Library.String())
	// 兜底档战法（动量）在场时装配跨战法互斥清单——没有兜底档时保持 nil，
	// 其余战法的回放路径一次判断都不会多走。
	if hasFallbackTier(ads) {
		o.setFallbackPeers(ads)
		// 只单独跑动量（-strategy momentum）时清单为空：兜底互斥这道门在实盘是"同标的当日
		// 四形态均未出信号"，没有兄弟适配器可回查就等于没有这道门，量出的会是一批实盘轮不到
		// 下单的单子。数字仍然出门（比不跑有用），但必须在日志里显式声明口径与 all 不可比。
		if len(o.fallbackPeers) == 0 {
			log.Printf("⚠️ 兜底档战法单独回放：本批没有非兜底档兄弟可回查，兜底互斥门未生效（-strategy all 才有）——动量入场数会偏高，与 all/排摸口径不可比")
		}
	}

	// 行业板块数据（仅 dragon 需要）：股票→行业映射，以及每个行业按日期的涨幅
	indMap := map[string]string{}
	industryChg := map[string]map[string]float64{} // code -> date -> ChangePct
	if useIndustry {
		if m, err := db.Industries(); err == nil {
			indMap = m
		}
		// 逐票按其行业取区间板块涨幅，转 代码→日期→涨幅 结构供 dragon 使用。
		for _, tsCode := range codes {
			ind, ok := indMap[tsCode]
			if !ok {
				continue
			}
			sectorDays, err := db.SectorHistory(ind, o.Start, o.End)
			if err != nil {
				continue
			}
			byDate := make(map[string]float64, len(sectorDays))
			for _, sd := range sectorDays {
				byDate[sd.TradeDate] = sd.ChangePct
			}
			code := strings.Split(tsCode, ".")[0]
			industryChg[code] = byDate
		}
	}

	// §MINUTE-K 动量 MACD 口径升级的装配点（一次）：研究库有分钟落库就把真 5 分钟来源接上，
	// 没有（旧库没这张表 / 表是空的）就保持 nil —— 判档整体退回"已声明的日线近似"，
	// 数字与升级前逐字节一致。这里刻意不把"表存在但零行"当成错误：那正是回填还没跑的态。
	if st, err := db.MinuteTableStats(minuteMACDScale); err == nil && st.Rows > 0 {
		o.minuteSrc = newStoreMinuteMACD(db, minuteMACDScale, codes)
		log.Printf("§MINUTE-K 动量 MACD 用真 5 分钟口径：minute_klines %d 行 / %d 只（%s ~ %s，平均 %.1f 根每票每日）",
			st.Rows, st.Codes, st.FirstTs, st.LastTs, st.AvgBars)
	}

	// §B2 财务输入装配点（一次）：因子规则回放逐股喂"判定日可见"的财报（owner 裁决 2026-09-26
	// 「因子回放要不要喂财务数据：要」）。库里一行业绩没有也照样装配——那是"回填还没跑的态"
	// （与 §MINUTE-K 同一姿势），裸奔规模由收尾的 §B2-FINA 读数行点名，不判红也不静默。
	// English: §B2 — attach the per-day point-in-time financial source once per collect; an empty
	// fina_indicator is a legitimate not-yet-loaded state surfaced via the readout line, never silent.
	o.finaSrc = newFinaProvider(db)
	// §REPLAY-INPUTS 档 1：整段序列一次装配（含市场级面板）。
	// 与 finaSrc 同一装配点——两处分开写迟早漏一处（§MINUTE-K/§B2 的装配点教训）。
	o.seriesSrc = newSeriesSource(db, o.Start, o.End, o.DBPath)
	o.marketNote = o.seriesSrc.marketNote()

	// §P2 参数扫参模式：触发一次性预计算 + 逐组合廉价模拟统一出场（见 sweep.go）。
	// English: sweep mode — pre-compute triggers once, then cheaply simulate each param combo.
	if o.Sweep != nil {
		return nil, nil, len(codes), o.runSweep(db, codes, ads, industryChg)
	}

	// 逐 adapter 回放（多规则时按规则分组统计；单战法仅一条）。
	// 进度输出：每 10% 打一行"回测进度 x% [适配器ID]"（§8.6-A 同协议，ID 放数字之后
	// 不破 worker 正则）；并发时多路交错也能看出是哪条规则在推进。
	// English: emit "回测进度 x% [adapterID]" every 10% of the stock loop.
	summaries := make([]*summary, len(ads))
	ids := make([]string, len(ads)) // 与 summaries 平行：strategy-survey 定位每条结果归属
	amountFixed := 0                // Risk-1 千元口径归一的股票计数（收尾日志）
	workers := replayWorkers(o.Concurrency, len(ads))
	if workers > 1 && o.seriesSrc == nil {
		// 面板装配失败（db 异常）等极端态：宁可退回串行也不带 nil 面板并发。
		workers = 1
	}
	if workers <= 1 {
		for i, ad := range ads {
			sm, adID, fixed := o.runOneAdapter(db, ad, codes, industryChg)
			amountFixed += fixed
			summaries[i] = sm
			ids[i] = adID
		}
	} else {
		// §BATCH-BT-PARALLEL：适配器级有界并发（上限 3）。每 worker 独立装配
		// 分钟/财务/序列三源（panels 共用父级只读副本），收尾读数聚合回父级——
		// 聚合口径 = 串行逐字节一致；worker 单槽语义不变。
		wo := make([]*Options, workers)
		werr := make([]error, workers)
		var buildWg sync.WaitGroup
		for i := 0; i < workers; i++ {
			buildWg.Add(1)
			go func(i int) {
				defer buildWg.Done()
				w := *o
				// §BATCH-BT-PARALLEL 修正（2026-11-29）：兜底互斥会让动量 worker 回查
				// **兄弟适配器**——兄弟若属于别的 worker，同一个 finaProvider/序列源会被
				// 两个 goroutine 同时读写（实测 fatal error: concurrent map read and map
				// write @ finaProvider.mark）。因此每个 worker 必须独立重建**整套适配器**
				//（含自己的兄弟清单），彻底消除跨 worker 指针；panels 仍共享父级只读副本。
				adsW, _, berr := o.buildAdapters(db)
				if berr != nil {
					werr[i] = berr
					return
				}
				if hasFallbackTier(adsW) {
					w.setFallbackPeers(adsW)
				}
				byID := make(map[string]adapter, len(adsW))
				for _, a := range adsW {
					byID[adapterID(a)] = a
				}
				w.minuteSrc = cloneStoreMinuteMACD(o.minuteSrc)
				w.finaSrc = newFinaProvider(db)
				w.seriesSrc = newSeriesSourceWithPanels(db, o.Start, o.End, o.DBPath, o.seriesSrc.panels)
				w.workerAds = byID
				wo[i] = &w
			}(i)
		}
		buildWg.Wait()
		for _, e := range werr {
			if e != nil {
				return nil, nil, len(codes), e
			}
		}
		// §BATCH-BT-PARALLEL 修正二（2026-11-29）：**每 worker 恰好一个 goroutine**，
		// 按全局下标取模分片、片内串行。此前"每条适配器一个 goroutine + 总数信号量"
		// 会让三条并发全落进同一个 worker（i=0,3,6 都是 worker0），同一个
		// finaProvider/序列源被多 goroutine 同时读写——map race 的真正来源。
		tasks := make([][]int, workers) // worker → 全局下标
		for i := range ads {
			k := i % workers
			tasks[k] = append(tasks[k], i)
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for k := 0; k < workers; k++ {
			wg.Add(1)
			go func(k int, w *Options) {
				defer wg.Done()
				for _, i := range tasks[k] {
					adW := w.workerAds[adapterID(ads[i])]
					if adW == nil {
						mu.Lock()
						werr2 := fmt.Errorf("并发回放：worker 缺少适配器 %s", adapterID(ads[i]))
						werr[k] = werr2
						mu.Unlock()
						return
					}
					sm, adID, fixed := w.runOneAdapter(db, adW, codes, industryChg)
					mu.Lock()
					amountFixed += fixed
					summaries[i] = sm
					ids[i] = adID
					mu.Unlock()
				}
			}(k, wo[k])
		}
		wg.Wait()
		for _, e := range werr {
			if e != nil {
				return nil, nil, len(codes), e
			}
		}
		for _, w := range wo {
			o.minuteSrc.mergeFrom(w.minuteSrc)
			o.finaSrc.mergeFrom(w.finaSrc)
			o.seriesSrc.mergeFrom(w.seriesSrc)
		}
	}
	if amountFixed > 0 {
		log.Printf("Risk-1 单位自校：%d 只股票 amount 按千元口径归一（×1000）", amountFixed)
	}
	// §MINUTE-K 收尾读数：队列 worker 抓的就是这里的日志行，报告之外也要看得见"这一轮
	// 动量到底用了多少真分钟"（只回显、不参与判红）。
	log.Printf("%s", o.minuteCoverageNote())
	// §B2-FINA 收尾读数：这一轮因子判定到底有多少票吃到了"判定日可见"的财报（只回显、不判红）。
	log.Printf("%s", o.finaSrc.String())
	// §REPLAY-INPUTS 档 1 读数：装配票数 / assemble_fallback / 面板缺失清单。
	log.Printf("%s", o.seriesSrc.String())
	// §5.10 PIT 池统计写入报告读数（每条 summary 携带同一份 UniverseStats）。
	if pitStats != nil {
		for _, sm := range summaries {
			if sm != nil {
				sm.PITUniverse = pitStats
			}
		}
	}
	// WQ4 / §493：PIT 降级读数随 EVIDENCE_JSON 出门，auto-adjudicate 据此拒绝自动晋级。
	if pitDegraded {
		for _, sm := range summaries {
			if sm != nil {
				sm.PITDegraded = true
			}
		}
	}
	return summaries, ids, len(codes), nil
}

// toDataKLine 把 store.Bar 序列转成 data.KLine（Date 解析为 time.Time）。
func toDataKLine(bars []store.Bar) []data.KLine {
	out := make([]data.KLine, 0, len(bars))
	for _, b := range bars {
		t, _ := time.Parse("20060102", b.Date)
		out = append(out, data.KLine{
			Date: t, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close,
			Volume: b.Vol, Amount: b.Amount,
		})
	}
	return out
}

// backtestStock 对单只股票回放指定战法：逐日判定触发，缺省在**次日开盘**入场并逐日模拟平仓；
// 声明 SameDayEntry 的战法（实盘当日撮合的动量）在**触发当日收盘**入场（入场时点见下面的 entryIdx）。
// o.slip 非空 = 回测增强模式：入场一字板判定升级为 封死跳过/打开加滑点，
// 滑点按流动性/名义额逐笔定档，出场 walk 集成跌停封死不可卖与部分成交（模块 A/B）。
// English: per-stock replay. When slip context is set, entry gating upgrades to sealed/openable
// distinction, slippage is resolved per trade, and the exit walk honors limit-down sealing + partial fills.
func (o *Options) backtestStock(code string, klines []data.KLine, ad adapter, industryChgByDate map[string]float64) []trade {
	var trades []trade
	// §RFIX-1 有状态适配器的取数装配（见 dayScoped）：MACD 序列必须**逐股**重算。旧实现
	// `macdSeries == nil` 守卫使序列只按池内第一只股票计算一次——后续股票全部跨股污染 D4 资金
	// 确认（结果失真），且更长序列股票的 curIdx 直接越界 panic（生产 09-18/19 实录）。
	// 装配从"这里手写一个 n_shape 分支"收敛到 applyStockScope/applyDayScope 两个装配点，
	// 兜底互斥回查兄弟时共用同一套（否则兄弟拿不到自己那只股票的序列）。
	applyStockScope(ad, klines)
	// 兜底档战法（动量）要回查兄弟：兄弟的逐股预计算同样要装配一次，否则跨股污染兄弟的判据。
	needPeers := isFallbackTier(ad) && len(o.fallbackPeers) > 0
	if needPeers {
		for _, p := range o.fallbackPeers {
			applyStockScope(p, klines)
		}
	}
	// 从第 30 根起才有足够前视窗（MA/主升段）
	for i := 29; i < len(klines)-1; i++ {
		applyDayScope(ad, i)
		// 当日触发判定：用截止当日的 K 线 + 当日相对前收的涨幅
		prevClose := 0.0
		if i > 0 {
			prevClose = klines[i-1].Close
		}
		// 行业板块涨幅近似（dragon 需要；无数据时为 0，F2/F3 降级）
		industryChg := 0.0
		if industryChgByDate != nil {
			industryChg = industryChgByDate[klines[i].Date.Format("20060102")]
		}
		meta, ok := ad.Trigger(klines[:i+1], prevClose, industryChg)
		if !ok {
			continue
		}
		// 兜底互斥门控（实盘 agent.go 的 `len(sigs) == 0 &&`）：同标的当日只要有任何一个兄弟战法
		// 出了信号，实盘就轮不到动量下单——**在动量自己达档的那一刻**才回查（短路顺序与实盘一致，
		// 也让回查开销只落在候选笔数上而不是每个交易日）。
		if needPeers && o.fallbackBlockedByPeer(klines, i, prevClose, industryChg) {
			continue
		}
		// 入场时点：缺省=次日开盘；声明 SameDayEntry 的战法（实盘当日撮合）=触发当日收盘。
		entryIdx, entry := i+1, klines[i+1].Open
		if sd, ok2 := ad.(sameDayEntryAdapter); ok2 && sd.SameDayEntry() {
			entryIdx, entry = i, klines[i].Close
		}
		if entry <= 0 {
			continue
		}
		// 入场滑点/成交比例定档：旧路径 = 固定 5bp + 开盘一字板不可成交（§GAP4.2）；
		// 增强路径 = 动态滑点 + 涨停打开可成交加罚分（一字封死仍不可成交）+ 部分成交比例。
		buySlip, sellSlip, fill := costSlippageBps, costSlippageBps, 1.0
		if o.slip != nil {
			var can bool
			buySlip, sellSlip, fill, can = o.slip.entrySlipAt(code, klines, i, entryIdx)
			if !can {
				continue
			}
		} else if entryIdx == i+1 && costOpenAtLimitUp(code, klines[i].Close, entry) {
			// §GAP4.2 开盘即封板不可成交：一字板/秒板买单现实中排队无望，跳过该笔
			// （打板类战法此前默认必成交，产生系统性乐观偏差）。
			// 当日收盘入场的战法走下面那条同义判定（收盘贴涨停＝买不到）。
			continue
		} else if entryIdx == i && i > 0 && costOpenAtLimitUp(code, prevClose, entry) {
			continue
		}
		// 逐日平仓模拟：从入场次日（entryIdx+1）起跑 CheckExit
		t := o.simulateExit(code, klines, entryIdx, entry, meta, ad, buySlip, sellSlip, fill)
		if t != nil {
			trades = append(trades, *t)
			// 入场后跳到该笔交易结束（平仓日）之后，避免同一标的在同一时段重复入场
			i = entryIdx + t.HoldDays
		}
	}
	return trades
}

// isFallbackTier 该适配器是否声明"实盘兜底档"。
func isFallbackTier(ad adapter) bool {
	fb, ok := ad.(fallbackTierAdapter)
	return ok && fb.FallbackTier()
}

// fallbackBlockedByPeer 兜底互斥回查：同标的当日（索引 i）是否已被任一兄弟战法出信号占掉。
// 用兄弟的**裸 Trigger**（不带入场可成交性判定），因为实盘的 `len(sigs) == 0` 数的是信号、
// 不是成交——兄弟那天出了信号但回放里买不进（一字板），实盘同样不会轮到动量。
// English: the live fallback branch counts sibling *signals* (not fills), so peers are probed with
// their raw trigger at the same day index.
func (o *Options) fallbackBlockedByPeer(klines []data.KLine, i int, prevClose, industryChg float64) bool {
	for _, p := range o.fallbackPeers {
		applyDayScope(p, i)
		if _, fired := p.Trigger(klines[:i+1], prevClose, industryChg); fired {
			return true
		}
	}
	return false
}

// simulateExit 从入场日 index 起逐日跑 CheckExit，返回平仓结果；到序列末尾仍未平仓则按末日收盘强制结算。
// buySlip/sellSlip/fill 为该笔入场日定档的动态滑点（bp）与成交比例（旧路径恒 5/5/1）。
// 跌停封死门控（模块 B，o.slip 开启时）：封死日不可卖出、跳过出场判定；打开日以当日
// 收盘卖出并追加 LimitDownSealedExtraBps 滑点。部分成交口径：pnl × fillRate
// （未成交部分留现金属零收益，B.5-5 近似）。
// English: daily exit walk with per-trade dynamic slippage; honors limit-down sealing
// (no sell while sealed, extra slippage on the opening day) and partial fills.
func (o *Options) simulateExit(code string, klines []data.KLine, entryIdx int, entry float64, meta map[string]float64,
	ad adapter, buySlip, sellSlip, fill float64) *trade {
	sealedExtra := o.slip.sellSealedExtra() // 0 = 跌停封死门控未启用
	wasSealed := false                      // 上一日是否封死（打开日加罚卖出滑点）
	for j := entryIdx + 1; j < len(klines); j++ {
		cur := klines[j].Close
		if cur <= 0 {
			continue
		}
		// 跌停封死判定：封死日不可卖出（强制持有），记录状态待打开日加罚
		if sealedExtra > 0 && costLimitDownSealedDay(code, klines[j-1].Close, klines[j].Low, cur) {
			wasSealed = true
			continue
		}
		slipSell := sellSlip
		if wasSealed {
			slipSell += sealedExtra
			wasSealed = false
		}
		// 用回测当天日期作为 Now（避免 time.Since 用真实时间导致历史入场立即判"调整超期"）
		now := klines[j].Date
		ctx := &strategy.ExitContext{
			Code:      code,
			CostPrice: entry,
			CurPrice:  cur,
			EntryAt:   klines[entryIdx].Date.Format("2006-01-02"),
			EntryMeta: meta,
			DailyK:    toStrategyKLine(klines[:j+1]),
			Now:       now,
		}
		res, exit := ad.Exit(ctx, ctx.DailyK)
		if exit && res != nil {
			return &trade{
				Strategy: ad.Name(), Code: code, Date: klines[entryIdx].Date.Format("20060102"),
				HoldDays: j - entryIdx, Entry: entry, Exit: cur,
				// §GAP4.1 净额口径：双边滑点+双边佣金+卖出印花税一次性计入收益率；
				// 增强路径下滑点逐笔定档、盈亏按成交比例折算（近似，B.5-5）。
				PnlPct: costRoundTripPnlEx(entry, cur, buySlip, slipSell) * fill, Reason: res.Reason,
			}
		}
	}
	// 未平仓：按末日收盘强制结算（即使末日仍封死——文档口径：持有到末日按末日收盘结算）
	last := klines[len(klines)-1].Close
	if last <= 0 {
		return nil
	}
	return &trade{
		Strategy: ad.Name(), Code: code, Date: klines[entryIdx].Date.Format("20060102"),
		HoldDays: len(klines) - 1 - entryIdx, Entry: entry, Exit: last,
		PnlPct: costRoundTripPnlEx(entry, last, buySlip, sellSlip+sealedExtra*boolF(wasSealed)) * fill,
		Reason: "区间结束强制结算",
	}
}

// boolF 布尔转 0/1 系数（封死状态参与加罚计算的可读写法）。
func boolF(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ── 汇总与输出 ──

// summary 按战法分组的回测统计结果。
type summary struct {
	Name         string  // 战法名称
	Count        int     // 触发/交易次数
	Win          int     // 盈利次数
	Loss         int     // 亏损次数
	WinRate      float64 // 胜率（%）
	AvgWinPct    float64 // 平均盈利百分比
	AvgLossPct   float64 // 平均亏损百分比
	ProfitFactor float64 // 盈亏比
	Expectancy   float64 // 每笔交易期望收益率%（正=正期望策略）
	AvgHold      float64 // 平均持仓天数
	// Approx 近似回放口径说明（空=纯日K完整回放）；由 collect() 按 adapterID 查 ReplayApproxNote 填，
	// printReport 会把它打在战法名下——近似数字必须带着"我是近似"的标签出门。
	Approx string
	// §5.10 PIT 池统计（无 Pit 路径时为 nil；报告/JSON 读数带 pit_list_coverage/delist_coverage/delisted_in_pool）。
	PITUniverse *store.UniverseStats `json:"pit_universe,omitempty"`
	// WQ4 / §493：时点池无法建立时 true，证据包严禁自动晋级。
	PITDegraded bool `json:"pit_degraded,omitempty"`

	// §GAP4.5 风险调整指标（此前全系统零实现）
	Sharpe          float64 `json:"sharpe"`            // 年化夏普（逐笔净额收益）
	MaxDrawdownPct  float64 `json:"max_drawdown_pct"`  // 复利净值最大回撤%（正数）
	AnnualReturnPct float64 `json:"annual_return_pct"` // 复利年化收益%
	Calmar          float64 `json:"calmar"`            // 卡玛 = |年化/MDD|
	// §NONFACTOR-CORE-METRIC（§445）非 factor 证据读数（样本外 t / DSR / 2× 成本 / WFE）。
	TOOS             float64 `json:"t_oos"`
	DSROOS           float64 `json:"dsr_oos"`
	PValue           float64 `json:"p_value"`
	Expectancy2xCost float64 `json:"expectancy_2x_cost"`
	WFE              float64 `json:"wfe"`
	HoldoutUsed      bool    `json:"holdout_used"`
	Skew             float64 `json:"skew"`
	Kurt             float64 `json:"kurt"`
	OOSStart         string  `json:"oos_start"`
	OOSEnd           string  `json:"oos_end"`
}

// summarize 汇总所有交易的胜率/盈亏指标。
func summarize(trades []trade, rf float64) *summary {
	s := &summary{}
	if len(trades) == 0 {
		return s
	}
	s.Name = trades[0].Strategy
	s.Count = len(trades)
	var winSum, lossSum float64
	var holdSum int
	for _, t := range trades {
		holdSum += t.HoldDays
		if t.PnlPct > 0 {
			s.Win++
			winSum += t.PnlPct
		} else {
			s.Loss++
			lossSum += t.PnlPct
		}
	}
	if s.Win+s.Loss > 0 {
		s.WinRate = float64(s.Win) / float64(s.Win+s.Loss) * 100
	}
	if s.Win > 0 {
		s.AvgWinPct = winSum / float64(s.Win)
	}
	if s.Loss > 0 {
		s.AvgLossPct = lossSum / float64(s.Loss)
	}
	if lossSum != 0 {
		s.ProfitFactor = winSum / -lossSum
	}
	// §期望收益：每笔交易的数学期望 E = P(赢)×均盈 + P(亏)×均亏（正=正期望策略）
	wr := s.WinRate / 100
	s.Expectancy = wr*s.AvgWinPct + (1-wr)*s.AvgLossPct
	s.AvgHold = float64(holdSum) / float64(s.Count)

	// §GAP4.5 风险调整指标：按入场日排序后计算（多股票交错入账，净值曲线需时间序）
	ord := make([]int, len(trades))
	for i := range ord {
		ord[i] = i
	}
	sort.Slice(ord, func(a, b int) bool { return trades[ord[a]].Date < trades[ord[b]].Date })
	pnls := make([]float64, len(trades))
	dates := make([]string, len(trades))
	for k, idx := range ord {
		pnls[k] = trades[idx].PnlPct
		dates[k] = trades[idx].Date
	}
	s.Sharpe, s.MaxDrawdownPct, s.AnnualReturnPct, s.Calmar = perfMetricsRF(pnls, dates, rf)
	// §NONFACTOR-CORE-METRIC（§445）：样本外核心指标与成本/稳健性读数统一在汇总处计算
	// （与 sweep 口径共用 evidence.go 的纯函数，避免两套公式漂移）。
	s.TOOS = oneSampleT(pnls)
	s.PValue = oneSampleTP(pnls)
	s.Skew, s.Kurt = skewKurtOf(pnls)
	s.DSROOS = deflatedSharpeProb(s.Sharpe, 1, len(pnls), s.Skew, s.Kurt)
	s.Expectancy2xCost = s.Expectancy - cost2xDeltaPct()
	s.WFE = walkForwardWFE(pnls, dates)
	s.HoldoutUsed = false
	if len(dates) > 0 {
		cut := int(float64(len(dates)) * 0.7)
		if cut < 0 {
			cut = 0
		}
		if cut >= len(dates) {
			cut = len(dates) - 1
		}
		s.OOSStart = normalizeDateStr(dates[cut])
		s.OOSEnd = normalizeDateStr(dates[len(dates)-1])
	}
	return s
}

// printReport 打印回测汇总报告。
func printReport(s *summary, name string, stockCount int) {
	fmt.Println("==============================================")
	fmt.Printf("战法历史回测: %s（%d 只股票）\n", name, stockCount)
	// 近似口径先于数字出场：读报告的人（含 worker 的 result_text 消费端）第一眼就知道
	// 下面的胜率是"日K 近似回放"量出来的，而不是精确回放。
	if s.Approx != "" {
		fmt.Printf("近似口径: %s\n", s.Approx)
	}
	if s.PITUniverse != nil {
		fmt.Printf("PIT池统计: pit_list_coverage=%.4f pit_delist_coverage=%.4f delisted_in_pool=%d\n",
			s.PITUniverse.ListCoverage, s.PITUniverse.DelistCoverage, s.PITUniverse.DelistedInPool)
	}
	fmt.Println("----------------------------------------------")
	if s.Count == 0 {
		fmt.Println("无触发信号。")
		return
	}
	fmt.Printf("触发信号数: %d\n", s.Count)
	fmt.Printf("胜率: %.2f%% (%d 胜 / %d 负)\n", s.WinRate, s.Win, s.Loss)
	fmt.Printf("平均盈利: +%.2f%%\n", s.AvgWinPct)
	fmt.Printf("平均亏损: %.2f%%\n", s.AvgLossPct)
	fmt.Printf("盈亏比: %.2f\n", s.ProfitFactor)
	fmt.Printf("期望收益: %+.2f%%\n", s.Expectancy)
	fmt.Printf("平均持仓天数: %.1f\n", s.AvgHold)
	// §GAP4.5 风险调整指标
	fmt.Printf("夏普: %.2f | 最大回撤: %.2f%% | 年化: %+.2f%% | 卡玛: %.2f\n",
		s.Sharpe, s.MaxDrawdownPct, s.AnnualReturnPct, s.Calmar)
	fmt.Println("==============================================")
}

// printReports 打印多规则分组报告（阶段3.4 战法库回测：每条启用规则一组；单战法仅一组）。
// English: prints grouped reports — one per library rule (a single group for single-strategy runs).
func printReports(summaries []*summary, stockCount int) {
	for _, s := range summaries {
		printReport(s, s.Name, stockCount)
	}
}
