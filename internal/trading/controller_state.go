// controller_state.go：自 controller.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package trading

import (
	"fmt"
	"log"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
)

// Tripped 是否处于熔断状态（网关失联/心跳超时）。
// English: Tripped reports whether the circuit breaker is open (gateway lost / heartbeat timeout).
func (c *Controller) Tripped() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tripped
}

// TripInfo 返回熔断详情。
// （TripInfo returns circuit-breaker details.）
func (c *Controller) TripInfo() (tripped bool, reason string, at time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tripped, c.tripReason, c.tripAt
}

// FriendLegState §FRIEND-LEG（2026-11-02）远端执行腿（朋友机器上的 QMT+网关）的可达性读数。
//
// 要抓的形态（本机腿不存在这一族）：远端腿**继续往上报成交与持仓**（所以上行的钱数看着很新，
// 上行新鲜度告警 uplink_stale 也不响），而**下行指令已经送不到**——健康探测走的是决策机→那台
// 机器的另一条腿，只有它会把"送不到"这件事单独暴露出来。本机腿连不上时下单当场就失败、
// 熔断器就在替它说话，所以这条读数只对 remote_leg=true 的账号存在。
//
// 分档（值即处置方向，告警文案与 metrics.friend_leg_state 量规同源）：
//   - 0 不是远端腿：没配 remote_leg 键（缺省 false＝今天形态）或实盘未启用。
//     运营那台单机部署永远落在这一档 ⇒ 今天现网一个字节都没改配置时，这条量规恒 0、
//     规则（ge 2）恒不触发，**equals-legacy 的读数面**。
//   - 1 远端腿可达/健康：最近一次 /health 探测成功且未熔断（含"已 kill-switch 停掉且腿仍可达"
//     ——那种组合的处置方向是"按停"而不是"失联"，不该并进 2）。
//   - 2 不可达：最近一次健康探测失败或已熔断。处置方向＝查链路：那台机器是否开机、
//     QMT/网关进程是否起着、overlay（WireGuard）是否通。
//   - 3 撤销未触达：该账号已被 kill-switch 停掉（cfg.Halted）**同时**腿仍不可达。
//     为什么必须与 2 分开（两者读的是同一份可达性判据，差别只在 Halted）：
//     2 的处置是"修链路"，3 的处置是"链路修不好就得有人去把那台机器彻底停掉/清待发"——
//     钥匙已经在这侧撤了，但那台机器收不到这个动作，它照旧持有当日在途委托与待发队列，
//     **钱还在它手上**。把 3 折进 2 就是让人去 ping 一个 ping 得通但不听命令的链路，
//     而真正需要的动作（停机清待发）没人被提示去做。
//
// 纪律（owner 边界，§OBS-GUARD / §STARVE-STALE 同规）：
//   - **纯读**，不发任何 HTTP、不建客户端、不推进任何状态字。本函数由打分循环的喂量规腿
//     每 30s 调用一次，观测腿自己发请求会与 HealthCheck 的节流打架，还会把"观测"变成"依赖"；
//   - **不写** st.Degrade / 熔断态 / /health.ok / 下单判定，只产出一个整数读数；
//   - 可达性只取控制器**已经有**的三个状态字（cfg.Halted / lastHealthy / tripped），
//     不引入新判据源——tripped 也要判是因为网关断线回报走 SetTripped 直接熔，
//     那条路径不会把 lastHealthy 置假（只看 lastHealthy 会把已熔断的腿报成健康）。
//
// English: §FRIEND-LEG — read-only reachability code for a remote execution leg (0 = not a remote
// leg / legacy default, 1 = reachable, 2 = unreachable, 3 = kill-switch applied but the leg is
// unreachable, i.e. the revocation never reached that machine). Kept separate from 2 because the
// disposal action differs. It reads only state the controller already holds and performs no HTTP.
func (c *Controller) FriendLegState() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.friendLegStateLocked()
}

