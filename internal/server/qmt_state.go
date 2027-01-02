package server

import (
	"encoding/json"
	"log"
	"math"
	"net/http"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
	"strings"
	"sync/atomic"
	"time"
)

// handleQMTState 返回网关互通健康快照（GET /api/qmt/state）。
// 下行=首尔探测广州网关（时延/最近探测），上行=网关回报到首尔的新鲜度；含熔断详情。
// English: returns the connectivity snapshot (downlink probe latency/state, uplink report
// freshness, breaker details) for the dashboard system row and the quant page.
func (s *Server) handleQMTState(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	// §EXT-BRAIN-UP：leg_status 以**纯增量**并进本响应——两分支既有键值一字不动，
	// 只多一枚 leg_status 键（无读数为 null）。superset 锁见 leg_status_test.go。
	// §CARRIER-UPDATE：同姿势再并一枚 carrier（载体清单的期望版/请求态/最近回执），
	// 读不到时期望段一律空串 + request_state="unknown"，**绝不折成"已是最新"**。
	leg := s.readLegStatus(uid)
	carrier := s.carrierStateReadout(uid)
	// §CARRIER-SHADOW：第三枚纯增量读数（载体 shadow 判定 vs 引擎的按日对照，?shadow_days=N 控窗口）。
	// 只读三张表、不参与任何判定；读不出时 Known=false + 原因，前端只能显示"读数未知"
	// （绝不把"读不出"渲染成"今天没有影子决策"——那是 missing 折成 empty 的老形状）。
	shadow := s.carrierShadowReadout(uid, parseCarrierShadowDays(r), cntime.Now())
	// §BOX-HEARTBEAT：第四枚纯增量观测（进程三态/策略日志新鲜度），读不到即 known=false。
	heartbeat := s.boxHeartbeatReadout(uid, cntime.Now())
	// §PROTECTIVE-DIAG-UPLINK（2026-12-29）：第六枚纯增量读数（保护诊断日志聚合），
	// 文件缺失/损坏折 nil 只留日志，绝不 500；两条返回路径都注入该键。
	diag := s.readProtectiveDiag(uid)
	// §POSITION-LAYER A4-5：第五枚纯增量（**只给平台运营者**）——账号花名册。
	// 非运营者拿到 nil：空表会被前端读成"一个账号都没有"，nil 才会走"没有这块读数"。
	// 无新路由（复用本端点）⇒ §115 五组派生计数与 §144 严格路由计数一个都不动。
	var roster []carrierAccountRow
	if s.isPlatformAdmin(r) {
		roster = s.carrierAccountsReadout(cntime.Now())
	}
	ctrl := s.qmtCtrlFor(uid)
	if ctrl == nil {
		// 未接入实盘：保留旧字段形状，前端据此隐藏实盘区块。
		writeJSON(w, 200, map[string]interface{}{
			"enabled": false, "mode": "manual", "tripped": false, "gateway_url": "",
			"leg_status":       leg,
			"carrier":          carrier,
			"carrier_shadow":   shadow,
			"box_heartbeat":    heartbeat,
			"protective_diag":  diag,
			"carrier_accounts": roster,
		})
		return
	}
	// 已接入：直接透出控制器健康快照（下行探测/上行回报新鲜度/熔断详情/资金等），附腿状态。
	writeJSON(w, 200, qmtStateWithLeg{StateSnapshot: ctrl.Snapshot(), LegStatus: leg,
		Carrier: carrier, CarrierShadow: shadow, BoxHeartbeat: heartbeat,
		ProtectiveDiag: diag, CarrierAccounts: roster})
}

