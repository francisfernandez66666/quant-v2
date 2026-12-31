// ─────────────────────────────────────────────────────────────────────────────
// 文件概述（internal/server/server.go）
//
// 本文件实现量化交易系统的 HTTP 服务端（quant-trading-v2 的 Web/ API 入口），
// 主要职责：
//  1. 路由注册（registerRoutes）：在一个 http.ServeMux 上集中注册全部 REST 端点，
//     覆盖认证/初始化、看板数据、策略/D1/LLM/QMT 配置、模拟盘、实盘交易、
//     持仓台账、自选股、消息中心、新闻归因、研究候选/回测、运维指标等。
//
//  2. 鉴权与访问控制：基于 Bearer Token 的会话认证（authMiddleware）、
//     管理员角色门槛（adminMiddleware）、细粒度权限位门槛（permMiddleware）；
//     配套登录/初始化端点的 IP 滑动窗口频控（ipLimiter）与
//     高成本业务端点的按用户频控（userRateLimit）。
//
//  3. 多租户 / 多账号：租户级 API 频控（tenantLimiter）、按账号隔离的引擎
//     控制面路由（ctrlFor/liveCtrlFor/dashFor，经 EngineRegistry 懒加载），
//     运营数据统一归属管理员账号（operatorID）。
//
//  4. SSE 实时推送：SSEBroker 事件广播 + 短时效建链票据（sseTickets，§M5 起 TTL 内可复用）鉴权，
//     供浏览器 EventSource 建立只读事件流。
//
//  5. 通用中间件链（chain）：panic 恢复（recoverMiddleware）在最外层兜底，
//     CORS（corsMiddleware）按同源/白名单收紧放行，二者包裹全部请求。
//
//  6. 安全加固：请求体大小上限（maxBodyBytes）、可信代理下的真实客户端 IP
//     提取（clientIP/trustedProxyCIDRs）、外呼 URL 的 SSRF 校验
//     （validatePublicURL）、密钥脱敏回显（maskSecret）等。
//
//  7. 缓存与兜底：看板快照原子落盘/回读（cacheDash/loadCachedDash）、
//     宏观日历/IPO/新闻/同花顺板块等多级 TTL 缓存，以及内存为空时
//     从磁盘回读当日 stage/signal 记录的兜底链路。
//
// 处理器实现按业务域拆分在同目录的其他文件（admin.go/paper.go/qmt.go/
// research.go/handlers_fix.go/sse.go 等），本文件承载服务骨架与核心中间件。
// ─────────────────────────────────────────────────────────────────────────────

// Package server HTTP 服务端：提供看板数据、策略配置、持仓管理、做空开关等 REST API。
package server

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"expvar"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	factorstrat "quant-trading-v2/internal/strategies/factor"
	patternstrat "quant-trading-v2/internal/strategies/pattern"
	"quant-trading-v2/internal/trading"
)

// EngineController 引擎对外暴露的控制面（开关/调试数据/消息/热点），由顶层编排引擎实现。
type EngineController interface {
	LongEnabled() bool
	SetLongEnabled(v bool)
	ShortEnabled() bool
	SetShortEnabled(v bool)
	GetDebugInfo() *newsagent.DebugInfo
	GetStageRecords() []newsagent.DebugInfo
	GetSignalLogs() []combat_agent.SignalLog
	GetHotRecords() []data.HotRecord
	GetAllNewsEvents() []newsagent.NewsEvent
	SetNewsShowAll(v bool)
	NewsShowAll() bool
	ReanalyzeNews() (map[string]int, error)
	TestAttribution(title, digest string) ([]newsagent.NewsEvent, error)
	GetMessagesFor(userID string) []data.MessageItem // §GAP2-W2 按账号可见（公共∪本人私有）
	ClearMessages()
	DeleteMessage(id string)
	RefreshMessageName(code, name string)
	// ConsultLLM §FIX-4(20260919)：首参为请求 ctx（r.Context()），用户断开即中止出呼链。
	ConsultLLM(ctx context.Context, userID, userMsg string, proMode bool) (string, error)
	GetConsultHistoryFor(userID string) []data.ConsultMessage // §GAP2-W2 按账号隔离的咨询历史
	ClearConsultHistoryFor(userID string)                     // §GAP2-W2 只清本人的
	// DashboardData 返回该账号/引擎的当前看板快照（信号/评分/新闻事件/开关状态等）。
	// English: returns the current dashboard snapshot for this account/engine (signals/scores/news/toggles).
	DashboardData() *display.DashboardData
	// SignalVerdicts §SIGNAL_CONTROLLER 返回该引擎信号控制器最近的裁定留痕（最新在前）——
	// 实盘/模拟盘两通道 pass/hold/block+原因，供审计端点回答"提醒了为何没成交"。
	// English: recent signal-controller verdict tail (newest first) for the audit endpoint.
	SignalVerdicts(limit int) []signalctl.Decision
	// IgnoreSignal §F-1（20260917）：手动忽略信号——对 code@strategy 打失效墓碑并移除消息，
	// 返回墓碑条数；strategy 为空忽略该 code 当日全部。
	IgnoreSignal(code, strategy string) int
	// 战法库（因子战法）：热重载 / 运行统计 / 前向收益记录（效果监测）。
	// §0929LIB-WATCH：热重载起返回 error——版本戳轮询必须能区分"库换上了"与"库读坏了"，
	// 失败时不推进版本戳、下轮重试并告警（过去无返回，失败只留一行日志＝"降级报成功"）。
	// English: factor-strategy library: hot-reload (now error-returning) / run stats /
	// forward-return recording (monitoring).
	ReloadFactorRules(dataDir string) error
	FactorStats() []factorstrat.ActiveRule
	RecordFactorForwardReturn(ruleID string, ret float64)
	// 战法库（形态战法）：热重载 / 运行统计 / 前向收益记录（效果监测）。
	// English: pattern-strategy library: hot-reload (error-returning) / run stats /
	// forward-return recording (monitoring).
	ReloadPatternRules(dataDir string) error
	PatternStats() []patternstrat.ActivePattern
	RecordPatternForwardReturn(ruleID string, ret float64)
	// QMTController 返回实盘交易执行控制器（AUTO_TRADING_PLAN M1；可为 nil = 未接入）。
	// 供 HTTP 层读取熔断/配置、触发下单与回报落库。
	// English: returns the live-trading controller (AUTO_TRADING_PLAN M1; may be nil when not wired).
	// Lets the HTTP layer read the breaker/config, place orders and persist gateway reports.
	QMTController() *trading.Controller
}

