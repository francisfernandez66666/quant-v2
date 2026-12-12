// Package goldsignal 黄金业务的独立信号生产层（单文件生产代码）。
//
// 硬约束（§4.1）：只 import 标准库 + golang.org/x/text + internal/{data,llm,cntime,fileutil,assetclass}；
// 严禁 import combat_agent/signalctl/engine/trading/paper/strategies/server/notify。
// 本包只产出结构化 Event，不推送、不下单；推送与撮合由 engine 侧桥接层单向消费。
// English: gold signal producer only — emits DTO events, never pushes or places orders.
package goldsignal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/fileutil"
	"quant-trading-v2/internal/llm"
)

// 交易品种符号：沪金期货主连 nf_AU0，伦敦现货金 hf_XAU。
const (
	SymbolAU0 = "AU0"
	SymbolXAU = "XAU"
)

// 新浪行情地址：两个 symbol 共用一次请求，减少外呼与限流风险。
const sinaQuoteURL = "https://hq.sinajs.cn/list=nf_AU0,hf_XAU"

// 支撑/压力与信号判定的默认参数（§4.3）。
const (
	swingLookback     = 20    // 摆动点回溯日数
	swingEdge         = 2     // 边缘不参与摆动点判定
	nearSupportPct    = 0.005 // 支撑位附近 ±0.5%
	maxBreakPct       = 0.01  // 深破 1% 视为破位
	minRoomToResist   = 0.015 // 距压力位至少 1.5% 空间
	volumeSpikeRatio  = 1.2   // 放量下跌量比阈值
	volumeAvgDays     = 5     // 均量窗口
	technicalStopPct  = 0.02  // 较基准 -2% 技术止损
	confirmWindow     = 5 * time.Minute
	cooldownWindow    = 30 * time.Minute
	macroSigTTL       = 5 * time.Minute // 新闻标题未变时的宏观结论复用上限
	exitPctHigh       = 0.05            // 回撤参与盈利卖出的高点回溯窗口（5 日，天数见下）
	drawbackDays      = 5
	profitTakeDefault = 8.0
)

