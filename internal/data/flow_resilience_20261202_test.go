// flow_resilience_20261202_test.go — §292 A8-1/A8-2 资金流韧性锁（2026-12-02）。
//
// 四条：① 传输层失败会重试、逻辑应答不重试；② 同 scope 单飞（并发只打一次上游）；
// ③ fflow 走失败率判据（一半成功不熔断）；④ 其它东财接口仍是"连续 5 次"（负锁）。
package data

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFlowRetryableWhitelist 重试白名单：传输层/反爬/5xx 重试，逻辑应答与熔断不重试。
// 为什么这条必须锁：把"非空即重试"写上去，等于把请求量翻三倍，WAF 只会更早掐。
func TestFlowRetryableWhitelist(t *testing.T) {
	retry := []error{
		errors.New("empty body from eastmoney"),
		errors.New("eastmoney returned html (anti-crawler)"),
		errors.New("market money flow http (1.000001): http status 502"),
		errors.New("dial tcp: connection reset by peer"),
		errors.New("Get \"https://push2his...\": EOF"),
	}
	for _, err := range retry {
		if !flowRetryable(err) {
			t.Fatalf("传输层/反爬形态应重试: %v", err)
		}
	}
	noRetry := []error{
		nil,
		ErrFlowNoData,
		errors.New("eastmoney: no moneyflow-history data"),
		errors.New("eastmoney circuit-breaker open (push2his...): fast-fail (cooldown)"),
		errors.New("parse fflow: non-numeric field"),
	}
	for _, err := range noRetry {
		if flowRetryable(err) {
			t.Fatalf("逻辑应答/熔断不该重试: %v", err)
		}
	}
}

// TestFlowWithRetryBoundedAndCounted 重试有界（最多 3 次）且计入读数；成功即停。
func TestFlowWithRetryBoundedAndCounted(t *testing.T) {
	var calls atomic.Int64
	before := FlowRetryTotal()
	// 前两次 EOF（可重试），第三次成功。
	got, err := flowWithRetry(func() (int, error) {
		n := calls.Add(1)
		if n < 3 {
			return 0, errors.New("read: EOF")
		}
		return 42, nil
	})
	if err != nil || got != 42 {
		t.Fatalf("第三次应成功: got=%d err=%v", got, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("应恰好尝试 3 次，got %d", calls.Load())
	}
	if d := FlowRetryTotal() - before; d != 2 {
		t.Fatalf("两次重试应计入读数，got %d", d)
	}

	// 一直失败：只尝试 flowAttempts 次，且不再继续。
	calls.Store(0)
	if _, err := flowWithRetry(func() (int, error) {
		calls.Add(1)
		return 0, errors.New("read: EOF")
	}); err == nil {
		t.Fatal("全失败应返回错误")
	}
	if calls.Load() != flowAttempts {
		t.Fatalf("重试次数必须有界（%d），got %d", flowAttempts, calls.Load())
	}

	// 逻辑应答：一次都不重试。
	calls.Store(0)
	if _, err := flowWithRetry(func() (int, error) {
		calls.Add(1)
		return 0, ErrFlowNoData
	}); err == nil {
		t.Fatal("应返回原错误")
	}
	if calls.Load() != 1 {
		t.Fatalf("逻辑应答不许重试，got %d 次", calls.Load())
	}
}

// TestFlowDoSingleFlight 同 scope 并发只打一次上游；不同 scope 各打一次。
func TestFlowDoSingleFlight(t *testing.T) {
	var calls atomic.Int64
	const workers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			v, err := flowDo("test|single", func() (int, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond) // 让后到者真的撞上进行中的那次
				return 7, nil
			})
			if err != nil {
				t.Errorf("worker %d: %v", idx, err)
				return
			}
			results[idx] = v
		}(i)
	}
	close(start)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("同 scope 并发应只打一次上游，got %d", calls.Load())
	}
	for i, v := range results {
		if v != 7 {
			t.Fatalf("worker %d 应拿到共享结果 7，got %d", i, v)
		}
	}
}

