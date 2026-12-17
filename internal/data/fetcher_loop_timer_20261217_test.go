package data

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// fetcher_loop_timer_20261217_test.go — §FETCHER-TIMER 回归锁。
//
// 缺陷：Fetcher.loop 把 time.NewTicker 换成了一次性 time.Timer，却只在“间隔档位变化”
// 分支 Reset；正常 fetch 轮与非活跃暂停 continue 都不重挂，第一次 tick 后永久停更。
// 本文件用假时钟 + 一次性假 timer + 假 fetch 提供确定性行为腿（不 sleep、不访问网络）：
// 活跃连跳、暂停恢复、fetch panic 恢复、动态间隔（SetRefreshInterval + Fast TTL）、快照刷新。
// English: deterministic regression tests for the one-shot timer bug in Fetcher.loop.

// fakeFetcherTimer 模拟 time.Timer 的一次性语义：fire 一次后必须 Reset 才能再次 fire。
// English: fake one-shot timer — a second fire without Reset fails the test.
type fakeFetcherTimer struct {
	mu     sync.Mutex
	armed  bool
	ch     chan time.Time
	resets chan time.Duration
}

// newFakeFetcherTimer 构造已挂上的假 timer（等价刚 time.NewTimer 完）。
// English: constructs an armed fake timer.
func newFakeFetcherTimer() *fakeFetcherTimer {
	return &fakeFetcherTimer{
		armed:  true,
		ch:     make(chan time.Time, 1),
		resets: make(chan time.Duration, 32),
	}
}

// C 返回触发通道（与 fetcherTimer 接口一致）。
// English: returns the fire channel.
func (t *fakeFetcherTimer) C() <-chan time.Time { return t.ch }

// Reset 记录本次重挂时长并重新武装；非阻塞写 resets，避免测试未及时消费导致死锁。
// English: records the re-arm duration and arms the timer again.
func (t *fakeFetcherTimer) Reset(d time.Duration) {
	t.mu.Lock()
	t.armed = true
	t.mu.Unlock()
	select {
	case t.resets <- d:
	default:
	}
}

// Stop 假 timer 无需释放资源。
// English: no-op for the fake timer.
func (t *fakeFetcherTimer) Stop() {}

// fire 只在已武装时触发一次；未 Reset 就再次 fire 直接判红（抓一次性 timer 回归）。
// English: fires only when armed; otherwise fails the test.
func (t *fakeFetcherTimer) fire(tb testing.TB) {
	tb.Helper()
	t.mu.Lock()
	if !t.armed {
		t.mu.Unlock()
		tb.Fatal("timer 已耗尽且未 Reset：一次性 timer 回归")
	}
	t.armed = false
	t.mu.Unlock()
	t.ch <- time.Date(2026, 8, 4, 10, 0, 0, 0, cntime.Loc)
}

// waitReset 等待 loop 在每轮收尾调用 Reset；超时说明本轮没有重挂定时器。
// English: waits for the loop's end-of-round Reset.
func (t *fakeFetcherTimer) waitReset(tb testing.TB) time.Duration {
	tb.Helper()
	select {
	case d := <-t.resets:
		return d
	case <-time.After(2 * time.Second):
		tb.Fatal("loop 未在每轮收尾 Reset timer")
		return 0
	}
}

// waitLoopCreated 等待 loop 首次通过测试缝创建定时器，确认 goroutine 已启动。
// English: waits until loop creates its timer through the test seam.
func waitLoopCreated(tb testing.TB, ch <-chan time.Duration) time.Duration {
	tb.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(2 * time.Second):
		tb.Fatal("loop 未创建定时器")
		return 0
	}
}

// newLoopTestFetcher 构造最小 Fetcher 并注入假 timer 工厂；固定休市日历为空、重置节流状态。
// English: builds a minimal Fetcher with the fake timer factory and clean global fixtures.
func newLoopTestFetcher(t *testing.T, ft *fakeFetcherTimer) (*Fetcher, <-chan time.Duration) {
	t.Helper()
	SetClosedDays(nil)
	t.Cleanup(func() { SetClosedDays(nil) })
	resetThrottleForTest(t)
	created := make(chan time.Duration, 1)
	f := NewFetcher(nil, &MarketAPI{}, NewDataCoordinator(&MarketAPI{}, nil))
	f.loopTimerFn = func(d time.Duration) fetcherTimer {
		created <- d
		return ft
	}
	return f, created
}

// TestFetcherLoopRearmsTimerAfterActiveFetch 活跃时段连续两跳：每跳都要 fetch 且每跳收尾都 Reset。
// English: active session — two consecutive ticks both fetch and re-arm the timer.
func TestFetcherLoopRearmsTimerAfterActiveFetch(t *testing.T) {
	ft := newFakeFetcherTimer()
	f, created := newLoopTestFetcher(t, ft)
	f.loopNowFn = func() time.Time { return at(2026, 8, 4, 10, 0) }
	var fetches atomic.Int32
	f.loopFetchFn = func() { fetches.Add(1) }
	f.Start()
	defer f.Stop()
	waitLoopCreated(t, created)
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 1 {
		t.Fatalf("首跳后 loopFetch=%d，want 1", got)
	}
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("第二跳后 loopFetch=%d，want 2", got)
	}
}

