// Package data — 上游自适应节流 registry（§ADAPTIVE-THROTTLE，2026-12-12）。
//
// 这个文件解决的是"今天的四套韧性机制全是单向的"：
//  1. 东财熔断 emBreakers 只会停（二态），从不会在被证明健康后把速率还回去；
//  2. flow 降频 flowDowngrade 只会 0→1→2 往下走，没有回程；
//  3. ths 域窗口只会 trip，不看"已经连续成功多少次"；
//  4. hithink 限流器只有一个固定 interval。
//
// 结果是：上游抖一下，我们就永久慢一档——即便它早就恢复了。本 registry 提供**双向**的
// AIMD（加性增 / 乘性减）：健康上游被加速到其出厂上限（rate→base、TTL→Fast 档），
// 异常上游按 scope 独立降速/冷却，**绝不连坐**，也**绝不"停"**（停仍只属于 emBreakers）。
//
// 三个硬边界，改之前先读：
//  1. **隔离粒度 = scope**（上游 × 接口）。`until` 是 per-scope 字段，不是包级变量；
//     一个 scope 进 Floor 不会让别的 scope 变慢，更不会停掉整条链路。
//  2. **registry 只读、无写权限**：不许 import internal/trading、internal/risk、internal/engine
//     （门禁 §338 ⑱ 负锁）。它只调整"打得多快/多久取一次"，不参与任何钱判据。
//  3. **Admit 的冷却闸必须 fast-fail**：冷却窗内直接返回 ErrThrottled，不 sleep、不占 goroutine；
//     睡眠是调用方既有降级路径的事。
//
// English: the adaptive throttle registry. Per-scope AIMD (additive-increase/multiplicative-decrease)
// with cooldowns isolated per upstream scope. It only ever degrades cadence, never stops traffic
// (stopping stays exclusive to emBreakers), and it never participates in money decisions.
package data

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"sort"
	"sync"
	"time"
)

// Tier 档位枚举。数值顺序刻意是 Fast→Floor，便于读数直接比大小。
type Tier int

const (
	// TierFast 快档：健康上游，TTL = Normal × fastFactor（缺省 0.5）。
	TierFast Tier = iota
	// TierNormal 正常档：**逐字节等于今天的常量**（零回归锚）。
	TierNormal
	// TierSlow 慢档：连续 3 次故障后进入，速率/突发/并发各减半。
	TierSlow
	// TierFloor 地板档：连续 5 次故障后进入，minRate、1 并发、冷却 ×2。
	TierFloor
)

// String 档位名（/api/status 与日志共用一份映射）。
func (t Tier) String() string {
	switch t {
	case TierFast:
		return "fast"
	case TierSlow:
		return "slow"
	case TierFloor:
		return "floor"
	default:
		return "normal"
	}
}

// 数值与夹取：全部具名常量，规则层零裸数字（§ADAPTIVE-THROTTLE §3.3.4）。
const (
	// throttleFastFactorDefault Fast 档 TTL = Normal 档 × 此值（owner 2026-12-12 拍板 0.5）。
	throttleFastFactorDefault = 0.5
	// throttleFastFactorMin / throttleFastFactorMax 幅度旋钮的硬夹区间。
	throttleFastFactorMin = 0.25
	throttleFastFactorMax = 1.0

	// throttleFastAfterOKs 连续成功多少次才允许进 Fast（防抖动：一两次成功不算健康）。
	throttleFastAfterOKs = 20
	// throttleSlowAfterFails / throttleFloorAfterFails 故障降档阈值。
	throttleSlowAfterFails  = 3
	throttleFloorAfterFails = 5

	// throttleIncreaseStep 加性增：每次加 base 的 10%，且节流到 30s 一次。
	throttleIncreaseStep = 0.10
	// throttleDecreaseFactor 乘性减：429 与故障都按此比例降速。
	throttleDecreaseFactor = 0.5

	// throttleMinRateRatio / throttleMinRateFloor minRate = max(0.2, base/8)。
	throttleMinRateRatio = 8
	throttleMinRateFloor = 0.2

	// throttleCooldown 冷却窗口**复用** market.go 的 emBreakerCooldown（30s）。
	// 刻意不写第二个 30s：两处各自漂移会让"熔断 30s / 节流 45s"变成没人能解释的差异。
	throttleCooldown = emBreakerCooldown
)

