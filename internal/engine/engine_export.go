package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/server"
	"quant-trading-v2/internal/signalarchive"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	factorstrat "quant-trading-v2/internal/strategies/factor"
	patternstrat "quant-trading-v2/internal/strategies/pattern"
	"quant-trading-v2/internal/strategy_engine"
	"quant-trading-v2/internal/trading"
)

// recordLLMDegrade 累计一次 LLM 降级事件并打出结构化告警（原因 + 影响条数 + 累计次数）。
// 用于 sector 解码/归因或 D1 评分因 LLM 故障而默认中性占位时，保证日志可见、便于运维发现 LLM 异常。
// （recordLLMDegrade records one LLM-degradation event and logs a structured alert (reason + affected count
// + cumulative count), used when sector decode/attribution or D1 scoring silently falls back to neutral due
// to LLM failure, keeping it visible to operators.）
func (e *Engine) recordLLMDegrade(reason string, affected int) {
	n := atomic.AddInt64(&llmDegradeCount, 1)
	metrics.LLMDegraded() // §R4-9 LLM 降级计数进指标面
	log.Printf("[engine][LLM降级#%d] %s, 影响条数=%d", n, reason, affected)
}

// LastD1Scores 返回主循环最近一轮 D1 评分结果（副本），含 RetryPending 标记，
// 供 e2e/诊断断言"LLM 失败不兜底、走重试队列"语义。
// English: returns a copy of the main loop's latest D1 scores (incl. RetryPending), for e2e/diagnostic
// assertions of the "no LLM fallback, via retry queue" semantics.
func (e *Engine) LastD1Scores() map[string]combat_agent.D1Score {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string]combat_agent.D1Score, len(e.lastD1Scores))
	for code, d := range e.lastD1Scores {
		out[code] = d
	}
	return out
}

// D1RetryQueueCodes 返回当前 D1 LLM 重试队列中的个股代码（副本），
// 供 e2e 断言失败股确实并入重试队列。
// English: returns a copy of the current D1 LLM retry-queue codes, for e2e assertions that failed stocks
// actually joined the retry queue.
func (e *Engine) D1RetryQueueCodes() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, 0, len(e.d1RetryQueue))
	for code := range e.d1RetryQueue {
		out = append(out, code)
	}
	return out
}

// SetEmotionConfig 设置情绪周期阈值（线程安全），并把 C5 禁止开仓阶段列表同步给战法代理。
// English: sets the emotion-cycle thresholds (thread-safe) and pushes the C5 block-buy phases to the
// combat agent.
func (e *Engine) SetEmotionConfig(cfg *config.EmotionConfig) {
	e.mu.Lock()
	e.emotionCfg = cfg
	e.mu.Unlock()
	if e.combatAgent != nil && cfg != nil {
		e.combatAgent.SetEmotionBlockPhases(cfg.BlockBuyPhases)
	}
}

// SetSectorConstituentTopN 设置板块→个股传播每板块纳入的成分股数量（>0 时生效）。
// English: sets the per-sector constituent count for sector→stock propagation (effective when >0).
func (e *Engine) SetSectorConstituentTopN(n int) {
	e.mu.Lock()
	if n > 0 {
		e.sectorConstTopN = n
	}
	e.mu.Unlock()
}

// SetSectorMap 装配 §FLOW-SECTOR-JOIN 的逐票板块连接键（生产恒非 nil，单测可留空）。
//
// 为什么它是一个独立缝而不是复用 industryFn：industryFn 的口径是**证监会门类**
// （供集中度桶），与 sector_delta 的键（东财板块名）交集为空 —— 拿它当连接键会得到
// "看起来接上了、命中率恒 0"。连接键只认生产者产出的 sector_map。
// English: installs the per-stock sector join key (code -> EastMoney board name); nil = abstain.
func (e *Engine) SetSectorMap(c *data.SectorMapCache) {
	e.mu.Lock()
	e.sectorMap = c
	e.mu.Unlock()
}

// SetD1MaxRetries 设置 D1 评分 LLM 调用的轮询重试次数（含首次）。n<=0 使用默认2（§S5）。
func (e *Engine) SetD1MaxRetries(n int) {
	e.mu.Lock()
	e.d1MaxRetries = n
	e.mu.Unlock()
}

// SetD1MaxTokens 设置 D1 评分 LLM 单次调用的推理长度上限（§信号速度 S3）。n<=0 使用默认2048。
// English: SetD1MaxTokens sets the per-call reasoning-length cap for D1 scoring (§speed S3); n<=0 uses 2048.
func (e *Engine) SetD1MaxTokens(n int) {
	e.mu.Lock()
	e.d1MaxTokens = n
	e.mu.Unlock()
}

// TrimAfterHoursIfDue 盘后内存释放：非活跃时段（盘后/休市）按节流间隔执行
// runtime.GC()+debug.FreeOSMemory()，把常驻 Go 堆/缓存归还 OS。
// 服务器物理内存仅 1.6GiB：quant 常驻服务盘后只展示数据快照、不跑全量性能，
// 主动释放内存让给盘后 research 夜间作业，避免两者叠加触发 global_oom。
// 由 main 的 5s 打分调度每轮调用；盘中（活跃时段）不触发，不影响性能。
// English: after-hours memory trim — outside active sessions, periodically runs
// runtime.GC()+debug.FreeOSMemory() (throttled) to return the resident Go heap/cache to the OS.
// The 1.6GiB box can't afford quant + the nightly research job simultaneously; after hours the
// engine only serves data snapshots, so it gives memory back to research. Called by the 5s scoring
// dispatcher each round; never runs during active trading sessions.
func (e *Engine) TrimAfterHoursIfDue(now time.Time) {
	if e.cfgMgr == nil {
		return
	}
	rc := e.cfgMgr.Get().Runtime // §0925EVE-D1：全局 rules 快照经加锁访问器取得（原字段裸读与 Watch/Load 发布竞态）
	// 仅盘后且开关开启时执行；交易时段内不触发。
	if !rc.TrimAfterHours || data.IsActiveSession(now) {
		return
	}
	interval := time.Duration(rc.TrimIntervalMin) * time.Minute
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	// 节流：距上次释放不足 interval 则跳过（默认 15 分钟）。
	e.mu.Lock()
	due := now.Sub(e.lastTrim) >= interval
	if due {
		e.lastTrim = now
	}
	e.mu.Unlock()
	if !due {
		return
	}
	// 主动触发 GC 并归还空闲内存给 OS（长驻进程防内存膨胀）。
	runtime.GC()
	debug.FreeOSMemory()
	log.Printf("[engine] 盘后内存释放完成 (trim_after_hours, 节流 %v)", interval)
}

// ReloadFactorRules 从战法库 applied_factors.json 重载全部启用规则并注入因子 runner（热生效）。
// 战法库启用/禁用/删除/审批后由 server 调用，无需重启。
// §0929LIB-WATCH：error 透传（库读失败由调用方决定告警与是否推进版本戳）；
// 引擎没有战法代理时返回 nil——那是"该引擎不跑战法库"的正常态，不是失败（避免轮询误告警风暴）。
// English: reloads the factor library and forwards the load error; a nil agent means this engine
// simply doesn't consume the library, which is not a failure.
func (e *Engine) ReloadFactorRules(dataDir string) error {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		return ca.ReloadFactorRules(dataDir)
	}
	return nil
}

// FactorStats 返回因子 runner 的各规则运行统计（效果监测）。
// English: returns per-rule run stats of the factor runner (effectiveness monitoring).
func (e *Engine) FactorStats() []factorstrat.ActiveRule {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		return ca.FactorStats()
	}
	return nil
}

// RecordFactorForwardReturn 记录某条因子规则一条触发股的 Horizon 日前向收益（效果监测）。
// English: records a rule's Horizon-day forward return for one triggered stock (effectiveness monitoring).
func (e *Engine) RecordFactorForwardReturn(ruleID string, ret float64) {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		ca.RecordFactorForwardReturn(ruleID, ret)
	}
}

// ReloadPatternRules 从形态战法库 applied_patterns.json 重载全部启用规则并注入形态 runner（热生效）。
// §0929LIB-WATCH：error 透传，判定口径与因子腿一致。
// English: reloads the pattern library and forwards the load error.
func (e *Engine) ReloadPatternRules(dataDir string) error {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		return ca.ReloadPatternRules(dataDir)
	}
	return nil
}

// PatternStats 返回形态 runner 的各规则运行统计（效果监测）。
// English: returns per-rule run stats of the pattern runner (effectiveness monitoring).
func (e *Engine) PatternStats() []patternstrat.ActivePattern {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		return ca.PatternStats()
	}
	return nil
}

// RecordPatternForwardReturn 记录某条形态规则一条触发股的 Horizon 日前向收益（效果监测）。
// English: records a pattern rule's Horizon-day forward return for one triggered stock (monitoring).
func (e *Engine) RecordPatternForwardReturn(ruleID string, ret float64) {
	e.mu.RLock()
	ca := e.combatAgent
	e.mu.RUnlock()
	if ca != nil {
		ca.RecordPatternForwardReturn(ruleID, ret)
	}
}

// stageRecordFile Stage 记录磁盘持久化结构（按交易日分桶）。
type stageRecordFile struct {
	TradingDay string                `json:"trading_day"` // 交易日
	Records    []newsagent.DebugInfo `json:"records"`     // Stage 调试记录
}

// hotRecordFile 热点板块记录磁盘持久化结构（按交易日分桶）。
type hotRecordFile struct {
	TradingDay string           `json:"trading_day"` // 交易日
	Records    []data.HotRecord `json:"records"`     // 热点板块记录
}

// signalRecordFile 信号批次记录磁盘持久化结构（按交易日分桶）。
type signalRecordFile struct {
	TradingDay string                   `json:"trading_day"` // 交易日
	Records    []combat_agent.SignalLog `json:"records"`     // 信号批次记录
}

