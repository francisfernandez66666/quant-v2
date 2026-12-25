// Package data — 东方财富 push2 + 新浪财经行情 API 客户端（主力数据源）。
// 提供实时行情、K线、板块、资金流向、新闻等全量接口，
// 所有请求通过 net/http 直连，不引入第三方库。
// 限流通过 rate.go 中的 SinaLimiter / EastMoneyLimiter 控制。
// Package data is the primary market-data client (EastMoney push2 + Sina Finance).
// It exposes realtime quotes, K-lines, sectors, money flow and news over direct
// net/http calls without third-party libraries, rate-limited by rate.go.
package data

import (
	"net/http"
	"quant-trading-v2/internal/cntime"
	"regexp"
	"sync"
	"time"
)

// cst 中国时区（Asia/Shanghai，UTC+8）。A 股所有时间戳（开盘/收盘/分钟 K 等）均以此为准，
// 必须用 time.ParseInLocation 配合 cst 解析，禁止直接用 time.Parse（默认 UTC），
// 否则分钟 K 的时间戳会错 8 小时。LoadLocation 在部分运行环境（如裁剪镜像）可能缺失，
// 此时退回固定 UTC+8 偏移，保证分钟 K 不错位。
// cst is the China time zone (Asia/Shanghai, UTC+8). Every A-share timestamp must be
// parsed with time.ParseInLocation(..., cst); using time.Parse (UTC) drifts minute K by 8h.
var cst = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		// 时区数据库缺失时退回固定 +8 偏移，保证分钟K不跑偏。
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// klineFQT 东方财富 K 线复权参数：1 = 前复权(qfq)。
// 全系统 K 线统一使用前复权，禁止与 Tushare 后复权(hfq)/不复权混算，
// 否则均线、涨跌幅、PE 等口径错乱（如东财 qfq 与 Tushare hfq 直接相减毫无意义）。
// klineFQT is the EastMoney K-line adjustment flag: 1 = forward-adjusted (qfq).
// The whole system standardizes on qfq; mixing with hfq/unadjusted corrupts MA/pct math.
const klineFQT = "1"

// 东财 kline 的**必填**查询参数（2026-11-20 实测契约，缺一即 rc:102 / data:null）：
//   - end=20500101：取到"最新一根"；不给 end 时东财不返回序列（不是"默认到今天"）。
//   - fields1：K 线元信息（code/market/name/decimal/dktotal/preKPrice）。
//   - fields2：每根 CSV 的列定义，**顺序即解析顺序** f51..f58 =
//     date,open,close,high,low,volume(手),amount(元),amplitude。
//
// 这三条只在指数量能腿（§FLOW-VOLUME-B）落地过实测读数；个股日 K 走 getEastMoneyKLine，
// 那条腿的参数面另有历史口径（MA 第二源登记为已知缺口），本批不动它。
// English: required EM kline query params — end + both field lists; omitting any yields rc:102.
const (
	emKLineEnd     = "20500101"
	emKLineFields1 = "f1,f2,f3,f4,f5,f6"
	emKLineFields2 = "f51,f52,f53,f54,f55,f56,f57,f58"
)

// ── 东方财富单点熔断参数 ──
// 东财是当前板块/资金流/指数/IPO 等多类数据的唯一主源且无降级保护，
// 连续失败达到阈值即进入熔断窗口，窗口内所有东财调用快速失败并触发既有降级/缓存路径，
// 避免长时间挂起拖垮全链路。
// EastMoney single-point circuit-breaker: on N consecutive failures we open the breaker
// for a cooldown window, during which EM calls fast-fail and fall back to secondary sources.

// emBreakerThreshold 连续失败达到该次数即触发熔断。
const emBreakerThreshold = 5

// emBreakerCooldown 熔断窗口时长（窗口内快速失败）。
const emBreakerCooldown = 30 * time.Second

// htmlTagRe 匹配 HTML 标签（含属性），用于正文清洗。
// htmlTagRe matches HTML tags (with attributes) for article body cleanup.
var htmlTagRe = regexp.MustCompile(`(?s)<[^>]+>`)

