package engine

import (
	"fmt"
	"log"
	"math"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// reportPoolDivergence 双跑背离记录（hithink vs 东财涨停数差异 >5% 时告警，供切换期观测）。
// English: records a >5% divergence between the hithink and EastMoney limit-up counts during the switch-over.
func (e *Engine) reportPoolDivergence(thsCount, emCount int) {
	base := emCount
	if thsCount > base {
		base = thsCount
	}
	if base == 0 {
		return
	}
	diff := thsCount - emCount
	if diff < 0 {
		diff = -diff
	}
	if float64(diff)/float64(base) > 0.05 {
		opslog.Logf("risk_pool", "涨停池双跑背离超5%% hithink=%d eastmoney=%d", thsCount, emCount)
	}
}

// emotionConfigured 报告情绪相位是否已配置（emotionCfg 非空即可能产出纠偏/硬闸，需拉涨跌家数）。
// English: whether the emotion phase is configured (a non-nil cfg means breadth may feed correction/gates).
func (e *Engine) emotionConfigured() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.emotionCfg != nil
}

// riskBreadth 取全市场涨/跌家数（§P1）：注入协调器且主源开时走降级链（东财主源→hithink 兜底→弃权），
// 否则直接东财 GetBreadth。valid=false 表示两源皆不可用，调用方必须弃权（不把失败当涨跌各半）。
// English: fetches market-wide up/down counts (P1) — via the coordinator fallback chain when hithink
// primary is on, else EastMoney GetBreadth directly. valid=false means both sources failed, so callers
// must abstain rather than treat a failure as a neutral 50/50.
func (e *Engine) riskBreadth() (up, down int, valid bool) {
	e.mu.RLock()
	dc, useHithink := e.coordinator, e.riskHithink
	e.mu.RUnlock()
	if useHithink && dc != nil {
		u, d, _, ok := dc.MarketBreadth(nil) // universe=nil：EM 失败且无全市场清单时直接弃权（THS 全量统计由上层按需传）
		return u, d, ok
	}
	if e.marketAPI == nil {
		return 0, 0, false
	}
	u, d, err := e.marketAPI.GetBreadth()
	if err != nil {
		return 0, 0, false
	}
	return u, d, true
}

// riskBreakRateTTL 炸板率缓存时长（§W-09）。60 秒的依据：主循环是分钟级，
// 一分钟内炸板率不会变；取 60 秒而不是更短，是因为它现在是**每轮都跑**（T 行情门默认开）。
const riskBreakRateTTL = 60 * time.Second

// riskBreakRate 真实炸板率（§P2）：炸板池数/(涨停池+炸板池)*100。炸板池仅 hithink 提供，
// 无协调器或取数失败时返回 NaN 弃权（绝不用 V1 的近似口径冒充实测）。
// English: true break rate = break/(limitUp+break)*100. The break pool is hithink-only; NaN abstain when
// no coordinator or on failure (never passing off the V1 approximation as measured).
func (e *Engine) riskBreakRate(limitUpCount int) float64 {
	now := time.Now()
	day := data.TradingDayDate(now)
	e.mu.RLock()
	dc, useHithink := e.coordinator, e.riskHithink
	cached := e.brkRateDay == day && now.Sub(e.brkRateAt) < riskBreakRateTTL
	cachedVal := e.brkRateVal
	e.mu.RUnlock()
	if cached {
		return cachedVal
	}
	if !useHithink || dc == nil {
		return math.NaN()
	}
	// 取数不在持锁区间内做（网络调用持有 e.mu 会把整台引擎卡住）。
	brk, err := dc.PoolLimitBreak("")
	val := math.NaN()
	if err == nil {
		if denom := limitUpCount + len(brk.Stocks); denom > 0 {
			val = float64(len(brk.Stocks)) / float64(denom) * 100
		}
	}
	e.mu.Lock()
	e.brkRateAt, e.brkRateVal, e.brkRateDay = now, val, day
	e.mu.Unlock()
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.brkRateVal
}

// indexMASlopes 指数 MA20/MA60 斜率（§P2，日级缓存：跨交易日才重算，避免每轮拉指数日K）。
// 取数失败/无源时缓存保持 NaN（弃权），不影响状态机其余维度投票。
// English: index MA20/MA60 slopes (P2) with a daily cache (recompute only on a new trading day). On
// failure/no-source the cached NaN persists (abstain), leaving the other state votes unaffected.
func (e *Engine) indexMASlopes() (float64, float64) {
	today := data.TradingDayDate(cntime.Now())
	e.mu.RLock()
	cached := e.maSlopeDay == today && e.maSlope20 == e.maSlope20 // 非 NaN 才算已缓存
	// 先在读锁内取缓存快照与行情源引用，未命中再拉取并回写缓存。
	m20, m60 := e.maSlope20, e.maSlope60
	market := e.marketAPI
	e.mu.RUnlock()
	if cached {
		return m20, m60
	}
	if market == nil {
		return math.NaN(), math.NaN()
	}
	s20, s60 := market.GetIndexMASlopes()
	e.mu.Lock()
	e.maSlopeDay, e.maSlope20, e.maSlope60 = today, s20, s60
	e.mu.Unlock()
	return s20, s60
}

// SetLongShortConfig 固化本引擎的做多/做空开关（共享引擎在构建时由注册表按共享组配置设置）。
// English: pins this engine's long/short toggles at build time (the registry sets them from the
// shared group's config so the engine doesn't need to re-read a specific account at runtime).
func (e *Engine) SetLongShortConfig(longEnabled, shortEnabled bool) {
	e.mu.Lock()
	e.longEnabled = longEnabled
	e.shortEnabled = shortEnabled
	e.mu.Unlock()
	if e.combatAgent != nil {
		e.combatAgent.SetShortEnabled(shortEnabled)
	}
}

// syncAccountConfig 将账号级配置应用到本引擎（仅独占引擎使用）：
//   - 做多/做空开关：按账号持久化的状态覆盖引擎内存开关
//   - 战法参数：热更新到本账号的 combat_agent（runner 按账号读取）
//
// 共享引擎（userID 为空）跳过——其配置已在构建时按共享组固化，所有共享账号配置一致，
// 因此任何设备读到同一份结果。
// English: applies this account's config to the engine (per-account non-shared engines only) — the
// account-persisted long/short toggles override the in-memory switches, and the account's strategy
// params are hot-reloaded into this account's combat agent. Shared engines (empty userID) skip this:
// their config was pinned at build time from the shared group, whose members all share one config.
func (e *Engine) syncAccountConfig() {
	e.mu.RLock()
	cfgMgr, userID := e.cfgMgr, e.userID
	// §WMQ-1：共享引擎(空 userID)热同步源回退 qmtCfgUserID（首建账号）；
	// 仍为空（无 QMT 控制器的表内共享）则维持旧跳过语义。
	qmtSrc := userID
	if qmtSrc == "" {
		qmtSrc = e.qmtCfgUserID
	}
	e.mu.RUnlock()
	if cfgMgr == nil || (userID == "" && qmtSrc == "") {
		return
	}
	// 账号级作战配置（多空开关/战法参数）仍仅独占引擎应用：共享引擎各成员配置在
	// 构建期固化，运行期混入任何单成员的账号级配置都会污染其他成员（保持原语义）。
	if userID != "" {
		ls := cfgMgr.GetLongShortConfigFor(userID)
		e.mu.Lock()
		e.longEnabled = ls.LongEnabled
		e.shortEnabled = ls.ShortEnabled
		e.mu.Unlock()
		// 把多空开关、D1 配置、仓位风控与战法参数同步到战斗代理（含止损/ATR 停损参数）。
		if e.combatAgent != nil {
			e.combatAgent.SetShortEnabled(ls.ShortEnabled)
			e.combatAgent.SetD1Config(cfgMgr.GetD1ConfigFor(userID))
			pos := cfgMgr.GetRulesFor(userID).Position
			e.combatAgent.SetPositionDailyDropPct(pos.DailyDropAlertPct)
			e.combatAgent.SetATRStop(pos.ATREnabled, pos.ATRStopMult)
			sc := cfgMgr.GetStrategyConfigFor(userID)
			if sc != nil {
				e.combatAgent.HotReload(sc)
			}
		}
	}
	// QMT 实盘配置热同步：每轮从配置管理器读取，控制器据此切换 enabled/mode/参数（5s 生效）。
	// 必须用账号级 GetQMTConfigFor（而非全局 GetRulesFor().QMT）：账号级覆盖优先，且可避免
	// Watch/Load 重置全局 m.Rules 后，把已开启的实盘链路短暂关掉（开关"秒关"的潜在根因）。
	// §GAP1.7 黑名单接线：Theme.BlackList 一并同步进下单守卫（此前仅死代码 risk.go 消费）。
	// English: hot-sync the per-user QMT config each cycle (GetQMTConfigFor, not the global
	// GetRulesFor().QMT) so a Load()-reset of the global rules can't transiently disable a live link.
	if c := e.QMTController(); c != nil && qmtSrc != "" {
		q := *cfgMgr.GetQMTConfigFor(qmtSrc)
		// §F-9（20260917 缺陷修复批）不再把 Theme.BlackList（板块名）并进个股黑名单：
		// 板块名永远匹配不到纯代码（CodeInBlacklist 无命中），实际拦截由 signalctl 两通道的
		// SectorBlacklist 独立生效（liveSignalPolicy/paperSignalPolicy 直读 Theme.BlackList）。
		// 旧并线只污染下单守卫黑名单语义（§GAP1.7 的历史补偿，风控死代码删除后失去意义）。
		// §QMT-PENDING 开关队列：普通配置变更只入队不立即生效，交易时段由 scoreCycle 的
		// ApplyPendingConfig 消费（重建 executor）。防止休市时配置立即翻转实盘行为。
		c.QueueConfigUpdate(q)
	}
	// §GAP5.1→§FIX-7(20260919)：日预算同步已从打分循环移除——LLM 客户端是进程级共享实例，
	// 各引擎按自己的 userRules 反复 SetBudgets 会互相覆盖（谁最后刷分谁说了算，且咨询/
	// 共享路径可能整体跳过，见旧守卫 engine.go:858）。预算现由配置装配（llmcfg.Resolve→New）
	// 与热更新（main.go SetLLMRecreate→SetBudgets）两条必经路径统一写入。
}

// tRegimeNow T 行情门的读数快照（§W-09）。返回状态串、读数时刻、研判票数。
//
// **只读 T 专属字段**（lastTMarketState*），绝不读 lastMarketState——那是定权的读数，
// 读它就等于把 `enhance.market_state_enabled` 这个全局开关重新绑回 T 门上，
// 于是"T 行情门默认开"又会变成"默认关"。见字段处注释与门禁 #27。
//
// 不复用 MarketEnvSnapshot：它返回 5 个值，取一个要解构 4 个弃用值，后人加字段时
// 最容易把顺序写反（本仓已经有过 EmotionPhase/MarketState 位置写反的历史）。
// English: T-gate reading snapshot; reads the T-only fields and never the sizing ones.
func (e *Engine) tRegimeNow() (state string, at time.Time, votes, votesTotal int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastTMarketState, e.lastTMarketStateAt, e.lastTStateVotes, e.lastTStateVotesTotal
}

// MarketEnvSnapshot 返回市场环境条（F2）所需的最近一轮快照：情绪相位 + 市场状态（关=空串）+ 仓位档
// + 风险档（空/Yellow/Red）+ 触发原因。纯读缓存加锁快照，不触发取数。
// English: returns the latest environment snapshot for the F2 status bar — emotion phase, market state
// (empty when the machine is off), position cap, risk tier (empty/Yellow/Red), and trigger reasons —
// read from cache under lock (no fetch).
func (e *Engine) MarketEnvSnapshot() (emotion, marketState string, maxPosPct float64, riskTier string, riskReasons []string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastEmotionPhase, e.lastMarketState, e.lastMaxPosPct, e.lastRiskTier, e.lastRiskReasons
}

// ── §DYN-SIZE 市场环境快照装配 ────────────────────────────────────────────────────