// friendLegStateLocked 是四态判据的本体，**调用方必须已持有 c.mu**（读锁即可）。
// 单独拆出来只为一个理由：Snapshot() 已在 RLock 内，若直接调 FriendLegState() 就是递归读锁，
// Go 的 RWMutex 在有写者排队时递归 RLock 会死锁——而这里判据绝不允许有第二份。
func (c *Controller) friendLegStateLocked() int {
	// 0：这台机器上没有任何远端腿（未配键 / 实盘整体停用）——单机部署恒此档，永不报红。
	if !c.cfg.RemoteLegOn() || !c.cfg.Enabled {
		return 0
	}
	// 可达性判据：探测成功且未熔断。lastHealthy 的初值是 false，所以"进程刚起、还没探过"
	// 也读成不可达——这不是假红而是如实（没证据就不许冒充健康，与 FeedStats.Rounds 的
	// not_polled 态同取向）；实盘腿的健康探测在首个循环节拍就会发生，短暂 2 由规则侧
	// For=300s 的持续窗吃掉，健康腿几秒内翻回 1。
	reachable := c.lastHealthy && !c.tripped
	if reachable {
		return 1
	}
	if c.cfg.Halted {
		return 3 // 撤销未触达：见上面"为什么 3 不等于 2"
	}
	return 2
}

// SetLastReport 记录最近一次网关回报（上行通道 广州→首尔 的新鲜度证据，供 /api/qmt/state
// 与仪表盘-系统互通健康行展示；kind ∈ trade/order/positions/disconnect）。
// English: records the latest gateway report kind/time — evidence of the uplink (gateway→Seoul)
// freshness, surfaced via /api/qmt/state and the dashboard system row.
func (c *Controller) SetLastReport(kind string) {
	c.mu.Lock()
	c.lastReportAt = time.Now()
	c.lastReportKind = kind
	c.mu.Unlock()
}

type positionsTrustValue struct {
	state  string
	reason string
}

func (v positionsTrustValue) stateOrUnknown() string {
	if v.state == "" {
		return "unknown"
	}
	return v.state
}

// positionsTrustByController §497 / P1-EMPTY-POSITIONS-TRUST：按控制器指针保存最近一次
// 持仓快照可信度三态（与 data_quality 按 DB 缓存同姿势，不向 controller.go 加字段，
// §381 行数基线零增长）。从未收到持仓回报时为 ""（未知），前端不得画成 0 或空仓。
var positionsTrustByController sync.Map

func (c *Controller) positionsTrust() positionsTrustValue {
	if v, ok := positionsTrustByController.Load(c); ok {
		return v.(positionsTrustValue)
	}
	return positionsTrustValue{}
}

// SetPositionsTrust §497 / P1-EMPTY-POSITIONS-TRUST：state ∈ {"trusted", "untrusted"}；非法态回落 unknown。
func (c *Controller) SetPositionsTrust(state, reason string) {
	if state != "trusted" && state != "untrusted" {
		state = ""
	}
	positionsTrustByController.Store(c, positionsTrustValue{state: state, reason: reason})
}

// SetLastReportApplied WQ5 / §494：只在回报被真实处理/入账后调用。
// 与 SetLastReport（任何到达即刷新）分开，避免把一次 4xx/丢弃的 attempt 当成 applied 健康。
func (c *Controller) SetLastReportApplied(kind string) {
	c.mu.Lock()
	// 北京时间墙钟统一走 cntime，避免宿主机 UTC 误判日期（§TZ-RACE-CI）。
	c.lastReportAppliedAt = cntime.Now()
	c.lastReportAppliedKind = kind
	c.mu.Unlock()
}

// SetCrossPriceSource §XCHECK 2026-09-22 C批：为风控闸注入价格复核的独立复核源
// （透明委托给 risk.Gate——复核逻辑全部在闸内，控制器只做装配透传）。gate 在
// NewController 恒非 nil（见构造函数 :107 装配），无需判空；fn 传 nil 即令本闸保持跳过。
// English: §XCHECK wires the independent cross-check price source through to the risk gate
// (pass-through only — all logic lives in the gate; the gate is always non-nil here).
func (c *Controller) SetCrossPriceSource(fn func(code string) (float64, error)) {
	c.gate.SetCrossPriceSource(fn)
}

// SetIndustrySource §C1 把行业来源注入该账号风控闸（nil=行业敞口闸跳过）。
// English: §C1 injects the industry lookup into this account's risk gate (nil keeps it inert).
func (c *Controller) SetIndustrySource(fn func(code string) string) {
	c.gate.SetIndustrySource(fn)
}

