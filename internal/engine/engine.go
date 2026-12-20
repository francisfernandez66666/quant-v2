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
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cluster"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/ordbudget"
	"quant-trading-v2/internal/paper"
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
	// equitySnapDay §DYN-SIZE P6 权益日快照去重（YYYY-MM-DD，写成功才置位）。
	// English: §DYN-SIZE P6 daily dedup for the equity snapshot (set only after a successful write).
	equitySnapDay string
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
}

// LastRunTiming 返回最近一轮 Run 的分段耗时（可能为 nil，Run 未执行过时）。
func (e *Engine) LastRunTiming() *RunTiming {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastTiming
}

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
		storeDay:          data.TradingDayDate(time.Now()), // 启动日即视为已加载日（新库只装当日），跨日才触发滚动清空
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

// reportPoolDivergence 双跑背离记录（hithink vs 东财涨停数差异 >5% 时告警，供切换期观测）。
// English: records a >5% divergence between the hithink and EastMoney limit-up counts during the switch-over.
func (e *Engine) reportPoolDivergence(thsCount, emCount int) {
	base := emCount
	if thsCount > base {
		base = thsCount
	}
	if base == 0 {
		return
	}
	diff := thsCount - emCount
	if diff < 0 {
		diff = -diff
	}
	if float64(diff)/float64(base) > 0.05 {
		opslog.Logf("risk_pool", "涨停池双跑背离超5%% hithink=%d eastmoney=%d", thsCount, emCount)
	}
}

// emotionConfigured 报告情绪相位是否已配置（emotionCfg 非空即可能产出纠偏/硬闸，需拉涨跌家数）。
// English: whether the emotion phase is configured (a non-nil cfg means breadth may feed correction/gates).
func (e *Engine) emotionConfigured() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.emotionCfg != nil
}

// riskBreadth 取全市场涨/跌家数（§P1）：注入协调器且主源开时走降级链（东财主源→hithink 兜底→弃权），
// 否则直接东财 GetBreadth。valid=false 表示两源皆不可用，调用方必须弃权（不把失败当涨跌各半）。
// English: fetches market-wide up/down counts (P1) — via the coordinator fallback chain when hithink
// primary is on, else EastMoney GetBreadth directly. valid=false means both sources failed, so callers
// must abstain rather than treat a failure as a neutral 50/50.
func (e *Engine) riskBreadth() (up, down int, valid bool) {
	e.mu.RLock()
	dc, useHithink := e.coordinator, e.riskHithink
	e.mu.RUnlock()
	if useHithink && dc != nil {
		u, d, _, ok := dc.MarketBreadth(nil) // universe=nil：EM 失败且无全市场清单时直接弃权（THS 全量统计由上层按需传）
		return u, d, ok
	}
	if e.marketAPI == nil {
		return 0, 0, false
	}
	u, d, err := e.marketAPI.GetBreadth()
	if err != nil {
		return 0, 0, false
	}
	return u, d, true
}

// riskBreakRateTTL 炸板率缓存时长（§W-09）。60 秒的依据：主循环是分钟级，
// 一分钟内炸板率不会变；取 60 秒而不是更短，是因为它现在是**每轮都跑**（T 行情门默认开）。
const riskBreakRateTTL = 60 * time.Second

// riskBreakRate 真实炸板率（§P2）：炸板池数/(涨停池+炸板池)*100。炸板池仅 hithink 提供，
// 无协调器或取数失败时返回 NaN 弃权（绝不用 V1 的近似口径冒充实测）。
// English: true break rate = break/(limitUp+break)*100. The break pool is hithink-only; NaN abstain when
// no coordinator or on failure (never passing off the V1 approximation as measured).
func (e *Engine) riskBreakRate(limitUpCount int) float64 {
	now := time.Now()
	day := data.TradingDayDate(now)
	e.mu.RLock()
	dc, useHithink := e.coordinator, e.riskHithink
	cached := e.brkRateDay == day && now.Sub(e.brkRateAt) < riskBreakRateTTL
	cachedVal := e.brkRateVal
	e.mu.RUnlock()
	if cached {
		return cachedVal
	}
	if !useHithink || dc == nil {
		return math.NaN()
	}
	// 取数不在持锁区间内做（网络调用持有 e.mu 会把整台引擎卡住）。
	brk, err := dc.PoolLimitBreak("")
	val := math.NaN()
	if err == nil {
		if denom := limitUpCount + len(brk.Stocks); denom > 0 {
			val = float64(len(brk.Stocks)) / float64(denom) * 100
		}
	}
	e.mu.Lock()
	e.brkRateAt, e.brkRateVal, e.brkRateDay = now, val, day
	e.mu.Unlock()
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.brkRateVal
}

// indexMASlopes 指数 MA20/MA60 斜率（§P2，日级缓存：跨交易日才重算，避免每轮拉指数日K）。
// 取数失败/无源时缓存保持 NaN（弃权），不影响状态机其余维度投票。
// English: index MA20/MA60 slopes (P2) with a daily cache (recompute only on a new trading day). On
// failure/no-source the cached NaN persists (abstain), leaving the other state votes unaffected.
func (e *Engine) indexMASlopes() (float64, float64) {
	today := data.TradingDayDate(time.Now())
	e.mu.RLock()
	cached := e.maSlopeDay == today && e.maSlope20 == e.maSlope20 // 非 NaN 才算已缓存
	m20, m60 := e.maSlope20, e.maSlope60
	market := e.marketAPI
	e.mu.RUnlock()
	if cached {
		return m20, m60
	}
	if market == nil {
		return math.NaN(), math.NaN()
	}
	s20, s60 := market.GetIndexMASlopes()
	e.mu.Lock()
	e.maSlopeDay, e.maSlope20, e.maSlope60 = today, s20, s60
	e.mu.Unlock()
	return s20, s60
}

// SetLongShortConfig 固化本引擎的做多/做空开关（共享引擎在构建时由注册表按共享组配置设置）。
// English: pins this engine's long/short toggles at build time (the registry sets them from the
// shared group's config so the engine doesn't need to re-read a specific account at runtime).
func (e *Engine) SetLongShortConfig(longEnabled, shortEnabled bool) {
	e.mu.Lock()
	e.longEnabled = longEnabled
	e.shortEnabled = shortEnabled
	e.mu.Unlock()
	if e.combatAgent != nil {
		e.combatAgent.SetShortEnabled(shortEnabled)
	}
}

