// Package data — 东方财富 push2 + 新浪财经行情 API 客户端（主力数据源）。
// 提供实时行情、K线、板块、资金流向、新闻等全量接口，
// 所有请求通过 net/http 直连，不引入第三方库。
// 限流通过 rate.go 中的 SinaLimiter / EastMoneyLimiter 控制。
// Package data is the primary market-data client (EastMoney push2 + Sina Finance).
// It exposes realtime quotes, K-lines, sectors, money flow and news over direct
// net/http calls without third-party libraries, rate-limited by rate.go.
package data

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	urlpkg "net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/httpx"
	"quant-trading-v2/internal/metrics"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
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
	if !ok || e.day != time.Now().Format("2006-01-02") {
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
	m.peMap[code] = peCacheEntry{pe: pe, price: price, day: time.Now().Format("2006-01-02"), at: time.Now()}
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

// emUserAgent 东财请求使用的浏览器 User-Agent。
// emUserAgent is the browser User-Agent used for EastMoney requests.
const emUserAgent = "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.6099.144 Mobile Safari/537.36"

// emReferer 东财请求使用的 Referer。
// emReferer is the Referer header used for EastMoney quote requests.
const emReferer = "https://quote.eastmoney.com/"

// emDataReferer 东财数据中心请求使用的 Referer。
// emDataReferer is the Referer for EastMoney data-center requests.
const emDataReferer = "https://data.eastmoney.com/"

// emNewsReferer 东财快讯请求使用的 Referer。
// emNewsReferer is the Referer for EastMoney flash-news requests.
const emNewsReferer = "https://np-anotice-stock.eastmoney.com/"

// NewMarketAPI 创建行情 API 客户端。
// 使用带限流功能的 HTTP 客户端，默认超时 10 秒。
// NewMarketAPI creates a market API client with 10s HTTP timeout
// and pre-initialized quote/PE caches.
func NewMarketAPI() *MarketAPI {
	return &MarketAPI{
		client:        &http.Client{Timeout: 10 * time.Second},
		quoteCache:    make(map[string]cachedQuote),
		peMap:         make(map[string]peCacheEntry),
		peTTL:         10 * time.Minute,
		emBreakers:    make(map[string]*emBreaker),
		industryCache: make(map[string]industryCacheEntry),
	}
}

// SetTransport 替换底层 HTTP Transport（测试注入 mock 网络，不影响限流与缓存逻辑）。
// SetTransport swaps the underlying HTTP Transport, mainly for injecting a
// mock network in tests without affecting rate-limit and cache logic.
func (m *MarketAPI) SetTransport(rt http.RoundTripper) {
	m.client.Transport = rt
}

// emAllow 判断是否放行某个东财接口(scope)的调用。各接口熔断器相互独立：
// 某接口连续失败超阈值进入熔断窗口后，仅该接口快速失败，不影响其他接口。
// 这样单一接口故障（如快照接口）不会拖垮板块成分股等依赖其他接口的功能。
// emAllow reports whether a single EastMoney endpoint (scope) is permitted. Breakers are
// independent per endpoint so one dead endpoint can't disable the others.
func (m *MarketAPI) emAllow(scope string) bool {
	m.emBreakerMu.Lock()
	defer m.emBreakerMu.Unlock()
	b := m.emBreakers[scope]
	if b == nil {
		return true
	}
	now := time.Now()
	if now.After(b.openUntil) {
		// §292 A8-2 半开：冷却到期后**只放一个探针**，探针落账才恢复全速。
		// 为什么必须限流到 1：fflow 的失败是"整条腿被掐"，冷却一过就同时放 N 个请求回去，
		// 只会把刚恢复的通道再次打挂（也是 WAF 最讨厌的形态）。
		if !b.needProbe {
			return true
		}
		if b.probing {
			return false // 探针还在途：别的调用者继续快速失败，等它落账
		}
		b.probing = true
		return true
	}
	return false
}

// emRecord 记录某个东财接口(scope)的调用结果，驱动该接口自身的熔断：
// 失败累计连续次数，达阈值即进入熔断窗口；成功则清零计数。
// 需配合 emAllow 在调用前判断是否快速失败。
// emRecord drives the per-endpoint breaker: increments the streak on failure and trips it
// at the threshold; resets on success. Pair with emAllow(scope) before each call.
// BreakerDetail §DATA-RELIABILITY（2026-10-26）：东财按接口域(scope)的熔断明细。
// 只读当前内存状态；给 /api/status 上屏"哪个接口在熔断、连败几次"，不再只有健康点。
func (m *MarketAPI) BreakerDetail() map[string]map[string]any {
	m.emBreakerMu.Lock()
	defer m.emBreakerMu.Unlock()
	out := make(map[string]map[string]any, len(m.emBreakers))
	now := time.Now()
	for scope, b := range m.emBreakers {
		if b == nil {
			continue
		}
		item := map[string]any{"fail_streak": b.failStreak, "open": now.Before(b.openUntil)}
		if isFlowBreakerScope(scope) {
			// §292 A8-2：fflow 族多给三栏——失败率窗口才是它的真实判据，
			// 只看 fail_streak 会把"一半成功"读成"快熔断了"。
			item["flow_samples"] = b.n
			item["flow_fails"] = b.fails
			item["trips"] = b.trips
		}
		if now.Before(b.openUntil) {
			item["open_until"] = b.openUntil.Format(time.RFC3339)
		}
		out[scope] = item
	}
	return out
}

// emRecord 记录东财某接口域(scope)的调用结果：连续失败到阈值即熔断，成功清零连败。
func (m *MarketAPI) emRecord(scope string, err error) {
	m.emBreakerMu.Lock()
	defer m.emBreakerMu.Unlock()
	b := m.emBreakers[scope]
	if b == nil {
		b = &emBreaker{}
		if m.emBreakers == nil {
			// 零值 MarketAPI（`&MarketAPI{}`，测试与老装配点会这样构造）没有这张表：
			// 读 nil map 不 panic、**写** nil map 才 panic——第一次东财失败就会打死进程。
			// 这里自愈建表（与 §OBS-GUARD 那批"两张缓存等值自愈赋值"同一条纪律）。
			m.emBreakers = make(map[string]*emBreaker)
		}
		m.emBreakers[scope] = b
	}
	if err == nil {
		b.failStreak = 0
		if isFlowBreakerScope(scope) {
			wasProbe := b.probing
			b.probing = false
			if wasProbe && b.needProbe {
				// 探针成功＝真的恢复：清空失败率窗口重新攒（不清的话旧失败会立刻把它再判开）。
				b.needProbe = false
				b.samples = [flowFailWindow]bool{}
				b.total, b.n, b.fails = 0, 0, 0
			}
			b.pushFlowSample(false)
		}
		return
	}
	b.failStreak++
	// §292 A8-2：fflow 走失败率窗口（最近 10 次里失败 ≥7 次，且至少 8 个样本），其它接口仍走连续 5 次。
	// 阈值 7/8 而不是"一半"的理由见 flow_resilience.go 的 flowFailThreshold 注释：进窗口的已经是
	// 重试链跑完仍失败的结果，40% 阈值会在本批要修的那种抖动日天天熔断。
	if isFlowBreakerScope(scope) {
		b.pushFlowSample(true)
		if b.probing {
			// 半开探针失败 ⇒ 立刻重新开闸：这一枚就是"上游还在掐"的直接证据，不必再攒样本。
			b.probing = false
			b.needProbe = true
			b.openUntil = time.Now().Add(emBreakerCooldown)
			b.trips++
			log.Printf("[market] 东财熔断触发(%s)：半开探针失败，接下来 %v 内快速失败并降级", scope, emBreakerCooldown)
			return
		}
		if b.n >= flowFailMinSample && b.fails >= flowFailThreshold {
			b.openUntil = time.Now().Add(emBreakerCooldown)
			b.needProbe = true
			b.trips++
			log.Printf("[market] 东财熔断触发(%s)：最近 %d 次失败 %d 次（失败率判据），接下来 %v 内快速失败并降级",
				scope, b.n, b.fails, emBreakerCooldown)
		}
		return
	}
	if b.failStreak >= emBreakerThreshold {
		b.openUntil = time.Now().Add(emBreakerCooldown)
		log.Printf("[market] 东财熔断触发(%s)：连续 %d 次失败，接下来 %v 内快速失败并降级", scope, b.failStreak, emBreakerCooldown)
	}
}

// emPrimaryPush2Host 东财 push2 主域名；emMirrorPush2Host 为同族镜像域名。
// §修复 EM-MIRROR(20260920)：实测主域名在部分地区/线路 TCP 可建连但 TLS 握手即被重置
// （curl 报空回复 HTTP=000，Go 报 EOF），而镜像可达且 stock/get、clist/get 返回与主站
// 完全一致的数据（换手率 f168、主力净流入 f62、行业 f127、地域板块 f128）。
// English: EastMoney push2 primary host and its mirror. Measured 2026-09-20: the primary resets
// the TLS handshake (curl HTTP=000 / Go EOF) while the mirror serves identical stock/get +
// clist/get payloads (turnover f168, net inflow f62, industry f127, region f128).
const (
	emPrimaryPush2Host = "push2.eastmoney.com"
	emMirrorPush2Host  = "push2delay.eastmoney.com"
	// emHisPush2Host 是**唯一**真的供日 K 的东财主机（2026-11-20 实测：push2 / push2delay 的
	// `/api/qt/stock/kline/get` 回 `rc:0` 但 `data.klines` 为空、`dktotal:0`，push2his 才给 8 根）。
	// 历史口径「主站 push2 供 K 线」是错的——旧 URL 缺 end/fields 参数时两边都回 rc:102，
	// 错误形态一样，所以看上去像"两台都坏"，实际是一台根本不放 K 线。
	emHisPush2Host = "push2his.eastmoney.com"
)

// emFailoverPaths 允许故障转移到镜像的 push2 路径白名单。
// §修复 EM-MIRROR(20260920)：镜像只对 stock/get 与 clist/get 返回真实数据；
// stock/kline/get 在镜像上返回 HTTP 200 + rc:102 + data:null，若纳入转移会"HTTP 成功但无数据"
// 并顶掉上层既有的同花顺/新浪第二源降级（更差形态），故显式排除，该接口在主站不可达时走原降级链。
//
// §修复 EM-FFLOW(20260920) —— 与既有方案的偏差声明：
//   - 上一版把 stock/fflow/kline/get 也一并排除，依据是"镜像对它同样返回 rc:102+data:null"。
//     该结论**基于不完整的探测**：当时请求 URL 缺 `klt`/`lmt` 两个必填参数。
//     实测（2026-09-20）补上 klt=1&lmt=0 后镜像返回 rc:0 且 klines 完整（300489 当日 09:31~15:00 全量）。
//   - 因此 fflow **可以且应当**转移：它是资金流的口径基准，排除它等于让 GetStockMoneyFlow
//     在主站不可达时恒定失败（实测：主力净流入因此长期缺失、资金明细整行不出）。
//   - kline 仍排除（未发现可用的补偿参数，行为与上述结论一致）。
//
// English: paths allowed to fail over. The previous revision also excluded fflow, based on a probe
// that omitted the REQUIRED klt/lmt params; with them the mirror serves fflow correctly, so fflow is
// allowed to fail over now. kline stays excluded.
var emFailoverPaths = map[string]bool{
	"/api/qt/stock/get":             true,
	"/api/qt/clist/get":             true,
	"/api/qt/stock/fflow/kline/get": true,
}

// emMirrorMaxPageSize 镜像对 clist 的 pz 硬性封顶（实测 2026-09-20：pz=10000 仍只返回 100 条，
// 而全市场 total=5560）。不加限制就转移会让 GetStockList(pz=10000) 只拿到 100 只、
// GetSectorList(pz=500) 只拿到 100/496 个板块——**静默截断比"取不到走兜底"危险得多**
// （错而不报）。故 clist 仅在 pz ≤ 100 时转移：覆盖个股 PE 单查(pz=1)与板块成分股
// (GetSectorStocks，默认 topN≤100)，这两类正是"分页量充足、镜像完整可服务"的场景。
// English: the mirror caps clist page size at 100 (measured 2026-09-20: pz=10000 still returns 100 of
// a 5560-row total). Failing over unconditionally would silently truncate GetStockList (pz=10000) and
// GetSectorList (pz=500) — wrong-but-silent is worse than unavailable-and-fallback. clist therefore
// fails over only when pz <= 100, which covers the PE single query (pz=1) and sector constituents
// (GetSectorStocks, topN <= 100) — exactly the calls the mirror can serve in full.
//
// §修复 EM-SECTOR-PAGE(20260920)：板块列表**不走**这条转移规则（pz=500 超出门槛），
// 而是走 `getSectorListFromMirror` 的**显式分页**——门槛本身不动，
// 因为它的语义是"单页请求不得顶替全量"，分页则是明着把全量取回来。两条路不冲突：
// 门槛管"哪些单页请求可以转移"，分页管"多页请求怎么拼成全量"。
// English: the sector list deliberately does NOT use this rule; it uses explicit pagination
// (getSectorListFromMirror) instead. The guard stays untouched — it governs which single-page
// requests may fail over, while pagination is how the full list gets fetched.
const emMirrorMaxPageSize = 100

// emSectorListPrimaryPageSize 主站单次取全板块列表的页大小（约 496 个板块，一次取全留足余量）。
// English: page size for the primary-host single-call sector list (~496 boards).
const emSectorListPrimaryPageSize = 500

// emSectorListMaxPages 镜像分页页数硬顶。
// 按实测 496/100 = 5 页，留一倍余量；上游 total 异常时宁可报错也不做无界请求
// （见 getSectorListFromMirror）。
// English: hard cap on mirror pagination pages (496/100 = 5 measured; 2x headroom). An anomalous
// upstream total must produce an error, never unbounded requests.
const emSectorListMaxPages = 12

// emFailoverURLs 返回一个东财 URL 的候选请求序列：主域名在前、镜像兜底。
// 非主域名、不在白名单路径、或 clist 分页超出镜像能力（pz > emMirrorMaxPageSize）时
// 原样返回单元素，行为与改造前完全一致。
// English: candidate URLs for an EastMoney call — primary first, mirror as fallback; returns the
// original single URL when the host/path is not eligible or a clist page size exceeds the mirror cap.
func emFailoverURLs(raw string) []string {
	u, err := urlpkg.Parse(raw)
	if err != nil || u.Host != emPrimaryPush2Host || !emFailoverPaths[u.Path] {
		return []string{raw}
	}
	if u.Path == "/api/qt/clist/get" {
		// 缺省 pz 由东财默认页大小决定（远小于 100），按 0 处理即视为可分页充足。
		if pz, perr := strconv.Atoi(u.Query().Get("pz")); perr == nil && pz > emMirrorMaxPageSize {
			return []string{raw}
		}
	}
	alt := *u
	alt.Host = emMirrorPush2Host
	return []string{raw, alt.String()}
}

// getWithHeaders 发起带浏览器头部模拟的 GET 请求。
// 解决东财 CDN 对无头请求的 geo-block / anti-crawler 封锁。
// 内置单点熔断：处于熔断窗口内直接快速失败，避免挂起拖垮全链路。
// §修复 EM-MIRROR(20260920)：主域名不可达时按候选序列降级到镜像域名（见 emFailoverURLs），
// 使"东财某一主机不可达"不再等于"换手率/主力净流入/行业全缺数"。
// getWithHeaders issues a GET with simulated browser headers to bypass EastMoney CDN
// geo-blocking / anti-crawler filters, wrapped with the single-point circuit breaker so callers
// can fast-fail during outages; on primary-host failure it degrades to the mirror host.
func (m *MarketAPI) getWithHeaders(url, referer string) (*http.Response, error) {
	return m.getWithHeadersScoped(url, referer, "")
}

// getWithHeadersScoped 与 getWithHeaders 同一条链，只是允许把这一格请求归入**独立熔断域**。
// §INDEX-BLIND（2026-11-02）：指数量与个股实时价同 host 同 path `/api/qt/stock/get`，
// 而 scope=host+path ⇒ 个股每轮几百次的连败会把指数这条腿一起 fast-fail 掉
// （现网 14:33:11 的错误原文即 `circuit-breaker open (push2delay.eastmoney.com/api/qt/stock/get)`）。
// suffix 传 "#index" 即另起一格；传空串＝今天的共享名额（开关关掉时的回滚位）。
// English: same chain with an optional breaker-scope suffix, so per-stock failures no longer burn
// the index leg's quota.
func (m *MarketAPI) getWithHeadersScoped(url, referer, scopeSuffix string) (*http.Response, error) {
	cands := emFailoverURLs(url)
	var lastErr error
	for i, cand := range cands {
		// 熔断 scope = 主机 + 路径（+ 可选域后缀）：主机维度隔离保证"主域名熔断不吃掉镜像的取数机会"，
		// 路径维度隔离沿用既有语义（单接口故障不拖垮其他接口）。
		// §ADAPTIVE-THROTTLE §3.5：scope 的拼法收敛到 ScopeOf 一处（镜像主机天然是独立 scope）。
		scope := ScopeOf(cand, scopeSuffix)
		// 熔断窗口内直接快速失败，触发上层既有降级/缓存路径，不发起网络请求。
		if !m.emAllow(scope) {
			lastErr = fmt.Errorf("eastmoney circuit-breaker open (%s): fast-fail (cooldown)", scope)
			continue
		}
		// §ADAPTIVE-THROTTLE §3.6.4：这一格进过 Slow/Floor ⇒ 按**它自己**的桶节拍（共享桶不动）。
		// 位置刻意在 emAllow 之后：熔断已开的请求 fast-fail，不该白等一个令牌。
		PaceScope(scope)
		resp, err := m.doWithHeaders(cand, referer)
		if err != nil {
			m.emRecord(scope, err)
			// §ADAPTIVE-THROTTLE §4.1 唯一接缝：与 emRecord 同一个 err、同一个位置喂观测，
			// 两条机制从同一处取得真相 ⇒ 不可能分叉（两个 fail_streak 刻意各记各的）。
			Throttle().Observe(scope, outcomeOf(err))
			lastErr = err
			if i+1 < len(cands) {
				log.Printf("[market] 东财主机降级: %v（%s 不可达）→ 改试镜像 %s", err, scope, emMirrorPush2Host)
			}
			continue
		}
		// 到达 HTTP 层且确为 JSON 即视为该主机连通，清零其熔断计数（业务层解析错误由调用方另判）。
		m.emRecord(scope, nil)
		Throttle().Observe(scope, outcomeOf(nil))
		return resp, nil
	}
	return nil, lastErr
}

// emHTTPError 带状态码与 Retry-After 的东财 HTTP 错误（§ADAPTIVE-THROTTLE §3.4）。
//
// 为什么要把状态码从字符串里"捞"出来：doWithHeaders 原先用 fmt.Errorf 造一条纯文本错误，
// 上层只能靠字符串匹配猜 429/503，节流表因此拿不到"这一格被限流"这个事实。这里保留原文案
// （`eastmoney http status %d` 有灰测/门禁锚），额外带上结构化字段供 Outcome 使用。
type emHTTPError struct {
	Status     int
	RetryAfter time.Duration
	URL        string
}

// Error 保持既有文案逐字节不变（靠它做归因的地方不许跟着改）。
func (e *emHTTPError) Error() string {
	return fmt.Sprintf("eastmoney http status %d (%s)", e.Status, e.URL)
}

// outcomeOf 把一次东财取数结果翻成节流观测（§4.1 的接缝只此一处）。
// 429/402/403 是"配额"信号（只降速率、不动档位），其余失败是"故障"（驱动降档）。
func outcomeOf(err error) Outcome {
	if err == nil {
		return Outcome{OK: true}
	}
	var he *emHTTPError
	if errors.As(err, &he) {
		o := Outcome{Code: he.Status, RetryAfter: he.RetryAfter}
		switch he.Status {
		case http.StatusTooManyRequests, http.StatusPaymentRequired, http.StatusForbidden:
			o.Quota = true
		default:
			o.Fail = true
		}
		return o
	}
	return Outcome{Fail: true}
}

// doWithHeaders 执行单次带浏览器头部的 GET，并做反爬空体/HTML 判定（不含主机降级与熔断记账）。
// English: performs one browser-header GET with anti-crawler empty-body/HTML detection;
// host failover and breaker accounting live in getWithHeaders.
func (m *MarketAPI) doWithHeaders(url, referer string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", emUserAgent)
	req.Header.Set("Referer", referer)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	resp, err := m.client.Do(req)
	if err != nil {
		// HTTP 层失败：交由 getWithHeaders 累计该主机+接口的熔断计数。
		return nil, err
	}
	// §修复 D2（2026-08-29）：东财反爬常返回 200 但空体/非 JSON（geo-block 或风控），
	// 旧逻辑仅 HTTP 失败才计熔断、到达 HTTP 层即清零 → 空体风暴下熔断永不触发，
	// 每次都把空体丢给上层解析失败重试。现对非 200 与空体（ContentLength==0）直接
	// 计为失败并快速失败，让熔断窗口正确开启、走既有降级/缓存路径。
	if resp.StatusCode != http.StatusOK {
		code := resp.StatusCode
		// §ADAPTIVE-THROTTLE §3.4：429/503 必须把 Retry-After 带上去（上游说"多久后再来"
		// 比我们自己的缺省冷却权威）。解析失败给 0，调用方按缺省兜底。
		retry := httpx.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		resp.Body.Close()
		return nil, &emHTTPError{Status: code, RetryAfter: retry, URL: url}
	}
	// §修复 D2（2026-08-29）：东财反爬常返回 200 + HTML（geo-block/风控）而非 JSON。
	// 旧逻辑仅 HTTP 失败才计熔断、到达 HTTP 层即清零 → 反爬风暴下熔断永不触发，
	// 每次都把 HTML 丢给上层解析失败重试。现读取 body 窥探：首字节为 '<'（HTML）即视为
	// 失败并计熔断，让熔断窗口正确开启、走既有降级/缓存路径；否则原样回封装供下游解析。
	raw, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if rerr != nil {
		return nil, fmt.Errorf("eastmoney read: %v", rerr)
	}
	// §N-12b：200 + 空体必须按失败计——旧实现把空体当成功并回 emRecord(nil) 清零熔断计数，
	// 于是“空体风暴”永远开不了熔断、已打开的熔断还会被一次假成功洗掉。
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("eastmoney empty body (%s)", url)
	}
	if len(raw) > 0 && raw[0] == '<' {
		return nil, fmt.Errorf("eastmoney returned html (anti-crawler) (%s)", url)
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

// stripSuffix 剥离股票代码的交易所后缀（.SH / .SZ / .BJ）。
// 如 "600519.SH" → "600519"，用于统一内部代码格式。
// stripSuffix removes the exchange suffix (.SH / .SZ / .BJ) from a code,
// e.g. "600519.SH" → "600519", to normalize internal code format.
func stripSuffix(code string) string {
	if len(code) > 3 && code[len(code)-3:] == ".SH" || len(code) > 3 && code[len(code)-3:] == ".SZ" || len(code) > 3 && code[len(code)-3:] == ".BJ" {
		return code[:len(code)-3]
	}
	return code
}

// secID 将股票代码转换为东方财富 push2 证券ID格式。
// 沪市（6/5 开头）加 "1." 前缀，深市加 "0." 前缀。
// 东财 secid 形如 "1.600519"（沪）/ "0.000001"（深），是 push2 各接口的通用标识。
// secID converts a stock code into the EastMoney push2 secid format:
// Shanghai (6/5 prefix) gets "1.", Shenzhen gets "0."; the universal id used by push2 APIs.
func secID(code string) string {
	code = stripSuffix(code)
	if strings.HasPrefix(code, "6") || strings.HasPrefix(code, "5") {
		return "1." + code
	}
	return "0." + code
}

// indexSecID 指数专用 secid：上证指数等以 000 开头的指数在东财属沪市 "1."，
// 与个股映射规则不同；深证指数 399xxx 属深市 "0."。
// English: index-specific secid — SH indexes like 000001 use the "1." prefix (unlike stocks),
// SZ indexes 399xxx use "0.".
func indexSecID(code string) string {
	code = stripSuffix(code)
	if strings.HasPrefix(code, "399") {
		return "0." + code
	}
	return "1." + code
}

// ── Sina 实时行情（CSV 格式） ──

// sinaQuoteURL 返回新浪财经实时行情 URL。
// 支持批量查询，多个代码用逗号分隔。
// sinaQuoteURL builds the Sina realtime quote URL; supports batch codes joined by commas.
func sinaQuoteURL(codes ...string) string {
	prefix := ""
	for _, c := range codes {
		c = stripSuffix(c)
		if strings.HasPrefix(c, "6") || strings.HasPrefix(c, "5") {
			prefix += "sh" + c + ","
		} else {
			prefix += "sz" + c + ","
		}
	}
	prefix = strings.TrimSuffix(prefix, ",")
	return "https://hq.sinajs.cn/list=" + prefix
}

// GetSinaQuote 获取新浪财经实时行情。
// 返回 StockInfo，包含名称、价格、涨跌幅、成交量等。
// 当 Price <= 0 时表示数据无效。
// GetSinaQuote fetches a Sina realtime quote for one symbol; Price<=0 means invalid data.
func (m *MarketAPI) GetSinaQuote(code string) (*StockInfo, error) {
	quotes := m.getSinaQuotes([]string{code})
	if si, ok := quotes[code]; ok {
		return si, nil
	}
	return nil, fmt.Errorf("sina: no quote data for %s", code)
}

// GetSinaQuotes 批量获取新浪财经实时行情（单次请求批量解析）。
// 返回 code → StockInfo 映射，仅含解析成功的股票。
// 内部按 80 只一批分段请求，规避新浪 URL 长度限制。
// GetSinaQuotes fetches Sina quotes for many codes, chunked by batches of 80
// to stay under Sina's URL length limit; returns only successfully parsed stocks.
func (m *MarketAPI) GetSinaQuotes(codes []string) map[string]*StockInfo {
	out := make(map[string]*StockInfo, len(codes))
	if len(codes) == 0 {
		return out
	}
	// batch 批量查询分片大小（避免单次请求 URL 过长）。
	const batch = 80
	for i := 0; i < len(codes); i += batch {
		end := i + batch
		if end > len(codes) {
			end = len(codes)
		}
		for code, si := range m.getSinaQuotes(codes[i:end]) {
			out[code] = si
		}
	}
	return out
}

// sinaQuoteRe 批量解析新浪行情行：var hq_str_sh600519="字段,...";
// sinaQuoteRe matches each Sina quote line like var hq_str_sh600519="fields,...".
var sinaQuoteRe = regexp.MustCompile(`var\s+hq_str_(?:sh|sz|bj)(\d+)\s*=\s*"([^"]*)"`)

// getSinaQuotes 发起单次新浪批量请求并解析全部行。
// getSinaQuotes issues one Sina batch request and parses every quote line.
func (m *MarketAPI) getSinaQuotes(codes []string) map[string]*StockInfo {
	out := make(map[string]*StockInfo, len(codes))
	if len(codes) == 0 {
		return out
	}
	url := sinaQuoteURL(codes...)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return out
	}
	// 携带浏览器 UA/Referer，规避新浪对脚本请求的限流或拒绝。
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	resp, err := m.client.Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return out
	}
	// 新浪返回 GBK 编码，转 UTF-8 后按 CSV 文本解析。
	utfBody, _, _ := transform.String(simplifiedchinese.GBK.NewDecoder(), string(body))
	for _, mch := range sinaQuoteRe.FindAllStringSubmatch(utfBody, -1) {
		if len(mch) < 3 {
			continue
		}
		code := mch[1]
		fields := strings.Split(mch[2], ",")
		// 新浪行情 CSV 字段索引：0名称 1今开 2昨收 3现价 4最高 5最低 6买价 7卖价 8成交量 9成交额
		if len(fields) < 10 {
			continue
		}
		si := &StockInfo{Code: code}
		si.Name = fields[0]
		si.Open, _ = strconv.ParseFloat(fields[1], 64)
		prevClose, _ := strconv.ParseFloat(fields[2], 64)
		si.Price, _ = strconv.ParseFloat(fields[3], 64)
		si.High, _ = strconv.ParseFloat(fields[4], 64)
		si.Low, _ = strconv.ParseFloat(fields[5], 64)
		si.Volume, _ = strconv.ParseFloat(fields[8], 64)
		si.Amount, _ = strconv.ParseFloat(fields[9], 64)
		si.Close = prevClose
		si.PrevClose = prevClose // §P1-5 显式昨收（新浪字段 2）
		if prevClose > 0 && si.Price > 0 {
			si.ChangePct = (si.Price - prevClose) / prevClose * 100
		}
		// 现价为 0（停牌/未成交）视为无效行情，不入缓存，避免下游按 0 价误算盈亏。
		if si.Price <= 0 {
			continue
		}
		out[code] = si
	}
	return out
}

