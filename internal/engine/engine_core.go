// Package engine 顶层编排引擎：持有全部子代理（NewsAgent/StrategyAgent/SectorAgent/CombatAgent），
// 每 5 分钟驱动一次完整流水线：新闻拉取 → Stage0/Stage1/Stage2 → 固化 → 板块验证 → 战法扫描 → 信号聚合 → SSE 广播。
// 各子模块只输出结果，不直接相互调用；引擎是唯一的编排者，控制流程顺序、阈值过滤和状态同步。
// English: top-level orchestrating engine that holds all sub-agents (NewsAgent/StrategyAgent/SectorAgent/CombatAgent).
// Drives a full pipeline every 5 minutes: news pull → Stage0/1/2 → fixation → sector verification
// → strategy scanning → signal aggregation → SSE broadcast.
// Sub-modules only output results; they do not call each other directly.
// The engine is the sole orchestrator, controlling flow order, threshold filtering, and state sync.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy_engine"
	"quant-trading-v2/internal/trading"
)

// paperSignals 分发时机，故独立于撮合分发单设注入口。
// English: injects the P3 per-account paper sell-judge callback — the adjudicator must advance
// every 5s (its windows are wall-clock based), independent of whether a round has fillable signals.
// §M9：回调签名带本轮 sell_unified_mode 快照（registry 闭包透传给 runPaperUnifiedJudge），
// 禁止回调内部再独立读配置——轮中翻转会造成同一轮半新半旧。
func (e *Engine) SetPaperSellJudge(judge func(feed sellJudgeFeed, sellMode string)) {
	e.mu.Lock()
	e.paperSellJudgeFn = judge
	e.mu.Unlock()
}

// SetPaperHeldCodesFn 注入"全账号模拟盘持仓代码"聚合函数（多账号模式由注册表注入，
// 用于 5s 监控池 base 重建时把纸面持仓永久钉入行情监控；nil=回退全局 e.paper 账本）。
// English: injects the all-accounts paper-held-codes aggregator (wired by the registry in
// multi-account mode; nil falls back to the global e.paper book).
func (e *Engine) SetPaperHeldCodesFn(fn func() []string) {
	e.mu.Lock()
	e.paperHeldCodes = fn
	e.mu.Unlock()
}

// SetFriendLegAggregator §FRIEND-LEG（2026-11-02）注入"全账号远端执行腿最坏档"聚合闭包。
// 只由注册表在构建引擎时注入（多账号形态）；nil＝旧单引擎部署，喂量规时回退本引擎自己的
// 控制器读数。装配点唯一，避免"每个引擎各写各的进程级量规"互相覆盖。
// English: §FRIEND-LEG injects the cross-account worst-remote-leg aggregator (registry only);
// nil keeps the legacy single-engine behavior of reading this engine's own controller.
func (e *Engine) SetFriendLegAggregator(fn func() int64) {
	e.mu.Lock()
	e.friendLegAgg = fn
	e.mu.Unlock()
}

// WorstFriendLegState §FRIEND-LEG 取本进程可见的最坏远端腿档位（已注入聚合闭包时＝全账号取
// max；否则只看本引擎控制器）。**纯读**：不发 HTTP、不动熔断/降级/下单判定（owner 边界）。
// 返回值恒 ≥0；0 表示"这台机器上没有任何远端腿"，所以运营单机部署永不报红。
// English: the process-visible worst remote-leg code (all accounts via the injected aggregator,
// else this engine only); read-only, 0 means "no remote leg here".
func (e *Engine) WorstFriendLegState() int64 {
	e.mu.RLock()
	agg := e.friendLegAgg
	e.mu.RUnlock()
	if agg != nil {
		// 聚合闭包由注册表提供，内部会各引擎各取一次控制器读数；此处**不得**持 e.mu 调用它
		// （它会再去拿别的引擎与注册表自己的锁；持锁跨包回调是重入死锁的经典形状）。
		return agg()
	}
	if c := e.QMTController(); c != nil {
		return int64(c.FriendLegState())
	}
	return 0
}

// SetQMT 注入 QMT 实盘执行控制器与实盘账本 store（AUTO_TRADING_PLAN M1）。
// qmtCtrl 可空（未启用）；realStore 为实盘账本库（live.db：real_positions/orders/fills 存取）。
// English: injects the QMT live-trading controller and the real-book store (AUTO_TRADING_PLAN M1).
// qmtCtrl may be nil (disabled); realStore is the live-book DB handle (real_positions/orders/fills access).
func (e *Engine) SetQMT(qmtCtrl *trading.Controller, realStore *store.DB) {
	e.mu.Lock()
	e.qmtCtrl = qmtCtrl
	e.realStore = realStore
	e.mu.Unlock()
	// §SECTOR-FACTOR 启动自证读数（realStore 就绪后打一次，New() 里此时还拿不到 live.db）：
	// day/sectors/fresh 三值让"表在但没读进来""读的是上一交易日"两类静默失效一眼可见。
	// English: startup self-check for the sector factor; realStore is only available here, not in New().
	e.logSectorFactorStartup()
}

// logSectorFactorStartup §SECTOR-FACTOR 启动一行：观测日 / 板块数 / 是否新鲜。
// 只读、不改变任何状态；sectors=0 与 day≈空 分别对应"表里没行"与"没装配 live.db"。
// English: one read-only startup line: observation day / sector count / freshness.
func (e *Engine) logSectorFactorStartup() {
	day, by := e.sectorStateSnapshot()
	base := data.TradingDayDate(time.Now())
	log.Printf("[sector-factor] day=%s sectors=%d fresh=%v (base=%s realStore=%v)",
		day, len(by), quadrantObsFresh(day, base), base, e.realStore != nil)
}

// SetD1Store 注入 D1 评分历史库（trading.db：d1_scores 落库，与研究数据同库；可空）。
// 与实盘账本库（realStore）分离——live.db 隔离后 d1_scores 仍留研究库，避免跨库双写。
// English: injects the D1-score history store (trading.db; may be nil). Kept separate from the live
// book store — after the live.db split, d1_scores stay in the research DB to avoid cross-DB dual writes.
func (e *Engine) SetD1Store(d1Store *store.DB) {
	e.mu.Lock()
	e.d1Store = d1Store
	e.mu.Unlock()
}

// SetFlowProxy 注入盒子资金流中继客户端（§FLOW-MONEY 资金路选 A；nil＝不装配，走直连腿）。
//
// 为什么装配期一次注入、运行期只读：这条腿的唯一用途是"取数"，没有任何账号级差异
// （secid 与板块列表全市场同一份），所以不需要逐账号构建，也不需要热更——地址与钥匙
// 只在启动时读一次，与 feed 的装配姿势一致（两处必须同源，见 feedEndpoint）。
// English: injects the box-side flow relay client; nil keeps the legacy direct EastMoney leg.
func (e *Engine) SetFlowProxy(p *data.FlowProxy) {
	e.mu.Lock()
	e.flowProxy = p
	e.mu.Unlock()
}

// SetFlowNodes 注入多节点资金流取数链（§292 A8-7；nil＝不装配，行为与今天逐字节一致）。
//
// 与 SetFlowProxy 的关系：节点链是单台中继的**推广**（N 台盒子轮转 + 粘滞降级）。
// 装配侧只会给其中之一，运行期先看节点链、再退回单台代理、最后才是广州直连——
// 三级顺序写死在 fillFlowMoney 里，任何一级缺失都自动落到下一级（不许因为装配不全而弃权）。
// English: injects the multi-node flow fetch chain; nil keeps today's single-proxy/direct behaviour.
func (e *Engine) SetFlowNodes(c *data.FlowNodeChain) {
	e.mu.Lock()
	e.flowNodes = c
	e.mu.Unlock()
}

// QMTEnabled 实盘链路是否启用（qmt.enabled 热加载）。// English: QMTEnabled reports whether the live-trading chain is on (qmt.enabled hot-reloaded).
func (e *Engine) QMTEnabled() bool {
	e.mu.RLock()
	c := e.qmtCtrl
	e.mu.RUnlock()
	return c != nil && c.Enabled()
}

// QMTController 返回 QMT 执行控制器（HTTP 层读取熔断/配置用，可空）。
// English: QMTController returns the QMT controller for the HTTP layer (breaker/config reads; may be nil).
func (e *Engine) QMTController() *trading.Controller {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.qmtCtrl
}

// paperSignals 把本轮翻转信号 + 卖出侧纪律信号（止损/止盈/移动止盈）送入模拟盘撮合。
// 优先按账号分发，回退全局引擎。仅交易时段执行（盘后停自动撮合，省内存）。
// exit 为卖出侧纪律信号（CheckPositionsExits/CheckPositionAlerts 产出），并入撮合，
// 让模拟盘能因止损/止盈/移动止盈线自动离场（此前只发消息不执行——-11.55% 未止损根因）。
// §SELLPOINT-UNIFY P3：sell_unified_mode=on 时探测器卖出信号（做多向）降级为证据、不再直达
// 撮合——纸面账处置唯一出口=统一裁决层（runPaperUnifiedJudge→ApplyUnifiedSell，双账一口径）；
// 做空方向信号（融券空单开/平仓流程）不在本次并轨范围，原样透传。
// 纸面账裁决本身不在本函数执行——观察窗以真实时钟推进，裁决必须每轮无条件跑，
// 不能依附"本轮恰好有信号"的分发时机（见 judgePaperLedgers，主循环每轮调用）。
// English: feeds flipped + sell-side discipline signals into paper filling; with the P3 gate on,
// long-side detector sells become evidence only (the unified adjudicator is the sole exit) while
// short-book signals pass through. The judge itself runs every round via judgePaperLedgers, not here.
// §M9：sellMode 为轮首快照（调用方在轮首读一次配置后逐层透传），本函数内不再现读配置，
// 避免轮中 shadow→on 翻转导致同一轮前半用旧口径、后半用新口径的「保护空窗」。
// warmPaperIndustries §INDUSTRY-DAY-CACHE（2026-11-18）：在 paper 撮合持锁之前，
// 于锁外把当日会问到的行业名预热进共享缓存。集合 = 本轮买入/卖出信号票 + paper 当前持仓票：
// dynamicPaperQtyLocked 只对本票与遍历持仓调 industryOf，覆盖这两类即可让锁内零回源。
// 按北京自然日去重（industryWarmDay），一天只预热一次；跨日首轮重新预热＝盘后刷新语义。
// 预热是纯读副作用（只填缓存、不碰账本），失败票不入缓存留给后续重试，不改变任何交易判定。
// English: once-per-day, outside the ledger lock, pre-warm industry names for this round's signal
// codes and current paper holdings. Pure side effect on the data cache; no trading decision reads it.
func (e *Engine) warmPaperIndustries(emit, exit []combat_agent.Signal, pe *paper.Engine) {
	today := cntime.Now().Format("2006-01-02")
	// 按日去重：在锁内判定并置位，确保当天只有一轮真正执行预热（避免在锁外重复打网络）。
	e.mu.Lock()
	if e.industryWarmDay == today {
		e.mu.Unlock()
		return
	}
	e.industryWarmDay = today
	e.mu.Unlock()

	if e.marketAPI == nil {
		return // 无行情源：缓存不可用，GetStockIndustry 回退为空串，行业闸照旧 fail-open
	}
	// 汇总本轮信号与纸面持仓代码并去重，随后一次性预热行业名缓存。
	seen := make(map[string]bool)
	codes := make([]string, 0, len(emit)+len(exit)+16)
	add := func(code string) {
		code = pureTsCode(code)
		if code != "" && !seen[code] {
			seen[code] = true
			codes = append(codes, code)
		}
	}
	for _, s := range emit {
		add(s.Code)
	}
	for _, s := range exit {
		add(s.Code)
	}
	if pe != nil {
		for _, p := range pe.Positions() {
			add(p.Code)
		}
	}
	e.marketAPI.WarmIndustryCache(codes)
}

// syncSignalPool 把本轮展示的做多/做空/提醒信号代码并入 5s 实时监控池（与板块热点池取并集，上限 60）。
// 否则信号股不在"自选+持仓"监控池时，/api/signals、/api/snapshot/hot 等展示接口读不到实时行情，
// 涨跌幅显示 0.00%、现价停留在信号触发时的陈旧值。
// （English: merges the current round's long/short/alert signal codes into the 5s live monitor
// pool (union with the sector hot pool, capped at 60). Without this, signal stocks outside the
// watchlist+positions pool show 0.00% change and a stale trigger price on the display endpoints
// such as /api/signals and /api/snapshot/hot.）
func (e *Engine) syncSignalPool(bull, bear, alert []combat_agent.Signal) {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return
	}
	// 与现有热点池取并集，避免覆盖掉板块入池个股
	cur := f.HotStocks()
	set := make(map[string]bool, len(cur)+len(bull)+len(bear)+len(alert))
	// 现有池 + 做多/做空/提醒三类信号代码全部并入同一集合。
	for _, c := range cur {
		set[c] = true
	}
	for _, s := range bull {
		if s.Code != "" {
			set[s.Code] = true
		}
	}
	for _, s := range bear {
		if s.Code != "" {
			set[s.Code] = true
		}
	}
	for _, s := range alert {
		if s.Code != "" {
			set[s.Code] = true
		}
	}
	// 当日固化信号也持续展示（看板 FinalSignals 包含它们），一并入池保证现价/涨跌幅真实
	if e.signalStore != nil {
		for _, s := range e.signalStore.List() {
			if s.Code != "" {
				set[s.Code] = true
			}
		}
	}
	if len(set) == 0 {
		return
	}
	// 汇总去重后一次写入监控池（上限由 fetcher 内部控制）。
	stocks := make([]string, 0, len(set))
	for c := range set {
		stocks = append(stocks, c)
	}
	f.UpdateHotStocks(stocks)
}

