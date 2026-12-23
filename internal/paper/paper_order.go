package paper

import (
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/ordbudget"
	"quant-trading-v2/internal/signalctl"
)

// BuyAdmissionFunc 纸面自动买入准入回调；sameSymbolDay 由纸面自己的自动委托留痕得出，
// TP 证据由引擎回调内部只读柜台，纸面执行器不猜测 Reason 文本。
type BuyAdmissionFunc func(sig combat_agent.Signal, intent string, heldQty float64, sameSymbolDay bool, now time.Time) (bool, string)

// OnSignals 消费一轮策略信号做自动撮合：仅做多 buy 信号，用实时快照价成交固定金额。
// 同一股票已持仓则跳过；达持仓上限跳过。行情缺失时跳过该信号（不伪造成交）。
// 记录信号价作辅助参照 + 信号→成交延迟。
// §SIGNAL_CONTROLLER 20260917：本函数只做执行——战法白名单/个股·板块黑名单/买入持续性
// 确认已由信号控制器在 registry 分发前按账号裁定（filterPaperAdmitted），
// 原内嵌 buyConfirm 状态机删除（假信号拦截不再依赖撮合引擎自带闸门）。
// English: auto-fills a round of ALREADY-ADMITTED strategy signals: long buys only, live snapshot
// price, fixed capital. Admission (whitelist/blacklists/persistence) moved to the signal controller.
func (e *Engine) OnSignals(sigs []combat_agent.Signal, quotes map[string]*data.StockInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// §修复 FIX#6（2026-09-04）：启用检查移入锁内——旧实现在锁外裸读 e.cfg.Enabled，
	// 与 UpdateConfig 有锁写并发构成数据竞态。
	// English: §FIX#6 — the enabled check now runs under the lock (previously read e.cfg outside
	// the lock, racing with UpdateConfig's whole-struct write).
	if !e.cfg.Enabled {
		return
	}
	now := time.Now()
	e.warnBudgetWithoutScaleLocked(now)
	for i := range sigs {
		s := sigs[i]
		// §SHORT-3 融券做空侧：做空战法通过信号（sell=持仓走弱卖出 / watch=纯做空机会）先落独立
		// 做空账本（幂等：已空/同日同码去重/池未开则整步 no-op）；持多仓的 sell 信号随后仍走
		// SellAction=close 平多（决策②），两本账互不挪用资金。
		// English: §SHORT-3 — bear-tactic pass signals first feed the isolated short book (idempotent:
		// already short / same-day dedup / pool not funded → no-op); held longs still close via the
		// SellAction branch below, the two books never share cash.
		if s.Direction == "做空" && combat_agent.IsShortTactic(s.StrategyType) {
			e.shortOpenFromSignalLocked(&s, quotes)
			if s.Action != "sell" {
				continue // watch 信号只做空开仓，不再进入做多/平多分支
			}
		}
		// 卖出信号自动成交（阶段1.1 全自动执行）：清仓/硬止盈/硬止损 → 全平；减仓类 → 半仓
		// （每码每日一次）。非本账持仓（如手动记录账）自然跳过。
		// English: auto-execute sell signals (full-auto) — 清仓/hard-TP/hard-SL close fully; trim-type
		// alerts halve the position (once per code per day). Codes not in this book are skipped naturally.
		if act := combat_agent.SellAction(s); act != "" {
			e.autoSellLocked(&s, act, quotes)
			continue
		}
		if s.Direction == "做空" || s.Action != "buy" {
			continue
		}
		// 侧策略准入必须发生在任何资金动作（包括融券回补）之前；disabled 直接放行且不读证据。
		if ok, reason := e.sideAdmitLocked(&s, now); !ok {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: s.StrategyType, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now}, reason)
			log.Printf("[paper] 侧策略拒绝自动买入 %s(%s): %s", s.Code, s.Name, reason)
			continue
		}
		// §SHORT-3 做多信号回补：该股存在融券空头时按现价买回平仓（T+1 未解禁则本轮跳过，
		// 下轮探针重试）；不影响本笔多头买入撮合。
		// English: §SHORT-3 — a bull buy signal covers any open short on the same code at the live
		// price (T+1-locked covers retry next round); the long fill proceeds independently.
		if _, isShort := e.shorts[s.Code]; isShort {
			e.shortCoverLocked(s.Code, 0, "做多信号回补平仓", quotes, now)
		}
		addPos := e.positions[s.Code]
		if addPos != nil && !e.sidePolicy.Enabled {
			continue // 非侧策略保持既有“已持仓跳过”，手动加仓入口不受影响
		}
		// 自定义持仓上限：>0 时封顶；0（默认）不设限，持仓数由本金/现金余额自然决定。
		// §R4 修复：此前 return 掐断整个循环——达上限后排在后面的买入/止损卖出信号被整体丢弃。
		// 改为跳过该买单并留痕，继续处理后续信号。
		// English: R4 fix — the cap used to `return`, aborting the whole loop and silently dropping
		// every later buy AND stop-loss sell; now it skips this buy with an audit record and continues.
		if addPos == nil && !e.dynamicBudgetOn() && e.cfg.MaxPositions > 0 && len(e.positions) >= e.cfg.MaxPositions {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: s.StrategyType, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				fmt.Sprintf("持仓数达上限(%d)", e.cfg.MaxPositions))
			continue
		}
		// 持有股票种类数硬上限：不受预算模式影响，addPos==nil（新开仓）时才拦。
		// 与上面的 MaxPositions 并列而非嵌套：两个上限独立生效，先命中者先拒。
		if addPos == nil && e.atDistinctStockCapLocked() {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: s.StrategyType, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				fmt.Sprintf("持有股票种类数达上限(%d)", e.cfg.MaxDistinctStocks))
			continue
		}
		// 战法分池：按信号 StrategyType 归池；类型未启用（无对应池）时显式拒绝留痕。
		// §R10 修复：此前静默 continue 无任何痕迹，而 fillLocked 对缺失池读零值现金会误报
		// "可用资金不足"（线上实证：池改名过渡期 factor vs fac_1 一天误拒 49 笔）。
		// English: R10 fix — an unmatched StrategyType (e.g. renamed pool) is now rejected with an
		// audit record instead of being silently skipped or mis-read as a zero-cash pool.
		poolKey := s.StrategyType
		if poolKey != "" {
			if _, ok := e.pools[poolKey]; !ok {
				e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
					StrategyType: poolKey, Side: "buy", Kind: "自动撮合",
					SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
					fmt.Sprintf("战法池未启用(%s)", poolKey))
				log.Printf("[paper] 池键失配拒绝 %s(%s): 类型 %s 无对应启用池", s.Code, s.Name, poolKey)
				continue
			}
		}
		// §R3-3 P0-E 行情缺失一律拒绝撮合并留痕（对齐包头"不伪造成交"契约）：
		// 此前行情缺失回退信号价成交——①以陈旧信号价制造虚假成交，污染净值/滑点统计/
		// 盘后 paper_trades 研究落库；②下方涨停封板守卫依赖 quotes 命中，q==nil 时
		// 整体短路，涨停恰好断流的股票可被虚拟买入。现无有效实时价即 rejected 留痕，
		// 两个问题一并根除（能走到撮合的必然有行情，涨停守卫必然生效）。
		// English: R3-3 P0-E — no valid live quote → reject with an audit record (per the package
		// header contract "never fabricate fills"); also un-short-circuits the limit-up guard.
		q, hasQuote := quotes[s.Code]
		if !hasQuote || q == nil || q.Price <= 0 {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: poolKey, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				"行情缺失跳过(不伪造成交)")
			continue
		}
		price := q.Price
		// §R0.4b 涨停封板拒买（自动信号路径，与手动 Buy 同守卫）：
		// 封板股买单在现实中几乎无法排队成交——002412 实录：4 连板 09:30 首封，
		// 龙头识别 10:15 发信号被瞬间以涨停价撮合，制造"买后必涨"的虚假胜率。
		// 以实时涨幅近似封板判定；§R6 分板块幅度：主板 10%、创业科创 20cm、北交 30%。
		// §DRAGON-UPSTOP-FIX：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%），不按名称判 0；
		// 仅当板宽异常（lp<=0）时防御性拒买并留痕，不得用 0 参与涨幅比较。
		lp := LimitUpPct(s.Code, s.Name)
		if lp <= 0 {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: poolKey, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				"板宽不可得，拒买")
			log.Printf("[paper] 板宽不可得拒买(自动) %s(%s)——板宽参数异常", s.Code, s.Name)
			continue
		}
		if q := quotes[s.Code]; q != nil && q.ChangePct >= lp {
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: poolKey, Side: "buy", Kind: "自动撮合",
				SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				fmt.Sprintf("涨停封板无法买入(%.1f%%)", q.ChangePct))
			log.Printf("[paper] 涨停拒买(自动) %s(%s) %.1f%%——封板股买单不撮合", s.Code, s.Name, q.ChangePct)
			continue
		}
		if addPos != nil {
			// 只有侧策略放行的合法 add 才进入自动链；默认关闭时仍在上面原样跳过。
			addedQty, err := e.autoAddToPositionLocked(addPos, &s, price, now)
			if err != nil {
				e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
					StrategyType: addPos.StrategyType, Side: "buy", Kind: "自动加仓",
					SignalPrice: s.Price, Status: "rejected", CreatedAt: now}, fmt.Sprintf("%v", err))
				log.Printf("[paper] 自动加仓失败 %s(%s): %v", s.Code, s.Name, err)
				continue
			}
			e.tShadowMirrorBuyLocked(s.Code, e.applyBuyPriceLocked(price), addedQty, now)
			e.recordOrderLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy,
				StrategyType: addPos.StrategyType, Side: "buy", Kind: "自动加仓", SignalPrice: s.Price,
				Price: price, Qty: addedQty, Status: "filled", Reason: s.Reason, CreatedAt: now})
			if e.lastBuyReject != nil {
				delete(e.lastBuyReject, s.Code)
			}
			e.mirrorOpenLocked(addPos)
			continue
		}
		// 每池持仓上限（与全局上限解耦，可自定义）：该池已持仓数 ≥ 池上限时跳过该信号。
		// 池上限 0 = 该池不单独设限（仅受全局上限约束）；Σ池上限 ≤ 全局上限（前端配置时守恒校验）。
		// English: per-pool position cap (decoupled from the global cap, customizable) — skip the signal
		// when the pool already holds >= its cap. 0 = no per-pool limit (global cap only); Σpool caps ≤
		// the global cap (conserved by the frontend config).
		if !e.dynamicBudgetOn() {
			if poolMax := e.poolMaxPos[poolKey]; poolMax > 0 && e.poolPositionCountLocked(poolKey) >= poolMax {
				continue
			}
		}
		// §SIGNAL_CONTROLLER 20260917：此处原"统一纪律·买入确认扳机"（探针+双确认窗，
		// discipline/buyConfirm 状态机）整体迁入信号控制器 paper 通道——到达本函数的信号均已经
		// 控制器准入（白名单/黑名单/持续性确认），本引擎只负责撮合执行。
		// English: the in-engine buy-confirm state machine moved to the signal controller; signals
		// reaching here are already admitted — pure execution.
		qVWAP, _ := data.VWAPOf(q)
		if err := e.fillLockedWithStyle(poolKey, s.Code, s.Name, s.Strategy, s.Price, s.GeneratedAt, now, price, 0, s.Reason, s.Confidence, s.SizeScale, false, qVWAP, s.SideWeight); err != nil {
			log.Printf("[paper] 撮合失败 %s(%s): %v", s.Code, s.Name, err)
			// 订单留痕：买入被拒（现金不足/超上限/池上限/买不起一手）。
			// English: order audit — the buy was rejected (cash short / cap / pool cap / can't afford a lot).
			e.recordBuyRejectLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy, StrategyType: poolKey,
				Side: "buy", Kind: "自动撮合", SignalPrice: s.Price, Status: "rejected", CreatedAt: now},
				fmt.Sprintf("%v", err))
			continue
		}
		// B5：策略信号买入是"非 T 成交"的主力，影子账按成交价/股数逐笔镜像（显式调用点）。
		if p := e.positions[s.Code]; p != nil {
			if len(s.Meta) > 0 && p.EntryMeta == nil {
				p.EntryMeta = make(map[string]float64, len(s.Meta))
				for k, v := range s.Meta {
					p.EntryMeta[k] = v
				}
			}
			e.tShadowMirrorBuyLocked(s.Code, e.applyBuyPriceLocked(price), p.Qty, now)
		}
		// 买入拒绝去重表同步清除：该码已成交，后续同码不再按旧原因去重。
		// English: clear the reject-dedup entry — this code filled, later rejects must re-audit.
		if e.lastBuyReject != nil {
			delete(e.lastBuyReject, s.Code)
		}
		// 订单留痕：自动撮合全部成交。
		// English: order audit — the auto fill completed.
		e.recordOrderLocked(Order{Code: s.Code, Name: s.Name, Strategy: s.Strategy, StrategyType: poolKey,
			Side: "buy", Kind: "自动撮合", SignalPrice: s.Price, Price: price,
			Qty: e.positions[s.Code].Qty, Status: "filled", Reason: s.Reason, CreatedAt: now})
		// 记录信号携带的 ATR14（镜像写 report 账时供 ATR 动态止损距离计算），随后触发开仓镜像。
		// English: record the signal's ATR14 (used by the report-book mirror for the ATR dynamic stop
		// distance), then fire the open mirror.
		if p, ok := e.positions[s.Code]; ok {
			p.ATR = s.ATR
			e.mirrorOpenLocked(p)
		}
	}
	e.persist()
}

