package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
	"strconv"
	"strings"
	"time"
)

// handleFixAction 处理 POST /api/action 请求，接收用户手动操作指令（买入/卖出等）。
// AUTO_TRADING_PLAN M1：qmt.enabled 且 manual 模式时，该端点为前端确认后的实盘下单入口
// （signal_id 幂等 + 熔断前置校验）；未启用实盘时保持兼容的空操作 stub（仅日志）。
// English: POST /api/action — manual operation command. Under AUTO_TRADING_PLAN M1, when qmt.enabled and
// mode=manual this is the frontend-confirmed live order entry (signal_id idempotent + breaker pre-check);
// otherwise it stays a no-op stub (log only) for compatibility.
func (s *Server) handleFixAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string  `json:"code"`
		Action   string  `json:"action"`
		Strategy string  `json:"strategy"`  // §F-1 忽略定位用：信号所属战法（空=忽略该 code 当日全部）
		SignalID string  `json:"signal_id"` // 信号 ID（幂等键）
		Price    float64 `json:"price"`     // 参考价
		Qty      int     `json:"qty"`       // 股数
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	user := userFromContext(r)
	// §P2#29 防御：nil 检查前置——旧实现先取 user.ID（1945）再判空（1950），
	// user 为 nil 时解引用直接 panic。现先判空再取 ID。
	// English: P2#29 defensive — the nil check now runs before dereferencing user.ID; the old order
	// panicked on a nil user.
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	// §F-1（20260917 缺陷修复批）action 白名单前置：旧实现把"其余一律视为买入"，
	// 信号页「忽略」按钮发 action=ignore，在 qmt enabled+manual+admin 下会被静默转成
	// 真实买入委托（100 股/实时价）——P0 级资金安全缺陷。现只允许 买入/卖出 进入下单通道，
	// 忽略走信号墓碑（任何模式可用，不触下单），其余 action 直接 400。
	// English: §F-1 — strict action whitelist. Previously any unrecognized action (including
	// "ignore" from the Signals page) fell through to the BUY side of the live-order branch,
	// so clicking "忽略" could place a real 100-share order. Now only buy/sell can reach the
	// order path; ignore tombstones the signal (order-path-free); anything else is rejected.
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "买入", "buy":
		action = "buy"
	case "卖出", "卖", "sell":
		action = "sell"
	case "忽略", "ignore":
		action = "ignore"
	default:
		writeError(w, 400, "不支持的操作: "+req.Action+"（仅支持 买入/卖出/忽略）")
		// 白名单之外一律拒绝，不进入任何下单通道。
		return
	}
	// 忽略走信号墓碑（任何模式可用，不触下单）。
	if action == "ignore" {
		if req.Code == "" {
			writeError(w, 400, "code required")
			return
		}
		removed := 0
		if c := s.ctrlFor(user.ID); c != nil {
			removed = c.IgnoreSignal(req.Code, req.Strategy)
		}
		opslog.Audit("signal_ignore", user.ID, req.Code, fmt.Sprintf("strategy=%s removed=%d", req.Strategy, removed))
		writeJSON(w, 200, map[string]interface{}{"status": "ignored", "removed": removed})
		return
	}
	ctrl := s.qmtCtrlFor(user.ID)
	if ctrl != nil && ctrl.Enabled() && ctrl.Mode() == "manual" {
		// §GAP1.8（A5）：实盘下单分支独立权限位——仅 admin 可触发真实下单。
		// §F-3 修正旧注释漂移：本端点从未有过"模拟买入"分支，模拟成交走 /api/paper/buy。
		// English: §GAP1.8 (A5) — the live-order branch requires admin. §F-3: this endpoint never had a
		// paper-buy branch (that lives on /api/paper/buy); the old comment claimed otherwise.
		if !user.IsAdmin() {
			writeError(w, 403, "admin required for live orders")
			return
		}
		if req.Code == "" {
			writeError(w, 400, "code required")
			return
		}
		// §508 手动单显式非法输入 fail-closed：负数股数/负价格是明确的非法意图，
		// 绝不能落入下游 qty<0→0→默认 100 或 price<=0→行情替代的兼容分支。
		// 检查必须位于任何默认值替换之前，且柜台零触达。
		// English: explicit negative qty/price is a 400 before any default substitution.
		if req.Qty < 0 {
			writeError(w, 400, "invalid manual qty")
			return
		}
		if req.Price < 0 {
			writeError(w, 400, "invalid manual price")
			return
		}
		side := trading.SideBuy
		if action == "sell" {
			side = trading.SideSell
		}
		// 未传价格时取实时行情价；仍未取得则拒绝。
		price := req.Price
		if price <= 0 {
			if q, err := s.quote(req.Code); err == nil && q != nil && q.Price > 0 {
				price = q.Price
			}
		}
		if price <= 0 {
			writeError(w, 400, "price unavailable")
			return
		}
		// 未传数量默认一手（100 股）。§D4 修复：卖出侧显式 qty<100 拒单，避免静默放大；
		// qty=0（未填）仍回落到一手，保持既有默认行为兼容。
		// English: sub-lot explicit sells are rejected 400; unspecified qty still defaults to one lot.
		qty := req.Qty
		if qty < 0 {
			qty = 0
		}
		if qty == 0 {
			qty = 100
		} else if qty < 100 && side == trading.SideSell {
			writeError(w, 400, "卖出不支持零股（qty<100）；如需清仓请用清仓动作")
			return
		}
		// 未传幂等键时生成 manual@code@时间戳 唯一键。
		signalID := req.SignalID
		if signalID == "" {
			signalID = "manual@" + req.Code + "@" + cntime.Now().Format("20060102150405")
		}
		// §CANCEL-STATE（2026-10-28）+ 交易日维度（2026-10-31）：手动委托走统一前置闸
		//（"现在不能挂单"与"这笔单被风控拒"是两回事；休市日更不是"等 09:30 再试"）。
		if msg := ctrl.ManualOrderRefusal(ctrl.Now(), false); msg != "" {
			writeError(w, 409, msg)
			return
		}
		res, err := ctrl.PlaceOrder(trading.OrderRequest{
			SignalID: signalID, Code: normalizeTsCode(req.Code), Name: s.stockName(req.Code),
			Side: side, PriceType: ctrl.Config().PriceType, Price: price, Qty: qty,
			Amount: float64(qty) * price, CreatedAt: cntime.Now().Format(time.RFC3339),
		})
		if err != nil {
			writeError(w, 400, "order rejected: "+err.Error())
			return
		}
		log.Printf("[action] %s %s(%s) qty=%d price=%.2f → %+v", side, req.Code, s.stockName(req.Code), qty, price, res)
		// §FIX-20261028-F19a（2026-10-29）：手动直发单也要落一条决策快照，否则"今日动态仓位"
		// 永远只有引擎自动买入的行（本轮现网连续三日 0 行，客户看不到自己手动下单的依据）。
		// 口径必须诚实：这条路径**不经过**动态预算，所以 MS/SS/目标/剩余一律留 0，
		// reason 写明"不经动态预算"——绝不拿账户级读数凑一个看起来像引擎算出来的 MS。
		s.persistManualDecision(user, req.Code, qty, price, side, signalID, res.OrderID)
		// §H3（2026-09-22 修复批）：手动实盘指令必须落操作人审计（旧实现只进 stdout 日志，
		// 进程重启即失忆；ignore 分支本有 opslog.Audit，此路补齐同姿势）。
		opslog.Audit("live_order", user.ID, req.Code, fmt.Sprintf("action=%s qty=%d price=%.2f signal=%s order=%s",
			side, qty, price, signalID, res.OrderID))
		writeJSON(w, 200, res)
		return
	}
	// §F-3：链路未启用/非手动模式时不再伪装成功——显式 noop 语义 + 原因，前端可提示
	// "模拟买入请用模拟买入"。旧实现在此返回 {"status":"ok"}，用户点了"买入"看到成功
	// 但什么也没发生（假反馈）。English: §F-3 — no more silent success; the stub now reports
	// status=noop with an explicit reason so the frontend can tell the user nothing was placed.
	log.Printf("[action] %s %s (qmt 未启用/非 manual，noop)", action, req.Code)
	writeJSON(w, 200, map[string]string{"status": "noop", "reason": "实盘链路未启用或非手动模式；模拟成交请使用模拟买入"})
}