// New 创建顶层编排引擎。
// New 组装量化引擎主实例：注入行情/新闻/战法/板块/对抗等各子系统与展示聚合器，
// 并按 dataDir 初始化各持久化文件路径（dataDir 为空时不落盘，纯内存模式）。
func New(
	marketAPI *data.MarketAPI,
	newsAgent *newsagent.Agent,
	strategy *strategy_engine.Engine,
	sectorAgent *sector_agent.Agent,
	combatAgent *combat_agent.Agent,
	agg *display.Aggregator,
	rpt *report.Report,
	stockTracker *data.StockTracker,
	wlMgr *data.WatchlistManager,
	sse *server.SSEBroker,
	llmClient *llm.Client,
	ths *data.THSClient,
	dataDir string,
) *Engine {
	// 根据 dataDir 计算各持久化文件路径（dataDir 为空时不落盘，纯内存模式）
	stageRecPath := ""
	msgPath := ""
	scoreRecPath := ""
	fastScoreRecPath := ""
	// dataDir 非空时按各持久化文件名拼接落盘路径（纯内存模式下留空禁用落盘）。
	if dataDir != "" {
		stageRecPath = filepath.Join(dataDir, "stage_records.json")
		msgPath = filepath.Join(dataDir, "messages.json")
		scoreRecPath = filepath.Join(dataDir, "scores.json")
		fastScoreRecPath = filepath.Join(dataDir, "scores_fast.json")
	}
	consultPath := ""
	if dataDir != "" {
		consultPath = filepath.Join(dataDir, "consult_history.json")
	}
	confrontPath := ""
	if dataDir != "" {
		confrontPath = filepath.Join(dataDir, "confrontation.json")
	}
	hotRecPath := ""
	signalRecPath := ""
	signalArchiveDir := ""
	signalStorePath := ""
	macroCalCachePath := "" // §MARKET_RISK_GATE P6 日历校准落盘缓存（dataDir 空则禁用）
	// §M10/§M11（2026-09-22 修复批）：paper 移动止盈锚点文件与停机买单队列文件，
	// 均落在账号数据目录下（per-acctDir 装配天然按账号隔离；dataDir 空=纯内存禁用）。
	paperAnchorPath := ""
	buyQueuePath := ""
	newsGatePath := ""     // §NEWS-GATE news_gate_today.json 落盘路径（dataDir 空=纯内存禁用）
	anchorShadowPath := "" // §ANCHOR-FIRST 影子对照表落盘路径（dataDir 空=禁用文件、只打日志）
	evoStoreDir := ""      // §SIZING-EVO 影子库目录（dataDir 空=纯内存禁用）
	if dataDir != "" {
		hotRecPath = filepath.Join(dataDir, "hot_records.json")
		signalRecPath = filepath.Join(dataDir, "signal_records.json")
		signalArchiveDir = filepath.Join(dataDir, "signal_records_archive")
		signalStorePath = filepath.Join(dataDir, "signals_today.json")
		macroCalCachePath = filepath.Join(dataDir, "macro_calendar_cache.json")
		paperAnchorPath = filepath.Join(dataDir, "paper_sell_anchors.json")
		buyQueuePath = filepath.Join(dataDir, "buy_queue_pending.json")
		anchorShadowPath = filepath.Join(dataDir, "anchor_shadow.json") // §ANCHOR-FIRST W2 影子对照表
		evoStoreDir = filepath.Join(dataDir, "sizing_evo")              // §SIZING-EVO 影子库
		newsGatePath = filepath.Join(dataDir, "news_gate_today.json")   // §NEWS-GATE 2026-11-12 烘焙真源
	}
	// 组装引擎结构体：注入各数据源依赖 + 预加载历史持久化文件 + 初始化空容器。
	e := &Engine{
		// §DYN-T 三件 T 专用状态在构造期就建好：账本缺位时日内回转必须"不开腿"而不是"少一道校验"，
		// 靠 nil 兜底会让某条路径静默失去候选 B 判定（最危险的失败模式是"看起来在跑，其实没数"）。
		tSignals:          newTSigLedger(),
		tMinuteCache:      newTMinuteCache(),
		tVolCache:         newTVolCache(),
		tSellVerdicts:     map[string]time.Time{},
		marketAPI:         marketAPI,
		newsAgent:         newsAgent,
		strategy:          strategy,
		sectorAgent:       sectorAgent,
		combatAgent:       combatAgent,
		agg:               agg,
		rpt:               rpt,
		stockTracker:      stockTracker,
		wlMgr:             wlMgr,
		sse:               sse,
		llmClient:         llmClient,
		ths:               ths,
		longEnabled:       true,
		shortEnabled:      false,
		stageRecords:      loadStageRecords(stageRecPath),
		stageRecPath:      stageRecPath,
		signalRecords:     loadSignalRecords(signalRecPath),
		signalRecPath:     signalRecPath,
		signalArchiveDir:  signalArchiveDir,
		signalStore:       newSignalStore(signalStorePath),
		storeDay:          data.TradingDayDate(cntime.Now()), // 启动日即视为已加载日（新库只装当日），跨日才触发滚动清空
		msgStore:          data.NewMessageStore(msgPath),
		consultStore:      data.NewConsultStore(consultPath),
		consultByUser:     make(map[string]*data.ConsultStore),
		confrontStore:     data.NewConfrontationStore(confrontPath),
		hotRecords:        loadHotRecords(hotRecPath),
		hotRecPath:        hotRecPath,
		macroCalCachePath: macroCalCachePath,
		sectorEventTimes:  make(map[string]time.Time),
		sectorConstTopN:   20,
		auctionStrengths:  make(map[string]float64),
		scoreStore:        newScoreStore(scoreRecPath),
		fastScoreStore:    newScoreStore(fastScoreRecPath),
		prevPass:          make(map[string]map[string]bool),
		sigCtl:            signalctl.New(),
		liveDecisions:     make(map[string]signalctl.Decision),
		prevBullBuy:       make(map[string]map[string]bool),
		lastD1Scores:      make(map[string]combat_agent.D1Score),
		d1ScoredSig:       make(map[string]string),
		d1RetryQueue:      make(map[string]bool),
		factorMon:         newFactorMonitor(dataDir, 5),
		paperAnchorPath:   paperAnchorPath,  // §M10 paper 移动止盈锚点文件（空=纯内存不落盘）
		buyQueuePath:      buyQueuePath,     // §M11 停机买单队列落盘路径（空=禁用）
		anchorShadowPath:  anchorShadowPath, // §ANCHOR-FIRST W2 影子对照表（空=不落盘，日志照打）
		evoStoreDir:       evoStoreDir,      // §SIZING-EVO 影子库目录（空=纯内存禁用）
		newsGatePath:      newsGatePath,     // §NEWS-GATE 烘焙真源落盘路径（空=纯内存禁用）
		newsGatePrevD1:    make(map[string]float64),
		newsGateStrikes:   make(map[string]int),
		newsGateStrikeDir: make(map[string]string),
		dataDir:           dataDir,
		sideFlow:          newSideFlowState(),
		sideState: signalctl.SidePolicyState{Mode: signalctl.SidePolicyLegacy, AllowNew: true, AllowAdd: true,
			TargetMultiplier: 1, LeftWeight: 1, RightWeight: 1, Reason: "side_policy_disabled"},
	}
	if dataDir != "" {
		e.sideLatestPath = filepath.Join(dataDir, "side_policy_latest.json")
		e.sideUrgentReqPath = filepath.Join(dataDir, "side_policy_urgent.req")
		// §A7：根级真源/租约/加急脏表的路径（dataDir 是 accounts/<uid> 时自动上溯两级）。
		e.marketSidePaths(dataDir)
		// §SIDE-FLOW-PERSIST 2026-11-30：当日采样状态（桶/上午锚/13:00 latch/替补粘滞位）
		// 落盘并在启动时恢复。跨日或损坏的文件整份忽略（回到今天的从零攒桶行为），
		// 所以删掉这个文件永远是安全操作，旧二进制也不认识它（向后兼容）。
		e.sideFlowPath = filepath.Join(dataDir, "side_flow_state.json")
		if st, note := restoreSideFlowState(e.sideFlowPath, cntime.Now()); note != "" {
			e.sideFlow = st
			log.Printf("[engine] §SIDE-FLOW-PERSIST 恢复当日采样状态 %s", note)
		}
	}
	// §D-2（GAP_VERIFY_20260917_PM）裁定留痕落盘：JSONL 按日轮转 + 启动回灌当日环，
	// quant 重启不再丢"为何没成交"的拦截原因。dataDir 空（纯内存测试路径）自动跳过；
	// 绑定失败仅日志——审计是旁路观测面，绝不阻断引擎主装配。
	if dataDir != "" {
		if err := e.sigCtl.AttachAudit(filepath.Join(dataDir, "verdicts")); err != nil {
			log.Printf("[engine] 裁定留痕落盘绑定失败（降级纯内存环）: %v", err)
		}
	}
	// §FLOW-MONEY（2026-11-19）：逐票板块资金流 delta 注入缝——个股按行业名查引擎的当日板块
	// 缓存（fillFlowMoney 60s TTL 刷新）。板块腿是逐票维度，大盘/量比两腿走 Regime 全局值。
	e.sigCtl.SetSectorDeltaFn(e.sectorDeltaFor)
	// §SECTOR-FACTOR（2026-12-08）：逐票板块四象限 state 注入缝。只吃离散 state，
	// 与上面的资金流腿**不同 Meta 键**（混键会让 flow_blend 跨层重复计入）。
	// English: per-code sector-quadrant state hook; separate Meta key from the flow leg.
	e.sigCtl.SetSectorQuadrantDeltaFn(e.sectorQuadrantDeltaFor)
	e.syncMessages(nil, nil, nil, nil, nil) // 首次同步：把历史持仓/止盈止损提示并入消息中心（First sync: merge historical holdings/profit-loss notices into the message center）
	// 启动时回填上次持久化的 8a/8b 打分与当日固化信号（重启后前端立即可见）
	// English: on startup, backfill the last persisted 8a/8b scores and the day's pinned signals so the
	// frontend shows them immediately after a restart.
	loadedScores := e.scoreStore.Load()
	if persisted := e.signalStore.List(); len(persisted) > 0 || len(loadedScores) > 0 {
		e.agg.UpdateFast(loadedScores, persisted, e.rpt)
	}
	return e
}

// persistStageRecords 将当日 Stage 记录写入磁盘。
func (e *Engine) persistStageRecords() {
	if e.stageRecPath == "" {
		return
	}
	// §E6 RLock 内值级快照：此前只拷切片头，锁外 Marshal 遍历与写方共享的底层数组（一触即溃模式）
	e.mu.RLock()
	recs := make([]newsagent.DebugInfo, len(e.stageRecords))
	copy(recs, e.stageRecords)
	e.mu.RUnlock()
	f := stageRecordFile{TradingDay: data.TradingDayDate(cntime.Now()), Records: recs}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		log.Printf("[engine] stage_records 序列化失败: %v", err)
		return
	}
	mustAtomicWrite("stage_records", e.stageRecPath, raw)
}

// GetStageRecords 返回当日全量 Stage 轮次记录（供复盘 / 策略侧实时调取）。
func (e *Engine) GetStageRecords() []newsagent.DebugInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]newsagent.DebugInfo, len(e.stageRecords))
	copy(out, e.stageRecords)
	return out
}

// loadSignalRecords 从磁盘加载当日信号批次记录；跨交易日自动重置。
func loadSignalRecords(path string) []combat_agent.SignalLog {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f signalRecordFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("[engine] signal_records 解析失败: %v", err)
		return nil
	}
	if f.TradingDay != data.TradingDayDate(cntime.Now()) {
		return nil
	}
	return f.Records
}

// persistSignalRecords 将当日信号批次记录写入磁盘。
func (e *Engine) persistSignalRecords() {
	if e.signalRecPath == "" {
		return
	}
	// §E6 同上：值级快照
	e.mu.RLock()
	recsSig := make([]combat_agent.SignalLog, len(e.signalRecords))
	copy(recsSig, e.signalRecords)
	e.mu.RUnlock()
	day := data.TradingDayDate(cntime.Now())
	f := signalRecordFile{TradingDay: day, Records: recsSig}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		log.Printf("[engine] signal_records 序列化失败: %v", err)
		return
	}
	mustAtomicWrite("signal_records", e.signalRecPath, raw)
	// 同一份全量快照另写按天归档：当日文件跨日失效，跨天复盘只能靠它（台账 2026-10-15 第三条）。
	// 写失败由 signalarchive 内部记日志，不影响上面的当日主文件。
	signalarchive.Write(e.signalArchiveDir, day, recsSig, signalarchive.DefaultKeepDays)
}