// Server HTTP 服务端，聚合所有依赖组件并注册 REST/SSE 路由。
type Server struct {
	auth    *auth.Manager         // 认证管理器：注册/登录/临时账号/token 校验
	agg     *display.Aggregator   // 看板数据聚合器（读取实时看板快照）
	cfg     *config.Manager       // 配置管理器（策略/D1/LLM 参数）
	rpt     *report.Report        // 交易持仓报告（开仓/平仓/统计）
	mux     *http.ServeMux        // 路由注册表
	market  *data.MarketAPI       // 行情数据 API（实时报价/板块/IPO 等）
	ths     *data.THSClient       // 同花顺客户端（板块行情表）
	fetcher *data.Fetcher         // 5s 实时行情采集器（报价优先读其快照，缺失再降级拉取）
	dc      *data.DataCoordinator // 行情统一数据源（新浪→同花顺→东财 三级降级链）
	// §F2-20261114 D 类幂等账（news/reanalyze client_id 防重，进程内即可）：
	reanalyzeMu   sync.Mutex
	reanalyzeSeen map[string]time.Time
	paper         *paper.Engine          // 模拟盘引擎（独立纸面交易，nil=未启用）
	watchlist     *data.WatchlistManager // 自选股管理器
	sse           *SSEBroker             // SSE 事件广播器（向前端实时推送）
	// §SUBSCRIPTION（2026-11-01）上市状态问询腿的进程内单例（懒构造，见 subscription_listing.go）。
	// 用 Once + 指针而不是在 New 里构造：DataCoordinator 是启动后期由 SetCoordinator 注入的，
	// 构造期抓指针会永远是 nil。
	subListingOnce sync.Once                                                                                                                  // 申购上市问询腿的单例锁
	subListing     *subListingProbe                                                                                                           // 申购上市问询腿（缓存 30min）
	startTime      time.Time                                                                                                                  // 服务启动时间（用于 uptime 统计）
	llmRecreate    func(apiKeys []string, apiURL, model string, timeoutSec int, streaming bool, batchConcurrency int, classifierModel string) // 热重建 LLM 客户端
	ctrl           EngineController                                                                                                           // 引擎控制面（做多/做空开关、流水线调试数据等）

	researchDB  *store.DB // B5 研究候选库（optimize 产出入库；web 审批读写）
	researchDir string    // B5 应用目录（applied_rules.json 落盘处）
	// libraryReloadHook 包内测试缝（生产恒 nil）：替换 reloadLibraries 真实重载以计数调用次数。
	libraryReloadHook func() error

	// §ADJ-OPS（2026-12-26）复权数据质量指标导出缓存（15s TTL；SetResearch 时失效）。
	adjMetrics adjMetricsExporter

	// §2026-10-24 研究进度快照：进度接口含多次全表统计，冷缓存可达数十秒。
	// 用每 Server 独立缓存（不再用包级全局）+ 落盘快照 + 单飞重算：
	//   - 新鲜（5min）直接返回；
	//   - 有旧值先返回旧值，同时后台重算（stale-while-revalidate）；
	//   - 无旧值但有文件快照，先返回文件并后台重算；
	//   - 同一时刻只允许一个重算，避免多标签并发扫全表。
	researchProgressMu        sync.Mutex
	researchProgressAt        time.Time
	researchProgressBody      map[string]any
	researchProgressComputing bool
	researchProgressDone      chan struct{}
	// liveDB 实盘账本隔离库（real_positions/orders/fills/real_account）。§OPT-3：与 researchDB（trading.db）
	// 拆分，避免夜间研究大批量写入与实时实盘对账/心跳同文件争锁，并便于独立备份。
	// 为空时 realDB() 回退 researchDB，保证旧部署（实盘账本仍在 trading.db）向后兼容。
	liveDB *store.DB

	// quoteForOrderFn §0926E2E-W1C 测试缝（包内注入，生产恒 nil 走 market.GetRealtimeQuote）：
	// 手动单行情链在场性的注入点——market 是具体类型 *data.MarketAPI 无法伪造取价失败，
	// 用例只需要证明"取不到价→400、显式确认→受理"这一条语义。
	quoteForOrderFn func(code string) (*data.StockInfo, error)

	// §SIGBATCH 测试缝（包内注入，生产恒 nil 走 dc.BatchQuotes）：
	// 展示侧「一次批量补价」的上游调用注入点。用例要证的是**调用数**这一维——
	// 「N 条信号只打上游一次」在真实 dc 上无法伪造（hithink 客户端是具体类型），
	// 只能把批量入口换成计数器，才能钉住「信号条数涨到几百条也不再把请求拖过前端超时」这条纪律。
	// English: §SIGBATCH test seam (package-injected, nil in production): replaces the batch
	// quote entry so tests can count upstream calls — the whole point is "N signals ⇒ one
	// batch call", which cannot be observed against the concrete hithink client.
	batchQuoteFn func(codes []string) (map[string]*data.StockInfo, error)

	// §SIGBATCH 测试缝（包内注入，生产恒 nil 走 quoteDisplay）：批量之后「逐票补齐腿」的注入点。
	// 这条腿要证的还是**调用数**——补齐只在批量没覆盖到时代码级触发，且次数硬上限
	// displayQuoteSoloMax；真实 quoteDisplay 会真打上游（正是本批的红线），拿它没法数出「补了几次」，
	// 所以换成计数器，才能同时钉住「覆盖得住时一次都不补」与「覆盖不住时最多补 30 次」。
	// English: §SIGBATCH test seam for the bounded per-symbol top-up leg: tests assert how many
	// per-symbol calls happen (zero when the batch covered everything, hard-capped otherwise),
	// which the real quoteDisplay — a live upstream path — cannot be counted against.
	degradeQuoteFn func(code string) *data.StockInfo

	cacheDir string // 看板快照落盘目录（休市/重启后前端仍可读取最近一次有效数据）

	// §SIGNAL-PRICE-DERIVE（2026-12-03）账号级烘焙参数的进程内缓存（按 mtime+size 懒重载）。
	// 成交事件成串到达，而运行时文件约 19MB；逐笔全量解码会把成交回报拖成秒级。
	// 键是绝对路径（`<cacheDir>/accounts/<uid>/carrier_params_runtime.json`），只存 `params.tp_plan`。
	// English: lazily reloaded per-account baked params (only `params.tp_plan`) keyed by file path.
	carrierPlanMu    sync.Mutex
	carrierPlanCache map[string]*carrierTPPlanFile
	// §A7（20260918 审计批）buildCommit：构建期 -ldflags 注入的 git 短指纹，经 SetBuildCommit
	// 传入，随 GET /api/status 的 build_commit 字段下发。前端（尤其 APK 内嵌 assets）在启动与
	// 60s 轮询中比对本地构建指纹与服务端报告值，不一致即顶栏横幅告警"内嵌前端已过期"。
	// English: §A7 — git short SHA stamped at build time, exposed via /api/status so the
	// (APK-bundled) frontend can detect its embedded assets drifting behind the deployed backend.
	buildCommit string

	llmMu      sync.Mutex // 保护 runtimeLLM/runtimeURL 与 LLM 快照的互斥锁
	runtimeLLM string     // 运行时实际使用的 model（与文件配置可能不同）
	runtimeURL string     // 运行时实际使用的 API 地址
	// llmApplyMu 串行化「探测 → 热切换 → 落库」这一整套动作（见 llm_apply.go）。
	// 盘中连点保存、或保存与回滚并发时，两个流程交错会让"谁最后生效"不可预测——
	// 而这里预测错就是线上 LLM 客户端被换错。只保护写路径，不参与请求路径。
	llmApplyMu sync.Mutex
	// llmLastApplied 最后一次**生效**的运行时配置快照（含明文密钥，仅内存）。
	llmLastApplied *llmSnapshot
	// llmLastGood 最后一次**经验证可用**的运行时配置快照：一键回滚的目标。
	// 与 lastApplied 分开维护——正是"force 强行应用了未验证配置"这条路径才需要回滚。
	llmLastGood *llmSnapshot
	// consultInflight §FIX-4(20260919) 每用户咨询并发闸门（uid → struct{}）：一次咨询出呼
	// 可长达分钟级，同一用户连点发送会让多条出呼并行（费用×N、且共用会话历史互相污染）。
	// busy 时第二个请求直接 429，回复落定（defer）即释放。
	consultInflight sync.Map
	limiter         ipLimiter // §A4 匿名端点 IP 频控（register/temp/login/setup）
	// tenantLimiter §MT 租户级业务 API 频控：key=租户 ID，窗口 1 分钟，
	// 上限取租户配额 Quota.APIRatePerMin（0=默认 600/min）。
	tenantLimiter ipLimiter
	// §P1-5 初始化令牌：若环境变量 SETUP_TOKEN 非空，POST /setup 必须携带匹配令牌
	// （body.setup_token 或 X-Setup-Token 头），否则拒绝。防止未授权者抢跑初始化。
	// English: P1-5 setup token — when SETUP_TOKEN env is set, POST /setup requires the matching token.
	setupToken string

	// §WS-F C4a SSE 建链票据：SSE 用 Authorization 头（浏览器 EventSource 不支持），
	// 改为「短时 ticket」——POST /api/events/ticket 取 60s 有效随机票，
	// SSE URL /api/events?ticket=xxx 校验。§M5 起票据 TTL 内可复用（保原生重连），
	// 泄漏可利用窗口 ≤60s 且只授予本账号只读事件流。
	// English: WS-F C4a — EventSource cannot set Authorization headers, so SSE uses a short-lived
	// ticket minted at POST /api/events/ticket (60s TTL, bound to the issuing user; reusable within
	// the TTL since §M5 so the browser's native reconnect keeps working).
	sseTicketsMu sync.Mutex
	sseTickets   map[string]sseTicket

	calMu         sync.Mutex        // 保护日历缓存的互斥锁
	macroCache    []data.MacroEvent // 宏观日历事件缓存
	macroCacheDay string            // 宏观日历缓存对应的日期（用于按天失效）
	ipoCache      []data.IPOEvent   // IPO 事件缓存
	ipoCacheDay   string            // IPO 日历缓存对应的日期（用于按天失效）

	thsMu       sync.Mutex        // 保护同花顺板块兜底缓存的互斥锁
	thsBoards   []data.SectorInfo // 同花顺 top 板块兜底缓存（LLM 无归因时使用）
	thsBoardsAt time.Time         // 兜底缓存最近刷新时间（每分钟轮动一次）

	newsMu      sync.Mutex        // 保护 news 响应缓存的互斥锁
	newsCache   map[string][]byte // news 接口 TTL 缓存（key: "all"/""，value: JSON 响应）
	newsCacheAt time.Time         // news 缓存最近刷新时间（TTL 30s）

	registry EngineRegistry // 多账号引擎注册表（懒加载/按配置指纹共享计算引擎）

	// §C9-UX（2026-09-22 PM 批清扫）通知器注入：/api/notify-test 从空 stub 升级为
	// 真实连通性探测（webhook/网关/ntfy 逐通道试发）。nil=独立 server 模式，接口回显 noop。
	notifier *notify.Notifier
	// §N-2（2026-09-22 傍晚批）notify-test 进程内频控：该端点打的是全局推送通道（server 级
	// 单例 notifier），按账号限流挡不住多管理员合流刷 owner 手机，故取**全进程最小间隔 60s**
	// 这一最严口径——命中回 429 + Retry-After。仅内存态（重启即清零）：探测本身无副作用
	// 持久化诉求，没必要为它落库。
	// English: §N-2 — process-wide minimum interval (60s) for /api/notify-test; the endpoint
	// blasts the GLOBAL channels, so the throttle is per-process rather than per-account.
	notifyTestMu     sync.Mutex
	notifyTestLastAt time.Time // 最近一次被受理的探测时刻（零值=从未）

	// §OBSERVABILITY（2026-10-26）：前端错误聚合与 LLM 用量读取。
	// clientErrStats 按指纹去重计数；llmUsageFn 由 main 注入（读取注册表当前 LLM 客户端的当日用量）。
	clientErrMu    sync.Mutex
	clientErrStats map[string]*clientErrStat
	clientErrTotal int64
	clientErrLast  time.Time
	llmUsageFn     func() map[string]int64
}

// EngineRegistry 引擎注册表的 HTTP 可见接口（由 engine.Registry 实现，避免 server→engine 依赖环）。
// 提供按账号获取引擎控制面、查询初始化进度、懒加载引擎的能力。
// English: the registry interface visible to the HTTP layer (implemented by engine.Registry;
// avoids a server→engine import cycle). Provides per-account engine control, init-status probing
// and lazy load.
type EngineRegistry interface {
	GetController(userID string) EngineController
	InitStatusJSON(userID string) map[string]interface{}
	AllControllers() []EngineController
	PaperForUser(userID string) *paper.Engine
	Len() int
	// SetPaperPools 更新全局战法资金池类型模板并同步到所有账号模拟盘（分仓，热加载用）。
	// English: updates the global strategy pool-type template and syncs every account's paper book
	// (allocation; used on hot reload).
	SetPaperPools(types []string)
	// SetPaperConfig §F-4（20260917）账户级模拟盘撮合配置热同步：更新注册表模板与全部
	// 已建账号引擎（POST /api/paper/config 消费，自本批起转正）。
	SetPaperConfig(cfg paper.Config)
	// SetPaperLabelResolver §C 注入规则池 ID→显示名 解析器（fac_1→"因子战法#1"），
	// 同步到全部已建账号并供懒加载引擎继承。English: injects the rule-pool label resolver.
	SetPaperLabelResolver(fn func(string) string)
	// TriggerPositionReview §DAILY_REVIEW 手动触发指定账号的盘后持仓 LLM 复盘，返回成功复盘的股票数。
	// English: force-runs the §DAILY_REVIEW after-hours LLM position review for one account; returns count.
	TriggerPositionReview(userID string) (int, error)
	// OpenPositionStrategyCounts §EXIT-RETAIN 当前开放持仓按策略键（持仓 Strategy 原文，=规则 ID
	// 或显示名）计数：实盘账本 ∪ 全部账号模拟盘账本，一笔持仓只记一个键。战法库端点用它给每条
	// 战法标 open_positions，让操作员在点「停用」前就看到"这条还有几笔仓"。
	// English: open positions counted by strategy key (live book ∪ every account's paper book), one key
	// per position; the library payload surfaces it as open_positions.
	OpenPositionStrategyCounts() combat_agent.HeldStrategyKeys
}

// New 创建 HTTP 服务端实例。
func New(authMgr *auth.Manager, agg *display.Aggregator, cfg *config.Manager, rpt *report.Report, market *data.MarketAPI, wl *data.WatchlistManager, ths *data.THSClient) *Server {
	s := &Server{
		auth:       authMgr,
		agg:        agg,
		cfg:        cfg,
		rpt:        rpt,
		mux:        http.NewServeMux(),
		market:     market,
		ths:        ths,
		watchlist:  wl,
		sse:        NewSSEBroker(),
		startTime:  time.Now(),
		setupToken: os.Getenv("SETUP_TOKEN"),
	}
	// 多账号多配置：把 auth.Manager 作为 per-user 配置存储注入 config.Manager，
	// 使策略/D1/LLM 配置可按账号隔离保存。
	// English: inject the auth.Manager as the per-user config store so that strategy/D1/LLM
	// settings can be isolated per account.
	cfg.SetStore(authMgr)
	s.registerRoutes()
	return s
}

// SetResearch 注入 B5 研究候选库与应用目录（approve 时把权重写入 applied_rules.json）。
// 回测任务自子系统统一改造（docs/RESEARCH_TASK_QUEUE_PLAN.md）起由 researchd 队列唯一执行，
// quant 不再 spawn 研究子进程，也不再负责启动恢复（researchd worker 打开队列时执行 running→preempted）。
// English: SetResearch wires the research-candidate store and app dir. Backtests are executed solely by
// the researchd queue worker now — quant spawns no research children and owns no startup recovery.
func (s *Server) SetResearch(db *store.DB, dataDir string) {
	s.researchDB = db
	s.researchDir = dataDir
	// §ADJ-OPS 研究库切换后使质量指标缓存立即失效，下一次抓取按新库重算。
	s.adjMetrics.invalidate()
	// §FLOW-INGEST-PUSH：启动对账只按最新完整 stock/final 快照补写 marker，
	// 缺失/落后/不一致才写；晚于快照的 marker 一律不动（不覆盖更新日）。
	if db != nil {
		if err := db.ReconcileFlowMarker(dataDir); err != nil {
			opslog.Logf("quant", "§FLOW-INGEST marker 启动对账失败 %s", err.Error())
		}
	}
}

// SetLiveDB 接入隔离的实盘账本库（live.db）。§OPT-3：实盘持仓/委托/成交与夜间研究库拆分，
// 降低同文件写竞争并便于独立备份。English: wires the isolated live-book DB (live.db).
func (s *Server) SetLiveDB(db *store.DB) {
	s.liveDB = db
}

// realDB 返回实盘账本库：优先 liveDB，未配置时回退 researchDB（旧部署兼容）。
// English: returns the live-book DB, falling back to researchDB when liveDB isn't wired.
func (s *Server) realDB() *store.DB {
	if s.liveDB != nil {
		return s.liveDB
	}
	return s.researchDB
}

