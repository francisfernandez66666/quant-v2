// 新闻腿的 §ADAPTIVE-THROTTLE 接缝（2026-12-12）。
//
// 财联社 / 新浪 / 东财 / 同花顺四条新闻取数腿此前只有各自的间距限流器（CLSLimiter 等），
// 上游 429/503 或集体反爬时没有任何"这一条腿现在不该打"的共享状态：一轮探测会把三条腿
// 同时打到同一个正在冷却的上游上。这里把四条腿接进进程级节流表（`Throttle()`），
// 与行情/资金流/LLM 腿共用同一套 AIMD 判据——**冷却与限速一律按 scope 隔离**，
// 绝不影响别的上游、也绝不产生停机动作（停的能力只属于 emBreakers）。
//
// 分类口径与 §3.3.2 转移表一一对应：
//   - 网络/TLS 错误、HTTP 非 200（429/402/403 除外）、解析失败 ⇒ 故障（降档 + 冷却）
//   - 429/402/403 ⇒ 配额（只降速、不降档；冷却取 max(缺省, Retry-After)）
//   - 200 但零条目 ⇒ no_data（记成功次数但不给加速额度，不冷却）
//   - 200 且有条目 ⇒ 成功（连续成功可加速回基准甚至越过基准）
//
// English: §ADAPTIVE-THROTTLE seam for the four cloud news legs (CLS/Sina/EastMoney/THS).
// Cooldowns and rate limits are per-scope, never global, and never stop requests.
package data

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"quant-trading-v2/internal/httpx"
)

// 四条新闻腿的 scope 名（单点定义；`/api/status.throttle` 与测试都从这里取值）。
const (
	newsScopeCLS  = "cls:news"  // 财联社电报
	newsScopeSina = "sina:news" // 新浪财经滚动快讯
	newsScopeEM   = "em:news"   // 东方财富快讯
	newsScopeTHS  = "ths:news"  // 同花顺快讯（含分页历史追回，共用一个健康键）
)

// newsProbeScopes 是参与新闻探测节拍计算的全部 scope（清单只此一处）。
var newsProbeScopes = []string{newsScopeTHS, newsScopeCLS, newsScopeSina, newsScopeEM}

// ConfigureNewsScopes 把四条新闻腿**真实在用的**出厂配额登记进 registry。
//
// 为什么必须显式登记（方案 §12.5 遗留项收口）：`Configure` 缺省零调用时，四条腿的
// `base_rate/base_burst` 会统一落到 data 包的默认档案 3/5，而它们实际用的是
// CLSLimiter 3/5、SinaLimiter 30/60、EastMoneyLimiter 3/5、THSLimiter 8/12。
// 读数于是把一条 30/s 的腿报成 3/s——`rate == base_rate` 这个"健康"判据还在，
// 但两边同时错到同一个值，运维照着读数判断配额余量就会判错。
//
// 取值**从 limiter 自己派生**（`Rate()`/`Burst()`），不写第二份字面量：将来调 SinaLimiter
// 的出厂值，这里自动跟随；写死的话两份数迟早漂开。
// 并发槽沿用 `throttleBaseConc`（＝今天的缺省，不改变任何实际并发上限）——按腿逐个定
// conc 属于"并发策略"决策，不在本次收口范围内（改动会真实影响新闻抓取的并发度）。
func ConfigureNewsScopes() {
	reg := Throttle()
	for _, leg := range []struct {
		scope   string
		limiter *RateLimiter
	}{
		{newsScopeCLS, CLSLimiter},
		{newsScopeSina, SinaLimiter},
		{newsScopeEM, EastMoneyLimiter},
		{newsScopeTHS, THSLimiter},
	} {
		if leg.limiter == nil {
			continue
		}
		reg.Configure(leg.scope, leg.limiter.Rate(), leg.limiter.Burst(), throttleBaseConc)
	}
}

// NewsProbeInterval 返回新闻探测的当前间隔：取四条新闻腿里**最慢**的那一个。
//
// 任一条上游在降速/地板档，整体就跟着放慢（宁可慢一轮，也不去打正在拒绝我们的上游）；
// 四条腿全部健康时可整体进 Fast 档（比今天更快发现新闻）。
// normal 必须传**今日的固定周期**（零回归锚）：开关关闭或 scope 未登记时 TTL 恒返 normal，
// 于是关态与本接缝之前逐字节一致。
func NewsProbeInterval(normal, slow, floor time.Duration) time.Duration {
	out := time.Duration(0)
	for _, s := range newsProbeScopes {
		if ttl := Throttle().TTL(s, normal, slow, floor); ttl > out {
			out = ttl
		}
	}
	if out <= 0 {
		return normal
	}
	return out
}

// admitNews 申请一次新闻腿调用许可。返回的 release 必须被调用一次。
//
// 冷却窗内**fast-fail**：把 ErrThrottled 包成普通错误返回，绝不 sleep、绝不占 goroutine。
// 新闻是"下一轮还有机会"的腿，等上游不如让本轮空转（上层 HasNewNews/分页会自然重试）。
func admitNews(scope string) (func(), error) {
	release, err := Throttle().Admit(context.Background(), scope)
	if err != nil {
		return func() {}, fmt.Errorf("news throttled (%s): %w", scope, err)
	}
	return release, nil
}

// observeNewsBody 登记一次"已经拿到 200 响应体"的结果。
// 解析失败按故障记（多半是反爬 HTML 或接口改版），零条目按 no_data 记。
func observeNewsBody(scope string, items []NewsItem, err error) {
	switch {
	case err != nil:
		Throttle().Observe(scope, Outcome{Fail: true})
	case len(items) == 0:
		Throttle().Observe(scope, Outcome{NoData: true})
	default:
		Throttle().Observe(scope, Outcome{OK: true})
	}
}

// observeNewsHTTP 登记一次非 200 响应：429/402/403 走配额分支并采纳 Retry-After，其余按故障。
// 文案与既有日志无关（本函数只写节流表，不动任何读数面）。
func observeNewsHTTP(scope string, resp *http.Response) {
	o := Outcome{
		Code:       resp.StatusCode,
		RetryAfter: httpx.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusPaymentRequired, http.StatusForbidden:
		// 配额信号：只降速不降档（quota() 会由 Code 推出，这里显式不设 Fail）。
	default:
		o.Fail = true
	}
	Throttle().Observe(scope, o)
}

// observeNewsError 登记一次网络层失败（连接重置/TLS/超时）。上游没给状态码 ⇒ 纯故障。
func observeNewsError(scope string) {
	Throttle().Observe(scope, Outcome{Fail: true})
}

// observeNewsEMError 登记东财新闻腿的失败：东财走共享熔断接缝，HTTP 状态被包成
// *emHTTPError 返回，这里把它翻成与别家新闻腿同形的配额/故障分类（429/402/403 = 配额）。
// English: classify an EastMoney news failure, reusing the shared emHTTPError status.
func observeNewsEMError(err error) {
	var he *emHTTPError
	if errors.As(err, &he) {
		o := Outcome{Code: he.Status, RetryAfter: he.RetryAfter}
		switch he.Status {
		case http.StatusTooManyRequests, http.StatusPaymentRequired, http.StatusForbidden:
		default:
			o.Fail = true
		}
		Throttle().Observe(newsScopeEM, o)
		return
	}
	Throttle().Observe(newsScopeEM, Outcome{Fail: true})
}