// GetSignalLogs 返回当日全量信号批次记录（供前端"信号日志"弹窗按批次展示）。
func (e *Engine) GetSignalLogs() []combat_agent.SignalLog {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]combat_agent.SignalLog, len(e.signalRecords))
	copy(out, e.signalRecords)
	return out
}

// GetSignalLogsRange 返回最近 days 个交易日（含当日）的信号批次，时间升序。
// 当日批次以内存为准；更早日期从 signal_records_archive 读取。days<=1 等价 GetSignalLogs。
// English: returns the last `days` trading days of signal batches (today from memory, prior days
// from the per-day archive), ascending by time.
func (e *Engine) GetSignalLogsRange(days int) []combat_agent.SignalLog {
	if days <= 1 {
		return e.GetSignalLogs()
	}
	e.mu.RLock()
	current := make([]combat_agent.SignalLog, len(e.signalRecords))
	copy(current, e.signalRecords)
	dir := e.signalArchiveDir
	e.mu.RUnlock()
	return signalarchive.ReadRange(dir, current, days, data.TradingDayDate(cntime.Now()))
}

// captureSignalRecords 收集本轮全部信号为一条批次快照，固化到当日信号记录。
// §REQ-20260902：LLM/战法近实时后轮次大幅增加，改为保留全天、不再截断 20 条；
// 空批次（无任何信号，无实际内容）直接不落库，前端也不再出现「0 信号」的空轮次。
// English: keeps the whole trading day of signal batches instead of the old 20-round cap
// (near-realtime rounds multiply the volume); batches with no signals are dropped entirely
// so the log UI never shows empty rounds.
func (e *Engine) captureSignalRecords(rawCount int, signals []combat_agent.Signal) {
	if len(signals) == 0 {
		return // 无信号批次不入日志，避免空轮次刷屏
	}
	e.mu.Lock()
	rec := combat_agent.SignalLog{
		ProcessTime: time.Now(),
		RawCount:    rawCount,
		Signals:     make([]combat_agent.Signal, len(signals)),
	}
	copy(rec.Signals, signals) // 深拷贝，避免外部修改影响历史快照
	e.signalRecords = append(e.signalRecords, rec)
	e.mu.Unlock()
	e.persistSignalRecords()
}

// RolloverDayStores 交易日切巡查：跨 00:00 清空当日固化信号库与信号批次记录，
// 防止昨日未再触发的 code@strategy 信号残留到新交易日（带旧时间戳继续展示，乃至被
// 误当当日信号参与去重/下单幂等）。进程 24h 常驻，仅启动时按日加载不够，需每轮巡检。
// English: trading-day rollover check — on midnight crossover, clears the pinned-signal store and the
// batch log so yesterday's no-longer-refreshed code@strategy signals can't leak into the new day with
// stale timestamps (or feed idempotency/dedup). The 24/7 process only loads per-day at startup, so the
// day boundary needs per-round vigilance, not just init.
func (e *Engine) RolloverDayStores() {
	td := data.TradingDayDate(cntime.Now())
	e.mu.Lock()
	if e.storeDay == td {
		e.mu.Unlock()
		return
	}
	e.storeDay = td
	e.mu.Unlock()
	if e.signalStore != nil {
		e.signalStore.ClearDay()
	}
	e.mu.Lock()
	e.signalRecords = nil
	// §D1-NOON：D1 增量缓存按交易日失效——空事件池空窗复用分支只认「上一轮有事件签名」，
	// 若不按日清理，隔夜/重启后的首个空窗轮会把昨日评分当作今日事件分沿用。
	e.lastD1Scores = make(map[string]combat_agent.D1Score)
	e.d1ScoredSig = make(map[string]string)
	e.mu.Unlock()
}

// GetAllNewsEvents 返回持久化到本地的全部已打标新闻事件，供 /api/news?all=true 展示。
func (e *Engine) GetAllNewsEvents() []newsagent.NewsEvent {
	e.mu.RLock()
	na := e.newsAgent
	e.mu.RUnlock()
	if na == nil {
		return nil
	}
	return na.AllEvents()
}

// SetNewsShowAll 设置"资讯显示全部"开关：开启时落盘过滤分降到 0，
// 弱档/中性事件也出现在 /api/news；关闭时恢复默认 0.25。
func (e *Engine) SetNewsShowAll(v bool) {
	e.mu.RLock()
	na := e.newsAgent
	e.mu.RUnlock()
	if na == nil {
		return
	}
	if v {
		na.SetMinScore(0)
	} else {
		na.SetMinScore(0.25)
	}
	// §NEWS-TIER：这把尺子的热更必须同时落到出站侧（分级器阈值下探以 Agent.MinScore 为基准），
	// 否则"显示全部"打开后读面全收、出站仍按旧档挡消息——同一参数漂出两把尺子。
	// English: hot-reload the ruler onto the dispatchers too, so the read side and the send
	// side can never drift apart (§NEWS-TIER in news_notify.go).
	e.syncNewsTierMinScore(na.MinScore())
	log.Printf("[engine] 资讯显示全部开关: %v (落盘最低分=%v)", v, na.MinScore())
}

// NewsShowAll 返回"资讯显示全部"开关当前状态。
func (e *Engine) NewsShowAll() bool {
	e.mu.RLock()
	na := e.newsAgent
	e.mu.RUnlock()
	if na == nil {
		return false
	}
	return na.MinScore() == 0
}

// ── 热点板块记录 ──

// loadHotRecords 从磁盘加载当日热点板块记录；跨交易日自动重置。
func loadHotRecords(path string) []data.HotRecord {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f hotRecordFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("[engine] hot_records 解析失败: %v", err)
		return nil
	}
	if f.TradingDay != data.TradingDayDate(cntime.Now()) {
		return nil
	}
	return f.Records
}

// persistHotRecords 将当日热点板块记录写入磁盘。
func (e *Engine) persistHotRecords() {
	if e.hotRecPath == "" {
		return
	}
	// §E6 同上：值级快照
	e.mu.RLock()
	recsHot := make([]data.HotRecord, len(e.hotRecords))
	copy(recsHot, e.hotRecords)
	e.mu.RUnlock()
	f := hotRecordFile{TradingDay: data.TradingDayDate(cntime.Now()), Records: recsHot}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		log.Printf("[engine] hot_records 序列化失败: %v", err)
		return
	}
	mustAtomicWrite("hot_records", e.hotRecPath, raw)
}

// GetHotRecords 返回当日全量热点板块轮次记录（供前端展示）。
func (e *Engine) GetHotRecords() []data.HotRecord {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]data.HotRecord, len(e.hotRecords))
	copy(out, e.hotRecords)
	return out
}

// captureHotRecord 将本轮热点板块（匹配同花顺 top-20 行情表后）固化为记录。
// 无板块归因或匹配不到真实板块时跳过。
func (e *Engine) captureHotRecord(sr *strategy_engine.StrategyResult) {
	if sr == nil || len(sr.HotSectors) == 0 {
		return
	}
	e.mu.RLock()
	ths := e.ths
	e.mu.RUnlock()
	if ths == nil {
		return
	}
	boards, err := ths.GetTopBoards()
	if err != nil {
		log.Printf("[engine] 热点记录: 同花顺板块行情获取失败: %v", err)
		return
	}
	// 板块名→详情映射，供下方按名称回填代码/涨幅/涨停数等指标。
	sectorMap := make(map[string]data.SectorInfo, len(boards))
	for _, b := range boards {
		sectorMap[b.Name] = b
	}
	// 组装当日热点记录：热度榜板块+行情快照字段合并为可展示/落盘的快照行。
	rec := data.HotRecord{ProcessTime: time.Now()}
	for _, sec := range sr.HotSectors {
		si, ok := sectorMap[sec.Name]
		if !ok {
			continue
		}
		rec.Sectors = append(rec.Sectors, data.HotSectorRecord{
			Name:       sec.Name,
			Code:       si.Code,
			Score:      sec.Score,
			ChangePct:  si.ChangePct,
			D1:         0,
			Direction:  sec.Direction,
			LimitupCnt: si.LimitupCnt,
			NetInflow:  si.NetInflow,
			Reason:     sec.Reason,
			NewsTitles: sec.NewsTitles,
		})
	}
	if len(rec.Sectors) == 0 {
		return
	}
	// 追加进内存环形队列（保留最近 50 轮），随后异步落盘。
	e.mu.Lock()
	e.hotRecords = append(e.hotRecords, rec)
	if len(e.hotRecords) > 50 {
		e.hotRecords = e.hotRecords[len(e.hotRecords)-50:]
	}
	e.mu.Unlock()
	e.persistHotRecords()
}

// ── 消息中心 ──

// GetMessages 返回消息中心全部消息（按生成时间倒序）——引擎内部/调试用，含他人私有消息，
// HTTP 展示一律走 GetMessagesFor(uid)（§GAP2-W2 账户隔离读侧）。
func (e *Engine) GetMessages() []data.MessageItem {
	if e.msgStore == nil {
		return nil
	}
	return e.msgStore.List()
}

// GetMessagesFor 返回指定账号可见的消息（公共 ∪ 本人私有）——§GAP2-W2 消息中心读侧收口，
// 朋友看不到 owner 的持仓止盈止损提醒，反之亦然；交易信号等公共消息全员共享（决策 D3）。
// English: §GAP2-W2 read-side isolation — public ∪ own-private messages for the requesting account.
func (e *Engine) GetMessagesFor(userID string) []data.MessageItem {
	if e.msgStore == nil {
		return nil
	}
	return e.msgStore.ListVisible(userID)
}

// ClearMessages 清空消息中心全部消息。
func (e *Engine) ClearMessages() {
	if e.msgStore != nil {
		e.msgStore.ClearAll()
	}
}

// DeleteMessage 手工删除单条消息。
func (e *Engine) DeleteMessage(id string) {
	if e.msgStore != nil {
		e.msgStore.Delete(id)
	}
}

// RefreshMessageName 按代码刷新消息中心的股票名称为最新权威名。
// 由前端加自选等入口调用，用于把消息里旧名/空名同步成 quote 权威名。
func (e *Engine) RefreshMessageName(code, name string) {
	if e.msgStore != nil {
		e.msgStore.RefreshNameByCode(code, name)
	}
}

// authoritativeName 尝试从行情接口取该股权威名称；失败或为空时返回 ""。
// 仅用于持仓消息 Name 为空的兜底，避免消息中心出现空名。
func (e *Engine) authoritativeName(code string) string {
	if e.marketAPI == nil || code == "" {
		return ""
	}
	si, err := e.marketAPI.GetRealtimeQuote(code)
	if err != nil || si == nil || si.Name == "" {
		return ""
	}
	return si.Name
}

// orName 依次返回第一个非空名称，全部为空时返回 ""。
func orName(names ...string) string {
	for _, n := range names {
		if n != "" {
			return n
		}
	}
	return ""
}