// marketDB 返回全局市场数据（minute_klines 等）所在库：研究库 trading.db 优先，旧部署回落 live.db。
// §MINUTE-K-BOX（2026-12-22 复核）：盒传 minute_bars 属全局市场表，必须与研究库/引擎/预烘同库，
// 不能走 realDB()（那会写进 live.db，导致预烘与回放读不到）。
func (s *Server) marketDB() *store.DB {
	if s.researchDB != nil {
		return s.researchDB
	}
	return s.liveDB
}

// registerRoutes 注册全部 HTTP 路由：
// 认证/初始化（register/temp/login/setup）无需鉴权；业务 API 统一包一层 authMiddleware。
// §F3（2026-09-22 修复批）404/405 统一 JSON 信封的接线在 muxWithJSONErrors（同文件）：
// 本工具链（go1.26 路由重构版）的 http.ServeMux 已无 NotFound/MethodNotAllowed 挂载字段，
// 改为在 mux 出口前用 mux.Handler(r) 预判「未命中任何注册 pattern」并走 writeError。
// 若上游 Go 恢复该字段，可迁移为 s.mux.NotFound/s.mux.MethodNotAllowed 直挂同一出口。
func (s *Server) registerRoutes() {
	// ── 认证/初始化端点：完全匿名可达（注册/临时号实际已关闭，返回 403 提示文案）──
	s.mux.HandleFunc("POST /auth/register", s.handleRegister)
	s.mux.HandleFunc("POST /auth/temp", s.handleTemp)
	s.mux.HandleFunc("POST /auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	// §APPVER 2026-09-22 C批：APK 强制更新的版本检查端点。**故意不套 authMiddleware**——
	// 原生壳在登录前就要拉取更新单（旧版本可能因鉴权链路缺陷根本登不进来，更新通道若依赖
	// 登录即死锁），只读发布单无副作用，泄露面仅为「公开可知的自家 APK 版本号+下载地址」。
	// English: §APPVER public by design — the native shell checks for updates *before* login,
	// so this read-only endpoint must stay auth-free (a login-gated update channel would deadlock).
	s.mux.HandleFunc("GET /api/app/version", s.handleAppVersion)
	// §F-13：匿名只读探活（保留 /api/health 契约不动）。只出状态词与布尔，不出业务数字/凭据。
	s.mux.HandleFunc("GET /livez", s.handleLivez)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	// §D7 自助退出：吊销当前 Bearer 对应的服务端会话（旧行为只清浏览器 localStorage，
	// 令牌在服务端 Sessions 里长期有效，换设备/清缓存后仍可被截获回放）。
	// English: self-service logout revokes the presenting token's server-side session.
	s.mux.HandleFunc("POST /api/auth/logout", s.authMiddleware(s.handleLogout))
	s.mux.HandleFunc("GET /setup", s.handleSetupStatus)
	s.mux.HandleFunc("POST /setup", s.handleSetupSubmit)

	// 当前登录用户信息（前端据此渲染权限相关的菜单/按钮）
	s.mux.HandleFunc("GET /api/auth/me", s.authMiddleware(s.handleAuthMeMFA))
	// §EVAL07-20261220：账号级 MFA/TOTP 绑定/确认/停用/状态（全部需登录）
	s.mux.HandleFunc("GET /api/auth/mfa/status", s.authMiddleware(s.handleMFAStatus))
	s.mux.HandleFunc("POST /api/auth/mfa/enroll", s.authMiddleware(s.handleMFAEnroll))
	s.mux.HandleFunc("POST /api/auth/mfa/confirm", s.authMiddleware(s.handleMFAConfirm))
	s.mux.HandleFunc("POST /api/auth/mfa/disable", s.authMiddleware(s.handleMFADisable))

	// 用户/账号管理（仅 admin）
	s.mux.HandleFunc("GET /api/admin/users", s.strictPermMiddleware(auth.PermUserAdmin, s.handleListUsers))
	// §D7-B 注册已关闭，邀请码端点随之下线（auth 层能力保留以备将来重开）
	s.mux.HandleFunc("POST /api/admin/users", s.strictPermMiddleware(auth.PermUserAdmin, s.handleCreateUser))
	s.mux.HandleFunc("POST /api/admin/users/{id}/role", s.strictPermMiddleware(auth.PermUserAdmin, s.handleSetUserRole))
	s.mux.HandleFunc("POST /api/admin/users/{id}/perms", s.strictPermMiddleware(auth.PermUserAdmin, s.handleSetUserPerms))
	s.mux.HandleFunc("POST /api/admin/users/{id}/password", s.strictPermMiddleware(auth.PermUserAdmin, s.handleSetUserPassword))
	s.mux.HandleFunc("POST /api/admin/users/{id}/enabled", s.strictPermMiddleware(auth.PermUserAdmin, s.handleSetUserEnabled))
	s.mux.HandleFunc("POST /api/admin/users/{id}/expiry", s.strictPermMiddleware(auth.PermUserAdmin, s.handleSetUserExpiry))
	s.mux.HandleFunc("DELETE /api/admin/users/{id}", s.strictPermMiddleware(auth.PermUserAdmin, s.handleDeleteUser))
	// §U-5 脏账号批量清理（temp_/过期）。static 段 "cleanup" 优先于 {id}，二者路径段数不同不冲突。
	s.mux.HandleFunc("POST /api/admin/users/cleanup", s.strictPermMiddleware(auth.PermUserAdmin, withIgnoredKeys(s.handleCleanupUsers)))
	// §MT 多租户：租户管理（平台运营者）+ 本租户用量 + 跨租户迁移
	s.mux.HandleFunc("GET /api/tenants", s.strictPermMiddleware(auth.PermUserAdmin, s.handleListTenants))
	s.mux.HandleFunc("POST /api/tenants", s.strictPermMiddleware(auth.PermUserAdmin, s.handleCreateTenant))
	s.mux.HandleFunc("PUT /api/tenants/{id}", s.strictPermMiddleware(auth.PermUserAdmin, s.handleUpdateTenant))
	s.mux.HandleFunc("GET /api/tenant/usage", s.strictPermMiddleware(auth.PermUserAdmin, s.handleTenantUsage))
	s.mux.HandleFunc("PUT /api/admin/users/{id}/tenant", s.strictPermMiddleware(auth.PermUserAdmin, s.handleMoveUserTenant))
	// 管理员代配他人账号配置（strategy / d1 / longshort / llm）
	s.mux.HandleFunc("GET /api/admin/users/{id}/config/strategy", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminGetStrategyConfig))
	s.mux.HandleFunc("POST /api/admin/users/{id}/config/strategy", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(withIgnoredKeys(s.handleAdminSetStrategyConfig)))
	s.mux.HandleFunc("GET /api/admin/users/{id}/config/d1", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminGetD1Config))
	s.mux.HandleFunc("POST /api/admin/users/{id}/config/d1", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminSetD1Config))
	s.mux.HandleFunc("GET /api/admin/users/{id}/config/longshort", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminGetLongShortConfig))
	s.mux.HandleFunc("POST /api/admin/users/{id}/config/longshort", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminSetLongShortConfig))
	s.mux.HandleFunc("GET /api/admin/users/{id}/config/llm", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminGetLLMConfig))
	s.mux.HandleFunc("POST /api/admin/users/{id}/config/llm", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminSetLLMConfig))
	// §2026-09-07 多账号实盘：管理员逐账号配置 QMT 实盘（每账号独立 gateway/token/资金）。
	s.mux.HandleFunc("GET /api/admin/users/{id}/config/qmt", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermTradingAdmin)(s.handleAdminGetQMTConfig))
	s.mux.HandleFunc("POST /api/admin/users/{id}/config/qmt", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermTradingAdmin)(withIgnoredKeys(s.handleAdminSetQMTConfig)))
	s.mux.HandleFunc("POST /api/admin/users/{id}/box-activation", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermTradingAdmin)(s.handleAdminBoxActivation)) // §405 管理员签发/吊销一次性激活票据
	// §E-1（20260917 全量对账）运维/机器端点无 UI 消费方属**有意设计**（curl/监控脚本/网关回调），
	// 不算前端断链；新增前端调用前先确认页面归属。
	s.mux.HandleFunc("GET /api/health", s.authMiddleware(s.handleHealth))
	// §DAILY_OPSLOG 每日系统运行日志（管理员只读）：日期列表 + 按日内容（tail 截尾）
	s.mux.HandleFunc("GET /api/opslog/dates", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleOpslogDates))
	s.mux.HandleFunc("GET /api/opslog", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleOpslog))
	// §R4-9 指标面（鉴权后导出 expvar：下单/熔断/撤单/LLM 降级等关键事件计数）
	// §EXPVAR（2026-09-22 LOW 族收口）：expvar.Handler() 即 /debug/vars 的整套默认注册表
	// （含 cmdline/memstats/全部业务计数器），属运维面数据，此前仅 authMiddleware——
	// 任意登录成员可枚举。现升 adminMiddleware，与同文件 :565 opslog 及 prometheus/alerts
	// 等运维端点鉴权口径一致。另锤实：本服务只听自有 mux（muxWithJSONErrors），
	// expvar 包 init 注册的 http.DefaultServeMux /debug/vars 从未被挂载/监听，无第二暴露面；
	// 路由守卫测试见 expvar_admin_guard_test.go（含 /debug/vars 404 现状锁）。
	s.mux.HandleFunc("GET /api/metrics", s.strictPermMiddleware(auth.PermOpsAdmin, http.HandlerFunc(expvar.Handler().ServeHTTP)))
	// §WS-L 维5 Prometheus text 导出（admin 鉴权，promtool 可校验）+ 阈值告警状态
	s.mux.HandleFunc("GET /api/metrics/prometheus", s.strictPermMiddleware(auth.PermOpsAdmin, s.handlePrometheusMetrics))
	s.mux.HandleFunc("GET /api/metrics/alerts", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleAlertState))
	// §ADJ-OPS（2026-12-26）只读复权数据质量看板快照（schema adj-quality/v1）。
	s.mux.HandleFunc("GET /api/data_quality/adj", s.authMiddleware(s.handleDataQualityAdj))
	s.mux.HandleFunc("GET /api/data_source_health", s.authMiddleware(s.handleDataSourceHealth))
	s.mux.HandleFunc("GET /api/news_source_health", s.authMiddleware(s.handleNewsSourceHealth))
	// §ANCHOR-FIRST W2：影子对照表只读面（admin；仅读账号目录，不触发取样/不写文件）。
	s.mux.HandleFunc("GET /api/anchor-shadow", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleAnchorShadow))
	// §DYN-SIZE v4 / §ANCHOR-FIRST 签字面：GET 只出报告（任何时候可查），POST 才写资金参数。
	// 四个端点全部限 admin——它们改的是判线基准与合成口径，不是展示层配置。
	// English: the sign-off surface for the v4 sizing migration and the anchor backfill:
	// GET reports only, POST writes, admin-only in both directions.
	s.mux.HandleFunc("GET /api/config/sizing-v4-plan", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleSizingV4Plan))
	s.mux.HandleFunc("POST /api/config/sizing-v4-apply", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleSizingV4Apply))
	s.mux.HandleFunc("GET /api/paper/anchor-backfill-plan", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleAnchorBackfillPlan))
	s.mux.HandleFunc("POST /api/paper/anchor-backfill", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleAnchorBackfillApply))
	// §OBSERVABILITY（2026-10-26）：前端错误上报（登录用户；载荷限长+指纹去重）与运行用量看板（admin）。
	s.mux.HandleFunc("POST /api/client-errors", s.authMiddleware(s.handleClientError))
	s.mux.HandleFunc("GET /api/usage", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleUsage))
	s.mux.HandleFunc("GET /api/dashboard", s.authMiddleware(s.handleDashboard))
	// §Dashboard 情绪面板 A：日级情绪/风险档历史（近 30 交易日色带 + 关键指标）
	// English: sentiment card backend — daily emotion/market-state series for the Dashboard.
	s.mux.HandleFunc("GET /api/market/emotion/history", s.authMiddleware(s.handleMarketEmotionHistory))
	// §Dashboard 情绪面板 B：情绪×战法回测矩阵（候选逐事件断点缓存分相聚合）
	// English: emotion × strategy matrix (B4 event cache bucketed by daily sentiment phase).
	s.mux.HandleFunc("GET /api/research/emotion-strategy-matrix", s.authMiddleware(s.handleEmotionStrategyMatrix))
	// §Dashboard 黄金判断条：最近一轮 goldsignal 双源读数 + 宏观方向（纯只读快照）。
	s.mux.HandleFunc("GET /api/gold/readout", s.authMiddleware(s.handleGoldReadout))
	// ── 做多/做空开关：属运营配置，仅管理员可切换；状态对所有登录用户可读（看板展示用）。──
	// （Long/short toggles are operator config: only admin may toggle; status is readable by all.）
	s.mux.HandleFunc("POST /api/long/toggle", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleLongToggle))
	s.mux.HandleFunc("GET /api/long/status", s.authMiddleware(s.handleLongStatus))
	s.mux.HandleFunc("POST /api/short/toggle", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleShortToggle)))
	s.mux.HandleFunc("GET /api/short/status", s.authMiddleware(s.handleShortStatus))
	// ── 策略/D1/LLM 配置：运营配置系统级共享、仅管理员可读写（写会热替换全部账号引擎/新闻管线客户端）。──
	// （Strategy/D1/LLM configs are operator-owned: admin-only read+write.）
	s.mux.HandleFunc("GET /api/config/strategy", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleGetStrategyConfig))
	// §GAP2-W2 权限收口：全局战法参数影响所有账号的实盘/模拟决策，写权限收敛到 admin
	// （此前任意 14 天临时账号可改全局止盈止损）。English: §GAP2-W2 — global strategy writes are admin-only.
	s.mux.HandleFunc("POST /api/config/strategy", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleSetStrategyConfig)))
	s.mux.HandleFunc("GET /api/config/d1", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleGetD1Config))
	// §GAP2-W2 权限收口：D1 规则同为全局决策面，写权限收敛到 admin。
	s.mux.HandleFunc("POST /api/config/d1", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleSetD1Config)))
	s.mux.HandleFunc("GET /api/config/llm", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleGetLLMConfig))
	// §GAP2-W2 权限收口（P1-3）：普通用户保存自己的 LLM 配置会经 llmRecreate 热替换【全部账号】
	// 引擎与新闻管线的客户端（归因上下文外送/计费劫持），故写权限收敛到 admin；普通用户 GET 只读。
	s.mux.HandleFunc("POST /api/config/llm", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleSetLLMConfig))
	// LLM 通道自检：盘中"现在到底能不能用"的唯一快速手段（此前只能读日志或重启进程）。
	// 只读、不改任何状态，支持带候选配置探测（与 POST /api/config/llm 同形，含脱敏哨兵回填）。
	s.mux.HandleFunc("POST /api/config/llm/probe", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleProbeLLMConfig))
	// 一键回滚：热更新翻车（例如强制应用了一个其实不能用的配置）时回到上一个已验证可用的配置，
	// 不必重启、不必回忆上次填了什么。与写接口同权限（会改运行时与落库）。
	s.mux.HandleFunc("POST /api/config/llm/rollback", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleRollbackLLMConfig))

	// QMT 实盘配置：运营数据统一归属管理员（系统级共享），仅管理员可读写。
	// 子账号不拥有/不操作量化交易，后端据此鉴权，前端不自行判定权限。
	// （QMT config is operator-owned: admin-only read+write; sub-accounts are denied at the API layer.）
	// §N6-RISK（2026-10-21）：信号生成层两段开关（市场状态机 + 动态仓位/卖出加权）的管理员读写。
	// §A0（2026-10-22）：sizing 改为账号级后，本人也要能读写自己的配置；权限判定下沉到
	// handler（admin 任意账号 / 本人自己 / 他人 403），不能再由 adminMiddleware 一刀切。
	// English: §A0 — sizing is account-scoped now, so the route only requires auth and the handler
	// enforces admin-or-self; adminMiddleware would block self-service edits.
	// §C1-V2 概念库状态（覆盖率/最后同步/失败概念）；admin 只读。
	s.mux.HandleFunc("GET /api/config/concept/status", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleConceptStatus))
	s.mux.HandleFunc("GET /api/config/regime", s.authMiddleware(s.handleGetRegimeConfig))
	s.mux.HandleFunc("POST /api/config/regime", s.authMiddleware(withIgnoredKeys(s.handleSetRegimeConfig)))
	s.mux.HandleFunc("GET /api/config/qmt", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleGetQMTConfig))
	s.mux.HandleFunc("POST /api/config/qmt", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(withIgnoredKeys(s.handleSetQMTConfig)))
	// §SUBSCRIPTION-A（2026-11-01 裁决 4/12）runtime 段行情开关的读写面：覆盖率阈值、量纲系数、
	// 热点池上限、主源档都要能在后台改（改完热更，不必改文件重启）。权限走 config_admin——
	// 这批键管的是"行情从哪来、多旧能用"，不管资金动作；放 trading_admin 会让运维面越扩越宽。
	s.mux.HandleFunc("GET /api/config/runtime", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleGetRuntimeConfig))
	s.mux.HandleFunc("POST /api/config/runtime", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleSetRuntimeConfig)))

	// 模拟盘（纸面交易）：运营数据统一归属管理员（系统级共享），仅管理员可读写；
	// 子账号不操作模拟盘，后端鉴权，前端只负责展示与交互。
	// （Paper trading is operator-owned: admin-only read+write.）
	// 模拟盘为系统级共享的模拟数据（非真实资金），读接口对任一已登录账号开放；
	// 写接口（买入/卖出/清盘/分池配置）仍限管理员，避免越权改动。
	// English: paper is system-scoped simulation data — read endpoints are open to any
	// authenticated user; mutating endpoints stay admin-only.
	s.mux.HandleFunc("GET /api/paper/state", s.authMiddleware(s.handlePaperState))
	s.mux.HandleFunc("GET /api/paper/positions", s.authMiddleware(s.handlePaperPositions))
	s.mux.HandleFunc("GET /api/paper/trades", s.authMiddleware(s.handlePaperTrades))
	s.mux.HandleFunc("GET /api/paper/orders", s.authMiddleware(s.handlePaperOrders))
	s.mux.HandleFunc("GET /api/paper/equity", s.authMiddleware(s.handlePaperEquity))
	s.mux.HandleFunc("GET /api/paper/selfcheck", s.authMiddleware(s.handlePaperSelfCheck))
	// §DYN-T 日内回转（做 T）只读面：纸面账本走引擎（被拦 step 分布只在内存里），
	// 实盘账本读账号私有文件（server 不依赖 engine，损坏如实报 corrupt）。
	// English: read-only §DYN-T surface — paper book from the engine, live book from its file.
	s.mux.HandleFunc("GET /api/paper/t-rounds", s.authMiddleware(s.handlePaperTRounds))
	s.mux.HandleFunc("GET /api/t-live/rounds", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleLiveTRounds))
	// §FUNDS-TODAY（2026-10-28）当日「信号仓 / T 仓」资金一帧：实盘取引擎写下的 funds 帧，
	// 纸面取 TargetReadout；两者都 day-keyed，新交易日首帧前返回 pending（今日尚未定权）。
	// §MULTI-ACCT-B 批5：这条读面按请求者取账（handler 内部 requestUserID 过滤），
	// 所以 quant_trade 与 funds_admin 任一即可——它读不到别人的钱。
	s.mux.HandleFunc("GET /api/funds/today", s.strictAnyPermsMiddleware(auth.PermFundsAdmin, auth.PermQuantTrade)(s.handleFundsToday))
	// §DYN-SIZE v4 目标仓位一帧读数（§8.8 面板展示的唯一出口，全部由账本引擎按下单同式算出）。
	s.mux.HandleFunc("GET /api/paper/target", s.authMiddleware(s.handlePaperTargetReadout))
	// §SIGNAL_CONTROLLER 模拟盘战法开关（白名单语义与实盘 /api/config/qmt.strategies 同构）：
	// 读对已登录账号开放，写限管理员（模拟盘为运营数据）。
	// English: paper strategy whitelist endpoints (read for authed users, write admin-only).
	s.mux.HandleFunc("GET /api/paper/strategies", s.authMiddleware(s.handleGetPaperStrategies))
	s.mux.HandleFunc("POST /api/paper/strategies", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleSetPaperStrategies)))
	// §F-4（20260917 缺陷修复批）模拟盘撮合配置读写：总开关/自动卖出/单笔资金/初始资金/做空预算
	// 改后即热同步（main.go 与 Registry.SetPaperConfig 共用 paper.ConfigFromRules，重启不再是
	// 唯一生效路径）。GET 登录可见，POST 限管理员。
	s.mux.HandleFunc("GET /api/paper/config", s.authMiddleware(s.handleGetPaperConfig))
	s.mux.HandleFunc("POST /api/paper/config", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleSetPaperConfig)))
	// 信号控制器裁定留痕审计（"提醒了为何没成交"一屏定位）。
	// English: signal-controller verdict audit endpoint.
	s.mux.HandleFunc("GET /api/signalctl/verdicts", s.authMiddleware(s.handleSignalVerdicts))
	s.mux.HandleFunc("POST /api/paper/sell", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperSell))
	s.mux.HandleFunc("POST /api/paper/buy", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperBuy))
	// §MULTI-ADMIN：一次性纸面持仓修复（仅 owner；显式 qty/price + confirm，审计留痕）。
	s.mux.HandleFunc("POST /api/paper/adjust", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermFundsAdmin)(s.handlePaperAdjust))
	// §SHORT-4 融券做空手动端点（开仓/买回）
	s.mux.HandleFunc("POST /api/paper/short_open", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperShortOpen))
	s.mux.HandleFunc("POST /api/paper/short_cover", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperShortCover))
	s.mux.HandleFunc("POST /api/paper/reset", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperReset))
	s.mux.HandleFunc("POST /api/paper/pool/reset", s.strictPermMiddleware(auth.PermFundsAdmin, s.handlePaperPoolReset))
	s.mux.HandleFunc("POST /api/paper/pool/config", s.strictPermMiddleware(auth.PermFundsAdmin, withIgnoredKeys(s.handlePaperPoolConfig)))
	// 持仓（运营账本）：读对所有登录用户开放（系统级共享的大盘持仓）；写仅管理员可操作。
	// （Positions: readable by all; writes are admin-only.）
	// §E-1 对账：/api/positions 台账 CRUD/exit 系运营账本 API（前端持仓页实际走 /api/holdings 系），
	// 当前无 UI 调用方；保留供脚本/后续台账页使用（非断链）。
	s.mux.HandleFunc("POST /api/positions", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleCreatePosition))
	s.mux.HandleFunc("PUT /api/positions/{id}", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleUpdatePosition))
	s.mux.HandleFunc("DELETE /api/positions/{id}", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleDeletePosition))
	s.mux.HandleFunc("POST /api/positions/{id}/exit", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleExitPosition))
	s.mux.HandleFunc("GET /api/positions", s.authMiddleware(s.handleListPositions))
	// fix 兼容端点
	s.mux.HandleFunc("GET /api/kline", s.authMiddleware(s.handleFixKLine))
	s.mux.HandleFunc("GET /api/minute", s.authMiddleware(s.handleFixMinute))
	s.mux.HandleFunc("GET /api/signals", s.authMiddleware(s.handleFixSignals))
	// §DECISION-TODAY（2026-10-28）今日动态仓位计算过程（只读；被拦/未下单也返回）。
	// §MULTI-ACCT-B 批5：handler 按 userIDFor(r) 取**自己账号**的决策快照，故 quant_trade 可放行。
	s.mux.HandleFunc("GET /api/signals/decisions", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleSignalDecisions))
	// §TRADE-LIST（2026-11-11）：交易列表 = 全套脑侧规则跑完后的下单信号（stage=placed）。
	s.mux.HandleFunc("GET /api/signals/trades", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleSignalTrades))
	s.mux.HandleFunc("GET /api/status", s.authMiddleware(s.handleFixStatus))
	// §FLOW-INGEST-PUSH（S5）：4 条新路由，两套 token 域互不串门。管理面走 authMiddleware +
	// handler 内 requirePlatform（不挂 strict*，§144 五组计数不变）；采集面走独立 token。
	s.mux.HandleFunc("GET /api/flow/collectors", s.authMiddleware(s.handleGetFlowCollectors))
	s.mux.HandleFunc("POST /api/flow/collectors", s.authMiddleware(s.handlePostFlowCollectors))
	s.mux.HandleFunc("GET /api/flow/collector/control", s.flowCollectorMiddleware(s.handleGetFlowCollectorControl))
	s.mux.HandleFunc("POST /api/flow/ingest", s.flowCollectorMiddleware(s.handlePostFlowIngest))
	s.mux.HandleFunc("GET /api/engine_health", s.authMiddleware(s.handleFixEngineHealth))
	// 消息中心：列表对所有登录用户可读（运营数据系统级共享）；清空/删除为写操作，仅管理员可操作。
	s.mux.HandleFunc("GET /api/alerts", s.authMiddleware(s.handleFixAlerts))
	s.mux.HandleFunc("DELETE /api/alerts", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleClearAlerts))
	s.mux.HandleFunc("DELETE /api/alerts/{id}", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleDeleteAlert))
	// 自选股/持仓：读对所有登录用户开放（系统级共享的大盘自选）；写仅管理员可操作。
	s.mux.HandleFunc("GET /api/holdings", s.authMiddleware(s.handleFixGetHoldings))
	s.mux.HandleFunc("POST /api/holdings", s.strictPermMiddleware(auth.PermFundsAdmin, withIgnoredKeys(s.handleFixSetHoldings)))
	s.mux.HandleFunc("POST /api/holdings/balance", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleFixSetBalance))                    // §P1-11 窄口径改资金
	s.mux.HandleFunc("POST /api/holdings/pnl-offset", s.strictPermMiddleware(auth.PermFundsAdmin, withIgnoredKeys(s.handleFixPnlOffset))) // §E1 盈亏校准入库留痕（清零按钮的正规后端）
	s.mux.HandleFunc("POST /api/holdings/{code}/add", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleFixAddHoldingLot))
	s.mux.HandleFunc("POST /api/holdings/{code}/cost", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleFixSetCost))
	s.mux.HandleFunc("POST /api/holdings/{code}/sell", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleFixSellHolding))
	s.mux.HandleFunc("POST /api/holdings/{code}/close", s.strictPermMiddleware(auth.PermFundsAdmin, s.handleFixCloseHolding))
	s.mux.HandleFunc("GET /api/sector/hot", s.authMiddleware(s.handleFixSectorHot))
	s.mux.HandleFunc("GET /api/sector/hot/records", s.authMiddleware(s.handleSectorHotRecords))
	s.mux.HandleFunc("GET /api/snapshot", s.authMiddleware(s.handleFixSnapshot))
	s.mux.HandleFunc("GET /api/snapshot/hot", s.authMiddleware(s.handleFixHotSnapshot))
	s.mux.HandleFunc("GET /api/evaluations", s.authMiddleware(s.handleFixEvaluations))
	s.mux.HandleFunc("GET /api/ipo/calendar", s.authMiddleware(s.handleFixIPOCalendar))
	s.mux.HandleFunc("GET /api/stock/lookup", s.authMiddleware(s.handleFixStockLookup))
	// §0929FILL-NAME 代码→股票名批量旁证（交易流水页名称列；只读本地 stocks 表，不打行情上游）。
	s.mux.HandleFunc("GET /api/stock/names", s.authMiddleware(s.handleFixStockNames))
	s.mux.HandleFunc("GET /api/depth/{code}", s.authMiddleware(s.handleFixDepth))
	s.mux.HandleFunc("GET /api/news", s.authMiddleware(s.handleFixNews))
	// §H3（2026-09-22 修复批）成员越权写全局收口：showall 开关与 reanalyze 补推都落在
	// **运营账号引擎**的进程内全局状态（ctrlFor 恒取 operatorID，见 server.go ctrlFor 注释），
	// 旧路由只挂 authMiddleware——任何成员可改写 admin 的资讯过滤开关、随时发起全量 LLM
	// 补推（成本/状态污染）。与 /api/action 一起升 adminMiddleware（GET showall 只读不动）。
	// English: §H3 — global-state write endpoints (news showall toggle, reanalyze, manual action)
	// now require admin: they mutate the operator account's in-process engine regardless of caller.
	s.mux.HandleFunc("POST /api/news/showall", s.strictPermMiddleware(auth.PermConfigAdmin, withIgnoredKeys(s.handleNewsShowAllToggle)))
	s.mux.HandleFunc("GET /api/news/showall", s.authMiddleware(s.handleNewsShowAllStatus))
	// 2026-11-10 owner 需求：板块过滤三开关（科创/创业/北交所）。读面账号级 authMiddleware
	// （与 /api/short/status 同姿势）；写面 config_admin（与做多/做空 toggle 同档——
	// 这组开关直接决定哪些板块的信号进交易推荐与提醒，属配置面）。开关落独立 KV 键
	// perUserBoardFilterKey（auth.json 的 per-user 配置存储内新增小节，不动 quant_config_json_v1）。
	s.mux.HandleFunc("POST /api/board-filter/toggle", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleBoardFilterToggle))
	s.mux.HandleFunc("GET /api/board-filter/status", s.authMiddleware(s.handleBoardFilterStatus))
	s.mux.HandleFunc("POST /api/news/reanalyze", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleNewsReanalyze))
	// §M-14（2026-09-22 PM 批清扫）：test-attribution 是运营引擎 Stage2 的手动试跑口，
	// 每次调用消耗老板 LLM key 配额且前端零调用——旧路由只挂 authMiddleware，普通成员
	// 可无限把任意新闻推进 Stage2。与 §H3 同族收权 adminMiddleware（保留端点供 admin 排障，
	// 不删——能力尺寸在，权限收口）。
	// English: §M-14 — Stage2 attribution test endpoint burns LLM quota and has zero frontend
	// callers; raised from authMiddleware to adminMiddleware (kept for admin debugging, gated).
	s.mux.HandleFunc("POST /api/news/test-attribution", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleNewsTestAttribution))
	s.mux.HandleFunc("GET /api/engine/init-status", s.authMiddleware(s.handleEngineInitStatus))
	s.mux.HandleFunc("GET /api/watchlist", s.authMiddleware(s.handleFixGetWatchlist))
	s.mux.HandleFunc("POST /api/watchlist", s.authMiddleware(s.handleFixAddWatchlist))
	s.mux.HandleFunc("DELETE /api/watchlist", s.authMiddleware(s.handleFixRemoveWatchlist))
	// §H3：/api/action 的 ignore 分支写运营账号引擎信号簿（墓碑全局生效）、buy/sell 分支
	// 触实盘下单（内部本已 admin 闸）——路由整体升 adminMiddleware，成员点「忽略」不再能
	// 静默改写他人信号簿；前端信号页忽略按钮对成员隐藏（见 web 侧 isForbidden 兜底）。
	s.mux.HandleFunc("POST /api/action", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleFixAction))
	// §N-2（2026-09-22 傍晚批 §NOTIFYADMIN）档位抬升：/api/notify-test 打的是 server 级单例
	// 通知器（全局 Webhook/推送网关/ntfy 通道，非本用户配置），消息级 LevelHigh——此前只挂
	// authMiddleware，任何登录成员一次 POST 就能向 owner 全部推送通道发实弹，可用噪声淹没真
	// 告警（§C9 把空 stub 升级成真探测时漏抬的档位）。web/src 对该端点零调用，抬 admin 不破坏
	// 现网流程；配套进程内 60s 最小间隔频控 + opslog 审计（见 handleFixNotifyTest）。
	// English: §N-2 — raised to adminMiddleware: the probe fires on the GLOBAL notifier channels
	// with LevelHigh; any logged-in member could previously flood the owner's push channels.
	s.mux.HandleFunc("POST /api/notify-test", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleFixNotifyTest))
	// 实盘交易（AUTO_TRADING_PLAN M1）：持仓页实盘 tab 拉真实持仓/建议/执行 + 网关回报/状态。
	// English: live trading (AUTO_TRADING_PLAN M1) — live tab real positions/advice/execute + gateway report/state.
	// §GAP1.8/1.10 实盘端点收权：实盘账本/建议/手动执行仅 admin（单一实盘账户归属老板账号，
	// 堵住"任意登录用户看同一份实盘持仓/临时账号触发真实下单"的越权面）。
	// English: §GAP1.8/1.10 — real-book endpoints are admin-only (single live account owned by the
	// admin), closing the any-user-reads-real-positions / temp-account-fires-orders surface.
	// §MULTI-ACCT-B 批5（2026-11-02）量化交易权限位 quant_trade：
	// 下面这组「自己的实盘读面 + 自己的实盘动作」由 strictPermMiddleware(trading_admin)
	// 换成 strictAnyPermsMiddleware(trading_admin, quant_trade)（funds/today 那一枚配的是
	// funds_admin，同批换成 funds_admin 或 quant_trade）。
	// **不变量：路由条数一条不减、handler 一个不动，只换中间件**——
	// 运营账号（持 trading_admin）的可达面与此前逐字节一致，区别只在于成员号凭 quant_trade
	// 也能进自己那一本账。勘误/通道切换/人工改判/结算/风险闸/advice/execute/跨账号
	// 仍锁在 trading_admin（或 user_admin+trading_admin），见下方未改的那几条。
	// 2026-11-10 owner 需求（需求2 全用户手动持仓维护）：实盘账读端点从 strictAnyPerms
	// （trading_admin/quant_trade）放宽为账号级 authMiddleware——facai2026 等无物理机账号
	// 也要能读到自己那本账并手动增删改实盘持仓。归属严格按 requestUserID（handleRealPositions
	// 逐行按 uid 过滤），A 永远读不到 B 的账；敏感写路径（advice/execute/通道切换/改判）的
	// admin 守卫原样保留。
	// English: the real-book read endpoint is account-scoped auth now (owner 2026-11-10: users
	// without a physical machine must be able to maintain their own live book); every privileged
	// write path keeps its strict guard.
	s.mux.HandleFunc("GET /api/positions/real", s.authMiddleware(s.handleRealPositions))
	// §HOLD-ONLY 2026-12-08：锁仓/防守标记是人工事实，读面按账号、写面与持仓编辑同档。
	s.mux.HandleFunc("GET /api/positions/flags", s.authMiddleware(s.handlePositionFlags))
	s.mux.HandleFunc("PATCH /api/positions/{code}/flags", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleSetPositionFlag))
	s.mux.HandleFunc("GET /api/positions/advice", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleRealAdvice))
	s.mux.HandleFunc("POST /api/positions/execute", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleExecuteAction))
	s.mux.HandleFunc("POST /api/qmt/report", s.qmtReportMiddleware(s.handleQMTReport))
	s.mux.HandleFunc("POST /api/qmt/box-activate", s.handleQMTBoxActivate) // §405 匿名一次性激活换账号自有钥匙+短期会话
	// §CARRIER-UPDATE（2026-11-05 载体更新，外脑化 B2）：QMT **内置策略**从 11-05 起不能读文件、
	// 不能连网络，那个真正装着战法的载体文件结构上无法自更新——能替它做这件事的只有同一台
	// 物理机上那个普通本地进程（qmt_gateway/carrier_updater.py，由另一个 agent 负责）。
	// 这两条盒子侧路由因此**必须与 /api/qmt/report 同一条鉴权腿**：认的是那把账号级网关钥匙
	// （qmtReportMiddleware），归属由钥匙反查得出，请求体/查询串里自报的 user_id 一律不信
	// （§安全 T1 / §TOKEN-PERAACCT 同口径）。一把钥匙只服务一根腿（B-N1），所以"哪根腿在问"
	// 与"该给它看哪份清单"是同一个答案。
	// 三条刻意的设计，别当冗余删掉：
	//   · GET 只读、幂等、零状态推进——盒子按 cron 一小时可能问好几次，一次点击只该被点击置位；
	//   · 清单读不出/期望版没填齐 ⇒ ok=false + request_state=unknown（"不知道"不许折成"已一致"，
	//     那是本仓反复出现的那类折叠：§STARVE-STALE 的 J0、§0925EVE-W3-E 的"读不到不装已知"）；
	//   · 回执按 pending→acked/failed 单向推进，且版本必须对得上当前期望版（迟到回执不许吃格）。
	// 产物字节这一半本批没做（清单只带 SHA256；将来加下载路由的三条硬边界写在
	// internal/server/carrier.go 的 carrierArtifactsDirName 注释上）。
	// §115/契约台账牵连：新增 3 条路由（本组 2 条 + 下面运营侧 1 条），台账同批补 3 行。
	s.mux.HandleFunc("GET /api/qmt/carrier/manifest", s.qmtReportMiddleware(s.handleCarrierManifestGet))
	s.mux.HandleFunc("POST /api/qmt/carrier/ack", s.qmtReportMiddleware(s.handleCarrierAckPost))
	// 运营侧的人工触发：点一下「更新载体」= 把该账号的 request_state 置成 pending，
	// 下一次盒子轮询时由那台机器自己的脚本停策略/写文件/重启（**广州不动任何机器**）。
	// 这是**状态变更的控制动作**，所以只认 trading_admin（与通道切换 POST /api/qmt/broker 同档）；
	// 跨账号代点另加 user_admin，判据与 /api/admin/users/{id}/config/qmt 同源（在 handler 内按
	// 显式位再判一次，不在这里合并成"任一位放行"——那会把别人的机器变成谁能碰都行）。
	// 读数面（期望版/请求态/最近回执）不在这条上，走 GET /api/qmt/state 的 carrier 键增量。
	s.mux.HandleFunc("POST /api/qmt/carrier/update", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleCarrierUpdatePost))
	s.mux.HandleFunc("POST /api/qmt/carrier/force-report", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleCarrierForceReportPost))
	// §PARAMS-AUDIT（2026-12-11 ITEM-①）：烘参逐键 diff 只读读面（与 /carrier/update 同族）。
	s.mux.HandleFunc("GET /api/qmt/carrier/params-diff", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleCarrierParamsDiff))
	// QMT 实盘状态/成交：§MULTI-ACCT-B 批5 起 quant_trade 也能读**自己账号**的这两本账
	// （handler 全按 userIDFor(r) 过滤，跨账号视图仍只有运营侧的 trading_admin 拿得到）。
	s.mux.HandleFunc("GET /api/qmt/state", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTState))
	s.mux.HandleFunc("GET /api/qmt/trades", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTTrades))
	// §TRADE-LEDGER（2026-11-13）：交易台账（一行=一笔买入成交+闭环进度），权限面与 trades 同族。
	s.mux.HandleFunc("GET /api/qmt/trade-results", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleTradeResults))
	// §2.12（2026-11-04 外脑化 B1'）手动维护账：桥 11-05 断后持仓/可用资金不再由柜台自动上报，
	// owner 在量仔里手工维护，量仔据此继续出信号卡。
	// **账号级 authMiddleware，刻意不落严格位**（§PLAN_EXTERNAL_BRAIN_IMPL §2.12 原文「不落严格位」）：
	// 这是"成员维护自己的声称值"，不是实盘动作也不是实盘账本；挂 quant_trade/trading_admin 才能录，
	// 等于把"桥断了以后先把手上的票记进量仔"这条止血通道一起锁进实盘权限面。
	// 三条边界（按 requestUserID 归属／绝不写进 real_* 柜台输入表、经 resolver 显式选源参与买卖硬闸／请求体 user_id 一律不信）
	// 与"为什么不给 real_positions 加 source 列"的论证都在 internal/server/manual_book.go 文件头，
	// 行为锁见 manual_book_test.go。
	// §115/契约台账牵连：路由 +1、台账 +1 行、前端调用 +1（web/src/api/index.js: saveManualBook）。
	s.mux.HandleFunc("POST /api/qmt/manual-positions", s.authMiddleware(s.handleManualPositionsPost))
	// §4.2（2026-11-04 外脑化 B1 第二腿）人工回执：11-05 桥断后券商 App 手敲单的
	// 成交/撤单/未成交由成员本人回填，量仔据此推进 orders/fills 两本账。
	// **账号级 authMiddleware，刻意不落严格位**（与上一行 manual-positions 同取向）：
	// 这是"成员回填自己账号的回执"，挂任何严格位等于把桥断后唯一的收账通道锁进实盘权限面；
	// 归属严格按 requestUserID，别人的 signal_id 403、查无 404、同键重放 409，
	// 且**绝不写账户资产两列**（金额红线）。行为锁与函数体静态负锁见 handlers_qmt_receipt_test.go。
	// §115/契约台账牵连：路由 +1、台账 +1 行（无 UI 待补），前端调用不增。
	s.mux.HandleFunc("POST /api/qmt/order-receipt", s.authMiddleware(s.handleQMTOrderReceipt))
	// §U-2 当日委托列表（撤单 UI 的 order_id 来源）
	s.mux.HandleFunc("GET /api/qmt/orders", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTOrders))
	// §R4-1 kill-switch 与手动撤单：资损级动作，但**作用域只有当前登录账号**
	// （halted 落账号级配置、撤单走该账号自己的控制器），所以 quant_trade 与 trading_admin 同级放行。
	s.mux.HandleFunc("POST /api/qmt/halt", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTHalt))
	s.mux.HandleFunc("POST /api/qmt/cancel/{order_id}", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTCancel))
	// §QMT-DUAL：网关 active 通道（miniqmt=xt / qmt=queued）读取与切换（仅 admin）
	// §FRIEND-LEG-READ（11-03 owner 裁）：GET 这条并进"任一"组——它按请求者取自己那台网关的
	// 通道态（含批 4 的契约三读数），朋友只持 quant_trade 时也应当看得见"我这台腿契约符不符"；
	// POST（切通道）继续 trading_admin 独占，注册面上一 GET 一 POST 挨着，负锁按方法分条判。
	s.mux.HandleFunc("GET /api/qmt/broker", s.strictAnyPermsMiddleware(auth.PermTradingAdmin, auth.PermQuantTrade)(s.handleQMTBroker))
	s.mux.HandleFunc("POST /api/qmt/broker", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTBrokerSwitch))
	// §0925EVE-W3-G（FIX_PLAN ⑫ C3）第三态「待核对」人工收敛出口（仅 admin：人工改判
	// 委托终态是特权动作，每次尝试落 opslog.Audit）：清单透传 + 确认转发网关。
	// English: admin-only pending-review list and manual order-confirm passthrough.
	s.mux.HandleFunc("GET /api/qmt/pending-review", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTPendingReview))
	// §FIX-20261028-F06：收盘对账读数（透传网关 /admin/status 的 close_snapshot）
	s.mux.HandleFunc("GET /api/qmt/close-snapshot", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTCloseSnapshot))
	s.mux.HandleFunc("POST /api/qmt/order-confirm", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTOrderConfirm))
	// §WS-B：券商交割单三方对账（触发 + 历史查询，仅 admin）
	s.mux.HandleFunc("POST /api/qmt/settle", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTSettle))
	s.mux.HandleFunc("GET /api/qmt/settle/history", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleQMTSettleHistory))
	// §FILL-AMEND（2026-09-23）历史错账的人工逐笔勘误 + 守恒自检（仅 admin：实盘账本族端点
	// 本就 admin-only，且勘误是"人工改判账目口径"的资损级动作）。
	// 提交→批准两步分离，批准前是影子态（不影响任何数字）；apply/revoke 各一条审计留痕。
	// English: §FILL-AMEND — admin-only human correction channel (submit → approve → optional
	// revoke) plus the read-only conservation self-check.
	s.mux.HandleFunc("GET /api/qmt/fill-amendments", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleListFillAmendments))
	s.mux.HandleFunc("POST /api/qmt/fill-amendments", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleCreateFillAmendment))
	s.mux.HandleFunc("POST /api/qmt/fill-amendments/{id}/apply", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleApplyFillAmendment))
	s.mux.HandleFunc("POST /api/qmt/fill-amendments/{id}/revoke", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleRevokeFillAmendment))
	s.mux.HandleFunc("GET /api/qmt/fills/conservation", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleFillConservation))
	// §WS-C：风控闸口状态（命中明细 + 开关状态，仅 admin）
	s.mux.HandleFunc("GET /api/risk/gates", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleRiskGates))
	// §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）：仓位帽三层只读一致性自检（只报告，不改值）。
	// English: §CAP-CONSISTENCY read-only position-cap consistency self-check.
	s.mux.HandleFunc("GET /api/risk/caps", s.strictPermMiddleware(auth.PermTradingAdmin, s.handleRiskCaps))
	// §WS-E 敏感管线隔离：llm-debug / stage-records 含运营账号 LLM 密钥池与全链路日志，
	// 仅管理员可见（子账号 403）。English: §WS-E sensitive-pipeline isolation — these endpoints expose
	// the operator's LLM key pool and full pipeline logs, so they are admin-only.
	s.mux.HandleFunc("GET /api/llm-debug", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleLLMDebug))
	s.mux.HandleFunc("POST /api/consult", s.authMiddleware(s.handleConsult))
	s.mux.HandleFunc("GET /api/consult/history", s.authMiddleware(s.handleConsultHistory))
	s.mux.HandleFunc("DELETE /api/consult/history", s.authMiddleware(s.handleClearConsultHistory))
	// §DAILY_REVIEW 手动触发当前账号的盘后持仓 LLM 复盘（同步执行，返回复盘股票数；正常每日自动跑亦存在）。
	s.mux.HandleFunc("POST /api/review/positions", s.authMiddleware(s.handleTriggerPositionReview))
	s.mux.HandleFunc("GET /api/consult/pro-mode", s.authMiddleware(s.handleGetConsultProMode))
	s.mux.HandleFunc("PUT /api/consult/pro-mode", s.authMiddleware(withIgnoredKeys(s.handleSetConsultProMode)))
	// §WS-E 敏感管线隔离：stage-records 暴露运营账号全链路 stage 记录，仅管理员可见（子账号 403）。
	s.mux.HandleFunc("GET /api/stage-records", s.strictPermMiddleware(auth.PermOpsAdmin, s.handleStageRecords))
	// signal-logs 是各账号自己的信号批次读面（handler 按请求者取引擎），不属运营特权面。
	s.mux.HandleFunc("GET /api/signal-logs", s.authMiddleware(s.handleSignalLogs))
	// B5 研究候选审批（仅拥有 research_approve 权限位或 admin 可操作；列表可见）
	s.mux.HandleFunc("GET /api/scheduler/status", s.authMiddleware(s.handleSchedulerStatus))
	// §PRECALC（2026-11-11）：同花顺 key 前台配置（admin/config_admin），研究库主源 key。
	s.mux.HandleFunc("GET /api/admin/research/hithink-key", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminGetHithinkKey))
	s.mux.HandleFunc("POST /api/admin/research/hithink-key", s.strictAllPermsMiddleware(auth.PermUserAdmin, auth.PermConfigAdmin)(s.handleAdminSetHithinkKey))
	s.mux.HandleFunc("GET /api/research/task/{id}/log", s.authMiddleware(s.handleResearchTaskLog))
	s.mux.HandleFunc("GET /api/research/event-factor", s.authMiddleware(s.handleResearchEventFactor))
	s.mux.HandleFunc("GET /api/research/progress", s.permMiddleware(auth.PermResearchApprove, s.handleResearchProgress))
	s.mux.HandleFunc("GET /api/research/factors", s.authMiddleware(s.handleResearchFactors))
	// §TQ-RISKMODEL（2026-12-30）账号级只读组合风险日报（仅 caller 当前 uid，不出家庭聚合）
	s.mux.HandleFunc("GET /api/research/portfolio-risk", s.authMiddleware(s.handleResearchPortfolioRisk))
	// §CAPITAL-TURNOVER-OBS（2026-12-31）持仓年龄/20 日周转/信号热度只读看板（仅 caller uid）
	s.mux.HandleFunc("GET /api/positions/capital-health", s.authMiddleware(s.handleCapitalHealth))
	s.mux.HandleFunc("GET /api/research/candidates", s.permMiddleware(auth.PermResearchApprove, s.handleResearchCandidates))
	s.mux.HandleFunc("GET /api/research/strategy-survey", s.permMiddleware(auth.PermResearchApprove, s.handleStrategySurvey)) // §STRATEGY-SURVEY-UI
	// §W10 板块四象限只读读面（观测/评估/影子参数），与候选审批同一权限位。
	s.mux.HandleFunc("GET /api/research/sector-quadrant/obs", s.permMiddleware(auth.PermResearchApprove, s.handleSectorQuadrantObs))
	s.mux.HandleFunc("GET /api/research/sector-quadrant/evals", s.permMiddleware(auth.PermResearchApprove, s.handleSectorQuadrantEvals))
	s.mux.HandleFunc("GET /api/research/sector-quadrant/shadow", s.permMiddleware(auth.PermResearchApprove, s.handleSectorQuadrantShadow))
	s.mux.HandleFunc("POST /api/research/candidates/batch", s.permMiddleware(auth.PermResearchApprove, s.handleResearchCandidatesBatch))
	s.mux.HandleFunc("POST /api/research/candidates/{id}/approve", s.permMiddleware(auth.PermResearchApprove, s.handleResearchApprove))
	s.mux.HandleFunc("POST /api/research/candidates/{id}/reject", s.permMiddleware(auth.PermResearchApprove, s.handleResearchReject))
	s.mux.HandleFunc("POST /api/research/candidates/{id}/grayscale", s.permMiddleware(auth.PermResearchApprove, s.handleResearchGrayscale))
	s.mux.HandleFunc("POST /api/research/candidates/{id}/arm", s.permMiddleware(auth.PermResearchApprove, s.handleResearchArmTransition))
	s.mux.HandleFunc("POST /api/research/candidates/{id}/backtest", s.permMiddleware(auth.PermResearchApprove, s.handleCandidateBacktest))
	s.mux.HandleFunc("GET /api/research/backtest/{id}", s.authMiddleware(s.handleBacktestStatus))
	// §D-1 夜间信号质量研究报告历史（正文跨账号聚合，admin-only）
	s.mux.HandleFunc("GET /api/research/paper-reports", s.strictPermMiddleware(auth.PermTradingAdmin, s.handlePaperResearchReports))
	// 阶段3.2 回测运行控制：取消（kill+interrupted，断点缓存可续跑）/ 暂停（SIGSTOP）/ 继续（SIGCONT）
	s.mux.HandleFunc("POST /api/research/backtest/{id}/cancel", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestCancel))
	s.mux.HandleFunc("POST /api/research/backtest/{id}/pause", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestPause))
	s.mux.HandleFunc("POST /api/research/backtest/{id}/resume", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestResume))
	// 回测任务中心：运行中任务列表（前端刷新后恢复轮询）+ 全部任务列表（回测 tab 进度查看，含夜间全量）
	// English: backtest task center — running-job list (for frontend polling recovery after a refresh)
	// and the full job list (backtest tab progress view, including nightly runs).
	s.mux.HandleFunc("GET /api/research/backtest/running", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestRunning))
	s.mux.HandleFunc("GET /api/research/backtest/list", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestList))
	// 战法库（因子战法）：列出已应用 + 启用/禁用/删除 + 重命名 + 效果监测 + 全量回测全局开关
	s.mux.HandleFunc("GET /api/research/library", s.permMiddleware(auth.PermResearchApprove, s.handleResearchLibrary))
	// §SIZING-EVO 仓位进化面板：只读（开关/影子库进度/灰度判定/生效配置/净流入档位/最近运行报告）
	// English: sizing-evolution panel — read-only status (switches, shadow-store progress, verdicts,
	// applied config, flow bands, last run reports).
	s.mux.HandleFunc("GET /api/research/sizing-evo", s.permMiddleware(auth.PermResearchApprove, s.handleSizingEvoStatus))
	// 阶段3.4 战法库回测入口：对战法库一条已应用规则跑历史回放回测（异步，结果进回测 tab）
	s.mux.HandleFunc("POST /api/research/library/{id}/backtest", s.permMiddleware(auth.PermResearchApprove, s.handleLibraryBacktest))
	// §P2-f 参数优化：入队扫参 / 列表 / 审批（写规则覆盖+热重载）/ 淘汰
	s.mux.HandleFunc("POST /api/backtest/optimize", s.permMiddleware(auth.PermResearchApprove, s.handleOptimizeEnqueue))
	// §D1 各战法独立寻优参数池：列表 + 保存（审批权限，服务端组合数护栏校验）
	s.mux.HandleFunc("GET /api/research/sweep-pools", s.permMiddleware(auth.PermResearchApprove, s.handleSweepPoolList))
	s.mux.HandleFunc("PUT /api/research/sweep-pools", s.permMiddleware(auth.PermResearchApprove, s.handleSweepPoolUpsert))
	// §回测自动增强 A0：回测引擎增强配置（研究库 backtest_settings 单行 JSON，入队注入 payload）
	// English: backtest enhancement settings endpoints (single-row JSON store, payload injection on enqueue).
	s.mux.HandleFunc("GET /api/research/backtest-config", s.permMiddleware(auth.PermResearchApprove, s.handleBacktestConfigGet))
	s.mux.HandleFunc("PUT /api/research/backtest-config", s.permMiddleware(auth.PermResearchApprove, withIgnoredKeys(s.handleBacktestConfigPut))) // §F2 B 类 19 端点补齐
	s.mux.HandleFunc("GET /api/research/optimizations", s.permMiddleware(auth.PermResearchApprove, s.handleOptimizationList))
	s.mux.HandleFunc("POST /api/research/optimizations/{id}/approve", s.permMiddleware(auth.PermResearchApprove, s.handleOptimizationApprove))
	s.mux.HandleFunc("POST /api/research/optimizations/{id}/reject", s.permMiddleware(auth.PermResearchApprove, s.handleOptimizationReject))
	s.mux.HandleFunc("POST /api/research/library/{id}/enable", s.permMiddleware(auth.PermResearchApprove, s.handleResearchLibraryToggle("enable")))
	s.mux.HandleFunc("POST /api/research/library/{id}/disable", s.permMiddleware(auth.PermResearchApprove, s.handleResearchLibraryToggle("disable")))
	s.mux.HandleFunc("POST /api/research/library/{id}/delete", s.permMiddleware(auth.PermResearchApprove, s.handleResearchLibraryDelete))
	s.mux.HandleFunc("POST /api/research/library/{id}/rename", s.permMiddleware(auth.PermResearchApprove, withIgnoredKeys(s.handleResearchLibraryRename)))
	s.mux.HandleFunc("GET /api/research/backtest-toggle", s.authMiddleware(s.handleResearchBacktestToggle))
	s.mux.HandleFunc("POST /api/research/backtest-toggle", s.permMiddleware(auth.PermResearchApprove, withIgnoredKeys(s.handleResearchBacktestToggle)))
	// §WS-H C2 参数版本化：历史快照列表（auth 可见）+ 回滚（admin 专属，原子恢复+审计）
	// §E-1 对账：配置快照/回滚 API 面已就绪但 UI 未接（docs/DEFECT_FIX_PLAN_20260917 E-1 台账），按需接。
	s.mux.HandleFunc("GET /api/research/strategies/snapshots", s.authMiddleware(s.handleStrategySnapshots))
	s.mux.HandleFunc("POST /api/research/strategies/rollback", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleStrategyRollback))
	// §WS-K 维4 配置历史/回滚：快照+diff 列表（admin）、回滚恢复（admin）
	s.mux.HandleFunc("GET /api/config/history", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleConfigHistory))
	s.mux.HandleFunc("POST /api/config/rollback", s.strictPermMiddleware(auth.PermConfigAdmin, s.handleConfigRollback))
	// §WS-F C4a SSE 建链票据签发端点（需认证）；SSE 建链用 /api/events?ticket=xxx（60s 有效，§M5 起 TTL 内可复用）。
	// ── SSE 事件流：建链端点自带票据校验（不走 authMiddleware，因 EventSource 无法带 Authorization 头）──
	s.mux.HandleFunc("POST /api/events/ticket", s.authMiddleware(s.handleSSETicket))
	s.mux.HandleFunc("GET /api/events", s.sseTicketMiddleware(s.handleFixSSE))
}