// SetConceptPolicy §C1-V2 注入概念库覆盖率门槛与最大陈小时数（低于/超过时概念闸弃权）。
// English: §C1-V2 injects the concept coverage floor and staleness limit (gate abstains outside).
func (c *Controller) SetConceptPolicy(minCoveragePct float64, maxStalenessHours int) {
	c.gate.SetConceptPolicy(minCoveragePct, maxStalenessHours)
}

// StateSnapshot 互通健康快照：下行（首尔探测网关）+ 上行（网关回报到首尔）两侧状态，
// 供 /api/qmt/state、仪表盘系统行与量化交易页消费。零值时间表示"从未发生"。
// English: connectivity snapshot for the dashboard/system row and quant page — downlink probe
// state plus uplink report freshness; zero times mean "never happened".
type StateSnapshot struct {
	Enabled bool `json:"enabled"` // 是否启用
	// §MULTI-ACCT-B 批5：远端执行腿可达性四态（0 不适用 / 1 活着 / 2 不可达 / 3 撤销未触达）。
	// 走快照而不是新端点：这样每个账号看到的恒是**自己那台腿**（liveCtrlFor 已按请求者路由），
	// 也避免"页面另开一枪"造成与看板不同源的第二个读数。
	FriendLegState        int       `json:"friend_leg_state"`
	Mode                  string    `json:"mode"`                     // 执行模式
	Tripped               bool      `json:"tripped"`                  // 是否熔断
	TripReason            string    `json:"trip_reason"`              // 熔断原因
	TripAt                time.Time `json:"trip_at"`                  // 熔断触发时间
	GatewayURL            string    `json:"gateway_url"`              // 网关地址
	LastProbeAt           time.Time `json:"last_probe_at"`            // 最近一次探测时间
	LastProbeOK           bool      `json:"last_probe_ok"`            // 最近一次探测是否成功
	LastLatencyMs         int64     `json:"last_latency_ms"`          // 最近一次探测延迟毫秒
	LastReportAt          time.Time `json:"last_report_at"`           // 最近一次上行回报到达（attempt）
	LastReportKind        string    `json:"last_report_kind"`         // 最近一次上行回报类型
	LastReportAppliedAt   time.Time `json:"last_report_applied_at"`   // 最近一次真实入账（applied）
	LastReportAppliedKind string    `json:"last_report_applied_kind"` // 最近一次入账回报类型
	// §497 / P1-EMPTY-POSITIONS-TRUST：持仓快照可信度三态（unknown / trusted / untrusted），
	// 与 Reconcile 共用同一判据；"空持仓"必须同时是 trusted 才表示已确认空仓。
	PositionsTrust      string `json:"positions_trust"`
	PositionsTrustReason string `json:"positions_trust_reason,omitempty"`
	// §M12-A（2026-09-22 owner 裁决 A）：资金三态口径随快照暴露——cash_stale=true 表示
	// 资金口径不可得（未接账本/查询失败/回报超 30 分钟），此时自动买入已被 fail-close 拦下，
	// 前端据此渲染降级横幅而不是把「没有买入」误读成「没有信号」。cash 是最近一次的原始值
	// （过期时该值仅供参考，不代表当下真数）。
	// English: §M12-A — the three-state cash basis is exposed on the snapshot: cash_stale=true
	// means auto-buy is fail-closed (ledger basis unavailable/stale) and the frontend shows a
	// degradation banner; cash is the raw last-known value (informational while stale).
	Cash      float64 `json:"cash"`
	CashStale bool    `json:"cash_stale"`
	// CashAt §MANUAL-SYNC（2026-10-28）：最近一次券商资金快照的落库时刻（北京时间墙钟串）。
	// 为什么需要：资金/持仓已改为 10s 一采，前端只有"过期"横幅、没有"几点同步的"，
	// 用户分不清「没变化」与「没更新」——这一格把快照时刻直接摆出来，与 cash_stale 互补。
	// English: §MANUAL-SYNC — wall-clock timestamp of the last broker cash snapshot, so the UI can
	// tell "value unchanged" from "value not updating".
	CashAt string `json:"cash_at"`
	// StuckCancelN/StuckCancelOldestSec §P1-4（2026-10-30）：Go 账本口径的"撤单中卡单"读数。
	// 与网关 /admin/status 的同名字段对照：两边数字对不上＝事件在链路上丢了（10-30 事故形态）。
	// English: Go-book view of stuck 「撤单中」 orders, cross-checked against the gateway's own count.
	StuckCancelN         int `json:"stuck_cancel_orders"`
	StuckCancelOldestSec int `json:"stuck_cancel_oldest_sec"`
	// PendingEnabled §FIX-2：待生效队列中的 enabled（§QMT-PENDING）。非 nil 表示存在一笔尚未在
	// 交易时段被 ApplyPendingConfig 消费的开关变更——前端据此显示"已配置，将于下一交易时段生效"，
	// 而不是把延迟生效误判为"开关没打开"。为 nil 表示当前无待生效变更（已收敛到 c.cfg.Enabled）。
	// English: PendingEnabled — the enabled value sitting in the §QMT-PENDING queue; non-nil means a
	// switch change is queued but not yet consumed at a trading session (so the UI can show
	// "configured, takes effect next session" instead of misreading deferred apply as "switch off").
	PendingEnabled *bool `json:"pending_enabled"`

	// §EXT-BRAIN-1104 外脑模式读数（纯观测，不参与熔断、不改 /health.ok）。
	// ExternalBrain 是档位数字（0 不适用/1 正常/2 读不到柜台/3 通道断/4 显式影子态），
	// ExternalBrainReason 是给人看的一句话。前端只按数字分形，不解析文案。
	// 为什么要独立于 Tripped：熔断是"钱的安全闸"，外脑模式是"我还有没有手"的说明，
	// 两者混在一起会让值班的人分不清是风控熔断还是通道断了。
	// English: external-brain tier + reason; pure observability, never a data-plane input.
	ExternalBrain       int64  `json:"external_brain"`
	ExternalBrainReason string `json:"external_brain_reason"`
}