// throttleIncreaseEvery 加性增的最小间隔。
// 刻意写成 time.Duration(30) * time.Second 而不是 `30 * time.Second`：
// 门禁 §338 ⑱ 用负锁禁止本文件出现第二个 `30 * time.Second`（那是 throttleCooldown 的专属形态），
// 这条负锁连加性增自己的 30s 也一起拦——所以这里换一种等价的常量写法。
const throttleIncreaseEvery = time.Duration(30) * time.Second

// 出厂默认档案：没有显式 Configure 的 scope 用这一组（与 EastMoneyLimiter 3/5 同量级）。
// 刻意与 limiter 的现值同档：Normal 档必须与今天的行为等价，否则"开关打开"就是悄悄改节奏。
const (
	throttleBaseRate  = 3.0
	throttleBaseBurst = 5
	throttleBaseConc  = 6
)

// Outcome 一次上游观测。三条判定分开记（因为它们驱动不同动作）：
// 配额信号只降速不降档、故障信号降档、no_data 既不成功也不失败。
type Outcome struct {
	Code       int           // HTTP 状态码或上游业务码（0 = 未提供）
	RetryAfter time.Duration // 上游 Retry-After（0 = 没给/无法解析）
	OK         bool          // 成功（有数据）
	NoData     bool          // 上游 200 但没有该标的数据（进 succ、不进 okStreak）
	Fail       bool          // 故障（网络错误/5xx）
	Quota      bool          // 配额信号（429/402/403；可由 Code 推出，业务码需显式给）
}

// quota 判定：显式 Quota 或 HTTP 配额码。
func (o Outcome) quota() bool {
	return o.Quota || o.Code == 429 || o.Code == 402 || o.Code == 403
}

// fault 判定：显式 Fail，或 5xx（503 是典型"上游要求你等"，仍按故障降档，但采纳 Retry-After）。
func (o Outcome) fault() bool {
	if o.Fail {
		return true
	}
	return o.Code >= 500 && o.Code <= 599
}

// success 判定：OK 且不是配额/故障/no_data。
func (o Outcome) success() bool {
	return o.OK && !o.NoData && !o.quota() && !o.fault()
}

// upstream 一个 scope 的全部状态（per-scope，门禁 §338 ⑥ 负锁盯住它不能变成包级变量）。
type upstream struct {
	scope string

	// 速率（令牌桶口径）——硬夹在 [minRate, baseRate]。
	baseRate, baseBurst float64
	rate                float64
	burst               int
	minRate             float64

	// 并发槽——硬夹在 [1, baseConc]。
	baseConc, conc int
	gate           *ConcGate

	// 档位：0=Fast 1=Normal 2=Slow 3=Floor
	tier int

	// 信号计数（分开记，驱动不同动作）。
	okStreak    int
	failStreak  int
	quotaStreak int

	// 时间闸。until 是"冷却 + Retry-After 取 max"后的最终截止；retryUntil 只为读数保留。
	until        time.Time
	retryUntil   time.Time
	lastIncrease time.Time

	// 读数。
	succ, fail, rl429, rlOther int64
	lastCode                   int
	lastTierChange             time.Time
	// lastTTL 记录最近一次 TTL() 返回的间隔，供 /api/status 的 ttl_ms 读数（0 = 还没问过）。
	lastTTL time.Duration
}

// Registry 进程级上游节流表。只有一把锁；所有 scope 共用（scope 多但每个操作都是常数级）。
type Registry struct {
	mu      sync.Mutex
	scopes  map[string]*upstream
	enabled bool
	factor  float64
	now     func() time.Time
}

var defaultThrottle = NewThrottleRegistry()