// buildPolicyRetaliationSignals 将政策反制事件转为可展示信号：
//  1. 事件去重后持久化到 confrontationStore（仅当日首次出现）；
//  2. 生成消息中心"政策反制"提示（利空方向，提醒关注受影响板块）；
//  3. 返回合成后的 NewsEvent（Source="政策反制"，供事件流/资讯展示）。
func (e *Engine) buildPolicyRetaliationSignals(events []data.ConfrontationEvent) []newsagent.NewsEvent {
	if len(events) == 0 {
		return nil
	}
	var out []newsagent.NewsEvent
	for _, ev := range events {
		if e.confrontStore != nil {
			if e.confrontStore.HasTitle(ev.Title) {
				continue // 当日已处理过，跳过避免重复提醒
			}
			e.confrontStore.Append(ev)
		}
		// 方向转带符号分数：利空 -0.75 / 利好 +0.75（高强度涉外政策事件）
		score := 0.75
		if ev.Direction == "利空" {
			score = -0.75
		}
		newsEv := newsagent.NewsEvent{
			Title:       ev.Title,
			Content:     ev.Content,
			Datetime:    ev.Datetime,
			Source:      "政策反制",
			Level:       "宏观",
			Direction:   ev.Direction,
			Score:       score,
			Sectors:     ev.Sectors,
			ImpactLevel: ev.Impact,
			EventType:   "政策",
			Urgency:     "紧急",
			Reason:      "涉外政策反制事件，直接影响相关板块",
		}
		out = append(out, newsEv)

		// 消息中心提示：提醒关注受影响板块（利空/利好方向由事件决定）
		if e.msgStore != nil {
			e.msgStore.Sync([]data.MessageItem{{
				ID:          "confront@" + ev.Title,
				Code:        "",
				Name:        "",
				Level:       "政策反制",
				Action:      "提示",
				Strategy:    "政策反制",
				Time:        nowTimeString(),
				Title:       "政策反制事件",
				Body:        ev.Title + "（影响板块：" + strings.Join(ev.Sectors, "、") + "）",
				Direction:   ev.Direction,
				GeneratedAt: time.Now(),
			}})
		}
	}
	return out
}

// nowTimeString 返回当前时间的 HH:MM:SS 字符串，用于消息中心提示的时间戳。
func nowTimeString() string {
	return cntime.Now().Format("15:04:05")
}

// syncMessages 汇总本轮交易信号（做多/做空）、止盈止损告警与持仓提示，合并进消息存储（按稳定键去重）。
// （syncMessages merges this round's trade signals (long/short), profit-loss alerts and holding notices into the
// message store, deduplicated by stable keys.)）
// bearSectors/bearStocks 为本轮利空板块与利空个股，用于扫出"命中利空板块的持仓"并提醒卖出。
// quotes 为调用方可复用的实时行情（5s fetcher 快照），trade 信号优先取用，缺失走 新浪批量→单查 回退。
// confidenceTier 提醒卡的置信档位词（§GAP-CARD-TIER，2026-11-09 owner 裁决）：
// 0-1 置信映射成 高/中/低，替代百分比——百分比在 watch 类卡上会被读成"强推荐"，
// 档位词只表达"该多看一眼"。
// English: confidence 0-1 → 高/中/低 tier word for alert cards.
func confidenceTier(c float64) string {
	switch {
	case c >= 0.8:
		return "高"
	case c >= 0.5:
		return "中"
	default:
		return "低"
	}
}

// filterSignalsByBoard 2026-11-10 owner 需求（需求6）：按板块过滤三开关拦信号的轻量助手
// （统一判定在 config.StockBoardOf / BoardFilterConfig.Allows，这里只做过滤循环）。
// English: drops signals whose stock board is disabled by the account's board filter.
func filterSignalsByBoard(signals []combat_agent.Signal, bf config.BoardFilterConfig) []combat_agent.Signal {
	if len(signals) == 0 {
		return signals
	}
	out := signals[:0]
	for _, s := range signals {
		if bf.Allows(s.Code) {
			out = append(out, s)
		}
	}
	return out
}

// syncMessages 把本轮信号写进消息中心并推 SSE（交易提醒 surface）。
//
// 写之前先过账号级板块过滤（科创/创业/北交所三开关，口径与前端 utils/boardFilter.js 同一份）：
// 关掉的板块不该在消息中心出现，否则"我明明关了创业板"会被一条提醒打脸。
// msgStore 缺席（最小装配/测试）时整段跳过——消息不是交易链路的前置，缺它不许拦撮合。
func (e *Engine) syncMessages(bull, bear, alertSignals []combat_agent.Signal, sr *strategy_engine.StrategyResult, quotes map[string]*data.StockInfo) {
	if e.msgStore == nil {
		return
	}
	// 2026-11-10 owner 需求（需求6 板块过滤）：消息中心/SSE 是「交易提醒」surface——
	// 按账号级板块过滤三开关（科创/创业/北交所）拦截已关闭板块的个股；判定用统一工具函数
	// config.StockBoardOf（与前端 utils/boardFilter.js 同一份口径）。cfgMgr 缺席（最小装配/测试）
	// 时回默认三板块全开，行为与从前一致。
	if e.cfgMgr != nil {
		bf := e.cfgMgr.GetBoardFilterConfigFor(e.userID)
		bull = filterSignalsByBoard(bull, bf)
		bear = filterSignalsByBoard(bear, bf)
		alertSignals = filterSignalsByBoard(alertSignals, bf)
	}
	items := make([]data.MessageItem, 0, len(bull)+len(bear)+len(alertSignals)+2)
	// 交易信号：做多/做空，消息中心级别为"交易信号"，Action 按其方向定为 买入/卖出
	// （Trade signals: long/short, message level is "交易信号", Action mapped to 买入/卖出 by direction）
	trade := make([]combat_agent.Signal, 0, len(bull)+len(bear))
	trade = append(trade, bull...)
	trade = append(trade, bear...)
	// 预取 trade 信号的实时行情：5s 快照 → 新浪批量（一次请求）→ 实时单查回退，避免单查被限流时消息里"现价:0.00/无涨跌幅"。
	// English: prefetch live quotes for trade signals once — 5s snapshot → Sina batch (one call) → per-code fallback,
	// so rate-limited single lookups can't leave messages with 现价:0.00 or a missing 涨跌幅.
	// 快照已有行情直接采用，未命中的代码列入待查队列。
	live := make(map[string]*data.StockInfo, len(trade))
	if len(trade) > 0 && e.marketAPI != nil {
		var miss []string
		if quotes != nil {
			for _, sig := range trade {
				if si := quotes[sig.Code]; si != nil && si.Price > 0 {
					live[sig.Code] = si
				} else {
					miss = append(miss, sig.Code)
				}
			}
		} else {
			for _, sig := range trade {
				miss = append(miss, sig.Code)
			}
		}
		// 批量接口优先；仍缺的代码单查兜底。
		if len(miss) > 0 {
			for code, si := range e.marketAPI.GetSinaQuotes(miss) {
				if si != nil && si.Price > 0 {
					live[code] = si
				}
			}
			for _, sig := range trade {
				if _, ok := live[sig.Code]; ok {
					continue
				}
				if si, err := e.marketAPI.GetRealtimeQuote(sig.Code); err == nil && si != nil && si.Price > 0 {
					live[sig.Code] = si
				}
			}
		}
	}
	for _, sig := range trade {
		direction := sig.Direction
		if direction == "" {
			if sig.Action == "买入" || sig.Action == "buy" {
				direction = "做多"
			} else {
				direction = "做空"
			}
		}
		action := "买入"
		if direction == "做空" {
			action = "卖出"
		} else if sig.Action != "" {
			action = sig.Action
		}
		// C3 自动纸面开仓已由「两本账合一」镜像取代（阶段1.2）：模拟盘 fillLocked 成交后经
		// SetMirror 回调写 report 持仓账（registry.paperMirror），paper 为唯一真实账本，
		// rpt 由镜像保持一致 → CheckPositionsExits 离场路径照常激活，且不再双账本漂移。
		// English: C3 auto-paper-open is superseded by the unified-book mirror (unified books): after a
		// paper fillLocked, the SetMirror callback writes the report holding book (registry.paperMirror);
		// paper is the single source of truth and rpt stays consistent via mirroring — the exit path
		// activates as before, with no more dual-book drift.
		// §SIGNAL_CONTROLLER 20260917（裁决④，docs/SIGNAL_CONTROLLER_PLAN_20260917.md）：
		// 实盘下单不再从消息链路触发——流程引擎在本消息落盘前经 dispatchLive 让信号控制器
		// live 通道统一裁定（战法白名单/个股·板块黑名单/持续性确认窗），仅 pass 进 autoPlace。
		// 消息中心照常记录全部翻转信号并在正文标注非 pass 原因，"提醒了为何没成交"同屏可见
		// （此前 §DIAG-0921 的静默门节流日志就此升级为结构化裁定）。
		// English: live ordering moved out of the messaging path — only controller-passed buys are
		// placed (upstream dispatchLive); messages always record, annotated with hold/block reason.
		gateNote := ""
		if direction == "做多" && action == "买入" {
			if d := e.liveDecisionOf(sig); d != nil && d.Verdict != signalctl.VerdictPass {
				tag := "拦截"
				if d.Verdict == signalctl.VerdictHold {
					tag = "待确认"
				}
				gateNote = fmt.Sprintf(" ｜⛔%s:%s", tag, d.Reason)
			}
		}
		// 现价与涨跌幅：优先实时行情（比信号触发价更新），行情失败则回退信号触发价，避免消息里"现价:0.00"
		// English: prefer the live quote for the price and change% (fresher than the trigger price); fall
		// back to the trigger price when the quote fails, so the message never reads "现价:0.00".
		price := sig.Price
		changePct := 0.0
		hasQuote := false
		if si := live[sig.Code]; si != nil && si.Price > 0 {
			price = si.Price
			changePct = si.ChangePct
			hasQuote = true
		}
		// §GAP-CARD-TIER（2026-11-09 owner 裁决）：提醒卡的置信度改档位词——
		// "置信度:100%" 的观感是强推荐，而这类卡是观察提醒不是交易指令；档位词不装精确。
		// English: tier word instead of a percentage — watch cards must not read like strong
		// trade recommendations.
		tier := confidenceTier(sig.Confidence)
		body := fmt.Sprintf("%s 战法:%s 置信:%s 现价:%.2f %s", action, sig.Strategy, tier, price, sig.Reason)
		if hasQuote {
			// 有实时行情时在现价后补涨跌幅（%+.2f 自带 +/- 符号）
			// English: when a live quote exists, append the change% after the price (%+.2f adds the +/- sign).
			body = fmt.Sprintf("%s 战法:%s 置信:%s 现价:%.2f 涨跌幅:%+.2f%% %s",
				action, sig.Strategy, tier, price, changePct, sig.Reason)
		}
		body += gateNote
		// §STRATEGY-SWITCH-GATE（2026-11-09 owner 裁决）：量化页**没打开开关**的战法不进
		// 消息提醒——白名单是用户对"哪些战法有资格提醒我交易"的显式授权，非卖出方向的
		// 卡（做多/watch 提醒）一律过同一把准入（AdmitStrategyName 与下单准入同一条规则）。
		// 卖出方向（做空/卖出）与 alertSignals 的持仓风控提醒不在此列——风控与离场提醒
		// 永远放行，这里只管"推荐交易"那一半。
		// English: strategies not switched on in the live-trading page must not push trade
		// reminders; sell-side and position-risk alerts always pass.
		if direction != "做空" {
			if _, why := signalctl.AdmitStrategyName(e.liveSignalPolicy(), sig.Strategy); why != "" {
				log.Printf("[engine] §STRATEGY-SWITCH-GATE 提醒拦截 %s %s 战法=%s 原因=%s",
					sig.Code, sig.Name, sig.Strategy, why)
				continue
			}
		}
		// 交易信号入消息中心：ID 含 code+战法保证去重，方向/行动供前端状态色展示。
		items = append(items, data.MessageItem{
			ID:          sig.Code + "@交易信号@" + sig.Strategy,
			Code:        sig.Code,
			Name:        sig.Name,
			Level:       "交易信号",
			Action:      action,
			Strategy:    sig.Strategy,
			Time:        sig.GeneratedAt.Format("15:04:05"),
			Title:       fmt.Sprintf("交易信号 %s %s", sig.Code, sig.Name),
			Body:        body,
			Direction:   direction,
			GeneratedAt: sig.GeneratedAt,
		})
	}
	// 提醒/止损类信号转消息：级别默认"策略信号"，ID 用 code+级别 保证去重。
	for _, sig := range alertSignals {
		level := sig.AlertType
		if level == "" {
			level = "策略信号"
		}
		items = append(items, data.MessageItem{
			ID:          sig.Code + "@" + level,
			Code:        sig.Code,
			Name:        sig.Name,
			Level:       level,
			Action:      sig.Action,
			Strategy:    sig.Strategy,
			Time:        sig.GeneratedAt.Format("15:04:05"),
			Title:       fmt.Sprintf("%s %s", level, sig.Code),
			Body:        sig.Reason,
			Direction:   sig.Direction,
			GeneratedAt: sig.GeneratedAt,
		})
	}

	// §GAP2-W2 账户隔离（I-3）：持仓派生消息改为逐成员私有生成——
	// 旧实现用无过滤 rpt.HeldPositions()/List() 把【所有人】的持仓止盈止损并进共享消息中心，
	// 朋友能看到 owner 的仓位与成本，反之亦然。现在公共区只保留交易信号/策略信号（D3 共享口径），
	// 私有区按 memberIDs 逐账号用 ListFor(uid) 生成，Scope=uid 且 ID 加 "u<uid>|" 前缀防跨账号碰撞。
	// English: §GAP2-W2 — position-derived alerts are now generated per member from ListFor(uid) with
	// Scope=uid and a "u<uid>|" ID prefix; public items (trade/policy signals) stay shared per D3.
	if sr != nil {
		bearCodes := bearHitCodes(sr)
		now := time.Now()
		for _, uid := range e.memberIDs() {
			for _, pos := range e.rpt.HeldPositionsFor(uid) {
				if bearCodes[pos.Code] {
					items = append(items, data.MessageItem{
						ID:          fmt.Sprintf("u%s|bearhold@%s", uid, pos.Code),
						Scope:       uid,
						Code:        pos.Code,
						Name:        pos.Name,
						Level:       "利空提示",
						Action:      "卖出",
						Strategy:    pos.Strategy,
						Time:        now.Format("15:04:05"),
						Title:       fmt.Sprintf("利空提示 %s", pos.Code),
						Body:        fmt.Sprintf("持仓 %s(%s) 命中利空板块,建议考虑减仓/卖出", pos.Name, pos.Code),
						Direction:   "利空",
						GeneratedAt: now,
					})
				}
			}
			for _, l := range e.rpt.ListFor(uid) {
				if l.Status != "持仓中" && l.ExitAt == nil {
					continue
				}
				pct := ""
				if l.ProfitPct != nil {
					pct = fmt.Sprintf("%.1f%%", *l.ProfitPct)
				}
				items = append(items, data.MessageItem{
					ID:          fmt.Sprintf("u%s|hold@%s", uid, l.SignalID),
					Scope:       uid,
					Code:        l.Code,
					Name:        orName(l.Name, e.authoritativeName(l.Code), l.Code),
					Level:       "持仓提示",
					Action:      l.Status,
					Strategy:    l.Strategy,
					Time:        l.EntryAt.Format("15:04:05"),
					Title:       fmt.Sprintf("%s %s", l.Status, l.Code),
					Body:        fmt.Sprintf("策略:%s 入场:%.2f %s", l.Strategy, l.EntryPrice, pct),
					Direction:   l.Direction,
					GeneratedAt: l.EntryAt,
				})
			}
		}
	}
	// §MARKET_RISK_GATE P5 前瞻预警：未来 N 天内有高影响事件（交割日/CPI/FOMC/NFP）时出一条"临近事件"提醒，
	// 消息中心按 macro-warning@日期@类型 稳定键每日去重（Sync 每轮 upsert，同键覆盖不累积）。
	// English: P5 forward warning — when a high-impact event (delivery/CPI/FOMC/NFP) is within N days, emit a
	// "upcoming event" reminder; the message center dedups daily by a stable macro-warning@date@level key.
	if e.combatAgent != nil {
		if wmsg, wkey, wHit := e.combatAgent.ForwardMacroWarning(time.Now()); wHit {
			items = append(items, data.MessageItem{
				ID:          wkey,
				Level:       "风险提示",
				Title:       "宏观事件前瞻",
				Body:        wmsg,
				Time:        cntime.Now().Format("15:04:05"),
				GeneratedAt: time.Now(),
			})
		}
	}
	// P1 强提醒：本轮新产生的 清仓/止损 告警，首次出现时走桌面通知 + Webhook 推送。
	// 依据消息去重键（code@level）判新：已在消息中心存在则说明前几轮已提醒过，不再重复推送。
	// English: strong P1 push — brand-new close-out / stop-loss alerts get a desktop + Webhook
	// notification on first appearance; deduped by the message-center key so repeats stay quiet.
	e.pushCriticalAlerts(items)
	e.pushSSEMessages(items)
	e.msgStore.Sync(items)
}