// SetAccountSizingProbe §DYN-SIZE：**替换**账户级读数探针（回看窗止损次数 / 权益回撤 / 总仓位占比）。
//
// 这是**覆盖缝**，不是唯一接线点：未调用时 `resolveAccountProbe` 会在实盘账本可用
// （`SetQMT` 注入过 `realStore`）时自动使用内置实现 `accountSizingProbe`（P6 起接通）。
// 两者都缺席（纯内存引擎 / 无实盘库）时 AccountState 保持零值 → 总仓位上限与权益回撤两个上限
// 因子**弃权**，连续止损熔断也不触发（WindowStopLosses=0 < 阈值）——即"没有账本就不假装有约束"。
// English: an override seam, not the only wiring point. When never called, resolveAccountProbe falls
// back to the built-in probe once a live book is available (wired by SetQMT since P6). With neither,
// AccountState stays zero and every account-level factor abstains — no ledger, no pretend constraints.
func (e *Engine) SetAccountSizingProbe(fn func(userID string) (stopLosses int, drawdown float64, totalPosPct float64, ok bool)) {
	e.mu.Lock()
	e.accountProbeFn = fn
	e.mu.Unlock()
}

// currentRegime §DYN-SIZE：返回本轮市场环境快照（3s 短 TTL，live/paper 策略装配共享同一份）。
// 主循环与 5s 循环在同一轮内多次装配策略时不会重复拉指数/宏观。
// English: this round's regime snapshot with a 3s TTL, shared by the live/paper policy snapshots.
func (e *Engine) currentRegime() signalctl.Regime {
	now := time.Now()
	e.mu.RLock()
	r := e.lastRegime
	fresh := !r.AsOf.IsZero() && now.Sub(r.AsOf) < 3*time.Second
	e.mu.RUnlock()
	if fresh {
		return r
	}
	r = e.assembleRegime(now)
	e.mu.Lock()
	e.lastRegime = r
	e.mu.Unlock()
	return r
}

// assembleRegime §DYN-SIZE：装配市场环境快照（每轮一次；昂贵读数走日级/短 TTL 缓存）。
// 任一读数不可得时保持零值/NaN（=弃权），绝不伪造成中性。
// English: assembles the regime snapshot once per round; expensive reads are cached; any missing
// reading stays zero/NaN (abstain) rather than a fabricated neutral.
func (e *Engine) assembleRegime(now time.Time) signalctl.Regime {
	// 1. 引擎缓存的状态机读数（主循环每轮刷新）。
	// §DEADLOCK-20261116：本临界区内**禁止**调用会再次拿 e.mu 的方法（emotionConfigured/
	// enhanceFlag 内部各自 RLock）。Go RWMutex 语义下，递归读者一旦撞上 writer-pending
	//（打分循环每 5s 的 SignalCtl 写锁就是常驻写者）即全引擎死锁：写者等外层读者、
	// 外层读者卡在嵌套 RLock 上放不掉、后续所有读者排队。2026-11-16 09:27 现网实录，
	// SIGQUIT 堆栈锤实（读者停在本函数锁内 e.enhanceFlag，写者等 e.mu 写锁 53 分钟）。
	// 故三个开关读数改为解锁后求值；combat 指针锁内快照、锁外解引用。
	// English: NEVER call e.mu-reacquiring helpers inside this critical section — a recursive
	// reader hitting writer-pending deadlocks the whole engine (verified in production on
	// 2026-11-16 via SIGQUIT dump). Evaluate the three toggles after RUnlock.
	e.mu.RLock()
	combat := e.combatAgent
	r := signalctl.Regime{
		AsOf:           now,
		EmotionPhase:   e.lastEmotionPhase,
		MarketState:    e.lastMarketState,
		MaxPosPct:      e.lastMaxPosPct,
		RiskTier:       e.lastRiskTier,
		BreadthUpRatio: e.lastUpRatio,
		// §DYN-SIZE v4（§1.4 关键输入缺失判定）：把"这一维是 owner 关掉的"与"这一维该有读数却没拿到"
		// 分开告诉 signalctl——只有后者才把目标仓位封顶半仓，否则关掉状态机就等于永久半仓。
		// English: distinguishes a deliberately disabled dimension from a blind spot; only the latter
		// caps the target position at 0.50.
	}
	if len(e.lastRiskReasons) > 0 {
		r.RiskReasons = append([]string(nil), e.lastRiskReasons...)
	}
	e.mu.RUnlock()
	// §REGIME-SEED（见字段处注释）：异步流水线还没跑完（或刚重启）时，用**当天**的风险档
	// 快照把这两个维度补上。只在对应维为空时补，绝不覆盖主循环刚算出来的新值。
	// English: seed the two sizing dimensions from today's persisted risk-tier row when the async
	// pipeline has not produced them yet; never overwrite a value the main loop just computed.
	e.applyRegimeSeeds(&r, now)
	r.EmotionEnabled = e.emotionConfigured()
	r.MarketStateEnabled = e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.MarketState })
	// §N6-RISK：Red 硬拦只由应急开关触发；默认走 tier_scales.Red 权重收束。
	r.RedBlockNewBuy = combat != nil && combat.RedBlockNewBuyOn()

	// 2~4. 指数 / 宏观 / 节前（各带缓存）——这三类读数与账号无关，全局缓存即可。
	// 账号级的定权配置与账本读数由 regimeForAccount 叠加（paper 通道是逐账号的）。
	e.fillIndexReadings(&r, now)
	// §FLOW-FACTOR-DAILY：当日资金流/量比读数（lazy seed + 按日缓存；缺值 NaN 弃权）。
	e.fillFlowReadings(&r, now)
	e.fillMacroEvents(&r, now)
	e.fillHoliday(&r, now)
	return r
}

// applyRegimeSeeds 把当日风险档快照里的两维读数补进 r 的**空字段**（§REGIME-SEED）。
//
// 为什么单独抽出来：这条腿有**两个**调用点——assembleRegime（新装配）与 regimeForAccount
// （overlayDynamicRegime 之后）。后者不是重复劳动：overlay 无条件用 last* 覆盖动态字段，
// 而 last* 在异步流水线跑完前是空串，会把种子又抹掉（现网 14:01:42 打种子、14:01:43 仍报盲区）。
// 只补空、绝不覆盖已有值；种子本身按日缓存，调用再密也只查一次库。
// English: fills only the EMPTY dimensions from today's seeded risk-tier reading; must run
// after the dynamic overlay or the overlay would wipe the seed right back to empty.
func (e *Engine) applyRegimeSeeds(r *signalctl.Regime, now time.Time) {
	if r == nil {
		return
	}
	if r.EmotionPhase != "" && r.MarketState != "" {
		return
	}
	seedEmo, seedState := e.todayRegimeSeed(now)
	if r.EmotionPhase == "" {
		r.EmotionPhase = seedEmo
	}
	if r.MarketState == "" {
		r.MarketState = seedState
	}
}

// todayRegimeSeed 当天风险档快照里已有的情绪相位/市场状态（§REGIME-SEED，只读一次/日）。
//
// 为什么需要：`lastEmotionPhase` / `lastMarketState` 的唯一写入点在异步 `Run` 流水线，
// 而 5s 打分循环不等它——重启后的头几分钟、或上游超时把某一轮拖到十几分钟时，
// 定权读到的是空串 + "这一维配置说启用"，于是被判成数据盲区（目标封顶 50%、当天不做 T）。
// 现网 2026-11-19 实测：13:41 重启后 250+ 条决策 MS=0.5，而当天 `market_risk_daily`
// 那行写着 情绪=高潮 / 状态=range —— 读数其实在库里，只是没人去拿。
//
// 边界（三条，都不许放宽）：
//  1. **只认当天**：跨日行绝不当种子（昨天的情绪不该给今天定权）；
//  2. 只补空，不覆盖（调用方判空后再填）；
//  3. 读失败/没有行 ⇒ 保持空，仍然按盲区走（假数据比盲区更贵）。
//
// English: one-read-per-day seed of the two sizing dimensions from today's risk-tier row.
func (e *Engine) todayRegimeSeed(now time.Time) (string, string) {
	day := data.TradingDayDate(now)
	e.mu.RLock()
	if e.regimeSeedDay == day {
		emo, st := e.regimeSeedEmotion, e.regimeSeedState
		e.mu.RUnlock()
		return emo, st
	}
	store := e.d1Store
	e.mu.RUnlock()
	if store == nil {
		// 没接研究库的引擎（纸面/影子档）读不到快照：缓存一个空结果，避免每 3s 空转。
		e.mu.Lock()
		e.regimeSeedDay, e.regimeSeedEmotion, e.regimeSeedState = day, "", ""
		e.mu.Unlock()
		return "", ""
	}
	emo, st := "", ""
	rows, err := store.ListMarketRiskDaily(day, day)
	if err != nil {
		log.Printf("[engine] §REGIME-SEED 读取当日风险档失败（按盲区处理，不伪造）day=%s: %v", day, err)
	}
	for _, row := range rows {
		if row.TradeDate != day {
			continue // 兜底：区间查询理论上不会带出别的日子，真带出来也一律拒收
		}
		if row.Emotion != "" {
			emo = row.Emotion
		}
		if row.MarketState != "" {
			st = row.MarketState
		}
	}
	e.mu.Lock()
	e.regimeSeedDay, e.regimeSeedEmotion, e.regimeSeedState = day, emo, st
	e.mu.Unlock()
	if emo != "" || st != "" {
		log.Printf("[engine] §REGIME-SEED 用当日风险档快照补定权读数：情绪=%q 状态=%q day=%s（异步流水线跑完前的空窗，不是新读数）",
			emo, st, day)
	}
	return emo, st
}

// regimeForAccount §DYN-SIZE：在市场环境快照（全局缓存）之上叠加**账号级**读数——
// 定权配置（该账号 Rules.Sizing）与账户账本（回看窗止损次数 / 权益回撤 / 总仓位占比）。
// English: overlays the per-account readings (sizing config + account ledger) on the cached,
// account-independent market regime.
func (e *Engine) regimeForAccount(uid string) signalctl.Regime {
	if uid == "" {
		uid = e.liveOwner()
	}
	r := e.currentRegime()
	// §A1（2026-10-22）：3 秒缓存只保留静态/昂贵读数；动态字段每次按最新 last* 覆盖，
	// 避免主循环更新后 dispatch 仍复用缓存里的旧情绪/风险档。
	// English: §A1 — the 3s cache keeps only static/expensive readings; dynamic fields are
	// overlaid from the latest last* on every call so dispatch never reuses stale risk state.
	e.overlayDynamicRegime(&r)
	// §REGIME-SEED 第二处（必须）：overlayDynamicRegime 无条件用 last* 覆盖动态字段，
	// 而 last* 在异步流水线跑完前是空串 ⇒ 它会把 assembleRegime 刚补上的种子又抹掉。
	// 现网实测（2026-11-19 14:01:42/43）：种子日志打了，紧接着仍报 dims 缺两维。
	e.applyRegimeSeeds(&r, cntime.In(e.nowTime()))
	r.SizeCfg = e.sizingConfigFor(uid)
	// §DYN-SIZE P5：两态止损偏移（只取市场态腿——逐持仓的个股/N形/做空豁免在 CheckPositionAlerts
	// 侧各自判定；这里回答的是"今天新开仓的止损线会被放宽多少"，供风险预算守恒缩仓）。
	offs := combat_agent.ComputeStopOffsets(combat_agent.StopOffsetInput{
		IndexChangePct:   r.IndexChangePct,
		IndexTrendBroken: r.IndexTrendBroken,
		StockChangePct:   math.NaN(), // 新开仓无个股语境 → 不做独立崩坏判定
	}, r.SizeCfg)
	r.StopLossOffsetPct = offs.SL
	r.BaseStopLossPct = e.disciplineStopLossPct(uid)
	if probe := e.resolveAccountProbe(); probe != nil {
		if sl, dd, tp, ok := probe(uid); ok {
			r.Account = signalctl.AccountState{WindowStopLosses: sl, EquityDrawdown: dd, TotalPosPct: tp}
		}
	}
	return r
}