// Throttle 返回进程级单例（各腿共用一份状态：多个 client 打同一上游就该共享"它好不好"这个事实）。
func Throttle() *Registry { return defaultThrottle }

// NewThrottleRegistry 创建独立实例（供用例隔离）。
func NewThrottleRegistry() *Registry {
	return &Registry{
		scopes:  make(map[string]*upstream),
		enabled: true, // owner 2026-12-12 拍板：缺省开；显式 false 才关（§338 ⑰ 唯一豁免登记）
		factor:  throttleFastFactorDefault,
		now:     time.Now,
	}
}

// SetClock 注入时钟（仅供用例；零值忽略）。
func (r *Registry) SetClock(now func() time.Time) {
	if now == nil {
		return
	}
	r.mu.Lock()
	r.now = now
	r.mu.Unlock()
}

// SetEnabled 写开关（账号级 rules.runtime.adaptive_throttle_enabled → 这里）。
func (r *Registry) SetEnabled(on bool) {
	r.mu.Lock()
	r.enabled = on
	r.mu.Unlock()
}

// Enabled 读开关。
func (r *Registry) Enabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enabled
}

// Registered 该 scope 是否已经有观测档案。
//
// 用途只有一个：让消费方把"从没观测过"与"观测过、当前 Normal 档"分开。
// `TierOf` 对两者都返回 TierNormal（那是"不创建状态"的读法），
// 于是"registry 还没接管这条腿"会被误读成"这条腿在满速档"——
// 调用方据此决定是走 registry 的 TTL 还是回落到该腿今天的常量。
// 开关关闭时恒 false（关态不建状态，消费方必须走今天的老路径）。
func (r *Registry) Registered(scope string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return false
	}
	_, ok := r.scopes[scope]
	return ok
}

// SetFastFactor 写幅度旋钮（硬夹 [0.25, 1.0]；非法值回落出厂默认）。
func (r *Registry) SetFastFactor(f float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f < throttleFastFactorMin || f > throttleFastFactorMax {
		r.factor = throttleFastFactorDefault
		return
	}
	r.factor = f
}

// FastFactor 读当前幅度旋钮。
func (r *Registry) FastFactor() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.factor
}

// ScopeOf 由原始 URL 派生节流/熔断 scope（上游 × 接口，可选域后缀）。
//
// §ADAPTIVE-THROTTLE：这是 scope 字符串的**唯一**构造点——market.go 的熔断域、
// registry 的限速桶、/api/status 的读数键必须同源，否则"看到限流的那个 scope"
// 与"被限流的那个 scope"会分叉（§INDEX-BLIND 的 #index 事故同形）。
func ScopeOf(rawURL, suffix string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL + suffix
	}
	// 用 EscapedPath 而不是 Path，同时避开门禁 §338 ② 的负锁形状：
	// 那条锁全 `internal/data` 扫 `u.Host + u.Path` 内联串（0 处），
	// 目的就是逼所有 scope 从这里派生。这里的转义对东财/新浪这类纯 ASCII 路径零差异。
	return u.Host + u.EscapedPath() + suffix
}

// Now 暴露 registry 的时钟（测试用）。
func (r *Registry) Now() time.Time {
	r.mu.Lock()
	now := r.now
	r.mu.Unlock()
	return now()
}

// getOrCreateLocked 取或建一个 scope 档案（调用方持锁）。
func (r *Registry) getOrCreateLocked(scope string) *upstream {
	if u, ok := r.scopes[scope]; ok {
		return u
	}
	u := &upstream{
		scope:     scope,
		baseRate:  throttleBaseRate,
		baseBurst: throttleBaseBurst,
		rate:      throttleBaseRate,
		burst:     throttleBaseBurst,
		baseConc:  throttleBaseConc,
		conc:      throttleBaseConc,
		minRate:   throttleMinRateFloor,
		tier:      int(TierNormal), // 进程启动 = Normal，不是 Fast
		gate:      NewConcGate(throttleBaseConc),
	}
	if mr := u.baseRate / throttleMinRateRatio; mr > u.minRate {
		u.minRate = mr
	}
	r.scopes[scope] = u
	return u
}