// messageVisibleExisting 构建指定作用域的"已存在键"集合（判新去重用）：
// 公共项对照公共可见集，私有项对照该账号可见集。
// English: builds the existing-key set for one item's scope (public vs that user's visible view).
func (e *Engine) messageVisibleExisting(scope string) map[string]bool {
	existing := make(map[string]bool)
	for _, m := range e.msgStore.ListVisible(scope) {
		existing[m.ID] = true
	}
	return existing
}

// pushSSEMessages 把本轮新增的关键消息经 SSE 定向推送（§GAP2-W2 按作用域路由）：
// 私有消息（Scope=uid）只推给该账号；公共消息扇出给本引擎服务的全部账号前端。
// 仅推送止盈/止损/清仓/交易信号等关键级别，且只在消息中心首次出现时推送（按作用域判新）。
// English: routes critical messages over SSE — private items go to their owner only; public ones fan
// out to every account served by this engine; deduped per scope on first appearance.
func (e *Engine) pushSSEMessages(items []data.MessageItem) {
	if e.sse == nil {
		return
	}
	members := e.memberIDs()
	// 所有级别的新消息首次出现时都经 SSE 推给前端——消息中心页据此实时刷新；
	// 系统弹窗仍由前端按关键级别（止盈/止损/清仓/交易信号）自行过滤，互不冲突。
	// English: push every newly-appearing message (any level) over SSE so the message
	// center reloads immediately; the frontend still gatekeeps system notifications by level.
	for _, it := range items {
		// 去重键：ID 优先，空则回退 code+级别；已可见（历史存在）的消息不再重复推送。
		key := it.ID
		if key == "" {
			key = it.Code + "@" + it.Level
		}
		if e.messageVisibleExisting(it.Scope)[key] {
			continue
		}
		payload := map[string]interface{}{
			"type": "message",
			"item": it,
		}
		if it.Scope != "" {
			e.sse.BroadcastTo(it.Scope, payload)
			continue
		}
		// 公共关键消息：扇出全部成员；无成员信息时回退 userID（独占引擎旧语义）
		if len(members) == 0 {
			e.sse.BroadcastTo(e.userID, payload)
			continue
		}
		for _, uid := range members {
			e.sse.BroadcastTo(uid, payload)
		}
	}
}

// pushCriticalAlerts 对本次待同步消息中新增的关键告警（清仓/止损/交易信号/止盈）推送桌面+Webhook+外部推送网关强提醒。
// 仅推送消息中心尚未存在的键，避免 5s 循环重复轰炸；未配置推送器时直接跳过。
// 推送级别与 SSE 定向推送一致（止盈/止损/清仓/交易信号），让 APK 后台/离线也能收到交易信号与关键通知。
// （pushCriticalAlerts pushes desktop + Webhook + external-push-gateway alerts for newly-added critical
// messages (close-out / stop-loss / trade signals / take-profit) whose dedup key is not yet in the
// message center, so the 5s loop stays quiet on repeats; no-op when no notifier is wired. The level
// set matches the SSE push so APK background/offline still receives trade signals and key alerts.）
func (e *Engine) pushCriticalAlerts(items []data.MessageItem) {
	e.mu.RLock()
	nt := e.notifier
	e.mu.RUnlock()
	if nt == nil {
		return
	}
	for _, it := range items {
		switch it.Level {
		// 减仓=统一纪律"首触止损未深破→半平"，属保护性动作，同样需要强提醒
		// English: 减仓/trim (first SL touch without deep breach → half out) is protective, alert too.
		// §TRADE-CARD（2026-11-05，owner 裁「撤+加+减+走 四类全推」）加的两档：
		//   - 加仓：自动买入是真下真单的动作，属于交易级；旧词表只认卖出侧，加仓一条都不响。
		//   - 撤单：系统撤了别人看得见、但只有翻当日委托才知道——它是四个动作里唯一"已经动了
		//     却完全不响"的一档。做 T 的行落在这两档里（加仓/减仓）并靠正文/标题的【做T】标记区分。
		// 持有/格局/观察预警（unified-watch）保持不响：不到交易级别不提醒（owner 令）。
		case "清仓", "止损", "止盈", "减仓", "交易信号", "加仓", "撤单":
		default:
			continue
		}
		key := it.ID
		if key == "" {
			key = it.Code + "@" + it.Level
		}
		// §GAP2-W2 按作用域判新：私有告警对照本人可见集，公共告警对照公共集——
		// 避免不同账号的同键消息互相"顶掉"首次推送时机。
		if e.messageVisibleExisting(it.Scope)[key] {
			continue
		}
		title := fmt.Sprintf("%s %s(%s)", it.Level, it.Name, it.Code)
		msg := notify.Message{
			Level:   notify.LevelHigh,
			Title:   title,
			Content: it.Body,
			// §GAP2-W2 别名路由：私有告警推给归属账号的设备别名（quant_<uid>），
			// 公共信号保持默认别名（owner 手机）——朋友的止损提醒不再打到 owner 手机上。
			Alias: it.Scope,
		}
		// §M8（2026-09-22 修复批）：Push 已内聚 WS/Webhook/手机网关三路扇出，
		// 此处不再直调 PushGateway——原「Push + PushGateway」双调用在同一路内聚后必双发，
		// 去重设计见 internal/notify/notify.go Push 注释。
		nt.Push(msg)
	}
}

// SetScanner 设置板块扫描器（线程安全，透传给策略引擎）。
// §E8 修复：锁内只换引用，子模块同步放锁外——与 SetEmotionConfig/SetNotifier 的快照模式一致，
// 避免持 e.mu 调外部对象形成锁序隐患。
func (e *Engine) SetScanner(scanner *data.SectorScanner) {
	e.mu.Lock()
	e.scanner = scanner
	e.mu.Unlock()
	e.strategy.SetScanner(scanner)
}

