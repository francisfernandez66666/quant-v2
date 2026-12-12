// hithink_throttle_20261212_test.go — §ADAPTIVE-THROTTLE §4.4：hithink 多实例共享一格健康状态。
//
// 为什么单列一条：`hithinkLimiter` 是**每个 HithinkClient 实例一个**字段（它只管本地节拍），
// 而"这个上游好不好"必须按 upstream 记一份——多个 client 打的是同一个上游、同一把 key，
// 各记一份就是"每个 client 各自以为自己很健康"：A 撞了 4001 正在冷却，B 照样按满速往上打。
// 方案 §4.4 明确要求用两个 client 实例的行为腿钉住这一条（门禁 §338 ⑨ 的行为腿之一）。
//
// English: two HithinkClient instances must share one per-upstream health cell, so a quota
// signal seen by one client fast-fails the other inside the cooldown window.
package data

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestHithinkTwoClientsShareThrottleScope 一个 client 撞 4001 ⇒ 另一个 client 立即被节流。
func TestHithinkTwoClientsShareThrottleScope(t *testing.T) {
	resetThrottleForTest(t)

	// 只用到 limiter 与 noteHithink（都不发 HTTP），零值 client 即可构造两个"实例"。
	a := &HithinkClient{limiter: newHithinkLimiter(5)}
	b := &HithinkClient{limiter: newHithinkLimiter(5)}
	if a.limiter == b.limiter {
		t.Fatal("两个 client 必须各自持有自己的 limiter（否则这条用例什么都没证明）")
	}

	// A 撞 4001（频率超限）：登记到 upstream 维度的那一格。
	a.noteHithink(4001, ErrHithinkRateLimited)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	release, err := Throttle().Admit(ctx, hithinkScope)
	if release != nil {
		t.Fatal("B 的 Admit 返回了 release：冷却窗内必须 fast-fail")
	}
	var te *ErrThrottled
	if !errors.As(err, &te) {
		t.Fatalf("B 的 Admit 错误 = %v，期望 ErrThrottled（多实例必须共享同一格状态）", err)
	}
	if te.Scope != hithinkScope {
		t.Fatalf("ErrThrottled.Scope = %q，期望 %q", te.Scope, hithinkScope)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("B 的 Admit 耗时 %v，期望立即返回（冷却窗内绝不 sleep）", elapsed)
	}

	// 快照里只有**一格** hithink：两个 client 不许各建一份。
	snap := Throttle().Snapshot()
	n := 0
	for _, sc := range snap.Scopes {
		if sc.Scope == hithinkScope {
			n++
			if sc.QuotaStreak == 0 || sc.LastCode != 4001 {
				t.Fatalf("hithink 读数 = %+v，期望 quota_streak>0 且 last_code=4001", sc)
			}
		}
	}
	if n != 1 {
		t.Fatalf("快照里 hithink 有 %d 格，期望恰好 1 格（按 upstream 记，不按 client 记）", n)
	}
}

// TestHithinkSuccessObservedAsHealthy 成功必须喂成功观测，否则 Fast 档永远不会发生。
func TestHithinkSuccessObservedAsHealthy(t *testing.T) {
	resetThrottleForTest(t)
	c := &HithinkClient{limiter: newHithinkLimiter(5)}
	for i := 0; i < throttleFastAfterOKs; i++ {
		c.noteHithink(0, nil)
	}
	if got := Throttle().TierOf(hithinkScope); got != TierFast {
		t.Fatalf("20 次成功业务响应后档位 = %v，期望 Fast", got)
	}
}
