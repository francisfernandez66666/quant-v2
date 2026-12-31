// controller.go — 交易执行控制器：监听 QMT 配置热加载，维护网关连接/熔断状态，执行下单并落库幂等。
// 网关失联/心跳超时 → 熔断暂停全部下单并告警；恢复自动解熔。本地订单以 signal_id 唯一键幂等。
// English: trade execution controller — hot-reads the QMT config, tracks gateway connectivity/circuit
// breaking, places orders and persists them idempotently. Gateway loss / heartbeat timeout trips a
// circuit breaker that pauses all orders and alerts; recovery auto-unbreaks. Local orders dedupe on
// the signal_id unique key.
package trading

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/risk"
	"quant-trading-v2/internal/store"
)

// execHolder 统一 atomic.Value 存储载荷：同一具体类型避免 Store 不同类型触发 panic。
// English: uniform payload for atomic.Value so the stored concrete type never changes.
type execHolder struct{ e Executor }

// Controller 交易执行控制器。
// English: Controller is the trade execution controller.
type Controller struct {
	mu sync.RWMutex // 保护控制器状态字段的读写锁

	// §R3-1 P0-C 下单互斥：PlaceOrder 的 守卫检查→占位落库→网关下单→单号回填 整段串行化。
	// 此前三步之间存在 TOCTOU 窗口——两个不同 signal_id 的并发请求都能通过预算预检后
	// 双双真实下单（超预算）；HTTP 手动入口与引擎自动入口并存时是现实资损风险。
	// 只串行化下单路径（HealthCheck/StateSnapshot 等读路径不取该锁），单实盘账户场景无吞吐损失。
	orderMu sync.Mutex // 下单路径互斥锁

	exec             atomic.Value     // 下单执行器（真实网关 / noop）——§修复 FIX#7 原子引用，持 Executor 接口
	store            *store.DB        // 研究库（real_positions/orders/fills 落库）
	cfg              config.QMTConfig // 当前生效的 QMT 配置（热加载替换）
	userID           string           // 归属账号（多账号模式下各引擎独立控制器）
	legacyCashGlobal bool             // 是否允许读 user_id='' 遗留资金行（仅 owner/旧部署）
	lastReconcileAt  time.Time        // §W6-a 上次主动对账时间（节流用）

	// §QMT-PENDING 待生效配置（开关队列）：普通配置变更（enabled/mode/白名单/纪律）先入队，
	// 由引擎在交易时段（scoreCycle 的 IsActiveSession 门控内）调用 ApplyPendingConfig 才真正
	// 应用到 c.cfg 并重建 executor（Noop↔QMTClient）。避免休市时配置变更立即翻转实盘行为、
	// 以及"构建时固化 Noop 后永远不下单"的 executor 固化 bug。halt（kill-switch）走 UpdateConfig
	// 立即生效，不进队列——紧急停止语义必须即时。
	// English: pending config (switch queue). Ordinary config changes are queued and only applied at
	// trading session via ApplyPendingConfig, which also rebuilds the executor (Noop↔QMTClient) to avoid
	// the build-time-Noop-stuck bug. halt (kill-switch) bypasses the queue via UpdateConfig — immediate.
	pendingCfg *config.QMTConfig // 待生效配置（nil=无待应用变更）

	// 熔断状态：tripped=true 表示网关失联/心跳超时，暂停一切新下单
	tripped      bool      // 是否处于熔断状态
	tripAt       time.Time // 熔断触发时间
	tripReason   string    // 熔断原因
	lastHealthAt time.Time // 最近一次健康探测时间（节流）
	lastHealthy  bool      // 最近一次健康探测是否成功
	lastFailAt   time.Time // §CB-RUNSTART 本轮连续失联的起点时间（探测成功即清零；非"最近一次失败时间"）

	// §EXT-BRAIN-1104 桥心跳读数（外脑模式档 3 的判据之一）。
	// lastQueuedKnown=false 表示"这条读数没拿到"（执行器不提供该能力 / 还没探过），
	// **不许**拿零值冒充"桥已断"（§M2 未知不装新鲜的同族口径）。
	// lastQueuedConnected 只有在 known 为真时才有意义。
	// English: bridge-heartbeat reading for the external-brain tier; unknown stays unknown.
	lastQueuedKnown     bool // 是否已拿到桥心跳读数
	lastQueuedConnected bool // 桥心跳是否新鲜（queued_connected）

	// 互通健康展示数据（仪表盘-系统）：下行=首尔探测广州网关，上行=广州网关回报到首尔。
	lastLatencyMs         int64     // 最近一次健康探测往返时延（毫秒）
	lastReportAt          time.Time // 最近一次收到网关回报时间（尝试/到达，非入账确认）
	lastReportKind        string    // 最近一次回报类型（trade/order/positions/disconnect）
	lastReportAppliedAt   time.Time // WQ5：最近一次回报被真实处理/入账的时间（accepted/applied）
	lastReportAppliedKind string    // WQ5：最近一次入账回报类型

	// §ROBUST 早期预警：健康→失败的首跳立即告警（区别于熔断的 high 级），恢复后复位。
	warnedUnhealthy bool // 是否已发出过健康转失败早期预警

	// §R4-1 撤单闭环节流状态（mu 保护）
	lastSweepAt       time.Time // 最近一次 SweepOrders 执行时间（30s 节流）
	lastCloseSweepDay string    // 最近一次执行收盘清单的交易日（每日一次）
	// §TRADE-CARD（2026-11-05）撤单动作快照（mu 保护）：order_id → 当日 SweepOrders 对这一笔
	// 委托做过的真实动作。交易提示卡上的"撤"只读这里，**不在展示层重判超时/信号消失**；
	// 类型、当日失效与封顶的理由全写在 sweepActionLimit 的文件头注释里。
	// English: per-order cancel actions taken by this process today — the ONLY face the advice
	// card reads for the 撤 verb (the card never re-decides staleness itself).
	lastSweepDay     string
	sweepActionsByID map[string]SweepAction
	// §C1b 跨日陈旧买单无条件清扫的独立节流戳（mu 保护）：不受 Enabled/Tripped 管辖，
	// 故不能复用 lastSweepAt（后者在早退分支之前不被推进）。
	lastStaleSweepAt time.Time

	// §ORDER-STATE-PULL（2026-10-30）：网关当日委托状态拉取的独立节流戳（mu 保护）。
	// 为什么要有这条腿：终态只有"推"一条路，推丢/推失败就永久分叉（当天两笔卡单事故）。
	lastOrderReconAt time.Time
	// orderMissingHits 阶段二（默认关）的"连续查无此单"计数：signal_id → 连续轮数。
	// 只对真实委托号（非 pend:/seq: 占位）计数；看到一次就清零。
	orderMissingHits map[string]int

	// §ORDER-STATE-PULL-STALE（2026-11-02，缺省关）：跨交易日在途行的独立节流戳与缺失计数。
	// 计数与当日那份（orderMissingHits）**刻意分开**：两者查的是不同日的网关账本，混在一本里
	// 会出现"当日快照看到过、历史日查无"被算成看到过——放额度的证据链就被自己污染了。
	lastStalePullAt time.Time
	stalePullMiss   map[string]int

	// §WS-B 交割单对账节流：lastSettleDay 记录最近对账交易日（每日一次，mu 保护）
	// §D4（2026-09-22 修复批）语义收紧：**只在 SettleDay 成功后**才写本字段（失败回滚/不置位），
	// 否则一次网关故障就把当日对账永久跳过。English: only a successful settlement marks the day done.
	lastSettleDay string // 最近一次 SettleDay **成功**的交易日
	// §D4 失败节流重试：lastSettleAttemptAt=最近一次对账尝试时刻（无论成败，防死循环重投），
	// settleFailDay/settleFailCount=当日失败次数（opslog 留痕可数）。三处均 mu 保护。
	// English: §D4 retry throttle + per-day failure counter (attempt stamp guards against hot looping).
	lastSettleAttemptAt time.Time // 最近一次对账尝试时刻（成功或失败都推进）
	settleFailDay       string    // 失败计数归属的交易日
	settleFailCount     int       // 该交易日累计失败次数
	// §P2-E（2026-10-06 修复批 波 5）跳过态的当日戳（mu 保护）：
	// lastSettleDay 的语义是"当日**真比对过**"，跳过绝不写它；本两项只用于
	// "同一结构性原因当日只留痕一次"的短路判据（原因为何必须一起看，否则先发生的
	// NoFetcher 会把之后真能跑的窗口永久挡在门外）。
	// English: §P2-E — per-day skip stamp (reason-aware); never advances lastSettleDay.
	lastSettleSkipDay     string        // 最近一次"本轮未验证"归属的交易日
	lastSettleSkipOutcome SettleOutcome // 该日最近一次结论（只认 NoFetcher 做当日短路）

	// §WS-C 风控闸口统一入口：placeOrder 的全部前置守卫收敛到 risk.Gate.CheckLiveOrder
	//（controller 只保留 orderMu 串行、幂等与 executor 分发）。新闸命中即记录+告警。
	// English: §WS-C unified risk gate — all pre-order guards live in risk.Gate.CheckLiveOrder.
	gate *risk.Gate

	// 通知回调（告警熔断/恢复）：由上层注入（SSE/notify）。
	onAlert func(level, title, content string) // 告警回调（可空）

	// windows §CANCEL-STATE（2026-10-28）：禁挂单/禁撤单时段闸。
	// 为什么挂在控制器而不是散落在各调用点：闸门必须"一处生效"——自动下单、手动下单、
	// 例行撤单、紧急停止四条路径都要过同一张表；散落实现必然出现某条路径漏掉的口子。
	// 用指针持有是因为它需要随配置热替换（配置串改了要重建窗口表）。
	windows *SessionWindows

	// nowFn §CANCEL-STATE：可注入时钟（默认 time.Now）。时段闸是"按钟点拒绝"的逻辑，
	// 不注入时钟就没法在测试里稳定复现 09:20/14:52/14:57 三个边界——只能靠真实等到那个点。
	nowFn func() time.Time
}

