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
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cluster"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/server"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy_engine"
	"quant-trading-v2/internal/trading"
)

// Package engine 顶层编排引擎：持有全部子代理（NewsAgent/StrategyAgent/SectorAgent/CombatAgent），
// 每 5 分钟驱动一次完整流水线：新闻拉取 → Stage0/Stage1/Stage2 → 固化 → 板块验证 → 战法扫描 → 信号聚合 → SSE 广播。
// 各子模块只输出结果，不直接相互调用；引擎是唯一的编排者，控制流程顺序、阈值过滤和状态同步。
// English: top-level orchestrating engine that holds all sub-agents (NewsAgent/StrategyAgent/SectorAgent/CombatAgent).
// Drives a full pipeline every 5 minutes: news pull → Stage0/1/2 → fixation → sector verification
// → strategy scanning → signal aggregation → SSE broadcast.
// Sub-modules only output results; they do not call each other directly.

// llmDegradeCount 包级 LLM 降级计数：累计因 LLM 不可用/限流/失败而退化为中性(或规则兜底)的次数，
// 供运维观测 LLM 异常频率（结合日志与 /api/debug）。默认相关个股/板块降级为中性占位，但保证日志可见。
// （llmDegradeCount is a package-level counter of LLM-degradation events (LLM down/throttled/failed) where
// affected stocks/sectors fall back to a neutral placeholder; it lets ops monitor LLM anomaly frequency.）
var llmDegradeCount int64

