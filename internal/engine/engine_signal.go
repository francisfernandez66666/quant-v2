package engine

import (
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/signalctl"
)

// paperSignals 把本轮买入/卖出信号交给纸面撮合器（paper）记账。
//
// 两条边界：① 撮合回调与 paper 实例在**锁内取、锁外调**（回调里会再回锁引擎，锁内调会自锁）；
// ② 统一卖出闸（sellMode=on）在交给 paper 之前先过一遍 `unifiedSellGateSigs`，
// 保证"纸面成交"与"实盘下单"看到的是同一份卖出裁决，不会一个放行一个拦截。
func (e *Engine) paperSignals(emit []combat_agent.Signal, exit []combat_agent.Signal, quotes map[string]*data.StockInfo, sellMode string) {
	e.mu.RLock()
	dispatch := e.paperOnSignals
	pe := e.paper
	e.mu.RUnlock()

	// §INDUSTRY-DAY-CACHE（2026-11-18）：撮合前在**锁外**预热当日行业名。
	// paper.OnSignals 持写锁逐票问行业（本票 + 遍历持仓），首轮冷缓存会在锁内打东财
	// （≈300ms/票）把锁占住。这里按日一次把"本轮信号 + 当前持仓"的行业名填进共享缓存，
	// 使锁内每行 industryOf 命中内存。预热失败（返回空）不入缓存、下轮自然重试，fail-open 不变。
	// English: pre-warm industry names outside the ledger lock, once per day, for this round's
	// signal codes plus current holdings — so the in-lock industry lookups are pure memory hits.
	e.warmPaperIndustries(emit, exit, pe)
	unifiedOn := sellMode == "on"
	if unifiedOn {
		emit = unifiedSellGateSigs(emit)
		exit = unifiedSellGateSigs(exit)
	}
	combined := make([]combat_agent.Signal, 0, len(emit)+len(exit))
	combined = append(combined, emit...)
	combined = append(combined, exit...)
	// §DYN-SIZE P3：与 live 通道同源解析信号质量权重（方案 §5「通道一致」测试锁）——
	// 两通道读同一张表、同一分桶键，paper 的 QualityWeight 与 live 逐字相同。
	e.annotateQualityWeights(combined)
	// §FLOW-FACTOR：与 live 通道同源挂载净流入率（只挂买入；卖出侧由统一裁决路径单独挂）。
	e.annotateFlowFactors(combined, quotes)
	if dispatch != nil {
		dispatch(combined, nil, quotes)
		return
	}
	if pe != nil && pe.Enabled() && data.IsFullTradingHours(time.Now()) {
		// §SIGNAL_CONTROLLER：全局回退账本同样先过控制器 paper 通道（多账号 registry 路径已裁定，
		// 此回退供无 registry 单引擎场景，准入语义一致、不留旁路）。
		pe.OnSignals(e.filterPaperAdmitted(e.liveOwner(), combined, time.Now()), quotes)
	}
}