// autoSellLocked 卖出信号自动成交（阶段1.1，须持锁调用）：
//   - act=="close"：清仓（清仓/硬止盈/硬止损），收益回池并镜像关闭 report 账记录；当日买入的部分
//     卖不掉时**减量成交**，剩余量登记成次日无条件执行的残量意图（§T1-PARTIAL 裁决三）；
//   - act=="trim" ：半仓减仓（减仓/情绪退潮/利空归因），每码每交易日至多一次（trimDone 去重），
//     目标量按可卖量钳位后取整手。
//
// 行情缺失时跳过（避免以信号价误成交）；非本账持仓自然 no-op；AutoSell=false 时整体停用。
// English: auto-executes a sell signal (caller must hold the lock): "close" sells the position (proceeds
// back to pool + report-book mirror close) and, when part of it is T+1-locked, fills the sellable part and
// registers the residual as a next-day intent; "trim" halves it at most once per code per trading day
// (trimDone dedup), with the target capped by the sellable qty and rounded to whole lots. Skips on missing
// quotes; no-op for codes not in this book; disabled entirely when AutoSell is off.
func (e *Engine) autoSellLocked(s *combat_agent.Signal, act string, quotes map[string]*data.StockInfo) {
	if !e.cfg.AutoSell {
		return
	}
	p, held := e.positions[s.Code]
	if !held || p == nil {
		return
	}
	var price float64
	if q, ok := quotes[s.Code]; ok && q != nil && q.Price > 0 {
		price = q.Price
	} else {
		return // 无实时价不自动成交（宁可不卖也不以错误价格记账）
	}
	reason := "自动" + s.AlertType
	if reason == "自动" {
		reason = "自动卖出"
	}
	mkOrder := func(status string, qty int) Order {
		return Order{Code: s.Code, Name: s.Name, Strategy: p.Strategy, StrategyType: p.StrategyType,
			Side: "sell", Kind: reason, SignalPrice: s.Price, Qty: qty, Status: status,
			Reason: s.Reason, CreatedAt: time.Now()}
	}
	switch act {
	case "close":
		// §T1-PARTIAL（裁决三）：清仓从"整仓一把梭"改成"先卖可卖部分"。Sellable=0 时保持既有语义
		// ——拒绝留痕、不落假 filled（§GAP1.9），也**不登记残量意图**（方案 §4.3 第 4 行：整仓都卖不
		// 掉属于"退出裁决撞 T+1 全拦"，计划要求维持现状，只登记减量成交后的那截残量）。
		// English: a close now sells the sellable part first. When nothing is sellable the old behaviour
		// stands (rejected audit row, no fake fill, no intent); an intent is recorded only for the
		// residual left after a partial close.
		want := p.Qty
		sold, err := e.sellPositionLocked(p, price, reason)
		if err != nil {
			e.recordOrderLocked(func() Order {
				o := mkOrder("rejected", want)
				o.Reason = "自动清仓被拒:" + err.Error()
				return o
			}())
			log.Printf("[paper] 自动清仓被拒 %s(%s): %v", s.Code, s.Name, err)
			return
		}
		if sold >= want {
			e.recordOrderLocked(func() Order { o := mkOrder("filled", sold); o.Price = price; return o }())
		} else {
			e.recordOrderLocked(func() Order { o := mkOrder("partial", sold); o.Price = price; return o }())
			// 残量登记为次日无条件执行的退出意图（Q6：退出是风险裁决，敞口挂着比卖早了更贵）。
			e.recordPendingExitLocked(s.Code, want-sold, pendingExitClose, reason, time.Now())
		}
		// B5：卖出裁决执行是非 T 成交（影子账只跳过 T 腿，不跳过退出）。
		e.tShadowMirrorSellLocked(s.Code, e.applySellPriceLocked(price), sold, time.Now())
	case "trim":
		today := cntime.DayCompactOf(time.Now()) // §TZ1
		if e.trimDone[s.Code] == today {
			return
		}
		// §HIGH-CHURN-FIX §13.1（owner 2026-12-03）：基数=可卖量，不是持仓量。
		// 取整手后不足一手但基数够一手 => 补一手（旧口径"留给清仓腿"作废）。
		base := e.sellableQtyLocked(p, time.Now())
		lot := ordbudget.DefaultLot
		half := 0
		if base >= lot {
			half = base / 2 / lot * lot
			if half <= 0 {
				half = lot // 补一手
			}
		}
		if half <= 0 {
			// 可卖量不足一手（多半是当日买入被 T+1 锁死）：减仓做不了，但**必须留痕**——
			// §GAP1.9 同款纪律：被拒不落假 partial 订单，也不置 trimDone（当日真正可减仓的窗口
			// 不能被永久跳过）。静默返回会让用户看到"信号发了却没动静"。
			// English: not enough sellable shares for a whole lot — the trim cannot run, but it leaves a
			// rejected audit row (no fake "partial") and does not set trimDone.
			why := "T+1限制：当日买入次日方可卖出"
			if base > 0 {
				why = fmt.Sprintf("可卖量 %d 股不足一手，无法按整手减仓", base)
			}
			e.recordOrderLocked(func() Order {
				o := mkOrder("rejected", base)
				o.Reason = "自动减仓被拒:" + why
				return o
			}())
			log.Printf("[paper] 自动减仓被拒 %s(%s): %s", s.Code, s.Name, why)
			return
		}
		// §GAP1.9 修复：trim 被拒时同样不落假 partial 订单，且不得置 trimDone——
		// 否则当日真正可减仓的窗口（如次日）被永久跳过。
		// English: §GAP1.9 fix — a rejected trim must not record a fake "partial" order nor set trimDone,
		// which would permanently skip later valid trim windows on the same day.
		sold, err := e.sellQtyLocked(p, price, half, reason)
		if err != nil {
			e.recordOrderLocked(func() Order {
				o := mkOrder("rejected", half)
				o.Reason = "自动减仓被拒:" + err.Error()
				return o
			}())
			log.Printf("[paper] 自动减仓被拒 %s(%s): %v", s.Code, s.Name, err)
			return
		}
		e.recordOrderLocked(func() Order { o := mkOrder("partial", sold); o.Price = price; return o }())
		e.trimDone[s.Code] = today
		// B5：减仓同属卖出裁决执行，影子账镜像。
		e.tShadowMirrorSellLocked(s.Code, e.applySellPriceLocked(price), sold, time.Now())
		// 残量槽与 trimDone 互不吞（3.3）：本日的减仓槽已被这半仓用掉，残量走独立意图队列次日执行。
		if sold < half {
			e.recordPendingExitLocked(s.Code, half-sold, pendingExitTrim, reason, time.Now())
		}
	}
}

// poolPositionCountLocked 返回某池当前持仓数（须持锁调用）。
// English: returns the current position count of a pool (caller must hold the lock).
func (e *Engine) poolPositionCountLocked(poolKey string) int {
	n := 0
	for _, p := range e.positions {
		if p.StrategyType == poolKey {
			n++
		}
	}
	return n
}

// poolEquityLocked 池权益 = 池现金 + 该池持仓市值（动态预算基数）。
// English: pool equity = pool cash + market value of that pool's positions (v3 budget base).
func (e *Engine) poolEquityLocked(poolKey string) float64 {
	eq := e.pools[poolKey]
	for _, p := range e.positions {
		if p.StrategyType != poolKey {
			continue
		}
		if px := e.markPriceLocked(p); px > 0 {
			eq += px * float64(p.Qty)
		}
	}
	return eq
}

// totalPaperEquityLocked 整个模拟盘权益（动态预算集中度分母）：做多现金+持仓市值+做空侧权益。
// English: whole paper-book equity (v3 concentration denominator): long cash + positions + short book.
func (e *Engine) totalPaperEquityLocked() float64 {
	eq := e.cash + e.shortEquityLocked()
	for _, p := range e.positions {
		if px := e.markPriceLocked(p); px > 0 {
			eq += px * float64(p.Qty)
		}
	}
	return eq
}

// dynamicPaperQtyLocked 模拟盘动态预算：池权益 × 缩放，再受全盘 35% 行业/单票额度与池现金约束。
// 返回 (股数, 跳过原因)；跳过原因为空表示成功。调用方须持 e.mu。
//
// maxQty §F-4（2026-11-01）：手动委托带显式股数时传进来，作为**上限**（0=不设）。
// 之前 dynamic 分支把显式股数整个丢掉：用户点"买入 100 股"，引擎按池权益 35% 算成 3500 股，
// 页面显示与实际成交差几十倍，而且没有任何提示。现在显式股数只压不抬，理由见 ordbudget.MaxQty。
// English: paper dynamic budget — pool equity × scale, capped by whole-book 35% industry/stock
// rooms and pool cash. maxQty carries a manual order's explicit share count as an upper bound.
func (e *Engine) dynamicPaperQtyLocked(poolKey, code string, price, sizeScale float64, maxQty int) (int, *BudgetError) {
	return e.dynamicPaperQtyStyleLocked(poolKey, code, price, sizeScale, maxQty, 0)
}