// Engine 顶层编排引擎，持有全部子代理引用与利好/利空开关。
// 它是唯一被允许跨模块调用的对象：把新闻流水线、板块验证、战法扫描与信号聚合串联成一条完整链路。
type Engine struct {
	mu sync.RWMutex // 保护全部可变字段的读写锁（多 goroutine：主循环 + 近实时打分循环 + SSE/HTTP 调用）

	// consultBlockCache 咨询数据块按代码缓存（§生产 20260916）：数据上下文改为无条件注入后，
	// 咨询可任意频次触发，单次单股 4 次外部行情调用必须收敛；60s 新鲜度对咨询足够。
	// consultBlockMu 保护该 map（与 mu 分开，避免行情慢调用阻塞引擎主锁）。
	// §FIX-6(20260919 批四)：consultFlight 为同代码 single-flight（并发首查只穿透一路行情），
	// consultBlockCache 加条数上限（超限淘汰最旧，防无界增长）。
	consultBlockMu    sync.Mutex
	consultBlockCache map[string]consultBlockEntry
	consultFlight     map[string]*consultBlockFlight
	// consultBlockLoad §FIX-6 测试缝：非 nil 时替代 buildStockBlockUncached 作为穿透加载器
	// （单测用它统计并发穿透次数；生产恒 nil 走行情源直调）。
	consultBlockLoad func(code, name string) string

	// lastAlertEval §WS-L 阈值告警评估节流时间戳（scoreCycle 每 30s 跑一轮）。
	lastAlertEval time.Time

	marketAPI *data.MarketAPI // 行情 API（实时价/K线/资金流/涨停池）
	// industryFn §DYN-SIZE-v3 行业查询测试缝：非空时优先于 marketAPI.GetStockIndustry，
	// 让动态预算的行业额度可在离线单测中验证（生产恒 nil，走行情源直调）。
	// English: test seam for industry lookup used by the v3 dynamic budget; production leaves it nil
	// and falls back to marketAPI.GetStockIndustry.
	industryFn func(code string) string
	// sectorMap §FLOW-SECTOR-JOIN 逐票板块连接键（code → 东财板块名，日级）。
	// 与 industryFn 刻意分家：后者是证监会门类（集中度桶），与 sector_delta 的键交集为空。
	// nil＝未装配 ⇒ sectorDeltaFor 退回 industryFn（今天的行为），绝不因此改判。
	// English: per-stock sector join key (EastMoney board name); nil falls back to industryFn.
	sectorMap *data.SectorMapCache
	// clusterCache §T-COST B3 日收益序列的日级缓存（见 cluster_gate.go）。
	// 独立锁：这里要发 SQL，不能把引擎主锁按在磁盘 IO 上。
	// English: §T-COST B3 per-trading-day cache of daily returns; own lock because it does SQL.
	clusterCache clusterReturnCache
	// clusterLoad §T-COST B3 收益序列加载的测试缝：非空时替代 loadClusterSeries
	// （生产恒 nil，走真实日线；单测用它构造"两只高度相关/一只缺数据"的确定性场景）。
	// English: test seam replacing the daily-return loader; production leaves it nil.
	clusterLoad func(code string) (cluster.Series, bool, bool)
	// §MARKET_RISK_GATE P0 风险盘口主源：注入多源协调器后，涨停池等盘口统计走 hithink 主源、
	// 东财兜底；未注入（nil）或 riskHithink=false 时全部回落旧的 e.marketAPI 东财直连。
	// English: multi-source coordinator for the risk boards — once injected, board stats route
	// through hithink primary + EastMoney fallback; nil or riskHithink=false reverts to EM-direct.
	coordinator *data.DataCoordinator
	riskHithink bool
	// §BUG-STATE 最近一帧市场状态机的研判质量（有效票/总票）：0/0=还没跑过。
	lastStateVotes      int
	lastStateVotesTotal int
	// §MARKET_RISK_GATE P2 指数均线斜率日级缓存（趋势斜率日内不变，避免每轮重复拉指数日K）：
	// maSlopeDay 记录已算交易日，跨日才重算；未注入源/取数失败时保持 NaN 弃权。
	// English: daily cache of index MA slopes (trend slope is intraday-invariant; recompute only on a
	// new trading day; NaN abstain when no source or on failure).
	maSlopeDay string
	maSlope20  float64
	maSlope60  float64
	// §W-09：炸板率 60 秒 TTL 缓存。T 行情门默认开启后，这个函数从"只在定权开关打开时才跑"
	// 变成**每轮都跑**，不加缓存就是 5 秒一次打 PoolLimitBreak。炸板率一分钟内不会变。
	// 失败（NaN）也按"这一分钟内问过了"缓存，避免上游抖动时反而被打得更凶。
	// English: 60s TTL cache for the break rate — it now runs every cycle with the T gate on by default.
	brkRateAt  time.Time // 上次真实取数时刻
	brkRateVal float64   // 上次取数结果（含 NaN）
	brkRateDay string    // 交易日（跨日丢弃，避免昨天的读数关掉今天的 T）
	// ── §DYN-SIZE 动态仓位快照与读数缓存 ────────────────────────────────────────────
	// 全部由 assembleRegime 装配，live/paper 策略快照经 currentRegime 共享（短 TTL）。
	// 指数读数日级/短 TTL 缓存，绝不逐信号打上游（§SIGBATCH 教训）。
	// English: §DYN-SIZE regime snapshot + reading caches, assembled by assembleRegime and shared
	// by the live/paper policy snapshots; index reads are cached, never fetched per signal.
	lastRegime     signalctl.Regime // 最近一轮装配的市场环境快照
	lastUpRatio    float64          // 主循环最近一轮真实上涨占比（NaN=弃权，供广度因子）
	idxQuoteDay    string           // 大盘涨跌幅读数所属交易日 YYYYMMDD
	idxQuotePct    float64          // 大盘最近一个交易日涨跌幅 %（NaN=未取到）
	idxQuoteAt     time.Time        // 大盘读数取数时刻（短 TTL，防每轮打上游）
	idxQuoteSrc    string           // §INDEX-BLIND 这份点位是谁给的（eastmoney|sina|tencent；空=没取到）
	idxQuoteStale  bool             // §INDEX-BLIND 是否为 last-known-good 回退值（陈旧但真实 ≠ 盲区）
	blindLogKey    string           // §INDEX-BLIND 上次打 §DYN-BLIND 时的维度组合（组合变了要立刻出声）
	blindLogAt     time.Time        // §INDEX-BLIND 上次打 §DYN-BLIND 的时刻（60s 节流，防每轮刷屏）
	idxTrendBroken bool             // 大盘趋势破位（日级缓存，止损两态判别用）
	idxTrendDay    string           // idxTrendBroken 的缓存交易日
	// §FLOW-FACTOR-DAILY 量比腿盘中缓存（方案 B 2026-11-19）：当日累计额盘中随指数日 K 更新，
	// 故按 30s TTL 重取（对齐 indexChangePctNow），不再同日一次；资金流腿另走 store 当日行。
	flowFactorAt     time.Time                 // 上次取数时刻（TTL 判据）
	flowFactorVolRow *store.FlowFactorDailyRow // 当日量比腿读数（nil=取数失败/弃权）
	flowFactorMu     sync.RWMutex              // 缓存自己的锁（不占 e.mu，装配路径只做点查）
	// 可注入的指数量额序列源（nil→marketAPI.IndexAmountSeries）；单测注入桩数据离线跑通。
	// today=北京今日（YYYY-MM-DD）：取数层据此把"末根非今日"的断更源判失败、继续降级。
	indexAmountSeriesFn func(n int, today string) ([]data.IndexAmountDay, string, error)
	// §SIDE-FLOW-PROXY 替补腿总闸的可注入读数（nil→config 编译期常量 true）。
	// 仅测试注入 false 钉住"关掉替补腿 ⇒ 大盘腿失败即不采样"的旧行为退路；生产不写这个字段。
	sideProxyEnabledFn func() bool
	// §FLOW-MONEY 资金流腿缓存（60s TTL，2026-11-19 云端实现）：大盘 delta 全局（写
	// flow_factor_daily 走 Regime），板块 delta 逐票（内存 map 按行业名查，写 sector_flow_daily 留痕）。
	flowMoneyAt    time.Time          // 上次资金流取数时刻（TTL 判据）
	flowMoneyDay   string             // flowMoneyDelta 所属北京日（跨日重取）
	flowMoneyMu    sync.RWMutex       // 资金流缓存锁
	sectorDeltaDay string             // sectorDeltaMap 所属北京日（跨日作废）
	sectorDeltaAt  time.Time          // sectorDeltaMap 写入时刻（A8-4：超 flowLKGMaxAge 即作废）
	sectorDeltaMap map[string]float64 // 板块名 → 当日资金流 delta∈[-1,1]（缺=该板块弃权）
	// §SECTOR-FACTOR（2026-12-08）板块四象限 state 缓存。**绝不与上面 sectorDelta* 共用同一组变量**：
	// 两个日级读数各有各的刷新时机（资金流盘中 60s 刷、象限表一天只由烘参写一次），
	// 共用一个 day 变量就会互相擦掉。共用同一把 flowMoneyMu（同族日级缓存，锁粒度一致）。
	// English: sector-quadrant state snapshot cache. Deliberately separate from sectorDelta* — the two
	// day-level readings refresh on different clocks, so sharing a day var would erase one another.
	sectorStateDay string            // sectorStateMap 所属观测日（紧凑 YYYYMMDD，取自 MAX(day)）
	sectorStateMap map[string]string // 板块名 → state（缺键=该板块弃权；空串 state 同样弃权）
	sectorStateAt  time.Time         // 上次读库时刻（陈旧重试窗，最多分钟一次）
	// §SECTOR-FACTOR 缺口 B（2026-12-09）：象限腿**自己的连接键**（6 位码 → 板块名），
	// 来源 live.db.sector_members（L2 优先、csrc 回落）——与 sectorStateMap 的键同源。
	// ★ 绝不能用 data.SectorMapCache（东财名）代替：csrc 回落态下两侧名字不同源，
	//   查不到就整层静默弃权；而资金流板块腿又必须继续用东财名 join sector_flow_daily。
	// English: the quadrant leg's own join key from sector_members (same taxonomy as
	// sectorStateMap). Never substitute the EastMoney sector_map here.
	quadSectorMap map[string]string // 6 位码 → 板块名（缺键=该票弃权）
	quadSectorAt  time.Time         // 上次读库时刻（5 分钟限速，失败也限速）
	// §292 §FLOW-RESILIENCE A8-3/A8-4/A8-5（2026-12-02）：降频等级、整轮成败计数、同日 LKG、
	// 相位错开。全部挂在 flowMoneyMu 下，与上面的 TTL 缓存同一把锁（同一次刷新的状态必须一致）。
	flowFailStreak  int           // 连续整轮失败轮数（成功清零）
	flowOKStreak    int           // 连续整轮成功轮数（失败清零）
	flowDowngrade   int           // 降频等级 0/1/2（0=60s、1=180s、2=600s）
	flowPhaseArmed  bool          // 相位错开是否已开始计时
	flowPhaseBase   time.Time     // 相位计时起点（首轮 fillFlowMoney 时刻）
	flowLKFMktPct   float64       // 大盘净流入率 LKG（最后一次成功值）
	flowLKFMktDelta float64       // 大盘 delta LKG
	flowLKFSecPct   float64       // 板块聚合净流入率 LKG
	flowLKFSecDelta float64       // 板块聚合 delta LKG
	flowLKFAt       time.Time     // LKG 写入时刻（大盘与板块各一份，取各自时刻）
	flowLKFDay      string        // LKG 所属北京日（跨日作废，绝不跨日沿用）
	flowLKFMktOK    bool          // 大盘 LKG 是否有值
	flowLKFSecOK    bool          // 板块 LKG 是否有值
	flowMktStale    bool          // 本轮大盘读数是否来自 LKG（陈旧）
	flowMktAge      time.Duration // 本轮大盘读数的年龄（LKG 时=now-at，新鲜时=0）
	flowMktSrc      string        // 本轮大盘读数来源：fflow / lkg
	// §ADAPTIVE-THROTTLE §5.5（2026-12-12）：落库最小间隔的判据状态（常量 flowWriteMinInterval）。
	// TTL 缩短只该加快**取数**；没有这道闸，Fast 档会让 flow_factor_daily 的 upsert 次数翻倍。
	// 与上面那组同锁：判据与"上次写成的时刻"必须是同一次刷新的观察。
	flowWriteAt      time.Time    // 上次成功落库时刻（同 day 才有效）
	flowWriteDay     string       // flowWriteAt 所属北京日（跨日重置）
	flowWriteSkipped atomic.Int64 // 因最小间隔跳过落库的轮数（进程内累计，读数用）
	// §ADAPTIVE-THROTTLE（2026-12-12）：上游健康登记处。nil ⇒ 回落 data.Throttle() 进程级单例
	// （bare &Engine{} 用例与旧装配路径仍然可用，不会因为"没注入"而变成第二套判据）。
	throttle *data.Registry
	// §SIDE-POLICY-20261124：固定 30 分钟资金流桶、09:30 缺口、13:00 加急 latch 与载体快照。
	dataDir           string
	sideMu            sync.RWMutex
	sideFlow          sideFlowState
	sideState         signalctl.SidePolicyState
	sideLatestPath    string
	sideUrgentReqPath string
	// §POSITION-LAYER A7（2026-12-02）：市场级侧策略的根级真源/租约/加急脏表。
	// 账号目录那两份仍写（迁移期兼容），但**采样权**只有持租约的引擎有。
	marketSidePath   string
	marketLeasePath  string
	marketUrgentPath string
	sideLeaseMu      sync.Mutex // 保护下面的租约缓存（与 sideMu 分开：租约每轮都碰）
	sideLeaseAt      time.Time
	sideLeaseMine    bool
	sideFollowMu     sync.Mutex // 跟随者读根级文件的 5s 缓存
	marketSideAt     time.Time
	marketSideOK     bool
	// §A7-6 / B7（2026-12-03）：资金流写库收敛到持租约者的观测读数。
	// 两个计数器是累计值（进程内，重启归零），租约 owner/age 由 lease 文件现读。
	flowWriterSkipped    atomic.Int64
	flowSnapshotReadFail atomic.Int64
	sideLastWrite        time.Time
	sideLastBody         string
	// §SIDE-FLOW-PERSIST 2026-11-30：当日采样状态落盘（重启不再清零桶/锚/latch）。
	// 空路径＝纯内存（单测与 dataDir 为空时），落盘腿整体短路。
	sideFlowPath    string
	sideFlowSaved   string    // 上次落盘的 durable 指纹（不含 Last）；相同且未到心跳就不写
	sideFlowSavedAt time.Time // 上次落盘时刻（心跳判据）
	// sideLeftObs 强左侧连续观察按日、通道、代码与规则分键；只在侧策略启用时记录。
	sideLeftObs map[string][]signalctl.SideObservation
	// 可注入的资金流取数缝（nil→marketAPI 同名方法）；单测注入桩数据离线跑通。
	indexMoneyFlowFn func() (*data.FlowDay, error)
	sectorListFn     func() ([]data.SectorInfo, error)
	// §FLOW-MONEY 资金路选 A（2026-11-19 owner 裁决）：广州对东财全族在 TLS 层被 RST，
	// 盒子可达 ⇒ 优先经盒子 /flow/money 中继取数；未装配或中继失败才落回直连腿。
	// 中继优先的理由不只是"能连上"：它带 TTL 缓存，能把"每轮给几百只票各取一次"的风暴
	// 挡在盒子那一层，而不是原样搬到广州自己打东财（那样照样被 RST）。
	flowProxy *data.FlowProxy
	// §292 A8-7 多节点取数链（owner 2026-12-02 追加裁决）：盒子先取、广州直连兜底。
	// 与 flowProxy 并存不冲突：节点链管"多台盒子轮转"，flowProxy 是单台（owner 那台）的老形态，
	// 装配侧只会二选一（有节点链就不用单台代理），运行期两者互斥。
	flowNodes    *data.FlowNodeChain
	holidayDay   string // 节前窗口读数缓存交易日
	holidayProbe data.HolidayWindowProbe
	// regimeReadoutDay §DYN-SIZE 每日 shadow 读数去重（YYYYMMDD，每日一行）。
	regimeReadoutDay string
	// riskPoolReadoutDay §C6 跌停/炸板池影子读数去重（YYYYMMDD，每日一行）。
	riskPoolReadoutDay string
	// conceptSyncDay §C1-V2 概念库每日同步去重（YYYYMMDD；异步执行，不阻塞主循环）。
	conceptSyncDay string
	// macroLeadProbeDay §DYN-SIZE P4 前瞻窗/日历覆盖读数去重（YYYYMMDD，每日一行）。
	// English: §DYN-SIZE P4 daily dedup for the lead-window / calendar-coverage readout.
	macroLeadProbeDay string
	// equitySnapAt / equitySnapDayByUser / equitySnapFinalDay §MARKET-SCALE-ACCOUNT-CAP
	// （2026-12-23）：按账号的权益日快照节流（30s）与当日终值标记，e.mu 保护。
	// 同日允许 upsert 覆盖最新值；收盘窗内强制写一次终值并置 final 标记（每账号每日一次）。
	// English: per-account equity snapshot throttle state (30s), last written day and final-write marker.
	equitySnapAt        map[string]time.Time
	equitySnapDayByUser map[string]string
	equitySnapFinalDay  map[string]string
	// industryWarmDay §INDUSTRY-DAY-CACHE（2026-11-18）行业名按日预热的去重日（YYYY-MM-DD）。
	// 首轮撮合前于锁外预热"本轮信号 + 持仓"的行业名，让 paper 写锁内的 industryOf 全命中
	// data.MarketAPI 的当日缓存（零 I/O）。跨日重新预热一次——这就是"每日盘后刷新"的落点。
	// English: day-keyed one-shot pre-warm of industry names, run OUTSIDE the ledger lock before
	// the first paper fill, so every in-lock industryOf hits the day cache instead of hitting HTTP.
	industryWarmDay string
	// accountProbeFn §DYN-SIZE 账户级读数探针（registry/main 注入：回看窗止损次数 / 权益回撤 /
	// 总仓位占比）。nil=未注入 → AccountState 保持零值（各上限因子弃权），不影响任何裁定。
	// English: §DYN-SIZE account-level reading probe (injected by registry/main); nil = abstain.
	accountProbeFn func(userID string) (stopLosses int, drawdown float64, totalPosPct float64, ok bool)
	newsAgent      *newsagent.Agent        // 新闻代理（拉取 + Stage0/1/2 归因分析）
	strategy       *strategy_engine.Engine // 策略引擎（事件归因 → 评分池 → 行情数据）
	sectorAgent    *sector_agent.Agent     // 板块验证代理（战法扫描前做板块真伪验证）
	combatAgent    *combat_agent.Agent     // 战法代理（8a/8b 打分 + 多战法信号扫描）
	agg            *display.Aggregator     // 看板聚合器（SSE 数据源）
	rpt            *report.Report          // 持仓/交易报表（止盈止损提醒依赖）
	stockTracker   *data.StockTracker      // 个股跟踪池（8a/8b 入池与失效管理）
	wlMgr          *data.WatchlistManager  // 用户自选股管理
	sse            *server.SSEBroker       // SSE 广播器（推送打分/信号到前端）
	llmClient      *llm.Client             // LLM 客户端（D1 评分 / 标题党校正）
	ths            *data.THSClient         // 同花顺客户端（板块名单/行情表/实时报价降级）
	scanner        *data.SectorScanner     // 板块扫描器（板块名单索引，板块验真与归因校验依赖）

	userID string // 账号 ID（多账号独立引擎：该引擎只计算本账号的信号/评分）（Account ID; in multi-account mode this engine computes only this account's signals/分 scores）
	// A3-3：该引擎是否为"实盘专属"（share_engine_live 关闭且名额已批）。
	// 只有专属引擎的实盘归属才是 userID；共享引擎仍走 primaryMember（管理员成员），
	// 这样开关缺省开时今天的行为逐字不变。
	liveOwnerID string
	// §WMQ-1（20260917）：共享引擎的 QMT 配置热同步源账号（首建/管理员成员，registry 注入）。
	// 旧行为：共享引擎 userID=="" 时 syncAccountConfig 直接 return——QMT 配置从不进入
	// 待生效队列 QueueConfigUpdate，交易时段 ApplyPendingConfig 无可消费、executor
	// 类型（Noop↔QMTClient）也无法切换，需要重启进程才生效（资损敏感缺口）。
	// 语义：共享引擎的 QMT 控制器归属 primaryMember（FIX#11 契约），热同步按该账号
	// 的 GetQMTConfigFor 读取——与构建期 registry.go:802 同源。
	qmtCfgUserID string   // 空 = 独占引擎，用 e.userID；非空 = 共享引擎，按此账号热同步 QMT 配置
	members      []string // §GAP2-W2 共享引擎服务的账号全集（registry 注入；私有消息/SSE 扇出依据）
	// §P1-4 管理员判定函数（main 注入 auth.IsAdmin）：primaryMember 优先返回管理员成员，
	// 确保 friends 共享引擎的实盘账本/QMT 控制器默认归属创建者/管理员，而非首个普通成员。
	// English: P1-4 admin predicate (wired from main's auth.IsAdmin) — primaryMember prefers an admin.
	isAdminFn    func(userID string) bool
	accountsRoot string // §GAP2-W2 <dataDir>/accounts 根（私有文件按账号寻址）
	// tLiveReg §DYN-T 实盘日内回转账本注册表（按账号懒建，文件落 <dataDir>/accounts/<uid>/t_rounds_live.json）。
	// 目标仓位模型必须能问出"哪些敞口是 T 腿"，所以它比 T 编排本身更早接入执行链（批 2）。
	tLiveReg *tLiveRegistry
	// §TRADE-CARD（2026-11-05）自动交易链"这一轮真的做了什么"的进程内留痕（mu 保护，当日有效）。
	// 交易提示卡的 加/减/走 三行、以及交易级提醒里那句【已自动买入/已触发自动卖出/本轮未下单：原因】
	// 只读这里——旧实现判的是开关（Enabled&&mode=auto&&AutoSell），风控拒掉的单也会被说成"已触发"。
	// 为什么不在提醒层自己按幂等键去查 orders：买入键里的战法键与持仓归属战法不同源、卖出键还带
	// 减仓轮次后缀，猜键一次就把"其实下过单"报成"没下单"。详见 trade_action_ledger.go 文件头。
	// English: what the auto-trading chain actually did today (placed / refused + why), written at the
	// place an order is sent. The card and trade-level alerts read only this, never the switch state.
	tradeActDay  string
	tradeActions map[string]tradeAction
	// tSignals §DYN-T 买入信号消费账本（候选 B 的新鲜度来源 + 一次性消费，§8.4.3）。
	tSignals *tSignalLedger
	// tMinuteCache 分时均线的分钟链校验腿缓存（60s TTL，按代码）。
	tMinuteCache *tMinuteCache
	// tVolCache 个股折算量比缓存（§W-09 行情门；成功 30 分钟 / 失败 60 秒，按代码且跨日丢弃）。
	tVolCache *tVolCache
	// tDailyVolFn / tCumVolFn 量比取数注入点（仅测试用；nil = 走本地 daily 表与 fetcher 快照）。
	// §LOCAL-DAILY-VOL（2026-12-03）：20 日均量改读本地库后，测试注入点同步换成"按日期读量"，
	// 不再模拟 K 线网络调用——生产路径里已经没有那条外呼了。
	// English: test seams for the local daily-volume read and the intraday cumulative volume.
	// 第二个返回值是这批 vol 里**最新一根**的 trade_date（YYYYMMDD）：stale 判据要的是日期，
	// 不能从成交量反推。测试缝必须显式给出，生产路径由 d1Store.LatestDailyDateBefore 提供。
	tDailyVolFn func(code, beforeDay string, n int) ([]float64, string, error)
	tCumVolFn   func(code string) (float64, bool)
	// tSellVerdicts 该码最近一次活跃卖出/退出裁决的时刻（反 T 否决门用，5 分钟内有效）。
	tSellVerdicts map[string]time.Time
	// sizingCtxCache §FUNDS-TODAY 定权上下文（MS/盲区/指数涨跌）的短窗缓存（见 sizingContextFor）。
	// 同一轮里"资金帧发布"与"T 参数解析"都要用 MS，两处各算一次就有"同轮两个 MS"的漂移风险。
	sizingCtxCache map[string]sizingCtx
	// fundsPublishedAt §FUNDS-TODAY 资金帧最近一次发布时刻（按账号，去重 10s）。
	fundsPublishedAt map[string]time.Time
	// fundsLoopOn §FUNDS-TODAY（2026-10-30）资金帧心跳 goroutine 的幂等启动标记（e.mu 保护）。
	// 为什么要把发布从打分循环里摘出来：单轮 scoreCycle 在行情源降级时可达 4~15 分钟，
	// 发布点绑在它顶部 ⇒ 资金卡最长 15 分钟不刷新，撤单已释放的资金在页面上仍显示冻结。
	fundsLoopOn bool
	// buyReserve §P0-5（2026-10-30）同轮并发下单的预算预占（见 buy_reserve.go）。
	// 键 = uid|signal_id，值带 TTL；e.mu 保护。
	buyReserve   map[string]buyReserveEntry
	cfgMgr       *config.Manager // 配置管理器（按账号读取策略/D1/LLM/做多做空配置）（Config manager, reads per-account strategy/D1/LLM/long-short settings）
	longEnabled  bool            // 利好开关（做多分支）
	shortEnabled bool            // 利空开关（做空分支）

	m8PeakTotal float64 // §GAP1.2 实盘组合市值峰值（M8 回撤兜底基线；e.mu 保护，平仓后归零重计）

	asyncBusy int32 // 盘前异步引擎运行标记（忙锁，避免异步 run 重入）

	clockFn func() time.Time // §可注入时钟：默认 time.Now；e2e 固定交易时段用（SetClock）

	debugInfo    *newsagent.DebugInfo  // 最近一轮流水线的调试数据（/api/debug 展示）
	stageRecords []newsagent.DebugInfo // 当日全量轮次记录（固化到磁盘）
	stageRecPath string                // Stage 记录持久化文件路径
	lastStageCap time.Time             // §LLM 面板：近实时循环最近一次 Stage 快照捕获时间（节流用）

	signalRecords []combat_agent.SignalLog // 当日全量信号批次记录（固化到磁盘）
	signalRecPath string                   // 信号批次记录持久化文件路径
	// signalArchiveDir 按交易日归档的历史信号批次目录（signal_records_<YYYYMMDD>.json）。
	// 当日文件跨日即失效，跨天按战法复盘必须从这份归档读（台账 2026-10-15 第三条）。
	// English: per-day signal-batch archive; the day file resets, so cross-day review reads here.
	signalArchiveDir string
	signalStore      *signalStore // 当日战法信号固化存储（code@strategy 最近一次 Pass，跨重启恢复）
	// English: pinned per-day signal store (latest Pass per code@strategy, restored across restarts)
	storeDay string // §修复 P2#23：signalStore/signalRecords 已加载的交易日（YYYMMDD），跨日即清空避免昨日信号残留
	// §0929HB-1（2026-09-29 全量审计批 ⑪-4）：零固化信号心跳的计时锚（e.mu 保护，只在
	// feedSignalHeartbeatGauge 内读写）。锚=当日首轮「盘中且实盘」评估时刻，跨交易日重开。
	// English: anchor for the zero-pinned-signal heartbeat clock (per trading day, e.mu guarded).
	hbSignalDay string
	hbSignalAt  time.Time

	msgStore      *data.MessageStore            // 消息中心持久化存储
	consultStore  *data.ConsultStore            // 股票咨询对话持久化存储（跨交易日清空；accountsRoot 未注入时的共享回退）
	consultMu     sync.Mutex                    // §GAP2-W2 保护 consultByUser 懒加载
	consultByUser map[string]*data.ConsultStore // §GAP2-W2 按账号隔离的咨询历史（accountsRoot/<uid>/consult_history.json）
	confrontStore *data.ConfrontationStore      // 政策反制事件持久化存储（跨交易日清空）
	notifier      *notify.Notifier              // 推送器（桌面/Webhook；P1 清仓强提醒用）
	// §MULTI-ACCT-B 批5（B-N10）：远端执行腿不可用的"已推状态"记忆位。
	// 只记最后一跳的值，是为了让 5s 一轮的刷新循环不至于把朋友手机刷爆；
	// 归零（腿活了）也写回 0，这样同一条腿第二次掉线仍然会报。
	friendLegPushed int
	hotRecords      []data.HotRecord // 当日热点板块轮次记录（固化到磁盘）
	hotRecPath      string           // 热点板块记录持久化文件路径

	// ── §NEWS-TIER（新闻分级出站生产接线，判据与理由全在 news_notify.go 文件头）──
	// 每个账号一台 Dispatcher：**当日账（预算/冷却/去重/折叠计数）按 uid 独立**，
	// 一个账号的预算绝不许把另一个账号的必推噤声（账目规则，不是体验优化）。
	// 独立锁 newsDispMu：装配回调会进注册表/纸面引擎的锁，不把引擎主锁压在别人家锁下面。
	// English: per-account news dispatchers with independent day ledgers; own mutex so the
	// registry-backed hit provider never nests the engine lock inside other locks.
	newsDisps       map[string]newsDispEntry                    // uid → 在册分级器（懒建，日切/命中集变化重建）
	newsD1Snaps     map[string]newsD1Snap                       // uid → 上轮 D1 读数快照（跨档 diff 基准，按交易日 keyed）
	newsTierReadout map[string]NewsTierReadout                  // uid → 最近一轮分级读数（含"跳过+原因"态）
	newsHitProvider func(uid string) (holdings, watch []string) // registry 注入的按账号持仓/自选只读回调
	newsDispMu      sync.Mutex                                  // 上面四本的锁（与 e.mu 分家）

	sectorEventTimes map[string]time.Time         // 板块事件时间戳（重复事件衰减状态）
	emotionCfg       *config.EmotionConfig        // 情绪周期阈值（SSE 广播情绪阶段）
	sectorConstTopN  int                          // 板块→个股传播每板块成分股数量（默认 20，扩大同板块强势股覆盖）
	auctionStrengths map[string]float64           // 竞价强度分（§P1.2，code→[0,10]，开盘窗口确认/观察用）
	impactTbl        *research.ImpactTable        // 新闻影响率表（§P2.1；Enhance.NewsImpact 开启时懒建，nil=关闭）
	sectorLeaders    []sector_agent.LinkageLeader // §P2.2 龙头观察列表（Enhance.SectorLinkage 开启时刷新）
	marketTracker    *research.StateTracker       // §P2.3 市场状态机跟踪器（Enhance.MarketState 开启时懒建，nil=关闭）
	signalQuality    *research.SignalQualityTable // §P2.5 信号质量分桶表（Enhance.DynWeight 开启时懒建，nil=关闭）

	fetcher        *data.Fetcher                   // 5s 实时行情采集器（近实时打分快照来源）
	scoreStore     *scoreStore                     // 8a/8b 主循环打分持久化（scores.json）
	fastScoreStore *scoreStore                     // §P0-8 近实时 5s 循环打分持久化（scores_fast.json），与主循环分池避免互相覆盖
	prevPass       map[string]map[string]bool      // 近实时信号状态翻转去重（code → strategy → 上次是否Pass）
	prevBullBuy    map[string]map[string]bool      // 主循环 buy 信号状态翻转去重（龙头识别等仅在主循环产生的信号，防重复买入）
	lastD1Scores   map[string]combat_agent.D1Score // 主循环最近一轮 D1 评分（近实时循环复用，不每 5s 调 LLM）
	d1ScoredSig    map[string]string               // §信号速度 S1：主循环最近一轮评分时的事件签名（code → 签名），供增量 D1 复用判定
	d1RetryQueue   map[string]bool                 // D1 LLM 失败待重试队列（失败股并入下轮打分池重新调 LLM，不兜底）
	// ── §NEWS-GATE（2026-11-12，news_gate.go）：D1 带符号资讯闸状态 ──
	newsGatePath          string                  // news_gate_today.json 落盘路径（dataDir 空=纯内存禁用）
	newsGateMu            sync.RWMutex            // 快照/反转状态锁（主循环写、5s 循环与烘焙读取）
	newsGate              *NewsGateSnapshot       // 最近一轮快照（闸的板块 veto 输入 + 烘焙真源）
	newsGatePrevD1        map[string]float64      // 上一轮 D1 全量分（反转监测的跨阈值对比基线）
	newsGatePrevSectorNeg map[string]string       // 上一轮板块负分映射（「新进板块利空」判定）
	newsGateStrikes       map[string]int          // 反转防抖：code→连续同向确认轮数（3 轮确认）
	newsGateStrikeDir     map[string]string       // 反转防抖：code→当前计击方向（bearish/bullish）
	newsGateRestarts      int                     // 当日已确认触发次数（上限 8，owner §6）
	newsGateLastRestart   time.Time               // 冷却期锚点（30 分钟）
	newsGateDay           string                  // 反转状态所属交易日（换日重置）
	newsGateEvents        []NewsGateReversalEvent // 已确认反转事件（幂等留痕，随快照落盘）
	lastEmotionPhase      string                  // 主循环最近一轮情绪阶段（近实时循环复用）
	// §MARKET_RISK_GATE P2/F2：最近一轮市场状态机结果 + 仓位档，供 SSE 市场环境条展示与风险档合成消费。
	// English: last market-state-machine result + position cap, surfaced via the SSE status bar (F2) and
	// consumed by the risk-tier synthesizer (B3).
	lastMarketState string  // bull/range/bear（状态机关闭时为空串=不展示）
	lastMaxPosPct   float64 // 状态机建议最大仓位比例（0=未启用）
	// §REGIME-SEED（2026-11-19 现网事故）：这两个读数的**唯一写入点**是异步 `Run` 流水线
	// （8b 涨停池 → MarketStateObserve / DetectEmotionPhaseV2），而 5s 打分循环照常在这之前
	// 出决策 ⇒ 进程刚起、或异步那轮卡在上游超时（当天东财/同花顺多次 30s 超时）时，
	// last* 是空串而 `*Enabled` 是配置说了算的真 ⇒ applyMissingKeyCap 判「盲区」⇒
	// 目标封顶 50% + 当天不做 T。现网实测：13:41 重启后 250+ 条决策 MS=0.5，
	// 而 market_risk_daily 当天那行明明写着 情绪=高潮 / 状态=range。
	// 修法：**当天**已有风险档快照做种子（异步链路每天写一行），只在两维都空时读一次。
	// 读不到就保持空——假数据比盲区更贵；跨日行**绝不**当种子（昨天的情绪不能给今天定权）。
	regimeSeedDay     string // 已尝试过种子的交易日（YYYYMMDD；空=今天还没试）
	regimeSeedEmotion string
	regimeSeedState   string
	// §W-09 T 专属行情读数：**与上面两个定权字段严格分家**。
	// 理由（本批最重要的一条负锁，H18/门禁 #27 钉住）：`sizing.go` 的 stateFactor 只判断
	// `MarketState == ""`、**不看 `MarketStateEnabled`**，所以只要 lastMarketState 非空，
	// 定权就会乘 state_scales（range×0.70 / bear×0.40）⇒ "只给 T 开行情门"会变成
	// "全账户仓位打七折"且无人察觉。T 的读数必须落在自己的字段里，定权那两个字一个都不许碰。
	// English: T-only market-state readings, deliberately separate from the sizing fields above.
	lastTMarketState     string    // bull/range/bear（T 行情门关闭或读数未产生时为空串）
	lastTMarketStateAt   time.Time // 该读数的时刻；零值=从未写过（老引擎/没跑过 ⇒ 弃权，不许当成"刚更新"）
	lastTStateVotes      int       // 研判有效票数（只进日志，不做门——见 §W-09「0b」）
	lastTStateVotesTotal int       // 研判总票数
	// §VWAP-PULLBACK-DYNAMIC（2026-12-21）：VWAP 回踩校准曲线日级缓存。
	// 独立锁、只存纯数据；SQL 在锁外读，不占 e.mu（§SIGBATCH 纪律）。
	// English: per-day cache for the calibrated VWAP pullback curve; own lock, no SQL under e.mu.
	vwapCalibMu    sync.Mutex
	vwapCalibDay   string
	vwapCalibCache map[string]vwapCalibCacheEntry
	// §MARKET_RISK_GATE P3：最近一轮合成的市场风险档（空/Yellow/Red）+ 触发原因，供 SSE 徽标/自动买谨慎层/持仓预警。
	// English: the latest synthesized risk tier (empty/Yellow/Red) + reasons, used by the SSE badge, the
	// auto-buy caution layer, and held-position alerts.
	lastRiskTier    string
	lastRiskReasons []string
	// §MARKET_RISK_GATE P6 日历校准：落盘缓存路径（dataDir 空则禁用校准）+ 当日已校准标记（每日一次）。
	// English: P6 calendar calibration — cache-file path (empty dataDir disables it) + a daily-calibrated marker.
	macroCalCachePath string
	calibrateDay      string
	lastBearReasons   map[string]string     // FIX#13 主循环最近一轮利空归因（code→原因，近实时实盘建议 BearishAttributionAlerts 复用）
	d1MaxRetries      int                   // D1 评分 LLM 轮询重试次数（<=0 用默认2，§S5）
	d1MaxTokens       int                   // D1 评分 LLM 单次调用推理长度上限（§S3，<=0 用默认2048）
	lastTiming        *RunTiming            // 最近一轮 Run 分段耗时（e2e 实速模拟观测）
	factorMon         *factorMonitor        // 因子战法效果监测（战法库触发信号前向收益结算）
	qualityTrack      *signalQualityTracker // §DYN-SIZE P3 信号质量分桶结果回喂（Enhance.DynWeight 开启时懒建）
	flowTrack         *flowFactorTracker    // §FLOW-FACTOR 净流入率解析器（5 日历史 (code,交易日) 缓存；因子开时懒建）
	// flowAlertf §FLOW-FACTOR R9 opslog 告警测试缝：非 nil 时替代 opslog.Logf（单测用它抓告警文案，
	// 不必在全局 opslog 目录上做文件断言）；生产恒 nil，走真实 opslog 日刊。
	// flowAlertAt 同维度同原因组合的告警节流表（键=维度|原因分布，值=上次写出时刻），配 flowAlertMu
	// 单独加锁——不挤占 e.mu（告警写在评分轮内，抢主锁会把整轮拖住）。
	// English: R9 test seam for the opslog alert writer + the per-key throttle table (own mutex, never
	// the engine lock — alerts fire inside the scoring round).
	flowAlertf       func(tag, format string, args ...any)
	flowAlertMu      sync.Mutex
	flowAlertAt      map[string]time.Time
	evoTrack         *sizingEvoTracker                                                                               // §SIZING-EVO 影子落盘器（结构化快照/灰度照算/前向结算；evo 开时懒建）
	evoStoreDir      string                                                                                          // §SIZING-EVO 影子库目录（<dataDir>/sizing_evo；空=纯内存禁用）
	paper            *paper.Engine                                                                                   // 模拟盘引擎（独立纸面交易，可空=未启用）
	paperOnSignals   func(emit []combat_agent.Signal, exit []combat_agent.Signal, quotes map[string]*data.StockInfo) // 按账号分发 buy+卖出纪律信号撮合（registry 注入）
	paperMarkFn      func(quotes map[string]*data.StockInfo)                                                         // 按账号分发估值/净值（registry 注入）
	paperSellJudgeFn func(feed sellJudgeFeed, sellMode string)                                                       // §SELLPOINT-UNIFY P3：按账号遍历模拟盘账本的统一卖出裁决（registry 注入；nil=回退全局 e.paper 单账本）；sellMode=§M9 轮首快照透传
	paperHeldCodes   func() []string                                                                                 // 全账号模拟盘持仓代码聚合（registry 注入；nil=回退 e.paper 全局账本）
	// friendLegAgg §FRIEND-LEG（2026-11-02）：跨账号"远端执行腿最坏档"聚合函数（registry 注入）。
	// 为什么要注入而不是在本引擎上算：metrics.SetGauge 没有标签，进程级只有一个数，
	// 而每条远端腿各挂在各账号自己的控制器上——每个引擎只喂自己的那份就会互相覆盖，
	// 最坏的那条腿会被随后写入的健康腿悄悄盖掉。故由注册表给出全账号取 max 的聚合闭包，
	// nil（旧单引擎部署 / 未注入）时回退本引擎自己的控制器。
	// English: §FRIEND-LEG cross-account "worst remote execution leg" aggregator injected by the
	// registry (SetGauge has no labels, so per-engine writes would overwrite each other); nil falls
	// back to this engine's own controller.
	friendLegAgg func() int64 // §FRIEND-LEG 全账号远端腿最坏档（registry 注入；nil=只看本引擎控制器）
	lastBaseLog  time.Time    // §QUOTE_POOL_SPLIT 持仓池 base 构成观测日志节流点
	lastTrim     time.Time    // 盘后内存释放最近一次执行时间（节流用）
	// §DAILY_REVIEW 盘后持仓综合复盘：reviewGuardDay 记录本引擎最近一次复盘的交易日（YYYY-MM-DD），
	// 保证每日只自动跑一次（盘后休眠分支每 ~15min 唤醒亦触发，靠此去重）；reviewRunning 防自动/手动并发重入；
	// reviewDailyK / reviewAsk 为可注入依赖（默认取 e.marketAPI.GetSinaKLine 与 e.llmClient.Chat），
	// 单测注入桩数据即可离线跑通"事实→合并提示词→解析→写消息"全链路。
	// English: §DAILY_REVIEW after-hours per-account LLM position review state. reviewGuardDay de-dupes
	// one auto run per trading day; reviewRunning prevents auto/manual overlap; reviewDailyK/reviewAsk are
	// injectable deps (default → marketAPI.GetSinaKLine / llmClient.Chat) so tests run fully offline.
	reviewGuardDay string                                    // 最近一次复盘交易日（YYYY-MM-DD，每日去重）
	reviewRunning  bool                                      // 复盘执行中标志（防自动/手动并发）
	reviewDailyK   func(code string) ([]data.KLine, error)   // 可注入日K源（nil→marketAPI.GetSinaKLine）
	reviewAsk      func(system, user string) (string, error) // 可注入 LLM 调用（nil→llmClient.Chat）
	// §KLINE-ASOF（2026-12-12）：日K落日观测账（只读，不参与任何下单/风控判定）。
	// 复盘腿与咨询腿各自在取到日K后写一次，GET /api/status 读快照；锁独立于 e.mu 避免读面阻塞主链。
	klineAsOf struct {
		mu      sync.RWMutex // 读面（/api/status）远多于写面（两条腿取完K各写一次），用读写锁
		review  klineAsOfEntry
		consult klineAsOfEntry
	}
	reportTrimDone   map[string]string // FIX#15 report 账本减仓去重：code → 交易日（autoExitReportSells 半仓每日一次）
	reportTrimDoneMu sync.Mutex        // reportTrimDone 互斥（主循环独占写，SSE/HTTP 可能读，防御性）

	// §SHORT-2 做空战法卖出标记：主循环命中持仓走弱的 sell 信号时记录（纯code → 标记），
	// 近实时 pushRealAdvice 消费同交易日的标记生成实盘清仓级建议（Source=short_tactic），
	// 复用 autoExecuteRealSells 的 mode=auto+auto_sell 门槛、幂等键与 syncTradeLevelAlerts 强提醒（§TRADE-CARD 11-05 改名）。
	// English: bear-tactic sell marks — the main loop records weak-holding sells; the near-realtime
	// advice pass converts same-trading-day marks into 止损-class advices (Source=short_tactic) so the
	// existing live auto-sell gates/idempotency/strong-reminders are reused wholesale.
	shortSellMarks   map[string]shortSellMark
	shortSellMarksMu sync.Mutex

	// 实盘交易（AUTO_TRADING_PLAN M1）：QMT 控制器 + 实盘账本 store。独立于纸面账本。
	// 仅 qmt.enabled=true 时参与 5s 分析循环（读 real_positions 生成持仓建议 / 熔断 / 自动下单）。
	// English: live trading (AUTO_TRADING_PLAN M1) — QMT controller + real-book store, independent of the
	// paper book. Only active when qmt.enabled=true: reads real_positions for position advice, circuit
	// breaking and auto-orders each 5s cycle.
	qmtCtrl   *trading.Controller // QMT 执行控制器（下单/熔断/健康探测，可空=未启用）
	realStore *store.DB           // 实盘账本库（live.db：real_positions/orders/fills 存取）
	d1Store   *store.DB           // D1 评分历史库（trading.db：d1_scores 落库，与研究数据同库）

	// §SIGNAL_CONTROLLER 20260917：实盘买入确认状态机（原 buyConfirmReal + realBuyConfirmPass）
	// 已迁到信号控制器（internal/signalctl）live 通道——战法白名单/黑名单/个股/板块黑名单/持续性
	// 确认窗的裁定统一在控制器完成，引擎按裁定分发交易器与模拟盘（方案 docs/SIGNAL_CONTROLLER_PLAN_20260917.md）。
	// sigCtl 按引擎装配（共享引擎组内实盘配置经 FIX#11 指纹保证一致，live 通道状态键含账号维度）。
	// English: the real-buy-confirm state machine moved into the signal controller (live channel);
	// the engine now dispatches to traders strictly by explicit verdicts.
	sigCtl *signalctl.Controller
	// liveDecisions 最近一轮 live 通道裁定（键=pureCode|strategyKey），供消息中心标注
	// "待确认/被拦+原因"（§SIGNAL_CONTROLLER 裁决④：消息与下单解耦，全部翻转照常进消息、
	// 带拦截原因，下单只走 pass）。每轮 dispatchLive 覆盖，读侧无锁竞态容忍（展示用途）。
	liveDecisions map[string]signalctl.Decision
	// disciplineTrackers 实盘统一止盈止损纪律状态机，**按账号分家**（§ADVICE-PER-ACCOUNT §3.1）。
	// 键 = 账号 uid，值 = 该账号自己的探针+扳机状态机。旧实现是「一个引擎一份」（单字段
	// disciplineTracker），共享引擎按成员循环推建议时会把 A 的止损/止盈探针状态算到 B 头上
	// （串账）。改为 map 后每个成员各自一份，惰性初始化（避免 build 顺序耦合）。
	// English: per-account unified-discipline trackers (keyed by uid). A single shared tracker would
	// cross-contaminate probe/trigger state when one engine pushes advice for multiple members.
	disciplineTrackers map[string]*trading.DisciplineTracker
	// realTrimDone 实盘纪律减仓去重：code → 交易日（同一交易日只响应一次"减仓"裁决，
	// 防纪律状态机每轮重放 ActionTrim 把仓位反复减半）。e.mu 保护。
	// English: live discipline-trim dedup — code → trading day (at most one 减仓 per code per day, so the
	// discipline state machine's per-round ActionTrim can't keep halving the position). Guarded by e.mu.
	realTrimDone map[string]string

	// §SELLPOINT-UNIFY 边界⑥ / §H5（2026-09-22 修复批）：最近一轮做多打分（ScorePool/ScanLong）
	// 的产出时刻，e.mu 保护。卖出裁决通道的做多信号新鲜度**兜底**基准——主判据已改为打分自身
	// StockScores.UpdatedAt（见 sell_shadow.go judgeSellPositions）：旧口径只在 5s 近实时轮写入、
	// 池空提前 return 即冻结时钟，5min 批量轮信号被误判过期；现批量轮同样推进本字段，且它只服务
	// 无自带时刻的存量/测试装配，零值=尚无打分，兜底路径下做多信号一律不新鲜。
	// English: timestamp of the latest bull scoring round — now only the FALLBACK freshness basis
	// (§H5); per-signal StockScores.UpdatedAt is the primary basis, and both scoring loops advance it.
	scoresAt time.Time

	// §D1 护栏4（利空验证分级·生产侧）：纯6位代码 → 利空板块成分双源验证等级，主循环
	// propagateSectorToStocks 每轮刷新——利空板块成分股同时命中「同花顺 ∩ 东财」两份真实成分名单
	// → dual（触线可即时硬清）；仅单源命中 → single（只预警）。消费方（sell_shadow/P2 裁决）对
	// 无记录/过期一律按 single 处理：缺数据只失去硬清资格，绝不误判"无利空"（护栏5口径）。
	// English: verification tier of bearish attribution (pure code → dual/single), produced by
	// sector propagation each round; consumers treat missing/stale entries as single (warn-only).
	bearTier map[string]bearTierEntry
	// §D1 护栏4：东财板块「名称→BK代码」映射（refreshSectors 每轮刷新），利空板块双源验证的第二源入口。
	emBoardCodes map[string]string

	// §A+B 信号→交易低延迟：异步下单分发器（事件驱动热路径）。
	// autoPlace 完成同步守卫（模式/白名单/涨停封板/金额）后把 OrderRequest 投入 buyCh，
	// 由独立 worker 调用 ctrl.PlaceOrder，避免网关 RTT 阻塞 5s 打分/检测循环。
	buyCh   chan buyTask
	buyStop chan struct{}
	buyWg   sync.WaitGroup
	// §M11（2026-09-22 修复批）停机队列落盘路径（<acctDir>/buy_queue_pending.json，dataDir 空=禁用）。
	// buyCh 是 64 槽内存队列，停机时已排队未消费的买单随重启蒸发。StopBuyDispatcher 排空队列
	// 原子落盘、StartBuyDispatcher 恢复入队（按 SignalID 去重）；恢复后与原链路共用 orders 表
	// signal_id 唯一键幂等，不会重复下单。
	// English: shutdown-drain persistence path for the in-memory buy queue (§M11).
	buyQueuePath string
	// §503 崩溃安全恢复剩余集合（buy_queue_persist.go）：worker 逐笔消费后重写/删除文件。
	buyQueuePending *buyQueuePendingSet
	// §M10（2026-09-22 修复批）paper 账本移动止盈锚点跨重启持久化：裁决内核的持仓期最高价
	// 锚点原是纯内存状态机「每轮自抬」（paper 账本不存 high），进程重启即清零 → 高点回落到
	// 成本价、移动止盈重启后永不触发。引擎侧按账号维护 账号→代码→锚点 嵌套表 + 原子 JSON
	// 文件（生命周期与裁决状态一致：平仓即删，见 syncPaperSellAnchors）。
	// English: cross-restart persistence of the paper trailing-stop high anchor (kernel state was
	// memory-only; a restart reset it to cost and the trail never fired again).
	paperAnchorMu     sync.Mutex                    // 保护下面三字段（懒加载 + 轮次同步）
	paperAnchorPath   string                        // <acctDir>/paper_sell_anchors.json（空=纯内存禁用落盘）
	paperAnchors      map[string]map[string]float64 // 账号 → 持仓代码 → 持仓期最高价锚点
	paperAnchorLoaded bool                          // 懒加载标记（首次访问读一次文件）
	// §ANCHOR-FIRST（2026-10-24 裁决二，W2 影子层）三本账「成本口径 vs 首次买入价锚点」对照表：
	// 每个（账本 × 北京交易日）当日首轮记一次，落 <acctDir>/anchor_shadow.json + 一行日志总账。
	// 与上面 paper 锚点不同，这里不缓存跨轮文档（每次读-改-写），只在内存留「该账本当日已取样」
	// 标记挡住读盘——当日读数写下即不再变化，5 秒轮因此不会变成 IO 热点。
	// English: §ANCHOR-FIRST W2 shadow table (diluted cost vs frozen first-buy anchor), one sample
	// per book per Beijing day. No cross-round copy of the document, only a sampled-day marker.
	anchorShadowMu      sync.Mutex
	anchorShadowPath    string          // <acctDir>/anchor_shadow.json（空=纯内存禁用落盘，日志照打）
	anchorShadowSampled map[string]bool // "<book>|<北京日>" → 当日已取样（挡读盘，不改判定语义）
	// §A+B 近实时打分循环间隔（默认 0 → 回退 5s），可配置为 1-2s 以加快信号翻转检出。
	scoringInterval time.Duration
	// §BUY-REJECT-BACKOFF（2026-10-12 波 7）业务拒单退避账本：同一代码被网关业务拒单
	// （资金不足/废单/duplicate 等确定性拒绝）后，约 5s 的打分周期会把同一具必败请求
	// 每周期重投一次、从开盘热循环到收盘（日志刷屏 + 网关空转 + 占位行反复升降级）。
	// 按代码记「下次允许再拨时刻」与连续拒单次数：连续拒单指数拉长退避窗（见
	// buyRejectDelay），下单成功即清零；进程重启清零（可接受——重启后的首拨本就是一次真读数）。
	// English: per-code backoff ledger for business-rejected buys — the ~5s scoring cycle used to
	// re-dial a deterministically rejected order all day; the ledger stretches the retry window
	// exponentially and clears on success.
	buyRejectMu     sync.Mutex
	buyRejectNextAt map[string]time.Time // 代码 → 下次允许再拨时刻
	buyRejectStreak map[string]int       // 代码 → 连续拒单次数（退避档位）
}