// maxBodyBytes 请求体大小上限：64KB（防超大 body 打爆内存，正常业务请求远小于此）。
// （maxBodyBytes caps request bodies at 64KB to prevent memory exhaustion.）
const maxBodyBytes = 64 << 10

// Serve 启动 HTTP 服务监听指定地址。
// Serve 启动 HTTP 服务。§WS-F B4：若设置 QUANT_TLS_CERT 与 QUANT_TLS_KEY 则启用 HTTPS
// （可选本地直连加密；生产公网仍以 Caddy TLS 终结为准，见 deploy/caddy/guangzhou.conf）。
// 文档强制约定：公网部署必须经 TLS（Caddy）暴露，禁止明文 8080 直连公网。
// English: Serve starts the HTTP server. If QUANT_TLS_CERT/QUANT_TLS_KEY are set, it serves HTTPS.
// Production TLS termination stays with Caddy; plaintext 8080 must never be exposed to the public net.
func (s *Server) Serve(addr string) error {
	// 读取 TLS 证书/私钥环境变量：两者齐备则走 HTTPS 直连（本地加密）；否则明文 HTTP
	cert, key := os.Getenv("QUANT_TLS_CERT"), os.Getenv("QUANT_TLS_KEY")
	if cert != "" && key != "" {
		log.Printf("HTTPS server starting on %s (TLS: %s)", addr, cert)
		return http.ListenAndServeTLS(addr, cert, key, s.chain(s.muxWithJSONErrors()))
	}
	log.Printf("HTTP server starting on %s", addr)
	return http.ListenAndServe(addr, s.chain(s.muxWithJSONErrors()))
}