// overlayDynamicRegime §A1 把主循环最新刷新的动态风险字段覆盖到快照上。
// 只覆盖“每轮会变”的字段；指数/宏观/节前等昂贵读数保持 currentRegime 缓存值不动。
// 一次 RLock 读齐，RedBlockNewBuy 每轮重读 agent（应急开关可能盘中翻转）。
// English: §A1 overlays the per-round dynamic risk fields onto the snapshot; expensive
// index/macro/holiday readings keep their cached values. One RLock for all dynamic fields;
// the Red emergency switch is re-read from the agent every round.
func (e *Engine) overlayDynamicRegime(r *signalctl.Regime) {
	if r == nil {
		return
	}
	e.mu.RLock()
	r.EmotionPhase = e.lastEmotionPhase
	r.MarketState = e.lastMarketState
	r.MaxPosPct = e.lastMaxPosPct
	r.RiskTier = e.lastRiskTier
	r.BreadthUpRatio = e.lastUpRatio
	if len(e.lastRiskReasons) > 0 {
		r.RiskReasons = append([]string(nil), e.lastRiskReasons...)
	} else {
		r.RiskReasons = nil
	}
	agent := e.combatAgent
	e.mu.RUnlock()
	r.RedBlockNewBuy = agent != nil && agent.RedBlockNewBuyOn()
}

// resolveAccountProbe §DYN-SIZE P6：取账户级读数探针。
//
// 优先级：**显式注入优先**（`SetAccountSizingProbe`，测试/宿主可替换），否则在实盘账本可用时
// 回落到内置实现 `accountSizingProbe`。这样"有没有账本"由引擎自己判断，宿主无需记得接线；
// 而显式注入永远是最高优先级，任何调用顺序都不会把测试缝顶掉。
// English: §DYN-SIZE P6 — resolves the account-reading probe: an explicit injection always wins,
// otherwise the built-in probe is used when the live book is available. Wiring the default here
// (instead of at the host) means "no ledger → abstain" is decided by the engine itself.
func (e *Engine) resolveAccountProbe() func(userID string) (int, float64, float64, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.accountProbeFn != nil {
		return e.accountProbeFn
	}
	if e.realStore != nil {
		return e.accountSizingProbe
	}
	return nil
}

// accountSizingProbe §DYN-SIZE P6 内置账户级读数探针：回看窗止损次数 / 权益回撤 / 总仓位占比。
//
// 回看窗：`stoploss_guard_window_days`（交易日）折算成自然日跨度（跨周末/长假不能按自然日硬算）。
// 回撤窗：独立取 `equityDrawdownLookbackDays` 交易日——回撤是"从高位下来的距离"，与"最近几次
// 止损"不是同一个时间尺度，复用止损窗会让回撤永远读不出（默认窗只有 1 个交易日）。
//
// ok=false 仅在**无实盘账本**时返回（整组弃权）；三个读数各自缺失时保持零值，由 signalctl 侧
// 逐因子弃权。任何查询失败都只影响它自己那一个读数，绝不把整组拉黑。
// English: the built-in probe. The stop-loss window comes from stoploss_guard_window_days (trading
// days → holiday-aware calendar span); the drawdown window is its own constant because "distance
// from a high" and "recent stop-outs" are different time scales. ok=false only when there is no
// live book at all; each reading abstains on its own when its own data is missing.
func (e *Engine) accountSizingProbe(uid string) (int, float64, float64, bool) {
	e.mu.RLock()
	st := e.realStore
	cm := e.cfgMgr
	e.mu.RUnlock()
	if st == nil {
		return 0, 0, 0, false
	}
	if uid == "" {
		uid = e.liveOwner()
	}
	cfg := config.DefaultSizingConfig()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil {
			cfg = rules.Sizing.WithDefaults()
		}
	}
	// 止损回看窗（交易日 → 自然日跨度；日历未加载时 TradingDaySpan 退化为按自然日近似，
	// 最坏情况窗口略窄——窗口窄只会让熔断更难触发，属安全方向）。
	// §MARKET-SCALE-ACCOUNT-CAP：今天与窗口全部按北京时间（cntime）计算，不依赖宿主机时区。
	now := cntime.In(e.nowTime())
	compact := data.TradingDayDate(now) // YYYYMMDD：交易日历口径（TradingDaySpan 的入参格式）
	today := now.Format("2006-01-02")   // YYYY-MM-DD：账本口径（fills.traded_at / real_equity_daily.day）
	guardSpan := data.TradingDaySpan(compact, cfg.StoplossGuardWindowDays)
	if guardSpan < 1 {
		guardSpan = cfg.StoplossGuardWindowDays
	}
	sinceDay := now.AddDate(0, 0, -guardSpan).Format("2006-01-02")
	sl, _, tp, ok := st.AccountSizingReadings(uid, sinceDay, today)
	if !ok {
		return 0, 0, 0, false
	}
	// 权益回撤用**独立窗**（见函数头注释）：AccountSizingReadings 里的回撤读的是止损窗
	// （默认仅 1 个交易日），对"从高位下来的距离"这个语义过窄，故此处按回撤窗重读。
	ddSpan := data.TradingDaySpan(compact, equityDrawdownLookbackDays)
	if ddSpan < 1 {
		ddSpan = equityDrawdownLookbackDays
	}
	ddSince := now.AddDate(0, 0, -ddSpan).Format("2006-01-02")
	if v, got, err := st.EquityDrawdown(uid, ddSince, today); err == nil && got {
		return sl, v, tp, true
	}
	return sl, 0, tp, true
}

// equitySnapThrottle 单账号权益快照最小写入间隔（默认 30s，测试可临时覆盖）。
// §MARKET-SCALE-ACCOUNT-CAP：打分循环 5s 一跳，若每轮落库会把写放大 6 倍；30s 一次已足够
// 跟踪日内回撤，同时同日 upsert 覆盖最新值。
var equitySnapThrottle = 30 * time.Second

// equitySnapFinalWindowHM 收盘窗（北京时间 HHMM，含端点）：窗内强制写一次当日终值并封日。
const (
	equitySnapFinalStartHM = 1455
	equitySnapFinalEndHM   = 1505
)

// recordDailyEquitySnapshot §DYN-SIZE P6 / §MARKET-SCALE-ACCOUNT-CAP：把每个成员账号
// 券商回报的账户权益按北京交易日落一个点（real_equity_daily），供账户权益回撤读数使用。
//
// 规则：
//   - 账号列表取 memberIDs()；空项/空 uid 回退 liveOwner，仍空则跳过（绝不落空账号）；
//   - 按账号 30s 节流；同日允许 upsert 覆盖最新值（不再"同日只写一次"）；
//   - 收盘窗 14:55–15:05 内强制写一次终值并置 final 标记，之后当日不再写（每账号每日一次）；
//   - 无实盘账本 / 券商尚未回报（总资产<=0/非有限）时静默跳过，不落伪零、不重置已有成功快照；
//   - cashAccount/store 调用一律在锁外（二者可能重入 e.mu），节流表读写锁内即取即放。
//
// English: per-account throttled equity snapshot with same-day upsert and a forced once-per-day
// final write inside the Beijing close window; skipped silently on missing/non-positive readings.
func (e *Engine) recordDailyEquitySnapshot() {
	e.mu.RLock()
	st := e.realStore
	e.mu.RUnlock()
	if st == nil {
		return
	}
	uids := e.memberIDs()
	if len(uids) == 0 {
		uids = []string{e.liveOwner()}
	}
	now := cntime.In(e.nowTime())
	day := now.Format("2006-01-02")
	hm := now.Hour()*100 + now.Minute()
	inFinalWindow := hm >= equitySnapFinalStartHM && hm <= equitySnapFinalEndHM
	for _, rawUID := range uids {
		uid := strings.TrimSpace(rawUID)
		if uid == "" {
			uid = strings.TrimSpace(e.liveOwner())
		}
		if uid == "" {
			continue
		}
		// 只读判定（锁内取快照后立即释放）：当日终值已写 ⇒ 当日不再写；
		// 非收盘窗且距上次写入不足节流窗 ⇒ 跳过；收盘窗内未写终值 ⇒ 强制放行一次。
		e.mu.RLock()
		lastAt := e.equitySnapAt[uid]
		snapDay := e.equitySnapDayByUser[uid]
		finalDay := e.equitySnapFinalDay[uid]
		e.mu.RUnlock()
		if snapDay == day && finalDay == day {
			continue
		}
		finalDue := inFinalWindow && finalDay != day
		if !finalDue && !lastAt.IsZero() && now.Sub(lastAt) >= 0 && now.Sub(lastAt) < equitySnapThrottle {
			continue
		}
		acc, err := e.cashAccount(uid)
		if err != nil || acc.TotalAsset <= 0 || math.IsNaN(acc.TotalAsset) || math.IsInf(acc.TotalAsset, 0) {
			continue // 券商未回报 → 本轮不落点（下一轮再试），绝不把"未知"写成 0
		}
		if err := st.RecordEquitySnapshot(uid, day, acc.TotalAsset); err != nil {
			log.Printf("[dynsize] 权益快照落库失败 user=%s day=%s: %v", uid, day, err)
			continue
		}
		e.mu.Lock()
		if e.equitySnapAt == nil {
			e.equitySnapAt = map[string]time.Time{}
		}
		if e.equitySnapDayByUser == nil {
			e.equitySnapDayByUser = map[string]string{}
		}
		if e.equitySnapFinalDay == nil {
			e.equitySnapFinalDay = map[string]string{}
		}
		e.equitySnapAt[uid] = now
		e.equitySnapDayByUser[uid] = day
		if finalDue {
			e.equitySnapFinalDay[uid] = day
		}
		e.mu.Unlock()
	}
}

// equityDrawdownLookbackDays 权益回撤的独立回看窗（交易日）。
// 取 60 个交易日（约一个季度）：短于此，"从高位下来"的读数会被单日噪声主导；
// 长于此，牛市早期的峰值会永久压制当前仓位。它不进配置——owner 需要的是"熔断该不该响"，
// 而不是又一个要调的旋钮；真需要改时改这个常量并留痕。
// English: the equity-drawdown lookback (trading days). 60 ≈ one quarter — shorter is noise-driven,
// longer lets an old peak suppress the position forever. Deliberately not configurable.
const equityDrawdownLookbackDays = 60

// disciplineStopLossPct 风险预算守恒的基准止损（该账号的纪律止损；<=0 时回退出厂默认）。
// 口径：实盘与模拟盘共用同一套纪律参数（config.Rules.Paper.Discipline 的注释已声明），
// 故这里只取一处，不做双通道分叉。
// English: the base stop for risk-budget conservation (the account's discipline stop, factory
// default as fallback). Live and paper share one discipline, so there is no per-channel split.
func (e *Engine) disciplineStopLossPct(uid string) float64 {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Paper.Discipline.StopLossPct > 0 {
			return rules.Paper.Discipline.StopLossPct
		}
	}
	return config.DefaultDisciplineConfig().StopLossPct
}

// disciplineTakeProfitPct 该账号的纪律止盈幅度%（反 T 否决门要算"现价距止盈线多远"）。
// §14.1（2026-12-10 取消固定止盈）：出厂默认已是 **0＝关闭**，此函数在未显式配置时返回 0 是
// 正确结果（调用侧 `if tpPct > 0` 才计入距离，见 intraday_t*.go）。否决门本身仍由止损腿撑住
// （`slPct <= 0 && tpPct <= 0` 才整体弃权，而 StopLossPct 出厂 7）。仅当账号显式配了正数止盈
// 才返回该值——**不要**为了"不让否决门虚设"把 0 抬回正数，那等于把止盈重新打开。
func (e *Engine) disciplineTakeProfitPct(uid string) float64 {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		if rules := cm.GetRulesFor(uid); rules != nil && rules.Paper.Discipline.TakeProfitPct > 0 {
			return rules.Paper.Discipline.TakeProfitPct
		}
	}
	return config.DefaultDisciplineConfig().TakeProfitPct
}

// sizingConfigFor 取该账号的定权配置（WithDefaults 补齐）；无配置管理器 → 出厂默认。
// English: the account's sizing config with defaults filled; factory default without a manager.
func (e *Engine) sizingConfigFor(uid string) config.SizingConfig {
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		// §A0（2026-10-22）：账号级专用键 → 账号旧 sizing → 全局；旧 position 字段桥接与
		// NormalizeLegacyTotalPosPct 已收进 config.GetSizingConfigFor，引擎不再自行拼装，
		// 保证面板 GET 与引擎读的是同一份 effective 配置。
		// English: §A0 — the manager owns the whole fallback chain (dedicated key → account legacy
		// → global → legacy position bridge), so the panel and the engine read one effective value.
		sc, _ := cm.GetSizingConfigFor(uid)
		return sc
	}
	return config.DefaultSizingConfig()
}