// NewController 创建控制器。onAlert 可空。
// English: NewController builds a controller; onAlert may be nil.
func NewController(exec Executor, db *store.DB, userID string, cfg config.QMTConfig, onAlert func(level, title, content string)) *Controller {
	if exec == nil {
		exec = NoopExecutor{}
	}
	c := &Controller{
		store:   db,
		userID:  userID,
		cfg:     cfg,
		onAlert: onAlert,
	}
	c.exec.Store(execHolder{exec}) // §FIX#7 executor 走原子引用
	// §WS-C 风控闸：告警回调复用 onAlert（新闸高优告警；存量守卫静默）。
	c.gate = risk.NewGate(db, userID, onAlert)
	// §CANCEL-STATE：时段闸随配置构建（配置串非法时回退出厂默认并告警，见 NewSessionWindows）。
	c.windows = c.buildWindows(cfg)
	// 可注入时钟默认取系统时间；测试用 SetNow 固定时刻。
	c.nowFn = time.Now
	return c
}

// SetNow §CANCEL-STATE：注入时钟（测试专用）。传 nil 恢复系统时间。
// ⚠️ 只钉时段闸（NewOrderBlockedByWindow/CancelBlocked）这一把——资金新鲜度
// （AvailableCashBook → CashReportFresh）刻意保持真实挂钟，manual_cash_book_test.go
// 头注写明"夹具不许顺手把这里也钉"（§0925EVE-W3-F 同族事故：一钉就把
// "40 分钟前"种成"未来 4 小时"，fresh 恒真）。
func (c *Controller) SetNow(fn func() time.Time) {
	c.mu.Lock()
	if fn == nil {
		c.nowFn = time.Now
	} else {
		c.nowFn = fn
	}
	c.mu.Unlock()
}