// syncAccountConfig 将账号级配置应用到本引擎（仅独占引擎使用）：
//   - 做多/做空开关：按账号持久化的状态覆盖引擎内存开关
//   - 战法参数：热更新到本账号的 combat_agent（runner 按账号读取）
//
// 共享引擎（userID 为空）跳过——其配置已在构建时按共享组固化，所有共享账号配置一致，
// 因此任何设备读到同一份结果。
// English: applies this account's config to the engine (per-account non-shared engines only) — the
// account-persisted long/short toggles override the in-memory switches, and the account's strategy
// params are hot-reloaded into this account's combat agent. Shared engines (empty userID) skip this:
// their config was pinned at build time from the shared group, whose members all share one config.
func (e *Engine) syncAccountConfig() {
	e.mu.RLock()
	cfgMgr, userID := e.cfgMgr, e.userID
	// §WMQ-1：共享引擎(空 userID)热同步源回退 qmtCfgUserID（首建账号）；
	// 仍为空（无 QMT 控制器的表内共享）则维持旧跳过语义。
	qmtSrc := userID
	if qmtSrc == "" {
		qmtSrc = e.qmtCfgUserID
	}
	e.mu.RUnlock()
	if cfgMgr == nil || (userID == "" && qmtSrc == "") {
		return
	}
	// 账号级作战配置（多空开关/战法参数）仍仅独占引擎应用：共享引擎各成员配置在
	// 构建期固化，运行期混入任何单成员的账号级配置都会污染其他成员（保持原语义）。
	if userID != "" {
		ls := cfgMgr.GetLongShortConfigFor(userID)
		e.mu.Lock()
		e.longEnabled = ls.LongEnabled
		e.shortEnabled = ls.ShortEnabled
		e.mu.Unlock()
		// 把多空开关、D1 配置、仓位风控与战法参数同步到战斗代理（含止损/ATR 停损参数）。
		if e.combatAgent != nil {
			e.combatAgent.SetShortEnabled(ls.ShortEnabled)
			e.combatAgent.SetD1Config(cfgMgr.GetD1ConfigFor(userID))
			pos := cfgMgr.GetRulesFor(userID).Position
			e.combatAgent.SetPositionDailyDropPct(pos.DailyDropAlertPct)
			e.combatAgent.SetATRStop(pos.ATREnabled, pos.ATRStopMult)
			sc := cfgMgr.GetStrategyConfigFor(userID)
			if sc != nil {
				e.combatAgent.HotReload(sc)
			}
		}
	}
	// QMT 实盘配置热同步：每轮从配置管理器读取，控制器据此切换 enabled/mode/参数（5s 生效）。
	// 必须用账号级 GetQMTConfigFor（而非全局 GetRulesFor().QMT）：账号级覆盖优先，且可避免
	// Watch/Load 重置全局 m.Rules 后，把已开启的实盘链路短暂关掉（开关"秒关"的潜在根因）。
	// §GAP1.7 黑名单接线：Theme.BlackList 一并同步进下单守卫（此前仅死代码 risk.go 消费）。
	// English: hot-sync the per-user QMT config each cycle (GetQMTConfigFor, not the global
	// GetRulesFor().QMT) so a Load()-reset of the global rules can't transiently disable a live link.
	if c := e.QMTController(); c != nil && qmtSrc != "" {
		q := *cfgMgr.GetQMTConfigFor(qmtSrc)
		// §F-9（20260917 缺陷修复批）不再把 Theme.BlackList（板块名）并进个股黑名单：
		// 板块名永远匹配不到纯代码（CodeInBlacklist 无命中），实际拦截由 signalctl 两通道的
		// SectorBlacklist 独立生效（liveSignalPolicy/paperSignalPolicy 直读 Theme.BlackList）。
		// 旧并线只污染下单守卫黑名单语义（§GAP1.7 的历史补偿，风控死代码删除后失去意义）。
		// §QMT-PENDING 开关队列：普通配置变更只入队不立即生效，交易时段由 scoreCycle 的
		// ApplyPendingConfig 消费（重建 executor）。防止休市时配置立即翻转实盘行为。
		c.QueueConfigUpdate(q)
	}
	// §GAP5.1→§FIX-7(20260919)：日预算同步已从打分循环移除——LLM 客户端是进程级共享实例，
	// 各引擎按自己的 userRules 反复 SetBudgets 会互相覆盖（谁最后刷分谁说了算，且咨询/
	// 共享路径可能整体跳过，见旧守卫 engine.go:858）。预算现由配置装配（llmcfg.Resolve→New）
	// 与热更新（main.go SetLLMRecreate→SetBudgets）两条必经路径统一写入。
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

// paperSignals 把本轮买入/卖出信号交给纸面撮合器（paper）记账。
//
// 两条边界：① 撮合回调与 paper 实例在**锁内取、锁外调**（回调里会再回锁引擎，锁内调会自锁）；
// ② 统一卖出闸（sellMode=on）在交给 paper 之前先过一遍 `unifiedSellGateSigs`，
// 保证"纸面成交"与"实盘下单"看到的是同一份卖出裁决，不会一个放行一个拦截。
func (e *Engine) paperSignals(emit []combat_agent.Signal, exit []combat_agent.Signal, quotes map[string]*data.StockInfo, sellMode string) {
	e.mu.RLock()
	dispatch := e.paperOnSignals
	pe := e.paper
	e.mu.RUnlock()

	// §INDUSTRY-DAY-CACHE（2026-11-18）：撮合前在**锁外**预热当日行业名。
	// paper.OnSignals 持写锁逐票问行业（本票 + 遍历持仓），首轮冷缓存会在锁内打东财
	// （≈300ms/票）把锁占住。这里按日一次把"本轮信号 + 当前持仓"的行业名填进共享缓存，
	// 使锁内每行 industryOf 命中内存。预热失败（返回空）不入缓存、下轮自然重试，fail-open 不变。
	// English: pre-warm industry names outside the ledger lock, once per day, for this round's
	// signal codes plus current holdings — so the in-lock industry lookups are pure memory hits.
	e.warmPaperIndustries(emit, exit, pe)
	unifiedOn := sellMode == "on"
	if unifiedOn {
		emit = unifiedSellGateSigs(emit)
		exit = unifiedSellGateSigs(exit)
	}
	combined := make([]combat_agent.Signal, 0, len(emit)+len(exit))
	combined = append(combined, emit...)
	combined = append(combined, exit...)
	// §DYN-SIZE P3：与 live 通道同源解析信号质量权重（方案 §5「通道一致」测试锁）——
	// 两通道读同一张表、同一分桶键，paper 的 QualityWeight 与 live 逐字相同。
	e.annotateQualityWeights(combined)
	// §FLOW-FACTOR：与 live 通道同源挂载净流入率（只挂买入；卖出侧由统一裁决路径单独挂）。
	e.annotateFlowFactors(combined, quotes)
	if dispatch != nil {
		dispatch(combined, nil, quotes)
		return
	}
	if pe != nil && pe.Enabled() && data.IsFullTradingHours(time.Now()) {
		// §SIGNAL_CONTROLLER：全局回退账本同样先过控制器 paper 通道（多账号 registry 路径已裁定，
		// 此回退供无 registry 单引擎场景，准入语义一致、不留旁路）。
		pe.OnSignals(e.filterPaperAdmitted(e.liveOwner(), combined, time.Now()), quotes)
	}
}

// unifiedSellGateSigs §SELLPOINT-UNIFY P3 卖出证据闸：剔除"做多向且 SellAction 命中（close/trim）"
// 的探测器卖出信号（切闸后它们只是证据，供裁决层内核与展示消费），买入信号与做空方向信号
// （融券空单的开/平流程不经统一卖出通道）原样保留。
// English: P3 evidence gate — drops long-side detector sells (close/trim) once the unified gate is on;
// buys and short-book signals pass through.
func unifiedSellGateSigs(sigs []combat_agent.Signal) []combat_agent.Signal {
	if len(sigs) == 0 {
		return sigs
	}
	out := make([]combat_agent.Signal, 0, len(sigs))
	for _, s := range sigs {
		if s.Direction != "做空" && combat_agent.SellAction(s) != "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ── §SIGNAL_CONTROLLER 信号控制器接线（20260917，方案 docs/SIGNAL_CONTROLLER_PLAN_20260917.md）──
//
// 原实盘买入确认状态机（realBuyConfirmPass/pruneRealBuyConfirm/buyConfirmReal）已整体迁入
// internal/signalctl：战法白名单、个股/板块黑名单、持续性确认窗（探针+扳机）统一在控制器
// live 通道裁定；引擎按裁定分发 autoPlace。原"双入口各自比对白名单"（autoPlace 内联 +
// risk.Gate）收敛为控制器唯一实现（gate 保留同源的成员判定作执行侧最后防线）。

// SignalCtl 返回本引擎的信号控制器（registry/server 编排与审计端点消费）。
// 惰性初始化：正常经 New() 装配；直接构造 Engine 的测试/旧路径也保证可用（不留 nil 旁路）。
// English: returns this engine's signal controller, lazily initialized so no code path (including
// struct-literal test engines) can bypass admission.
func (e *Engine) SignalCtl() *signalctl.Controller {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sigCtl == nil {
		e.sigCtl = signalctl.New()
	}
	if e.liveDecisions == nil {
		e.liveDecisions = make(map[string]signalctl.Decision)
	}
	return e.sigCtl
}

// liveSignalPolicy 装配 live 通道准入策略快照：战法白名单/个股黑名单取实盘控制器**已生效**配置
// （§QMT-PENDING 语义保持——休市变更不入裁定），板块黑名单取账号规则 Theme.BlackList（实盘侧
// 此前只把板块名并进个股黑名单死匹配代码，现由控制器按 Sector 字段正确生效），
// 持续性参数取 Discipline。
// English: builds the live-channel policy from the controller's EFFECTIVE config (pending-queue
// semantics preserved), theme sector blacklist and discipline.
func (e *Engine) liveSignalPolicy() signalctl.Policy {
	pol := signalctl.Policy{Discipline: config.DefaultDisciplineConfig()}
	e.mu.RLock()
	ctrl, cfgMgr, uid := e.qmtCtrl, e.cfgMgr, e.userID
	e.mu.RUnlock()
	if ctrl != nil {
		q := ctrl.Config()
		pol.Strategies = q.Strategies
		pol.CodeBlacklist = q.Blacklist
		pol.Discipline = q.Discipline
	}
	if cfgMgr != nil {
		rules := cfgMgr.GetRulesFor(uid)
		if rules != nil {
			pol.SectorBlacklist = rules.Theme.BlackList
			pol.ShadowBlacklist = rules.SignalCtl.BlacklistShadow()
		}
		// §C4：enhance 是**系统级**配置，必须读全局；账号完整规则快照里的 enhance 可能是旧副本。
		// English: §C4 — enhance is system-level, so read the global snapshot; a full per-account
		// rules snapshot may carry a stale copy.
		pol.TechFilter = cfgMgr.GetEnhanceConfig().TechFilter
	}
	// §DYN-SIZE：注入市场环境快照 + 该账号定权配置/账本读数（未启用时合成恒 1.0，行为不变）。
	pol.Regime = e.regimeForAccount(uid)
	return pol
}

// paperSignalPolicy 装配 paper 通道准入策略：账号级 rules.paper.strategies 白名单 +
// rules.paper.blacklist 个股黑名单 + 全局主题板块黑名单 + 影子标志 + 账号级 paper 纪律。
// 供 registry 分发前逐账号裁定（paper 引擎不再持有确认状态机）。
// English: builds the paper-channel policy per account (whitelist/pools-following strategies,
// blacklists, discipline) — the paper engine no longer holds any confirmation state.
func (e *Engine) paperSignalPolicy(uid string) signalctl.Policy {
	pol := signalctl.Policy{Discipline: config.DefaultDisciplineConfig(), ShadowBlacklist: true}
	if uid == "" {
		e.mu.RLock()
		uid = e.userID
		e.mu.RUnlock()
	}
	if cm := e.cfgMgr; cm != nil {
		// §ANCHOR-FIRST-W3：纸面通道与实盘通道共用同一个账号级开关（`anchor_hard`）。
		// 为什么不给 paper 单开一个键：锚点口径是"风险线按哪个价算"，与账本类型无关；
		// 两本账各持一个开关必然出现"实盘按锚、纸面按成本"，同一个策略在两个账上给出
		// 不同的卖出裁决，对照表当场失去意义。
		if qc := cm.GetQMTConfigFor(uid); qc != nil {
			pol.AnchorHard = qc.AnchorHardEnabled()
		}
		if rules := cm.GetRulesFor(uid); rules != nil {
			pol.Strategies = rules.Paper.Strategies
			pol.CodeBlacklist = rules.Paper.Blacklist
			pol.SectorBlacklist = rules.Theme.BlackList
			pol.ShadowBlacklist = rules.SignalCtl.BlacklistShadow()
			pol.Discipline = rules.Paper.Discipline
			// §C4 enhance 系统级：读全局，避免账号快照旧副本。
			pol.TechFilter = cm.GetEnhanceConfig().TechFilter
		}
	}
	// §DYN-SIZE：注入市场环境快照（与 live 通道同源同值——方案 §5「通道一致」测试锁）。
	pol.Regime = e.regimeForAccount(uid)
	return pol
}

// liveDecisionKey 裁定注解键：纯代码+规范战法键（消息标注与分发对齐用）。
func liveDecisionKey(code, strategyKey string) string {
	return pureTsCode(code) + "|" + strategyKey
}

// liveDecisionOf 查某买入信号的最近 live 裁定（消息中心标注"为何没下单"）；无记录=pass/未裁定。
// English: looks up the latest live decision for annotation purposes (nil = admitted/silent).
func (e *Engine) liveDecisionOf(sig combat_agent.Signal) *signalctl.Decision {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if d, ok := e.liveDecisions[liveDecisionKey(sig.Code, signalctl.StrategyKeyOf(sig))]; ok {
		dd := d
		return &dd
	}
	return nil
}

// filterPaperAdmitted 模拟盘通道的按账号准入过滤（registry 分发前调用）：信号集送信号控制器
// paper 通道 Evaluate（白名单/黑名单/持续性确认窗，账号级参数），仅保留 pass 信号下发撮合。
// 卖出/提醒信号在控制器恒 pass（拦退出=强迫扛单），本过滤零侵入。返回可直接 OnSignals 的集合。
// English: per-account paper-channel admission filter used by the registry dispatch — only
// controller-passed signals reach the (now execution-only) paper engine.
func (e *Engine) filterPaperAdmitted(uid string, sigs []combat_agent.Signal, now time.Time) []combat_agent.Signal {
	if len(sigs) == 0 {
		return sigs
	}
	pol := e.paperSignalPolicy(uid)
	// 逐票风格权重在准入后挂到瞬态字段，随后经 OnSignals/fillLocked 原样透传；disabled 零操作。
	e.annotateSideWeights(sigs, now)
	decisions := e.SignalCtl().Evaluate(signalctl.ChannelPaper, uid, sigs, pol, now)
	// §SIZING-EVO R1：paper 通道同样落结构化快照（与 live 同源同口径，只换 Channel）。
	e.evoRecordDecisions(pol, decisions, sigs, "paper", uid, now)
	out := make([]combat_agent.Signal, 0, len(sigs))
	for i, s := range sigs {
		if decisions[i].Verdict != signalctl.VerdictPass {
			continue
		}
		// §DYN-SIZE：把控制器的缩放系数写回信号（paper 撮合金额 = 基准 × SizeScale）。
		// live 通道不经此字段（dispatchLive 直接传参给 autoPlace），两条腿同源同值。
		if sc := decisions[i].BuyScale; sc > 0 && sc != 1.0 {
			s.SizeScale = sc
		}
		out = append(out, s)
	}
	return out
}

// currentSidePolicy 返回买入执行可用的侧策略状态。开关关闭时零操作；开关已开但当日状态
// 尚未装配时 fail-closed，不能把初始化中的 disabled 零值当成放行许可。
func (e *Engine) currentSidePolicy(now time.Time) signalctl.SidePolicyState {
	st := e.SidePolicySnapshot()
	if !e.sidePolicyEnabled() {
		return signalctl.SidePolicyState{Mode: signalctl.SidePolicyLegacy, AllowNew: true, AllowAdd: true,
			TargetMultiplier: 1, LeftWeight: 1, RightWeight: 1, Reason: "side_policy_disabled"}
	}
	day := data.TradingDayDate(now)
	if !st.Enabled || st.Day != day {
		return signalctl.FailClosedSidePolicy(day, now, "side_policy_state_missing")
	}
	return signalctl.ApplySidePolicyFreshness(st, now)
}

// sideAdmissionClock 供测试固定黄金坑回购期窗口；生产路径一律真实时钟。
var sideAdmissionClock = func() time.Time { return time.Now().In(cntime.Loc) }

// sideStyleWeight 只把逐票风格权重挂到信号瞬态字段；账户级 FlowBlend 不被改写。
func (e *Engine) sideStyleWeight(sig combat_agent.Signal, now time.Time) float64 {
	// 黄金坑回购期：侧策略风格权重归中性 1.0，与 TM 中性化同一时点、同一判据。
	if signalctl.SideBuyFullRelease(now) {
		return 1.0
	}
	st := e.currentSidePolicy(now)
	if !st.Enabled {
		return 0
	}
	weight := 1.0
	switch sig.EntryStyle {
	case "left":
		weight = st.LeftWeight
	case "right":
		weight = st.RightWeight
	}
	return signalctl.CombineSideWeight(1, weight)
}

// annotateSideWeights 给**买入**信号挂"方向风格权重"（SideWeight）。
//
// 只挂 buy 且非做空的信号：卖出裁决走的是另一条路径（judgeSellPositions），在那里算权重
// 等于让同一个字段被两套判据写。策略关掉（sidePolicyEnabled=false）时整段不动，
// 信号上的 SideWeight 保持零值 ⇒ 下游按 1.0 处理，与引入本特性之前逐字节一致。
func (e *Engine) annotateSideWeights(sigs []combat_agent.Signal, now time.Time) {
	if !e.sidePolicyEnabled() {
		return
	}
	for i := range sigs {
		if sigs[i].Action == "buy" && sigs[i].Direction != "做空" {
			sigs[i].SideWeight = e.sideStyleWeight(sigs[i], now)
		}
	}
}

// observeSideLeft 复刻载体同规则连续观察：间隔不足的重复轮不写入，跨日自动分键。
func (e *Engine) observeSideLeft(channel string, sig combat_agent.Signal, now time.Time) bool {
	if !e.sidePolicyEnabled() || sig.EntryStyle != "left" || sig.StrategyID == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	day := data.TradingDayDate(now)
	key := day + "|" + channel + "|" + pureTsCode(sig.Code) + "|" + sig.StrategyID
	gap := time.Duration(config.CarrierSideLeftStableGapSec() * float64(time.Second))
	e.sideMu.Lock()
	defer e.sideMu.Unlock()
	if e.sideLeftObs == nil {
		e.sideLeftObs = make(map[string][]signalctl.SideObservation)
	}
	for k := range e.sideLeftObs {
		if !strings.HasPrefix(k, day+"|") {
			delete(e.sideLeftObs, k)
		}
	}
	seen := e.sideLeftObs[key]
	if len(seen) == 0 || now.Sub(seen[len(seen)-1].At) >= gap {
		seen = append(seen, signalctl.SideObservation{At: now, Score: sig.Score})
		if len(seen) > config.CarrierSideLeftStableRounds() {
			seen = seen[len(seen)-config.CarrierSideLeftStableRounds():]
		}
		e.sideLeftObs[key] = seen
	}
	return signalctl.StrongLeftSignal(signalctl.SideSignal{EntryStyle: sig.EntryStyle, Score: sig.Score, Threshold: sig.Threshold},
		1, false, seen, now)
}

// sideHardEvidence 只认真实委托留痕：同日战略买入任意状态都建立 same_symbol_day 意图；
// TP/TT 卖出任意状态都建立 tp_rebuy_block。没有账本或读取失败时证据不可得，调用方必须拒绝。
func (e *Engine) sideHardEvidence(uid, code, day string) (tpFired, sameSymbolDay, available bool) {
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil || uid == "" {
		return false, false, false
	}
	rows, err := st.RealOrdersForUser(uid)
	if err != nil {
		return false, false, false
	}
	code = pureTsCode(code)
	for _, o := range rows {
		if pureTsCode(o.Code) != code {
			continue
		}
		if o.SignalID == fmt.Sprintf("sell:%s:tp:%s", code, day) || o.SignalID == fmt.Sprintf("sell:%s:tt:%s", code, day) {
			tpFired = true
		}
		if strings.HasPrefix(o.SignalID, "buy:") && strings.HasSuffix(o.SignalID, ":"+day) {
			sameSymbolDay = true
		}
	}
	return tpFired, sameSymbolDay, true
}

// liveSideHeldQty 只把真实持仓数量当 held；在途买单不是持仓，不能借此取得 L2 强左侧例外。
func (e *Engine) liveSideHeldQty(uid, code string) (float64, bool) {
	book := e.accountBookFor(uid)
	if book.PositionsErr != nil {
		return 0, false
	}
	for _, p := range book.Positions {
		if pureTsCode(p.TsCode) == pureTsCode(code) && p.Qty > 0 {
			return float64(p.Qty), true
		}
	}
	return 0, true
}

// admitSideBuy 是 live/paper 自动买入共同的执行侧准入。disabled 时不读账本、不记观察、
// 不写权重，保持旧行为；enabled 时硬闸证据不可达一律 fail-closed。
func (e *Engine) admitSideBuy(uid string, sig combat_agent.Signal, intent string, heldQty float64, heldKnown bool,
	now time.Time, channel string, paperSameDay bool) (bool, string) {
	st := e.currentSidePolicy(now)
	if !st.Enabled {
		return true, ""
	}
	// 黄金坑回购期：14:00 后侧策略不再控制买入权限，连证据缺失的 fail-closed 也一并让路。
	// sameDay 仍照常计算并交给 BuyAdmission 的非侧闸；同进程预占 reservedSymbolToday
	// 依然生效，避免放开后同日同票被重复买入。
	fullRelease := signalctl.SideBuyFullRelease(now)
	if !heldKnown && !fullRelease {
		return false, "side_policy_position_unknown"
	}
	day := data.TradingDayDate(now)
	tpFired, sameDay, evidenceOK := e.sideHardEvidence(uid, sig.Code, day)
	if !evidenceOK && !fullRelease {
		return false, "side_policy_evidence_unavailable"
	}
	stable := e.observeSideLeft(channel, sig, now)
	ok, reason := signalctl.BuyAdmission(st, intent, heldQty,
		signalctl.SideSignal{EntryStyle: sig.EntryStyle, Score: sig.Score, Threshold: sig.Threshold},
		tpFired, sameDay || paperSameDay || e.reservedSymbolToday(uid, sig.Code, day), stable, now)
	if !ok {
		e.mu.Lock()
		if e.liveDecisions == nil {
			e.liveDecisions = make(map[string]signalctl.Decision)
		}
		e.liveDecisions[liveDecisionKey(sig.Code, signalctl.StrategyKeyOf(sig))] = signalctl.Decision{
			Channel: signalctl.Channel(channel), Account: uid, Verdict: signalctl.VerdictBlock,
			Stage: "side_policy", Code: sig.Code, Name: sig.Name, Strategy: sig.Strategy,
			SKey: signalctl.StrategyKeyOf(sig), Reason: reason, At: now,
		}
		e.mu.Unlock()
	}
	return ok, reason
}

// paperSideAdmission 给纸面执行器的同型回调；paperSameDay 来自纸面自己的自动委托留痕，
// TP 仍只读实盘柜台证据，绝不从纸面 Reason 文本伪造 TP 来源。
func (e *Engine) paperSideAdmission(uid string) paper.BuyAdmissionFunc {
	return func(sig combat_agent.Signal, intent string, heldQty float64, sameDay bool, now time.Time) (bool, string) {
		return e.admitSideBuy(uid, sig, intent, heldQty, true, now, "paper", sameDay)
	}
}

// SignalVerdicts 返回本引擎信号控制器的最近裁定留痕（审计端点用）。
// English: recent controller verdict tail for the audit endpoint.
func (e *Engine) SignalVerdicts(limit int) []signalctl.Decision {
	return e.SignalCtl().Recent(limit)
}

// IgnoreSignal §F-1（20260917 缺陷修复批）：用户手动忽略信号——对该 code@strategy 打
// 失效墓碑并同步移除消息中心条目（与引擎自动失效墓碑同口径，见 scoring_loop 失效墓碑）。
// strategy 为空时忽略该 code 当日全部活跃固化信号。返回实际打墓碑的信号条数。
// English: user-driven signal ignore — tombstone the pinned signal (code@strategy) and delete
// the matching message-center item, same mechanism as engine-side invalidation tombstones.
// Empty strategy tombstones every pinned signal of the code for today; returns tombstoned count.
func (e *Engine) IgnoreSignal(code, strategy string) int {
	if code == "" {
		return 0
	}
	if strategy != "" {
		e.signalStore.Invalidate(code, strategy)
		e.msgStore.Delete(code + "@交易信号@" + strategy)
		log.Printf("[engine] 用户忽略信号: %s(%s) 已打墓碑并移除消息", code, strategy)
		return 1
	}
	n := 0
	for _, s := range e.signalStore.List() {
		if s.Code != code {
			continue
		}
		e.signalStore.Invalidate(code, s.Strategy)
		e.msgStore.Delete(code + "@交易信号@" + s.Strategy)
		n++
	}
	log.Printf("[engine] 用户忽略信号: %s 全部战法, 墓碑 %d 条", code, n)
	return n
}

// clampCapPct 仓位帽钳制：≤0 按默认 35；>100 一律 100（配置可绕过前端直接写入，这里钳死）。
// 抽成函数是为了让"上限 >100 必须钳到 100"能被单测直接钉住——写在下单路径里时，
// 它会被单笔占比上限遮蔽（0.5×权益 先命中），集成用例根本走不到这条分支。
// English: clamp position caps (<=0 → 35, >100 → 100); extracted so the clamp itself is testable.
func clampCapPct(v float64) float64 {
	if v <= 0 {
		return 35
	}
	if v > 100 {
		return 100
	}
	return v
}

// isContinuousTrade 连续竞价时段门（§B6 软回踩）。做成包级变量是为了让单测能把
// "集合竞价 / 收盘竞价"钉死——否则用例的通过与否会依赖跑测试的时刻（凌晨跑通、开盘跑红）。
// 生产装配期不覆盖它，永远等于 data.IsContinuousTrade。
// English: session gate seam for the pullback rule; tests pin it, production keeps data.IsContinuousTrade.
var isContinuousTrade = data.IsContinuousTrade

// autoPlace AUTO_TRADING_PLAN M1：qmt.enabled + mode=auto 时把做多买入信号直连网关下单。
// 幂等：signal_id 唯一键（Orders 表 UNIQUE），熔断中跳过；现价缺省时用信号触发价。
// 金额按 fixed_amount（受 max_positions 预检约束）；code 补后缀便于网关识别交易所。
// §SIGNAL_CONTROLLER 20260917：本函数只负责执行（模式/涨停封板/整手/资金降档/幂等/下单），
// 战法白名单与买入确认状态机已迁出——调用方必须先经信号控制器 pass 裁定（dispatchLive 收口，
// 本函数包私不可外部直调，防绕过准入的后门）。
// English: AUTO_TRADING_PLAN M1 — pure execution (mode/sealed-board/lot/cash/idempotency); strategy
// whitelist & confirm moved to the signal controller; unexported so no path bypasses admission.
// autoPlace 执行层入口（无动态定权版本）：等价于 autoPlaceScaled(…, 0, false)。
// 保留旧签名是为了不惊动大量既有执行层单测；生产唯一调用方 dispatchLive 走带缩放的版本。
// English: the no-sizing entry point (equivalent to autoPlaceScaled(…, 0, false)); kept so the
// existing execution-layer tests stay untouched. The only production caller is dispatchLive.
func (e *Engine) autoPlace(sig combat_agent.Signal, live map[string]*data.StockInfo) {
	e.autoPlaceScaled(sig, live, 0, false, dynBudgetCtx{})
}

// atrRiskBudgetQty §C3 由账户权益与 ATR 止损距离倒推股数。
// 返回 (股数, 权益, ok)；ATR<=0、权益不可得、无实盘账本时 ok=false（整条弃权，不伪造成 0）。
// 止损倍数取该账号 rules.position.atr_stop_mult，缺省 2.5（与纪律/ATR 动态止损同口径）。
// English: §C3 derives the risk-budget lot count from equity and ATR stop distance; missing inputs
// abstain. The stop multiplier comes from the account's position config (default 2.5).
func (e *Engine) atrRiskBudgetQty(sig combat_agent.Signal, price, riskPct float64) (qty int, equity float64, ok bool) {
	if sig.ATR <= 0 || price <= 0 || riskPct <= 0 {
		return 0, 0, false
	}
	e.mu.RLock()
	st := e.realStore
	cm := e.cfgMgr
	uid := e.userID
	e.mu.RUnlock()
	if uid == "" {
		uid = e.liveOwner()
	}
	if st == nil || uid == "" {
		return 0, 0, false
	}
	total := e.totalAssetsFor(uid)
	if total <= 0 {
		return 0, 0, false
	}
	mult := 2.5
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Position.ATRStopMult > 0 {
			mult = rules.Position.ATRStopMult
		}
	}
	stopDist := sig.ATR * mult
	if stopDist <= 0 {
		return 0, 0, false
	}
	riskAmt := total * riskPct / 100
	return int(riskAmt/stopDist/100) * 100, total, true
}

// dynamicBuyQty §DYN-SIZE-v3 实盘动态预算：总资产 × 动态缩放，再受行业/单票 35% 额度与现金约束。
//
// 口径见 docs/DYN_SIZE_V3_PLAN_20261023.md §4。关键点：
//   - 基数=券商 total_asset（不可得时回落 TotalAssets；两者皆无 → 不开仓）；
//   - 行业/单票额度把**在途买单**计入当前市值，避免连续信号穿透；
//   - 行业未知时禁用行业额度，单票 35% 始终兜底；
//   - 额度不足 1 手 → 跳过，不允许“先凑 1 手”突破 35%。
//
// English: v3 live dynamic budget — total assets × scale, then capped by 35% industry/stock rooms
// (including pending buys) and cash. Missing equity abstains; an insufficient room skips instead
// of forcing one lot through the cap.
// dynBudgetCtx 定权层带给执行层的拆分读数（§DYN-SIZE v4 / 方案 §1.4）。
//
// 为什么单独造一个类型而不是多传两个 float：这三个数必须**成组**出现——只带 MS 不带 SS
// 会让单笔金额按市场组算、目标按另一套算；带全零则执行层显式回落到旧的 buyScale 口径
// （老调用点与单测仍在用旧签名，回落路径要可辨识，不能装作有拆分）。
// English: the split reading passed from sizing into execution as one unit; all-zero means the
// caller stayed on the legacy blended buyScale.
type dynBudgetCtx struct {
	MarketScale float64
	StockScale  float64
	// FlowBlend §FLOW-BLEND 后置金额乘子（0.80~1.20，默认 1.0）。定权层算、执行层用同一值；
	// 0=未注入（兜底按 1.0，见 hasSplit/下文取值），不把"没传"当成缩额。
	FlowBlend float64
	// TargetMultiplier 侧策略战略目标乘子；0=未注入=1.0，T 调用恒传 1.0。
	TargetMultiplier float64
	// TimeRamp D7 分时释放因子；0=未注入=1.0，T 调用恒传 1.0（结构上不缩 T 额度）。
	TimeRamp float64
	// Intent §HIGH-CHURN-FIX §13.2（owner 2026-12-03）：new / add。加仓与龙头/N 形
	// 豁免分时 ramp 钳制（但仍吃总动态仓位预算）；空串等同 new。
	Intent string
	// QuadrantDecision/Reason §FLOW-QUADRANT 四象限决策（由 Decision 带出，传给风控最后一道闸）。
	// "block_buy"=禁抄底/禁加仓→拒单；空=不拦。
	QuadrantDecision string
	QuadrantReason   string
	// MissingKeyInput 数据盲区标志（目标封顶半仓，且日内 T 层整体关闭，§1.5）。
	MissingKeyInput bool
	// MissingKeyDims §INDEX-BLIND：与上面那枚 bool 同组的"缺了哪几维"。
	// 构造点必须一起带（漏带＝卡片只能显示"缺失"两个字，处置方向又得靠猜）。
	MissingKeyDims []string
	// At 本轮快照时刻（北京时间）。黄金坑回购期据此把侧策略乘子归 1.0，
	// 不读 mode/level——bear / range / bull 三态在 14:00 后一视同仁。
	At time.Time
	// §SECTOR-FACTOR P2：板块因子只读标量（与 Decision 同名同义）。空/0 均表示"未注入或弃权"，
	// 不参与任何金额算术，只供 reason 落库与观察期相关性分析。
	// English: P2 read-only sector-factor scalars travelling alongside MS/SS; never used in sizing math.
	SectorState   string
	SectorFactor  float64
	SectorObserve bool
	KellyFactor   float64
}

// hasSplit 是否带了有效拆分读数。
func (c dynBudgetCtx) hasSplit() bool { return c.MarketScale > 0 && c.StockScale > 0 }

// targetMultiplier 14:00 之后的目标仓位乘子（只抬不压）。
//
// 14:00 后的"中性化"只对**压低**方向生效：bear 的 TM<1 放回 1.0（恢复原意），
// bull 的 TM>1 保留（"牛市就是可以顶穿 14:00 的中性化"）。写成恒 1.0 会让牛市在 14:00
// 反而少配 15%，方向与 owner 2026-12-02 的二次裁决相反。
func (c dynBudgetCtx) targetMultiplier() float64 {
	// 14:00 后侧策略不再缩放目标——**只抬不压**（owner 2026-12-02 二次裁决）：
	// bear 的 TM<1 放回 1.0（原意），bull 的 TM>1 **保留**（"牛市就是可以顶穿 14:00 的
	// TM 中性化"）。写成恒 1.0 会让牛市在 14:00 反而少 15%，方向与裁决相反。
	if signalctl.SideBuyFullRelease(c.At) {
		if c.TargetMultiplier > 1 {
			return c.TargetMultiplier
		}
		return 1.0
	}
	if c.TargetMultiplier <= 0 || math.IsNaN(c.TargetMultiplier) {
		return 1.0
	}
	return c.TargetMultiplier
}

// timeRamp D7 释放因子；0/NaN/Inf 一律 1.0（未注入 = 今天的行为）。
// 牛市档 1.15 大于 1，**盲区里也照原样放行**（owner 2026-12-02：牛市就是可以顶穿
// 盲区 50% 的封顶）；bear 的 ≤1 档结构上不会穿透。
func (c dynBudgetCtx) timeRamp() float64 {
	if c.TimeRamp <= 0 || math.IsNaN(c.TimeRamp) || math.IsInf(c.TimeRamp, 0) {
		return 1.0
	}
	return c.TimeRamp
}

// isRampExemptSignal §HIGH-CHURN-FIX §13.2（owner 2026-12-03）+ §PATTERN-TPOOL（2026-12-04）：
// 只认 dragon/n_shape 两类形态战法豁免分时 ramp 钳制（owner 2026-12-16 §1.5 裁决收窄）。
// 规范键取自 signalctl.StrategyKeyOf，再用归一表兜底中英文别名。
// double_bump / dragon_return / momentum 不再享受 T 池与 ramp 特权（见 §T-POOL-PRIVILEGE）。
// 用归一表而非写中文：与准入探针/幂等键同一键空间，避免两套口径。
func isRampExemptSignal(sig combat_agent.Signal) bool {
	key := signalctl.StrategyKeyOf(sig)
	if patternStrategyKey(key) {
		return true
	}
	name := combat_agent.NormalizeStrategyName(sig.Strategy)
	return name == combat_agent.NormalizeStrategyName("dragon") ||
		name == combat_agent.NormalizeStrategyName("n_shape")
}

// patternStrategyKey 形态战法的规范键集合（**唯一一份**，ramp 豁免与 T 池豁免共用）。
// 2026-12-16 §1.5 收窄为龙头/N 形两类：新增形态类目只改这里——两处各写一份名单，
// 迟早出现"有的形态吃得到池、有的吃不到"，而这种漂移在屏上没有任何报错。
func patternStrategyKey(key string) bool {
	switch key {
	case "dragon", "n_shape":
		return true
	}
	return false
}

// effectiveRamp 把"是否豁免"套到分时 ramp 上：只抬不压。
// 豁免时取 max(ramp, 1.0)——ramp 的 bull 档是 1.15，恒 1.0 会把牛市压回 1.0（反而少买 13%），
// 与"豁免钳制"的意图相反；只有 bear 的 0.35/0.50 需要被抬到 1.0。
func effectiveRamp(base float64, exempt bool) float64 {
	if exempt && base < 1.0 {
		return 1.0
	}
	return base
}

// shadowTargetRatio 影子期的目标仓位读数基准（固定 50%）。
// 影子模式的定义是"只留痕不执法"，但留痕必须有个可比较的目标值；用真实 MS 会让影子与正式
// 同一份日志无法区分"缩到一半"还是"按因子缩"。owner 方案 §1.5 定的是 0.50。
const shadowTargetRatio = 0.50

// tLiveFor 返回该账号当日的实盘 T 账本；accountsRoot 未注入（无数据目录）时返回 nil，
// 调用方按"无 T 腿"处理——这只在纯内存/单测环境出现，生产恒有目录。
func (e *Engine) tLiveFor(uid string) *tLiveStore {
	if uid == "" {
		uid = e.liveOwner()
	}
	e.mu.RLock()
	rg, root := e.tLiveReg, e.accountsRoot
	e.mu.RUnlock()
	if rg != nil {
		return rg.get(uid)
	}
	if root == "" {
		return nil
	}
	e.mu.Lock()
	if e.tLiveReg == nil {
		e.tLiveReg = newTLiveRegistry(root)
	}
	rg = e.tLiveReg
	e.mu.Unlock()
	return rg.get(uid)
}

// dynBuyReadout §DECISION-TODAY（2026-10-28）一次动态预算计算的读数快照。
//
// 只看"这一笔为什么是这个量/为什么没买"需要的数：定权拆分（MS/SS/单笔占比）→ 账户目标层
// （总资产/现金/目标/当前/剩余）→ 三道额度帽（行业/单票/簇）→ 结果（数量/受限项/拒因）。
// 它只描述当次计算，不参与判定；调用方负责落 signal_decisions（被拦也落）。
type dynBuyReadout struct {
	At              time.Time
	MarketScale     float64
	StockScale      float64
	PerTradePct     float64
	Total           float64
	Cash            float64
	Target          float64
	CurStrat        float64
	Room            float64
	IndustryRoom    float64
	StockRoom       float64
	ClusterRoom     float64
	CappedBy        string
	SkipReason      string
	Qty             int
	Notional        float64
	MissingKeyInput bool
	// MissingKeyDims §INDEX-BLIND：这一笔定权时缺的到底是哪几维（进决策快照的 reason）。
	MissingKeyDims []string
	CashStale      bool
	// §MANUAL-BOOK-FALLBACK（11-06）：本轮账户维度读数来自柜台还是 owner 手动维护的实盘。
	// 只作展示/排障标注，不参与任何硬闸；空值＝今天的柜台口径，前端按"字段存在才显示"兼容。
	Source string
	AsOf   string
	// PendingNote §P1-1（2026-10-30）在途买单占用的一句话摘要（空=无在途）。
	// 事故当天「受限项=target」看不出是谁占的，这条把代码/数量/状态点出来。
	PendingNote string
	// PatternNote §PATTERN-TPOOL §1.2⑥ 读数：形态战法这一笔吃到多少 T 池。
	// 空＝不是形态战法（类目未命中）；`pattern_pool=off`＝是形态战法但开关没开
	// （让"功能等于没接"在决策快照上直接可见，不只靠启动清单那一行）。
	PatternNote string
	// §SECTOR-FACTOR P2 只读标量（从 dynBudgetCtx 原样搬入，供 reason 拼装）。
	// English: P2 read-only sector-factor scalars copied from dynBudgetCtx for the reason text.
	SectorState   string
	SectorFactor  float64
	SectorObserve bool
	KellyFactor   float64
}

// dynamicBuyQty 算一笔买入的最终股数，并把每一项乘子的读数一并带出。
//
// 返回值第二项是"读数"而不是错误：缺关键读数时本函数仍返回股数（按保守口径），
// 由调用方决定是下单还是弃权——把"算不出"与"算出 0"混在一个 int 里，
// 事后审计就分不清"没买是因为判据缺"还是"没买是因为算出来就是 0"。
// 所有乘子（凯利/板块/方向/预算）的入参来自 ctx，本函数不再自己取数：取数在锁外做完，
// 这里只做纯计算，保证同一份 ctx 重算两次结果一致（撮合与审计用同一把尺）。
func (e *Engine) dynamicBuyQty(sig combat_agent.Signal, price, buyScale float64, sizingCfg config.SizingConfig, ctrl *trading.Controller, ctx dynBudgetCtx) (int, *dynBuyReadout) {
	out := &dynBuyReadout{At: time.Now(), MissingKeyInput: ctx.MissingKeyInput, MissingKeyDims: ctx.MissingKeyDims}
	// §SECTOR-FACTOR P2：把只读标量从 ctx 搬入本笔读数（供 persistDynBuyDecision 拼 reason）。
	// English: copy the P2 sector scalars from ctx for the persisted decision reason.
	out.SectorState, out.SectorFactor, out.SectorObserve, out.KellyFactor =
		ctx.SectorState, ctx.SectorFactor, ctx.SectorObserve, ctx.KellyFactor
	e.mu.RLock()
	st := e.realStore
	uid := e.userID
	mkt := e.marketAPI
	e.mu.RUnlock()
	if uid == "" {
		uid = e.liveOwner()
	}
	if st == nil || uid == "" || mkt == nil {
		log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：账本/账号/行情未就绪", sig.Code)
		out.SkipReason = "账本/账号/行情未就绪"
		return 0, out
	}
	// §MANUAL-BOOK-UNIFY（11-06 裁决 1）：账户维度读数统一走这一个 resolver，两维各自选源。
	// 柜台在报数 ⇒ 逐字今天的柜台口径；柜台不报数且 owner 维护了当日手动账 ⇒ 用那份（内存选择，绝不写回 real_*）。
	acctBook := e.accountBookFor(uid)
	out.Source = acctBook.Source
	out.AsOf = acctBook.AsOf
	// 基数优先用 total_asset；资金维来自手动账时不许拿柜台账本合计去补，
	// 否则两本账会混成一份看似精确的基数。
	total := 0.0
	if acctBook.Account.TotalAsset > 0 {
		total = acctBook.Account.TotalAsset
	} else if acctBook.CashSource != accountSourceManual {
		if v := e.totalAssetsFor(uid); v > 0 {
			total = v
		}
	}
	out.Total = total
	if total <= 0 {
		log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：总资产不可得", sig.Code)
		opslog.DayOnce("dynbudget-equity:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-SIZE-v3 总资产不可得，跳过 %s(%s)", sig.Code, sig.Name)
		})
		out.SkipReason = "总资产不可得"
		return 0, out
	}
	// 手动资金维（owner 裁决 1）：它现在**就是**本轮的可用资金口径，参与买入判定不再是越界行为；
	// 但 CashStale 仍保持 true、读数面仍带 source/asof——"用得上"不等于"和柜台读数一样可信"，
	// 这两件事在屏上必须分开，否则下一次没人维护手动账时没人看得出来。
	var cash float64
	if acctBook.CashSource == accountSourceManual {
		cash = acctBook.Account.AvailableCash
		out.Cash = cash
		out.CashStale = true
		log.Printf("[qmt] %s §MANUAL-BOOK 动态预算使用手动实盘资金 %.0f（source=manual asof=%s，非柜台读数）",
			sig.Code, out.Cash, acctBook.CashAsOf)
	} else {
		var fresh bool
		cash, fresh = ctrl.AvailableCash()
		out.Cash = cash
		out.CashStale = !fresh
		if !fresh {
			log.Printf("[qmt] %s §DYN-SIZE-v3 动态预算跳过：可用资金口径不可得（且未维护手动实盘）", sig.Code)
			opslog.DayOnce("dynbudget-cash:"+sig.Code, func() {
				opslog.Logf("quant", "§DYN-SIZE-v3 可用资金不可得，跳过 %s(%s)", sig.Code, sig.Name)
			})
			out.CashStale = true
			out.SkipReason = "可用资金口径不可得"
			return 0, out
		}
	}

	// 行业/单票额度分母=总资产；上限默认 35%，账号配置为正数时以配置为准。
	qcfg := ctrl.Config()
	indCap := clampCapPct(qcfg.RiskGate.SectorValuePct)
	stockCap := clampCapPct(qcfg.RiskGate.SingleStockValuePct)

	// 聚合当前市值：持仓 + 在途买单（已报全额/部成未成交余量）。
	// §DYN-SIZE v4 新增两条纪律（方案 §1.5）：
	// ① **fail-closed**：持仓读不到、或有持仓定价不了 → 本轮直接不开仓。旧实现 `err == nil`
	//    静默跳过等于把"读不到"当成"没有仓位"，目标剩余空间被高估——这正是"半仓之上一笔打满"
	//    的另一半根因（前一半天目标是把 Scale 当预算倍数）。
	// ② T 腿**不计入战略当前仓位**（CurStrat），但**全额计入行业/单票额度市值**：
	//    前者防止一笔日内低吸吃掉战略剩余空间，后者防止 T 腿变成"更便宜的资金来源"（§8.4.6）。
	stockVal := map[string]float64{} // 集中度口径的当前市值（含 T 腿，一行都不许少）
	indVal := map[string]float64{}
	// posByCode / posPrices 是喂给 fundsTargetCurRoom 的两份输入（§W-06 算式合一）：
	// 持仓按纯码索引，价格只放"能定出价"的（缺价的持仓让 curUnknown fail-closed，不进这里）。
	posByCode := map[string]store.RealPosition{}
	var frozenCash float64 // 冻结回购款（反 T 专款）
	curUnknown := false    // 有仓位读不到定价 → 本轮 fail-closed
	e.mu.RLock()
	industryFn := e.industryFn
	e.mu.RUnlock()
	industryOf := func(code string) string {
		if industryFn != nil {
			return strings.TrimSpace(industryFn(code))
		}
		if mkt == nil {
			return ""
		}
		return strings.TrimSpace(mkt.GetStockIndustry(pureTsCode(code)))
	}
	// 持仓同样吃 resolver：桥断时用 owner 维护的手动实盘行，且只读、
	// 不回填 real_positions。读不到这个事实必须保留（原 fail-closed 分支）。
	poses := acctBook.Positions
	if acctBook.PositionsErr != nil {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：持仓读取失败（fail-closed，不把读不到当成空仓）：%v", sig.Code, acctBook.PositionsErr)
		opslog.DayOnce("dyntarget-posread:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 持仓读取失败跳过 %s 原因=%v", sig.Code, acctBook.PositionsErr)
		})
		out.SkipReason = "持仓读取失败（fail-closed）"
		return 0, out
	}
	posPrices := map[string]float64{} // 供 T 腿按同一轮行情折市值（与底仓同源，不另取快照）
	for _, p := range poses {
		if p.Qty <= 0 {
			continue
		}
		px := p.CurPrice
		if px <= 0 {
			px = p.CostPrice
		}
		if px <= 0 {
			// 定价不可得的持仓**计入未知**而不是跳过：跳过会让 CurStrat 偏低、Room 偏高，
			// 方向是"更敢买"，正是本批要关掉的那类缺陷。
			curUnknown = true
			continue
		}
		code := pureTsCode(p.TsCode)
		v := px * float64(p.Qty)
		stockVal[code] += v
		posPrices[code] = px
		posByCode[code] = p
		// §W-06 算式合一：Σ底仓这一项**不再就地累加**，交给 fundsTargetCurRoom 统一算。
		// 以前这里手写 stratVal += v、下面手写 curStrat = stratVal − tBuyVal + tSellVal，
		// 与资金卡那套各算一遍，漂移了也没有任何报警（本次修的就是这个）。
		// English: the held-position term now feeds fundsTargetCurRoom instead of a local copy.
		if ind := industryOf(code); ind != "" {
			indVal[ind] += v
		}
	}
	pend, err := st.PendingBuys(uid, data.TradingDayDate(time.Now()))
	if err != nil {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：在途买单读取失败（连续信号会穿透目标）：%v", sig.Code, err)
		opslog.DayOnce("dyntarget-pendread:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 在途买单读取失败跳过 %s 原因=%v", sig.Code, err)
		})
		out.SkipReason = "在途买单读取失败"
		return 0, out
	}
	for _, pb := range pend {
		code := pureTsCode(pb.Code)
		v := pb.Price * float64(pb.Remain)
		stockVal[code] += v // 集中度口径：T 腿同样占用行业/单票额度，不放行
		if ind := industryOf(code); ind != "" {
			indVal[ind] += v
		}
		if pb.IntradayT {
			// §W-06-R1（owner 2026-10-29 21:53 裁决）：**在途**正 T 买腿不占战略空间。
			// 这里以前写 `tBuyVal += v`，但 stratVal 在这行之前就 continue 了、从没加过这笔，
			// 随后 `curStrat = stratVal − tBuyVal` 等于把它扣了第二次 ⇒ room 偏小（多扣）。
			// 裁决 R1 是"中性"，不是"负贡献"。删掉这行，只留 continue。
			// 已成交的 T 买腿在下面按 book.BuyLegValue 扣一次（那是 R2，别跟着一起删）。
			// English: an in-flight T buy leg was never added to stratVal, so subtracting it here
			// double-counted it; R1 removes the subtraction only.
			continue
		}
	}
	// 已成交的 T 腿从回转账本取：买腿要减、卖腿（欠着买回）要加回，冻结款要留出。
	// §W-06：book 原样交给 fundsTargetCurRoom，不再在这里拆成 tBuyVal/tSellVal 两个局部量。
	book := e.tLiveFor(uid).bookValue(posPrices)
	frozenCash += book.FrozenCash
	// §B0 实盘持仓数上限（owner 2026-10-27 定 6）：只拦**新票**，已持仓票的加仓不受限
	// （否则"持仓满就永不补仓"）。计数口径＝有持仓的代码 ∪ 在途买单的代码——两本账都在上面，
	// 不再新增一次查询；T 腿持有同一代码时也算一个持仓（它确实是仓）。
	// 0=不设限（旧行为），负数同 0。判据只看"这一单会不会新开一只票"。
	if maxPos := ctrl.Config().MaxPositions; maxPos > 0 {
		held := map[string]bool{}
		for code, v := range stockVal {
			if v > 0 {
				held[code] = true
			}
		}
		if code := pureTsCode(sig.Code); !held[code] && len(held) >= maxPos {
			log.Printf("[qmt] %s(%s) §B0 持仓数已达上限 %d（当前 %d 只），不新开仓", sig.Code, sig.Name, maxPos, len(held))
			opslog.DayOnce("maxpos:"+sig.Code, func() {
				opslog.Logf("quant", "§B0 持仓数上限 %s(%s) 上限=%d 当前=%d 总资产=%.0f 策略=%s/%s",
					sig.Code, sig.Name, maxPos, len(held), total, sig.StrategyID, sig.Strategy)
			})
			out.SkipReason = fmt.Sprintf("持仓数已达上限 %d（当前 %d 只）", maxPos, len(held))
			return 0, out
		}
	}
	if curUnknown {
		log.Printf("[qmt] %s §DYN-TARGET 跳过：有持仓无法定价（fail-closed）总资产=%.0f", sig.Code, total)
		opslog.DayOnce("dyntarget-posprice:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-TARGET 持仓缺价跳过 %s 总资产=%.0f", sig.Code, total)
		})
		out.SkipReason = "有持仓无法定价（fail-closed）"
		return 0, out
	}

	targetInd := industryOf(sig.Code)

	// ── §T-COST B3 相关性簇（2026-10-27）──────────────────────────────────────────
	// 单票 35% / 行业 35% 管不住"不同行业、走势却几乎一样"的三四只票（同一轮主题的
	// 龙头/跟风/补涨）。簇帽把"同一注赌注"的合计敞口钉在 ClusterCapPct（默认 40%）。
	// 值口径与上面两道帽**完全同源**（stockVal 已含在途与 T 腿），所以四道帽之间不会
	// 出现"这个算 T 腿、那个不算"的口径分裂。
	// 取小不叠乘：ordbudget 里簇额度与其它三道帽是 min 关系，不是乘积（见那里的注释）。
	// English: §T-COST B3 cluster cap — same value basis as the industry/stock caps, min()'d
	// with them in ordbudget (never multiplied).
	clusterCap := sizingCfg.ClusterCapPctOf()
	clusterRead := clusterGateRead{Reason: "cluster_cap_pct=0（关闭）"}
	if clusterCap > 0 {
		clusterRead = e.clusterGateFor(sig.Code, stockVal, industryOf, clusterCap, sizingCfg.ClusterRhoOf())
	}

	// ── §DYN-SIZE v4：目标仓位层（方案 §1.4）────────────────────────────────────────
	// 把"市场组决定目标总仓位、个股组决定这一笔大小"分开算，是本批的核心修复：
	// 旧模型里 Scale 既当预算倍数又混着个股因子，中性 1.0 时一笔可吃掉半个账户。
	// 逐信号重算 Regime（纯函数 + 3s 缓存读数）：目标只作上限不作下限，读数漂移方向偏保守。
	// 拆分读数由定权层（Decision）带下来，执行层**不重算定权**：
	// 一是保证"目标仓位按什么算"与"这一笔按什么算"是同一份数，二是装配 Regime 会触发行情读数，
	// 每个信号一次等于在下单路径上打外网。ctx 缺省（老调用点/单测）时回落控制器给的 buyScale。
	marketScale, stockScale := ctx.MarketScale, ctx.StockScale
	if marketScale <= 0 {
		marketScale = 1.0
	}
	if stockScale <= 0 {
		stockScale = 1.0
	}
	// 单笔占比（§B0，owner 2026-10-27）：不再是固定 10%，而是按因子在 [lo,hi] 之间线性动。
	// 旧口径 = perTradePct × MS × SS（0.10×0.67≈6.7%），9.5 万账户每笔只有 6~8k，
	// 目标仓位被切成一堆碎单——这正是 owner 报的"仓位管理非常累"。
	// 新口径 eff = lo + (hi−lo)×(MS×SS)（signalctl.PerTradePct 单一实现点 + 硬夹），
	// 且**不再额外乘 MS×SS**（那会二次计权）。
	perTradeLo := sizingCfg.PerTradePositionPct
	if perTradeLo <= 0 || perTradeLo > 1 {
		perTradeLo = 0.10 // 与出厂默认同值；越界（把 10% 写成 10）按默认，不让它放大成单笔满仓
	}
	perTradeHi := sizingCfg.PerTradePositionMaxPct
	if perTradeHi <= 0 {
		perTradeHi = 0.30 // 与出厂默认同值；0/缺失一律按 30% 上限
	}
	// §FLOW-BLEND：后置金额乘子（三项资金流/放量合成，恒定 ±20%）。ctx 未注入（老调用点/单测）
	// 时 blend=1.0，PerTradePctBlend 与原 PerTradePct 逐字一致——零行为变更。
	flowBlend := ctx.FlowBlend
	if flowBlend <= 0 || math.IsNaN(flowBlend) {
		flowBlend = 1.0
	}
	perTradePct := signalctl.PerTradePctBlend(marketScale, stockScale, perTradeLo, perTradeHi, flowBlend)
	ceiling := sizingCfg.MaxTotalPositionPct
	if ceiling <= 0 || ceiling > 1 {
		ceiling = 1.0 // 天花板语义：>1 是配置手滑，钳到 1.0（总资产上限）
	}
	// ── §W-06 算式合一：目标/当前/剩余只走一个出口 ────────────────────────────────
	// 这里以前就地重算目标占比 / curStrat / targetVal / room，与 fundsTargetCurRoom
	// （资金卡那条路径）是同一算式的两份实现 ⇒ 可以各自漂移且没有任何报警。
	// 现在两条路径共用同一个函数，差异只剩**输入**（价格源、缺价策略），而这两项是刻意保留的
	// （执法 fail-closed 不买、卡片必须有读数），见 §W-06「另外两处差异」。
	// 注意：marketScale 未做 min(ceiling) —— 这一步在函数里做（math.Min 只允许一处）。
	out.PendingNote = pendingBuysNote(pend)
	// §HIGH-CHURN-FIX §13.2：龙头 / N 形 / 加仓豁免 ramp 钳制（只抬不压，仍吃总预算）。
	ramp := effectiveRamp(ctx.timeRamp(), ctx.Intent == "add" || isRampExemptSignal(sig))
	targetVal, curStrat, room, _ := fundsTargetCurRoomWithScales(
		total, marketScale, ceiling, ctx.targetMultiplier(), ramp, posByCode, posPrices, pend, book)
	// §PATTERN-TPOOL（2026-12-04，owner「允许形态战法占用 t 仓资金，不要新增仓位逻辑」）：
	// 形态战法可以吃 T 池（= A − max(动态, 战略, 实际战略净额)），**不新增任何仓位公式**。
	// 两个变量刻意分开：patternExempt 只判类目（决定能不能吃池），ramp 豁免还看 intent/持仓。
	// §1.2⑥ 读数：reason 追加 pattern_pool=<本笔加池金额>；开关没开时记 pattern_pool=off。
	// 池的 S 项必须用**账户级分时释放** ctx.timeRamp()（未豁免）：T 腿（intraday_t_live 的
	// SideTimeRamp）与载体（side_time_ramp_raw）都用这一份。传上面已抬成 1.0 的 ramp 会让
	// 同一账户同一时刻算出两个池（熊市卖腿>买腿时差 0.65D），云端与盒子各买各的。
	if patternExempt := isRampExemptSignal(sig); patternExempt {
		if sizingCfg.TPoolIdentityEnabledOf() {
			roomBefore := room
			room += patternPoolRoom(total, marketScale, ctx.targetMultiplier(), ceiling, ctx.timeRamp(), book, curStrat)
			// 安全夹：形态战法可以涨破动态目标，但持仓市值不可能超过总资产。
			// room 的基座是 target=D×ramp、pool 的基座是 A−max(D,S,strat)，两者不同源，
			// 所以 room+pool ≤ A−strat 并不恒成立（ramp=1.15 的牛市经常超出）——这一夹是真闸。
			if cap := total - curStrat; room > cap {
				room = cap
			}
			if room < 0 {
				room = 0
			}
			// 读数取**夹后**的实际增量：夹前差值会把"本该被夹掉的额度"报成已生效，
			// 而现场要看的是"这一笔最终多拿了多少"。
			out.PatternNote = fmt.Sprintf("pattern_pool=%.0f", room-roomBefore)
		} else {
			// 开关关着＝本批功能等于没接（T 腿看不见池的消耗，会双计）。决策快照如实记，
			// 不静默跳过：owner 打开前就能在「今日动态仓位」看到这一笔没有吃到池。
			out.PatternNote = "pattern_pool=off"
		}
	}
	// §P0-5（2026-10-30）：扣掉"已定量、还没落库"的同轮预占。
	// 不加这一句，同一轮的多笔信号会各自按同一份余额定量，合计穿透目标仓位
	// （当天实测：三笔 52,497 对剩余 40,915，最终超目标 11,616）。
	if reserved := e.reservedBuyAmount(uid); reserved > 0 {
		room -= reserved
		if room < 0 {
			room = 0
		}
		log.Printf("[qmt] %s(%s) §P0-5 预算预占 已占=%.0f 剩余=%.0f", sig.Code, sig.Name, reserved, room)
	}
	// 日志用的"目标占比"直接由 target 反推，不再自己写一遍 min(MS, ceiling)——
	// 那正是本批要消灭的第二份实现（门禁 #11 钉住本文件里不许再出现那几个局部量名——
	// 注释里也不能写，否则 grep 锁会被注释命中，看起来像"还在算"）。
	targetPct := 0.0
	if total > 0 {
		targetPct = targetVal / total
	}
	out.MarketScale, out.StockScale = marketScale, stockScale
	out.PerTradePct = perTradePct
	out.Target, out.CurStrat, out.Room = targetVal, curStrat, room
	// 缩放：影子/未开启时中性 1.0；否则用 MarketScale×StockScale（定权未跑时回落控制器给的 buyScale）。
	scale := 1.0
	if sizingCfg.EnabledOn() && !sizingCfg.ShadowOn() {
		if ctx.hasSplit() {
			scale = marketScale * stockScale
		} else if buyScale > 0 {
			scale = buyScale
		}
	}
	// 影子期**只留痕不收紧**：这里算出"会按多少目标执行"并打日志，但不把 TargetRoom 交给预算层。
	// （owner 的 §1.5 是"影子期按 50% 读数"，不是"影子期改变真实下单"；把观察期当执法会误伤回滚路径。）
	targetRoomSet := sizingCfg.EnabledOn() && !sizingCfg.ShadowOn()
	shadowRatio := shadowTargetRatio
	antiCash := cash - frozenCash // 反 T 冻结回购款是专款，战略买入不得动用（§8.3 纪律 3）
	if antiCash < 0 {
		antiCash = 0
	}
	res := ordbudget.Compute(ordbudget.Inputs{
		Base:      total,
		CapEquity: total,
		// §B0：perTradePct 已是"eff"（含 lo/hi 夹取），这里**不许**再乘 MS×SS（二次计权）。
		Scale:             perTradePct,
		Price:             price,
		Cash:              antiCash,
		Lot:               ordbudget.DefaultLot,
		IndustryCapPct:    indCap,
		SingleStockCapPct: stockCap,
		IndustryValue:     indVal[targetInd],
		StockValue:        stockVal[pureTsCode(sig.Code)],
		IndustryKnown:     targetInd != "",
		FeeBufferPct:      0.6,
		TargetRoom:        room,
		TargetRoomSet:     targetRoomSet,
		// §T-COST B3：簇额度（与上面三道帽取小）。ClusterSet 单列是因为"簇值恰为 0"
		// 是有效读数（这簇还没有别的仓位），不能与"未启用"混为一谈。
		ClusterCapPct: clusterCap,
		ClusterValue:  clusterRead.Value,
		ClusterSet:    clusterRead.Applied,
	})
	// §DYN-TARGET 留痕：目标/当前/剩余/拆分缩放一次打全，事后能否解释"为什么只买了这些"全靠这行。
	// 正T买腿/反T卖腿直接取 book 的两个分量（不再有 tBuyVal/tSellVal 两个局部量）。
	log.Printf("[qmt] %s(%s) §DYN-TARGET 总资产=%.0f MS=%.3f SS=%.3f 缩放=%.3f 目标=%.0f(占比%.3f 天花板%.2f) 战略当前=%.0f 正T买腿=%.0f 反T卖腿=%.0f 剩余=%.0f 单笔基准=%.2f 影子目标占比=%.2f 缺失关键输入=%v%s",
		sig.Code, sig.Name, total, marketScale, stockScale, scale, targetVal, targetPct, ceiling,
		curStrat, book.BuyLegValue, book.SellLegValue, room, perTradePct, shadowRatio, ctx.MissingKeyInput,
		// §INDEX-BLIND：缺失时把维度一并打出来（只有 true/false 的那些年，
		// "该去查状态机、情绪还是指数"全靠对时间线，而这行本来就是解释金额用的主留痕）。
		paper.MissingDimsSuffix(ctx.MissingKeyDims))
	// §B0：单笔占比的区间与生效值单独一行（区间写错时这里一眼能看出来）。
	log.Printf("[qmt] %s(%s) §B0 单笔占比 lo=%.3f hi=%.3f eff=%.3f（MS=%.3f SS=%.3f，金额≈%.0f）",
		sig.Code, sig.Name, perTradeLo, perTradeHi, perTradePct, marketScale, stockScale, total*perTradePct)
	if !targetRoomSet && sizingCfg.ShadowOn() {
		log.Printf("[qmt] %s(%s) §DYN-TARGET 影子期读数：目标=%.0f 剩余=%.0f（不收紧，仅留痕）", sig.Code, sig.Name, targetVal, room)
	}
	out.IndustryRoom, out.StockRoom, out.ClusterRoom = res.IndustryRoom, res.StockRoom, res.ClusterRoom
	out.CappedBy, out.SkipReason = res.CappedBy, res.SkipReason
	if res.SkipReason != "" {
		log.Printf("[qmt] %s(%s) §DYN-SIZE-v3 跳过：%s（总资产=%.0f 缩放=%.3f 行业=%q 行业额度=%.0f 单票额度=%.0f 现金=%.0f 簇额度=%.0f 簇已用=%.0f）",
			sig.Code, sig.Name, res.SkipReason, total, scale, targetInd, res.IndustryRoom, res.StockRoom, cash,
			res.ClusterRoom, clusterRead.Value)
		opslog.DayOnce("dynbudget-skip:"+sig.Code, func() {
			opslog.Logf("quant", "§DYN-SIZE-v3 跳过 %s(%s) 原因=%s 总资产=%.0f 缩放=%.3f 行业=%s 行业额度=%.0f 单票额度=%.0f 现金=%.0f 簇额度=%.0f 簇已用=%.0f 策略=%s/%s",
				sig.Code, sig.Name, res.SkipReason, total, scale, targetInd, res.IndustryRoom, res.StockRoom, cash,
				res.ClusterRoom, clusterRead.Value, sig.StrategyID, sig.Strategy)
		})
		out.Qty, out.Notional = 0, 0
		return 0, out
	}
	log.Printf("[qmt] %s(%s) §DYN-SIZE-v3 预算 qty=%d 金额=%.0f（总资产=%.0f 缩放=%.3f 约束=%s 行业=%q 行业额度=%.0f 单票额度=%.0f）",
		sig.Code, sig.Name, res.Qty, res.Notional, total, scale, res.CappedBy, targetInd, res.IndustryRoom, res.StockRoom)
	// §T-COST B3 簇帽留痕：只在"真参与了预算"时打一行，把簇 id / 成员 / 已用值 / 剩余额度一次写全。
	// 事后要回答"这单为什么被拦"必须能只看这一行（簇帽的判据是别的票，不是这只票本身）。
	if clusterRead.Applied {
		log.Printf("[qmt] %s(%s) §T-CLUSTER 簇=%s 成员=%s 簇已用=%.0f 簇额度=%.0f 上限=%.0f%% 缺读数对=%d 约束=%s",
			sig.Code, sig.Name, clusterRead.ClusterID, strings.Join(clusterRead.Members, ","),
			clusterRead.Value, res.ClusterRoom, clusterCap, clusterRead.Unknown, res.CappedBy)
	}
	opslog.DayOnce("dynbudget:"+sig.Code, func() {
		opslog.Logf("quant", "§DYN-SIZE-v3 预算 %s(%s) qty=%d 金额=%.0f 总资产=%.0f 缩放=%.3f 约束=%s 行业=%s 行业额度=%.0f 单票额度=%.0f 策略=%s/%s",
			sig.Code, sig.Name, res.Qty, res.Notional, total, scale, res.CappedBy, targetInd, res.IndustryRoom, res.StockRoom, sig.StrategyID, sig.Strategy)
	})
	out.Qty, out.Notional = res.Qty, res.Notional
	return res.Qty, out
}