// Snapshot 返回当前互通健康快照（纯读，不加锁副作用）。
// （Snapshot returns the current connectivity snapshot; read-only.）
func (c *Controller) Snapshot() StateSnapshot {
	// §EXT-BRAIN-1104：外脑模式读数在**取锁之前**算。
	// 原因：externalBrainAt 自己要取读锁；在已持读锁的函数里再取一次读锁，
	// 碰上并发写者（Go 的 RWMutex 不可重入）会死锁。这个坑必须写在这里，
	// 下次有人"顺手"把这两行挪进锁里就炸。
	ebCode, ebReason := c.externalBrainAt(time.Now())
	c.mu.RLock()
	defer c.mu.RUnlock()
	var pendingEnabled *bool
	if c.pendingCfg != nil {
		v := c.pendingCfg.Enabled
		pendingEnabled = &v
	}
	// §M12-A：资金三态随快照暴露（AvailableCash 不取锁，此处 RLock 内调用安全）。
	// 腿状态在持锁期内经同一份判据算出（见 friendLegStateLocked 的注释）
	friendLeg := c.friendLegStateLocked()
	cash, cashFresh := c.AvailableCash()
	// §MANUAL-SYNC：附带快照落库时刻（读失败/未接账本时为空串，前端不显示该格）。
	cashAt := ""
	stuckN, stuckAge := 0, 0
	if c.store != nil {
		if acc, err := c.store.GetRealAccountScoped(c.userID, c.legacyCashGlobal); err == nil {
			cashAt = acc.UpdatedAt
		}
		day := cntime.Now().Format("2006-01-02")
		if n, age, err := c.store.CountStuckCancelBuys(c.userID, day); err == nil {
			stuckN, stuckAge = n, int(age.Seconds())
		}
	}
	return StateSnapshot{
		Enabled:               c.cfg.Enabled,
		FriendLegState:        friendLeg,
		ExternalBrain:         ebCode,
		ExternalBrainReason:   ebReason,
		Mode:                  c.cfg.Mode,
		Tripped:               c.tripped,
		TripReason:            c.tripReason,
		TripAt:                c.tripAt,
		GatewayURL:            c.cfg.GatewayURL,
		LastProbeAt:           c.lastHealthAt,
		LastProbeOK:           c.lastHealthy,
		LastLatencyMs:         c.lastLatencyMs,
		LastReportAt:          c.lastReportAt,
		LastReportKind:        c.lastReportKind,
		LastReportAppliedAt:   c.lastReportAppliedAt,
		LastReportAppliedKind: c.lastReportAppliedKind,
		PositionsTrust:        c.positionsTrust().stateOrUnknown(),
		PositionsTrustReason:  c.positionsTrust().reason,
		Cash:                  cash, // §M12-A 原始最近值（过期时仅供参考）
		CashStale:             !cashFresh,
		CashAt:                cashAt,
		PendingEnabled:        pendingEnabled,
		StuckCancelN:          stuckN,
		StuckCancelOldestSec:  stuckAge,
	}
}