// SetLegacyCashGlobal 设置资金读取是否允许 legacy 全局行（owner/旧部署=true；其他账号=false）。
// English: toggles the legacy empty-user cash fallback for this account's controller.
func (c *Controller) SetLegacyCashGlobal(v bool) {
	c.mu.Lock()
	c.legacyCashGlobal = v
	c.mu.Unlock()
	if c.gate != nil {
		c.gate.SetLegacyCashGlobal(v)
	}
}

// GetRealAccountFor 按控制器资金口径读账户：本账号遵循 legacy 开关，其他账号只读自己的行。
func (c *Controller) GetRealAccountFor(uid string) (store.RealAccount, error) {
	if c.store == nil {
		return store.RealAccount{}, fmt.Errorf("real book not available")
	}
	if uid == c.userID {
		return c.store.GetRealAccountScoped(uid, c.legacyCashGlobal)
	}
	return c.store.GetRealAccountOwn(uid)
}

// TotalAssetsFor 总资产读取（现金+持仓市值），口径同 GetRealAccountFor。
func (c *Controller) TotalAssetsFor(uid string) (float64, error) {
	if c.store == nil {
		return 0, fmt.Errorf("real book not available")
	}
	if uid == c.userID {
		return c.store.TotalAssetsScoped(uid, c.legacyCashGlobal)
	}
	return c.store.TotalAssetsScoped(uid, false)
}