// pushFreshHotspots 新热点立马进池：把归因产出的有效事件立即归因出板块 → 板块验真 → 并入 5s 实时监控池。
// 与 Run 尾部 9b 的 updateHotPool 幂等。strategy 或 sectorAgent 未初始化时优雅跳过（不 panic）。
// （pushFreshHotspots immediately attributes valid events into sectors, verifies them, and merges the
// constituents into the 5s watch pool. Idempotent with the updateHotPool at the end of Run.）
func (e *Engine) pushFreshHotspots(valid []newsagent.NewsEvent) {
	if len(valid) == 0 || e.strategy == nil || e.sectorAgent == nil {
		return
	}
	_stepHot := time.Now()
	bullCand, bearCand := e.strategy.BuildHotSectors(valid)
	var vb, vbr []sector_agent.VerifiedSector
	if e.LongEnabled() {
		vb = e.sectorAgent.Verify(bullCand)
	}
	if e.ShortEnabled() {
		vbr = e.sectorAgent.Verify(bearCand)
	}
	e.updateHotPool(vb, vbr)
	_hotPoolT := time.Since(_stepHot)
	if _hotPoolT > 500*time.Millisecond {
		log.Printf("[engine] 新热点立即进池: %d利好板块 %d利空板块, 耗时 %v", len(vb), len(vbr), _hotPoolT)
	}
}

// mergeSectorStocksIntoScores 板块→个股归因：把验证通过的板块 top 成分股并入打分行情/D1/PE，
// 使 ScanLong/ScanShort 遍历 sector.Stocks 时 MarketData[code] 有值（否则 evalAll md==nil 丢弃，
// 板块利好永远落不到个股）。
// D1 沿用板块事件分（sector.Score 0~1 → LLMD1Score，仅做多板块种子），不额外调 LLM；
// 只对没有专属 D1 的成分股打底，避免覆盖个股自己的评分。
// mergeSectorStocksIntoScores 板块→个股归因：把已验证利好板块的成分股并入 打分池 + 行情数据，
// 返回"代码→板块事件标题"映射供 D1 评分注入上下文。
// 不做 D1 打分（D1 已与板块利好/利空事件分完全解耦，只由 D1Scorer LLM 独立核定）——
// 板块成分股并入 sr.ScoringPool 后，由随后运行的 D1 batch 统一打分。
// English: sector→stock attribution — merges verified-bull sector constituents into the scoring pool +
// market data, and returns a code→sector-event-title map for D1 scoring context. It does NOT assign D1
// (D1 is fully decoupled from the sector bull/bear event score and graded independently by the D1Scorer
// LLM); constituents are added to sr.ScoringPool so the following D1 batch scores them uniformly.
func (e *Engine) mergeSectorStocksIntoScores(ctx context.Context, sr *strategy_engine.StrategyResult, verifiedBull, verifiedBear []sector_agent.VerifiedSector, peScores map[string]float64) map[string]string {
	// 1. 收拢全部板块成分股（去重），并记录每个 code 所属板块的事件标题（做多板块种子）
	type secInfo struct {
		eventTitle string // 该成分股所属利好板块的事件标题（做多板块种子，D1 上下文注入用）
	}
	secOf := make(map[string]secInfo)
	// 遍历验证通过的做多板块：取正分板块的事件标题/板块名作为该板块成分股的归因事件标题。
	for _, vs := range verifiedBull {
		if vs.Score <= 0 {
			continue
		}
		title := vs.Reason
		if title == "" {
			title = vs.Name
		}
		for _, c := range vs.Stocks {
			if _, ok := secOf[c]; !ok {
				secOf[c] = secInfo{eventTitle: title}
			}
		}
	}
	var extras []string
	for c := range secOf {
		if _, ok := sr.MarketData[c]; ok {
			continue // 已在打分池（新闻/持仓/自选）
		}
		extras = append(extras, c)
	}
	// 板块→个股 D1 上下文：所有 verifiedBull 成分股（含已在打分池的自选/持仓）
	// 都映射到所属板块事件标题，使 D1 评分覆盖"属利好板块但未被新闻点名"的池内个股。
	// D1 仍是个股分——板块标题只作为 LLM 评分上下文，由 LLM 对每只个股独立核定受益程度。
	eventMap := make(map[string]string, len(secOf))
	for c, si := range secOf {
		if si.eventTitle != "" {
			eventMap[c] = si.eventTitle
		}
	}
	if e.strategy == nil || e.marketAPI == nil {
		log.Printf("[engine] 板块→个股归因跳过: 策略引擎/行情API未配置")
		return eventMap
	}

	// 2. 补拉成分股行情（K线/实时/资金流，走缓存），merge 进 sr.MarketData 与打分池
	extraMD := e.strategy.BuildScoringData(ctx, extras, nil)
	// 打分池去重集合（ScoringPool 为无序切片，用 map 判重）
	poolSet := make(map[string]bool, len(sr.ScoringPool))
	for _, c := range sr.ScoringPool {
		poolSet[c] = true
	}
	for c, md := range extraMD {
		if _, ok := sr.MarketData[c]; !ok {
			sr.MarketData[c] = md
		}
		// 并入打分池，使板块成分股进入 D1 batch 的统一打分范围
		if !poolSet[c] {
			sr.ScoringPool = append(sr.ScoringPool, c)
			poolSet[c] = true
		}
		// 3. 补 PE（N 形 D3 超跌评分；§S2 传现价，当日首取后盘中按现价推算）
		peScores[c] = e.marketAPI.GetStockPEAt(c, md.Price)
	}

	log.Printf("[engine] 板块→个股归因: 补 %d 只成分股行情并入打分池, 板块=%d", len(extras), len(secOf))
	return eventMap
}

// loadStageRecords 从磁盘加载当日 Stage 记录；跨交易日自动重置。
func loadStageRecords(path string) []newsagent.DebugInfo {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f stageRecordFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("[engine] stage_records 解析失败: %v", err)
		return nil
	}
	if f.TradingDay != data.TradingDayDate(time.Now()) {
		return nil
	}
	return f.Records
}

// markAttributedFromProduce 从未归因队列移除本轮成功归因的新闻（保留失败者留队重试）。
// 成功集合 = 产出事件新闻 ∪ Stage0 判为一般/IPO 的新闻；失败集合 = Stage0 FailedIdx ∪ Stage2 failedItems。
// （markAttributedFromProduce removes this round's successfully-attributed news from the unattributed queue,
// keeping failures queued for retry. Success = emitted events ∪ Stage0-classified general/IPO; failure =
// Stage0 FailedIdx ∪ Stage2 failedItems.）
func (e *Engine) markAttributedFromProduce(out produceOut, failedNews []data.NewsItem) {
	failed := make(map[string]bool, len(failedNews))
	for _, it := range failedNews {
		failed[it.Title] = true
	}
	for _, f := range out.st0.FailedIdx {
		if f >= 0 && f < len(out.rawNews) {
			failed[out.rawNews[f].Title] = true
		}
	}
	// 事件标题集合（成功归因）
	success := make(map[string]bool)
	for _, ev := range out.events {
		success[ev.Title] = true
	}
	// Stage0 判为一般（Official=false 等明确分类）或 IPO 的新闻也算归因完成（无需 LLM 深度分析）
	for _, i := range out.st0.GeneralIdx {
		if i >= 0 && i < len(out.rawNews) {
			success[out.rawNews[i].Title] = true
		}
	}
	for _, i := range out.st0.IpoIdx {
		if i >= 0 && i < len(out.rawNews) {
			success[out.rawNews[i].Title] = true
		}
	}
	// 移除成功者中不冲突的（失败优先：失败标题覆盖成功标题）
	for t := range failed {
		delete(success, t)
	}
	if len(success) > 0 {
		e.newsAgent.MarkAttributedTitles(success)
	}
}

// dedupNews 按标题去重合并两批新闻（保留先出现者，通常新抓在前、历史未归因在后）。
// （dedupNews merges two news slices by title, keeping the first occurrence (new fetches first, then pending).）
func dedupNews(items []data.NewsItem) []data.NewsItem {
	if len(items) <= 1 {
		return items
	}
	// 按标题去重：保留首次出现的新闻，空标题直接丢弃。
	seen := make(map[string]bool, len(items))
	out := make([]data.NewsItem, 0, len(items))
	for _, it := range items {
		if it.Title == "" || seen[it.Title] {
			continue
		}
		seen[it.Title] = true
		out = append(out, it)
	}
	return out
}

// logDroppedFromPool 可观测旁路：消息中心已落盘展示(≥0.25)的事件，若未进入 ≥0.5 有效事件池
// （因而不会参与 D1 打分 / N 形信号），打印事件标题、关联个股与丢弃原因，便于排查"打了利好却没进 D1"。
// 返回被丢弃计数（供测试断言）。
func logDroppedFromPool(shown, valid []newsagent.NewsEvent) int {
	if len(shown) == 0 {
		return 0
	}
	keep := make(map[string]bool, len(valid))
	for _, ev := range valid {
		keep[ev.Title] = true
	}
	var dropped int
	var sb strings.Builder
	for _, ev := range shown {
		if absScore(ev.Score) < 0.25 {
			continue // 未落盘展示的不在考察范围
		}
		if keep[ev.Title] {
			continue
		}
		dropped++
		code := ""
		if len(ev.RelatedStocks) > 0 {
			code = ev.RelatedStocks[0]
		}
		sb.WriteString(fmt.Sprintf("[%s|%s|score=%+.2f|%s] %s\n", ev.Level, ev.Direction, ev.Score, code, ev.Title))
	}
	if dropped > 0 {
		log.Printf("[观察] 消息中心已展示但未进打分池 %d 条(请逐条核对 Level/关联股是否落入打分池):\n%s", dropped, sb.String())
	}
	return dropped
}

// TryAsyncRun 尝试异步触发一次引擎 run（盘前用）：已有异步 run 进行中则返回 false 跳过本轮，
// 避免多 goroutine 并发重入导致状态互相覆盖；其余时段仍由主循环同步调用 Run。
// §E1 修复：goroutine 加 panic recovery——主流水线（LLM 解析/策略扫描/板块传播）任何未预期
// panic 此前会直接杀死整个交易进程，现降级为跳过本轮并留完整堆栈日志。
// English: E1 fix — the async Run goroutine now recovers from panics (full stack logged) instead of
// crashing the whole trading process; the cycle is simply skipped and asyncBusy is still released.
func (e *Engine) TryAsyncRun(ctx context.Context, since time.Time) bool {
	if !atomic.CompareAndSwapInt32(&e.asyncBusy, 0, 1) {
		return false
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				metrics.PanicRecovered() // §R4-9 panic 恢复计数进指标面
				log.Printf("[engine] 异步Run panic(本轮跳过): %v\n%s", r, debug.Stack())
			}
			atomic.StoreInt32(&e.asyncBusy, 0)
		}()
		e.Run(ctx, since)
	}()
	return true
}

// AsyncIdle 返回异步引擎是否空闲（上一轮异步 Run 已完成）。
// 供盘前主循环"跑完即排下一轮"轮询，替代固定 5min 间隔。
// （AsyncIdle reports whether the async engine is idle (previous async Run finished), for the premarket
// main loop to trigger the next round immediately instead of waiting a fixed 5 minutes.）
func (e *Engine) AsyncIdle() bool {
	return atomic.LoadInt32(&e.asyncBusy) == 0
}

// HasNewNews 委托新闻代理做轻量"新新闻到达"探测（无新闻代理则视为无新料），
// 供盘中调度器决定是否立即触发新一轮扫描（而非等固定 5min 心跳）。
// （HasNewNews delegates to the news agent's cheap "new news arrived" probe, telling the intraday
// scheduler whether to trigger a fresh round immediately instead of waiting on the fixed heartbeat.）
func (e *Engine) HasNewNews() bool {
	if e.newsAgent == nil {
		return false
	}
	return e.newsAgent.HasNewNews()
}