// setTripped 置/解熔断并告警（仅在状态变化时触发一次）。
// English: setTripped flips the breaker and alerts once per state change.
func (c *Controller) setTripped(tripped bool, reason string) {
	c.mu.Lock()
	changed := c.tripped != tripped
	if tripped {
		c.tripped = true
		c.tripAt = time.Now()
		c.tripReason = reason
	} else {
		c.tripped = false
		c.tripReason = ""
	}
	onAlert := c.onAlert
	c.mu.Unlock()
	if !changed || onAlert == nil {
		return
	}
	if tripped {
		metrics.BreakerTripped()              // §R4-9 熔断计数
		metrics.SetGauge("breaker_active", 1) // §WS-L 熔断状态量规（告警规则 breaker_open）
		onAlert("high", "QMT 实盘熔断", reason)
	} else {
		metrics.SetGauge("breaker_active", 0)
		onAlert("info", "QMT 实盘恢复", "网关连接恢复，自动解熔")
	}
	log.Printf("[trading] circuit breaker %v: %s", tripped, reason)
	// §DAILY_OPSLOG 熔断/恢复是资金安全的分水岭事件，必须留档
	opslog.Logf("quant", "熔断器 %s: %s", map[bool]string{true: "触发", false: "恢复"}[tripped], reason)
}

// SetTripped 外部置熔断（网关断线回报等确定性事件立即熔断，不等心跳超时）。
// English: SetTripped externally opens the breaker (deterministic events like a disconnect report trip
// immediately rather than waiting for the heartbeat timeout).
func (c *Controller) SetTripped(reason string) {
	c.setTripped(true, reason)
}

// HealthCheck 定期健康探测（节流 miss_heartbeat_sec 的 1/2）：失联超时 → 熔断，恢复 → 解熔。
// English: HealthCheck probes the gateway on a throttle (half of miss_heartbeat_sec); timeout trips the
// breaker, recovery unbreaks.
func (c *Controller) HealthCheck() {
	c.mu.RLock()
	cfg := c.cfg
	last := c.lastHealthAt
	c.mu.RUnlock()
	if !cfg.Enabled || cfg.GatewayURL == "" {
		return
	}
	interval := time.Duration(cfg.MissHeartbeatSec) * time.Second / 2
	if interval <= 0 {
		interval = 60 * time.Second
	}
	if time.Since(last) < interval {
		return
	}
	c.mu.Lock()
	c.lastHealthAt = time.Now()
	c.mu.Unlock()

	// 真正探活：计时调用柜台 Health 并记下往返耗时（前端健康条用），
	// 配置与 miss 窗口都现场重取，保证热更新 MissHeartbeatSec 后本轮就生效。
	started := time.Now()
	ok, err := c.execRef().Health()
	// §EXT-BRAIN-1104：采集桥心跳读数。
	// 为什么放在探测之后：queued_connected 是网关 /health 里的一个字段，
	// 跟着这一次探测顺带取，不额外发请求（额外请求会在断链时变成又一轮噪音）。
	// 这是本仓唯一允许写 lastQueued* 的地方（判定函数保持只读）。
	c.captureQueuedConnected()
	c.mu.Lock()
	c.lastLatencyMs = time.Since(started).Milliseconds()
	c.mu.Unlock()
	c.mu.RLock()
	cfg2 := c.cfg
	c.mu.RUnlock()
	miss := time.Duration(cfg2.MissHeartbeatSec) * time.Second
	if miss <= 0 {
		miss = 120 * time.Second
	}
	if err == nil && ok {
		// §CB-RUNSTART（2026-09-21 误熔实录）：探测成功即代表链路此刻连通，清零失联窗口起点。
		// 旧实现 lastFailAt 从不清零，桥心跳"爆发式"推进（QMT 回调只在行情动时跑）时，
		// 两次被成功隔开的失败也能凑满 2 分钟窗口而误熔（09:10:27 即此形态）。
		c.mu.Lock()
		c.lastFailAt = time.Time{}
		c.mu.Unlock()
		if !c.Tripped() {
			// 正常：刷新健康标记（熔断时保持 tripped 直到心跳持续恢复）
			c.mu.Lock()
			c.lastHealthy = true
			c.warnedUnhealthy = false
			c.mu.Unlock()
		} else {
			c.setTripped(false, "")
		}
		return
	}
	// 探测失败：lastFailAt 语义为「本轮连续失联起点」——首个失败只开窗并返回，
	// 窗口内后续不再刷新起点，只有连续失败时长 ≥ miss 才熔断。旧实现每轮都覆写为
	// "最近一次失败时间"，相邻失败间隔恒等于探测周期（miss/2），真·彻底断线反而永不熔断。
	c.mu.Lock()
	prevHealthy := c.lastHealthy
	runStart := c.lastFailAt
	if runStart.IsZero() {
		c.lastFailAt = time.Now()
	}
	c.lastHealthy = false
	firstFailAfterHealthy := prevHealthy && !c.warnedUnhealthy
	if firstFailAfterHealthy {
		c.warnedUnhealthy = true // 首跳告警只发一次，直到恢复
	}
	c.mu.Unlock()
	if firstFailAfterHealthy {
		// §ROBUST 早期预警：不等熔断，健康→失败的第一次跳变立即提醒（medium 级）
		c.fireOnAlert("medium", "QMT 网关探测失败",
			fmt.Sprintf("最近一次 /health 探测失败: %v（连续失联将熔断暂停下单）", err))
	}
	if runStart.IsZero() {
		return // 本轮失联开窗：首个失败只记账，不计入失联时长
	}
	if time.Since(runStart) >= miss {
		c.setTripped(true, "网关心跳连续失联超过 "+miss.String())
	}
}