// ServeListener 使用已创建的监听器启动 HTTP 服务。
// 与 Serve 的区别：监听器由调用方预先绑定（端口占用自动顺延后拿到的 listener），
// 复用同一对象服务请求，避免"先探测端口再 ListenAndServe"的 bind 竞争。
// English: serves HTTP on a pre-bound listener. Unlike Serve, the listener is created by the caller
// (e.g. after auto port-switching) and reused for serving, avoiding the bind race of
// "probe the port, then ListenAndServe".
func (s *Server) ServeListener(ln net.Listener) error {
	log.Printf("HTTP server serving on %s", ln.Addr().String())
	return http.Serve(ln, s.chain(s.muxWithJSONErrors()))
}

// ServeHTTP 实现 http.Handler 接口，供 httptest / 内嵌路由直接驱动（测试与复用场景）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.chain(s.muxWithJSONErrors()).ServeHTTP(w, r)
}

// ── Auth handlers ──

// handleRegister 处理 POST /auth/register：创建用户并返回 token 与用户 ID。
// 用户名/密码缺失返回 400；用户名已存在返回 409。
func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	// §D7-B 自助注册已关闭（owner 2026-08-26 拍板）：公网部署下匿名开户是隔离体系的天窗，
	// 账号一律由管理员在后台"用户管理"页创建后线下交付账密。
	// English: self-registration disabled by decision D7-B — accounts are admin-created only.
	writeError(w, 403, "注册已关闭：账号由管理员在后台创建，请联系管理员")
}