// now 取当前时刻（走可注入时钟）。
func (c *Controller) now() time.Time {
	c.mu.RLock()
	fn := c.nowFn
	c.mu.RUnlock()
	if fn == nil {
		return cntime.Now()
	}
	return fn()
}

// buildWindows 按配置串构建时段闸；配置非法时回退出厂默认并把问题显式告警。
// 为什么不让"配置写错"变成"闸门静默失效"：静默失效＝回到 2026-10-28 的事故形态，
// 而告警至少让人知道配置没生效。
// English: builds the session-window guard; malformed config falls back to defaults and alerts.
func (c *Controller) buildWindows(cfg config.QMTConfig) *SessionWindows {
	sw, err := NewSessionWindows(cfg.NoCancelWindows, cfg.NoNewOrderWindows)
	if err != nil {
		log.Printf("[trading] §CANCEL-STATE 时段窗口配置异常，已回退出厂默认: %v", err)
		if c.onAlert != nil {
			c.onAlert("warning", "时段窗口配置异常", err.Error())
		}
	}
	return sw
}

// execRef 返回当前生效的下单执行器（原子读；nil 兜底 Noop）。
// §修复 FIX#7（2026-09-04）：executor 由 ApplyPendingConfig 在交易时段被替换，其余路径并发读取。
// 旧实现裸字段读写构成 data race（go test -race 可复现），且替换窗口内入队任务可能命中错误执行器
// （如真单任务在切换成 Noop 后被当作业务拒单静默丢弃）。统一走原子引用后替换与读取天然互斥。
// English: §FIX#7 — the executor is swapped at trading session by ApplyPendingConfig while other
// goroutines (worker / sweep / health) read it concurrently; the old plain field raced and could hand a
// real order to the wrong executor mid-swap. Reads now go through this atomic getter.
func (c *Controller) execRef() Executor {
	v := c.exec.Load()
	if v == nil {
		return NoopExecutor{}
	}
	return v.(execHolder).e
}

// UpdateConfig 立即应用配置（紧急语义）：halt（kill-switch）/ 测试直接生效，不进队列。
// 注意：只更新 c.cfg，不重建 executor——executor 类型由构建或 ApplyPendingConfig 决定。
// English: UpdateConfig applies config immediately (emergency semantics) — halt/kill-switch and tests
// take effect right away, bypassing the queue. Only updates c.cfg; the executor type is decided at
// build or by ApplyPendingConfig.
func (c *Controller) UpdateConfig(cfg config.QMTConfig) {
	// §CANCEL-STATE：时段闸随配置重建（配置串改了必须立刻生效，否则闸门与配置口径漂移）。
	// 构建在锁外做（纯函数，只读 cfg），换指针在锁内做——windowsRef() 每轮下单都要读这个指针，
	// 锁外赋值会与它构成 data race（-race 可复现），闸门因此可能在某一轮读到半个指针。
	sw := c.buildWindows(cfg)
	c.mu.Lock()
	c.cfg = cfg
	c.windows = sw
	c.mu.Unlock()
}

// QueueConfigUpdate 将配置变更放入待生效队列（开关队列）：仅记录，不立即应用。
// 由引擎每轮热同步调用（GetQMTConfigFor 最新值），交易时段由 ApplyPendingConfig 消费。
// English: QueueConfigUpdate queues a config change (switch queue) without applying it. Called by the
// engine's hot-sync each cycle with the latest GetQMTConfigFor; consumed by ApplyPendingConfig at the
// trading session.
func (c *Controller) QueueConfigUpdate(cfg config.QMTConfig) {
	c.mu.Lock()
	cp := cfg
	c.pendingCfg = &cp
	c.mu.Unlock()
}