// buyTask §A+B 异步下单任务：守卫已过的 buy 信号 + 已折算的 OrderRequest。
// English: A+B async order task — a buy signal that passed all synchronous guards, with its computed OrderRequest.
type buyTask struct {
	req trading.OrderRequest // 已通过同步守卫并折算好的下单请求（SignalID 幂等键）
	sig combat_agent.Signal  // 触发本轮下单的买入信号（worker 日志与审计上下文）
	// §503 恢复任务在 buyQueuePendingSet 中的键（非恢复任务为空）：消费完成后据此重写剩余文件。
	persistID string
}

// LastRunTiming 返回最近一轮 Run 的分段耗时（可能为 nil，Run 未执行过时）。
func (e *Engine) LastRunTiming() *RunTiming {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastTiming
}

// SetUserID 设置账号 ID（多账号独占引擎模式；Run/打分循环前应调用 syncAccountConfig 同步账号配置）。
// English: sets the account ID for a per-account (non-shared) engine; call syncAccountConfig
// before Run/scoring to apply that account's config.
func (e *Engine) SetUserID(userID string) {
	e.mu.Lock()
	e.userID = userID
	e.mu.Unlock()
}

// §WMQ-1 SetQMTCfgSource 设置共享引擎的 QMT 配置热同步源账号（registry 在装配 QMT
// 控制器时调用，取共享组的首建/管理员成员）。空值维持旧的"跳过热同步"语义。
// English: WMQ-1 — pins the shared engine's QMT hot-sync source account (primary member,
// injected by the registry when the engine is built with a QMT controller).
func (e *Engine) SetQMTCfgSource(uid string) {
	e.mu.Lock()
	e.qmtCfgUserID = uid
	e.mu.Unlock()
}