// Run 驱动一轮完整流水线：拉取 → Stage0 → Stage1/2 → 阈值过滤 → 归因 → 板块验证 → 战法扫描 → 信号聚合 → 广播。
// since 为本次追回起始时间，由调用方（主循环）根据市场时段计算。
func (e *Engine) Run(ctx context.Context, since time.Time) *strategy_engine.StrategyResult {
	t0 := time.Now()
	// §修复 P2#23：主循环同样先做交易日滚动清空（双通道互补，防止仅近实时循环在休市期未跑时漏清）。
	// English: P2#23 — also roll over the day stores at the top of the main loop (belt-and-braces with the
	// scoring loop, in case the near-realtime channel idled over a holiday/weekend).
	e.RolloverDayStores()
	// 同步本账号配置（做多/做空开关 + 战法参数），保证账号内各设备一致
	// English: sync this account's config (long/short toggles + strategy params) for cross-device consistency.
	e.syncAccountConfig()
	// §MARKET_RISK_GATE P6：每日一次校准宏观日历真实发布日（进程级去重、失败静默降级、非阻塞主流程）。
	e.calibrateMacroCalendarOnceToday()

	// 0-6. 新闻流水线：拉取→Stage0/1/2→固化→阈值→聚簇→衰减→归因验真传播
	pOut := e.produceNews(ctx, since)
	rawNews, st0, events, valid := pOut.rawNews, pOut.st0, pOut.events, pOut.valid

	// 6g. 新热点立马进池：新闻归因一产出有效事件，立即归因出板块 → 验证 → 更新 5s 实时监控池，
	// 不等主循环末尾。这样归因出板块成分股的瞬间就能被近实时循环盯上（减少"板块已热但个股迟迟不入池"）。
	// 与 9b 的 updateHotPool 幂等（相同板块重复写入无害）。
	// English: push fresh hotspots into the watch pool immediately after attribution, without waiting for
	// the round's end, so sector constituents are picked up by the near-realtime loop at once (idempotent
	// with the later updateHotPool at step 9b).
	e.pushFreshHotspots(valid)

	// 7. 策略评估：归因 + 分流 + 评分池 + 行情数据（无事件时仅覆盖 持仓+自选 打分池）
	// §P1-2 多账号隔离：持仓/自选按本账号过滤（共享引擎且 userID 为空时回退全局并集）。
	// §POOL-REAL（2026-12-15）持仓 = 手动账本 ∪ **券商真仓**（heldWithRealPositions 单点）：
	// 真仓票必须参与打分/卖出评估，否则它们连行情都拿不到（主循环是 5min 粒度那一轮，池子缺票
	// ＝整轮看不到）。失败已打 §POOL-REAL 日志并返回 nil，本轮按不含真仓算。
	// English: holdings = manual ledger ∪ broker truth, so real positions are scored and sell-evaluated.
	positions := e.heldWithRealPositions()
	// §SHORT-1 持仓集合：做空战法 sell 信号仅对持仓股发出（非持仓降级 watch 规避提示）。
	// §SHORT-2 并入全账号纸面持仓：纸面账本持有的也要出 sell 才能走自动卖出（决策②）。
	heldSet := make(map[string]bool, len(positions))
	for _, c := range positions {
		heldSet[c] = true
	}
	if e.paperHeldCodes != nil {
		for _, c := range e.paperHeldCodes() {
			heldSet[c] = true
		}
	}
	watchlist := e.wlMgr.List(e.userID)
	if e.userID == "" {
		watchlist = e.wlMgr.All()
	}
	_stepEval := time.Now()
	sr := e.strategy.Evaluate(ctx, valid, positions, watchlist)
	_evalT := time.Since(_stepEval)

	// 7b. 固化本轮热点板块记录（同花顺 top-20 匹配后，供前端展示历史）
	_stepHotRec := time.Now()
	e.captureHotRecord(sr)
	_hotRecT := time.Since(_stepHotRec)

	td := data.TradingDayDate(time.Now())

	// 8b. 当日涨停池 + 事件新闻简报（龙头识别 / 涨停分类 / 预期差检测）
	// §MARKET_RISK_GATE P0：主源经协调器路由为 hithink（新同花顺）优先、东财永远兜底。
	_stepPool := time.Now()
	pool, poolSrc, poolErr := e.fetchRiskPool()
	if poolErr != nil {
		log.Printf("[engine] 涨停池拉取失败(源=%s): %v", poolSrc, poolErr)
	}
	// §P2.2 板块联动观察：识别当日龙头（Enhance.SectorLinkage 开启时；关闭零操作）。
	e.sectorLinkageObserve(pool)
	// §MARKET_RISK_GATE P1/P2：为情绪纠偏与状态机装配真实市场广度/炸板率/指数趋势。
	// 涨跌家数取不到时 up/down=0 → 情绪纠偏弃权、上涨占比=NaN；炸板池仅 hithink（无源=NaN 弃权）。
	// English: P1/P2 wiring — assemble real breadth / break-rate / index trend for emotion correction
	// and the state machine. A failed breadth fetch yields up/down=0 (correction abstains, upRatio=NaN);
	// the break pool is hithink-only (no source → NaN abstain), never a fabricated neutral.
	stateOn := e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.MarketState })
	// §W-09：T 行情门是**独立开关**（默认 true），与定权开关各管各的。两者都要"取数"，
	// 但只有 stateOn 会把结果写进定权字段（见 MarketStateObserve 的分字段写回）。
	tRegimeOn := e.tRegimeGateEnabled()
	riskBrUp, riskBrDown, riskBrValid := 0, 0, false
	if e.emotionConfigured() || stateOn {
		riskBrUp, riskBrDown, riskBrValid = e.riskBreadth()
	}
	riskUpRatio := math.NaN()
	if riskBrValid && riskBrUp+riskBrDown > 0 {
		riskUpRatio = float64(riskBrUp) / float64(riskBrUp+riskBrDown)
	}
	riskBreakRate, riskMA20, riskMA60 := math.NaN(), math.NaN(), math.NaN()
	// §W-09：T 行情门默认开（t.regime_gate_enabled 默认 true）⇒ 即使 enhance 开关关着，
	// 炸板率/指数斜率也要取，否则 T 门拿不到输入、只能永远弃权。
	if stateOn || tRegimeOn {
		riskBreakRate = e.riskBreakRate(len(pool))
		riskMA20, riskMA60 = e.indexMASlopes()
	}
	// §P2.3 市场状态机观察：由涨停池 + 真实广度/炸板/指数斜率装配快照（缺失项 NaN 弃权）。开关关闭零操作。
	// English: §P2.3 market-state observation fed from the pool plus real breadth/break/index slope (NaN abstains).
	e.MarketStateObserve(len(pool), maxLadder(pool), riskBreakRate, riskUpRatio, riskMA20, riskMA60)
	// 事件简报取当日全量已打标事件（比本轮 valid 更全：个股级事件即使本轮未过阈值也可关联信号标题）
	// English: build news briefs from today's full attributed-event store (richer than this round's `valid`,
	// so individual-stock events below this round's threshold can still title D1 events on their signals).
	newsBriefs := newsBriefsByCode(e.newsAgent.AllEvents())
	_poolT := time.Since(_stepPool)

	// 8c. 情绪阶段（供 N 形评分硬闸）+ 8a/8b 持续打分输出容器
	// §E2 修复：emotionCfg/llmClient 与热更新写方（SetEmotionConfig/SetLLMClient）构成数据竞争，
	// 统一改为 RLock 快照后使用。
	e.mu.RLock()
	emotionCfg := e.emotionCfg
	llmClient := e.llmClient
	e.mu.RUnlock()
	emotionPhase := ""
	if emotionCfg != nil {
		emotionPhase = data.DetectEmotionPhaseV2(pool, riskBrUp, riskBrDown, emotionCfg)
	}
	e.mu.Lock()
	e.lastEmotionPhase = emotionPhase
	// §DYN-SIZE：缓存本轮真实上涨占比，供 Regime 广度因子消费（NaN=弃权）。5s 循环复用该值，
	// 不重复拉广度（广度是网络调用，绝不逐轮打上游）。
	// English: §DYN-SIZE — cache this round's real up-ratio for the Regime breadth factor (NaN abstains);
	// the 5s loop reuses it instead of re-fetching breadth.
	e.lastUpRatio = riskUpRatio
	// FIX#13 缓存本轮利空归因，供近实时实盘建议（pushRealAdvice→BearishAttributionAlerts）复用：
	// 实盘持仓命中利空板块/利空个股 → advice Action=止损 → autoExecuteRealSells 自动全平。
	// English: FIX#13 cache this round's bearish attributions for the near-realtime real-book advice,
	// so a live holding hit by a bear sector/stock yields a stop-loss advice that auto-closes.
	e.lastBearReasons = bearHitReasons(sr)
	e.mu.Unlock()

	// §MARKET_RISK_GATE P3 风险档合成：情绪相位 + 市场状态（关=空弃权）+ 真实上涨占比 + 宏观事件三源合一，
	// 下发 combat_agent 统一收紧做多，并缓存到引擎供 SSE 徽标/自动买谨慎层/持仓预警读取（单一真相源）。
	// English: P3 risk-tier synthesis — emotion phase + market state (empty=abstain) + real up-ratio + macro
	// events, pushed to the combat agent to tighten longs and cached on the engine for the SSE badge /
	// auto-buy caution / held alerts (single source of truth).
	e.mu.RLock()
	mState := e.lastMarketState
	// §FLOW-QUADRANT 2026-11-20: the SAME state-machine reading that yields
	// MarketState also yields the recommended max-position tier (bull 0.60 /
	// range 0.35 / bear 0.15). The four-quadrant rule needs it as the posRel
	// denominator (posRel = TotalPosPct / MaxPosPct) and it was the one column of
	// market_risk_daily that stayed NULL, so posRel could never be computed and
	// the quadrant silently degraded to Neutral every day. Read under the same
	// lock as MarketState so the pair can never mismatch; 0 = state machine off
	// = NULL (never a fabricated 0% target).
	maxPosPct := e.lastMaxPosPct
	e.mu.RUnlock()
	if e.combatAgent != nil {
		riskTier, riskReasons := e.combatAgent.ComputeAndSetRiskTier(emotionPhase, mState, riskUpRatio)
		e.mu.Lock()
		e.lastRiskTier, e.lastRiskReasons = riskTier, riskReasons
		e.mu.Unlock()
		if riskTier != combat_agent.RiskTierNone {
			log.Printf("[engine] §风险档=%s 原因=%v（情绪=%s 状态=%s 上涨占比=%.0f%%）",
				riskTier, riskReasons, emotionPhase, mState, riskUpRatio*100)
		}
		// §P8 日级留痕：每交易日一条最新风险档快照，落研究库供分组回测/复盘（进程级每日去重）。
		e.persistRiskDailyToday(store.MarketRiskDailyRow{
			TradeDate:    td,
			Emotion:      emotionPhase,
			MarketState:  mState,
			RiskTier:     riskTier,
			Reasons:      strings.Join(riskReasons, "+"),
			UpRatio:      nanPtr(riskUpRatio),
			BreakRate:    nanPtr(riskBreakRate),
			MaxPosPct:    posPctPtr(maxPosPct),
			LimitUpCount: len(pool),
			LadderHeight: maxLadder(pool),
		})
	}

	stockScores := make(map[string]combat_agent.StockScores)

	// 9. 板块验证（开关控制），结果同时用于战法扫描与看板展示
	_stepVerify := time.Now()
	var verifiedBull, verifiedBear []sector_agent.VerifiedSector
	if e.LongEnabled() {
		verifiedBull = e.sectorAgent.Verify(sr.HotSectors)
		// 板块解码/归因失败降级检测：输入有热点板块却验证出 0 个，说明 LLM/板块解析异常，
		// 板块默认退化为中性(无信号)。记告警 + 计入降级计数，保证日志可见而非静默吞掉。
		if len(sr.HotSectors) > 0 && len(verifiedBull) == 0 {
			e.recordLLMDegrade(fmt.Sprintf("板块验真失败: 输入%d个利好板块验证为0(解码/归因异常, 默认中性无信号)", len(sr.HotSectors)), len(sr.HotSectors))
		}
	}
	if e.ShortEnabled() {
		verifiedBear = e.sectorAgent.Verify(sr.BearSectors)
		if len(sr.BearSectors) > 0 && len(verifiedBear) == 0 {
			e.recordLLMDegrade(fmt.Sprintf("板块验真失败: 输入%d个利空板块验证为0(解码/归因异常, 默认中性无信号)", len(sr.BearSectors)), len(sr.BearSectors))
		}
	}
	_verifyT := time.Since(_stepVerify)

	// 9b. 验证通过的板块成分股并入 5s 实时监控池（fetcher 新浪批量拉取，热点股随板块轮换）
	_stepHotPool := time.Now()
	e.updateHotPool(verifiedBull, verifiedBear)
	_hotPoolT := time.Since(_stepHotPool)

	// 9c. 板块→个股归因：热点板块 top 成分股并入打分池 + 行情。
	// 修复"板块利好只有板块、没有个股"：此前成分股不在 sr.MarketData 里，
	// ScanLong 遍历 sector.Stocks 时 md==nil 直接丢弃 → 板块永远归因不到个股。
	// 现在 D1 与板块利好/利空事件分完全解耦：不再用 SectorHot.Score 直接当 D1，
	// 而是把成分股并入 ScoringPool、由随后的 D1 batch 统一 LLM 打分；
	// 板块事件标题经 eventMap 注入 D1 评分上下文，供 LLM 合理核定。
	// English: sector→stock attribution merges verified-bull top constituents into the scoring pool +
	// market data. D1 is fully decoupled from the sector bull/bear event score: constituents join the pool
	// and the following D1 batch grades them via LLM, with the sector event title injected as D1 context.
	_stepMerge := time.Now()
	peScores := make(map[string]float64, len(sr.ScoringPool))
	eventMap := e.mergeSectorStocksIntoScores(ctx, sr, verifiedBull, verifiedBear, peScores)
	_mergeT := time.Since(_stepMerge)

	// 8. D1 评分（扩展后的打分池个股：新闻/持仓/自选 + 板块成分股 + LLM重试队列）。
	// 板块事件标题一并注入 D1 评分上下文（个股不在新闻点名里也能按板块事件合理打分）；
	// LLM 失败/漏项不兜底（不回退上一轮、不归0占位）：标记 RetryPending 并入重试队列，
	// 下轮随打分池重新调 LLM，避免断链归零。D1 与板块利好/利空事件分解耦，独立 40 分制。
	// English: D1 batch scores the expanded pool (news/holdings/watchlist + sector constituents + the LLM
	// retry queue). Sector event titles are injected into D1 context so non-news-named constituents still
	// grade fairly. LLM failures are NEVER padded (no prior-round fallback, no plain-0 placeholder): they are
	// marked RetryPending and merged back into the retry queue for a fresh LLM call next round.
	_stepD1 := time.Now()
	d1Scorer := combat_agent.NewD1Scorer(llmClient, "")
	e.mu.RLock()
	retries := e.d1MaxRetries
	maxTokens := e.d1MaxTokens
	e.mu.RUnlock()
	d1Scorer.SetMaxRetries(retries)
	d1Scorer.SetMaxTokens(maxTokens)
	e.mu.RLock()
	retryQueue := make([]string, 0, len(e.d1RetryQueue))
	for code := range e.d1RetryQueue {
		retryQueue = append(retryQueue, code)
	}
	e.mu.RUnlock()
	// 重试队列并入本轮打分池：失败股下轮重新走 LLM，不回退、不丢弃。
	// English: merge the retry queue into this round's pool so failed stocks are re-scored via LLM.
	if len(retryQueue) > 0 {
		inPool := make(map[string]bool, len(sr.ScoringPool))
		for _, c := range sr.ScoringPool {
			inPool[c] = true
		}
		for _, c := range retryQueue {
			if !inPool[c] {
				sr.ScoringPool = append(sr.ScoringPool, c)
			}
		}
		log.Printf("[engine] D1重试队列%d只并入本轮打分池", len(retryQueue))
	}
	d1Scorer.SetSectorEvents(eventMap)
	// §信号速度 S1：增量 D1 —— 只对"有新事件/缺分/待重试"的个股调 LLM，其余复用上一轮评分。
	// 事件签名（EventSignature）= 命中该股新闻事件 Datetime+Title 排序拼接 + 板块事件标题；
	// 签名未变 → 直接复用 lastD1Scores，避免每轮全池 56 只重复调 LLM（主循环耗时主因）。
	// English: §speed S1 — incremental D1: only re-score codes with new events / missing scores / pending
	// retries; the rest reuse the previous round's score. Signature = matched news "Datetime|Title" (sorted)
	// plus sector event title; unchanged signature → reuse, cutting per-round LLM calls from full-pool to new-only.
	e.mu.RLock()
	prevScores := e.lastD1Scores
	prevSig := e.d1ScoredSig
	e.mu.RUnlock()
	// §D1-NOON：增量决策抽成纯函数 planD1Round——事件池空窗（衰减把最后一条有效事件滤掉、
	// 且无新事件）不重评归零，整轮沿用上一轮评分并保留签名；详见 d1_incremental.go。
	plan := planD1Round(sr.ScoringPool, valid, sr.MarketData, eventMap, prevScores, prevSig)
	d1Scores := make(map[string]combat_agent.D1Score, len(plan.reuse)+len(plan.toScore))
	if len(plan.toScore) > 0 {
		d1Scores = d1Scorer.BatchScore(plan.toScore, valid, sr.MarketData)
	}
	for code, sc := range plan.reuse {
		d1Scores[code] = sc
	}
	if plan.empty {
		log.Printf("[engine] D1增量: 本轮事件池为空(有效=0), 沿用上轮评分%d只(不重评归零)", len(plan.reuse))
	} else {
		log.Printf("[engine] D1增量: 全池%d只 → 复用%d只(无新事件) 重评%d只", len(sr.ScoringPool), len(plan.reuse), len(plan.toScore))
	}
	// 记录本轮评分时的事件签名（供下轮增量复用判定；离池个股签名一并清理防无限增长）。
	// 空窗轮不覆写：签名必须停留在最后一次真实事件集，新事件到达时差异才能触发重评。
	if plan.sigNow != nil {
		e.mu.Lock()
		e.d1ScoredSig = plan.sigNow
		e.mu.Unlock()
	}
	// 收集 LLM 失败待重试个股：并入重试队列（下轮重调 LLM），并清理已成功个股。
	// English: collect RetryPending stocks into the retry queue (re-scored next round); drop the resolved ones.
	nextRetry := make(map[string]bool)
	for code, d := range d1Scores {
		if d.RetryPending {
			nextRetry[code] = true
		}
	}
	// LLM 评分失败降级检测：失败个股本轮无 D1 分(等价于中性占位 0 分)，记告警 + 计入降级计数，
	// 保证日志可见（而非静默置 0），失败股并入下轮重试队列继续尝试真实 LLM 评分。
	if len(nextRetry) > 0 {
		e.recordLLMDegrade(fmt.Sprintf("D1 LLM 评分失败 %d 只, 本轮降级为中性占位并进入重试队列", len(nextRetry)), len(nextRetry))
	}
	e.mu.Lock()
	e.lastD1Scores = d1Scores
	e.d1RetryQueue = nextRetry
	e.mu.Unlock()

	// 历史 D1 方案B·攒数据：本轮真实 LLM 评分按日落库 d1_scores（幂等覆盖），
	// 攒够数据后 N 形回放按触发日 JOIN 当日真实分。重试占位（RetryPending，分数 0）
	// 不入库；落库失败仅记日志，绝不影响打分主流程。
	// 存放库与实盘账本分离（e.d1Store）——d1_scores 属研究侧数据，落 trading.db 而非 live.db。
	// English: persist this round's real LLM D1 scores per day (idempotent) so N-shape replay can
	// later join the real trigger-day score. Retry placeholders are skipped; failures only log.
	// Routes to the dedicated D1 store (trading.db), separate from the live book store.
	if e.d1Store != nil && len(d1Scores) > 0 {
		rows := make([]store.D1ScoreRow, 0, len(d1Scores))
		for code, d := range d1Scores {
			// §NSHAPE-EVENT-QUANT 2026-12-24：RetryPending 不再直接跳过——写 state=pending 行留痕
			// （score=0 只是占位，读取方必须先看 state，不得把 pending 当 0 分中性）。
			state := "scored"
			if d.RetryPending {
				state = "pending"
			}
			// §D1-LEVEL 2026-11-17：带出关联新闻级别，供 pregen 烘 news_propagation。
			rows = append(rows, store.D1ScoreRow{Code: code, Score: d.Score, Blocked: d.Score < 0, Reason: d.Reason, Level: d.Level, State: state})
		}
		// §TZ-RACE-CI：D1 落库日期一律北京墙钟（UTC 主机不得错日）。
		if err := e.d1Store.UpsertD1Scores(cntime.Now().Format("2006-01-02"), rows); err != nil {
			log.Printf("[engine] D1 评分落库失败(不影响主流程): %v", err)
		}
	}

	// §NEWS-GATE（2026-11-12）：刷新当日资讯闸快照（负分个股/板块负分/正分个股）+ 盘中反转监测
	// + news_gate_today.json 落盘（烘焙链唯一真源，R10/R12；反转事件随快照携带，R11）。
	// English: refresh the daily news-gate snapshot (negative/sector-negative/positive codes), run the
	// intraday reversal monitor, and persist news_gate_today.json — the single bake source.
	{
		var events []newsagent.NewsEvent
		if e.newsAgent != nil {
			events = e.newsAgent.AllEvents()
		}
		e.refreshNewsGate(d1Scores, verifiedBear, events)
	}
	_d1T := time.Since(_stepD1)

	// 8a. 打分池 PE 预取（N 形 D3 超跌评分；东财 clist f9，TTL 缓存降低限流压力）。
	// 板块成分股的 PE 已在 9c 内补，这里只补其余池内个股。
	// English: prefetch PE for the scoring pool (N-shape D3 oversold). Constituent PE was filled in 9c;
	// only remaining pool codes are fetched here.
	_stepPE := time.Now()
	// §S2：现价取 5s 新浪快照（一次性快照，不新增请求），PE 当日首取后盘中按现价推算。
	// English: §S2 — take one 5s Sina snapshot for live prices (no extra requests); after the daily first
	// fetch, PE is derived intraday from the live price.
	snap := e.snapshotQuotes()
	for _, code := range sr.ScoringPool {
		if _, ok := peScores[code]; ok {
			continue
		}
		price := 0.0
		if si := snap[code]; si != nil && si.Price > 0 {
			price = si.Price
		}
		// 按实时价取 PE（无行情时按 0 兜底，不影响估值展示）。
		peScores[code] = e.marketAPI.GetStockPEAt(code, price)
	}
	_peT := time.Since(_stepPE)

	// 10-12. 出信号：做多 + 涨停增强 + 做空 + 个股直入（D1 复用，不重复调 LLM）
	_stepSignals := time.Now()
	// 10. 利好开关开 → 做多分支
	var bullSignals []combat_agent.Signal
	// 做多开关开启才跑多信号扫描（板块+行情+预期差+打分统一装配为 ScanInput）。
	if e.LongEnabled() {
		bullInput := combat_agent.ScanInput{
			Sectors:      verifiedBull,
			L1Score:      sr.L1Score,
			L1Blocked:    sr.L1Blocked,
			MarketData:   sr.MarketData,
			D1Scores:     d1Scores,
			PE:           peScores,
			LimitUpPool:  pool,
			News:         newsBriefs,
			Scores:       stockScores,
			EmotionPhase: emotionPhase,
		}
		bullSignals = e.combatAgent.ScanLong(bullInput)
	}

	// 10b. 涨停池增强：龙头识别 + 涨停分类 + 预期差（并入做多信号流）
	// §E4 修复：此前不受 LongEnabled 门控——关掉做多开关后龙头识别仍发 buy 并进模拟盘建仓。
	// 关闭时整体跳过（含 watch：用户已明确表达不关注做多侧）。
	var gapCodes []string
	// 取全部利空/利多新闻涉及代码作为个股维度输入（预期差检测用）。
	for code := range newsBriefs {
		gapCodes = append(gapCodes, code)
	}
	if e.LongEnabled() {
		limitSignals := e.combatAgent.ScanLimitUp(combat_agent.ScanInput{
			LimitUpPool:      pool,
			IndividualStocks: gapCodes,
			MarketData:       sr.MarketData,
			L1Blocked:        sr.L1Blocked,
			News:             newsBriefs,
			Scores:           stockScores,
			EmotionPhase:     emotionPhase,
			PE:               peScores,
		})
		bullSignals = append(bullSignals, limitSignals...)
	}

	// 11. 利空开关开 → 做空分支
	var bearSignals []combat_agent.Signal
	// 做空开关开启才跑空信号扫描（利空板块归因 + 个股利空新闻）。
	if e.ShortEnabled() {
		bearInput := combat_agent.ScanInput{
			Sectors:      verifiedBear,
			L1Score:      sr.L1Score,
			L1Blocked:    sr.L1Blocked,
			MarketData:   sr.MarketData,
			D1Scores:     d1Scores,
			PE:           peScores,
			LimitUpPool:  pool,
			News:         newsBriefs,
			Scores:       stockScores,
			EmotionPhase: emotionPhase,
			HeldCodes:    heldSet, // §SHORT-1 持仓股才发 sell，非持仓降级 watch
		}
		bearSignals = e.combatAgent.ScanShort(bearInput)
	}

	// 12. 个股直入（跳过板块验证）：分做多/做空两组
	// 先收集本轮的个股事件候选（来自新闻事件的 stage2 个股），再与已跟踪个股/持仓/自选合并
	var newLong, newShort []string
	for _, st := range sr.LongStocks {
		newLong = append(newLong, st.Code)
	}
	for _, st := range sr.ShortStocks {
		newShort = append(newShort, st.Code)
	}

	// 取当日仍在跟踪期内的个股池（按方向区分做多/做空）
	var trackedLong, trackedShort []*data.TrackedStock
	// §P1-B nil stockTracker 防御：未注入跟踪池时按空池处理，避免 panic。
	if e.stockTracker != nil {
		trackedLong = e.stockTracker.GetActiveByDirection(td, "利好")
		trackedShort = e.stockTracker.GetActiveByDirection(td, "利空")
	}

	// 8a/8b 个股监测池 = 新闻个股 + 已跟踪个股 + 持仓 + 自选（去重）
	longCodes := mergeCodes(trackedCodes(trackedLong), newLong, positions, watchlist)
	shortCodes := mergeCodes(trackedCodes(trackedShort), newShort, positions, watchlist)

	// 分别对做多/做空监测池执行战法扫描（D1 评分复用，避免重复调 LLM）
	var individualSignals []combat_agent.Signal
	if len(longCodes) > 0 && e.LongEnabled() {
		// 做多监测池：仅传 IndividualStocks，战法对自选/持仓/跟踪股逐只出信号。
		in := combat_agent.ScanInput{
			IndividualStocks: longCodes,
			L1Score:          sr.L1Score,
			L1Blocked:        sr.L1Blocked,
			MarketData:       sr.MarketData,
			D1Scores:         d1Scores,
			PE:               peScores,
			Scores:           stockScores,
			EmotionPhase:     emotionPhase,
		}
		individualSignals = append(individualSignals, e.combatAgent.ScanLong(in)...)
	}
	if len(shortCodes) > 0 && e.ShortEnabled() {
		// 做空监测池：同样只传个股列表，逐只评估利空做空机会。
		in := combat_agent.ScanInput{
			IndividualStocks: shortCodes,
			L1Score:          sr.L1Score,
			L1Blocked:        sr.L1Blocked,
			MarketData:       sr.MarketData,
			D1Scores:         d1Scores,
			PE:               peScores,
			Scores:           stockScores,
			EmotionPhase:     emotionPhase,
			News:             newsBriefs, // §SHORT-1 利好兑现砸盘需个股关联利好简报（事件窗判定）
			HeldCodes:        heldSet,    // §SHORT-1 持仓股才发 sell，非持仓降级 watch
		}
		individualSignals = append(individualSignals, e.combatAgent.ScanShort(in)...)
	}

	// §H5（2026-09-22 修复批）5min 批量轮同样推进全局打分时钟 scoresAt：旧实现只在 5s 近实时轮
	// 写入（scoring_loop.go，且池空提前 return 时整体冻结），却被卖出裁决当全源新鲜度基准，
	// 批量轮产出的做多信号被陈旧全局时钟误判过期。新鲜度主判据已改为打分自身 UpdatedAt，
	// 本时钟仅兜底无自带时刻的装配——批量轮打分完成即前进，不再被 5s 轮独占冻结。
	// English: §H5 — the 5-minute batch round also advances the fallback global scoring clock,
	// which used to be written only by the 5s round (frozen when its pool was empty).
	if e.LongEnabled() && e.combatAgent != nil {
		e.mu.Lock()
		e.scoresAt = time.Now()
		e.mu.Unlock()
	}

	// 将本轮的个股信号写入跟踪池：有效期至下一交易日（到期后自动移出监测池）
	_stepTracker := time.Now()
	if e.stockTracker != nil {
		expiry := data.AddTradingDays(td, 1)
		for _, sig := range individualSignals {
			// 按信号方向映射为跟踪池的 利好/利空 标记
			dir := "利好"
			if sig.Direction == "做空" {
				dir = "利空"
			}
			e.stockTracker.Add(sig.Code, sig.Name, dir, sig.Reason, td, expiry)
		}

		// 收拢本轮全部有信号的个股代码，通知跟踪池做当日轮次收尾（失效未命中的个股）
		allSigCodes := make([]string, len(individualSignals))
		for i, sig := range individualSignals {
			allSigCodes[i] = sig.Code
		}
		e.stockTracker.OnCycleDone(td, allSigCodes)
	}

	// 个股信号并入做多信号流统一展示/广播
	bullSignals = append(bullSignals, individualSignals...)

	// 午休(11:30-13:00)行情冻结，压制做多/做空买卖信号（与近实时循环一致）：只保留
	// 止盈/止损/卖点/情绪退潮等提醒信号，不发布新的买入/watch/watch 战法信号。
	// prevPass 由 filterTransitionSignals 维护，13:00 开盘后首个 Pass 仍会正常翻转。
	// English: quotes freeze at lunch (11:30-13:00), so suppress long/short trade signals exactly like the
	// near-realtime loop — keep take-profit/stop-loss/sell-point/emotion-retreat reminders, but emit no new
	// buy/watch strategy signals. prevPass is maintained by filterTransitionSignals, so the first Pass
	// after 13:00 re-flips normally.
	// 与下方的 BeforeOpenTrade 及近实时循环一致，统一走注入时钟 e.nowTime() 而非
	// time.Now()：生产两者无异，但测试在线程注入确定时钟后不受真实钟点影响
	//（否则 11:30-13:00 跑 e2e 会把全量信号稳定清空，制造时钟 flaky）。
	if data.IsPreAfternoon(e.nowTime()) {
		bullSignals = nil
		bearSignals = nil
	}
	// 开盘(9:30)前同样压制做多/做空战法信号：盘前无实盘成交量/最新价，
	// 动量/量价齐升等易基于昨日存量 K 线误报（与近实时循环 BeforeOpenTrade 同口径）。
	// 新闻归因/D1 评分仍正常推进，只是不对外发布买入/watch 信号。
	// English: also suppress long/short strategy signals before the 9:30 open — pre-open there is no live
	// volume or latest price, so momentum/volume-price strategies would false-fire on stale daily bars
	// (same gate as the near-realtime loop's BeforeOpenTrade). News attribution / D1 scoring still run;
	// only buy/watch signals are held back.
	// 集合竞价前（<9:25）不出交易信号，避免竞价漂移价触发买卖。
	if data.BeforeOpenTrade(e.nowTime()) {
		bullSignals = nil
		bearSignals = nil
	}

	// §NEWS-GATE（2026-11-12）信号层一票否决+通用系数（R9/R5）：D1<0 或板块强利空命中的
	// 个股买入信号在此**所有战法统一**拦截（改发利空拦截提醒），存留买入信号乘资讯系数。
	// 位置刻意在时段压制之后、分发/固化之前——两条消费链（dispatch/paper 与 Upsert）都吃过滤结果。
	// English: §NEWS-GATE unified buy veto + universal coefficient applied after the time-window
	// suppression, before dispatch and pinning, so every consumer sees the filtered set.
	{
		var gateAlerts []combat_agent.Signal
		bullSignals, gateAlerts = e.applyNewsGate(bullSignals, d1Scores)
		if len(gateAlerts) > 0 {
			e.syncMessages(nil, nil, gateAlerts, nil, e.snapshotQuotes())
		}
	}

	// §M9 轮首快照：本轮所有 sell_unified_mode 消费方（paperSignals 证据闸 / judgePaperLedgers /
	// 13e report 旧链出口）共用同一个值——轮中配置翻转（shadow→on）不再造成「本轮旧口径把出口
	// 关了、新口径裁决又没跑」的保护空窗。快照只在轮首读一次，消费方一律透传、禁止现读。
	// English: round-start snapshot of sell_unified_mode, threaded to every same-round consumer.
	roundSellMode := e.sellUnifiedModeEngine()

	// 主循环把可交易 buy 信号送入模拟盘撮合（龙头识别/涨停增强等仅在主循环产生的信号，
	// 近实时循环的 ScorePool 不含它们；watch/提醒不撮合，只做翻转去重防重复买入）。
	// English: the main loop feeds its tradeable buy signals into the paper fill (leader-ID / limit-up
	// enhancements only exist here — the near-realtime ScorePool excludes them); watch/alert signals are
	// skipped, and only non-Pass→Pass flips are emitted to avoid repeat buys.
	{
		// 筛选出纯买入信号 → 状态翻转去重 → 只把"新出现的买入"投给模拟盘。
		// English: the main loop feeds its tradeable buy signals into the paper fill (leader-ID / limit-up
		// enhancements only exist here — the near-realtime ScorePool excludes them); watch/alert signals are
		// skipped, and only non-Pass→Pass flips are emitted to avoid repeat buys.
		var buys []combat_agent.Signal
		for _, sig := range bullSignals {
			if sig.Action == "buy" {
				buys = append(buys, sig)
			}
		}
		if len(buys) > 0 {
			// §SIGNAL_CONTROLLER 主循环 live 分发：全量活跃买入信号送信号控制器裁定，
			// pass 私才 autoPlace 下单（消息与下单解耦：4102 的 syncMessages 照常记录并标注原因）。
			// prune=false——探针清理权归近实时全量喂入方，本方只推进（与旧 realBuyConfirmPass
			// 无 prune 的行为一致，防主循环子集喂入误清 5s 循环探针）。
			// English: main-loop live dispatch — controller-passed buys only; no pruning here.
			// §C6 风险池影子读数：只记录，不改变 RiskTier。
			e.riskPoolShadowReadout()
			// §C1-V2 概念库每日同步（异步；rules.concept.enabled=false 时零操作）。
			e.maybeSyncConcepts()
			// §EARLY-NEWS-ATTRIB（owner 2026-12-03）：早归因窗口只做归因/打分/落盘，
			// 不投实盘单、也不烧掉当日唯一影子读数行（留给 08:30 正式盘前轮）。
			// 与 qmt.enabled 硬闸是"与"关系，不是替代；非早窗口 ctx 无标记，行为逐字不变。
			if !EarlyAttrOf(ctx) {
				e.dispatchLiveSource(buys, e.snapshotQuotes(), false, time.Now(), true)
			}
			// §统一纪律·买入确认：主循环也喂全量活跃买入信号（非仅翻转），持续性确认由
			// 信号控制器 paper 通道在 registry 分发时统一裁定（旧 paper 内嵌状态机已删除）。
			e.paperSignals(buys, nil, e.snapshotQuotes(), roundSellMode)
		}
	}

	// 10-12 出信号结束
	_signalsT := time.Since(_stepSignals)
	// 12b 跟踪池收尾结束
	_trackerT := time.Since(_stepTracker)

	// 13. 持仓止盈/止损提醒（传入当轮打分表 + 利空板块信号：有反向信号才硬推止盈/止损）
	// §R4-6：行情优先走 5s 快照（批量），缺失持仓才逐票兜底单查。
	_stepAlerts := time.Now()
	// §DYN-SIZE P5：注入本轮市场态（两态止损偏移的输入）。与 5s 近实时轮同源同值——
	// 两处都走 regimeForAccount 的同一份快照，不会出现"主循环放宽、近实时收紧"的双口径。
	// §DYN-SIZE P6：主循环同样先落当日权益点（日级去重），保证账户级 MaxDrawdown 读数当天就绪。
	e.recordDailyEquitySnapshot()
	alertRegime := e.regimeForAccount(e.liveOwner())
	e.combatAgent.SetMarketStopContext(alertRegime.SizeCfg, alertRegime.IndexChangePct, alertRegime.IndexTrendBroken)
	// §多账号隔离（2026-11-11 owner「个人数据强相关的都要带 userid」）：提醒生产者只喂
	// **归属自己**的账本视图——成员账号（如 facai）手动账/report 行的减仓/止盈止损提醒
	// 不再泄进运营共享流。五个生产者（持仓提示/退出/情绪退潮/利空归因/风险档）统一换视图。
	viewRpt := e.rpt.ViewExcludingForeign(e.userID)
	alertSignals := e.combatAgent.CheckPositionAlerts(viewRpt, e.marketAPI, e.snapshotQuotes(), stockScores, bearHitCodes(sr))
	_alertsT := time.Since(_stepAlerts)

	// 13b. 战法退出引擎实时评估（移动止盈/分批止盈/尾盘强平/破位/超期 等卖点提醒，仅提醒不自动执行）。
	// 行情与日K复用本轮打分池数据（sr.MarketData），持仓由 HeldPositions 覆盖。
	// English: live wiring of the strategy exit engines (trailing stop / staged take-profit / intraday
	// close / breakdown / timeout…), reminder-only; reuses this round's scoring-pool quotes and daily bars.
	exitQuotes := make(map[string]*data.StockInfo, len(sr.MarketData))
	exitDayK := make(map[string][]data.KLine, len(sr.MarketData))
	for code, md := range sr.MarketData {
		if md == nil {
			continue
		}
		if md.Quote != nil && md.Quote.Price > 0 {
			exitQuotes[code] = md.Quote
		}
		if len(md.KLines) > 0 {
			exitDayK[code] = md.KLines
		}
	}
	alertSignals = append(alertSignals, e.combatAgent.CheckPositionsExits(viewRpt, exitQuotes, exitDayK, time.Now())...)

	// 13c. 情绪退潮/背离 → 对做多持仓整体减仓建议（仅提醒）。
	// English: when the emotion cycle turns to retreat/divergence, advise trimming all long positions.
	alertSignals = append(alertSignals, e.combatAgent.EmotionRetreatAlerts(viewRpt, exitQuotes, emotionPhase, time.Now())...)

	// 13c'. 利空归因持仓抛售提醒（E4）：做多持仓命中利空板块/利空个股 → 独立于价格止损提醒尽快抛售。
	// 使用 bearHitReasons 提供归因说明（板块名/上榜原因/关联新闻），让用户理解为何抛售。
	// English: E4 bearish-attribution sell alerts — long holdings hit by bearish sectors/stocks get an
	// independent "sell soon" reminder decoupled from price stops, with an attribution reason (sector
	// name / listing reason / linked news) explaining why.
	alertSignals = append(alertSignals, e.combatAgent.BearishAttributionAlerts(viewRpt, exitQuotes, bearHitReasons(sr), time.Now())...)

	// 13c''. §MARKET_RISK_GATE P5 系统性风险持仓提醒：由合成风险档（情绪+市场状态+宏观三源）驱动，对做多持仓
	// 产出「建议减仓」提醒（AlertType=系统性风险，SellAction 不命中 → 绝不自动卖出，仅进消息中心/展示）。
	// 与只看情绪的 13c EmotionRetreatAlerts 互补：交割日/CPI/熊市等情绪未转弱但风险已抬头的日子也会避险提醒。
	// English: P5 composite-tier held-position trim reminder — reminder only (never auto-sold), complementing
	// the emotion-only 13c by firing on delivery-day/CPI/bear-market risk even before the phase turns cold.
	_, _, _, riskTier, riskReasons := e.MarketEnvSnapshot()
	alertSignals = append(alertSignals, e.combatAgent.MarketRiskAlerts(viewRpt, exitQuotes, riskTier, riskReasons, time.Now())...)

	// 13d. 逐股卖点评估：对打分池全量个股（含未持仓的自选/跟踪股）评估利空D1/破位/派发/动量衰竭，
	// 命中即产出"卖点"提醒（仅提醒不自动执行）；消息中心按 code@卖点评估 稳定键去重，5s 循环同键刷新。
	// 仅做多（shortEnabled=false）时非持仓个股不评估、不发减仓/清仓提醒（非持仓无从减仓，纯噪音）；
	// 做多+做空（shortEnabled=true）时评估全打分池，级别徽标按卖出方向显示为"做空"。
	// English: per-stock sell-point assessment over the whole scoring pool (including watchlist/tracked
	// stocks not yet held) — bearish D1 / breakdown / distribution / momentum-exhaustion; reminder-only,
	// deduped in the message center by code@卖点评估, refreshed by the 5s loop on the same key. In
	// long-only mode non-held codes are skipped (no point trimming what you don't hold); in long+short
	// mode the whole pool is assessed and the level badge reads 做空 (sell direction).
	if len(sr.ScoringPool) > 0 {
		sellCodes := sr.ScoringPool
		if !e.ShortEnabled() {
			// §P1-2 多账号隔离 + §POOL-REAL（2026-12-15）：仅本账号的持仓参与卖出侧评估，
			// 持仓 = 手动账本（report.json）∪ 券商真仓（real_positions），见 heldWithRealPositions。
			// 只并真仓、不并自选：自选没持仓、无从减仓，评了纯噪音（该语义与改动前一致）。
			// English: holdings = manual ledger ∪ broker truth (watchlist codes stay out).
			sellCodes = e.heldWithRealPositions()
		}
		alertSignals = append(alertSignals, e.combatAgent.AssessSellSide(sellCodes, sr.MarketData, d1Scores, stockScores, e.ShortEnabled())...)
	}

	// 13e-pre. §SELLPOINT-UNIFY P3 模拟盘并轨：纸面双账（paper 引擎 + report 手动账本）每轮走
	// 与 live 同一卖出裁决内核（ChannelPaper 通道）。必须无条件每轮跑——观察窗窗长/结算栅格以
	// 真实时钟推进，不依附"本轮恰好有卖出信号"的撮合分发时机；shadow/on 的取舍在裁决层内部按
	// qmt.sell_unified_mode 判定（off=直接返回，shadow=只留痕，on=处置经唯一出口执行）。
	// English: P3 — the paper ledgers are judged every round (wall-clock windows), independent of
	// fill timing; the mode switch inside decides record-only vs execute.
	e.judgePaperLedgers(sellJudgeFeed{
		Scores:      stockScores,
		D1Scores:    d1Scores,
		BearReasons: bearHitReasons(sr),
		PoolQuotes:  exitQuotes,
		SnapQuotes:  e.snapshotQuotes(),
	}, roundSellMode)

	// 13e 卖出提醒自动执行（阶段1.1 全自动卖出）：把本轮 清仓/减仓/硬止盈/硬止损 告警
	// （combat_agent.SellAction 归一为 close/trim）送入模拟盘自动成交——清仓类全平、
	// 减仓类半仓（paper 引擎内每码每日一次去重）。仅提醒级（提示/关注/跌幅提醒）不动作。
	// 行情复用 exitQuotes（本轮打分池实时快照）。
	// English: auto-execute sell alerts (full-auto selling) — this round's 清仓/减仓/hard-TP/hard-SL
	// alerts (normalized to close/trim by combat_agent.SellAction) go straight into the paper engine:
	// close-type exits fully, trim-type halves (deduped once per code per day inside paper). Reminder-only
	// levels (提示/关注/跌幅提醒) never act. Quotes reuse exitQuotes (this round's live snapshot).
	{
		var sells []combat_agent.Signal
		for _, s := range alertSignals {
			if combat_agent.SellAction(s) != "" {
				sells = append(sells, s)
			}
		}
		// §SHORT-2 做空战法 sell 信号（持仓走弱）并入自动卖出：SellAction 已把做空战法 sell 归一为
		// close，这里一并送入 13e（纸面+report 账本自动平）；同时打实盘标记供 pushRealAdvice 消费。
		// English: §SHORT-2 — bear-tactic "sell" signals (weak holdings) join the auto-sell round:
		// SellAction normalizes them to "close", so they flow into paper/report exits; also stamp a
		// live mark that pushRealAdvice turns into a 止损-class advice for real holdings.
		for _, s := range bearSignals {
			if combat_agent.IsShortTactic(s.StrategyType) && s.Action == "sell" {
				sells = append(sells, s)
				e.markShortSell(s.Code, s.Strategy)
			}
		}
		if len(sells) > 0 {
			e.paperSignals(sells, nil, exitQuotes, roundSellMode)
			// FIX#15 report 账本（用户手动录入持仓）也自动执行卖出：close→LogExit 全平、
			// trim→SellLot 半仓（每码每日一次）。只处理 paper 引擎未持有的（避免双账簿重复卖）。
			// §SELLPOINT-UNIFY P3：mode=on 时 report 账本已由 13e-pre 的统一裁决处置
			//（judgePaperLedgers→judgeReportLedger），此旧链出口关闭，杜绝双写。
			// English: FIX#15 auto-execute sells on the report book (manually entered holdings) as well —
			// close→LogExit full exit, trim→SellLot half (once per code per day); only codes not held
			// by the paper engine are handled here to avoid double-selling both books. Under P3 on-mode
			// the report book is exited by the unified adjudicator instead, so this legacy exit is closed.
			// §M9：这里复用轮首快照 roundSellMode，不再现读配置——同一轮内口径必须一致。
			if roundSellMode != "on" {
				e.autoExitReportSells(sells, exitQuotes)
			}
		}
	}

	// 14. 聚合器更新看板
	_stepAgg := time.Now()
	// 本轮全部展示信号并入 5s 实时监控池，保证展示接口的现价/涨跌幅真实（信号股不在自选池时也能读到行情）
	e.syncSignalPool(bullSignals, bearSignals, alertSignals)
	// 固化当日信号：本轮做多/做空 Pass 信号按 code@strategy 覆盖写盘
	// English: pin today's signals — this round's long/short Passed signals overwrite the store per code@strategy.
	// 先为做多/做空信号补全真实 D1 事件信息（评分/负面拦截/LLM理由/事件标题），随信号一并固化展示
	// English: backfill real D1 event info onto long/short signals first so it rides along when pinned/displayed.
	enrichSignalsWithD1(bullSignals, d1Scores, newsBriefs)
	enrichSignalsWithD1(bearSignals, d1Scores, newsBriefs)
	if e.signalStore != nil {
		tradeSignals := append([]combat_agent.Signal{}, bullSignals...)
		tradeSignals = append(tradeSignals, bearSignals...)
		e.signalStore.Upsert(tradeSignals)
	}
	// 展示信号 = 当日固化信号 + 本轮信号（固化信号未被新一轮评分替换前持续显示）
	// English: displayed signals = pinned day signals + current round, so pinned signals stay visible
	// all day until replaced by a newer score.
	e.agg.Update(sr, verifiedBull, verifiedBear,
		mergeSignals(bullSignals, e.signalStore.List()), bearSignals, alertSignals, stockScores, e.rpt)
	// 14 看板更新结束
	_aggT := time.Since(_stepAgg)

	// 14b. 信号产生日志：逐条输出本轮生成的做多/做空/提醒信号（带日期时间戳，便于排障）
	for _, sig := range bullSignals {
		log.Printf("[engine] 产生信号 %s %s(%s) 方向=%s 操作=%s 置信=%.2f | %s",
			sig.Strategy, sig.Code, sig.Name, sig.Direction, sig.Action, sig.Confidence, sig.Reason)
	}
	for _, sig := range bearSignals {
		log.Printf("[engine] 产生信号 %s %s(%s) 方向=%s 操作=%s 置信=%.2f | %s",
			sig.Strategy, sig.Code, sig.Name, sig.Direction, sig.Action, sig.Confidence, sig.Reason)
	}
	for _, sig := range alertSignals {
		log.Printf("[engine] 产生信号 %s %s(%s) 方向=%s 操作=%s 置信=%.2f | %s",
			sig.Strategy, sig.Code, sig.Name, sig.Direction, sig.Action, sig.Confidence, sig.Reason)
	}

	// 8a/8b 打分持久化（与近实时循环同口径，当日最新分）
	e.scoreStore.Save(td, stockScores)

	// 14b. 交易信号/告警/持仓提示合并进消息中心（持久化），带 5s 快照行情（现价+涨跌幅）
	e.syncMessages(bullSignals, bearSignals, alertSignals, sr, e.snapshotQuotes())

	// 15. 调试数据
	e.captureDebug(rawNews, st0, events)

	// 15b. 信号批次快照：收拢本轮全部信号（做多/做空/提醒）供"信号日志"弹窗按批次复盘
	allSignals := make([]combat_agent.Signal, 0, len(bullSignals)+len(bearSignals)+len(alertSignals))
	allSignals = append(allSignals, bullSignals...)
	allSignals = append(allSignals, bearSignals...)
	allSignals = append(allSignals, alertSignals...)
	e.captureSignalRecords(len(rawNews), allSignals)

	// 16. SSE 广播通知前端（附信号摘要）
	// bull/bear 只统计可操作买入（Action=="buy"）信号：watch/brief 观察信号仍进消息中心与信号列表，
	// 但不计入浏览器通知数量，避免观察类信号频繁弹系统通知。
	// §修复 P2#23：按 code 去重后计数（同票多战法只算一只），与 /api/signals 列表去重口径一致，
	// 消除"toast 报 40+ 条但列表只有 21 条"的观感差异。
	// English: bull/bear count only actionable buy (Action=="buy") signals — watch/brief observations still
	// land in the message center and signal list, but aren't counted for browser notifications, so
	// watch-only signals don't spam the system notification. P2#23: dedup by code (a stock hit by several
	// strategies counts once), matching the /api/signals list so the toast number lines up with the list.
	_stepSSE := time.Now()
	if e.sse != nil && e.sse.Len() > 0 {
		payload := map[string]string{
			"type":   "scan",
			"status": "done",
			"bull":   fmt.Sprintf("%d", countUniqueBuyCodes(bullSignals, "buy")),
			"bear":   fmt.Sprintf("%d", countUniqueBuyCodes(bearSignals, "buy")),
			"alert":  fmt.Sprintf("%d", len(alertSignals)),
			"time":   time.Now().Format("15:04:05"),
		}
		if pool != nil {
			payload["zt_pool"] = fmt.Sprintf("%d", len(pool))
		}
		if emotionCfg != nil { // §E2 复用本轮 RLock 快照
			payload["emotion"] = data.DetectEmotionPhaseV2(pool, 0, 0, emotionCfg)
		}
		e.sse.Broadcast(payload)
	}
	_sseT := time.Since(_stepSSE)

	// 记录本轮分段耗时（供 e2e 实速模拟 + /api/debug 观测）
	e.mu.Lock()
	e.lastTiming = &RunTiming{
		Total: time.Since(t0),
		News:  pOut.timing, Evaluate: _evalT,
		HotRec:      _hotRecT,
		D1:          _d1T,
		PE:          _peT,
		Pool:        _poolT,
		Verify:      _verifyT,
		HotPool:     _hotPoolT,
		MergeSector: _mergeT,
		Signals:     _signalsT,
		Tracker:     _trackerT,
		Alerts:      _alertsT,
		Agg:         _aggT,
		SSE:         _sseT,
	}
	e.mu.Unlock()

	log.Printf("[engine] 流水线完成: %d条原始 → %d事件 → %d有效 (%v)",
		len(rawNews), len(events), len(valid), time.Since(t0))

	// 本轮无 LLM 分析原因的显式提示：新闻有但未产出有效事件时，一眼定位是"LLM失败"还是"被阈值过滤"
	if len(rawNews) > 0 {
		if st0.Err != nil {
			log.Printf("[engine] 本轮无LLM分析原因: Stage0失败(%v), 原始%d条全部归一般(仅展示)", st0.Err, len(rawNews))
		} else if len(events) == 0 {
			log.Printf("[engine] 本轮无LLM分析原因: Stage0成功但无事件产出(个股/板块/IPO来源全空, 或全被material初筛过滤)")
		} else if len(valid) == 0 {
			log.Printf("[engine] 本轮无有效事件原因: 共%d事件但均|score|<0.50 被阈值过滤", len(events))
		}
	}

	return sr
}

