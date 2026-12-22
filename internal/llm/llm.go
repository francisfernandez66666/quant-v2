// Package llm 支持 OpenAI 兼容协议的 NLP 分析与热点标记封装。
// （Package llm wraps NLP analysis and hot-topic tagging over an OpenAI-compatible protocol.）
package llm

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"quant-trading-v2/internal/cntime"
	throttle "quant-trading-v2/internal/data"
	"quant-trading-v2/internal/httpx"
	"strings"
	"sync/atomic"
	"time"
)

// Client LLM API 客户端，封装与 SiliconFlow 对话接口的通信。
// （Client is the LLM API client wrapping communication with the SiliconFlow chat interface.）
type Client struct {
	httpClient *http.Client // HTTP 客户端（超时可配置，默认 60s；禁用 HTTP2 强制走 HTTP1.1）
	apiKey     string       // API 密钥（Authorization: Bearer，单 key 兼容字段）
	apiKeys    []string     // 多 API 密钥（并发请求按 key 轮询分发，突破单 key 限流）
	keyIdx     uint64       // 轮询分发计数（sync/atomic）
	apiURL     string       // chat/completions 请求地址
	model      string       // 模型名称
	streaming  bool         // 是否启用流式（SSE）响应；false 走一次性非流式
	// idleTimeout 流式"相邻分片空闲"阈值——§FIX-3(20260919) 语义修正：旧实现分片到达从不重置
	// ticker，该值实为整段硬超时（与注释相反）。现在读循环每收到一行即 Reset，恢复"空闲"本义；
	// 整段防卡死改由 streamTotalTimeout 独立兜底。
	idleTimeout time.Duration
	// streamTotalTimeout 流式响应总时长硬上限（§FIX-3）：即便分片一直在滴，超总限也掐断，
	// 防"永远在滴"型慢速卡流占住请求与计费。默认 DefaultStreamTotalTimeout。
	streamTotalTimeout time.Duration

	batchConcurrency int    // 批量分析最大并发批次（默认 8）
	classifierModel  string // 可选分类专用模型（Stage0/1 等快速分类/初筛，空则用主模型）

	// §GAP5.1 成本治理：当日调用/token 计数与预算熔断。计数原子维护，跨日自动归零。
	usageDay    atomic.Int64 // 当日戳 yyyymmdd（变更即重置计数）
	usageCalls  atomic.Int64 // 当日已发请求数
	usageTokens atomic.Int64 // 当日 prompt+completion token 总量
	callBudget  atomic.Int64 // 日调用预算（0=不设限）
	tokenBudget atomic.Int64 // 日 token 预算（0=不设限）
	// §FIX-7(20260919) 咨询单独当日预算计数：全体用户共用运营 key，总预算之外咨询再封顶。
	consultCalls  atomic.Int64 // 当日咨询调用数
	consultBudget atomic.Int64 // 咨询日调用预算（0=不设限）
	// usageLedger §FIX-20261028-F17：进程级共享账本（空=只用本实例 atomic，测试兼容）。
	// 每次计费点同时写本实例 atomic（保留既有读数路径）与账本（跨重建/重启存活）。
	usageLedger  *UsageLedger
	keyCoolUntil []atomic.Int64
}

// DefaultBatchConcurrency 未显式配置时的批量分析默认并发批次。
// 默认 8：在 API 配额允许时最大化盘前新闻归因吞吐（Stage0/1 与 Stage2 分批调用并发执行）。
// （DefaultBatchConcurrency is the default concurrent batch count for batched analysis.
// Default 8: maximizes premarket news-attribution throughput when API quota allows.）
const DefaultBatchConcurrency = 8

// BatchConcurrency 返回批量分析最大并发批次。（BatchConcurrency returns the max concurrent batch count.）
func (c *Client) BatchConcurrency() int { return c.batchConcurrency }

// DefaultModel 未显式指定模型时的默认模型。
// （DefaultModel is the fallback model when none is explicitly specified.）
const DefaultModel = "THUDM/GLM-Z1-9B-0414"

