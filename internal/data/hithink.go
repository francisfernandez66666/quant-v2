// hithink.go 同花顺（新）官方数据源客户端 —— fuyao.aicubes.cn（HiThink-Tech/Financial-API）。
//
// 定位：回测与实时数据的最高优先级数据源（docs/HITHINK_DATA_SOURCE_PLAN.md）。
// 特性：统一 ApiResponse 信封解析、令牌桶限速（QPS 官方未公布，保守 5 起步自适应）、
// 4001 频率超限指数退避、2003 权限缺失告警降级、业务码分类错误。
//
// English: official Tonghuashun (HiThink) A-share data client — top-priority source for both
// backtest pipelines and realtime quotes. Token-bucket rate limiting with adaptive backoff on
// code=4001; envelope-aware error classification per docs error-code table.
package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

// HithinkBaseURL 同花顺金融数据服务地址。
var HithinkBaseURL = "https://fuyao.aicubes.cn" // 可测试覆盖（var 而非 const）

// HithinkAPIKeyEnv API Key 的环境变量名（/etc/quant.env 注入，不入仓库）。
const HithinkAPIKeyEnv = "HITHINK_FINANCE_API_KEY"

// Hithink 业务错误分类（对应官方错误码表）。
var (
	// ErrHithinkAuth Key 缺失或无效（code=2001）——告警人工介入。
	ErrHithinkAuth = errors.New("hithink: 未认证(2001)，检查 HITHINK_FINANCE_API_KEY")
	// ErrHithinkForbidden 无权访问 capability（code=2003）——停用该能力并告警。
	ErrHithinkForbidden = errors.New("hithink: 权限不足(2003)")
	// ErrHithinkRateLimited 频率超限（code=4001 或 HTTP 429 rate_limited）——调用方应退避重试。
	ErrHithinkRateLimited = errors.New("hithink: 频率超限(4001/429 rate_limited)")
	// ErrHithinkDailyLimited 当日调用配额耗尽（HTTP 429 且 message/body 精确为 daily_limited）：
	// 调用方必须停止当日该 kind 的自动重试并记录失败，明日再试（不得把它当 rate_limited 反复重试）。
	ErrHithinkDailyLimited = errors.New("hithink: 当日配额耗尽(429 daily_limited)")
)

// hithinkScope §ADAPTIVE-THROTTLE：同花顺整源共用一个 scope。
// 与 THSLimiter（旧同花顺，8/s）刻意分开——它是另一个上游，混用会让两侧互相拖慢。
const hithinkScope = "hithink"

// hithinkDefaultQPS 同花顺（新）的出厂 QPS（`newHithinkLimiter` 的标称值）。
// 单点常量：既做本地令牌桶的基准，又做 registry 的 base_rate——两处各写一个 5 迟早漂开，
// 而读数会把"出厂 5/s"报成 registry 缺省的 3/s（与 §12.7 新闻四腿同一处缺陷形状）。
const hithinkDefaultQPS = 5.0

// HithinkEnvelope 统一响应信封。
type HithinkEnvelope struct {
	Code      int             `json:"code"`       // 业务码（0=成功，非 0 见分类错误表）
	Message   string          `json:"message"`    // 错误/提示消息
	RequestID string          `json:"request_id"` // 请求追踪 ID
	Data      json.RawMessage `json:"data"`       // 业务数据（JSON 原始字节，按接口解析）
}

// hithinkLimiter 令牌桶限速器（QPS 可运行时下调以自适应 4001）。
// §R3-8 P1-E 单向棘轮修复：interval 基准值在构造时记录；reward() 在请求成功后按半衰
// 回收惩罚——此前 4001 风暴后 interval 永久停留在 ≤30s/请求直到进程重启，最高优先级
// 数据源慢性自杀。English: R3-8 P1-E — penalties now decay back toward the base interval on
// success (halving), instead of being a one-way ratchet stuck for the process lifetime.
type hithinkLimiter struct {
	mu       sync.Mutex
	base     time.Duration // 构造时的标称间隔（恢复地板）
	interval time.Duration // 当前生效间隔（惩罚后放大）
	last     time.Time
}

// newHithinkLimiter 创建令牌桶限速器（qps<=0 时兜底 5）。
func newHithinkLimiter(qps float64) *hithinkLimiter {
	if qps <= 0 {
		qps = 5
	}
	iv := time.Duration(float64(time.Second) / qps)
	return &hithinkLimiter{base: iv, interval: iv}
}