// ApplyPendingConfig 在交易时段应用待生效配置并重建执行器（Noop↔QMTClient）。
// 返回是否真的有配置被应用。enabled && gateway_url 非空 → 真实网关客户端；否则回退 Noop。
// 这修复了"构建时 qmt.enabled=false 固化 NoopExecutor 后，即使配置开启也永不下单、
// Health 恒失败"的 executor 固化 bug。
// English: ApplyPendingConfig applies the queued config at the trading session and rebuilds the
// executor (Noop↔QMTClient) accordingly. Returns whether a config was actually applied. It fixes the
// build-time-Noop-stuck bug: once fixed to NoopExecutor, the chain could never place orders or pass
// Health even after the config was enabled.
func (c *Controller) ApplyPendingConfig() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingCfg == nil {
		return false
	}
	cfg := *c.pendingCfg
	c.pendingCfg = nil
	c.cfg = cfg
	needClient := cfg.Enabled && cfg.GatewayURL != ""
	_, isClient := c.exec.Load().(execHolder).e.(*QMTClient)
	switch {
	case needClient && !isClient:
		c.exec.Store(execHolder{NewQMTClient(cfg.GatewayURL, cfg.Token, time.Duration(cfg.TimeoutSec)*time.Second, 1)})
		log.Printf("[trading] QMT 实盘已启用，executor 切换为真实网关 (%s)", cfg.GatewayURL)
	case !needClient && isClient:
		c.exec.Store(execHolder{NoopExecutor{}})
		log.Printf("[trading] QMT 实盘已停用，executor 回退 Noop")
	}
	// §CANCEL-STATE：时段闸随待生效配置一起重建（配置热更新的唯一生效点之一）。
	c.windows = c.buildWindows(cfg)
	return true
}

// windowsRef 返回当前时段闸（nil 安全：未构建时按出厂默认判定）。
func (c *Controller) windowsRef() *SessionWindows {
	c.mu.RLock()
	sw := c.windows
	c.mu.RUnlock()
	if sw == nil {
		return DefaultSessionWindows()
	}
	return sw
}

// SessionWindowsSnapshot 供运维面回显当前生效的禁挂/禁撤窗口规则。
func (c *Controller) SessionWindowsSnapshot() map[string]string {
	return c.windowsRef().Describe()
}

// NewOrderBlockedByWindow §CANCEL-STATE：报告当前是否处于禁挂单窗口。
// 供 HTTP 层在调用 PlaceOrder **之前**判一次并映射 409（而不是让 PlaceOrder 的通用
// 400 "order rejected" 吞掉窗口语义——窗口是"现在不能做"，与"这笔单被拒"是两回事）。
// English: whether a new order is currently blocked by the session windows (HTTP 409 mapping).
func (c *Controller) NewOrderBlockedByWindow(now time.Time) (bool, string) {
	return c.windowsRef().NewOrderBlocked(now)
}

// CancelBlockedByWindow §CANCEL-STATE：报告当前是否处于禁撤单窗口（HTTP 409 映射）。
func (c *Controller) CancelBlockedByWindow(now time.Time) (bool, string) {
	return c.windowsRef().CancelBlocked(now)
}

// Enabled 是否启用实盘链路。
// English: Enabled reports whether the live-trading chain is on.
func (c *Controller) Enabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Enabled
}

// Mode 返回执行模式（auto/manual）。
// （Mode returns the execution mode auto/manual.）
func (c *Controller) Mode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Mode
}

// AvailableCash 返回最近一次网关上报的可用资金与其新鲜度（§M12-A 三态口径，2026-09-22 owner 定调）。
// 资产由广州网关每分钟对账上报（real_account 表，§M1）；返回值语义：
//   - (value, true)：账本可查且 30 分钟内有回报——value 是**真值**，0 就是真没钱；
//     或柜台回报不可信但 owner 维护了**当日**手动资金账（§MANUAL-BOOK-UNIFY 2026-11-06 裁决 1，
//     详见 AvailableCashBook）——value 是用户声称值，读数面必须标"非柜台实时读数"；
//   - (value/0, false)：未接账本库/两本账都查不到/柜台过期且没有当日手动账——**资金口径不可得**。
//
// 调用方（engine 自动买入腿）对 fresh=false 的处理是 **fail-close：不自动买**（保留手动通道），
// 并经 /api/qmt/state 的 cash_stale 暴露给前端降级横幅。旧两态口径（未知/过期一律返回 0、
// 调用方视为「不设限」放行）已废弃——H-4 事故证明冻结/断供的资金值与真零混在一起时，
// 要么全拦要么全放，两个方向都是事故。
// English: §M12-A three-state cash basis (owner verdict A, fail-close), plus the §MANUAL-BOOK-UNIFY
// fallback leg (counter stale AND owner maintained a same-day manual book → manual cash, fresh=true).
// fresh=false still means "no basis at all" and the auto-buy leg must NOT fire.
func (c *Controller) AvailableCash() (float64, bool) {
	cash, fresh, _ := c.AvailableCashBook()
	return cash, fresh
}