// DefaultTimeout 未显式配置时的默认"等待响应头"超时（默认 60s）。
// 主要防护上游"迟迟不开始生成"的故障：配合流式+空闲看门狗，让卡住的请求尽快失败进入重试/兜底；
// 正常推理模型流式长输出（CoT 持续心跳）由 StreamIdleTimeout 与整体请求超时下限兜底，不受此值误杀。
// 2026-09-16 固化：30s→60s。实测免费/排队型网关（cavoti Qwen3.8-Flash）首包 8~50s 抖动，
// 30s 会把 Stage0/D1 的正常慢启动成片误杀（当日新闻事件池全空→D1 全员归 0→N 形只剩龙头）。
// （Bumped 30s→60s: queued free gateways show 8-50s time-to-first-byte; 30s mass-killed legit
// Stage0/D1 calls, emptying the news event pool and zeroing every D1 score.）
const DefaultTimeout = 60 * time.Second

// minTotalTimeout 流式请求整体超时的下限（保底 120s）：推理模型（GLM-Z1 等）单批流式长输出总时长
// 可能超过 60s，若总超时随之收紧会把正常慢流误判为超时。故整体请求超时最低保底 120s，可经
// timeout_sec 调高；响应头等待单独用 DefaultTimeout/配置值，用于快速探测"不开始生成"。
// （2026-09-16 固化：60s→120s，同因——慢模型整批长输出被总超时腰斩。Floor raised to 120s.）
const minTotalTimeout = 120 * time.Second

// DefaultStreamIdleTimeout 流式下默认"相邻分片空闲"阈值：超过视为模型卡死。
// §FIX-3(20260919)：该阈值现在是真·空闲（每个分片到达即重置），不再是整段硬超时。
// （DefaultStreamIdleTimeout is the idle threshold between adjacent stream chunks; exceeding
// it means the model is considered stuck.）
const DefaultStreamIdleTimeout = 60 * time.Second

// DefaultStreamTotalTimeout 流式响应总时长硬上限（§FIX-3）：空闲阈值修正后，"每 59s 滴一个
// 分片、永远滴不完"的慢速卡流不再被误伤为空闲超时，需要独立的总时长兜底，防其占住请求
// 与计费。默认 300s，可经 Config.StreamTotalTimeout 调整（测试用）。
const DefaultStreamTotalTimeout = 300 * time.Second

// Timeout 返回客户端单次请求超时时间（供配置校验/展示）。
// （Timeout returns the client's per-request timeout, for config validation/display.）
func (c *Client) Timeout() time.Duration { return c.httpClient.Timeout }

// KeyCount 返回实际生效的密钥池数量（启动日志/诊断用，不暴露密钥本身）。
// §UI-AUTHORITATIVE 修复：此前部署自检只数环境变量里的 key，UI 保存的按账号密钥池
// 生效时报告数对不上，误导排障。（English: reports the live key-pool size; the old
// self-check only counted env keys and misreported UI-saved pools.）
func (c *Client) KeyCount() int { return len(c.apiKeys) }

// KeysInCooldown 返回当前处于冷却窗（401/403、429、5xx 后暂时避开）的密钥只数，供告警量规
// llm_cooldown_count 消费（§DEADGAUGE 2026-09-23：该规则自 09-15 注册起无赋值点 = 死规则）。
// 口径与 pickKey 完全一致：槽位 coolUntil 严格大于当下才算冷却中；单 key 池恒为 0
// （markKeyStatus 对单 key 不标记——没有可回避的备用，标记无意义）。只数数，绝不触碰/返回密钥本身。
// English: counts key-pool slots currently in cooldown (same predicate as pickKey uses); always 0
// for single-key pools, since markKeyStatus skips them. Never exposes key material.
func (c *Client) KeysInCooldown() int {
	now := time.Now().Unix()
	n := 0
	for i := range c.keyCoolUntil {
		if c.keyCoolUntil[i].Load() > now {
			n++
		}
	}
	return n
}