// ── 东方财富 push2 实时行情 ──

// stockQuoteFields 东方财富 push2 个股行情字段列表。
// 注意：主力净流入是 f62，不是 f162（f162 在 stock/get 单股接口中为动态市盈率）。
// stockQuoteFields lists the EastMoney push2 per-stock fields. Note main-capital
// inflow is f62 (f162 is the dynamic PE on the stock/get endpoint).
const stockQuoteFields = "f43,f44,f45,f46,f47,f48,f49,f50,f51,f52,f55,f57,f58,f60,f62,f116,f117,f167,f168,f169,f170,f171,f292"

// GetRealtimeQuote 获取实时行情。§信号速度 S4：三级链 新浪→腾讯→东财（东财仅作末位兜底）。
// 结果按 quoteTTL 短期缓存，同一股票在窗口内的重复请求直接命中缓存。
// 东财 push2 接口返回的价格字段（F43/F44/F45/F46/F60）单位为分，需 ÷100 转换为元。
// 返回 StockInfo，包含名称、价格、涨跌幅、成交量、换手率、主力净流入等。
// 注：主力净流入（NetInflow）仅东财提供且以 HasFlow 显式标注（§FIX-9e）；新浪/腾讯命中时
// HasFlow=false（缺数），东财返回真 0 时 HasFlow=true——消费方判"源未返回"必须看 HasFlow，不得再以 0 判空。
// GetRealtimeQuote returns a realtime quote via the §S4 chain Sina→Tencent→EastMoney (EastMoney last as
// the final fallback). Results are cached for quoteTTL; prices from EastMoney come back in cents (/100).
// NetInflow (main-force flow) is only provided by EastMoney, flagged by HasFlow (§FIX-9e): Sina/Tencent
// hits leave HasFlow=false; consumers must check HasFlow, never treat 0 as "missing".
func (m *MarketAPI) GetRealtimeQuote(code string) (*StockInfo, error) {
	code = stripSuffix(code)
	if c, ok := m.quoteHit(code); ok {
		return c, nil
	}
	// 主源：新浪单票实时行情（与 5s 快照同源，最稳）。
	// Primary: Sina single-stock quote (same source family as the 5s snapshot fetcher, most stable).
	sina, serr := m.GetSinaQuote(code)
	if serr == nil {
		m.quoteStore(code, sina)
		metrics.RecordDataSourceEvent("sina", "success")
		metrics.SetDataSourceLastSuccess("sina", cntime.Now().Unix())
		return sina, nil
	}
	metrics.RecordDataSourceEvent("sina", "failure")
	// 新浪失败 → 腾讯实时行情（ifzq/qt.gtimg.cn，通常更稳定）。
	// Fall back to Tencent realtime quotes when Sina fails.
	ten, terr := m.getTencentQuote(code)
	if terr == nil {
		m.quoteStore(code, ten)
		metrics.RecordDataSourceEvent("tencent", "success")
		metrics.SetDataSourceLastSuccess("tencent", cntime.Now().Unix())
		metrics.RecordDataSourceEvent("quote_chain", "degraded")
		return ten, nil
	}
	metrics.RecordDataSourceEvent("tencent", "failure")
	// 新浪/腾讯都失败 → 东财 push2 末位兜底。错误全部透传，避免上层误标失败源。
	// Final fallback: EastMoney push2 when both Sina and Tencent fail. All errors are passed through so
	// callers don't mislabel which source failed.
	info, emErr := m.getEastMoneyQuote(code)
	if emErr != nil {
		metrics.RecordDataSourceEvent("eastmoney", "failure")
		metrics.RecordDataSourceEvent("quote_chain", "blind")
		return nil, fmt.Errorf("sina: %v; tencent: %v; eastmoney: %v", serr, terr, emErr)
	}
	metrics.RecordDataSourceEvent("eastmoney", "success")
	metrics.SetDataSourceLastSuccess("eastmoney", cntime.Now().Unix())
	metrics.RecordDataSourceEvent("quote_chain", "degraded")
	m.quoteStore(code, info)
	return info, nil
}