// wait 阻塞直到取得一个令牌；penalize 在收到 4001 时按倍数拉长间隔。
// §ADAPTIVE-THROTTLE：**只做本地节拍，不再做冷却判定**——冷却窗由调用方的
// `Throttle().Admit` fast-fail 接住（开关关闭时 Admit 是空操作，本节拍与今天逐字节相同）。
func (l *hithinkLimiter) wait(penalize bool) {
	l.mu.Lock()
	wait := time.Duration(0)
	now := time.Now()
	if !l.last.IsZero() {
		next := l.last.Add(l.interval)
		if now.Before(next) {
			wait = next.Sub(now)
		}
	}
	if penalize {
		l.interval *= 2
		if l.interval > 30*time.Second {
			l.interval = 30 * time.Second // 退避上限：30s/请求
		}
		wait += l.interval
	}
	l.last = now.Add(wait)
	l.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
}

// reward §R3-8 P1-E 成功后回收惩罚：当前间隔向基准减半收敛（≥基准即停）。
// 在每次业务成功路径调用，4001 风暴过后限速自动逐步恢复到标称 QPS。
// English: R3-8 P1-E — halve the current interval back toward base after successes.
func (l *hithinkLimiter) reward() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.interval > l.base {
		l.interval /= 2
		if l.interval < l.base {
			l.interval = l.base
		}
	}
}

// HithinkClient 同花顺（新）数据源客户端。零值不可用，须 NewHithinkClient。
type HithinkClient struct {
	apiKey  string
	http    *http.Client
	limiter *hithinkLimiter
}

// NewHithinkClient 从环境变量读取 API Key 构建客户端；Key 缺失返回错误
// （上层据此判定"同花顺（新）"源不可用，走降级链）。
func NewHithinkClient() (*HithinkClient, error) {
	key := os.Getenv(HithinkAPIKeyEnv)
	if key == "" {
		return nil, fmt.Errorf("hithink: 环境变量 %s 未设置", HithinkAPIKeyEnv)
	}
	// §ADAPTIVE-THROTTLE：登记整源的出厂配额（5/s，与本地令牌桶同源）。
	// 用 ConfigureIfAbsent：多实例装配/热重建时不许把已经学到的 4001 惩罚抬回 base。
	Throttle().ConfigureIfAbsent(hithinkScope, hithinkDefaultQPS, hithinkDefaultQPS, throttleBaseConc)
	return &HithinkClient{
		apiKey:  key,
		http:    &http.Client{Timeout: 30 * time.Second},
		limiter: newHithinkLimiter(hithinkDefaultQPS),
	}, nil
}

// get 发起限速 GET 并解析统一信封；非 0 业务码转为分类错误。
// penalize=true 表示本次失败后下次调用前额外加倍等待（仅 4001 触发）。
func (c *HithinkClient) get(path string, params url.Values, out any) error {
	// §ADAPTIVE-THROTTLE：冷却窗内 fast-fail（不 sleep、不占 goroutine）；正常时这层
	// 顺带提供并发上限（release 覆盖整个请求）。开关关闭 ⇒ 空操作，与今天逐字节相同。
	release, aerr := Throttle().Admit(context.Background(), hithinkScope)
	if aerr != nil {
		return aerr
	}
	if release != nil {
		defer release()
	}
	c.limiter.wait(false)
	req, err := http.NewRequest(http.MethodGet, HithinkBaseURL+path+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-api-key", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		c.noteHithink(0, err)
		return fmt.Errorf("hithink: 网络错误: %w", err)
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		c.noteHithink(0, rerr)
		return fmt.Errorf("hithink: 响应读取失败: %w", rerr)
	}
	// 429 必须先按 HTTP 状态码分类（信封可能缺失/畸形）：
	//   - 仅当 message 或非标准 body 在 trim 后**精确等于** "daily_limited" 才判日限额
	//     （ErrHithinkDailyLimited，调用方当日停止自动重试）；
	//   - 其余 429（含 rate_limited / 标准 4001 信封无明确 daily）一律 ErrHithinkRateLimited，
	//     沿用 limiter.wait(true) 惩罚并由调用方退避重试。
	// 绝不用中文关键词或子串模糊猜测分类。
	if resp.StatusCode == http.StatusTooManyRequests {
		if hithinkIsDailyLimited(raw) {
			c.noteHithink(http.StatusTooManyRequests, ErrHithinkDailyLimited)
			return ErrHithinkDailyLimited
		}
		c.limiter.wait(true)
		c.noteHithink(http.StatusTooManyRequests, ErrHithinkRateLimited)
		return ErrHithinkRateLimited
	}
	var env HithinkEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		c.noteHithink(0, err)
		return fmt.Errorf("hithink: 响应解析失败: %w", err)
	}
	switch env.Code {
	case 0:
		c.limiter.reward() // §R3-8 P1-E：成功即回收限速惩罚
		if out != nil && len(env.Data) > 0 {
			if err := json.Unmarshal(env.Data, out); err != nil {
				c.noteHithink(0, err)
				return fmt.Errorf("hithink: data 解析失败: %w", err)
			}
		}
		c.noteHithink(0, nil)
		return nil
	case 4001:
		c.limiter.wait(true) // 惩罚性加倍限速间隔
		c.noteHithink(4001, ErrHithinkRateLimited)
		return ErrHithinkRateLimited
	case 2001:
		c.noteHithink(2001, ErrHithinkAuth)
		return ErrHithinkAuth
	case 2003:
		c.noteHithink(2003, ErrHithinkForbidden)
		return ErrHithinkForbidden
	default:
		c.noteHithink(env.Code, nil)
		return fmt.Errorf("hithink: 业务错误 code=%d message=%s request_id=%s",
			env.Code, env.Message, env.RequestID)
	}
}

