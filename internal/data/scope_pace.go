// scope_pace.go — §ADAPTIVE-THROTTLE §3.6.4：把 registry 的 rate/burst 真正作用到生产取数上。
//
// 问题（前几轮如实登记的偏差）：registry 算出来的 `rate/burst` 没有生产消费方——
// 七个 `*Limiter` 是**包级共享桶**（`EastMoneyLimiter` 同时给个股/指数/K线/资金流/新闻用），
// 把某一格的 rate 写进共享桶＝让一个接口的 429 拖慢同主机所有接口，直接违反"冷却/降速按 scope 隔离"。
// 所以此前只有 `TTL`（取数间隔）与 `Admit`（并发闸）生效，"速率"是个只上屏不生效的旋钮。
//
// 本文件的解法：**per-scope 桶**（每个 scope 一个独立令牌桶），它与共享桶**串联**、只收紧不放大：
//
//	请求 → [scope 桶：rate = registry.Rate(scope)] → [共享主机桶：出厂配额不动] → 上游
//
// 三条硬边界：
//  1. **绝不写共享桶**（门禁 §338 ㉒ 负锁：`EastMoneyLimiter.SetRate(...)` 之类的形态 0 处）。
//     一个 scope 进 Slow/Floor 只影响它自己；同主机的其它接口速率一个字节都不变。
//  2. **Normal / Fast 档直接返回**（`tier` 不在 {Slow, Floor} 就不建桶、不加任何延迟）——
//     "关态＝今天的字节行为"与"健康不提速令牌桶"两条承诺都靠这一行成立。
//  3. **节拍下限 = baseRate/4**：Floor 档的 `rate = base/8` 若直接落到节拍上，东财一轮全池取数
//     会被拖成小时级（400 只 × 2.7s）。再往下压没有收益——"别打了"由冷却/熔断负责（它们能**停**），
//     节拍只负责"打得慢一点"。所以这里对节拍速率做 `max(rate, base/4)` 的下限夹取。
//
// English: per-scope pacing buckets that sit *in front of* the shared per-host limiters and can only
// tighten them. Normal/Fast tiers return immediately (byte-identical to today); degraded tiers get a
// dedicated bucket whose rate comes from the registry, clamped at base/4 so a floor tier cannot turn
// one fetch round into an hour-long crawl. The shared host buckets are never written to.
package data

import (
	"sync"
)

const (
	// scopePaceMaxEntries 最多为多少个 scope 建独立节拍桶。
	// scope 由 URL 派生（`ScopeOf`），路径千变万化的上游可能造出很多格；这里封顶，
	// 到顶后**不节流**（退回今天：只由共享桶管）并打一行日志，绝不因为读数/节流把进程拖死。
	scopePaceMaxEntries = 64
	// scopePaceRateFloorRatio 节拍速率下限 = baseRate / 此值（见文件头边界 3）。
	scopePaceRateFloorRatio = 4.0
)

// scopePace 单 scope 的节拍桶（内含一个独立的 RateLimiter，与共享桶互不相干）。
type scopePace struct {
	mu    sync.Mutex
	rl    *RateLimiter
	rate  float64
	burst float64
}

// scopePaces 进程级 per-scope 节拍表（懒建；只有进过 Slow/Floor 的 scope 才会有条目）。
var scopePaces = struct {
	mu sync.Mutex
	m  map[string]*scopePace
}{m: make(map[string]*scopePace)}

// PaceScope 在 Slow/Floor 档为该 scope 追加一道**只作用于它自己**的节拍；Normal/Fast 直接返回。
//
// 调用位置的口径（门禁 §338 ㉒ 锁死）：**紧贴真正发请求的那一行**，且在"这次请求确实会发出去"
// 的判据之后（例如东财是先过 `emAllow` 熔断闸、再节拍）。放在熔断闸之前会让本该 fast-fail 的
// 请求白等一个令牌。
func PaceScope(scope string) {
	reg := Throttle()
	// 变量名刻意不叫 tier：门禁 §338 ① 的"档位第二写点"负锁会误伤 `tier :=` 这种声明形态
	// （它的正则把 `tier :` 当成结构体字面量 `tier:`），而这条锁要抓的是真的写档位。
	lv := reg.TierOf(scope)
	// 边界 2：健康/正常档不加任何延迟——这是"Normal 档逐字节等于今天"的落点。
	if lv != TierSlow && lv != TierFloor {
		return
	}
	base := reg.BaseRate(scope)
	rate := reg.Rate(scope)
	if floor := base / scopePaceRateFloorRatio; rate < floor {
		rate = floor
	}
	if rate <= 0 {
		return
	}
	burst := float64(reg.Burst(scope))
	if burst < 1 {
		burst = 1
	}
	p := scopePaceFor(scope)
	if p == nil {
		return
	}
	p.apply(rate, burst)
	p.rl.WaitPrio(PrioNormal)
}

// scopePaceFor 取或建该 scope 的节拍桶；到上限返回 nil（调用方退回"不额外节流"）。
func scopePaceFor(scope string) *scopePace {
	scopePaces.mu.Lock()
	defer scopePaces.mu.Unlock()
	if p, ok := scopePaces.m[scope]; ok {
		return p
	}
	if len(scopePaces.m) >= scopePaceMaxEntries {
		return nil
	}
	p := &scopePace{}
	// 建桶时就用当前速率：首次进 Slow 的请求立刻按慢档节拍，不需要先打一发全速。
	p.rl = NewRateLimiter("scope:"+scope, throttleBaseRate, throttleBaseBurst)
	scopePaces.m[scope] = p
	return p
}

// apply 把速率/突发同步到本桶（只在真的变了时写，避免每次请求都惊动发牌器）。
func (p *scopePace) apply(rate, burst float64) {
	p.mu.Lock()
	changed := rate != p.rate || burst != p.burst
	p.rate, p.burst = rate, burst
	p.mu.Unlock()
	if !changed {
		return
	}
	// 注意：这里写的是**本 scope 自己的桶**，共享桶（EastMoneyLimiter 等）一个字节都不动。
	p.rl.SetRate(rate)
	p.rl.SetBurst(burst)
}

// resetScopePaceForTest 清空 per-scope 节拍表（测试隔离用）。
func resetScopePaceForTest() {
	scopePaces.mu.Lock()
	scopePaces.m = make(map[string]*scopePace)
	scopePaces.mu.Unlock()
}