// Event 黄金信号的结构化产物，只由 engine 桥接层消费。
// ChangePct 保持 *float64：nil 表示无行情，禁止用触发价倒推涨跌。
type Event struct {
	ID        string    `json:"id"`        // 幂等键 gold@<direction>@<YYYYMMDD>
	Direction string    `json:"direction"` // buy / bear / profit / watch
	Code      string    `json:"code"`      // 裸码（如 518880）
	Market    string    `json:"market"`    // SH / SZ
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`       // physical / equity
	Price     float64   `json:"price"`      // ETF 参考价（信号判定不依赖它；buy 事件常为 0，现价由消费侧桥接补）
	ChangePct *float64  `json:"change_pct"` // nil=无行情，禁止倒推
	Level     string    `json:"level"`      // high / medium / low
	Text      string    `json:"text"`       // 提醒文案
	Time      time.Time `json:"time"`
}

// Quote 双源统一行情；ChangePct 基准按品种不同（沪金昨结 / 伦敦金昨收）。
type Quote struct {
	Symbol  string
	Name    string
	Price   float64
	Open    float64
	High    float64
	Low     float64
	PrevRef float64 // 沪金=昨结(index10)，伦敦金=昨收(index1)
	Volume  float64
	OI      float64
	Time    time.Time // 北京时间视图
	Date    string
	Valid   bool
}

// Bar 日K线（支撑/压力位计算的唯一输入）。
type Bar struct {
	Date   string
	Open   float64
	High   float64
	Low    float64
	Close  float64
	Volume float64
}

// Provider 黄金行情源：symbol 为 AU0(沪金) 或 XAU(伦敦金)。
// Daily 返回的 Bars 须按日期升序；不足 20 日时调用方按降级纪律处理。
type Provider interface {
	Quote(ctx context.Context, symbol string) (Quote, error)
	Daily(ctx context.Context, symbol string, n int) ([]Bar, error)
}

// MacroSnapshot 黄金资讯三维结论；未知一律 "未知"/false，不臆造。
// Summary 在流动性冲击/保证金追缴/快慢钱错位场景以 [流动性冲击] 开头。
type MacroSnapshot struct {
	RateStance        string `json:"rate_stance"`         // 加息 / 降息 / 维持 / 未知
	RealRateDirection string `json:"real_rate_direction"` // 上行 / 下行 / 未知（真正的锚）
	USD               string `json:"usd"`                 // 升值 / 贬值 / 未知
	War               bool   `json:"war"`
	WarImpact         string `json:"war_impact"` // risk_on / inflation_drag / unknown
	Regime            string `json:"regime"`     // real_rate / credit / mixed / unknown
	Bias              string `json:"bias"`       // bullish / bearish / neutral
	Summary           string `json:"summary"`
	// NFPSurprise 非农意外程度（§GOLD-NFP）：只由 LLM 从新闻抽取，
	// 经 applyNFPSurprise 折算到 real_rate_direction，绝不直接写 bias。
	NFPSurprise string `json:"nfp_surprise,omitempty"` // 高于预期/低于预期/符合预期/未知
	// DegradedReason §GOLD-BIAS-SPLIT（2026-12-03）：宏观降级的**子因**枚举。
	// 旧实现只给一句"资讯判断暂不可用"，四种完全不同的故障（没配 LLM / 没新闻 /
	// 调用失败 / 解析失败）在屏上是同一张脸，排查只能靠猜。空串=未降级。
	DegradedReason string    `json:"degraded_reason,omitempty"`
	AsOf           time.Time `json:"as_of"`
}

// latestMacro 保存最近一次 MacroJudge 结果，供 consult 层只读引用（engine → goldsignal 单向）。
// §GOLD-LINKAGE：15s 生产 goroutine 写、咨询读，改用 atomic.Value 存值快照消除数据竞争。
var latestMacro atomic.Value

// GoldInstrumentReadout 单一品种（沪金 AU0 / 伦敦金 XAU）的实时读数与方向判断。
// Direction 取 bullish/bearish/neutral；neutral 前端显示「观望」。
// Valid=false 表示本轮无有效行情，前端显示「—」，绝不把缺数画成任何一个方向。
type GoldInstrumentReadout struct {
	Symbol     string  `json:"symbol"`     // AU0(沪金) / XAU(伦敦金)
	Name       string  `json:"name"`       // 品种名（交易所缺省时回落「沪金」「伦敦金」）
	Price      float64 `json:"price"`      // 现价
	PrevRef    float64 `json:"prev_ref"`   // 沪金=昨结 / 伦敦金=昨收
	ChangePct  float64 `json:"change_pct"` // 较基准涨跌幅（%）
	Support    float64 `json:"support"`    // 支撑位（不可用为 0）
	Resistance float64 `json:"resistance"` // 压力位（不可用为 0）
	SRReady    bool    `json:"sr_ready"`   // 支撑/压力位是否可用
	Valid      bool    `json:"valid"`      // 本轮是否有有效行情
	Direction  string  `json:"direction"`  // bullish / bearish / neutral（宏观+技术合成，旧口径）
	// §GOLD-BIAS-SPLIT（2026-12-03）：技术面方向单独一栏，**只做展示、不接任何下单**。
	// 为什么必须拆：Direction 要求宏观 bullish 才可能偏多，宏观一降级多头结构性永不点亮，
	// 用户看到的是"一直观望"，而盘面其实在涨。拆开之后"技术偏多 / 宏观观望"能同时被看见。
	TechDirection  string `json:"tech_direction,omitempty"`  // bullish/bearish/neutral（纯技术）
	TechReason     string `json:"tech_reason,omitempty"`     // above_ref_room/broke_support/drop_2pct/none
	MacroDirection string `json:"macro_direction,omitempty"` // 宏观那一栏的显式副本
}

// GoldReadout 首页黄金判断条的整体快照：宏观结论 + 双源读数 + 各品种方向。
type GoldReadout struct {
	AsOf        string                `json:"as_of"`        // 判断时刻（北京时间 RFC3339）
	BeijingTime string                `json:"beijing_time"` // 判断时刻（北京时间 YYYY-MM-DD HH:mm:ss）
	Macro       MacroSnapshot         `json:"macro"`
	AU0         GoldInstrumentReadout `json:"au0"`
	XAU         GoldInstrumentReadout `json:"xau"`
}

// latestReadout 保存最近一轮 RunOnce 的判断，供首页只读接口取值。
// 与 latestMacro 分开存放：咨询侧只读宏观，判断条多带双源行情与方向，互不污染。
var latestReadout atomic.Value

// init 给原子快照写入全未知降级值，保证首读不会拿到 nil。
func init() {
	latestMacro.Store(MacroSnapshot{
		RateStance: "未知", RealRateDirection: "未知", USD: "未知",
		WarImpact: "unknown", Regime: "unknown", Bias: "neutral",
		NFPSurprise: "未知",
		Summary:     "资讯判断暂不可用", AsOf: time.Now(),
	})
	latestReadout.Store(GoldReadout{})
}

// LatestMacro 返回最近一次宏观结论的只读快照（值拷贝）。
func LatestMacro() MacroSnapshot {
	v := latestMacro.Load()
	if v == nil {
		return MacroSnapshot{}
	}
	return v.(MacroSnapshot)
}

// setLatestMacro 原子换装宏观快照（唯一写入口）。
func setLatestMacro(m MacroSnapshot) { latestMacro.Store(m) }

// LatestReadout 返回最近一轮黄金判断的只读快照（值拷贝）。
func LatestReadout() GoldReadout {
	v := latestReadout.Load()
	if v == nil {
		return GoldReadout{}
	}
	return v.(GoldReadout)
}

// setLatestReadout 原子换装最近判断（唯一写入口）。
func setLatestReadout(g GoldReadout) { latestReadout.Store(g) }

// InstrumentBias 给单一品种一个方向判断，复用 goldsignal 既有口径：
//   - bearish：宏观长期看空 / 跌破支撑位(≤支撑×0.99) / 较昨结(昨收) ≤ -2%；
//   - bullish：宏观看多 且 现价高于昨结(昨收) 且 支撑/压力位可用 且 距压力位 ≥1.5% 空间；
//   - 其余 neutral（观望），不臆造方向。
//
// English: per-instrument directional readout reusing the macro bias and the same
// support/resistance thresholds as the trade signal; no data or no SR degrades to neutral.
func InstrumentBias(q Quote, sr SupportResistance, macro MacroSnapshot) string {
	// 无有效行情：中性（前端画「—」，不冒充任一方向）。
	if !q.Valid || q.Price <= 0 {
		return "neutral"
	}
	// 看空优先：宏观长期看空是最强方向，技术破位次之。
	if macro.Bias == "bearish" {
		return "bearish"
	}
	if sr.OK && q.Price <= sr.Support*(1-maxBreakPct) {
		return "bearish"
	}
	if q.PrevRef > 0 && q.Price/q.PrevRef-1 <= -technicalStopPct {
		return "bearish"
	}
	// 看多：宏观看多 + 站上基准价 + 支撑/压力位可用 + 距压力位仍有空间（不追高）。
	if macro.Bias == "bullish" && q.PrevRef > 0 && q.Price > q.PrevRef &&
		sr.OK && HasRoomToResistance(q.Price, sr.Resistance) {
		return "bullish"
	}
	return "neutral"
}

// TechnicalDirection 纯技术面方向（**不看宏观**）：破位/-2% 偏空；站上基准且距压力够 偏多。
// 与 InstrumentBias 刻意分开：后者是"能不能买"的判断条（要求宏观点头），这里是"盘面长什么样"。
// 两个结论都展示，但只有 InstrumentBias/buySignal 参与任何交易判定。
// English: technical-only direction for display; never feeds any trading decision.
func TechnicalDirection(q Quote, sr SupportResistance) (string, string) {
	if !q.Valid || q.Price <= 0 {
		return "neutral", "none"
	}
	if sr.OK && q.Price <= sr.Support*(1-maxBreakPct) {
		return "bearish", "broke_support"
	}
	if q.PrevRef > 0 && q.Price/q.PrevRef-1 <= -technicalStopPct {
		return "bearish", "drop_2pct"
	}
	if q.PrevRef > 0 && q.Price > q.PrevRef && sr.OK && HasRoomToResistance(q.Price, sr.Resistance) {
		return "bullish", "above_ref_room"
	}
	return "neutral", "none"
}

// buildInstrument 把单品种行情与支撑/压力位折成首页读数（名称缺省回落中文品种名）。
func buildInstrument(q Quote, sr SupportResistance, macro MacroSnapshot) GoldInstrumentReadout {
	name := q.Name
	if name == "" {
		if q.Symbol == SymbolAU0 {
			name = "沪金"
		} else if q.Symbol == SymbolXAU {
			name = "伦敦金"
		}
	}
	out := GoldInstrumentReadout{
		Symbol: q.Symbol, Name: name, Price: q.Price, PrevRef: q.PrevRef,
		Support: sr.Support, Resistance: sr.Resistance, SRReady: sr.OK,
		Valid: q.Valid && q.Price > 0,
	}
	if out.Valid && q.PrevRef > 0 {
		out.ChangePct = (q.Price/q.PrevRef - 1) * 100
	}
	out.Direction = InstrumentBias(q, sr, macro)
	out.TechDirection, out.TechReason = TechnicalDirection(q, sr)
	out.MacroDirection = macro.Bias
	return out
}

// storeReadout 组装并原子换装本轮判断快照；now 必须是北京时间（RunOnce 内 cntime.Now()）。
func (r *Runner) storeReadout(now time.Time, macro MacroSnapshot, au, xau Quote,
	srAU, srXAU SupportResistance) {
	setLatestReadout(GoldReadout{
		AsOf:        now.Format(time.RFC3339),
		BeijingTime: now.Format("2006-01-02 15:04:05"),
		Macro:       macro,
		AU0:         buildInstrument(au, srAU, macro),
		XAU:         buildInstrument(xau, srXAU, macro),
	})
}

// SinaFuturesProvider 默认 provider：新浪财经的期货/外盘行情，两个 symbol 一次 HTTP 取回。
// 用注入的 HTTPClient 便于测试替换（不承诺上游稳定）。
type SinaFuturesProvider struct {
	HTTPClient *http.Client

	// 日K缓存（按 symbol 分键）。上游忽略 n 参数、每次回全历史（沪金约 500KB），
	// 而日K一天只变一次；15s 轮询若每次都拉全量，单源约 3GB/天。见 dailyCacheTTL。
	mu    sync.Mutex
	cache map[string]dailyCacheEntry
}

// dailyCacheTTL 日K缓存有效期：日线一天只变一次，10 分钟足够新鲜且把外呼降两个数量级。
const dailyCacheTTL = 10 * time.Minute

// dailyCacheEntry 单个 symbol 的日K缓存条目。
type dailyCacheEntry struct {
	bars []Bar
	at   time.Time
}

// cachedDaily 读缓存；未命中或已过期返回 false。
func (p *SinaFuturesProvider) cachedDaily(symbol string) ([]Bar, bool) {
	// §ADAPTIVE-THROTTLE：日K腿健康时缩短缓存，被限流时拉长（未观测过该 scope 时恒为 10 分钟）。
	ttl := data.Throttle().TTL("sina:futures", dailyCacheTTL, 2*dailyCacheTTL, 3*dailyCacheTTL)
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.cache[symbol]
	if !ok || time.Since(e.at) >= ttl {
		return nil, false
	}
	return e.bars, true
}

// storeDaily 写缓存；空结果不缓存（上游抖动不该把"没有日K"固化 10 分钟）。
func (p *SinaFuturesProvider) storeDaily(symbol string, bars []Bar) {
	if len(bars) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cache == nil {
		p.cache = make(map[string]dailyCacheEntry)
	}
	p.cache[symbol] = dailyCacheEntry{bars: bars, at: time.Now()}
}

// defaultHTTPClient 返回行情请求的默认 client：独立实例 + 10s 超时
// （同 data.NewMarketAPI / data.NewTHSClient 口径）。抽成函数是为了让"默认超时"
// 有唯一真源，并让 §275 ④ 的行为腿能直接断言它，而不是靠正则搜字面量。
func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}

// sinaFuturesScope 新浪期货/外盘腿的 registry scope（方案 §3.2 命名 scope 表：`sina:futures`）。
// 日K缓存（`dailyCacheTTL`）与报价轮询打的是同一个上游主机，因此共用一格健康状态。
const sinaFuturesScope = "sina:futures"

// observeSinaFutures 把一次真实 HTTP 的成败喂进节流表。
//
// 只由 `Quote` 调用，**刻意不由 `Daily` 调用**：`Daily` 有 10 分钟缓存，缓存命中根本没有
// 打到上游，把它记成"健康"会让 okStreak 靠缓存刷满、Fast 档凭空出现。`Quote` 是 15s 轮询的
// 无缓存腿，它的成败才是这个上游的真实信号。
func observeSinaFutures(err error) {
	if err != nil {
		data.Throttle().Observe(sinaFuturesScope, data.Outcome{Fail: true})
		return
	}
	data.Throttle().Observe(sinaFuturesScope, data.Outcome{OK: true})
}

// Quote 实现 Provider：一次请求取 nf_AU0 + hf_XAU 两行，按 symbol 返回对应 Quote。
// 具名返回 + defer 观测：这条腿有 6 个错误出口，逐个加 Observe 迟早漏一个
// （漏掉的出口会被读成"健康"，与 §338 ⑤「观测点紧贴成败判定」反向）。
func (p *SinaFuturesProvider) Quote(ctx context.Context, symbol string) (q Quote, err error) {
	defer func() { observeSinaFutures(err) }()
	client := p.HTTPClient
	if client == nil {
		// §GOLD-LINKAGE 数据源口径：独立 client + 10s 超时（同 data.NewMarketAPI/NewTHSClient），
		// 不用无超时的 http.DefaultClient，避免上游挂起卡死 15s 轮询 goroutine。
		client = defaultHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sinaQuoteURL, nil)
	if err != nil {
		return Quote{}, err
	}
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	// §ADAPTIVE-THROTTLE §3.6.4：这条腿没有共享 limiter（独立 client + 15s 轮询），
	// 所以"降速"只能靠 per-scope 节拍桶落地——Normal/Fast 档它是空操作（不建桶、不加延迟），
	// 只有进过 Slow/Floor 才会真的等待。刻意只挂在 Quote（无缓存腿）：Daily 命中缓存时根本没打上游。
	data.PaceScope(sinaFuturesScope)
	resp, err := client.Do(req)
	if err != nil {
		return Quote{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Quote{}, err
	}
	// GB18030 解码：新浪财经页面用 GBK/GB18030，UTF-8 直读会乱码名称与日期。
	utf, _, err := transform.String(simplifiedchinese.GB18030.NewDecoder(), string(body))
	if err != nil {
		return Quote{}, err
	}
	quotes, err := parseSinaQuotes(utf)
	if err != nil {
		return Quote{}, err
	}
	q, ok := quotes[symbol]
	if !ok {
		return Quote{}, fmt.Errorf("行情源未返回 %s", symbol)
	}
	return q, nil
}

// Daily 实现 Provider：按 symbol 取近 n 日日K。新浪期货/外盘日K接口与股票接口不同，
// 上游不稳定时返回错误，由调用方按 §4.3 降级为"观察"，不伪造日K。
func (p *SinaFuturesProvider) Daily(ctx context.Context, symbol string, n int) ([]Bar, error) {
	if bars, ok := p.cachedDaily(symbol); ok {
		return bars, nil
	}
	client := p.HTTPClient
	if client == nil {
		// §GOLD-LINKAGE 数据源口径：独立 client + 10s 超时（同 data.NewMarketAPI/NewTHSClient），
		// 不用无超时的 http.DefaultClient，避免上游挂起卡死 15s 轮询 goroutine。
		client = defaultHTTPClient()
	}
	url := sinaDailyURL(symbol, n)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// 两个请求头按浏览器口径写全：新浪该接口缺 Referer 时回 200 + 空体（不是 403），
	// 只会在下游表现为"日K不可用"，所以在请求边界一次补齐，避免再靠读数反推。
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// 解析双形状（对象数组为主、二维数组为旧形状）：失败即返回错误由调用方降级为"观察"；
	// 只有解析成功才写缓存，空结果不落缓存（上游抖动不该把"没有日K"固化 10 分钟）。
	bars, err := parseSinaDaily(string(body))
	if err != nil {
		return nil, err
	}
	p.storeDaily(symbol, bars)
	return bars, nil
}

// sinaDailyURL 拼沪金期货/伦敦金外盘的日K接口地址。
// 上游存在两种形状（对象数组为主，二维数组为旧形状），解析见 parseSinaDaily。
// 注意：现网实测 n 参数被忽略，响应始终是完整历史（沪金约 500KB），缓存见 dailyCacheTTL。
func sinaDailyURL(symbol string, n int) string {
	if n <= 0 {
		n = swingLookback
	}
	if symbol == SymbolAU0 {
		return fmt.Sprintf("https://stock2.finance.sina.com.cn/futures/api/jsonp.php/var%%20_AU0=/InnerFuturesNewService.getDailyKLine?symbol=AU0&n=%d", n)
	}
	return fmt.Sprintf("https://stock2.finance.sina.com.cn/futures/api/jsonp.php/var%%20_XAU=/GlobalFuturesService.getGlobalFuturesDailyKLine?symbol=XAU&n=%d", n)
}

// parseSinaQuotes 解析一次新浪响应里的两行行情。
// 沪金字段：0名称 1时间 2今开 3高 4低 8最新 10昨结 13持仓 14成交 15交易所 17日期。
// 伦敦金字段：0最新 1昨收 2今开 3高 4低 5买价 6时间(UTC+0) 7买一 8卖一 9成交 12日期 13名称。
func parseSinaQuotes(body string) (map[string]Quote, error) {
	out := map[string]Quote{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "hq_str_") {
			continue
		}
		// 形如 var hq_str_nf_AU0="字段,..."; 取等号与引号之间。
		eq := strings.IndexByte(line, '=')
		q1 := strings.IndexByte(line, '"')
		q2 := strings.LastIndexByte(line, '"')
		if eq < 0 || q1 < 0 || q2 <= q1 {
			continue
		}
		key := line[len("var hq_str_"):eq]
		key = strings.TrimSpace(key)
		fields := strings.Split(line[q1+1:q2], ",")
		switch key {
		case "nf_AU0":
			if len(fields) < 18 {
				continue
			}
			price := parseF(fields[8])
			prev := parseF(fields[10])
			if price <= 0 || prev <= 0 {
				continue
			}
			out[SymbolAU0] = Quote{
				Symbol: SymbolAU0, Name: fields[0], Price: price,
				Open: parseF(fields[2]), High: parseF(fields[3]), Low: parseF(fields[4]),
				PrevRef: prev, Volume: parseF(fields[14]), OI: parseF(fields[13]),
				Time: cntime.Now(), Date: fields[17], Valid: true,
			}
		case "hf_XAU":
			if len(fields) < 14 {
				continue
			}
			price := parseF(fields[0])
			prev := parseF(fields[1])
			if price <= 0 || prev <= 0 {
				continue
			}
			// 伦敦金时间字段是 UTC+0，转北京时间后再判交易窗口，绝不当本地时间用。
			utc, err := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(fields[12])+" "+strings.TrimSpace(fields[6]))
			if err != nil {
				utc = time.Now().UTC()
			}
			out[SymbolXAU] = Quote{
				Symbol: SymbolXAU, Name: fields[13], Price: price,
				Open: parseF(fields[2]), High: parseF(fields[3]), Low: parseF(fields[4]),
				PrevRef: prev, Volume: parseF(fields[9]),
				Time: cntime.In(utc), Date: fields[12], Valid: true,
			}
		}
	}
	return out, nil
}

// parseF 容错解析 float：空串/坏值返回 0，不臆造行情。
func parseF(s string) float64 {
	v, _ := strParseFloat(strings.TrimSpace(s))
	return v
}

// strParseFloat 空串直接报错，避免 strconv 的 "0,error" 被当成有效行情。
func strParseFloat(s string) (float64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	return strconv.ParseFloat(s, 64)
}

// parseSinaDaily 解析 JSONP 日K。上游存在两种形状，都必须兼容：
//
//  1. 对象数组（现网主形状）：
//     沪金   [{"d":"2026-11-27","o":"766.94","h":"788.50","l":"764.10","c":"785.84","v":"341976"},...]
//     伦敦金 [{"date":"2026-11-30","open":"3654.39","high":"3704.27","low":"3649.36","close":"3673.23","volume":"0"},...]
//  2. 二维数组（旧形状，保留兼容）：
//     [["2026-11-20","478","480","476","479","12345"],...]（日期/开/高/低/收/量）
//
// 2026-11-30 发版验收教训：本解析器曾只认二维数组，而现网两个接口都返回对象数组
// ⇒ bars 恒空 ⇒ 支撑/压力恒不可用 ⇒ 买入信号结构性永不触发，且整条链一声不响。
// 单测夹具当时是自编的二维数组，所以测试一直绿。坏行跳过，绝不伪造 0。
func parseSinaDaily(body string) ([]Bar, error) {
	// 去掉 JSONP 包装：取第一个 '[' 到最后一个 ']'。
	start := strings.IndexByte(body, '[')
	end := strings.LastIndexByte(body, ']')
	if start < 0 || end <= start {
		return nil, fmt.Errorf("日K响应无数组")
	}
	var rows []json.RawMessage
	if err := json.Unmarshal([]byte(body[start:end+1]), &rows); err != nil {
		return nil, err
	}
	bars := make([]Bar, 0, len(rows))
	for _, row := range rows {
		row = bytes.TrimSpace(row)
		if len(row) == 0 {
			continue
		}
		var (
			bar Bar
			ok  bool
		)
		switch row[0] {
		case '{':
			bar, ok = parseDailyObject(row)
		case '[':
			bar, ok = parseDailyArray(row)
		}
		if ok {
			bars = append(bars, bar)
		}
	}
	return bars, nil
}

// parseDailyObject 解析对象形态的日K行。两套键名并存：
// 沪金 d/o/h/l/c/v，伦敦金 date/open/high/low/close/volume。
func parseDailyObject(row []byte) (Bar, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(row, &obj); err != nil {
		return Bar{}, false
	}
	pick := func(keys ...string) (json.RawMessage, bool) {
		for _, k := range keys {
			if v, ok := obj[k]; ok {
				return v, true
			}
		}
		return nil, false
	}
	dateRaw, ok := pick("d", "date")
	if !ok {
		return Bar{}, false
	}
	date, ok := rawJSONString(dateRaw)
	if !ok {
		return Bar{}, false
	}
	val := func(keys ...string) (float64, bool) {
		raw, ok := pick(keys...)
		if !ok {
			return 0, false
		}
		return rawJSONFloat(raw)
	}
	open, ok1 := val("o", "open")
	high, ok2 := val("h", "high")
	low, ok3 := val("l", "low")
	closePx, ok4 := val("c", "close")
	volume, ok5 := val("v", "volume")
	if !(ok1 && ok2 && ok3 && ok4 && ok5) {
		return Bar{}, false
	}
	return Bar{Date: date, Open: open, High: high, Low: low, Close: closePx, Volume: volume}, true
}

// parseDailyArray 解析二维数组形态的日K行：[日期,开,高,低,收,量,...]，只取前六列。
func parseDailyArray(row []byte) (Bar, bool) {
	var cols []json.RawMessage
	if err := json.Unmarshal(row, &cols); err != nil || len(cols) < 6 {
		return Bar{}, false
	}
	date, ok := rawJSONString(cols[0])
	if !ok {
		return Bar{}, false
	}
	var vals [5]float64
	for i := 0; i < 5; i++ {
		f, ok := rawJSONFloat(cols[i+1])
		if !ok {
			return Bar{}, false
		}
		vals[i] = f
	}
	return Bar{
		Date: date, Open: vals[0], High: vals[1], Low: vals[2],
		Close: vals[3], Volume: vals[4],
	}, true
}

// rawJSONString 取 JSON 字符串值（空串视为无值）。
func rawJSONString(raw json.RawMessage) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	s = strings.TrimSpace(s)
	return s, s != ""
}

// rawJSONFloat 兼容上游数字有时是 JSON 字符串（"478"）、有时是数字两种形态。
// 空串/非法串一律判无效，不把"没读数"折成 0。
func rawJSONFloat(raw json.RawMessage) (float64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	f, err := strParseFloat(s)
	if err != nil {
		return 0, false
	}
	return f, true
}

// SupportResistance 支撑位/压力位计算结果。
type SupportResistance struct {
	Support    float64 // 最接近现价且低于现价的摆动低点
	Resistance float64 // 最接近现价且高于现价的摆动高点
	OK         bool    // 是否算出两档（日K不足或单边无候选时 false）
}

// CalcSupportResistance 用近 20 日日K算摆动支撑/压力位（§4.3）。
// 摆动低点：第 i 日 low 低于前后各 2 日的 low；摆动高点对称取 high。
// 无候选时退化取窗口内最低 low / 最高 high；两源各自调用，不混用跨市场数据。
func CalcSupportResistance(bars []Bar, price float64) SupportResistance {
	if price <= 0 || len(bars) < swingEdge*2+1 {
		return SupportResistance{}
	}
	// 只取最近 swingLookback 日，避免陈旧摆动点干扰。
	if len(bars) > swingLookback {
		bars = bars[len(bars)-swingLookback:]
	}
	var lows, highs []float64
	for i := swingEdge; i < len(bars)-swingEdge; i++ {
		isLow, isHigh := true, true
		for j := i - swingEdge; j <= i+swingEdge; j++ {
			if j == i {
				continue
			}
			if bars[i].Low >= bars[j].Low {
				isLow = false
			}
			if bars[i].High <= bars[j].High {
				isHigh = false
			}
		}
		if isLow {
			lows = append(lows, bars[i].Low)
		}
		if isHigh {
			highs = append(highs, bars[i].High)
		}
	}
	// 退化路径：某侧无摆动点则取窗口极值。
	if len(lows) == 0 {
		min := math.Inf(1)
		for _, b := range bars {
			if b.Low < min {
				min = b.Low
			}
		}
		if !math.IsInf(min, 1) {
			lows = append(lows, min)
		}
	}
	if len(highs) == 0 {
		max := math.Inf(-1)
		for _, b := range bars {
			if b.High > max {
				max = b.High
			}
		}
		if !math.IsInf(max, -1) {
			highs = append(highs, max)
		}
	}
	// 选取：支撑=低于现价中最大的，压力=高于现价中最小的。
	support, resistance := 0.0, 0.0
	for _, v := range lows {
		if v < price && v > support {
			support = v
		}
	}
	for _, v := range highs {
		if v > price && (resistance == 0 || v < resistance) {
			resistance = v
		}
	}
	return SupportResistance{Support: support, Resistance: resistance, OK: support > 0 && resistance > 0}
}

// NearSupport 判定现价是否落在支撑位附近且未深破（±0.5%、深破 1% 不发）。
func NearSupport(price, support float64) bool {
	if support <= 0 || price <= 0 {
		return false
	}
	if math.Abs(price-support)/support > nearSupportPct {
		return false
	}
	return price >= support*(1-maxBreakPct)
}

// HasRoomToResistance 判定距压力位是否有足够空间（≥1.5%）。
func HasRoomToResistance(price, resistance float64) bool {
	if resistance <= 0 || price <= 0 {
		return false
	}
	return resistance/price-1 >= minRoomToResist
}

// VolumeSelloff 沪金放量下跌判定：量≥5日均量×1.2 且 现价<昨结。
// 报告指出保证金追缴下黄金被优先抛售，支撑位附近的放量下跌是危险信号而非买点。
// 伦敦金成交量常为 0，调用方只对沪金生效。
func VolumeSelloff(q Quote, bars []Bar) bool {
	if q.Symbol != SymbolAU0 || q.Price >= q.PrevRef || len(bars) < volumeAvgDays {
		return false
	}
	start := len(bars) - volumeAvgDays
	sum := 0.0
	for _, b := range bars[start:] {
		sum += b.Volume
	}
	avg := sum / volumeAvgDays
	return avg > 0 && q.Volume >= avg*volumeSpikeRatio
}

// dataDir 取黄金数据目录：QUANT_DATA_DIR 优先，未设则用用户主目录（与主程序口径一致）。
func dataDir() string {
	if v := os.Getenv("QUANT_DATA_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".quant-trading-v2")
}

// goldMacroSystemPrompt 宏观三维抽取 prompt：LLM 只做字段抽取，不做自由发挥。
// 规则来自 §5.3 + 2020–2026 联网复盘（§5.2/§5.5）：实际利率是锚、美元看短期弹性、
// 战争不直接看多、Regime 按当期主导权赋值（不可按年份硬编码）。
const goldMacroSystemPrompt = `你是黄金宏观分析的结构化抽取器，只输出 JSON，不要解释。
字段：rate_stance(加息/降息/维持/未知)、real_rate_direction(上行/下行/未知，指10年期TIPS实际利率方向)、
usd(升值/贬值/未知)、war(true/false，是否有国家战争或重大军事冲突)、
war_impact(risk_on/inflation_drag/unknown)、regime(real_rate/credit/mixed/unknown)、
summary(简短结论)、bias(bullish/bearish/neutral)、
nfp_surprise(高于预期/低于预期/符合预期/未知，指美国非农就业数据的意外程度)。

硬规则：
1. rate_stance 只是政策标签，不能单独决定方向；真正的锚是 real_rate_direction。
2. war=true 绝不能直接推出 bullish：若实际利率上行，war_impact=inflation_drag
   （油价→通胀→加息→实际利率上行压制黄金），bias 不得调高；若实际利率下行才是 risk_on；
   若实际利率未知，war_impact=unknown 且 bias=neutral。
3. regime 按当期主导权赋值：央行购金/美元信用主导=credit，实际利率主导=real_rate，
   无法判断=mixed 或 unknown；不得按年份硬编码。
4. credit 下即使实际利率上行也可以不跌；usd=升值 时 bias=neutral。
5. 出现流动性冲击、保证金追缴、央行慢钱与ETF快钱节奏错位时，summary 必须以 [流动性冲击] 开头。
6. 任何字段无法从新闻确认，一律填"未知"/false/unknown，不得臆造方向。
7. nfp_surprise 只许通过降息预期折算成 real_rate_direction：高于预期→就业强→降息预期降温→实际利率偏上行；低于预期→就业弱→降息预期升温→实际利率偏下行；不得直接写 bias；新闻未提及填"未知"。`

// JudgeMacro 从新闻文本经 LLM 抽取 MacroSnapshot；LLM 不可用时全未知降级（§5.4）。
// llmClient 为 nil 时不 panic，直接返回降级快照；原批次留队重试由调用方负责。
func JudgeMacro(ctx context.Context, llmClient *llm.Client, news []data.NewsItem) MacroSnapshot {
	now := cntime.Now()
	degraded := MacroSnapshot{
		RateStance: "未知", RealRateDirection: "未知", USD: "未知",
		WarImpact: "unknown", Regime: "unknown", Bias: "neutral",
		NFPSurprise: "未知",
		Summary:     "资讯判断暂不可用", AsOf: now, DegradedReason: "llm_nil",
	}
	if llmClient == nil {
		return degraded
	}
	if len(news) == 0 {
		degraded.DegradedReason = "news_empty"
		return degraded
	}
	// 组装新闻摘要：只取标题与正文前 120 字，控制 token。
	var sb strings.Builder
	for i, n := range news {
		if i >= 20 {
			break
		}
		sb.WriteString(fmt.Sprintf("%d. %s %s\n", i+1, n.Title, truncate(n.Content, 120)))
	}
	msgs := []llm.Message{
		{Role: "system", Content: goldMacroSystemPrompt},
		{Role: "user", Content: "新闻列表：\n" + sb.String()},
	}
	raw, err := llmClient.ChatMessagesCtx(ctx, msgs)
	if err != nil {
		degraded.DegradedReason = "chat_error"
		return degraded
	}
	var got MacroSnapshot
	if err := json.Unmarshal([]byte(extractJSON(raw)), &got); err != nil {
		degraded.DegradedReason = "json_error"
		return degraded
	}
	return NormalizeMacro(got, now)
}

// extractJSON 从 LLM 可能带的代码块/前后缀里截出第一个完整 JSON 对象。
func extractJSON(raw string) string {
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start < 0 || end <= start {
		return ""
	}
	return raw[start : end+1]
}

// truncate 按 rune 截断，避免中文被切半个字符。
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// NormalizeMacro 把越界枚举统一归未知，并重算 Bias / WarImpact（§5.4）。
// 这是所有宏观结论的唯一收口：LLM 输出、缓存回放都必须过这一层。
func NormalizeMacro(in MacroSnapshot, now time.Time) MacroSnapshot {
	out := in
	out.AsOf = now
	// 枚举归一：越界一律未知。
	if !oneOf(out.RateStance, "加息", "降息", "维持", "未知") {
		out.RateStance = "未知"
	}
	if !oneOf(out.RealRateDirection, "上行", "下行", "未知") {
		out.RealRateDirection = "未知"
	}
	if !oneOf(out.USD, "升值", "贬值", "未知") {
		out.USD = "未知"
	}
	if !oneOf(out.WarImpact, "risk_on", "inflation_drag", "unknown") {
		out.WarImpact = "unknown"
	}
	if !oneOf(out.Regime, "real_rate", "credit", "mixed", "unknown") {
		out.Regime = "unknown"
	}
	if !oneOf(out.Bias, "bullish", "bearish", "neutral") {
		out.Bias = "neutral"
	}
	// §GOLD-NFP：非农意外越界一律归未知，防止 LLM 自由发挥的字符串污染折算链。
	if !oneOf(out.NFPSurprise, "高于预期", "低于预期", "符合预期", "未知") {
		out.NFPSurprise = "未知"
	}
	// WarImpact 硬规则：方向未知时必须 unknown，不得默认按避险看多。
	if out.War {
		switch {
		case out.RealRateDirection == "上行":
			out.WarImpact = "inflation_drag"
		case out.RealRateDirection == "下行":
			out.WarImpact = "risk_on"
		default:
			out.WarImpact = "unknown"
			out.Bias = "neutral"
		}
	} else {
		out.WarImpact = "unknown"
	}
	// Bias 由 Regime + 实际利率方向 + 美元重新判定（§5.3 规则表），不让 LLM 自由发挥。
	// §GOLD-NFP：非农只在关键字段"未知"时兜底补填，必须在 decideBias 之前调用。
	out = applyNFPSurprise(out)
	out.Bias = decideBias(out)
	return out
}

// applyNFPSurprise 把非农意外折算为实际利率方向；仅在 real_rate_direction 为"未知"时兜底。
// 非农不进 decideBias——这是"间接影响"的关键：它只改中间变量，不改方向规则。
// 幂等：同一快照连续走两遍不会重复改方向（首遍已把"未知"替换掉）。
func applyNFPSurprise(m MacroSnapshot) MacroSnapshot {
	if m.NFPSurprise == "高于预期" && m.RealRateDirection == "未知" {
		m.RealRateDirection = "上行"
	}
	if m.NFPSurprise == "低于预期" && m.RealRateDirection == "未知" {
		m.RealRateDirection = "下行"
	}
	return m
}

// oneOf 判断字符串是否在允许集合内。
func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// decideBias 按 §5.3 Bias 规则表逐行判定，返回唯一方向。
// 关键：real_rate 下"上行"或"升值"即 bearish；credit 下"贬值"即使利率上行也 bullish。
func decideBias(m MacroSnapshot) string {
	// 战争反向链优先：油价→通胀→加息压制黄金，bias 不上调。
	if m.War && m.WarImpact == "inflation_drag" {
		return "bearish"
	}
	switch m.Regime {
	case "real_rate":
		if m.RealRateDirection == "下行" && m.USD == "贬值" {
			return "bullish"
		}
		if m.RealRateDirection == "上行" || m.USD == "升值" {
			return "bearish"
		}
	case "credit":
		if m.USD == "贬值" {
			return "bullish"
		}
		if m.USD == "升值" {
			return "neutral"
		}
	}
	// mixed / unknown 或关键字段未知：不给方向，交给双源价量。
	return "neutral"
}

// LongBearish 长期看空信号判定（§4.3）：方向以 Bias 为准，加息叙事只做文案与等级。
// 不得仅凭 rate_stance=加息 触发看跌——2024 加息预期下金价仍涨 27.4%。
func LongBearish(m MacroSnapshot, fomcHikes int) (bool, string) {
	if m.Bias != "bearish" {
		return false, ""
	}
	// "一直加息"叙事：实际利率上行 + 加息标签，或最近 3 次 FOMC 连续加息，或三维同向压制。
	if m.RateStance == "加息" && m.RealRateDirection == "上行" {
		return true, "加息且实际利率上行"
	}
	if fomcHikes >= 3 {
		return true, "最近3次FOMC连续加息"
	}
	if m.Regime == "real_rate" && m.USD == "升值" {
		return true, "实际利率主导且美元升值"
	}
	// Bias=bearish 但叙事不足：仍成立，文案用综合判断兜底。
	return true, "宏观综合偏空"
}

// WarBuyBlocked 判定战争分档是否禁止买入（§4.3，优先于宏观闸门）。
// 参数 warDays 为首次 War=true 后的交易日数，-1 表示无战争信号。
// 返回 (是否禁止, 是否仅观察)。
func WarBuyBlocked(m MacroSnapshot, warDays int) (bool, bool) {
	if !m.War {
		return false, false
	}
	// 全程：inflation_drag 一律不发买入。
	if m.WarImpact == "inflation_drag" {
		return true, false
	}
	// 冲突首 5 个交易日：只观察不追涨（统计上一周偏空）。
	if warDays >= 0 && warDays <= 5 {
		return false, true
	}
	// 第 6–25 个交易日：仅 bullish 可发，neutral 降级观察。
	if warDays > 5 && warDays <= 25 && m.Bias != "bullish" {
		return false, true
	}
	// >25 日回归常规：由宏观闸门 Bias != bearish 决定。
	return false, false
}

// LiquiditySummary 按 §5.3 文案规则标注流动性冲击；返回是否命中前缀。
func LiquiditySummary(summary string) bool {
	return strings.HasPrefix(strings.TrimSpace(summary), "[流动性冲击]")
}

// Runner 黄金信号的生产调度器：只读双源行情 + 宏观 + 账户快照，产出 Event。
// 不持有 engine/paper 引用，不推送、不下单；由 engine 侧桥接层单向消费。
type Runner struct {
	provider  Provider
	llmClient *llm.Client
	market    *data.MarketAPI
	// QuoteFn 可选：由 engine 桥接层注入 snapshotQuotes()，只读取 ETF 快照价。
	// 这是唯一从外部拿价的通道，不引入 engine 包依赖（函数签名只用 data.StockInfo）。
	QuoteFn       func() map[string]*data.StockInfo
	dataDir       string
	newsCache     *newsCache           // 黄金专属财联社缓存，不动 data 层
	macroSig      string               // 新闻标题签名，未变则跳过 LLM
	macroAt       time.Time            // 上次宏观判定时刻
	cooldown      map[string]time.Time // key = code+direction，保存最近发出时间
	firstWarDay   string               // 首次 War=true 的交易日 YYYYMMDD（按交易日分档）
	stateDay      string               // 上次状态日切（北京自然日，与事件日志同尺度）
	firstBuy      time.Time            // 首次满足买入判据的时间，供 5 分钟确认窗
	firstBear     time.Time            // 首次满足宏观看空的时间，供 5 分钟确认窗
	fomcHikes     int                  // 最近连续加息次数（由资讯抽取，取不到为 0）
	takeProfitPct float64              // 盈利卖出阈值，默认 8.0
	// barsLogAt 日K读数节流（按 symbol）。只服务"日K不可用/就绪"日志，不参与任何判定。
	barsLogAt map[string]time.Time
}

// SetQuoteFn 注入 ETF 快照价读取函数（engine 桥接层调用，签名不含 engine 类型）。
func (r *Runner) SetQuoteFn(fn func() map[string]*data.StockInfo) { r.QuoteFn = fn }

// SetTakeProfitPct 覆盖盈利卖出阈值；非正值忽略（防老配置缺字段时归零）。
func (r *Runner) SetTakeProfitPct(pct float64) {
	if pct > 0 {
		r.takeProfitPct = pct
	}
}

// TakeProfitPct 返回当前生效的盈利卖出阈值（只读）。
// 供配置热更的行为腿与运维读数使用；判定逻辑仍只读 r.takeProfitPct。
func (r *Runner) TakeProfitPct() float64 { return r.takeProfitPct }

// NewRunner 构造 Runner；llmClient / market 可为 nil（对应能力降级）。
func NewRunner(provider Provider, llmClient *llm.Client, market *data.MarketAPI, dir string) *Runner {
	if provider == nil {
		provider = &SinaFuturesProvider{}
	}
	if dir == "" {
		dir = dataDir()
	}
	r := &Runner{
		provider: provider, llmClient: llmClient, market: market,
		dataDir: dir, cooldown: map[string]time.Time{},
		newsCache:     newNewsCache(market),
		takeProfitPct: profitTakeDefault,
	}
	r.loadState()
	return r
}

// RunOnce 执行一轮：取双源行情与日K → 宏观判定 → 按 §4.3 生成观察/买入/看跌/盈利卖出事件。
// 本函数不访问 engine/paper 写句柄；持仓判断只读 paper.json 快照。
func (r *Runner) RunOnce(ctx context.Context) []Event {
	now := cntime.Now()
	r.rollDay(now) // 北京自然日日切：清分钟级确认窗，战争锚点保留
	// 双源行情：任一源失效只出"观察"级提醒，两源都失效无信号。
	au, errAU := r.provider.Quote(ctx, SymbolAU0)
	xau, errXAU := r.provider.Quote(ctx, SymbolXAU)
	if errAU != nil {
		au = Quote{}
	}
	if errXAU != nil {
		xau = Quote{}
	}
	validAU, validXAU := au.Valid && au.Price > 0, xau.Valid && xau.Price > 0
	if !validAU && !validXAU {
		// 双源都无行情：换装一份双「无数据」判断条（前端画「—」），沿用上次宏观结论。
		r.storeReadout(now, LatestMacro(), au, xau, SupportResistance{}, SupportResistance{})
		return nil
	}

	// 日K是买入与支撑位止损的硬前置；任一源缺失则该源无支撑/压力。
	// 取数错误不再丢弃：noteDailyBars 按 symbol 节流打读数，避免"日K恒空"静默整条链。
	var barsAU, barsXAU []Bar
	if validAU {
		var err error
		barsAU, err = r.provider.Daily(ctx, SymbolAU0, swingLookback)
		r.noteDailyBars(SymbolAU0, barsAU, err, now)
	}
	if validXAU {
		var err error
		barsXAU, err = r.provider.Daily(ctx, SymbolXAU, swingLookback)
		r.noteDailyBars(SymbolXAU, barsXAU, err, now)
	}
	srAU := CalcSupportResistance(barsAU, au.Price)
	srXAU := CalcSupportResistance(barsXAU, xau.Price)

	// 宏观资讯：LLM 不可用则全未知降级，不伪造方向。
	macro := r.fetchMacro(ctx, now)
	setLatestMacro(macro)
	// 首页判断条：本轮双源行情 + 支撑/压力 + 宏观方向，无论是否出信号都换装，
	// 让 Dashboard 永远看到「最近一次判断」而不是只在有事件时才更新。
	r.storeReadout(now, macro, au, xau, srAU, srXAU)

	// 战争分档按交易日：周五首次观测到周一才算第 1 个交易日，不能用自然日。
	warDays := -1
	if macro.War {
		if r.firstWarDay == "" {
			r.firstWarDay = data.TradingDayDate(now)
			r.saveState()
		}
		warDays = data.TradingDaysUntil(r.firstWarDay, data.TradingDayDate(now))
	} else if r.firstWarDay != "" {
		r.firstWarDay = ""
		r.saveState()
	}

	// 持仓只读：按各账号 paper.json 找黄金ETF持仓，拿不到则退化为纯价量提醒。
	holdings := r.readGoldHoldings()

	events := make([]Event, 0, 2)
	// 1) 盈利卖出优先：持仓盈利率 ≥ 8% 或双源回撤 ≥2% 且盈利 >0。逐仓全量发出。
	if evs := r.profitExit(now, holdings, barsAU, barsXAU, au, xau); len(evs) > 0 {
		events = append(events, evs...)
		return events // 盈利卖出与看跌同时满足只发盈利卖出
	}

	// 2) 看跌/离场：长期看空持续 5 分钟，或跌破支撑位 / -2% 即时技术止损。逐仓全量发出。
	if evs := r.bearExit(now, holdings, macro, srAU, srXAU, au, xau, barsAU); len(evs) > 0 {
		events = append(events, evs...)
	}

	// 3) 看涨买入：两源各自在支撑位附近共振 + 宏观闸门 + 确认窗。
	if ev := r.buySignal(now, validAU, validXAU, srAU, srXAU, au, xau, barsAU, macro, warDays); ev != nil {
		events = append(events, *ev)
	}

	// 4) 单源有效但不足以发买入时，降级为"观察"提醒。
	if len(events) == 0 && (!validAU || !validXAU || !srAU.OK || !srXAU.OK) {
		events = append(events, *r.watchEvent(now, validAU, validXAU, srAU, srXAU, au, xau))
	}

	// 独立落库与冷却过滤：同日同方向 30 分钟内只发一次。
	kept := make([]Event, 0, len(events))
	for _, ev := range events {
		if r.inCooldown(ev, now) {
			continue
		}
		r.cooldown[ev.Code+ev.Direction] = now
		kept = append(kept, ev)
	}
	r.persist(kept, now)
	return kept
}

// noteDailyBars 日K取数的节流读数（按 symbol）：不可用 10 分钟一条、就绪 1 小时一条。
// 存在理由（2026-11-30 发版验收）：解析器与上游形状不一致时 bars 恒空，买入腿与
// 支撑位止损腿结构性失效，而整条链一声不响，读数上只看到"支撑/压力位不可用"。
// 这里只写日志，不参与任何判定，也不改返回的事件集合。
func (r *Runner) noteDailyBars(symbol string, bars []Bar, err error, now time.Time) {
	if r.barsLogAt == nil {
		r.barsLogAt = map[string]time.Time{}
	}
	ok := err == nil && len(bars) >= swingEdge*2+1
	ttl := time.Hour
	if !ok {
		ttl = 10 * time.Minute
	}
	if last := r.barsLogAt[symbol]; !last.IsZero() && now.Sub(last) < ttl {
		return
	}
	r.barsLogAt[symbol] = now
	if !ok {
		log.Printf("[gold] 日K不可用 symbol=%s err=%v bars=%d（买入与支撑位止损腿将弃权）", symbol, err, len(bars))
		return
	}
	log.Printf("[gold] 日K就绪 symbol=%s bars=%d last=%s", symbol, len(bars), bars[len(bars)-1].Date)
}

// fetchMacro 从黄金侧缓存取财联社新闻，经 LLM 抽取宏观；标题未变且未满 5 分钟则复用上次结论。
func (r *Runner) fetchMacro(ctx context.Context, now time.Time) MacroSnapshot {
	if r.llmClient == nil || r.newsCache == nil {
		return LatestMacro()
	}
	news, err := r.newsCache.Get(ctx)
	if err != nil || len(news) == 0 {
		return LatestMacro()
	}
	sig := newsSignature(news)
	if sig == r.macroSig && !r.macroAt.IsZero() && now.Sub(r.macroAt) < macroSigTTL {
		return LatestMacro() // 标题签名未变，跳过 LLM
	}
	got := JudgeMacro(ctx, r.llmClient, news)
	r.macroSig, r.macroAt = sig, now
	return got
}

// newsSignature 用标题列表拼串的 sha256 做去重签名（口径同 newsagent.tracker.titleHash；
// goldsignal 包硬约束禁止 import newsagent，故用标准库自算，不引入新依赖）。
func newsSignature(news []data.NewsItem) string {
	h := sha256.New()
	for _, n := range news {
		_, _ = io.WriteString(h, n.Title)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// holding 只读账本里的一只黄金ETF持仓。
type holding struct {
	code      string
	market    string
	name      string
	qty       int
	costPrice float64
	price     float64 // 快照价，拿不到为 0
}

// readGoldHoldings 扫 QUANT_DATA_DIR/accounts/*/paper.json，取黄金ETF持仓。
// 只读不写：goldsignal 不持有 paper 包引用，也不打开写句柄。
func (r *Runner) readGoldHoldings() []holding {
	root := filepath.Join(r.dataDir, "accounts")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []holding
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, d.Name(), "paper.json"))
		if err != nil {
			continue
		}
		var st struct {
			Positions map[string]struct {
				Code      string  `json:"code"`
				Name      string  `json:"name"`
				Qty       int     `json:"qty"`
				CostPrice float64 `json:"cost_price"`
			} `json:"positions"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			continue
		}
		for code, p := range st.Positions {
			if p.Qty <= 0 || !assetclass.IsGoldETF(code, p.Name) {
				continue
			}
			// 快照价从注入的 QuoteFn 取（与 5s 轮同源）；拿不到则 price=0，
			// 盈利卖出会因无价跳过，不臆造收益。
			price := 0.0
			if r.QuoteFn != nil {
				bare := assetclass.NormalizeBareCode(code)
				if q := r.QuoteFn()[bare]; q != nil {
					price = q.Price
				}
			}
			out = append(out, holding{
				code: code, market: assetclass.GoldETFMarket(code), name: p.Name,
				qty: p.Qty, costPrice: p.CostPrice, price: price,
			})
		}
	}
	return out
}