// providerBaseVersionRe 供应商 base URL 的「版本段」形态：v1 / v2 / v1beta / v1.0 …
var providerBaseVersionRe = regexp.MustCompile(`^v\d+([a-z0-9.\-]*)$`)

// defaultAPIURL 内置默认供应商地址（SiliconFlow）——完整 chat/completions endpoint。
// 单一常量：客户端缺省值与探测缺省值必须同源，否则"探测通过但客户端打到别的地址"的
// 鬼故事会再次出现。注意它同时是 `llm.DefaultModel` 的配套供应商，因此
// **「页面上看到 SiliconFlow」无法区分是用户存的值还是代码默认值**。
const defaultAPIURL = "https://api.siliconflow.cn/v1/chat/completions"

// normalizeAPIURL 把「供应商 base URL」规范成可调用的 chat/completions 完整地址。
//
// §P0 2026-09-18（用户报障「前端填了 LLM 的 api 和 key 却一直用不了」）：
// 客户端把 APIURL **原样**当请求地址（post/streamPost 都是 http.NewRequest(POST, c.apiURL, …)，
// 全仓没有任何拼接补全），而各家文档给的都是 base URL（如 https://api.siliconflow.cn/v1），
// 设置页的占位符也是 base 形态（https://api.openai.com/v1）——照抄进去就会 POST 到 /v1 上，
// 供应商回 404/405：**配置存对了、页面回显也对，就是一次都调不通**，极难自查。
//
// 规则（保守：只补两种明确的 base 形态，绝不猜非标准路径）：
//  1. 只有主机名（https://api.siliconflow.cn）→ 补 /v1/chat/completions（OpenAI 兼容通例）；
//  2. 路径末段是版本段（/v1、/v1/、/v1beta …）→ 补 /chat/completions；
//     其余一律原样保留（已带完整 endpoint，或自建网关的非版本路径）。
//
// query/fragment 原样保留（自建网关常把鉴权参数挂在 query 上）。
//
// English: normalizes a provider *base* URL into the callable chat/completions endpoint the client
// needs, since the request URL is used verbatim. Only the two unambiguous base shapes are completed;
// anything else is left untouched.
func normalizeAPIURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	// scheme://host 之后的第一个 '/' 才是 path 起点（跳过 "://"）。
	start := 0
	if i := strings.Index(s, "://"); i >= 0 {
		start = i + 3
	}
	slash := strings.Index(s[start:], "/")
	if slash < 0 {
		// 只有主机名。
		return s + "/v1/chat/completions"
	}
	schemeHost := s[:start+slash] // scheme://host
	pathPart := s[start+slash:]   // /path[?query][#frag]
	tail := ""                    // ?query / #frag
	// 只对 path 段做 endpoint 规范化，?query / #frag 先摘出来最后原样拼回，
	// 否则会拼出 /chat/completions?key=... 之类丢参数的地址。
	path := pathPart
	if i := strings.IndexAny(pathPart, "?#"); i >= 0 {
		path, tail = pathPart[:i], pathPart[i:]
	}
	p := strings.TrimRight(path, "/")
	if p == "" {
		return schemeHost + "/v1/chat/completions" + tail
	}
	last := p[strings.LastIndex(p, "/")+1:]
	if providerBaseVersionRe.MatchString(last) {
		return schemeHost + p + "/chat/completions" + tail
	}
	return s
}