// persistDynBuyDecision §DECISION-TODAY（2026-10-28）把一次动态预算计算落成当日快照。
//
// 粒度：同账号、同日、同代码、同战法一天一行（last-write）——用户要回答的是
// "今天这只票按什么算的/为什么没买"，而不是每次扫描的时间序列。
// 落库失败只告警不阻断下单：观测面不能反过来拦资金路径。
// 保留期：启动不清理，日切时按 45 天自然日清一次（30 个交易日量级）。
func (e *Engine) persistDynBuyDecision(sig combat_agent.Signal, d *dynBuyReadout) {
	if d == nil {
		return
	}
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil {
		return
	}
	// §W-03：按**逐成员**落行，不是只写 e.userID 一个。
	// 引擎是按配置指纹在 coreUsers 多账号间共享的（registry.go），只写单值 ⇒
	// 共享引擎下除主账号外所有成员打开「今日动态仓位」恒空，而前端本来就按 user_id 过滤，
	// 多写的行不会串号。空 uid 跳过（旧装配的空账号不落行）。
	uids := e.memberIDs()
	day := data.TradingDayDate(d.At)
	stage := "evaluated"
	if d.Qty <= 0 {
		stage = "skipped"
	}
	reason := d.SkipReason
	if reason == "" && d.CappedBy != "" {
		reason = "受限于 " + d.CappedBy
	}
	// §INDEX-BLIND（2026-11-02）：盲区态下「受限项/原因」必须点名缺的是哪一维。
	// 为什么不加表列：signal_decisions 加列会牵动 schemaVersion（那是 W-05 的领地，
	// store/schema_version_bump_test.go 有 !=2 即 Fatal 的断言锁），而这一列今天已有承载位。
	// 现网教训：11-02 全天 545/859 行都写着同一句"已达动态目标仓位"，
	// 看不出那 84 行其实是"因为看不见大盘而被封顶"——原因与结论混在同一句话里才是可解释的账。
	if d.MissingKeyInput {
		if reason != "" {
			reason += "；"
		}
		reason += paper.BlindReasonMarker + paper.MissingDimsSuffix(d.MissingKeyDims)
	}
	// §P1-1：被目标仓位拦住、或被其它原因跳过时，把在途买单占用一并写进「原因」——
	// 这样信号表的「受限项/原因」不再只有一个 target，而是能点到具体代码与状态。
	if d.PendingNote != "" && (stage == "skipped" || d.CappedBy == "target") {
		if reason != "" {
			reason += "；"
		}
		reason += "在途买单占用：" + d.PendingNote
	}
	// §PATTERN-TPOOL §1.2⑥：形态战法的池读数进同一列（pattern_pool=<金额> / pattern_pool=off）。
	// 与上面两段同一姿势：只增不覆盖，且只在类目命中时出现——非形态信号逐字节不变。
	if d.PatternNote != "" {
		if reason != "" {
			reason += "；"
		}
		reason += d.PatternNote
	}
	// §SECTOR-FACTOR P2：板块因子读数进同一列（observe 期）+ kelly 供相关性分析。
	// 两段都不进 ⇒ P1 字节不变（enabled=false && observe=false 时 SectorState 空、SectorObserve false）。
	// observe 分支**弃权也显式记**（"非弃权率"要靠它数得出来）；real 分支仅在真有 state 时出现。
	// English: append the P2 sector segment; observe always records (even abstention), real only with state.
	if d.SectorObserve {
		seg := "｜板块(观察)=弃权"
		if d.SectorState != "" {
			seg = "｜板块(观察)=" + d.SectorState + "×" + fmt.Sprintf("%.2f", d.SectorFactor)
		}
		reason += seg + "|kelly×" + fmt.Sprintf("%.2f", d.KellyFactor)
	} else if d.SectorState != "" {
		reason += "｜板块=" + d.SectorState + "×" + fmt.Sprintf("%.2f", d.SectorFactor)
	}
	// 落库失败只告警不阻断下单（既有纪律，保留）。逐成员写：每个 uid 一次，
	// 失败只影响那一个账号，不让别人的快照跟着丢。
	for _, uid := range uids {
		if uid == "" {
			continue
		}
		if err := st.UpsertSignalDecision(store.SignalDecision{
			UserID: uid, Day: day, Channel: "live",
			Code: pureTsCode(sig.Code), Strategy: signalctl.StrategyKeyOf(sig),
			At: d.At.Format(time.RFC3339), Stage: stage,
			MarketScale: d.MarketScale, StockScale: d.StockScale, PerTradePct: d.PerTradePct,
			Total: d.Total, Cash: d.Cash, Target: d.Target, CurStrat: d.CurStrat, Room: d.Room,
			IndustryRoom: d.IndustryRoom, StockRoom: d.StockRoom, ClusterRoom: d.ClusterRoom,
			CappedBy: d.CappedBy, Qty: d.Qty, Notional: d.Notional,
			MissingKeyInput: d.MissingKeyInput, CashStale: d.CashStale, Reason: reason,
			PendingNote: d.PendingNote,
		}); err != nil {
			log.Printf("[qmt] %s §DECISION-TODAY 决策快照落库失败（不阻断下单）uid=%s：%v", sig.Code, uid, err)
		}
	}
	// §W-03：清理的 key **保持按天**（不补 uid）。PruneSignalDecisions 是按 cutoff 全局剪的，
	// 逐账号各清一次只是重复劳动；上面改成逐成员写之后，这里若也按 uid 反而会在日志里
	// 造出"清理了 N 次"的假象。写快照逐成员、清理按天，两者的去重粒度本就不同。
	opslog.DayOnce("sd-prune:"+day, func() {
		if cutoff, err := time.Parse("20060102", day); err == nil {
			if _, perr := st.PruneSignalDecisions(cutoff.AddDate(0, 0, -45).Format("20060102")); perr != nil {
				log.Printf("[qmt] §DECISION-TODAY 保留期清理失败（下次日切再试）：%v", perr)
			}
			// §SIGNAL-WATCH（2026-12-16）：活性表同 45 天保留期，挂在同一个日切钩子（不新开定时器）。
			if _, perr := st.PruneSignalLive(cutoff.AddDate(0, 0, -45).Format("20060102")); perr != nil {
				log.Printf("[qmt] §SIGNAL-WATCH 活性表保留期清理失败（下次日切再试）：%v", perr)
			}
		}
	})
}

// executionFlowBlend 只负责标定权重归属：生产定权链已把风格权重合成进 FlowBlend，
// legacy 未注入分支才补乘一次，避免同一笔金额在两层重复计权。
func executionFlowBlend(ctx dynBudgetCtx, styleWeight float64) float64 {
	if ctx.hasSplit() {
		return ctx.FlowBlend
	}
	return signalctl.CombineSideWeight(ctx.FlowBlend, styleWeight)
}