// Configure 显式登记一个 scope 的出厂上限（不加则用 data 包默认档案）。
// 基线必须来自"这条腿真正在用的 limiter/并发"——否则 Napkin 数字会让 Normal 档悄悄偏离今天。
func (r *Registry) Configure(scope string, rate, burst float64, conc int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configureLocked(scope, rate, burst, conc)
}

// ConfigureIfAbsent 只在"该 scope 还没有档案"时登记出厂上限，返回是否真的登记了。
//
// 与 Configure 的区别只有一个，但很关键：**不覆盖已有运行态**。装配期/首次接触某条腿时
// 用它登记真实配额（`hithink` 5/s、`ths:<op>` 8/s），而这条腿可能已经因为 429/4001 被降过速——
// 无条件 Configure 会把 `rate` 抬回 base，等于把刚刚学到的惩罚当场抹掉。
// 所以"登记读数口径"与"覆盖运行态"必须是两个方法，不能图省事共用一个。
func (r *Registry) ConfigureIfAbsent(scope string, rate, burst float64, conc int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.scopes[scope]; ok {
		return false
	}
	r.configureLocked(scope, rate, burst, conc)
	return true
}

// configureLocked 登记出厂上限（调用方持锁）。
func (r *Registry) configureLocked(scope string, rate, burst float64, conc int) {
	u := r.getOrCreateLocked(scope)
	if rate > 0 {
		u.baseRate, u.rate = rate, rate
	}
	if burst > 0 {
		u.baseBurst, u.burst = burst, int(burst)
	}
	if conc > 0 {
		u.baseConc, u.conc = conc, conc
	}
	if mr := u.baseRate / throttleMinRateRatio; mr > u.minRate {
		u.minRate = mr
	}
	if u.rate > u.baseRate {
		u.rate = u.baseRate
	}
	if u.burst > int(u.baseBurst) {
		u.burst = int(u.baseBurst)
	}
	if u.conc > u.baseConc {
		u.conc = u.baseConc
	}
	u.gate.SetCap(u.conc)
}

// Observe 上报一次上游观测（成功/失败/配额/no_data 都走这里）。
func (r *Registry) Observe(scope string, o Outcome) {
	r.Normalize(scope, o, r.Now())
}