// GetRealtimeQuoteWithFlow 获取含主力净流入的实时行情（consult 手动路径专用）。
// 行情链 §修复 QUOTE-CHAIN(20260920)（用户裁决「东财不行就用同花顺，东财兜底」）：
//
//	① 同花顺 realhead（首选：免费口，且是**唯一**带换手率的免费源）
//	② 新浪 ③ 腾讯（无换手率，仅作可用性兜底）
//	④ 东财（末位兜底，绝不作第一/主源）
//
// 之所以把东财从首位挪到末位：push2 主站不可达时旧链（东财优先）会一路落到新浪，
// 而新浪/腾讯都没有换手率字段 → 咨询页换手率恒为 0 → 模型只能答"数据缺失"。
// 净流入补数（见 §FLOW-ENRICH，只取流字段、绝不覆盖价/量/换手率）：
// 走 GetStockMoneyFlow = 东财 fflow/kline（口径基准）→ 同花顺官方 hithink capital-flow
// 快照（§ENH-2，需 HITHINK_FINANCE_API_KEY）。两者都拿不到时才沿用行情源自带的流值
// （§修复 EM-F62-MIRROR(20260920)：东财行情腿的 f62 在镜像服务时已被标记为不可信，
// 见 getEastMoneyQuote）；仍无流值则保持 HasFlow=false
// （§FIX-9e 缺数语义：模型须答"数据源未返回"而不是编造 0）。
// 不走 quoteTTL 共享缓存（避免复用主循环缓存的无换手率快照），每次直连。
// GetRealtimeQuoteWithFlow returns a quote with main-force net inflow, used by the consult
// manual path. Quote chain: THS → Sina → Tencent → EastMoney (EastMoney last). THS is the
// only free source carrying turnover, which is why it leads. Net inflow is enriched separately
// via GetStockMoneyFlow (EastMoney fflow first, hithink snapshot second) without touching
// price/volume.
func (m *MarketAPI) GetRealtimeQuoteWithFlow(code string) (*StockInfo, error) {
	code = stripSuffix(code)
	var info *StockInfo
	var errs []string

	// ① 同花顺 realhead（首选）
	if ths, terr := m.getTHSQuote(code); terr == nil && ths != nil && ths.Price > 0 {
		info = ths
	} else {
		errs = append(errs, fmt.Sprintf("ths: %v", terr))
	}

	// ② 新浪
	if info == nil {
		if sina, serr := m.GetSinaQuote(code); serr == nil && sina != nil && sina.Price > 0 {
			info = sina
		} else {
			errs = append(errs, fmt.Sprintf("sina: %v", serr))
		}
	}

	// ③ 腾讯
	if info == nil {
		if ten, terr := m.getTencentQuote(code); terr == nil && ten != nil && ten.Price > 0 {
			info = ten
		} else {
			errs = append(errs, fmt.Sprintf("tencent: %v", terr))
		}
	}

	// ④ 东财（末位兜底）
	if info == nil {
		if em, eerr := m.getEastMoneyQuote(code); eerr == nil && em != nil && em.Price > 0 {
			info = em
		} else {
			errs = append(errs, fmt.Sprintf("eastmoney: %v", eerr))
		}
	}
	if info == nil {
		return nil, fmt.Errorf("所有行情源均失败 for %s: %s", code, strings.Join(errs, "; "))
	}

	// §FLOW-ENRICH：补主力净流入（只补流字段，绝不覆盖价/量/换手率）。
	// §修复 EM-FFLOW(20260920)：口径基准是 fflow（GetStockMoneyFlow：东财 fflow → 同花顺官方快照），
	// **不再**拿行情接口自带的 f62 当唯一来源——实测 2026-09-20 唯一可达的东财主机（delay 镜像）
	// 对 stock/get 的 f62 恒定返回占位值 2（6 只样本全部为 2，真值应为 ±亿元量级），
	// 据此展示等于长期输出"主力净流入 0.00万元"。仅当 fflow/hithink 都拿不到时，
	// 才沿用行情源自带的流值（如东财行情命中且其 f62 可信时）。
	quoteHasFlow := info.HasFlow
	if cf, cerr := m.GetStockMoneyFlow(code); cerr == nil && cf != nil {
		info.NetInflow, info.HasFlow = cf.NetInflow, true
	} else if !quoteHasFlow {
		// 两个可信来源都失败 → 老实报缺数（§FIX-9e：不得编造 0）。
		info.NetInflow, info.HasFlow = 0, false
	}
	return info, nil
}

// getTHSQuote 取同花顺实时行情；未注入 THS 客户端时返回错误（调用方据此降级下一步）。
// getTHSQuote fetches a THS quote; errors out when no client is injected so the chain degrades.
func (m *MarketAPI) getTHSQuote(code string) (*StockInfo, error) {
	if m.ths == nil {
		return nil, fmt.Errorf("同花顺客户端未注入")
	}
	return m.ths.GetQuote(code)
}

// SetTHSClient 注入同花顺客户端（consult 行情链首选源）。传 nil 表示不启用该步。
// SetTHSClient injects the THS client used as the consult quote chain's first source.
func (m *MarketAPI) SetTHSClient(ths *THSClient) {
	m.ths = ths
}

// enrichFlowFromHithink §ENH-2：新浪/腾讯快照本身无主力净流入字段（HasFlow=false），
// 东财熔断时用同花顺官方 capital-flow 快照补 NetInflow（单位=元，口径同 f62=超大+大净额）
// 并置 HasFlow=true；补数失败静默保持 HasFlow=false（§FIX-9e 缺数语义不破坏）。
func (m *MarketAPI) enrichFlowFromHithink(si *StockInfo) {
	if si == nil || si.HasFlow {
		return
	}
	cf, err := hithinkStockMoneyFlow(si.Code)
	if err != nil || cf == nil {
		return
	}
	si.NetInflow = cf.NetInflow
	si.HasFlow = true
}

// 注：原 enrichFlowFromEastMoney（用行情接口 f62 补流）已删除——§修复 EM-FFLOW(20260920)：
// 唯一可达的东财主机（delay 镜像）对 stock/get 的 f62 恒返回占位值 2，据此补流等于写入错值。
// 资金流统一改由 GetStockMoneyFlow（东财 fflow → 同花顺官方快照）提供，见 GetRealtimeQuoteWithFlow。
// The old f62-based helper was removed: the only reachable EastMoney host returns a placeholder 2
// for stock/get's f62, so filling flow from it wrote a wrong value. Flow now comes from
// GetStockMoneyFlow (EastMoney fflow → official THS snapshot).

// checkEastMoneyHealth 探测东财行情源是否可用。
// （checkEastMoneyHealth probes whether the EastMoney data source is available.）
func (m *MarketAPI) checkEastMoneyHealth(code string) bool {
	_, err := m.getEastMoneyQuote(code)
	return err == nil
}

// checkSinaHealth 探测新浪行情源是否可用。
// （checkSinaHealth probes whether the Sina data source is available.）
func (m *MarketAPI) checkSinaHealth(code string) bool {
	_, err := m.GetSinaQuote(code)
	return err == nil
}

// checkTencentHealth 探测腾讯行情源是否可用。
// （checkTencentHealth probes whether the Tencent data source is available.）
func (m *MarketAPI) checkTencentHealth(code string) bool {
	_, err := m.getTencentQuote(code)
	return err == nil
}

// healthCheckTimeout §F-18：健康探测总时限（测试可缩短；生产 3s）。
var healthCheckTimeout = 3 * time.Second

// HealthCheck 探测所有行情源的可用性。
// §F-18（2026-10-20）：三条上游探测改为**并发 + 总时限**——旧实现串行三连探，
// 首屏健康读数要等三条腿之和（现网约 1.3s）。现在总耗时≈最慢单腿，超过 3s 未回的腿
// 按 false（不可用）收口，绝不让一个挂起的源把整个健康接口拖死。
// 返回每个数据源的探测结果（true=可用，false=不可用/超时）。
func (m *MarketAPI) HealthCheck() map[string]bool {
	result := map[string]bool{"eastmoney": false, "sina": false, "tencent": false, "ths": false}
	probes := []struct {
		name string
		fn   func() bool
	}{
		{"eastmoney", func() bool { return m.checkEastMoneyHealth("000021") }},
		{"sina", func() bool { return m.checkSinaHealth("600580") }},
		{"tencent", func() bool { return m.checkTencentHealth("000021") }},
	}
	type probeResult struct {
		name string
		ok   bool
	}
	ch := make(chan probeResult, len(probes))
	for _, p := range probes {
		go func(name string, fn func() bool) { ch <- probeResult{name, fn()} }(p.name, p.fn)
	}
	timeout := time.After(healthCheckTimeout)
	for i := 0; i < len(probes); i++ {
		select {
		case r := <-ch:
			result[r.name] = r.ok
		case <-timeout:
			// 超时后未回的腿保持 false；goroutine 结果写进带缓冲通道后自行退出，不泄漏。
			log.Printf("[market] HealthCheck 超过 %s 仍有腿未返回，按不可用收口", healthCheckTimeout)
			return result
		}
	}
	// 探测同花顺：由 DataCoordinator 联合探测，前端通过 /api/data_source_health 汇总；
	// 此处保持兼容，返回 false。
	result["ths"] = false
	return result
}

// 返回副本而非原指针，避免调用方修改污染缓存。
// quoteHit returns a copy of a cached quote (nil,false if missing/expired);
// a copy is returned to avoid callers mutating the shared cache.
func (m *MarketAPI) quoteHit(code string) (*StockInfo, bool) {
	m.quoteMu.Lock()
	defer m.quoteMu.Unlock()
	c, ok := m.quoteCache[code]
	if !ok || time.Since(c.at) > quoteTTL {
		return nil, false
	}
	cp := *c.si
	return &cp, true
}

// quoteStore 将行情快照写入缓存，并记录当前时间。
// quoteStore caches a quote snapshot with the current write time.
func (m *MarketAPI) quoteStore(code string, si *StockInfo) {
	m.quoteMu.Lock()
	m.quoteCache[code] = cachedQuote{si: si, at: time.Now()}
	m.quoteMu.Unlock()
}

// getEastMoneyQuote 通过东方财富 push2 stock/get 接口拉取单只股票实时行情。
// 返回的 F43/F44/F45/F46/F60 价格字段单位为分，已 ÷100 转换为元。
// F170 涨跌幅 / F168 换手率 / F169 涨跌额 均为基准值 ×100，已 ÷100 转换。
// F50 为量比（非涨跌幅），注意勿混淆。
// getEastMoneyQuote pulls one stock's realtime quote via push2 stock/get.
// Price fields (F43/F44/F45/F46/F60) are in cent units and divided by 100 to Yuan;
// F170/F168/F169 are scaled by 100; F50 is the volume ratio, not change pct.
// getTencentQuote 通过腾讯行情接口拉取单只股票实时行情（qt.gtimg.cn，GBK 编码 CSV）。
// 返回格式：v_sz000021="51~深科技~000021~39.55~40.35~41.00~...~-0.80~-1.98~41.78~39.53~..."
// 字段索引（分号 CSV）：0市场标记 1名称 2代码 3现价 4昨收 5今开 6成交量(手) ... 31涨跌额 32涨跌幅 33最高 34最低
func (m *MarketAPI) getTencentQuote(code string) (*StockInfo, error) {
	quotes := m.getTencentQuotes([]string{code})
	if si, ok := quotes[code]; ok {
		return si, nil
	}
	return nil, fmt.Errorf("tencent: no quote data for %s", code)
}

// GetTencentQuotes 批量获取腾讯实时行情（单次请求多只，逗号分隔），返回 code → StockInfo。
// 未解析成功的代码不会出现在返回映射中。
// （GetTencentQuotes fetches many Tencent realtime quotes in one request and returns code→StockInfo.）
func (m *MarketAPI) GetTencentQuotes(codes []string) map[string]*StockInfo {
	return m.getTencentQuotes(codes)
}

// tencentQuoteRe 匹配腾讯行情行：v_sz000021="...";
var tencentQuoteRe = regexp.MustCompile(`v_(?:sh|sz|bj)(\d+)\s*=\s*"([^"]*)"`)

// getTencentQuotes 发起单次腾讯批量请求并解析全部行。
func (m *MarketAPI) getTencentQuotes(codes []string) map[string]*StockInfo {
	out := make(map[string]*StockInfo, len(codes))
	if len(codes) == 0 {
		return out
	}
	var parts []string
	for _, c := range codes {
		c = stripSuffix(c)
		prefix := "sz"
		if strings.HasPrefix(c, "6") || strings.HasPrefix(c, "5") {
			prefix = "sh"
		}
		if strings.HasPrefix(c, "4") || strings.HasPrefix(c, "8") || strings.HasPrefix(c, "9") {
			prefix = "bj"
		}
		parts = append(parts, prefix+c)
	}
	url := "https://qt.gtimg.cn/q=" + strings.Join(parts, ",")
	TencentLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return out
	}
	// 携带浏览器 UA/Referer，规避腾讯对脚本请求的限流或拒绝。
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://gu.qq.com/")
	resp, err := m.client.Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return out
	}
	// 腾讯返回 GBK 编码，转 UTF-8 后按 ~ 分隔 CSV 解析。
	utfBody, _, _ := transform.String(simplifiedchinese.GBK.NewDecoder(), string(body))
	for _, mch := range tencentQuoteRe.FindAllStringSubmatch(utfBody, -1) {
		if len(mch) < 3 {
			continue
		}
		code := mch[1]
		fields := strings.Split(mch[2], "~")
		if len(fields) < 35 {
			continue
		}
		// 腾讯行情字段索引：1名称 3现价 4昨收 5今开 6成交量 32涨跌幅 33最高 34最低。
		price, _ := strconv.ParseFloat(fields[3], 64)
		prevClose, _ := strconv.ParseFloat(fields[4], 64)
		chg, _ := strconv.ParseFloat(fields[32], 64)
		open, _ := strconv.ParseFloat(fields[5], 64)
		high, _ := strconv.ParseFloat(fields[33], 64)
		low, _ := strconv.ParseFloat(fields[34], 64)
		vol, _ := strconv.ParseFloat(fields[6], 64)
		si := &StockInfo{
			Code:      code,
			Name:      fields[1],
			Price:     price,
			Open:      open,
			High:      high,
			Low:       low,
			Close:     prevClose,
			PrevClose: prevClose, // §P1-5 显式昨收（腾讯字段 4）
			Volume:    vol * 100, // 手 → 股
			ChangePct: chg,
		}
		// §修复 TX-TURNOVER(20260920)：腾讯字段 37=成交额(万元)、38=换手率(%)。
		// 此前只取成交量，导致东财不可达降级到腾讯时换手率/成交额恒为 0——咨询数据块出现
		// "换手率 0.00%"，而反幻觉审计(engine.auditNumbers)又会把模型口中的真实换手率
		// 判为编造替换成 [数据缺失]（实测 2026-09-20 光智科技 11.70%）。
		// 字段 38 需要 len(fields) > 38，故单独做长度判定，不抬高上面的基础长度门槛。
		if len(fields) > 38 {
			if amt, aerr := strconv.ParseFloat(fields[37], 64); aerr == nil {
				si.Amount = amt * 1e4 // 万元 → 元
			}
			if to, terr := strconv.ParseFloat(fields[38], 64); terr == nil {
				si.Turnover = to
			}
		}
		out[code] = si
	}
	return out
}

// getEastMoneyQuote 通过东方财富 push2 单股接口拉取实时行情并填充 StockInfo。
// 内部已走 EastMoneyLimiter 限流；失败时返回错误，由上层调用方决定降级策略。
func (m *MarketAPI) getEastMoneyQuote(code string) (*StockInfo, error) {
	sid := secID(code)
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/get?secid=%s&fields=%s", sid, stockQuoteFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney http: %v", err)
	}
	defer resp.Body.Close()
	// §修复 EM-F62-MIRROR(20260920)：f62 可信度**按实际服务主机**判定。
	// 实测 2026-09-20：唯一可达的镜像主机对 stock/get 的 f62 恒定返回占位值 2
	// （6 只样本全部为 2，真值应为 ±亿元量级）；而**同一镜像**的 clist/get f62 返回真值
	// （航空机场 92,713,920 等）——说明这是 stock/get 的**端点级**缺陷，不是供应商级。
	// 因此只在地由**主站**服务时采信 f62；镜像服务时宁可不给流值（HasFlow=false），
	// 也不把 2 元当"主力净流入"透出（错而不报比缺数更危险）。
	// 注：无法识别服务主机时按"可信"处理（保持既有行为，仅测试构造的响应可能无 Request）。
	f62Trusted := true
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Host == emMirrorPush2Host {
		f62Trusted = false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney read: %v", err)
	}
	var raw struct {
		Data struct {
			F43  float64  `json:"f43"`  // 当前价（分）
			F44  float64  `json:"f44"`  // 最高（分）
			F45  float64  `json:"f45"`  // 最低（分）
			F46  float64  `json:"f46"`  // 开盘（分）
			F60  float64  `json:"f60"`  // 昨收（分）
			F47  float64  `json:"f47"`  // 成交量（手，1手=100股）
			F48  float64  `json:"f48"`  // 成交额（元）
			F49  float64  `json:"f49"`  // 成交额辅助字段（与 F48 同口径，冗余）
			F50  float64  `json:"f50"`  // 量比（非涨跌幅）
			F57  string   `json:"f57"`  // 代码
			F58  string   `json:"f58"`  // 名称
			F168 float64  `json:"f168"` // 换手率 ×100
			F169 float64  `json:"f169"` // 涨跌额 ×100
			F170 float64  `json:"f170"` // 涨跌幅 ×100
			F62  *float64 `json:"f62"`  // 主力净流入（元）§FIX-9e：指针区分"字段缺失"与真 0
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney json: %v", err)
	}
	if raw.Data.F43 == 0 {
		return nil, fmt.Errorf("eastmoney: no data for %s", code)
	}
	// 组装 StockInfo：价格类字段以「分」为单位需 ÷100，成交量以「手」计需 ×100 换算为股。
	volHands := raw.Data.F47
	amount := raw.Data.F48
	if amount == 0 {
		amount = raw.Data.F49
	}
	// §FIX-9e(20260919)：f62 用指针解析——响应缺字段≠净流入为 0，HasFlow 显式携带可信度。
	si := &StockInfo{
		Code:      code,
		Name:      raw.Data.F58,
		Price:     raw.Data.F43 / 100,
		Open:      raw.Data.F46 / 100,
		High:      raw.Data.F44 / 100,
		Low:       raw.Data.F45 / 100,
		Close:     raw.Data.F60 / 100,
		PrevClose: raw.Data.F60 / 100, // §P1-5 显式昨收（东财 F60）
		Volume:    volHands * 100,     // 手→股，与新浪日K/余量表单位对齐
		Amount:    amount,
		ChangePct: raw.Data.F170 / 100,
		Turnover:  raw.Data.F168 / 100,
	}
	if raw.Data.F62 != nil && f62Trusted {
		si.NetInflow = *raw.Data.F62
		si.HasFlow = true
	}
	return si, nil
}