// roundTripperFunc 将普通函数适配为 http.RoundTripper。
// 用于在 HTTP 请求中注入自定义逻辑（日志、限流等）。
// roundTripperFunc adapts a plain function into an http.RoundTripper,
// used to inject custom logic (logging, rate limiting) into requests.
type roundTripperFunc func(*http.Request) (*http.Response, error)

// RoundTrip 执行 RoundTripper 接口调用。
// RoundTrip executes the RoundTripper interface call.
func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// sectorRawItem 东方财富板块行情列表的原始 JSON 行。
// 对应 push2.eastmoney.com/api/qt/clist/get 返回的 diff 条目。
// sectorRawItem is a raw JSON row of the EastMoney sector quote list,
// corresponding to a diff entry of clist/get.
type sectorRawItem struct {
	Code      string  `json:"f12"` // 板块代码（BKXXXX）
	Name      string  `json:"f14"` // 板块名称
	ChangePct float64 `json:"f3"`  // 涨跌幅（千分位，需归一化）
	Amount    float64 `json:"f20"` // 总市值（元）
	NetInflow float64 `json:"f62"` // 主力净流入（元）
	// §FLOW-MONEY（2026-11-19）：f6=板块当日成交额（元），资金流归一分母（owner 裁决成交额口径）。
	// 实测 8 板块 f62/f6×1e4 与东财自带的 f184（净占比万分比）逐个严格成立。
	Turnover   float64 `json:"f6"`   // 板块当日成交额（元，f6）
	FlowPctBps float64 `json:"f184"` // 主力净占比（万分比，f62/f6×10000，校验用）
	VolumeRank int     `json:"f104"` // 成交量排名
	LimitupCnt int     `json:"f105"` // 涨停家数
}