// autoPlaceScaled §DYN-SIZE 执行层入口（带动态仓位缩放）。
//
// buyScale：信号控制器给出的缩放系数（0=未定权，按基准金额；1.0=中性）。
// sizingOn：动态定权总开关是否开启——用于让内联 Yellow 缩放让位（防同一风险双乘）。
// English: §DYN-SIZE execution entry with the controller's buy scale (0 = not sized; 1.0 = neutral)
// and the master switch, so the legacy inline Yellow scaling can yield to it (no double penalty).
func (e *Engine) autoPlaceScaled(sig combat_agent.Signal, live map[string]*data.StockInfo, buyScale float64, sizingOn bool, ctx dynBudgetCtx, budgetCfg ...config.SizingConfig) {
	e.mu.RLock()
	ctrl := e.qmtCtrl
	e.mu.RUnlock()
	if ctrl == nil || !ctrl.Enabled() || ctrl.Mode() != "auto" {
		// §DIAG-0921 静默门插桩（2026-09-01 实录：fac_1 buy 信号进主循环却全程零下单/零日志，
		// 无法定位是哪个静默门吞掉的）：每个静默跳过点打一条 DayOnce 节流日志（每码每天一次），
		// 不刷屏但让"信号为何没下单"一眼可见。
		reason := "ctrl-nil"
		if ctrl != nil {
			if !ctrl.Enabled() {
				reason = "qmt-disabled"
			} else if ctrl.Mode() != "auto" {
				reason = "mode-" + ctrl.Mode()
			}
		}
		log.Printf("[qmt-gate] %s(%s) %s/%s 自动下单跳过: %s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, reason)
		opslog.DayOnce("auto-gate:"+reason+":"+sig.Code, func() {
			opslog.Logf("quant", "auto下单跳过 %s(%s) 策略=%s/%s 原因=%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, reason)
		})
		return
	}
	// §SIDE-POLICY：资金发送前的最后一道买入准入。持仓只认本票 Qty>0，在途买单不算 held；
	// 硬闸证据不可得时明确拒绝，不用虚假的“当日无止盈”兜底放行。
	uid := e.budgetUID()
	// §HIGH-CHURN-FIX §13.2：intent 提升到 sidePolicy 块之外——ramp 豁免（dynamicBuyQty /
	// sendRoomGuard）也要用它，且 sidePolicy 关闭时加仓同样应豁免 ramp。
	heldQty, heldKnown := e.liveSideHeldQty(uid, sig.Code)
	intent := "new"
	if heldQty > 0 {
		intent = "add"
	}
	// ctx 是值参数：这里赋值只影响本函数（dispatch_live.go 的构造点不用改）。
	ctx.Intent = intent
	if e.sidePolicyEnabled() {
		if ok, reason := e.admitSideBuy(uid, sig, intent, heldQty, heldKnown, sideAdmissionClock(), "live", false); !ok {
			log.Printf("[qmt-gate] %s(%s) 自动买入跳过: %s", sig.Code, sig.Name, reason)
			opslog.DayOnce("side-policy:"+reason+":"+sig.Code, func() {
				opslog.Logf("quant", "侧策略自动买入跳过 %s(%s) 原因=%s", sig.Code, sig.Name, reason)
			})
			return
		}
		sig.SideWeight = e.sideStyleWeight(sig, sideAdmissionClock())
	} else {
		sig.SideWeight = 0 // disabled 不允许外部瞬态旧值继续影响金额
	}
	// 定权分支的 Decision.FlowBlend 已含风格权重，执行层不得再乘一次；
	// 只有未注入拆分读数的 legacy 分支才在这里补齐一次合成。
	ctx.FlowBlend = executionFlowBlend(ctx, sig.SideWeight)
	// §EXT-BRAIN-1104 外脑模式买入闸（11-05 券商断 QMT 内置策略的文件/网络之后的安全垫）。
	// 口径：档 2（读不到柜台）/档 3（通道断）/档 4（显式影子态）时**只停开新仓**，
	// 卖出腿（止损/止盈/清仓）原样走既有熔断链——再叠一层只会挡住本来该出的货。
	// 为什么放在这里而不是 dispatchLive：autoPlaceScaled 是实盘买入的唯一执行入口
	// （主循环/5s 轮/测试都从这里走），判据单点；散在两处就会两套账。
	// English: external-brain gate — tiers 2/3/4 stop new live buys only; exits keep their path.
	// §TRADE-LIST-20261112（owner：交易信号 tab 应取「持仓余额 + 量化计算结果」给推荐）：
	// 拦截点由「算预算之前」下移到「动态预算算完 + 决策快照落库之后」。原实现在这里直接
	// return，通道一断就既不跑 dynamicBuyQty、也不写 signal_decisions，于是
	// /api/signals/trades 整天恒空（11-12 现网日志刷满 external-brain-3）。
	// 现在：预算照算、live 决策行照落（stage=evaluated、qty>0、reason 点名未发单），
	// 但**绝不发单**——档 2/3/4 停开新仓的安全语义一字未改。
	var ebBlocked bool
	var ebCode int64
	var ebReason string
	if blocked, code, reason := ctrl.ExternalBrainBlocksAutoBuy(); blocked {
		ebBlocked, ebCode, ebReason = true, code, reason
	}
	cfg := ctrl.Config()
	// §DYN-SIZE-v3：动态预算模式——动态仓位是唯一预算决策者，旧的固定金额/战法金额/每日闸/
	// ATR 风险预算/最低成交额闸全部让位。无配置入参（旧测试/autoPlace）保持 legacy 路径。
	// English: v3 dynamic budget mode makes dynamic sizing the sole authority; the legacy amount,
	// strategy allocation, daily, ATR and min-notional gates all yield. Calls without the config
	// (old tests / autoPlace) stay on the legacy path.
	var sizingCfg config.SizingConfig
	dynamicBudget := false
	if len(budgetCfg) > 0 {
		sizingCfg = budgetCfg[0]
		dynamicBudget = sizingCfg.DynamicBudgetOn()
	}
	// §SIGNAL_CONTROLLER 20260917：此处原内联白名单（含 §20260917 热修键统一）已删除——
	// 战法准入统一由信号控制器 live 通道裁定（dispatchLive 唯一喂入），执行层不再比对名单，
	// 双写漂移（autoPlace 一份、risk.Gate 一份）就此终结。
	price := sig.Price
	var si *data.StockInfo
	if q := live[sig.Code]; q != nil && q.Price > 0 {
		si = q
		price = q.Price
	}
	if price <= 0 {
		// §DIAG-0921 价格无效静默跳过节流日志（触发价缺失且无实时行情时的无声丢弃点）
		log.Printf("[qmt-gate] %s(%s) %s/%s 价格无效跳过: price=%.2f", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, price)
		opslog.DayOnce("auto-price:"+sig.Code, func() {
			opslog.Logf("quant", "auto价格无效跳过 %s(%s) 策略=%s/%s price=%.2f", sig.Code, sig.Name, sig.StrategyID, sig.Strategy, price)
		})
		return
	}
	// §C2 VWAP：下单时点市场 VWAP 只从快照 Amount/Volume 采集；缺失保持 0（不伪造）。
	// 硬过滤与软回踩默认关，配置后才改变报价。
	vwap, vwapOK := data.VWAPOf(si)
	// §C2-VWAP-FAILCLOSED（2026-10-26）：快照缺 VWAP 输入（Amount/Volume）时，旧实现直接跳过
	// 硬过滤与软回踩，仍按现价/信号价下单——风险闸静默变 no-op。现在先补一次全量报价；
	// 仍拿不到且硬过滤已开（阈值>0 且非影子）就跳过本次买入并留痕；影子/仅软回踩时明确记
	// vwap_missing 后按原行为继续（不伪造 VWAP）。
	needVWAP := cfg.MaxSignalVWAPPremiumPct > 0 || cfg.EntryPullbackPct > 0
	if !vwapOK && needVWAP {
		if q := e.vwapQuoteFor(sig.Code); q != nil {
			if v, ok := data.VWAPOf(q); ok {
				vwap, vwapOK = v, true
				if si == nil {
					si = q // 供下方 CurrentPrice/PrevClose 使用
				}
			}
		}
	}
	if !vwapOK {
		hardOn := cfg.MaxSignalVWAPPremiumPct > 0 && !cfg.VWAPPremiumShadowOn()
		if hardOn {
			log.Printf("[qmt] %s(%s) §C2 VWAP 缺失（Amount/Volume 不可得），硬过滤 %.2f%% 已开 → 跳过本次买入",
				sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct)
			opslog.DayOnce("vwap-missing:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP缺失跳过 %s(%s) 阈值=%.2f%% shadow=false 策略=%s/%s（不按无 VWAP 的价格下单）",
					sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if needVWAP {
			opslog.DayOnce("vwap-missing-shadow:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP缺失（影子/软回踩腿） %s(%s) 阈值=%.2f%% shadow=%v 策略=%s/%s：本轮不做 VWAP 过滤/回踩",
					sig.Code, sig.Name, cfg.MaxSignalVWAPPremiumPct, cfg.VWAPPremiumShadowOn(), sig.StrategyID, sig.Strategy)
			})
		}
	}
	vwapSource, vwapAsOf := "", ""
	priceType := cfg.PriceType
	signalPrice := sig.Price
	if signalPrice <= 0 {
		signalPrice = price
	}
	premium := 0.0
	if vwapOK {
		vwapSource = "quote"
		vwapAsOf = time.Now().Format(time.RFC3339)
		// 信号价口径的溢价**只作留痕**（落库列 signal_vwap_premium_pct 的既有语义）；
		// 执法判定已下移到下面那段"委托价口径"，否则会出现"信号价合规、挂单价却高出 8%"的空闸。
		premium = (signalPrice - vwap) / vwap * 100
	}
	// ── §C2-VWAP-PRICE（2026-10-26 方案 C，owner 报的实盘第二条 bug）──────────────────
	// 事故形态：旧软回踩把委托价锚在 `VWAP×(1−entry_pullback_pct%)`，与现价的距离＝回踩幅度＋
	// 当前溢价（生产参数下最大约 8%），且硬闸用**信号价**判定，拦不住"已经涨上去了还挂回踩"——
	// 14:06–14:10 那一排「已撤」就是这么来的：单子根本不可能成交。
	// 当时的处置是把回踩整段关掉、委托价＝现价 + 1 个最小变动价位（0.01 元，保成交优先）。
	// ⚠️ 现状（2026-12-15 复核）：回踩已在下面 §B6 v2 里**重新启用**，但补齐了当时缺的三道护栏
	// （让价上限 `entry_pullback_max_gap_pct` / `data.IsContinuousTrade` 时段门 / 超时撤单），
	// 即"将来若要恢复回踩"的前提已满足。所以这里那句"`entry_pullback_pct` 保留解析但不影响报价"**已过时**，
	// 只是 `orderPrice` 的**基准值**（现价+1tick，同时充当回踩价的天花板）仍由本段算。
	// 排查"挂太低价"时看 §B6 块，不要照本段的旧结论去关开关。
	// A 股最小变动价位统一按 0.01 元；ETF/REITs 是 0.001，本系统自动买入只做个股，
	// 这里刻意不做分品种 tick 表：多一张表就多一处会写错的地方，而写错的后果是**报价低于现价**。
	const minTick = 0.01
	orderPrice := math.Round((price+minTick)*100) / 100
	if orderPrice <= 0 {
		orderPrice = price
	}
	// ── §B6 VWAP 软回踩 v2（owner 2026-10-27：默认 1%、直接生效、超时 120s）──────────────
	// 定价：target = VWAP×(1−p)；floor = 现价×(1−max_gap)；委托价 = max(target, floor)，
	// 再被"现价+1tick"封顶——回踩只往下让，绝不为成交往上追。
	// 三道护栏缺一不可（缺哪一条都会退回 2026-10-26 的形态：14:06–14:10 整批「已撤」）：
	//   ① 让价上限：VWAP 可能离现价很远，没有上限的委托价永远不可能成交；
	//   ② 时段门：只在连续竞价挂回踩，集合竞价一律现价+1tick（9:15–9:25 挂错价是那次事故的另一半）；
	//   ③ 超时撤单：到点未成交就撤，同日同票同战法不重挂（靠既有 buy 幂等键，无需新状态）。
	pullbackOn := false
	pbTarget, pbFloor := 0.0, 0.0
	if pct := cfg.EntryPullbackPct; pct > 0 && vwapOK && isContinuousTrade(time.Now()) {
		pbTarget = vwap * (1 - pct/100)
		if gap := cfg.EffectiveEntryPullbackMaxGapPct(); gap > 0 {
			pbFloor = price * (1 - gap/100)
		}
		want := pbTarget
		if pbFloor > want {
			want = pbFloor
		}
		want = math.Round(want*100) / 100
		if want > 0 && want < orderPrice {
			orderPrice = want
			pullbackOn = true
		}
	}
	entryTimeout := 0
	if pullbackOn {
		entryTimeout = cfg.EffectiveEntryTimeoutSec()
		log.Printf("[qmt] %s(%s) §B6 软回踩 目标=%.2f（VWAP %.3f×(1−%.2f%%)） 让价下限=%.2f（现价 %.2f） 委托=%.2f 超时=%ds",
			sig.Code, sig.Name, pbTarget, vwap, cfg.EntryPullbackPct, pbFloor, price, orderPrice, entryTimeout)
		opslog.DayOnce("pullback:"+sig.Code, func() {
			opslog.Logf("quant", "§B6 软回踩 %s(%s) 目标=%.2f 下限=%.2f 委托=%.2f 现价=%.2f VWAP=%.3f pct=%.2f timeout=%ds 策略=%s/%s",
				sig.Code, sig.Name, pbTarget, pbFloor, orderPrice, price, vwap, cfg.EntryPullbackPct, entryTimeout, sig.StrategyID, sig.Strategy)
		})
	}
	// 板价钳制（owner 2026-12-01）：在 §C2 偏离判定之前先把委托价钳进当日涨跌停
	// 区间，保证日志、§C2 与真实下单看到同一把尺；板价拿不到时按 fail-closed 跳过。
	if ctrl != nil && priceType == "limit" && orderPrice > 0 {
		clampReq := trading.OrderRequest{Code: withSuffix(sig.Code), Name: sig.Name,
			PriceType: priceType, Price: orderPrice}
		if si != nil {
			clampReq.CurrentPrice = si.Price
			clampReq.PrevClose = si.PrevClose
			if clampReq.PrevClose <= 0 {
				clampReq.PrevClose = si.Close
			}
		}
		adj, note, ok := ctrl.ClampToLimitPrice(&clampReq)
		if !ok {
			opslog.DayOnce("limit-price:"+sig.Code, func() {
				opslog.Logf("quant", "板价不可得拒买 %s(%s) 委托=%.2f 策略=%s/%s",
					sig.Code, sig.Name, orderPrice, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if note != "" {
			log.Printf("[qmt] %s(%s) 板价钳制 %s", sig.Code, sig.Name, note)
			opslog.DayOnce("limit-clamp:"+sig.Code, func() {
				opslog.Logf("quant", "板价钳制 %s(%s) %s 委托=%.2f 策略=%s/%s",
					sig.Code, sig.Name, note, adj, sig.StrategyID, sig.Strategy)
			})
			orderPrice = adj
		}
	}
	if vwapOK {
		// 硬闸判定价：委托价（不是信号价、不是现价）——"我实际挂出去多少钱"才是会被成交的价格。
		orderPremium := (orderPrice - vwap) / vwap * 100
		if cfg.MaxSignalVWAPPremiumPct > 0 && orderPremium > cfg.MaxSignalVWAPPremiumPct {
			shadow := cfg.VWAPPremiumShadowOn()
			log.Printf("[qmt] %s(%s) §C2 委托价高于VWAP %.2f%% > 阈值 %.2f%%（现价=%.2f 委托=%.2f VWAP=%.3f）shadow=%v → 不追高跳过",
				sig.Code, sig.Name, orderPremium, cfg.MaxSignalVWAPPremiumPct, price, orderPrice, vwap, shadow)
			opslog.DayOnce("vwap-orderpremium:"+sig.Code, func() {
				opslog.Logf("quant", "§C2 VWAP硬闸(委托价口径) %s(%s) 现价=%.2f 委托=%.2f VWAP=%.3f 偏离=%.2f%% 阈值=%.2f%% shadow=%v 策略=%s/%s",
					sig.Code, sig.Name, price, orderPrice, vwap, orderPremium, cfg.MaxSignalVWAPPremiumPct, shadow, sig.StrategyID, sig.Strategy)
			})
			if !shadow {
				return
			}
		}
	}
	// ⚠ 只把**委托价**换成现价+1tick，`price` 保持"本轮估值现价"：
	// 股数折算、最低成交额闸、现金降档、预算留痕全都按现价口径（与模拟盘/回测同尺），
	// 若顺手把 price 一起改掉，一笔 1 万元的预算会被 10.01 元反算成 900 股（少买一整手）。
	entryPrice := orderPrice
	priceType = "limit"
	// §GAP1.5 涨停封板拒买（与模拟盘 paper.LimitUpPct 同款分板块守卫）：
	// 封板股买单现实中几乎无法排队成交，auto 模式直接报单只会买在炸板瞬间或制造虚假成交。
	// English: §GAP1.5 sealed-board buy guard (same board-aware rule as the paper book) — a buy order
	// against a sealed limit-up board is practically unfillable; skip instead of firing at the blast.
	if si := live[sig.Code]; si != nil {
		// §DRAGON-UPSTOP-FIX：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%），按真实板宽判封板；
		// 仅板宽异常（lp<=0）时防御性拒买跳过，不得用 0 比涨幅。
		lp := paper.LimitUpPct(sig.Code, sig.Name)
		if lp <= 0 {
			log.Printf("[qmt] %s(%s) 板宽参数异常拒买跳过", sig.Code, sig.Name)
			opslog.DayOnce("limitup:"+sig.Code, func() {
				opslog.Logf("quant", "板宽不可得拒买 %s(%s) 策略=%s/%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy)
			})
			return
		}
		if si.ChangePct >= lp {
			log.Printf("[qmt] %s(%s) 涨停封板 %.1f%%≥%.1f%% 拒买跳过", sig.Code, sig.Name,
				si.ChangePct, lp)
			// §DAILY_OPSLOG 按天/按股去重（同一封板股每 5s 循环都会触达，全记会刷屏）
			opslog.DayOnce("limitup:"+sig.Code, func() {
				opslog.Logf("quant", "涨停封板拒买 %s(%s) 涨幅=%.1f%% 策略=%s/%s", sig.Code, sig.Name, si.ChangePct, sig.StrategyID, sig.Strategy)
			})
			return
		}
	}
	// 最低买入价闸（owner 2026-10-12 裁决）：现价低于阈值的"杂毛股"不做自动买入。
	// 阈值出厂默认 5 元（EffectiveMinBuyPrice 内 0 兜默认、负数=显式关闭，存量账号快照缺键
	// 时反序列化得 0——若当"未配置"旁路，发版即静默放行全部低价股）。配置热生效同 fixed_amount
	// （syncAccountConfig 每轮 QueueConfigUpdate，5s 内生效）。
	// English: minimum buy price floor (owner ruling 2026-10-12) — skip auto-buys below the
	// threshold (factory default 5; zero falls back to the default inside EffectiveMinBuyPrice,
	// negative disables). Hot-effective like fixed_amount via the per-cycle config sync.
	if minP := cfg.EffectiveMinBuyPrice(); minP > 0 && price < minP {
		log.Printf("[qmt] %s(%s) 现价 %.2f 低于最低买入价 %.2f 元，拒买跳过", sig.Code, sig.Name, price, minP)
		opslog.DayOnce("minprice:"+sig.Code, func() {
			opslog.Logf("quant", "低价拒买 %s(%s) 现价=%.2f 最低买入价=%.2f 策略=%s/%s", sig.Code, sig.Name, price, minP, sig.StrategyID, sig.Strategy)
		})
		return
	}
	amount := 0.0
	if !dynamicBudget {
		amount = cfg.FixedAmount
		// §QUANT-TAB 每战法仓位大小：该战法配置了正数金额则覆盖全局 fixed_amount（量化交易页可配）。
		// §UAT-FIX 2026-08-31：面板按战法 ID（fac_1…）配置金额，同键优先，回退显示名，再回退全局。
		if v := cfg.StrategyAmounts[sig.StrategyID]; v > 0 {
			amount = v
		} else if v := cfg.StrategyAmounts[sig.Strategy]; v > 0 {
			amount = v
		}
		if amount <= 0 {
			amount = 10000
		}
		// §DYN-SIZE 动态仓位缩放（BuyScale）：金额 = 基准 × 缩放（个股信号 × 宏观事件 × 大盘情绪 ×
		// 节假日 × 个股波动率 的合成结果，已在信号控制器内算好）。缩后仍走下方整手/现金降档。
		// English: §DYN-SIZE — the amount is the base scaled by the synthesized BuyScale; the lot/cash
		// degradation below still applies afterwards.
		if buyScale > 0 && buyScale != 1.0 {
			orig := amount
			amount = amount * buyScale
			log.Printf("[qmt] %s(%s) §DYN-SIZE 动态缩放 %.0f→%.0f（系数%.3f）", sig.Code, sig.Name, orig, amount, buyScale)
			opslog.DayOnce("dynsize:"+sig.Code, func() {
				opslog.Logf("quant", "§DYN-SIZE 动态缩放 %s(%s) 预算=%.0f→%.0f 系数=%.3f 策略=%s/%s",
					sig.Code, sig.Name, orig, amount, buyScale, sig.StrategyID, sig.Strategy)
			})
		}
		// legacy 金额路径同样消费账户级 FlowBlend；逐票 StyleWeight 已在入口合成进 ctx。
		if blend := ctx.FlowBlend; blend > 0 && !math.IsNaN(blend) && blend != 1.0 {
			orig := amount
			amount *= blend
			log.Printf("[qmt] %s(%s) §FLOW-BLEND legacy 金额 %.0f→%.0f（系数%.3f）", sig.Code, sig.Name, orig, amount, blend)
		}
	}
	// §MARKET_RISK_GATE P4 auto-buy 谨慎层（默认关闭，裁决④）：真金白银下单层的第二道风险闸——
	// Red 当日拒开新仓（DayOnce+opslog 留痕）；Yellow 按仓位档缩放买入金额（优先状态机 MaxPosPct，回退
	// YellowPosScale；缩后仍走下方整手/现金降档）。与信号侧 P3 降级独立叠加。
	// §DYN-SIZE 互斥纪律：动态定权开启时，风险档已作为权重因子进入 BuyScale（Yellow→0.60、Red→硬拦），
	// 此处**不得**再缩一次——同一风险双乘属方案 §5 明令禁止的"双重惩罚"。故 Yellow 内联缩放仅在
	// sizingOn=false 时生效（Red 拒开保留为无害的第二道保险：sizing 开启时 Red 已被硬拦在上游）。
	// English: the P4 auto-buy caution layer (default off, ruling ④). §DYN-SIZE mutual exclusion: with
	// dynamic sizing on, the risk tier is already a weight factor inside BuyScale, so the inline Yellow
	// scaling must yield (double-multiplying one risk is forbidden); the Red rejection stays as a
	// harmless second guard because sizing already hard-blocks Red upstream.
	if cfg.AutoCautionOn() {
		e.mu.RLock()
		tier, maxPos := e.lastRiskTier, e.lastMaxPosPct
		e.mu.RUnlock()
		switch tier {
		case combat_agent.RiskTierRed:
			log.Printf("[qmt] %s(%s) 风险档Red 拒开新仓（auto 谨慎层）", sig.Code, sig.Name)
			opslog.DayOnce("auto-risk-red:"+sig.Code, func() {
				opslog.Logf("quant", "风险档Red拒开新仓 %s(%s) 策略=%s/%s", sig.Code, sig.Name, sig.StrategyID, sig.Strategy)
			})
			return
		case combat_agent.RiskTierYellow:
			if sizingOn || dynamicBudget {
				break // §DYN-SIZE：风险档已进 BuyScale/动态预算，不再二次缩放
			}
			scale := cfg.YellowScale()
			if maxPos > 0 && maxPos < scale {
				scale = maxPos // 状态机给出更严的仓位档时以其为准
			}
			if scale > 0 && scale < 1 {
				orig := amount
				amount = amount * scale
				log.Printf("[qmt] %s(%s) 风险档Yellow 降额买入 %.0f→%.0f（系数%.2f）", sig.Code, sig.Name, orig, amount, scale)
				opslog.Logf("quant", "风险档Yellow降额 %s 预算=%.0f→%.0f 系数=%.2f 策略=%s/%s", sig.Code, orig, amount, scale, sig.StrategyID, sig.Strategy)
			}
		}
	}
	qty := 0
	var dec *dynBuyReadout
	if dynamicBudget {
		qty, dec = e.dynamicBuyQty(sig, price, buyScale, sizingCfg, ctrl, ctx)
	} else {
		qty = int(amount/price/100) * 100
	}
	// §CANCEL-STATE（2026-10-28）禁挂单窗口闸：集合竞价/尾盘窗口内交易所不接受新委托。
	// 放在"算完之后、下单之前"而不是函数最前面，是为了保留完整读数（MS/目标/剩余/受限于）——
	// 用户要回答的是"这只票按什么算的、为什么今天没买"，窗口原因必须和计算过程一起出现，
	// 而不是只留一句"没下单"。决策快照 qty 归零 + 原因写明窗口 ⇒ §DECISION-TODAY 显示 stage=skipped。
	// English: refuse new orders inside the session windows, but keep the full sizing readout
	// so the decision snapshot explains *why* nothing was placed.
	if blocked, label := ctrl.NewOrderBlockedByWindow(e.nowTime()); blocked {
		if dec != nil {
			dec.Qty = 0
			dec.Notional = 0
			dec.SkipReason = "禁挂时段（" + label + "）：本系统不在该窗口挂新单，本轮未下单"
		}
		e.persistDynBuyDecision(sig, dec)
		log.Printf("[qmt] %s(%s) §CANCEL-STATE 禁挂窗口(%s)生效：本轮不下单（读数已落决策快照）", sig.Code, sig.Name, label)
		opslog.DayOnce("auto-window:"+label+":"+sig.Code, func() {
			opslog.Logf("quant", "自动下单跳过 %s(%s) 原因=禁挂时段(%s)", sig.Code, sig.Name, label)
		})
		return
	}
	// §DECISION-TODAY：无论放行还是被拦都落一行快照（"没买"也必须有解释）。
	// §TRADE-LIST-20261112：外脑闸（档 2/3/4）在这里才真正拦截——预算读数已按
	// 持仓余额 + 动态仓位算出并落库（交易信号 tab 因此不再恒空），但绝不发单。
	if ebBlocked {
		if dec != nil {
			note := fmt.Sprintf("外脑档%d（%s）：仅出建议、未发单", ebCode, ebReason)
			if strings.TrimSpace(dec.SkipReason) != "" {
				dec.SkipReason += "；" + note
			} else {
				dec.SkipReason = note
			}
		}
		e.persistDynBuyDecision(sig, dec)
		ebTag := fmt.Sprintf("external-brain-%d", ebCode)
		log.Printf("[qmt-gate] %s(%s) %s/%s 自动下单跳过: %s（%s）；预算建议已落决策快照",
			sig.Code, sig.Name, sig.StrategyID, sig.Strategy, ebTag, ebReason)
		opslog.DayOnce("auto-gate:"+ebTag+":"+sig.Code, func() {
			opslog.Logf("quant", "auto下单跳过 %s(%s) 策略=%s/%s 原因=%s 外脑模式=%s（预算建议已落库）",
				sig.Code, sig.Name, sig.StrategyID, sig.Strategy, ebReason, ebTag)
		})
		return
	}
	// §FACAI-BOX-SIGNALS（2026-12-18）：盒内策略自闭环（烘焙时代唯一交易腿）时，
	// 云端只落建议决策行、不往已退役的队列发幽灵单。
	if ctrl.StrategySelfLoop() {
		if dec != nil {
			note := "盒内自闭环（QMT 内置策略执行）：云端仅出建议、不发单"
			if strings.TrimSpace(dec.SkipReason) != "" {
				dec.SkipReason += "；" + note
			} else {
				dec.SkipReason = note
			}
		}
		e.persistDynBuyDecision(sig, dec)
		log.Printf("[qmt-gate] %s(%s) 盒内自闭环：仅落决策建议、不发单", sig.Code, sig.Name)
		return
	}
	e.persistDynBuyDecision(sig, dec)
	if dynamicBudget && qty <= 0 {
		// 具体原因在 dynamicBuyQty 内已按 DayOnce 留痕；这里只结束本单。
		return
	}
	// §C3 ATR 风险预算：用“账户权益 × 单笔风险% / (ATR×止损倍数)”倒推股数，与金额股数取 min。
	// 影子期只记录原本会缩到多少；正式期才真正收紧。缺 ATR/权益时整条弃权。
	// English: §C3 ATR risk budget — qty = equity×risk%/(ATR×stopMult), min()'d with the amount qty.
	// Shadow logs the would-be shrink; enforcement only when shadow=false; missing inputs abstain.
	// §DYN-SIZE-v3：dynamic 模式下 ATR 风险预算退场，不再二次缩股。
	if !dynamicBudget && qty > 0 && cfg.RiskGate.RiskPerTradePct > 0 {
		if qRisk, equity, ok := e.atrRiskBudgetQty(sig, price, cfg.RiskGate.RiskPerTradePct); ok && qRisk < qty {
			shadow := cfg.RiskGate.RiskBudgetShadowOn()
			log.Printf("[qmt] %s(%s) §C3 ATR风险预算 金额股数=%d 风险股数=%d equity=%.0f ATR=%.3f shadow=%v",
				sig.Code, sig.Name, qty, qRisk, equity, sig.ATR, shadow)
			opslog.DayOnce("riskbudget:"+sig.Code, func() {
				opslog.Logf("quant", "§C3 ATR风险预算 %s(%s) 金额股数=%d 风险股数=%d equity=%.0f ATR=%.3f shadow=%v 策略=%s/%s",
					sig.Code, sig.Name, qty, qRisk, equity, sig.ATR, shadow, sig.StrategyID, sig.Strategy)
			})
			if !shadow {
				qty = qRisk
			}
		}
	}
	// §R0.7 修复：高价股不足一手时不再强凑 1 手（旧逻辑 qty=100 导致订单金额超预算数倍）
	if qty <= 0 {
		// §DYN-SIZE-v3：预算可能被动态缩放与 35% 额度同时压缩，文案不再只指向现金。
		log.Printf("[qmt] %s 预算不足以买入一手（现价 %.2f，一手需 %.0f 元，预算 %.0f 元），跳过下单",
			sig.Code, price, price*100, amount)
		opslog.DayOnce("one-lot:"+sig.Code, func() {
			opslog.Logf("quant", "预算不足一手跳过（整手/额度不足） %s 现价=%.2f 一手=%.0f 预算=%.0f 策略=%s/%s",
				sig.Code, price, price*100, amount, sig.StrategyID, sig.Strategy)
		})
		return
	}
	// §UAT-CASH 2026-08-31 → §M12-A 2026-09-22（owner 裁决 A：三态 fail-close）：
	// fixed_amount 是预算上限而非死数——最近上报的可用资金（网关每分钟对账）不足以按预算整手
	// 买入时，降到现金可负担的最大整手数；连一手都买不起才放弃。三态化改的是「口径不可得」的
	// 处置：未接账本/查询失败/回报超 30 分钟时**不自动买**（手动通道不受影响，前端按
	// /api/qmt/state 的 cash_stale 显示降级横幅）。旧两态口径把「真 0」与「不可得」混写成同一个 0：
	// 不可得→调用方视为不设限=毫无资金约束地放行，真 0→cash>0 不成立同样跳过门控——H-4 事故
	// （账本冻结在碎钱 0.03 把当日买入全拦 / 若冻结值是 0 则完全放行）证明两头都是事故。
	// 如今新鲜真 0 与真资金不足走同一个「买不起一手」拒单出口，不再被当成"不设限"。
	// English: §M12-A — three-state cash basis, fail-CLOSED: unknown/stale basis (fresh=false) skips
	// auto-buy entirely (manual path unaffected); a fresh true 0 now falls into the same
	// "cannot afford one lot" rejection as real insufficient cash instead of silently bypassing the cap.
	cash, cashFresh := ctrl.AvailableCash()
	if !cashFresh {
		log.Printf("[qmt] %s 资金口径不可得（§M12-A 自动买入 fail-close），本轮跳过", sig.Code)
		opslog.DayOnce("cashstale:auto-buy", func() {
			opslog.Logf("quant", "资金口径不可得，自动买入 fail-close 暂停（对账回报超30分钟未更新或账本未接入），最近原始值=%.0f；资金数据回鲜后自动恢复", cash)
		})
		return
	}
	{
		// 预留 0.6% 佣金/过户费余量，避免贴着可用资金下单被柜台以"资金不足"废单
		affordable := int(cash*0.994/price/100) * 100
		if affordable < qty {
			if affordable <= 0 {
				log.Printf("[qmt] %s 可用资金 %.0f 不足以买一手(现价 %.2f)，跳过下单", sig.Code, cash, price)
				opslog.DayOnce("nocash:"+sig.Code, func() {
					opslog.Logf("quant", "资金不足跳过 %s 现价=%.2f 可用=%.0f 策略=%s/%s", sig.Code, price, cash, sig.StrategyID, sig.Strategy)
				})
				return
			}
			log.Printf("[qmt] %s 可用资金 %.0f 不足按预算 %d 股买入，自动降档为 %d 股(约 %.0f 元)",
				sig.Code, cash, qty, affordable, float64(affordable)*price)
			opslog.Logf("quant", "资金降档 %s 预算=%d股→%d股 可用=%.0f 现价=%.2f", sig.Code, qty, affordable, cash, price)
			qty = affordable
		}
	}
	// 单笔买入最低成交额闸（owner 2026-10-12 裁决）：成交额=股价×**最终**买入股数，
	// 低于阈值（出厂默认 5000 元）的单子不做自动买入——典型形态=预算/资金降档后的
	// 1 手 2 手碎单（2026-10-12 实盘：50+ 信号 09:54 瞬间打满日预算，后续信号降档成
	// 100~200 股的几块钱碎单堆仓）。判据必须在现金降档**之后**：降档前的名义金额没有
	// 代表性，真正报给柜台的就是降档后的这一单。0 兜默认、负数=显式关闭（同低价闸口径）。
	// English: per-order minimum notional floor (owner ruling 2026-10-12) — notional = price ×
	// FINAL lot count, checked AFTER the cash downgrade (the degraded lot is what actually hits
	// the counter), before order assembly. Factory default 5000; zero falls back to the default,
	// negative disables.
	// §B0（owner 2026-10-27）：dynamic 模式下本闸**恢复生效**。旧实现用 `!dynamicBudget` 把这里
	// 整段跳过，注释理由是「1 手碎单由 35% 额度与现金决定」——但额度帽只封上限、管不住下限，
	// 结果 5k~10k 的单全部放行。加仓同样受本闸约束（owner：闸不豁免加仓，小额一律由 T 腿承担）。
	if minAmt := cfg.EffectiveMinOrderAmount(); minAmt > 0 && float64(qty)*price < minAmt {
		log.Printf("[qmt] %s(%s) 单笔成交额 %.0f 元（%d股×%.2f）低于最低成交额 %.0f 元，拒买跳过（dynamic=%v）",
			sig.Code, sig.Name, float64(qty)*price, qty, price, minAmt, dynamicBudget)
		opslog.DayOnce("minamount:"+sig.Code, func() {
			opslog.Logf("quant", "碎单拒买 %s(%s) 成交额=%.0f（%d股×%.2f）最低成交额=%.0f 策略=%s/%s",
				sig.Code, sig.Name, float64(qty)*price, qty, price, minAmt, sig.StrategyID, sig.Strategy)
		})
		return
	}
	// §HIGH-CHURN-FIX §13.3（owner 2026-12-03）：建仓不低于两手。判据是最终股数
	// （现金降档/整手截断全部算完之后），不足即拒、不抬量。只约束 intent=="new"；
	// 加仓/减仓/T 腿不受此闸（加仓金额语义由 §13.2 与 min_order_amount 管）。
	if intent == "new" {
		if lots := config.CarrierMinOpenLots(); lots > 0 {
			if minQty := lots * ordbudget.DefaultLot; qty < minQty {
				log.Printf("[qmt] %s(%s) 建仓 %d 股低于最低 %d 手（%d 股），拒买跳过", sig.Code, sig.Name, qty, lots, minQty)
				opslog.DayOnce("minopenlots:"+sig.Code, func() {
					opslog.Logf("quant", "建仓不足两手拒买 %s(%s) qty=%d 最低=%d股 策略=%s/%s",
						sig.Code, sig.Name, qty, minQty, sig.StrategyID, sig.Strategy)
				})
				return
			}
		}
	}
	// §GAP2-W1 确定性幂等键（资损级修复）：实盘买入 signal_id 改为 buy:<纯代码>:<稳定战法键>:<交易日>。
	// 旧实现直接用 sig.ID（seqID="SIG"+UnixNano，每轮扫描重新生成）——主循环每 ~5 分钟重扫一次，
	// 同一股票只要持续满足条件就会拿到全新 signal_id 反复真实下单，直到烧满 daily_max_buys/预算；
	// 且 prevBullBuy 去重状态是纯内存态，盘中重启首轮把全部当前 Pass 信号当"新翻转"重放。
	// 新键与卖出键 sell:<码>:<类>:<日> 同构：orders 表 signal_id 唯一键天然防重——
	// 跨轮次重复触发、近实时+主循环双通道叠加、进程重启重放，全部被数据库唯一约束拦截；
	// 同股同战法当日至多一笔买单，与单日笔数/预算纪律的语义一致。
	// §修复 P2#14：战法分量用"稳定键"而非显示名——库规则改名（PanelStrategyName 显示名可变）
	// 会让 buy:<码>:<旧名>:<日> 与 buy:<码>:<新名>:<日> 成为两个互不拦截的键，
	// 盘中改名后同一信号可再下一单（重复下单敞口）；两库规则重名则键碰撞合并（本应两单变一单）。
	// 优先用 StrategyID（fac_1/pat_2 稳定且唯一），内置战法无 ID 时回退规范显示名（龙头/N形…不可改）。
	// English: §P2#14 — the strategy component of the deterministic buy key now uses a stable key instead
	// of the display name. Renaming a library rule changed buy:<code>:<old>:<day> → buy:<code>:<new>:<day>
	// (two non-colliding keys → the same signal could re-fire a real order intraday), and duplicate display
	// names across rules collapsed distinct buys into one. Prefer StrategyID (fac_1/pat_2, stable & unique);
	// built-ins without an ID fall back to their canonical display name (龙头/N形, immutable).
	// §C6（2026-09-22 PM 批清扫）：幂等键与准入探针**必须同键空间**。
	// 旧派生是 StrategyID?:Strategy，而 signalctl 准入探针用 StrategyKeyOf（StrategyType 优先）——
	// 同一 StrategyType 换 StrategyID（库规则重建 fac_old→fac_new）时探针视为同一战法合并准入，
	// 幂等键却不同，同日同股同战法理论上可放行两单（重复下单敞口）。现两键统一由
	// StrategyKeyOf 单点派生：改一处两把闸同步漂移，永不再分叉。
	// English: §C6 — the idempotent buy key now derives from signalctl.StrategyKeyOf (the same single
	// source the admission probe uses), closing the fork where same-Type-but-different-ID rules passed
	// one merged admission yet carried two distinct buy keys (theoretical double-order per day).
	stratKey := signalctl.StrategyKeyOf(sig)
	// §POSITION-LAYER B6（2026-12-02）：幂等键改由 `book.KeyFor` **单点**生成。
	// 形态逐字不变（`buy:<裸码>:<战法>:<YYYYMMDD>`），golden 由 book 包与 §288 双锁；
	// 单点化的意义是"以后新增一路信号源只加一个 Namespace，不再各处拼字符串"。
	id := book.KeyFor(book.NsBuy, sig.Code, stratKey, time.Now(), 0)
	if id == "" {
		// 空键会让幂等退化成"每次都新单"——宁可不下这一单，也不下发一张不可对账的委托。
		log.Printf("[engine] §B6 幂等键为空，跳过本次买入 code=%q strat=%q", sig.Code, stratKey)
		return
	}
	// §P0-5（2026-10-30）：入队前占住本单金额。占位动作必须与"定量"同 goroutine——
	// 下一笔信号在同一轮里定量时才能看见它（async 落库前的那段空窗就是当天穿透的根因）。
	// worker 完成/失败即释放；进程异常退出的残留在 TTL 后自动过期。
	e.reserveBuyBudget(e.budgetUID(), id, float64(qty)*entryPrice)
	// 组装买入订单请求：金额按数量×价格计算，幂等键随信号 ID 传递。
	// §WS-C 行情上下文装配：StalenessMs（fetcher 快照陈旧度）/ CurrentPrice / PrevClose 供
	// risk.Gate 的行情新鲜度、集中度与涨跌停不可追单闸消费（缺失时对应闸 fail-open）。
	// English: §WS-C quote context for the risk gate (staleness / live price / prev close); gates
	// fail open when the fields are missing.
	req := trading.OrderRequest{
		SignalID:     id,
		Code:         withSuffix(sig.Code),
		Name:         sig.Name,
		Strategy:     sig.Strategy,
		StrategyID:   sig.StrategyID,
		StrategyType: sig.StrategyType,
		Side:         trading.SideBuy,
		PriceType:    priceType,
		Price:        entryPrice, // 方案 C：现价 + 1 个最小变动价位（保成交优先）
		Qty:          qty,
		Amount:       float64(qty) * entryPrice,
		CreatedAt:    cntime.Now().Format(time.RFC3339),
		StalenessMs:  e.quoteStalenessMs(sig.Code),
		// §C2 下单时点 VWAP 与信号价偏差（缺失保持 0/空）。
		MarketVWAP:           vwap,
		VWAPSource:           vwapSource,
		VWAPAsOf:             vwapAsOf,
		SignalVWAPPremiumPct: premium,
		// TimeoutSec 只服务软回踩单（按单超时撤挂单）：§B6 起回踩恢复，非回踩单仍为 0
		// （0=沿用全局 cancel_stale_sec 的既有撤单闭环）。
		TimeoutSec: entryTimeout,
		// §DYN-SIZE-v3：标记本单由动态预算生成，让旧数量/每日/行业拒买闸让位。
		DynamicBudget: dynamicBudget,
		// §FLOW-QUADRANT：四象限决策透传给风控最后一道闸（block_buy→拒单；空/缺数据→不拦）。
		QuadrantDecision: ctx.QuadrantDecision,
		QuadrantReason:   ctx.QuadrantReason,
	}
	// §SIGNAL-ATTRIBUTION（2026-12-03）：战法名 + 腿类型拼成一行可读标签；信号价取信号原值
	// （sig.Price），缺失就 0 + missing —— 绝不用下面算出来的 entryPrice 顶替。
	sigKind := store.SignalKindOf(id)
	sigName := combat_agent.StrategyDisplayName(sig.StrategyType)
	if strings.TrimSpace(sigName) == "" {
		sigName = sig.Strategy
	}
	req.SignalKind = sigKind
	req.SignalLabel = strings.TrimSpace(sigName + "·" + store.SignalLegName(sigKind))
	if sig.Price > 0 {
		req.SignalPrice = sig.Price
		req.SignalPriceSource = store.SignalPriceSignal
	} else {
		req.SignalPriceSource = store.SignalPriceMissing
	}
	if si != nil {
		req.CurrentPrice = si.Price
		// §P1-5（2026-09-15）：昨收优先用显式 PrevClose 字段（各行情源已逐点填充）；
		// 未改造源回退旧 Close 字段（语义"依数据源而定"，仍是历史口径）。
		req.PrevClose = si.PrevClose
		if req.PrevClose <= 0 {
			req.PrevClose = si.Close
		}
	}
	// （兼容未启动分发器的调用方，如测试与直调；保持原有行为）。
	// §修复 FIX#8（2026-09-04）：满队不再静默丢弃——旧实现 select default 直接 drop，
	// 开盘首轮/重启重放瞬间几十个信号打满 64 缓冲即丢，且 prevPass 已置位使该股当日不再
	// 翻转重发，买入信号永久丢失（资损方向）。满队时回落同步 PlaceOrder，宁可当前轮阻塞
	// 也不丢单；并发保护由 ctrl.PlaceOrder 自身的 orderMu 串行化保证。
	// English: §FIX#8 — a full buy queue no longer drops the order. The old select-default silently
	// discarded signals once 64 queued (burst at open / replay), and prevPass already set meant the
	// stock would never re-fire that day. Fall back to a synchronous PlaceOrder instead (the
	// controller's own orderMu serializes concurrent callers).
	// §P2#23 锁内快照 buyCh：与 StartBuyDispatcher/StopBuyDispatcher 的锁内写构成竞态
	// （旧实现直读 e.buyCh，与创建/停止并发构成 data race）。快照后使用同一引用。
	// English: P2#23 snapshot buyCh under lock — the old direct read raced with the locked writes in
	// StartBuyDispatcher/StopBuyDispatcher. Use the snapshot for the send below.
	e.mu.RLock()
	buyCh := e.buyCh
	e.mu.RUnlock()
	if buyCh != nil {
		select {
		case buyCh <- buyTask{req: req, sig: sig}:
			// §DYN-T 排队即视为该信号已被战略侧花掉：不在此记账的话，worker 异步成交前
			// 同一条信号会被日内 T 腿当作"未消费的新信号"再买一次（同一判断买两次）。
			e.tMarkStrategicConsumed(sig.ID)
			// §AUDIT-PM 2026-09-15 队列深度量规：崩溃丢单的观测面（深度逼近容量即预警风暴）。
			// §M11（2026-09-22 修复批）推翻旧口径「重启后同 signal_id 自愈重发、不做持久化」——
			// 自愈依赖战法当日重新翻转，重启后条件变化即不再翻转发单；排队单现随停机排空落盘
			// （见 buy_queue_persist.go），下单侧幂等仍由 orders 表 signal_id 唯一键兜底。
			metrics.SetGauge("buy_queue_depth", int64(len(buyCh)))
			log.Printf("[trading] auto order queued %s(%s) qty=%d price=%.2f (async)", sig.Code, sig.Name, qty, price)
		default:
			log.Printf("[trading] auto order QUEUE FULL → 同步下单兜底 %s(%s) qty=%d price=%.2f", sig.Code, sig.Name, qty, price)
			opslog.Logf("quant", "auto 买单队列满回落同步 %s(%s) qty=%d price=%.2f", sig.Code, sig.Name, qty, price)
			// §BUY-REJECT-BACKOFF：同步兜底与 worker 同走 placeOrderNow——退避闸与拒单记账
			// 对一切拨单路径生效，不留"队列满时退避失效"的旁路形态。
			e.placeOrderNow(req, sig)
		}
	} else {
		// §BUY-REJECT-BACKOFF：无分发器调用方（测试/直调）同样过退避闸与记账。
		e.placeOrderNow(req, sig)
	}
}

// placeOrderNow §A+B worker 实际下单：每次读取最新 qmtCtrl（配置热重载安全），调用网关。
// §BUY-REJECT-BACKOFF：拨单前过退避闸——业务拒单（res.OK=false）按代码记账并指数拉长冷却窗；
// 传输失败（err≠nil）不记账（瞬态，§GAP2-W1 的重试语义保留）；下单成功清零退避账。
// English: A+B worker — performs the actual order via the latest qmtCtrl (config hot-reload safe);
// business rejections feed a per-code exponential backoff so a doomed order is no longer re-dialed
// every scoring cycle; transport errors stay retryable and success clears the ledger.
func (e *Engine) placeOrderNow(req trading.OrderRequest, sig combat_agent.Signal) {
	// §P0-5：worker 离开即释放预算预占（成功/失败/异常都走这一条），
	// 之后该单占用由 orders 表的 PendingBuys 接管，不重复计。
	uid := e.budgetUID()
	defer e.releaseBuyBudget(uid, req.SignalID)
	e.mu.RLock()
	ctrl := e.qmtCtrl
	e.mu.RUnlock()
	if ctrl == nil {
		return
	}
	// §TRADE-CARD（2026-11-05）留痕：把"这一笔到底发出去了没"记在**发出动作的这一刻**。
	// 交易提示卡的 加 一行、以及提醒里那句【已自动买入/本轮未下单：原因】只引用它——
	// 旧形态引用的是开关状态（Enabled && mode=auto），被风控拒掉的单也会被报成"已触发"。
	// 做 T 的腿按 req.IntradayT 分键（同一码同日既做 T 又战略加仓是合法形态，折一条就会互相贴错标签）。
	rec := func(placed bool, qty int, orderID, reason string) {
		e.recordTradeAction(tradeAction{
			Kind: tradeActionBuy, Code: sig.Code, OrderID: orderID, Placed: placed,
			Qty: qty, Price: req.Price, Reason: reason, At: time.Now(), IntradayT: req.IntradayT,
		})
	}
	if !e.buyRejectAllow(req.Code) {
		rec(false, 0, "", "同码近期连续被拒，退避窗口内本轮未再拨单")
		return
	}
	// §P0-5 兜底：发送前用最新读数复核剩余空间（含他人预占）。超了就跳过并留痕，
	// 不再让"定量时的余额"一路带到柜台。读数不可得时放行（见 sendRoomGuard 说明）。
	if ok, limit := e.sendRoomGuard(uid, req.Amount, req.SignalID, sig); !ok {
		log.Printf("[qmt] %s(%s) §P0-5 发送前复核不通过：本单 %.0f 超剩余 %.0f，跳过",
			sig.Code, sig.Name, req.Amount, limit)
		opslog.DayOnce("p05-sendguard:"+sig.Code, func() {
			opslog.Logf("quant", "§P0-5 发送前复核拦截 %s(%s) 金额=%.0f 剩余=%.0f（并发预占/仓位变化）",
				sig.Code, sig.Name, req.Amount, limit)
		})
		rec(false, 0, "", "发送前复核未通过：本单金额超剩余空间，未发出")
		return
	}
	res, err := ctrl.PlaceOrder(req)
	if err != nil {
		log.Printf("[trading] auto order %s(%s): %v", sig.Code, sig.Name, err)
		rec(false, 0, "", "下单调用失败："+err.Error())
		return
	}
	if res != nil && !res.OK {
		// duplicate 拦截（controller 幂等键命中，未到网关）不是业务拒单——同键当日已有单，
		// 不得给该代码记退避（否则 A 战法的重复会封住 B 战法同码首拨）。
		// 判据与 controller.go 的 duplicate 返回文案同源（strings.HasPrefix，勿改前缀）。
		if strings.HasPrefix(res.Err, "duplicate") {
			log.Printf("[trading] auto order %s(%s) 幂等拦截（同键当日已有单），不记退避: %s", sig.Code, sig.Name, res.Err)
			// 幂等命中＝这一笔当日**已经报过**，按"已发出"留痕（报成"没下单"是假读数）。
			rec(true, req.Qty, res.OrderID, "同键当日已有委托（幂等命中，本轮未重复下单）")
		} else {
			e.buyRejectRecord(req.Code, res.Err)
			reject := res.Err
			if reject == "" {
				reject = "网关未受理"
			}
			rec(false, 0, res.OrderID, reject)
		}
	} else {
		e.buyRejectClear(req.Code)
		placed := req.Qty
		orderID := ""
		if res != nil {
			orderID = res.OrderID
			if res.PlacedQty > 0 {
				placed = res.PlacedQty // §T1-PARTIAL-W5：报出量可能是风控减量后的量，不许拿请求量冒充
			}
		}
		rec(true, placed, orderID, "委托已受理（≠成交）")
	}
	log.Printf("[trading] auto order %s(%s) qty=%d price=%.2f → %+v", sig.Code, sig.Name, req.Qty, req.Price, res)
	// §DAILY_OPSLOG auto 实际下单结果（受理/业务拒单由 controller 侧另记，此处补策略上下文）
	opslog.Logf("quant", "auto 下单 %s(%s) 策略=%s/%s qty=%d price=%.2f → ok=%v order=%s err=%s",
		sig.Code, sig.Name, req.StrategyID, req.Strategy, req.Qty, req.Price, res.OK, res.OrderID, res.Err)
	// §DYN-T 一次性消费：这笔战略买入真的花掉了该信号 ⇒ 记进消费账，T 腿不得再用同一判断买第二次
	// （反方向由 tMarkTConsumed 覆盖：T 先买过时，战略侧在同一信号上也不得再加买）。
	if res.OK {
		e.tMarkStrategicConsumed(sig.ID)
	}
}

// buyRejectDelay §BUY-REJECT-BACKOFF 退避档位：连续第 streak 次拒单后的冷却窗——
// 2 分钟起步逐次翻倍，封顶 60 分钟（确定性拒绝里「资金不足」这类可能被卖出回款解开，
// 所以留重试通道；但 5s 周期级重拨是纯空转）。
func buyRejectDelay(streak int) time.Duration {
	const maxDelay = 60 * time.Minute
	d := 2 * time.Minute
	for i := 1; i < streak; i++ {
		d *= 2
		if d >= maxDelay {
			return maxDelay
		}
	}
	return d
}

// buyRejectAllow 拨单闸：该代码仍在退避窗内时不再重拨；抑制期读数经 DayOnce 每天每码至多一条。
func (e *Engine) buyRejectAllow(code string) bool {
	e.buyRejectMu.Lock()
	defer e.buyRejectMu.Unlock()
	next, ok := e.buyRejectNextAt[code]
	if !ok || !time.Now().Before(next) {
		return true
	}
	opslog.DayOnce("buy-reject-backoff:"+code, func() {
		opslog.Logf("quant", "买入退避 %s：业务拒单冷却窗内（至 %s），本轮跳过重拨", code, next.Format("15:04:05"))
	})
	return false
}

// buyRejectRecord 记一次业务拒单：连续次数 +1、按档位推后下次可拨时刻，并留一条归因读数。
func (e *Engine) buyRejectRecord(code, reason string) {
	e.buyRejectMu.Lock()
	if e.buyRejectStreak == nil {
		e.buyRejectStreak = make(map[string]int)
	}
	e.buyRejectStreak[code]++
	streak := e.buyRejectStreak[code]
	if e.buyRejectNextAt == nil {
		e.buyRejectNextAt = make(map[string]time.Time)
	}
	next := time.Now().Add(buyRejectDelay(streak))
	e.buyRejectNextAt[code] = next
	e.buyRejectMu.Unlock()
	log.Printf("[qmt] %s 业务拒单退避：连续第 %d 次，冷却至 %s（%s）", code, streak, next.Format("15:04:05"), reason)
}

// buyRejectClear 下单成功（受理或重复拦截之外的正常回包）即清零该代码的退避账。
func (e *Engine) buyRejectClear(code string) {
	e.buyRejectMu.Lock()
	defer e.buyRejectMu.Unlock()
	delete(e.buyRejectNextAt, code)
	delete(e.buyRejectStreak, code)
}

// SetScoringInterval §A+B 设置近实时打分循环间隔（0 → 回退 5s）。
// English: A+B — sets the near-realtime scoring-loop interval (0 → fallback 5s).
func (e *Engine) SetScoringInterval(d time.Duration) {
	e.mu.Lock()
	e.scoringInterval = d
	e.mu.Unlock()
}

// withSuffix 为纯数字股票代码补交易所后缀（600000 → 600000.SH；000001 → 000001.SZ；4/8 开头 → .BJ）。
// §P1-6（2026-09-15）：实现收口到 data.ExchangeSuffix（旧内联 switch 把 `9` 前缀一律 .SH，
// 920xxx 北交所新股被发错交易所——与 data.LimitUpPct 的 92=北交所口径矛盾）。
// English: withSuffix appends the exchange suffix to a bare digit code; implementation delegates to
// data.ExchangeSuffix (§P1-6) so the 920 BJ segment is no longer misrouted to .SH.
func withSuffix(code string) string {
	return data.ExchangeSuffix(code)
}

// paperMark 用实时快照刷新模拟盘估值与净值：优先按账号分发，回退全局引擎。
// 仅交易时段执行（盘后停估值，省内存）；盘后落库由注册表盘后导出 hook 负责。
// English: refreshes paper marks and equity from the live snapshot — per-account dispatch first, global
// engine as the fallback. Runs only during trading hours (no after-hours marking to save memory); the
// post-close research export is handled by the registry's day-close hook.
func (e *Engine) paperMark(quotes map[string]*data.StockInfo) {
	e.mu.RLock()
	mark := e.paperMarkFn
	pe := e.paper
	e.mu.RUnlock()
	if mark != nil {
		mark(quotes)
		return
	}
	if pe != nil && pe.Enabled() && data.IsFullTradingHours(time.Now()) {
		// §F-3（方案甲）：单机回退账本同样每轮注入定权上下文（与共享引擎路径同口径，
		// 避免两套部署形态在"目标仓位是否执法"上分叉）。
		e.injectPaperSizing(e.liveOwner(), pe)
		// §纸面估值修复：持仓不在 5s 快照池时用最近收盘价回填估值价，避免 Mark 恒 0 → 现价0/浮亏-100%。
		// English: backfill marks from the last daily close for held codes missing from the live snapshot,
		// so a held position never displays 0.00 / -100%.
		pe.MarkToMarket(backfillPaperQuotes(e, pe, quotes))
		pe.Snapshot(time.Now())
		// §T1-PARTIAL：单机回退账本同样每轮拨一次残量退出（钩子说明见 registry.dispatchPaperMark）。
		// English: the single-engine fallback book gets the same per-round residual-exit hook.
		pe.RunPendingExits(quotes)
		// §T-MODE：单机回退账本同样每轮拨一次做 T（与共享引擎路径同口径，避免两套部署形态行为分叉）。
		// 账号取主账号：单机回退账本本就是"没有多租户分发时的默认账本"，它只服务一个身份，
		// 配置也只会从那个身份读（与 sell_shadow 的 report 分组回退同口径）。
		// English: same per-round T-round hook for the single-engine fallback deployment; the account is
		// the primary member, since that book only ever serves one identity.
		e.runIntradayT(e.liveOwner(), pe, quotes)
	}
}

// backfillPaperQuotes 为模拟盘持仓中缺失实时价的代码用最近日K收盘价补齐估值行情。
// 仅对 MarkToMarket 生效，不改动快照本身。无法取到收盘价时保持原样（该持仓沿用旧 Mark）。
// English: fills in last-close prices for held paper codes missing a live quote, so MarkToMarket can
// re-mark them. Only affects this valuation pass — the snapshot itself is untouched. Codes with no
// close available are left as-is (their existing Mark is kept).
func backfillPaperQuotes(e *Engine, pe *paper.Engine, quotes map[string]*data.StockInfo) map[string]*data.StockInfo {
	backed := make(map[string]*data.StockInfo, len(quotes)+8)
	for k, v := range quotes {
		backed[k] = v
	}
	if pe == nil || e == nil || e.strategy == nil {
		return backed // 缺依赖时原样返回
	}
	for _, p := range pe.Positions() {
		if p.Code == "" {
			continue
		}
		// 快照已有有效价则跳过，避免覆盖实时行情
		q, ok := backed[p.Code]
		if ok && q != nil && q.Price > 0 {
			continue
		}
		// 缺失时用最近收盘价补估值（仅本估值轮次生效，不改快照本身）
		if c := e.strategy.LastClose(p.Code); c > 0 {
			backed[p.Code] = &data.StockInfo{Code: p.Code, Name: p.Name, Price: c}
		}
	}
	return backed
}

// syncMonitorBase 重建 5s 监控池的 base（持仓池）：自选 ∪ 实盘持仓 ∪ 全部账号模拟盘持仓 ∪ 券商真仓。
// base 无上限、永不轮换——持仓/自选从此永远有 5s 实时行情（纸面估值、实盘建议 RefPrice、
// 自动卖出行情依赖全部恒可用）；与"监控池 hot（≤60）只管潜在机会、可任意淘汰"彻底分离。
// 每一轮近实时循环调用一次，覆盖盘中新买入/手动加仓（含手动录入模拟持仓）。
// §POOL-REAL（2026-12-15）起并入 real_positions：券商回报只写那张表、从不写 report.json，
// 少了这条腿就是"真仓票取不到价 ⇒ 卖出裁决永远弃权"。
// English: rebuilds the monitor-pool base ("held pool"): watchlist ∪ real held ∪ every account's
// paper held ∪ broker truth. Base is uncapped and never rotated — held/watchlist codes always carry a
// live 5s quote (paper valuation, live-advice RefPrice, auto-sell guards all stay warm), decoupled from
// the ≤60 hot pool that only serves speculative candidates and may evict freely. Runs once per
// near-realtime cycle, so intraday buys and manual entries are pinned the next tick.
func (e *Engine) syncMonitorBase() {
	// §POOL-REAL（2026-12-15）实盘归属必须**在 RLock 之外**先取：
	// liveOwner → primaryMember 自己还要 RLock（engine.go:1121），在有写者排队时第二次 RLock
	// 会阻塞在同一个 RWMutex 上，形成自等死锁。
	// English: resolve the live owner before taking the engine RLock (liveOwner re-enters it).
	owner := e.liveOwner()
	e.mu.RLock()
	f := e.fetcher
	rpt := e.rpt
	wl := e.wlMgr
	paper := e.paper
	heldFn := e.paperHeldCodes
	rs := e.realStore
	e.mu.RUnlock()
	if f == nil {
		return
	}
	set := make(map[string]bool)
	wlN, rptN, paperN := 0, 0, 0
	if wl != nil {
		for _, c := range wl.All() {
			if c != "" {
				set[c] = true
				wlN++
			}
		}
	}
	if rpt != nil {
		for _, c := range rpt.HeldPositionCodes() {
			if c != "" {
				set[c] = true
				rptN++
			}
		}
	}
	if heldFn != nil {
		for _, c := range heldFn() {
			if c != "" {
				set[c] = true
				paperN++
			}
		}
	}
	if paper != nil {
		for _, p := range paper.Positions() {
			if p.Code != "" {
				set[p.Code] = true
				paperN++
			}
		}
	}
	// §POOL-REAL（2026-12-15）券商真仓腿：real_positions 是券商回报的唯一落点，
	// 它从不写 report.json，所以上面那条 rpt 腿永远看不到券商买进来的票（正是本方案的缺陷本体）。
	// 失败不早退（池照旧用前三腿构建），但必须打日志——这条腿静默过一次就是一整天卖出链失效。
	// English: broker-truth leg; a read failure degrades the pool but is always logged.
	realN := 0
	if rs != nil {
		codes, err := realHeldCodes(rs, owner)
		if err != nil {
			log.Printf("[pool] §POOL-REAL 券商真仓读取失败 uid=%q（本轮按不含真仓的池算）: %v", owner, err)
		} else {
			for _, c := range codes {
				set[c] = true
				realN++
			}
		}
	}
	if len(set) == 0 {
		return
	}
	codes := make([]string, 0, len(set))
	for c := range set {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	f.SetBaseStocks(codes)
	// §QUOTE_POOL_SPLIT 观测：节流打印 base 构成（自选/实盘/纸面/真仓），线上确认持仓钉仓生效。
	// English: throttled observation log — base composition so ops can confirm pinning.
	if time.Since(e.lastBaseLog) >= 60*time.Second {
		e.lastBaseLog = time.Now()
		log.Printf("[pool] 持仓池 base=%d (自选%d 实盘%d 纸面%d 真仓%d)", len(codes), wlN, rptN, paperN, realN)
	}
}

// SyncMonitorBase 导出持仓池 base 重建（供 main 盘后/休眠分支调用，保证盘后持仓变化亦即时入池；
// 近实时打分循环被会话门禁拦截时，由主循环休眠分支每轮驱动）。
// English: exported held-pool base rebuild — driven from main's after-hours sleep branch so holding
// changes stay pinned even while the session-gated near-realtime loop is idle.
func (e *Engine) SyncMonitorBase() { e.syncMonitorBase() }

// vwapQuoteFor §C2-VWAP-FAILCLOSED：快照缺 Amount/Volume 时补一次全量报价（只读，失败返回 nil）。
// 优先走统一多源协调器（hithink→sina→ths→eastmoney），再回落 MarketAPI 实时链。
func (e *Engine) vwapQuoteFor(code string) *data.StockInfo {
	e.mu.RLock()
	dc, m := e.coordinator, e.marketAPI
	e.mu.RUnlock()
	if dc != nil {
		if q, err := dc.GetQuote(code); err == nil && q != nil && q.Price > 0 {
			return q
		}
	}
	if m != nil {
		if q, err := m.GetRealtimeQuote(code); err == nil && q != nil && q.Price > 0 {
			return q
		}
	}
	return nil
}

// ensureBuyQuotes 在本轮撮合前把"缺实时行情"的买入信号代码纳入监控并给本轮供价。
// 时序修正（§QUOTE_POOL_SPLIT）：信号第一次进入买入确认窗那一刻即被 EnsureStock 永久钉入
// base + 单查 + 合并快照，确认窗（高置信30s/低置信5min）内该股持续有真实行情，窗满后按快照
// 实时价撮合。此前信号可以在打分池（fallback 单查行情）产生、撮合要求的快照池却无此股，
// 导致"信号稳定却行情缺失"整轮拒绝（实盘/模拟盘同病）。已监控但本轮快照无有效价的再单查一次，
// 仍取不到则保持缺失——由撮合侧"行情缺失跳过(不伪造成交)"守卫正常拒绝，不伪造价格。
// English: before this round's fills, bring buy-signal codes lacking a live quote into the monitor
// and price them this round: the moment a signal enters its confirm window it is permanently ensured
// into base (single fetch + snapshot merge), so the confirm window (30s high / 5min low) observes real
// quotes and the fill prices from the fresh snapshot — inverting the old timing where a signal could
// originate in the scoring pool (fallback quote) yet be rejected at fill for the snapshot pool not
// carrying it. If still unpriccable (upstream outage), the existing "missing-quote skip (never
// fabricate)" guard rejects normally; no price is invented.
func (e *Engine) ensureBuyQuotes(buys []combat_agent.Signal, quotes map[string]*data.StockInfo) {
	if len(buys) == 0 {
		return
	}
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return
	}
	ensureQuotesFor(f, buys, quotes)
}

// quoteSource 是补价所需的最小取价面（入池 / 快照 / 单查）。
// 抽成接口只为让同一套取价顺序既能被生产 *data.Fetcher 使用，也能被单测用假面直接驱动；
// 生产装配永远只有 *data.Fetcher 一种实现。
type quoteSource interface {
	Monitoring(code string) bool
	EnsureStock(code string)
	SnapshotQuote(code string) *data.StockInfo
	Quote(code string) (*data.StockInfo, error)
}

// ensureQuotesFor 给缺价信号补 5s 快照价（入池 → 快照 → 单查），返回仍拿不到价的代码。
// §GOLD-PAPER-QUOTE（2026-11-30）：个股 dispatch 与黄金桥接共用这一处取价顺序——
// 黄金 ETF 不在 fetcher 常驻池里，若不补价 paper 会按契约拒单且日志无声。
// quotes 必须是非 nil map（调用方兜底）；拿不到价时绝不写入、绝不伪造。
func ensureQuotesFor(src quoteSource, sigs []combat_agent.Signal, quotes map[string]*data.StockInfo) []string {
	codes := make([]string, 0, len(sigs))
	for _, sig := range sigs {
		codes = append(codes, sig.Code)
	}
	return ensureQuotesForCodes(src, codes, quotes)
}

// ensureQuotesForCodes 与 ensureQuotesFor 同一条取价顺序（入池 → 5s 快照 → 单查），
// 但入参是**裸码列表**：§MANUAL-ANCHOR-HIGH（2026-12-04）的手动账最高价腿没有信号对象，
// 只有持仓行；黄金桥接与个股 dispatch 仍走带信号的那层包装。
//
// 为什么要抽这一层而不是让手动账自己再写一遍：取价顺序一旦有第二份实现，
// "入池"这一步迟早会在其中一份里被漏掉——表现就是"这只票明明有行情却永远补不到价"，
// 而日志上完全看不出来（§GOLD-PAPER-QUOTE 2026-11-30 就是这么踩的）。
// English: one pricing order for both signals and plain code lists; two copies would drift silently.
func ensureQuotesForCodes(src quoteSource, codes []string, quotes map[string]*data.StockInfo) []string {
	var missing []string
	for _, code := range codes {
		if code == "" {
			continue
		}
		if q := quotes[code]; q != nil && q.Price > 0 {
			continue
		}
		if src != nil {
			if !src.Monitoring(code) {
				src.EnsureStock(code)
			}
			if si := src.SnapshotQuote(code); si != nil && si.Price > 0 {
				quotes[code] = si
				continue
			}
			if si, err := src.Quote(code); err == nil && si != nil && si.Price > 0 {
				quotes[code] = si
				continue
			}
		}
		missing = append(missing, code)
	}
	return missing
}

// SetFetcher 设置 5s 实时行情采集器（近实时打分循环的快照来源）。
func (e *Engine) SetFetcher(f *data.Fetcher) {
	e.mu.Lock()
	e.fetcher = f
	e.mu.Unlock()
}

// quoteStalenessMs §WS-C 行情新鲜度（毫秒）：fetcher 未配置时返回 -1（对应风险闸 fail-open）。
// English: §WS-C quote staleness in ms; -1 when no fetcher is configured (the risk gate fails open).
func (e *Engine) quoteStalenessMs(code string) int64 {
	if e.fetcher == nil {
		return -1
	}
	return e.fetcher.StalenessMs(code)
}

// snapshotQuotes 返回 fetcher 最近一轮 5s 实时行情快照（map: code → quote），
// 供 syncMessages 等服务直接把最新价/涨跌幅带进消息中心；fetcher 未配置时返回 nil。
func (e *Engine) snapshotQuotes() map[string]*data.StockInfo {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return nil
	}
	if snap := f.Snapshot(); snap != nil {
		return snap.Stocks
	}
	return nil
}

// updateHotPool 将验证通过的板块成分股并入 5s 实时监控池。
// 热点股随板块轮换替换（上限 60 由 Fetcher 内部裁剪），缺失板块验证结果时保留原热点。
func (e *Engine) updateHotPool(bull, bear []sector_agent.VerifiedSector) {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return
	}
	// 把做多/做空板块的成分股并入热点池（供后续行情轮询与现价刷新）。
	set := make(map[string]bool)
	for _, sec := range bull {
		for _, code := range sec.Stocks {
			set[code] = true
		}
	}
	for _, sec := range bear {
		for _, code := range sec.Stocks {
			set[code] = true
		}
	}
	if len(set) == 0 {
		return // 本轮无验证通过的板块，保持原热点不变
	}
	// 去重后整池替换写入监控池（UpdateHotStocks 内部保证 5s 轮询窗口一致）。
	stocks := make([]string, 0, len(set))
	for code := range set {
		stocks = append(stocks, code)
	}
	f.UpdateHotStocks(stocks)
	log.Printf("[engine] 热点池更新: %d 只板块成分股入 5s 实时池", len(stocks))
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
	f := stageRecordFile{TradingDay: data.TradingDayDate(time.Now()), Records: recs}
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
	if f.TradingDay != data.TradingDayDate(time.Now()) {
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
	day := data.TradingDayDate(time.Now())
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
	return signalarchive.ReadRange(dir, current, days, data.TradingDayDate(time.Now()))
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
	td := data.TradingDayDate(time.Now())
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
	if f.TradingDay != data.TradingDayDate(time.Now()) {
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
	f := hotRecordFile{TradingDay: data.TradingDayDate(time.Now()), Records: recsHot}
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
	return time.Now().Format("15:04:05")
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
				Time:        time.Now().Format("15:04:05"),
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
			if d.RetryPending {
				continue
			}
			// §D1-LEVEL 2026-11-17：带出关联新闻级别，供 pregen 烘 news_propagation。
			rows = append(rows, store.D1ScoreRow{Code: code, Score: d.Score, Blocked: d.Score < 0, Reason: d.Reason, Level: d.Level})
		}
		if err := e.d1Store.UpsertD1Scores(time.Now().Format("2006-01-02"), rows); err != nil {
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

// captureNearRealtimeStage §LLM 面板修复：近实时打分循环每轮也会触发一次 Stage 快照，
// 让 LLM 诊断页主面板在主循环空闲/无 L2 新闻时也能看到"原始新闻缓存"（待归因队列 + 已归因事件）。
// 节流：距上次捕获 ≥ 60s 才落盘，避免每 5s 一次磁盘写入（低配服务器友好）。
// English: near-realtime stage snapshot — the 5s scoring loop also emits a Stage record so the LLM
// debug main panel always has a raw-news cache (pending queue + attributed events) even when the main
// loop is idle or no L2 news arrived. Throttled to ≥ 60s between writes to avoid per-5s disk I/O.
func (e *Engine) captureNearRealtimeStage() {
	if e.newsAgent == nil {
		return
	}
	e.mu.RLock()
	last := e.lastStageCap
	e.mu.RUnlock()
	if !last.IsZero() && time.Since(last) < 60*time.Second {
		return
	}
	pending := e.newsAgent.UnattributedItems()
	events := e.newsAgent.AllEvents()
	// 只保留待归因队列的非空标题，作为快照的原始新闻缓存。
	titles := make([]string, 0, len(pending))
	for _, it := range pending {
		if it.Title != "" {
			titles = append(titles, it.Title)
		}
	}
	e.mu.Lock()
	e.lastStageCap = time.Now()
	debugInfo := &newsagent.DebugInfo{
		Stage1Mode:    "combined",
		RawCount:      len(titles),
		SelectedCount: 0,
		RawTitles:     titles,
		Stage2Events:  events,
		ProcessTime:   time.Now(),
	}
	e.debugInfo = debugInfo
	// §REQ-20260902：无实际内容（无待归因标题且无已归因事件）不落库，前端不出现空轮次。
	if len(titles) == 0 && len(events) == 0 {
		e.mu.Unlock()
		return
	}
	e.stageRecords = append(e.stageRecords, *debugInfo)
	e.mu.Unlock()
	e.persistStageRecords()
}

// pickItems 按索引从新闻列表中选取条目。
func pickItems(items []data.NewsItem, indices []int) []data.NewsItem {
	var out []data.NewsItem
	for _, i := range indices {
		if i >= 0 && i < len(items) {
			out = append(out, items[i])
		}
	}
	return out
}

// filterThreshold 过滤事件：仅保留 |score| ≥ 阈值的（弱/中性丢弃）。
func filterThreshold(events []newsagent.NewsEvent, threshold float64) []newsagent.NewsEvent {
	var out []newsagent.NewsEvent
	for _, ev := range events {
		s := ev.Score
		if s < 0 {
			s = -s
		}
		if s >= threshold {
			out = append(out, ev)
		}
	}
	return out
}

// trackedCodes 提取跟踪个股代码列表。
func trackedCodes(tracked []*data.TrackedStock) []string {
	out := make([]string, 0, len(tracked))
	for _, s := range tracked {
		out = append(out, s.Code)
	}
	return out
}

// mergeCodes 按顺序合并多组个股代码并去重（保留首次出现顺序）。
func mergeCodes(groups ...[]string) []string {
	// 合并多组代码为去重集合（去空白、跳过空串），保持首次出现顺序。
	seen := make(map[string]bool)
	var out []string
	for _, g := range groups {
		for _, c := range g {
			c = strings.TrimSpace(c)
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// newsBriefsByCode 将有效新闻事件转为 code → 新闻简报映射（供预期差检测）。
// 方向由事件 Score 符号推导（score≥0 视为利好）。
func newsBriefsByCode(events []newsagent.NewsEvent) map[string][]combat_agent.NewsBrief {
	m := make(map[string][]combat_agent.NewsBrief)
	codeCandidates := func(ev newsagent.NewsEvent) []string {
		codes := make([]string, 0, len(ev.RelatedStocks)+len(ev.CleanedStocks))
		// RelatedStocks 可能是 "名称"、"名称(代码)" 或裸代码；CleanedStocks 统一为 "名称|代码"。
		// 优先用 CleanedStocks（格式最规范），再补 RelatedStocks，去重。
		// English: RelatedStocks may hold names, "name(code)" or bare codes; CleanedStocks is uniformly
		// "name|code". Prefer CleanedStocks (most normalized), then RelatedStocks, deduped.
		seen := make(map[string]bool)
		clean := func(raw string) string {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return ""
			}
			if _, after, ok := strings.Cut(raw, "|"); ok {
				raw = strings.TrimSpace(after)
			} else if i := strings.Index(raw, "("); i > 0 {
				raw = strings.TrimSpace(strings.TrimSuffix(raw[i+1:], ")"))
			}
			raw = strings.TrimSpace(raw)
			// 仅接受可判定为代码的条目：6 位数字，或含字母的港美股/指数代码（如 0700.HK）。
			// 纯名称（如 "中兴商业"）无法映射到信号，跳过以免脏关联。
			// English: only accept entries resolvable to codes — 6-digit A-share codes, or alphanumeric
			// HK/US/index codes (e.g. 0700.HK). Bare names (e.g. "中兴商业") can't map to signals; skip.
			digits := 0
			alnum := 0
			for _, r := range raw {
				switch {
				case r >= '0' && r <= '9':
					digits++
					alnum++
				case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
					alnum++
				}
			}
			if alnum == 0 {
				return ""
			}
			if digits == 6 && alnum == 6 {
				return raw
			}
			if digits > 0 && alnum > digits {
				return raw // 含字母的代码（港美股/带后缀）
			}
			return ""
		}
		// 汇总去重后的代码候选（CleanedStocks + RelatedStocks 双来源）。
		for _, cs := range ev.CleanedStocks {
			if c := clean(cs); c != "" && !seen[c] {
				seen[c] = true
				codes = append(codes, c)
			}
		}
		for _, rs := range ev.RelatedStocks {
			if c := clean(rs); c != "" && !seen[c] {
				seen[c] = true
				codes = append(codes, c)
			}
		}
		return codes
	}
	// 逐个事件展开：同一代码多条新闻简报追加（供预期差按时间序取最新）。
	for _, ev := range events {
		if ev.Title == "" {
			continue
		}
		positive := ev.Score >= 0
		for _, code := range codeCandidates(ev) {
			m[code] = append(m[code], combat_agent.NewsBrief{
				Title:    ev.Title,
				Positive: positive,
				Time:     ev.Datetime,
				Score:    ev.Score,
				Level:    ev.Level,
			})
		}
	}
	return m
}

// enrichSignalsWithD1 为信号补全真实 D1 事件信息（区别于策略 Reason）：
// 从引擎最近一轮 D1 评分缓存（d1Scores[code].Score/Blocked/Reason）和新闻事件简报
// （newsBriefs[code] 的标题）回填 Signal.D1Score/D1Blocked/D1Reason/D1Event，
// 供前端"信号"列表单独展示 D1 事件分析，而不混入策略信号本身的原因。
// 复用各战法已扫描结果里的 D1 上下文，不额外调 LLM。
// English: backfills real D1 event info onto signals (distinct from the strategy Reason) — takes the
// latest D1 score cache (d1Scores[code].Score/Blocked/Reason) and news briefs (newsBriefs[code] titles)
// into Signal.D1Score/D1Blocked/D1Reason/D1Event, so the frontend signal list can show the D1 event
// analysis separately instead of mixing it into the strategy reason. Reuses existing D1 context; no new LLM call.
func enrichSignalsWithD1(sigs []combat_agent.Signal, d1Scores map[string]combat_agent.D1Score, newsBriefs map[string][]combat_agent.NewsBrief) {
	if len(sigs) == 0 {
		return
	}
	for i := range sigs {
		s := &sigs[i]
		// D1 事件标题（新闻归因）独立于 D1 评分缓存：即使 LLM D1 评分缺失/降级为 0，事件仍应展示。
		// English: the D1 event title (news attribution) is independent of the D1 score cache — even when the
		// LLM D1 score is missing or degraded to 0, the event should still be shown.
		if briefs := newsBriefs[s.Code]; len(briefs) > 0 {
			// 取与信号方向一致的事件标题（利好→做多；利空→做空），无匹配则取首条
			// English: pick a title matching the signal direction (bullish→long; bearish→short),
			// falling back to the first brief when none matches.
			pos := s.Direction == "做多"
			picked := ""
			for _, b := range briefs {
				if b.Positive == pos {
					picked = b.Title
					break
				}
			}
			if picked == "" {
				picked = briefs[0].Title
			}
			s.D1Event = picked
		}
		d1, ok := d1Scores[s.Code]
		if !ok {
			continue
		}
		// 回填 D1 评分缓存：带符号分数/是否明确利空（Score<0 派生，§NEWS-GATE 2026-11-12）/理由，前端据此展示 D1 独立评分。
		s.D1Score = d1.Score
		s.D1Blocked = d1.Score < 0
		s.D1Reason = d1.Reason
	}
}

// clusterEvents 事件聚簇：同方向且共享任一板块的事件合并为单条。// 簇内标题用" | "连接（最多保留 3 条），个股/相关股票去重合并，Score 取 |score| 最大者。
// 防止同一主题的多条快讯在信号流中刷屏。
func clusterEvents(events []newsagent.NewsEvent) []newsagent.NewsEvent {
	if len(events) < 2 {
		return events
	}
	// 为每个"板块+方向"维护簇索引：同板块不同方向的事件不得合并
	// （对抗制裁型上游利好/下游利空拆分事件方向相反，误合并会吞掉方向）。
	clusterOf := make(map[string]int)
	clusters := make([][]int, 0, len(events))
	assign := func(ev newsagent.NewsEvent) int {
		if ev.Level == "个股" {
			return -1 // 个股级事件不参与聚簇，各自独立
		}
		for _, sec := range ev.Sectors {
			key := sec + "|" + ev.Direction
			if idx, ok := clusterOf[key]; ok {
				return idx // 命中已有同板块同方向簇则归入该簇
			}
		}
		return -1 // 无共享板块，新建独立簇
	}
	for i, ev := range events {
		idx := assign(ev)
		if idx < 0 {
			idx = len(clusters)
			clusters = append(clusters, nil)
		}
		clusters[idx] = append(clusters[idx], i)
		for _, sec := range ev.Sectors {
			clusterOf[sec+"|"+ev.Direction] = idx
		}
	}

	// 同簇事件收口成一条对外事件：单条直接透传，多条才走下面的标题拼接与属性择优，
	// 避免同一利好被重复推成多条信号。
	out := make([]newsagent.NewsEvent, 0, len(clusters))
	for _, idxs := range clusters {
		if len(idxs) == 0 {
			continue
		}
		merged := events[idxs[0]]
		if len(idxs) == 1 {
			out = append(out, merged)
			continue
		}
		// 合并标题（最多3条）
		titles := []string{merged.Title}
		for _, i := range idxs[1:] {
			ev := events[i]
			if len(titles) < 3 && ev.Title != "" && !containsStr(titles, ev.Title) {
				titles = append(titles, ev.Title)
			}
			// 保留 |score| 最大的事件属性
			if absScore(ev.Score) > absScore(merged.Score) {
				merged.Score = ev.Score
				merged.Direction = ev.Direction
				merged.Reason = ev.Reason
				merged.EventType = ev.EventType
				merged.Level = ev.Level
			}
			merged.RelatedStocks = mergeStr(merged.RelatedStocks, ev.RelatedStocks)
			merged.CleanedStocks = mergeStr(merged.CleanedStocks, ev.CleanedStocks)
		}
		merged.Title = strings.Join(titles, " | ")
		out = append(out, merged)
	}
	if len(out) != len(events) {
		log.Printf("[engine] 事件聚簇: %d → %d 条", len(events), len(out))
	}
	return out
}

// applyEventDecay 板块事件衰减：同板块同方向事件在 H 小时内重复出现时，
// Score 乘以 0.5^(H/4)（1h→0.84, 2h→0.71, 4h→0.50, 8h→0.25），弱化重复消息。
// §E 修复：map 加锁（结构体注释声明 mu 保护全部可变字段，此字段是历史例外——并发
// 手动触发/测试即 fatal concurrent map read/write）+ 清理 >24h 过期键防慢性泄漏。
func (e *Engine) applyEventDecay(events []newsagent.NewsEvent) {
	now := time.Now()
	for i := range events {
		ev := &events[i]
		if ev.Level == "个股" || len(ev.Sectors) == 0 {
			continue
		}
		key := strings.Join(ev.Sectors, "+") + "|" + ev.Direction
		e.mu.Lock()
		if last, ok := e.sectorEventTimes[key]; ok {
			hours := now.Sub(last).Hours()
			if hours > 0 && hours < 24 {
				ev.Score *= math.Pow(0.5, hours/4)
				log.Printf("[engine] 事件衰减 %s(%s): 距上次%.1fh, score→%.2f", key, ev.Title, hours, ev.Score)
			}
		}
		// 惰性清理：衰减窗口仅 24h，过期条目已无作用
		for k, t := range e.sectorEventTimes {
			if now.Sub(t).Hours() >= 24 {
				delete(e.sectorEventTimes, k)
			}
		}
		e.sectorEventTimes[key] = now
		e.mu.Unlock()
	}
}

// enhanceFlag 读取信号/战法增强开关（§EnhanceConfig）。
// cfgMgr 为 nil（测试/最小装配）或未挂 Rules 时返回 false → 全部增强默认关闭、零行为变化。
// English: reads a signal/tactic enhancement toggle (§EnhanceConfig). Returns false when cfgMgr
// is nil or Rules is absent → all enhancements off by default.
func (e *Engine) enhanceFlag(get func(config.EnhanceConfig) bool) bool {
	e.mu.RLock()
	mgr := e.cfgMgr
	e.mu.RUnlock()
	if mgr == nil {
		return false
	}
	return get(mgr.Get().Enhance) // §0925EVE-D1：mgr.Rules 字段裸读改 mgr.Get() 加锁访问器
}

// applyAgeDecay 新闻时效衰减（§P1.1）：事件年龄按类型半衰期降权。
// 在汇聚点（out.valid 值副本）上次于重复事件衰减执行；过期事件 Score→0 由下游 6d
// 阈值过滤自然清除。开关 Enhance.NewsDecay 关闭时零操作。
// 注：固化回填（6a）事件也参与衰减——跨日旧事件会被正常淘汰，符合"过期事件不冒充新事件"。
// English: news time-decay (P1.1). Rewrites the score of each event copy by age/per-type
// half-life. Runs at the pipeline choke point after repeat-event decay; expired events (Score→0)
// are dropped by the downstream 6d threshold filter. No-op unless Enhance.NewsDecay is enabled.
// Note: freeze-backfilled (6a) events also decay, so stale cross-day events drop out naturally.
func (e *Engine) applyAgeDecay(events []newsagent.NewsEvent) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.NewsDecay }) {
		return
	}
	now := time.Now()
	for i := range events {
		ev := &events[i]
		orig := ev.Score
		ev.Score = ev.EffectiveScore(now)
		if ev.Score != orig {
			log.Printf("[engine][news漏斗] 时效衰减 %s(%s) age=%v: score %.2f→%.2f",
				ev.EventType, ev.Title, time.Since(parseEventTime(ev.Datetime)).Round(time.Second), orig, ev.Score)
		}
	}
}

// ensureImpactTable 懒建新闻影响率表（线程安全；Enhance.NewsImpact 关闭时无需创建）。
func (e *Engine) ensureImpactTable() *research.ImpactTable {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.impactTbl == nil {
		e.impactTbl = research.NewImpactTable(0)
	}
	return e.impactTbl
}

// applyNewsImpact 新闻影响率加权（§P2.1）：按"事件类型×当前情绪相位×方向"的历史影响中位
// 对事件分数乘 [0.7,1.3] 置信度乘子（样本不足回退 1.0，零行为变化）。开关 Enhance.NewsImpact
// 关闭时 no-op。English: news impact-rate weighting (P2.1) multiplies each event's score by the
// [0.7,1.3] confidence multiplier from historical median impact by type×phase×direction (1.0 when
// under-sampled). No-op unless Enhance.NewsImpact is on.
func (e *Engine) applyNewsImpact(events []newsagent.NewsEvent) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.NewsImpact }) {
		return
	}
	tb := e.ensureImpactTable()
	e.mu.RLock()
	phase := e.lastEmotionPhase
	e.mu.RUnlock()
	for i := range events {
		ev := &events[i]
		mul := tb.Confidence(ev.EventType, phase, ev.Direction)
		if mul == 1.0 {
			continue
		}
		orig := ev.Score
		ev.Score *= mul
		log.Printf("[engine][news漏斗] 影响率加权 %s(%s) 相位=%s 方向=%s 乘子=%.2f score %.2f→%.2f",
			ev.EventType, ev.Title, phase, ev.Direction, mul, orig, ev.Score)
	}
}

// RecordNewsImpact 摄入一条"新闻类型×相位×方向"的 5/30/60 分钟超额收益样本（§P2.1）。
// 由调度器/盘后回填调用；开关关闭时仍摄入（表一直累积，供后续开关启用即用），
// 但不影响当前打分。English: ingests one type×phase×direction excess-return sample for §P2.1.
// Called by the scheduler/EOD backfill; samples always accumulate (usable once the toggle is on)
// but do not affect scoring while disabled.
func (e *Engine) RecordNewsImpact(evType, phase, direction string, excess5, excess30, excess60 []float64, halfLifeObs float64) {
	tb := e.ensureImpactTable()
	tb.Update(evType, phase, direction, excess5, excess30, excess60, halfLifeObs)
}

// ImpactTableRef 返回影响率表用于持久化合并（Merge）——外部加载磁盘表后调用 Merge。
// 开关关闭或未初始化时返回 nil。English: returns the impact table for persistence/merge.
func (e *Engine) ImpactTableRef() *research.ImpactTable {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.impactTbl
}

// SectorLinkageLeaders 把当日涨停池折算为联动龙头列表（§P2.2）。
// 龙头定义复用 sector_agent.IsLeader（封单强度 × 连板高度）。
// English: converts today's limit-up pool into linkage leaders (P2.2), reusing IsLeader.
func (e *Engine) SectorLinkageLeaders(pool []data.LimitUpStock) []sector_agent.LinkageLeader {
	if len(pool) == 0 {
		return nil
	}
	out := make([]sector_agent.LinkageLeader, 0, len(pool))
	for _, s := range pool {
		out = append(out, sector_agent.LinkageLeader{
			Code:        s.Code,
			Name:        s.Name,
			Sector:      s.Industry,
			SealRatio:   s.SealRatio,
			BoardHeight: s.LianBan,
			ChangePct:   s.ChangePct,
		})
	}
	return out
}

// sectorLinkageObserve 板块联动观察钩子（§P2.2，观察版·零行为变化）：Enhance.SectorLinkage
// 开启时把当日涨停池折算为龙头列表写入 e.sectorLeaders。
// §F-7 状态标注（20260918 复核）：sectorLeaders 只写不读、FindLinkageCandidates 仅单测调用，
// 开关也不在任何 Web UI 暴露（只有配置项 enhance.sector_linkage_enabled，默认关）——
// 即"开与关对交易产出完全等价"。接入交易意图产出前不要依赖该开关。
// English: §P2.2 sector-linkage observation hook, observation-only: when
// Enhance.SectorLinkage is on it records today's leaders into e.sectorLeaders, which is
// written-but-never-read and FindLinkageCandidates has zero production callers; the switch has
// no Web UI surface (config key enhance.sector_linkage_enabled, off by default), so enabling it
// changes no trading output. Do not rely on it before candidates feed trading intent.
func (e *Engine) sectorLinkageObserve(pool []data.LimitUpStock) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.SectorLinkage }) || len(pool) == 0 {
		return
	}
	leaders := e.SectorLinkageLeaders(pool)
	var strong []sector_agent.LinkageLeader
	for _, ld := range leaders {
		if sector_agent.IsLeader(ld) {
			strong = append(strong, ld)
		}
	}
	if len(strong) == 0 {
		return
	}
	e.mu.Lock()
	e.sectorLeaders = strong
	e.mu.Unlock()
	log.Printf("[engine] §P2.2 板块联动观察：龙头 %d 只", len(strong))
	for i := 0; i < len(strong) && i < 5; i++ {
		log.Printf("[engine] §P2.2 龙头[%d] %s(%s) %s 封单比%.1f%% 连板%d",
			i, strong[i].Name, strong[i].Code, strong[i].Sector, strong[i].SealRatio, strong[i].BoardHeight)
	}
}

// tConfig 取本引擎的账号级 TConfig（§W-09：给"引擎级"的开关读数用，例如行情门总开关）。
//
// **只用于引擎级读数**，逐账号的执行参数一律走 `tParamsFor`（那边每个成员各自解析，
// 共享引擎下不会拿主成员的配置去给别人做 T，见 §W-03 的同源纪律）。共享引擎取主成员，
// 因为行情门是"这一台引擎跑的市场状态"，不是某个账号的偏好。
// English: account-level TConfig for engine-scoped reads (e.g. the regime gate master switch).
func (e *Engine) tConfig() config.TConfig {
	return e.sizingConfigFor(e.liveOwner()).T
}

// tRegimeGateEnabled T 行情门总开关（§W-09，默认 true）。
// 单独一个访问器而不是让调用方写 `e.tConfig().TRegimeGateEnabledOf()`：后者是**指针方法**，
// 而 tConfig() 返回值 ⇒ Go 会直接编译不过（"cannot call pointer method on config.TConfig"），
// 到那时最容易的"修法"是把它改成取地址再调，于是共享引擎的临时副本语义就悄悄变了。
func (e *Engine) tRegimeGateEnabled() bool {
	tc := e.tConfig()
	return tc.TRegimeGateEnabledOf()
}

// MarketStateObserve 市场状态机观察（§P2.3）：Enhance.MarketState 开启时按快照更新状态机的
// 牛/震荡/熊判定与仓位档位。喂入数据由调用方（主循环已有涨停池/连板/炸板等）装配。
// 返回当前状态与仓位档位上限。
//
// **§W-09 改动（行为分叉，务必看清）**：本函数现在有**两个**启用条件——
// `enhance.market_state_enabled`（定权用）与 `t.regime_gate_enabled`（T 行情门用，默认 true）。
// 任一为真都照跑 tracker，但**写回的目标字段不同**：
//   - `lastMarketState/lastMaxPosPct` 只在 enhance 开关为真时写（关闭时照旧清零，F2 不展示徽标）；
//   - `lastTMarketState/At/Votes/Total` 只要 tracker 跑过就写（T 门默认开，必须有自己的读数）。
//
// 分两个字段而不是共用一个，是为了让"给 T 开行情门"不会连带把全账户仓位打七折——见字段处注释。
// English: two enable conditions now (sizing switch vs T gate). Either runs the tracker, but results
// are written back to **different** fields so the T gate never leaks into position sizing.
func (e *Engine) MarketStateObserve(limitUpCount, ladderHeight int, breakRate, upRatio, ma20Slope, ma60Slope float64) (research.MarketState, float64) {
	stateOn := e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.MarketState })
	tRegimeOn := e.tRegimeGateEnabled()
	if !stateOn && !tRegimeOn {
		e.mu.Lock()
		e.lastMarketState, e.lastMaxPosPct = "", 0 // 状态机关闭：清缓存，F2 不展示状态徽标
		e.lastTMarketState, e.lastTMarketStateAt = "", time.Time{}
		e.mu.Unlock()
		return research.StateRange, 0
	}
	e.mu.Lock()
	if e.marketTracker == nil {
		e.marketTracker = research.NewStateTracker(research.StateConfig{})
	}
	tracker := e.marketTracker
	e.mu.Unlock()
	// §BUG-STATE：把**当日指数涨跌幅**作为第六票喂进状态机（此前状态机没有任何"当日价格"输入，
	// 于是"大盘急杀"在研判里不可见）。同时取研判质量（有效票/总票）供日志与安全阀。
	idxPct, _, _ := e.indexChangePctNow(time.Now())
	st := tracker.Observe(research.StateSnapshot{
		LimitUpCount:   limitUpCount,
		LadderHeight:   ladderHeight,
		BreakRate:      breakRate,
		UpRatio:        upRatio,
		IndexMA20Slope: ma20Slope,
		IndexMA60Slope: ma60Slope,
		IndexChangePct: idxPct,
	}, time.Now())
	cap := tracker.MaxPosPct()
	present, total := tracker.Quality()
	// §W-09：四个字段一次写完（同一个锁内），避免"状态与时间戳跨两次加锁"读出中间态。
	// 时间戳是 T 门的新鲜度门唯一依据（regimeBlock/accelReason 共用 tRegimeStale），
	// 少了它 T 门会拿几小时前的读数去关掉今天的 T。
	e.mu.Lock()
	e.lastStateVotes, e.lastStateVotesTotal = present, total
	e.lastTMarketState, e.lastTMarketStateAt = string(st), time.Now()
	e.lastTStateVotes, e.lastTStateVotesTotal = present, total
	if stateOn {
		e.lastMarketState, e.lastMaxPosPct = string(st), cap
	} else {
		// enhance 开关关闭但 T 门开着：定权字段保持清零（不清会让全账户仓位变七折）。
		e.lastMarketState, e.lastMaxPosPct = "", 0
	}
	e.mu.Unlock()
	// 质量必须一起打：2026-10-27 的教训是"结论看起来正常、其实是 2/6 票得出的"。
	if st != research.StateRange || present < total {
		log.Printf("[engine] §P2.3 市场状态=%s 仓位档=%.0f%% 研判质量=%d/%d 票（涨停%d 连板%d 炸板率%.0f%% 上涨占比%.0f%% MA20=%.4f MA60=%.4f 指数涨跌=%.2f%%）",
			st, cap*100, present, total, limitUpCount, ladderHeight, breakRate, upRatio, ma20Slope, ma60Slope, idxPct)
	}
	return st, cap
}