// GetAuctionData 获取指定股票的集合竞价数据（9:15-9:25 时段）。
// 通过东方财富 push2 接口获取盘前数据，含竞价价格和成交量。
// GetAuctionData returns pre-open auction data (9:15-9:25) via EastMoney push2,
// currently delegating to the realtime quote endpoint.
func (m *MarketAPI) GetAuctionData(code string) (*StockInfo, error) {
	return m.GetRealtimeQuote(code)
}

// ── 东方财富板块列表 ──

// sectorListFields 东方财富板块列表字段（精简版，兼容性好）。
// sectorListFields is the compact EastMoney sector list field set.
const sectorListFields = "f12,f14,f3,f20,f62,f6,f104,f105,f184"

// GetSectorList 获取东方财富行业板块行情列表。
// 返回全量板块（约 86 个行业 + 概念更多），包含涨跌幅、成交额、涨停家数、主力净流入等。
// §R3-8 P1-L 分页截断修复：此前 pz=50 单页当全量用——东财行业板块约 86 个，
// 板块扫描/热点评分/情绪面建立在残缺列表上且无任何告警。现 pz=500 一次取全，
// 并在 total > 返回数时打警告日志（防御上游再变）。
//
// §修复 EM-SECTOR-PAGE(20260920)：主站不可达时**改走镜像显式分页**取全（见 getSectorListFromMirror）。
// 此前主站一挂，东财板块列表就整表失败 → `GetSectors` 的"同花顺买结构 + 东财填行情"
// 合并策略退化成只有同花顺（板块 net_inflow/涨停家数长期没有东财侧来源）。
// 注意这里**没有**放宽 `emFailoverPaths` 的 `pz ≤ 100` 门槛：那次转移会把 496 个板块
// 静默截断成 100 个（正是门槛要防的形态）；分页是**把"取全"这件事显式做掉**，
// 而不是让单页请求去顶替全量。
// English: R3-8 P1-L — pz=500 in one call, warn when total exceeds what came back.
// EM-SECTOR-PAGE(20260920): when the primary host is down, fall back to EXPLICIT pagination on
// the mirror rather than relaxing the pz<=100 failover guard (which would silently truncate 496
// boards to 100). Pagination makes "fetch them all" explicit instead of letting one page stand in
// for the whole list.
func (m *MarketAPI) GetSectorList() ([]SectorInfo, error) {
	// ① 主站单次取全（pz=500）：与改造前完全一致，主站可用时行为零变化。
	sectors, err := m.getSectorListPrimary()
	if err == nil && len(sectors) > 0 {
		return sectors, nil
	}
	// ② 主站不可达/空 → 镜像分页取全（镜像对 clist 的 pz 硬封顶 100，故必须翻页）。
	mirror, merr := m.getSectorListFromMirror()
	if merr != nil {
		// 双路皆败：两段错误都带上，避免上层误标失败源。
		return nil, fmt.Errorf("eastmoney sector list: 主站: %v; 镜像分页: %v", err, merr)
	}
	log.Printf("[market] 东财板块列表: 主站不可用，经镜像分页取回 %d 个板块", len(mirror))
	return mirror, nil
}

// getSectorListPrimary 主站单页取全板块列表（pz=500）。
// English: primary-host single-call sector list (pz=500).
func (m *MarketAPI) getSectorListPrimary() ([]SectorInfo, error) {
	url := fmt.Sprintf("https://%s/api/qt/clist/get?pn=1&pz=%d&fs=m:90+t:2&fields=%s",
		emPrimaryPush2Host, emSectorListPrimaryPageSize, sectorListFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("http: %v", err)
	}
	log.Printf("eastmoney sector list status: %d", resp.StatusCode)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read: %v", err)
	}
	sectors, err := parseSectorList(body)
	if err != nil {
		return nil, fmt.Errorf("parse: %v", err)
	}
	if len(sectors) == 0 {
		return nil, fmt.Errorf("空列表")
	}
	if total := parseSectorListTotal(body); total > len(sectors) {
		log.Printf("[market] 警告: 东财板块 total=%d 但仅取回 %d（分页参数需跟进）", total, len(sectors))
	}
	return sectors, nil
}

// getSectorListFromMirror 经镜像**显式分页**取全板块列表。
//
// §修复 EM-SECTOR-PAGE(20260920) 实测依据（2026-09-20，本机直连镜像）：
//
//	pn=1  total=496 returned=100  BK0420 → BK1225
//	pn=2  total=496 returned=100  BK1226 → BK1329
//	pn=3  total=496 returned=100  BK1330 → BK1431
//	pn=4  total=496 returned=100  BK1432 → BK1531
//	pn=5  total=496 returned= 96  BK1532 → BK1627
//	pn=6  rc=102  data:null（越界）
//	→ 累计 496 条，**去重后仍 496，跨页零重复**，每页 total 恒为 496。
//
// 分页契约（本函数的核心不变量）：**要么返回完整全量，要么返回错误**。
// 绝不把部分结果当完整列表返回——"静默截断"正是当初把 pz>100 排除在转移之外要防的形态，
// 分页只是换了个地方取数，不能把该形态重新引入。
// 另设页数硬顶 `emSectorListMaxPages`：上游 total 异常（如返回天文数字）时宁可报错，
// 也不做无界请求。
// English: explicit mirror pagination for the sector list. Contract: either the COMPLETE list or
// an error — never a partial list presented as complete. Pages are capped so an anomalous upstream
// `total` cannot trigger unbounded requests.
func (m *MarketAPI) getSectorListFromMirror() ([]SectorInfo, error) {
	first, total, err := m.fetchSectorListMirrorPage(1, emMirrorMaxPageSize)
	if err != nil {
		return nil, fmt.Errorf("第 1 页: %w", err)
	}
	if len(first) == 0 {
		return nil, fmt.Errorf("第 1 页为空")
	}
	// 首页即全量（板块数 ≤ 100）时无需翻页。
	if total <= len(first) {
		return first, nil
	}
	want := (total + emMirrorMaxPageSize - 1) / emMirrorMaxPageSize
	if want > emSectorListMaxPages {
		return nil, fmt.Errorf("total=%d 需 %d 页，超出上限 %d，拒绝分页（防无界请求）",
			total, want, emSectorListMaxPages)
	}
	out := make([]SectorInfo, 0, total)
	seen := make(map[string]bool, total)
	addPage := func(page []SectorInfo) int {
		added := 0
		for _, s := range page {
			if s.Code == "" || seen[s.Code] {
				continue
			}
			seen[s.Code] = true
			out = append(out, s)
			added++
		}
		return added
	}
	addPage(first)
	for pn := 2; pn <= want; pn++ {
		page, _, perr := m.fetchSectorListMirrorPage(pn, emMirrorMaxPageSize)
		if perr != nil {
			return nil, fmt.Errorf("第 %d/%d 页失败: %w（已取 %d/%d，不返回部分结果）",
				pn, want, perr, len(out), total)
		}
		added := addPage(page)
		// 该页一条新数据都没有却仍未凑齐 → 分页错位（或上游改了分页语义）。
		// 继续翻只会把同一批数据重复取一遍，静默返回"看起来 496 条其实有空洞"的列表。
		if added == 0 && len(out) < total {
			return nil, fmt.Errorf("第 %d/%d 页无新增（已取 %d/%d），分页疑似错位，不返回部分结果",
				pn, want, len(out), total)
		}
	}
	if len(out) < total {
		return nil, fmt.Errorf("分页取回 %d/%d，不返回部分结果", len(out), total)
	}
	return out, nil
}

// fetchSectorListMirrorPage 取镜像上的一页板块列表，同时返回该页声明的 data.total。
// 复用 getWithHeaders 以继承限流与"主机+路径"维度的熔断记账（镜像自身故障时快速失败）。
// English: fetches one paginated sector page from the mirror, reusing getWithHeaders so rate
// limiting and per-host+path circuit breaking still apply.
func (m *MarketAPI) fetchSectorListMirrorPage(pn, pz int) ([]SectorInfo, int, error) {
	url := fmt.Sprintf("https://%s/api/qt/clist/get?pn=%d&pz=%d&fs=m:90+t:2&fields=%s",
		emMirrorPush2Host, pn, pz, sectorListFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, 0, fmt.Errorf("http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("read: %v", err)
	}
	sectors, err := parseSectorList(body)
	if err != nil {
		return nil, 0, fmt.Errorf("parse: %v", err)
	}
	return sectors, parseSectorListTotal(body), nil
}

// parseSectorListTotal 读取响应里的 data.total（解析失败返回 0，不阻断调用方）。
// English: reads data.total from the response; 0 on any parse failure.
func parseSectorListTotal(body []byte) int {
	var raw struct {
		Data *struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Data == nil {
		return 0
	}
	return raw.Data.Total
}

// parseSectorList 解析东方财富板块列表 JSON。
// 东财返回 diff 为 map[string]sectorRawItem，key 为板块索引。
// parseSectorList parses the EastMoney sector-list JSON; diff arrives as a
// map whose keys are board indexes.
func parseSectorList(body []byte) ([]SectorInfo, error) {
	var raw struct {
		Data *struct {
			Total int                      `json:"total"` // 板块总数
			Diff  map[string]sectorRawItem `json:"diff"`  // 板块明细（key 为索引）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney sector json: %v", err)
	}
	if raw.Data == nil || len(raw.Data.Diff) == 0 {
		return nil, nil
	}
	sectors := make([]SectorInfo, 0, len(raw.Data.Diff))
	for _, item := range raw.Data.Diff {
		if item.Code == "" {
			continue
		}
		// 东财 f3 为基点（1=0.01%），统一 ÷100 转百分位
		cp := item.ChangePct / 100
		sectors = append(sectors, SectorInfo{
			Code:       item.Code,
			Name:       item.Name,
			ChangePct:  cp,
			Amount:     item.Amount,
			NetInflow:  item.NetInflow,
			Turnover:   item.Turnover,
			FlowPctBps: item.FlowPctBps,
			LimitupCnt: item.LimitupCnt,
			VolumeRank: item.VolumeRank,
		})
	}
	return sectors, nil
}

// ── 东方财富板块成分股 ──

// getSectorFields 东方财富板块成分股查询字段。
// 与 parseSectorStocks 使用的解析标签一致：f12/f14/f2/f3/f4/f15/f16/f17/f18/f5/f6/f7。
// getSectorFields lists the EastMoney sector-constituent fields,
// matching the tags parsed in parseSectorStocks.
const getSectorFields = "f12,f14,f2,f3,f4,f15,f16,f17,f18,f5,f6,f7"

// GetSectorStocks 获取指定板块的成分股列表。
// sectorCode 为板块代码（如 "BK0477"），topN 限制返回数量。
// GetSectorStocks returns constituents of a sector; sectorCode like "BK0477",
// topN caps the number of returned stocks.
func (m *MarketAPI) GetSectorStocks(sectorCode string, topN int) ([]StockInfo, error) {
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=%d&po=1&np=1&fs=b:%s&fields=%s", topN, sectorCode, getSectorFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks read: %v", err)
	}
	return parseSectorStocks(body)
}

// sectorStockRow 东财 clist 的单行原始字段（板块成分股口径）。
// sectorStockRow is one raw row of the EastMoney clist response (sector-constituent flavor).
type sectorStockRow struct {
	F12 string  `json:"f12"` // 代码
	F14 string  `json:"f14"` // 名称
	F2  float64 `json:"f2"`  // 最新价
	F3  float64 `json:"f3"`  // 涨跌幅
	F4  float64 `json:"f4"`  // 涨跌额
	F15 float64 `json:"f15"` // 最高
	F16 float64 `json:"f16"` // 最低
	F17 float64 `json:"f17"` // 开盘
	F18 float64 `json:"f18"` // 昨收
	F5  float64 `json:"f5"`  // 成交量
	F6  float64 `json:"f6"`  // 成交额
	F7  float64 `json:"f7"`  // 换手率
}

// decodeClistRows 解出 clist 响应中的行集合（diff 数组形态 / diff 映射形态 / items 别名）。
// §修复 SECTOR-STOCKS(20260920)：东财 clist 的行集合字段是 data.diff，旧实现却去读
// data.items（该字段在 clist 响应中并不存在），导致 GetSectorStocks **恒返回空表且不报错**——
// 板块成分股/热点池静默为空。实测 2026-09-20：fs=b:BK0739 返回 {"data":{"total":35,"diff":[...]}}。
// diff 有两种形态：带 np/po 参数时为数组，部分调用为 {"0":{…},"1":{…}} 映射；
// 映射形态按 key 的数值序还原（保持 po 排序语义），非数值 key 的项原序追加不丢数据。
// items 仅作兼容别名保留，不作为首选。
// English: clist rows live under data.diff — the old code read data.items, a field clist never
// returns, so GetSectorStocks silently yielded an empty list (sector constituents / hot pool empty).
// diff arrives either as an array or as an index-keyed map; the map form is re-ordered by numeric
// key to preserve the server's po ordering. items is kept only as a compatibility alias.
func decodeClistRows(raw json.RawMessage) []sectorStockRow {
	if len(raw) == 0 {
		return nil
	}
	var arr []sectorStockRow
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr
	}
	var m map[string]sectorStockRow
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	rows := make([]sectorStockRow, 0, len(m))
	keys := make([]int, 0, len(m))
	for k := range m {
		if n, aerr := strconv.Atoi(k); aerr == nil {
			keys = append(keys, n)
		}
	}
	sort.Ints(keys)
	for _, k := range keys {
		rows = append(rows, m[strconv.Itoa(k)])
	}
	if len(keys) != len(m) {
		// 非数值 key：按 map 原序补齐，宁可顺序不确定也不丢行。
		for k, v := range m {
			if _, aerr := strconv.Atoi(k); aerr != nil {
				rows = append(rows, v)
			}
		}
	}
	return rows
}

// parseSectorStocks 解析东方财富板块成分股 JSON。
// 行集合取 data.diff（数组或索引映射两种形态，见 decodeClistRows），data.items 作兼容别名。
// 价格字段 F2/F15/F16/F17/F18 单位为分，需 ÷100 转换为元。
// 涨跌幅 F3 单位为基点（1 基点 = 0.01%），需 ÷100 转换为百分数。
// parseSectorStocks parses the EastMoney sector-constituent JSON. Rows come from data.diff
// (array or index-keyed map — see decodeClistRows), with data.items accepted as an alias.
// Price fields (F2/F15/F16/F17/F18) are in cents (/100 to Yuan); F3 is a basis-point value.
func parseSectorStocks(body []byte) ([]StockInfo, error) {
	var raw struct {
		Data struct {
			Diff  json.RawMessage `json:"diff"`  // 首选行集合（数组或索引映射）
			Items json.RawMessage `json:"items"` // 兼容别名（历史上游/夹具形态）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney sector stocks json: %v", err)
	}
	rows := decodeClistRows(raw.Data.Diff)
	if len(rows) == 0 {
		rows = decodeClistRows(raw.Data.Items)
	}
	// 逐行组装板块成分股列表（价格字段以「分」为单位需 ÷100，涨跌幅为 ×100 的千分数）。
	stocks := make([]StockInfo, 0, len(rows))
	for _, item := range rows {
		if item.F12 == "" {
			continue
		}
		stocks = append(stocks, StockInfo{
			Code:      item.F12,
			Name:      item.F14,
			Price:     item.F2 / 100,
			ChangePct: item.F3 / 100,
			High:      item.F15 / 100,
			Low:       item.F16 / 100,
			Open:      item.F17 / 100,
			Close:     item.F18 / 100,
			PrevClose: item.F18 / 100, // §P1-5 显式昨收（东财列表 F18）
			Volume:    item.F5,
			Amount:    item.F6,
			Turnover:  item.F7,
		})
	}
	return stocks, nil
}

// ── 新浪 K 线 ──

// GetSinaKLine 获取新浪财经日 K 线数据。
// code 为股票代码，count 为请求的 K 线根数（通常 30-120）。
// 仅支持日线（period="101"）。
// GetSinaKLine fetches Sina daily K-line data (daily only, period "101").
func (m *MarketAPI) GetSinaKLine(code string, count int) ([]KLine, error) {
	// Sina KLine 需要 sh/sz 前缀（如 sh600519），不能用 EastMoney 的 1.600519 格式
	prefix := "sh"
	if !strings.HasPrefix(code, "6") && !strings.HasPrefix(code, "5") {
		prefix = "sz"
	}
	url := fmt.Sprintf("https://money.finance.sina.com.cn/quotes_service/api/json_v2.php/CN_MarketData.getKLineData?symbol=%s%s&scale=240&datalen=%d", prefix, code, count)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina kline request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina kline http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina kline read: %v", err)
	}
	return parseSinaKLine(body)
}