// fillIndexReadings 填充大盘涨跌幅（30s 短 TTL）与趋势破位（日级缓存）。
// 无行情源/取数失败 → NaN/false 弃权，绝不编造。
// English: fills the index change (30s TTL) and trend-break flag (daily cache); failures abstain.
func (e *Engine) fillIndexReadings(r *signalctl.Regime, now time.Time) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	trendDay, trendBroken := e.idxTrendDay, e.idxTrendBroken
	quoteDay, quotePct, quoteAt := e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt
	market := e.marketAPI
	e.mu.RUnlock()

	// 趋势破位：日级缓存（日内不变）。
	if trendDay != today {
		trendBroken = false
		if market != nil {
			trendBroken = market.IndexTrendBroken()
		}
		e.mu.Lock()
		e.idxTrendDay, e.idxTrendBroken = today, trendBroken
		e.mu.Unlock()
	}
	r.IndexTrendBroken = trendBroken

	// 涨跌幅：30s 短 TTL（盘中会变，但不能每轮打上游）。
	if quoteDay == today && !quoteAt.IsZero() && now.Sub(quoteAt) < 30*time.Second {
		r.IndexChangePct, r.IndexChangeDay = quotePct, quoteDay
		return
	}
	_ = market
	pct, day2, stale := e.indexChangePctNow(now)
	if stale {
		// 陈旧回退要可见：否则"用 10 分钟前的指数"这件事只活在一行 debug 日志里。
		log.Printf("[engine] §BUG-INDEX 指数涨跌幅为 last-known-good（主链失败）：%.2f%%", pct)
	}
	r.IndexChangePct, r.IndexChangeDay = pct, day2
}

// fillFlowReadings §FLOW-FACTOR-DAILY 装配当日资金流/量比读数进 Regime（2026-11-19 方案 B）。
//
// 两块数据源互不覆盖（owner 裁决③"取数分两块，云端为主"）：
//   - 量比腿：云端东财指数日 K（上证 1.000001 主、沪深300 1.000300 兜底），当日累计额
//     按已流逝交易分钟折算全天 → 双比值 → 量态 → delta；盘中随累计量刷新，30s TTL 重取。
//   - 资金流腿（§FLOW-MONEY 云端实现，60s TTL）：大盘取东财 fflow（secid=1.000001）当日累计
//     主力净额 ÷ 当日成交额 → delta，写 flow_factor_daily 四列（UpsertFlowMoneyOnly，不盖量比三列）；
//     板块逐票——GetSectorList 的净流入/成交额 → 各板块 delta，写 sector_flow_daily + 内存缓存，
//     逐票按行业名经 Controller.SetSectorDeltaFn 注入 Signal.Meta。
//   - 任一块缺值 → 对应字段 NaN 弃权（四象限/blend/硬闸 fail-open，零行为变更）。
//
// fail-closed：指数日 K 取数失败、最后一根非北京今日（断更）、盘前（折算会放大 240 倍）、
// 历史不足 5 根——任一命中量比腿整体弃权，绝不拿全市场 SUM 兜底（方案 A 已作废）。
// English: assemble today's flow/volume readings; volume leg from index daily K (30s TTL), money-flow
// leg from the store row; NaN abstain on any failure.
func (e *Engine) fillFlowReadings(r *signalctl.Regime, now time.Time) {
	today := cntime.DayOf(now)
	row := &store.FlowFactorDailyRow{TradeDate: today}

	// §FLOW-MONEY 资金流腿：60s TTL 到期则取东财 fflow 实时值写库（大盘进 flow_factor_daily、
	// 板块进 sector_flow_daily+内存缓存），再读当日行。盘前/取数失败自动弃权。
	e.fillFlowMoney(now)

	// 资金流腿：读当日行（有则取四列；读失败不动，保持 NaN 弃权）。
	if e.d1Store != nil {
		if stored, err := e.d1Store.GetFlowFactorDaily(today); err == nil && stored != nil {
			row.MarketFlowPct, row.SectorFlowPct = stored.MarketFlowPct, stored.SectorFlowPct
			row.FlowMarketDelta, row.FlowSectorDelta = stored.FlowMarketDelta, stored.FlowSectorDelta
		}
	}

	// 量比腿：30s TTL 缓存（盘中当日累计额在变，不能同日一次）。
	e.flowFactorMu.RLock()
	cachedAt, cached := e.flowFactorAt, e.flowFactorVolRow
	e.flowFactorMu.RUnlock()
	// §ADAPTIVE-THROTTLE §3.6.1：缓存窗口改问 registry（Fast 档 15s / Slow 90s / Floor 180s），
	// 未观测过时回落 flowFactorTTL 常量（今天的行为）。
	if cached != nil && now.Sub(cachedAt) < e.flowFactorTTLNow() && cached.TradeDate == today {
		row.RYest, row.RMa5, row.VolSurgeDelta = cached.RYest, cached.RMa5, cached.VolSurgeDelta
		applyFlowRow(r, row, today)
		e.updateSidePolicy(now, r)
		return
	}

	vol := e.seedFlowVolume(now)
	e.flowFactorMu.Lock()
	e.flowFactorAt, e.flowFactorVolRow = now, vol
	e.flowFactorMu.Unlock()
	if vol != nil {
		row.RYest, row.RMa5, row.VolSurgeDelta = vol.RYest, vol.RMa5, vol.VolSurgeDelta
		// 只写量比三列，不碰资金流四列（两块独立更新，互不盖 NULL）。
		if e.d1Store != nil {
			if uerr := e.d1Store.UpsertFlowVolumeOnly(*vol); uerr != nil {
				log.Printf("[engine] §FLOW-FACTOR-DAILY 量比写库失败: %v", uerr)
			}
		}
	}
	// 两块都无有效读数时不装配既有量能/资金流字段，但侧策略仍须推进：
	// 指数缺口可能独立有效，且全部关键输入缺失时必须在本地 fail-closed，不能随早退静默。
	if row.RYest == nil && row.FlowMarketDelta == nil && row.FlowSectorDelta == nil {
		e.updateSidePolicy(now, r)
		return
	}
	applyFlowRow(r, row, today)
	e.updateSidePolicy(now, r)
}

// flowFactorTTL 量比腿盘中取数缓存 TTL（对齐 indexChangePctNow 的 30s 短 TTL）。
const flowFactorTTL = 30 * time.Second

// seedFlowVolume 从云端指数日 K 算当日盘中量比（方案 B 的 seed 本体）。
// 三源降级（东财 push2 → push2his 镜像 → 新浪指数日 K）由 IndexAmountSeries 内部完成，
// 每源内上证主/沪深300兜底；当日根（末尾）必须日期=北京今日才折算；
// 前面 5 根为完整历史日（必须早于今日）。任一条不满足 → nil（弃权）。
// 单位自洽：一条序列整体来自一个源（东财 amount 元 / 新浪 volume 股），量比是同源相对值；
// 绝不跨源混用、不碰实时腿量额。Source 标记实际来源供复盘诊断。
func (e *Engine) seedFlowVolume(now time.Time) *store.FlowFactorDailyRow {
	seriesFn := e.indexAmountSeriesFn
	if seriesFn == nil && e.marketAPI != nil {
		seriesFn = e.marketAPI.IndexAmountSeries
	}
	if seriesFn == nil {
		return nil
	}
	today := cntime.DayOf(now)
	series, label, err := seriesFn(6, today)
	// §ADAPTIVE-THROTTLE §3.6.1：量比腿的上游 scope（东财指数日K / 新浪兜底）只喂观测，
	// 不改这里任何判据。abstain（不足 6 根 / 末根断更 / 折算不可用）**不算上游故障**，不降档。
	if err != nil {
		e.throttleRegistry().Observe(quoteFactorScope, data.Outcome{Fail: true})
	} else {
		e.throttleRegistry().Observe(quoteFactorScope, data.Outcome{OK: true})
	}
	if err != nil || len(series) < 6 {
		return nil // 三源两指数都取不到/不足 6 根/末根断更：弃权
	}
	e.observeSideGapSeries(now, series, today)
	last := series[len(series)-1]
	if last.TradeDate != today {
		return nil // 断更（日 K 最后一根不是今日）→ 弃权，绝不拿旧额冒充当日
	}
	// 历史 5 根按降序（T-1 在前）：从倒数第二根往前取 5 根。
	hist := make([]float64, 5)
	for i := 0; i < 5; i++ {
		bar := series[len(series)-2-i]
		if bar.TradeDate >= today {
			return nil // 历史根混入当日 → 口径污染，弃权
		}
		hist[i] = bar.Amount
	}
	rYest, rMa5, ok := signalctl.VolRatiosIntraday(now, last.Amount, hist)
	if !ok {
		return nil
	}
	state := signalctl.VolStateOf(rYest, rMa5)
	delta := signalctl.VolSurgeDeltaOf(state)
	src := "index_"
	if label != "" {
		src += label + "_"
	}
	src += "intraday" // 如 index_em:000001.SH_intraday / index_sina:000300.SH_intraday
	return &store.FlowFactorDailyRow{
		TradeDate:     today,
		RYest:         &rYest,
		RMa5:          &rMa5,
		VolSurgeDelta: &delta,
		Source:        src,
	}
}

// amountSeriesFnOrDefault 量能序列取数缝兜底：注入缝优先，nil 且 marketAPI 在位时用真源。
// 测试注入桩时 marketAPI 为 nil 也安全（返回 nil，调用方按弃权处理）。
func (e *Engine) amountSeriesFnOrDefault() func(n int, today string) ([]data.IndexAmountDay, string, error) {
	if e.indexAmountSeriesFn != nil {
		return e.indexAmountSeriesFn
	}
	if e.marketAPI != nil {
		return e.marketAPI.IndexAmountSeries
	}
	return nil
}

// flowMoneyTTL 资金流腿盘中取数缓存 TTL（60s：fflow 分时与板块 clist 实时，无需更频）。
const flowMoneyTTL = 60 * time.Second

// sectorAggMinBoards 板块聚合写库的最小样本数（§FLOW-SECTOR-AGG）。
//
// 为什么要有它：`sector_flow_pct / flow_sector_delta` 是"全市场板块"的聚合读数，
// 但上游随时可能只回一小撮板块（中继抖动、分页半截）。拿 2 个板块的净额冒充全市场，
// 会让 blend 的板块项**看着有值而方向是假的**——比 NULL 弃权贵得多。
// 取 20 的依据：东财行业板块实测 496 个，20 是"连零头都不到"的量级，
// 正常一轮远远超过，只有残缺回包才会掉到线下。
const sectorAggMinBoards = 20

// aggregateSectorFlow 把一轮板块读数压成两列聚合量的**纯函数**（无 IO、无锁）：
//
//	sector_flow_pct   = 净流入合计 ÷ 成交额合计 × 100   （与 market_flow_pct 同形态，可直接对比）
//	flow_sector_delta = 各板块 delta 的**等权均值**并夹到 [-1,1]（"多数板块的强度"）
//
// 为什么 delta 不用同一个加权合计：合计口径与大盘腿高度重合（板块成分本就覆盖全市场），
// 那样两列只是同一条腿的两种写法；等权均值才带"板块之间强弱是否一致"的结构信息。
//
// 弃权条件（任一命中即返回两个 nil ⇒ 库里落 NULL，blend 缺项 renormalize）：
// 成交额合计 ≤0 / 样本 < sectorAggMinBoards / 结果为 NaN。绝不返回 0 冒充"中性"。
func aggregateSectorFlow(netSum, amtSum, deltaSum float64, n int) (pct, delta *float64) {
	if amtSum <= 0 || n < sectorAggMinBoards {
		return nil, nil
	}
	p := netSum / amtSum * 100
	d := deltaSum / float64(n)
	if d > 1 {
		d = 1
	} else if d < -1 {
		d = -1
	}
	if math.IsNaN(p) || math.IsNaN(d) {
		return nil, nil
	}
	return &p, &d
}