// MarketAPI 东方财富 + 新浪财经行情 API 客户端。
// 同时封装东方财富 push2 和新浪财经两个数据源的直连调用，
// 包含实时行情、K线、板块、资金流向、新闻等所有接口。
// 内部使用 http.Client 直连 API，不依赖任何第三方库。
// MarketAPI is a client wrapping both EastMoney push2 and Sina Finance.
// It covers realtime quotes, K-lines, sectors, money flow and news, with an
// internal quote cache and PE cache used to reduce request throttling.
type MarketAPI struct {
	client *http.Client

	quoteMu    sync.Mutex
	quoteCache map[string]cachedQuote // 实时行情 TTL 缓存

	peMu  sync.Mutex              // 保护 PE 缓存的读写
	peTTL time.Duration           // PE 缓存有效期（已弃用：§S2 起 getPECache 改按"当日"判定，字段保留兼容）
	peMap map[string]peCacheEntry // code → PE 缓存条目

	emBreakerMu sync.Mutex            // 保护东财熔断计数器的读写
	emBreakers  map[string]*emBreaker // 按接口路径(scope)隔离的熔断器，避免单接口故障拖垮其他接口

	// ths consult 行情链的首选源（同花顺 realhead，免费口且自带换手率）。
	// §2026-09-20：可选注入（未注入=nil 时自动跳过该步，链退化为新浪→腾讯→东财），
	// 仅被 GetRealtimeQuoteWithFlow 使用；主循环高频路径不受影响。
	// Optional THS client used only by the consult quote chain (nil degrades gracefully).
	ths *THSClient

	// §M3 新闻源真实健康记录：每个资讯源（财联社/同花顺快讯/新浪）的新闻抓取在
	// 公开方法出口处记录 最近成功时间/连续错误数/累计错误数；NewsSourceHealth 只读这些
	// 真实探测数据，绝不由「client 指针非 nil」推导可用性（旧实现即此纯编造）。
	// English: §M3 — real per-news-source fetch statistics recorded at every public news-fetch
	// exit; NewsSourceHealth reports from these observations only (the old code derived
	// "ok" from client-pointer readiness, which was pure fabrication).
	newsHealthMu sync.Mutex
	newsHealth   map[string]*newsSourceStat

	// §LOW(SPOF) GetIndexData 的 last-known-good 缓存：东财是指数行情的唯一上游
	// （源码注释自认"无第二源"），整链失败时短窗口内回退陈旧真实值并显式告警，
	// 优于向下游返回错误导致行情面整段空白。
	// English: §LOW(SPOF) last-known-good cache for GetIndexData (EastMoney is its single
	// upstream); within a short window a failed round serves the stale-but-real value loudly.
	indexLKG   *indexLKGEntry // 上一份成功的指数行情（nil=从未成功）
	indexLKGMu sync.Mutex     // 保护 indexLKG 读写
	// §BUG-INDEX：指数实时读数与日线斜率的独立缓存（与 indexLKG 分家：那个是"指数行情+广度"整包，
	// 这里的实时读数只服务"当日涨跌幅"这一件事，回退窗口同为 indexLKGMaxAge）。
	idxLiveMu  sync.Mutex
	idxLiveLKG *idxLiveLKGEntry
	// §INDEX-BLIND（2026-11-02）两枚指数开关，**按"是否被显式关掉"存**（零值＝出厂开）：
	// 测试与老装配点用 `&data.MarketAPI{}` 构造，存"开"的裸 bool 零值会变成关＝
	// "没装配"静默等同于"功能被关掉"，正是本仓反复踩的那类形状。写入点只有 SetIndexSourcePolicy。
	// English: negation-stored switches so a zero-value MarketAPI stays factory-on.
	idxSwitchMu sync.Mutex
	idxLiveOff  bool // true＝显式关掉新浪/腾讯两段兜底
	idxScopeOff bool // true＝指数回到与个股共享熔断名额（今天的形态）
	// idxLiveLastSrc 上一次成功给出指数量读数的来源：只在**来源换了**时打一行日志。
	// 每轮都打＝盘中 30s 一条刷屏；一条都不打＝"现在到底是谁在给点位"没有现场答案
	// （11-02 那次只能靠时间线反推，就是这个缺口花掉的时间）。
	idxLiveLastSrc string
	// idxBrokerSrc §A7-3 券商侧指数点位的注入来源（nil=没装配，指数腿直接跳过这一段）。
	// 用闭包而不是持 *Fetcher：data 里 Fetcher 已指向 MarketAPI，反向再握一次成环，且测试无法替换。
	idxBrokerSrc func(code string) (*IndexLiveQuote, bool)
	// 日线斜率当日成功值：同一天内失败轮次回退它，跨日才允许重新变 NaN。
	idxMAMu  sync.Mutex
	idxMADay string
	idxMA20  float64
	idxMA60  float64

	// §DATA-RELIABILITY（2026-10-26）：资金流日线历史的本地快照目录。
	// 东财是唯一源；盘中失败时回退同日最近一次成功快照（跨重启仍可用），
	// 供 5 日净流入因子与研究/回测离线消费。
	flowHistCacheDir string

	// §INDUSTRY-DAY-CACHE（2026-11-18）个股行业名的**按日**内存缓存。
	// 为什么必须有：行业名是慢变量（一只股票的申万/东财行业一天变不了几次），
	// 而 GetStockIndustry 每次都打东财 push2 + EastMoneyLimiter.Wait()≈300ms。
	// 纸面撮合在 paper.e.mu 写锁内逐票问行业（本票 + 遍历全部持仓），
	// 121 条信号 × N 票 × 0.3s ⇒ 锁被占 6~10s，把读接口和整个撮合轮一起拖死。
	// 命中当日缓存即纯内存返回 ⇒ 锁内零 I/O；跨自然日自动失效＝"每日盘后刷新一次"。
	// 失败（返回空串）**不入缓存**，下一轮可重试——保持既有 fail-open 语义
	// （查不到行业 ⇒ 敞口闸跳过），不把一次网络抖动固化成一整天。
	// English: per-day in-memory cache for industry names — a slow-moving field hit synchronously
	// under the paper ledger lock. Day-keyed so it refreshes once daily; failures are NOT cached
	// so a transient miss never freezes into a full trading day of skipped sector checks.
	industryCacheMu sync.RWMutex
	industryCache   map[string]industryCacheEntry
}

// industryCacheEntry 一条按日行业缓存：行业名 + 写入时的北京自然日（YYYY-MM-DD）。
// day 决定命中与否——跨日即视为 miss，重新回源，等价于"盘后刷新"。
type industryCacheEntry struct {
	name string
	day  string
}

// ── §M3 新闻源健康记录 ──