// TestFetcherLoopResumesAfterInactivePause 非活跃首跳不采集但必须重挂；时钟切活跃后下一跳恢复采集。
// English: inactive start pauses without fetching but still re-arms; switching to active resumes.
func TestFetcherLoopResumesAfterInactivePause(t *testing.T) {
	ft := newFakeFetcherTimer()
	f, created := newLoopTestFetcher(t, ft)
	var mu sync.Mutex
	now := at(2026, 8, 4, 16, 0)
	f.loopNowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(v time.Time) {
		mu.Lock()
		now = v
		mu.Unlock()
	}
	var fetches atomic.Int32
	f.loopFetchFn = func() { fetches.Add(1) }
	f.Start()
	defer f.Stop()
	waitLoopCreated(t, created)
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 0 {
		t.Fatalf("非活跃首跳不应采集，got %d", got)
	}
	setNow(at(2026, 8, 4, 10, 0))
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 1 {
		t.Fatalf("切活跃后应采集 1 次，got %d", got)
	}
}

// TestFetcherLoopRearmsAfterFetchPanic fetch 内 panic 被 recover 后循环仍须重挂定时器并继续工作。
// English: a recovered fetch panic must not skip the end-of-round Reset.
func TestFetcherLoopRearmsAfterFetchPanic(t *testing.T) {
	ft := newFakeFetcherTimer()
	f, created := newLoopTestFetcher(t, ft)
	f.loopNowFn = func() time.Time { return at(2026, 8, 4, 10, 0) }
	var fetches atomic.Int32
	f.loopFetchFn = func() {
		n := fetches.Add(1)
		if n == 1 {
			panic("模拟 fetch panic")
		}
	}
	f.Start()
	defer f.Stop()
	waitLoopCreated(t, created)
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 1 {
		t.Fatalf("panic 首跳后 loopFetch=%d，want 1", got)
	}
	ft.fire(t)
	ft.waitReset(t)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("panic 恢复后第二跳 loopFetch=%d，want 2", got)
	}
}

// TestFetcherLoopUsesFreshIntervalEachRound 每轮按 f.interval() 重挂：热改间隔与 Fast TTL 下一跳生效。
// English: every Reset uses the fresh interval (hot change + Fast TTL).
func TestFetcherLoopUsesFreshIntervalEachRound(t *testing.T) {
	ft := newFakeFetcherTimer()
	f, created := newLoopTestFetcher(t, ft)
	f.SetRefreshInterval(4 * time.Second)
	f.loopNowFn = func() time.Time { return at(2026, 8, 4, 10, 0) }
	var fetches atomic.Int32
	f.loopFetchFn = func() { fetches.Add(1) }
	f.Start()
	defer f.Stop()
	if got := waitLoopCreated(t, created); got != 4*time.Second {
		t.Fatalf("初始间隔=%v，want 4s", got)
	}
	ft.fire(t)
	if got := ft.waitReset(t); got != 4*time.Second {
		t.Fatalf("首跳后 Reset=%v，want 4s", got)
	}
	f.SetRefreshInterval(2 * time.Second)
	ft.fire(t)
	if got := ft.waitReset(t); got != 2*time.Second {
		t.Fatalf("热改后 Reset=%v，want 2s", got)
	}
	for i := 0; i < 20; i++ {
		Throttle().Observe(quoteFeedScope, Outcome{OK: true})
	}
	ft.fire(t)
	if got := ft.waitReset(t); got != time.Second {
		t.Fatalf("Fast 后 Reset=%v，want 1s（2s×0.5）", got)
	}
	if fetches.Load() != 3 {
		t.Fatalf("loopFetch=%d，want 3", fetches.Load())
	}
}

// TestFetcherLoopRefreshesSnapshotAcrossTicks loop 连续两跳驱动快照刷新（价格/陈旧度读数可见）。
// English: loop refreshes the visible snapshot across consecutive ticks.
func TestFetcherLoopRefreshesSnapshotAcrossTicks(t *testing.T) {
	ft := newFakeFetcherTimer()
	f, created := newLoopTestFetcher(t, ft)
	f.loopNowFn = func() time.Time { return at(2026, 8, 4, 10, 0) }
	var fetches atomic.Int32
	f.loopFetchFn = func() {
		n := fetches.Add(1)
		f.IngestSnapshot(&MarketSnapshot{
			Stocks: map[string]*StockInfo{
				"600000": {Code: "600000", Price: 10 + float64(n)},
			},
			Time:   time.Now(),
			Source: QuoteSourceSina,
		})
	}
	f.Start()
	defer f.Stop()
	waitLoopCreated(t, created)
	ft.fire(t)
	ft.waitReset(t)
	if q := f.SnapshotQuote("600000"); q == nil || q.Price != 11 {
		t.Fatalf("首跳快照=%v，want 600000=11", q)
	}
	ft.fire(t)
	ft.waitReset(t)
	if q := f.SnapshotQuote("600000"); q == nil || q.Price != 12 {
		t.Fatalf("第二跳快照=%v，want 600000=12", q)
	}
	if d := f.Staleness(); d < 0 {
		t.Fatalf("Staleness=%v，want >=0", d)
	}
}