// sinaKLineRaw 新浪 K 线数据原始行。
// sinaKLineRaw is one raw Sina K-line row.
type sinaKLineRaw struct {
	Day    string `json:"day"`    // 日期（yyyy-mm-dd）
	Open   string `json:"open"`   // 开盘价
	High   string `json:"high"`   // 最高价
	Low    string `json:"low"`    // 最低价
	Close  string `json:"close"`  // 收盘价
	Volume string `json:"volume"` // 成交量
	Amount string `json:"amount"` // 成交额
}

// GetSinaMinuteKLine 获取新浪财经分钟级 K 线。
// scale 为分钟数（1/5/15/30/60），count 为返回的K线根数。
// 分钟K线的 day 字段为 "YYYY-MM-DD HH:MM:SS" 格式，解析逻辑与日线不同。
// GetSinaMinuteKLine fetches Sina minute-level K-lines; scale is 1/5/15/30/60,
// and minute rows use "YYYY-MM-DD HH:MM:SS" timestamps (parsed differently).
func (m *MarketAPI) GetSinaMinuteKLine(code string, scale, count int) ([]KLine, error) {
	prefix := "sh"
	if !strings.HasPrefix(code, "6") && !strings.HasPrefix(code, "5") {
		prefix = "sz"
	}
	url := fmt.Sprintf("https://money.finance.sina.com.cn/quotes_service/api/json_v2.php/CN_MarketData.getKLineData?symbol=%s%s&scale=%d&ma=no&datalen=%d", prefix, code, scale, count)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	// 发送请求并读取响应体，随后解析 JSON K 线数组。
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline http: %v", err)
	}
	defer resp.Body.Close()
	// §N-12a：HTTP 层必须验状态码/Content-Type/空体——旧实现把 4xx/5xx 的 JSON 错误页
	// 也当 K 线解析，或对空体报出 "unexpected end of JSON input" 这种对客无意义的内部串。
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sina minute kline status: %d", resp.StatusCode)
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" && !strings.Contains(ct, "json") {
		return nil, fmt.Errorf("sina minute kline content-type: %s", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina minute kline read: %v", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("sina minute kline empty body")
	}
	var raw []sinaKLineRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina minute kline json: %v", err)
	}
	// null 与 [] 都是“该标的没有分钟数据”的合法信封，归 no_data，不再冒充源故障
	if len(raw) == 0 {
		return nil, ErrNoMinuteData
	}
	klines := make([]KLine, 0, len(raw))
	for _, r := range raw {
		if r.Day == "" {
			continue
		}
		// 一律按中国时区 cst 解析（显式 Asia/Shanghai），避免依赖运行机 time.Local 漂移。
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.Day, cst)
		if err != nil {
			continue
		}
		open, _ := strconv.ParseFloat(r.Open, 64)
		high, _ := strconv.ParseFloat(r.High, 64)
		low, _ := strconv.ParseFloat(r.Low, 64)
		close, _ := strconv.ParseFloat(r.Close, 64)
		volume, _ := strconv.ParseFloat(r.Volume, 64)
		amount, _ := strconv.ParseFloat(r.Amount, 64)
		klines = append(klines, KLine{
			Date:   t,
			Open:   open,
			High:   high,
			Low:    low,
			Close:  close,
			Volume: volume,
			Amount: amount,
		})
	}
	// 有行但全部被时间解析拒收：视作该标的无可用分钟数据（不是源故障）
	if len(klines) == 0 {
		return nil, ErrNoMinuteData
	}
	// 分钟数据源时间序不固定，统一按时间升序排序
	sort.Slice(klines, func(i, j int) bool {
		return klines[i].Date.Before(klines[j].Date)
	})
	return klines, nil
}

// parseSinaKLine 解析新浪 K 线 JSON 数组。
// 每行包含 day/open/high/low/close/volume/amount 字段。
// 返回按日期升序排列的 KLine 切片。
// parseSinaKLine parses a Sina K-line JSON array into time-ascending KLine rows.
func parseSinaKLine(body []byte) ([]KLine, error) {
	var raw []sinaKLineRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina kline json: %v", err)
	}
	klines := make([]KLine, 0, len(raw))
	for _, r := range raw {
		if r.Day == "" {
			continue
		}
		// 按中国时区 cst 解析日期（与分钟K保持一致口径，避免跨源时间比较错位）。
		t, err := time.ParseInLocation("2006-01-02", r.Day, cst)
		if err != nil {
			continue
		}
		open, _ := strconv.ParseFloat(r.Open, 64)
		high, _ := strconv.ParseFloat(r.High, 64)
		low, _ := strconv.ParseFloat(r.Low, 64)
		close, _ := strconv.ParseFloat(r.Close, 64)
		volume, _ := strconv.ParseFloat(r.Volume, 64)
		amount, _ := strconv.ParseFloat(r.Amount, 64)
		klines = append(klines, KLine{
			Date:   t,
			Open:   open,
			High:   high,
			Low:    low,
			Close:  close,
			Volume: volume,
			Amount: amount,
		})
	}
	// 新浪返回的是升序（旧->新），但历史上曾返回倒序，统一按时间升序排序保证稳健
	sort.SliceStable(klines, func(i, j int) bool {
		return klines[i].Date.Before(klines[j].Date)
	})
	return klines, nil
}

// ── 东方财富 K 线 ──

// GetKLine 获取东方财富 K 线数据。
// code 为股票代码，period 为周期（101=日线，102=周线，103=月线），count 为根数。
// GetKLine fetches EastMoney K-lines; period 101=day,102=week,103=month.
func (m *MarketAPI) GetKLine(code, period string, count int) ([]KLine, error) {
	return m.klineBySecID(secID(code), period, count)
}

// klineBySecID 按给定 secid 拉 K 线（个股/指数共用；§D1 指数 MA20 用指数 secid）。
// 复权口径统一：强制前复权(qfq, klineFQT=1)。全系统 K 线只能走此入口，
// 严禁在此混用后复权(hfq)或不复权，否则与下游均线/涨跌幅计算口径冲突。
// klineBySecID pulls K-lines by secid (shared by stocks/index). Adjustment is pinned to
// forward-adjusted (qfq); mixing hfq/unadjusted here corrupts downstream MA/pct math.
func (m *MarketAPI) klineBySecID(sid, period string, count int) ([]KLine, error) {
	// fqt 参数恒为前复权(qfq)，由 klineFQT 常量统一注入，杜绝跨源复权混算。
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/kline/get?secid=%s&klt=%s&lmt=%d&fqt=%s", sid, period, count, klineFQT)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney kline http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney kline read: %v", err)
	}
	var raw struct {
		Data struct {
			KLines []string `json:"klines"` // K 线 CSV 行数组
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney kline json: %v", err)
	}
	return parseEastMoneyKLine(raw.Data.KLines)
}

// parseEastMoneyKLine 解析东方财富 K 线 CSV 字符串数组。
// 每行格式：date,open,high,low,close,volume,amount[,...]
// parseEastMoneyKLine parses EastMoney K-line CSV rows:
// each line is date,open,high,low,close,volume,amount[, ...].
func parseEastMoneyKLine(rawLines []string) ([]KLine, error) {
	klines := make([]KLine, 0, len(rawLines))
	for _, line := range rawLines {
		parts := strings.Split(line, ",")
		if len(parts) < 7 {
			continue
		}
		// 统一用中国时区 cst 解析（禁止 time.Parse 默认 UTC，否则分钟K错 8 小时）。
		// 日线仅日期 "2006-01-02"；分钟线形如 "2006-01-02 15:04"。
		// Parse in the China zone cst (never time.Parse's UTC, which drifts minute K by 8h).
		// Daily rows are date-only "2006-01-02"; minute rows look like "2006-01-02 15:04".
		t, err := time.ParseInLocation("2006-01-02", parts[0], cst)
		if err != nil {
			// 分钟级别行带时分，回退到日期时间格式（仍按 cst 解析，消灭 8 小时错位）。
			t, err = time.ParseInLocation("2006-01-02 15:04", parts[0], cst)
			if err != nil {
				continue
			}
		}
		klines = append(klines, KLine{
			Date:   t,
			Open:   toFloat64(parts[1]),
			High:   toFloat64(parts[2]),
			Low:    toFloat64(parts[3]),
			Close:  toFloat64(parts[4]),
			Volume: toFloat64(parts[5]) * 100, // §修复 D1（2026-08-29）：东财 push2 kline volume 单位为手，
			// 实时行情 F47 已按 手→股(×100) 对齐（见 stockQuote 解析），此处漏乘导致 K 线量纲偏小、
			// 量比/换手等指标与实时口径不一致。统一乘 100 归为股。
			Amount: toFloat64(parts[6]),
		})
	}
	return klines, nil
}

// ── 新浪财经新闻 ──

// GetSinaNews 获取新浪财经新闻（快讯/滚动）。
// pageSize 限制返回条数。
// ValidateKLine §修复 D8（2026-08-29）：复权/解析异常的 K 线（复权口径错乱、脏数、零/负收盘价）
// 会污染下游均线/涨跌幅/打分。此处做粗粒度断言：丢弃含零/负收盘价或 NaN 的序列，
// 迫使上层降级链回落到第二源，而非把错误数据喂给指标计算。
func ValidateKLine(klines []KLine) bool {
	if len(klines) == 0 {
		return false
	}
	for _, k := range klines {
		if k.Close <= 0 || k.Open <= 0 || k.High <= 0 || k.Low <= 0 {
			return false
		}
		if math.IsNaN(k.Close) || math.IsNaN(k.Volume) {
			return false
		}
	}
	return true
}

// GetSinaNews 抓取新浪财经滚动快讯，pageSize 决定单次条数；走 SinaLimiter 限流，
// 只回原始条目，正文补全交给下游 GetArticle。
// §M3：出口统一记账真实健康数据（成功时间/连续错误数），供 NewsSourceHealth 消费。
// GetSinaNews fetches Sina Finance flash/rolling news capped by pageSize.
func (m *MarketAPI) GetSinaNews(pageSize int) ([]NewsItem, error) {
	items, err := m.fetchSinaNews(pageSize)
	m.recordNewsFetch(NewsSourceSina, err) // §M3 真实探测记账
	return items, err
}

// fetchSinaNews 新浪快讯抓取主体（原 GetSinaNews 实现，未改动逻辑）。
// fetchSinaNews is the original Sina news body (logic unchanged), wrapped by GetSinaNews.
func (m *MarketAPI) fetchSinaNews(pageSize int) ([]NewsItem, error) {
	url := fmt.Sprintf("https://feed.mix.sina.com.cn/api/roll/get?pageid=153&lid=2516&knum=%d", pageSize)
	// §ADAPTIVE-THROTTLE：冷却窗内 fast-fail；间距限流器照旧（两条机制各管一件事）。
	release, err := admitNews(newsScopeSina)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：scope 自己的节拍桶（共享 SinaLimiter 给行情/K线用，绝不动它）。
	PaceScope(newsScopeSina)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina news request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeSina)
		return nil, fmt.Errorf("sina news http: %v", err)
	}
	defer resp.Body.Close()
	// 旧实现不判状态码：429/503/403 会被当"取到空新闻"静默吞掉（读数只像上游没新闻）。
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeSina, resp)
		return nil, fmt.Errorf("sina news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeSina)
		return nil, fmt.Errorf("sina news read: %v", err)
	}
	log.Printf("sina news: got %d bytes", len(body))
	items, err := parseSinaNews(body)
	observeNewsBody(newsScopeSina, items, err)
	return items, err
}

// sinaNewsItemRaw 新浪新闻原始响应条目。
// sinaNewsItemRaw is one raw Sina news response item.
type sinaNewsItemRaw struct {
	Title    string `json:"title"`     // 标题
	Content  string `json:"content"`   // 内容/摘要
	ShowTime string `json:"show_time"` // 展示时间字符串
	Ctime    string `json:"ctime"`     // 发布时间字符串
	Url      string `json:"url"`       // 原文链接
}

// parseSinaNews 解析新浪新闻 JSON 响应。
// 提取标题、内容摘要、发布时间。
// parseSinaNews parses a Sina news JSON response, extracting title, summary and time.
func parseSinaNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Result struct {
			Data []sinaNewsItemRaw `json:"data"` // 新闻条目数组
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sina news json: %v", err)
	}
	// 逐条组装新浪财经新闻（空标题跳过）。
	items := make([]NewsItem, 0, len(raw.Result.Data))
	for _, r := range raw.Result.Data {
		if r.Title == "" {
			continue
		}
		items = append(items, NewsItem{
			Title:    r.Title,
			Content:  r.Content,
			URL:      r.Url,
			Datetime: r.ShowTime,
			Source:   "新浪财经",
		})
	}
	return items, nil
}

// ── 东方财富新闻 ──

// GetEastMoneyNews 获取东方财富快讯。
// pageSize 限制返回条数。
// GetEastMoneyNews fetches EastMoney flash news capped by pageSize.
func (m *MarketAPI) GetEastMoneyNews(pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	apiURL := fmt.Sprintf("https://np-anotice-stock.eastmoney.com/api/security/announcement/query?page_size=%d&page_index=1&ann_type=fast", pageSize)
	// §ADAPTIVE-THROTTLE：冷却窗内 fast-fail（不 sleep）。东财族另有熔断器管"停"，
	// 这里只管"打多快"，两条机制各记各的 fail_streak（刻意不合并）。
	release, err := admitNews(newsScopeEM)
	if err != nil {
		return nil, err
	}
	defer release()
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(apiURL, emNewsReferer)
	if err != nil {
		observeNewsEMError(err)
		return nil, fmt.Errorf("eastmoney news http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeEM)
		return nil, fmt.Errorf("eastmoney news read: %v", err)
	}
	items, err := parseEastMoneyNews(body)
	observeNewsBody(newsScopeEM, items, err)
	return items, err
}

// parseEastMoneyNews 解析东方财富快讯 JSON。
// 提取标题、内容、发布时间。
// parseEastMoneyNews parses the EastMoney flash-news JSON.
func parseEastMoneyNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Data struct {
			List []struct {
				Title    string `json:"title"`     // 标题
				Content  string `json:"content"`   // 正文摘要
				ShowTime string `json:"show_time"` // 发布时间
				Source   string `json:"source"`    // 来源
			} `json:"list"` // 快讯列表
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney news json: %v", err)
	}
	items := make([]NewsItem, 0, len(raw.Data.List))
	for _, n := range raw.Data.List {
		if n.Title == "" {
			continue
		}
		items = append(items, NewsItem{
			Title:    n.Title,
			Content:  n.Content,
			Datetime: n.ShowTime,
			Source:   "东方财富",
		})
	}
	return items, nil
}

// ── 同花顺快讯 ──

// GetTonghuashunNews 获取同花顺快讯（主力新闻源）。
// 同花顺快讯推送速度最快，作为新闻获取的首选数据源。
// API 端点：https://news.10jqka.com.cn/tapp/news/push/stock
// 当同花顺不可用时，降级到新浪或东方财富新闻。
// pageSize 限制返回条数。
// §M3：出口统一记账真实健康数据（kuaixun 键）。
// GetTonghuashunNews fetches Tonghuashun flash news (the preferred news source,
// fastest pump); falls back to Sina/EastMoney when unavailable.
func (m *MarketAPI) GetTonghuashunNews(pageSize int) ([]NewsItem, error) {
	items, err := m.fetchTonghuashunNews(pageSize)
	m.recordNewsFetch(NewsSourceTHSFlash, err) // §M3 真实探测记账
	return items, err
}

// fetchTonghuashunNews 同花顺快讯抓取主体（原 GetTonghuashunNews 实现，逻辑未变）。
// fetchTonghuashunNews is the original THS news body (logic unchanged).
func (m *MarketAPI) fetchTonghuashunNews(pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	url := fmt.Sprintf("https://news.10jqka.com.cn/tapp/news/push/stock?page=1&pagesize=%d", pageSize)
	release, err := admitNews(newsScopeTHS)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：news scope 自己的节拍桶（共享 THSLimiter 给行情/板块用）。
	PaceScope(newsScopeTHS)
	THSLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("ths news request: %v", err)
	}
	req.Header.Set("User-Agent", thsUserAgent)
	req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news http: %v", err)
	}
	defer resp.Body.Close()
	// 旧实现不判状态码：503/429 会被当"今天没快讯"静默吞掉（读数只像上游安静）。
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeTHS, resp)
		return nil, fmt.Errorf("ths news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news read: %v", err)
	}
	items, err := parseTonghuashunNews(body)
	observeNewsBody(newsScopeTHS, items, err)
	return items, err
}