// ReanalyzeNews 手动 LLM 补推：强制重新拉取最近新闻（忽略 tracker 去重），
// 走 Stage0 归因分类 + Stage2 深度分析，落盘事件，供前端"补推"按钮触发。
// 适用场景：早盘/盘中 LLM 上游抖动导致 Stage0 失败、整批新闻被归"一般"未进 LLM。
// 返回统计（原始条数/个股/板块/IPO/一般/事件数），以便前端提示结果。
func (e *Engine) ReanalyzeNews() (map[string]int, error) {
	e.mu.RLock()
	na := e.newsAgent
	e.mu.RUnlock()
	if na == nil {
		return nil, fmt.Errorf("新闻代理未启动")
	}

	// 强制拉取（忽略历史去重，仅按本轮打重）
	raw := na.FetchForce()
	if len(raw) == 0 {
		log.Printf("[engine] 补推: 未拉到新闻")
		return map[string]int{"raw": 0}, nil
	}
	log.Printf("[engine] 补推: 强制拉取 %d 条新闻", len(raw))

	// Stage0 归因分类（失败时整批归一般并保留错误原因）
	st0 := na.Stage0(raw)
	if st0.Err != nil {
		log.Printf("[engine] 补推: Stage0失败, %d条归一般: %v", len(raw), st0.Err)
	}

	// 标题党校正
	for i, t := range st0.CorrectedTitle {
		if i >= 0 && i < len(raw) && t != "" {
			raw[i].Title = t
		}
	}

	// 收集事件：个股 → Stage2；板块 → material 初筛后 Stage2；IPO → 直构
	var events []newsagent.NewsEvent
	var failedNews []data.NewsItem
	// 个股类新闻：全部直接进 Stage2 归因（提取代码/板块/事件主体）。
	if len(st0.StockIdx) > 0 {
		evs, failed := na.Stage2(pickItems(raw, st0.StockIdx))
		events = append(events, evs...)
		failedNews = append(failedNews, failed...)
	}
	if len(st0.SectorIdx) > 0 {
		sectorItems := pickItems(raw, st0.SectorIdx)
		// 板块类新闻：material 标记为"有实质内容"的才保留并送 Stage2。
		var kept []int
		for j := range sectorItems {
			if st0.Material[st0.SectorIdx[j]] {
				kept = append(kept, j)
			}
		}
		if len(kept) > 0 {
			evs, failed := na.Stage2(pickItems(sectorItems, kept))
			events = append(events, evs...)
			failedNews = append(failedNews, failed...)
		}
	}
	if len(st0.IpoIdx) > 0 {
		events = append(events, na.BuildIPOFeedEvents(pickItems(raw, st0.IpoIdx))...)
	}
	events = append(events, na.BuildIPOEvents()...)

	// 落盘事件（供 /api/news 展示）
	na.SaveEvents(events)

	// 本轮补推的分阶段计数：既进日志便于事后排查，也原样返回给接口展示。
	stat := map[string]int{
		"raw":     len(raw),
		"stock":   len(st0.StockIdx),
		"sector":  len(st0.SectorIdx),
		"ipo":     len(st0.IpoIdx),
		"general": len(st0.GeneralIdx),
		"events":  len(events),
		"failed":  len(failedNews),
	}
	log.Printf("[engine] 补推完成: 原始%d 个股%d 板块%d IPO%d 一般%d 事件%d 未归因%d (err=%v)",
		stat["raw"], stat["stock"], stat["sector"], stat["ipo"], stat["general"], stat["events"], stat["failed"], st0.Err)
	return stat, nil
}

