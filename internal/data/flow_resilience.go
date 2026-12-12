// flow_resilience.go — §292 §FLOW-RESILIENCE 资金流取数韧性（2026-12-02，A8-1..A8-4）。
//
// 现场：东财 fflow 接口本身活着，但 WAF 对广州这枚 IP **间歇性**切断（观测约一半请求失败）。
// 而这条腿是纯 fail-closed：一次失败 ⇒ 本轮 market_flow_pct/flow_market_delta 为 NaN ⇒
// 资金流 blend 少一项 ⇒ 金额乘子退化、四象限变 Neutral，且盘中没有"下一次就好了"的补偿，
// 只有 60s 后重来一次（engine.flowMoneyTTL）。
//
// 四条纪律（改动前必读）：
//  1. **只对传输层失败 / 5xx / WAF 页重试**：`rc != 0` 与"上游没有这段数据"是逻辑应答，
//     重试只会把请求量翻三倍（WAF 更早掐）。判据走白名单 flowRetryable，不做"非空即重试"。
//  2. **同 scope 单飞**：N 个引擎（1:N 之后）各自每 60s 打同一族接口，若同刻并发，
//     WAF 看到的是"N 台机器同一秒各来一次"。单飞把同进程内的重复请求收敛成一次。
//  3. **重试抖动必须短于限流队列间隔**：EastMoneyLimiter 是 3/s，一次失败重试的 200–600ms
//     抖动不会把令牌桶打穿；若把抖动调到秒级，重试会排在别的请求后面，等于放大延迟。
//  4. **熔断只改 fflow 这一格**：其它东财接口（clist / stock/get / kline）仍是"连续 5 次"，
//     本文件不碰它们的判据（§292 ② 的负锁）。
//
// English: resilience helpers for the EastMoney money-flow path — bounded retry with jitter,
// single-flight per scope, and a failure-rate breaker window used only by the `fflow` path cell.
package data

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// flowAttempts 单次取数的最大尝试次数（首次 + 2 次重试）。
	// 三次独立失败概率约 0.5³≈12.5%（WAF 相关性高，实际更高，所以还要靠熔断与 LKG）。
	flowAttempts = 3
	// flowRetryMin/flowRetryMax 重试抖动区间（必须短于 EastMoneyLimiter 的队列间隔）。
	flowRetryMin = 200 * time.Millisecond
	flowRetryMax = 600 * time.Millisecond
	// flowRetryAfterCap 本进程愿意为一次 Retry-After 等待的上限。
	// 超过它就不在这条链上等，交给 registry 的冷却窗 fast-fail（§ADAPTIVE-THROTTLE §3.4）。
	flowRetryAfterCap = 5 * time.Second
	// flowFailWindow / flowFailMinSample / flowFailThreshold 失败率熔断三参数：
	// 最近 10 次里失败 ≥7 次（且至少 8 次样本）才开——比"连续 5 次"更贴合间歇切断。
	//
	// 为什么阈值是 70% 而不是"一半"：这条腿外面还套着 3 次重试（A8-1），进窗口的已经是
	// "一条链跑完仍失败"的结果。WAF 按请求独立掐 50% 时链失败率约 12.5%；真正需要熔断的是
	// "几乎每次都失败"（整条腿被掐）。阈值放到 40% 会在抖动日当天必然开闸——
	// 那正是本批要修的问题本身（熔断比上游更早把腿关掉）。
	flowFailWindow    = 10
	flowFailMinSample = 8
	flowFailThreshold = 7
	// flowBreakerPathMarker 熔断域里 fflow 的路径标记：只有 scope 含它的格子走失败率判据。
	// 用路径而不是另加后缀，是为了让**既有调用点一个字都不用改**（`MarketMoneyFlow` 的 URL 自带它）。
	flowBreakerPathMarker = "/fflow/"
)

// isFlowBreakerScope 判定某个熔断域是否属于 fflow 族（§292 A8-2 的作用域白名单）。
// 负锁：其它东财接口（clist / stock/get / kline）一律返回 false，继续按"连续 5 次"熔断。
func isFlowBreakerScope(scope string) bool {
	return strings.Contains(scope, flowBreakerPathMarker)
}

// pushFlowSample 把一次取数结果记进失败率窗口（环形覆盖，失败数随之增减）。
// 调用方必须持有 MarketAPI.emBreakerMu。
func (b *emBreaker) pushFlowSample(failed bool) {
	slot := b.total % flowFailWindow
	if b.total >= flowFailWindow {
		if b.samples[slot] {
			b.fails--
		}
	} else {
		b.n++
	}
	b.samples[slot] = failed
	if failed {
		b.fails++
	}
	b.total++
}

// flowRetryTotal 进程内累计重试次数（只增不减，供 §A8-6 读数 market_retry_count）。
// 用原子计数而不是每引擎一份：重试发生在 data 包，引擎只是读它。
var flowRetryTotal atomic.Int64

// FlowRetryTotal 返回进程启动以来的资金流重试次数（读数用）。
func FlowRetryTotal() int64 { return flowRetryTotal.Load() }