// fillFlowMoney §FLOW-MONEY 资金流腿刷新（2026-11-19 云端实现，owner 裁决：大盘+逐票板块，60s TTL）。
//
//   - 大盘：IndexMoneyFlowToday（fflow secid=1.000001 klt=1 末根=当日累计主力净额，元，**行日期必须
//     =北京今日**——盘前/断更弃权）÷ 当日成交额（IndexAmountSeries 末根，同日同口径）→ FlowPctToDelta
//     → UpsertFlowMoneyOnly（只写资金流四列，不盖量比三列）。
//   - 板块：GetSectorList（clist f62 净流入 + f6 成交额，东财自归一 f184 交叉校验）→ 逐板块
//     FlowPctToDelta → UpsertSectorFlowDaily 留痕 + 内存 map[name]delta 供逐票注入。
//   - 全链 fail-closed：任一取数失败/日期不符 → 对应腿本轮弃权（不写库不清缓存），零行为变更。
//
// English: refresh the money-flow legs on a 60s TTL — index flow into flow_factor_daily (global),
// sector flows into sector_flow_daily + an in-memory map for per-stock injection; abstain on any failure.
func (e *Engine) fillFlowMoney(now time.Time) {
	// §A7-6（owner 2026-12-02 裁决，2026-12-03 施工）：市场级资金流是**一份**，不是每引擎一份。
	// 只有持 market_side_policy 租约的引擎写库（N 账号各写一遍同值既浪费上游，也让"谁写的"
	// 无法回答）；跟随者只读根级快照。空窗由上层维持 NaN 弃权，绝不编数。
	flowWriter := e.sideHolder(now)
	e.mu.RLock()
	proxy := e.flowProxy
	nodes := e.flowNodes
	e.mu.RUnlock()
	// marketAPI、两条取数缝与中继全空才跳过（测试注入桩时 marketAPI 为 nil 也必须能跑）。
	if e.marketAPI == nil && e.indexMoneyFlowFn == nil && e.sectorListFn == nil && proxy == nil && nodes == nil && !e.cloudFlowSourceAvailable() {
		return
	}
	today := cntime.DayOf(now)
	e.flowMoneyMu.RLock()
	at, day := e.flowMoneyAt, e.flowMoneyDay
	phaseArmed, phaseBase := e.flowPhaseArmed, e.flowPhaseBase
	e.flowMoneyMu.RUnlock()
	// §A8-5 相位错开：**只影响首次取数起点**（1:N 时 N 个引擎不许在同一秒打同一接口）。
	// 稳态仍是 base TTL，单账号部署的刷新节奏一个字节都不变。
	if !phaseArmed {
		e.flowMoneyMu.Lock()
		if !e.flowPhaseArmed {
			e.flowPhaseArmed, e.flowPhaseBase = true, now
		}
		phaseBase = e.flowPhaseBase
		e.flowMoneyMu.Unlock()
	}
	// §ADAPTIVE-THROTTLE：TTL 优先问 registry（健康提速 / 异常降速），未观测过回落旧 level 常量。
	// 相位错开的上界随之收缩（Fast 档 TTL=30s ⇒ 上界 10s），见 flowPhaseMaxSecFor。
	ttlNow := e.flowTTL()
	if ph := flowPhaseOffset(e.primaryMember(), ttlNow); ph > 0 && at.IsZero() && now.Sub(phaseBase) < ph {
		return
	}
	// §A8-3 降频：连续整轮失败把 TTL 抬到 180s / 600s（兜底探测，绝不归零＝不停摆）。
	if day == today && now.Sub(at) < ttlNow {
		return
	}

	// ① 大盘腿：当日累计主力净额 ÷ 当日成交额（同日同口径，缺任一即弃权）。
	// 取数优先级：单测注入缝 → 盒子中继（资金路选 A）→ 直连东财。中继失败时**必须**
	// 落回直连腿：广州对东财的 RST 是间歇性的（同日 ulist.np 成功过一次），一次失败
	// 就整天弃权等于把间歇抖动放大成结构性缺数。
	moneyFlowFn := e.indexMoneyFlowFn
	if moneyFlowFn == nil {
		direct := func() (*data.FlowDay, error) {
			if e.marketAPI == nil {
				return nil, fmt.Errorf("no market api")
			}
			return e.marketAPI.IndexMoneyFlowToday()
		}
		switch {
		case nodes != nil && e.marketAPI != nil:
			moneyFlowFn = func() (*data.FlowDay, error) {
				fd, err := nodes.IndexMoneyFlowToday()
				if err == nil && fd != nil {
					return fd, nil
				}
				e.flowAlertOnce("flownodes|index", func() {
					log.Printf("[engine] §FLOW-MONEY 节点链大盘取数失败（落回直连腿）: %v", err)
				})
				return direct()
			}
		case nodes != nil:
			moneyFlowFn = nodes.IndexMoneyFlowToday
		case proxy != nil && e.marketAPI != nil:
			moneyFlowFn = func() (*data.FlowDay, error) {
				fd, err := proxy.IndexMoneyFlowToday()
				if err == nil && fd != nil {
					return fd, nil
				}
				e.flowAlertOnce("flowproxy|index", func() {
					log.Printf("[engine] §FLOW-MONEY 盒子中继大盘取数失败（落回直连腿）: %v", err)
				})
				return direct()
			}
		case proxy != nil:
			moneyFlowFn = proxy.IndexMoneyFlowToday
		default:
			moneyFlowFn = direct
		}
	}
	// §FLOW-INGEST-PUSH：测试注入缝仍最先命中；生产路径先查云端完成态快照，miss 才走 legacy。
	mktSrcCloud := false
	if e.indexMoneyFlowFn == nil && e.cloudFlowSourceAvailable() {
		legacyMarketFn := moneyFlowFn
		moneyFlowFn = func() (*data.FlowDay, error) {
			if fd, ok := e.cloudMarketFlow(now, today); ok {
				mktSrcCloud = true
				return fd, nil
			}
			mktSrcCloud = false
			return legacyMarketFn()
		}
	}
	var mktPct, mktDelta *float64
	mktSample := sideFlowSample{}
	mktOK := false
	if fd, err := moneyFlowFn(); err == nil && fd != nil {
		if len(fd.Date) < 10 || fd.Date[:10] != today {
			log.Printf("[engine] §FLOW-MONEY 大盘 fflow 日期非今日（%s），弃权", fd.Date)
		} else if amtFn := e.amountSeriesFnOrDefault(); amtFn != nil {
			if series, label, serr := amtFn(2, today); serr == nil && len(series) >= 2 && data.IndexAmountIsCNY(label) {
				amt := series[len(series)-1].Amount
				d := signalctl.FlowPctToDelta(fd.MainNet, amt)
				if !math.IsNaN(d) {
					pct := fd.MainNet / amt * 100
					mktPct, mktDelta = &pct, &d
					// Delta 必须在**构造时**就带上：observe 只从第三参重新赋值，
					// 而 sampleSideFlow 的大盘分支传的就是 mkt.Delta（同一个数，两处同源）。
					mktSample = sideFlowSample{Net: fd.MainNet, Amount: amt, Source: label, At: now, Delta: d}
					mktOK = true
				}
			}
		}
	}

	// §A8-4 同日 LKG：大盘腿本轮没拿到值时，允许用**年龄 ≤10 分钟**的最后成功值顶上。
	// 三条边界：① 超窗一律弃权（NaN，与今天逐字节一致）；② 必须打 source=lkg + market_stale；
	// ③ **不喂侧策略采样器**——侧策略要的是活读数，陈旧值混进 30 分钟桶会误导 13:00 的 latch
	//    （所以 mktOK 保持 false，只有写库/展示用的 mktPct/mktDelta 被填上）。
	freshMktOK := mktOK
	mktStale := false
	if !freshMktOK && e.flowLKGWithinAge(now, today) {
		e.flowMoneyMu.RLock()
		okLKG, pctL, dL := e.flowLKFMktOK, e.flowLKFMktPct, e.flowLKFMktDelta
		e.flowMoneyMu.RUnlock()
		if okLKG {
			p, d := pctL, dL
			mktPct, mktDelta = &p, &d
			mktStale = true
			e.markFlowMktLKG(now)
		}
	}
	if freshMktOK {
		if mktSrcCloud {
			e.markFlowMktFreshSrc("cloud")
		} else {
			e.markFlowMktFresh()
		}
	}

	// ② 板块腿：全市场行业板块净流入/成交额 → delta；单次遍历同时进内存缓存与留痕。
	// 无成交/无净流入读数的板块 → 弃权（不进缓存不写库）；写库失败只打日志不影响消费面（内存为准）。
	// 取数优先级同上：注入缝 → 盒子中继 → 直连东财（中继失败必须落回直连，理由同 ①）。
	sectorFn := e.sectorListFn
	if sectorFn == nil {
		directSectors := func() ([]data.SectorInfo, error) {
			if e.marketAPI == nil {
				return nil, fmt.Errorf("no market api")
			}
			// §A8-1：单飞 + 有界重试。N 个引擎同刻要同一份板块表时只打一次上游。
			return e.marketAPI.SectorListFlow()
		}
		switch {
		case nodes != nil && e.marketAPI != nil:
			sectorFn = func() ([]data.SectorInfo, error) {
				list, err := nodes.SectorList("")
				if err == nil && len(list) > 0 {
					return list, nil
				}
				e.flowAlertOnce("flownodes|sector", func() {
					log.Printf("[engine] §FLOW-MONEY 节点链板块列表失败（落回直连腿）: %v", err)
				})
				return directSectors()
			}
		case nodes != nil:
			sectorFn = func() ([]data.SectorInfo, error) { return nodes.SectorList("") }
		case proxy != nil && e.marketAPI != nil:
			sectorFn = func() ([]data.SectorInfo, error) {
				list, err := proxy.SectorList("")
				if err == nil && len(list) > 0 {
					return list, nil
				}
				e.flowAlertOnce("flowproxy|sector", func() {
					log.Printf("[engine] §FLOW-MONEY 盒子中继板块列表失败（落回直连腿）: %v", err)
				})
				return directSectors()
			}
		case proxy != nil:
			sectorFn = func() ([]data.SectorInfo, error) { return proxy.SectorList("") }
		default:
			sectorFn = directSectors
		}
	}
	if e.sectorListFn == nil && e.cloudFlowSourceAvailable() {
		legacySectorFn := sectorFn
		sectorFn = func() ([]data.SectorInfo, error) {
			if list, ok := e.cloudSectorFlow(now, today); ok {
				return list, nil
			}
			return legacySectorFn()
		}
	}
	secMap := map[string]float64{}
	// §FLOW-SECTOR-AGG（owner 2026-11-20「看能不能拿到」）：板块腿的两列聚合量。
	// netSum/amtSum 是**加权合计**（与大盘腿同形态，可直接对比）；
	// deltaSum/nDelta 是**各板块 delta 的等权均值**（"多数板块的强度"）。
	// 两者刻意不同口径：合计口径与大盘腿高度重合，等权均值才带结构信息。
	var netSum, amtSum, deltaSum float64
	var nDelta int
	if sectors, err := sectorFn(); err == nil && len(sectors) > 0 {
		for _, s := range sectors {
			if s.Name == "" || s.Turnover <= 0 || s.NetInflow == 0 {
				continue
			}
			d := signalctl.FlowPctToDelta(s.NetInflow, s.Turnover)
			if math.IsNaN(d) {
				continue
			}
			secMap[s.Name] = d
			netSum += s.NetInflow
			amtSum += s.Turnover
			deltaSum += d
			nDelta++
			if e.d1Store != nil && flowWriter {
				if uerr := e.d1Store.UpsertSectorFlowDaily(store.SectorFlowDailyRow{
					TradeDate: today, Sector: s.Name, NetInflow: s.NetInflow, Amount: s.Turnover, Delta: d,
				}); uerr != nil {
					log.Printf("[engine] §FLOW-MONEY 板块写库失败 %s: %v", s.Name, uerr)
				}
			}
		}
	}

	// 板块聚合 → flow_factor_daily 的 sector_flow_pct / flow_sector_delta。
	// 抽成纯函数（aggregateSectorFlow）以便离线验算；样本不足一律弃权（NULL）。
	secPct, secDelta := aggregateSectorFlow(netSum, amtSum, deltaSum, nDelta)

	// §SIDE-FLOW-FALLBACK 2026-11-27：只要本轮聚合有效，就把落库口径的板块合计
	// 记进侧策略缓存——与走哪条腿、写库是否成功无关。写库失败只打日志，别把缓存也弄丢。
	// 聚合无效（nBoards<20 / NaN）时**不许**写：那会用垃圾覆盖上一次的有效读数。
	if secPct != nil && finiteSideFloat(*secDelta) && finiteSideFloat(netSum) && finiteSideFloat(amtSum) {
		aggDelta := signalctl.FlowPctToDelta(netSum, amtSum)
		if finiteSideFloat(aggDelta) {
			e.sideMu.Lock()
			e.sideFlow.AggDelta, e.sideFlow.AggNet, e.sideFlow.AggAmount = aggDelta, netSum, amtSum
			e.sideFlow.AggAt = now
			e.sideMu.Unlock()
		}
	}

	// ③ 侧策略采样：**两条腿之后、单一调用点**（§SIDE-FLOW-PROXY 2026-11-26）。
	// 注意传的是 mktOK（新鲜态），LKG 值不喂采样器——侧策略要活读数。
	e.sampleSideFlow(now, mktSample, mktOK, netSum, amtSum, nDelta)

	// §A8-4：把本轮**新鲜**的成功值记进同日 LKG（失败轮不覆盖，否则 LKG 会被自己的失败洗掉）。
	e.storeFlowLKG(now, today, mktPct, mktDelta, secPct, secDelta)

	// 板块逐票 map 的保留策略：本轮没拿到时，≤flowLKGMaxAge 的旧表继续用（并标 lkg），
	// 超窗或跨日一律清空——"取不到就弃权"的既有语义只被"短窗内沿用"这一条放宽，且放宽有界。
	freshSecOK := nDelta > 0
	secStale := false
	if !freshSecOK && e.sectorMapWithinAge(now, today) {
		e.flowMoneyMu.RLock()
		okLKG, pctL, dL := e.flowLKFSecOK, e.flowLKFSecPct, e.flowLKFSecDelta
		e.flowMoneyMu.RUnlock()
		if okLKG {
			p, d := pctL, dL
			secPct, secDelta = &p, &d
			secStale = true
		}
	}

	// ④ 大盘 + 板块聚合写库（资金流四列专用写口；量比三列不受影响）。
	// 两条腿任一有值就写：板块拿到而大盘没拿到时，也要让板块腿留在账上（缺哪个就 NULL 哪个）。
	// §A8-4：用了 LKG 就必须在 source 上留痕（列面是现成的"读数来自哪"），不许静默旧值。
	if e.d1Store != nil && !flowWriter && (mktDelta != nil || secDelta != nil || len(secMap) > 0) {
		// 跟随者本轮有可写数据但按租约让出写库权——按**轮**计一次（不是按板块计），
		// 让"跳过了多少轮"可从 /api/status.flow 回答，而不是只从日志里数。
		e.flowWriterSkipped.Add(1)
	}
	if e.d1Store != nil && flowWriter && (mktDelta != nil || secDelta != nil) {
		// §ADAPTIVE-THROTTLE §5.5：写库最小间隔 15s（同一 day）。TTL 缩短只该加快取数，
		// 不该让 upsert 次数翻倍；内存值已是最新，读面不受影响。判据在写口第一行。
		if !e.flowWriteDue(now, today) {
			e.flowWriteSkipped.Add(1)
		} else if uerr := e.d1Store.UpsertFlowMoneyOnly(store.FlowFactorDailyRow{
			TradeDate: today, MarketFlowPct: mktPct, FlowMarketDelta: mktDelta,
			SectorFlowPct: secPct, FlowSectorDelta: secDelta,
			Source: flowMktSourceTag(mktStale || secStale),
		}); uerr != nil {
			log.Printf("[engine] §FLOW-MONEY 大盘/板块写库失败: %v", uerr)
		} else {
			e.markFlowWrite(now, today)
		}
	}

	// §A8-3：整轮成败驱动降频。判据是**两条腿都没拿到新鲜值**——只缺一条仍是可用态。
	e.noteFlowRound(freshMktOK || freshSecOK)

	e.flowMoneyMu.Lock()
	e.flowMoneyAt, e.flowMoneyDay = now, today
	if freshSecOK {
		e.sectorDeltaDay, e.sectorDeltaMap, e.sectorDeltaAt = today, secMap, now
	} else if !secStale {
		// 旧表已超窗：清空，让 sectorDeltaFor 明确弃权（不留"看着有值"的残表）。
		e.sectorDeltaDay, e.sectorDeltaMap, e.sectorDeltaAt = today, nil, time.Time{}
	}
	e.flowMoneyMu.Unlock()
}