// noteHithink 把一次同花顺取数结果喂给节流 registry。
//
// 分类口径（§ADAPTIVE-THROTTLE §3.3）：4001（频率超限）与 2003（权限受限）算**配额**——
// 它们的正确反应是"慢下来"，不是"上游坏了"；2001（Key 无效）算**故障**——它会一直失败，
// 让它冷却降温，别把废 Key 打成风暴。
//
// 其余业务码（4000/5000/…）算 **no_data**：上游正常运行并回了包，只是这一次请求没有可用数据
// （参数/单批代码问题）。按故障处理会让"某一片 300 只代码里有一只不合法"把**整条上游**冷却
// 30 秒——分片失败会连坐吞掉后面的分片（§SIGBATCH 的原始事故形态）、hithink 的所有消费方
// 一起停摆，而 retry 同一个请求本来也不会成功。no_data 进 succ 但清零 okStreak，所以它
// 既不推进加速额度，也不冷却上游。
// hithinkIsDailyLimited 判断 429 响应是否明确为日限额：
// 标准信封的 message 或非标准 body 在 trim 后**精确等于** "daily_limited" 才算；
// 不做中文关键词/子串/模糊匹配（"daily_limited_xxx" 或 "x daily_limited" 都不算）。
// English: exact-match only — trimmed envelope message or raw body == "daily_limited".
func hithinkIsDailyLimited(raw []byte) bool {
	body := strings.TrimSpace(string(raw))
	if body == "daily_limited" {
		return true
	}
	// 可能是 JSON 字符串字面量（"daily_limited"）
	if trimmed := strings.TrimSpace(strings.Trim(body, `"`)); trimmed == "daily_limited" &&
		strings.HasPrefix(body, `"`) {
		return true
	}
	var env HithinkEnvelope
	if err := json.Unmarshal(raw, &env); err == nil {
		if strings.TrimSpace(env.Message) == "daily_limited" {
			return true
		}
	}
	return false
}

func (c *HithinkClient) noteHithink(code int, err error) {
	switch {
	case err == nil && code == 0:
		Throttle().Observe(hithinkScope, Outcome{OK: true})
	case errors.Is(err, ErrHithinkRateLimited) || errors.Is(err, ErrHithinkDailyLimited):
		// 两类 429（秒限额/日限额）都算配额信号：只降 rate/burst 与开冷却，绝不 setTierLocked 降档。
		Throttle().Observe(hithinkScope, Outcome{Code: code, Quota: true})
	case code == 4001 || code == 2003:
		Throttle().Observe(hithinkScope, Outcome{Code: code, Quota: true})
	case code == 2001:
		Throttle().Observe(hithinkScope, Outcome{Code: code, Fail: true})
	case code == 0:
		// 解析失败/网络错误：上游真的坏了，按故障降温。
		Throttle().Observe(hithinkScope, Outcome{Fail: true})
	default:
		Throttle().Observe(hithinkScope, Outcome{Code: code, NoData: true})
	}
}

// ── 业务方法（随分期逐步补充；以下为已上线能力）──

// HithinkSnapshotItem 行情快照条目。
type HithinkSnapshotItem struct {
	ThsCode             string  `json:"thscode"`                // 同花顺代码（如 "600519.SH"）
	Ticker              string  `json:"ticker"`                 // 股票代码（6 位）
	LastPrice           float64 `json:"last_price"`             // 最新价（元）
	PriceChange         float64 `json:"price_change"`           // 涨跌额（元）
	PriceChangeRatioPct float64 `json:"price_change_ratio_pct"` // 涨跌幅（%）
	OpenPrice           float64 `json:"open_price"`             // 开盘价（元）
	HighPrice           float64 `json:"high_price"`             // 最高价（元）
	LowPrice            float64 `json:"low_price"`              // 最低价（元）
	PrevPrice           float64 `json:"prev_price"`             // 昨收价（元）
	Volume              float64 `json:"volume"`                 // 成交量（股）
	Turnover            float64 `json:"turnover"`               // 成交额（元）
}