// §GAP2-W2 账户隔离：共享引擎的成员账号列表与私有状态根目录。
// 指纹相同的多个账号复用同一计算引擎（战法只算一遍），但"谁的持仓提醒/咨询历史"必须按账号隔离——
// members 由 registry.registerUser 注入（去重后的服务账号全集），是私有消息生成与 SSE 定向扇出的依据；
// accountsRoot（<dataDir>/accounts）用于把咨询历史等私有文件寻址到各自账号目录，
// 根除"共享组全部状态落首建者目录"的历史缺陷（I-1/I-2）。
// English: §GAP2-W2 — members are the accounts served by this (possibly shared) engine, injected by
// the registry; they drive per-user private alert generation and targeted SSE fan-out. accountsRoot
// addresses private files (consult history) into each account's own directory, fixing the legacy
// "everything lands in the first builder's folder" defect.
func (e *Engine) SetMembers(ids []string) {
	e.mu.Lock()
	cp := append([]string(nil), ids...)
	sort.Strings(cp)
	e.members = cp
	// 单成员引擎同时固定 userID：恢复 syncAccountConfig / 定向推送的账号语义
	// （此前 SetUserID 从未被调用，账号级配置热同步永不生效）。
	if len(cp) == 1 {
		e.userID = cp[0]
	}
	e.mu.Unlock()
}