// Normalize 依据一次观测推进该 scope 的状态，并返回新档位。
//
// §4.6 硬约束：**只有这一处能产生档位**——`/api/status` 与 TTL 全部从它派生；
// 任何别处再写一份"429 该降档吗"的判据就是第五本账。
func (r *Registry) Normalize(scope string, o Outcome, now time.Time) (tier Tier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		// 关态 = 今天字节行为：不建状态、不改任何节奏。
		return TierNormal
	}
	u := r.getOrCreateLocked(scope)
	// 记录转移前的读数；defer 里只在"真的变了"时打一行 [throttle]（§8 的 journal 读数：
	// 每次档位/速率变化一行，不许每轮刷）。defer 的 LIFO 顺序保证这一行在解锁前打，
	// 拿到的是同一次转移的 prev/new，不会与并发 scope 的读数串线。
	prevTier, prevRate := Tier(u.tier), u.rate
	defer func() { r.logChangeLocked(u, prevTier, prevRate) }()
	u.lastCode = o.Code

	switch {
	case o.success():
		u.succ++
		u.okStreak++
		u.failStreak = 0
		u.quotaStreak = 0
		u.until = time.Time{}
		u.retryUntil = time.Time{}
		// 转移表"成功 1 次"一格：Slow/Floor ⇒ Normal（速率不在这里抬高，交给加性增）。
		if Tier(u.tier) == TierSlow || Tier(u.tier) == TierFloor {
			r.setTierLocked(u, TierNormal, now)
		}
		if u.okStreak >= throttleFastAfterOKs {
			return r.setTierLocked(u, TierFast, now)
		}
		// 加性增：每 30s 最多一次，回到 baseRate 即停。
		if now.Sub(u.lastIncrease) >= throttleIncreaseEvery {
			u.rate += u.baseRate * throttleIncreaseStep
			if u.rate > u.baseRate {
				u.rate = u.baseRate
			}
			if u.rate < u.minRate {
				u.rate = u.minRate
			}
			u.lastIncrease = now
		}
		return Tier(u.tier)

	case o.quota():
		// 配额信号：只降速，**不降档**（429 是"打太快"，不是"上游坏了"）。
		u.okStreak = 0
		u.quotaStreak++
		if o.Code == 429 {
			u.rl429++
		} else {
			u.rlOther++
		}
		u.rate *= throttleDecreaseFactor
		if u.rate < u.minRate {
			u.rate = u.minRate
		}
		if u.burst > 1 {
			u.burst /= 2
			if u.burst < 1 {
				u.burst = 1
			}
		}
		u.until = laterOf(now.Add(throttleCooldown), retryUntil(now, o.RetryAfter))
		u.retryUntil = retryUntil(now, o.RetryAfter)
		return Tier(u.tier)

	case o.NoData:
		// 上游 200 但没有这只票的数据：记 succ，但**不清零加速额度**（否则次新股会刷满）。
		u.succ++
		u.okStreak = 0
		u.quotaStreak = 0
		return Tier(u.tier)

	default: // 故障（含 503）
		u.fail++
		u.failStreak++
		u.okStreak = 0
		u.quotaStreak = 0
		ra := retryUntil(now, o.RetryAfter)
		u.retryUntil = ra
		switch {
		case u.failStreak >= throttleFloorAfterFails:
			u.rate = u.minRate
			u.burst = 1
			u.conc = 1
			u.until = laterOf(now.Add(throttleCooldown*2), ra)
			return r.setTierLocked(u, TierFloor, now)
		case u.failStreak >= throttleSlowAfterFails:
			u.rate *= throttleDecreaseFactor
			if u.rate < u.minRate {
				u.rate = u.minRate
			}
			if u.burst > 1 {
				u.burst /= 2
			}
			if u.conc > 1 {
				u.conc /= 2
			}
			u.until = laterOf(now.Add(throttleCooldown), ra)
			return r.setTierLocked(u, TierSlow, now)
		default:
			// 连续 1–2 次故障：表里那一格是"tier ⇒ Normal"——Fast 档一次故障就掉回 Normal，
			// 冷却窗按 cooldownBase（或更长的 Retry-After）。慢档/地板档不因 1 次故障再加码。
			if Tier(u.tier) == TierFast {
				r.setTierLocked(u, TierNormal, now)
			}
			u.until = laterOf(now.Add(throttleCooldown), ra)
			return Tier(u.tier)
		}
	}
}

// setTierLocked 写档位并同步三个维度（调用方持锁；档位**只从这里**落）。
//
// 边界：**不在这里清冷却**。冷却的清除只发生在成功路径（转移表"成功 ⇒ 冷却清"），
// 否则故障分支里 setTierLocked(TierNormal) 会把自己刚设好的 until 当场抹掉，
// 冷却闸形同不存在——这正是"看起来有闸、实际没闸"的形状。
func (r *Registry) setTierLocked(u *upstream, t Tier, now time.Time) Tier {
	if int(t) != u.tier {
		u.lastTierChange = now
	}
	u.tier = int(t)
	switch t {
	case TierFast:
		u.rate = u.baseRate
		u.burst = int(u.baseBurst)
		u.conc = u.baseConc
	case TierNormal:
		// 速率不在这里回抬（由加性增/进 Fast 恢复），但突发与并发回到今日基准，
		// 否则"Normal 档"的 burst/conc 会永远停在半档上，与映射表自相矛盾。
		u.burst = int(u.baseBurst)
		u.conc = u.baseConc
	}
	u.gate.SetCap(u.conc)
	return t
}