// dynamicPaperQtyStyleLocked 在账户级 FlowBlend 之上合成逐票 SideWeight，最终仍夹 0.80~1.20。
// 原 dynamicPaperQtyLocked 签名保留给 T/手动/旧调用点，style=0 时逐字回到原金额路径。
func (e *Engine) dynamicPaperQtyStyleLocked(poolKey, code string, price, sizeScale float64, maxQty int, sideWeight float64) (int, *BudgetError) {
	base := e.poolEquityLocked(poolKey)
	capEq := e.totalPaperEquityLocked()
	if base <= 0 || capEq <= 0 || price <= 0 {
		// §W-02：早退也要播快照——否则「跳过的这笔为什么没买」在页面上完全看不见，
		// 而这正是决策卡要回答的第一个问题。B1 用例钉住这条。
		e.emitSkipDecisionLocked(poolKey, code, "池权益/价格不可得", base, e.pools[poolKey])
		return 0, &BudgetError{Reason: "池权益/价格不可得", Cash: e.pools[poolKey]}
	}
	cash := e.pools[poolKey]
	if cash <= 0 {
		e.emitSkipDecisionLocked(poolKey, code, "池现金不足", base, cash)
		return 0, &BudgetError{Reason: "池现金不足", Cash: cash}
	}
	// k = 信号带下来的合成因子（BuyScale = MS×SS）。0 与 1.0 都表示"没有缩放"（中性）：
	// 0 是 Signal 的零值（未定权），1.0 是显式中性——两者必须同义，否则"没定权"会被读成
	// "因子全灭"，单笔从 30% 掉到 10%（flow_scale_test 钉的就是这条）。
	k := 1.0
	if e.cfg.SizingEnabled && !e.cfg.SizingShadow && sizeScale > 0 {
		k = sizeScale
	}
	// §B0 单笔占比：与实盘同一实现点（signalctl.PerTradePctOf），**不再** `perTradePct × k`。
	// 旧的 `0.10 × MS×SS` 是二次计权（eff 里已经含 k），同一条信号纸面 6.7%、实盘 23%，
	// 两本账的金额差 3 倍而各自的收益曲线都"正常"——那种漂移无法从读数上发现。
	perTradeLo, perTradeHi := perTradeBandOf(e.sizingCtx)
	// §FLOW-BLEND：与实盘同一后置乘子。FlowBlend=0（未注入）时 PerTradePctOfBlend 回落 1.0，
	// 与原 PerTradePctOf 逐字一致——老调用点/测试零行为变更。
	blend := signalctl.CombineSideWeight(e.sizingCtx.FlowBlend, sideWeight)
	perTradePct := signalctl.PerTradePctOfBlend(k, perTradeLo, perTradeHi, blend)
	e.sizingCtx.LastK = k // 只服务展示面（面板回显"这一轮实际按多少买"）
	// 计算当前持仓的个股/同行业市值，用于单票与行业集中度额度。
	ind := ""
	if e.industryOf != nil {
		ind = strings.TrimSpace(e.industryOf(code))
	}
	indVal, stockVal := 0.0, 0.0
	for _, p := range e.positions {
		px := e.markPriceLocked(p)
		if px <= 0 || p.Qty <= 0 {
			continue
		}
		v := px * float64(p.Qty)
		if p.Code == code {
			stockVal += v
		}
		if ind != "" && strings.TrimSpace(e.industryOf(p.Code)) == ind {
			indVal += v
		}
	}
	indCap := e.sectorLimitPct
	if indCap <= 0 {
		indCap = 35
	}
	stockCap := e.singleStockLimitPct
	if stockCap <= 0 {
		stockCap = 35
	}
	// §DYN-SIZE-v3 §5.6：单票/行业上限不得高于 100（配置可绕过前端直接写入，这里钳死）。
	if indCap > 100 {
		indCap = 100
	}
	if stockCap > 100 {
		stockCap = 100
	}
	// §DYN-SIZE v4：模拟盘与实盘同一套目标口径（方案 §1.4）。
	//	目标 Tgt = 池权益 × min(MS, 天花板)；战略当前 = 池持仓市值 − 正T买腿 + 反T卖腿
	//	剩余 Room = max(0, Tgt − 战略当前)；本单再与单笔基准、行业/单票额度、池现金取小。
	// 逐票的个股因子只进 scale（sizeScale），**不进目标**：否则同一轮里 A 票质量高能抬全池目标。
	poolHold := base - cash // 池权益 − 池现金 ＝该池持仓市值（与 poolEquityLocked 同源，不另取快照）
	// 池持仓市值下限钳到 0，避免负值污染后续目标仓位计算。
	if poolHold < 0 {
		poolHold = 0
	}
	curStrat := poolHold - e.tOpenBuyValueLocked() + e.tOpenSellValueLocked()
	if curStrat < 0 {
		curStrat = 0
	}
	ms := e.sizingCtx.MarketScale
	ceiling := e.sizingCtx.Ceiling
	if ceiling <= 0 || ceiling > 1 {
		ceiling = 1.0
	}
	targetRatio := ms
	if e.sizingCtx.TargetMultiplier > 0 {
		targetRatio = ms * e.sizingCtx.TargetMultiplier
	}
	if targetRatio > ceiling {
		targetRatio = ceiling
	}
	room := base*targetRatio - curStrat
	if room < 0 {
		room = 0
	}
	// 影子期 / 关键输入缺失 / engine 未注入 MS ⇒ **不收紧**（只留痕）：观察期不是执法期，
	// 未注入时保持 v3 行为可回归（老测试与纯内存账本走这条路）。
	roomSet := e.cfg.SizingEnabled && !e.cfg.SizingShadow && !e.sizingCtx.MissingKey && ms > 0
	// 反 T 冻结回购款是专款，战略买入不得动用（§8.3 纪律 3）。
	avail := cash - e.tFrozenCashLocked()
	if avail < 0 {
		avail = 0
	}
	res := ordbudget.Compute(ordbudget.Inputs{
		Base:      base,
		CapEquity: capEq,
		// §B0：Scale 直接就是 eff（含 k），**不许**再乘 k——那是二次计权（见上面 perTradePct 的注释）。
		Scale:             perTradePct,
		Price:             price,
		Cash:              avail,
		Lot:               ordbudget.DefaultLot,
		IndustryCapPct:    indCap,
		SingleStockCapPct: stockCap,
		IndustryValue:     indVal,
		StockValue:        stockVal,
		IndustryKnown:     ind != "",
		FeeBufferPct:      0,
		TargetRoom:        room,
		TargetRoomSet:     roomSet,
		// §F-4：手动委托的显式股数是意图上限，只压不抬（0=不设上限，自动通道走这条路）。
		MaxQty: maxQty,
		// §F-4：单笔成交额绝对帽在预算层判——否则决策快照会先记一笔 placed、随后被 fill 层拒掉。
		MaxNotional: e.cfg.MaxOrderAmount,
	})
	if res.SkipReason != "" {
		e.emitDecisionLocked(poolKey, code, price, perTradePct, base, cash, targetRatio, curStrat, room,
			res.CappedBy, "skipped", res.SkipReason, 0, res)
		// §F-4：返回**结构化**拒绝（带 capped_by/预算/一手成本/现金/剩余空间），
		// 由 server 侧展开成 {error, detail}——只回一句"额度不足1手"等于让用户自己猜该改哪个参数。
		return 0, newBudgetError(res, price, perTradePct, cash, room)
	}
	e.emitDecisionLocked(poolKey, code, price, perTradePct, base, cash, targetRatio, curStrat, room,
		res.CappedBy, "placed", "", res.Qty, res)
	return res.Qty, nil
}

// emitDecisionLocked 把本轮动态预算的结果播给记录器（§W-02）。
//
// **调用方持 e.mu**（dynamicPaperQtyLocked 的约定），所以这里只读快照、不再加锁：
// 回调是外部注入的，它里面若去取 e.mu 就是自锁——B3 用例专门用 -race 盯这条。
// 记录器为 nil 时整体 no-op，纯内存账本/单测不受影响。
func (e *Engine) emitDecisionLocked(poolKey, code string, price, perTradePct, base, cash, targetRatio,
	curStrat, room float64, cappedBy, stage, reason string, qty int, rooms ordbudget.Result) {
	fn := e.onDecision
	if fn == nil {
		return
	}
	// 关键输入缺失要**标出来**而不是留 0——面板上 0 与"没算"是两件事，
	// 显示成 0.000 会造假读数（前端 B5 用例为此把缺项改渲染 —）。
	//
	// §F-3（方案甲，2026-11-01）：把「未注入」与「注入但为 0」分开报。
	// 旧写法两者都归成 "market_scale"，前端无法区分"引擎没喂"和"市场真的平"——
	// 前者应该提示"引擎未注入（观察期）"，后者才是真读数。
	missing := ""
	if !e.sizingCtx.Injected {
		missing = "market_scale_not_injected"
	} else if e.sizingCtx.MarketScale <= 0 {
		// 注入过但读数就是 0：这是**真实读数**，不是缺项。仍标出来，避免前端把 0 当"没算"。
		missing = "market_scale_zero"
	}
	if e.sizingCtx.MissingKey {
		if missing != "" {
			missing += ","
		}
		missing += "market_key_input"
	}
	fn(DecisionRecord{
		Day:         cntime.DayCompactOf(cntime.Now()),
		At:          cntime.Now(),
		Code:        code,
		Strategy:    poolKey,
		Stage:       stage,
		MarketScale: e.sizingCtx.MarketScale,
		PerTradePct: perTradePct,
		Total:       base,
		Cash:        cash,
		Target:      base * targetRatio,
		CurStrat:    curStrat,
		Room:        room,
		// §F-3-E5：三帽剩余额度逐项透传（此前恒 0，DB 与前端都当假读数在展示）。
		IndustryRoom:    rooms.IndustryRoom,
		StockRoom:       rooms.StockRoom,
		ClusterRoom:     rooms.ClusterRoom,
		CappedBy:        cappedBy,
		Reason:          paperBlindSuffix(reason, e.sizingCtx),
		MissingKeyInput: missing,
		Qty:             qty,
		Notional:        float64(qty) * price,
	})
}

// emitSkipDecisionLocked 预算入口就失败（池权益/价格不可得、池现金不足）时的精简快照。
// 这三条早退发生在单笔占比算出之前，所以只带池权益/池现金与原因；其余字段留 0，
// 由 MissingKeyInput 说明"不是算出来 0"（前端 B5 对缺项渲染 —）。
func (e *Engine) emitSkipDecisionLocked(poolKey, code, reason string, base, cash float64) {
	// 早退发生在 ordbudget.Compute 之前，三帽读数尚不可得 ⇒ 传零值 Result，
	// 由 MissingKeyInput 说明"不是算出来 0"（前端对缺项渲染 —）。
	e.emitDecisionLocked(poolKey, code, 0, 0, base, cash, 0, 0, 0, "", "skipped", reason, 0, ordbudget.Result{})
}

// paperSizingCtx engine 每轮注入的定权上下文（见 Engine.sizingCtx）。
type paperSizingCtx struct {
	MarketScale      float64 // 有效市场缩放（目标仓位派生）；0=未注入
	MarketFactor     float64 // 纯市场因子（不含 riskBudgetCap/账户回撤）；T 消费
	AccountScale     float64 // 账户回撤 cap 独立读数（0=缺数/关闭/弃权；仅展示）
	TargetMultiplier float64 // 侧策略战略目标乘子；T 额度不消费
	// PerTradeLo/PerTradeHi 单笔占比的动态区间（§B0：owner 2026-10-27 定 10%~30%）。
	// 生效值 = signalctl.PerTradePctOf(k, lo, hi)，k = 信号上带下来的 BuyScale（= MS×SS）。
	// 为什么纸面也要这条：两本账的单笔口径必须同源，否则纸面按 10%×MS×SS、实盘按 23%~26%，
	// 同一条信号在两本账里买到差 3 倍的金额——纸面读数就无法用来解释实盘（§11.3 的"两套口径"禁忌）。
	PerTradeLo float64
	PerTradeHi float64
	// FlowBlend §FLOW-BLEND 后置金额乘子（0.80~1.20，0=未注入按中性1.0）。
	// 与实盘 Decision.FlowBlend 同源注入，保证两本账的单笔金额一致（否则纸面无法解释实盘）。
	FlowBlend float64
	// LastK 最近一笔信号带下来的合成因子 k（只服务展示面：面板要回显"这一轮实际按多少买"）。
	// 0 = 还没见过任何带缩放的信号，展示面按中性 k=1.0 算并标注"最近一笔"。
	LastK      float64
	Ceiling    float64 // 目标仓位天花板（默认 1.00）
	MissingKey bool    // 关键市场读数缺失（目标封顶半仓、日内 T 关闭）
	// MissingDims §INDEX-BLIND：缺的是哪几维（机读码，由 SetSizingContext 同批注入）。
	// 与 MissingKey 同组：只带 bool 就回到「知道封顶了、不知道查谁」。
	MissingDims []string
	// Injected §F-3（方案甲，2026-11-01）：engine 本轮**是否真的注入过**。
	// 为什么需要它：MarketScale 的零值与"注入了一个 0"在纸面这一侧长得一模一样，
	// 而两者含义相反——前者是"引擎没喂"（不该收紧，也不该让用户以为有仓位上限），
	// 后者是"市场读数确实是 0"。不区分就无法在 /api/signals/decisions 里说清楚。
	// English: whether the engine actually injected this round. A zero MarketScale from "never
	// injected" and a genuine zero reading must not be reported as the same thing.
	Injected bool
}