// tRegimeNow T 行情门的读数快照（§W-09）。返回状态串、读数时刻、研判票数。
//
// **只读 T 专属字段**（lastTMarketState*），绝不读 lastMarketState——那是定权的读数，
// 读它就等于把 `enhance.market_state_enabled` 这个全局开关重新绑回 T 门上，
// 于是"T 行情门默认开"又会变成"默认关"。见字段处注释与门禁 #27。
//
// 不复用 MarketEnvSnapshot：它返回 5 个值，取一个要解构 4 个弃用值，后人加字段时
// 最容易把顺序写反（本仓已经有过 EmotionPhase/MarketState 位置写反的历史）。
// English: T-gate reading snapshot; reads the T-only fields and never the sizing ones.
func (e *Engine) tRegimeNow() (state string, at time.Time, votes, votesTotal int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastTMarketState, e.lastTMarketStateAt, e.lastTStateVotes, e.lastTStateVotesTotal
}

// MarketEnvSnapshot 返回市场环境条（F2）所需的最近一轮快照：情绪相位 + 市场状态（关=空串）+ 仓位档
// + 风险档（空/Yellow/Red）+ 触发原因。纯读缓存加锁快照，不触发取数。
// English: returns the latest environment snapshot for the F2 status bar — emotion phase, market state
// (empty when the machine is off), position cap, risk tier (empty/Yellow/Red), and trigger reasons —
// read from cache under lock (no fetch).
func (e *Engine) MarketEnvSnapshot() (emotion, marketState string, maxPosPct float64, riskTier string, riskReasons []string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastEmotionPhase, e.lastMarketState, e.lastMaxPosPct, e.lastRiskTier, e.lastRiskReasons
}