// SetAccountsRoot 注入 <dataDir>/accounts 根目录（私有状态按账号寻址）。
func (e *Engine) SetAccountsRoot(dir string) {
	e.mu.Lock()
	e.accountsRoot = dir
	e.mu.Unlock()
}

// memberIDs 返回本引擎服务的账号列表（快照）；无成员时回退 userID（兼容独占引擎旧路径）。
func (e *Engine) memberIDs() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if len(e.members) > 0 {
		return append([]string(nil), e.members...)
	}
	if e.userID != "" {
		return []string{e.userID}
	}
	// 无成员且无 userID（旧装配/e2e）：回退单 "" 账号，保持 ListFor("") 的全局语义
	return []string{""}
}

// disciplineTrackerFor §ADVICE-PER-ACCOUNT §3.1：取该账号自己的统一纪律状态机（惰性初始化）。
// 共享引擎按成员循环推建议时必须用这一处，绝不共用一个实例——否则 A 的止损探针状态会被
// 算到 B 头上（串账）。空 uid 回退到一个固定的空串键，保持旧装配/ e2e 的单引擎行为。
func (e *Engine) disciplineTrackerFor(uid string) *trading.DisciplineTracker {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disciplineTrackers == nil {
		e.disciplineTrackers = map[string]*trading.DisciplineTracker{}
	}
	dt := e.disciplineTrackers[uid]
	if dt == nil {
		dt = trading.NewDisciplineTracker()
		e.disciplineTrackers[uid] = dt
	}
	return dt
}