// persistManualDecision 落一条 channel=manual 的当日决策快照（§FIX-20261028-F19a）。
//
// 只写"实际发生的下单事实 + 诚实的空读数"：数量/金额取本次请求实际下出的值；
// 动态定权字段（MS/SS/单笔/目标/当前/剩余）在该路径上不存在，一律留 0 并在 reason 说明。
// 落库失败只 log，不阻断下单（观测面不得反过来拦资金路径——与 engine 侧同一纪律）。
func (s *Server) persistManualDecision(user *auth.User, code string, qty int, price float64, side, signalID, orderID string) {
	if user == nil {
		return
	}
	db := s.realDB()
	if db == nil {
		return
	}
	day := data.TradingDayDate(cntime.Now())
	if err := db.UpsertSignalDecision(store.SignalDecision{
		UserID:   user.ID,
		Day:      day,
		Channel:  "manual",
		SignalID: signalID,
		Code:     normalizeTsCode(code),
		Strategy: "manual",
		At:       cntime.Now().Format(time.RFC3339),
		Stage:    "manual",
		Qty:      qty,
		Notional: float64(qty) * price,
		Reason:   "手动直发，不经动态预算（无 MS/SS/目标读数）；方向=" + side + " 委托号=" + orderID,
	}); err != nil {
		log.Printf("[action] 手动单决策快照落库失败（不阻断下单）: code=%s err=%v", code, err)
	}
}