// TestAttribution 单条归因测试：传一条标题+正文摘要，直接走 Stage2 LLM 深度分析
// （含产业链价值传导推导 + 差分事件拆分），返回拆分后的 NewsEvent 供快速验证归因逻辑。
// 用于 B2 单条验证：如"诺基亚收购恩智浦一工厂 计划自产磷化铟半导体"应归因上游磷化铟厂商。
func (e *Engine) TestAttribution(title, digest string) ([]newsagent.NewsEvent, error) {
	e.mu.RLock()
	na := e.newsAgent
	e.mu.RUnlock()
	if na == nil {
		return nil, fmt.Errorf("新闻代理未启动")
	}
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("标题不能为空")
	}
	item := data.NewsItem{
		Title:    title,
		Content:  digest,
		Source:   "测试",
		Datetime: time.Now().Format("2006-01-02 15:04:05"),
	}
	events, _ := na.Stage2([]data.NewsItem{item})
	if len(events) == 0 {
		log.Printf("[engine] 单条归因测试: 无事件产出 (title=%s)", title[:min(len(title), 40)])
	}
	return events, nil
}

// refreshSectors 每轮拉取同花顺全量板块名单并喂给 scanner，保证 FindSectorsByNames 可命中真实板块。
func (e *Engine) refreshSectors() {
	e.mu.RLock()
	scanner, ths := e.scanner, e.ths
	e.mu.RUnlock()
	if scanner == nil || ths == nil {
		return
	}
	boards, err := ths.GetBoardList()
	if err != nil {
		log.Printf("[engine] 同花顺板块名单刷新失败: %v", err)
		return
	}
	scanner.Update(boards, 0, 0, 0)
	e.feedRPS(boards)
	// §D1 护栏2（板块归因目录点选）：把真实板块名单注入 LLM 层——Stage2 板块归因只能从该
	// 白名单逐字点选，禁止自由发明板块名（LLM 发明板块/偏移归因是 D1 误判的主要来源）。
	names := make([]string, 0, len(boards))
	for _, b := range boards {
		if b.Name != "" {
			names = append(names, b.Name)
		}
	}
	llm.SetSectorCatalog(names)
	// §D1 护栏4（生产侧前置）：刷新东财「板块名→BK代码」映射，供利空板块成分股做第二源验证。
	e.refreshEMBoardCodes()
	log.Printf("[engine] 板块名单刷新: %d 个 (一级行业+概念), 板块点选白名单已注入 LLM", len(boards))
}

