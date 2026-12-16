// signal_live_20261216.go — §SIGNAL-WATCH（2026-12-16）引擎侧活性写入方。
//
// 活性表回答的唯一问题："这条信号本轮还在不在被算"。
// 只做观测，不参与定权、不参与下单；两把开关（signal_gone_cancel_sec /
// sell_signal_gone_cancel_sec）都关着时一次库都不碰（缺省＝今天的行为）。
//
// 键空间复用产生委托幂等键的那两个函数本身（book.KeyFor / realSellSignalID），
// 不另拼字符串：任何"活性键"与"委托键"各拼一次的设计都会在改名/改日尺时分叉。
// English: write side of signal_live — observation only. Off by default (zero DB access when
// both knobs are 0). Keys are built by the same constructors that build order idempotency keys.
package engine

import (
	"log"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
)

// liveSignalFeed 本轮打分产出的原始信号集合（未经 NEWS-GATE / 翻转去重 / 资产闸过滤）。
type liveSignalFeed struct {
	Buys  []combat_agent.Signal // 本轮活跃买入信号（sigs 里 Action=="买入"）
	Bears []combat_agent.Signal // 本轮卖出方向读数（exitSigs ∪ alertSigs ∪ sellSigs ∪ sigs 卖出）
	At    time.Time             // 本轮统一时刻
}

// publishSignalLive 把本轮活性落进 signal_live（心跳 @chain + 买键 + 反向读数 bear:<纯码>）。
//
// 零开销关态：两把开关都为 0 时连库都不碰（与今天逐字节同形）。
// 心跳必须在"本轮无任何信号"时也写：它把"全链一条信号都没有"与"打分链停了"分开。
// 逐成员写：与 persistDynBuyDecision 同姿势；失败只告警，绝不阻断下单/撤单。
func (e *Engine) publishSignalLive(feed liveSignalFeed) {
	e.mu.RLock()
	ctrl := e.qmtCtrl
	st := e.realStore
	e.mu.RUnlock()
	if ctrl == nil || st == nil {
		return
	}
	cfg := ctrl.Config()
	if cfg.SignalGoneCancelSec <= 0 && cfg.SellSignalGoneCancelSec <= 0 {
		return
	}
	at := feed.At
	day := data.TradingDayDate(at)
	atStr := at.Format(time.RFC3339)
	seen := make(map[string]struct{}, len(feed.Buys)+len(feed.Bears)+1)
	rows := make([]store.SignalLive, 0, len(feed.Buys)+len(feed.Bears)+1)
	add := func(key string) {
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		rows = append(rows, store.SignalLive{Key: key, At: atStr})
	}
	add(trading.SignalLiveChainKey)
	for _, s := range feed.Buys {
		// 与 autoPlaceScaled 落单同一个函数、同一个日尺、同一次归一。
		add(book.KeyFor(book.NsBuy, s.Code, signalctl.StrategyKeyOf(s), at, 0))
	}
	for _, s := range feed.Bears {
		if s.Action != "卖出" {
			continue
		}
		// "提示"级动量衰竭够不上撤销一笔合规买单的证据强度。
		if s.SellLevel == "提示" {
			continue
		}
		code := store.PureCode(s.Code)
		if code == "" {
			continue
		}
		add(trading.SignalLiveBearKey(code))
	}
	e.touchSignalLiveRows(st, day, rows)
}

// publishSellSignalLive 卖侧活性：只写有委托键的三个卖出类别（止损/止盈/减仓）。
// m8 不经过 advices（checkM8RealDrawdown 直调 sellRealPosition），天然不在射程 ⇒
// sell:<码>:m8 在表里永远查不到 ⇒ 永不因信号撤。
// 类别串从 PositionAdvice.Action 原样取（与 autoExecuteRealSellsRound 同源）。
// 不看 executableSellSource：战法自带止盈/减仓即使降级为通知，判据仍在被算 ⇒ 活跃。
// 注：pushRealAdviceForUser 在 SweepOrders 之后跑（同轮 liveExec 块顺序），卖侧活性有
// 一轮 5s 滞后；宽限下限 30s = 6 轮，结论不变。
func (e *Engine) publishSellSignalLive(ctrl *trading.Controller, st *store.DB, uid string, advices []trading.PositionAdvice) {
	if ctrl == nil || st == nil {
		return
	}
	cfg := ctrl.Config()
	if cfg.SignalGoneCancelSec <= 0 && cfg.SellSignalGoneCancelSec <= 0 {
		return
	}
	now := time.Now()
	day := data.TradingDayDate(now)
	atStr := now.Format(time.RFC3339)
	seen := make(map[string]struct{}, len(advices))
	rows := make([]store.SignalLive, 0, len(advices))
	for _, a := range advices {
		if a.Action != "止损" && a.Action != "止盈" && a.Action != "减仓" {
			continue
		}
		key := realSellSignalID(a.Code, a.Action)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		rows = append(rows, store.SignalLive{Key: key, At: atStr})
	}
	// 卖侧活性是**账号级**事实（持仓/建议逐账号算），只写本账号：
	// 写进别的账号会把 A 的持仓判据当成 B 的活信号，B 的同键卖单就永远撤不掉。
	e.touchSignalLiveRowsFor(st, uid, day, rows)
}

// touchSignalLiveRowsFor 活性表唯一 DB 写入口（单事务批量 upsert，一个账号一次调用）。
func (e *Engine) touchSignalLiveRowsFor(st *store.DB, uid, day string, rows []store.SignalLive) {
	if st == nil || uid == "" || len(rows) == 0 || day == "" {
		return
	}
	if err := st.TouchSignalLive(uid, day, rows); err != nil {
		log.Printf("[qmt] §SIGNAL-WATCH 活性表落库失败（不阻断下单）uid=%s day=%s：%v", uid, day, err)
	}
}

// touchSignalLiveRows 逐成员落库（买入信号与心跳是全局事实，每个成员各写一份）。
func (e *Engine) touchSignalLiveRows(st *store.DB, day string, rows []store.SignalLive) {
	if st == nil || len(rows) == 0 || day == "" {
		return
	}
	for _, uid := range e.memberIDs() {
		e.touchSignalLiveRowsFor(st, uid, day, rows)
	}
}
