// dispatch_live.go — 实盘买入分发入口从 engine.go 拆出的独立文件（2026-10-26，§ENGINE-SPLIT W2）。
//
// 行为零改动：dispatchLive/dispatchLiveSource 原样搬出；liveDecisionKey 等读侧辅助仍留在
// engine.go（被消息标注与测试共用）。执行层 autoPlaceScaled 未搬——它被门禁按文件/函数名锁定。
// English: verbatim move of the live dispatch entry; execution stays in engine.go (gate-locked).
package engine

import (
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

// dispatchLive 实盘交易分发唯一入口（§SIGNAL_CONTROLLER 编排收口）：把本轮做多买入信号集交给
// 信号控制器 live 通道裁定，pass 私送 autoPlace（纯执行守卫），hold/block 仅留痕（消息中心
// 照常记录翻转信号并标注原因——消息与下单解耦，裁决④）。
//   - prune=true：按本轮活跃集清理消失探针（近实时 5s 循环的全量喂入方）；
//   - prune=false：只推进不清理（主循环等子集喂入方，清理权归全量方，防跨喂入方误清探针）。
//
// English: the single live dispatch entry — Evaluate on the live channel, autoPlace the passed
// buys; hold/block are annotated into message decisions. Only the full-feed caller prunes probes.
func (e *Engine) dispatchLive(buys []combat_agent.Signal, live map[string]*data.StockInfo, prune bool, now time.Time) {
	// 5 秒近实时轮与测试默认走这里：计算照常，但**不消费**当日唯一影子读数行。
	// English: the 5s realtime loop (and tests) use this entry — it never consumes the daily
	// shadow readout slot; only the main loop is allowed to write it (§A1).
	e.dispatchLiveSource(buys, live, prune, now, false)
}

// filterLiveEligibleBuys 剔除**该账号不可实盘**的买入信号；其余按原顺序原样返回。
//
// §POSITION-LAYER A6-5（2026-12-02）：判据从"黄金一律剔除"改成"资产门"
// （`tradable` 由调用方按账号传进来）。个股恒等：`tradable` 对非黄金恒 true ⇒ 逐元素相同。
//
// 为什么传函数而不是在读码里再判一次账号：资产准入是**一处**（`assetclass.SpecOf`
// + 账号开关 + 平台白名单），散成两处就会重演"六处硬编码板前缀"那族缺陷。
func filterLiveEligibleBuys(in []combat_agent.Signal,
	tradable func(code, name string) bool) []combat_agent.Signal {
	// 无输入时直接返回原切片，避免无谓分配（与调用方 len==0 早退叠加）。
	if len(in) == 0 {
		return in
	}
	if tradable == nil {
		tradable = func(string, string) bool { return true }
	}
	out := make([]combat_agent.Signal, 0, len(in))
	for _, s := range in {
		if !tradable(s.Code, s.Name) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// tradableLiveFor 该账号能否**实盘买入**这只资产（§POSITION-LAYER A6-5，三条同时为真）。
//
//	① 资产默认可实盘（`AssetSpec.TradableLive`：A 股 true，黄金类 false）；
//	② 该账号自己打开了黄金实盘（`qmt.gold_live_enabled`，缺省 false）；
//	③ 该 uid 在**平台白名单**里（`rules.runtime.gold_live_approved_uids`，缺省空表）。
//
// 非黄金资产不看 ②③（它们的 ① 恒真 ⇒ 今天的行为一字不变）。
// 判据单点：dispatch 过滤、手动下单 403、载体准入都问这一处（server 侧包一层同名函数）。
func (e *Engine) tradableLiveFor(userID, code, name string) bool {
	spec := assetclass.SpecOf(code, name)
	goldLive := e.cfgMgr != nil && e.cfgMgr.GoldLiveEnabledFor(userID) &&
		e.cfgMgr.GoldLiveApprovedFor(userID)
	// B9：准入集合是持仓层的单点（A 股恒真、黄金按两项开关、未来资产各加一键）。
	return book.AllowedAssetsOf(goldLive)[spec.Class]
}

// dispatchLiveSource 与 dispatchLive 同语义，额外声明调用方是否允许消费当日影子读数。
// allowShadowReadout=true 只允许主循环传入；5 秒轮传 false，避免它抢先烧掉每日唯一一行。
// English: same admission path with an explicit "may consume the daily shadow readout" flag;
// only the main cycle passes true, so the 5s loop cannot burn the once-per-day line.
func (e *Engine) dispatchLiveSource(buys []combat_agent.Signal, live map[string]*data.StockInfo, prune bool, now time.Time, allowShadowReadout bool) {
	// §GOLD-LIVE-EXCLUSION：黄金相关ETF只做信号+模拟盘，不进实盘自动下单。
	// 过滤放在所有 annotate/Evaluate/autoPlace 之前；个股信号原样保留，恒等由断言 5 锁定。
	buys = filterLiveEligibleBuys(buys, func(code, name string) bool {
		return e.tradableLiveFor(e.userID, code, name)
	})
	// §502 §LIVE-PRUNE-EMPTY-FEED：全量链（prune=true）即使本轮空买入集也必须执行探针清理，
	// 否则消失信号在空窗期永远无法把确认探针归零；子集链（prune=false）仍提前返回，
	// 逐字节保住既有行为，防 5s 子集误清全量探针。
	if len(buys) == 0 {
		if prune {
			ctl := e.SignalCtl()
			acct := e.liveOwner()
			pol := e.liveSignalPolicy()
			ctl.Evaluate(signalctl.ChannelLive, acct, nil, pol, now)
		}
		return
	}
	// §DYN-SIZE P3：把信号质量归一化权重解析到每条买入信号（Enhance.DynWeight 关闭时零操作）。
	// 放在准入之前——qualityFactor 读的就是 Signal.QualityWeight。
	e.annotateQualityWeights(buys)
	// §FLOW-FACTOR：把两个净流入率（当日/5 日）挂到买入信号（两侧开关都关时零操作）。
	// 同位置准入之前——signalctl 的 flow5DFactor/flowTodayFactor 读的就是这两个字段。
	e.annotateFlowFactors(buys, live)
	// §SIDE-POLICY：逐票左右侧权重只挂信号瞬态字段，账户级 FlowBlend 保持独立。
	e.annotateSideWeights(buys, now)
	// §DYN-T 先把本轮买入信号记进消费账本：候选 B 要"比上一次该码回转结束更新的活跃信号"，
	// 判定发生在纸面 T 驱动里，而那份账只能由引擎（唯一见过信号的地方）维护。
	e.tRecordBuySignals(buys)
	ctl := e.SignalCtl()
	acct := e.liveOwner()
	pol := e.liveSignalPolicy()
	// §A1 影子读数来源闸：只有主循环允许写当日唯一一行（含 enabled=false 的基线读数）。
	if allowShadowReadout {
		e.regimeShadowReadout(pol.Regime, buys)
	}
	var decisions []signalctl.Decision
	if prune {
		decisions = ctl.Evaluate(signalctl.ChannelLive, acct, buys, pol, now)
	} else {
		decisions = make([]signalctl.Decision, 0, len(buys))
		for _, s := range buys {
			decisions = append(decisions, ctl.Admit(signalctl.ChannelLive, acct, s, pol, now))
		}
	}
	e.mu.Lock()
	if e.liveDecisions == nil {
		e.liveDecisions = map[string]signalctl.Decision{}
	}
	for i, d := range decisions {
		if d.Verdict != signalctl.VerdictPass || d.Shadow {
			e.liveDecisions[liveDecisionKey(buys[i].Code, d.SKey)] = d
		} else {
			delete(e.liveDecisions, liveDecisionKey(buys[i].Code, d.SKey))
		}
	}
	e.mu.Unlock()
	// §SIZING-EVO R1：把本轮定权结果落结构化快照（含灰度候选的 shadow 照算）。
	// 放在执行之前——执行层失败（资金不足/拒单）不影响"当时定权多少"这个观测事实。
	e.evoRecordDecisions(pol, decisions, buys, "live", acct, now)
	// §DYN-SIZE：把控制器的缩放系数透传到执行层（0=未定权，执行层按基准金额）。
	sizingOn := pol.Regime.SizeCfg.EnabledOn()
	for i, d := range decisions {
		if d.Verdict != signalctl.VerdictPass {
			continue
		}
		// §DYN-SIZE v4：把定权层的拆分读数（MS/SS/数据盲区标志）原样带进执行层——
		// 目标仓位与单笔基准必须同源，且盲区标志还要供日内 T 层关闭使用（§1.5）。
		e.autoPlaceScaled(buys[i], live, d.BuyScale, sizingOn,
			dynBudgetCtx{MarketScale: d.MarketScale, StockScale: d.StockScale,
				FlowBlend:        d.FlowBlend,
				TargetMultiplier: d.TargetMultiplier,
				// D7：把定权阶段算出的分时释放因子带到下单闸，别在这里重新算一遍。
				TimeRamp:         d.TimeRamp,
				QuadrantDecision: d.QuadrantDecision, QuadrantReason: d.QuadrantReason,
				MissingKeyInput: d.MissingKeyInput, MissingKeyDims: d.MissingKeyDims,
				// §SECTOR-FACTOR P2：四个只读标量随拆分读数一起带进执行层（不进金额算术）。
				SectorState: d.SectorState, SectorFactor: d.SectorFactor,
				SectorObserve: d.SectorObserve, KellyFactor: d.KellyFactor,
				At: now},
			pol.Regime.SizeCfg)
	}
}