// unifiedSellGateSigs §SELLPOINT-UNIFY P3 卖出证据闸：剔除"做多向且 SellAction 命中（close/trim）"
// 的探测器卖出信号（切闸后它们只是证据，供裁决层内核与展示消费），买入信号与做空方向信号
// （融券空单的开/平流程不经统一卖出通道）原样保留。
// English: P3 evidence gate — drops long-side detector sells (close/trim) once the unified gate is on;
// buys and short-book signals pass through.
func unifiedSellGateSigs(sigs []combat_agent.Signal) []combat_agent.Signal {
	if len(sigs) == 0 {
		return sigs
	}
	out := make([]combat_agent.Signal, 0, len(sigs))
	for _, s := range sigs {
		if s.Direction != "做空" && combat_agent.SellAction(s) != "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ── §SIGNAL_CONTROLLER 信号控制器接线（20260917，方案 docs/SIGNAL_CONTROLLER_PLAN_20260917.md）──
//
// 原实盘买入确认状态机（realBuyConfirmPass/pruneRealBuyConfirm/buyConfirmReal）已整体迁入
// internal/signalctl：战法白名单、个股/板块黑名单、持续性确认窗（探针+扳机）统一在控制器
// live 通道裁定；引擎按裁定分发 autoPlace。原"双入口各自比对白名单"（autoPlace 内联 +
// risk.Gate）收敛为控制器唯一实现（gate 保留同源的成员判定作执行侧最后防线）。

// SignalCtl 返回本引擎的信号控制器（registry/server 编排与审计端点消费）。
// 惰性初始化：正常经 New() 装配；直接构造 Engine 的测试/旧路径也保证可用（不留 nil 旁路）。
// English: returns this engine's signal controller, lazily initialized so no code path (including
// struct-literal test engines) can bypass admission.
func (e *Engine) SignalCtl() *signalctl.Controller {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sigCtl == nil {
		e.sigCtl = signalctl.New()
	}
	if e.liveDecisions == nil {
		e.liveDecisions = make(map[string]signalctl.Decision)
	}
	return e.sigCtl
}

// liveSignalPolicy 装配 live 通道准入策略快照：战法白名单/个股黑名单取实盘控制器**已生效**配置
// （§QMT-PENDING 语义保持——休市变更不入裁定），板块黑名单取账号规则 Theme.BlackList（实盘侧
// 此前只把板块名并进个股黑名单死匹配代码，现由控制器按 Sector 字段正确生效），
// 持续性参数取 Discipline。
// English: builds the live-channel policy from the controller's EFFECTIVE config (pending-queue
// semantics preserved), theme sector blacklist and discipline.
func (e *Engine) liveSignalPolicy() signalctl.Policy {
	pol := signalctl.Policy{Discipline: config.DefaultDisciplineConfig()}
	e.mu.RLock()
	ctrl, cfgMgr, uid := e.qmtCtrl, e.cfgMgr, e.userID
	e.mu.RUnlock()
	if ctrl != nil {
		q := ctrl.Config()
		pol.Strategies = q.Strategies
		pol.CodeBlacklist = q.Blacklist
		pol.Discipline = q.Discipline
	}
	if cfgMgr != nil {
		rules := cfgMgr.GetRulesFor(uid)
		if rules != nil {
			pol.SectorBlacklist = rules.Theme.BlackList
			pol.ShadowBlacklist = rules.SignalCtl.BlacklistShadow()
		}
		// §C4：enhance 是**系统级**配置，必须读全局；账号完整规则快照里的 enhance 可能是旧副本。
		// English: §C4 — enhance is system-level, so read the global snapshot; a full per-account
		// rules snapshot may carry a stale copy.
		pol.TechFilter = cfgMgr.GetEnhanceConfig().TechFilter
	}
	// §DYN-SIZE：注入市场环境快照 + 该账号定权配置/账本读数（未启用时合成恒 1.0，行为不变）。
	pol.Regime = e.regimeForAccount(uid)
	return pol
}

// paperSignalPolicy 装配 paper 通道准入策略：账号级 rules.paper.strategies 白名单 +
// rules.paper.blacklist 个股黑名单 + 全局主题板块黑名单 + 影子标志 + 账号级 paper 纪律。
// 供 registry 分发前逐账号裁定（paper 引擎不再持有确认状态机）。
// English: builds the paper-channel policy per account (whitelist/pools-following strategies,
// blacklists, discipline) — the paper engine no longer holds any confirmation state.
func (e *Engine) paperSignalPolicy(uid string) signalctl.Policy {
	pol := signalctl.Policy{Discipline: config.DefaultDisciplineConfig(), ShadowBlacklist: true}
	if uid == "" {
		e.mu.RLock()
		uid = e.userID
		e.mu.RUnlock()
	}
	if cm := e.cfgMgr; cm != nil {
		// §ANCHOR-FIRST-W3：纸面通道与实盘通道共用同一个账号级开关（`anchor_hard`）。
		// 为什么不给 paper 单开一个键：锚点口径是"风险线按哪个价算"，与账本类型无关；
		// 两本账各持一个开关必然出现"实盘按锚、纸面按成本"，同一个策略在两个账上给出
		// 不同的卖出裁决，对照表当场失去意义。
		if qc := cm.GetQMTConfigFor(uid); qc != nil {
			pol.AnchorHard = qc.AnchorHardEnabled()
		}
		if rules := cm.GetRulesFor(uid); rules != nil {
			pol.Strategies = rules.Paper.Strategies
			pol.CodeBlacklist = rules.Paper.Blacklist
			pol.SectorBlacklist = rules.Theme.BlackList
			pol.ShadowBlacklist = rules.SignalCtl.BlacklistShadow()
			pol.Discipline = rules.Paper.Discipline
			// §C4 enhance 系统级：读全局，避免账号快照旧副本。
			pol.TechFilter = cm.GetEnhanceConfig().TechFilter
		}
	}
	// §DYN-SIZE：注入市场环境快照（与 live 通道同源同值——方案 §5「通道一致」测试锁）。
	pol.Regime = e.regimeForAccount(uid)
	return pol
}

// liveDecisionKey 裁定注解键：纯代码+规范战法键（消息标注与分发对齐用）。
func liveDecisionKey(code, strategyKey string) string {
	return pureTsCode(code) + "|" + strategyKey
}

// liveDecisionOf 查某买入信号的最近 live 裁定（消息中心标注"为何没下单"）；无记录=pass/未裁定。
// English: looks up the latest live decision for annotation purposes (nil = admitted/silent).
func (e *Engine) liveDecisionOf(sig combat_agent.Signal) *signalctl.Decision {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if d, ok := e.liveDecisions[liveDecisionKey(sig.Code, signalctl.StrategyKeyOf(sig))]; ok {
		dd := d
		return &dd
	}
	return nil
}

// filterPaperAdmitted 模拟盘通道的按账号准入过滤（registry 分发前调用）：信号集送信号控制器
// paper 通道 Evaluate（白名单/黑名单/持续性确认窗，账号级参数），仅保留 pass 信号下发撮合。
// 卖出/提醒信号在控制器恒 pass（拦退出=强迫扛单），本过滤零侵入。返回可直接 OnSignals 的集合。
// English: per-account paper-channel admission filter used by the registry dispatch — only
// controller-passed signals reach the (now execution-only) paper engine.
func (e *Engine) filterPaperAdmitted(uid string, sigs []combat_agent.Signal, now time.Time) []combat_agent.Signal {
	if len(sigs) == 0 {
		return sigs
	}
	pol := e.paperSignalPolicy(uid)
	// 逐票风格权重在准入后挂到瞬态字段，随后经 OnSignals/fillLocked 原样透传；disabled 零操作。
	e.annotateSideWeights(sigs, now)
	decisions := e.SignalCtl().Evaluate(signalctl.ChannelPaper, uid, sigs, pol, now)
	// §SIZING-EVO R1：paper 通道同样落结构化快照（与 live 同源同口径，只换 Channel）。
	e.evoRecordDecisions(pol, decisions, sigs, "paper", uid, now)
	out := make([]combat_agent.Signal, 0, len(sigs))
	for i, s := range sigs {
		if decisions[i].Verdict != signalctl.VerdictPass {
			continue
		}
		// §DYN-SIZE：把控制器的缩放系数写回信号（paper 撮合金额 = 基准 × SizeScale）。
		// live 通道不经此字段（dispatchLive 直接传参给 autoPlace），两条腿同源同值。
		if sc := decisions[i].BuyScale; sc > 0 && sc != 1.0 {
			s.SizeScale = sc
		}
		out = append(out, s)
	}
	return out
}

// currentSidePolicy 返回买入执行可用的侧策略状态。开关关闭时零操作；开关已开但当日状态
// 尚未装配时 fail-closed，不能把初始化中的 disabled 零值当成放行许可。
func (e *Engine) currentSidePolicy(now time.Time) signalctl.SidePolicyState {
	st := e.SidePolicySnapshot()
	if !e.sidePolicyEnabled() {
		return signalctl.SidePolicyState{Mode: signalctl.SidePolicyLegacy, AllowNew: true, AllowAdd: true,
			TargetMultiplier: 1, LeftWeight: 1, RightWeight: 1, Reason: "side_policy_disabled"}
	}
	day := data.TradingDayDate(now)
	if !st.Enabled || st.Day != day {
		return signalctl.FailClosedSidePolicy(day, now, "side_policy_state_missing")
	}
	return signalctl.ApplySidePolicyFreshness(st, now)
}

// sideAdmissionClock 供测试固定黄金坑回购期窗口；生产路径一律真实时钟。
var sideAdmissionClock = func() time.Time { return time.Now().In(cntime.Loc) }

// sideStyleWeight 只把逐票风格权重挂到信号瞬态字段；账户级 FlowBlend 不被改写。
func (e *Engine) sideStyleWeight(sig combat_agent.Signal, now time.Time) float64 {
	// 黄金坑回购期：侧策略风格权重归中性 1.0，与 TM 中性化同一时点、同一判据。
	if signalctl.SideBuyFullRelease(now) {
		return 1.0
	}
	st := e.currentSidePolicy(now)
	if !st.Enabled {
		return 0
	}
	weight := 1.0
	switch sig.EntryStyle {
	case "left":
		weight = st.LeftWeight
	case "right":
		weight = st.RightWeight
	}
	return signalctl.CombineSideWeight(1, weight)
}

// annotateSideWeights 给**买入**信号挂"方向风格权重"（SideWeight）。
//
// 只挂 buy 且非做空的信号：卖出裁决走的是另一条路径（judgeSellPositions），在那里算权重
// 等于让同一个字段被两套判据写。策略关掉（sidePolicyEnabled=false）时整段不动，
// 信号上的 SideWeight 保持零值 ⇒ 下游按 1.0 处理，与引入本特性之前逐字节一致。
func (e *Engine) annotateSideWeights(sigs []combat_agent.Signal, now time.Time) {
	if !e.sidePolicyEnabled() {
		return
	}
	for i := range sigs {
		if sigs[i].Action == "buy" && sigs[i].Direction != "做空" {
			sigs[i].SideWeight = e.sideStyleWeight(sigs[i], now)
		}
	}
}

// observeSideLeft 复刻载体同规则连续观察：间隔不足的重复轮不写入，跨日自动分键。
func (e *Engine) observeSideLeft(channel string, sig combat_agent.Signal, now time.Time) bool {
	if !e.sidePolicyEnabled() || sig.EntryStyle != "left" || sig.StrategyID == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	day := data.TradingDayDate(now)
	key := day + "|" + channel + "|" + pureTsCode(sig.Code) + "|" + sig.StrategyID
	gap := time.Duration(config.CarrierSideLeftStableGapSec() * float64(time.Second))
	e.sideMu.Lock()
	defer e.sideMu.Unlock()
	if e.sideLeftObs == nil {
		e.sideLeftObs = make(map[string][]signalctl.SideObservation)
	}
	for k := range e.sideLeftObs {
		if !strings.HasPrefix(k, day+"|") {
			delete(e.sideLeftObs, k)
		}
	}
	seen := e.sideLeftObs[key]
	if len(seen) == 0 || now.Sub(seen[len(seen)-1].At) >= gap {
		seen = append(seen, signalctl.SideObservation{At: now, Score: sig.Score})
		if len(seen) > config.CarrierSideLeftStableRounds() {
			seen = seen[len(seen)-config.CarrierSideLeftStableRounds():]
		}
		e.sideLeftObs[key] = seen
	}
	return signalctl.StrongLeftSignal(signalctl.SideSignal{EntryStyle: sig.EntryStyle, Score: sig.Score, Threshold: sig.Threshold},
		1, false, seen, now)
}

// sideHardEvidence 只认真实委托留痕：同日战略买入任意状态都建立 same_symbol_day 意图；
// TP/TT 卖出任意状态都建立 tp_rebuy_block。没有账本或读取失败时证据不可得，调用方必须拒绝。
func (e *Engine) sideHardEvidence(uid, code, day string) (tpFired, sameSymbolDay, available bool) {
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil || uid == "" {
		return false, false, false
	}
	rows, err := st.RealOrdersForUser(uid)
	if err != nil {
		return false, false, false
	}
	code = pureTsCode(code)
	for _, o := range rows {
		if pureTsCode(o.Code) != code {
			continue
		}
		if o.SignalID == fmt.Sprintf("sell:%s:tp:%s", code, day) || o.SignalID == fmt.Sprintf("sell:%s:tt:%s", code, day) {
			tpFired = true
		}
		if strings.HasPrefix(o.SignalID, "buy:") && strings.HasSuffix(o.SignalID, ":"+day) {
			sameSymbolDay = true
		}
	}
	return tpFired, sameSymbolDay, true
}

// liveSideHeldQty 只把真实持仓数量当 held；在途买单不是持仓，不能借此取得 L2 强左侧例外。
func (e *Engine) liveSideHeldQty(uid, code string) (float64, bool) {
	book := e.accountBookFor(uid)
	if book.PositionsErr != nil {
		return 0, false
	}
	for _, p := range book.Positions {
		if pureTsCode(p.TsCode) == pureTsCode(code) && p.Qty > 0 {
			return float64(p.Qty), true
		}
	}
	return 0, true
}

// admitSideBuy 是 live/paper 自动买入共同的执行侧准入。disabled 时不读账本、不记观察、
// 不写权重，保持旧行为；enabled 时硬闸证据不可达一律 fail-closed。
func (e *Engine) admitSideBuy(uid string, sig combat_agent.Signal, intent string, heldQty float64, heldKnown bool,
	now time.Time, channel string, paperSameDay bool) (bool, string) {
	st := e.currentSidePolicy(now)
	if !st.Enabled {
		return true, ""
	}
	// 黄金坑回购期：14:00 后侧策略不再控制买入权限，连证据缺失的 fail-closed 也一并让路。
	// sameDay 仍照常计算并交给 BuyAdmission 的非侧闸；同进程预占 reservedSymbolToday
	// 依然生效，避免放开后同日同票被重复买入。
	fullRelease := signalctl.SideBuyFullRelease(now)
	if !heldKnown && !fullRelease {
		return false, "side_policy_position_unknown"
	}
	day := data.TradingDayDate(now)
	tpFired, sameDay, evidenceOK := e.sideHardEvidence(uid, sig.Code, day)
	if !evidenceOK && !fullRelease {
		return false, "side_policy_evidence_unavailable"
	}
	stable := e.observeSideLeft(channel, sig, now)
	ok, reason := signalctl.BuyAdmission(st, intent, heldQty,
		signalctl.SideSignal{EntryStyle: sig.EntryStyle, Score: sig.Score, Threshold: sig.Threshold},
		tpFired, sameDay || paperSameDay || e.reservedSymbolToday(uid, sig.Code, day), stable, now)
	if !ok {
		e.mu.Lock()
		if e.liveDecisions == nil {
			e.liveDecisions = make(map[string]signalctl.Decision)
		}
		e.liveDecisions[liveDecisionKey(sig.Code, signalctl.StrategyKeyOf(sig))] = signalctl.Decision{
			Channel: signalctl.Channel(channel), Account: uid, Verdict: signalctl.VerdictBlock,
			Stage: "side_policy", Code: sig.Code, Name: sig.Name, Strategy: sig.Strategy,
			SKey: signalctl.StrategyKeyOf(sig), Reason: reason, At: now,
		}
		e.mu.Unlock()
	}
	return ok, reason
}

// paperSideAdmission 给纸面执行器的同型回调；paperSameDay 来自纸面自己的自动委托留痕，
// TP 仍只读实盘柜台证据，绝不从纸面 Reason 文本伪造 TP 来源。
func (e *Engine) paperSideAdmission(uid string) paper.BuyAdmissionFunc {
	return func(sig combat_agent.Signal, intent string, heldQty float64, sameDay bool, now time.Time) (bool, string) {
		return e.admitSideBuy(uid, sig, intent, heldQty, true, now, "paper", sameDay)
	}
}

// SignalVerdicts 返回本引擎信号控制器的最近裁定留痕（审计端点用）。
// English: recent controller verdict tail for the audit endpoint.
func (e *Engine) SignalVerdicts(limit int) []signalctl.Decision {
	return e.SignalCtl().Recent(limit)
}

// IgnoreSignal §F-1（20260917 缺陷修复批）：用户手动忽略信号——对该 code@strategy 打
// 失效墓碑并同步移除消息中心条目（与引擎自动失效墓碑同口径，见 scoring_loop 失效墓碑）。
// strategy 为空时忽略该 code 当日全部活跃固化信号。返回实际打墓碑的信号条数。
// English: user-driven signal ignore — tombstone the pinned signal (code@strategy) and delete
// the matching message-center item, same mechanism as engine-side invalidation tombstones.
// Empty strategy tombstones every pinned signal of the code for today; returns tombstoned count.
func (e *Engine) IgnoreSignal(code, strategy string) int {
	if code == "" {
		return 0
	}
	if strategy != "" {
		e.signalStore.Invalidate(code, strategy)
		e.msgStore.Delete(code + "@交易信号@" + strategy)
		log.Printf("[engine] 用户忽略信号: %s(%s) 已打墓碑并移除消息", code, strategy)
		return 1
	}
	n := 0
	for _, s := range e.signalStore.List() {
		if s.Code != code {
			continue
		}
		e.signalStore.Invalidate(code, s.Strategy)
		e.msgStore.Delete(code + "@交易信号@" + s.Strategy)
		n++
	}
	log.Printf("[engine] 用户忽略信号: %s 全部战法, 墓碑 %d 条", code, n)
	return n
}

// clampCapPct 仓位帽钳制：≤0 按默认 35；>100 一律 100（配置可绕过前端直接写入，这里钳死）。
// 抽成函数是为了让"上限 >100 必须钳到 100"能被单测直接钉住——写在下单路径里时，
// 它会被单笔占比上限遮蔽（0.5×权益 先命中），集成用例根本走不到这条分支。
// English: clamp position caps (<=0 → 35, >100 → 100); extracted so the clamp itself is testable.
func clampCapPct(v float64) float64 {
	if v <= 0 {
		return 35
	}
	if v > 100 {
		return 100
	}
	return v
}

// captureNearRealtimeStage §LLM 面板修复：近实时打分循环每轮也会触发一次 Stage 快照，
// 让 LLM 诊断页主面板在主循环空闲/无 L2 新闻时也能看到"原始新闻缓存"（待归因队列 + 已归因事件）。
// 节流：距上次捕获 ≥ 60s 才落盘，避免每 5s 一次磁盘写入（低配服务器友好）。
// English: near-realtime stage snapshot — the 5s scoring loop also emits a Stage record so the LLM
// debug main panel always has a raw-news cache (pending queue + attributed events) even when the main
// loop is idle or no L2 news arrived. Throttled to ≥ 60s between writes to avoid per-5s disk I/O.
func (e *Engine) captureNearRealtimeStage() {
	if e.newsAgent == nil {
		return
	}
	e.mu.RLock()
	last := e.lastStageCap
	e.mu.RUnlock()
	if !last.IsZero() && time.Since(last) < 60*time.Second {
		return
	}
	pending := e.newsAgent.UnattributedItems()
	events := e.newsAgent.AllEvents()
	// 只保留待归因队列的非空标题，作为快照的原始新闻缓存。
	titles := make([]string, 0, len(pending))
	for _, it := range pending {
		if it.Title != "" {
			titles = append(titles, it.Title)
		}
	}
	e.mu.Lock()
	e.lastStageCap = time.Now()
	debugInfo := &newsagent.DebugInfo{
		Stage1Mode:    "combined",
		RawCount:      len(titles),
		SelectedCount: 0,
		RawTitles:     titles,
		Stage2Events:  events,
		ProcessTime:   time.Now(),
	}
	e.debugInfo = debugInfo
	// §REQ-20260902：无实际内容（无待归因标题且无已归因事件）不落库，前端不出现空轮次。
	if len(titles) == 0 && len(events) == 0 {
		e.mu.Unlock()
		return
	}
	e.stageRecords = append(e.stageRecords, *debugInfo)
	e.mu.Unlock()
	e.persistStageRecords()
}

// pickItems 按索引从新闻列表中选取条目。
func pickItems(items []data.NewsItem, indices []int) []data.NewsItem {
	var out []data.NewsItem
	for _, i := range indices {
		if i >= 0 && i < len(items) {
			out = append(out, items[i])
		}
	}
	return out
}

// filterThreshold 过滤事件：仅保留 |score| ≥ 阈值的（弱/中性丢弃）。
func filterThreshold(events []newsagent.NewsEvent, threshold float64) []newsagent.NewsEvent {
	var out []newsagent.NewsEvent
	for _, ev := range events {
		s := ev.Score
		if s < 0 {
			s = -s
		}
		if s >= threshold {
			out = append(out, ev)
		}
	}
	return out
}

// trackedCodes 提取跟踪个股代码列表。
func trackedCodes(tracked []*data.TrackedStock) []string {
	out := make([]string, 0, len(tracked))
	for _, s := range tracked {
		out = append(out, s.Code)
	}
	return out
}

// mergeCodes 按顺序合并多组个股代码并去重（保留首次出现顺序）。
func mergeCodes(groups ...[]string) []string {
	// 合并多组代码为去重集合（去空白、跳过空串），保持首次出现顺序。
	seen := make(map[string]bool)
	var out []string
	for _, g := range groups {
		for _, c := range g {
			c = strings.TrimSpace(c)
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// newsBriefsByCode 将有效新闻事件转为 code → 新闻简报映射（供预期差检测）。
// 方向由事件 Score 符号推导（score≥0 视为利好）。
func newsBriefsByCode(events []newsagent.NewsEvent) map[string][]combat_agent.NewsBrief {
	m := make(map[string][]combat_agent.NewsBrief)
	codeCandidates := func(ev newsagent.NewsEvent) []string {
		codes := make([]string, 0, len(ev.RelatedStocks)+len(ev.CleanedStocks))
		// RelatedStocks 可能是 "名称"、"名称(代码)" 或裸代码；CleanedStocks 统一为 "名称|代码"。
		// 优先用 CleanedStocks（格式最规范），再补 RelatedStocks，去重。
		// English: RelatedStocks may hold names, "name(code)" or bare codes; CleanedStocks is uniformly
		// "name|code". Prefer CleanedStocks (most normalized), then RelatedStocks, deduped.
		seen := make(map[string]bool)
		clean := func(raw string) string {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return ""
			}
			if _, after, ok := strings.Cut(raw, "|"); ok {
				raw = strings.TrimSpace(after)
			} else if i := strings.Index(raw, "("); i > 0 {
				raw = strings.TrimSpace(strings.TrimSuffix(raw[i+1:], ")"))
			}
			raw = strings.TrimSpace(raw)
			// 仅接受可判定为代码的条目：6 位数字，或含字母的港美股/指数代码（如 0700.HK）。
			// 纯名称（如 "中兴商业"）无法映射到信号，跳过以免脏关联。
			// English: only accept entries resolvable to codes — 6-digit A-share codes, or alphanumeric
			// HK/US/index codes (e.g. 0700.HK). Bare names (e.g. "中兴商业") can't map to signals; skip.
			digits := 0
			alnum := 0
			for _, r := range raw {
				switch {
				case r >= '0' && r <= '9':
					digits++
					alnum++
				case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
					alnum++
				}
			}
			if alnum == 0 {
				return ""
			}
			if digits == 6 && alnum == 6 {
				return raw
			}
			if digits > 0 && alnum > digits {
				return raw // 含字母的代码（港美股/带后缀）
			}
			return ""
		}
		// 汇总去重后的代码候选（CleanedStocks + RelatedStocks 双来源）。
		for _, cs := range ev.CleanedStocks {
			if c := clean(cs); c != "" && !seen[c] {
				seen[c] = true
				codes = append(codes, c)
			}
		}
		for _, rs := range ev.RelatedStocks {
			if c := clean(rs); c != "" && !seen[c] {
				seen[c] = true
				codes = append(codes, c)
			}
		}
		return codes
	}
	// 逐个事件展开：同一代码多条新闻简报追加（供预期差按时间序取最新）。
	for _, ev := range events {
		if ev.Title == "" {
			continue
		}
		positive := ev.Score >= 0
		for _, code := range codeCandidates(ev) {
			m[code] = append(m[code], combat_agent.NewsBrief{
				Title:    ev.Title,
				Positive: positive,
				Time:     ev.Datetime,
				Score:    ev.Score,
				Level:    ev.Level,
			})
		}
	}
	return m
}

// enrichSignalsWithD1 为信号补全真实 D1 事件信息（区别于策略 Reason）：
// 从引擎最近一轮 D1 评分缓存（d1Scores[code].Score/Blocked/Reason）和新闻事件简报
// （newsBriefs[code] 的标题）回填 Signal.D1Score/D1Blocked/D1Reason/D1Event，
// 供前端"信号"列表单独展示 D1 事件分析，而不混入策略信号本身的原因。
// 复用各战法已扫描结果里的 D1 上下文，不额外调 LLM。
// English: backfills real D1 event info onto signals (distinct from the strategy Reason) — takes the
// latest D1 score cache (d1Scores[code].Score/Blocked/Reason) and news briefs (newsBriefs[code] titles)
// into Signal.D1Score/D1Blocked/D1Reason/D1Event, so the frontend signal list can show the D1 event
// analysis separately instead of mixing it into the strategy reason. Reuses existing D1 context; no new LLM call.
func enrichSignalsWithD1(sigs []combat_agent.Signal, d1Scores map[string]combat_agent.D1Score, newsBriefs map[string][]combat_agent.NewsBrief) {
	if len(sigs) == 0 {
		return
	}
	for i := range sigs {
		s := &sigs[i]
		// D1 事件标题（新闻归因）独立于 D1 评分缓存：即使 LLM D1 评分缺失/降级为 0，事件仍应展示。
		// English: the D1 event title (news attribution) is independent of the D1 score cache — even when the
		// LLM D1 score is missing or degraded to 0, the event should still be shown.
		if briefs := newsBriefs[s.Code]; len(briefs) > 0 {
			// 取与信号方向一致的事件标题（利好→做多；利空→做空），无匹配则取首条
			// English: pick a title matching the signal direction (bullish→long; bearish→short),
			// falling back to the first brief when none matches.
			pos := s.Direction == "做多"
			picked := ""
			for _, b := range briefs {
				if b.Positive == pos {
					picked = b.Title
					break
				}
			}
			if picked == "" {
				picked = briefs[0].Title
			}
			s.D1Event = picked
		}
		d1, ok := d1Scores[s.Code]
		if !ok {
			continue
		}
		// 回填 D1 评分缓存：带符号分数/是否明确利空（Score<0 派生，§NEWS-GATE 2026-11-12）/理由，前端据此展示 D1 独立评分。
		s.D1Score = d1.Score
		s.D1Blocked = d1.Score < 0
		s.D1Reason = d1.Reason
	}
}

// clusterEvents 事件聚簇：同方向且共享任一板块的事件合并为单条。// 簇内标题用" | "连接（最多保留 3 条），个股/相关股票去重合并，Score 取 |score| 最大者。
// 防止同一主题的多条快讯在信号流中刷屏。
func clusterEvents(events []newsagent.NewsEvent) []newsagent.NewsEvent {
	if len(events) < 2 {
		return events
	}
	// 为每个"板块+方向"维护簇索引：同板块不同方向的事件不得合并
	// （对抗制裁型上游利好/下游利空拆分事件方向相反，误合并会吞掉方向）。
	clusterOf := make(map[string]int)
	clusters := make([][]int, 0, len(events))
	assign := func(ev newsagent.NewsEvent) int {
		if ev.Level == "个股" {
			return -1 // 个股级事件不参与聚簇，各自独立
		}
		for _, sec := range ev.Sectors {
			key := sec + "|" + ev.Direction
			if idx, ok := clusterOf[key]; ok {
				return idx // 命中已有同板块同方向簇则归入该簇
			}
		}
		return -1 // 无共享板块，新建独立簇
	}
	for i, ev := range events {
		idx := assign(ev)
		if idx < 0 {
			idx = len(clusters)
			clusters = append(clusters, nil)
		}
		clusters[idx] = append(clusters[idx], i)
		for _, sec := range ev.Sectors {
			clusterOf[sec+"|"+ev.Direction] = idx
		}
	}

	// 同簇事件收口成一条对外事件：单条直接透传，多条才走下面的标题拼接与属性择优，
	// 避免同一利好被重复推成多条信号。
	out := make([]newsagent.NewsEvent, 0, len(clusters))
	for _, idxs := range clusters {
		if len(idxs) == 0 {
			continue
		}
		merged := events[idxs[0]]
		if len(idxs) == 1 {
			out = append(out, merged)
			continue
		}
		// 合并标题（最多3条）
		titles := []string{merged.Title}
		for _, i := range idxs[1:] {
			ev := events[i]
			if len(titles) < 3 && ev.Title != "" && !containsStr(titles, ev.Title) {
				titles = append(titles, ev.Title)
			}
			// 保留 |score| 最大的事件属性
			if absScore(ev.Score) > absScore(merged.Score) {
				merged.Score = ev.Score
				merged.Direction = ev.Direction
				merged.Reason = ev.Reason
				merged.EventType = ev.EventType
				merged.Level = ev.Level
			}
			merged.RelatedStocks = mergeStr(merged.RelatedStocks, ev.RelatedStocks)
			merged.CleanedStocks = mergeStr(merged.CleanedStocks, ev.CleanedStocks)
		}
		merged.Title = strings.Join(titles, " | ")
		out = append(out, merged)
	}
	if len(out) != len(events) {
		log.Printf("[engine] 事件聚簇: %d → %d 条", len(events), len(out))
	}
	return out
}

// applyEventDecay 板块事件衰减：同板块同方向事件在 H 小时内重复出现时，
// Score 乘以 0.5^(H/4)（1h→0.84, 2h→0.71, 4h→0.50, 8h→0.25），弱化重复消息。
// §E 修复：map 加锁（结构体注释声明 mu 保护全部可变字段，此字段是历史例外——并发
// 手动触发/测试即 fatal concurrent map read/write）+ 清理 >24h 过期键防慢性泄漏。
func (e *Engine) applyEventDecay(events []newsagent.NewsEvent) {
	now := time.Now()
	for i := range events {
		ev := &events[i]
		if ev.Level == "个股" || len(ev.Sectors) == 0 {
			continue
		}
		key := strings.Join(ev.Sectors, "+") + "|" + ev.Direction
		e.mu.Lock()
		if last, ok := e.sectorEventTimes[key]; ok {
			hours := now.Sub(last).Hours()
			if hours > 0 && hours < 24 {
				ev.Score *= math.Pow(0.5, hours/4)
				log.Printf("[engine] 事件衰减 %s(%s): 距上次%.1fh, score→%.2f", key, ev.Title, hours, ev.Score)
			}
		}
		// 惰性清理：衰减窗口仅 24h，过期条目已无作用
		for k, t := range e.sectorEventTimes {
			if now.Sub(t).Hours() >= 24 {
				delete(e.sectorEventTimes, k)
			}
		}
		e.sectorEventTimes[key] = now
		e.mu.Unlock()
	}
}

// enhanceFlag 读取信号/战法增强开关（§EnhanceConfig）。
// cfgMgr 为 nil（测试/最小装配）或未挂 Rules 时返回 false → 全部增强默认关闭、零行为变化。
// English: reads a signal/tactic enhancement toggle (§EnhanceConfig). Returns false when cfgMgr
// is nil or Rules is absent → all enhancements off by default.
func (e *Engine) enhanceFlag(get func(config.EnhanceConfig) bool) bool {
	e.mu.RLock()
	mgr := e.cfgMgr
	e.mu.RUnlock()
	if mgr == nil {
		return false
	}
	return get(mgr.Get().Enhance) // §0925EVE-D1：mgr.Rules 字段裸读改 mgr.Get() 加锁访问器
}

// applyAgeDecay 新闻时效衰减（§P1.1）：事件年龄按类型半衰期降权。
// 在汇聚点（out.valid 值副本）上次于重复事件衰减执行；过期事件 Score→0 由下游 6d
// 阈值过滤自然清除。开关 Enhance.NewsDecay 关闭时零操作。
// 注：固化回填（6a）事件也参与衰减——跨日旧事件会被正常淘汰，符合"过期事件不冒充新事件"。
// English: news time-decay (P1.1). Rewrites the score of each event copy by age/per-type
// half-life. Runs at the pipeline choke point after repeat-event decay; expired events (Score→0)
// are dropped by the downstream 6d threshold filter. No-op unless Enhance.NewsDecay is enabled.
// Note: freeze-backfilled (6a) events also decay, so stale cross-day events drop out naturally.
func (e *Engine) applyAgeDecay(events []newsagent.NewsEvent) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.NewsDecay }) {
		return
	}
	now := time.Now()
	for i := range events {
		ev := &events[i]
		orig := ev.Score
		ev.Score = ev.EffectiveScore(now)
		if ev.Score != orig {
			log.Printf("[engine][news漏斗] 时效衰减 %s(%s) age=%v: score %.2f→%.2f",
				ev.EventType, ev.Title, time.Since(parseEventTime(ev.Datetime)).Round(time.Second), orig, ev.Score)
		}
	}
}

// ensureImpactTable 懒建新闻影响率表（线程安全；Enhance.NewsImpact 关闭时无需创建）。
func (e *Engine) ensureImpactTable() *research.ImpactTable {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.impactTbl == nil {
		e.impactTbl = research.NewImpactTable(0)
	}
	return e.impactTbl
}

// applyNewsImpact 新闻影响率加权（§P2.1）：按"事件类型×当前情绪相位×方向"的历史影响中位
// 对事件分数乘 [0.7,1.3] 置信度乘子（样本不足回退 1.0，零行为变化）。开关 Enhance.NewsImpact
// 关闭时 no-op。English: news impact-rate weighting (P2.1) multiplies each event's score by the
// [0.7,1.3] confidence multiplier from historical median impact by type×phase×direction (1.0 when
// under-sampled). No-op unless Enhance.NewsImpact is on.
func (e *Engine) applyNewsImpact(events []newsagent.NewsEvent) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.NewsImpact }) {
		return
	}
	tb := e.ensureImpactTable()
	e.mu.RLock()
	phase := e.lastEmotionPhase
	e.mu.RUnlock()
	for i := range events {
		ev := &events[i]
		mul := tb.Confidence(ev.EventType, phase, ev.Direction)
		if mul == 1.0 {
			continue
		}
		orig := ev.Score
		ev.Score *= mul
		log.Printf("[engine][news漏斗] 影响率加权 %s(%s) 相位=%s 方向=%s 乘子=%.2f score %.2f→%.2f",
			ev.EventType, ev.Title, phase, ev.Direction, mul, orig, ev.Score)
	}
}