// New 创建 LLM 客户端。
// （New creates an LLM client.）
func New(cfg Config) *Client {
	// 未指定地址/模型/超时时填充默认值，保证客户端可直接使用
	if cfg.APIURL == "" {
		cfg.APIURL = defaultAPIURL
	}
	// §P0 2026-09-18：把供应商 base URL 规范成可调用的完整 endpoint（详见 normalizeAPIURL）。
	cfg.APIURL = normalizeAPIURL(cfg.APIURL)
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.StreamIdleTimeout <= 0 {
		cfg.StreamIdleTimeout = DefaultStreamIdleTimeout
	}
	if cfg.StreamTotalTimeout <= 0 {
		cfg.StreamTotalTimeout = DefaultStreamTotalTimeout
	}

	// 响应头等待用 cfg.Timeout（快速探测"不开始生成"）；整体请求超时保底 minTotalTimeout，
	// 防止收紧后的默认超时误杀推理模型流式长输出（CoT 期间有持续心跳，不依赖总超时兜底）。
	totalTimeout := cfg.Timeout
	if totalTimeout < minTotalTimeout {
		totalTimeout = minTotalTimeout
	}
	transport := &http.Transport{
		ForceAttemptHTTP2: false,
		// 响应头等待单独限时：流式下首个分片秒级即到，此字段是"服务端迟迟不开始
		// 生成/协议不兼容"时的兜底，避免整段等待被统一超时吃掉。
		ResponseHeaderTimeout: cfg.Timeout,
	}

	// 可配置超时；禁用 HTTP2（ForceAttemptHTTP2=false），强制走 HTTP1.1 规避连接复用问题
	bc := cfg.BatchConcurrency
	if bc <= 0 {
		bc = DefaultBatchConcurrency
	}
	// 多 key：显式 APIKeys 优先；否则回退单 APIKey（兼容旧配置）
	apiKeys := cfg.APIKeys
	if len(apiKeys) == 0 {
		if cfg.APIKey != "" {
			apiKeys = []string{cfg.APIKey}
		}
	}
	// 去空白、去重，保留有效 key
	seen := make(map[string]bool, len(apiKeys))
	keys := make([]string, 0, len(apiKeys))
	for _, k := range apiKeys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
	}
	first := ""
	if len(keys) > 0 {
		first = keys[0]
	}
	c := &Client{
		httpClient: &http.Client{
			Timeout:   totalTimeout,
			Transport: transport,
		},
		apiKey:             first,
		apiKeys:            keys,
		apiURL:             cfg.APIURL,
		model:              cfg.Model,
		streaming:          cfg.Streaming,
		idleTimeout:        cfg.StreamIdleTimeout,
		streamTotalTimeout: cfg.StreamTotalTimeout,
		batchConcurrency:   bc,
		classifierModel:    cfg.ClassifierModel,
	}
	c.usageDay.Store(llmToday())
	// §FIX-20261028-F17：绑定进程级账本并回填当日计数（同一天才回填，跨日从 0 起）。
	if cfg.UsageLedger != nil {
		c.usageLedger = cfg.UsageLedger
		if d, calls, tokens, consult := cfg.UsageLedger.Snapshot(); d == cntime.DayCompactOf(time.Now()) {
			c.usageCalls.Store(calls)
			c.usageTokens.Store(tokens)
			c.consultCalls.Store(consult)
		}
	}
	c.callBudget.Store(cfg.DailyCallBudget)
	c.tokenBudget.Store(cfg.DailyTokenBudget)
	c.consultBudget.Store(cfg.ConsultDailyCalls) // §FIX-7
	// §S6 多 key 健康度：每 key 独立冷却槽
	c.keyCoolUntil = make([]atomic.Int64, len(keys))
	return c
}

// key 冷却时长（§S6）：401/403=鉴权失效长冷却；429=限流按 Retry-After（缺省 60s）；5xx=短冷却。
const (
	keyCoolAuthFail = 30 * time.Minute
	keyCoolRateLim  = 60 * time.Second
	keyCoolServer   = 10 * time.Second
)

// pickKey §S6 健康感知选 key：轮询起点随机化后跳过冷却中的 key；
// 全部冷却时仍返回轮询 key（降级可用优先于拒绝请求）。
func (c *Client) pickKey() string {
	if len(c.apiKeys) <= 1 {
		return c.apiKey
	}
	now := time.Now().Unix()
	start := atomic.AddUint64(&c.keyIdx, 1)
	for i := uint64(0); i < uint64(len(c.apiKeys)); i++ {
		idx := (start + i) % uint64(len(c.apiKeys))
		if c.keyCoolUntil[idx].Load() <= now {
			return c.apiKeys[idx]
		}
	}
	return c.apiKeys[start%uint64(len(c.apiKeys))]
}