// perTradeBandOf 归一单笔占比区间的两端（纸面唯一实现点，下单路径与展示面共用）。
//
// 归一规则与实盘 dynamicBuyQty 逐字同参：`lo<=0 || lo>1 → 0.10`、`hi<=0 → 0.30`。
// 为什么 >1 回落 0.10 而不是钳到 0.50：把"10%"写成"10"是手滑，按 0.50 执行等于把一次手滑
// 放大成"单笔半个账户"——资金参数的手滑必须往**小**的方向兜，这与 PerTradePctOf 内部的
// 硬夹（≤0.50）分工不同：那个夹是防上游算出离谱值，这里的回落是防人填错。
// hi<lo 时抬 hi 到 lo（区间反了不把单笔缩成 0，与 PerTradePctOf 同向）。
// English: normalizes the per-trade band exactly like the live path; a typo'd lo (>1) falls back
// to 0.10 rather than the 0.50 hard clamp, because a funds typo must fail small.
func perTradeBandOf(ctx paperSizingCtx) (lo, hi float64) {
	lo, hi = ctx.PerTradeLo, ctx.PerTradeHi
	if lo <= 0 || lo > 1 {
		lo = 0.10
	}
	if hi <= 0 {
		hi = 0.30
	}
	if hi > 1 {
		hi = 0.50 // 硬边界：单笔不过半仓（与 PerTradePctOf 的夹取同值）
	}
	if hi < lo {
		hi = lo
	}
	return lo, hi
}

// SetSizingContext 注入本轮定权上下文（engine 的纸面通道每轮调用）。
// 刻意不持久化：它描述的是"这一轮的市场"，不是"用户的配置"。
// lo/hi 是单笔占比的动态区间；传 0 表示该端缺失，由 perTradeBandOf 回落到出厂值（10% / 30%）。
//
// missingDims §INDEX-BLIND（2026-11-02）新增末位参数：**为什么改签名而不是加一个可选 setter**——
// 保留旧签名再补一个 SetSizingDims 会留下"漏调第二个赞默无息"的形状（本批的靶子恰恰是
// "缺了一项没人知道"）；而可变参数（...[]string）同样允许漏传。加一个必传参数会逼所有调用点
// 当场表态，包括测试——这是唯一能防漏的形态。missingKey 仍保留：它同时驱动"是否收紧额度"，
// 语义与"清单为空"并不总是一致（比如注入了但 dims 没算出来时不许悄悄放宽）。
// English: dims is a mandatory trailing parameter — an optional setter or variadic would both
// allow a silent miss, which is exactly the failure class this batch is closing.
func (e *Engine) SetSizingContext(ms, perTradeLo, perTradeHi, ceiling float64, missingKey bool, missingDims []string, flowBlend, targetMultiplier float64) {
	e.mu.Lock()
	e.sizingCtx = paperSizingCtx{MarketScale: ms, TargetMultiplier: targetMultiplier,
		PerTradeLo: perTradeLo, PerTradeHi: perTradeHi,
		Ceiling: ceiling, MissingKey: missingKey, MissingDims: append([]string(nil), missingDims...),
		FlowBlend: flowBlend, Injected: true}
	e.mu.Unlock()
}

// SetMarketReadings §MARKET-SCALE-ACCOUNT-CAP 注入纯市场因子与账户回撤读数（供纸面读数区分三层）。
// 与 SetSizingContext 分两步：战略目标仍吃有效 MarketScale，T/读面单独见 MarketFactor/AccountScale。
func (e *Engine) SetMarketReadings(marketFactor, accountScale float64) {
	e.mu.Lock()
	e.sizingCtx.MarketFactor = marketFactor
	e.sizingCtx.AccountScale = accountScale
	e.mu.Unlock()
}

// PositionPoolAndMark 返回该持仓的战法池键与当前估值价（供 T 的"转战略/回补"走战略预算通道）。
// 池键直接用 StrategyType：poolEquityLocked 就是按它归池的，另造一套映射必然漂移。
func (e *Engine) PositionPoolAndMark(code string) (poolKey string, price float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.positions[code]
	if p == nil {
		return "", 0
	}
	return p.StrategyType, e.markPriceLocked(p)
}

// StrategicBuyRoom 战略闸门在模拟盘的读数：这只票此刻还能按战略口径买多少股（0＝没有空间）。
// 做 T 的两处都要走它（§8.5.3）：正 T 转战略加仓、反 T 尾盘回补——"转战略"不是一次改状态，
// 而是一次真实的战略下单提案，必须吃同一套单笔/目标/行业单票帽。
// English: the strategic room a T leg may consume; conversion is a real order proposal, never a
// status flip that sidesteps the caps.
func (e *Engine) StrategicBuyRoom(poolKey, code string, price float64) (int, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, be := e.dynamicPaperQtyLocked(poolKey, code, price, 1.0, 0)
	if be != nil {
		// §F-4：调用方只要原因串，结构化信息在此收窄（本函数签名保持 (int, string) 不变）。
		return q, be.Reason
	}
	return q, ""
}

// maxOrderAmountErrLocked §F-4（2026-11-01）单笔委托金额绝对帽：与实盘
// risk.checkMaxOrderAmount 同阈值、同语义（超帽即拒），阈值 ≤0 视为未启用（放行一切）。
//
// 位置很关键：必须在**滑点上浮之后、扣款之前**调用。滑点前判，会让"价格刚好卡在帽下"的单
// 在滑点后实际超帽成交（纸面比实盘多成交一笔）；扣款后判则已经改过池现金与持仓，拒单只能
// 留下一本已经被污染的账。
//
// 为什么是拒单而不是减额：纸面账本的意义是"实盘能做成什么样"。实盘这道帽是硬拒，纸面若减额，
// 同一笔单在纸面有仓、在实盘被拒——两个账本连"有没有这个持仓"都不一致，比金额差更难解释。
// 纸面其余预算帽（行业/单票/目标/簇）之所以减额，是因为它们在实盘侧也是预算层减额；
// 只有这道是实盘闸门层的硬拒，口径必须跟着它。
// English: the absolute per-order notional cap — same threshold and semantics as the live risk
// gate (reject, not shrink). Runs after the slippage uplift and before any cash/position mutation,
// so a rejection can never leave a half-written book.
func (e *Engine) maxOrderAmountErrLocked(qty int, price, cash float64) error {
	cap := e.cfg.MaxOrderAmount
	if cap <= 0 || qty <= 0 || price <= 0 {
		return nil
	}
	amt := float64(qty) * price
	if amt <= cap {
		return nil
	}
	// 帽内最多能买多少股一并算出来：只报"超限 120000 > 帽 20000"等于让用户自己试错，
	// 而"帽内最多 1800 股"是可执行的下一步（§F-4 的可执行错误口径）。
	maxQty := int(cap/price/100) * 100
	log.Printf("[paper] §F-4 单笔金额绝对帽拒绝 %d股×%.2f=%.0f > 帽 %.0f（帽内最多 %d 股）",
		qty, price, amt, cap, maxQty)
	return &BudgetError{
		Reason: fmt.Sprintf("成交额 %.2f 元 > 绝对帽 %.2f 元（%d股 × %.2f元；帽内最多 %d 股）",
			amt, cap, qty, price, maxQty),
		CappedBy:   "max_order_amount",
		Budget:     cap,
		OneLotCost: price * 100,
		Price:      price,
		Cash:       cash,
		Prefix:     "单笔金额超限",
	}
}

// fillLocked 按给定价格撮合一笔买入（调用方须持锁）。返回错误信息。
// poolKey 为该笔买入所属的战法资金池（""=其他/手动池）；扣款只扣对应池预算，池与池互不侵占。
// qty > 0 为显式手数（手动买入/加仓，超出池内资金直接失败）；
// qty <= 0 时按 FixedAmount 自动算整手，现金不足按池内剩余现金缩减到整手（不足一手跳过）。
// English: fills a buy at the given price (caller must hold the lock); returns an error on failure.
// poolKey is the strategy cash pool this buy debits ("" = the other/manual pool); pools never invade
// each other. qty > 0 is an explicit lot count (manual buy/add, fails when exceeding the pool balance);
// qty <= 0 auto-sizes to FixedAmount in whole lots, shrinking to the largest affordable lot on a
// shortfall (skipping below one lot).
func (e *Engine) fillLocked(poolKey, code, name, strategy string, signalPrice float64, signalAt, now time.Time, price float64, qty int, reason string, confidence, sizeScale float64, manual bool, marketVWAP float64) error {
	return e.fillLockedWithStyle(poolKey, code, name, strategy, signalPrice, signalAt, now, price, qty, reason, confidence, sizeScale, manual, marketVWAP, 0)
}