// inCooldown 判定同日同方向是否处于 30 分钟冷却窗内。
func (r *Runner) inCooldown(ev Event, now time.Time) bool {
	last, ok := r.cooldown[ev.Code+ev.Direction]
	if !ok {
		return false
	}
	return now.Sub(last) < cooldownWindow
}

// persist 把本轮事件原子写到 gold_signals_YYYYMMDD.json，不碰任何既有账本。
func (r *Runner) persist(events []Event, now time.Time) {
	if len(events) == 0 {
		return
	}
	path := filepath.Join(r.dataDir, fmt.Sprintf("gold_signals_%s.json", cntime.DayCompactOf(now)))
	var existing []Event
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &existing)
	}
	existing = append(existing, events...)
	raw, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return
	}
	_ = fileutil.AtomicWrite(path, raw, 0644)
}

// pickGoldETF 从内置清单取一只代表 ETF（实物 518880 / 黄金股 159562）。
// 信号层不直接下单，Event 只标记所属品种供桥接层决定推送对象。
func pickGoldETF(physical bool) (string, string, string) {
	if physical {
		return "518880", "SH", "华安易富黄金ETF"
	}
	return "159562", "SZ", "华夏黄金股ETF"
}

// eventID 构造幂等键：gold@<direction>@<YYYYMMDD>。
func eventID(direction string, now time.Time) string {
	return "gold@" + direction + "@" + cntime.DayCompactOf(now)
}