// llmScope 返回 provider 维度的节流 scope（§ADAPTIVE-THROTTLE §4.5）。
//
// 为什么用 URL 主机名而不是另加配置键：provider 是"这台机器打哪个上游"，APIURL 就是它的
// 唯一真源；再加一个键只会产生"地址改了、键没改"的静默分叉。解析失败时退化成固定串，
// 让读数仍然可见（缺数不许变成 0）。
func (c *Client) llmScope() string {
	if u, err := url.Parse(c.apiURL); err == nil && u.Host != "" {
		return "llm:" + u.Host
	}
	return "llm:unknown"
}

// markKeyStatus §S6 按响应状态给 key 记冷却：401/403 长冷却、429 读 Retry-After、5xx 短冷却。
func (c *Client) markKeyStatus(key string, status int, retryAfter time.Duration) {
	// 按状态码映射冷却时长并写入对应 key 槽位，直至其过期前不再被轮询使用。
	var cool time.Duration
	switch {
	case status == 401 || status == 403:
		cool = keyCoolAuthFail
	case status == 429:
		cool = keyCoolRateLim
		if retryAfter > 0 {
			cool = retryAfter
		}
	case status >= 500:
		cool = keyCoolServer
	default:
		return
	}
	// §ADAPTIVE-THROTTLE §4.5：provider 维度只喂观测（与上面这次状态判定紧贴）。
	// 绝不用 registry 的冷却去拒绝某个 key——那是密钥维度，会绕过 probe.go 的
	// ProbeRateLimited 判据；两件事的方向与作用域都不同。
	throttle.Throttle().Observe(c.llmScope(), throttle.Outcome{
		Code:       status,
		RetryAfter: retryAfter,
		Quota:      status == 429 || status == 403,
		Fail:       status >= 500,
	})
	if len(c.apiKeys) <= 1 {
		return // 单 key 无可回避，标记无意义
	}
	for i, k := range c.apiKeys {
		if k == key {
			until := time.Now().Add(cool).Unix()
			c.keyCoolUntil[i].Store(until)
			log.Printf("[llm] key#%d 进入冷却 %s（HTTP %d）", i, cool, status)
			return
		}
	}
}

// parseRetryAfter 解析 Retry-After 头（秒数或 HTTP 日期），非法/缺失返回 0。
//
// §ADAPTIVE-THROTTLE §3.4：全仓只有 internal/httpx.ParseRetryAfter 一处解析（同一个头
// 在两个包各写一份，迟早出现"一边认日期、一边只认秒"的分叉）。这里只做薄委托，
// 函数与既有用例都保留。
func parseRetryAfter(v string) time.Duration {
	return httpx.ParseRetryAfter(v, time.Now())
}

// SetBudgets §GAP5.1 配置当日预算（热更新；0=不设限）。
// English: SetBudgets hot-updates the daily call/token budgets (0 = unlimited).
func (c *Client) SetBudgets(dailyCalls, dailyTokens int64) {
	c.callBudget.Store(dailyCalls)
	c.tokenBudget.Store(dailyTokens)
}

// SetConsultBudget §FIX-7(20260919) 咨询当日调用预算热更新（0=不设限）。
func (c *Client) SetConsultBudget(dailyCalls int64) { c.consultBudget.Store(dailyCalls) }

// ErrBudgetExceeded 预算熔断哨兵错误：preFlight/preFlightConsult 超限时以 %w 包裹返回，
// HTTP 层据此把"当日额度用尽"映射为 429（区别于 500 上游故障），用户看到的是额度文案而非裸堆栈。
// English: sentinel so handlers can map budget exhaustion to 429 instead of a generic 500.
var ErrBudgetExceeded = errors.New("LLM 预算已用尽")