// fillLockedWithStyle 把逐票 SideWeight 透传到动态预算；旧 fillLocked 包装保持手动/T/旧测试零改动。
func (e *Engine) fillLockedWithStyle(poolKey, code, name, strategy string, signalPrice float64, signalAt, now time.Time, price float64, qty int, reason string, confidence, sizeScale float64, manual bool, marketVWAP float64, sideWeight float64) error {
	if !e.sidePolicy.Enabled {
		sideWeight = 0 // disabled 时忽略信号可能携带的旧瞬态权重
	}
	// 每池持仓上限（与全局上限解耦，可自定义）：该池新开仓达到池上限即拒绝。
	// 池上限 0 = 该池不单独设限；加仓（已持仓）不在此路径（走 addToPositionLocked）。
	// English: per-pool position cap (decoupled from the global cap, customizable) — a new open in this
	// pool is rejected once the pool reaches its cap. 0 = no per-pool limit; add-ons (already held) don't
	// pass through here (they use addToPositionLocked).
	// §DYN-SIZE-v3：dynamic 模式下持仓数量上限退场，仓位由 35% 额度/现金决定。
	if !e.dynamicBudgetOn() {
		if poolMax := e.poolMaxPos[poolKey]; poolMax > 0 && e.poolPositionCountLocked(poolKey) >= poolMax {
			return errMaxPos
		}
	}
	// §分仓纪律引擎·预检查（不需要cost）：日限次数+冷却+评分门槛。
	// §R7 MinScore 真正生效：confidence 由信号传入；manual=true（手动买入/加仓）= 用户自主决策放行。
	if reason := e.checkPoolDisciplinePre(poolKey, confidence, manual); reason != "" {
		log.Printf("[paper] 分仓纪律拒绝 %s→%s: %s", strategy, code, reason)
		return errPoolDiscipline
	}
	// §R1.4 再入场冷却（接线生效，此前 reEntryTracker 为死代码）：清仓后冷却期内禁止同票再买入。
	// 逻辑来自 paper_r12.go；参数取配置 ReentryCooldownMin（0=不限制，兼容旧行为）。
	// 手动买入与自动撮合均经 fillLocked，故两者均受此闸门约束。
	if e.reEntry != nil && e.cfg.ReentryCooldownMin > 0 {
		if !e.reEntry.canReEnter(code, e.cfg.ReentryCooldownMin, now) {
			elapsed := now.Sub(e.reEntry.lastCloseAt(code)).Minutes()
			log.Printf("[paper] 再入场冷却拒绝 %s(%s): 清仓后 %.0f/%.0f 分钟内禁止回买",
				code, name, elapsed, float64(e.cfg.ReentryCooldownMin))
			return fmt.Errorf("再入场冷却中(%.0f/%.0f分钟)", elapsed, float64(e.cfg.ReentryCooldownMin))
		}
	}
	// §DYN-SIZE-v3：dynamic 模式忽略固定金额，统一走池权益×缩放；legacy 保持旧路径。
	// §F-4（2026-11-01）：**显式股数不再是"忽略"而是"上限"**——手动通道把它传进预算层参与取小
	// （只压不抬），自动通道传 0。此前 dynamic 下整段丢掉，100 股会被放大成池权益 35% 那么多股。
	explicitQty := qty > 0 && !e.dynamicBudgetOn()
	if e.dynamicBudgetOn() {
		maxQty := 0
		if manual && qty > 0 {
			maxQty = qty
		}
		q, berr := e.dynamicPaperQtyStyleLocked(poolKey, code, price, sizeScale, maxQty, sideWeight)
		if q <= 0 {
			// §F-4：把结构化拒绝原样往上抛（不再包成一句话），由 server 展开成 {error, detail}。
			if berr == nil {
				berr = &BudgetError{Reason: "动态预算不足"}
			}
			return berr
		}
		qty = q
	} else if !explicitQty {
		// §Phase4 IR 动态仓位：自动买入金额按该池参考 IR 缩放（高 IR 加大单笔预算、低 IR 缩仓）。
		// English: Phase-4 IR-scaled sizing — the auto amount scales by the pool's reference IR
		// (higher IR → larger per-trade budget, lower IR → smaller).
		amount := e.cfg.FixedAmount * e.applyPoolIRLocked(poolKey)
		// §DYN-SIZE 动态仓位缩放（signal.SizeScale，由信号控制器裁定后写回；0/1.0=不缩放）：
		// 与 live 通道同源同值（方案 §5「通道一致」测试锁）。缩后仍走下方整手/现金降档。
		// English: §DYN-SIZE buy scale written back by the signal controller (0/1.0 = no scaling),
		// same value as the live leg; the lot/cash degradation below still applies afterwards.
		if sizeScale > 0 && sizeScale != 1.0 {
			amount *= sizeScale
		}
		amount *= signalctl.CombineSideWeight(1, sideWeight)
		qty = int(amount/price/100) * 100
	}
	if qty <= 0 {
		return errLotTooSmall // 一手都买不起（不足 A 股一手）
	}
	// §R0.5 滑点模型：SlippageBps > 0 时买入价上浮；0 = 不启用（兼容既有测试/用户）
	if e.cfg.SlippageBps > 0 {
		price = price * (1 + e.cfg.SlippageBps/10000.0)
	}

	// §F-4 单笔金额绝对帽：必须在滑点上浮之后、扣款之前判（见 maxOrderAmountErrLocked 的注释）。
	// 自动通道同样过这道帽——实盘闸门对自动单也是双向硬拒（§AUDIT-PM 2026-09-15 定位）。
	if err := e.maxOrderAmountErrLocked(qty, price, e.pools[poolKey]); err != nil {
		return err
	}

	cost := float64(qty) * price
	// §R1 手续费入账（修复：此前 fee 算完即丢，佣金从未扣减现金）：买入总支出=本金+佣金，
	// 池扣款与持仓成本均按含费口径。English: the buy fee is now actually debited — total outlay =
	// principal + commission; pool debit and position cost are fee-inclusive.
	fee := e.buyFeeLocked(cost)

	// §分仓纪律引擎·预算检查（需要cost）：日内花费不超池资金配比（按本金口径计数）。
	// §DYN-SIZE-v3：dynamic 模式下每日预算退场，预算只由池权益×缩放与现金决定。
	if !e.dynamicBudgetOn() {
		if reason := e.checkPoolBudget(poolKey, cost); reason != "" {
			log.Printf("[paper] 分仓预算拒绝 %s→%s: %s", strategy, code, reason)
			return errPoolDiscipline
		}
	}
	// §C1 行业/概念敞口：在最终股数/金额确定后、扣款前检查；纸面与实盘同口径。
	if ok, why := e.checkSectorExposureLocked(code, cost); !ok {
		log.Printf("[paper] §C1 行业敞口拒绝 %s(%s): %s", code, name, why)
		return fmt.Errorf("%s", why)
	}
	if ok, why := e.checkConceptExposureLocked(code, cost); !ok {
		log.Printf("[paper] §C1-V2 概念敞口拒绝 %s(%s): %s", code, name, why)
		return fmt.Errorf("%s", why)
	}
	pool := e.pools[poolKey]
	if cost+fee > pool {
		if explicitQty {
			return errCash // 手动指定手数超出池内资金（含费），不静默缩减
		}
		// 自动金额现金不足：按池内剩余现金（预留佣金）缩减到整手；缩减后仍买不起一手则跳过
		// §修复 P2#20：预留费须同时覆盖最低佣金——旧实现只按费率预留（pool/(1+rate)），
		// MinCommission（默认5元）按成交额封底、小额单实际费用更高，缩减后 cost+fee 仍可
		// 超出 pool，导致池现金变负（分仓账面被穿透）。
		// English: P2#20 — the fee headroom must also cover the minimum commission. The old shrink
		// reserved only the rate-based fee (pool/(1+rate)); MinCommission (5元 default) floors the fee
		// for small lots so an over-small pool could still end up with cost+fee > pool — cash goes negative.
		avail := pool
		if e.cfg.CommissionRate > 0 && e.cfg.CommissionRate < 1 {
			avail = pool / (1 + e.cfg.CommissionRate)
		}
		if e.cfg.MinCommission > 0 && pool-e.cfg.MinCommission < avail {
			avail = pool - e.cfg.MinCommission // 最低佣金封底预留（买不起一手以下再降）
		}
		qty = int(avail/price/100) * 100
		if qty <= 0 {
			return errCash
		}
		cost = float64(qty) * price
		fee = e.buyFeeLocked(cost)
		if cost+fee > pool {
			return errCash // 收尾守卫：整手缩到最小后仍不够含费支出 → 放弃（绝不透支池现金）
		}
	}
	e.pools[poolKey] = pool - cost - fee
	e.cash -= cost + fee
	e.hasFilled = true             // §反馈修复：首笔成交起才开始记净值曲线
	e.recordPoolBuy(poolKey, cost) // §分仓纪律：记录买入事件（冷却/日限/预算计数）
	// 买入后计数：累计买入成本计入本池（卖出不减，收益仍记该池）。按本金口径（不含费）。
	// English: counted after buy — the buy principal accumulates to the pool (never reduced on sells,
	// so P&L stays attributed to the pool).
	if e.poolPerf[poolKey] == nil {
		e.poolPerf[poolKey] = &PoolPerf{}
	}
	e.poolPerf[poolKey].Cost += cost
	totalCost := cost + fee
	// §ANCHOR-T1（owner 2026-11-19）：清仓当天再买回来，锚点沿用当天第一次建仓的那个价。
	// 持仓对象上"没有持仓"不等于"没有首买锚点"——簿里按交易日记着它，跨日才允许重新冻结。
	anchorPrice, anchorSource, anchorAt := e.openAnchorLocked(code, totalCost/float64(qty), anchorSourceFirstLot, now)
	e.positions[code] = &Position{
		Code:         code,
		Name:         name,
		Strategy:     strategy,
		StrategyType: poolKey,
		Qty:          qty,
		CostPrice:    totalCost / float64(qty),
		Cost:         totalCost,
		SignalPrice:  signalPrice,
		SignalAt:     signalAt,
		FilledAt:     now,
		Mark:         price,
		// §ANCHOR-FIRST 建仓即冻结的锚点：与当刻 CostPrice 同值（含费），此后没有任何路径改写它。
		// §ANCHOR-T1：取值来自锚点簿——当天清仓后再买回来时这里会拿回当天第一次建仓的价。
		AnchorPrice:  anchorPrice,
		AnchorSource: anchorSource, // §DYN-T 建仓即首买价，来源可证（回填只处理 AnchorPrice=0 的存量行）
		AnchorAt:     anchorAt,
		// §T1-PARTIAL 建仓即建层账：一笔建仓 = 一批，含费每股成本与锚点同源。
		Lots: []PositionLot{{Qty: qty, Price: totalCost / float64(qty), FilledAt: now}},
		// §C2 VWAP 偏差：只在采集到时计算；缺失保持 0。
		MarketVWAP:     marketVWAP,
		VWAPPremiumPct: vwapPremiumPct(price, marketVWAP),
	}
	latency := int64(0)
	if !signalAt.IsZero() {
		latency = int64(now.Sub(signalAt).Seconds())
		if latency < 0 {
			latency = 0
		}
	}
	e.trades = append(e.trades, Trade{
		Code:           code,
		Name:           name,
		Strategy:       strategy,
		StrategyType:   poolKey,
		Side:           "buy",
		Price:          price,
		SignalPrice:    signalPrice,
		Qty:            qty,
		Amount:         cost,
		Time:           now,
		LatencySec:     latency,
		Fee:            fee,
		Reason:         reason,
		MarketVWAP:     marketVWAP,
		VWAPPremiumPct: vwapPremiumPct(price, marketVWAP),
	})
	log.Printf("[paper] 模拟买入 %s(%s) %d股 @%.2f 信号价%.2f 延迟%ds 费%.2f",
		code, name, qty, price, signalPrice, latency, fee)
	return nil
}

// Buy 手动按实时价买入一只股票（前端信号页/持仓页"模拟买入"按钮触发，固定金额整手）。
// 与自动撮合共用 fillLocked：同一持仓去重/仓位上限/现金约束；手动买入归"其他池"。
// English: manually buys one stock at the live price (frontend/APK signal-page or positions-page "paper
// buy" button; fixed-amount whole lots). Shares fillLocked with auto-fill: dedupe / position cap / cash
// checks; manual buys debit the "other" pool.
func (e *Engine) Buy(code, name, strategy string, signalPrice float64, quotes map[string]*data.StockInfo) error {
	return e.BuyInPool(code, name, strategy, "", signalPrice, quotes)
}