// SetLiveOwnerID 由 registry 在构建实盘专属引擎时钉死归属账号；共享引擎保持空串。
func (e *Engine) SetLiveOwnerID(uid string) {
	e.mu.Lock()
	e.liveOwnerID = uid
	e.mu.Unlock()
}

// liveOwner 所有实盘归属点（账本 / QMT 控制器 / T 账本 / 资金帧）的唯一取主入口。
// 共享引擎（缺省）仍返回 primaryMember ⇒ 今天的行为不变；专属引擎返回自己的 userID。
func (e *Engine) liveOwner() string {
	e.mu.RLock()
	dedicated := e.liveOwnerID
	e.mu.RUnlock()
	if dedicated != "" {
		return dedicated
	}
	return e.primaryMember()
}

// primaryMember 返回主账号（首个成员）：实盘账本/QMT 控制器等"单一归属"资源的默认主体。
// §P1-4 多成员时优先返回管理员成员（friends 共享引擎里主账号应是创建者/管理员），
// 无管理员时回退首个成员，单成员/独占引擎回退 userID。
// English: primaryMember returns the default owner for single-owner resources (live book / QMT
// controller). P1-4 prefers an admin member when present; falls back to the first member, then userID.
func (e *Engine) primaryMember() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	// 优先返回管理员成员（主账号）；无成员信息时回退 userID（独占引擎旧语义）。
	if len(e.members) > 0 {
		if e.isAdminFn != nil {
			for _, m := range e.members {
				if e.isAdminFn(m) {
					return m
				}
			}
		}
		return e.members[0]
	}
	return e.userID
}