// ErrNoAPIKey 未配置任何 API Key 的哨兵错误（§FIX-9d）：消息与旧裸串完全一致
// （"LLM_API_KEY not set"，兼容关键字匹配的历史消费方），但允许 HTTP 层 errors.Is
// 机读分流为"依赖未配置"（503 + llm_not_configured），不再混入 500。
// English: sentinel for missing API keys; message kept byte-identical to the legacy string.
var ErrNoAPIKey = errors.New("LLM_API_KEY not set")

// ErrUpstreamNotAPI 上游回了 2xx，但响应体不是 LLM 接口响应（网页 HTML / 非 JSON）。
//
// §P0 2026-09-20（生产实录）：用户把 api_url 填成了供应商**网页控制台**域名
// （cloud.<vendor>.cn）。该域名对任意路径都 307 跳到 account.<vendor>.cn/login，
// 而 Go 的 http.Client 默认跟随重定向 → 客户端拿到**登录页 HTML + HTTP 200**：
//   - 启动预检 Ping 只看状态码 → "启动预检通过"，每轮启动日志都显示一切正常；
//   - 配置探测只看状态码 → "8/8 key 可用 verified=true"，热更新照常生效；
//   - 咨询时才炸，报的是 "no response from LLM (流式: data分片=0, 响应摘录=<!DOCTYPE html>…)"，
//     **用户完全看不出是地址填错了**（HTML 摘录等于没给线索）。
//
// 这条哨兵让三个出口都说同一句人话："上游返回的是网页，不是模型接口 —— 地址很可能填成了
// 网页控制台/登录页"，由 server 层映射成 502 + llm_upstream_not_api。
// English: sentinel for "upstream answered 2xx with a web page, not a chat completion",
// i.e. the configured api_url is not an LLM endpoint at all.
var ErrUpstreamNotAPI = errors.New("上游返回的不是 LLM 接口响应")

// notAPIError 组装"上游回的是网页"的可操作错误：带最终落点（重定向后地址）与原始配置地址，
// 让用户一眼看出该改哪里。**不含密钥材料**。
func notAPIError(configured, final, excerpt string) error {
	var b strings.Builder
	b.WriteString("上游返回的是网页(HTML)而不是模型接口响应。当前 api_url=")
	b.WriteString(redactURL(configured))
	if final != "" && final != redactURL(configured) {
		b.WriteString("，请求实际被重定向到 " + final)
	}
	b.WriteString("；这通常是把供应商的**网页控制台/登录页**地址当成了 API 地址，" +
		"请改成 API 端点（形如 https://api.<供应商域名>/v1/chat/completions）")
	if excerpt != "" {
		b.WriteString("；响应摘录: " + excerpt)
	}
	return fmt.Errorf("%w：%s", ErrUpstreamNotAPI, b.String())
}

// redactURL 去掉 URL 的 query/fragment/userinfo —— 记录地址时避免把挂在 query 上的
// 一次性令牌/鉴权参数带进日志与错误文案。
func redactURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
	return u.String()
}

// isHTMLContentType 响应头是否声明为网页。
func isHTMLContentType(resp *http.Response) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml")
}

// peekBodyExcerpt 取响应体开头一小段用于判定"是不是网页"（不消耗流式解析：仅在
// postCtx 的 2xx 分支用于早退，此时请求即将被判为失败）。
func peekBodyExcerpt(body io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(body, 512))
	return strings.Join(strings.Fields(string(b)), " ")
}

// UpstreamError 上游供应商返回非 2xx 的结构化错误（§FIX-9d）：Status 供 HTTP 层按
// 语义归类（429/5xx→503 可重试，其余 4xx→502），Detail 保留原始响应摘录仅供日志——
// 外发文案不再直出上游 body（可能含 URL/密钥回显）。Error() 与旧消息串逐字一致。
// English: typed upstream-HTTP failure; status for handler classification, detail for logs only.
type UpstreamError struct {
	Status int    // 上游 HTTP 状态码
	Detail string // 上游响应摘录（仅供日志，勿直出客户端）
}

// Error 拼装对外错误串（格式与旧消息串逐字一致；供日志与归类，Status 才是分类依据）。
func (e *UpstreamError) Error() string {
	return fmt.Sprintf("LLM API 返回 %d: %s", e.Status, e.Detail)
}