// BuyInPool 手动买入的池感知版本（§用户要求：信号页模拟买入归入信号原战法池，
// 只有纯手动/无归属才落"其他池"）。poolKey 为空 = 其他池（旧行为）。
// poolKey 指向不存在的池时回退其他池（避免现金无归处），并在日志注明。
// English: pool-aware manual buy; empty poolKey = the "other" pool (legacy behavior).
// A nonexistent target pool falls back to the other pool with a log note.
func (e *Engine) BuyInPool(code, name, strategy, poolKey string, signalPrice float64, quotes map[string]*data.StockInfo) error {
	// §R0.4 涨跌停拒成交：涨停封板的股票买单拒绝。§R5/R6 修复：改按 code 直接取键
	// （此前遍历比对 q.Code==code，调用方未填 Code 字段时守卫静默失效）+ 分板块幅度。
	// §DRAGON-UPSTOP-FIX：有行情时按板块板宽判封板（ST 与同板块普通股同档）；
	// 仅板宽异常（lp<=0）时防御性 fail-closed 拒买。
	if q := quotes[code]; q != nil {
		lp := LimitUpPct(code, name)
		if lp <= 0 {
			log.Printf("[paper] 板宽不可得拒买 %s(%s)——板宽参数异常", code, name)
			return fmt.Errorf("板宽不可得，拒买")
		}
		if q.ChangePct >= lp {
			log.Printf("[paper] 涨停拒买 %s(%.1f%%)", code, q.ChangePct)
			return fmt.Errorf("涨停封板无法买入")
		}
	}
	if !e.cfg.Enabled {
		return errDisabled
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// 持有/达最大仓位即拒绝，再按 quote 实时价成交。
	// §DYN-SIZE-v3：dynamic 模式下已持仓走动态加仓（数量按剩余 35% 额度与现金重算）。
	p, held := e.positions[code]
	if held && !e.dynamicBudgetOn() {
		return errHeld
	}
	if !e.dynamicBudgetOn() && e.cfg.MaxPositions > 0 && len(e.positions) >= e.cfg.MaxPositions {
		return errMaxPos
	}
	// 持有股票种类数硬上限：新开仓（未持有）时才拦，加仓路径已在上面 return。
	if !held && e.atDistinctStockCapLocked() {
		return errMaxDistinct
	}
	var price float64
	if q, ok := quotes[code]; ok && q != nil && q.Price > 0 {
		price = q.Price
	} else {
		return errNoQuote
	}
	if held {
		q, berr := e.dynamicPaperQtyLocked(p.StrategyType, code, price, 1.0, 0)
		if q <= 0 {
			// §F-4：结构化拒绝原样上抛；落库原因用 Error()（已含"动态仓位:"前缀与差额说明）。
			if berr == nil {
				berr = &BudgetError{Reason: "动态预算不足"}
			}
			e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: p.StrategyType, Side: "buy",
				Kind: "手动加仓", SignalPrice: signalPrice, Status: "rejected", Reason: berr.Error()})
			return berr
		}
		if err := e.addToPositionLocked(p, code, name, strategy, signalPrice, price, q, "手动模拟加仓(动态仓位)"); err != nil {
			e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: p.StrategyType, Side: "buy",
				Kind: "手动加仓", SignalPrice: signalPrice, Status: "rejected", Reason: fmt.Sprintf("%v", err)})
			return err
		}
		// B5：非 T 加仓镜像（显式调用点；T 腿走 addToPositionLocked 的另一条调用路径，不在这里）。
		e.tShadowMirrorBuyLocked(code, e.applyBuyPriceLocked(price), q, time.Now())
		e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: p.StrategyType, Side: "buy",
			Kind: "手动加仓", SignalPrice: signalPrice, Price: price, Qty: q, Status: "filled", Reason: "动态仓位加仓"})
		e.mirrorOpenLocked(p)
		e.persist()
		return nil
	}
	if _, ok := e.pools[poolKey]; !ok {
		// §健壮性：未知池 key 不再静默回退「其他池」——静默回退会让资金被悄悄计入错误池，
		// 既污染该池累计表现，又可能挤占其他池预算。改为显式报错，让上层（前端/调用方）可知。
		if poolKey != "" {
			log.Printf("[paper] 手动买入拒绝 %s(%s): 目标池 %s 不存在", code, name, poolKey)
			return fmt.Errorf("目标战法池 %s 不存在，无法买入（请先确认分池配置）", poolKey)
		}
		poolKey = ""
	}
	reason := "手动模拟买入"
	if poolKey != "" {
		reason = "手动模拟买入(归" + poolKey + ")"
	}
	qVWAP, _ := data.VWAPOf(quotes[code])
	if err := e.fillLocked(poolKey, code, name, strategy, signalPrice, time.Now(), time.Now(), price, 0, reason, 1.0, 0, true, qVWAP); err != nil {
		e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: poolKey, Side: "buy",
			Kind: "手动买入", SignalPrice: signalPrice, Status: "rejected", Reason: fmt.Sprintf("%v", err)})
		return err
	}
	e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: poolKey, Side: "buy",
		Kind: "手动买入", SignalPrice: signalPrice, Price: price, Qty: e.positions[code].Qty,
		Status: "filled", Reason: reason})
	// B5：手动买入同样是非 T 成交，影子账必须逐笔对齐（否则对照的前提当场不成立）。
	e.tShadowMirrorBuyLocked(code, e.applyBuyPriceLocked(price), e.positions[code].Qty, time.Now())
	e.mirrorOpenLocked(e.positions[code]) // 手动买入同样镜像开仓（两本账合一）
	e.persist()
	return nil
}

// BuyEx 手动按指定价格与数量买入一只股票（普通用户模拟盘：输入买入价+买入数量，静态记账）。
// price > 0 时按用户输入价成交（不依赖行情）；price = 0 时回退实时价。
// qty 单位=股数（§FIX-1(20260919) 口径收敛：A 股 1 手=100 股，手数→股数换算在调用方/HTTP 前端完成，
// 引擎一律按股记账；<=0 拒绝）。手动买入归"其他池"，不挤占战法池。
// 已持仓时自动合并为加仓（加权平均成本，追加买入记录）。
// English: manually buys a stock at an explicit price and share count (normal users' paper book: the
// buyer types the price and quantity; static bookkeeping). A price > 0 fills at the typed price (no
// quote needed); price = 0 falls back to the live quote. qty is in SHARES (1 lot = 100 shares; the
// lots→shares conversion is the caller's job, §FIX-1 20260919; <=0 rejected).
// Manual buys debit the "other" pool and never crowd a strategy pool. An already-held code merges as an
// add-on (quantity added, cost averaged, extra fill appended).
func (e *Engine) BuyEx(code, name, strategy string, signalPrice, price float64, qty int, quotes map[string]*data.StockInfo) error {
	return e.BuyExInPool(code, name, strategy, "", signalPrice, price, qty, quotes)
}

// BuyExInPool BuyEx 的池感知版本（§用户要求：信号页模拟买入归入信号原战法池）。
// poolKey 为空 = 其他池（纯手动旧行为）；指向不存在的池回退其他池并记日志。
func (e *Engine) BuyExInPool(code, name, strategy, poolKey string, signalPrice, price float64, qty int, quotes map[string]*data.StockInfo) error {
	// §R5 修复：BuyEx 此前完全无涨停检查，可用任意价格买入封板股（与自动/手动口径不一致）。
	// 行情快照可用时按 §R6 分板块幅度守卫；纯手输价（无行情）不拦——用户可能补记一笔真实世界的委托。
	// §DRAGON-UPSTOP-FIX：板宽按板块前缀（ST 与同板块普通股同档）；仅 lp<=0 异常时防御性拒买。
	if q := quotes[code]; q != nil {
		lp := LimitUpPct(code, name)
		if lp <= 0 {
			log.Printf("[paper] 板宽不可得拒买(手输价) %s(%s)——板宽参数异常", code, name)
			return fmt.Errorf("板宽不可得，拒买")
		}
		if q.ChangePct >= lp {
			log.Printf("[paper] 涨停拒买(手输价) %s(%.1f%%)", code, q.ChangePct)
			return fmt.Errorf("涨停封板无法买入")
		}
	}
	if !e.cfg.Enabled {
		return errDisabled
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// §F-4（2026-11-01）修：价格解析必须提到"已持仓"分支**之前**。
	// 旧顺序是先 addToPositionLocked(p, ..., price=0, ...) 再回退实时价 ⇒ 手输价模式（price=0）
	// 下的手动加仓按 **0 元成本**入账：持仓股数加了、成本没加，均价被凭空稀释（实测 200 股@10
	// 加 300 股后均价变 4.00），净值曲线与盈亏全部失真，且没有任何报错。
	// English: price resolution moved before the held-position branch — a typed-price add-on
	// (price=0) used to be booked at zero cost, diluting the average price with no error at all.
	if qty <= 0 {
		return errLotTooSmall
	}
	if price <= 0 {
		if q, ok := quotes[code]; ok && q != nil && q.Price > 0 {
			price = q.Price
		} else {
			return errNoQuote
		}
	}
	// 已持有则加仓；满仓/手数非法/无价时拒绝，价格缺省取 quote 实时价。
	if p, held := e.positions[code]; held {
		if err := e.addToPositionLocked(p, code, name, strategy, signalPrice, price, qty, "手动模拟加仓"); err != nil {
			return err
		}
		e.tShadowMirrorBuyLocked(code, e.applyBuyPriceLocked(price), qty, time.Now())
		return nil
	}
	if !e.dynamicBudgetOn() && e.cfg.MaxPositions > 0 && len(e.positions) >= e.cfg.MaxPositions {
		return errMaxPos
	}
	// 持有股票种类数硬上限：此分支已确认未持有（held 时在上方提前 return）。
	if e.atDistinctStockCapLocked() {
		return errMaxDistinct
	}
	if _, ok := e.pools[poolKey]; !ok {
		// §健壮性：未知池 key 显式报错（同 BuyInPool），不静默回退其他池。
		if poolKey != "" {
			log.Printf("[paper] 手动买入(手输价)拒绝 %s(%s): 目标池 %s 不存在", code, name, poolKey)
			return fmt.Errorf("目标战法池 %s 不存在，无法买入（请先确认分池配置）", poolKey)
		}
		poolKey = ""
	}
	reason := "手动模拟买入"
	if poolKey != "" {
		reason = "手动模拟买入(归" + poolKey + ")"
	}
	qVWAP, _ := data.VWAPOf(quotes[code])
	if err := e.fillLocked(poolKey, code, name, strategy, signalPrice, time.Now(), time.Now(), price, qty, reason, 1.0, 0, true, qVWAP); err != nil {
		e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: poolKey, Side: "buy",
			Kind: "手动买入", SignalPrice: signalPrice, Status: "rejected", Reason: fmt.Sprintf("%v", err)})
		return err
	}
	e.recordOrderLocked(Order{Code: code, Name: name, Strategy: strategy, StrategyType: poolKey, Side: "buy",
		Kind: "手动买入", SignalPrice: signalPrice, Price: price, Qty: e.positions[code].Qty,
		Status: "filled", Reason: reason})
	// B5：手动买入同样是非 T 成交，影子账必须逐笔对齐（否则对照的前提当场不成立）。
	e.tShadowMirrorBuyLocked(code, e.applyBuyPriceLocked(price), e.positions[code].Qty, time.Now())
	e.mirrorOpenLocked(e.positions[code]) // 手动买入同样镜像开仓（两本账合一）
	e.persist()
	return nil
}

// autoAddToPositionLocked 只供侧策略放行的自动 add；手动 Buy/BuyEx 仍走原入口，不擅自动。
func (e *Engine) autoAddToPositionLocked(p *Position, s *combat_agent.Signal, price float64, now time.Time) (int, error) {
	qty := 0
	if e.dynamicBudgetOn() {
		var berr *BudgetError
		qty, berr = e.dynamicPaperQtyStyleLocked(p.StrategyType, s.Code, price, s.SizeScale, 0, s.SideWeight)
		if berr != nil {
			return 0, berr
		}
	} else {
		amount := e.cfg.FixedAmount * e.applyPoolIRLocked(p.StrategyType)
		if s.SizeScale > 0 && s.SizeScale != 1.0 {
			amount *= s.SizeScale
		}
		amount *= signalctl.CombineSideWeight(1, s.SideWeight)
		qty = int(amount/price/100) * 100
	}
	if qty <= 0 {
		return 0, errLotTooSmall
	}
	if err := e.addToPositionModeLocked(p, s.Code, s.Name, s.Strategy, s.Price, price, qty, s.Reason, false, s.Confidence, now); err != nil {
		return 0, err
	}
	return qty, nil
}

