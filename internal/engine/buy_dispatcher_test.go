// buy_dispatcher_test.go §A+B 异步下单分发器（事件驱动热路径）测试：
// 信号经同步守卫后入 buyCh，worker 调用网关下单，scoring 循环不被网关 RTT 阻塞。
// English: A+B async order dispatcher tests — signal passes synchronous guards,
// enqueues on buyCh, a worker calls the gateway; the scoring loop is never blocked by gateway RTT.
package engine

// §SESSION-WINDOW：本文件测试夹具统一注入固定时钟（见 testclock_test.go），钉到当日北京时 10:15；不固定会在 09:15–09:30 与 14:52 后假红。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// newAsyncEngine 构造异步下单引擎 + mock 网关测试夹具。
func newAsyncEngine(t *testing.T) (*Engine, *store.DB, *httptest.Server, *[]map[string]interface{}, *sync.Mutex) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "qmt.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// §M12-A：同 newQMTEngine——异步链路的用例主题是"入队/排空/幂等"，不是资金门控；
	// 不播种新鲜账户行会被自动买入 fail-close 整腿拦在入口，orders 恒 0 造成假红。
	if err := db.UpsertRealAccount(store.RealAccount{UserID: "u_1", AvailableCash: 10_000_000,
		UpdatedAt: time.Now().In(cntime.Loc).Format("2006-01-02 15:04:05")}); err != nil {
		t.Fatalf("seed cash: %v", err)
	}

	// mock 柜台：/order 收到的每笔委托原样存进 orders 并固定回执 GW1，
	// 用例据此断言实际下单条数与委托内容。
	var mu sync.Mutex
	var orders []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/order" && r.Method == "POST" {
			var req map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, `{"ok":false,"err":"bad body"}`, 400)
				return
			}
			mu.Lock()
			orders = append(orders, req)
			mu.Unlock()
			w.Write([]byte(`{"ok":true,"order_id":"GW1"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { db.Close() })

	// 夹具统一装配：QMT 开成 auto 模式指向 mock 柜台、每单固定 1 万元，
	// 让派发器用例只关心「信号有没有变成委托」。
	cfg := config.DefaultQMTConfig()
	cfg.Enabled = true
	cfg.Mode = "auto"
	cfg.GatewayURL = srv.URL
	cfg.FixedAmount = 10000
	// §503 显式允许同日恢复（缺省 0=禁止恢复）；守卫细节见 buy_queue_restore_guard_20270102_test.go。
	cfg.MaxBuyQueueRestoreAgeSec = 3600
	exec := trading.NewQMTClient(srv.URL, "", 2*time.Second, 0)
	ctrl := newPinnedController(exec, db, "u_1", cfg, nil)
	// §SESSION-WINDOW：引擎统一时钟钉到当日北京时 10:15（见 testclock_test.go 的 newPinnedEngine）。
	// 不固定会在 09:15–09:30 与 14:52 后假红：autoPlace 的禁挂闸吃 e.nowTime()，窗口内整轮不下单。
	e := newPinnedEngine()
	e.SetQMT(ctrl, db)
	return e, db, srv, &orders, &mu
}

// TestAsyncDispatcherPlacesOrder 信号入队后 worker 实际下单，scoring 循环不阻塞。
// English: a buy signal enqueues and a worker places it; the caller is not blocked.
func TestAsyncDispatcherPlacesOrder(t *testing.T) {
	e, _, srv, orders, mu := newAsyncEngine(t)
	defer srv.Close()
	e.StartBuyDispatcher(2)
	defer e.StopBuyDispatcher()

	sig := combat_agent.Signal{
		ID: "sig-1", Code: "600000", Name: "浦发银行", Strategy: "龙头",
		Direction: "做多", Action: "买入", Price: 10, Confidence: 0.9,
	}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}

	started := time.Now()
	e.autoPlace(sig, live) // 同步守卫 + 入队，应立即返回
	elapsed := time.Since(started)
	if elapsed > 50*time.Millisecond {
		t.Errorf("autoPlace 应立即返回（入队不阻塞），实际耗时 %v", elapsed)
	}

	// 等待 worker POST /order
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := len(*orders)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("worker 未在 3s 内下单，orders=%d", n)
		case <-time.After(50 * time.Millisecond):
		}
	}

	o := (*orders)[0]
	code, _ := o["code"].(string)
	if code != "600000.SH" {
		t.Errorf("code=%v, want 600000.SH", code)
	}
	sid, _ := o["signal_id"].(string)
	// §C6：战法分量走规范键（StrategyKeyOf）——内置「龙头」归一为 dragon，与准入探针同键空间。
	if want := "buy:600000:dragon:"; !startsWith(sid, want) {
		t.Errorf("signal_id=%q, want prefix %q", sid, want)
	}
}

// TestAsyncDispatcherDropsOnFullQueue buyCh 满时 autoPlace 必须立即返回（default 分支），
// 绝不能阻塞检测循环。本测试不启动 worker（避免依赖网关响应）。
// English: when buyCh is full, autoPlace must return immediately (default case),
// never blocking the detection loop. No worker is started here (avoids depending on the gateway).
func TestAsyncDispatcherDropsOnFullQueue(t *testing.T) {
	e, _, srv, _, _ := newAsyncEngine(t)
	defer srv.Close()
	e.mu.Lock()
	e.buyCh = make(chan buyTask, 1)
	e.buyStop = make(chan struct{})
	e.mu.Unlock()

	sig := combat_agent.Signal{
		ID: "s1", Code: "600000", Name: "浦发银行", Strategy: "龙头",
		Direction: "做多", Action: "买入", Price: 10,
	}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}
	e.autoPlace(sig, live) // 填满容量-1 的 channel

	done := make(chan struct{})
	go func() { e.autoPlace(sig, live); close(done) }() // 第二次应走 default
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("autoPlace 在 buyCh 满时阻塞了——会卡住检测循环")
	}
}

// TestAsyncDispatcherIdempotentKey 同一信号重复入队不阻塞，且 signal_id 唯一键确定（幂等由 orders 表保证）。
// 本测试不启动 HTTP worker，仅验证入队非阻塞与 channel 深度 + 唯一键格式。
// English: re-enqueuing the same signal returns immediately and keeps a deterministic signal_id (idempotency via DB unique key). No HTTP worker here.
func TestAsyncDispatcherIdempotentKey(t *testing.T) {
	e, _, srv, orders, mu := newAsyncEngine(t)
	defer srv.Close()
	// 手动建 capacity-64 channel（模拟 StartBuyDispatcher），不启 worker
	e.mu.Lock()
	e.buyCh = make(chan buyTask, 64)
	e.buyStop = make(chan struct{})
	e.mu.Unlock()

	sig := combat_agent.Signal{
		ID: "s1", Code: "600000", Name: "浦发银行", Strategy: "龙头",
		Direction: "做多", Action: "买入", Price: 10,
	}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}

	// §TZ-QUIET-RACE-BUDGET（2026-12-13）：「入队不阻塞」用**结构**判据证明，不用墙钟阈值。
	// 入队路径是 select{ case buyCh <- …: 异步; default: 同步兜底 }（结构上非阻塞），
	// 而全量 `go test ./... -race`（整机多包并行、-race 放大 5–20 倍开销）下入队**之前**的
	// 同步守卫/预算/读数链实测可达 85ms，与「入队是否阻塞」无关——旧 50ms 墙钟阈值因此假红。
	// 两条结构判据缺一不可：
	//   ① buyCh 深度==2：两次都走了 `case buyCh <-` 异步分支（而不是 default 同步兜底）；
	//   ② 零委托落到 mock 柜台：default 兜底会同步 placeOrderNow → POST /order，orders=0 即证明未走兜底。
	// 没有 worker 消费时两次调用仍返回、任务留在队列里 ⇒ 调用方在任务未被执行时立刻拿回控制权。
	e.autoPlace(sig, live)
	e.autoPlace(sig, live) // 同 signal_id，两次都应走异步入队分支
	if got, want := len(e.buyCh), 2; got != want {
		t.Fatalf("buyCh 深度=%d, want %d（两次都应异步入队，不走同步兜底）", got, want)
	}
	mu.Lock()
	placed := len(*orders)
	mu.Unlock()
	if placed != 0 {
		t.Fatalf("无 worker 时不应有同步兜底下单，orders=%d（说明入队走进了 default 兜底）", placed)
	}
	// 验证唯一键格式（与 autoPlace 内一致）：buy:<code>:<规范战法键>:<交易日>（§C6 与探针同源）
	id := fmt.Sprintf("buy:%s:%s:%s", pureTsCode(sig.Code), signalctl.StrategyKeyOf(sig), data.TradingDayDate(time.Now()))
	if !startsWith(id, "buy:600000:dragon:") {
		t.Errorf("signal_id=%q, want prefix buy:600000:dragon:", id)
	}
}

// startsWith 字符串前缀判断（测试断言辅助）。
func startsWith(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// TestBuyQueueDepthGauge §AUDIT-PM 2026-09-15：buy_queue_depth 量规随入队/出队实时跟踪
// 队列深度——崩溃丢单观测面（buyCh 为内存队列，深度=重启瞬间可能丢失的待下单信号数）。
// 两段断言：入队侧用手工 channel（无 worker，深度确定）；出队侧用真 worker（下单落定后
// 深度必须归零，证明量规不是只增不减的死数字）。
// English: the gauge tracks enqueue/dequeue in real time; enqueue side deterministic with a manual
// channel, drain side asserts the gauge returns to 0 once a real worker has placed the order.
func TestBuyQueueDepthGauge(t *testing.T) {
	e, _, srv, _, _ := newAsyncEngine(t)
	defer srv.Close()
	e.mu.Lock()
	e.buyCh = make(chan buyTask, 64)
	e.buyStop = make(chan struct{})
	e.mu.Unlock()

	sig := combat_agent.Signal{
		ID: "s1", Code: "600000", Name: "浦发银行", Strategy: "龙头",
		Direction: "做多", Action: "买入", Price: 10,
	}
	live := map[string]*data.StockInfo{"600000": {Code: "600000", Price: 10}}

	e.autoPlace(sig, live)
	if v, ok := metrics.GetGauge("buy_queue_depth"); !ok || v != 1 {
		t.Fatalf("入队 1 笔后量规应为 1, got v=%d ok=%v", v, ok)
	}
	e.autoPlace(sig, live)
	if v, _ := metrics.GetGauge("buy_queue_depth"); v != 2 {
		t.Fatalf("入队 2 笔后量规应为 2, got %d", v)
	}

	// 出队侧：真 worker 引擎，等其下单落定后量规应归零。
	e2, _, srv2, orders2, mu2 := newAsyncEngine(t)
	defer srv2.Close()
	e2.StartBuyDispatcher(1)
	defer e2.StopBuyDispatcher()
	e2.autoPlace(combat_agent.Signal{
		ID: "s2", Code: "600000", Name: "浦发银行", Strategy: "龙头",
		Direction: "做多", Action: "买入", Price: 10,
	}, live)
	deadline := time.After(5 * time.Second)
	for {
		mu2.Lock()
		n := len(*orders2)
		mu2.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker 5s 内未下单")
		case <-time.After(30 * time.Millisecond):
		}
	}
	if v, ok := metrics.GetGauge("buy_queue_depth"); !ok || v != 0 {
		t.Fatalf("worker 消费后量规应归零, got v=%d ok=%v", v, ok)
	}
}