// refreshEMBoardCodes §D1 护栏4：拉取东财板块列表并缓存「名称→BK代码」映射，
// 作为利空板块成分股双源验证的第二源入口（THS 881xxx 代码无法直接查东财，只认 BK）。
// 失败保留旧映射（归因不受影响，仅可能把 dual 降级为 single，方向安全）。
// （refreshEMBoardCodes caches EastMoney sector name→BK code for the dual-source constituent
// verification of bearish sectors; failures keep the previous map (tier can only downgrade to single).）
func (e *Engine) refreshEMBoardCodes() {
	e.mu.RLock()
	marketAPI := e.marketAPI
	e.mu.RUnlock()
	if marketAPI == nil {
		return
	}
	list, err := marketAPI.GetSectorList()
	if err != nil {
		log.Printf("[engine] 东财板块列表刷新失败(保留旧映射，双源验证可能降为 single): %v", err)
		return
	}
	m := make(map[string]string, len(list))
	for _, s := range list {
		if s.Name != "" && strings.HasPrefix(s.Code, "BK") {
			m[s.Name] = s.Code
		}
	}
	e.mu.Lock()
	e.emBoardCodes = m
	e.mu.Unlock()
}

// bearTierEntry §D1 护栏4：利空验证等级单条记录——等级（signalctl.BearVerified*）+ 盖章时刻（过期判据）。
type bearTierEntry struct {
	verified string
	at       time.Time
}

