// gold_paper_bridge.go — 黄金信号的消费侧桥接（§3.3 / §4.4）。
//
// 本文件只做三件事：把 goldsignal.Event 映射为 combat_agent.Signal 直调 paper.OnSignals、
// 复用账号引擎的 msgStore/notifier/sse 推送提醒、从 5s 快照取 ETF 行情。
// 不改 engine.go、不改 registry.go 既有函数体、不改 paper 包、不经过 signalctl。
// 方向严格单向：goldsignal → engine(本文件) → paper；本文件不含任何信号判定逻辑。
// English: consumer-side bridge for gold events — no signal logic, no edits to engine/paper.
package engine

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/goldsignal"
	"quant-trading-v2/internal/notify"
)

// buildGoldSignals 把 gold Event 映射为 paper 可消费的 Signal（只在本文件内）。
// 买入：Action="buy"（paper 执行器只认英文）、StrategyType=""（走主池）、Confidence=1.0。
// 卖出：Action="sell"、Direction="卖出"（非做空）、AlertType="清仓"，只在账号持有该 code 时下发。
// Confidence=1.0 不表示个股评分；文案已标注"黄金信号不参与个股评分"。
func buildGoldSignals(events []goldsignal.Event, pe interface{ Holds(string) bool }) []combat_agent.Signal {
	out := make([]combat_agent.Signal, 0, len(events))
	for _, ev := range events {
		// 卖出事件只投递给实际持有该标的的账号（逐仓路由，与个股 dispatchPaperSignals 同形）。
		if ev.Direction == "bear" || ev.Direction == "profit" {
			if !pe.Holds(ev.Code) {
				continue
			}
		}
		s := combat_agent.Signal{
			ID: ev.ID,
			// §GOLD-BARE-CODE 裸码口径：自选/fetcher 快照/paper 持仓 key 全用裸码；
			// 带 .SH/.SZ 后缀会让 paper.OnSignals 的 quotes[s.Code] 查不到行情而 100% 拒单。
			Code:      ev.Code,
			Name:      ev.Name,
			Strategy:  "黄金ETF双源",
			Direction: "做多",
			// §GOLD-EXEC-ACTION：paper.OnSignals 只认英文 "buy"；中文"买入"会被静默跳过。
			Action:       "buy",
			StrategyType: "", // 走 "" 主池，不加 gold 池、不改 SetStrategyPools
			Price:        ev.Price,
			Confidence:   1.0,
			Reason:       ev.Text + "（黄金信号不参与个股评分）",
			GeneratedAt:  ev.Time,
		}
		if ev.Direction == "bear" || ev.Direction == "profit" {
			s.Action = "sell"
			s.AlertType = "清仓"
			// SellAction 对 Direction="做空" 且非做空战法的信号返回空（当作开仓语义），
			// 卖出会被 paper 整体跳过；此处必须用非"做空"方向词。
			s.Direction = "卖出"
		}
		out = append(out, s)
	}
	return out
}

// DispatchGoldPaper 把黄金事件直调各账号 paper 引擎（绕过 signalctl 与 dispatchPaperSignals）。
// 只有自动模拟盘账号（isAutoPaper）且 paper 启用时撮合；卖出自带持仓过滤。
//
// §GOLD-PAPER-QUOTE（2026-11-30 收口）：paper.OnSignals 以 quotes[code] 查价、缺失一律拒单
// （不伪造成交）。而 fetcher 的常驻池是"自选并集 + 实盘持仓码"，黄金 ETF 两边都不在 ⇒
// 5s 快照结构性没有它 ⇒ 模拟盘腿会 100% 拒单且日志无声。这里在撮合前按事件码补价，
// 补价顺序与 ensureBuyQuotes 相同（入池 → 快照 → 单查），只在有事件时触发（1~2 只票）。
func (r *Registry) DispatchGoldPaper(events []goldsignal.Event, quotes map[string]*data.StockInfo) {
	if len(events) == 0 || !data.IsFullTradingHours(nowBeijing()) {
		return
	}
	// 快照为空（引擎刚起/行情未就绪）时也要能补价：赋值到 nil map 会 panic。
	if quotes == nil {
		quotes = map[string]*data.StockInfo{}
	}
	// 遍历 (账号 → 引擎) 对：同一 core 引擎服务多个账号，paper 与消息都按账号隔离。
	seen := map[string]bool{}
	missing := map[string]bool{}
	for _, e := range r.All() {
		src := e.goldQuoteSource()
		for _, uid := range r.usersOf(e) {
			if seen[uid] {
				continue
			}
			seen[uid] = true
			if !r.isAutoPaper(uid) {
				continue
			}
			pe := r.GetPaper(uid)
			if pe == nil || !pe.Enabled() {
				continue
			}
			sigs := buildGoldSignals(events, pe)
			if len(sigs) > 0 {
				for _, code := range ensureGoldQuotes(sigs, quotes, src) {
					missing[code] = true
				}
				pe.OnSignals(sigs, quotes)
			}
		}
	}
	// 补价仍失败时如实留读数：paper 会按契约拒单，运维要能一眼看到"是没行情"而不是"没信号"。
	if len(missing) > 0 {
		codes := make([]string, 0, len(missing))
		for c := range missing {
			codes = append(codes, c)
		}
		sort.Strings(codes)
		log.Printf("[gold] 模拟盘补价失败 code=%v（paper 按契约拒单，不伪造成交）", codes)
	}
}