// handleQMTOrders 处理 GET /api/qmt/orders（admin）：当日实盘委托列表。
// §U-2（2026-09-14 像素级 UAT）：撤单端点 /api/qmt/cancel/{order_id} 一直存在但前端零入口——
// 根因是列表缺口：前端拿不到 order_id 就无从挂"撤单"按钮。本端点把 live.db orders 行
// 按北京时间当日过滤返回（created_at 前缀 yyyy-MM-dd），终态/在途由前端按 status 呈现，
// 仅 已报/部成（含部成待撤等未终结态）允许撤单。遗留全局行（user_id=<空串>）沿用
// RealOrdersForUser 的可见性口径，不额外收权。
// English: §U-2 — today's live-book orders for the admin UI. The cancel endpoint existed with no
// frontend entry precisely because the list carried no order ids to anchor the button; this
// returns same-day rows (Beijing-time prefix filter) so the UI can render per-order cancel
// actions on non-terminal statuses.
func (s *Server) handleQMTOrders(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	orders, err := db.RealOrdersForUser(userIDFor(r))
	if err != nil {
		writeError(w, 500, "list orders: "+err.Error())
		return
	}
	today := cntime.In(time.Now()).Format("2006-01-02") // 北京时间当日（created_at 以北京时间落库）
	out := make([]store.RealOrder, 0, len(orders))
	for _, o := range orders {
		// 按当日前缀过滤：created_at 形如 "2026-09-17 09:31:00"，前缀匹配即当日委托。
		if strings.HasPrefix(o.CreatedAt, today) {
			// §ORDER-ATTR（2026-12-16）：读面派生战法标签——sys（云端派发）行的 signal_label
			// 历史为空，不补的话委托卡战法列只有载体单看得到。ext: 行不猜、不伪造，
			// 其标签仍只来自备注反解（写面 orderReportSignalAttribution）。
			// 必须在 recognize 早退之前，否则识别开关关闭的账号看不到该列。
			if strings.TrimSpace(o.SignalLabel) == "" && !strings.HasPrefix(o.SignalID, "ext:") {
				if k := store.SignalKindOf(o.SignalID); k != store.SignalKindManual {
					strat := store.StrategyOfSignalID(o.SignalID)
					if strat == "manual" { // t0:/sell: 解析不出战法；传 "manual" 会拼出 "manual·做T买入腿"
						strat = ""
					}
					o.SignalLabel = fillSignalLabel(strat, store.SignalLegName(k))
				}
			}
			out = append(out, o)
		}
	}
	// §PAGING-DEFAULT（2026-11-01）：与 /api/alerts 同款缺陷——缺省 size=0 让分页等于没有。
	// 委托列表按当日过滤后仍可能上千行（高频策略 + 撤单重发），缺省改 50；上限仍 500。
	// English: same defect as /api/alerts — default 0 meant "no paging at all"; now defaults to 50.
	page, size := parsePageParams(r, 50, 500)
	total := len(out)
	start, end, _ := pageBounds(total, page, size)
	if size > 0 {
		out = out[start:end]
	}
	setPaginationHeaders(w, total, page, size)

	// §SUBSCRIPTION（2026-11-01 裁决 7 + 本批「要开关」）：申购行**要能看见，不许隐藏**，
	// 所以这里只做标注、不做过滤——隐藏形状一律不许复活（门禁有负锁盯着 continue 掉申购行的写法）。
	// 开关关闭时响应体与今天**逐字节一致**（不追加任何字段），这是"关≠新行为"的可验证边界；
	// 同时留一条 would-label 观测（追加裁决 15：关≠不存在），它还是段表校准（裁决 9）的取证源之一。
	//
	// 标注走 handler 层派生而不是给 orders 表加列：分类是 (code, qty, price) 的纯函数（同段那一半
	// 才查上市状态），落列会留下"行里写的语义与判据不同步"的第二本账，还要动 live.db DDL 与列清单。
	// English: label, never hide. Switch-off output is byte-identical to today's; classification is
	// derived at read time instead of persisted to avoid a second source of truth.
	uid := userIDFor(r)
	recognize := false
	if q := s.cfg.GetQMTConfigFor(uid); q != nil {
		recognize = q.SubscriptionRecognize
	}
	var src trading.ListingSource
	if recognize {
		src = s.subscriptionSource()
	}
	labeled := make([]qmtOrderView, 0, len(out))
	wouldLabel := 0
	for _, o := range out {
		isSub, reason := trading.ClassifySubscription(o.Code, o.Qty, o.Price, src)
		if !recognize {
			if isSub {
				wouldLabel++
			}
			continue
		}
		labeled = append(labeled, qmtOrderView{RealOrder: o, Subscription: isSub, SubscriptionReason: reason})
	}
	if !recognize {
		if wouldLabel > 0 {
			logSubscriptionWouldLabel(wouldLabel, out)
		}
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, labeled)
}

