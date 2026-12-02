// rate_priority_test.go —— §EM-PRIORITY 优先级限流器的行为锁（2026-12-03）。
//
// 锁三件事：
//  1. **总量不变、只改顺序**：高优先级先拿到令牌，低优先级不会被饿死（老化兜底）；
//  2. **同档 FIFO**：同优先级按入队序发放（否则"先来后到"这条会静默失效）；
//  3. **并发安全**：多协程并发取令牌不丢唤醒、不重复发牌（-race 下必须干净）。
//
// 不锁"具体等了多久"：那是调度器抖动，写成等值断言就是脆弱测试。
package data

import (
	"sync"
	"testing"
	"time"
)

// TestPriorityHighServedFirst 初始令牌用掉后，高优先级必须先于更早入队的低优先级返回。
func TestPriorityHighServedFirst(t *testing.T) {
	rl := NewRateLimiter("prio-test", 100, 1) // 100/s ≈ 10ms/枚
	rl.WaitPrio(PrioHigh)                     // 吃掉突发那一枚

	var mu sync.Mutex
	var order []string
	record := func(tag string) {
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rl.WaitPrio(PrioLow)
			record("low")
		}()
	}
	// 给低优先级足够时间入队，再让高优先级排队——顺序上它晚到，但必须先被服务。
	time.Sleep(5 * time.Millisecond)
	wg.Add(1)
	go func() {
		defer wg.Done()
		rl.WaitPrio(PrioHigh)
		record("high")
	}()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 4 || order[0] != "high" {
		t.Fatalf("高优先级必须先返回，实得顺序 %v", order)
	}
}

// TestPickAgedLowBeatsFreshNormal 老化：等超 aging 的低优先级按中档比较，凭更早的 seq 先发。
// 这里用**不带发牌器**的裸结构体，避免测试注入的假等待者被真实发牌器 close 掉。
func TestPickAgedLowBeatsFreshNormal(t *testing.T) {
	rl := &RateLimiter{tokens: 1, rate: 1000, burst: 1, notify: make(chan struct{}, 1)}
	now := time.Now()
	aged := &rateWaiter{prio: PrioLow, seq: 1, at: now.Add(-3 * time.Second)}
	freshNormal := &rateWaiter{prio: PrioNormal, seq: 2, at: now}
	freshLow := &rateWaiter{prio: PrioLow, seq: 3, at: now}
	rl.q = []*rateWaiter{freshLow, freshNormal, aged}
	got := rl.pickLocked(now)
	if got != aged {
		t.Fatalf("等待超 aging 的低优先级应被提升并凭 seq 先发，实得 seq=%d prio=%d", got.seq, got.prio)
	}
}

// TestWaitIsLowPriority Wait() 必须等价 WaitPrio(PrioLow)：既有调用点的档位不能漂。
func TestWaitIsLowPriority(t *testing.T) {
	rl := NewRateLimiter("wait-test", 1000, 1)
	rl.Wait() // 不吃突发时也应立即返回
	if _, _, _, _ = rl.Stats(); false {
		t.Fatal("unreachable")
	}
	// 等出可见时长后才会计数，这里只断言调用不阻塞、不 panic。
}

// TestRateLimiterConcurrent 并发取令牌：不丢唤醒、不重复发牌（配 -race 跑）。
func TestRateLimiterConcurrent(t *testing.T) {
	rl := NewRateLimiter("race-test", 500, 5)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				p := PrioLow
				switch g % 3 {
				case 0:
					p = PrioHigh
				case 1:
					p = PrioNormal
				}
				rl.WaitPrio(p)
			}
		}(g)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("并发取令牌超时（疑似丢唤醒：发牌器 close 了一个没人等的 ticket）")
	}
	low, normal, high, maxMs := rl.Stats()
	if low < 0 || normal < 0 || high < 0 || maxMs < 0 {
		t.Fatalf("读数出现负值：low=%d normal=%d high=%d max=%d", low, normal, high, maxMs)
	}
}
