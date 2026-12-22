// market_quote.go：自 market.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package data

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	urlpkg "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/httpx"
	"quant-trading-v2/internal/metrics"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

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