// ── §DYN-SIZE 市场环境快照装配 ────────────────────────────────────────────────────

// SetAccountSizingProbe §DYN-SIZE：**替换**账户级读数探针（回看窗止损次数 / 权益回撤 / 总仓位占比）。
//
// 这是**覆盖缝**，不是唯一接线点：未调用时 `resolveAccountProbe` 会在实盘账本可用
// （`SetQMT` 注入过 `realStore`）时自动使用内置实现 `accountSizingProbe`（P6 起接通）。
// 两者都缺席（纯内存引擎 / 无实盘库）时 AccountState 保持零值 → 总仓位上限与权益回撤两个上限
// 因子**弃权**，连续止损熔断也不触发（WindowStopLosses=0 < 阈值）——即"没有账本就不假装有约束"。
// English: an override seam, not the only wiring point. When never called, resolveAccountProbe falls
// back to the built-in probe once a live book is available (wired by SetQMT since P6). With neither,
// AccountState stays zero and every account-level factor abstains — no ledger, no pretend constraints.
func (e *Engine) SetAccountSizingProbe(fn func(userID string) (stopLosses int, drawdown float64, totalPosPct float64, ok bool)) {
	e.mu.Lock()
	e.accountProbeFn = fn
	e.mu.Unlock()
}

// currentRegime §DYN-SIZE：返回本轮市场环境快照（3s 短 TTL，live/paper 策略装配共享同一份）。
// 主循环与 5s 循环在同一轮内多次装配策略时不会重复拉指数/宏观。
// English: this round's regime snapshot with a 3s TTL, shared by the live/paper policy snapshots.
func (e *Engine) currentRegime() signalctl.Regime {
	now := time.Now()
	e.mu.RLock()
	r := e.lastRegime
	fresh := !r.AsOf.IsZero() && now.Sub(r.AsOf) < 3*time.Second
	e.mu.RUnlock()
	if fresh {
		return r
	}
	r = e.assembleRegime(now)
	e.mu.Lock()
	e.lastRegime = r
	e.mu.Unlock()
	return r
}

// assembleRegime §DYN-SIZE：装配市场环境快照（每轮一次；昂贵读数走日级/短 TTL 缓存）。
// 任一读数不可得时保持零值/NaN（=弃权），绝不伪造成中性。
// English: assembles the regime snapshot once per round; expensive reads are cached; any missing
// reading stays zero/NaN (abstain) rather than a fabricated neutral.
func (e *Engine) assembleRegime(now time.Time) signalctl.Regime {
	// 1. 引擎缓存的状态机读数（主循环每轮刷新）。
	// §DEADLOCK-20261116：本临界区内**禁止**调用会再次拿 e.mu 的方法（emotionConfigured/
	// enhanceFlag 内部各自 RLock）。Go RWMutex 语义下，递归读者一旦撞上 writer-pending
	//（打分循环每 5s 的 SignalCtl 写锁就是常驻写者）即全引擎死锁：写者等外层读者、
	// 外层读者卡在嵌套 RLock 上放不掉、后续所有读者排队。2026-11-16 09:27 现网实录，
	// SIGQUIT 堆栈锤实（读者停在本函数锁内 e.enhanceFlag，写者等 e.mu 写锁 53 分钟）。
	// 故三个开关读数改为解锁后求值；combat 指针锁内快照、锁外解引用。
	// English: NEVER call e.mu-reacquiring helpers inside this critical section — a recursive
	// reader hitting writer-pending deadlocks the whole engine (verified in production on
	// 2026-11-16 via SIGQUIT dump). Evaluate the three toggles after RUnlock.
	e.mu.RLock()
	combat := e.combatAgent
	r := signalctl.Regime{
		AsOf:           now,
		EmotionPhase:   e.lastEmotionPhase,
		MarketState:    e.lastMarketState,
		MaxPosPct:      e.lastMaxPosPct,
		RiskTier:       e.lastRiskTier,
		BreadthUpRatio: e.lastUpRatio,
		// §DYN-SIZE v4（§1.4 关键输入缺失判定）：把"这一维是 owner 关掉的"与"这一维该有读数却没拿到"
		// 分开告诉 signalctl——只有后者才把目标仓位封顶半仓，否则关掉状态机就等于永久半仓。
		// English: distinguishes a deliberately disabled dimension from a blind spot; only the latter
		// caps the target position at 0.50.
	}
	if len(e.lastRiskReasons) > 0 {
		r.RiskReasons = append([]string(nil), e.lastRiskReasons...)
	}
	e.mu.RUnlock()
	// §REGIME-SEED（见字段处注释）：异步流水线还没跑完（或刚重启）时，用**当天**的风险档
	// 快照把这两个维度补上。只在对应维为空时补，绝不覆盖主循环刚算出来的新值。
	// English: seed the two sizing dimensions from today's persisted risk-tier row when the async
	// pipeline has not produced them yet; never overwrite a value the main loop just computed.
	e.applyRegimeSeeds(&r, now)
	r.EmotionEnabled = e.emotionConfigured()
	r.MarketStateEnabled = e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.MarketState })
	// §N6-RISK：Red 硬拦只由应急开关触发；默认走 tier_scales.Red 权重收束。
	r.RedBlockNewBuy = combat != nil && combat.RedBlockNewBuyOn()

	// 2~4. 指数 / 宏观 / 节前（各带缓存）——这三类读数与账号无关，全局缓存即可。
	// 账号级的定权配置与账本读数由 regimeForAccount 叠加（paper 通道是逐账号的）。
	e.fillIndexReadings(&r, now)
	// §FLOW-FACTOR-DAILY：当日资金流/量比读数（lazy seed + 按日缓存；缺值 NaN 弃权）。
	e.fillFlowReadings(&r, now)
	e.fillMacroEvents(&r, now)
	e.fillHoliday(&r, now)
	return r
}

// applyRegimeSeeds 把当日风险档快照里的两维读数补进 r 的**空字段**（§REGIME-SEED）。
//
// 为什么单独抽出来：这条腿有**两个**调用点——assembleRegime（新装配）与 regimeForAccount
// （overlayDynamicRegime 之后）。后者不是重复劳动：overlay 无条件用 last* 覆盖动态字段，
// 而 last* 在异步流水线跑完前是空串，会把种子又抹掉（现网 14:01:42 打种子、14:01:43 仍报盲区）。
// 只补空、绝不覆盖已有值；种子本身按日缓存，调用再密也只查一次库。
// English: fills only the EMPTY dimensions from today's seeded risk-tier reading; must run
// after the dynamic overlay or the overlay would wipe the seed right back to empty.
func (e *Engine) applyRegimeSeeds(r *signalctl.Regime, now time.Time) {
	if r == nil {
		return
	}
	if r.EmotionPhase != "" && r.MarketState != "" {
		return
	}
	seedEmo, seedState := e.todayRegimeSeed(now)
	if r.EmotionPhase == "" {
		r.EmotionPhase = seedEmo
	}
	if r.MarketState == "" {
		r.MarketState = seedState
	}
}

// todayRegimeSeed 当天风险档快照里已有的情绪相位/市场状态（§REGIME-SEED，只读一次/日）。
//
// 为什么需要：`lastEmotionPhase` / `lastMarketState` 的唯一写入点在异步 `Run` 流水线，
// 而 5s 打分循环不等它——重启后的头几分钟、或上游超时把某一轮拖到十几分钟时，
// 定权读到的是空串 + "这一维配置说启用"，于是被判成数据盲区（目标封顶 50%、当天不做 T）。
// 现网 2026-11-19 实测：13:41 重启后 250+ 条决策 MS=0.5，而当天 `market_risk_daily`
// 那行写着 情绪=高潮 / 状态=range —— 读数其实在库里，只是没人去拿。
//
// 边界（三条，都不许放宽）：
//  1. **只认当天**：跨日行绝不当种子（昨天的情绪不该给今天定权）；
//  2. 只补空，不覆盖（调用方判空后再填）；
//  3. 读失败/没有行 ⇒ 保持空，仍然按盲区走（假数据比盲区更贵）。
//
// English: one-read-per-day seed of the two sizing dimensions from today's risk-tier row.
func (e *Engine) todayRegimeSeed(now time.Time) (string, string) {
	day := data.TradingDayDate(now)
	e.mu.RLock()
	if e.regimeSeedDay == day {
		emo, st := e.regimeSeedEmotion, e.regimeSeedState
		e.mu.RUnlock()
		return emo, st
	}
	store := e.d1Store
	e.mu.RUnlock()
	if store == nil {
		// 没接研究库的引擎（纸面/影子档）读不到快照：缓存一个空结果，避免每 3s 空转。
		e.mu.Lock()
		e.regimeSeedDay, e.regimeSeedEmotion, e.regimeSeedState = day, "", ""
		e.mu.Unlock()
		return "", ""
	}
	emo, st := "", ""
	rows, err := store.ListMarketRiskDaily(day, day)
	if err != nil {
		log.Printf("[engine] §REGIME-SEED 读取当日风险档失败（按盲区处理，不伪造）day=%s: %v", day, err)
	}
	for _, row := range rows {
		if row.TradeDate != day {
			continue // 兜底：区间查询理论上不会带出别的日子，真带出来也一律拒收
		}
		if row.Emotion != "" {
			emo = row.Emotion
		}
		if row.MarketState != "" {
			st = row.MarketState
		}
	}
	e.mu.Lock()
	e.regimeSeedDay, e.regimeSeedEmotion, e.regimeSeedState = day, emo, st
	e.mu.Unlock()
	if emo != "" || st != "" {
		log.Printf("[engine] §REGIME-SEED 用当日风险档快照补定权读数：情绪=%q 状态=%q day=%s（异步流水线跑完前的空窗，不是新读数）",
			emo, st, day)
	}
	return emo, st
}

// regimeForAccount §DYN-SIZE：在市场环境快照（全局缓存）之上叠加**账号级**读数——
// 定权配置（该账号 Rules.Sizing）与账户账本（回看窗止损次数 / 权益回撤 / 总仓位占比）。
// English: overlays the per-account readings (sizing config + account ledger) on the cached,
// account-independent market regime.
func (e *Engine) regimeForAccount(uid string) signalctl.Regime {
	if uid == "" {
		uid = e.liveOwner()
	}
	r := e.currentRegime()
	// §A1（2026-10-22）：3 秒缓存只保留静态/昂贵读数；动态字段每次按最新 last* 覆盖，
	// 避免主循环更新后 dispatch 仍复用缓存里的旧情绪/风险档。
	// English: §A1 — the 3s cache keeps only static/expensive readings; dynamic fields are
	// overlaid from the latest last* on every call so dispatch never reuses stale risk state.
	e.overlayDynamicRegime(&r)
	// §REGIME-SEED 第二处（必须）：overlayDynamicRegime 无条件用 last* 覆盖动态字段，
	// 而 last* 在异步流水线跑完前是空串 ⇒ 它会把 assembleRegime 刚补上的种子又抹掉。
	// 现网实测（2026-11-19 14:01:42/43）：种子日志打了，紧接着仍报 dims 缺两维。
	e.applyRegimeSeeds(&r, time.Now())
	r.SizeCfg = e.sizingConfigFor(uid)
	// §DYN-SIZE P5：两态止损偏移（只取市场态腿——逐持仓的个股/N形/做空豁免在 CheckPositionAlerts
	// 侧各自判定；这里回答的是"今天新开仓的止损线会被放宽多少"，供风险预算守恒缩仓）。
	offs := combat_agent.ComputeStopOffsets(combat_agent.StopOffsetInput{
		IndexChangePct:   r.IndexChangePct,
		IndexTrendBroken: r.IndexTrendBroken,
		StockChangePct:   math.NaN(), // 新开仓无个股语境 → 不做独立崩坏判定
	}, r.SizeCfg)
	r.StopLossOffsetPct = offs.SL
	r.BaseStopLossPct = e.disciplineStopLossPct(uid)
	if probe := e.resolveAccountProbe(); probe != nil {
		if sl, dd, tp, ok := probe(uid); ok {
			r.Account = signalctl.AccountState{WindowStopLosses: sl, EquityDrawdown: dd, TotalPosPct: tp}
		}
	}
	return r
}

// overlayDynamicRegime §A1 把主循环最新刷新的动态风险字段覆盖到快照上。
// 只覆盖“每轮会变”的字段；指数/宏观/节前等昂贵读数保持 currentRegime 缓存值不动。
// 一次 RLock 读齐，RedBlockNewBuy 每轮重读 agent（应急开关可能盘中翻转）。
// English: §A1 overlays the per-round dynamic risk fields onto the snapshot; expensive
// index/macro/holiday readings keep their cached values. One RLock for all dynamic fields;
// the Red emergency switch is re-read from the agent every round.
func (e *Engine) overlayDynamicRegime(r *signalctl.Regime) {
	if r == nil {
		return
	}
	e.mu.RLock()
	r.EmotionPhase = e.lastEmotionPhase
	r.MarketState = e.lastMarketState
	r.MaxPosPct = e.lastMaxPosPct
	r.RiskTier = e.lastRiskTier
	r.BreadthUpRatio = e.lastUpRatio
	if len(e.lastRiskReasons) > 0 {
		r.RiskReasons = append([]string(nil), e.lastRiskReasons...)
	} else {
		r.RiskReasons = nil
	}
	agent := e.combatAgent
	e.mu.RUnlock()
	r.RedBlockNewBuy = agent != nil && agent.RedBlockNewBuyOn()
}

// resolveAccountProbe §DYN-SIZE P6：取账户级读数探针。
//
// 优先级：**显式注入优先**（`SetAccountSizingProbe`，测试/宿主可替换），否则在实盘账本可用时
// 回落到内置实现 `accountSizingProbe`。这样"有没有账本"由引擎自己判断，宿主无需记得接线；
// 而显式注入永远是最高优先级，任何调用顺序都不会把测试缝顶掉。
// English: §DYN-SIZE P6 — resolves the account-reading probe: an explicit injection always wins,
// otherwise the built-in probe is used when the live book is available. Wiring the default here
// (instead of at the host) means "no ledger → abstain" is decided by the engine itself.
func (e *Engine) resolveAccountProbe() func(userID string) (int, float64, float64, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.accountProbeFn != nil {
		return e.accountProbeFn
	}
	if e.realStore != nil {
		return e.accountSizingProbe
	}
	return nil
}

// accountSizingProbe §DYN-SIZE P6 内置账户级读数探针：回看窗止损次数 / 权益回撤 / 总仓位占比。
//
// 回看窗：`stoploss_guard_window_days`（交易日）折算成自然日跨度（跨周末/长假不能按自然日硬算）。
// 回撤窗：独立取 `equityDrawdownLookbackDays` 交易日——回撤是"从高位下来的距离"，与"最近几次
// 止损"不是同一个时间尺度，复用止损窗会让回撤永远读不出（默认窗只有 1 个交易日）。
//
// ok=false 仅在**无实盘账本**时返回（整组弃权）；三个读数各自缺失时保持零值，由 signalctl 侧
// 逐因子弃权。任何查询失败都只影响它自己那一个读数，绝不把整组拉黑。
// English: the built-in probe. The stop-loss window comes from stoploss_guard_window_days (trading
// days → holiday-aware calendar span); the drawdown window is its own constant because "distance
// from a high" and "recent stop-outs" are different time scales. ok=false only when there is no
// live book at all; each reading abstains on its own when its own data is missing.
func (e *Engine) accountSizingProbe(uid string) (int, float64, float64, bool) {
	e.mu.RLock()
	st := e.realStore
	cm := e.cfgMgr
	e.mu.RUnlock()
	if st == nil {
		return 0, 0, 0, false
	}
	if uid == "" {
		uid = e.liveOwner()
	}
	cfg := config.DefaultSizingConfig()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil {
			cfg = rules.Sizing.WithDefaults()
		}
	}
	// 止损回看窗（交易日 → 自然日跨度；日历未加载时 TradingDaySpan 退化为按自然日近似，
	// 最坏情况窗口略窄——窗口窄只会让熔断更难触发，属安全方向）。
	now := time.Now()
	compact := data.TradingDayDate(now) // YYYYMMDD：交易日历口径（TradingDaySpan 的入参格式）
	today := now.Format("2006-01-02")   // YYYY-MM-DD：账本口径（fills.traded_at / real_equity_daily.day）
	guardSpan := data.TradingDaySpan(compact, cfg.StoplossGuardWindowDays)
	if guardSpan < 1 {
		guardSpan = cfg.StoplossGuardWindowDays
	}
	sinceDay := now.AddDate(0, 0, -guardSpan).Format("2006-01-02")
	sl, _, tp, ok := st.AccountSizingReadings(uid, sinceDay, today)
	if !ok {
		return 0, 0, 0, false
	}
	// 权益回撤用**独立窗**（见函数头注释）：AccountSizingReadings 里的回撤读的是止损窗
	// （默认仅 1 个交易日），对"从高位下来的距离"这个语义过窄，故此处按回撤窗重读。
	ddSpan := data.TradingDaySpan(compact, equityDrawdownLookbackDays)
	if ddSpan < 1 {
		ddSpan = equityDrawdownLookbackDays
	}
	ddSince := now.AddDate(0, 0, -ddSpan).Format("2006-01-02")
	if v, got, err := st.EquityDrawdown(uid, ddSince, today); err == nil && got {
		return sl, v, tp, true
	}
	return sl, 0, tp, true
}