// llmToday 返回本地日期戳 yyyymmdd（预算跨日归零依据）。
// llmToday 当日日键（yyyymmdd）。
//
// §FIX-20261028-F17：改用**北京时间交易日**（cntime.DayCompactOf）。旧实现取服务器本地
// Year/Month/Day，与仓内其它日键（data.TradingDayDate / cntime）不同源——异地部署
// （如 deploy_seoul 的 KST）会出现"文件名是北京日、计数按本地日重置"的错位。
func llmToday() int64 {
	n, err := strconv.ParseInt(cntime.DayCompactOf(time.Now()), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// rollUsageDay 跨日归零计数（CAS 保证只由翻日者清一次）。
func (c *Client) rollUsageDay() {
	today := llmToday()
	for {
		d := c.usageDay.Load()
		if d == today {
			return
		}
		if c.usageDay.CompareAndSwap(d, today) {
			c.usageCalls.Store(0)
			c.usageTokens.Store(0)
			c.consultCalls.Store(0) // §FIX-7 咨询计数同日归零
		}
	}
}

// preFlight §GAP5.1 预算熔断检查 + 计一次调用。超限返回错误（当日不再发新请求）。
// §FIX-7：错误以 ErrBudgetExceeded 包装，HTTP 层据此回 429。
func (c *Client) preFlight() error {
	c.rollUsageDay()
	if b := c.callBudget.Load(); b > 0 && c.usageCalls.Load() >= b {
		return fmt.Errorf("LLM 日调用预算已用尽(%d 次)，次日自动恢复: %w", b, ErrBudgetExceeded)
	}
	if b := c.tokenBudget.Load(); b > 0 && c.usageTokens.Load() >= b {
		return fmt.Errorf("LLM 日 token 预算已用尽(%d)，次日自动恢复: %w", b, ErrBudgetExceeded)
	}
	c.usageCalls.Add(1)
	if c.usageLedger != nil {
		c.usageLedger.AddCalls(1) // §FIX-20261028-F17：跨 Client 重建/重启都不断账
	}
	return nil
}

// preFlightConsult §FIX-7(20260919) 咨询单独当日预算检查 + 计数（在总预算之外再封顶）。
// 计数落本方法而非调用方：进程内咨询只有 ChatMessagesCtx 一个入口，入口收紧一处即可证明完备。
func (c *Client) preFlightConsult() error {
	c.rollUsageDay()
	if b := c.consultBudget.Load(); b > 0 && c.consultCalls.Load() >= b {
		return fmt.Errorf("咨询日调用预算已用尽(%d 次)，次日自动恢复: %w", b, ErrBudgetExceeded)
	}
	c.consultCalls.Add(1)
	if c.usageLedger != nil {
		c.usageLedger.AddConsult(1) // §FIX-20261028-F17
	}
	return nil
}

// recordUsage 累加单次响应的 token 用量（usage 缺失时按内容长度粗估，防漏计）。
func (c *Client) recordUsage(prompt, completion int64) {
	if prompt <= 0 && completion <= 0 {
		return
	}
	c.rollUsageDay()
	c.usageTokens.Add(prompt + completion)
	if c.usageLedger != nil {
		c.usageLedger.AddTokens(prompt + completion) // §FIX-20261028-F17
	}
}

// UsageStats 当日用量快照（/api/llm-debug 与成本观测消费）。
func (c *Client) UsageStats() map[string]int64 {
	c.rollUsageDay()
	return map[string]int64{
		"day":          c.usageDay.Load(),
		"calls":        c.usageCalls.Load(),
		"tokens":       c.usageTokens.Load(),
		"call_budget":  c.callBudget.Load(),
		"token_budget": c.tokenBudget.Load(),
		// §FIX-7 咨询专属预算观测（设置页/管理端可见缺口）
		"consult_calls":  c.consultCalls.Load(),
		"consult_budget": c.consultBudget.Load(),
	}
}