// RecordNewsImpact 摄入一条"新闻类型×相位×方向"的 5/30/60 分钟超额收益样本（§P2.1）。
// 由调度器/盘后回填调用；开关关闭时仍摄入（表一直累积，供后续开关启用即用），
// 但不影响当前打分。English: ingests one type×phase×direction excess-return sample for §P2.1.
// Called by the scheduler/EOD backfill; samples always accumulate (usable once the toggle is on)
// but do not affect scoring while disabled.
func (e *Engine) RecordNewsImpact(evType, phase, direction string, excess5, excess30, excess60 []float64, halfLifeObs float64) {
	tb := e.ensureImpactTable()
	tb.Update(evType, phase, direction, excess5, excess30, excess60, halfLifeObs)
}

// ImpactTableRef 返回影响率表用于持久化合并（Merge）——外部加载磁盘表后调用 Merge。
// 开关关闭或未初始化时返回 nil。English: returns the impact table for persistence/merge.
func (e *Engine) ImpactTableRef() *research.ImpactTable {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.impactTbl
}

// SectorLinkageLeaders 把当日涨停池折算为联动龙头列表（§P2.2）。
// 龙头定义复用 sector_agent.IsLeader（封单强度 × 连板高度）。
// English: converts today's limit-up pool into linkage leaders (P2.2), reusing IsLeader.
func (e *Engine) SectorLinkageLeaders(pool []data.LimitUpStock) []sector_agent.LinkageLeader {
	if len(pool) == 0 {
		return nil
	}
	out := make([]sector_agent.LinkageLeader, 0, len(pool))
	for _, s := range pool {
		out = append(out, sector_agent.LinkageLeader{
			Code:        s.Code,
			Name:        s.Name,
			Sector:      s.Industry,
			SealRatio:   s.SealRatio,
			BoardHeight: s.LianBan,
			ChangePct:   s.ChangePct,
		})
	}
	return out
}