// bearTierTTL §D1 护栏4：验证等级新鲜度窗。主循环每轮刷新；流水线停摆或利空板块事件消退后，
// 旧等级超窗即失效（消费侧降回 single 只预警），防止拿几小时前的归因做即时硬清。
const bearTierTTL = 60 * time.Minute

// bearTierEMTopN §D1 护栏4：东财第二源成分名单拉取上限。放大到远超注入 topN，
// 避免两源排序不同导致交集近空、把真实双源成分误判为 single。
const bearTierEMTopN = 100

// feedRPS §修复 D3（2026-08-29）：按多个可得周期构造 RPS 近似值（此前 RPS20/RPS60 用同一
// 单日涨幅，等价无效）。可用字段：当日涨跌幅 ChangePct（短周期≈RPS20）、两日涨幅 Gain2d
// （中周期≈RPS60）。真实多周期（5/10/20/60/120/250）百分位仍需历史 K 线（Phase F 升级），
// 但至少让两个维度反映不同时间窗口，支撑 RPSRank 排序去伪。
func (e *Engine) feedRPS(boards []data.SectorInfo) {
	e.mu.RLock()
	sa := e.sectorAgent
	e.mu.RUnlock()
	if sa == nil || len(boards) == 0 {
		return
	}
	// br 板块行情行：代码 + 名称 + 当日/次日涨跌幅。
	type br struct { // 板块行情行：代码 + 名称 + 当日/次日涨跌幅
		code, name string
		d1, d2     float64
	}
	// 收集全部板块行情行（名称非空才计入），作为 RPS 排名基础数据。
	rows := make([]br, 0, len(boards))
	for _, b := range boards {
		if b.Name == "" {
			continue
		}
		rows = append(rows, br{code: b.Code, name: b.Name, d1: b.ChangePct, d2: b.Gain2d})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].d1 > rows[j].d1 })
	rps := make([]data.SectorRPS, 0, len(rows))
	for i, r := range rows {
		rank20 := 0.0
		if len(rows) > 1 {
			// 按当日涨幅排名线性映射 RPS20 近似值（第一名≈100，最后一名≈0）
			rank20 = 100 * (1 - float64(i)/float64(len(rows)-1))
		}
		// 中周期：用两日涨幅 Gain2d 重新排名（若全 0 退化为单日涨幅）
		rank60 := rank20
		if rows[0].d2 != 0 || rows[len(rows)-1].d2 != 0 {
			// 显式按 Gain2d 排名（避免与上面 d1 排序混淆）
			order := make([]int, len(rows))
			for k := range order {
				order[k] = k
			}
			sort.SliceStable(order, func(x, y int) bool { return rows[order[x]].d2 > rows[order[y]].d2 })
			pos := 0
			for k, idx := range order {
				if rows[idx].code == r.code {
					pos = k
					break
				}
			}
			if len(rows) > 1 {
				rank60 = 100 * (1 - float64(pos)/float64(len(rows)-1))
			}
		}
		rps = append(rps, data.SectorRPS{
			Code:  r.code,
			Name:  r.name,
			RPS20: rank20,
			RPS60: rank60,
		})
	}
	sa.FeedRPS(rps)
}

// verifySectorAttribution 板块验真回填：对 level=板块 且 |score|≥0.5 的事件，
// 用真实板块名单（FindSectorsByNames 精确命中）校验 Sectors，剔除 LLM 幻觉板块。
func (e *Engine) verifySectorAttribution(events []newsagent.NewsEvent) {
	e.mu.RLock()
	scanner := e.scanner
	e.mu.RUnlock()
	if scanner == nil {
		return
	}
	removed := 0
	for i := range events {
		ev := &events[i]
		if ev.Level != "板块" || absScore(ev.Score) < 0.5 || len(ev.Sectors) == 0 {
			continue
		}
		kept := make([]string, 0, len(ev.Sectors))
		for _, s := range ev.Sectors {
			if len(scanner.FindSectorsByNames([]string{s})) > 0 {
				kept = append(kept, s)
			}
		}
		if len(kept) != len(ev.Sectors) {
			removed += len(ev.Sectors) - len(kept)
			ev.Sectors = kept
		}
	}
	if removed > 0 {
		log.Printf("[engine] 板块验真回填: 剔除 %d 个非真实板块名", removed)
	}
}