// recordDailyEquitySnapshot §DYN-SIZE P6：每个交易日把券商回报的账户权益落一个点
// （real_equity_daily），供账户权益回撤（MaxDrawdown）上限因子使用。
//
// 日级去重（同一天只写一次，写成功才置位）；无实盘账本 / 券商尚未回报（总资产<=0）时静默跳过
// ——不落伪零（store.RecordEquitySnapshot 也会再拒一次 <=0）。
// English: P6 — persists one equity point per trading day for the drawdown cap. Deduped per day
// (the guard is set only after a successful write); skipped silently without a live book or a
// broker-reported total asset, so no pseudo-zero ever enters the series.
func (e *Engine) recordDailyEquitySnapshot() {
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil {
		return
	}
	uid := e.liveOwner()
	if uid == "" {
		return
	}
	day := time.Now().Format("2006-01-02")
	e.mu.RLock()
	done := e.equitySnapDay == day
	e.mu.RUnlock()
	if done {
		return
	}
	acc, err := e.cashAccount(uid)
	if err != nil || acc.TotalAsset <= 0 {
		return // 券商未回报 → 本轮不落点（下一轮再试），绝不把"未知"写成 0
	}
	if err := st.RecordEquitySnapshot(uid, day, acc.TotalAsset); err != nil {
		log.Printf("[dynsize] 权益快照落库失败 user=%s day=%s: %v", uid, day, err)
		return
	}
	e.mu.Lock()
	e.equitySnapDay = day
	e.mu.Unlock()
}

// equityDrawdownLookbackDays 权益回撤的独立回看窗（交易日）。
// 取 60 个交易日（约一个季度）：短于此，"从高位下来"的读数会被单日噪声主导；
// 长于此，牛市早期的峰值会永久压制当前仓位。它不进配置——owner 需要的是"熔断该不该响"，
// 而不是又一个要调的旋钮；真需要改时改这个常量并留痕。
// English: the equity-drawdown lookback (trading days). 60 ≈ one quarter — shorter is noise-driven,
// longer lets an old peak suppress the position forever. Deliberately not configurable.
const equityDrawdownLookbackDays = 60

// disciplineStopLossPct 风险预算守恒的基准止损（该账号的纪律止损；<=0 时回退出厂默认）。
// 口径：实盘与模拟盘共用同一套纪律参数（config.Rules.Paper.Discipline 的注释已声明），
// 故这里只取一处，不做双通道分叉。
// English: the base stop for risk-budget conservation (the account's discipline stop, factory
// default as fallback). Live and paper share one discipline, so there is no per-channel split.
func (e *Engine) disciplineStopLossPct(uid string) float64 {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Paper.Discipline.StopLossPct > 0 {
			return rules.Paper.Discipline.StopLossPct
		}
	}
	return config.DefaultDisciplineConfig().StopLossPct
}

// disciplineTakeProfitPct 该账号的纪律止盈幅度%（反 T 否决门要算"现价距止盈线多远"）。
// §14.1（2026-12-10 取消固定止盈）：出厂默认已是 **0＝关闭**，此函数在未显式配置时返回 0 是
// 正确结果（调用侧 `if tpPct > 0` 才计入距离，见 intraday_t*.go）。否决门本身仍由止损腿撑住
// （`slPct <= 0 && tpPct <= 0` 才整体弃权，而 StopLossPct 出厂 7）。仅当账号显式配了正数止盈
// 才返回该值——**不要**为了"不让否决门虚设"把 0 抬回正数，那等于把止盈重新打开。
func (e *Engine) disciplineTakeProfitPct(uid string) float64 {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Paper.Discipline.TakeProfitPct > 0 {
			return rules.Paper.Discipline.TakeProfitPct
		}
	}
	return config.DefaultDisciplineConfig().TakeProfitPct
}

// sizingConfigFor 取该账号的定权配置（WithDefaults 补齐）；无配置管理器 → 出厂默认。
// English: the account's sizing config with defaults filled; factory default without a manager.
func (e *Engine) sizingConfigFor(uid string) config.SizingConfig {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		// §A0（2026-10-22）：账号级专用键 → 账号旧 sizing → 全局；旧 position 字段桥接与
		// NormalizeLegacyTotalPosPct 已收进 config.GetSizingConfigFor，引擎不再自行拼装，
		// 保证面板 GET 与引擎读的是同一份 effective 配置。
		// English: §A0 — the manager owns the whole fallback chain (dedicated key → account legacy
		// → global → legacy position bridge), so the panel and the engine read one effective value.
		sc, _ := cm.GetSizingConfigFor(uid)
		return sc
	}
	return config.DefaultSizingConfig()
}

// fillIndexReadings 填充大盘涨跌幅（30s 短 TTL）与趋势破位（日级缓存）。
// 无行情源/取数失败 → NaN/false 弃权，绝不编造。
// English: fills the index change (30s TTL) and trend-break flag (daily cache); failures abstain.
func (e *Engine) fillIndexReadings(r *signalctl.Regime, now time.Time) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	trendDay, trendBroken := e.idxTrendDay, e.idxTrendBroken
	quoteDay, quotePct, quoteAt := e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt
	market := e.marketAPI
	e.mu.RUnlock()

	// 趋势破位：日级缓存（日内不变）。
	if trendDay != today {
		trendBroken = false
		if market != nil {
			trendBroken = market.IndexTrendBroken()
		}
		e.mu.Lock()
		e.idxTrendDay, e.idxTrendBroken = today, trendBroken
		e.mu.Unlock()
	}
	r.IndexTrendBroken = trendBroken

	// 涨跌幅：30s 短 TTL（盘中会变，但不能每轮打上游）。
	if quoteDay == today && !quoteAt.IsZero() && now.Sub(quoteAt) < 30*time.Second {
		r.IndexChangePct, r.IndexChangeDay = quotePct, quoteDay
		return
	}
	_ = market
	pct, day2, stale := e.indexChangePctNow(now)
	if stale {
		// 陈旧回退要可见：否则"用 10 分钟前的指数"这件事只活在一行 debug 日志里。
		log.Printf("[engine] §BUG-INDEX 指数涨跌幅为 last-known-good（主链失败）：%.2f%%", pct)
	}
	r.IndexChangePct, r.IndexChangeDay = pct, day2
}

// fillFlowReadings §FLOW-FACTOR-DAILY 装配当日资金流/量比读数进 Regime（2026-11-19 方案 B）。
//
// 两块数据源互不覆盖（owner 裁决③"取数分两块，云端为主"）：
//   - 量比腿：云端东财指数日 K（上证 1.000001 主、沪深300 1.000300 兜底），当日累计额
//     按已流逝交易分钟折算全天 → 双比值 → 量态 → delta；盘中随累计量刷新，30s TTL 重取。
//   - 资金流腿（§FLOW-MONEY 云端实现，60s TTL）：大盘取东财 fflow（secid=1.000001）当日累计
//     主力净额 ÷ 当日成交额 → delta，写 flow_factor_daily 四列（UpsertFlowMoneyOnly，不盖量比三列）；
//     板块逐票——GetSectorList 的净流入/成交额 → 各板块 delta，写 sector_flow_daily + 内存缓存，
//     逐票按行业名经 Controller.SetSectorDeltaFn 注入 Signal.Meta。
//   - 任一块缺值 → 对应字段 NaN 弃权（四象限/blend/硬闸 fail-open，零行为变更）。
//
// fail-closed：指数日 K 取数失败、最后一根非北京今日（断更）、盘前（折算会放大 240 倍）、
// 历史不足 5 根——任一命中量比腿整体弃权，绝不拿全市场 SUM 兜底（方案 A 已作废）。
// English: assemble today's flow/volume readings; volume leg from index daily K (30s TTL), money-flow
// leg from the store row; NaN abstain on any failure.
func (e *Engine) fillFlowReadings(r *signalctl.Regime, now time.Time) {
	today := cntime.DayOf(now)
	row := &store.FlowFactorDailyRow{TradeDate: today}

	// §FLOW-MONEY 资金流腿：60s TTL 到期则取东财 fflow 实时值写库（大盘进 flow_factor_daily、
	// 板块进 sector_flow_daily+内存缓存），再读当日行。盘前/取数失败自动弃权。
	e.fillFlowMoney(now)

	// 资金流腿：读当日行（有则取四列；读失败不动，保持 NaN 弃权）。
	if e.d1Store != nil {
		if stored, err := e.d1Store.GetFlowFactorDaily(today); err == nil && stored != nil {
			row.MarketFlowPct, row.SectorFlowPct = stored.MarketFlowPct, stored.SectorFlowPct
			row.FlowMarketDelta, row.FlowSectorDelta = stored.FlowMarketDelta, stored.FlowSectorDelta
		}
	}

	// 量比腿：30s TTL 缓存（盘中当日累计额在变，不能同日一次）。
	e.flowFactorMu.RLock()
	cachedAt, cached := e.flowFactorAt, e.flowFactorVolRow
	e.flowFactorMu.RUnlock()
	// §ADAPTIVE-THROTTLE §3.6.1：缓存窗口改问 registry（Fast 档 15s / Slow 90s / Floor 180s），
	// 未观测过时回落 flowFactorTTL 常量（今天的行为）。
	if cached != nil && now.Sub(cachedAt) < e.flowFactorTTLNow() && cached.TradeDate == today {
		row.RYest, row.RMa5, row.VolSurgeDelta = cached.RYest, cached.RMa5, cached.VolSurgeDelta
		applyFlowRow(r, row, today)
		e.updateSidePolicy(now, r)
		return
	}

	vol := e.seedFlowVolume(now)
	e.flowFactorMu.Lock()
	e.flowFactorAt, e.flowFactorVolRow = now, vol
	e.flowFactorMu.Unlock()
	if vol != nil {
		row.RYest, row.RMa5, row.VolSurgeDelta = vol.RYest, vol.RMa5, vol.VolSurgeDelta
		// 只写量比三列，不碰资金流四列（两块独立更新，互不盖 NULL）。
		if e.d1Store != nil {
			if uerr := e.d1Store.UpsertFlowVolumeOnly(*vol); uerr != nil {
				log.Printf("[engine] §FLOW-FACTOR-DAILY 量比写库失败: %v", uerr)
			}
		}
	}
	// 两块都无有效读数时不装配既有量能/资金流字段，但侧策略仍须推进：
	// 指数缺口可能独立有效，且全部关键输入缺失时必须在本地 fail-closed，不能随早退静默。
	if row.RYest == nil && row.FlowMarketDelta == nil && row.FlowSectorDelta == nil {
		e.updateSidePolicy(now, r)
		return
	}
	applyFlowRow(r, row, today)
	e.updateSidePolicy(now, r)
}

// flowFactorTTL 量比腿盘中取数缓存 TTL（对齐 indexChangePctNow 的 30s 短 TTL）。
const flowFactorTTL = 30 * time.Second

// seedFlowVolume 从云端指数日 K 算当日盘中量比（方案 B 的 seed 本体）。
// 三源降级（东财 push2 → push2his 镜像 → 新浪指数日 K）由 IndexAmountSeries 内部完成，
// 每源内上证主/沪深300兜底；当日根（末尾）必须日期=北京今日才折算；
// 前面 5 根为完整历史日（必须早于今日）。任一条不满足 → nil（弃权）。
// 单位自洽：一条序列整体来自一个源（东财 amount 元 / 新浪 volume 股），量比是同源相对值；
// 绝不跨源混用、不碰实时腿量额。Source 标记实际来源供复盘诊断。
func (e *Engine) seedFlowVolume(now time.Time) *store.FlowFactorDailyRow {
	seriesFn := e.indexAmountSeriesFn
	if seriesFn == nil && e.marketAPI != nil {
		seriesFn = e.marketAPI.IndexAmountSeries
	}
	if seriesFn == nil {
		return nil
	}
	today := cntime.DayOf(now)
	series, label, err := seriesFn(6, today)
	// §ADAPTIVE-THROTTLE §3.6.1：量比腿的上游 scope（东财指数日K / 新浪兜底）只喂观测，
	// 不改这里任何判据。abstain（不足 6 根 / 末根断更 / 折算不可用）**不算上游故障**，不降档。
	if err != nil {
		e.throttleRegistry().Observe(quoteFactorScope, data.Outcome{Fail: true})
	} else {
		e.throttleRegistry().Observe(quoteFactorScope, data.Outcome{OK: true})
	}
	if err != nil || len(series) < 6 {
		return nil // 三源两指数都取不到/不足 6 根/末根断更：弃权
	}
	e.observeSideGapSeries(now, series, today)
	last := series[len(series)-1]
	if last.TradeDate != today {
		return nil // 断更（日 K 最后一根不是今日）→ 弃权，绝不拿旧额冒充当日
	}
	// 历史 5 根按降序（T-1 在前）：从倒数第二根往前取 5 根。
	hist := make([]float64, 5)
	for i := 0; i < 5; i++ {
		bar := series[len(series)-2-i]
		if bar.TradeDate >= today {
			return nil // 历史根混入当日 → 口径污染，弃权
		}
		hist[i] = bar.Amount
	}
	rYest, rMa5, ok := signalctl.VolRatiosIntraday(now, last.Amount, hist)
	if !ok {
		return nil
	}
	state := signalctl.VolStateOf(rYest, rMa5)
	delta := signalctl.VolSurgeDeltaOf(state)
	src := "index_"
	if label != "" {
		src += label + "_"
	}
	src += "intraday" // 如 index_em:000001.SH_intraday / index_sina:000300.SH_intraday
	return &store.FlowFactorDailyRow{
		TradeDate:     today,
		RYest:         &rYest,
		RMa5:          &rMa5,
		VolSurgeDelta: &delta,
		Source:        src,
	}
}

// amountSeriesFnOrDefault 量能序列取数缝兜底：注入缝优先，nil 且 marketAPI 在位时用真源。
// 测试注入桩时 marketAPI 为 nil 也安全（返回 nil，调用方按弃权处理）。
func (e *Engine) amountSeriesFnOrDefault() func(n int, today string) ([]data.IndexAmountDay, string, error) {
	if e.indexAmountSeriesFn != nil {
		return e.indexAmountSeriesFn
	}
	if e.marketAPI != nil {
		return e.marketAPI.IndexAmountSeries
	}
	return nil
}

// flowMoneyTTL 资金流腿盘中取数缓存 TTL（60s：fflow 分时与板块 clist 实时，无需更频）。
const flowMoneyTTL = 60 * time.Second

// sectorAggMinBoards 板块聚合写库的最小样本数（§FLOW-SECTOR-AGG）。
//
// 为什么要有它：`sector_flow_pct / flow_sector_delta` 是"全市场板块"的聚合读数，
// 但上游随时可能只回一小撮板块（中继抖动、分页半截）。拿 2 个板块的净额冒充全市场，
// 会让 blend 的板块项**看着有值而方向是假的**——比 NULL 弃权贵得多。
// 取 20 的依据：东财行业板块实测 496 个，20 是"连零头都不到"的量级，
// 正常一轮远远超过，只有残缺回包才会掉到线下。
const sectorAggMinBoards = 20

// aggregateSectorFlow 把一轮板块读数压成两列聚合量的**纯函数**（无 IO、无锁）：
//
//	sector_flow_pct   = 净流入合计 ÷ 成交额合计 × 100   （与 market_flow_pct 同形态，可直接对比）
//	flow_sector_delta = 各板块 delta 的**等权均值**并夹到 [-1,1]（"多数板块的强度"）
//
// 为什么 delta 不用同一个加权合计：合计口径与大盘腿高度重合（板块成分本就覆盖全市场），
// 那样两列只是同一条腿的两种写法；等权均值才带"板块之间强弱是否一致"的结构信息。
//
// 弃权条件（任一命中即返回两个 nil ⇒ 库里落 NULL，blend 缺项 renormalize）：
// 成交额合计 ≤0 / 样本 < sectorAggMinBoards / 结果为 NaN。绝不返回 0 冒充"中性"。
func aggregateSectorFlow(netSum, amtSum, deltaSum float64, n int) (pct, delta *float64) {
	if amtSum <= 0 || n < sectorAggMinBoards {
		return nil, nil
	}
	p := netSum / amtSum * 100
	d := deltaSum / float64(n)
	if d > 1 {
		d = 1
	} else if d < -1 {
		d = -1
	}
	if math.IsNaN(p) || math.IsNaN(d) {
		return nil, nil
	}
	return &p, &d
}

// fillFlowMoney §FLOW-MONEY 资金流腿刷新（2026-11-19 云端实现，owner 裁决：大盘+逐票板块，60s TTL）。
//
//   - 大盘：IndexMoneyFlowToday（fflow secid=1.000001 klt=1 末根=当日累计主力净额，元，**行日期必须
//     =北京今日**——盘前/断更弃权）÷ 当日成交额（IndexAmountSeries 末根，同日同口径）→ FlowPctToDelta
//     → UpsertFlowMoneyOnly（只写资金流四列，不盖量比三列）。
//   - 板块：GetSectorList（clist f62 净流入 + f6 成交额，东财自归一 f184 交叉校验）→ 逐板块
//     FlowPctToDelta → UpsertSectorFlowDaily 留痕 + 内存 map[name]delta 供逐票注入。
//   - 全链 fail-closed：任一取数失败/日期不符 → 对应腿本轮弃权（不写库不清缓存），零行为变更。
//
// English: refresh the money-flow legs on a 60s TTL — index flow into flow_factor_daily (global),
// sector flows into sector_flow_daily + an in-memory map for per-stock injection; abstain on any failure.
func (e *Engine) fillFlowMoney(now time.Time) {
	// §A7-6（owner 2026-12-02 裁决，2026-12-03 施工）：市场级资金流是**一份**，不是每引擎一份。
	// 只有持 market_side_policy 租约的引擎写库（N 账号各写一遍同值既浪费上游，也让"谁写的"
	// 无法回答）；跟随者只读根级快照。空窗由上层维持 NaN 弃权，绝不编数。
	flowWriter := e.sideHolder(now)
	e.mu.RLock()
	proxy := e.flowProxy
	nodes := e.flowNodes
	e.mu.RUnlock()
	// marketAPI、两条取数缝与中继全空才跳过（测试注入桩时 marketAPI 为 nil 也必须能跑）。
	if e.marketAPI == nil && e.indexMoneyFlowFn == nil && e.sectorListFn == nil && proxy == nil && nodes == nil && !e.cloudFlowSourceAvailable() {
		return
	}
	today := cntime.DayOf(now)
	e.flowMoneyMu.RLock()
	at, day := e.flowMoneyAt, e.flowMoneyDay
	phaseArmed, phaseBase := e.flowPhaseArmed, e.flowPhaseBase
	e.flowMoneyMu.RUnlock()
	// §A8-5 相位错开：**只影响首次取数起点**（1:N 时 N 个引擎不许在同一秒打同一接口）。
	// 稳态仍是 base TTL，单账号部署的刷新节奏一个字节都不变。
	if !phaseArmed {
		e.flowMoneyMu.Lock()
		if !e.flowPhaseArmed {
			e.flowPhaseArmed, e.flowPhaseBase = true, now
		}
		phaseBase = e.flowPhaseBase
		e.flowMoneyMu.Unlock()
	}
	// §ADAPTIVE-THROTTLE：TTL 优先问 registry（健康提速 / 异常降速），未观测过回落旧 level 常量。
	// 相位错开的上界随之收缩（Fast 档 TTL=30s ⇒ 上界 10s），见 flowPhaseMaxSecFor。
	ttlNow := e.flowTTL()
	if ph := flowPhaseOffset(e.primaryMember(), ttlNow); ph > 0 && at.IsZero() && now.Sub(phaseBase) < ph {
		return
	}
	// §A8-3 降频：连续整轮失败把 TTL 抬到 180s / 600s（兜底探测，绝不归零＝不停摆）。
	if day == today && now.Sub(at) < ttlNow {
		return
	}

	// ① 大盘腿：当日累计主力净额 ÷ 当日成交额（同日同口径，缺任一即弃权）。
	// 取数优先级：单测注入缝 → 盒子中继（资金路选 A）→ 直连东财。中继失败时**必须**
	// 落回直连腿：广州对东财的 RST 是间歇性的（同日 ulist.np 成功过一次），一次失败
	// 就整天弃权等于把间歇抖动放大成结构性缺数。
	moneyFlowFn := e.indexMoneyFlowFn
	if moneyFlowFn == nil {
		direct := func() (*data.FlowDay, error) {
			if e.marketAPI == nil {
				return nil, fmt.Errorf("no market api")
			}
			return e.marketAPI.IndexMoneyFlowToday()
		}
		switch {
		case nodes != nil && e.marketAPI != nil:
			moneyFlowFn = func() (*data.FlowDay, error) {
				fd, err := nodes.IndexMoneyFlowToday()
				if err == nil && fd != nil {
					return fd, nil
				}
				e.flowAlertOnce("flownodes|index", func() {
					log.Printf("[engine] §FLOW-MONEY 节点链大盘取数失败（落回直连腿）: %v", err)
				})
				return direct()
			}
		case nodes != nil:
			moneyFlowFn = nodes.IndexMoneyFlowToday
		case proxy != nil && e.marketAPI != nil:
			moneyFlowFn = func() (*data.FlowDay, error) {
				fd, err := proxy.IndexMoneyFlowToday()
				if err == nil && fd != nil {
					return fd, nil
				}
				e.flowAlertOnce("flowproxy|index", func() {
					log.Printf("[engine] §FLOW-MONEY 盒子中继大盘取数失败（落回直连腿）: %v", err)
				})
				return direct()
			}
		case proxy != nil:
			moneyFlowFn = proxy.IndexMoneyFlowToday
		default:
			moneyFlowFn = direct
		}
	}
	// §FLOW-INGEST-PUSH：测试注入缝仍最先命中；生产路径先查云端完成态快照，miss 才走 legacy。
	mktSrcCloud := false
	if e.indexMoneyFlowFn == nil && e.cloudFlowSourceAvailable() {
		legacyMarketFn := moneyFlowFn
		moneyFlowFn = func() (*data.FlowDay, error) {
			if fd, ok := e.cloudMarketFlow(now, today); ok {
				mktSrcCloud = true
				return fd, nil
			}
			mktSrcCloud = false
			return legacyMarketFn()
		}
	}
	var mktPct, mktDelta *float64
	mktSample := sideFlowSample{}
	mktOK := false
	if fd, err := moneyFlowFn(); err == nil && fd != nil {
		if len(fd.Date) < 10 || fd.Date[:10] != today {
			log.Printf("[engine] §FLOW-MONEY 大盘 fflow 日期非今日（%s），弃权", fd.Date)
		} else if amtFn := e.amountSeriesFnOrDefault(); amtFn != nil {
			if series, label, serr := amtFn(2, today); serr == nil && len(series) >= 2 && data.IndexAmountIsCNY(label) {
				amt := series[len(series)-1].Amount
				d := signalctl.FlowPctToDelta(fd.MainNet, amt)
				if !math.IsNaN(d) {
					pct := fd.MainNet / amt * 100
					mktPct, mktDelta = &pct, &d
					// Delta 必须在**构造时**就带上：observe 只从第三参重新赋值，
					// 而 sampleSideFlow 的大盘分支传的就是 mkt.Delta（同一个数，两处同源）。
					mktSample = sideFlowSample{Net: fd.MainNet, Amount: amt, Source: label, At: now, Delta: d}
					mktOK = true
				}
			}
		}
	}

	// §A8-4 同日 LKG：大盘腿本轮没拿到值时，允许用**年龄 ≤10 分钟**的最后成功值顶上。
	// 三条边界：① 超窗一律弃权（NaN，与今天逐字节一致）；② 必须打 source=lkg + market_stale；
	// ③ **不喂侧策略采样器**——侧策略要的是活读数，陈旧值混进 30 分钟桶会误导 13:00 的 latch
	//    （所以 mktOK 保持 false，只有写库/展示用的 mktPct/mktDelta 被填上）。
	freshMktOK := mktOK
	mktStale := false
	if !freshMktOK && e.flowLKGWithinAge(now, today) {
		e.flowMoneyMu.RLock()
		okLKG, pctL, dL := e.flowLKFMktOK, e.flowLKFMktPct, e.flowLKFMktDelta
		e.flowMoneyMu.RUnlock()
		if okLKG {
			p, d := pctL, dL
			mktPct, mktDelta = &p, &d
			mktStale = true
			e.markFlowMktLKG(now)
		}
	}
	if freshMktOK {
		if mktSrcCloud {
			e.markFlowMktFreshSrc("cloud")
		} else {
			e.markFlowMktFresh()
		}
	}

	// ② 板块腿：全市场行业板块净流入/成交额 → delta；单次遍历同时进内存缓存与留痕。
	// 无成交/无净流入读数的板块 → 弃权（不进缓存不写库）；写库失败只打日志不影响消费面（内存为准）。
	// 取数优先级同上：注入缝 → 盒子中继 → 直连东财（中继失败必须落回直连，理由同 ①）。
	sectorFn := e.sectorListFn
	if sectorFn == nil {
		directSectors := func() ([]data.SectorInfo, error) {
			if e.marketAPI == nil {
				return nil, fmt.Errorf("no market api")
			}
			// §A8-1：单飞 + 有界重试。N 个引擎同刻要同一份板块表时只打一次上游。
			return e.marketAPI.SectorListFlow()
		}
		switch {
		case nodes != nil && e.marketAPI != nil:
			sectorFn = func() ([]data.SectorInfo, error) {
				list, err := nodes.SectorList("")
				if err == nil && len(list) > 0 {
					return list, nil
				}
				e.flowAlertOnce("flownodes|sector", func() {
					log.Printf("[engine] §FLOW-MONEY 节点链板块列表失败（落回直连腿）: %v", err)
				})
				return directSectors()
			}
		case nodes != nil:
			sectorFn = func() ([]data.SectorInfo, error) { return nodes.SectorList("") }
		case proxy != nil && e.marketAPI != nil:
			sectorFn = func() ([]data.SectorInfo, error) {
				list, err := proxy.SectorList("")
				if err == nil && len(list) > 0 {
					return list, nil
				}
				e.flowAlertOnce("flowproxy|sector", func() {
					log.Printf("[engine] §FLOW-MONEY 盒子中继板块列表失败（落回直连腿）: %v", err)
				})
				return directSectors()
			}
		case proxy != nil:
			sectorFn = func() ([]data.SectorInfo, error) { return proxy.SectorList("") }
		default:
			sectorFn = directSectors
		}
	}
	if e.sectorListFn == nil && e.cloudFlowSourceAvailable() {
		legacySectorFn := sectorFn
		sectorFn = func() ([]data.SectorInfo, error) {
			if list, ok := e.cloudSectorFlow(now, today); ok {
				return list, nil
			}
			return legacySectorFn()
		}
	}
	secMap := map[string]float64{}
	// §FLOW-SECTOR-AGG（owner 2026-11-20「看能不能拿到」）：板块腿的两列聚合量。
	// netSum/amtSum 是**加权合计**（与大盘腿同形态，可直接对比）；
	// deltaSum/nDelta 是**各板块 delta 的等权均值**（"多数板块的强度"）。
	// 两者刻意不同口径：合计口径与大盘腿高度重合，等权均值才带结构信息。
	var netSum, amtSum, deltaSum float64
	var nDelta int
	if sectors, err := sectorFn(); err == nil && len(sectors) > 0 {
		for _, s := range sectors {
			if s.Name == "" || s.Turnover <= 0 || s.NetInflow == 0 {
				continue
			}
			d := signalctl.FlowPctToDelta(s.NetInflow, s.Turnover)
			if math.IsNaN(d) {
				continue
			}
			secMap[s.Name] = d
			netSum += s.NetInflow
			amtSum += s.Turnover
			deltaSum += d
			nDelta++
			if e.d1Store != nil && flowWriter {
				if uerr := e.d1Store.UpsertSectorFlowDaily(store.SectorFlowDailyRow{
					TradeDate: today, Sector: s.Name, NetInflow: s.NetInflow, Amount: s.Turnover, Delta: d,
				}); uerr != nil {
					log.Printf("[engine] §FLOW-MONEY 板块写库失败 %s: %v", s.Name, uerr)
				}
			}
		}
	}

	// 板块聚合 → flow_factor_daily 的 sector_flow_pct / flow_sector_delta。
	// 抽成纯函数（aggregateSectorFlow）以便离线验算；样本不足一律弃权（NULL）。
	secPct, secDelta := aggregateSectorFlow(netSum, amtSum, deltaSum, nDelta)

	// §SIDE-FLOW-FALLBACK 2026-11-27：只要本轮聚合有效，就把落库口径的板块合计
	// 记进侧策略缓存——与走哪条腿、写库是否成功无关。写库失败只打日志，别把缓存也弄丢。
	// 聚合无效（nBoards<20 / NaN）时**不许**写：那会用垃圾覆盖上一次的有效读数。
	if secPct != nil && finiteSideFloat(*secDelta) && finiteSideFloat(netSum) && finiteSideFloat(amtSum) {
		aggDelta := signalctl.FlowPctToDelta(netSum, amtSum)
		if finiteSideFloat(aggDelta) {
			e.sideMu.Lock()
			e.sideFlow.AggDelta, e.sideFlow.AggNet, e.sideFlow.AggAmount = aggDelta, netSum, amtSum
			e.sideFlow.AggAt = now
			e.sideMu.Unlock()
		}
	}

	// ③ 侧策略采样：**两条腿之后、单一调用点**（§SIDE-FLOW-PROXY 2026-11-26）。
	// 注意传的是 mktOK（新鲜态），LKG 值不喂采样器——侧策略要活读数。
	e.sampleSideFlow(now, mktSample, mktOK, netSum, amtSum, nDelta)

	// §A8-4：把本轮**新鲜**的成功值记进同日 LKG（失败轮不覆盖，否则 LKG 会被自己的失败洗掉）。
	e.storeFlowLKG(now, today, mktPct, mktDelta, secPct, secDelta)

	// 板块逐票 map 的保留策略：本轮没拿到时，≤flowLKGMaxAge 的旧表继续用（并标 lkg），
	// 超窗或跨日一律清空——"取不到就弃权"的既有语义只被"短窗内沿用"这一条放宽，且放宽有界。
	freshSecOK := nDelta > 0
	secStale := false
	if !freshSecOK && e.sectorMapWithinAge(now, today) {
		e.flowMoneyMu.RLock()
		okLKG, pctL, dL := e.flowLKFSecOK, e.flowLKFSecPct, e.flowLKFSecDelta
		e.flowMoneyMu.RUnlock()
		if okLKG {
			p, d := pctL, dL
			secPct, secDelta = &p, &d
			secStale = true
		}
	}

	// ④ 大盘 + 板块聚合写库（资金流四列专用写口；量比三列不受影响）。
	// 两条腿任一有值就写：板块拿到而大盘没拿到时，也要让板块腿留在账上（缺哪个就 NULL 哪个）。
	// §A8-4：用了 LKG 就必须在 source 上留痕（列面是现成的"读数来自哪"），不许静默旧值。
	if e.d1Store != nil && !flowWriter && (mktDelta != nil || secDelta != nil || len(secMap) > 0) {
		// 跟随者本轮有可写数据但按租约让出写库权——按**轮**计一次（不是按板块计），
		// 让"跳过了多少轮"可从 /api/status.flow 回答，而不是只从日志里数。
		e.flowWriterSkipped.Add(1)
	}
	if e.d1Store != nil && flowWriter && (mktDelta != nil || secDelta != nil) {
		// §ADAPTIVE-THROTTLE §5.5：写库最小间隔 15s（同一 day）。TTL 缩短只该加快取数，
		// 不该让 upsert 次数翻倍；内存值已是最新，读面不受影响。判据在写口第一行。
		if !e.flowWriteDue(now, today) {
			e.flowWriteSkipped.Add(1)
		} else if uerr := e.d1Store.UpsertFlowMoneyOnly(store.FlowFactorDailyRow{
			TradeDate: today, MarketFlowPct: mktPct, FlowMarketDelta: mktDelta,
			SectorFlowPct: secPct, FlowSectorDelta: secDelta,
			Source: flowMktSourceTag(mktStale || secStale),
		}); uerr != nil {
			log.Printf("[engine] §FLOW-MONEY 大盘/板块写库失败: %v", uerr)
		} else {
			e.markFlowWrite(now, today)
		}
	}

	// §A8-3：整轮成败驱动降频。判据是**两条腿都没拿到新鲜值**——只缺一条仍是可用态。
	e.noteFlowRound(freshMktOK || freshSecOK)

	e.flowMoneyMu.Lock()
	e.flowMoneyAt, e.flowMoneyDay = now, today
	if freshSecOK {
		e.sectorDeltaDay, e.sectorDeltaMap, e.sectorDeltaAt = today, secMap, now
	} else if !secStale {
		// 旧表已超窗：清空，让 sectorDeltaFor 明确弃权（不留"看着有值"的残表）。
		e.sectorDeltaDay, e.sectorDeltaMap, e.sectorDeltaAt = today, nil, time.Time{}
	}
	e.flowMoneyMu.Unlock()
}