// sectorLinkageObserve 板块联动观察钩子（§P2.2，观察版·零行为变化）：Enhance.SectorLinkage
// 开启时把当日涨停池折算为龙头列表写入 e.sectorLeaders。
// §F-7 状态标注（20260918 复核）：sectorLeaders 只写不读、FindLinkageCandidates 仅单测调用，
// 开关也不在任何 Web UI 暴露（只有配置项 enhance.sector_linkage_enabled，默认关）——
// 即"开与关对交易产出完全等价"。接入交易意图产出前不要依赖该开关。
// English: §P2.2 sector-linkage observation hook, observation-only: when
// Enhance.SectorLinkage is on it records today's leaders into e.sectorLeaders, which is
// written-but-never-read and FindLinkageCandidates has zero production callers; the switch has
// no Web UI surface (config key enhance.sector_linkage_enabled, off by default), so enabling it
// changes no trading output. Do not rely on it before candidates feed trading intent.
func (e *Engine) sectorLinkageObserve(pool []data.LimitUpStock) {
	if !e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.SectorLinkage }) || len(pool) == 0 {
		return
	}
	leaders := e.SectorLinkageLeaders(pool)
	var strong []sector_agent.LinkageLeader
	for _, ld := range leaders {
		if sector_agent.IsLeader(ld) {
			strong = append(strong, ld)
		}
	}
	if len(strong) == 0 {
		return
	}
	e.mu.Lock()
	e.sectorLeaders = strong
	e.mu.Unlock()
	log.Printf("[engine] §P2.2 板块联动观察：龙头 %d 只", len(strong))
	for i := 0; i < len(strong) && i < 5; i++ {
		log.Printf("[engine] §P2.2 龙头[%d] %s(%s) %s 封单比%.1f%% 连板%d",
			i, strong[i].Name, strong[i].Code, strong[i].Sector, strong[i].SealRatio, strong[i].BoardHeight)
	}
}

