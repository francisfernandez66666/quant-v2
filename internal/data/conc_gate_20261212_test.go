// conc_gate_20261212_test.go — §ADAPTIVE-THROTTLE 并发闸（ConcGate）行为腿。
//
// 为什么单列一组：ConcGate 是 `Registry.Admit` 实际消费的并发上限（§12.3 的口径：
// 生产真正生效的是 TTL + Admit），它一旦"唤醒即泄漏槽位"，表现是**上游请求被无声地
// 串行化**——没有报错、没有读数、只有越来越慢。这正是本方案要消灭的形态，
// 所以必须用行为腿钉住，而不是靠读代码。
//
// English: behavioral tests for the variable-capacity concurrency gate consumed by
// Registry.Admit. A wake that leaks a slot silently serializes upstream calls.
package data

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitConcGateWaiters 等到闸内出现 n 个等待者（避免用固定 sleep 造成偶发失败）。
func waitConcGateWaiters(t *testing.T, g *ConcGate, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		got := len(g.waiters)
		g.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待 %d 个并发闸等待者超时", n)
}

// TestConcGateReleaseWakesWaiterWithoutLeakingSlot 归还槽位必须真的把等待者放进去。
//
// 旧实现的形状：`Release` 里 `used++` 预占一个槽位再 close(ch)，而被唤醒的 `Acquire`
// 回到 `for g.used >= g.cap` 循环时看到的是"已经被自己占掉"的计数 ⇒ 条件仍成立 ⇒
// 重新入队等待。结果是：**等待者永远拿不到槽位**，闸容量被一个幽灵占用永久扣掉一格。
// 容量 1 的闸在这种形态下就是彻底死锁（没有第二个 Release 来救）。
func TestConcGateReleaseWakesWaiterWithoutLeakingSlot(t *testing.T) {
	g := NewConcGate(1)
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("首个 Acquire 失败: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done <- g.Acquire(ctx)
	}()
	waitConcGateWaiters(t, g, 1)

	g.Release() // 持槽者归还：等待者必须在这一刻拿到槽位

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("等待者 Acquire 失败: %v（归还槽位后必须能进入）", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("归还槽位后等待者仍拿不到槽位：唤醒时把预占计数算成了自己的，槽位被永久泄漏")
	}

	// 被唤醒者归还之后，闸必须回到"全空"状态：容量 1 的闸还能再放一个进来。
	g.Release()
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("归还后再次 Acquire 失败: %v（说明 used 计数没有归零）", err)
	}
	g.mu.Lock()
	used, capN := g.used, g.cap
	g.mu.Unlock()
	if used != 1 || capN != 1 {
		t.Fatalf("闸内 used=%d cap=%d，期望 1/1（计数与容量必须自洽）", used, capN)
	}
	g.Release()
	g.mu.Lock()
	used = g.used
	g.mu.Unlock()
	if used != 0 {
		t.Fatalf("全部归还后 used=%d，期望 0（槽位泄漏）", used)
	}
}

// TestConcGateSetCapShrinkThenGrow 缩容/扩容：缩容只影响后续放行，扩容必须唤醒等待者。
func TestConcGateSetCapShrinkThenGrow(t *testing.T) {
	g := NewConcGate(2)
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire#1 失败: %v", err)
	}
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire#2 失败: %v", err)
	}

	// 缩到 1：已在途的两个不受影响，第三个必须等（缩容不是"把在途请求砍掉"）。
	g.SetCap(1)
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done <- g.Acquire(ctx)
	}()
	waitConcGateWaiters(t, g, 1)
	select {
	case <-done:
		t.Fatal("缩容到 1 后仍有第三个调用被放行：缩容没有生效")
	case <-time.After(50 * time.Millisecond):
	}

	// 归还一个仍在途的槽位：此时 cap=1、还有一个持有者 ⇒ 第三个**仍然**必须等。
	g.Release()
	select {
	case <-done:
		t.Fatal("cap=1 且仍有一个持有者时第三个调用被放行：容量没有被尊重")
	case <-time.After(50 * time.Millisecond):
	}

	// 扩容回 2：空出的这一格必须立刻交给等待者（否则"健康提速放并发"永远是死的）。
	g.SetCap(2)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("扩容后等待者 Acquire 失败: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("扩容后等待者仍未被唤醒：SetCap 的唤醒路径没有真正放行")
	}
}

// TestConcGateAcquireHonorsContext 冷却窗外的 ctx 取消必须归还排队名额，不泄漏等待者。
func TestConcGateAcquireHonorsContext(t *testing.T) {
	g := NewConcGate(1)
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("首个 Acquire 失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := g.Acquire(ctx); err == nil {
		t.Fatal("ctx 到期时 Acquire 返回 nil，期望 ctx 错误")
	}
	g.mu.Lock()
	waiters := len(g.waiters)
	g.mu.Unlock()
	if waiters != 0 {
		t.Fatalf("ctx 取消后仍留 %d 个等待者（排队名额泄漏）", waiters)
	}
	g.Release()
	g.mu.Lock()
	used := g.used
	g.mu.Unlock()
	if used != 0 {
		t.Fatalf("全部归还后 used=%d，期望 0", used)
	}
}

// TestConcGateConcurrentNoLeak 并发压测：全部 Acquire 都必须拿到槽位，结束后 used 归零。
//
// 这条腿防的是"记账偏一位"这类只在并发下暴露的缺陷：只要有一个唤醒被漏还，
// 后面所有调用都会卡在队列里，而单线程用例（上面三条）看不出这一点。
func TestConcGateConcurrentNoLeak(t *testing.T) {
	g := NewConcGate(3)
	const workers, rounds = 8, 40

	var wg sync.WaitGroup
	acquired := make([]int32, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := g.Acquire(ctx); err != nil {
					cancel()
					t.Errorf("worker %d 第 %d 轮 Acquire 失败: %v（槽位被泄漏）", w, i, err)
					return
				}
				cancel()
				atomic.AddInt32(&acquired[w], 1)
				// 让出一小会儿，制造真实的争用（否则可能全是顺序通过）。
				if i%5 == 0 {
					time.Sleep(time.Millisecond)
				}
				g.Release()
			}
		}(w)
	}
	wg.Wait()

	for w := 0; w < workers; w++ {
		if got := atomic.LoadInt32(&acquired[w]); got != rounds {
			t.Fatalf("worker %d 只拿到 %d/%d 次槽位", w, got, rounds)
		}
	}
	g.mu.Lock()
	used, waiters := g.used, len(g.waiters)
	g.mu.Unlock()
	if used != 0 || waiters != 0 {
		t.Fatalf("压测结束后 used=%d waiters=%d，期望 0/0（记账泄漏）", used, waiters)
	}
}
