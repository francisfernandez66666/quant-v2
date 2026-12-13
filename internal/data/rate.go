// Package data — 令牌桶限流器（2026-12-03 §EM-PRIORITY 起支持优先级）。
//
// 两类失败模式决定了这里的设计，改之前先读：
//  1. **锁内 sleep**：旧实现在令牌不足时先解锁再 sleep，看似不阻塞别人，但**没有队列**——
//     谁先醒来谁先拿，长队列里高优先级请求会被随机人群饿死（12-02 单日 52,451 次东财限流等待，
//     大盘量能被个股 K 线挤在后面）。
//  2. **拆桶**：按优先级拆成三条独立桶会让空闲优先级浪费预算（P2 空着时 P0 也只剩 1/s），
//     且总速率要人工配平。所以本实现**只加优先级、不拆预算**：一个桶 3/s 不变。
//
// 现在：入队（组内 FIFO）→ 单发牌器按"有效优先级"发令牌。低优先级等待超过 aging（2s）
// 会被临时提升到中档，防止持续高优先级流量把低优先级饿死（饿死比慢更糟：一个 PE/行业请求
// 卡 10 分钟会把整轮打分拖过交易时段）。
//
// English: one bucket, one dispatcher, priority queue with aging. The total rate is unchanged;
// only the *order* of service is now priority-aware (P0 market/index, P1 holdings, P2 default).
package data

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Priority 限流优先级：数值越大越先拿令牌。
type Priority int

const (
	// PrioLow P2：默认档（其它池股/PE/行业/板块）。
	PrioLow Priority = iota
	// PrioNormal P1：持仓票相关腿（行业/必要快照）。
	PrioNormal
	// PrioHigh P0：指数行情与大盘量能（交易决策的硬前置）。
	PrioHigh
)

// rateAging 低优先级等待超过该时长后按中档调度一次（防饿死）。
// 2s 的取法：东财 3/s 下正常排队间隔 ≈333ms，2s ≈ 6 个发放周期；
// 再长会让"一次 PE 查询"横跨整轮打分，再短则起不到优先级该有的作用。
const rateAging = 2 * time.Second

// rateWaiter 一个排队中的取令牌请求。ch 由发牌器 close，等待方 <-ch 即获得令牌。
type rateWaiter struct {
	prio Priority
	seq  uint64
	at   time.Time
	ch   chan struct{}
}

// RateLimiter 令牌桶限流器（单桶 + 优先级队列）。
type RateLimiter struct {
	mu     sync.Mutex // 保护令牌计数与队列
	tokens float64    // 当前可用令牌数
	rate   float64    // 每秒补充速率
	burst  float64    // 桶容量（最大突发）
	last   time.Time  // 上次补充时间
	name   string     // 限流器名称（日志标识）

	q      []*rateWaiter // 等待队列（未按优先级排序，发牌时挑）
	seq    uint64        // 入队序号（组内 FIFO 依据）
	notify chan struct{} // 容量 1：入队时唤醒发牌器

	// 读数：各档等待次数与最长等待（毫秒），供日志/门禁观测。
	waitLow    int64
	waitNormal int64
	waitHigh   int64
	maxWaitMs  int64
}

// NewRateLimiter 创建指定速率的限流器，并启动唯一的发牌协程。
func NewRateLimiter(name string, ratePerSec, burst float64) *RateLimiter {
	rl := &RateLimiter{
		tokens: burst,
		rate:   ratePerSec,
		burst:  burst,
		last:   time.Now(),
		name:   name,
		notify: make(chan struct{}, 1),
	}
	go rl.dispatch()
	return rl
}

// DisableAll 置 true 时所有限流器 Wait() 直接返回。
// 仅供测试使用（e2e/mock 网络下避免被限流拖慢）。
var DisableAll bool