// addToPositionLocked 已持仓加仓：加权平均成本、追加买入记录、从该持仓所属战法池扣款（须持锁调用）。
// 手动加仓归原持仓池（按持仓记录的 StrategyType；旧数据/空 = 其他池），与买入回池语义一致：
// 加仓成本记入该池累计成本，卖出时收益仍记该池。
// English: adds to an existing position — quantity up, cost averaged, an extra buy fill appended, cash
// debited from the position's own strategy pool (caller must hold the lock). A manual add-on goes to the
// pool the position belongs to (per its recorded StrategyType; empty/legacy = the other pool), matching
// the buy-into-pool semantics: the add-on cost accrues to that pool's cumulative cost, and sale proceeds
// still attribute to it.
func (e *Engine) addToPositionLocked(p *Position, code, name, strategy string, signalPrice, price float64, qty int, reason string) error {
	return e.addToPositionModeLocked(p, code, name, strategy, signalPrice, price, qty, reason, true, 1.0, time.Now())
}

// addToPositionModeLocked 统一手动/自动加仓账务；manual 仅保留手动既有纪律豁免，自动 add 按
// 信号 confidence 与 dynamic 预算纪律执行，不能借手动加仓函数绕过自动链。
func (e *Engine) addToPositionModeLocked(p *Position, code, name, strategy string, signalPrice, price float64, qty int,
	reason string, manual bool, confidence float64, now time.Time) error {
	if qty <= 0 {
		return errLotTooSmall
	}
	// §R8 统一口径：加仓与首买同模型——滑点上浮、佣金(含最低)入账；此前加仓零费用零滑点，
	// 同一票加仓比首买"便宜"，成本口径失真。
	if e.cfg.SlippageBps > 0 {
		price = price * (1 + e.cfg.SlippageBps/10000.0)
	}
	// §F-4 单笔金额绝对帽：加仓与首买同闸。不加这一条，帽可以靠"先买一笔、再加一笔"绕过——
	// 实盘闸门是逐笔判的，加仓同样是独立一笔委托。
	if err := e.maxOrderAmountErrLocked(qty, price, e.pools[p.StrategyType]); err != nil {
		return err
	}
	cost := float64(qty) * price
	fee := e.buyFeeLocked(cost)
	poolKey := p.StrategyType // 加仓归原持仓池
	pool := e.pools[poolKey]
	if cost+fee > pool {
		return errCash
	}
	// §P1-I 分仓纪律一致性：手动加仓与首买、信号买入走同一套纪律——此前 addToPositionLocked
	// 只 recordPoolBuy（记账）却跳过了冷却/日限/预算前置检查，导致同池加仓可绕过纪律闸门。
	// 手动加仓 confidence=1.0，与手动买入一致不受评分门槛约束，但冷却/日限/预算仍生效。
	if reason := e.checkPoolDisciplinePre(poolKey, confidence, manual); reason != "" {
		return fmt.Errorf("%w: %s", errPoolDiscipline, reason)
	}
	if manual || !e.dynamicBudgetOn() {
		if reason := e.checkPoolBudget(poolKey, cost); reason != "" {
			return fmt.Errorf("%w: %s", errPoolDiscipline, reason)
		}
	}
	// §C1 行业/概念敞口：加仓同样增加敞口，必须与首买同闸。
	if ok, why := e.checkSectorExposureLocked(code, cost); !ok {
		log.Printf("[paper] §C1 行业敞口拒绝加仓 %s(%s): %s", code, name, why)
		return fmt.Errorf("%s", why)
	}
	if ok, why := e.checkConceptExposureLocked(code, cost); !ok {
		log.Printf("[paper] §C1-V2 概念敞口拒绝加仓 %s(%s): %s", code, name, why)
		return fmt.Errorf("%s", why)
	}
	e.pools[poolKey] = pool - cost - fee
	e.cash -= cost + fee
	e.hasFilled = true             // §反馈修复：首笔成交起才开始记净值曲线
	e.recordPoolBuy(poolKey, cost) // §分仓纪律：记录买入事件（冷却/日限/预算计数）
	// 加仓成本照记入该池，保证池累计表现不遗漏。
	// English: the add-on cost accrues to the pool so its cumulative performance stays complete.
	if e.poolPerf[poolKey] == nil {
		e.poolPerf[poolKey] = &PoolPerf{}
	}
	e.poolPerf[poolKey].Cost += cost
	// §T1-PARTIAL 加仓先落层账，再改数量/成本——顺序是有意义的：addBuyLot 需要"加仓前"的 p.Qty
	// 给存量持仓补写旧批次（否则层账只覆盖这一笔，可卖量会凭空少掉旧股）。
	// 这一步同时收掉 2.3 的 T+1 漏放：旧实现加仓完全不写时间戳，当日新买的机动仓继承昨日底仓
	// 的 FilledAt 被当成可卖；按批次记日之后，可卖量只认批次自己的日期。
	// English: the lot is appended BEFORE Qty/Cost mutate (the seed path needs the pre-add quantity), and
	// this is exactly what closes the T+1 leak — add-ons used to inherit the base lot's date.
	p.addBuyLot(qty, (cost+fee)/float64(qty), now)
	p.Cost += cost + fee
	p.Qty += qty
	p.CostPrice = p.Cost / float64(p.Qty)
	p.Mark = price
	// §T1-PARTIAL 展示态刷新：加仓之后当日买入的那部分立刻不可卖，账面上要如实标"部分可卖"。
	p.refreshSellStatusLocked(now)
	e.trades = append(e.trades, Trade{
		Code:         code,
		Name:         name,
		Strategy:     strategy,
		StrategyType: poolKey,
		Side:         "buy",
		Price:        price,
		SignalPrice:  signalPrice,
		Qty:          qty,
		Amount:       cost,
		Time:         now,
		Fee:          fee,
		Reason:       reason,
	})
	log.Printf("[paper] 模拟加仓 %s(%s) +%d股 @%.2f 现持%d股 均价%.3f 池=%s", code, name, qty, price, p.Qty, p.CostPrice, strategyPoolLabel(poolKey))
	e.persist()
	return nil
}