// buySignal 生成看涨买入事件（§4.3）。
// 条件：两源各自支撑位共振 + 宏观闸门 + 非战争禁止 + 确认窗（本轮 RunOnce 每 15s 调用，
// 首次观测由 firstBuy 标记、满 5 分钟才发）。任一源无日K/不在支撑附近 → 不发买入。
func (r *Runner) buySignal(now time.Time, validAU, validXAU bool, srAU, srXAU SupportResistance,
	au, xau Quote, barsAU []Bar, macro MacroSnapshot, warDays int) *Event {
	// 两源必须都有效、都有支撑/压力位，缺一即不满足共振。
	if !validAU || !validXAU || !srAU.OK || !srXAU.OK {
		return nil
	}
	// 各源独立判据：支撑附近、未深破、距压力有空间、现价 > 昨结/昨收。
	if !NearSupport(au.Price, srAU.Support) || !HasRoomToResistance(au.Price, srAU.Resistance) || au.Price <= au.PrevRef {
		return nil
	}
	if !NearSupport(xau.Price, srXAU.Support) || !HasRoomToResistance(xau.Price, srXAU.Resistance) || xau.Price <= xau.PrevRef {
		return nil
	}
	// 沪金放量下跌（流动性抛售）直接排除；伦敦金量常为 0，不做量能过滤。
	if VolumeSelloff(au, barsAU) {
		return nil
	}
	// 宏观闸门：只看 Bias，不看 RateStance；战争分档优先。
	blocked, watchOnly := WarBuyBlocked(macro, warDays)
	if blocked || macro.Bias == "bearish" {
		return nil
	}
	if watchOnly {
		return nil // 降级观察由 RunOnce 统一生成
	}
	// 确认窗：本包无状态持久化首次观测，用 15s 轮询累计（首次调用记时间，满 5 分钟才发）。
	if r.firstBuy.IsZero() {
		r.firstBuy = now
		r.saveState() // 同日重启不重新计时
	}
	if now.Sub(r.firstBuy) < confirmWindow {
		return nil
	}
	code, market, name := pickGoldETF(true)
	pctAU := (au.Price/au.PrevRef - 1) * 100
	pctXAU := (xau.Price/xau.PrevRef - 1) * 100
	text := fmt.Sprintf("沪金看涨买入：沪金 %.2f（%+.2f%%）｜伦敦金 %.2f 美元/盎司（%+.2f%%）；"+
		"沪金支撑/压力 %.2f/%.2f，伦敦金支撑/压力 %.2f/%.2f；%s",
		au.Price, pctAU, xau.Price, pctXAU, srAU.Support, srAU.Resistance,
		srXAU.Support, srXAU.Resistance, macro.Summary)
	if LiquiditySummary(macro.Summary) {
		text += "流动性抛售期价量信号可能失真，谨慎追涨"
	}
	return &Event{
		ID: eventID("buy", now), Direction: "buy", Code: code, Market: market,
		Name: name, Kind: assetclass.GoldETFKindPhysical, Level: "medium", Text: text, Time: now,
	}
}