// 新闻源健康键名（对外 /api/news_source_health 的 JSON 键，也是内部记录键）。
// §M3 键名修正：旧实现把财联社写成 "cainanshe"（正确拼音 cailianshe），且 web 端跟着
// 错键消费——Go 侧已改，web 消费端（Dashboard.jsx/api/index.js）需同步（由主代理收尾）。
// English: canonical news-source keys; the historical "cainanshe" typo is fixed to "cailanshe".
const (
	NewsSourceCLS      = "cailanshe" // 财联社电报
	NewsSourceTHSFlash = "kuaixun"   // 同花顺快讯
	NewsSourceSina     = "sina"      // 新浪财经滚动新闻
)

// newsSourceStat 单个新闻源的真实探测统计。零值=从未探测（everProbed=false），
// 此时对外状态必须是 "unknown" 而绝不能是 "ok"。
// newsSourceStat holds real per-source fetch stats; a never-probed source (everProbed=false)
// must surface as "unknown", never "ok".
type newsSourceStat struct {
	everProbed     bool      // 是否发生过至少一次抓取（成功或失败都算）
	lastSuccessAt  time.Time // 最近一次抓取成功时间
	lastAttemptAt  time.Time // 最近一次抓取时间（成功/失败皆有）
	lastErr        string    // 最近一次错误信息（成功时保留，仅供排障）
	consecutiveErr int       // 连续失败计数（任一成功即清零）
	totalErr       int64     // 进程生命周期内累计失败次数
	totalOK        int64     // 进程生命周期内累计成功次数
}

// recordNewsFetch 在新闻抓取公开方法出口统一记账（src 取 NewsSource* 常量）。
// nil error → 成功：清连续失败、更新最近成功时间；非 nil → 失败：连续/累计计数递增。
// English: single accounting exit for all public news fetches.
func (m *MarketAPI) recordNewsFetch(src string, err error) {
	m.newsHealthMu.Lock()
	defer m.newsHealthMu.Unlock()
	if m.newsHealth == nil {
		m.newsHealth = make(map[string]*newsSourceStat, 3)
	}
	st := m.newsHealth[src]
	if st == nil {
		st = &newsSourceStat{}
		m.newsHealth[src] = st
	}
	now := time.Now()
	st.everProbed = true
	st.lastAttemptAt = now
	if err == nil {
		st.totalOK++
		st.consecutiveErr = 0
		st.lastSuccessAt = now
		return
	}
	st.totalErr++
	st.consecutiveErr++
	st.lastErr = err.Error()
}

// NewsSourceStatSnapshot 是单源健康快照（对外经 dc.NewsSourceHealth 组装）。
// NewsSourceStatSnapshot is one source's health snapshot consumed by DataCoordinator.
type NewsSourceStatSnapshot struct {
	Probed          bool      // 是否探测过（false → 状态必须为 unknown）
	LastSuccessAt   time.Time // 最近成功时间（零值=从未成功）
	ConsecutiveErrs int       // 连续失败数
	TotalErrs       int64     // 累计失败数
}

// newsSourceStatFor 锁内读取单源统计（不存在=从未探测）。
// English: locked read of one source's stats (absent == never probed).
func (m *MarketAPI) newsSourceStatFor(src string) NewsSourceStatSnapshot {
	m.newsHealthMu.Lock()
	defer m.newsHealthMu.Unlock()
	st := m.newsHealth[src]
	if st == nil || !st.everProbed {
		return NewsSourceStatSnapshot{}
	}
	return NewsSourceStatSnapshot{
		Probed:          true,
		LastSuccessAt:   st.lastSuccessAt,
		ConsecutiveErrs: st.consecutiveErr,
		TotalErrs:       st.totalErr,
	}
}

// ── §LOW(SPOF) GetIndexData last-known-good ──

// indexLKGMaxAge 陈旧指数行情的最大可回退窗口：窗口内失败轮次回退上一份真实值并告警；
// 超出窗口宁可回 error（旧值已无参考价值，下游按缺失降级/弃权）。
// English: max staleness window for serving the last-known-good index data.
const indexLKGMaxAge = 10 * time.Minute