// Sell 手动按实时价卖出持仓（清仓）。返回错误信息（无持仓/行情缺失时 err != nil）。
// §T1-PARTIAL（裁决三）：整仓里有一部分当日买不可卖时，**卖掉可卖的那部分**、持仓留着，订单落
// partial；一股都卖不掉才返回 errTPlusOne（与改前逐笔一致，前端仍按 400 提示）。手动路径**不登记
// 残量意图**：人自己下的单不该由引擎第二天早上替他决定卖什么（自动路径才有意图队列）。
// English: manually sells a position at the live price. Ruling #3: when part of the book is T+1-locked,
// the sellable part fills and the order is booked as "partial"; only a fully-locked position errors (so the
// HTTP layer still returns 400). Manual sells deliberately do NOT register a residual intent — the engine
// must not decide on a human's behalf what to sell tomorrow morning.
func (e *Engine) Sell(code string, quotes map[string]*data.StockInfo) error {
	if !e.cfg.Enabled {
		return errDisabled
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p, held := e.positions[code]
	if !held {
		return errNotHeld
	}
	var price float64
	if q, ok := quotes[code]; ok && q != nil && q.Price > 0 {
		price = q.Price
	} else {
		return errNoQuote
	}
	want := p.Qty
	sold, err := e.sellPositionLocked(p, price, "手动模拟卖出")
	if err == nil {
		status := "filled"
		if sold < want {
			status = "partial" // 残量留在账上，由人次日再卖（手动路径不自动补卖）
		}
		e.recordOrderLocked(Order{Code: code, Name: p.Name, Strategy: p.Strategy, StrategyType: p.StrategyType,
			Side: "sell", Kind: "手动卖出", Price: price, Qty: sold, Status: status, Reason: "手动模拟卖出"})
		// B5：手动卖出也是非 T 成交，影子账逐笔镜像（否则对照前提不成立）。
		e.tShadowMirrorSellLocked(code, e.applySellPriceLocked(price), sold, time.Now())
		e.persist()
	}
	return err
}

// SellEx 手动按指定价格与数量减仓（部分卖出）。qty 单位=股数（§FIX-1(20260919) 口径收敛：手数→股数
// 换算在调用方完成，引擎一律按股记账，同 BuyExInPool/paper_test.go:682）；price > 0 用输入价，
// price = 0 回退实时价。数量 >= 当前持仓时退化为清仓（复用 sellPositionLocked 的减量成交口径）。
// 整手/零股纪律由 HTTP 入口守卫（internal/server/paper.go handlePaperBuy/Sell）负责，引擎不重复校验
// ——引擎测试与自动路径允许任意股数（如减仓 50 股的成本摊销用例）。
// §T1-PARTIAL：请求量超过可卖量时减量成交（返回的持仓保留残量），订单元按**实际成交量**记账；
// 可卖量为 0 时返回 errTPlusOne。同 Sell：手动路径不登记残量意图。
// English: manually trims a position at an explicit price and share count (qty is in SHARES — the
// lots→shares conversion is the caller's job, §FIX-1 20260919); price > 0 uses the typed price,
// price = 0 falls back to the live quote. A qty >= the position degrades to a full close. Ruling #3: a qty
// beyond the sellable amount fills partially and the order books the executed size; zero sellable errors.
// Lot discipline is enforced at the HTTP entry, not here.
func (e *Engine) SellEx(code string, price float64, qty int, quotes map[string]*data.StockInfo) error {
	if !e.cfg.Enabled {
		return errDisabled
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p, held := e.positions[code]
	if !held {
		return errNotHeld
	}
	if qty <= 0 {
		return errLotTooSmall
	}
	if price <= 0 {
		if q, ok := quotes[code]; ok && q != nil && q.Price > 0 {
			price = q.Price
		} else {
			return errNoQuote
		}
	}
	if qty >= p.Qty {
		want := p.Qty
		sold, err := e.sellPositionLocked(p, price, "手动模拟卖出")
		if err == nil {
			status := "filled"
			if sold < want {
				status = "partial"
			}
			e.recordOrderLocked(Order{Code: code, Name: p.Name, Strategy: p.Strategy, StrategyType: p.StrategyType,
				Side: "sell", Kind: "手动卖出", Price: price, Qty: sold, Status: status, Reason: "手动模拟卖出"})
			e.tShadowMirrorSellLocked(code, e.applySellPriceLocked(price), sold, time.Now())
			e.persist()
		}
		return err
	}
	sold, err := e.sellQtyLocked(p, price, qty, "手动模拟减仓")
	if err == nil {
		e.recordOrderLocked(Order{Code: code, Name: p.Name, Strategy: p.Strategy, StrategyType: p.StrategyType,
			Side: "sell", Kind: "手动减仓", Price: price, Qty: sold, Status: "partial", Reason: "手动模拟减仓"})
		e.tShadowMirrorSellLocked(code, e.applySellPriceLocked(price), sold, time.Now())
		e.persist()
	}
	return err
}

// applySellPriceLocked 卖出滑点（价下浮）；返回成交价（须持锁调用）。
func (e *Engine) applySellPriceLocked(price float64) float64 {
	if e.cfg.SlippageBps > 0 {
		return price * (1 - e.cfg.SlippageBps/10000.0)
	}
	return price
}

// applyBuyPriceLocked 买入滑点（价上浮）；返回成交价（须持锁调用）。
// B5 影子镜像要用**与真实成交同一口径**的价格：直接搬 quote 价会让"非 T 成交逐笔相等"假红。
func (e *Engine) applyBuyPriceLocked(price float64) float64 {
	if e.cfg.SlippageBps > 0 {
		return price * (1 + e.cfg.SlippageBps/10000.0)
	}
	return price
}

// sellPositionLocked 退出裁决的执行入口（须持锁调用）：能卖多少就卖多少，不再因为"整仓里有一部分
// 当日买不可卖"而把一笔卖出整单拒掉（§T1-PARTIAL 裁决三，形态上等价于一次正 T 的"买新卖旧"）。
// 返回实际卖出股数；可卖量覆盖全仓时走完整清仓（删持仓 + 生命周期镜像 + 再入场冷却），
// 只卖掉一部分时持仓留着、**不关生命周期、不记冷却**——这两点正是 2.7 里"次日买回/续卖被自家
// 闸门挡掉"的成因，半笔减仓若去调清仓分支就把残量锁死了。
// 可卖量=0 时仍返回 errTPlusOne（与改前"当日整仓不可卖"的留痕形态逐笔一致，调用方按被拒记账）。
// English: the exit-execution entry — sells whatever is sellable instead of rejecting the whole order when
// part of the lot was bought today. A full close deletes the position and fires the mirror/cooldown; a
// partial one keeps the position open with no lifecycle close and no re-entry cooldown (that omission is
// the point: the residual must stay tradable tomorrow). Zero sellable still yields errTPlusOne.
func (e *Engine) sellPositionLocked(p *Position, price float64, reason string) (int, error) {
	now := time.Now()
	sellable := e.sellableQtyLocked(p, now)
	if sellable <= 0 {
		log.Printf("[paper] T+1拦截 %s(%s) 当日买入不可卖", p.Code, p.Name)
		return 0, errTPlusOne
	}
	if sellable >= p.Qty {
		return e.sellAllLocked(p, price, reason)
	}
	sold, err := e.sellQtyLocked(p, price, sellable, reason)
	if err != nil {
		return 0, err
	}
	log.Printf("[paper] §T1-PARTIAL 只卖可卖部分 %s(%s) 卖%d股 残%d股 原因=%s", p.Code, p.Name, sold, p.Qty, reason)
	return sold, nil
}

// sellQtyLocked 按股数部分减仓：回池、结算已实现盈亏、追加卖出记录（须持锁调用）。
// 手动减仓与自动减仓（阶段1.1 卖出信号半仓）共用；不触发清仓镜像（report 账记录保留至整笔平仓）。
// §R3 T+1：一股都卖不掉时拒绝减仓。§T1-PARTIAL（裁决三 W4）：请求量超过可卖量时**减量成交**
// 而不是整单报错，返回值就是真实成交股数，差额由调用方登记残量意图（3.3）。
// §R2 费用：卖出价下浮滑点、佣金(含最低)+印花税从所得中扣除。
// §修复 FIX#3（2026-09-04）：减仓同步摊销 p.Cost（减去已卖股份对应的含费成本）。
// 旧实现只 p.Qty -= qty、成本总额保持初始整笔——清仓 sellAllLocked 再按 net-p.Cost 结算，
// 减掉部分成本被重复扣除，realized/poolPerf.Realized/ReturnPct 全被低估。
// 层账按 FIFO 扣减（只扣可卖批次），成本口径仍走 FIX#3 的均价摊销——本批刻意不让层账变成第二把
// 成本尺子（见 PositionLot 注释）。锚点在任何卖出路径都不改写（§ANCHOR-FIRST 写入冻结）。
// English: trims by share count — pool return, realized P&L, extra sell fill (caller must hold the lock).
// Shared by manual trims, auto trims and residual-exit execution; does NOT fire the close mirror.
// R3: zero sellable rejects; §T1-PARTIAL: an over-sellable request now fills the sellable part and returns
// the actual shares sold, so the caller can book the shortfall as an intent. R2: sell-side slippage +
// commission(min) + stamp tax are deducted from proceeds. §FIX#3 amortization is unchanged — batches are
// consumed FIFO for the *dates*, while cost keeps amortizing at the diluted average. The anchor is never
// rewritten here.
func (e *Engine) sellQtyLocked(p *Position, price float64, qty int, reason string) (int, error) {
	now := time.Now()
	sellable := e.sellableQtyLocked(p, now)
	if sellable <= 0 {
		log.Printf("[paper] T+1拦截 %s(%s) 当日买入不可卖", p.Code, p.Name)
		return 0, errTPlusOne
	}
	sold := qty
	if sold > sellable {
		sold = sellable
	}
	price = e.applySellPriceLocked(price)
	gross := price * float64(sold)
	fee := e.sellFeeLocked(gross)
	net := gross - fee
	// 减仓收益回原战法池（按持仓记录的类型；空=其他池）。
	// English: trim proceeds return to the position's own strategy pool (per its recorded type; empty =
	// the other pool).
	e.pools[p.StrategyType] += net
	e.cash += net
	e.realized += net - p.CostPrice*float64(sold)
	// 卖出结算：已实现盈亏计入本池（卖出仍记分仓资金池，跨重启保留）。按净额口径。
	// English: sale settlement — realized P&L credits the position's own pool on a net basis.
	if e.poolPerf[p.StrategyType] == nil {
		e.poolPerf[p.StrategyType] = &PoolPerf{}
	}
	e.poolPerf[p.StrategyType].Realized += net - p.CostPrice*float64(sold)
	// §FIX#3 成本摊销：已卖股份的含费成本从持仓总额中扣除，避免清仓时整笔成本重复结算。
	// 剩余持仓 CostPrice 保持不变（均价口径），仅总额收缩。
	// English: §FIX#3 cost amortization — subtract the sold shares' fee-inclusive cost so the later
	// full close settles against the remaining cost; per-share average cost stays unchanged.
	p.Cost -= p.CostPrice * float64(sold)
	p.Qty -= sold
	// §T1-PARTIAL 层账按 FIFO 扣可卖批次，并刷新展示态（残量若仍含当日批次 → "部分可卖"）。
	consumeSellableLots(p, sold, now)
	p.refreshSellStatusLocked(now)
	// §ANCHOR-T1：减到 0 的持仓对象可能还留在表里（还没被下一次建仓覆盖），也可能马上被删；
	// 无论哪条路，先把锚点登记进簿——当天回买要沿用它。
	if p.Qty <= 0 {
		e.rememberAnchorLocked(p.Code, p.AnchorPrice, p.AnchorSource, p.AnchorAt, now)
	}
	e.trades = append(e.trades, Trade{
		Code:         p.Code,
		Name:         p.Name,
		Strategy:     p.Strategy,
		StrategyType: p.StrategyType,
		Side:         "sell",
		Price:        price,
		Qty:          sold,
		Amount:       gross,
		Time:         now,
		Fee:          fee,
		Reason:       reason,
	})
	log.Printf("[paper] 模拟减仓 %s(%s) -%d股 @%.2f 剩余%d股 费%.2f 原因=%s", p.Code, p.Name, sold, price, p.Qty, fee, reason)
	e.persist()
	return sold, nil
}

// sellAllLocked 清仓单一持仓：回池、结算已实现盈亏、追加卖出记录，并触发清仓镜像
// （阶段1.2 两本账合一：report 账对应记录同步平仓；须持锁调用）。
// §R3 T+1 + §T1-PARTIAL：这是一把**严格整笔**的尺子——可卖量必须覆盖全仓才成交，否则返回
// errTPlusOne 交回调用方（想"能卖多少卖多少"请走 sellPositionLocked，那才是裁决三的入口）。
// 之所以保留严格档：残量执行卖到最后一股时要走这里，把生命周期关掉、把冷却记上；半笔减仓绝不能
// 误走这条路（2.7：删持仓 + 冷却会把次日的残量买回/续卖全挡死）。
// §R2 费用：卖出价下浮滑点、佣金(含最低)+印花税从所得中扣除。
// English: closes a single position — pool return, realized P&L, extra sell fill, plus the close mirror
// (unified books; caller must hold the lock). STRICT: requires the sellable quantity to cover the whole
// position, otherwise errTPlusOne (use sellPositionLocked for the ruling-3 degraded sale). R2: slippage +
// fees deducted.
func (e *Engine) sellAllLocked(p *Position, price float64, reason string) (int, error) {
	now := time.Now()
	sellable := e.sellableQtyLocked(p, now)
	if sellable < p.Qty {
		if sellable <= 0 {
			log.Printf("[paper] T+1拦截 %s(%s) 当日买入不可卖", p.Code, p.Name)
		} else {
			log.Printf("[paper] §T1-PARTIAL %s(%s) 可卖%d<持仓%d，整笔清仓不执行（请走减量卖法）", p.Code, p.Name, sellable, p.Qty)
		}
		return 0, errTPlusOne
	}
	price = e.applySellPriceLocked(price)
	gross := price * float64(p.Qty)
	fee := e.sellFeeLocked(gross)
	net := gross - fee
	// 卖出收益回原战法池（按持仓记录的类型；空=其他池）。
	// English: sale proceeds return to the position's own strategy pool (per its recorded type; empty =
	// the other pool).
	e.pools[p.StrategyType] += net
	e.cash += net
	e.realized += net - p.Cost
	// 清仓结算：已实现盈亏计入本池（卖出仍记分仓资金池，跨重启保留）。按净额口径。
	// English: close settlement — realized P&L credits the position's own pool on a net basis.
	if e.poolPerf[p.StrategyType] == nil {
		e.poolPerf[p.StrategyType] = &PoolPerf{}
	}
	e.poolPerf[p.StrategyType].Realized += net - p.Cost
	qty := p.Qty
	e.trades = append(e.trades, Trade{
		Code:         p.Code,
		Name:         p.Name,
		Strategy:     p.Strategy,
		StrategyType: p.StrategyType,
		Side:         "sell",
		Price:        price,
		Qty:          p.Qty,
		Amount:       gross,
		Time:         now,
		Fee:          fee,
		Reason:       reason,
	})
	log.Printf("[paper] 模拟卖出 %s(%s) %d股 @%.2f 盈亏%.2f 费%.2f 原因=%s", p.Code, p.Name, p.Qty, price, net-p.Cost, fee, reason)
	// §T1-PARTIAL 整笔平仓：层账随持仓一起出清（先扣光再删行，避免 p 指针被复用时留着幽灵批次）。
	consumeSellableLots(p, p.Qty, now)
	p.Lots = nil
	p.Status = ""
	// §ANCHOR-T1：清仓**不删锚点**——当天再买回来要沿用同一个首买价（跨日才允许重新冻结）。
	// 这里显式登记一次是为了覆盖"从磁盘加载进来的老持仓"：那些行没有簿记录，清仓后再买
	// 会重新冻结，锚点就漂了。
	e.rememberAnchorLocked(p.Code, p.AnchorPrice, p.AnchorSource, p.AnchorAt, now)
	delete(e.positions, p.Code)
	// 清仓镜像（阶段1.2）：report 账对应记录同步平仓（pap_<code> 稳定键）。
	// English: close mirror (unified books) — the report-book record closes in sync (stable key pap_<code>).
	e.mirrorCloseLocked(p.Code, price, float64(qty), reason)
	// §R1.4 再入场冷却：记录本次清仓时间，供后续 fillLocked 前置检查拦住冷却期内回马枪。
	if e.reEntry != nil {
		e.reEntry.recordClose(p.Code, time.Now())
	}
	// §T1-PARTIAL 整笔清仓＝残量意图失去对象（清仓之后没有"还没卖掉的股"可言）。
	delete(e.pendingExits, p.Code)
	e.persist()
	return qty, nil
}