// HithinkSnapshot 行情快照数据容器。
type HithinkSnapshot struct {
	Timestamp int64                 `json:"timestamp"` // 行情时间戳（毫秒）
	Total     int                   `json:"total"`     // 条目总数
	Item      []HithinkSnapshotItem `json:"item"`      // 快照条目列表
}

// Snapshot 行情快照：thscodes 逗号分隔批量取（显式传入不分页）。
// 文档：GET /api/a-share/prices/snapshot
func (c *HithinkClient) Snapshot(thscodes []string) (*HithinkSnapshot, error) {
	p := url.Values{}
	p.Set("thscodes", joinThsCodes(thscodes))
	var out HithinkSnapshot
	if err := c.get("/api/a-share/prices/snapshot", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkCalendarDay 交易日历条目。
type HithinkCalendarDay struct {
	DateMs int64  `json:"date_ms"` // 交易日毫秒时间戳
	Date   string `json:"date"`    // 交易日（yyyyMMdd）
}

// TradingDays 近一年交易日序列（无入参）。文档：GET /api/a-share/calendar/trading-days
func (c *HithinkClient) TradingDays() ([]HithinkCalendarDay, error) {
	var out struct {
		Item []HithinkCalendarDay `json:"item"`
	}
	if err := c.get("/api/a-share/calendar/trading-days", url.Values{}, &out); err != nil {
		return nil, err
	}
	return out.Item, nil
}

// joinThsCodes 代码列表→逗号分隔字符串（THS API 批量参数格式）。
func joinThsCodes(codes []string) string {
	s := ""
	for i, c := range codes {
		if i > 0 {
			s += ","
		}
		s += c
	}
	return s
}

// ParseHithintMs 毫秒时间戳 → yyyyMMdd（Asia/Shanghai）；供 dump date_ms 与表 trade_date 换算。
func ParseHithintMs(ms int64) string {
	t := time.UnixMilli(ms).In(shanghaiLoc())
	return t.Format("20060102")
}

// shanghaiLoc 加载 Asia/Shanghai 时区；加载失败回退固定 UTC+8。
func shanghaiLoc() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

var _ = strconv.Itoa // 占位避免未用导入误报（strconv 供后续分页参数使用）

// ── 行情采集集成（fetcher 最高优先源）──

// hithinkFailThreshold 连续失败 N 次后标记降级（跳过该源，走后续降级链）。
const hithinkFailThreshold = 5

// hithinkProbeInterval 降级后的探活间隔（期间跳过请求，到点试一次）。
const hithinkProbeInterval = 10 * time.Minute

// HithinkSourceState 源健康状态（fetcher 持有；并发安全）。
type HithinkSourceState struct {
	mu        sync.Mutex
	failCount int
	degraded  bool
	lastTry   time.Time
}

// available 判定本次是否可用：正常或降级探活到期。
func (s *HithinkSourceState) available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.degraded {
		return true
	}
	return time.Since(s.lastTry) >= hithinkProbeInterval
}

// markSuccess 升回正常。
func (s *HithinkSourceState) markSuccess() {
	s.mu.Lock()
	s.failCount, s.degraded = 0, false
	s.mu.Unlock()
}

// markFailure 累计失败，达阈值进入降级。
func (s *HithinkSourceState) markFailure() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failCount++
	s.lastTry = time.Now()
	if s.failCount >= hithinkFailThreshold && !s.degraded {
		s.degraded = true
		return true // 首次进入降级（调用方记日志/告警）
	}
	return false
}

// BatchQuotes 全池批量行情快照（StockInfo 形状，供 fetcher 直接消费）。
// 代码归一为裸码（与 sina/东财路径一致）；Volume 单位=股（与 StockInfo 注释一致）。
func (c *HithinkClient) BatchQuotes(codes []string) (map[string]*StockInfo, error) {
	if len(codes) == 0 {
		return map[string]*StockInfo{}, nil
	}
	snap, err := c.Snapshot(codes)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*StockInfo, len(snap.Item))
	for i := range snap.Item {
		it := &snap.Item[i]
		if it.LastPrice <= 0 {
			continue
		}
		out[strings.Split(it.ThsCode, ".")[0]] = &StockInfo{
			Code:      strings.Split(it.ThsCode, ".")[0],
			Price:     it.LastPrice,
			Open:      it.OpenPrice,
			High:      it.HighPrice,
			Low:       it.LowPrice,
			Close:     it.PrevPrice,
			PrevClose: it.PrevPrice, // §P1-5 显式昨收（同花顺 PrevPrice）
			Volume:    it.Volume,
			Amount:    it.Turnover,
			ChangePct: it.PriceChangeRatioPct,
		}
	}
	return out, nil
}

// ── 集合竞价（§P1 竞价窗口注入打分循环）──