// SetSectorSource 设置同花顺出口（板块名单/行情表）。
func (e *Engine) SetSectorSource(ths *data.THSClient) {
	e.mu.Lock()
	e.ths = ths
	e.mu.Unlock()
}

// LLMClient 返回当前 LLM 客户端（可空）。
func (e *Engine) LLMClient() *llm.Client {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.llmClient
}

// SetClock 注入时钟（e2e 固定交易时段用）；nil 恢复真实时间。
// 修复：主循环/近实时循环的"盘前抑制信号"门控此前读真实 time.Now——
// 凌晨跑 e2e 时全部信号被抑制（日期/时刻漂移型 flaky 根因）。
func (e *Engine) SetClock(fn func() time.Time) {
	e.mu.Lock()
	e.clockFn = fn
	e.mu.Unlock()
}

// nowTime 引擎统一时钟读取。
func (e *Engine) nowTime() time.Time {
	e.mu.RLock()
	fn := e.clockFn
	e.mu.RUnlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

// SetLLMClient 热重建 LLM 客户端（前端改配置时调用）。§E8 同上：锁外透传。
func (e *Engine) SetLLMClient(c *llm.Client) {
	e.mu.Lock()
	e.llmClient = c
	e.mu.Unlock()
	e.newsAgent.SetLLMClient(c)
}

// ── 利好/利空开关 ──

// SetLongEnabled 设置做多开关状态（线程安全，前端控制面板调用）。
func (e *Engine) SetLongEnabled(v bool) {
	e.mu.Lock()
	e.longEnabled = v
	e.mu.Unlock()
}

// LongEnabled 返回做多开关是否开启。
func (e *Engine) LongEnabled() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.longEnabled
}

// SetShortEnabled 设置做空开关状态。
// 关闭（切回仅做多）时顺带清除消息中心残留的做空方向消息（Level/Direction=做空），
// 避免仅做多界面误展示历史或测试产生的做空条目；不记录墓碑，重新开启后可正常同步。
func (e *Engine) SetShortEnabled(v bool) {
	e.mu.Lock()
	e.shortEnabled = v
	e.mu.Unlock()
	if !v && e.msgStore != nil {
		n := e.msgStore.PurgeShortLevel()
		log.Printf("[engine] 做空已关闭, 已清除消息中心 %d 条做空残留", n)
	}
}

// ShortEnabled 返回做空开关是否开启。
func (e *Engine) ShortEnabled() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.shortEnabled
}

// DashboardData 返回当前看板快照（引擎内部 agg 的 Current()）。多账号模式下各引擎独立看板。
// English: returns the current dashboard snapshot from this engine's agg. In multi-account mode
// each engine has its own agg, so results are per-account.
func (e *Engine) DashboardData() *display.DashboardData {
	return e.agg.Current()
}

// GetDebugInfo 返回最近一轮流水线的调试数据。
func (e *Engine) GetDebugInfo() *newsagent.DebugInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.debugInfo
}

// produceOut 新闻流水线的中间产物，供 Run 后续环节复用（策略评估/D1评分/调试快照）。
type produceOut struct {
	rawNews []data.NewsItem        // 原始新闻（标题党校正后）
	st0     newsagent.Stage0Result // Stage0 归因分类结果
	events  []newsagent.NewsEvent  // 全量已打标事件（含中性/一般）
	valid   []newsagent.NewsEvent  // 阈值过滤+聚簇+衰减后的有效事件（进引擎）
	timing  NewsTiming             // 本轮新闻流水线分段耗时（e2e 实速模拟观测）
}

// NewsTiming 新闻生产子环节耗时（均为实测墙钟时长，含该环节内 LLM/网络等待）。
type NewsTiming struct {
	Sectors time.Duration // 板块名单刷新
	Fetch   time.Duration // 原始新闻拉取
	Stage0  time.Duration // Stage0 归因分类(LLM)
	Stage2  time.Duration // Stage2 深度分析(LLM) + 事件构建
	Events  time.Duration // 聚簇/衰减/验真/传播
}

// RunTiming 一轮 engine.Run 的完整分段耗时（e2e 实速模拟 + 性能观测）。
// 各字段为实测墙钟时长，单位纳秒；聚合关系见报告输出。
type RunTiming struct {
	Total       time.Duration // 整轮总耗时
	News        NewsTiming    // 0-6 新闻流水线
	Evaluate    time.Duration // 7  策略评估(归因+分流+评分池+行情)
	HotRec      time.Duration // 7b 热点板块记录固化
	D1          time.Duration // 8  D1 批量评分(LLM)
	PE          time.Duration // 8a PE 预取
	Pool        time.Duration // 8b 涨停池+新闻简报
	Verify      time.Duration // 9  板块验证
	HotPool     time.Duration // 9b 热点池更新(成分股并监控池)
	MergeSector time.Duration // 9c 板块→个股归因
	Signals     time.Duration // 10-12 出信号(做多/涨停增强/做空/个股直入)
	Tracker     time.Duration // 12b 跟踪池收尾
	Alerts      time.Duration // 13 持仓止盈/止损提醒
	Agg         time.Duration // 14 看板更新+信号日志
	SSE         time.Duration // 16 SSE 广播
}

// produceNews 执行新闻流水线：拉取→Stage0 归因→Stage2 深度分析→固化→阈值→聚簇→衰减→归因验真传播。
// 独立成方法以便盘前以异步 goroutine 触发，避免 LLM 同步重试阻塞主循环。
func (e *Engine) produceNews(ctx context.Context, since time.Time) produceOut {
	out := produceOut{}

	// 0. 刷新同花顺板块名单到 scanner（FindSectorsByNames/归因校验依赖真实板块名单）
	_stepSectors := time.Now()
	e.refreshSectors()
	out.timing.Sectors = time.Since(_stepSectors)

	// 1. 拉取原始新闻（新抓入未归因队列）+ 历史未归因新闻（LLM 上一轮失败留队重试）
	// 合并去重后统一跑 Stage0/Stage2：成功归因的从队列移除并标记 seen，失败留队下一轮重试，
	// 保证"昨夜新闻因 LLM 慢/失败"也能在盘前多轮内补上归因。
	_stepFetch := time.Now()
	newNews := e.newsAgent.Fetch(ctx, since)
	pending := e.newsAgent.UnattributedItems()
	out.rawNews = dedupNews(append(newNews, pending...))
	out.timing.Fetch = time.Since(_stepFetch)

	if len(out.rawNews) == 0 {
		log.Printf("[engine] 无新新闻且无待归因新闻 (since=%s), 本轮仅执行打分", since.Format("01-02 15:04"))
		// §NEWS-TIER：零进料的一轮同样是"新闻轮次"——三源全坏的通道告警（"今天没读到任何新闻"）
		// 恰恰要在这里出站；跳过它等于把通道故障憋成"今天没有利空"（§5A.3 第 2 条）。
		// English: a zero-intake round is still a news round — the all-sources-down channel
		// announcement must fire here, not be swallowed as "no bad news today".
		e.dispatchNewsTier(out)
		return out
	}

	// 2. Stage0 归因分类：个股 / 板块 / 一般（合并垃圾过滤+价值初筛+标题党复核）
	_stepStage0 := time.Now()
	out.st0 = e.newsAgent.Stage0(out.rawNews)
	out.timing.Stage0 = time.Since(_stepStage0)
	if out.st0.Err != nil {
		// Stage0 失败（如 LLM 未配置/连不通）：整批不归一般（避免误判丢失），
		// 全部标记 FailedIdx 留未归因队列，下一轮轮询重新调 LLM；仅记录原因便于排障。
		// English: Stage0 failure (e.g. LLM unconfigured/unreachable): the whole batch is NOT misclassified as
		// general news; all items stay in the unattributed queue (FailedIdx) and are re-attributed next round
		// once the LLM is reachable.
		log.Printf("[engine][news漏斗] Stage0失败, 原始%d条留待重试(入未归因队列), 无LLM分析: %v", len(out.rawNews), out.st0.Err)
	}
	log.Printf("[engine][news漏斗] 原始=%d 个股=%d 板块=%d IPO=%d 一般=%d (板块material保留=%d)",
		len(out.rawNews), len(out.st0.StockIdx), len(out.st0.SectorIdx), len(out.st0.IpoIdx), len(out.st0.GeneralIdx), len(out.st0.Material))

	// 2b. 标题党修复：LLM 校正标题应用到原文（供 Stage2 分析、事件与展示使用）
	for i, t := range out.st0.CorrectedTitle {
		if i >= 0 && i < len(out.rawNews) && t != "" {
			out.rawNews[i].Title = t
		}
	}

	// 3. 收集全量事件
	_stepStage2 := time.Now()
	// 本轮归因失败的新闻（留未归因队列，下轮重试）
	var failedNews []data.NewsItem
	// 3a. 个股新闻：跳过 Stage1，直接 Stage2 深度分析
	if len(out.st0.StockIdx) > 0 {
		stockItems := pickItems(out.rawNews, out.st0.StockIdx)
		evs, failed := e.newsAgent.Stage2(stockItems)
		out.events = append(out.events, evs...)
		failedNews = append(failedNews, failed...)
	}

	// 3b. 板块新闻：material 价值初筛（合并进 Stage0 单次调用）→ Stage2 深度分析
	if len(out.st0.SectorIdx) > 0 {
		sectorItems := pickItems(out.rawNews, out.st0.SectorIdx)
		var kept []int
		for j := range sectorItems {
			if out.st0.Material[out.st0.SectorIdx[j]] {
				kept = append(kept, j)
			}
		}
		if len(kept) > 0 {
			evs, failed := e.newsAgent.Stage2(pickItems(sectorItems, kept))
			out.events = append(out.events, evs...)
			failedNews = append(failedNews, failed...)
		}
	}

	// 3c. IPO 新闻：直构事件（不走 LLM）
	if len(out.st0.IpoIdx) > 0 {
		ipoItems := pickItems(out.rawNews, out.st0.IpoIdx)
		out.events = append(out.events, e.newsAgent.BuildIPOFeedEvents(ipoItems)...)
	}

	// 3d. 一般新闻：不入引擎，仅由 SaveEvents 保存展示

	// 4. 注入 IPO 日历事件
	out.events = append(out.events, e.newsAgent.BuildIPOEvents()...)

	// 4a. IPO 启动板块事件：即将上市新股（宇树科技等）LLM 分析产业链价值传导，
	// 归因出热点板块与上下游影响个股（卧龙电驱/三花智控），灌入板块监测与打分池。
	// （IPO boot events: LLM chain analysis for soon-to-list IPOs turns their listing into a hot sector
	// with upstream/downstream beneficiaries, feeding sector monitoring and the scoring pool.）
	out.events = append(out.events, e.newsAgent.BuildIPOBootEvents()...)

	// 4b. 政策反制事件：从涉外政策新闻关键词识别（直构，不走 LLM），并入事件流
	retEvents := e.buildPolicyRetaliationSignals(e.newsAgent.DeriveRetaliation(out.rawNews))
	out.events = append(out.events, retEvents...)

	// 5. 持久化全量事件供 /api/news 展示（含中性/一般新闻）
	e.newsAgent.SaveEvents(out.events)
	log.Printf("[engine][news漏斗] 事件共=%d (>=0.25落盘), 个股+板块+IPO来源", len(out.events))

	// 5b. 固化 Stage2 带价值事件（|score|≥0.25 且方向=利好/利空，含关联个股），跨刷新/跨日持续存在。
	// 同板块+同方向新事件覆盖（分数取最新）；随下一交易日到期清理。
	e.newsAgent.SaveFrozen(out.events)

	// 6. 阈值过滤：仅 |score| ≥ 0.50 进引擎（弱/中性丢弃）
	out.valid = filterThreshold(out.events, 0.50)
	// 6a. 固化事件回填：本轮没有产出有效事件时，回填昨日/上一轮固化的事件，避免弱刷新或 LLM
	// 偶发失败把已固化的利好/利空事件（及关联个股）直接打没。正常连产场景未复用避免重复。
	if len(out.valid) == 0 {
		frozen := e.newsAgent.FrozenEvents()
		if len(frozen) > 0 {
			out.valid = filterThreshold(frozen, 0.50)
			if len(out.valid) > 0 {
				log.Printf("[engine][news漏斗] 本轮无新有效事件, 回填固化 %d 条保底", len(out.valid))
			}
		}
	}
	log.Printf("[engine][news漏斗] 有效=%d (阈值0.5, 含固化回填)", len(out.valid))
	if len(out.valid) > 0 {
		// 6b. 事件聚簇：同板块/同方向的重复新闻合并为单条（去重避免刷屏）
		out.valid = clusterEvents(out.valid)

		// 6c. 事件衰减：同板块同方向事件在窗口内重复出现时按 0.5^(h/4) 降权
		e.applyEventDecay(out.valid)

		// 6c2. 新闻时效衰减（§P1.1）：事件年龄按类型半衰期降权，过期事件 Score→0
		// 由下方 6d 阈值过滤清除（开关 Enhance.NewsDecay 关闭时零操作）。
		// English: news time-decay (P1.1). Applied at the single choke point so all downstream
		// consumers (hotspot pool / sector attribution / D1 / tactics) see consistent decaying
		// scores; expired events drop out via the 6d re-filter.
		e.applyAgeDecay(out.valid)

		// 6c3. 新闻影响率加权（§P2.1）：按历史影响中位修正置信度（开关关闭时零操作）。
		e.applyNewsImpact(out.valid)

		// 6d. 衰减后再次阈值过滤（重复事件降权后可掉出 0.5 线）
		out.valid = filterThreshold(out.valid, 0.50)
		log.Printf("[engine][news漏斗] 聚簇+衰减后再滤 -> 有效=%d", len(out.valid))
		if len(out.valid) > 0 {
			// 6e. 板块验真回填：剔除 LLM 幻觉板块名（命中真实板块名单才保留）
			e.verifySectorAttribution(out.valid)

			// 6f. 板块→个股事件级传播：板块 top 成分股注入 RelatedStocks 进个股监测池
			e.propagateSectorToStocks(out.valid)
		}
	}
	if len(out.valid) == 0 {
		log.Printf("[engine] 无有效事件(|score|>=0.5), 本轮仅执行打分")
	}
	logDroppedFromPool(out.events, out.valid)
	// 6g. 归因完成判定并从未归因队列移除：
	//    - 成功归因 = 产出事件（含中性，只要 Stage2 分析完成）或 Stage0 明确分类为一般/IPO；
	//    - 失败留队 = Stage0 FailedIdx（LLM 重试耗尽未判定）或 Stage2 failedItems（深度分析失败）。
	// 用标题匹配把成功者移出 pending（MarkAttributedTitles），失败者由下一轮盘前/盘中重试，
	// 避免"LLM 慢/失败一次 = 昨夜有价值的新闻永久丢失"。
	e.markAttributedFromProduce(out, failedNews)
	// §NEWS-TIER：本轮事件已定稿（含固化回填与 6d 再滤后的 out.valid）、未归因队列也已是本轮终态
	// ——出站腿在这里跑，每轮恰好一次；它是观测腿，任何失败都不许把流水线带下去。
	// English: events are final and the unattributed queue settled — the dispatch leg runs
	// exactly once here; it is observation-only and cannot take the pipeline down.
	e.dispatchNewsTier(out)
	// 阶段2(深度分析 LLM)+事件构建总耗时（含聚簇/衰减/验真/传播）
	out.timing.Stage2 = time.Since(_stepStage2)
	out.timing.Events = out.timing.Stage2
	return out
}