// AvailableCashBook §MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 1）：带来源的三态资金读数。
//
// 与 AvailableCash 的唯一新增是第三条返回值 source（"counter" / "manual" / "none"），
// 以及**柜台不新鲜时多一条回落腿**：
//   - 柜台回报新鲜 ⇒ 逐字今天的形态（(柜台值, true, "counter")）；
//   - 柜台不新鲜，但 owner 维护了**当日**手动资金账（asof 属今日、未被柜台接管覆盖）
//     ⇒ (手动值, true, "manual")——这就是裁决 1 要的"连不上就以手工为准"，
//     §M12-A 的 fail-close 从此只在两本账都拿不到时才落；
//   - 两本账都拿不到 ⇒ (柜台原值, false, "none")，调用方照旧不自动买。
//
// 为什么回落判据用 §M12-A 那把 30 分钟尺而不是新造一把：同一件事（柜台还在报数吗）
// 有四个读者，多一把尺就多一处能漂的地方；真源已收在 store.CashReportFresh（freshness.go 头注写明成因）。
//
// 不取控制器锁：与 AvailableCash 同（纯读库），因此在 Snapshot 的 RLock 临界区内调用安全。
func (c *Controller) AvailableCashBook() (float64, bool, string) {
	if c.store == nil {
		return 0, false, "none" // 未接账本库=两本账都读不到
	}
	acc, err := c.store.GetRealAccountScoped(c.userID, c.legacyCashGlobal)
	if err != nil {
		// 柜台查询失败：仍允许回落手动账（柜台报不出数正是裁决 1 要兜的那一格）。
		if cash, ok := c.manualCash(); ok {
			return cash, true, "manual"
		}
		return 0, false, "none"
	}
	// §M12-FIXTURE-20261116：新鲜判定的钟与播种侧必须同一把——这里用真实挂钟
	// （cntime.Now()），manual_cash_book_test.go 头注明文"夹具不许钉这把钟"；
	// 2026-11-15 的 43e631a 把 m12 测试播种侧钉到夹具钟 10:15、读取侧仍是真实钟，
	// 两钟只在 09:45–10:45 跑测试才碰巧对齐，其余时刻差 2h+ 被误判过期 → 假红。
	// 正解是播种侧回真实钟（见 m12_cash_gate_test.go m12SeedCash 注释）。
	if store.CashReportFresh(acc.UpdatedAt, cntime.Now()) {
		return acc.AvailableCash, true, "counter"
	}
	if cash, ok := c.manualCash(); ok {
		return cash, true, "manual"
	}
	// 带着原值返回 fresh=false，由调用方裁决（§M12-A 三态形态不变）。
	return acc.AvailableCash, false, "none"
}

// manualCash 读该账号当日可用的手动资金。读失败一律按"不可用"处理并留痕——
// 这里不许把"读不到"折成"手动账是 0"，那是 H-4 那族"真 0 与不可得混写"的原形。
func (c *Controller) manualCash() (float64, bool) {
	if c.store == nil {
		return 0, false
	}
	day := cntime.DayOf(cntime.Now())
	v, err := c.store.ManualBookViewFor(c.userID, day)
	if err != nil {
		log.Printf("[manual-book] 资金回落腿读取失败（按不可用处理，不冒充柜台）uid=%s: %v", c.userID, err)
		return 0, false
	}
	if !v.CashUsable {
		return 0, false
	}
	opslog.DayOnce("manualcash:"+c.userID, func() {
		opslog.Logf("quant", "§MANUAL-BOOK 柜台资金回报不可信，可用资金改用手动实盘 %.0f（asof=%s，非柜台实时读数）",
			v.Cash.Account.AvailableCash, v.CashAsOf)
	})
	return v.Cash.Account.AvailableCash, true
}