// Wait 取一个令牌（低优先级）。保留旧签名：所有既有调用点行为不变，只是多了排队语义。
func (rl *RateLimiter) Wait() { rl.WaitPrio(PrioLow) }

// WaitPrio 按优先级取一个令牌；同档内 FIFO，跨档高优先级先发。
func (rl *RateLimiter) WaitPrio(p Priority) {
	if DisableAll {
		return
	}
	w := &rateWaiter{prio: p, at: time.Now(), ch: make(chan struct{})}
	rl.mu.Lock()
	rl.seq++
	w.seq = rl.seq
	rl.q = append(rl.q, w)
	rl.mu.Unlock()
	// 唤醒发牌器（缓冲 1，重复唤醒无害）
	select {
	case rl.notify <- struct{}{}:
	default:
	}
	<-w.ch

	waited := time.Since(w.at)
	if waited >= 50*time.Millisecond {
		log.Printf("[rate] %s 限流等待 %v", rl.name, waited.Truncate(time.Millisecond))
	}
	rl.recordWait(p, waited)
}

// recordWait 累加分档等待读数（只在等出可见时长时统计，毫秒级以下不记，避免把读数撑大）。
func (rl *RateLimiter) recordWait(p Priority, d time.Duration) {
	ms := d.Milliseconds()
	if ms <= 0 {
		return
	}
	switch p {
	case PrioHigh:
		atomic.AddInt64(&rl.waitHigh, 1)
	case PrioNormal:
		atomic.AddInt64(&rl.waitNormal, 1)
	default:
		atomic.AddInt64(&rl.waitLow, 1)
	}
	for {
		cur := atomic.LoadInt64(&rl.maxWaitMs)
		if ms <= cur || atomic.CompareAndSwapInt64(&rl.maxWaitMs, cur, ms) {
			break
		}
	}
}

// Stats 返回分档等待计数与最长等待（毫秒）。用于日志与门禁断言，不参与任何判定。
func (rl *RateLimiter) Stats() (low, normal, high, maxMs int64) {
	return atomic.LoadInt64(&rl.waitLow), atomic.LoadInt64(&rl.waitNormal),
		atomic.LoadInt64(&rl.waitHigh), atomic.LoadInt64(&rl.maxWaitMs)
}

// dispatch 唯一的令牌发牌器：按有效优先级挑一个等待者，发一枚令牌后继续。
func (rl *RateLimiter) dispatch() {
	// §TZ-QUIET-START（2026-12-13）：先等首个入队者再读时钟。包初始化期就调 time.Now 会与
	// 测试里固定 time.Local 的赋值竞争（-race 判数据竞争，CI 稳定红）；空队列时空转一帧
	// 本来就补不到任何令牌，语义不变。
	// English: wait for the first waiter before touching the clock — reading time.Now during package
	// init races with tests that pin time.Local under -race; an empty queue refills nothing anyway.
	<-rl.notify
	for {
		rl.mu.Lock()
		now := time.Now()
		rl.refillLocked(now)
		w := rl.pickLocked(now)
		if w != nil && rl.tokens >= 1 {
			rl.tokens--
			rl.removeLocked(w)
			close(w.ch)
			rl.mu.Unlock()
			continue
		}
		// 队列非空但没有令牌：算出"再补 1 枚需要多久"，睡到那时或被新入队唤醒。
		var wait time.Duration
		if len(rl.q) > 0 && rl.rate > 0 {
			wait = time.Duration((1 - rl.tokens) / rl.rate * float64(time.Second))
			if wait < time.Millisecond {
				wait = time.Millisecond
			}
		}
		rl.mu.Unlock()

		if wait <= 0 {
			<-rl.notify // 队列空：等到有人入队
			continue
		}
		select {
		case <-time.After(wait):
		case <-rl.notify: // 新入队者可能优先级更高，立刻重算
		}
	}
}