// persistRiskDailyToday §MARKET_RISK_GATE P8：把当日风险档快照落研究库 market_risk_daily。
// 研究库未注入（d1Store=nil，纯内存/无研究库）时静默跳过。同日重复运行按上面的闸门覆盖：
// 状态/档位变化立刻写，同类快照最多 riskDailyRefreshEvery 回写一次。
// English: P8 — persist today's risk-tier snapshot into the research DB's market_risk_daily.
// Same-day reruns overwrite: any change to the semantic state (emotion / market state / tier /
// reasons / max-position tier / ladder height) writes immediately; an identical snapshot is
// re-flushed at most every riskDailyRefreshEvery so the round-to-round inputs stay fresh.
func (e *Engine) persistRiskDailyToday(row store.MarketRiskDailyRow) {
	if e.d1Store == nil || row.TradeDate == "" {
		return
	}
	fp := riskDailyFingerprint(row)
	now := time.Now()
	macroDailyGuardMu.Lock()
	if macroDailyGuardDay == row.TradeDate && macroDailyGuardFP == fp &&
		now.Sub(macroDailyGuardAt) < riskDailyRefreshEvery {
		macroDailyGuardMu.Unlock()
		return
	}
	macroDailyGuardDay, macroDailyGuardFP, macroDailyGuardAt = row.TradeDate, fp, now
	macroDailyGuardMu.Unlock()
	if err := e.d1Store.UpsertMarketRiskDaily(row); err != nil {
		// 写失败不能把闸门留成"已写"：下一轮必须重试，否则库里会停在更旧的一行。
		macroDailyGuardMu.Lock()
		macroDailyGuardAt = time.Time{}
		macroDailyGuardMu.Unlock()
		log.Printf("[engine] §P8 风险档日级留痕失败: %v", err)
	}
}

// nanPtr 把 NaN 转为 nil（供落库 NULL 语义：缺失=弃权，不当 0）。
// English: maps NaN to nil for NULL persistence (missing = abstain, never a fake 0).
func nanPtr(x float64) *float64 {
	if x != x { // NaN
		return nil
	}
	v := x
	return &v
}

// posPctPtr 仓位档指针：<=0（状态机未启用/未算出）存 NULL，绝不当成 0% 目标仓位落库。
// 为什么单独一枚而不是复用 nanPtr：0 在 nanPtr 里是合法值，而这里 0 的语义是"没有读数"，
// 落成 0 会让下游 posRel 除零或把"未启用"读成"目标满仓为零"，两种都是伪造读数。
// English: a 0/absent max-position tier is stored NULL, never as a fabricated 0%.
func posPctPtr(x float64) *float64 {
	if x != x || x <= 0 { // NaN or "state machine off"
		return nil
	}
	v := x
	return &v
}

// maxLadder 涨停池最高连板数（§P2.3 市场状态机输入）。English: max board height in the pool.
func maxLadder(pool []data.LimitUpStock) int {
	m := 0
	for _, s := range pool {
		if s.LianBan > m {
			m = s.LianBan
		}
	}
	return m
}

// SignalQualityRecord 记录一个信号结果样本（§P2.5）：按 战法×板块×新闻类型×情绪相位 分桶。
// 归因方（引  擎对信号做胜负判定后）调用；开关关闭时仍累积（启用即用），不影响打分。
// English: records one signal-outcome sample (P2.5) bucketed by tactic×sector×news-type×phase.
// Called by the attribution side after win/loss judgment; samples always accumulate.
func (e *Engine) SignalQualityRecord(tactic, sector, newsType, phase string, hit bool) {
	tb := e.signalQualityTable()
	if tb == nil {
		return
	}
	tb.Update(research.MakeQualityKey(tactic, sector, newsType, phase), hit)
}

// SignalQualityRecordKey §DYN-SIZE P3：按**已组装好的分桶键**回喂一条结果样本。
// 为什么需要键直传版：结果是在信号触发后（前瞻窗到期）才判定的，那时情绪相位/板块早已推进，
// 现算的键会与登记时的键不同——必须用登记时快照下来的键（signal_quality_track.go）。
// English: feeds an outcome back by the key snapshotted at signal time (the live dimensions have
// moved on by the time the forward window matures).
func (e *Engine) SignalQualityRecordKey(key research.QualityBucketKey, hit bool) {
	tb := e.signalQualityTable()
	if tb == nil {
		return
	}
	tb.Update(key, hit)
}

// SignalQualityWeight 返回分桶权重乘子（§P2.5）；未达最小样本或未开启时恒 1.0。
// English: returns the bucket weight multiplier (P2.5); 1.0 below MinSample or when disabled.
func (e *Engine) SignalQualityWeight(tactic, sector, newsType, phase string) float64 {
	tb := e.signalQualityTable()
	if tb == nil {
		return 1.0
	}
	return tb.Weight(research.MakeQualityKey(tactic, sector, newsType, phase))
}

// signalQualityTable 按 DynWeight 开关返回信号质量表；开关关闭返回 nil（不参与权重）。
func (e *Engine) signalQualityTable() *research.SignalQualityTable {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.DynWeight }) {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.signalQuality == nil {
		e.signalQuality = research.NewSignalQualityTable(0)
	}
	return e.signalQuality
}

// parseEventTime 解析新闻 Datetime；失败时返回零时间（仅日志展示用）。
func parseEventTime(dt string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", dt, cntime.Loc)
	if err != nil {
		return time.Time{}
	}
	return t
}

// normalizeCode 规整股票代码：去除交易所后缀（.SH/.SZ 等），保留 6 位纯数字。
// English: normalizes a stock code by stripping any exchange suffix, keeping the 6-digit form.
func normalizeCode(code string) string {
	if i := strings.IndexByte(code, '.'); i > 0 {
		return code[:i]
	}
	return code
}

// AuctionStrength 返回某代码最近一轮竞价强度分（§P1.2；非竞价窗口或未开启时返回 0）。
// 供战法代理开盘窗口（9:30-10:00）确认/观察与外部展示消费。
// English: returns the latest auction strength score for a code (P1.2; 0 outside the auction
// window or when disabled). Consumed by the combat agent's open-window confirmation/observation.
func (e *Engine) AuctionStrength(code string) float64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if len(e.auctionStrengths) == 0 {
		return 0
	}
	return e.auctionStrengths[normalizeCode(code)]
}