// bearExit 生成看跌/离场事件（§4.3）：长期看空持续 5 分钟，或技术止损即时触发。
// §GOLD-LINKAGE：逐仓全量发出；Event.ID 保持旧形状（前端/SSE 去重依赖），靠 Code 区分成交。
func (r *Runner) bearExit(now time.Time, holdings []holding, macro MacroSnapshot,
	srAU, srXAU SupportResistance, au, xau Quote, barsAU []Bar) []Event {
	if len(holdings) == 0 {
		return nil // 无持仓不发离场
	}
	// 技术止损：跌破支撑位（≤支撑×0.99）或较基准 -2%，即时发、不设确认窗。
	technical := false
	if srAU.OK && au.Valid && au.Price <= srAU.Support*(1-maxBreakPct) {
		technical = true
	}
	if srXAU.OK && xau.Valid && xau.Price <= srXAU.Support*(1-maxBreakPct) {
		technical = true
	}
	if au.Valid && au.PrevRef > 0 && au.Price/au.PrevRef-1 <= -technicalStopPct {
		technical = true
	}
	if xau.Valid && xau.PrevRef > 0 && xau.Price/xau.PrevRef-1 <= -technicalStopPct {
		technical = true
	}
	longBear, narrative := LongBearish(macro, r.fomcHikes)
	if !technical && !longBear {
		return nil
	}
	if longBear && !technical {
		// 宏观看空需持续 5 分钟（每 15s 轮询）。
		if r.firstBear.IsZero() {
			r.firstBear = now
			r.saveState()
		}
		if now.Sub(r.firstBear) < confirmWindow {
			return nil
		}
	} else if !r.firstBear.IsZero() {
		r.firstBear = time.Time{}
		r.saveState()
	}
	// 压力位反弹视为逢高离场点，等级 high；其余技术止损也用 high。
	level := "high"
	reason := narrative
	if technical {
		reason = "跌破支撑位或达-2%止损线"
	}
	out := make([]Event, 0, len(holdings))
	for _, h := range holdings {
		text := fmt.Sprintf("沪金看跌：沪金 %.2f｜伦敦金 %.2f；长期看空：%s；支撑/压力 %.2f/%.2f；建议关注离场",
			au.Price, xau.Price, reason, srAU.Support, srAU.Resistance)
		out = append(out, Event{
			ID: eventID("bear", now), Direction: "bear", Code: h.code, Market: h.market,
			Name: h.name, Kind: assetclass.GoldETFKind(h.code), Level: level, Text: text, Time: now,
		})
	}
	return out
}