// sectorDeltaFor 逐票板块 delta 解析（注入 Controller.sectorDeltaFn）：
//  1. **连接键优先取 `sector_map`**（生产者经盒子中继取的东财板块名，与 secMap 的键同源）；
//  2. 表里没有这只票（或当日表缺失）才退回 `industryFn`（东财直连 `f127`，广州对它被 RST，
//     所以生产环境这条兜底几乎总是空——保留它是为了"有直连的部署"零回归）。
//
// 为什么第一条必须存在：只用 industryFn 时，广州侧恒取不到名字 ⇒ 这条腿恒弃权，
// 而读数上没有任何报错（blend 静默 renormalize 到两项）。11-20 现场即是此形态。
// 任何一环缺失 → (0,false) 弃权（blend 缺项 renormalize，绝不猜 0）。
func (e *Engine) sectorDeltaFor(code string) (float64, bool) {
	if code == "" {
		return 0, false
	}
	now := time.Now()
	// 1) 连接键：今日 sector_map 优先（同一份表载体也在用，避免两条腿各算一版）。
	e.mu.RLock()
	sm := e.sectorMap
	e.mu.RUnlock()
	name := ""
	if sm != nil {
		if n, ok := sm.Lookup(code, cntime.DayCompactOf(now)); ok {
			name = n
		}
	}
	// 2) 兜底：东财直连的 f127（非空优先；未装配时 nil→marketAPI.GetStockIndustry）。
	if name == "" {
		industryFn := e.industryFn
		if industryFn == nil && e.marketAPI != nil {
			industryFn = e.marketAPI.GetStockIndustry
		}
		if industryFn != nil {
			name = industryFn(code)
		}
	}
	if name == "" {
		return 0, false
	}
	today := cntime.DayOf(now)
	e.flowMoneyMu.RLock()
	day, m := e.sectorDeltaDay, e.sectorDeltaMap
	e.flowMoneyMu.RUnlock()
	if day != today || m == nil {
		return 0, false
	}
	d, ok := m[name]
	if !ok || math.IsNaN(d) {
		return 0, false
	}
	return d, true
}

// prevTradingDay 返回 base（紧凑 YYYYMMDD）之前最近的交易日。
// ★ 不能写 data.AddTradingDays(base, -1)：那个函数只支持 n>=0（trade_time.go:375 的
//
//	`for added < n` 对负数一次都不进，直接原样返回 base），窗口会悄悄退化成"只认今天"。
//	这里用导出的 data.IsTradingDay 往回走，最多回看 15 个自然日（足够跨春节长假）。
//
// English: walk back to the previous trading day; AddTradingDays only supports n>=0.
func prevTradingDay(base string) string {
	t, err := time.ParseInLocation("20060102", base, cntime.Loc)
	if err != nil {
		return base
	}
	for i := 1; i <= 15; i++ {
		if d := t.AddDate(0, 0, -i); data.IsTradingDay(d) {
			return d.Format("20060102")
		}
	}
	return base
}

// quadrantObsFresh 观测日是否"今天或上一交易日"。
// 窄窗口是刻意的：更宽的窗口会让上周的退潮继续压今天的仓（§SIDE-FLOW 同族静默失效）。
// 两档都必须有：开盘后第一轮烘焙跑过 ⇒ day==base；第一轮之前/隔夜 ⇒ day==prevTradingDay(base)。
// English: fresh means today OR the previous trading day — a deliberate narrow window.
func quadrantObsFresh(day, base string) bool {
	return day != "" && (day == base || day == prevTradingDay(base))
}

// sectorStateSnapshot 板块四象限观测快照（观测日 + 板块→state）。
// ★ 必须读 e.realStore（live.db）——sector_quadrant_obs 由烘参脚本写进 live.db，
//
//	读错库（d1Store/researchDB=trading.db）会让板块因子对全体票 100% 弃权而读面看不出来。
//
// 缓存判据是"新鲜则一直用、陈旧则最多 60 秒重试一次"，不是"按 day 永久缓存"：
// 盘前 MAX(day) 还停在上一交易日，08:45 首轮烘焙会把它写成今天，永久缓存要等进程重启才看见。
// English: reads live.db; caches until stale then retries at most once a minute (never pins a stale day).
func (e *Engine) sectorStateSnapshot() (string, map[string]string) {
	if e.realStore == nil {
		return "", nil // 未装配 live.db：弃权（读面 sectors=0 可与"表里没这块"区分）
	}
	base := data.TradingDayDate(cntime.Now())
	e.flowMoneyMu.RLock()
	day, m, at := e.sectorStateDay, e.sectorStateMap, e.sectorStateAt
	e.flowMoneyMu.RUnlock()
	// 新鲜（今天/上一交易日）→ 直接用；其余情况 60 秒内读过就复用（限速，防每笔票打一次库）。
	// ★ 限速判据**不能**写成 `m != nil && (...)`：读库一直失败时 m 恒 nil，那会在每一笔票上重打库。
	if (m != nil && quadrantObsFresh(day, base)) || time.Since(at) < time.Minute {
		return day, m
	}
	d, rows, err := e.realStore.SectorQuadrantObsLatest()
	now := time.Now()
	if err != nil {
		// 读库失败：保留上次好值（可能是空），只推进重试时刻——失败也限速，且不把好表清掉。
		e.flowMoneyMu.Lock()
		e.sectorStateAt = now
		e.flowMoneyMu.Unlock()
		return day, m
	}
	by := make(map[string]string, len(rows))
	for _, o := range rows {
		if o.Sector == "" || o.State == "" {
			continue // 空板块名/空 state 都不猜（后者与"该板块没有观测行"同档）
		}
		by[o.Sector] = o.State
	}
	e.flowMoneyMu.Lock()
	e.sectorStateDay, e.sectorStateMap, e.sectorStateAt = d, by, now
	e.flowMoneyMu.Unlock()
	return d, by
}

// quadSectorCodeMap 象限腿的连接键：6 位码 → 板块名（live.db.sector_members，L2 优先、csrc 回落）。
//
// 为什么必须单独一份（§14.7 缺口 B，2026-12-09 实读）：`sector_members` 在同步源不可用时
// 回落证监会门类（`level='L2'` 但 `source='csrc'`，板块名 "C15酒、饮料和精制茶制造业"），
// 而 `sector_quadrant_obs.sector` 与 `params.sector_state` 的键**就是这份名字**（烘参读同一条
// SELECT）。此前这里走 `data.SectorMapCache`（东财名 "黄金/饲料"）⇒ 两侧不同源，第 7 因子对
// 买入侧 100% 弃权，读面只有安静的"弃权"。资金流板块腿不能跟着换：它 join 的
// `sector_flow_daily.sector` 是东财名。
//
// 缓存：5 分钟 TTL（sector_members 一天由同步腿写一次，读 5.5 千行是毫秒级；按 day 永久缓存
// 会让 08:20 的同步在当天剩余时间里不可见）。失败同样推进 at：读不到时每 5 分钟才重试一次，
// 不在每笔票上重打库。
// English: the quadrant leg's join key from sector_members (L2 before the CSRC fallback), 5-minute TTL.
func (e *Engine) quadSectorCodeMap() map[string]string {
	if e.realStore == nil {
		return nil // 未装配 live.db：弃权（与"表里没这只票"分档）
	}
	e.flowMoneyMu.RLock()
	m, at := e.quadSectorMap, e.quadSectorAt
	e.flowMoneyMu.RUnlock()
	if m != nil && time.Since(at) < 5*time.Minute {
		return m
	}
	nm, err := e.realStore.SectorCodeMap()
	now := time.Now()
	e.flowMoneyMu.Lock()
	e.quadSectorAt = now
	if err == nil {
		e.quadSectorMap = nm
	}
	e.flowMoneyMu.Unlock()
	if err != nil {
		return m // 保留上次好值（可能是空），失败不清表
	}
	return nm
}