// captureQueuedConnected 采集桥心跳读数并写入控制器（**唯一写入点**）。
//
// §EXT-BRAIN-1104：外脑模式档 3「通道断」的判据之一。11-05 断的是 QMT 内置策略（桥），
// 网关进程本身还活着 ⇒ /health 仍 ok、broker_connected 仍可能为真，
// 只有 queued_connected 会掉假。它是"桥还在不在"的唯一权威读数。
//
// 为什么用可选接口而不是给 Executor 加方法：加方法会破坏既有 Executor 实现
// （mock / 降级实现 / 测试替身全都实现了 Executor）。拿不到能力就保持"读数未知"，
// 绝不用零值冒充"桥已断"（§M2 未知不装新鲜的同族口径）。
//
// English: the single writer of the bridge-heartbeat reading; unknown stays unknown.
func (c *Controller) captureQueuedConnected() {
	qr, ok := c.execRef().(queuedConnReader)
	if !ok {
		// 执行器不提供该能力：保持 lastQueuedKnown=false（读数未知），不写 false 冒充断链。
		return
	}
	v, known := qr.QueuedConnected()
	if !known {
		// 读数未知：不覆盖已知状态，也不把 known 降级——宁可少一个判据，不伪造一个。
		return
	}
	c.mu.Lock()
	c.lastQueuedConnected = v
	c.lastQueuedKnown = true
	c.mu.Unlock()
}

// StrategySelfLoop 返回执行器报告的盒内策略自闭环状态（未知/不支持=false）。
// §FACAI-BOX-SIGNALS（2026-12-18）：烘焙时代盒内策略是唯一交易腿，云端只出建议不发单。
func (c *Controller) StrategySelfLoop() bool {
	if r, ok := c.execRef().(interface {
		StrategySelfLoop() (value bool, known bool)
	}); ok {
		v, known := r.StrategySelfLoop()
		return known && v
	}
	return false
}

// fireOnAlert 触发上层告警回调（可空安全）。
// （fireOnAlert invokes the injected alert callback if present.）
func (c *Controller) fireOnAlert(level, title, content string) {
	c.mu.RLock()
	cb := c.onAlert
	c.mu.RUnlock()
	if cb != nil {
		cb(level, title, content)
	}
}
