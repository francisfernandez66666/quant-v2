// throttle_wiring_20261212_test.go — §ADAPTIVE-THROTTLE 接线行为腿（2026-12-12 收尾轮）。
//
// 这一组用例补的是一个**只有静态锁抓不到**的真缺陷：`TTL(...)` 被四条腿调用了，
// 但没有任何一处 `Observe` 喂它们 ⇒ `TTL` 对"从未观测过"的 scope 恒返 normal ⇒
// Fast 档永远不会发生（提速是死的）。所以这里断言的不是"常量对不对"，而是
// "喂够成功观测之后，消费方真的变快了"——这正是 §3.6 的承诺。
package data

import (
	"testing"
	"time"
)

// TestQuoteFeedIntervalFollowsRegistry 行情采集节拍真的跟着 registry 走。
//
// 三段：未观测 ⇒ 5s（今天的字节行为）；20 连成功 ⇒ 2.5s（Fast，夹下界 1s 不触发）；
// 3 连失败 ⇒ 10s（Slow，间隔 ×2，别对着正在拒绝我们的上游继续 5s 硬打）。
func TestQuoteFeedIntervalFollowsRegistry(t *testing.T) {
	resetThrottleForTest(t)
	f := &Fetcher{} // 只用到 refreshInterval 与 Throttle()，零值即"默认 5s"

	if got, want := f.interval(), 5*time.Second; got != want {
		t.Fatalf("未观测时采集间隔 = %v，期望 %v（Normal 档必须等于今天的 5s）", got, want)
	}

	for i := 0; i < throttleFastAfterOKs; i++ {
		Throttle().Observe(quoteFeedScope, Outcome{OK: true})
	}
	if got, want := f.interval(), 2500*time.Millisecond; got != want {
		t.Fatalf("20 连成功后采集间隔 = %v，期望 %v（Fast 档 = normal × fastFactor）", got, want)
	}

	for i := 0; i < throttleSlowAfterFails; i++ {
		Throttle().Observe(quoteFeedScope, Outcome{Fail: true})
	}
	if got, want := f.interval(), 10*time.Second; got != want {
		t.Fatalf("3 连失败后采集间隔 = %v，期望 %v（Slow 档 = normal × 2）", got, want)
	}
}

// TestQuoteFeedScopeIsRegisteredByObservation 观测会建档案，这是"提速能发生"的前提。
//
// 与上一条互补：上一条证明数值对，这一条证明**状态真的被建起来了**——
// `TTL` 的"未登记 ⇒ normal"分支是最容易把提速吞掉的地方（它不报错、不告警）。
func TestQuoteFeedScopeIsRegisteredByObservation(t *testing.T) {
	resetThrottleForTest(t)
	if Throttle().Registered(quoteFeedScope) {
		t.Fatal("用例起点就必须是未登记（否则这条锁什么都不证明）")
	}
	Throttle().Observe(quoteFeedScope, Outcome{OK: true})
	if !Throttle().Registered(quoteFeedScope) {
		t.Fatal("一次成功观测之后 quote:feed 仍未登记：TTL 会恒返 normal，提速永远不发生")
	}
}

// TestConfigureNewsScopesUsesRealLimiterQuota 四条新闻腿的 base 必须来自各自 limiter。
//
// 缺省档案是 3/5，四条腿实际是 3/5、30/60、3/5、8/12。不登记时读数会把 sina:news
// 这条 30/s 的腿报成 3/s——`rate == base_rate` 的"健康"判据还在，但两边同时错到同一个值。
func TestConfigureNewsScopesUsesRealLimiterQuota(t *testing.T) {
	resetThrottleForTest(t)
	ConfigureNewsScopes()

	want := map[string]struct {
		rate  float64
		burst int
	}{
		newsScopeCLS:  {CLSLimiter.Rate(), int(CLSLimiter.Burst())},
		newsScopeSina: {SinaLimiter.Rate(), int(SinaLimiter.Burst())},
		newsScopeEM:   {EastMoneyLimiter.Rate(), int(EastMoneyLimiter.Burst())},
		newsScopeTHS:  {THSLimiter.Rate(), int(THSLimiter.Burst())},
	}
	snap := Throttle().Snapshot()
	if len(snap.Scopes) != len(want) {
		t.Fatalf("登记后 scope 数 = %d，期望 %d（四条新闻腿各一格）", len(snap.Scopes), len(want))
	}
	for _, sc := range snap.Scopes {
		w, ok := want[sc.Scope]
		if !ok {
			t.Fatalf("出现未预期的 scope %q", sc.Scope)
		}
		if sc.BaseRate != w.rate || sc.BaseBurst != w.burst {
			t.Fatalf("%s 的出厂配额 = %v/%d，期望 %v/%d（必须从 limiter 派生，不许写第二份字面量）",
				sc.Scope, sc.BaseRate, sc.BaseBurst, w.rate, w.burst)
		}
		if sc.Rate != w.rate || sc.Burst != w.burst {
			t.Fatalf("%s 的当前值 = %v/%d，期望等于出厂值 %v/%d（登记即 Normal 档，不许压低）",
				sc.Scope, sc.Rate, sc.Burst, w.rate, w.burst)
		}
	}
}