// goldQuoteSource 返回该引擎的取价面（只读指针，锁只保护字段读取）。
// 生产装配始终是 *data.Fetcher；未装配 fetcher 时返回 nil（补价腿整体跳过）。
func (e *Engine) goldQuoteSource() quoteSource {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		return nil
	}
	return f
}

// ensureGoldQuotes 给黄金信号补 5s 快照价，返回仍拿不到价的代码（供调用方留读数）。
// 取价顺序与个股 dispatch 完全同源（ensureQuotesFor：入池 → 快照 → 单查）；
// 补到价后回填 Signal.Price，paper 的拒单/成交留痕里 SignalPrice 不再写 0。
// 注意 quotes 必须是非 nil map（调用方负责兜底），本函数不做静默重建。
func ensureGoldQuotes(sigs []combat_agent.Signal, quotes map[string]*data.StockInfo, src quoteSource) []string {
	missing := ensureQuotesFor(src, sigs, quotes)
	for i := range sigs {
		if q := quotes[sigs[i].Code]; q != nil && q.Price > 0 {
			sigs[i].Price = q.Price
		}
	}
	return missing
}

// PublishGoldAlerts 把黄金事件写入账号消息中心并推送通知（复用账号引擎既有字段）。
// 私有消息（持仓相关：bear/profit）按 uid 隔离、ID 带 "u<uid>|" 前缀；公共提醒 Scope=""。
// Level 映射：high→LevelHigh、medium→LevelMedium、low→LevelLow。
func (r *Registry) PublishGoldAlerts(events []goldsignal.Event) {
	seen := map[string]bool{}
	for _, e := range r.All() {
		for _, uid := range r.usersOf(e) {
			if seen[uid] {
				continue
			}
			seen[uid] = true
			for _, ev := range events {
				// 持仓相关卖出消息是私有的，按 uid 写；买入/观察是公共提醒。
				private := ev.Direction == "bear" || ev.Direction == "profit"
				id := ev.ID
				scope := ""
				if private {
					id = fmt.Sprintf("u%s|%s", uid, ev.ID)
					scope = uid
				}
				item := data.MessageItem{
					ID: id, Code: ev.Code, Name: ev.Name,
					Level: ev.Level, Action: ev.Direction, Strategy: "黄金ETF双源",
					Time: ev.Time.Format("15:04:05"), Title: "黄金" + ev.Direction,
					Body: ev.Text, Direction: "中性", GeneratedAt: ev.Time,
					Scope: scope, Kind: "gold",
				}
				e.msgStore.Sync([]data.MessageItem{item})
				// SSE 推送：私有消息定向到该账号，公共提醒广播给所有客户端。
				if e.sse != nil {
					target := uid
					if !private {
						target = ""
					}
					e.sse.BroadcastTo(target, map[string]interface{}{
						"type": "message", "item": item,
					})
				}
			}
			// 桌面/Webhook 通知：仅 high 级（盈利卖出/看跌）推送，避免观察级打扰。
			if e.notifier != nil {
				for _, ev := range events {
					if ev.Level != "high" {
						continue
					}
					e.notifier.Push(notify.Message{
						Level: notify.LevelHigh, Title: "黄金" + ev.Direction,
						Content: ev.Text, Alias: uid,
					})
				}
			}
		}
	}
}

// GoldQuotes 复用任一 core 引擎的 5s 快照（与个股 5s 轮同源），供桥接与 goldsignal 取价。
// 无引擎或无快照返回 nil，此时桥接只提醒不撮合。
func (r *Registry) GoldQuotes() map[string]*data.StockInfo {
	for _, e := range r.All() {
		if q := e.snapshotQuotes(); q != nil {
			return q
		}
	}
	return nil
}

// GoldQuoteFn 返回可注入 goldsignal.Runner 的快照价读取闭包（签名不含 engine 类型）。
func (r *Registry) GoldQuoteFn() func() map[string]*data.StockInfo {
	return func() map[string]*data.StockInfo { return r.GoldQuotes() }
}

// nowBeijing 返回北京时间（只在本文件用，避免给 engine.go 增加 import）。
func nowBeijing() (t time.Time) {
	return time.Now().In(cntime.Loc)
}

// goldEventLevel 把 Event.Level 映射为 notify.AlertLevel（保留供后续扩展等级推送）。
func goldEventLevel(level string) notify.AlertLevel {
	switch strings.ToLower(level) {
	case "high":
		return notify.LevelHigh
	case "medium":
		return notify.LevelMedium
	default:
		return notify.LevelLow
	}
}