// TestFlowBreakerFailureRateVsConsecutive fflow 走失败率判据，其它接口仍走连续 5 次。
func TestFlowBreakerFailureRateVsConsecutive(t *testing.T) {
	m := &MarketAPI{emBreakers: make(map[string]*emBreaker)}
	fflowScope := "push2his.eastmoney.com/api/qt/stock/fflow/daykline/get"
	if !isFlowBreakerScope(fflowScope) {
		t.Fatalf("fflow 路径必须被识别: %s", fflowScope)
	}
	for _, s := range []string{"push2.eastmoney.com/api/qt/clist/get", "push2.eastmoney.com/api/qt/stock/get", "push2.eastmoney.com/api/qt/stock/kline/get"} {
		if isFlowBreakerScope(s) {
			t.Fatalf("负锁：非 fflow 接口不许走失败率判据: %s", s)
		}
	}

	// ① 一半成功一半失败（5 失败 / 5 成功）：**不许**熔断——这正是现网被间歇切断时的形态。
	for i := 0; i < 5; i++ {
		m.emRecord(fflowScope, errors.New("read: EOF"))
		m.emRecord(fflowScope, nil)
	}
	if !m.emAllow(fflowScope) {
		b := m.emBreakers[fflowScope]
		t.Fatalf("50%% 失败率不该熔断（样本=%d 失败=%d），否则比上游更早把腿关掉", b.n, b.fails)
	}

	// ② 连续失败攒到阈值（10 样本里 ≥4 失败且 ≥6 样本）：必须熔断。
	for i := 0; i < flowFailMinSample; i++ {
		m.emRecord(fflowScope, errors.New("read: EOF"))
	}
	if m.emAllow(fflowScope) {
		t.Fatal("失败率超阈值后必须熔断")
	}

	// ③ 负锁：其它接口连败 5 次即熔断（判据不许被一起放宽）。
	other := "push2.eastmoney.com/api/qt/clist/get"
	for i := 0; i < emBreakerThreshold; i++ {
		m.emRecord(other, errors.New("read: EOF"))
	}
	if m.emAllow(other) {
		t.Fatal("非 fflow 接口仍应按连续 5 次熔断")
	}
}

// TestFlowBreakerHalfOpenSingleProbe 冷却到期后只放一个探针；探针成功即恢复并清空窗口。
func TestFlowBreakerHalfOpenSingleProbe(t *testing.T) {
	m := &MarketAPI{emBreakers: make(map[string]*emBreaker)}
	scope := "push2his.eastmoney.com/api/qt/stock/fflow/daykline/get"
	for i := 0; i < flowFailMinSample; i++ {
		m.emRecord(scope, errors.New("read: EOF"))
	}
	if m.emAllow(scope) {
		t.Fatal("应处于熔断态")
	}
	// 模拟冷却到期（不真的等 30s）。
	m.emBreakerMu.Lock()
	m.emBreakers[scope].openUntil = time.Now().Add(-time.Second)
	m.emBreakerMu.Unlock()

	if !m.emAllow(scope) {
		t.Fatal("冷却到期后应放出一个探针")
	}
	if m.emAllow(scope) {
		t.Fatal("探针在途时第二个调用者必须继续快速失败（否则等于没限流）")
	}
	m.emRecord(scope, nil) // 探针成功
	if !m.emAllow(scope) {
		t.Fatal("探针成功后应恢复全速")
	}
	b := m.emBreakers[scope]
	if b.needProbe || b.probing {
		t.Fatalf("恢复后不该再处于半开态: needProbe=%v probing=%v", b.needProbe, b.probing)
	}
	if b.fails != 0 {
		t.Fatalf("探针成功应清空失败率窗口，got n=%d fails=%d", b.n, b.fails)
	}
}