// SetIsAdminFn 注入管理员判定函数（main 用 auth.IsAdmin 装配），供 primaryMember 优先选择管理员成员。
// English: wires the admin predicate (from main's auth.IsAdmin) so primaryMember can prefer an admin.
func (e *Engine) SetIsAdminFn(fn func(userID string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.isAdminFn = fn
}

// UserID 返回本引擎所属账号 ID。
// English: returns the account ID this engine belongs to.
func (e *Engine) UserID() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.userID
}

// SetCfgMgr 设置配置管理器（账号级配置读取来源）。
// English: sets the config manager (source of per-account settings).
func (e *Engine) SetCfgMgr(m *config.Manager) {
	e.mu.Lock()
	e.cfgMgr = m
	e.mu.Unlock()
}

// SetCoordinator 注入多源协调器并设置风险盘口主源开关（§MARKET_RISK_GATE P0）。
// hithinkPrimary=true 时涨停池等盘口走 hithink 主源+东财兜底；false（应急回退阀）走旧的东财直连。
// 幂等，可在启动时安全调用；nil dc 时仅落开关、fetch 自动回落东财。
// English: injects the multi-source coordinator and the risk-board primary switch (P0). When
// hithinkPrimary, board stats route via hithink+EastMoney fallback; otherwise the old EastMoney-direct
// path is kept. Idempotent at startup; a nil dc only stores the flag and fetches fall back to EastMoney.
func (e *Engine) SetCoordinator(dc *data.DataCoordinator, hithinkPrimary bool) {
	e.mu.Lock()
	e.coordinator = dc
	e.riskHithink = hithinkPrimary
	e.mu.Unlock()
}