// indexLKGEntry GetIndexData 的上一份成功结果。
// indexLKGEntry is the previous successful GetIndexData result.
type indexLKGEntry struct {
	indexPrice float64
	ma20       float64
	up, down   int
	at         time.Time
}

// emBreaker 单接口熔断器状态：记录该接口连续失败次数与熔断到期时间。
// emBreaker is the per-endpoint breaker state: consecutive failure count and open-until time.
type emBreaker struct {
	failStreak int       // 该接口连续失败次数（成功则清零）
	openUntil  time.Time // 熔断窗口到期时间，未到期直接快速失败
	// §292 A8-2（2026-12-02）：fflow 专用**失败率窗口**（环形）。只有 path 含 "/fflow/" 的格子填它，
	// 其它东财接口这四栏恒零、判据仍是上面的连续失败——那半边是本条的负锁，不许一起放宽。
	// 为什么要另起一把尺：fflow 是被 WAF **间歇**切断（约一半请求失败），"连续 5 次"在 p≈0.5 时
	// 迟早必然命中，熔断会比上游更早把腿关掉；失败率窗口让"一半成功"仍能取到一半数据。
	samples [flowFailWindow]bool // 环形样本（true=失败）
	total   int                  // 累计入窗样本数（判环形槽位是否已写过）
	n       int                  // 当前有效样本数（饱和到 flowFailWindow）
	fails   int                  // 当前窗内失败数
	trips   int                  // 累计开闸次数（读数用：0＝从没熔断过）
	probing bool                 // 半开态：冷却已过、探针已放出且尚未落账
	// needProbe 冷却到期后是否必须先探一次才恢复全速（只在 fflow 族置位）。
	// 为什么要这个字段而不是"trips>0 就半开"：那样第一次熔断之后**永远**每轮只放一个请求，
	// 恢复后也再攒不起新的失败率窗口——熔断会变成一次性永久降速。
	needProbe bool
}

// peCacheEntry PE 缓存条目（§信号速度 S2：存抓取时的现价基准与日期，支持盘中按现价推算）。
// peCacheEntry is a PE (price-to-earnings) cache entry holding the fetched PE, the base price at fetch
// time and the trade date — enabling intraday derivation via PE = PE₀ × (现价/Price₀).
type peCacheEntry struct {
	pe    float64   // 动态市盈率（抓取值 PE₀）
	price float64   // 抓取时的现价基准 Price₀（f2），0 表示源未返回
	day   string    // 缓存日期 YYYY-MM-DD（当日有效，跨日强制重抓）
	at    time.Time // 缓存写入时间
}

// getPECache 读取 PE 缓存，命中且当日有效返回 (pe, price, true)；否则返回 (0,0,false)。
// getPECache reads the PE cache; returns (pe, basePrice, true) when fresh for the current trade date.
func (m *MarketAPI) getPECache(code string) (float64, float64, bool) {
	m.peMu.Lock()
	defer m.peMu.Unlock()
	e, ok := m.peMap[code]
	if !ok || e.day != cntime.Now().Format("2006-01-02") {
		return 0, 0, false
	}
	return e.pe, e.price, true
}

// setPECache 写入 PE 缓存（记录现价基准与当日日期）。
// setPECache writes a PE value into the cache with the base price and today's date.
func (m *MarketAPI) setPECache(code string, pe, price float64) {
	m.peMu.Lock()
	defer m.peMu.Unlock()
	if m.peMap == nil {
		m.peMap = make(map[string]peCacheEntry)
	}
	m.peMap[code] = peCacheEntry{pe: pe, price: price, day: cntime.Now().Format("2006-01-02"), at: time.Now()}
}

// quoteTTL 实时行情缓存有效期：同一股票在窗口内只打一次网络，
// 显著降低前端轮询/多接口下的限流压力（东财 3 req/s）。
// quoteTTL is the cache TTL for realtime quotes: each stock is fetched
// at most once per window to ease rate limits under polling.
const quoteTTL = 5 * time.Second

// cachedQuote 实时行情缓存条目。
// si 为缓存的行情快照，at 为缓存写入时间（用于判断是否超过 quoteTTL）。
// cachedQuote holds a realtime quote cache entry with the stored snapshot
// and the write time used to detect expiry.
type cachedQuote struct {
	si *StockInfo
	at time.Time
}