// GetTonghuashunNewsPage 获取指定页的同花顺快讯（用于分页历史追回）。
// §M3：与 GetTonghuashunNews 共用 kuaixun 健康键记账。
// GetTonghuashunNewsPage fetches a specific page of THS news for historical backfill.
func (m *MarketAPI) GetTonghuashunNewsPage(page, pageSize int) ([]NewsItem, error) {
	items, err := m.fetchTonghuashunNewsPage(page, pageSize)
	m.recordNewsFetch(NewsSourceTHSFlash, err) // §M3 真实探测记账
	return items, err
}

// fetchTonghuashunNewsPage 同花顺快讯分页抓取主体（原实现，逻辑未变）。
// fetchTonghuashunNewsPage is the original paged THS news body (logic unchanged).
func (m *MarketAPI) fetchTonghuashunNewsPage(page, pageSize int) ([]NewsItem, error) {
	if pageSize <= 0 {
		pageSize = 20
	}
	url := fmt.Sprintf("https://news.10jqka.com.cn/tapp/news/push/stock?page=%d&pagesize=%d", page, pageSize)
	release, err := admitNews(newsScopeTHS)
	if err != nil {
		return nil, err
	}
	defer release()
	// §ADAPTIVE-THROTTLE §3.6.4：news scope 自己的节拍桶（共享 THSLimiter 给行情/板块用）。
	PaceScope(newsScopeTHS)
	THSLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("ths news request: %v", err)
	}
	req.Header.Set("User-Agent", thsUserAgent)
	req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	resp, err := m.client.Do(req)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news http: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		observeNewsHTTP(newsScopeTHS, resp)
		return nil, fmt.Errorf("ths news status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		observeNewsError(newsScopeTHS)
		return nil, fmt.Errorf("ths news read: %v", err)
	}
	items, err := parseTonghuashunNews(body)
	observeNewsBody(newsScopeTHS, items, err)
	return items, err
}