// HithinkAuctionItem 竞价快照条目。
type HithinkAuctionItem struct {
	ThsCode            string  `json:"thscode"`              // 同花顺代码（如 "600519.SH"）
	Ticker             string  `json:"ticker"`               // 股票代码（6 位）
	Name               string  `json:"name"`                 // 股票名称
	AuctionPrice       float64 `json:"auction_price"`        // 竞价参考价（元）
	AuctionPct         float64 `json:"auction_pct"`          // 竞价涨跌幅（%）
	AuctionVolume      float64 `json:"auction_volume"`       // 竞价成交量（股）
	AuctionAmount      float64 `json:"auction_amount"`       // 竞价成交额（元）
	AuctionUnmatched   float64 `json:"auction_unmatched"`    // 竞价未匹配量（股）
	AuctionTurnoverPct float64 `json:"auction_turnover_pct"` // 竞价换手率（%）
	AuctionVolumeRatio float64 `json:"auction_volume_ratio"` // 竞价量比
	PreClosePrice      float64 `json:"pre_close_price"`      // 昨收价（元）
	OpenPrice          float64 `json:"open_price"`           // 开盘价（元）
	LastPrice          float64 `json:"last_price"`           // 最新价（元）
	FloatMarketCap     float64 `json:"float_market_cap"`     // 流通市值（元）
}

// HithinkAuctionSnapshot 竞价快照容器（含阶段与状态）。
type HithinkAuctionSnapshot struct {
	Timestamp    int64                `json:"timestamp"`     // 数据时间戳（毫秒）
	AuctionPhase string               `json:"auction_phase"` // 竞价阶段（live 实时 / final 终态）
	DataStatus   string               `json:"data_status"`   // 数据状态标记
	Item         []HithinkAuctionItem `json:"item"`          // 竞价条目列表
}