// handleTemp 处理 POST /auth/temp：创建有效期 14 天的临时演示账号，返回 token/ID/过期时间。
// §GAP2-W2：临时号同样必须携带有效邀请码——匿名领 token 是隔离违例的头号放大器，此处关闸。
func (s *Server) handleTemp(w http.ResponseWriter, r *http.Request) {
	// §D7-B 匿名临时号与注册同批关闭——此前匿名领 14 天 token 是隔离违例的头号放大器。
	// English: anonymous temp accounts are closed together with registration (decision D7-B).
	writeError(w, 403, "注册已关闭：临时账号功能已停用，请联系管理员创建正式账号")
}

// loginReq 登录请求体：用户名 + 密码 + 可选第二因子（TOTP 6 位码或恢复码）。
type loginReq struct {
	Username string `json:"username"` // 用户名
	Password string `json:"password"` // 密码
	Code     string `json:"code"`     // §EVAL07 第二因子（MFA 未启用时可空）
}

// handleLogin 处理 POST /auth/login（/api/auth/login 同路由）：校验凭据并返回 token/ID/账号名。
// 凭据错误返回 401。§A4 频控 10 次/分/IP（防撞库+bcrypt CPU 放大 DoS）；
// 错误文案统一 "invalid credentials"（此前区分"用户不存在/密码错"可枚举用户名）。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("login|"+clientIP(r), 10, time.Minute) {
		// §FIX-3：429 一律走统一出口（带 Retry-After 重试窗口），不再裸吐无头 429。
		rejectRateLimit(w, time.Minute)
		return
	}
	var req loginReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if req.Username == "" || req.Password == "" {
		writeError(w, 400, "username and password required")
		return
	}
	user, err := s.auth.LoginWithTOTP(req.Username, req.Password, req.Code)
	if err != nil {
		// §EVAL07 第二因子分码：仅在口令/账号状态均通过后出现（防枚举底线不变）。
		if errors.Is(err, auth.ErrMFARequired) {
			opslog.Audit("login", clientIP(r), req.Username, "fail:mfa_required")
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{
				"error": "mfa_required", "message": "需要两步验证码", "mfa_required": true,
			})
			return
		}
		if errors.Is(err, auth.ErrMFANotEnrolled) {
			opslog.Audit("login", clientIP(r), req.Username, "fail:mfa_not_enrolled")
			writeJSON(w, http.StatusForbidden, map[string]interface{}{
				"error": "mfa_not_enrolled", "message": "账号未绑定两步验证器，请联系管理员", "mfa_required": true,
			})
			return
		}
		if errors.Is(err, auth.ErrMFAInvalidCode) {
			opslog.Audit("login", clientIP(r), req.Username, "fail:mfa_invalid")
			writeJSON(w, http.StatusForbidden, map[string]interface{}{
				"error": "mfa_invalid", "message": "验证码错误或已过期", "mfa_required": true,
			})
			return
		}
		// §FIX-20261028-F04（2026-10-29）：账号"到期/停用"与"口令错"必须**分码**。
		// 旧实现把 auth 已经分好的三种失败（Manager.Login 返回 account expired / account disabled /
		// wrong password，见 auth.go:873-883）整体丢掉，统一写 401 invalid credentials ⇒
		// 账号到期时用户看到的是"账号或密码不正确"，没有任何续期引导（本轮 UAT 就因此把自己
		// 锁在门外 15 分钟）。
		// 防枚举底线（§F6-20261114）：**只有"用户名存在且口令正确"才会出现 403 分码**
		// （auth.go 的 bcrypt 校验在 Enabled/expired 判定之前），错口令一律 401 同形。
		if code, text := loginFailureCode(err); code != "" {
			opslog.Audit("login", clientIP(r), req.Username, "fail:"+code)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": code, "message": text})
			return
		}
		// §A4 统一文案：不区分"用户不存在/密码错"，阻断用户名枚举
		// §WS-F C1 审计：登录失败留痕（actor 用 clientIP 而非用户名，防枚举用户名单）
		opslog.Audit("login", clientIP(r), req.Username, "fail")
		writeError(w, 401, "invalid credentials")
		return
	}
	// §EVAL07：登录成功同时下发 httpOnly cookie 会话；旧客户端仍拿 JSON token。
	setSessionCookie(w, r, user.Token, auth.SessionTTL())
	cookieMode := strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Use-Cookie")), "1")
	opslog.Audit("login", user.ID, req.Username, "ok")
	resp := map[string]interface{}{
		"id":      user.ID,
		"account": user.Username,
		"role":    user.Role,
		"perms":   user.Perms,
		// §F-11：会话到期时刻唯一来源＝issueSession 写进 Session.Exp（同步到 user.TokenExp）。
		// 不要与 User.ExpiresAt（账号到期）或 SSE 查询票据到期（分钟级）混用。
		"expires_at": time.Unix(user.TokenExp, 0).Format(time.RFC3339),
		// §0926E2E-W2B：SSE `?token=` 遗留通道退役预告——旧客户端（APK）登录即拿到退役日期，
		// 截止前留有一个版本周期的升级窗口（web 端自 §WS-F C4a 起已走票据、与此无关）。
		// 只加字段不改任何既有键，宽松解码的老客户端不受影响。
		"sse_query_token_expires_at": sseQueryTokenDeadline.Format(time.RFC3339),
	}
	if !cookieMode {
		resp["token"] = user.Token
	}
	writeJSON(w, 200, resp)
}