// sectorDeltaFor 逐票板块 delta 解析（注入 Controller.sectorDeltaFn）：
//  1. **连接键优先取 `sector_map`**（生产者经盒子中继取的东财板块名，与 secMap 的键同源）；
//  2. 表里没有这只票（或当日表缺失）才退回 `industryFn`（东财直连 `f127`，广州对它被 RST，
//     所以生产环境这条兜底几乎总是空——保留它是为了"有直连的部署"零回归）。
//
// 为什么第一条必须存在：只用 industryFn 时，广州侧恒取不到名字 ⇒ 这条腿恒弃权，
// 而读数上没有任何报错（blend 静默 renormalize 到两项）。11-20 现场即是此形态。
// 任何一环缺失 → (0,false) 弃权（blend 缺项 renormalize，绝不猜 0）。
func (e *Engine) sectorDeltaFor(code string) (float64, bool) {
	if code == "" {
		return 0, false
	}
	now := time.Now()
	// 1) 连接键：今日 sector_map 优先（同一份表载体也在用，避免两条腿各算一版）。
	e.mu.RLock()
	sm := e.sectorMap
	e.mu.RUnlock()
	name := ""
	if sm != nil {
		if n, ok := sm.Lookup(code, cntime.DayCompactOf(now)); ok {
			name = n
		}
	}
	// 2) 兜底：东财直连的 f127（非空优先；未装配时 nil→marketAPI.GetStockIndustry）。
	if name == "" {
		industryFn := e.industryFn
		if industryFn == nil && e.marketAPI != nil {
			industryFn = e.marketAPI.GetStockIndustry
		}
		if industryFn != nil {
			name = industryFn(code)
		}
	}
	if name == "" {
		return 0, false
	}
	today := cntime.DayOf(now)
	e.flowMoneyMu.RLock()
	day, m := e.sectorDeltaDay, e.sectorDeltaMap
	e.flowMoneyMu.RUnlock()
	if day != today || m == nil {
		return 0, false
	}
	d, ok := m[name]
	if !ok || math.IsNaN(d) {
		return 0, false
	}
	return d, true
}

// prevTradingDay 返回 base（紧凑 YYYYMMDD）之前最近的交易日。
// ★ 不能写 data.AddTradingDays(base, -1)：那个函数只支持 n>=0（trade_time.go:375 的
//
//	`for added < n` 对负数一次都不进，直接原样返回 base），窗口会悄悄退化成"只认今天"。
//	这里用导出的 data.IsTradingDay 往回走，最多回看 15 个自然日（足够跨春节长假）。
//
// English: walk back to the previous trading day; AddTradingDays only supports n>=0.
func prevTradingDay(base string) string {
	t, err := time.ParseInLocation("20060102", base, cntime.Loc)
	if err != nil {
		return base
	}
	for i := 1; i <= 15; i++ {
		if d := t.AddDate(0, 0, -i); data.IsTradingDay(d) {
			return d.Format("20060102")
		}
	}
	return base
}

// quadrantObsFresh 观测日是否"今天或上一交易日"。
// 窄窗口是刻意的：更宽的窗口会让上周的退潮继续压今天的仓（§SIDE-FLOW 同族静默失效）。
// 两档都必须有：开盘后第一轮烘焙跑过 ⇒ day==base；第一轮之前/隔夜 ⇒ day==prevTradingDay(base)。
// English: fresh means today OR the previous trading day — a deliberate narrow window.
func quadrantObsFresh(day, base string) bool {
	return day != "" && (day == base || day == prevTradingDay(base))
}

// sectorStateSnapshot 板块四象限观测快照（观测日 + 板块→state）。
// ★ 必须读 e.realStore（live.db）——sector_quadrant_obs 由烘参脚本写进 live.db，
//
//	读错库（d1Store/researchDB=trading.db）会让板块因子对全体票 100% 弃权而读面看不出来。
//
// 缓存判据是"新鲜则一直用、陈旧则最多 60 秒重试一次"，不是"按 day 永久缓存"：
// 盘前 MAX(day) 还停在上一交易日，08:45 首轮烘焙会把它写成今天，永久缓存要等进程重启才看见。
// English: reads live.db; caches until stale then retries at most once a minute (never pins a stale day).
func (e *Engine) sectorStateSnapshot() (string, map[string]string) {
	if e.realStore == nil {
		return "", nil // 未装配 live.db：弃权（读面 sectors=0 可与"表里没这块"区分）
	}
	base := data.TradingDayDate(time.Now())
	e.flowMoneyMu.RLock()
	day, m, at := e.sectorStateDay, e.sectorStateMap, e.sectorStateAt
	e.flowMoneyMu.RUnlock()
	// 新鲜（今天/上一交易日）→ 直接用；其余情况 60 秒内读过就复用（限速，防每笔票打一次库）。
	// ★ 限速判据**不能**写成 `m != nil && (...)`：读库一直失败时 m 恒 nil，那会在每一笔票上重打库。
	if (m != nil && quadrantObsFresh(day, base)) || time.Since(at) < time.Minute {
		return day, m
	}
	d, rows, err := e.realStore.SectorQuadrantObsLatest()
	now := time.Now()
	if err != nil {
		// 读库失败：保留上次好值（可能是空），只推进重试时刻——失败也限速，且不把好表清掉。
		e.flowMoneyMu.Lock()
		e.sectorStateAt = now
		e.flowMoneyMu.Unlock()
		return day, m
	}
	by := make(map[string]string, len(rows))
	for _, o := range rows {
		if o.Sector == "" || o.State == "" {
			continue // 空板块名/空 state 都不猜（后者与"该板块没有观测行"同档）
		}
		by[o.Sector] = o.State
	}
	e.flowMoneyMu.Lock()
	e.sectorStateDay, e.sectorStateMap, e.sectorStateAt = d, by, now
	e.flowMoneyMu.Unlock()
	return d, by
}

// quadSectorCodeMap 象限腿的连接键：6 位码 → 板块名（live.db.sector_members，L2 优先、csrc 回落）。
//
// 为什么必须单独一份（§14.7 缺口 B，2026-12-09 实读）：`sector_members` 在同步源不可用时
// 回落证监会门类（`level='L2'` 但 `source='csrc'`，板块名 "C15酒、饮料和精制茶制造业"），
// 而 `sector_quadrant_obs.sector` 与 `params.sector_state` 的键**就是这份名字**（烘参读同一条
// SELECT）。此前这里走 `data.SectorMapCache`（东财名 "黄金/饲料"）⇒ 两侧不同源，第 7 因子对
// 买入侧 100% 弃权，读面只有安静的"弃权"。资金流板块腿不能跟着换：它 join 的
// `sector_flow_daily.sector` 是东财名。
//
// 缓存：5 分钟 TTL（sector_members 一天由同步腿写一次，读 5.5 千行是毫秒级；按 day 永久缓存
// 会让 08:20 的同步在当天剩余时间里不可见）。失败同样推进 at：读不到时每 5 分钟才重试一次，
// 不在每笔票上重打库。
// English: the quadrant leg's join key from sector_members (L2 before the CSRC fallback), 5-minute TTL.
func (e *Engine) quadSectorCodeMap() map[string]string {
	if e.realStore == nil {
		return nil // 未装配 live.db：弃权（与"表里没这只票"分档）
	}
	e.flowMoneyMu.RLock()
	m, at := e.quadSectorMap, e.quadSectorAt
	e.flowMoneyMu.RUnlock()
	if m != nil && time.Since(at) < 5*time.Minute {
		return m
	}
	nm, err := e.realStore.SectorCodeMap()
	now := time.Now()
	e.flowMoneyMu.Lock()
	e.quadSectorAt = now
	if err == nil {
		e.quadSectorMap = nm
	}
	e.flowMoneyMu.Unlock()
	if err != nil {
		return m // 保留上次好值（可能是空），失败不清表
	}
	return nm
}

// sectorQuadrantDeltaFor code -> 板块四象限 delta。
// 四段任一不成立即弃权（返回 ok=false）：连接键 / 板块名 / 象限观测 / 观测新鲜度。
// 绝不返回 (0,true) 冒充中性 —— 那是把"不知道"写成"板块横盘"（sectorDeltaFor:8259 同款边界）。
// English: four gates, any failure abstains; never returns (0,true) to fake neutrality.
func (e *Engine) sectorQuadrantDeltaFor(code string) (float64, bool) {
	if code == "" {
		return 0, false
	}
	now := time.Now()
	// 1) 连接键：**象限腿单独一份**（sector_members，与 sector_state 同源）。
	//    先查 csrc/东财同源的这份；缺了才回落日烘的东财 sector_map（source='em' 时两者同名，
	//    回落等价；csrc 回落态下那份查不到就弃权，正是要的行为）。
	name := ""
	if cm := e.quadSectorCodeMap(); cm != nil {
		name = cm[pureTsCode(code)]
	}
	if name == "" {
		e.mu.RLock()
		sm := e.sectorMap
		e.mu.RUnlock()
		if sm != nil {
			// §KLINE-ASOF 同族（2026-12-12）：日期基准必须与观测新鲜度**同一口径**（TradingDayDate，
			// 周末/节假日回退到最近交易日）。此前这里用 cntime.DayCompactOf(now)（自然日不回退）：
			// 周六运行时会按 12-12 去查只在 12-11 烘过的 sector_map ⇒ 查不到 ⇒ 板块因子对全体票
			// 静默弃权，而读面只显示"没有板块读数"。生产者（pregen_sector_map_gz.py / 烘参脚本）
			// 写的是自然日；交易日两者相等，周末/节假日只有 TradingDayDate 才能命中最后一次产出。
			if n, ok := sm.Lookup(code, data.TradingDayDate(now)); ok {
				name = n
			}
		}
	}
	if name == "" {
		return 0, false // 刻意**不**落东财直连兜底：那条腿是给资金流用的，象限表只认日烘的表
	}
	// 2) 象限观测：观测日够新（今天/上一交易日）就一直用（不是滑动 TTL —— obs 一天只写一次）。
	//    obs.day 是**紧凑** YYYYMMDD，所以新鲜度基准也必须用紧凑形态。
	day, bySector := e.sectorStateSnapshot()
	base := data.TradingDayDate(now) // 紧凑 YYYYMMDD；周末/节假日自动回退（trade_time.go:364）
	if day == "" || !quadrantObsFresh(day, base) {
		return 0, false
	}
	st, ok := bySector[name]
	if !ok || st == "" {
		return 0, false // 表里有该板块但 state 为空串：同样不猜
	}
	return signalctl.SectorQuadrantDeltaOf(st) // 未知 state → (0,false)
}

// applyFlowRow 把一行日级读数填进 Regime；NULL→NaN（弃权口径与字段注释一致）。
func applyFlowRow(r *signalctl.Regime, row *store.FlowFactorDailyRow, today string) {
	r.FlowDay = today
	r.RYest, r.RMa5 = nn2n(row.RYest), nn2n(row.RMa5)
	r.FlowMarketDelta = nn2n(row.FlowMarketDelta)
	r.FlowSectorDelta = nn2n(row.FlowSectorDelta)
	r.VolSurgeDelta = nn2n(row.VolSurgeDelta)
}

// nn2n *float64→float64：nil（NULL 弃权）→ NaN；有值原样。English: NULL → NaN, else the value.
func nn2n(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

// indexChangePctNow 当日**上证指数**涨跌幅（30s 短 TTL + last-known-good）。
//
// §BUG-INDEX（2026-10-27）：旧实现走 GetRealtimeQuote("000001")——那是深市平安银行，不是指数；
// 而 "sh000001" 在个股三源里全是 no data。现在统一走 data.GetIndexLiveQuote（东财指数 secid）。
// 返回 NaN 只代表"连 LKG 都没有"（真·全断），短暂抖动一律用 LKG 并标 stale——单次取数失败
// 不该让全账户目标半仓、当天 T 全关。
// English: real SH-index change pct with 30s TTL and LKG; NaN means "no LKG either".
func (e *Engine) indexChangePctNow(now time.Time) (float64, string, bool) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	day, pct, at := e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt
	wasStale := e.idxQuoteStale
	market := e.marketAPI
	e.mu.RUnlock()
	if day == today && !at.IsZero() && now.Sub(at) < 30*time.Second {
		// 命中短窗时**如实带上这份是不是回退值**：旧实现一律报 false，于是"用 10 分钟前的
		// 陈旧点位"这件事在 30s 窗口内被洗成新鲜读数——§INDEX-BLIND 要的就是这个区分。
		// 注意这只是把陈旧说出来，回退窗口与覆盖语义一个字都没动（owner 裁决 2「LKG 不动」）。
		return pct, day, wasStale
	}
	np, stale, nsrc := math.NaN(), false, ""
	if market != nil {
		if q, err := market.GetIndexLiveQuote("000001"); err == nil && q != nil {
			np, stale, nsrc = q.ChangePct, q.Stale, q.Source
		}
	}
	e.mu.Lock()
	e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt = today, np, now
	e.idxQuoteSrc, e.idxQuoteStale = nsrc, stale
	e.mu.Unlock()
	return np, today, stale
}

// fillMacroEvents 填充宏观事件视图：影响期标记 + **交易日**前瞻距离。
// 距离必须按交易日算——跨周末/长假用自然日会把国庆 8 天算成 8 个"交易日"。
//
// §DYN-SIZE P4：**取数窗**同样按交易日折算（`macroLeadHorizon`），不再用定长 7 自然日——
// 5 个交易日跨一次长假是 ~14 个自然日，定长窗下节前那几天取不到任何事件，前瞻曲线形同虚设。
// English: fills macro event views with the impact-window flag and the trading-day lead distance;
// the fetch window itself is also derived from trading days (P4), not a fixed 7 natural days.
func (e *Engine) fillMacroEvents(r *signalctl.Regime, now time.Time) {
	horizon := macroLeadHorizon(now)
	e.logMacroLeadProbeOnce(now, horizon)
	events := combat_agent.ActiveMacroEventsWithin(now, horizon)
	if len(events) == 0 {
		return
	}
	today := data.TradingDayDate(now)
	views := make([]signalctl.MacroEventView, 0, len(events))
	for _, ev := range events {
		before := ev.Date.AddDate(0, 0, -ev.Duration)
		after := ev.Date.AddDate(0, 0, ev.Duration)
		v := signalctl.MacroEventView{
			Level:       ev.Level,
			Title:       ev.Title,
			Impact:      ev.Impact,
			InWindow:    now.After(before) && now.Before(after.AddDate(0, 0, 1)),
			DaysToEvent: data.TradingDaysUntil(today, ev.Date.Format("20060102")),
		}
		views = append(views, v)
	}
	r.MacroEvents = views
}

// macroLeadHorizonMinDays 日历可用时的前瞻窗自然日**下限**：等于改造前的定长 7 天——
// 精确折算只会把窗放大（跨长假），绝不会比旧口径更窄，不产生回归。
const macroLeadHorizonMinDays = 7

// macroLeadHorizonFallbackDays 日历**不可用**时的前瞻窗自然日兜底（21 天 = 中国最长连休
// 8~9 天 × 2 余量 + 5 个交易日）。取数窗放大不产生副作用（真正降权由 macroLeadFactor 按
// 交易日距离决定），故不可知时宁宽勿窄——窄了前瞻曲线在长假期前直接失效。
const macroLeadHorizonFallbackDays = 21

// macroLeadHorizon §DYN-SIZE P4：把"事件前 N 个交易日"折算成自然日取数窗。
//
// 为什么不能定长 7 自然日（改造前的口径）：5 个交易日在平常是 7 个自然日，跨一次国庆长假却是
// 15 个——节前那几天前瞻曲线取不到任何事件，"事件前 5 个交易日渐进收仓"形同虚设。
// 日历可用时按交易日精确折算（`data.TradingDaySpan`）；不可用时按最长连休宽松兜底。
// English: converts the trading-day lead into a natural-day fetch window; the old fixed 7 days
// misses events before a long holiday. Falls back generously when the calendar is unavailable.
func macroLeadHorizon(now time.Time) time.Duration {
	lead := config.DefaultSizingConfig().MacroLeadDays
	if !data.CalendarLoaded() {
		return macroLeadHorizonFallbackDays * 24 * time.Hour
	}
	span := data.TradingDaySpan(data.TradingDayDate(now), lead) + 1 // +1 覆盖"事件当日/次日"边界
	if span < macroLeadHorizonMinDays {
		span = macroLeadHorizonMinDays
	}
	return time.Duration(span) * 24 * time.Hour
}

// logMacroLeadProbeOnce §DYN-SIZE P4：每交易日一行"前瞻窗 + 交易日历未来覆盖"读数。
//
// 为什么必须打点：节前因子与前瞻窗折算都建立在"未来假期可知"之上，而 `RefreshTradingCalendar`
// **不外推 API 窗口外**。覆盖不到未来假期时，长假因子会静默退化成"只能识别周末"——这一行就是
// 让那次退化在日志里开口（方案 §7 附的"依赖外部数据的风险"）。
// English: §DYN-SIZE P4 — one line per trading day with the computed lead window and the calendar's
// future coverage. The holiday factor silently degrades to "weekends only" when coverage stops short,
// and this line is how that degradation becomes visible.
func (e *Engine) logMacroLeadProbeOnce(now time.Time, horizon time.Duration) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	done := e.macroLeadProbeDay == today
	e.mu.RUnlock()
	if done {
		return
	}
	e.mu.Lock()
	e.macroLeadProbeDay = today
	e.mu.Unlock()

	calMin, calMax, loaded := data.CalendarCoverage()
	// 覆盖判定：日历最大覆盖日是否已越过"前瞻窗末端"。末端按自然日近似（日志判据，不参与决策）。
	need := now.Add(horizon).Format("20060102")
	coverNote := "日历未加载（节前/前瞻窗按宽松兜底，长假因子只能识别周末）"
	if loaded {
		if calMax >= need {
			coverNote = "覆盖充足"
		} else {
			coverNote = fmt.Sprintf("覆盖不足（需到 %s，实际到 %s）——长假因子将退化为仅识别周末", need, calMax)
		}
	}
	// §DYN-SIZE P4 补强：节前因子对覆盖的要求与前瞻窗**不同**（它要看见"未来那段休市有多长"，
	// 需要 ≥15 自然日前向覆盖），故单列一个读数——两条需求不能用一个判据糊过去。
	fwd := data.CalendarForwardCoverageDays()
	fwdNote := "不可知"
	if fwd >= 0 {
		fwdNote = fmt.Sprintf("%d天", fwd)
	}
	log.Printf("[dynsize] 前瞻窗读数 日=%s 取数窗=%s 折算交易日=5 日历(加载=%v 窗口=%s~%s 前向=%s) %s",
		today, horizon, loaded, calMin, calMax, fwdNote, coverNote)
}

// fillHoliday 填充节前窗口读数（已加载时日级缓存；未加载则每轮重探，避免日历补载后仍弃权一天）。
// English: fills the pre-holiday window (cached per day once loaded; re-probed while unloaded so a
// mid-day calendar load is picked up).
func (e *Engine) fillHoliday(r *signalctl.Regime, now time.Time) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	day, p := e.holidayDay, e.holidayProbe
	e.mu.RUnlock()
	if day != today || !p.CalendarLoaded {
		p = data.ProbeHolidayWindow(now)
		if p.CalendarLoaded {
			e.mu.Lock()
			e.holidayDay, e.holidayProbe = today, p
			e.mu.Unlock()
		}
	}
	r.Holiday = signalctl.HolidayWindow{
		DaysToNextOpen: p.DaysToNextOpen,
		ClosedRun:      p.ClosedRun,
		PreHolidayN:    p.PreHolidayN,
		CalendarLoaded: p.CalendarLoaded,
	}
}

// regimeShadowReadout §DYN-SIZE P0 影子读数：每个交易日一行，打印快照各因子取值 +
// 本轮活跃买入集的合成缩放分布（min/中位/max + 拟降级数）。Enabled=false 时也照打——
// 这正是 P0 的价值：先拿到"改造前基线分布"，再决定是否真拨。
// English: §DYN-SIZE P0 shadow readout — one line per trading day with the snapshot's factor values
// and the buy-set scale distribution, logged even while disabled (the point of P0).
func (e *Engine) regimeShadowReadout(r signalctl.Regime, buys []combat_agent.Signal) {
	if len(buys) == 0 || r.SizeCfg.Floor <= 0 {
		return
	}
	today := data.TradingDayDate(time.Now())
	e.mu.RLock()
	done := e.regimeReadoutDay == today
	e.mu.RUnlock()
	if done {
		return
	}
	scales := make([]float64, 0, len(buys))
	downgrades := 0
	var sampleReasons []string
	for _, s := range buys {
		// §SECTOR-FACTOR §6.4 缺口 1：影子读数也要看见板块因子，否则 observe 期"接了等于没接"。
		// 取不到 delta 用 NaN（不是 0）——ComputeSizingWithSector 只在 !IsNaN 时注入，
		// 两开关全关时本行与改造前逐位相同（P0 基线不被污染）。
		// English: inject the sector delta into the shadow readout too; NaN = abstain, so with both
		// switches off this line is byte-identical to the old ComputeSizing call.
		d := math.NaN()
		if v, ok := e.sectorQuadrantDeltaFor(s.Code); ok {
			d = v
		}
		res := signalctl.ComputeSizingWithSector(r, s, d)
		if res.Downgrade {
			downgrades++
		}
		scales = append(scales, res.Scale)
		if len(res.Reasons) > len(sampleReasons) {
			sampleReasons = res.Reasons
		}
	}
	sort.Float64s(scales)
	lo, hi := scales[0], scales[len(scales)-1]
	med := scales[len(scales)/2]
	probeWired := e.resolveAccountProbe() != nil
	// §DYN-SIZE P2 卖出加权档位：与买入侧同源快照，一并打点（Enabled=false 时恒为 ""）。
	boost, boostReasons := signalctl.ComputeSellBoost(r)
	e.mu.Lock()
	e.regimeReadoutDay = today
	e.mu.Unlock()
	log.Printf("[dynsize] 影子读数 日=%s 活跃买入=%d 缩放min/中位/max=%.2f/%.2f/%.2f 拟降级=%d "+
		"情绪=%q 状态=%q 风险档=%q 大盘=%.2f%% 破位=%v 广度=%.2f 节前(加载=%v N=%d 休市=%d 距开市=%d) "+
		"宏观事件=%d 总仓位上限=%.2f 账户探针=%v 账本(止损%d次/回撤%.2f/仓位%.2f) 卖出加权=%q%v enabled=%v shadow=%v 样本因子=%v",
		today, len(buys), lo, med, hi, downgrades,
		r.EmotionPhase, r.MarketState, r.RiskTier, r.IndexChangePct, r.IndexTrendBroken, r.BreadthUpRatio,
		r.Holiday.CalendarLoaded, r.Holiday.PreHolidayN, r.Holiday.ClosedRun, r.Holiday.DaysToNextOpen,
		len(r.MacroEvents), r.SizeCfg.MaxTotalPositionPct, probeWired,
		r.Account.WindowStopLosses, r.Account.EquityDrawdown, r.Account.TotalPosPct,
		boost, boostReasons,
		r.SizeCfg.Enabled, r.SizeCfg.ShadowOn(), sampleReasons)
}

// riskPoolShadowReadout §C6 每日一次的跌停/炸板池影子读数。
// 只读 PoolLimitDown/PoolLimitBreak；任一路取不到就明确记“弃权”，绝不把取不到当 0 家。
// would-change 是粗映射（跌停≥50 家→Red、≥20 家→Yellow），仅作影子观察，不改实际风险档。
// English: §C6 once-per-day shadow readout of the limit-down / limit-break pools. Missing data is
// logged as an abstention, never treated as zero. would-change is a coarse observation only.
func (e *Engine) riskPoolShadowReadout() {
	e.mu.RLock()
	cm := e.cfgMgr
	dc := e.coordinator
	tier := e.lastRiskTier
	done := e.riskPoolReadoutDay == data.TradingDayDate(time.Now())
	e.mu.RUnlock()
	if cm == nil || dc == nil || done {
		return
	}
	if !cm.GetEnhanceConfig().RiskPoolShadowOn() {
		return
	}
	today := data.TradingDayDate(time.Now())
	down, dErr := dc.PoolLimitDown(today)
	brk, bErr := dc.PoolLimitBreak(today)
	e.mu.Lock()
	e.riskPoolReadoutDay = today
	e.mu.Unlock()

	// 读数的"可用性"与"数值"分开记：取数失败时数值留 0、来源标 unavailable，
	// 这样影子对照表能区分"今天真的 0 只跌停"与"今天没取到数"——两者对风控档位的含义完全相反。
	// English: availability is tracked separately from the value, so the shadow table can tell
	// "genuinely zero limit-downs" from "the read failed" — opposite meanings for the risk tier.
	downN, downSrc := 0, ""
	if dErr != nil {
		downSrc = "unavailable"
	} else {
		downN, downSrc = len(down.Stocks), down.Source
		if down.Stale {
			downSrc += "(stale)" // §DATA-RELIABILITY：同日 LKG，数值真实但已过期
		}
	}
	brkN, brkSrc := 0, ""
	if bErr != nil {
		brkSrc = "unavailable"
	} else {
		brkN, brkSrc = len(brk.Stocks), brk.Source
		if brk.Stale {
			brkSrc += "(stale)"
		}
	}
	would := ""
	if dErr == nil {
		switch {
		case downN >= 50:
			would = "Red"
		case downN >= 20:
			would = "Yellow"
		}
	}
	changed := would != "" && would != tier
	log.Printf("[riskpool] §C6 影子读数 日=%s 跌停=%d(%s) 炸板=%d(%s) 当前风险档=%q 若纳入would=%q would_change=%v（只读，不改档）",
		today, downN, downSrc, brkN, brkSrc, tier, would, changed)
	if dErr != nil {
		log.Printf("[riskpool] §C6 跌停池不可得，弃权（不按 0 家处理）: %v", dErr)
	}
	if bErr != nil {
		log.Printf("[riskpool] §C6 炸板池不可得，弃权（不按 0 家处理）: %v", bErr)
	}
}

// maybeSyncConcepts §C1-V2 每日一次异步同步概念库（不阻塞主循环）。
// 开关在全局 rules.concept.enabled；无协调器/无实盘库/已同步过则跳过。失败只记日志，
// 覆盖率与状态由 concept_sync_state 表如实反映。
// English: §C1-V2 once-per-day async concept sync. Gated by global rules.concept.enabled;
// missing coordinator/store or already-run days skip. Failures are logged; coverage/status
// stay honest in concept_sync_state.
func (e *Engine) maybeSyncConcepts() {
	e.mu.RLock()
	cm := e.cfgMgr
	dc := e.coordinator
	st := e.realStore
	ranToday := e.conceptSyncDay == data.TradingDayDate(time.Now())
	e.mu.RUnlock()
	if cm == nil || dc == nil || st == nil || ranToday {
		return
	}
	rules := cm.Get()
	if rules == nil || !rules.Concept.Enabled {
		return
	}
	today := data.TradingDayDate(time.Now())
	e.mu.Lock()
	if e.conceptSyncDay == today {
		e.mu.Unlock()
		return
	}
	e.conceptSyncDay = today
	e.mu.Unlock()
	go func() {
		// 概念库同步是**每日一次的观测性补数**，它 panic 不许带走进程（同 2026-11-02 资金心跳的教训：
		// 只读腿打死进程＝没人在管持仓，远比"今天概念库少一批成员"严重）。当天标记已置，
		// 失败后次日再试——绝不在这个 goroutine 里重试，重试风暴会天天撞同一个 panic。
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[concept] §C1-V2 概念库同步 panic（今日跳过）: %v\n%s", rec, debug.Stack())
			}
		}()
		res, err := dc.SyncConcepts(st, 0)
		if err != nil {
			log.Printf("[concept] §C1-V2 概念库同步失败: %v", err)
			return
		}
		log.Printf("[concept] §C1-V2 概念库同步完成 总数=%d 成功=%d 失败=%d 成员=%d 最近成功=%s",
			res.Total, res.Synced, res.Failed, res.Members, res.LastSuccess)
	}()
}

// macroCalGuardMu/macroCalGuardDay 进程级"每日一次校准"闸门（校准缓存是进程全局的，
// 多账号引擎共用，故只需一个引擎每天跑一次，避免重复 LLM 调用/token 浪费）。
var (
	macroCalGuardMu  sync.Mutex
	macroCalGuardDay string
)

// calibrateMacroCalendarOnceToday §MARKET_RISK_GATE P6：每日一次用外部 API/LLM 校准宏观日历真实发布日。
// 仅当风险档总开 + 校准开关开时执行；进程级每日一次去重；任何失败静默降级公式（不阻断主循环）。
// English: P6 — calibrate the macro calendar (real CPI/FOMC/delivery dates) once per day via external API/LLM.
// Runs only when the risk gate + calibration switch are both on; process-level once-per-day; every failure
// silently degrades to formula without blocking the main loop.
func (e *Engine) calibrateMacroCalendarOnceToday() {
	if e.macroCalCachePath == "" {
		return // 无落盘目录（纯内存引擎）→ 跳过校准
	}
	e.mu.RLock()
	cm := e.cfgMgr
	llm := e.llmClient
	e.mu.RUnlock()
	if cm == nil {
		return
	}
	// §N-4/§CFGSMASH-concurrency（2026-09-22 傍晚批）：旧写法 `cm.Rules.Strategy.MacroGate`
	// 直接跨 goroutine 读配置管理器活体字段，与战法保存（MergeStrategyConfig 持锁写）构成
	// 数据 race。改走快照 getter（内部 RLock + 值拷贝），MacroGate 读的是本轮一致快照。
	// English: read MacroGate through the locked snapshot getter instead of dereferencing the
	// live Rules field, which raced with concurrent strategy-config writes.
	mg := cm.StrategyConfigSnapshot().MacroGate
	if !mg.RiskGateOn() || !mg.CalibrateOn() {
		return
	}
	today := data.TradingDayDate(time.Now())
	macroCalGuardMu.Lock()
	if macroCalGuardDay == today {
		macroCalGuardMu.Unlock()
		return
	}
	macroCalGuardDay = today
	macroCalGuardMu.Unlock()

	var chat data.ChatFunc
	if llm != nil {
		chat = llm.Chat // 可选 LLM 出口：nil 时校准内部静默降级为公式推算，不阻断
	}
	src, n := data.CalibrateMacroCalendar(chat, mg.CalibrateAPIURL, e.macroCalCachePath, time.Now().Year(), mg.CalibrateHorizonMonths())
	log.Printf("[engine] §P6 宏观日历校准完成: 来源=%s 校准事件=%d", src, n)
}

// macroDailyGuardMu/macroDailyGuard* 进程级"当日风险档留痕"闸门（多账号引擎共用研究库）。
//
// 2026-11-30 owner 裁决：原来是"当日只写一次"，于是 10:51 那条 range/0.35 被写死——
// 11:29 状态机已经翻 bull、仓位档 60%，库里却永远是上午那行。两个下游都读它：
// 前端情绪卡（GET /api/market/emotion/history）与烘参 flow_snapshot（posRel 分母）。
// 现在改成"档位/状态变了就覆盖"＋同类快照最多 riskDailyRefreshEvery 回写一次
// （up_ratio/break_rate 每轮都在动，不设下限就是每 5s 一行）。
var (
	macroDailyGuardMu  sync.Mutex
	macroDailyGuardDay string
	macroDailyGuardFP  string
	macroDailyGuardAt  time.Time
)

// riskDailyRefreshEvery 同一份风险档快照的最小回写间隔：只为刷新 up_ratio/break_rate
// 这类逐轮读数，不是状态变化（状态变化立刻写）。
const riskDailyRefreshEvery = 5 * time.Minute

// riskDailyFingerprint 只取"语义状态"列：情绪/市场状态/风险档/原因/仓位档/涨停与连板。
// 刻意不含 up_ratio/break_rate/limit_up_count 之类的逐轮抖动，否则指纹每轮都变＝闸门失效。
func riskDailyFingerprint(row store.MarketRiskDailyRow) string {
	maxPos := ""
	if row.MaxPosPct != nil {
		maxPos = fmt.Sprintf("%.4f", *row.MaxPosPct)
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d", row.Emotion, row.MarketState, row.RiskTier,
		row.Reasons, maxPos, row.LadderHeight)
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