// profitExit 生成盈利卖出事件（§4.3）：收益率 ≥8% 或双源 5 日回撤 ≥2% 且盈利 >0。
// §GOLD-LINKAGE：逐仓全量发出，避免多账号持不同 ETF 时漏卖。
func (r *Runner) profitExit(now time.Time, holdings []holding, barsAU, barsXAU []Bar,
	au, xau Quote) []Event {
	if len(holdings) == 0 {
		return nil
	}
	auDraw, xauDraw := drawdown(barsAU, au.Price), drawdown(barsXAU, xau.Price)
	out := make([]Event, 0, len(holdings))
	for _, h := range holdings {
		if h.costPrice <= 0 || h.price <= 0 {
			continue // 无快照价不倒推盈利
		}
		gain := (h.price/h.costPrice - 1) * 100
		if gain < r.takeProfitPct && !(gain > 0 && auDraw >= technicalStopPct && xauDraw >= technicalStopPct) {
			continue
		}
		kind := assetclass.GoldETFKind(h.code)
		label := "黄金ETF"
		if kind == assetclass.GoldETFKindPhysical {
			label = "实物黄金ETF"
		} else if kind == assetclass.GoldETFKindEquity {
			label = "黄金股ETF"
		}
		text := fmt.Sprintf("盈利卖出：[%s]%s 盈利 %.2f%%，沪金回撤 %.2f%%，伦敦金回撤 %.2f%%，建议卖出",
			label, h.name, gain, auDraw*100, xauDraw*100)
		out = append(out, Event{
			ID: eventID("profit", now), Direction: "profit", Code: h.code, Market: h.market,
			Name: h.name, Kind: kind, Level: "high", Text: text, Time: now,
		})
	}
	return out
}