// refillLocked 按流逝时间补令牌并截断到桶容量（调用方持锁）。
func (rl *RateLimiter) refillLocked(now time.Time) {
	elapsed := now.Sub(rl.last).Seconds()
	if elapsed <= 0 {
		return
	}
	rl.last = now
	rl.tokens += elapsed * rl.rate
	if rl.tokens > rl.burst {
		rl.tokens = rl.burst
	}
	if rl.tokens < 0 {
		rl.tokens = 0
	}
}

// pickLocked 挑出下一个该被服务的等待者：有效优先级最高者，同档取最早入队。
// 低优先级等待超 aging 时按中档比较（aging 只影响比较，不改其记录档位）。
func (rl *RateLimiter) pickLocked(now time.Time) *rateWaiter {
	var best *rateWaiter
	bestPrio := Priority(-1)
	for _, w := range rl.q {
		p := w.prio
		if p == PrioLow && now.Sub(w.at) >= rateAging {
			p = PrioNormal
		}
		if p > bestPrio || (p == bestPrio && best != nil && w.seq < best.seq) {
			best, bestPrio = w, p
		}
	}
	return best
}

// removeLocked 从队列摘掉指定等待者（调用方持锁）。
func (rl *RateLimiter) removeLocked(target *rateWaiter) {
	for i, w := range rl.q {
		if w == target {
			rl.q = append(rl.q[:i], rl.q[i+1:]...)
			return
		}
	}
}

var (
	TushareLimiter   = NewRateLimiter("tushare", 2, 6)   // 120/min官方限制，2/s均值，允许6突发
	SinaLimiter      = NewRateLimiter("sina", 30, 60)    // 30/s，60突发
	EastMoneyLimiter = NewRateLimiter("eastmoney", 3, 5) // 3/s，5突发（总量不变，§EM-PRIORITY 只加优先级）
	THSLimiter       = NewRateLimiter("ths", 8, 12)      // 8/s，12突发
	TencentLimiter   = NewRateLimiter("tencent", 10, 20) // 10/s，20突发
	CLSLimiter       = NewRateLimiter("cls", 3, 5)       // 3/s，5突发
	YahooLimiter     = NewRateLimiter("yahoo", 5, 8)
)

// ── §ADAPTIVE-THROTTLE 运行态写口（2026-12-12）──────────────────────────────
//
// registry 需要把"健康/异常"变成真实的令牌速率：Normal 档必须等价于今天的常量，
// Fast 档回到 baseRate，Slow/Floor 按比例降。写口只有下面三个，且都必须持同一把 mu，
// 写完敲 notify——不敲的话发牌器还在按旧速率睡的 select 里，降速会多放一枚、加速会白等一轮。

// SetRate 运行时改补充速率（每秒令牌数；<=0 忽略）。
func (rl *RateLimiter) SetRate(ratePerSec float64) {
	if rl == nil || ratePerSec <= 0 {
		return
	}
	rl.mu.Lock()
	rl.rate = ratePerSec
	rl.mu.Unlock()
	select {
	case rl.notify <- struct{}{}: // 唤醒发牌器重算等待时长
	default:
	}
}

// SetBurst 运行时改桶容量（<1 夹到 1；写后把多余令牌截掉）。
func (rl *RateLimiter) SetBurst(burst float64) {
	if rl == nil {
		return
	}
	if burst < 1 {
		burst = 1
	}
	rl.mu.Lock()
	rl.burst = burst
	if rl.tokens > burst {
		rl.tokens = burst
	}
	rl.mu.Unlock()
	select {
	case rl.notify <- struct{}{}:
	default:
	}
}