// propagateSectorToStocks 板块→个股事件级传播：对命中真实板块的板块级事件，
// 取板块前 N 成分股注入 RelatedStocks（"名称(代码)"），并同步清洗 CleanedStocks，
// 使板块权重沿 事件→个股监测池(8a/8b) 传递。同一板块每轮只取一次成分股。
// N 由 sectorConstTopN（默认 20）决定，扩大覆盖以纳入更多同板块强势股。
// 遍历范围含直接板块 + 上游 + 下游板块，补足 LLM 未点名的产业链个股。
func (e *Engine) propagateSectorToStocks(events []newsagent.NewsEvent) {
	e.mu.RLock()
	scanner := e.scanner
	topN := e.sectorConstTopN
	e.mu.RUnlock()
	if scanner == nil {
		return
	}
	if topN <= 0 {
		topN = 20 // 未配置时的兜底默认值，保证每板块覆盖面稳定
	}

	// 第一遍：仅收集需要拉成分股的板块（串行、无网络 IO），按所属事件下标分组。
	// 同一板块每轮只取一次成分股，避免重复注入。
	// （Pass 1: collect which sectors need constituents, grouped by owning event index,
	// serially and without any network I/O. Each sector is fetched once per round.）
	type needFetch struct {
		evIdx   int    // 所属事件下标（events 切片）
		code    string // 板块代码
		name    string // 板块名（日志用/东财 BK 映射键）
		bearish bool   // §D1 护栏4：事件为利空——只有利空板块触发双源成分验证（判定等级供卖出硬清资格）
	}
	fetched := make(map[string]bool)
	var needs []needFetch
	for i := range events {
		ev := &events[i]
		if ev.Level != "板块" || absScore(ev.Score) < 0.5 {
			continue
		}
		// 利空判定：方向=利空或带符号分为负（chainScore 保证利空事件分数为负，两口径取并以防字段缺省）。
		isBear := ev.Direction == "利空" || ev.Score < 0
		// 汇总直接板块 + 上游 + 下游板块一并传播（上游/下游为空时 append 无副作用）。
		allSectors := append([]string{}, ev.Sectors...)
		allSectors = append(allSectors, ev.UpstreamSectors...)
		allSectors = append(allSectors, ev.DownstreamSectors...)
		for _, name := range allSectors {
			// 通过板块名反查代码；已排过队的不重复排队。
			si := e.sectorByName(name)
			if si == nil {
				continue
			}
			if fetched[si.Code] {
				continue
			}
			fetched[si.Code] = true
			needs = append(needs, needFetch{evIdx: i, code: si.Code, name: name, bearish: isBear})
		}
	}
	if len(needs) == 0 {
		return
	}

	// 第二遍：并发拉取成分股（有界 worker 池）。实际并发受各数据源限流器约束，
	// 不会打爆同花顺/东财；串行 N 板块 O(N×T) 因此压到 ~O(T)。
	// （Pass 2: fetch constituents concurrently with a bounded worker pool. Real concurrency is
	// capped by the per-source rate limiters, so THS/EastMoney are never hammered; the serial
	// O(N×T) cost over N sectors drops to ~O(T).）
	type result struct {
		code    string           // 板块代码（回传任务标识，串行注入按此对账）
		stocks  []data.StockInfo // 拉取到的板块成分股 topN（THS 优先、东财兜底）
		err     error            // 拉取失败原因（非 nil 时该板块本轮不注入，仅记日志）
		bearish bool             // §D1 护栏4：透传任务的利空标记（决定是否需要验证等级）
		thsSet  map[string]bool  // §D1 护栏4：同花顺成分股纯代码集合（仅利空板块填充）
		emSet   map[string]bool  // §D1 护栏4：东财成分股纯代码集合（仅利空板块填充；BK 映射缺失时为 nil）
	}
	// sectorFetchWorkers 板块行情并发拉取的工作协程数。
	const sectorFetchWorkers = 6
	// 有界 worker 池：jobs 分发、results 汇总，全部拉完再继续。
	jobs := make(chan needFetch)
	results := make(chan result, len(needs))
	var wg sync.WaitGroup
	for w := 0; w < sectorFetchWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for nf := range jobs {
				// 守卫按**单只票**收，而不是挂在 worker 顶部：worker 一旦带 panic 退出，
				// 剩下的 jobs 没人消费，投喂侧 `jobs <- nf` 会永久阻塞——那才是真正打死打分轮的形状
				// （scoreCycle 的 recover 救不了"阻塞"，只救"panic"）。少一份板块名单按既有 err 路径降级即可。
				func() {
					defer func() {
						if rec := recover(); rec != nil {
							log.Printf("[sector] 板块成分取数 panic %s(%s): %v\n%s", nf.code, nf.name, rec, debug.Stack())
						}
					}()
					r := result{code: nf.code, bearish: nf.bearish}
					if nf.bearish {
						// 利空板块：双源各取一份成分名单（注入列表 THS 优先/东财兜底，与旧口径一致），
						// 两份集合同时回传用于判定 双源(dual)/单源(single) 验证等级。
						r.stocks, r.thsSet, r.emSet, r.err = e.sectorConstituentsDual(nf.code, nf.name, topN)
					} else {
						r.stocks, r.err = e.sectorConstituents(nf.code, topN)
					}
					results <- r
				}()
			}
		}()
	}
	// 投喂全部任务后关 jobs，等待 worker 收尾再关 results。
	for _, nf := range needs {
		jobs <- nf
	}
	close(jobs)
	wg.Wait()
	close(results)

	// 第三遍：按板块代码暂存结果，再串行注入各自事件（避免并发写 events 切片）。
	// （Pass 3: stage results by sector code, then inject serially to avoid racing on events.）
	byCode := make(map[string]result, len(needs))
	// §D1 护栏5：本轮利空板块是否有「双源俱失」的取数失败——有则验证等级只做增量合并，
	// 保留失败板块旧条目（缺数据绝不判"无利空"、绝不把已验证的 dual 悄悄降格）。
	failedBear := false
	for r := range results {
		if r.err != nil {
			log.Printf("[engine] 板块成分股获取失败 %s: %v", r.code, r.err)
			if r.bearish {
				failedBear = true
				opslog.DayOnce("bear-tier-degrade:"+r.code, func() {
					opslog.Logf("news", "利空板块成分股双源均获取失败 %s，保留上次验证等级（数据缺失不否定利空，硬清资格按旧级）: %v", r.code, r.err)
				})
			}
			continue
		}
		byCode[r.code] = r
	}
	injected := 0
	for _, nf := range needs {
		ev := &events[nf.evIdx]
		r, ok := byCode[nf.code]
		if !ok {
			continue
		}
		stocks := r.stocks
		// 成分股注入事件相关股票列表（同名称/同标签去重）。
		added := 0
		for _, st := range stocks {
			label := fmt.Sprintf("%s(%s)", st.Name, st.Code)
			if strContains(ev.RelatedStocks, label) || strContains(ev.RelatedStocks, st.Name) {
				continue // 已注入过同名/同标签则跳过
			}
			ev.RelatedStocks = append(ev.RelatedStocks, label)
			added++
		}
		injected += added
		if added > 0 || len(ev.RelatedStocks) > 0 {
			ev.CleanedStocks = e.newsAgent.CleanStocks(ev.RelatedStocks)
		}
	}
	if injected > 0 {
		log.Printf("[engine] 板块→个股传播: 注入 %d 只成分股", injected)
	}

	// §D1 护栏4（生产侧）：按本轮利空板块计算成分股验证等级——
	// dual=同花顺∩东财双源名单均命中（唯一具备「触线+利空即时硬清」资格的来源），
	// single=仅单源命中（只预警）。护栏3 在此天然成立：能进入 byCode 的板块都经过
	// sectorByName/verifySectorAttribution 的真实板块验真，新题材未验真通道永远到不了 dual 集合。
	at := time.Now()
	newTier := make(map[string]bearTierEntry)
	for _, r := range byCode {
		if !r.bearish {
			continue
		}
		for code, tier := range classifyBearTier(r.thsSet, r.emSet) {
			newTier[code] = bearTierEntry{verified: tier, at: at}
		}
	}
	e.mu.Lock()
	e.bearTier = mergeBearTier(e.bearTier, newTier, failedBear)
	e.mu.Unlock()
}

// classifyBearTier §D1 护栏4（纯函数）：按双源命中集合给出 代码→验证等级——
// 两源交集=dual；仅任一源命中=single。emSet/thsSet 为 nil（该源不可用）时对应代码只能判 single。
// （classifyBearTier is a pure helper: intersection of the two source sets is dual,
// membership in a single source is single; a nil set (source unavailable) can only yield single.）
func classifyBearTier(thsSet, emSet map[string]bool) map[string]string {
	out := make(map[string]string, len(thsSet)+len(emSet))
	for code := range thsSet {
		if emSet[code] {
			out[code] = signalctl.BearVerifiedDual
		} else {
			out[code] = signalctl.BearVerifiedSingle
		}
	}
	for code := range emSet {
		if _, ok := out[code]; !ok {
			out[code] = signalctl.BearVerifiedSingle
		}
	}
	return out
}

// mergeBearTier §D1 护栏4/5（纯函数）：本轮算出的等级写回引擎——
// keepOld=false（全部利空板块取数成功）整表替换，事件消退的成分股等级自然出表；
// keepOld=true（存在双源俱失板块）保留旧表全部条目、仅覆盖本轮成功算出的——失败源不得把
// 已验证的 dual 悄悄降格（缺数据不否定利空，护栏5口径）。
// （mergeBearTier swaps the tier map in: full replace when every bearish sector fetched OK,
// otherwise old entries are kept and only freshly-computed codes are overwritten.）
func mergeBearTier(old, updated map[string]bearTierEntry, keepOld bool) map[string]bearTierEntry {
	if !keepOld {
		return updated
	}
	out := make(map[string]bearTierEntry, len(old)+len(updated))
	for k, v := range old {
		out[k] = v
	}
	for k, v := range updated {
		out[k] = v
	}
	return out
}

// sectorConstituents 获取板块成分股：同花顺优先（东财限流时的兜底源），失败/为空回退东财。
// THS 板块代码（881xxx/308xxx）与扫描器缓存一致，可直接调 GetBoardStocks。
// （sectorConstituents returns a sector's constituents: THS first (fallback source when
// EastMoney is throttled), EastMoney otherwise. THS board codes match the scanner cache.）
func (e *Engine) sectorConstituents(sectorCode string, topN int) ([]data.StockInfo, error) {
	e.mu.RLock()
	ths := e.ths
	marketAPI := e.marketAPI
	e.mu.RUnlock()
	if ths != nil {
		if list, err := ths.GetBoardStocks(sectorCode, topN); err == nil && len(list) > 0 {
			return list, nil
		}
	}
	return marketAPI.GetSectorStocks(sectorCode, topN)
}

// sectorConstituentsDual §D1 护栏4：利空板块成分股的双源拉取——同花顺（主源，代码与扫描器缓存一致）
// + 东财（经「板块名→BK代码」映射的第二源；映射缺失=东财无此板块，只能算单源）。
// 返回：注入列表（THS 优先、东财兜底，与旧口径一致）+ 两源各自的纯代码命中集合（判 dual/single 用）。
// 仅当两源同时失败才回传 err（调用方保留旧等级并按护栏5告警）。
// （sectorConstituentsDual fetches a bearish sector's constituents from BOTH THS and EastMoney
// (via name→BK mapping); returns injection list plus per-source code sets for tier classification.
// Error only when both sources fail — the caller keeps the previous tier (§八 guardrail 5).）
func (e *Engine) sectorConstituentsDual(sectorCode, sectorName string, topN int) ([]data.StockInfo, map[string]bool, map[string]bool, error) {
	e.mu.RLock()
	ths := e.ths
	marketAPI := e.marketAPI
	emCode := e.emBoardCodes[sectorName] // 东财 BK 代码；未命中映射=东财无同名板块，第二源视为不可用
	e.mu.RUnlock()

	var thsList []data.StockInfo
	var thsSet map[string]bool
	var thsErr error
	if ths != nil {
		thsList, thsErr = ths.GetBoardStocks(sectorCode, topN)
		if thsErr == nil && len(thsList) > 0 {
			thsSet = stockCodeSet(thsList)
		}
	}
	// 东财第二源名单放大拉取（bearTierEMTopN）：两源排序不同，只取 topN 会让真双源成分误判 single。
	var emList []data.StockInfo
	var emSet map[string]bool
	var emErr error
	if marketAPI != nil && emCode != "" {
		emList, emErr = marketAPI.GetSectorStocks(emCode, bearTierEMTopN)
		if emErr == nil && len(emList) > 0 {
			emSet = stockCodeSet(emList)
		} else if emErr == nil {
			emErr = fmt.Errorf("东财成分股为空 (%s)", emCode)
		}
	} else if marketAPI != nil {
		emErr = fmt.Errorf("东财板块名未命中BK映射(%s)", sectorName)
	} else {
		emErr = fmt.Errorf("行情接口未装配")
	}
	if ths == nil {
		thsErr = fmt.Errorf("同花顺客户端未装配")
	}
	if thsSet == nil && thsErr == nil {
		thsErr = fmt.Errorf("同花顺成分股为空 (%s)", sectorCode) // 空名单等同失败，保证双失错误信息完整
	}

	switch {
	case thsSet != nil:
		return thsList, thsSet, emSet, nil // 主源命中（emSet 可为 nil=东财缺失，只判 single）
	case emSet != nil:
		return emList, nil, emSet, nil // THS 失败，东财兜底注入（无交集可言，全判 single）
	}
	return nil, nil, nil, fmt.Errorf("双源成分股均失败: ths=%v em=%v", thsErr, emErr)
}

// stockCodeSet 把成分股列表转为纯 6 位代码集合（双源交集判定口径；THS/东财返回均为 6 位码，防御性去后缀）。
func stockCodeSet(list []data.StockInfo) map[string]bool {
	set := make(map[string]bool, len(list))
	for _, st := range list {
		if c := pureTsCode(st.Code); c != "" {
			set[c] = true
		}
	}
	return set
}

// bearTierFor §D1 护栏4（消费侧）：查某股的利空验证等级。无记录/等级为空/超 TTL 一律按 single——
// 缺数据只失去「触线即时硬清」资格（降回预警/窗结算），绝不误判为"无利空"（护栏5口径）。
// （bearTierFor looks up a code's bearish verification tier; missing or stale entries degrade to
// single (warn-only), never to "no bearish" — guardrail 5 semantics.）
func (e *Engine) bearTierFor(pureCode string) string {
	e.mu.RLock()
	entry, ok := e.bearTier[pureCode]
	e.mu.RUnlock()
	if !ok || entry.verified == "" {
		return signalctl.BearVerifiedSingle
	}
	if time.Since(entry.at) > bearTierTTL {
		return signalctl.BearVerifiedSingle // 超龄等级不再给硬清资格
	}
	return entry.verified
}

// sectorByName 精确匹配板块名称返回 SectorInfo，未命中返回 nil。
func (e *Engine) sectorByName(name string) *data.SectorInfo {
	if e.scanner == nil {
		return nil
	}
	// FindSectorsByNames 已含精确+包含匹配，直接取首个命中（板块名噪声也能落到真实板块）
	infos := e.scanner.FindSectorsByNames([]string{name})
	if len(infos) > 0 {
		return &infos[0]
	}
	return nil
}