// handleLogout 处理 POST /api/auth/logout：吊销当前 Authorization 头或会话 cookie 对应的服务端会话，
// 并清除 quant_session cookie（§EVAL07）。
// §D7 修复：退出必须回收 Sessions 中的哈希条目——只清客户端 localStorage 会让令牌
// 在服务端一直有效到 TTL，任何拿到旧请求头的路径（浏览器历史/代理日志）都能续命。
// 幂等：已吊销也返回 200（前端 logout 常因网络重试重复调用）。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	tok, _ := sessionTokenFromRequest(r)
	uid := requestUserID(r)
	ok := s.auth.RevokeSession(tok)
	clearSessionCookie(w, r)
	opslog.Audit("logout", uid, uid, map[bool]string{true: "ok", false: "noop"}[ok])
	writeJSON(w, 200, map[string]bool{"revoked": ok})
}

// ── Setup handlers ──

// handleSetupStatus 处理 GET /setup：返回系统是否已完成初始化（用于前端引导首次配置）。
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	initialized := s.auth.IsInitialized()
	writeJSON(w, 200, map[string]bool{"initialized": initialized})
}

// setupReq 首次初始化配置请求体：管理员账号 + LLM 参数 + Tushare token。
type setupReq struct {
	Username     string `json:"username"`      // 管理员用户名
	Password     string `json:"password"`      // 管理员密码
	LLMApiURL    string `json:"llm_api_url"`   // LLM 接口地址
	LLMApiKey    string `json:"llm_api_key"`   // LLM 接口密钥
	TushareToken string `json:"tushare_token"` // Tushare 数据平台 token
	SetupToken   string `json:"setup_token"`   // §P1-5 初始化令牌（SETUP_TOKEN 开启时必填）
}