// containsStr 判断字符串切片是否包含目标。
func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// mergeStr 合并两个字符串切片（去重，保留顺序）。
func mergeStr(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(a, b...) {
		if s == "" || containsStr(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// bearHitCodes 收拢本轮全部利空标的（利空板块领跌股 + 利空个股），返回 code→true 映射。
// 供持仓利空提醒使用：凡命中该集合的持仓提示卖出。
func bearHitCodes(sr *strategy_engine.StrategyResult) map[string]bool {
	out := make(map[string]bool)
	for _, bs := range sr.BearSectors {
		for _, code := range bs.LeadStocks {
			out[code] = true
		}
	}
	for _, code := range sr.BearStocks {
		out[code] = true
	}
	return out
}

// bearHitReasons 返回 利空个股 → 归因说明 的映射（E4：利空归因持仓抛售提醒用）。
// 说明拼接命中的利空板块名、上榜原因与关联新闻标题，供"利空归因到持仓"时向用户解释为何抛售。
// English: returns a map of bearish stock → attribution reason (E4: bearish-attribution sell alerts).
// The reason concatenates the hit bear sector name, its listing reason and linked news titles so the
// user understands why their holding should be sold.
func bearHitReasons(sr *strategy_engine.StrategyResult) map[string]string {
	out := make(map[string]string)
	for _, bs := range sr.BearSectors {
		desc := bs.Name
		if bs.Reason != "" {
			desc += "(" + bs.Reason + ")"
		}
		if len(bs.NewsTitles) > 0 {
			desc += " 事件:" + strings.Join(bs.NewsTitles, ";")
		}
		for _, code := range bs.LeadStocks {
			if prev, ok := out[code]; ok {
				out[code] = prev + " | " + desc
			} else {
				out[code] = desc
			}
		}
	}
	for _, code := range sr.BearStocks {
		if _, ok := out[code]; !ok {
			out[code] = "利空个股事件"
		}
	}
	return out
}

// shortSellMark §SHORT-2 做空战法卖出标记（交易日 + 触发战法名）。
// English: §SHORT-2 bear-tactic sell mark — trading day plus the triggering tactic name.
type shortSellMark struct {
	Day    string // 标记当日交易日（YYYY-MM-DD）（the trading day the mark was stamped）
	Tactic string // 触发战法中文名（如「放量破位」）（display name of the tactic that fired）
}

// markShortSell §SHORT-2 记录做空战法对某股的 sell 标记（纯code → 战法名/交易日）。
// 主循环每轮命中即刷新（保留当日最新战法名）；跨交易日自然失效（消费方比对交易日）。
// English: §SHORT-2 — stamp a bear-tactic sell mark for a code (pure code → tactic/trading-day);
// refreshed each round it fires, and the consumer drops stale marks from another trading day.
func (e *Engine) markShortSell(code, tactic string) {
	pure := pureTsCode(code)
	if pure == "" {
		return
	}
	e.shortSellMarksMu.Lock()
	defer e.shortSellMarksMu.Unlock()
	if e.shortSellMarks == nil {
		e.shortSellMarks = make(map[string]shortSellMark)
	}
	e.shortSellMarks[pure] = shortSellMark{Day: data.TradingDayDate(e.nowTime()), Tactic: tactic}
}

// shortSellMarkOf §SHORT-2 查询某股当日有效做空 sell 标记（跨日自动视为无效）。
// English: §SHORT-2 — the valid same-trading-day bear sell mark for a code, empty otherwise.
func (e *Engine) shortSellMarkOf(code string) (shortSellMark, bool) {
	e.shortSellMarksMu.Lock()
	defer e.shortSellMarksMu.Unlock()
	m, ok := e.shortSellMarks[pureTsCode(code)]
	if !ok || m.Day != data.TradingDayDate(e.nowTime()) {
		return shortSellMark{}, false
	}
	return m, true
}

// shortTacticCloseAdvices §SHORT-2 把当日做空战法 sell 标记转换为实盘清仓级建议（止损类，
// Source=short_tactic），供 autoExecuteRealSells 复用门槛（mode=auto+auto_sell）/幂等键/
// 剩余量扣减，syncTradeLevelAlerts 复用 P1 强提醒。跳过已有止损级建议的码（避免双触发）
// 与行情缺失的持仓（宁可不卖）。
// English: §SHORT-2 — convert same-trading-day bear-tactic sell marks into 止损-class live advices
// (Source=short_tactic) so the existing auto-sell gates/idempotency/remaining-qty logic and the P1
// strong-reminder channel apply unchanged; codes already carrying a stop-loss advice are skipped
// (no double trigger), and holdings without a live quote are never sold.
func (e *Engine) shortTacticCloseAdvices(positions []store.RealPosition, advices []trading.PositionAdvice, quotes map[string]*data.StockInfo) []trading.PositionAdvice {
	var out []trading.PositionAdvice
	for i := range positions {
		p := &positions[i]
		if p.Qty <= 0 {
			continue
		}
		mark, ok := e.shortSellMarkOf(p.TsCode)
		if !ok {
			continue
		}
		dup := false
		for _, a := range advices {
			if a.Code == pureTsCode(p.TsCode) && a.Action == "止损" {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		q := quotes[pureTsCode(p.TsCode)]
		if q == nil || q.Price <= 0 {
			continue // 无实时价不下单（宁可不卖）（no live quote → never sell）
		}
		profitPct := 0.0
		if p.CostPrice > 0 {
			profitPct = (q.Price - p.CostPrice) / p.CostPrice * 100
		}
		out = append(out, trading.PositionAdvice{
			Code:      pureTsCode(p.TsCode),
			TsCode:    p.TsCode,
			Name:      p.Name,
			Qty:       p.Qty,
			Action:    "止损",
			Level:     "高",
			Reason:    fmt.Sprintf("做空战法「%s」判定走弱，自动清仓持仓", mark.Tactic),
			RefPrice:  q.Price,
			ProfitPct: profitPct,
			// §SIGNAL-ATTRIBUTION：主战法必须是**持仓入场战法**（这笔仓是谁开的），
			// 触发卖出的做空战法移进副位——旧实现把 mark.Tactic 顶在主位上，
			// 结果"什么战法"答的是卖点而不是买点，持仓页会读成"放量破位的仓位"。
			Strategy:        p.Strategy,
			StrategyType:    p.Strategy,
			StrategyName:    adviceStrategyNameFor(p.Strategy),
			TriggerStrategy: mark.Tactic,
			SignalKind:      store.SignalKindSellStop,
			// 做空战法清仓是**战法判定走弱即市价处置**，没有像多头那样的成本比例线；
			// 因此"什么价做"标缺数（前端显示「—」），不拿现价冒充线价（RefPrice 已单独承载现价）。
			SignalPriceSource: store.SignalPriceMissing,
			GeneratedAt:       e.nowTime(),
			Source:            "short_tactic",
		})
	}
	return out
}

// adviceStrategyNameFor 战法展示名：形态走中文名，因子直接 fac_160，其它原样。
func adviceStrategyNameFor(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "fac_") {
		return id
	}
	return combat_agent.StrategyDisplayName(id)
}

// autoExitReportSells FIX#15 report 账本自动执行卖出（对用户手动录入报表持仓/未进纸面引擎的持仓生效）：
// close→rpt.LogExit 全平（自动镜像盈亏）；trim→rpt.SellLot 半仓（每码每日一次 reportTrimDone 去重）。
// 只处理「全局纸面引擎 e.paper 未持有」的 code——已由 paper 账本自动卖出的不再重复处理，避免双账簿重复卖。
// 行情缺失跳过（与 paper autoSellLocked 同口径：宁可不卖也不以错误价格记账）。
// English: auto-exits report-book holdings (manual/未进 paper 账本) on sell signals — close→LogExit full,
// trim→SellLot half once per code per day (reportTrimDone). Only codes the global paper engine does NOT
// hold are handled (paper already auto-sells its own), avoiding double-selling both books. Missing quotes skip
// (same stance as paper autoSellLocked: better not to sell than to book at a wrong price).
func (e *Engine) autoExitReportSells(sells []combat_agent.Signal, quotes map[string]*data.StockInfo) {
	e.mu.RLock()
	paper := e.paper
	e.mu.RUnlock()
	if e.rpt == nil || len(sells) == 0 {
		return
	}
	// 构建待执行的卖出动作（code → act），仅保留纸面引擎未持有的
	plan := make(map[string]string, len(sells))
	for _, s := range sells {
		act := combat_agent.SellAction(s)
		if act != "" {
			if paper != nil && paper.Enabled() && paper.Holds(s.Code) {
				continue // 纸面账本已持有，由 paper 自动卖,避免双账簿重复
			}
			plan[s.Code] = act
		}
	}
	if len(plan) == 0 {
		return
	}
	now := time.Now()
	td := data.TradingDayDate(now)
	e.reportTrimDoneMu.Lock()
	defer e.reportTrimDoneMu.Unlock()
	if e.reportTrimDone == nil {
		e.reportTrimDone = make(map[string]string)
	}
	// 遍历 report 账本持仓，命中计划动作且行情有效时执行卖出。
	for _, pos := range e.rpt.HeldPositions() {
		act, hit := plan[pos.Code]
		if !hit || pos.Code == "" {
			continue
		}
		q, ok := quotes[pos.Code]
		if !ok || q == nil || q.Price <= 0 {
			continue // 无实时价不自动卖（宁缺毋错价）
		}
		reason := "自动卖出"
		if act == "trim" {
			// trim：半仓（整手向下取整），每码每交易日最多一次
			if e.reportTrimDone[pos.Code] == td {
				continue
			}
			half := int(pos.Quantity) / 2 / 100 * 100
			if half <= 0 {
				continue // 持仓不足两手半仓无意义，留给 close 类信号处理
			}
			e.rpt.SellLot(pos.SignalID, q.Price, float64(half))
			reason = "自动减仓"
			e.reportTrimDone[pos.Code] = td
		} else if act == "close" {
			e.rpt.LogExit(pos.SignalID, q.Price, reason)
		}
		log.Printf("[engine] report 账本自动%s %s(%s) 价%.2f act=%s", reason, pos.Code, pos.Name, q.Price, act)
	}
}

// pushFriendLegAlert 在远端执行腿不可用时，同时通知**该账号本人**与**平台管理员**（B-N10）。
// 只推 owner 手机是不够的：朋友的腿掉了他自己不知道，还在那儿等成交；
// 只推给他一个人也不够：那台机器没人会去修。两条都要，且只在状态跳变时推。
// 别名口径与 §GAP2-W2 一致（私有告警 Alias=归属账号 uid，公共告警走默认别名＝owner 手机）。
// 纯读 + 幂等：不改变任何交易状态；notifier 未接入（测试/精简装配）时静默跳过。
func (e *Engine) pushFriendLegAlert(state int) {
	if state < 2 {
		e.friendLegPushed = 0
		return
	}
	if state == e.friendLegPushed {
		return // 同一状态不重复推（5s 一轮会刷屏）
	}
	e.friendLegPushed = state
	if e.notifier == nil {
		return
	}
	uid := e.UserID()
	what := "远端执行腿不可达"
	doSth := "查那台机器是否开机、QMT 与网关进程是否在、overlay 隧道是否通"
	if state == 3 {
		what = "远端执行腿撤销未触达"
		doSth = "钥匙已注销但没能打到那台机器：当日已不再推新单，需人工停腿并清空待发指令"
	}
	body := fmt.Sprintf("账号 %s：%s。%s（腿状态值=%d，读数见 /api/qmt/state.friend_leg_state）", uid, what, doSth, state)
	e.notifier.Push(notify.Message{Level: notify.LevelHigh, Title: what, Content: body, Alias: uid})
	e.notifier.Push(notify.Message{Level: notify.LevelHigh, Title: what + "（账号 " + uid + "）", Content: body, Alias: ""})
}