// parseTonghuashunNews 解析同花顺快讯 JSON。
// 同花顺 push API 返回结构：
//
//	{"code":"200","data":{"list":[
//	]}}
//
// code 非 "200" 表示接口异常，直接返回错误。
// parseTonghuashunNews parses the THS flash-news JSON; a code other than
// "200" is treated as an API error.
func parseTonghuashunNews(body []byte) ([]NewsItem, error) {
	var raw struct {
		Code string `json:"code"` // 接口状态码（"200" 表示成功）
		Data struct {
			List []struct {
				Title  string `json:"title"`  // 标题
				Digest string `json:"digest"` // 摘要
				Ctime  string `json:"ctime"`  // 发布时间
				Url    string `json:"url"`    // 原文链接
			} `json:"list"` // 快讯列表
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("ths news json: %v", err)
	}
	if raw.Code != "200" {
		return nil, fmt.Errorf("ths news code=%s", raw.Code)
	}
	// 逐条组装同花顺快讯：发布时间为 Unix 秒戳，解析失败则留空时间。
	items := make([]NewsItem, 0, len(raw.Data.List))
	for _, r := range raw.Data.List {
		if r.Title == "" {
			continue
		}
		var ctimeTime time.Time
		if sec, err := strconv.ParseInt(r.Ctime, 10, 64); err == nil {
			ctimeTime = time.Unix(sec, 0)
		} else {
			ctimeTime = time.Time{}
		}
		items = append(items, NewsItem{
			Title:    r.Title,
			Content:  r.Digest,
			URL:      r.Url,
			Datetime: ctimeTime.Format("2006-01-02 15:04:05"),
			Source:   "同花顺",
		})
	}
	return items, nil
}

// ── 新闻原文抓取 ──

// GetArticle 抓取新闻原文正文。
// 支持同花顺（news.10jqka.com.cn）与新浪财经（finance.sina.com.cn）两类文章页：
//   - 同花顺：正文位于 <div class="news-content article-content">，移动 UA + Referer 直接可取。
//   - 新浪：正文位于 <div id="artibody">，需桌面 UA 且跟随 302 跳转（移动 UA 会被重定向到网关页）。
//
// 失败返回空串，调用方应保留原始摘要继续流水线。
// GetArticle scrapes the full article body from THS or Sina article pages;
// returns "" on failure so callers keep the original summary in the pipeline.
func (m *MarketAPI) GetArticle(url string) (string, error) {
	u, err := urlpkg.Parse(url)
	if err != nil {
		return "", fmt.Errorf("article url parse: %v", err)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("article url host empty")
	}

	var req *http.Request
	if req, err = http.NewRequest("GET", url, nil); err != nil {
		return "", fmt.Errorf("article request: %v", err)
	}

	// 按站点分派请求头：同花顺认移动 UA + 站内 Referer 直出正文，新浪要桌面 UA
	// （移动 UA 会被 302 到网关页）；两家各自取自己的限流令牌。
	// 不认识的域名直接报错返回，避免把限流配额浪费在抓不到正文的站上。
	switch {
	case strings.Contains(host, "10jqka.com.cn"):
		THSLimiter.Wait()
		req.Header.Set("User-Agent", thsUserAgent)
		req.Header.Set("Referer", "https://www.10jqka.com.cn/")
	case strings.Contains(host, "sina.com.cn"):
		SinaLimiter.Wait()
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
		req.Header.Set("Referer", "https://finance.sina.com.cn")
	default:
		return "", fmt.Errorf("unsupported article host: %s", host)
	}

	// 执行抓取并逐层降级为"空正文"：非 200（跳转/风控页）与读体失败都只返回错误，
	// 调用方拿到空串时保留原始摘要继续跑，不让一篇文章卡住新闻流水线。
	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("article http: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("article status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("article read: %v", err)
	}

	// 正文容器标记按站点各取各的：同花顺是 article-content 容器，新浪是 id="artibody"；
	// 抽不到就返回空串，由调用方继续用摘要，不做全文兜底解析。
	var content string
	if strings.Contains(host, "10jqka.com.cn") {
		content = extractArticleDiv(string(body), `class="news-content article-content"`)
	} else {
		content = extractArticleDiv(string(body), `id="artibody"`)
	}
	return content, nil
}

// extractArticleDiv 从文章 HTML 中提取指定起始标记所在的 <div> 块文本。
// 从标记后的下一个 '>' 开始，按 <div/</div> 深度匹配找到闭合，再去除标签与空白。
// extractArticleDiv extracts text of the <div> block containing a marker,
// matching div depth from the first '>' then stripping tags and whitespace.
func extractArticleDiv(html, marker string) string {
	i := strings.Index(html, marker)
	if i < 0 {
		return ""
	}
	gt := strings.Index(html[i:], ">")
	if gt < 0 {
		return ""
	}
	start := i + gt + 1

	// 用 <div> 标签配对深度找到起始 <div> 的闭合位置（提取目标 div 内部 HTML）。
	depth := 1
	pos := start
	for depth > 0 && pos < len(html) {
		o, c := -1, -1
		if idx := strings.Index(html[pos:], "<div"); idx >= 0 {
			o = idx
		}
		if idx := strings.Index(html[pos:], "</div>"); idx >= 0 {
			c = idx
		}
		if o < 0 && c < 0 {
			break
		}
		if c < 0 || (o >= 0 && o < c) {
			depth++
			pos += o + 4
		} else {
			depth--
			pos += c + 6
		}
	}
	if depth > 0 {
		pos = len(html)
	}
	raw := html[start:pos]

	// 清洗 HTML：剥标签、还原常见实体、压缩空白为单空格。
	raw = htmlTagRe.ReplaceAllString(raw, " ")
	raw = strings.ReplaceAll(raw, "&nbsp;", " ")
	raw = strings.ReplaceAll(raw, "&quot;", "\"")
	raw = strings.ReplaceAll(raw, "&amp;", "&")
	raw = strings.ReplaceAll(raw, "&lt;", "<")
	raw = strings.ReplaceAll(raw, "&gt;", ">")
	return strings.TrimSpace(strings.Join(strings.Fields(raw), " "))
}

// ── 新股日历 ──

// GetEastMoneyIPOCalendar 获取东方财富新股日历。
// 调用 datacenter-web 数据中心接口，返回近期新股申购/上市数据。
// GetEastMoneyIPOCalendar fetches the EastMoney IPO calendar via the
// data-center API, returning recent subscription/listing events.
func (m *MarketAPI) GetEastMoneyIPOCalendar() ([]IPOEvent, error) {
	apiURL := "https://datacenter-web.eastmoney.com/api/data/v1/get?reportName=RPTA_APP_IPOAPPLY&columns=ALL&pageNumber=1&pageSize=50&sortTypes=-1&sortColumns=LISTING_DATE"
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(apiURL, emDataReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney ipo http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney ipo read: %v", err)
	}
	return parseEastMoneyIPO(body)
}

// parseEastMoneyIPO 解析东方财富新股日历 JSON。
// parseEastMoneyIPO parses the EastMoney IPO-calendar JSON into IPOEvent records,
// keeping only listings on or after today and sorting by listing date.
func parseEastMoneyIPO(body []byte) ([]IPOEvent, error) {
	var raw struct {
		Success bool `json:"success"` // 接口调用是否成功
		Result  struct {
			Data []struct {
				SecurityCode string  `json:"SECURITY_CODE"` // 股票代码
				SecurityName string  `json:"SECURITY_NAME"` // 股票名称
				ApplyDate    string  `json:"APPLY_DATE"`    // 申购日期
				IssuePrice   float64 `json:"ISSUE_PRICE"`   // 发行价（元）
				ListingDate  string  `json:"LISTING_DATE"`  // 上市日期
			} `json:"data"` // IPO 记录数组
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney ipo json: %v", err)
	}
	if !raw.Success {
		return nil, fmt.Errorf("eastmoney ipo: API returned success=false")
	}
	today := time.Now().Format("20060102")
	// 逐条组装 IPO 日历事件：代码去除市场后缀，仅保留 T 日及之后的上市计划。
	items := make([]IPOEvent, 0, len(raw.Result.Data))
	for _, r := range raw.Result.Data {
		code := r.SecurityCode
		if idx := strings.Index(code, "."); idx > 0 {
			code = code[:idx]
		}
		listingDate := shortDate(r.ListingDate)
		// 只保留 T日及之后的上市
		if listingDate < today {
			continue
		}
		items = append(items, IPOEvent{
			Code:        code,
			Name:        r.SecurityName,
			IPODate:     shortDate(r.ApplyDate),
			ListingDate: listingDate,
			IssuePrice:  r.IssuePrice,
			ListStatus:  listingStatus(listingDate),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].ListingDate > items[j].ListingDate
	})
	return items, nil
}

// listingStatus 根据上市日期返回 list_status。
// listingStatus returns the listing status ("U" unlisted/"L" listed) from a date.
func listingStatus(listingDate string) string {
	if listingDate == "" {
		return "U"
	}
	// §修复 D5（2026-08-29）：上市日期按中国时区解析并比对，避免服务器 UTC 时区下
	// "当日上市"被误判为未上市(U)，导致新股当日被过滤出研究池。
	t, err := time.ParseInLocation("20060102", listingDate, cntime.Loc)
	if err != nil {
		return "U"
	}
	if t.After(cntime.Now()) {
		return "U"
	}
	return "L"
}

// shortDate 将 "2026-07-29 00:00:00" 转为 "20260729"。
// shortDate normalizes "2026-07-29 00:00:00" to "20260729".
func shortDate(s string) string {
	if len(s) < 10 {
		return s
	}
	return strings.ReplaceAll(s[:10], "-", "")
}

// ── 指数行情 ──

// GetIndexData 获取上证指数行情和全市场涨跌家数（对外入口，带 §LOW(SPOF) last-known-good 兜底）。
// 东财 push2 是本方法唯一上游（旧注释自认"无第二源，需补第二源"）：主链一旦失败，
// 整链原本无任何兜底、直接回 error。现补上：①成功轮次写 LKG 缓存；②失败轮次若 LKG 在
// indexLKGMaxAge 窗口内，回退上一份真实值并打「陈旧回退」告警（真实但旧 > 整段空白，
// 且告警可见不构成静默降级报成功）；③无 LKG 或超窗仍回 error，下游按缺失降级/弃权。
// §0926E2E-14 口径补充：涨跌家数两列自本批起为真实弃权——概况子请求失败时回 0/0
// （不再伪造 1500/1500 中性值）；err==nil 仅代表指数点位链路成功，不代表涨跌有数。
// English: public entry with a §LOW(SPOF) last-known-good fallback: successes refresh the
// cache; failures within indexLKGMaxAge serve the stale-but-real value with a loud warning;
// without cache (or too old) the error still propagates for downstream abstention.
// §0926E2E-14: breadth columns use TRUE abstention — 0/0 when the sub-request fails
// (the old fabricated 1500/1500 neutral default is removed); a nil error only certifies
// the index-price leg, never that up/down counts are present.
func (m *MarketAPI) GetIndexData() (indexPrice float64, ma20 float64, upCount, downCount int, err error) {
	indexPrice, ma20, upCount, downCount, err = m.getEastMoneyIndexData()
	if err == nil {
		m.indexLKGMu.Lock()
		m.indexLKG = &indexLKGEntry{indexPrice: indexPrice, ma20: ma20, up: upCount, down: downCount, at: time.Now()}
		m.indexLKGMu.Unlock()
		return indexPrice, ma20, upCount, downCount, nil
	}
	m.indexLKGMu.Lock()
	lkg := m.indexLKG
	m.indexLKGMu.Unlock()
	if lkg != nil && time.Since(lkg.at) <= indexLKGMaxAge {
		log.Printf("[market] §LOW(SPOF) 指数行情主链失败，回退 %v 前的 last-known-good（点位 %.2f，涨跌家数 %d/%d）: %v",
			time.Since(lkg.at).Round(time.Second), lkg.indexPrice, lkg.up, lkg.down, err)
		return lkg.indexPrice, lkg.ma20, lkg.up, lkg.down, nil
	}
	return 0, 0, 0, 0, err
}

// getEastMoneyIndexData 东财单源指数行情主体（原 GetIndexData 实现，逻辑未变）。
// getEastMoneyIndexData is the original EastMoney-only index fetch (logic unchanged).
func (m *MarketAPI) getEastMoneyIndexData() (indexPrice float64, ma20 float64, upCount, downCount int, err error) {
	// §D1 修复：上证指数必须用沪市前缀 "1.000001"——secID("000001") 会生成深市
	// 前缀 "0.000001"，取到的是平安银行而非上证指数（点位/涨跌全错）。
	// English: D1 fix — the SH index must use the explicit "1.000001" secid; secID() maps
	// 000001 to the SZ prefix which returns Ping An Bank instead of the index.
	sid := indexSecID("000001")
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/get?secid=%s&fields=f43,f44,f45,f46,f47,f48,f49,f50,f51,f52,f58,f169,f170,f171", sid)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		// 指数行情为东财单点主源，失败需告警并快速返回，交由上层降级（无第二源，需补第二源）。
		log.Printf("[market] 东财指数行情获取失败，快速返回错误（需补第二源）: %v", err)
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index read: %v", err)
	}
	var raw struct {
		Data struct {
			F43 float64 `json:"f43"` // 当前价
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney index json: %v", err)
	}
	if raw.Data.F43 == 0 {
		return 0, 0, 0, 0, fmt.Errorf("eastmoney: no index data")
	}
	indexPrice = raw.Data.F43 / 100

	// §D1 修复：MA20 同样必须用指数 secid（此前 GetKLine("000001") 取到平安银行的均线）
	klines, kerr := m.klineBySecID(indexSecID("000001"), "101", 30)
	if kerr == nil && len(klines) >= 20 {
		sum := 0.0
		start := len(klines) - 20
		if start < 0 {
			start = 0
		}
		for i := start; i < len(klines); i++ {
			sum += klines[i].Close
		}
		ma20 = sum / 20.0
	}

	// 获取涨跌家数（使用东方财富市场概况接口）
	// §0926E2E-14：删除 1500/1500 伪造中性默认——旧实现在概况子请求失败/返回非正时把
	// "取不到数"包装成"涨跌各半"的假实测值（历史上正是为此另立了 GetBreadth，
	// 引擎侧 BREADTH-FAKE(20260920) 也绕开了本函数取涨跌）。现语义＝真实弃权：
	// 任何失败/非正一律保持 0/0；err 仍只反映指数主体取数结果，需要"必须有涨跌家数"
	// 的调用方必须走 GetBreadth（其 err 非空即弃权信号）。
	// English: §0926E2E-14 — the fabricated neutral 1500/1500 is removed; breadth is now TRUE
	// abstention (0/0 on any failure or non-positive value), matching GetBreadth's semantics.
	marketURL := "https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=1.000001&fields1=f1,f2,f3,f4,f5,f6&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63"
	EastMoneyLimiter.Wait()
	mResp, mErr := m.getWithHeaders(marketURL, emReferer)
	if mErr == nil {
		defer mResp.Body.Close()
		if mBody, mReadErr := io.ReadAll(mResp.Body); mReadErr == nil {
			var marketRaw struct {
				Data struct {
					F62 float64 `json:"f62"` // 上涨家数
					F63 float64 `json:"f63"` // 下跌家数
				} `json:"data"`
			}
			if json.Unmarshal(mBody, &marketRaw) == nil {
				if marketRaw.Data.F62 > 0 {
					upCount = int(marketRaw.Data.F62)
				}
				if marketRaw.Data.F63 > 0 {
					downCount = int(marketRaw.Data.F63)
				}
			}
		}
	}

	return indexPrice, ma20, upCount, downCount, nil
}

// GetBreadth 仅取全市场涨/跌家数（东财市场概况 f62/f63），带**真实弃权**语义：
// 任何 HTTP/解析失败或返回非正一律 err!=nil（valid=false），由上层降级到同花顺全市场
// 统计或弃权不参与判定。§0926E2E-14 起 GetIndexData 的涨跌家数也已改为弃权 0/0，
// 与本方法语义统一（旧版它伪造 1500/1500，是当年另立本方法的原因，现已消除）。
// English: GetBreadth fetches only market-wide up/down counts with TRUE abstention — any
// HTTP/parse failure or non-positive value returns err != nil, letting callers fall back to
// THS full-market stats or abstain entirely. Since §0926E2E-14 GetIndexData's breadth columns
// abstain (0/0) too, converging on the same semantics (its old fabricated 1500/1500 default —
// the very reason this method existed — is gone).
func (m *MarketAPI) GetBreadth() (up, down int, err error) {
	marketURL := "https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=1.000001&fields1=f1,f2,f3,f4,f5,f6&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63"
	EastMoneyLimiter.Wait()
	resp, e := m.getWithHeaders(marketURL, emReferer)
	if e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth http: %v", e)
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(resp.Body)
	if e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth read: %v", e)
	}
	var raw struct {
		Data struct {
			F62 float64 `json:"f62"` // 上涨家数
			F63 float64 `json:"f63"` // 下跌家数
		} `json:"data"`
	}
	if e := json.Unmarshal(body, &raw); e != nil {
		return 0, 0, fmt.Errorf("eastmoney breadth json: %v", e)
	}
	if raw.Data.F62 <= 0 || raw.Data.F63 <= 0 {
		return 0, 0, fmt.Errorf("eastmoney breadth: no data (f62=%.0f f63=%.0f)", raw.Data.F62, raw.Data.F63)
	}
	return int(raw.Data.F62), int(raw.Data.F63), nil
}

// GetIndexMASlopes 计算上证指数 MA20/MA60 的归一化斜率（供 §MARKET_RISK_GATE P2 状态机判趋势）。
// 斜率口径：取最近 lookback=5 个交易日的均线变化率 (MA_now-MA_prev)/MA_prev，>0 上行 <0 下行；
// 数据不足（< maLen+lookback 根日线）或接口失败时返回 NaN（弃权），调用方按中性处理，绝不编造。
// English: computes normalized MA20/MA60 slopes of the SH index for the P2 state machine —
// (MA_now - MA_5d_ago)/MA_5d_ago, >0 up / <0 down; NaN (abstain) on insufficient bars or fetch failure,
// never fabricated.
func (m *MarketAPI) GetIndexMASlopes() (ma20Slope, ma60Slope float64) {
	ma20Slope, ma60Slope = math.NaN(), math.NaN()
	// §BUG-INDEX：日线斜率失败时不该"全天弃权"（当天状态机就只剩情绪票）。
	// 这里缓存**当日最后一次成功值**：同一天内失败轮次直接回退它；跨日才允许变回 NaN。
	today := time.Now().Format("20060102")
	m.idxMAMu.Lock()
	cachedDay, c20, c60 := m.idxMADay, m.idxMA20, m.idxMA60
	m.idxMAMu.Unlock()
	if cachedDay == today && !math.IsNaN(c20) && !math.IsNaN(c60) {
		// 命中当日缓存：还要看它是不是本轮取的（30 分钟内的成功值足够——日线级读数不会分钟级变化）。
		// 为了不把"每轮都打东财"变成常态，成功值直接复用，失败才需要重取。
		return c20, c60
	}
	klines, err := m.klineBySecID(indexSecID("000001"), "101", 90)
	if err != nil || len(klines) < 65 {
		if cachedDay == today && !math.IsNaN(c20) && !math.IsNaN(c60) {
			return c20, c60
		}
		return
	}
	closes := make([]float64, len(klines))
	for i := range klines {
		closes[i] = klines[i].Close
	}
	ma20Slope = masLowSlope(closes, 20, 5)
	ma60Slope = masLowSlope(closes, 60, 5)
	if !math.IsNaN(ma20Slope) && !math.IsNaN(ma60Slope) {
		m.idxMAMu.Lock()
		m.idxMADay, m.idxMA20, m.idxMA60 = today, ma20Slope, ma60Slope
		m.idxMAMu.Unlock()
	}
	return
}

// IndexTrendBroken §DYN-SIZE：上证指数是否**趋势破位**——供止损两态判别（单日冲击 vs 趋势下跌）。
//
// 判据（任一成立即破位，三条都取自日线，非当日分时）：
//   - 收盘跌破**下行**的 MA20（收盘 < MA20 且 MA20 较 5 日前更低）；
//   - 收盘创 20 日新低（含当日）；
//   - 连续 ≥3 个交易日阴跌（逐日收盘递减）。
//
// 数据不足（<26 根日线）或接口失败 → false（弃权方向：不因数据缺失而把"单日冲击"误判成
// "趋势破位"，那会让止损在数据抖动时反向收紧）。
// English: §DYN-SIZE — whether the SH index trend has broken down (below a falling MA20 / a fresh
// 20-day low / ≥3 consecutive down days). Insufficient data or a fetch failure returns false
// (abstain), so a missing reading never turns a one-day shock into a "trend breakdown".
func (m *MarketAPI) IndexTrendBroken() bool {
	klines, err := m.klineBySecID(indexSecID("000001"), "101", 60)
	if err != nil || len(klines) < 26 {
		return false
	}
	closes := make([]float64, len(klines))
	for i := range klines {
		closes[i] = klines[i].Close
	}
	n := len(closes)
	last := closes[n-1]

	// 1. 收盘跌破下行的 MA20。
	ma20At := func(end int) float64 { // end 为闭区间右端（含），向前取 20 根
		sum := 0.0
		for i := end - 19; i <= end; i++ {
			sum += closes[i]
		}
		return sum / 20
	}
	ma20Now, ma20Prev := ma20At(n-1), ma20At(n-6)
	if ma20Now > 0 && ma20Prev > 0 && last < ma20Now && ma20Now < ma20Prev {
		return true
	}

	// 2. 创 20 日新低（含当日）。
	min20 := closes[n-20]
	for i := n - 20; i < n; i++ {
		if closes[i] < min20 {
			min20 = closes[i]
		}
	}
	if last <= min20 {
		return true
	}

	// 3. 连续 ≥3 日阴跌。
	down := 0
	for i := n - 1; i > 0; i-- {
		if closes[i] < closes[i-1] {
			down++
			continue
		}
		break
	}
	return down >= 3
}

// masLowSlope 对收盘价序列计算 maLen 均线在 lookback 日前的归一化变化率；数据不足返回 NaN。
// English: normalized change-rate of the maLen moving average over `lookback` bars; NaN if insufficient.
func masLowSlope(closes []float64, maLen, lookback int) float64 {
	if len(closes) < maLen+lookback {
		return math.NaN()
	}
	maAt := func(end int) float64 { // end 为闭区间右端（含），向前取 maLen 根
		sum := 0.0
		for i := end - maLen + 1; i <= end; i++ {
			sum += closes[i]
		}
		return sum / float64(maLen)
	}
	now, prev := maAt(len(closes)-1), maAt(len(closes)-1-lookback)
	if prev == 0 {
		return math.NaN()
	}
	return (now - prev) / prev
}

// GetIndexQuote 获取指数实时报价（含涨跌幅）。
// 用于策略评估中的基准对比。
// GetIndexQuote returns a live index quote for baseline comparison in strategies.
func (m *MarketAPI) GetIndexQuote(code string) (*StockInfo, error) {
	// §BUG-INDEX（2026-10-27）：旧实现直接调 GetRealtimeQuote——"000001" 被当成**深市个股**，
	// 返回的是平安银行（实测 price=11.50 name="平安银行"），不是上证指数；而正确的 "sh000001"
	// 在 sina/tencent/eastmoney 三源全是 no data（个股链不认识指数代码）。
	// 后果有两层：① 大盘跌幅因子/趋势破位/止损偏移一直在看一只银行股；
	// ② 那只票一旦取不到，IndexChangePct=NaN ⇒ 被当成"关键输入缺失"⇒ 目标半仓 + 当天 T 全关。
	// 现在改走指数专用通道（东财 secid 1.000001，与 GetIndexData 同源），并带 last-known-good。
	q, err := m.GetIndexLiveQuote(code)
	if err != nil {
		return nil, err
	}
	return &StockInfo{Code: code, Name: "上证指数", Price: q.Price, PrevClose: q.PrevClose, ChangePct: q.ChangePct}, nil
}

// IndexLiveQuote 指数实时读数（点位 / 昨收 / 涨跌幅 / 取数时刻 / 是否陈旧回退）。
// English: live index reading (level/prev close/change% / timestamp / stale-from-LKG flag).
type IndexLiveQuote struct {
	Price     float64
	PrevClose float64
	ChangePct float64
	At        time.Time
	Stale     bool
	// Source 这一份点位是谁给的（eastmoney|sina|tencent）。§INDEX-BLIND 补的现场读数：
	// 处置方向取决于"哪条腿断了"，而 LKG 回退时它回答的是"这份陈旧值当初是谁给的"。
	Source string
}

// idxLiveLKG 指数实时读数的 last-known-good（主链失败的回退窗口见 indexLKGMaxAge）。
type idxLiveLKGEntry struct {
	q  IndexLiveQuote
	at time.Time
}

// GetIndexLiveQuote 指数专用实时读数：**不走个股四级链**，只用东财指数 secid。
//
// 为什么必须独立：指数代码在个股链里要么被解析成同码个股（000001 → 平安银行），要么三源全 no data
// （sh000001）。用个股链接指数是"看起来能跑、数字全错"的最坏形态——没人会在绿日志里发现。
// 涨跌幅由 (price−prevClose)/prevClose 自己算，不依赖上游的百分比字段（口径可自证）。
// 主链失败时回退 10 分钟内的 last-known-good 并标 Stale；连 LKG 都没有才返回错误（上层才判缺失）。
// English: index-only live quote via EastMoney secid; change% is derived from price/prevClose;
// falls back to a 10-minute last-known-good with Stale=true, errors only when there is none.
func (m *MarketAPI) GetIndexLiveQuote(code string) (*IndexLiveQuote, error) {
	if strings.TrimSpace(code) == "" {
		code = "000001"
	}
	// §INDEX-BLIND（2026-11-02）本函数从"东财单点 + 一层 LKG"变成**编排器**：
	// 段序东财 →（开关开时）新浪 → 腾讯，每段产同构的 IndexLiveQuote 并自带 Source。
	// 三条不可让步的形状：
	//  1. 只要有一段给出**成立**的读数（点位与昨收都为正）就立刻刷 LKG 并返回——
	//     11-02 那次是东财一族连败 10 分钟过窗，整机没有任何一条腿可试，直接判盲区封顶半仓；
	//  2. 全段失败才回退 LKG（≤ indexLKGMaxAge），且 Source 保留"这份陈旧值当初是谁给的"，不写成 lkg
	//     （处置方向要看是谁断，不是看有没有兜住）；
	//  3. 连 LKG 都没有才返回错误——上层据此判"关键读数缺失"，这条 fail-closed 取向没被放宽。
	var fails []string
	for _, leg := range m.indexLegs() {
		q, err := leg.Fetch(code)
		if err == nil && q != nil && q.Price > 0 && q.PrevClose > 0 {
			m.idxLiveMu.Lock()
			m.idxLiveLKG = &idxLiveLKGEntry{q: *q, at: q.At}
			prev := m.idxLiveLastSrc
			m.idxLiveLastSrc = q.Source
			m.idxLiveMu.Unlock()
			metrics.RecordDataSourceEvent("index_"+leg.Name, "success")
			metrics.SetDataSourceLastSuccess("index_"+leg.Name, cntime.Now().Unix())
			if len(fails) > 0 {
				metrics.RecordDataSourceEvent("index_chain", "degraded")
			}
			// 只在来源真的换了时出声（每轮都打＝盘中 30s 一条刷屏；从不打＝"现在谁在给点位"没现场答案）。
			if prev != "" && prev != q.Source {
				log.Printf("[market] §BUG-INDEX 指数实时来源切换：%s → %s（点位 %.2f %.2f%%）", prev, q.Source, q.Price, q.ChangePct)
			}
			return q, nil
		}
		if err == nil {
			err = fmt.Errorf("读数不成立（点位 %.2f 昨收 %.2f）", q.Price, q.PrevClose)
		}
		metrics.RecordDataSourceEvent("index_"+leg.Name, "failure")
		fails = append(fails, leg.Name+": "+err.Error())
	}
	m.idxLiveMu.Lock()
	lkg := m.idxLiveLKG
	m.idxLiveMu.Unlock()
	if lkg != nil && time.Since(lkg.at) <= indexLKGMaxAge {
		stale := lkg.q
		stale.Stale = true
		metrics.RecordDataSourceEvent("index_chain", "lkg_hit")
		log.Printf("[market] §BUG-INDEX 指数实时全段失败，回退 %v 前的 last-known-good（%s 给的，点位 %.2f %.2f%%）：%s",
			time.Since(lkg.at).Round(time.Second), stale.Source, stale.Price, stale.ChangePct, strings.Join(fails, " | "))
		return &stale, nil
	}
	metrics.RecordDataSourceEvent("index_chain", "blind")
	// 走到这里就是"三条腿全断且没有可回退的真实旧值"——今天以前这条路径**一行日志都不打**，
	// 于是现网只看得见"回退中"的尾巴，缺了哪一维只能靠时间线反推（本批补的就是这一行）。
	log.Printf("[market] §BUG-INDEX 指数实时全段失败且无可用 last-known-good（窗口 %v 已过）：%s",
		indexLKGMaxAge, strings.Join(fails, " | "))
	return nil, fmt.Errorf("index live: 全部 %d 段不可用（%s）", len(fails), strings.Join(fails, "; "))
}

// ── 资金流向 ──

// GetStockMoneyFlow 获取个股资金流向：东财主源 → 同花顺官方 capital-flow 第二源（§ENH-2）。
// 返回 CapitalFlow，包含超大单/大单/中单/小单的买卖金额及主力净流入（单位=元）。
// GetStockMoneyFlow returns an individual stock's capital-flow breakdown via EastMoney first,
// falling back to the official THS capital-flow snapshot (§ENH-2); all amounts in CNY.
func (m *MarketAPI) GetStockMoneyFlow(code string) (*CapitalFlow, error) {
	cf, emErr := m.getEastMoneyMoneyFlow(code)
	if emErr == nil {
		return cf, nil
	}
	// §ENH-2(2026-09-19)：东财单点失败改走同花顺官方 capital-flow 第二源（口径同为
	// "主力=超大+大净额"、单位=元）；第二源也失败时错误合并透传，不编造。
	hcf, thErr := hithinkStockMoneyFlow(code)
	if thErr == nil {
		return hcf, nil
	}
	return nil, fmt.Errorf("eastmoney: %v; ths-hithink: %v", emErr, thErr)
}

// getEastMoneyMoneyFlow 东财 push2 个股资金流向主源（原 GetStockMoneyFlow 主体）。
// §修复 EM-FFLOW(20260920)：URL 必须带 `klt=1&lmt=0`——镜像域名对**缺这两个参数**的同一请求
// 返回 rc:102 + data:null（实测 2026-09-20），这正是资金流在主站不可达时长期整行缺失的原因之一。
// lmt=0 表示取当日全部分时点，解析方取最后一行（15:00 累计值）。
// getEastMoneyMoneyFlow fetches the per-stock capital-flow series from push2. The URL must carry
// klt/lmt: without them the mirror answers rc:102 + data:null (measured 2026-09-20).
func (m *MarketAPI) getEastMoneyMoneyFlow(code string) (*CapitalFlow, error) {
	sid := secID(code)
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?secid=%s&fields1=f1,f2,f3,f4,f5,f6&fields2=%s&klt=%d&lmt=%d",
		sid, emFFlowFields2, emFFlowKLType, emFFlowLimitAll)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		// 资金流向主源（东财）失败告警后快速返回，§ENH-2 已补同花顺官方第二源降级。
		log.Printf("[market] 东财个股资金流向获取失败，尝试同花顺第二源: %v", err)
		return nil, fmt.Errorf("eastmoney moneyflow http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney moneyflow read: %v", err)
	}
	return parseMoneyFlow(body, code)
}