// flowRetryable 判定一次取数失败是否值得重试。
//
// 白名单式判定（只认传输层/反爬/5xx 这几类），默认不重试：
//   - `ErrFlowNoData`（上游 rc=100/102，已退市或长期停牌）——重试一百次也是没有；
//   - `eastmoney: no moneyflow-history data` / `non-numeric field` 这类解析/逻辑应答；
//   - 熔断已开（`circuit-breaker open`）——此刻重试只会立刻再 fast-fail。
func flowRetryable(err error) bool {
	if err == nil || errors.Is(err, ErrFlowNoData) {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "circuit-breaker open") {
		return false
	}
	for _, marker := range []string{
		"empty body",         // 200 + 空体（WAF 典型形态）
		"returned html",      // 200 + HTML 反爬页
		"http status 5",      // 5xx（含中继 502）
		"http status 429",    // 限流
		"timeout",            // 超时
		"eof",                // 对端直接断连（TLS RST 在 Go 里就是 EOF）
		"reset by peer",      // 连接被重置
		"tls",                // 握手失败
		"no such host",       // DNS 抖动
		"connection refused", // 端口未监听（中继重启窗口）
		"connection reset",   // 同上，另一形态
		"broken pipe",        // 写端已关
		"server misbehaving", // DNS 服务器异常
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// flowBackoff 返回第 attempt 次重试前的抖动时长（200–600ms，均匀分布）。
// 抖动而非固定间隔：多引擎/多账号同刻失败时，固定间隔会让重试再次撞在同一毫秒。
func flowBackoff(attempt int) time.Duration {
	_ = attempt
	span := int64(flowRetryMax - flowRetryMin)
	if span <= 0 {
		return flowRetryMin
	}
	return flowRetryMin + time.Duration(rand.Int63n(span+1))
}

// flowRetrySleep 返回第 attempt 次重试前的等待时长，以及"是否应当放弃本次重试"。
//
// §ADAPTIVE-THROTTLE §3.4：**先读上游的 Retry-After，再谈自己的退避**。
// 今日的形态是"上游说 60 秒后再来，我们 0.4 秒后就去"——200–600ms 的抖动退避
// 在 429 面前不是礼貌，是把一次限流升级成一段封禁。所以这里取二者的较大值：
// 上游给了明确时限就绝不早到，没给才退回原有抖动。
//
// 第二条边界：**超过一轮预算就直接放弃**，不许把打分轮按小时级 sleep 挂住。
// 这类长时限由 registry 的冷却窗接住（`Observe` 已经把 `until` 拉到 now+Retry-After，
// 之后的调用在 `Admit` 处 fast-fail），睡眠不是唯一手段。
func flowRetrySleep(err error, attempt int) (time.Duration, bool) {
	sleep := flowBackoff(attempt)
	var he *emHTTPError
	if errors.As(err, &he) && he.RetryAfter > 0 {
		if he.RetryAfter > flowRetryAfterCap {
			return 0, true
		}
		if he.RetryAfter > sleep {
			sleep = he.RetryAfter
		}
	}
	return sleep, false
}

// flowPending 一次在途取数：等待方共享同一个 done 通道与结果。
type flowPending struct {
	done chan struct{}
	res  any
	err  error
}

// flowFlight 单飞表（进程级，按 scope 分键）。零值可用。
var flowFlight = struct {
	mu    sync.Mutex
	calls map[string]*flowPending
}{calls: map[string]*flowPending{}}

// flowDo 按 scope 单飞 + 有界重试地执行一次取数。
//
// 单飞与重试的分工：单飞收敛"同刻重复请求"，重试消化"间歇失败"。两者必须同时存在——
// 只有重试会把 N 个引擎的失败叠成 3N 次请求；只有单飞则一次抖动就让本轮全部弃权。
func flowDo[T any](scope string, fn func() (T, error)) (T, error) {
	var zero T
	flowFlight.mu.Lock()
	if p, ok := flowFlight.calls[scope]; ok {
		flowFlight.mu.Unlock()
		<-p.done
		if p.err != nil {
			return zero, p.err
		}
		v, ok := p.res.(T)
		if !ok {
			return zero, fmt.Errorf("flow single-flight: scope %s result type mismatch", scope)
		}
		return v, nil
	}
	p := &flowPending{done: make(chan struct{})}
	flowFlight.calls[scope] = p
	flowFlight.mu.Unlock()

	res, err := flowWithRetry(fn)
	p.res, p.err = res, err
	flowFlight.mu.Lock()
	delete(flowFlight.calls, scope)
	flowFlight.mu.Unlock()
	close(p.done)
	return res, err
}

// flowWithRetry 执行 fn，最多 flowAttempts 次；只在 flowRetryable 为真时重试。
func flowWithRetry[T any](fn func() (T, error)) (T, error) {
	var zero T
	var err error
	for attempt := 1; attempt <= flowAttempts; attempt++ {
		var res T
		res, err = fn()
		if err == nil {
			return res, nil
		}
		if attempt == flowAttempts || !flowRetryable(err) {
			return zero, err
		}
		sleep, abandon := flowRetrySleep(err, attempt)
		if abandon {
			return zero, err
		}
		flowRetryTotal.Add(1)
		time.Sleep(sleep)
	}
	return zero, err
}