// qmtOrderView §SUBSCRIPTION 委托列表的响应视图：内嵌 store.RealOrder 让既有字段逐字节不变，
// 只在其上追加两个标注字段。绝不给 store.RealOrder 加瞬态字段——那张结构体与读取列清单
// （realOrderSelectColumns + TestRealOrderReadRoundTripAllFields）是一一对应的，混进非持久字段
// 会把那条全字段回读锁判红。
type qmtOrderView struct {
	store.RealOrder
	Subscription       bool   `json:"subscription"`                  // 该行是否申购类（true 也只是标注，不是过滤条件）
	SubscriptionReason string `json:"subscription_reason,omitempty"` // 判定依据：only-segment / unlisted
}

// subWouldLabelLoggedAt 是"开关关着时的标注样本"日志节流位（60s 一条）。
// 单进程一份即可：委托列表读面本来就同一个 server 实例，跨实例竞争最多多打一条，不构成噪声形态。
var subWouldLabelLoggedAt atomic.Int64

// logSubscriptionWouldLabel 追加裁决 15 的 L2 留痕：识别逻辑关着也在跑，记"本来会标注几行、
// 都是什么代码与状态"。这些样本正是段表校准的取证通道（不依赖 bridge_report.jsonl 那个约 50 分钟的
// 5MB 轮转窗口）。只打代码与计数，**绝不打账户号/委托金额明细**，且 60s 节流、样本最多 5 个。
func logSubscriptionWouldLabel(n int, rows []store.RealOrder) {
	now := time.Now().Unix()
	prev := subWouldLabelLoggedAt.Swap(now)
	if now-prev < 60 {
		return
	}
	samples := make([]string, 0, 5)
	for _, o := range rows {
		if isSub, _ := trading.ClassifySubscription(o.Code, o.Qty, o.Price, nil); isSub {
			samples = append(samples, o.Code)
			if len(samples) >= 5 {
				break
			}
		}
	}
	log.Printf("[qmt] §SUBSCRIPTION 识别开关未启用，本应标注的申购行 n=%d samples=%s（计数继续累加，日志 60s 一条）",
		n, strings.Join(samples, ","))
}