// Auction 竞价快照：thscodes 批量；stage=live(实时)/final(终态)。
// 文档：GET /api/a-share/auction/snapshot
func (c *HithinkClient) Auction(thscodes []string, stage string) (*HithinkAuctionSnapshot, error) {
	p := url.Values{}
	p.Set("thscodes", joinThsCodes(thscodes))
	if stage != "" {
		p.Set("stage", stage)
	}
	var out HithinkAuctionSnapshot
	if err := c.get("/api/a-share/auction/snapshot", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ── 特色数据：涨跌停三池 / 连板天梯 / 个股异动（§P1 盘口升级）──

// HithinkLimitUpItem 涨停池条目（含盘口级关键字段）。
type HithinkLimitUpItem struct {
	ThsCode             string  `json:"thscode"`                // 同花顺代码（如 "600519.SH"）
	Ticker              string  `json:"ticker"`                 // 股票代码（6 位）
	Name                string  `json:"name"`                   // 股票名称
	IsST                bool    `json:"is_st"`                  // 是否 ST 股票
	IsNew               bool    `json:"is_new"`                 // 是否新股
	LastPrice           float64 `json:"last_price"`             // 最新价（元）
	PriceChangeRatioPct float64 `json:"price_change_ratio_pct"` // 涨跌幅（%）
	LimitUpTime         string  `json:"limit_up_time"`          // 首次封板 HH:MM
	LimitUpReason       *string `json:"limit_up_reason"`        // 涨停原因（可能 null）
	ContinueDayText     string  `json:"continue_day_text"`      // 如 "5天4板"
	ContinueDayCnt      int     `json:"continue_day_cnt"`       // 连板数
	SealMoney           float64 `json:"seal_money"`             // 当前封单额（元）
	MaxSealMoney        float64 `json:"max_seal_money"`         // 峰值封单额（元）
	// 炸板池专用字段（涨停/跌停池响应中缺省为零值，无碍）：
	OpenTimes        int     `json:"open_times"`         // 开板次数
	TurnoverRatioPct float64 `json:"turnover_ratio_pct"` // 换手率%
	Turnover         float64 `json:"turnover"`           // 成交额
}

// HithinkPoolPage 分页容器（三池共用形状）。
type HithinkPoolPage struct {
	Timestamp  int64 `json:"timestamp"` // 数据时间戳（毫秒）
	Pagination struct {
		Total int `json:"total"` // 总条目数
		Pages int `json:"pages"` // 总页数
		Size  int `json:"size"`  // 每页条数
		Page  int `json:"page"`  // 当前页码（从 1 起）
	} `json:"pagination"` // 分页信息
	Item []HithinkLimitUpItem `json:"item"` // 池内股票条目
}

// HithinkPool 三池取数结果：条目 + 上游给出的数据时间戳（毫秒；0=上游未给出）。
// §POOL-STAMP（2026-10-12）：时间戳是"这批池子到底是哪一天的"唯一随包带回来的线索。
// 现网实录：按 date_ms 请求 20261012（当天池子还不存在）时，上游把缺失日兜底成最近一个有数据的
// 交易日，回包条目与 20261009 逐行同值——落库侧按"请求日"盖 trade_date，就造出一个库里从没发生过的
// 幻影涨停池日（72 行，10-12 07:45 人工删除）。此前 fetchPool 把 out.Timestamp 解析出来又丢掉，
// 判据只能读到"请求了哪天"，永远看不到"拿回来的是哪天"。
// English: pool payload plus the upstream data timestamp — the only in-band evidence of which
// trading day the rows actually belong to (the phantom-day incident of 2026-10-12).
type HithinkPool struct {
	Items       []HithinkLimitUpItem
	TimestampMs int64 // 上游 data.timestamp（毫秒）；0=未给出（判据必须按"不知道"处理，不许当今天）
}

// PoolDayCompact 把池子回包的时间戳换成北京时间口径的 YYYYMMDD；0 或越界时返回 ""（=无从判定）。
// 返回空串是本批的硬口径：缺读数不能冒充任何一天，否则"不知道"在读数面上长得像"没问题"。
// English: converts the payload timestamp to a Beijing YYYYMMDD day key; "" when absent.
func PoolDayCompact(ms int64) string {
	if ms <= 0 {
		return ""
	}
	// 合理区间自证：毫秒时间戳应落在 2001-01-01 之后、2100 年之前；越界＝上游给的不是毫秒时间戳
	// （例如给了行内序号），按"不知道"处理而不是硬算出一个荒谬日期去污染判据。
	const minMs, maxMs int64 = 978307200000, 4102444800000
	if ms < minMs || ms > maxMs {
		return ""
	}
	return time.UnixMilli(ms).In(cstime()).Format("20060102")
}

// cstime 北京时区（cntime 已加载；单点取出，供本包时间戳→日历日换算复用）。
func cstime() *time.Location { return cntime.Loc }

// LimitUpPool 涨停股票池（dateMs=0 取当日；自动翻页取尽）。
// 文档：GET /api/a-share/special-data/limit-up-pool
// §POOL-STAMP：需要"回包到底是哪天"的调用方走 LimitUpPoolStamped；这里保持既有签名不破消费面。
func (c *HithinkClient) LimitUpPool(dateMs int64) ([]HithinkLimitUpItem, error) {
	pool, err := c.LimitUpPoolStamped(dateMs)
	return pool.Items, err
}

// LimitUpPoolStamped 涨停池 + 上游数据时间戳（幻影日判据的唯一在包证据）。
func (c *HithinkClient) LimitUpPoolStamped(dateMs int64) (HithinkPool, error) {
	return c.fetchPool("limit-up-pool", dateMs)
}

// LimitDownPool 跌停股票池。
func (c *HithinkClient) LimitDownPool(dateMs int64) ([]HithinkLimitUpItem, error) {
	pool, err := c.LimitDownPoolStamped(dateMs)
	return pool.Items, err
}

// LimitDownPoolStamped 跌停池 + 上游数据时间戳。
func (c *HithinkClient) LimitDownPoolStamped(dateMs int64) (HithinkPool, error) {
	return c.fetchPool("limit-down-pool", dateMs)
}

// LimitBreakPool 炸板股票池。
func (c *HithinkClient) LimitBreakPool(dateMs int64) ([]HithinkLimitUpItem, error) {
	pool, err := c.LimitBreakPoolStamped(dateMs)
	return pool.Items, err
}

// LimitBreakPoolStamped 炸板池 + 上游数据时间戳。
func (c *HithinkClient) LimitBreakPoolStamped(dateMs int64) (HithinkPool, error) {
	return c.fetchPool("limit-break-pool", dateMs)
}

// fetchPool 三池通用翻页拉取（把每页回包的 data.timestamp 收成首见值随条目一并上抛）。
// 时间戳口径：取**首个非零**值并记在包上——翻页只改 page/size 不改 date_ms，各页本该同一天；
// 若翻页之间出现两个不同日期（上游换日/换批次），按"不可信"返回 0，让上层落到"不知道"分支。
// English: paged pool fetch that also surfaces the in-envelope data timestamp; conflicting page
// timestamps collapse to 0 so callers treat the payload day as unknown rather than pick one.
func (c *HithinkClient) fetchPool(name string, dateMs int64) (HithinkPool, error) {
	var all []HithinkLimitUpItem
	stamp := int64(0)
	for page := 1; ; page++ {
		p := url.Values{}
		p.Set("page", strconv.Itoa(page))
		p.Set("size", "200")
		if dateMs > 0 {
			p.Set("date_ms", strconv.FormatInt(dateMs, 10))
		}
		var out HithinkPoolPage
		if err := c.get("/api/a-share/special-data/"+name, p, &out); err != nil {
			return HithinkPool{Items: all, TimestampMs: stamp}, err
		}
		if out.Timestamp > 0 {
			if stamp != 0 && stamp != out.Timestamp {
				stamp = 0 // 页间不一致＝批次不可信，按"不知道"上交（不许挑第一页）
			} else if stamp == 0 {
				stamp = out.Timestamp
			}
		}
		all = append(all, out.Item...)
		if page >= out.Pagination.Pages || len(out.Item) == 0 {
			return HithinkPool{Items: all, TimestampMs: stamp}, nil
		}
	}
}

// HithinkLadderBoard 连板天梯单板位条目。
type HithinkLadderBoard struct {
	ThsCode     string `json:"thscode"`      // 同花顺代码（如 "600519.SH"）
	Ticker      string `json:"ticker"`       // 股票代码（6 位）
	Name        string `json:"name"`         // 股票名称
	BoardNum    int    `json:"board_num"`    // 连板数
	SealNextDay *bool  `json:"seal_nextday"` // 次日是否续封（可能 null）
	SignLevel   int    `json:"sign_level"`   // 信号强度等级
}

// LimitUpLadder 近 30 交易日连板天梯矩阵（无参数）。
// 文档：GET /api/a-share/special-data/limit-up-ladder
func (c *HithinkClient) LimitUpLadder() (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.get("/api/a-share/special-data/limit-up-ladder", url.Values{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// HithinkAnomalyItem 个股异动原因条目。
type HithinkAnomalyItem struct {
	ThsCode         string   `json:"thscode"`          // 同花顺代码（如 "600519.SH"）
	StockName       string   `json:"stock_name"`       // 股票名称
	TagName         string   `json:"tag_name"`         // 异动标签名（如 涨停/急拉）
	AnalysisContent string   `json:"analysis_content"` // 异动原因分析文本
	KeywordList     []string `json:"keyword_list"`     // 关键词列表
}

// AnomalyForStocks 批量查询个股当日异动原因（≤50 只）。
// 文档：GET /api/a-share/special-data/anomaly-analysis-stock
func (c *HithinkClient) AnomalyForStocks(thscodes []string) ([]HithinkAnomalyItem, error) {
	if len(thscodes) > 50 {
		thscodes = thscodes[:50]
	}
	p := url.Values{}
	p.Set("thscodes", joinThsCodes(thscodes))
	var out struct {
		Item []HithinkAnomalyItem `json:"item"`
	}
	if err := c.get("/api/a-share/special-data/anomaly-analysis-stock", p, &out); err != nil {
		return nil, err
	}
	return out.Item, nil
}

// AnomalyList 当日全市场异动原因列表（tagCodes 空=全部；可选 LIMIT_UP/LIMIT_DOWN/SHARP_RISE/SHARP_FALL/RAPID_RALLY/RAPID_DECLINE）。
// 文档：GET /api/a-share/special-data/anomaly-analysis-list（仅 REST）
func (c *HithinkClient) AnomalyList(tagCodes []string) ([]HithinkAnomalyItem, error) {
	p := url.Values{}
	if len(tagCodes) > 0 {
		p.Set("tag_codes", joinThsCodes(tagCodes))
	}
	var out struct {
		Item []HithinkAnomalyItem `json:"item"`
	}
	if err := c.get("/api/a-share/special-data/anomaly-analysis-list", p, &out); err != nil {
		return nil, err
	}
	return out.Item, nil
}

// ── 连板天梯结构化 ──

// HithinkLadderEntry 天梯矩阵展开后的单条（日期×板位×标的）。
type HithinkLadderEntry struct {
	TradeDate   string // 交易日（yyyyMMdd）
	BoardNum    int    // 连板数
	ThsCode     string // 同花顺代码（如 "600519.SH"）
	Name        string // 股票名称
	SealNextDay *bool  // 次日是否续封（最近交易日恒 null）
	SignLevel   int    // 信号强度等级
}

// hithinkLadderResp 连板天梯 API 原始响应结构（矩阵形式，需展开为逐条记录）。
type hithinkLadderResp struct {
	Window struct {
		Length   int      `json:"length"`    // 日期窗口长度
		DateList []string `json:"date_list"` // yyyy-MM-dd
	} `json:"window"` // 时间窗口
	Item []struct {
		Boards map[string][]struct {
			ThsCode     string `json:"thscode"`      // 同花顺代码
			Ticker      string `json:"ticker"`       // 市场代码
			Name        string `json:"name"`         // 股票名称
			BoardNum    int    `json:"board_num"`    // 连板数
			SealNextDay *bool  `json:"seal_nextday"` // 次日是否续封（最近交易日恒 null）
			SignLevel   int    `json:"sign_level"`   // 信号强度等级
		} `json:"boards"`
	} `json:"item"` // 每日条目
}

// LimitUpLadderEntries 天梯矩阵 → 展开条目（日期取 window.date_list 对应位）。
func (c *HithinkClient) LimitUpLadderEntries() ([]HithinkLadderEntry, error) {
	raw, err := c.LimitUpLadder()
	if err != nil {
		return nil, err
	}
	var resp hithinkLadderResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("hithink: 天梯解析失败: %w", err)
	}
	// 解析天梯数据：各 item 的板块映射 key 解析为梯队序号，
	// 每个标的的日期由 BoardNum 倒序映射到 DateList 中的交易日（去 '-' 为 YYYYMMDD）。
	var out []HithinkLadderEntry
	for _, it := range resp.Item {
		for key, lst := range it.Boards {
			boardNum := boardNumFromKey(key)
			for _, b := range lst {
				date := ""
				if b.BoardNum-2 >= 0 && b.BoardNum-2 < len(resp.Window.DateList) {
					idx := len(resp.Window.DateList) - 1 - (b.BoardNum - 2)
					if idx >= 0 && idx < len(resp.Window.DateList) {
						date = strings.ReplaceAll(resp.Window.DateList[idx], "-", "")
					}
				}
				// 兜底：映射失败时取最新交易日。
				if date == "" && len(resp.Window.DateList) > 0 {
					date = strings.ReplaceAll(resp.Window.DateList[len(resp.Window.DateList)-1], "-", "")
				}
				out = append(out, HithinkLadderEntry{
					TradeDate: date, BoardNum: boardNum,
					ThsCode: b.ThsCode, Name: b.Name,
					SealNextDay: b.SealNextDay, SignLevel: b.SignLevel,
				})
			}
		}
	}
	return out, nil
}

// boardNumFromKey 板位键 → 连板数（two_board=2 ... seven_over=7）。
func boardNumFromKey(k string) int {
	switch k {
	case "two_board":
		return 2
	case "three_board":
		return 3
	case "four_board":
		return 4
	case "five_board":
		return 5
	case "six_board":
		return 6
	case "seven_over":
		return 7
	}
	return 0
}

// ── 财务指标五类 + 估值快照（§E 因子输入扩充）──

// HithinkFinIndicators 财务指标（五类，value 为 string|null 保上游原始精度）。
type HithinkFinIndicators struct {
	ThsCode   string `json:"thscode"` // 同花顺代码
	Report    string `json:"report"`  // "2024-4" 格式（报告期）
	Abilities []struct {
		Ability    string `json:"ability"` // growth/profitability/solvency/operation/cash-flow
		Indicators []struct {
			IndexID string  `json:"index_id"` // 指标 ID
			Value   *string `json:"value"`    // 指标值（string 保留原始精度，可为 null）
		} `json:"indicators"`
	} `json:"abilities"` // 能力维度列表
}

// FinancialIndicators 单只标的双报告期财务指标。
// report 格式 "yyyy-N"：N=1 一季报 / 2 中报 / 3 三季报 / 4 年报。
// 文档：GET /api/a-share/financials/indicators
func (c *HithinkClient) FinancialIndicators(thsCode, report string) (*HithinkFinIndicators, error) {
	p := url.Values{}
	p.Set("thscode", thsCode)
	p.Set("report", report)
	var out HithinkFinIndicators
	if err := c.get("/api/a-share/financials/indicators", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HithinkValuationItem 估值快照条目（五个估值指标）。
type HithinkValuationItem struct {
	ThsCode string   `json:"thscode"` // 同花顺代码
	Ticker  string   `json:"ticker"`  // 市场代码（如 600519）
	Name    *string  `json:"name"`    // 股票名称（可为 null）
	PeTtm   *float64 `json:"pe_ttm"`  // 滚动市盈率 TTM
	PeMrq   *float64 `json:"pe_mrq"`  // 静态市盈率（最新报告期）
	PbMrq   *float64 `json:"pb_mrq"`  // 市净率
	PsTtm   *float64 `json:"ps_ttm"`  // 市销率 TTM
	PcfTtm  *float64 `json:"pcf_ttm"` // 市现率 TTM
}

// ValuationsSnapshot 估值快照：thscodes 批量（单请求≤100 只）。
// 文档：GET /api/a-share/valuations/snapshot
func (c *HithinkClient) ValuationsSnapshot(thscodes []string) ([]HithinkValuationItem, error) {
	if len(thscodes) > 100 {
		return nil, fmt.Errorf("hithink: 估值快照单请求最多 100 只（当前 %d）", len(thscodes))
	}
	var out struct {
		Timestamp int64                  `json:"timestamp"`
		Total     int                    `json:"total"`
		Item      []HithinkValuationItem `json:"item"`
	}
	p := url.Values{}
	p.Set("thscodes", joinThsCodes(thscodes))
	if err := c.get("/api/a-share/valuations/snapshot", p, &out); err != nil {
		return nil, err
	}
	return out.Item, nil
}