// tConfig 取本引擎的账号级 TConfig（§W-09：给"引擎级"的开关读数用，例如行情门总开关）。
//
// **只用于引擎级读数**，逐账号的执行参数一律走 `tParamsFor`（那边每个成员各自解析，
// 共享引擎下不会拿主成员的配置去给别人做 T，见 §W-03 的同源纪律）。共享引擎取主成员，
// 因为行情门是"这一台引擎跑的市场状态"，不是某个账号的偏好。
// English: account-level TConfig for engine-scoped reads (e.g. the regime gate master switch).
func (e *Engine) tConfig() config.TConfig {
	return e.sizingConfigFor(e.liveOwner()).T
}

// tRegimeGateEnabled T 行情门总开关（§W-09，默认 true）。
// 单独一个访问器而不是让调用方写 `e.tConfig().TRegimeGateEnabledOf()`：后者是**指针方法**，
// 而 tConfig() 返回值 ⇒ Go 会直接编译不过（"cannot call pointer method on config.TConfig"），
// 到那时最容易的"修法"是把它改成取地址再调，于是共享引擎的临时副本语义就悄悄变了。
func (e *Engine) tRegimeGateEnabled() bool {
	tc := e.tConfig()
	return tc.TRegimeGateEnabledOf()
}

// MarketStateObserve 市场状态机观察（§P2.3）：Enhance.MarketState 开启时按快照更新状态机的
// 牛/震荡/熊判定与仓位档位。喂入数据由调用方（主循环已有涨停池/连板/炸板等）装配。
// 返回当前状态与仓位档位上限。
//
// **§W-09 改动（行为分叉，务必看清）**：本函数现在有**两个**启用条件——
// `enhance.market_state_enabled`（定权用）与 `t.regime_gate_enabled`（T 行情门用，默认 true）。
// 任一为真都照跑 tracker，但**写回的目标字段不同**：
//   - `lastMarketState/lastMaxPosPct` 只在 enhance 开关为真时写（关闭时照旧清零，F2 不展示徽标）；
//   - `lastTMarketState/At/Votes/Total` 只要 tracker 跑过就写（T 门默认开，必须有自己的读数）。
//
// 分两个字段而不是共用一个，是为了让"给 T 开行情门"不会连带把全账户仓位打七折——见字段处注释。
// English: two enable conditions now (sizing switch vs T gate). Either runs the tracker, but results
// are written back to **different** fields so the T gate never leaks into position sizing.
func (e *Engine) MarketStateObserve(limitUpCount, ladderHeight int, breakRate, upRatio, ma20Slope, ma60Slope float64) (research.MarketState, float64) {
	stateOn := e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.MarketState })
	tRegimeOn := e.tRegimeGateEnabled()
	if !stateOn && !tRegimeOn {
		e.mu.Lock()
		e.lastMarketState, e.lastMaxPosPct = "", 0 // 状态机关闭：清缓存，F2 不展示状态徽标
		e.lastTMarketState, e.lastTMarketStateAt = "", time.Time{}
		e.mu.Unlock()
		return research.StateRange, 0
	}
	e.mu.Lock()
	if e.marketTracker == nil {
		e.marketTracker = research.NewStateTracker(research.StateConfig{})
	}
	tracker := e.marketTracker
	e.mu.Unlock()
	// §BUG-STATE：把**当日指数涨跌幅**作为第六票喂进状态机（此前状态机没有任何"当日价格"输入，
	// 于是"大盘急杀"在研判里不可见）。同时取研判质量（有效票/总票）供日志与安全阀。
	idxPct, _, _ := e.indexChangePctNow(time.Now())
	st := tracker.Observe(research.StateSnapshot{
		LimitUpCount:   limitUpCount,
		LadderHeight:   ladderHeight,
		BreakRate:      breakRate,
		UpRatio:        upRatio,
		IndexMA20Slope: ma20Slope,
		IndexMA60Slope: ma60Slope,
		IndexChangePct: idxPct,
	}, time.Now())
	cap := tracker.MaxPosPct()
	present, total := tracker.Quality()
	// §W-09：四个字段一次写完（同一个锁内），避免"状态与时间戳跨两次加锁"读出中间态。
	// 时间戳是 T 门的新鲜度门唯一依据（regimeBlock/accelReason 共用 tRegimeStale），
	// 少了它 T 门会拿几小时前的读数去关掉今天的 T。
	e.mu.Lock()
	e.lastStateVotes, e.lastStateVotesTotal = present, total
	e.lastTMarketState, e.lastTMarketStateAt = string(st), time.Now()
	e.lastTStateVotes, e.lastTStateVotesTotal = present, total
	if stateOn {
		e.lastMarketState, e.lastMaxPosPct = string(st), cap
	} else {
		// enhance 开关关闭但 T 门开着：定权字段保持清零（不清会让全账户仓位变七折）。
		e.lastMarketState, e.lastMaxPosPct = "", 0
	}
	e.mu.Unlock()
	// 质量必须一起打：2026-10-27 的教训是"结论看起来正常、其实是 2/6 票得出的"。
	if st != research.StateRange || present < total {
		log.Printf("[engine] §P2.3 市场状态=%s 仓位档=%.0f%% 研判质量=%d/%d 票（涨停%d 连板%d 炸板率%.0f%% 上涨占比%.0f%% MA20=%.4f MA60=%.4f 指数涨跌=%.2f%%）",
			st, cap*100, present, total, limitUpCount, ladderHeight, breakRate, upRatio, ma20Slope, ma60Slope, idxPct)
	}
	return st, cap
}