// handleQMTHalt §R4-1 kill-switch 端点（POST /api/qmt/halt，admin 权限）：
//   - 请求体 {"halted": true}：置位人工紧急停止——立即拒绝一切新下单（auto/manual 双路径），
//     并同步撤销本地账本全部"已报"未成交委托（HaltAll），SSE 告警广播；
//   - {"halted": false}：解除停止，恢复正常下单（熔断仍按健康探测独立生效）。
//
// 持久化走 per-user QMT 配置（SetQMTConfigFor），跨重启保留。
// English: §R4-1 kill-switch endpoint (admin) — halted=true rejects every new order and cancels
// all unfilled tickets immediately (HaltAll) with an SSE alert; halted=false releases the stop.
// Persisted per-user, survives restarts.
func (s *Server) handleQMTHalt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Halted *bool `json:"halted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Halted == nil {
		writeError(w, 400, "invalid request body: 需要 {\"halted\": true|false}")
		return
	}
	uid := userIDFor(r) // kill-switch 作用于当前登录账号（admin 权限中间件已保证）
	// §0929CFG-HIST：halted 的持久化落点是账号级配置文档（与 /api/config/qmt 同一本账），
	// 这条专用通道此前没有写前快照——紧急停止恰恰是最需要"改前是什么、谁改的"证据的一笔。
	trace := s.snapshotConfigWrite(uid, uid, "qmt")
	cfg := *(s.cfg.GetQMTConfigFor(uid)) // 值拷贝：基于当前配置做单字段覆盖，避免读到一半被并发改写
	cfg.Halted = *req.Halted             // 本次只翻转 halted 字段，其余保持原值
	// §0926E2E-W1B：kill-switch 状态必须先确认落盘再执行——持久化失败即回 500 且不翻转
	// 运行时（否则出现"内存已熔断、磁盘没记，重启后自动恢复下单"的危险半态）。
	if err := s.cfg.SetQMTConfigFor(uid, &cfg); err != nil {
		log.Printf("[qmt] kill-switch 持久化失败 uid=%s: %v", uid, err)
		writeError(w, 500, "熔断状态保存失败（未落盘，本次停止/解除未执行）: "+err.Error())
		return
	}
	trace.audit(s) // 落盘成功才记"已变更"，字段级 diff 里能看到 halted 旧→新
	// 立即执行 kill-switch：绕过 §QMT-PENDING 开关队列（见 applyKillSwitchNow 注释），
	// 返回本次同步撤销的在途未成交委托笔数与撤单失败明细（§0925EVE-A2）。
	cancelled, failed := s.applyKillSwitchNow(uid, &cfg, "endpoint")
	// §0925EVE-A2：部分撤单失败不是请求失败——HTTP 仍 200，但失败明细必须随响应可见
	// （failed 数组恒非 nil，全成功时是 []）。操作者按下"停止交易"后若只看到成功计数，
	// 就等于系统宣称"停止已彻底执行"，而实际上还有单挂在网关——正是本仓要消灭的「降级报成功」。
	// English: §0925EVE-A2 — partial cancel failure is not a request failure (still 200), but the
	// per-order failure list rides along and is always an array, never null.
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "halted": *req.Halted, "cancelled": cancelled, "failed": failed})
}

// applyKillSwitchNow §U-3（2026-09-14 像素级 UAT）：kill-switch 置位/解除的"立即生效"公共执行体，
// 供 POST /api/qmt/halt 专用端点与 POST /api/config/qmt 携带 halted 字段两条路径共用。
// 背景：普通配置变更走 §QMT-PENDING 开关队列（交易时段由 scoreCycle 消费），休市时保存的
// halted 会滞留到次日开盘才生效——与 fail-stop 语义冲突（UAT 实录：盘后 config 路径置 halted
// 等待 6s 仍可下单）。kill-switch 属紧急停止，必须绕过队列直接 ctrl.UpdateConfig 同步，
// 置位时同步 HaltAll 撤销在途未成交委托、SSE 广播、opslog 审计留痕（来源 source 区分端点）。
// 返回值：本次同步撤销的委托笔数 + 撤单失败明细（§0925EVE-A2 新增第二返回值；解除/无控制器时
// 失败明细恒为空数组非 nil，保证 JSON 序列化出 []，前端无需判 null）。
// English: §U-3 — shared immediate-effect body for the kill switch, used by both the dedicated
// /api/qmt/halt endpoint and a halted field carried by /api/config/qmt. Normal config edits ride
// the session-queued hot-sync (so an off-hours halted save would only bite at next open — a
// fail-stop violation caught in UAT); the kill switch bypasses the queue via ctrl.UpdateConfig,
// runs HaltAll on engagement, broadcasts SSE and writes the audit trail. Returns the cancelled
// count plus the §0925EVE-A2 per-order failure list (always non-nil).
func (s *Server) applyKillSwitchNow(uid string, cfg *config.QMTConfig, source string) (int, []trading.HaltAllFailure) {
	cancelled := 0
	// 预置空切片：HaltAll 未跑（解除/无控制器）时响应里的 failed 也必须是 []而不是 null
	failed := make([]trading.HaltAllFailure, 0)
	ctrl := s.qmtCtrlFor(uid)
	if ctrl != nil {
		ctrl.UpdateConfig(*cfg)
		if cfg.Halted {
			res := ctrl.HaltAll()
			cancelled, failed = res.Cancelled, res.Failed
		}
	}
	// §0925EVE-A2：日志同样带上失败数——log 留痕与响应回传是两条腿，缺一条就会复盘时查不到当时撤没撤干净
	log.Printf("[trading] ⚠️ kill-switch %s (用户=%s 来源=%s): 同步撤销未成交委托 %d 笔，撤单失败 %d 笔",
		map[bool]string{true: "置位——紧急停止一切下单", false: "解除"}[cfg.Halted], uid, source, cancelled, len(failed))
	// §DAILY_OPSLOG kill-switch 属最高优先级留档事件
	opslog.Logf("quant", "kill-switch %s 用户=%s 来源=%s 撤销未成交委托=%d 撤单失败=%d",
		map[bool]string{true: "置位(紧急停止)", false: "解除"}[cfg.Halted], uid, source, cancelled, len(failed))
	// §WS-F C1 审计：kill-switch 翻转留痕（来源区分专用端点/配置保存）
	result := "clear"
	if cfg.Halted {
		result = "set"
	}
	opslog.Audit("kill_switch", uid, "qmt:"+source, result)
	if s.sse != nil {
		// §0925EVE-A2：SSE 同样带 failed 明细，全局 Toast（web/src/utils.js sseOpsAlert）即时可见
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type":      "qmt_halt",
			"halted":    cfg.Halted,
			"cancelled": cancelled,
			"failed":    failed,
			"time":      cntime.Now().Format("15:04:05"),
		})
	}
	return cancelled, failed
}

// handleQMTSettle §WS-B 交割单三方对账端点（POST /api/qmt/settle，admin 权限）：
// 请求体 {"day":"2026-09-08","mode":"report_only|sync_fills"}（day 缺省今天）。
// 调用 Controller.SettleDay 拉券商交割单 ↔ 本地账本三方比对，差异落 settlement_diff + 告警。
// English: §WS-B settlement endpoint (admin) — triggers a three-way reconciliation for a day,
// persisting diffs to settlement_diff and alerting on discrepancies.
func (s *Server) handleQMTSettle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Day  string `json:"day"`
		Mode string `json:"mode"`
	}
	// §0926E2E-W1D：settle 同形态收口——畸形 JSON 不再被吞成零值继续改判对账，400 中止。
	if err := decodeOptJSON(r, &req); err != nil {
		writeError(w, 400, "invalid request body: "+err.Error())
		return
	}
	if req.Day == "" {
		req.Day = cntime.In(time.Now()).Format("2006-01-02")
	}
	if req.Mode == "" {
		req.Mode = trading.SettleModeReportOnly
	}
	// §P2-SETTLE-UNKNOWN-MODE：只接受 report_only/sync_fills，拼错不得静默降级成只报不补。
	if req.Mode != trading.SettleModeReportOnly && req.Mode != trading.SettleModeSyncFills {
		writeError(w, 400, "invalid settle mode: "+req.Mode)
		return
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	diff, outcome, err := ctrl.SettleDay(req.Day, req.Mode)
	if err != nil {
		opslog.Audit("settle", userIDFor(r), req.Day, "fail: "+err.Error())
		writeError(w, 502, "settle failed: "+err.Error())
		return
	}
	// §P2-E（2026-10-06 修复批 波 5）：手工对账链同样必须把"本轮未验证"说出口。
	// 旧实现在这两条腿上返回 200 + `"diff": null`，点"立即对账"的人看到的是"对完了、没差异"，
	// 而事实是网关没连/执行器不支持——降级报成功（§0925EVE 报告的主题）在这条手工链上的形态。
	// 状态码保持 200（这不是请求失败，是一次有结论的尝试），但结论必须进正文且进审计留痕。
	if !outcome.Verified() {
		opslog.Audit("settle", userIDFor(r), req.Day, "skipped: "+outcome.String())
	}
	// 差异告警（与调度路径一致）
	if diff != nil && (len(diff.MissingInLocal)+len(diff.ExtraInLocal)+len(diff.Mismatch) > 0) {
		s.notifySettleDiff(userIDFor(r), diff)
	}
	// §OPS-MATURITY ④：对账差异联动停单——**唯一联动点**，独立于上面"有行级差异才告警"的判据
	// （现金差可能在行级差异为 0 时单独超阈，subst 的完整判定在函数内部自己做）。缺省只告警，
	// 只有账号显式开 settle_diff_auto_halt 才真正摁住手。返回值回显到响应，前端与运维面据此显示。
	autoHalted, autoCancelled := s.maybeHaltOnSettleDiff(userIDFor(r), diff)
	writeJSON(w, 200, map[string]interface{}{
		"ok": "1", "day": req.Day, "mode": req.Mode,
		// verified=本轮是否真完成了三方比对；outcome=三态原文（verified /
		// skipped-not-verified:gateway_not_connected / skipped-not-verified:executor_unsupported）。
		// 前端与运维面读这两把，不再靠"diff 是不是 null"猜结论。
		"verified": outcome.Verified(),
		"outcome":  outcome.String(),
		"diff":     diff,
		// §OPS-MATURITY ④：本轮是否因对账差异自动停单 + 顺带撤销的在途委托笔数。
		"auto_halted":    autoHalted,
		"auto_cancelled": autoCancelled,
	})
}

// notifySettleDiff §WS-B 对账差异告警（P1 强提醒 + opslog）。
// English: alerts a settlement diff via the notify/opslog channels.
func (s *Server) notifySettleDiff(uid string, diff *store.SettlementDiff) {
	opslog.Logf("quant", "交割单对账差异 用户=%s 日=%s 缺失=%d 多余=%d 不符=%d 费用差=%.2f 现金差=%.2f",
		uid, diff.Day, len(diff.MissingInLocal), len(diff.ExtraInLocal), len(diff.Mismatch), diff.FeeDiff, diff.CashDiff)
	if s.sse != nil {
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type": "settlement_diff",
			"diff": diff,
			"time": cntime.Now().Format("15:04:05"),
		})
	}
}

// maybeHaltOnSettleDiff §OPS-MATURITY ④ 对账差异联动停单——**唯一联动点**。
//
// 判据（subst＝实质差异）：行级不符合计（缺失+多余+不符）超过【容忍条数】，或现金差绝对值超过
// 【现金差容忍阈值】。两个容忍值的 0/负值语义是**严格**（任何一条/任何一分钱都算），不是"关掉该维"——
// 这是 0 值语义的例外，已在 docs/TRADING_LOGIC_BUSINESS_20261210.md §10.1 登记。
//
// 只有 subst 成立且账号显式开 settle_diff_auto_halt 才停单；否则缺省只告警（notifySettleDiff 已发）。
// **刻意不放进 notifySettleDiff**：告警函数带停机动作，会让"看一眼告警"变成"误停"。
//
// 覆盖范围：只兜手工/HTTP 对账路径（handleQMTSettle）。调度侧 MaybeSettleDay 在 engine 包里，
// 其差异同样落 settlement_diff，但联动停单只在有人值守的手工对账里做（方向保守：宁可人按）。
//
// 返回 (是否已停单, 本次顺带撤销的在途委托笔数)。已经处于停单态时不重复停（避免重复 HaltAll 与审计）。
// English: the sole settle-diff → kill-switch link. Fires only when the diff is substantive AND the
// account explicitly opted in; otherwise alert-only (default). Never lives inside notifySettleDiff.
func (s *Server) maybeHaltOnSettleDiff(uid string, diff *store.SettlementDiff) (bool, int) {
	// 复位自动停单量规：本轮若不再停单即视为"已销案"（下一次评估把告警 resolved）。
	metrics.SetGauge("settle_auto_halt_count", 0)
	if diff == nil {
		return false, 0
	}
	// 读账号配置（与 handleQMTHalt 同源：值拷贝，避免并发半读）。
	src := s.cfg.GetQMTConfigFor(uid)
	if src == nil {
		return false, 0
	}
	cfg := *src
	rg := cfg.RiskGate
	// subst：行级不符合计超过容忍条数，或现金差绝对值超过容忍阈值（<=0 收敛为 0＝严格）。
	nRow := len(diff.MissingInLocal) + len(diff.ExtraInLocal) + len(diff.Mismatch)
	// §501：未知方向行视为实质差异；纯费用差仅在显式配置 SettleFeeDiffHaltAbs>0 时才进 subst 判据
	// （缺省 0=fee-only 只告警不停单）。
	feeHaltAbs := rg.SettleFeeDiffHaltAbs()
	subst := nRow > rg.SettleDiffMinMismatchOf() || math.Abs(diff.CashDiff) > rg.SettleDiffCashTol() ||
		diff.UnknownSideCount > 0 || (feeHaltAbs > 0 && math.Abs(diff.FeeDiff) > feeHaltAbs)
	if !subst {
		return false, 0
	}
	// 实质差异成立，但缺省只告警：只有显式开启自动停单才摁住手。
	if !rg.SettleDiffAutoHaltEnabled() {
		return false, 0
	}
	// 已是停单态：不重复停（重复 HaltAll 会刷审计、重复撤单失败告警）。
	if cfg.Halted {
		return true, 0
	}
	// 置位并**先确认落盘**再执行——持久化失败即不停单，否则出现"内存熔断、磁盘没记"的危险半态
	//（与 handleQMTHalt 的"落盘先行"同一条纪律：先确认写盘成功，再执行动作）。
	cfg.Halted = true
	if err := s.cfg.SetQMTConfigFor(uid, &cfg); err != nil {
		log.Printf("[qmt] 对账差异自动停单持久化失败 uid=%s day=%s: %v", uid, diff.Day, err)
		return false, 0
	}
	// 走与手动 halt 同一执行体（来源码 settle_diff:auto 与手动端点可在 opslog 里分辨）。
	cancelled, _ := s.applyKillSwitchNow(uid, &cfg, "settle_diff:auto")
	// 处置结论回写该日对账行（读面 auto_halted 标记）。
	if db := s.realDB(); db != nil {
		if err := db.UpdateSettlementAutoHalt(uid, diff.Day, true); err != nil {
			log.Printf("[qmt] 对账差异自动停单标记回写失败 uid=%s day=%s: %v", uid, diff.Day, err)
		}
	}
	// 独立告警名 settle_auto_halt（p1，必推）：与 settlement_diff（"有差异"）区分——这条是"已按差异停单"。
	// 量规置 1，alerter 下一轮评估即推；随后的对账把它复位为 0 即销案。
	metrics.SetGauge("settle_auto_halt_count", 1)
	if s.sse != nil {
		s.sse.BroadcastTo(uid, map[string]interface{}{
			"type":      "settle_auto_halt",
			"day":       diff.Day,
			"row_diff":  nRow,
			"cash_diff": diff.CashDiff,
			"cancelled": cancelled,
			"time":      cntime.Now().Format("15:04:05"),
		})
	}
	opslog.Logf("quant", "§OPS-MATURITY ④ 对账差异自动停单 用户=%s 日=%s 行级不符=%d 现金差=%.2f 撤销在途=%d",
		uid, diff.Day, nRow, diff.CashDiff, cancelled)
	return true, cancelled
}

// AttachSettleDiffObserver §OPS-MATURITY ④（2026-12-11）：把"对账差异→联动停单"的唯一实现
// 挂到**调度侧**对账腿上（引擎每轮 MaybeSettleDay 到点自动对账那条路径）。
//
// 为什么必须挂（而不是只在手工端点里做）：对账有两条腿，若只有手工那条会停单，那么"没人点按钮
// 的那天"对账差异就只会在告警里躺着——而自动对账恰恰是常态。两条腿共用 `maybeHaltOnSettleDiff`
// 这一个实现（判据不漂），手工腿自己带结果回显、不走观察者，因此同一次对账只会被处理一遍。
//
// 装配期调用一次即可（`cmd/quant/main.go`）：观察者注册在 trading 包的包级槽位上，
// 之后**懒加载新建**的账号引擎同样能命中，不存在"只覆盖启动时已存在的账号"这种半接线。
func (s *Server) AttachSettleDiffObserver() {
	trading.SetSettleDiffObserver(func(uid, _ string, diff *store.SettlementDiff) {
		// 返回值（是否停单/撤销笔数）在调度腿没有接收方：结论已经通过 settlement_diff 的
		// auto_halted 列、settle_auto_halt 告警与 SSE 广播三条腿各自上屏，这里不再重复落点。
		s.maybeHaltOnSettleDiff(uid, diff)
	})
}

// handleQMTSettleHistory §WS-B 对账历史（GET /api/qmt/settle/history，admin）。
// English: settlement history (admin).
func (s *Server) handleQMTSettleHistory(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, 503, "real book not available")
		return
	}
	diffs, err := db.ListSettlementDiffs(20)
	if err != nil {
		writeError(w, 500, "list settlement diffs: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "diffs": diffs})
}

// handleQMTCancel §R4-1 手动撤单端点（POST /api/qmt/cancel/{order_id}，admin 权限）：
// 撤销指定网关委托并把本地行推进为"已撤"；失败（已成交/已撤/网关不可达）如实返回 409/502。
// English: §R4-1 manual cancel endpoint (admin) — cancels one gateway order; failures surface
// honestly (409 filled/cancelled, 502 gateway unreachable).
//
// §CANCEL-STATE（2026-10-28）两处语义更正：
//  1. 成功不再回 200「已撤」，而是 **202 + {status:"撤单中"}**——网关返回 ok 只代表撤单请求
//     被客户端受理，交易所可能拒绝（收盘集合竞价/已成交）；终态由回报/快照推进。
//  2. 禁撤窗口内直接 409，不向网关发请求（发出去注定被拒，还可能拿到一次假受理）。
func (s *Server) handleQMTCancel(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")
	if strings.TrimSpace(orderID) == "" {
		writeError(w, 400, "order_id required")
		return
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	// §CANCEL-STATE 禁撤闸 + 交易日维度（2026-10-31）：休市日的理由必须是"今日休市"，
	// 不是"集合竞价期间不接受撤单"——后者会让人白等 09:30。紧急停止不走这条路（HaltAll 直发）。
	if msg := ctrl.ManualOrderRefusal(ctrl.Now(), true); msg != "" {
		writeError(w, 409, msg)
		return
	}
	if err := ctrl.CancelOrder(orderID); err != nil {
		// 失败分类：报文含 not connected/circuit 属网关不可达或熔断 → 502（可稍后重试）；
		// 其余（已成交/已撤/不可撤等状态冲突）→ 409（重试无意义）。
		msg := err.Error()
		if strings.Contains(msg, "not connected") || strings.Contains(msg, "circuit") {
			writeError(w, 502, "撤单失败: "+msg)
			return
		}
		writeError(w, 409, "撤单失败(已成交/已撤/不可撤): "+msg)
		return
	}
	log.Printf("[trading] 手动撤单请求已发出 %s (用户=%s)，状态=撤单中，等待交易所确认", orderID, userIDFor(r))
	// 202：请求已受理，终态未到。前端据此把该行显示为「撤单中」并禁用撤单按钮。
	writeJSON(w, 202, map[string]string{"ok": "1", "status": "撤单中", "order_id": orderID})
}

// handleQMTBroker 返回网关 active 通道与双路径状态（GET /api/qmt/broker，trading_admin 或 quant_trade）。
// §QMT-DUAL：供 admin 面板读取当前执行路径（miniqmt=xt / qmt=queued）与兜底在线态。
// 未接入实盘或网关不可达时返回 200 + {ok:false, err:...}（前端展示"未接入/不可达"）。
// English: returns the gateway's active broker and dual-path liveness (GET /api/qmt/broker).
func (s *Server) handleQMTBroker(w http.ResponseWriter, r *http.Request) {
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		// 未接入实盘：不报错（保持 200），由前端按 ok:false 展示"未接入"。
		writeJSON(w, 200, map[string]interface{}{"ok": false, "broker": "", "err": "not enabled"})
		return
	}
	// 查询网关 active 通道状态：err=网关探测失败（200+ok:false，不当作 HTTP 错误）。
	st, err := ctrl.GatewayBrokerStatus()
	if err != nil {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "broker": "", "err": err.Error()})
		return
	}
	writeJSON(w, 200, st)
}

// handleQMTBrokerSwitch 切换网关 active 通道（POST /api/qmt/broker，仅 admin）。
// 请求体 {"broker":"xt"|"queued"}；xt=miniqmt 兼容主路径，queued=QMT 内置桥兜底。
// English: admin-only gateway broker switch (POST /api/qmt/broker).
func (s *Server) handleQMTBrokerSwitch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Broker string `json:"broker"` // 目标通道：xt=miniqmt 兼容主路径 / queued=内置桥兜底
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Broker) == "" {
		writeError(w, 400, "invalid request body: 需要 {\"broker\":\"xt\"|\"queued\"}")
		return
	}
	ctrl := s.qmtCtrlFor(userIDFor(r))
	if ctrl == nil {
		writeError(w, 503, "real book not available")
		return
	}
	// 切换校验与执行在控制器侧：非法通道名/切换中失败都会带原因返回。
	if err := ctrl.SwitchGatewayBroker(req.Broker); err != nil {
		writeError(w, 502, "切换失败: "+err.Error())
		return
	}
	opslog.Logf("quant", "admin 切换网关通道 -> %s 用户=%s", req.Broker, userIDFor(r))
	writeJSON(w, 200, map[string]interface{}{"ok": "1", "broker": req.Broker})
}