// sectorQuadrantDeltaFor code -> 板块四象限 delta。
// 四段任一不成立即弃权（返回 ok=false）：连接键 / 板块名 / 象限观测 / 观测新鲜度。
// 绝不返回 (0,true) 冒充中性 —— 那是把"不知道"写成"板块横盘"（sectorDeltaFor:8259 同款边界）。
// English: four gates, any failure abstains; never returns (0,true) to fake neutrality.
func (e *Engine) sectorQuadrantDeltaFor(code string) (float64, bool) {
	if code == "" {
		return 0, false
	}
	now := time.Now()
	// 1) 连接键：**象限腿单独一份**（sector_members，与 sector_state 同源）。
	//    先查 csrc/东财同源的这份；缺了才回落日烘的东财 sector_map（source='em' 时两者同名，
	//    回落等价；csrc 回落态下那份查不到就弃权，正是要的行为）。
	name := ""
	if cm := e.quadSectorCodeMap(); cm != nil {
		name = cm[pureTsCode(code)]
	}
	if name == "" {
		e.mu.RLock()
		sm := e.sectorMap
		e.mu.RUnlock()
		if sm != nil {
			// §KLINE-ASOF 同族（2026-12-12）：日期基准必须与观测新鲜度**同一口径**（TradingDayDate，
			// 周末/节假日回退到最近交易日）。此前这里用 cntime.DayCompactOf(now)（自然日不回退）：
			// 周六运行时会按 12-12 去查只在 12-11 烘过的 sector_map ⇒ 查不到 ⇒ 板块因子对全体票
			// 静默弃权，而读面只显示"没有板块读数"。生产者（pregen_sector_map_gz.py / 烘参脚本）
			// 写的是自然日；交易日两者相等，周末/节假日只有 TradingDayDate 才能命中最后一次产出。
			if n, ok := sm.Lookup(code, data.TradingDayDate(now)); ok {
				name = n
			}
		}
	}
	if name == "" {
		return 0, false // 刻意**不**落东财直连兜底：那条腿是给资金流用的，象限表只认日烘的表
	}
	// 2) 象限观测：观测日够新（今天/上一交易日）就一直用（不是滑动 TTL —— obs 一天只写一次）。
	//    obs.day 是**紧凑** YYYYMMDD，所以新鲜度基准也必须用紧凑形态。
	day, bySector := e.sectorStateSnapshot()
	base := data.TradingDayDate(now) // 紧凑 YYYYMMDD；周末/节假日自动回退（trade_time.go:364）
	if day == "" || !quadrantObsFresh(day, base) {
		return 0, false
	}
	st, ok := bySector[name]
	if !ok || st == "" {
		return 0, false // 表里有该板块但 state 为空串：同样不猜
	}
	return signalctl.SectorQuadrantDeltaOf(st) // 未知 state → (0,false)
}

// applyFlowRow 把一行日级读数填进 Regime；NULL→NaN（弃权口径与字段注释一致）。
func applyFlowRow(r *signalctl.Regime, row *store.FlowFactorDailyRow, today string) {
	r.FlowDay = today
	r.RYest, r.RMa5 = nn2n(row.RYest), nn2n(row.RMa5)
	r.FlowMarketDelta = nn2n(row.FlowMarketDelta)
	r.FlowSectorDelta = nn2n(row.FlowSectorDelta)
	r.VolSurgeDelta = nn2n(row.VolSurgeDelta)
}

// nn2n *float64→float64：nil（NULL 弃权）→ NaN；有值原样。English: NULL → NaN, else the value.
func nn2n(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

// indexChangePctNow 当日**上证指数**涨跌幅（30s 短 TTL + last-known-good）。
//
// §BUG-INDEX（2026-10-27）：旧实现走 GetRealtimeQuote("000001")——那是深市平安银行，不是指数；
// 而 "sh000001" 在个股三源里全是 no data。现在统一走 data.GetIndexLiveQuote（东财指数 secid）。
// 返回 NaN 只代表"连 LKG 都没有"（真·全断），短暂抖动一律用 LKG 并标 stale——单次取数失败
// 不该让全账户目标半仓、当天 T 全关。
// English: real SH-index change pct with 30s TTL and LKG; NaN means "no LKG either".
func (e *Engine) indexChangePctNow(now time.Time) (float64, string, bool) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	day, pct, at := e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt
	wasStale := e.idxQuoteStale
	market := e.marketAPI
	e.mu.RUnlock()
	if day == today && !at.IsZero() && now.Sub(at) < 30*time.Second {
		// 命中短窗时**如实带上这份是不是回退值**：旧实现一律报 false，于是"用 10 分钟前的
		// 陈旧点位"这件事在 30s 窗口内被洗成新鲜读数——§INDEX-BLIND 要的就是这个区分。
		// 注意这只是把陈旧说出来，回退窗口与覆盖语义一个字都没动（owner 裁决 2「LKG 不动」）。
		return pct, day, wasStale
	}
	np, stale, nsrc := math.NaN(), false, ""
	if market != nil {
		if q, err := market.GetIndexLiveQuote("000001"); err == nil && q != nil {
			np, stale, nsrc = q.ChangePct, q.Stale, q.Source
		}
	}
	e.mu.Lock()
	e.idxQuoteDay, e.idxQuotePct, e.idxQuoteAt = today, np, now
	e.idxQuoteSrc, e.idxQuoteStale = nsrc, stale
	e.mu.Unlock()
	return np, today, stale
}

// fillMacroEvents 填充宏观事件视图：影响期标记 + **交易日**前瞻距离。
// 距离必须按交易日算——跨周末/长假用自然日会把国庆 8 天算成 8 个"交易日"。
//
// §DYN-SIZE P4：**取数窗**同样按交易日折算（`macroLeadHorizon`），不再用定长 7 自然日——
// 5 个交易日跨一次长假是 ~14 个自然日，定长窗下节前那几天取不到任何事件，前瞻曲线形同虚设。
// English: fills macro event views with the impact-window flag and the trading-day lead distance;
// the fetch window itself is also derived from trading days (P4), not a fixed 7 natural days.
func (e *Engine) fillMacroEvents(r *signalctl.Regime, now time.Time) {
	horizon := macroLeadHorizon(now)
	e.logMacroLeadProbeOnce(now, horizon)
	events := combat_agent.ActiveMacroEventsWithin(now, horizon)
	if len(events) == 0 {
		return
	}
	today := data.TradingDayDate(now)
	views := make([]signalctl.MacroEventView, 0, len(events))
	for _, ev := range events {
		before := ev.Date.AddDate(0, 0, -ev.Duration)
		after := ev.Date.AddDate(0, 0, ev.Duration)
		v := signalctl.MacroEventView{
			Level:       ev.Level,
			Title:       ev.Title,
			Impact:      ev.Impact,
			InWindow:    now.After(before) && now.Before(after.AddDate(0, 0, 1)),
			DaysToEvent: data.TradingDaysUntil(today, ev.Date.Format("20060102")),
		}
		views = append(views, v)
	}
	r.MacroEvents = views
}

// macroLeadHorizonMinDays 日历可用时的前瞻窗自然日**下限**：等于改造前的定长 7 天——
// 精确折算只会把窗放大（跨长假），绝不会比旧口径更窄，不产生回归。
const macroLeadHorizonMinDays = 7

// macroLeadHorizonFallbackDays 日历**不可用**时的前瞻窗自然日兜底（21 天 = 中国最长连休
// 8~9 天 × 2 余量 + 5 个交易日）。取数窗放大不产生副作用（真正降权由 macroLeadFactor 按
// 交易日距离决定），故不可知时宁宽勿窄——窄了前瞻曲线在长假期前直接失效。
const macroLeadHorizonFallbackDays = 21

// macroLeadHorizon §DYN-SIZE P4：把"事件前 N 个交易日"折算成自然日取数窗。
//
// 为什么不能定长 7 自然日（改造前的口径）：5 个交易日在平常是 7 个自然日，跨一次国庆长假却是
// 15 个——节前那几天前瞻曲线取不到任何事件，"事件前 5 个交易日渐进收仓"形同虚设。
// 日历可用时按交易日精确折算（`data.TradingDaySpan`）；不可用时按最长连休宽松兜底。
// English: converts the trading-day lead into a natural-day fetch window; the old fixed 7 days
// misses events before a long holiday. Falls back generously when the calendar is unavailable.
func macroLeadHorizon(now time.Time) time.Duration {
	lead := config.DefaultSizingConfig().MacroLeadDays
	if !data.CalendarLoaded() {
		return macroLeadHorizonFallbackDays * 24 * time.Hour
	}
	span := data.TradingDaySpan(data.TradingDayDate(now), lead) + 1 // +1 覆盖"事件当日/次日"边界
	if span < macroLeadHorizonMinDays {
		span = macroLeadHorizonMinDays
	}
	return time.Duration(span) * 24 * time.Hour
}

// logMacroLeadProbeOnce §DYN-SIZE P4：每交易日一行"前瞻窗 + 交易日历未来覆盖"读数。
//
// 为什么必须打点：节前因子与前瞻窗折算都建立在"未来假期可知"之上，而 `RefreshTradingCalendar`
// **不外推 API 窗口外**。覆盖不到未来假期时，长假因子会静默退化成"只能识别周末"——这一行就是
// 让那次退化在日志里开口（方案 §7 附的"依赖外部数据的风险"）。
// English: §DYN-SIZE P4 — one line per trading day with the computed lead window and the calendar's
// future coverage. The holiday factor silently degrades to "weekends only" when coverage stops short,
// and this line is how that degradation becomes visible.
func (e *Engine) logMacroLeadProbeOnce(now time.Time, horizon time.Duration) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	done := e.macroLeadProbeDay == today
	e.mu.RUnlock()
	if done {
		return
	}
	e.mu.Lock()
	e.macroLeadProbeDay = today
	e.mu.Unlock()

	calMin, calMax, loaded := data.CalendarCoverage()
	// 覆盖判定：日历最大覆盖日是否已越过"前瞻窗末端"。末端按自然日近似（日志判据，不参与决策）。
	need := now.Add(horizon).Format("20060102")
	coverNote := "日历未加载（节前/前瞻窗按宽松兜底，长假因子只能识别周末）"
	if loaded {
		if calMax >= need {
			coverNote = "覆盖充足"
		} else {
			coverNote = fmt.Sprintf("覆盖不足（需到 %s，实际到 %s）——长假因子将退化为仅识别周末", need, calMax)
		}
	}
	// §DYN-SIZE P4 补强：节前因子对覆盖的要求与前瞻窗**不同**（它要看见"未来那段休市有多长"，
	// 需要 ≥15 自然日前向覆盖），故单列一个读数——两条需求不能用一个判据糊过去。
	fwd := data.CalendarForwardCoverageDays()
	fwdNote := "不可知"
	if fwd >= 0 {
		fwdNote = fmt.Sprintf("%d天", fwd)
	}
	log.Printf("[dynsize] 前瞻窗读数 日=%s 取数窗=%s 折算交易日=5 日历(加载=%v 窗口=%s~%s 前向=%s) %s",
		today, horizon, loaded, calMin, calMax, fwdNote, coverNote)
}

// fillHoliday 填充节前窗口读数（已加载时日级缓存；未加载则每轮重探，避免日历补载后仍弃权一天）。
// English: fills the pre-holiday window (cached per day once loaded; re-probed while unloaded so a
// mid-day calendar load is picked up).
func (e *Engine) fillHoliday(r *signalctl.Regime, now time.Time) {
	today := data.TradingDayDate(now)
	e.mu.RLock()
	day, p := e.holidayDay, e.holidayProbe
	e.mu.RUnlock()
	if day != today || !p.CalendarLoaded {
		p = data.ProbeHolidayWindow(now)
		if p.CalendarLoaded {
			e.mu.Lock()
			e.holidayDay, e.holidayProbe = today, p
			e.mu.Unlock()
		}
	}
	r.Holiday = signalctl.HolidayWindow{
		DaysToNextOpen: p.DaysToNextOpen,
		ClosedRun:      p.ClosedRun,
		PreHolidayN:    p.PreHolidayN,
		CalendarLoaded: p.CalendarLoaded,
	}
}