// handleFixNotifyTest 处理 POST /api/notify-test 请求，通知测试接口。
// §C9-清扫（2026-09-22 PM 批）：旧实现是空 stub——只 log 一行就回 {"status":"ok"}，
// 用户点了「测试通知」永远看到成功但什么都没发（§F-3 同款假反馈）。现升级为真实探测：
// 经 Notifier.TestChannels 逐通道（Webhook/推送网关/ntfy）同步试发一条测试消息，
// 返回每通道成败；通知器未注入（独立 server 测试模式）显式回 noop+原因，不再伪装。
// English: §C9 — the former no-op stub (always "ok", sent nothing) now performs a real
// per-channel connectivity probe via TestChannels; absent notifier replies noop with a reason.
//
// §N-2（2026-09-22 傍晚批 §NOTIFYADMIN）加固三层：
//  1. 路由档位已抬到 adminMiddleware（见 server.go 注册处）——本端点打全局推送通道，成员不可触发；
//  2. 进程内 60s 最小间隔频控：命中回 429 + Retry-After 秒数。选全进程而非按账号，因为噪声
//     受害者是 owner 的一套通道，多管理员各限各的等于没限（§零 教训「一个入口已保护≠全部入口收口」）；
//     频控放在 notifier 判空之前——noop 路径同样计数限流，语义统一、不给探测外的刷屏留缝。
//  3. 每次调用（受理/限流拒绝均算）写 opslog 审计：出了告警风暴时能回答"谁在什么时候打的"。
func (s *Server) handleFixNotifyTest(w http.ResponseWriter, r *http.Request) {
	actor := auditActorID(r) // §0926E2E-W1D：nil-safe（旧链式 .ID 在中间件挂错形态下会 panic 整条请求）
	// ② 频控：进程内最小间隔 60s，未到间隔直接拒绝，不触任何通道。
	const notifyTestMinInterval = 60 * time.Second
	s.notifyTestMu.Lock()
	since := time.Since(s.notifyTestLastAt)
	if !s.notifyTestLastAt.IsZero() && since < notifyTestMinInterval {
		retry := int64((notifyTestMinInterval - since).Seconds())
		if retry < 1 {
			retry = 1
		}
		s.notifyTestMu.Unlock()
		// 被限流的尝试同样留审计痕迹（事后取证要能区分"没打"和"打了但被闸住"）。
		opslog.Audit("notify_test", actor, "channels", fmt.Sprintf("deny: rate_limited retry_after=%ds", retry))
		w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("通知测试过于频繁，请 %d 秒后再试（全进程 60s 最小间隔）", retry))
		return
	}
	s.notifyTestLastAt = time.Now() // 受理即计时（含稍后失败的尝试），避免失败重试变成连发
	s.notifyTestMu.Unlock()

	if s.notifier == nil {
		opslog.Audit("notify_test", actor, "channels", "noop: notifier_not_injected")
		writeJSON(w, 200, map[string]string{"status": "noop", "reason": "通知服务未接入（独立服务模式），无可测通道"})
		return
	}
	channels := s.notifier.TestChannels(notify.Message{
		Level:   notify.LevelHigh,
		Title:   "通知通道测试",
		Content: "这是一条来自「测试通知」按钮的连通性探测消息；收到即表示该通道可用。",
	})
	if len(channels) == 0 {
		opslog.Audit("notify_test", actor, "channels", "noop: no_channel_configured")
		writeJSON(w, 200, map[string]string{"status": "noop", "reason": "未配置任何通知通道（Webhook/推送网关/ntfy 均为空）"})
		return
	}
	ok := true
	results := make(map[string]string, len(channels))
	for name, err := range channels {
		if err != nil {
			ok = false
			results[name] = "失败: " + err.Error()
			continue
		}
		results[name] = "ok"
	}
	status := "ok"
	if !ok {
		status = "partial"
	}
	// ③ 每次真实探测写审计：事件=notify_test，结果带逐通道成败（不含消息正文，防敏感外泄）。
	opslog.Audit("notify_test", actor, "channels", fmt.Sprintf("%s channels=%d", status, len(channels)))
	log.Printf("[notify] 通知测试完成 status=%s channels=%d", status, len(channels))
	writeJSON(w, 200, map[string]interface{}{"status": status, "channels": results})
}