// fetchRiskPool 取当日涨停池（P0 路由）：命中开关且注入了协调器→hithink 主源+东财兜底；
// 否则走旧的东财直连。附带每日一次双跑一致性观测（两源数量背离 >5% 记 opslog）。
// 返回池子、命中源名、错误。任何路径都不 panic，错误由调用方按空池降级处理。
// English: fetches today's limit-up pool with P0 routing — when the switch is on and a coordinator is
// injected, hithink primary + EastMoney fallback; otherwise the old EastMoney-direct call. Includes a
// once-per-day dual-run consistency probe (>5% divergence → opslog). Returns (pool, source, err);
// never panics — callers degrade to an empty pool on error.
func (e *Engine) fetchRiskPool() ([]data.LimitUpStock, string, error) {
	e.mu.RLock()
	dc, useHithink := e.coordinator, e.riskHithink
	e.mu.RUnlock()
	if !useHithink || dc == nil {
		pool, err := e.marketAPI.GetLimitUpPool("")
		return pool, "eastmoney", err
	}
	res, err := dc.PoolLimitUp("")
	if err != nil {
		return nil, res.Source, err
	}
	// 每日一次双跑背离观测：hithink 命中时对照东财计数，>5% 差异落 opslog（不改行为，仅告警）。
	// English: once-per-day dual-run probe — when hithink serves, compare with the EastMoney count and
	// log a >5% divergence to opslog (warn-only, no behavior change).
	if res.Source == "hithink" {
		opslog.DayOnce("risk-pool-dual-run", func() {
			if em, emErr := e.marketAPI.GetLimitUpPool(""); emErr == nil {
				e.reportPoolDivergence(len(res.Stocks), len(em))
			}
		})
	}
	return res.Stocks, res.Source, nil
}

// SetNotifier 设置推送器（P1 清仓/止损强提醒走桌面/Webhook）。
func (e *Engine) SetNotifier(n *notify.Notifier) {
	e.mu.Lock()
	e.notifier = n
	e.mu.Unlock()
}

// SetPaper 注入模拟盘引擎（nil 表示未启用）。
// English: injects the paper-trading engine (nil = disabled).
func (e *Engine) SetPaper(p *paper.Engine) {
	e.mu.Lock()
	e.paper = p
	e.mu.Unlock()
}

// SetPaperDispatch 注入按账号的模拟盘分发回调（多账号模式；注入后优先于全局 e.paper）。
// English: injects the per-account paper dispatch callbacks (multi-account mode; take precedence over
// the global e.paper when set).
func (e *Engine) SetPaperDispatch(onSignals func(emit []combat_agent.Signal, exit []combat_agent.Signal, quotes map[string]*data.StockInfo), mark func(quotes map[string]*data.StockInfo)) {
	e.mu.Lock()
	e.paperOnSignals = onSignals
	e.paperMarkFn = mark
	e.mu.Unlock()
}

// SetPaperSellJudge 注入 §SELLPOINT-UNIFY P3 的按账号纸面账本卖出裁决回调：
// 裁决必须每 5s 推进（观察窗窗长/结算栅格以真实时钟为准），不能依附"本轮恰好有信号"的

// absScore 返回带符号分数的绝对值。
func absScore(s float64) float64 {
	if s < 0 {
		return -s
	}
	return s
}

// strContains 判断字符串切片中是否包含指定元素。
func strContains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

// captureDebug 收集本轮流水线调试数据，并固化到当日 Stage 记录。
// §REQ-20260902：保留全天轮次（去掉 20 条截断）；无实际内容（既无原始新闻、无选中，
// 也无阶段事件）的轮次直接跳过，避免前端出现「0 条 / 选 0」的空轮次。
// English: keeps the whole day of stage rounds (no 20-round cap); rounds with no raw news,
// no selections and no stage-2 events are skipped so the UI never lists empty rounds.
func (e *Engine) captureDebug(rawNews []data.NewsItem, st0 newsagent.Stage0Result, events []newsagent.NewsEvent) {
	titles := make([]string, len(rawNews))
	for i, n := range rawNews {
		titles[i] = n.Title
	}
	idx := append([]int{}, st0.StockIdx...)
	idx = append(idx, st0.SectorIdx...)
	idx = append(idx, st0.IpoIdx...)

	// 组装本轮 Stage 调试快照：原始条数/选中索引/阶段2事件全量保存供 LLM 面板回看。
	e.mu.Lock()
	debugInfo := &newsagent.DebugInfo{
		Stage1Mode:    "combined",
		RawCount:      len(rawNews),
		SelectedCount: len(idx),
		RawTitles:     titles,
		SelectedIdx:   idx,
		Stage2Events:  events,
		ProcessTime:   time.Now(),
	}
	e.debugInfo = debugInfo
	// 空轮次不落库（避免 LLM 面板被无内容历史淹没）。
	if len(rawNews) == 0 && len(idx) == 0 && len(events) == 0 {
		e.mu.Unlock()
		return
	}
	e.stageRecords = append(e.stageRecords, *debugInfo)
	e.mu.Unlock()

	e.persistStageRecords()
}

// ReloadMessages 从磁盘增量合并外部追加的站内信（§ADJ-RERUN-NOTIFY：SIGUSR1 热加载）。
// 委托 MessageStore.Reload() 复用去重/墓碑/日切语义；最小装配（msgStore 缺席）时返回 nil，
// 不阻断 quant 主进程的其他信号路径。
func (e *Engine) ReloadMessages() error {
	if e.msgStore == nil {
		return nil
	}
	return e.msgStore.Reload()
}