// drawdown 计算现价相对近 5 日高点的回撤比例（正数）。
func drawdown(bars []Bar, price float64) float64 {
	if price <= 0 || len(bars) == 0 {
		return 0
	}
	start := len(bars) - drawbackDays
	if start < 0 {
		start = 0
	}
	high := 0.0
	for _, b := range bars[start:] {
		if b.High > high {
			high = b.High
		}
	}
	if high <= 0 || price >= high {
		return 0
	}
	return (high - price) / high
}

// watchEvent 生成"观察"级提醒：单源有效或支撑/压力不可用，只提示不发买入。
func (r *Runner) watchEvent(now time.Time, validAU, validXAU bool,
	srAU, srXAU SupportResistance, au, xau Quote) *Event {
	code, market, name := pickGoldETF(true)
	var sb strings.Builder
	sb.WriteString("黄金双源观察：")
	if !validAU {
		sb.WriteString("沪金行情不可用；")
	} else {
		sb.WriteString(fmt.Sprintf("沪金 %.2f；", au.Price))
	}
	if !validXAU {
		sb.WriteString("伦敦金行情不可用；")
	} else {
		sb.WriteString(fmt.Sprintf("伦敦金 %.2f 美元/盎司；", xau.Price))
	}
	if !srAU.OK {
		sb.WriteString("沪金支撑/压力位不可用；")
	}
	if !srXAU.OK {
		sb.WriteString("伦敦金支撑/压力位不可用；")
	}
	sb.WriteString("仅提示，不构成买入信号")
	return &Event{
		ID: eventID("watch", now), Direction: "watch", Code: code, Market: market,
		Name: name, Kind: assetclass.GoldETFKindPhysical, Level: "low", Text: sb.String(), Time: now,
	}
}