// regimeShadowReadout §DYN-SIZE P0 影子读数：每个交易日一行，打印快照各因子取值 +
// 本轮活跃买入集的合成缩放分布（min/中位/max + 拟降级数）。Enabled=false 时也照打——
// 这正是 P0 的价值：先拿到"改造前基线分布"，再决定是否真拨。
// English: §DYN-SIZE P0 shadow readout — one line per trading day with the snapshot's factor values
// and the buy-set scale distribution, logged even while disabled (the point of P0).
func (e *Engine) regimeShadowReadout(r signalctl.Regime, buys []combat_agent.Signal) {
	if len(buys) == 0 || r.SizeCfg.Floor <= 0 {
		return
	}
	today := data.TradingDayDate(cntime.Now())
	e.mu.RLock()
	done := e.regimeReadoutDay == today
	e.mu.RUnlock()
	if done {
		return
	}
	scales := make([]float64, 0, len(buys))
	downgrades := 0
	var sampleReasons []string
	for _, s := range buys {
		// §SECTOR-FACTOR §6.4 缺口 1：影子读数也要看见板块因子，否则 observe 期"接了等于没接"。
		// 取不到 delta 用 NaN（不是 0）——ComputeSizingWithSector 只在 !IsNaN 时注入，
		// 两开关全关时本行与改造前逐位相同（P0 基线不被污染）。
		// English: inject the sector delta into the shadow readout too; NaN = abstain, so with both
		// switches off this line is byte-identical to the old ComputeSizing call.
		d := math.NaN()
		if v, ok := e.sectorQuadrantDeltaFor(s.Code); ok {
			d = v
		}
		res := signalctl.ComputeSizingWithSector(r, s, d)
		if res.Downgrade {
			downgrades++
		}
		scales = append(scales, res.Scale)
		if len(res.Reasons) > len(sampleReasons) {
			sampleReasons = res.Reasons
		}
	}
	sort.Float64s(scales)
	lo, hi := scales[0], scales[len(scales)-1]
	med := scales[len(scales)/2]
	probeWired := e.resolveAccountProbe() != nil
	// §DYN-SIZE P2 卖出加权档位：与买入侧同源快照，一并打点（Enabled=false 时恒为 ""）。
	boost, boostReasons := signalctl.ComputeSellBoost(r)
	e.mu.Lock()
	e.regimeReadoutDay = today
	e.mu.Unlock()
	log.Printf("[dynsize] 影子读数 日=%s 活跃买入=%d 缩放min/中位/max=%.2f/%.2f/%.2f 拟降级=%d "+
		"情绪=%q 状态=%q 风险档=%q 大盘=%.2f%% 破位=%v 广度=%.2f 节前(加载=%v N=%d 休市=%d 距开市=%d) "+
		"宏观事件=%d 总仓位上限=%.2f 账户探针=%v 账本(止损%d次/回撤%.2f/仓位%.2f) 卖出加权=%q%v enabled=%v shadow=%v 样本因子=%v",
		today, len(buys), lo, med, hi, downgrades,
		r.EmotionPhase, r.MarketState, r.RiskTier, r.IndexChangePct, r.IndexTrendBroken, r.BreadthUpRatio,
		r.Holiday.CalendarLoaded, r.Holiday.PreHolidayN, r.Holiday.ClosedRun, r.Holiday.DaysToNextOpen,
		len(r.MacroEvents), r.SizeCfg.MaxTotalPositionPct, probeWired,
		r.Account.WindowStopLosses, r.Account.EquityDrawdown, r.Account.TotalPosPct,
		boost, boostReasons,
		r.SizeCfg.Enabled, r.SizeCfg.ShadowOn(), sampleReasons)
}

// riskPoolShadowReadout §C6 每日一次的跌停/炸板池影子读数。
// 只读 PoolLimitDown/PoolLimitBreak；任一路取不到就明确记“弃权”，绝不把取不到当 0 家。
// would-change 是粗映射（跌停≥50 家→Red、≥20 家→Yellow），仅作影子观察，不改实际风险档。
// English: §C6 once-per-day shadow readout of the limit-down / limit-break pools. Missing data is
// logged as an abstention, never treated as zero. would-change is a coarse observation only.
func (e *Engine) riskPoolShadowReadout() {
	e.mu.RLock()
	cm := e.cfgMgr
	dc := e.coordinator
	tier := e.lastRiskTier
	done := e.riskPoolReadoutDay == data.TradingDayDate(cntime.Now())
	e.mu.RUnlock()
	if cm == nil || dc == nil || done {
		return
	}
	if !cm.GetEnhanceConfig().RiskPoolShadowOn() {
		return
	}
	today := data.TradingDayDate(cntime.Now())
	down, dErr := dc.PoolLimitDown(today)
	brk, bErr := dc.PoolLimitBreak(today)
	e.mu.Lock()
	e.riskPoolReadoutDay = today
	e.mu.Unlock()

	// 读数的"可用性"与"数值"分开记：取数失败时数值留 0、来源标 unavailable，
	// 这样影子对照表能区分"今天真的 0 只跌停"与"今天没取到数"——两者对风控档位的含义完全相反。
	// English: availability is tracked separately from the value, so the shadow table can tell
	// "genuinely zero limit-downs" from "the read failed" — opposite meanings for the risk tier.
	downN, downSrc := 0, ""
	if dErr != nil {
		downSrc = "unavailable"
	} else {
		downN, downSrc = len(down.Stocks), down.Source
		if down.Stale {
			downSrc += "(stale)" // §DATA-RELIABILITY：同日 LKG，数值真实但已过期
		}
	}
	brkN, brkSrc := 0, ""
	if bErr != nil {
		brkSrc = "unavailable"
	} else {
		brkN, brkSrc = len(brk.Stocks), brk.Source
		if brk.Stale {
			brkSrc += "(stale)"
		}
	}
	would := ""
	if dErr == nil {
		switch {
		case downN >= 50:
			would = "Red"
		case downN >= 20:
			would = "Yellow"
		}
	}
	changed := would != "" && would != tier
	log.Printf("[riskpool] §C6 影子读数 日=%s 跌停=%d(%s) 炸板=%d(%s) 当前风险档=%q 若纳入would=%q would_change=%v（只读，不改档）",
		today, downN, downSrc, brkN, brkSrc, tier, would, changed)
	if dErr != nil {
		log.Printf("[riskpool] §C6 跌停池不可得，弃权（不按 0 家处理）: %v", dErr)
	}
	if bErr != nil {
		log.Printf("[riskpool] §C6 炸板池不可得，弃权（不按 0 家处理）: %v", bErr)
	}
}

// maybeSyncConcepts §C1-V2 每日一次异步同步概念库（不阻塞主循环）。
// 开关在全局 rules.concept.enabled；无协调器/无实盘库/已同步过则跳过。失败只记日志，
// 覆盖率与状态由 concept_sync_state 表如实反映。
// English: §C1-V2 once-per-day async concept sync. Gated by global rules.concept.enabled;
// missing coordinator/store or already-run days skip. Failures are logged; coverage/status
// stay honest in concept_sync_state.
func (e *Engine) maybeSyncConcepts() {
	e.mu.RLock()
	cm := e.cfgMgr
	dc := e.coordinator
	st := e.realStore
	ranToday := e.conceptSyncDay == data.TradingDayDate(cntime.Now())
	e.mu.RUnlock()
	if cm == nil || dc == nil || st == nil || ranToday {
		return
	}
	rules := cm.Get()
	if rules == nil || !rules.Concept.Enabled {
		return
	}
	today := data.TradingDayDate(cntime.Now())
	e.mu.Lock()
	if e.conceptSyncDay == today {
		e.mu.Unlock()
		return
	}
	e.conceptSyncDay = today
	e.mu.Unlock()
	go func() {
		// 概念库同步是**每日一次的观测性补数**，它 panic 不许带走进程（同 2026-11-02 资金心跳的教训：
		// 只读腿打死进程＝没人在管持仓，远比"今天概念库少一批成员"严重）。当天标记已置，
		// 失败后次日再试——绝不在这个 goroutine 里重试，重试风暴会天天撞同一个 panic。
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[concept] §C1-V2 概念库同步 panic（今日跳过）: %v\n%s", rec, debug.Stack())
			}
		}()
		res, err := dc.SyncConcepts(st, 0)
		if err != nil {
			log.Printf("[concept] §C1-V2 概念库同步失败: %v", err)
			return
		}
		log.Printf("[concept] §C1-V2 概念库同步完成 总数=%d 成功=%d 失败=%d 成员=%d 最近成功=%s",
			res.Total, res.Synced, res.Failed, res.Members, res.LastSuccess)
	}()
}

// macroCalGuardMu/macroCalGuardDay 进程级"每日一次校准"闸门（校准缓存是进程全局的，
// 多账号引擎共用，故只需一个引擎每天跑一次，避免重复 LLM 调用/token 浪费）。
var (
	macroCalGuardMu  sync.Mutex
	macroCalGuardDay string
)

// calibrateMacroCalendarOnceToday §MARKET_RISK_GATE P6：每日一次用外部 API/LLM 校准宏观日历真实发布日。
// 仅当风险档总开 + 校准开关开时执行；进程级每日一次去重；任何失败静默降级公式（不阻断主循环）。
// English: P6 — calibrate the macro calendar (real CPI/FOMC/delivery dates) once per day via external API/LLM.
// Runs only when the risk gate + calibration switch are both on; process-level once-per-day; every failure
// silently degrades to formula without blocking the main loop.
func (e *Engine) calibrateMacroCalendarOnceToday() {
	if e.macroCalCachePath == "" {
		return // 无落盘目录（纯内存引擎）→ 跳过校准
	}
	e.mu.RLock()
	cm := e.cfgMgr
	llm := e.llmClient
	e.mu.RUnlock()
	if cm == nil {
		return
	}
	// §N-4/§CFGSMASH-concurrency（2026-09-22 傍晚批）：旧写法 `cm.Rules.Strategy.MacroGate`
	// 直接跨 goroutine 读配置管理器活体字段，与战法保存（MergeStrategyConfig 持锁写）构成
	// 数据 race。改走快照 getter（内部 RLock + 值拷贝），MacroGate 读的是本轮一致快照。
	// English: read MacroGate through the locked snapshot getter instead of dereferencing the
	// live Rules field, which raced with concurrent strategy-config writes.
	mg := cm.StrategyConfigSnapshot().MacroGate
	if !mg.RiskGateOn() || !mg.CalibrateOn() {
		return
	}
	today := data.TradingDayDate(cntime.Now())
	macroCalGuardMu.Lock()
	if macroCalGuardDay == today {
		macroCalGuardMu.Unlock()
		return
	}
	macroCalGuardDay = today
	macroCalGuardMu.Unlock()

	var chat data.ChatFunc
	if llm != nil {
		chat = llm.Chat // 可选 LLM 出口：nil 时校准内部静默降级为公式推算，不阻断
	}
	src, n := data.CalibrateMacroCalendar(chat, mg.CalibrateAPIURL, e.macroCalCachePath, cntime.Now().Year(), mg.CalibrateHorizonMonths())
	log.Printf("[engine] §P6 宏观日历校准完成: 来源=%s 校准事件=%d", src, n)
}

// macroDailyGuardMu/macroDailyGuard* 进程级"当日风险档留痕"闸门（多账号引擎共用研究库）。
//
// 2026-11-30 owner 裁决：原来是"当日只写一次"，于是 10:51 那条 range/0.35 被写死——
// 11:29 状态机已经翻 bull、仓位档 60%，库里却永远是上午那行。两个下游都读它：
// 前端情绪卡（GET /api/market/emotion/history）与烘参 flow_snapshot（posRel 分母）。
// 现在改成"档位/状态变了就覆盖"＋同类快照最多 riskDailyRefreshEvery 回写一次
// （up_ratio/break_rate 每轮都在动，不设下限就是每 5s 一行）。
var (
	macroDailyGuardMu  sync.Mutex
	macroDailyGuardDay string
	macroDailyGuardFP  string
	macroDailyGuardAt  time.Time
)

// riskDailyRefreshEvery 同一份风险档快照的最小回写间隔：只为刷新 up_ratio/break_rate
// 这类逐轮读数，不是状态变化（状态变化立刻写）。
const riskDailyRefreshEvery = 5 * time.Minute

// riskDailyFingerprint 只取"语义状态"列：情绪/市场状态/风险档/原因/仓位档/涨停与连板。
// 刻意不含 up_ratio/break_rate/limit_up_count 之类的逐轮抖动，否则指纹每轮都变＝闸门失效。
func riskDailyFingerprint(row store.MarketRiskDailyRow) string {
	maxPos := ""
	if row.MaxPosPct != nil {
		maxPos = fmt.Sprintf("%.4f", *row.MaxPosPct)
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d", row.Emotion, row.MarketState, row.RiskTier,
		row.Reasons, maxPos, row.LadderHeight)
}