// handleSetupSubmit 处理 POST /setup：完成首次初始化。
// 创建管理员账号，将非空的 LLM/Tushare 配置写入用户配置，并标记系统已初始化。
// §A6 改造：检查-创建-标记经 Manager.SetupInitialAdmin 原子完成（此前 IsInitialized 与
// CreateUser 之间存在 TOCTOU，并发双请求可产生两个 admin）；已初始化返回 400。
func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow("setup|"+clientIP(r), 5, time.Minute) {
		// §FIX-3：429 一律走统一出口（带 Retry-After 重试窗口），不再裸吐无头 429。
		rejectRateLimit(w, time.Minute)
		return
	}

	var req setupReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}

	// §P1-5 SETUP_TOKEN 守卫：环境变量已配置时，POST /setup 必须携带匹配令牌，否则拒绝抢跑初始化。
	if s.setupToken != "" {
		provided := req.SetupToken
		if provided == "" {
			provided = r.Header.Get("X-Setup-Token")
		}
		if !hmac.Equal([]byte(provided), []byte(s.setupToken)) {
			writeError(w, 401, "setup token required")
			return
		}
	}

	if req.Username == "" || req.Password == "" {
		writeError(w, 400, "username and password required")
		return
	}

	// 只有空库未初始化时才允许建首个管理员；已初始化一律 409，防止覆盖既有账号口令。
	user, err := s.auth.SetupInitialAdmin(req.Username, req.Password)
	if err != nil {
		// §S01：弱口令是客户端输入问题，映射 400（旧口径落到 500）。
		if errors.Is(err, auth.ErrWeakPassword) {
			writeError(w, 400, err.Error())
			return
		}
		if strings.Contains(err.Error(), "already initialized") {
			writeError(w, 409, "already initialized")
			return
		}
		writeError(w, 500, err.Error())
		return
	}

	// 初始化时顺带提交的三方凭据按用户维度落 auth 配置；空值跳过，绝不覆盖成空串。
	if req.LLMApiURL != "" {
		s.auth.SetConfig(user.ID, "llm_api_url", req.LLMApiURL)
	}
	if req.LLMApiKey != "" {
		s.auth.SetConfig(user.ID, "llm_api_key", req.LLMApiKey)
	}
	if req.TushareToken != "" {
		s.auth.SetConfig(user.ID, "tushare_token", req.TushareToken)
	}

	writeJSON(w, 200, map[string]interface{}{
		"token": user.Token,
		"id":    user.ID,
	})
}

// ── API handlers ──

// handleHealth 处理 GET /api/health：健康检查，恒返回 {"status":"ok"}。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleLivez §F-13：只回答“进程活着”，匿名可拨，供第三方拨测。
// 红线：只出 ok + build（构建指纹），不出任何业务数据/凭据/绝对路径。
func (s *Server) handleLivez(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{"ok": true, "build": s.buildCommit})
}

// handleReadyz §F-13：进程就绪（db/market），任一坏回 503。
// gateway 取运营账号 QMT 控制器的最近一次探测结果（LastProbeOK），仅作运营观测位；
// 真实交易腿在 carrier 盒子自闭环，收盘后 strategy_log 停更不得把云端判成 503。
// 只出布尔，不出网关地址/token/持仓等任何业务信息。
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	dbOK := false
	if s.researchDB != nil {
		dbOK = s.researchDB.Ping() == nil
	}
	marketOK := s.dc != nil || s.market != nil
	gatewayOK := false
	if ctrl := s.qmtCtrlFor(s.operatorID()); ctrl != nil {
		snap := ctrl.Snapshot()
		gatewayOK = snap.LastProbeOK
		// §F-13：控制器缓存可能停在部署启动时（首探失败后要等下一轮）；
		// 网关 /health 的 live_ready 是同一事实源的即时读数，作为第二权威，避免 readyz 误报依赖不可用。
		// 只读本机网关、2s 上限、只取布尔，不触碰任何业务数据/凭据。
		if !gatewayOK && snap.GatewayURL != "" {
			cli := &http.Client{Timeout: 2 * time.Second}
			if resp, err := cli.Get(strings.TrimRight(snap.GatewayURL, "/") + "/health"); err == nil {
				var h struct {
					LiveReady bool `json:"live_ready"`
				}
				if decErr := json.NewDecoder(resp.Body).Decode(&h); decErr != nil {
					// 网关健康体解析失败：保持 gateway=false（依赖不可判定按不可用收口），并留痕
					log.Printf("[readyz] 网关 /health 解析失败: %v", decErr)
				}
				resp.Body.Close() // 读后立即关闭响应体避免连接泄漏，再采信即时健康读数。
				gatewayOK = h.LiveReady
			}
		}
	}
	ok := dbOK && marketOK
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]interface{}{
		"ok": ok, "build": s.buildCommit,
		"db": dbOK, "market": marketOK, "gateway": gatewayOK,
	})
}