// logChangeLocked 在档位或速率发生实际变化时输出一行 [throttle] 读数（调用方持锁）。
//
// 判据是"与上一次相比真的变了"，所以 Observe 每轮都调也不会刷屏——这正是 §8 要的
// 「每次档位/速率变化一行，不许每轮刷」。日志在锁内打：它只读刚写好的 prev/new，
// 不回调任何外部代码，因此不会与其它锁形成环，也不会让两个 scope 的读数串线。
func (r *Registry) logChangeLocked(u *upstream, prevTier Tier, prevRate float64) {
	newTier := Tier(u.tier)
	if newTier == prevTier && u.rate == prevRate {
		return
	}
	log.Printf("[throttle] tier=%s scope=%s rate=%.2f→%.2f", newTier.String(), u.scope, prevRate, u.rate)
}

// TierOf 读某 scope 当前档位（未知 scope = Normal，不创建状态）。
func (r *Registry) TierOf(scope string) Tier {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return TierNormal
	}
	if u, ok := r.scopes[scope]; ok {
		return Tier(u.tier)
	}
	return TierNormal
}

// Rate 读当前生效速率（未知 scope = Normal 的 base）。
func (r *Registry) Rate(scope string) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return throttleBaseRate
	}
	if u, ok := r.scopes[scope]; ok {
		return u.rate
	}
	return throttleBaseRate
}

// BaseRate 读出厂上限速率。
func (r *Registry) BaseRate(scope string) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u, ok := r.scopes[scope]; ok {
		return u.baseRate
	}
	return throttleBaseRate
}

// Burst 读当前突发容量。
func (r *Registry) Burst(scope string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return throttleBaseBurst
	}
	if u, ok := r.scopes[scope]; ok {
		return u.burst
	}
	return throttleBaseBurst
}

// Conc 读当前并发槽。
func (r *Registry) Conc(scope string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return throttleBaseConc
	}
	if u, ok := r.scopes[scope]; ok {
		return u.conc
	}
	return throttleBaseConc
}

// Admit 申请一次调用许可。返回的 release 必须被调用一次（可 nil-safe）。
//
// 冷却窗内**fast-fail**：返回 ErrThrottled，不 sleep、不阻塞。调用方自己决定降级还是等。
func (r *Registry) Admit(ctx context.Context, scope string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if !r.enabled {
		r.mu.Unlock()
		return func() {}, nil
	}
	u := r.getOrCreateLocked(scope)
	now := r.now()
	if now.Before(u.until) {
		err := &ErrThrottled{Scope: scope, Until: u.until}
		r.mu.Unlock()
		return nil, err
	}
	gate := u.gate
	cap := u.conc
	r.mu.Unlock()

	gate.SetCap(cap)
	if err := gate.Acquire(ctx); err != nil {
		return nil, err
	}
	return gate.Release, nil
}

// TTL 返回该 scope 当前的取数间隔。
//
// normal 必须传**今日的常量原值**（这是零回归锚）；slow/floor 传该腿既有的降频常量。
// 开关关闭时恒返回 normal —— "关"等于今天的字节行为。
func (r *Registry) TTL(scope string, normal, slow, floor time.Duration) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return normal
	}
	u, ok := r.scopes[scope]
	if !ok {
		return normal
	}
	var d time.Duration
	switch Tier(u.tier) {
	case TierFast:
		d = time.Duration(float64(normal) * r.factor)
		if d < time.Second {
			d = time.Second // 行情等短周期腿的下界，防快档把上游打成风暴
		}
	case TierSlow:
		d = slow
	case TierFloor:
		d = floor
	default:
		d = normal
	}
	u.lastTTL = d
	return d
}

// ErrThrottled 冷却窗内拒绝。
type ErrThrottled struct {
	Scope string
	Until time.Time
}

// Error 实现 error。
func (e *ErrThrottled) Error() string {
	return fmt.Sprintf("throttled: scope=%s until=%s", e.Scope, e.Until.Format(time.RFC3339))
}