// Rate 读当前补充速率（只读，不参与判定）。
func (rl *RateLimiter) Rate() float64 {
	if rl == nil {
		return 0
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.rate
}

// Burst 读当前桶容量（只读）。
func (rl *RateLimiter) Burst() float64 {
	if rl == nil {
		return 0
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.burst
}

// ConcGate 容量可变的并发闸（§ADAPTIVE-THROTTLE §3.3.5）。
//
// 为什么不用 channel 信号量：Slow/Floor 档要把并发减半/降到 1，而 channel 定长没法缩容；
// 这里用计数 + 等待者队列，SetCap 缩容时只是"暂时不再放行"，扩容/释放时唤醒等待者。
type ConcGate struct {
	mu      sync.Mutex
	cap     int
	used    int
	waiters []chan struct{}
}

// NewConcGate 建一个指定容量的闸（<1 夹到 1）。
func NewConcGate(capacity int) *ConcGate {
	if capacity < 1 {
		capacity = 1
	}
	return &ConcGate{cap: capacity}
}

// SetCap 调整容量：扩容时按 FIFO 唤醒至多 (cap-used) 个等待者。
func (g *ConcGate) SetCap(capacity int) {
	if g == nil {
		return
	}
	if capacity < 1 {
		capacity = 1
	}
	g.mu.Lock()
	g.cap = capacity
	g.wakeLocked()
	g.mu.Unlock()
}

// Acquire 取一个并发槽；ctx 取消时返回错误（不泄漏槽位）。
//
// 槽位记账的**唯一**约定（2026-12-12 收尾轮修）：被唤醒者不再自增 `used`——
// `Release`/`SetCap` 在 close(ch) 的同时已经把这一格预占给它了。旧写法两边都自增，
// 被唤醒者回到 `used >= cap` 判断时看到的是"自己刚占掉"的计数 ⇒ 条件仍成立 ⇒
// 重新排队等待 ⇒ **等待者永远拿不到槽位**（容量 1 的闸直接死锁，容量 N 的闸每争用一次
// 就永久少放行一格）。表现是上游请求被无声串行化：不报错、无读数，只有越来越慢。
func (g *ConcGate) Acquire(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	if g.used < g.cap {
		g.used++
		g.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	g.waiters = append(g.waiters, ch)
	g.mu.Unlock()

	select {
	case <-ch:
		// 槽位已由唤醒方预占，直接进入（不再自增 used）。
		return nil
	case <-ctx.Done():
		g.mu.Lock()
		if g.removeWaiterLocked(ch) {
			// 还在队列里：没被唤醒，也就没有预占，直接走。
			g.mu.Unlock()
			return ctx.Err()
		}
		// 已被唤醒（槽位已预占）但调用方不要了：归还并唤醒下一位，否则这一格永远空着。
		g.releaseLocked()
		g.mu.Unlock()
		return ctx.Err()
	}
}

// removeWaiterLocked 把等待者从队列摘掉，返回"确实摘到了"。
//
// 返回 false 有两种含义：不在队列里（已被 SetCap/Release 唤醒，槽位已预占）或已被别人摘走。
// 两种都必须由调用方按"已预占"处理，否则会漏还一格。
func (g *ConcGate) removeWaiterLocked(target chan struct{}) bool {
	for i, w := range g.waiters {
		if w == target {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			return true
		}
	}
	return false
}

// wakeLocked 在容量允许时按 FIFO 唤醒等待者，并**为每个被唤醒者预占一格**（调用方持锁）。
// 预占是这套记账的核心：唤醒方负责 `used++`，被唤醒方只负责干活与归还。
func (g *ConcGate) wakeLocked() {
	for g.used < g.cap && len(g.waiters) > 0 {
		ch := g.waiters[0]
		g.waiters = g.waiters[1:]
		close(ch)
		g.used++ // 唤醒即占位：被唤醒者不再自增
	}
}

// releaseLocked 归还一格并补唤醒（调用方持锁）。
func (g *ConcGate) releaseLocked() {
	if g.used > 0 {
		g.used--
	}
	g.wakeLocked()
}

// Release 归还一个并发槽并唤醒队首等待者（nil-safe，便于 defer gate.Release）。
func (g *ConcGate) Release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.releaseLocked()
	g.mu.Unlock()
}
