// scope_pace_20261212_test.go — §ADAPTIVE-THROTTLE §3.6.4：速率热调真正接到生产的四条行为腿。
//
// 这组用例盯的是"速率旋钮到底有没有生效，以及它有没有越界"：
//
//	① Normal/Fast 档必须是空操作（不建桶、不加延迟）——"关态/正常档＝今天的字节行为"的落点；
//	② Slow 档必须真的把这一格的节拍压下来（否则"降速"仍然只是上屏的数字）；
//	③ **共享桶一个字节都不许动**（隔离承诺：一个接口的 429 不许拖慢同主机其它接口）；
//	④ 隔离是双向的：A 慢不许让 B 慢。
package data

import (
	"testing"
	"time"
)

// slowDownScope 把某 scope 推到 Slow 档（3 连失败），返回其 baseRate。
func slowDownScope(t *testing.T, r *Registry, scope string, rate, burst float64) {
	t.Helper()
	r.Configure(scope, rate, burst, throttleBaseConc)
	for i := 0; i < throttleSlowAfterFails; i++ {
		r.Normalize(scope, Outcome{Code: 503}, r.Now())
	}
	if got := r.TierOf(scope); got != TierSlow {
		t.Fatalf("%s 档位 = %v，期望 Slow（用例前提没成立）", scope, got)
	}
}

// TestPaceScopeNormalIsNoop ①：正常档不建桶、不加延迟。
func TestPaceScopeNormalIsNoop(t *testing.T) {
	resetThrottleForTest(t)
	resetScopePaceForTest()

	const scope = "pace:normal"
	Throttle().Configure(scope, 10, 5, throttleBaseConc)
	Throttle().Observe(scope, Outcome{OK: true})
	if got := Throttle().TierOf(scope); got != TierNormal {
		t.Fatalf("前提不成立：档位 = %v，期望 Normal", got)
	}

	start := time.Now()
	for i := 0; i < 50; i++ {
		PaceScope(scope)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("正常档 50 次节拍耗时 %v，期望≈0（正常档不许加任何延迟）", d)
	}
	scopePaces.mu.Lock()
	n := len(scopePaces.m)
	scopePaces.mu.Unlock()
	if n != 0 {
		t.Fatalf("正常档建了 %d 个节拍桶，期望 0（不该为健康上游分配任何状态）", n)
	}
}

// TestPaceScopeSlowBlocks ②：Slow 档必须真的压住节拍。
func TestPaceScopeSlowBlocks(t *testing.T) {
	resetThrottleForTest(t)
	resetScopePaceForTest()

	const scope = "pace:slow"
	// base 20/s ⇒ Slow 档 rate = 10/s，burst 降到 1 ⇒ 第二发要等 ~100ms。
	slowDownScope(t, Throttle(), scope, 20, 1)

	PaceScope(scope) // 首发放行（桶里 1 枚令牌）
	start := time.Now()
	PaceScope(scope)
	elapsed := time.Since(start)
	if elapsed < 50*time.Millisecond {
		t.Fatalf("Slow 档第二发只等了 %v，期望 ≥50ms（速率旋钮没有真正生效）", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Slow 档第二发等了 %v，期望 ≤2s（节拍下限夹取失效？）", elapsed)
	}
}

// TestPaceScopeDoesNotTouchSharedBucket ③：per-scope 节拍绝不许写共享桶。
//
// 这是本方案的隔离底线：`EastMoneyLimiter`/`SinaLimiter`/`THSLimiter` 是包级共享的，
// 把某一格的 rate 写进去＝让一个接口的 429 拖慢同主机所有接口。
func TestPaceScopeDoesNotTouchSharedBucket(t *testing.T) {
	resetThrottleForTest(t)
	resetScopePaceForTest()

	before := map[string][2]float64{
		"eastmoney": {EastMoneyLimiter.Rate(), EastMoneyLimiter.Burst()},
		"sina":      {SinaLimiter.Rate(), SinaLimiter.Burst()},
		"ths":       {THSLimiter.Rate(), THSLimiter.Burst()},
	}

	const scope = "pace:em"
	slowDownScope(t, Throttle(), scope, 20, 1)
	PaceScope(scope)

	after := map[string][2]float64{
		"eastmoney": {EastMoneyLimiter.Rate(), EastMoneyLimiter.Burst()},
		"sina":      {SinaLimiter.Rate(), SinaLimiter.Burst()},
		"ths":       {THSLimiter.Rate(), THSLimiter.Burst()},
	}
	for name, b := range before {
		if after[name] != b {
			t.Fatalf("共享桶 %s 被改写：%v → %v（隔离被破坏：一个 scope 的降速会连坐同主机全部接口）",
				name, b, after[name])
		}
	}
}

// TestPaceScopeIsolation ④：A 慢不许让 B 慢。
func TestPaceScopeIsolation(t *testing.T) {
	resetThrottleForTest(t)
	resetScopePaceForTest()

	const slow, healthy = "pace:a", "pace:b"
	slowDownScope(t, Throttle(), slow, 20, 1)
	Throttle().Configure(healthy, 20, 5, throttleBaseConc)
	Throttle().Observe(healthy, Outcome{OK: true})

	PaceScope(slow) // 消耗 slow 桶里唯一一枚令牌
	start := time.Now()
	for i := 0; i < 20; i++ {
		PaceScope(healthy)
	}
	if d := time.Since(start); d > 30*time.Millisecond {
		t.Fatalf("健康 scope 被慢 scope 连坐：20 次耗时 %v（隔离失效）", d)
	}
}

// TestPaceScopeFloorRateClamped Floor 档的节拍速率必须被夹到 base/4（否则一轮取数会变成小时级）。
func TestPaceScopeFloorRateClamped(t *testing.T) {
	resetThrottleForTest(t)
	resetScopePaceForTest()

	const scope = "pace:floor"
	Throttle().Configure(scope, 8, 8, throttleBaseConc)
	for i := 0; i < throttleFloorAfterFails; i++ {
		Throttle().Normalize(scope, Outcome{Code: 503}, Throttle().Now())
	}
	if got := Throttle().TierOf(scope); got != TierFloor {
		t.Fatalf("档位 = %v，期望 Floor（用例前提没成立）", got)
	}
	PaceScope(scope)

	scopePaces.mu.Lock()
	p := scopePaces.m[scope]
	scopePaces.mu.Unlock()
	if p == nil {
		t.Fatal("Floor 档没有建节拍桶：降速没有落地")
	}
	p.mu.Lock()
	got := p.rate
	p.mu.Unlock()
	// Floor 的 registry rate = minRate = max(0.2, 8/8=1) = 1；节拍下限 = 8/4 = 2。
	if want := 8.0 / scopePaceRateFloorRatio; got != want {
		t.Fatalf("Floor 档节拍速率 = %v，期望被夹到 %v（base/4）", got, want)
	}
}