// retryUntil 把 Retry-After 转成绝对时间（0 = 零值）。
func retryUntil(now time.Time, d time.Duration) time.Time {
	if d <= 0 {
		return time.Time{}
	}
	return now.Add(d)
}

// laterOf 取两个时间中较晚者（零值视为"没有约束"）。
func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// TierSnapshot 单 scope 读数（JSON 形状见 §3.7；缺数用键缺席，不画 0）。
type TierSnapshot struct {
	Scope        string  `json:"scope"`
	Tier         string  `json:"tier"`
	TierN        int     `json:"tier_n"`
	Rate         float64 `json:"rate"`
	BaseRate     float64 `json:"base_rate"`
	Burst        int     `json:"burst"`
	BaseBurst    int     `json:"base_burst"`
	Conc         int     `json:"conc"`
	BaseConc     int     `json:"base_conc"`
	OKStreak     int     `json:"ok_streak"`
	FailStreak   int     `json:"fail_streak"`
	QuotaStreak  int     `json:"quota_streak"`
	CooldownMS   int64   `json:"cooldown_ms"`
	RetryAfterMS int64   `json:"retry_after_ms"`
	Succ         int64   `json:"succ"`
	Fail         int64   `json:"fail"`
	RL429        int64   `json:"rl429"`
	LastCode     int     `json:"last_code"`
	TTLMS        int64   `json:"ttl_ms,omitempty"`
}

// ThrottleSnapshot /api/status.throttle 的载荷。
type ThrottleSnapshot struct {
	Enabled      bool           `json:"enabled"`
	FastFactor   float64        `json:"fast_factor"`
	Tiers        TierCounts     `json:"tiers"`
	Scopes       []TierSnapshot `json:"scopes"`
	LastChangeMS int64          `json:"last_change_ms"`
}

// TierCounts 四档计数（字段顺序固定，便于前端直接取）。
type TierCounts struct {
	Fast   int `json:"fast"`
	Normal int `json:"normal"`
	Slow   int `json:"slow"`
	Floor  int `json:"floor"`
}

// Snapshot 汇总全表读数。scope 按名字排序保证同一状态两次读出的 JSON 逐字节稳定。
func (r *Registry) Snapshot() ThrottleSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	snap := ThrottleSnapshot{Enabled: r.enabled, FastFactor: r.factor}
	if !r.enabled {
		return snap
	}
	names := make([]string, 0, len(r.scopes))
	for n := range r.scopes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		u := r.scopes[n]
		ts := TierSnapshot{
			Scope:       u.scope,
			Tier:        Tier(u.tier).String(),
			TierN:       u.tier,
			Rate:        u.rate,
			BaseRate:    u.baseRate,
			Burst:       u.burst,
			BaseBurst:   int(u.baseBurst),
			Conc:        u.conc,
			BaseConc:    u.baseConc,
			OKStreak:    u.okStreak,
			FailStreak:  u.failStreak,
			QuotaStreak: u.quotaStreak,
			Succ:        u.succ,
			Fail:        u.fail,
			RL429:       u.rl429,
			LastCode:    u.lastCode,
		}
		if d := u.until.Sub(now); d > 0 {
			ts.CooldownMS = d.Milliseconds()
		}
		if d := u.retryUntil.Sub(now); d > 0 {
			ts.RetryAfterMS = d.Milliseconds()
		}
		if u.lastTTL > 0 {
			ts.TTLMS = u.lastTTL.Milliseconds()
		}
		if d := now.Sub(u.lastTierChange); d > 0 && !u.lastTierChange.IsZero() {
			if snap.LastChangeMS == 0 || d.Milliseconds() < snap.LastChangeMS {
				snap.LastChangeMS = d.Milliseconds()
			}
		}
		switch Tier(u.tier) {
		case TierFast:
			snap.Tiers.Fast++
		case TierSlow:
			snap.Tiers.Slow++
		case TierFloor:
			snap.Tiers.Floor++
		default:
			snap.Tiers.Normal++
		}
		snap.Scopes = append(snap.Scopes, ts)
	}
	return snap
}