// ── 东财 fflow（个股资金流）字段约定 ──
// §实测钉死（2026-09-20，300489/600519）：请求 fields2=f51..f56 时，返回行**恰好 6 列**：
//
//	idx0 日期（"2026-09-18 15:00"）
//	idx1 主力净流入（元）
//	idx2 小单净流入（元）
//	idx3 中单净流入（元）
//	idx4 大单净流入（元）
//	idx5 超大单净流入（元）
//
// 自洽校验：idx4+idx5 == idx1（300489 实测 186881392+15680981 = 202562373 ✓）。
// **不再返回** 各档 inflow/outflow 对（旧解析器按 13 列 in/out 排列读，故恒定报 "fields too short"）。
// English: with fields2=f51..f56 the row is exactly 6 columns: date, main-net, small-net, medium-net,
// large-net, super-large-net (CNY). Sanity check: large-net + super-large-net == main-net.
const (
	emFFlowFields2   = "f51,f52,f53,f54,f55,f56" // 日期 + 主力/小/中/大/超大 净额
	emFFlowKLType    = 1                         // klt=1 → 1 分钟（当日分时）
	emFFlowLimitAll  = 0                         // lmt=0 → 取当日全部点
	emFFlowRowFields = 6                         // 实测行宽
)

// parseMoneyFlow 解析东方财富资金流向 JSON。
// 取最后一根（当日 15:00 累计）作为当日资金流；金额单位上游即为元，无需换算。
// 四档净额直取字段，同时按净额填充 In/Out 的**可推导部分**：上游不给流入/流出对，
// 故 In/Out 保持 0，消费方一律读 *Net（见 CapitalFlow 注释）。
// parseMoneyFlow parses the EastMoney capital-flow JSON, taking the last (15:00 cumulative) row.
// Amounts are already in CNY. Only nets are available upstream, so consumers must read *Net.
func parseMoneyFlow(body []byte, code string) (*CapitalFlow, error) {
	var raw struct {
		Data struct {
			KLines []string `json:"klines"` // 资金流 CSV 行数组
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney moneyflow json: %v", err)
	}
	if len(raw.Data.KLines) == 0 {
		return nil, fmt.Errorf("eastmoney: no moneyflow data for %s", code)
	}

	// 取最新一行（当日累计收盘值）
	lastLine := raw.Data.KLines[len(raw.Data.KLines)-1]
	parts := strings.Split(lastLine, ",")
	if len(parts) < emFFlowRowFields {
		return nil, fmt.Errorf("eastmoney: moneyflow fields too short (%d, want >=%d)", len(parts), emFFlowRowFields)
	}

	cf := &CapitalFlow{
		Code:          code,
		NetInflow:     toFloat64(parts[1]), // 主力净流入（元）
		SmallNet:      toFloat64(parts[2]), // 小单净流入（元）
		MediumNet:     toFloat64(parts[3]), // 中单净流入（元）
		LargeNet:      toFloat64(parts[4]), // 大单净流入（元）
		SuperLargeNet: toFloat64(parts[5]), // 超大单净流入（元）
		Time:          time.Now(),
	}
	return cf, nil
}

// ── 通用辅助函数 ──

// toFloat64 将 interface{} 安全转为 float64。
// 支持 float64、float32、int、int64、int32、string 类型。
// toFloat64 safely converts interface{} (numeric or numeric-string) to float64.
func toFloat64(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case float32:
		return float64(val)
	case int:
		return float64(val)
	case int64:
		return float64(val)
	case int32:
		return float64(val)
	case string:
		f, _ := strconv.ParseFloat(val, 64)
		return f
	default:
		return 0
	}
}

// getStringField 从 map 中安全读取字符串字段。
// getStringField safely reads a string field from a map ("" when missing/mistyped).
func getStringField(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// maxSectorChange 求多个 SectorInfo 中 ChangePct 最大的值，用于归一化评分。
// maxSectorChange returns the max ChangePct across sectors for score normalization.
func maxSectorChange(sectors []SectorInfo) float64 {
	m := 0.0
	for _, s := range sectors {
		if s.ChangePct > m {
			m = s.ChangePct
		}
	}
	return m
}

// GetStockIndustry 获取个股所属行业（东财 push2）。
// 返回行业名称（如"白酒""半导体"），查询失败返回空串。
// §修复 EM-F127(20260920)：东财 stock/get 的 f127 才是【行业】（"光学光电子"/"电池"/"半导体"），
// f128 是【地域板块】("浙江板块"/"福建板块")。旧实现取 f128 却按"行业名称"返回，
// 属字段接错（实测 300489 f127=光学光电子 / f128=浙江板块，5 只样本无一例外）。
// 现优先 f127；f127 缺失时回退 f128，以兼容只提供 f128 的数据源与测试夹具。
// GetStockIndustry returns a stock's industry name via EastMoney push2
// (e.g. "白酒"/"半导体"), or "" on failure.
// Fix EM-F127(20260920): on stock/get, f127 is the industry ("光学光电子") while f128 is the
// region board ("浙江板块"). The old implementation returned f128 as if it were the industry —
// a wrong-field bug. Now f127 wins, with f128 kept only as a fallback for sources that omit f127.
func (m *MarketAPI) GetStockIndustry(code string) string {
	// §INDUSTRY-DAY-CACHE：先查当日缓存。命中即纯内存返回，绝不在调用方（尤其 paper
	// 写锁内）触网。day 用 cntime 北京自然日，跨日自动失效＝盘后刷新语义。
	today := cntime.Now().Format("2006-01-02")
	m.industryCacheMu.RLock()
	entry, ok := m.industryCache[code]
	m.industryCacheMu.RUnlock()
	if ok && entry.day == today && entry.name != "" {
		return entry.name
	}
	// miss（或跨日）：回源。多并发同时 miss 同一只票会各自打一次，但预热（WarmIndustryCache）
	// 已在锁外提前填好当日候选池，锁内命中的是缓存，不存在这里；此处只兜预热遗漏的冷票。
	name := m.fetchStockIndustry(code)
	if name != "" {
		m.industryCacheMu.Lock()
		if m.industryCache == nil {
			m.industryCache = make(map[string]industryCacheEntry)
		}
		m.industryCache[code] = industryCacheEntry{name: name, day: today}
		m.industryCacheMu.Unlock()
	}
	return name
}

// WarmIndustryCache 预热一组代码的当日行业名（**锁外调用**）。
//
// 为什么单独提供：GetStockIndustry 的回源带 EastMoneyLimiter≈300ms 等待，若在 paper.e.mu
// 写锁内首次回源，仍会短暂占锁。打分循环在拿快照后、调 paper 撮合前于锁外批量预热候选池，
// 使锁内每一行 industryOf 都命中当日缓存——这是"锁内零 I/O"根治成立的前提。
// 预热只填成功结果；失败的票不写缓存，留给后续轮次自然重试（fail-open 语义不变）。
// English: pre-warm the day-cache for a set of codes OUTSIDE the ledger lock, so the fill path
// never runs while the paper lock is held. Failed lookups stay uncached for later retry.
func (m *MarketAPI) WarmIndustryCache(codes []string) {
	today := cntime.Now().Format("2006-01-02")
	for _, code := range codes {
		if code == "" {
			continue
		}
		m.industryCacheMu.RLock()
		entry, ok := m.industryCache[code]
		m.industryCacheMu.RUnlock()
		if ok && entry.day == today && entry.name != "" {
			continue
		}
		name := m.fetchStockIndustry(code)
		if name == "" {
			continue
		}
		m.industryCacheMu.Lock()
		if m.industryCache == nil {
			m.industryCache = make(map[string]industryCacheEntry)
		}
		m.industryCache[code] = industryCacheEntry{name: name, day: today}
		m.industryCacheMu.Unlock()
	}
}

// fetchStockIndustry 真正打东财 push2 取行业名（不含缓存）。缓存未命中时才调用。
// 返回空串表示查不到（含网络失败 / 字段缺失），调用方据此保持 fail-open。
func (m *MarketAPI) fetchStockIndustry(code string) string {
	sid := secID(code)
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/stock/get?secid=%s&fields=f57,f58,f127,f128", sid)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	var raw struct {
		Data struct {
			F127 string `json:"f127"` // 行业名称（如 "光学光电子"、"电池"）
			F128 string `json:"f128"` // 所属地域板块（如 "浙江板块"、"福建板块"）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return ""
	}
	// 优先行业(f127)；缺失才回退地域板块(f128)，避免"答不出行业"退化成"答成地域"。
	if raw.Data.F127 != "" {
		return raw.Data.F127
	}
	return raw.Data.F128
}

// stockListFields 全量股票列表查询字段（代码+名称+PE+市值）。
// stockListFields lists the fields for the full-stock-list query (code/name/PE/market cap).
const stockListFields = "f12,f14,f9,f20"

// stockRawItem 东方财富全量股票列表的原始 JSON 行。
// stockRawItem is a raw row of the EastMoney full-stock-list JSON.
type stockRawItem struct {
	Code  string  `json:"f12"` // 股票代码
	Name  string  `json:"f14"` // 股票名称
	PE    float64 `json:"f9"`  // 市盈率
	MCap  float64 `json:"f20"` // 总市值
	Price float64 `json:"f2"`  // 现价（§S2：PE 盘内按现价推算的基准价）
}

// GetStockPE 获取单只个股的动态市盈率（PE-TTM）。
// 通过东财 clist 接口按证券ID单查（fields=f9 市盈率 + f2 现价基准），失败返回 0（调用方按无PE处理）。
// 带独立缓存（当日有效，PE 变动低频），避免高频调用撞东财限流。
// GetStockPE returns a stock's PE-TTM via the EastMoney clist endpoint,
// with an independent same-day cache since PE changes infrequently. Returns 0 on failure.
func (m *MarketAPI) GetStockPE(code string) float64 {
	// 兼容入口：不带现价 → 命中缓存直接返回缓存 PE（无推算）；由引擎优先走 GetStockPEAt。
	// English: compatibility entry without a live price — returns the cached PE as-is; the engine
	// prefers GetStockPEAt for intraday price-based derivation.
	return m.GetStockPEAt(code, 0)
}

// GetStockPEAt 获取单只个股的动态市盈率（PE-TTM），支持盘内按现价推算（§信号速度 S2）。
// 每日首取打东财 clist（fields=f9 市盈率 + f2 现价基准 Price₀），当日命中缓存后：
//   - price>0 且缓存有基准价 → PE = PE₀ × (price / Price₀) 推算（PE 公式恒定：PE=价/EPS，EPS 盘中不变）
//   - 否则 → 直接返回缓存 PE₀（无现价或基准缺失时不再推算）
//
// 现价由调用方（引擎）从 5s 新浪快照传入，不新增请求；失败返回 0（N 形 D3 走斐波那契兜底）。
// English: GetStockPEAt fetches PE-TTM once per day (clist f9 + f2 base price). On a same-day cache hit it
// derives PE = PE₀ × (livePrice/Price₀) when a live price is supplied and a base price was stored — the PE
// formula (price/EPS) is constant intraday — otherwise it returns the cached PE₀ as-is. The live price comes
// from the engine's 5s Sina snapshot (no extra request). Returns 0 on failure (N-shape D3 uses Fibonacci).
func (m *MarketAPI) GetStockPEAt(code string, price float64) float64 {
	code = stripSuffix(code)
	if code == "" {
		return 0
	}
	if pe, basePrice, ok := m.getPECache(code); ok {
		if price > 0 && basePrice > 0 {
			return pe * price / basePrice
		}
		return pe
	}

	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=1&po=1&np=1&fltt=2&invt=2&fid=f3&fs=m:0+t:6,m:0+t:80,m:1+t:2,m:1+t:23,m:0+t:81+s:%s&fields=f12,f14,f9,f2", secID(code))
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		log.Printf("[stockpe] 获取 %s 失败: %v", code, err)
		return 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0
	}
	var raw struct {
		Data *struct {
			Diff []stockRawItem `json:"diff"` // 查询命中的股票行
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Data == nil || len(raw.Data.Diff) == 0 {
		return 0
	}
	// 取查询命中的首行，PE 非正视为无效；命中后写缓存，并用缓存价与实时价按比例修正。
	item := raw.Data.Diff[0]
	if item.PE <= 0 {
		return 0
	}
	m.setPECache(code, item.PE, item.Price)
	if price > 0 && item.Price > 0 {
		return item.PE * price / item.Price
	}
	return item.PE
}

// GetStockList 获取全量 A 股列表（代码+名称）。
// 兜底链：新浪财经全市场列表（主源，分页抓取） → 东方财富（按板块合并）。
// 注意：同花顺全市场列表页为 JS 渲染（chameleon 反爬），无服务端可解析端点，
// 故兜底链为 新浪 → 东财 两级（同花顺仅提供个股行情/板块名单）。
// GetStockList returns the full A-share list (code+name) with a fallback chain:
// Sina full-market list (primary) then EastMoney by merged boards.
func (m *MarketAPI) GetStockList() (map[string]string, error) {
	// 主源：新浪财经全市场列表（hs_a 节点，分页抓取，约 5500+ 只）
	if list, err := m.GetSinaStockList(); err == nil && len(list) > 0 {
		log.Printf("[stocklist] 新浪全市场 %d 只", len(list))
		return list, nil
	} else if err != nil {
		log.Printf("[stocklist] 新浪列表失败: %v, 降级东财", err)
	}

	// 兜底：东方财富各板块合并
	fs := "m:0+t:6,m:0+t:80,m:1+t:2,m:1+t:23,m:0+t:81"
	url := fmt.Sprintf("https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=10000&fs=%s&fields=%s", fs, stockListFields)
	EastMoneyLimiter.Wait()
	resp, err := m.getWithHeaders(url, emReferer)
	if err != nil {
		return nil, fmt.Errorf("eastmoney stock list http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eastmoney stock list read: %v", err)
	}
	var raw struct {
		Data *struct {
			Total int                     `json:"total"` // 股票总数
			Diff  map[string]stockRawItem `json:"diff"`  // 股票明细（key 为索引）
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("eastmoney stock list json: %v", err)
	}
	if raw.Data == nil || len(raw.Data.Diff) == 0 {
		return nil, nil
	}
	// 组装 名称→代码 映射（空代码或空名称跳过）。
	result := make(map[string]string, len(raw.Data.Diff))
	for _, item := range raw.Data.Diff {
		if item.Code == "" || item.Name == "" {
			continue
		}
		result[item.Name] = item.Code
	}
	return result, nil
}

// sinaStockPageSize 新浪全市场列表每页条数（接口固定上限 100）。
// sinaStockPageSize is the Sina full-market list page size (API caps at 100).
const sinaStockPageSize = 100

// sinaStockListMaxPages 新浪全市场列表最大翻页数（约 5500 只 / 100 = 56 页）。
// sinaStockListMaxPages caps the Sina full-market pagination (~55 pages needed).
const sinaStockListMaxPages = 60

// GetSinaStockList 从新浪财经获取全市场 A 股列表（代码+名称），分页抓取合并。
// 数据来源：Market_Center.getHQNodeData，node=hs_a 覆盖沪深北全部 A 股。
// 返回 map[股票名称]代码，供 StockCleaner 建立名称↔代码映射。
// GetSinaStockList fetches the full A-share list from Sina (paginated merge),
// returning map[name]code for StockCleaner's name↔code mapping.
func (m *MarketAPI) GetSinaStockList() (map[string]string, error) {
	result := make(map[string]string)
	for page := 1; page <= sinaStockListMaxPages; page++ {
		items, err := m.fetchSinaStockPage(page)
		if err != nil {
			if len(result) > 0 {
				return result, nil // 已有部分数据，部分失败也返回已抓取的
			}
			return nil, err
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			if it.Code == "" || it.Name == "" {
				continue
			}
			result[it.Name] = it.Code
		}
		if len(items) < sinaStockPageSize {
			break // 已到最后一页
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("sina stock list empty")
	}
	return result, nil
}

// sinaStockItemRaw 新浪全市场列表 JSON 条目（getHQNodeData 返回数组）。
// sinaStockItemRaw is one Sina full-market list item (an array element of getHQNodeData).
type sinaStockItemRaw struct {
	Symbol string `json:"symbol"` // 带交易所前缀代码，如 "sh600519"
	Code   string `json:"code"`   // 纯 6 位代码
	Name   string `json:"name"`   // 股票名称
}

// fetchSinaStockPage 拉取新浪全市场列表第 page 页（每页 100 条）。
// fetchSinaStockPage pulls one page (100 items) of the Sina full-market list.
func (m *MarketAPI) fetchSinaStockPage(page int) ([]sinaStockItemRaw, error) {
	url := fmt.Sprintf("https://vip.stock.finance.sina.com.cn/quotes_service/api/json_v2.php/Market_Center.getHQNodeData?page=%d&num=%d&sort=symbol&asc=1&node=hs_a", page, sinaStockPageSize)
	SinaLimiter.Wait()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sina stock list request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	// 发送请求并读取响应体，随后解析 JSON 股票列表。
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sina stock list http: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sina stock list read: %v", err)
	}
	var items []sinaStockItemRaw
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("sina stock list json: %v", err)
	}
	return items, nil
}

// init 注册初始化日志。
// init logs the MarketAPI startup message.
func init() {
	log.Println("[data] MarketAPI 初始化 (Sina + EastMoney push2)")
}
