// Package engine 近实时 8a/8b 持续打分循环：
// 以 5s 节奏对 持仓+自选+当日跟踪池+快照热点/新闻池 打分执行四战法评分 + 动量分（复用 8a/8b evalAll 口径），
// 分数写入聚合器与持久化；Pass 战法生成的信号按"状态翻转才发"去重后广播，
// 并即时并入消息中心（带 5s 实时行情），不等主循环 5min 轮次。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/ordbudget"
	"quant-trading-v2/internal/risk"
	"quant-trading-v2/internal/server"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
	"quant-trading-v2/internal/trading"
)

// RunScoringLoop 启动近实时打分循环，直到 ctx 取消。
// 需先 SetFetcher 提供 5s 快照（新浪→同花顺→东财）。
func (e *Engine) RunScoringLoop(ctx context.Context) {
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f == nil {
		log.Printf("[engine] 近实时打分循环未启动: 未设置 Fetcher")
		return
	}
	log.Printf("[engine] 近实时 8a/8b 打分循环启动: 5s 节奏")
	startScoreLoopWatchdog(ctx) // §HEARTBEAT-20261116：循环停摆看门狗（幂等）
	// §FUNDS-TODAY（2026-10-30）：资金帧独立心跳，不再依赖本循环的轮次时长。
	e.StartFundsLoop(ctx)
	ticker := time.NewTicker(5 * time.Second) // 固定 5s 心跳：与快照源刷新节奏对齐
	defer ticker.Stop()
	for { // select 主循环：ctx 取消即退出，取不到 tick 就继续等，绝不 busy-loop
		select {
		case <-ctx.Done():
			log.Printf("[engine] 近实时打分循环停止")
			return
		case <-ticker.C: // 每 5s 执行一轮完整打分（单轮 panic 已在 scoreCycle 内 recover）
			e.scoreCycle(ctx)
		}
	}
}

// RunScoringLoopOnce 执行一轮近实时打分（供多账号注册表统一 5s 调度调用）。
// English: runs one near-realtime scoring cycle (called by the multi-account registry's shared
// 5s scheduler).
func (e *Engine) RunScoringLoopOnce(ctx context.Context) {
	startScoreLoopWatchdog(ctx) // §HEARTBEAT-20261116：多账号注册表统一 5s 调度也要看门狗（幂等）
	e.StartBuyDispatcher(4)     // §A+B 异步下单分发器（幂等启动）
	e.StartFundsLoop(ctx)       // §FUNDS-TODAY 资金帧独立心跳（幂等启动）
	e.scoreCycle(ctx)
}

// §HEARTBEAT-20261116 打分循环心跳：本轮开始时刻（纳秒，进程级）。为什么必须要有——
// 2026-11-16 09:27 现网实录：引擎全局 e.mu 被递归读者占死后，5s 循环连同决策落库/自动
// 下单/柜台回报全链静默停摆 53 分钟，进程活着、日志只剩行情噪音，没有任何"死了"的信号。
// 看门狗（下方 scoreLoopWatchdog）把"循环冻死"从无声变成有名告警。
// English: process-level heartbeat of the last scoring cycle start; the watchdog converts a
// silently frozen loop (2026-11-16 production incident) into a named alarm.
var (
	scoreLoopLastRun   atomic.Int64    // 最近一轮 scoreCycle 开始时刻（UnixNano；0=从未运行）
	scoreLoopAlerted   atomic.Bool     // 停摆告警已发标记（恢复即复位，允许下次再挂再响）
	scoreLoopWatchOnce sync.Once       // 看门狗进程级只起一次（多账号注册表会多处调用）
	scoreLoopWatchRef  context.Context // 首次启动者的 ctx；后续调用方 ctx 不同也只认第一次
)

// startScoreLoopWatchdog 幂等启动看门狗。30s 一跳：盘中交易时段内若距上一轮 >2 分钟
// （正常节奏 5s，单轮打满也就 2m32s 级别——阈值取 2min 已留出慢轮余量），log + opslog
// 双路留痕。恢复自动复位 alerted，允许下次再挂再响。
// English: idempotent watchdog start; alerts when the scoring loop has not ticked for >2min
// during an active trading session, and re-arms automatically on recovery.
func startScoreLoopWatchdog(ctx context.Context) {
	scoreLoopWatchOnce.Do(func() {
		scoreLoopWatchRef = ctx
		go scoreLoopWatchdog(scoreLoopWatchRef)
	})
}

// scoreLoopWatchdog 打分循环的看门狗：每 30 秒查一次「打分主循环距今是否超过
// 2 分钟没跑」——只在**活跃交易时段**内告警（休市静默不算停摆），且用 CAS 保证
// 同一次停摆只推一次告警（恢复后自动复位重新武装），防止每 30 秒重复轰炸提醒通道。
// 它只观测告警、绝不代替主循环拉起——主循环的保活与重启属 engine 生命周期管辖。
func scoreLoopWatchdog(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			lastNano := scoreLoopLastRun.Load()
			var gap time.Duration
			never := lastNano == 0
			if !never {
				gap = now.Sub(time.Unix(0, lastNano))
			}
			stale := never || gap > 2*time.Minute
			if stale && data.IsActiveSession(now) {
				if scoreLoopAlerted.CompareAndSwap(false, true) {
					gapText := "从未运行"
					if !never {
						gapText = gap.Round(time.Second).String()
					}
					log.Printf("[engine] §HEARTBEAT 打分循环停摆告警：距上一轮 %s（>2min 阈值），盘中交易时段引擎疑似死锁/挂起——查 goroutine 堆栈与 e.mu 持有者，别只看本进程是否活着", gapText)
					opslog.Logf("quant", "打分循环停摆告警 距上一轮=%s（盘中 2min 阈值，§HEARTBEAT-20261116）", gapText)
				}
			} else if !stale {
				scoreLoopAlerted.Store(false)
			}
		}
	}
}

// scoreCycle 执行一轮近实时打分：收拢持仓+自选 → 构建行情 → 8a/8b 打分+信号 → 状态翻转去重 → 更新看板/落盘。
func (e *Engine) scoreCycle(ctx context.Context) {
	// §HEARTBEAT-20261116：心跳打点必须放在 panic recover 之后的第一件事——就算本轮中途
	// 挂死，"上一轮开始时刻"也必须是真实值，看门狗的 2min 阈值才有效。放循环入口而不是
	// 出口：出口打点会把"卡在轮内"误读成"循环还活着"。
	// English: stamp the heartbeat at cycle start (not exit) so a hang inside the cycle still
	// reads as stale to the watchdog.
	now := time.Now()
	scoreLoopLastRun.Store(now.UnixNano())
	metrics.SetGauge("engine_score_loop_last_run_unix", now.Unix())

	// 防御：单轮 panic 不拖垮整个循环，记录日志后继续下一轮
	defer func() {
		if r := recover(); r != nil {
			metrics.PanicRecovered() // §R4-9 panic 恢复计数进指标面
			log.Printf("[engine] 打分循环 panic: %v", r)
		}
	}()

	// §修复 P2#23：循环最前做交易日滚动清空（跨 00:00 后首个 5s 轮即清理昨日固化信号），
	// 放在会话门禁之前——休市/跨日也执行，保证次日开盘看板即干净。
	// English: P2#23 — run the trading-day rollover first each cycle (clears yesterday's pinned
	// signals right after midnight), before the session gate so the next open's dashboard is clean.
	e.RolloverDayStores()

	// §QUOTE_POOL_SPLIT: 持仓池 base 重建放在会话门禁之前——盘后/休市也保持持仓池最新
	// （自选∪实盘持仓∪全账号纸面持仓），次日开盘首个 cycle 即用最新 base 拉行情，无需等到盘中。
	// English: rebuild the base "held pool" before the session gate so holdings stay pinned even
	// after hours; the next open's first cycle fetches against the freshest base.
	e.mu.RLock()
	f := e.fetcher
	e.mu.RUnlock()
	if f != nil {
		e.syncMonitorBase()
	}

	// §WS-L 维5 阈值告警评估：每 30s 节流跑一轮（量规值越界持续满 For 才 fire，去重+恢复）。
	// English: WS-L 维5 — throttled alert evaluation every 30s (sustained-for state machine, dedup,
	// recovery).
	if e.lastAlertEval.IsZero() || now.Sub(e.lastAlertEval) >= 30*time.Second {
		e.refreshStalenessGauges() // §UPDLINK：先把新鲜度量规喂满，再评估
		metrics.RunAlertEvaluation()
		e.lastAlertEval = now
	}

	// 交易时段门控（盘后/休市跳过，避免无效拉取）
	// English: session gate — skip after-market/holiday to avoid pointless fetching.
	if !data.IsActiveSession(time.Now()) {
		return
	}

	// 同步本账号配置（做多/做空开关 + 战法参数），保证账号内各设备一致
	// English: sync this account's config (long/short toggles + strategy params) for cross-device consistency.
	e.syncAccountConfig()

	// §QMT-PENDING 开关队列：交易时段内应用待生效的 QMT 实盘配置（enabled/mode/白名单等），
	// 并按最新配置重建 executor（Noop↔QMTClient）。休市时入队不消费，开盘首个 cycle 即生效。
	// English: inside the trading session, apply the queued QMT live config and rebuild the executor
	// (Noop↔QMTClient). Off-hours changes stay queued and take effect on the first session cycle.
	if c := e.qmtCtrl; c != nil {
		c.ApplyPendingConfig()
	}

	e.mu.RLock()
	emotionPhase := e.lastEmotionPhase // 复用主循环算出的情绪阶段，不重复调涨停池接口
	d1Scores := e.lastD1Scores         // 复用主循环最近一轮 D1 评分，不每 5s 调 LLM
	bearReasons := e.lastBearReasons   // FIX#13 复用主循环利空归因（实盘建议利空→自动清仓）
	e.mu.RUnlock()
	// §M9 轮首快照：本 5s 轮所有 sell_unified_mode 消费方（pushRealAdvice 统一卖出裁决 /
	// autoExecuteRealSells 来源闸 / paperSignals 证据闸 / judgePaperLedgers）共用此一个值。
	// 轮中配置翻转（shadow→on）不再产生「旧口径已关旧出口、新口径裁决未跑」的保护空窗轮。
	// English: round-start snapshot of sell_unified_mode threaded to all same-round consumers.
	roundSellMode := e.sellUnifiedModeEngine()
	if f == nil {
		return
	}

	// §同花顺（新）竞价窗口注入：9:15-9:26 把官方集合竞价快照写进看板——
	// 抢筹幅度/量比/未匹配量是当日开盘强弱最早的信号；同时记录显著异动（|涨幅|≥3% 或量比≥5）。
	// §P1.2 竞价信号：开关 Enable.AuctionSignal 开启时另算竞价强度分（[0,10]），存入引擎供
	// 开盘窗口（9:30-10:00）确认/观察，并把看板预排名改为按强度分排序。
	if data.InAuctionWindow(time.Now()) {
		if auction := f.AuctionSnapshot(); len(auction) > 0 {
			items := make([]data.HithinkAuctionItem, 0, len(auction))
			auctionOn := e.enhanceFlag(func(c config.EnhanceConfig) bool { return c.AuctionSignal })
			strengths := make(map[string]float64, len(auction))
			for _, it := range auction {
				items = append(items, it)
				if it.AuctionPct >= 3 || it.AuctionVolumeRatio >= 5 {
					log.Printf("[engine] 竞价异动 %s(%s): 涨幅 %.2f%% 量比 %.1f 未匹配 %.0f",
						it.ThsCode, it.Name, it.AuctionPct, it.AuctionVolumeRatio, it.AuctionUnmatched)
				}
				// §P1.2 竞价强度分：开关开启时按四维合成计算并缓存（大单抢筹日志）。
				// English: auction strength score when the auction-signal toggle is enabled.
				if auctionOn {
					s := data.AuctionStrengthBreakdown(it)
					strengths[normalizeCode(it.Ticker)] = s.Strength
					if s.Strength >= 7 {
						log.Printf("[engine] 竞价抢筹 %s(%s): 强度 %.1f 量比 %.1f 高开 %.1f%% 换手 %.2f%%",
							it.ThsCode, it.Name, s.Strength, s.VolumeRatio, s.OpenPct, s.TurnoverPct)
					}
				}
			}
			if auctionOn && len(strengths) > 0 {
				e.mu.Lock()
				e.auctionStrengths = strengths
				e.mu.Unlock()
			}
			// 看板预排名：开启竞价信号时按强度分降序（同强度再按高开幅度），否则保持原有高开排序。
			// English: board pre-ranking — by strength when the toggle is on, else by open pct.
			sort.Slice(items, func(i, j int) bool {
				if auctionOn {
					a := data.AuctionStrengthScore(items[i])
					b := data.AuctionStrengthScore(items[j])
					if a != b {
						return a > b
					}
				}
				return items[i].AuctionPct > items[j].AuctionPct
			})
			e.agg.SetAuction(items)
		}
	}

	// 优先取 fetcher 的 5s 实时快照作为行情来源与打分池候选（缺失的由 BuildScoringData 内部降级补齐）
	var quotes map[string]*data.StockInfo
	var snapCodes []string
	if snap := f.Snapshot(); snap != nil {
		quotes = snap.Stocks
		for code := range snap.Stocks {
			snapCodes = append(snapCodes, code)
		}
	}

	// 打分池 = 持仓 + 自选 + 当日跟踪池(新闻个股) + 快照热点/新闻池个股（去重）。
	// 快照里的热点/新闻池个股仅纳入主循环已评过分（存在于 lastD1Scores）的：它们已有事件/D1 上下文，
	// 避免对无新闻支撑的热点股误发战法信号；持仓/自选/跟踪池始终纳入。
	td := data.TradingDayDate(cntime.Now())

	// §FUNDS-TODAY（2026-10-28）信号仓侧资金帧在此发布（去重 10s）。
	// 位置说明（方案 §7.1）：必须在**打分池为空之前**——池空（无持仓无自选）不能成为
	// "今日尚未定权"的理由，定权与做 T 开不开无关；也必须在会话门禁之后（盘后不定权）。
	// 这样 sizing.t.enabled=false 或当天没做一笔 T 的日子，卡片照样有 MS/目标/剩余。
	e.publishSignalFunds(e.primaryMember(), quotes)

	// §P1-2 按账号过滤持仓池与自选池：多账号共享 rpt/wlMgr 时只取本账号数据。
	// §POOL-REAL（2026-12-15）持仓腿统一走 heldWithRealPositions()（手动账本 ∪ 券商真仓）：
	// rpt（report.json）是手动账本，券商回报只写 real_positions，缺了这条腿 ⇒ 真仓票无行情
	// ⇒ 卖出裁决/纪律探针静默弃权（生产实测 000995.SZ 一整天 0 条 sell-judge）。
	// 失败已由 realHeldCodesForUser 打 §POOL-REAL 日志并返回 nil，本轮按不含真仓的池算、不中断。
	// English: the holdings leg is manual-ledger ∪ broker-truth, so broker-bought codes carry quotes.
	pool := mergeCodes(
		e.heldWithRealPositions(),
		e.wlMgr.List(e.userID),
	)
	// §P1-B nil stockTracker 防御：注册表/测试可能未注入跟踪池，避免 panic。
	if e.stockTracker != nil {
		pool = mergeCodes(pool,
			trackedCodes(e.stockTracker.GetActiveByDirection(td, "利好")),
			trackedCodes(e.stockTracker.GetActiveByDirection(td, "利空")),
		)
	}
	// §W5-v3 准入放开：快照热点股全部纳入打分池，不再要求"已有 D1 记录"——
	// 该门槛原是防无新闻支撑误发信号的连坐闸；解耦后非 N 战法不消费 D1（N 形评分时无 D1 自然得 0 分
	// 不出信号），外层门槛失去存在意义且会延迟新热点进入近实时监控。
	if len(snapCodes) > 0 {
		pool = mergeCodes(pool, snapCodes)
	}
	if len(pool) == 0 {
		return
	}

	md := e.strategy.BuildScoringData(ctx, pool, quotes)
	scores, sigs := e.combatAgent.ScorePool(pool, md, d1Scores, emotionPhase)
	// §SELLPOINT-UNIFY 边界⑥：登记本轮打分时刻，卖出裁决通道的做多新鲜度基准。
	// §H5（2026-09-22 修复批）此全局时钟语义降级为「兜底基准」：新鲜度主判据改为打分自身
	// 产分时刻（StockScores.UpdatedAt，5s 轮与 5min 批量轮都自带），本字段只兜底无时刻的
	// 存量装配。5min 批量轮同样推进该时钟（见 engine.go 主循环第 12 步后），池空提前 return
	// 不再冻结全源新鲜度判定。
	e.mu.Lock()
	e.scoresAt = time.Now()
	e.mu.Unlock()

	// B2 失效墓碑：以最新行情校验当日固化买入信号，跌破触发价（买入依据破坏）即打墓碑：
	// 移出固化存储 + 删除消息中心对应条目，防"已失效信号持续展示/再提醒"。
	// English: B2 invalidation tombstone — check today's pinned buy signals against fresh quotes; when
	// the price falls below the trigger (buy premise broken), tombstone it: remove from the store and
	// delete its message-center entry, so a dead signal stops displaying and can't re-alert.
	e.invalidateBrokenSignals(md, d1Scores)

	// 近实时退出通道：复用本轮打分池行情/日K，跑战法退出引擎（移动止盈/硬止损/破MA5/尾盘强平/超期），
	// 让止损/移动止盈提醒从主循环 5 分钟粒度压缩到 ~5s。仅提醒、不自动执行。
	// English: near-realtime exit channel — reuses this round's pool quotes/bars to run the exit engines,
	// cutting stop-loss/trailing-stop alert latency from the 5-minute main loop down to ~5s (reminder-only).
	exitQuotes := make(map[string]*data.StockInfo, len(md))
	exitDayK := make(map[string][]data.KLine, len(md))
	for code, smd := range md {
		if smd == nil {
			continue
		}
		if smd.Quote != nil && smd.Quote.Price > 0 {
			exitQuotes[code] = smd.Quote
		}
		if len(smd.KLines) > 0 {
			exitDayK[code] = smd.KLines
		}
	}
	exitSigs := e.combatAgent.CheckPositionsExits(e.rpt, exitQuotes, exitDayK, time.Now())
	// 通用止盈/止损/当日跌幅提醒并入近实时通道（止损提醒延迟 ≤5s；消息中心按稳定键去重不重复）
	// §R4-6：行情传 5s 快照（quotes），缺失的持仓才逐票兜底单查。
	// §DYN-SIZE P5：先把本轮市场态注入战法代理——两态止损偏移（单日冲击放宽 / 趋势破位收紧）在
	// CheckPositionAlerts 内解析。读数取自引擎侧 30s TTL 缓存，不额外打上游。
	// §DYN-SIZE P6：先落当日权益点（日级去重，券商未回报则跳过），再装配 regime——否则本轮
	// 装配出的权益回撤读的是昨天之前的序列，账户级 MaxDrawdown 上限永远慢一天。
	e.recordDailyEquitySnapshot()
	alertRegime := e.regimeForAccount(e.liveOwner())
	e.combatAgent.SetMarketStopContext(alertRegime.SizeCfg, alertRegime.IndexChangePct, alertRegime.IndexTrendBroken)
	alertSigs := e.combatAgent.CheckPositionAlerts(e.rpt, e.marketAPI, quotes, scores, nil)
	// 逐股卖点评估（利空D1/破MA5·MA20/放量派发/动量衰竭）：对打分池全量个股独立评估，仅提醒。
	// 仅做多（shortEnabled=false）时非持仓个股不评估、不发减仓/清仓提醒（非持仓无从减仓，纯噪音）；
	// 做多+做空（shortEnabled=true）时评估全打分池，级别徽标按卖出方向显示为"做空"。
	// English: per-stock sell-point assessment (bearish D1 / MA5·MA20 break / volume distribution /
	// momentum exhaustion) over the whole scoring pool, reminder-only. In long-only mode non-held codes
	// are skipped; in long+short mode the whole pool is assessed with 做空 as the level badge.
	sellCodes := pool
	if !e.ShortEnabled() {
		// §POOL-REAL（2026-12-15）仅做多时只评"持仓票"，这里的持仓 = 手动账本 ∪ 券商真仓。
		// 只并真仓不并自选：自选没持仓、无从减仓，评了纯噪音（该语义与改动前一致）。
		// English: in long-only mode evaluate held codes only — manual ledger ∪ broker truth.
		sellCodes = e.heldWithRealPositions()
	}
	sellSigs := e.combatAgent.AssessSellSide(sellCodes, md, d1Scores, scores, e.ShortEnabled())
	if len(exitSigs) > 0 || len(alertSigs) > 0 || len(sellSigs) > 0 {
		all := make([]combat_agent.Signal, 0, len(exitSigs)+len(alertSigs)+len(sellSigs))
		all = append(all, exitSigs...)
		all = append(all, alertSigs...)
		all = append(all, sellSigs...)
		e.syncMessages(nil, nil, all, nil, quotes)
	}

	// 实盘持仓处理分析（AUTO_TRADING_PLAN M1）：qmt.enabled 时对真实持仓（real_positions）
	// 生成 加仓/减仓/止盈/止损/格局 建议，经 SSE 推前端持仓页实盘 tab。
	// 仅交易时段运行；无持仓/未启用时零开销。不触碰纸面账本。
	// English: live position advice (AUTO_TRADING_PLAN M1) — when qmt.enabled, generates 加仓/减仓/止盈/
	// 止损/格局 advice for the real book (real_positions) and pushes it to the frontend live tab via SSE.
	// Trading-hours only; no cost when disabled or no holdings. Never touches the paper book.
	// §SIGNAL-WATCH（2026-12-16）：本轮原始算出集合（sigs 未经 NEWS-GATE/翻转去重/资产闸）
	// + 三路持仓保护读数一并喂给活性登记。sigs 的卖出方向必须并进 Bears 补盲：长仓模式下
	// 未持仓但有挂单的票不在 sellSigs 里，只靠前三路会让它的"反转"没有读数。
	bears := make([]combat_agent.Signal, 0, len(exitSigs)+len(alertSigs)+len(sellSigs)+len(sigs))
	bears = append(bears, exitSigs...)
	bears = append(bears, alertSigs...)
	bears = append(bears, sellSigs...)
	buys := make([]combat_agent.Signal, 0, len(sigs))
	for _, s := range sigs {
		switch s.Action {
		case "卖出":
			bears = append(bears, s)
		case "买入":
			buys = append(buys, s)
		}
	}
	feed := liveSignalFeed{Buys: buys, Bears: bears, At: time.Now()}
	e.pushRealAdvice(md, scores, d1Scores, emotionPhase, quotes, bearReasons, roundSellMode, feed)

	// 开市(9:30)前及午休(11:30-13:00)只更新评分数字，不发布任何战法信号：
	// 盘前无实盘成交量，双响炮/龙头等易基于存量历史数据误报（如整池双响炮全 70、9:11 龙头）；
	// 午休行情冻结（新浪/东财快照停在 11:30），当日bar时间戳又取 time.Now()，导致双响炮等
	// 把午休误当成实时新bar产生买卖信号，故与非交易时段同等压制。
	// prevPass 不加/清空处理由 filterTransitionSignals 自然完成：9:30/13:00 后首个 Pass 仍会翻转发一次。
	// English: before open (9:30) and during the lunch break (11:30-13:00) we only refresh scores, never
	// emit strategy signals: pre-open has no real volume (double-bump/dragon would false-fire on stale bars),
	// and at lunch quotes are frozen at 11:30 while the today-bar timestamp is time.Now(), so strategies like
	// double-bump treat lunch as a live new bar. Suppressing signals in both windows is therefore consistent.
	// The prevPass reset is handled naturally by filterTransitionSignals: the first Pass after 9:30/13:00 re-flips.
	if data.BeforeOpenTrade(e.nowTime()) || data.IsPreAfternoon(e.nowTime()) {
		sigs = nil
	}

	// §NEWS-GATE（2026-11-12）信号层一票否决+通用系数（R9/R5）：与主循环同口径——D1<0 或
	// 板块强利空命中的买入信号在此统一拦截（改发利空拦截提醒），存留买入信号乘资讯系数。
	// 位置在时段压制之后：emit 翻转/确认窗喂入/Upsert 固化三条消费链全部吃过滤结果。
	// English: §NEWS-GATE — same unified buy veto + coefficient as the main loop, after the
	// time-window suppression so flips/confirm-window feeds/pinning all consume the filtered set.
	{
		var gateAlerts []combat_agent.Signal
		sigs, gateAlerts = e.applyNewsGate(sigs, d1Scores)
		if len(gateAlerts) > 0 {
			e.syncMessages(nil, nil, gateAlerts, nil, quotes)
		}
	}

	// N 形候选诊断：收口本轮 N 候选的 D1/总分/级别/拦截原因，一眼定位"为何无 N 信号"
	if nd := e.combatAgent.DrainNDiag(); len(nd) > 0 {
		e.logNShapeDiag(emotionPhase, nd)
	}

	// 状态翻转去重：仅 非Pass→Pass 翻转的信号广播；持续 Pass 不重发；翻回后再翻上会再发。
	e.mu.RLock()
	prev := e.prevPass
	e.mu.RUnlock()
	emit, next := filterTransitionSignals(sigs, prev)
	e.mu.Lock()
	e.prevPass = next
	e.mu.Unlock()

	// 即时并入消息中心：本轮翻转信号分做多/做空写入，带 5s 实时快照行情（现价+涨跌幅）。
	// 与主循环 syncMessages 共用 code@交易信号@strategy 稳定键：近实时先落盘、主循环后续同键刷新，
	// 不产生重复条目，且信号随各自翻转时刻分批出现（不再一轮一坨同类型）。
	// English: push flipped signals into the message center right away (with live snapshot quotes). It shares the
	// stable code@交易信号@strategy keys with the main-loop syncMessages, so near-realtime writes land first and the
	// main loop just refreshes the same keys — no duplicates, and signals trickle in per flip instead of one per round.
	if len(emit) > 0 {
		var bullE, bearE []combat_agent.Signal
		for _, sig := range emit {
			if sig.Direction == "做空" {
				bearE = append(bearE, sig)
			} else {
				bullE = append(bullE, sig)
			}
		}
		// 近实时翻转信号同样固化进"信号日志"（signal_records），
		// 让 LLM Debug 的信号批次弹窗/日志能展示近实时信号，而非只进消息中心。
		// English: also persist near-realtime flipped signals into signal_records so the
		// LLM Debug signal-batch panel can show them, instead of only the message center.
		e.captureSignalRecords(len(scores), emit)

		e.syncMessages(bullE, bearE, nil, nil, quotes)
	}

	// 模拟盘撮合 + 实盘下单（§统一纪律·探针+扳机）：
	// 探针每轮喂入【全量活跃买入信号】（非仅翻转 emit）——翻转信号只出现一次，
	// 买入确认状态机无法据此判定"信号是否持续存在"；全量活跃集才能观察连续性，
	// 让插针假信号（一次翻转后即消失）在确认窗内被过滤，同时修复此前卖出侧纪律信号
	// 只在"本轮有翻转"时才被并入模拟盘的遗漏（exit 独立于 buy 翻转，应每轮送达）。
	// English: paper fill + live buy under the unified discipline — feed the FULL active buy set each
	// probe round (not just flips): a flip emits once, so persistence (the buy-confirm gate's input)
	// can only be observed from the full active set, filtering pin-bar one-shot signals. This also
	// fixes exit/discipline signals only reaching paper when a buy flip happened that round.
	if len(sigs) > 0 {
		var buys []combat_agent.Signal
		for _, sig := range sigs {
			if sig.Direction == "做多" && sig.Action == "buy" {
				buys = append(buys, sig)
			}
		}
		// 模拟盘撮合：全量活跃 buy 信号 + 卖出侧纪律信号（止损/止盈/移动止盈/当日跌幅）。
		// English: paper fill — full active buys + sell-side discipline signals (stop-loss/TP/trailing/daily-drop).
		// §QUOTE_POOL_SPLIT: 撮合前先给缺行情的买入信号入池并供价——信号进确认窗即开始被监控，
		// 确认窗满后用快照实时价撮合（实盘/模拟盘同段 buys 一并受益），消除"信号稳定却行情缺失"整轮拒绝。
		// English: before filling, ensure buy-signal codes lacking a live quote are monitored & priced this
		// round — a signal is observed from the start of its confirm window and filled at the fresh snapshot
		// price once confirmed (paper and live both benefit), removing whole-round "signal present, no quote" rejects.
		e.ensureBuyQuotes(buys, quotes)
		// §DYN-SIZE P3：登记本轮买入信号的质量分桶键 + 用本轮快照结算已到期的样本
		// （Enhance.DynWeight 关闭时零操作）。放在分发之前——登记与准入看到同一批信号。
		e.observeSignalQuality(buys, quotes, emotionPhase)
		exitSell := append(append([]combat_agent.Signal{}, exitSigs...), alertSigs...)
		e.paperSignals(buys, exitSell, quotes, roundSellMode)

		// 实盘 auto 下单（§FIX-0921f 接线点 → §SIGNAL_CONTROLLER 20260917）：
		// 全量活跃买入信号送信号控制器 live 通道统一裁定（战法白名单/黑名单/持续性确认窗，
		// 原 realBuyConfirmPass+autoPlace 内联白名单两闸门收敛为此一处），pass 私才 autoPlace。
		// 本方是探针清理权的全量喂入方（prune=true）；主循环子集喂入只推进不清理。
		// autoPlace 与主循环共享幂等键（signal_id=buy:code:strategy:交易日），双通道叠加被
		// orders 表唯一约束拦重，不会重复下单。
		// English: single live dispatch entry — controller-admitted buys only; this full-feed prunes stale probes.
		e.dispatchLive(buys, quotes, true, time.Now())
	}

	// §DYN-T 批 8（W8-B）实盘日内回转的每轮驱动，位置**刻意在这条链的最末**（本轮战略买入分发
	// dispatchLive 与战略卖出 pushRealAdvice 都已跑完）：
	//   - §8.7 优先级表要求「强买卖信号执行 > 做 T」——T 只能吃信号执行剩下的额度与票，
	//     放在分发之前会让一条日内低吸腿在同一轮里抢在战略买入前面；
	//   - §8.4.3 的一次性消费也依赖这个次序：战略先消费本轮判定，T 后消费（引擎侧
	//     tMarkStrategicConsumed 在 dispatchLive/autoPlaceScaled 里记账）；
	//   - 与纸面钩子（registry.dispatchPaperMark 的 runIntradayT）同频率，但**每轮无条件拨**：
	//     正 T 的第二腿等的是价差不是信号，本轮无信号时配对/收摊照样要推进。
	// English: the live round-trip driver, deliberately last — after this round's strategic buy/sell
	// dispatch (signal execution outranks T), and unconditionally each round (pairing waits for a
	// spread, not a signal).
	if ctrl := e.QMTController(); ctrl != nil {
		e.runIntradayTLive(e.liveOwner(), ctrl, quotes)
	}

	// §SELLPOINT-UNIFY P3 模拟盘并轨：5s 轮同样推进纸面双账统一卖出裁决（与主循环 13e-pre
	// 共享同一 (通道,账号,代码) 状态机，窗口以真实时钟推进；close/trim 各自幂等去重，双轮
	// 叠加不会重复卖）。放在撮合分发之外无条件跑——本轮无信号也要推进观察窗。
	// English: the 5s round also advances the paper-ledger unified sell judge (same state machine,
	// wall-clock windows; idempotent close/trim dedup makes the dual-round overlay safe).
	e.judgePaperLedgers(sellJudgeFeed{
		Scores:      scores,
		D1Scores:    d1Scores,
		BearReasons: bearReasons,
		PoolQuotes:  exitQuotes,
		SnapQuotes:  quotes,
	}, roundSellMode)

	// 模拟盘估值与日净值：每轮用实时快照价刷新持仓市值，并记录当日净值点。
	// English: paper mark-to-market + daily equity point each round, using the live snapshot.
	e.paperMark(quotes)

	// §LLM 面板修复：近实时循环也捕获一次 Stage 快照（待归因原始新闻 + 已归因事件），
	// 保证主循环空闲/无 L2 时 LLM 诊断页主面板仍有"原始新闻缓存"可看（内部 60s 节流）。
	// English: the near-realtime loop also captures a Stage snapshot (pending raw news + attributed
	// events) so the LLM debug main panel shows a raw-news cache even when the main loop is idle
	// or no L2 news arrived (internally throttled to ≥60s).
	e.captureNearRealtimeStage()

	// 有分数才更新看板并落盘（保持与 8a/8b 主循环同口径）
	if len(scores) > 0 {
		// 为做多/做空 Pass 信号补全真实 D1 事件信息（评分/负面拦截/LLM理由 + 事件标题），随信号固化展示。
		// 事件标题来自看板聚合器里主循环刚归因的新闻事件（近实时循环不重新归因）。
		// English: backfill real D1 event info (score/blocked/LLM reason + event title) onto long/short Pass
		// signals so it rides along when pinned/displayed. The event title comes from the dashboard aggregator's
		// news events (attributed by the main loop — this loop does not re-attribute).
		var fastBriefs map[string][]combat_agent.NewsBrief
		if cur := e.agg.Current(); cur != nil && len(cur.NewsEvents) > 0 {
			fastBriefs = newsBriefsByCode(cur.NewsEvents)
		}
		if e.newsAgent != nil {
			if all := e.newsAgent.AllEvents(); len(all) > 0 {
				// 当日全量已打标事件更全：优先用它覆盖简报（个股级事件本轮可能没过阈值，但信号标题仍应有事件）
				// English: today's full attributed store is richer — prefer it so signal D1 titles still resolve
				// even when an individual-stock event didn't clear this round's threshold.
				fastBriefs = newsBriefsByCode(all)
			}
		}
		enrichSignalsWithD1(sigs, d1Scores, fastBriefs)
		// 固化当日信号：本轮 Pass 信号按 code@strategy 覆盖写盘（跨重启恢复，信号固化一天）
		// English: pin today's signals — this round's Passed signals overwrite the store per code@strategy
		// (restored across restarts, pinned for the day).
		if e.signalStore != nil {
			e.signalStore.Upsert(sigs)
		}
		// 展示信号 = 当日固化信号 + 本轮新翻转信号（固化信号未被新一轮评分替换前持续显示）
		// English: displayed signals = pinned day signals + this round's newly-flipped signals.
		e.agg.UpdateFast(scores, mergeSignals(emit, e.signalStore.List()), e.rpt)
		e.fastScoreStore.Save(data.TradingDayDate(cntime.Now()), scores)
		// 本轮全部 Pass 信号并入 5s 监控池：让展示接口优先走批量快照（而非每票 TTL 兜底），
		// 现价/涨跌幅真实且不加重上游逐票请求。
		e.syncSignalPool(sigs, nil, nil)
	}

	// 记录本轮新翻转出来的信号（供排查）
	if len(emit) > 0 {
		for _, sig := range emit {
			log.Printf("[engine] 近实时信号 %s(%s) %s action=%s dir=%s price=%.2f 分=%.0f/%s",
				sig.Code, sig.Name, sig.Strategy, sig.Action, sig.Direction, sig.Price, sig.Confidence*100, sig.Reason)
		}
	}

	// SSE 通知前端分数已刷新（§MARKET_RISK_GATE F2/B3：附市场环境条所需的市场状态/仓位档/风险档）
	if e.sse != nil {
		_, mktState, maxPos, riskTier, riskReasons := e.MarketEnvSnapshot()
		e.sse.Broadcast(map[string]interface{}{
			"type":         "score",
			"count":        len(scores),
			"signals":      len(emit),
			"emotion":      emotionPhase,
			"market_state": mktState,    // bull/range/bear（状态机关闭=空串，前端隐藏状态徽标）
			"max_pos_pct":  maxPos,      // 状态机建议仓位档（0=未启用）
			"risk_tier":    riskTier,    // 风险档 Red/Yellow（B3，空=无风险档）
			"risk_reasons": riskReasons, // 风险档触发原因（供 F2 徽标 tooltip）
			"time":         cntime.Now().Format("15:04:05"),
		})
	}
}

// logNShapeDiag 打印本轮 N 形候选诊断概要 + 最可能出信号的若干明细。
// 排序：Pass（含一突/二突标记）在前、其余按总分降序，最多展示 8 条，避免刷屏。
func (e *Engine) logNShapeDiag(emotionPhase string, diags []combat_agent.NDiag) {
	// 概览四桶计数：Pass/Fail、D1=0 拦截（事件缺失）、总分不足（D1 有值但分数不够）——
	// 一眼区分"N 信号缺失"是事件问题还是评分问题
	pass, fail, d1Zero, totalLow := 0, 0, 0, 0
	for _, d := range diags {
		if d.Pass {
			pass++
		} else {
			fail++
		}
		if d.D1 <= 0 {
			d1Zero++ // D1 被归 0（无实质事件）→ N 形直接失去入场支撑
		} else if !d.Pass {
			totalLow++ // 事件在但总分不够水位
		}
	}
	log.Printf("[engine] N形诊断 emotion=%s 候选=%d pass=%d fail=%d d1=0拦截=%d 总分不足=%d",
		emotionPhase, len(diags), pass, fail, d1Zero, totalLow)
	// 概览打日志：Pass 优先 + 总分降序，最多 8 条明细，避免 294 条候选把日志刷成泥潭
	sort.Slice(diags, func(i, j int) bool {
		if diags[i].Pass != diags[j].Pass {
			return diags[i].Pass // Pass 优先（含一突/二突标记），先给最可能出信号的
		}
		return diags[i].Total > diags[j].Total // 同 Pass 状态比总分
	})
	for i, d := range diags {
		if i >= 8 {
			break
		}
		log.Printf("[engine] N形候选 %s(%s) d1=%.0f total=%.0f level=%s tag=%s pass=%v | %s",
			d.Code, d.Name, d.D1, d.Total, d.Level, d.Tag, d.Pass, d.Reason)
	}
}

// invalidateBrokenSignals 校验当日固化买入信号：现价跌破信号触发价（sig.Price）视为买入依据破坏，
// 对 code@strategy 打失效墓碑——移出固化存储（当日不再固化/展示）+ 删除消息中心对应条目 + 日志。
// 仅处理做多信号；行情缺失/价格无效时跳过（等下一轮有数据再判）。
// English: validates today's pinned buy signals — when the live price falls below the signal trigger
// (sig.Price) the buy premise is broken, so code@strategy gets an invalidation tombstone: it's removed
// from the pinned store (no longer pinned/shown today), its message-center entry is deleted, and it's logged.
// Only long signals are processed; missing/invalid quotes are skipped and re-checked next round.
// invalidateBrokenSignals 校验当日固化的做多买入信号，对失效信号打墓碑：
//  1. 现价跌破触发价（sig.Price）→ 买入依据破坏；
//  2. N 形(n_shape)信号当前 D1=0（无实质事件）→ 不再具备"有 D1 事件"+一突 的买入前提。
//
// 命中即移出固化存储（当日不再固化/展示）+ 删除消息中心对应条目 + 日志。
// 仅处理做多信号；行情缺失/价格无效时跳过（等下一轮有数据再判）。
// English: validates today's pinned buy signals and tombstones stale ones — (1) live price below the
// trigger sig.Price; (2) an n_shape signal whose current D1=0 (no substantive event) no longer meets the
// "valid D1 + breakout" premise. Tombstoned signals are removed from the pinned store (not shown/pinned
// again today), their message-center entry is deleted, and it's logged. Long signals only; missing/invalid
// quotes are skipped and re-checked next round.
func (e *Engine) invalidateBrokenSignals(md map[string]*strategy_engine.StockMarketData, d1Scores map[string]combat_agent.D1Score) {
	if e.signalStore == nil || e.msgStore == nil {
		return
	}
	// §P2#24 已持有持仓不参与墓碑判定：买入后已成交持仓的信号是"持有中"的呈现，
	// 现价跌破触发价只是浮亏，不是"买入依据破坏"——若照常打墓碑会把已买信号从
	// 当日固化/消息中心抹掉，用户看不到自己买的票。仅对未持有的 code 判失效。
	// rpt 为 nil（测试/未装配账本）时跳过豁免逻辑，保持原有墓碑行为。
	// English: P2#24 — signals whose code is currently held are NOT tombstoned: a filled position is a
	// hold, not a "broken buy premise"; tombstoning it would wipe the bought signal from today's pinned
	// store and message center. Only non-held codes are candidates for invalidation. When rpt is nil
	// (tests / no book attached) the exemption is skipped and the original tombstone behavior is kept.
	held := make(map[string]bool, 8)
	if e.rpt != nil {
		for _, c := range e.rpt.HeldPositionCodesFor(e.userID) {
			held[c] = true
		}
	}
	pinned := e.signalStore.List()
	if len(pinned) == 0 {
		return
	}
	for _, sig := range pinned {
		if sig.Direction != "做多" {
			continue
		}
		if held[pureTsCode(sig.Code)] {
			continue
		}
		smd := md[sig.Code]
		// 现价跌破触发价 → 买入依据破坏
		if smd != nil && smd.Quote != nil && smd.Quote.Price > 0 && sig.Price > 0 && smd.Quote.Price < sig.Price {
			e.signalStore.Invalidate(sig.Code, sig.Strategy)
			e.msgStore.Delete(sig.Code + "@交易信号@" + sig.Strategy)
			log.Printf("[engine] 失效墓碑: %s(%s) %s 现价%.2f<触发价%.2f 买入依据破坏, 已移除信号",
				sig.Code, sig.Name, sig.Strategy, smd.Quote.Price, sig.Price)
			continue
		}
		// N 形信号当前无有效 D1（无实质事件被归 0）→ 不具备买入前提；
		// 但 LLM 失败待重试（RetryPending，Score=0 是占位而非真实归0）不触发墓碑，
		// 等重试队列下轮重新调 LLM 拿到真实分数再判。
		// English: n_shape pinned signal whose current D1 is 0 (no substantive event) — premise no longer
		// holds. But a RetryPending entry (Score=0 is a placeholder, not a real zero) must NOT tombstone:
		// wait for the retry queue to re-score it via LLM next round.
		if sig.Strategy == string(strategy.SignalNShape) {
			if d, ok := d1Scores[sig.Code]; ok && d.Score <= 0 && !d.RetryPending {
				e.signalStore.Invalidate(sig.Code, sig.Strategy)
				e.msgStore.Delete(sig.Code + "@交易信号@" + sig.Strategy)
				log.Printf("[engine] 失效墓碑: %s(%s) n_shape 当前D1=0(无实质事件), 已移除信号", sig.Code, sig.Name)
			}
		}
	}
}

// countAction 统计信号列表中指定 Action 的条数（如只统计 "buy"，用于 SSE 通知计数）。
// 仅计数可操作买入信号（Action=="buy"），观察类信号（watch/brief）不计入浏览器通知数量。
// English: counts how many signals carry the given Action (e.g. only "buy"), used for SSE notification counts.
func countAction(sigs []combat_agent.Signal, action string) int {
	n := 0
	for _, s := range sigs {
		if s.Action == action {
			n++
		}
	}
	return n
}

// countUniqueBuyCodes 统计做多/做空可操作买入信号各自覆盖的【去重股票数】。
// §修复 P2#23：SSE toast 数字此前数的是原始信号条数——同一只股票会被多战法同时扫中，
// 294 条原始信号去重后只有 76 只，与"信号列表（按 code 去重展示）"数量对不上
// （用户反馈 toast 40+ 而列表仅 21 条）。改为按 code 去重后计数，口径与列表一致。
// English: counts the DEDUPLICATED stock codes behind long/short actionable buy signals. The toast
// previously counted raw signal rows — the same stock can be caught by several strategies at once
// (294 raw rows → 76 unique codes), mismatching the code-deduped signal list. Dedup by code here so
// the toast matches what the list shows.
func countUniqueBuyCodes(sigs []combat_agent.Signal, action string) int {
	seen := make(map[string]struct{})
	for _, s := range sigs {
		if s.Action == action && s.Code != "" {
			seen[s.Code] = struct{}{}
		}
	}
	return len(seen)
}

// filterTransitionSignals 状态翻转去重（纯函数）：返回本轮应广播的信号 + 下一轮去重状态。
// 仅当某股某战法从 非Pass → Pass 翻转时广播；持续 Pass 不重发；翻回后再翻上会再发。
// 这是"信号翻转才发"机制的核心：避免同一信号每轮重复推送，只在状态变化时通知前端。
// English: state-transition dedup (pure function): returns signals to broadcast this round + next-round state.
// Only emits when a stock/strategy flips from non-Pass to Pass; sustained Pass is not re-sent; re-flip after
// flip-back does re-emit.
func filterTransitionSignals(sigs []combat_agent.Signal, prev map[string]map[string]bool) (emit []combat_agent.Signal, next map[string]map[string]bool) {
	// 双缓冲区翻转检测：prev 记录上一轮 Pass 状态，next 为本轮新状态；
	// 仅当某股某战法从 非Pass → Pass 翻越状态边界时放入 emit，持续 Pass 不重发。
	next = make(map[string]map[string]bool, len(sigs))
	for _, sig := range sigs {
		was := prev[sig.Code][sig.Strategy]
		if !was {
			emit = append(emit, sig)
		}
		m := next[sig.Code]
		if m == nil {
			m = make(map[string]bool)
			next[sig.Code] = m
		}
		m[sig.Strategy] = true
	}
	return emit, next
}

// pushRealAdvice 实盘持仓处理分析（AUTO_TRADING_PLAN M1）：qmt.enabled 时对真实持仓生成建议。
// 每 5s 读 real_positions → trading.Advise（复用卖出侧 + 加仓/格局规则）→ SSE 推前端实盘 tab。
// 熔断健康探测也在此节流执行（网关失联 → 暂停下单并告警）。仅交易时段运行（盘后省内存）。
// sellMode=§M9（2026-09-22 修复批）轮首快照：sell_unified_mode 由宿主循环本轮开始时读一次注入，
// 本函数内三个消费点（统一裁决 runSellUnifiedJudge / 投影与旧五路取舍 Advise / 来源闸
// autoExecuteRealSellsRound）共用同一快照——旧实现各自独立读配置，shadow→on 中途翻转会出现
// 「旧路被来源闸关闭、统一投影又没生成」的既无卖出也无裁决的保护空轮（保护性止损跳过一轮）。
// English: live position advice — sellMode is the round-start sell_unified_mode snapshot (§M9);
// every consumer inside this round reads the snapshot, never the live config, so a mid-round flip
// can no longer produce a round with neither the legacy path nor the unified projection.
func (e *Engine) pushRealAdvice(md map[string]*strategy_engine.StockMarketData, scores map[string]combat_agent.StockScores, d1Scores map[string]combat_agent.D1Score, emotionPhase string, quotes map[string]*data.StockInfo, bearReasons map[string]string, sellMode string, feed liveSignalFeed) {
	e.mu.RLock()
	ctrl := e.qmtCtrl
	realStore := e.realStore
	agent := e.combatAgent
	marketAPI := e.marketAPI
	sse := e.sse
	e.mu.RUnlock()
	if ctrl == nil || realStore == nil || agent == nil {
		return
	}

	// 2026-11-10 Q8（§1.3 第 14 项④，owner 裁决）：qmt.enabled=false = 半自动模式 =
	// 只停自动执行，建议链照常输出（买卖指令推到消息/建议面供人工执行），绝不当作
	// "量化系统停摆"。旧实现在这里 !ctrl.Enabled() 直接整链早退，断链/关闭时建议面
	// 一次都不响。放开后执行侧仍有三层既有安全网兜底：
	//   ① autoExecuteRealSellsRound 的 Enabled 闸（disabled 时只打节流告警不下单）；
	//   ② controller.placeOrder 底层 "qmt disabled" 硬拒（controller.go，一切单都不可能出去）；
	//   ③ autoPlaceScaled 的自动下单闸（engine.go，买入入口原样保留）。
	// 取数语义不动：acctBook = accountBookFor（manual_book_source.go 两维独立选源，原样复用）。
	// §WIRING-D-20261117（owner：及时上报持仓/资金 + 复用云端止盈止损计算与通知）：上面这条
	// Q8 裁决当时漏改了一半——本函数仍留着一句 `!ctrl.Enabled() 整链早退`，与注释自相矛盾，
	// 于是外脑/半自动（现网运营账号 qmt.enabled=false，执行在盒子自闭环）时，云端对**上报来的
	// 实盘持仓**一份止盈止损/清仓建议都不算、syncMessages/pushCriticalAlerts 通知也不发，
	// "为什么没提醒"和"为什么没自动卖"在 disabled 态双双静默。删掉那句早退：建议生成+通知照跑，
	// 下单仍由上面三层安全网挡住（NoopExecutor + placeOrder 硬拒 + autoExecuteRealSellsRound 闸）。
	if !data.IsActiveSession(time.Now()) {
		return
	}
	// §SIGNAL-WATCH（2026-12-16）：活性登记放在 IsActiveSession 早退之后、liveExec 之前——
	// 午休/盘后快照冻结时不写心跳（否则 13:00 开盘会拿午休的陈旧活性撤单）；
	// 同一轮里写入在前、SweepOrders 判读在后（零延迟）。两把开关都关着时零查询。
	e.publishSignalLive(feed)
	liveExec := ctrl.Enabled()

	// 网关相关的执行辅助（健康探测/对账/撤单闭环/改价/交割对账）只在 Enabled 时跑——
	// 与旧行为逐字一致：disabled（断链/半自动）时这些调用一次都不发生。
	if liveExec {
		// 熔断健康探测（节流：miss_heartbeat_sec/2）
		// §CB-TICKWINDOW（2026-09-21 误熔实录）：只在连续竞价窗口探测/计失联。QMT 内嵌桥的心跳由
		// handlebar-tick 驱动，盘前/开盘竞价（9:15-9:30）与收盘竞价（14:57-15:00）行情不推进，
		// 桥必然静默——按失联口径会计时误熔（当日 09:10:27 误熔、09:25-09:30 断流）。真断线仍有
		// 双保险：网关 disconnect 回报即时 SetTripped 熔断 + 9:30/13:00 后探测 2 分钟内熔断。
		if data.IsContinuousTrade(time.Now()) {
			ctrl.HealthCheck()
		}
		// §W6-a 周期对账（默认 5min 节流）：首尔侧主动拉网关持仓落库，终结"双向对账均不存在"的盲区
		ctrl.MaybeReconcile(5 * time.Minute)
		// §R4-1 撤单闭环（30s 节流 + 每日收盘清单）：未成交超时自动撤 / 占位行降级 / 收盘清单，
		// 根除"已报委托悬置整天虚耗买入纪律预算"的悬置态（内部自节流，5s 循环调用无额外开销）
		if res := ctrl.SweepOrders(time.Now()); res != nil {
			_ = res // 摘要日志已在 SweepOrders 内按需打印
		}
		// §BUY-REPRICE（2026-11-05，owner「根据 vwap 动态更新买入价格」）：紧挨着撤单闭环跑——
		// 同一条撤单出口（Controller.RequestCancel）、同一个禁撤窗、同一份动作快照，
		// 只是触发条件不同。缺省关（vwap_reprice_pct=0）时这个调用一次查询都不做。
		e.repriceStaleBuys(ctrl, e.snapshotQuotes(), time.Now())
		// §WS-B 券商交割单三方对账（默认关闭；启用后每日 settle_at 后对账一次，差异告警+可选补记）
		if sc := ctrl.Config().Settle; sc.Enabled {
			ctrl.MaybeSettleDay(data.TradingDayDate(cntime.Now()), sc.Mode, sc.At, true)
		}
	}

	// §ADVICE-PER-ACCOUNT（2026-12-07）：实盘建议从「单 owner」改为「遍历本引擎成员」。
	// 旧实现 sendTo=e.liveOwner() 只服务一个账号，非实盘账号（facai2027 等）永远看不到
	// 自己持仓的建议；读面又回落 operatorID，于是屏上显示的是 admin 的票。
	// 现在按 memberIDs() 逐个计算：每个 uid 用自己的账本/配置/纪律状态机，SSE 只推给本人。
	// 下单（autoExecuteRealSellsRound / M8 / 撤单闭环）仍严格 owner-only，非 owner 只算建议不下单。
	// English: per-account advice — iterate this engine's members; each uid uses its own book,
	// config and discipline tracker. Order execution stays owner-only.
	owner := e.liveOwner()
	for _, uid := range e.memberIDs() {
		e.pushRealAdviceForUser(uid, owner, md, scores, d1Scores, emotionPhase, quotes, bearReasons, sellMode,
			ctrl, realStore, agent, marketAPI, sse)
	}
}

// pushRealAdviceForUser 为**单个账号**生成并推送实盘持仓建议（§ADVICE-PER-ACCOUNT §3.1 抽出的循环体）。
//
// 拆出来的原因：旧 pushRealAdvice 把「实盘 owner」与「建议归属」绑成同一个身份，共享引擎下
// 只能服务一个账号。这里每个 uid 用**自己的**账本（accountBookFor）、**自己的**账号配置
// （GetQMTConfigFor，而不是 ctrl.Config()＝owner 的配置）、**自己的**纪律状态机
// （disciplineTrackerFor）与撤单动作（仅 owner 有）。
//
// 下单隔离：只有 uid == owner（本引擎实盘归属）时才跑 M8 兜底清仓 / 自动卖出 / 撤单动作；
// 非 owner 一律只算建议、只推卡片，绝不下单。判据复用 controller 既有三闸，不新写。
// English: per-uid advice body — own book, own account config, own discipline tracker. Execution
// (M8 / auto-sell / cancel actions) is gated to the engine's live owner only.
func (e *Engine) pushRealAdviceForUser(uid, owner string,
	md map[string]*strategy_engine.StockMarketData,
	scores map[string]combat_agent.StockScores,
	d1Scores map[string]combat_agent.D1Score,
	emotionPhase string,
	quotes map[string]*data.StockInfo,
	bearReasons map[string]string,
	sellMode string,
	ctrl *trading.Controller,
	realStore *store.DB,
	agent *combat_agent.Agent,
	marketAPI *data.MarketAPI,
	sse *server.SSEBroker,
) {
	isOwner := uid != "" && uid == owner
	// §MANUAL-BOOK-FALLBACK（11-06）：买卖建议/推送必须和动态仓位读同一本账。
	// 桥断时若只把动态仓位切到手动实盘、推送仍读空掉的 real_positions，
	// 屏上的「留/加/减/走」就会和真实计算输入相反——这正是方案 §2.12 的落点。
	acctBook := e.accountBookFor(uid)
	// §COST-BASIS（2026-12-04）：成本口径开关（rules.qmt.cost_basis_replay，缺省开）每轮同步到账本层。
	// 同步成进程级原子量而不是每次成交去读配置：成交/对账路径在 store 里没有 config 依赖，
	// 也不该为了一次布尔判断把配置管理器带进存储层。关掉后下一笔成交/对账即回到增量加权。
	// §ADVICE-PER-ACCOUNT §3.5：该开关按 uid 同步，非实盘账号不参与云端成本重算（手工账为准）。
	e.syncCostReplaySwitch(uid, realStore)
	positions, err := acctBook.Positions, acctBook.PositionsErr
	if err != nil || len(positions) == 0 {
		// §GAP2-W1 平仓归零（资损级修复）：空仓时把 M8 组合回撤的进程内峰值基线清零。
		// 旧实现提前 return 且从不重置 m8PeakTotal——注释宣称"平仓后基线归零"但代码没做，
		// 后果：峰值 16 万 → 全平 → 再建仓 10 万时回撤判定 (10-16)/16=-37.5% 直接命中阈值，
		// 新仓位被立刻整体强平；用户再入场再触发，死亡螺旋直到进程重启。归零后新基线从当前市值起算。
		// English: §GAP2-W1 reset-on-flat: when the book is empty, clear the in-process M8 drawdown
		// peak. The old early-return never reset m8PeakTotal despite the comment claiming it did.
		// §ADVICE-PER-ACCOUNT：只有本引擎实盘 owner 才维护 M8 基线；非 owner 空仓直接跳过，
		// 否则共享引擎里 A 的空仓会把 B 的峰值清掉（串账）。
		if err == nil && len(positions) == 0 {
			if isOwner {
				e.mu.Lock()
				e.m8PeakTotal = 0
				e.mu.Unlock()
				e.saveM8Peak(0) // §R4-7 空仓归零同步落盘
				// §TRADE-CARD（2026-11-05）空仓**不等于没发生交易级动作**：这条链上最常见的撤单
				// 恰恰是建仓买单——那只票还没买进来，持仓表里根本没有它的行。旧实现在这里直接 return，
				// 于是"系统撤了一笔单"这件事在屏上与提醒里一次都不出现（owner 要的 撤/留/加/减/走
				// 五个动作里，撤 是唯一会整天不响的）。这里只走"不需要持仓"的那两条投影腿。
				e.pushTradeLevelWithoutPositions(uid, ctrl, sse)
			}
		}
		return
	}

	// §MANUAL-ANCHOR-HIGH（2026-12-04）：手动账的「期间最高价」由云端每轮按行情抬高。
	// 只走手动账一种来源——柜台账的最高价由 persistLiveSellAnchors → RaiseRealPositionHigh 写，
	// 两本账各写各的（写串了就是"人敲的数"被当成"券商证据"）。开关关掉时本函数第一行就返回，
	// 一次行情查询都不发。
	if acctBook.PositionsSource == accountSourceManual {
		e.raiseManualHighWater(uid, positions)
	}

	// 组装分析入参：复用本轮打分池的行情/日K/分数（不额外拉取）
	exitQuotes := make(map[string]*data.StockInfo, len(md))
	exitDayK := make(map[string][]data.KLine, len(md))
	for code, smd := range md {
		if smd == nil {
			continue
		}
		if smd.Quote != nil && smd.Quote.Price > 0 {
			exitQuotes[code] = smd.Quote
		}
		if len(smd.KLines) > 0 {
			exitDayK[code] = smd.KLines
		}
	}

	// 统一纪律裁决引擎惰性初始化（§统一纪律 B）：实盘止盈/止损/移动止盈/深破走探针+扳机状态机，
	// 与模拟盘同口径。§ADVICE-PER-ACCOUNT §3.1：按 uid 分家（共享引擎下绝不能共用一个实例，
	// 否则 A 的止损探针状态会被算到 B 头上）。
	// English: per-uid unified-discipline tracker — a shared instance would cross-contaminate
	// probe/trigger state between members of a shared engine.
	dt := e.disciplineTrackerFor(uid)

	// §REFACTOR_UNIFIED_SELL P2：统一卖出裁决先于展示拼装运行（同轮行情/信号，留痕与卡片时刻对齐）。
	// shadow（缺省）只留痕不改行为；on 时本轮裁决处置/观察结论经 unifiedSellViews 投影为卖出卡片
	// 唯一来源，旧五路在 Advise 内整体跳过。
	// §M9（2026-09-22 修复批）sellMode=轮首快照（入参），本轮所有消费点（裁决/投影/来源闸）
	// 一律用它，函数内不再读配置——旧实现此处+runSellUnifiedJudge+autoExecuteRealSells 一轮三读，
	// 翻转时机不当即产生「既无旧路卖出也无统一投影」的保护空轮。
	// English: §M9 — sellMode is the round-start snapshot threaded in by the host loop; every
	// consumer in this round uses it instead of re-reading config.
	sellVerdicts := e.runSellUnifiedJudge(uid, positions, exitQuotes, quotes, scores, d1Scores, bearReasons, sellMode)
	// §PROD-T1 可卖量一次装配：Advise 的 T+1 卖出闸与 P2 处置降级共用同一口径。
	sellableQty := sellableQtyByCode(realStore, uid, positions)
	var sellProjection []trading.UnifiedSellView
	if sellMode == "on" {
		sellProjection = e.unifiedSellViews(positions, sellVerdicts, sellableQty)
	}

	// §ADVICE-TACTICS B（2026-11-05）：每轮读一次当日「动态仓位快照」，把建议行上的股数/金额
	// 接上。读的是 engine 自己每轮写的那张表（§DECISION-TODAY），与 GET /api/signals/decisions
	// 同一个 day-keyed 读面、同一把 day 尺子（写入侧用 data.TradingDayDate，这里必须同源，
	// 否则节假日两侧算出的 day 不一样就永远查不到行、表现成"建议永远没有股数"）。
	// 读取失败/无行 ⇒ 传 nil：建议照出，股数那一格缺席（前端显示「未计算」），
	// 结构上一律不许把"没读到"折成"算出来是 0"。
	// English: read the day's dynamic-sizing snapshot once per round so advice rows can carry the
	// computed qty. Read failure passes nil — the field stays absent, never a fabricated 0.
	dayKey := data.TradingDayDate(cntime.Now())
	// §ADVICE-COMPLETE E（2026-12-04）：只读"当前持仓这几只票"的定权行（原实现每轮扫当日全表）。
	// 收窄的是**读面**，不是口径：/api/signals/decisions 仍走全量函数（那是"当日全部决策"的读面）。
	// 空持仓时上游已早退，这里的 codes 至少一行；空切片仍由 store 侧挡住（不发 SQL）。
	heldCodesForDecision := make([]string, 0, len(positions))
	for _, p := range positions {
		if c := pureTsCode(p.TsCode); c != "" {
			heldCodesForDecision = append(heldCodesForDecision, c)
		}
	}
	decisions, decisionsErr := realStore.SignalDecisionsForDayCodes(uid, dayKey, heldCodesForDecision)
	if decisionsErr != nil {
		decisions = nil // 读不到＝今日读数未知：四列缺席，绝不当成"今天算出来是 0"
		log.Printf("[qmt] §ADVICE-TACTICS 当日定权快照读取失败（建议股数按缺席出）day=%s 用户=%s：%v", dayKey, uid, decisionsErr)
	}

	// §ADVICE-PER-ACCOUNT §3.1：Cfg 必须是**该 uid 的账号配置**，不能用 ctrl.Config()。
	// 旧实现传 ctrl.Config()＝本引擎构建账号（owner）的配置，共享引擎按成员循环时会把
	// owner 的止盈/止损/加仓阈值套到别人头上（串账）。GetQMTConfigFor 是账号级配置真源。
	// English: Cfg must be the target uid's own account config, not the engine's owner controller
	// config — otherwise a shared engine applies the owner's thresholds to other members.
	var qcfg config.QMTConfig
	e.mu.RLock()
	cm := e.cfgMgr
	e.mu.RUnlock()
	if cm != nil {
		if q := cm.GetQMTConfigFor(uid); q != nil {
			qcfg = *q
		}
	}
	// §TRADE-CARD A：撤单动作是**本引擎实盘 owner** 的（controller 单实例），非 owner 传 nil。
	// §ADVICE-PER-ACCOUNT：否则共享引擎里 B 的建议卡会显示 A 的撤单记录（串账）。
	var cancelActions []trading.SweepAction
	if isOwner {
		cancelActions = ctrl.SweepActions()
	}
	advices, advFilter := trading.Advise(trading.AdviceInput{
		Agent:        agent,
		MarketAPI:    marketAPI,
		Positions:    positions,
		Quotes:       exitQuotes,
		DayKLines:    exitDayK,
		Scores:       scores,
		MD:           md,
		D1Scores:     d1Scores,
		ShortEnabled: e.ShortEnabled(),
		EmotionPhase: emotionPhase,
		BearReasons:  bearReasons, // FIX#13 利空归因接线：实盘持仓命中利空 → 止损级建议 → 自动清仓
		Cfg:          qcfg,
		DiscTracker:  dt, // 统一纪律裁决（探针+扳机）
		// §PROD-T1（2026-09-18 生产实录）T+1 可卖量装配：可卖 = 持仓 − 当日买入成交
		// （store.BuyableQtyForUserSell 既有账本口径，与下单闸 §WS-A 同源）。全锁持仓在
		// Advise 内整体跳过卖出侧，杜绝"当日买入却提醒止盈/止损请手动处理"的误导提醒。
		// English: §PROD-T1 — feed per-code sellable qty (held minus today's bought fills, same
		// ledger math as the order gate) so T+1-locked positions get no sell-side advice.
		SellableQty: sellableQty,
		// §REFACTOR_UNIFIED_SELL P2：切闸开关 + 裁决投影卡片（on 时卖出建议唯一来源）。
		SellUnifiedOn:  sellMode == "on",
		SellProjection: sellProjection,
		// §ADVICE-TACTICS B：当日定权快照（可能为空=今日还没有定权读数）。
		Decisions: decisions,
		// §ADVICE-COMPLETE D：加仓行的「什么价做」＝当日信号记录里该票最后一笔有价决策价。
		// 取数走 GetSignalLogs（RLock + 深拷贝），**不许**直接读 e.signalRecords ——
		// 那是 e.mu 保护的字段，直读就是数据竞争；深拷贝也只在本轮装配时刻做一次，不持锁进 Advise。
		SignalPrices: trading.SignalPricesFromLogs(e.GetSignalLogs()),
		// §TRADE-CARD A（2026-11-05）：当日撤单闭环真做过的动作（进程内快照，owner-only）。
		// 卡上"撤"那一行只能来自这里——本层不判该不该撤，判据只住在 SweepOrders 一处。
		CancelActions: cancelActions,
	})

	// §ADVICE-PER-ACCOUNT §3.5：非实盘账号的建议按**手工账**口径计算（不参与云端 fills 重算）。
	// 必须在卡片上标明口径，否则用户会把"手工账成本算出来的盈亏"当成"券商真值"。
	// 不改前端（§2 非目标）——把口径写进 Reason，前端原样渲染。
	if !qcfg.Enabled {
		note := "按手工账，仅供参考"
		if acctBook.PositionsSource != accountSourceManual {
			note = "非实盘账号，仅供参考"
		}
		for i := range advices {
			if strings.Contains(advices[i].Reason, note) {
				continue
			}
			if advices[i].Reason == "" {
				advices[i].Reason = note
			} else {
				advices[i].Reason = advices[i].Reason + "｜" + note
			}
		}
	}

	// §ADVICE-TACTICS A：过滤不许静默——战法开关挡掉的加仓条数打一行 ASCII 锚点读数。
	// 0 条不打（与 EXEC_RULES_ALERT 同姿态：没发生的事不制造噪音），发生的每一轮都打，
	// 值班据此能一眼分清"今天一条加仓建议都没有"是没信号还是开关把所有战法都关了。
	// strategies=开关里存了几枚（0=空白名单=存量"全部开启"语义，那种形态下一律不该有 dropped）。
	if advFilter.FilteredBySwitch > 0 {
		log.Printf("ADVICE_TACTICS_FILTER dropped=%d kept=%d strategies=%d",
			advFilter.FilteredBySwitch, len(advices), len(qcfg.Strategies))
	}

	// §SHORT-2 做空战法卖出标记 → 实盘清仓级建议（Source=short_tactic，见 shortTacticCloseAdvices）。
	// §ADVICE-COMPLETE C（2026-12-04 六查补）：这些卡是 Advise 返回之后才追加的，不经过
	// attachSuggestedSellSizing ⇒ 「做多少」恒「未计算」。用同一个导出函数补一次（判据仍只一处），
	// 不在这里另写"止损=全部"。
	if extra := e.shortTacticCloseAdvices(positions, advices, exitQuotes); len(extra) > 0 {
		trading.AttachSuggestedSellSizing(extra)
		advices = append(advices, extra...)
	}
	// §SIGNAL-WATCH（2026-12-16）：卖侧活性 = 有委托键的三个卖出类别（止损/止盈/减仓），
	// 键用 realSellSignalID 同源构造、类别取 PositionAdvice.Action 原样（与自动执行同源）。
	// 必须在 shortTacticCloseAdvices 追加之后写（它的 Action 也是"止损"）。
	e.publishSellSignalLive(ctrl, realStore, uid, advices)

	// §GAP1.2 M8 组合回撤熔断（risk.M8Check 口径接线）：实盘组合市值自峰值回撤超阈值 → 全部自动卖出。
	// 此前 M8Check 是死代码；现接入实盘链路（峰值随进程内存续，平仓后基线归零）。
	// §ADVICE-PER-ACCOUNT：M8 基线/清仓是**本引擎实盘 owner** 的组合级保险丝，非 owner 不跑
	// （否则共享引擎里 A 的组合市值会被拿去和 B 的峰值比）。
	if isOwner {
		e.checkM8RealDrawdown(ctrl, realStore, positions, exitQuotes)
	}

	// §GAP1.1 实盘卖出自动化：mode=auto 且 qmt.auto_sell 开启时，止损级建议自动全仓卖出。
	// signal_id 按"码+类+日"幂等——orders 表唯一键天然防重，跨重启/跨轮次不会二次下单。
	// §ADVICE-PER-ACCOUNT §3.1：**保留 owner-only**——非 owner 只算建议不下单。
	if isOwner && len(advices) > 0 {
		// §P1-4（2026-09-15）：卖出自动执行链路透传行情快照（CurrentPrice/PrevClose 由
		// sellRealPosition 注入 OrderRequest），涨跌停闸对自动卖单真正生效。
		// §M9：来源闸吃轮首快照，与上方投影/裁决同一口径（见 pushRealAdvice 头注释）。
		e.autoExecuteRealSellsRound(uid, ctrl, realStore, advices, sellMode)
	}

	// §SELLPOINT-UNIFY P1-b/P2：卖出统一裁决通道已上移至 trading.Advise 之前运行（见上方
	// runSellUnifiedJudge），shadow 只留痕、on 走投影+来源闸执行，此处不再重复调用。

	// §TRADE-CARD（2026-11-05，owner 口径「卡完全拿量化自动交易的数据来做：撤/留/加/减/走，
	// 做 T 的也要提醒并特殊标注」）：在**自动卖出执行之后**才把做 T 的行并进列表。
	// 顺序不是洁癖：做 T 的行也落 加/减 两个动词，如果先并进 advices 再跑
	// autoExecuteRealSellsRound，一条"正 T 买腿在途"的展示行就可能被当成减仓指令再卖一笔
	// ——回转腿的买卖时机由 §DYN-T 编排自己负责（在途腿配平/收摊），展示层永远不许驱动它。
	// 撤单行同理（Advise 已把它排在列表末尾，见 advice.go 的 return）。
	cardRows := append(append([]trading.PositionAdvice{}, advices...), e.tRoundAdvices(uid, time.Now())...)

	// §TRADE-CARD：交易级提醒（撤/加/减/走四类；持有/格局/观察预警卡不推）。
	// 旧实现在这里传的是 `Enabled && mode=auto && AutoSell` 这个**开关状态**，
	// 于是风控拒掉的单照样被报成【已触发自动卖出】。现在读执行点的真实留痕（trade_action_ledger.go）。
	// English: trade-level reminders (cancel/add/trim/exit only); the "did the system act?" suffix now
	// comes from the executor's own record instead of the auto-sell switch state.
	e.syncTradeLevelAlerts(uid, cardRows)

	if len(cardRows) == 0 || sse == nil || uid == "" {
		return
	}
	// §GAP2-W2 定向推送替代全员广播（§ADVICE-PER-ACCOUNT：按 uid 逐个推，SSE 快照按 uid 存）。
	// §ADVICE-PER-ACCOUNT：tripped 是**本引擎实盘 owner** 的熔断状态，非 owner 恒 false，
	// 否则共享引擎里 B 的卡会显示 A 的熔断态（串账）。
	tripped := false
	if isOwner {
		tripped = ctrl.Tripped()
	}
	sse.BroadcastTo(uid, map[string]interface{}{
		"type":    "real_advice",
		"advices": cardRows,
		"tripped": tripped,
		// §ADVICE-TACTICS A：这一轮被战法开关滤掉的加仓条数（0=没有滤）。
		// 为什么要单独一个字段而不是只让前端数列表：过滤之后"少了 N 条"在屏上与
		// "本来就没有 N 条"长得一模一样，owner 要看得见自己关掉的是什么。
		"filtered_by_switch": advFilter.FilteredBySwitch,
		"time":               cntime.Now().Format("15:04:05"),
	})
}

// realSellSignalID 实盘自动卖出的幂等键：sell:<纯代码>:<类别>:<交易日>。
// orders 表 signal_id 唯一键天然防重：同码同类当日只下一单（跨重启/跨轮次安全）。
// 例如：sell:600519:止损:2026-08-30 表示茅台在当天的止损卖出幂等键。
func realSellSignalID(tsCode, class string) string {
	return fmt.Sprintf("sell:%s:%s:%s", pureTsCode(tsCode), class, data.TradingDayDate(cntime.Now()))
}

// fullCloseClasses 「今日全部全平类」清单（§P0-3，2026-09-15）：止损/止盈/m8 三类全平卖出
// 各持独立幂等键，剩余量必须对三类已成交做并集扣减。P2#13 只列了 止损+m8——同日 discipline
// 止盈先全平、fills 回报滞后时，止损侧仍按旧持仓量计算剩余 → 对已空仓头寸再下卖单。
// English: §P0-3 — the full set of full-close sell classes whose today's fills must be aggregated
// when computing sell remaining (stop-loss / take-profit / m8 each use an independent idempotency key).
var fullCloseClasses = []string{"止损", "止盈", "m8"}

// realSoldOrOpenQtyToday P2#13 + §P0-2/§P0-3（2026-09-15）汇总某账号某持仓「今日不可再卖量」：
//   - Σ已成交：今日各全平类（fullCloseClasses）的累计已成交数量——与单类 SumFilledQty 的区别：
//     止损/止盈/m8 是三个独立幂等键，旧实现各自只计本类的成交，若同日 止损 先全平、m8 随后再触发，
//     m8 侧剩余量仍按全量算 → 对已无仓的持仓下第二单（超额卖出）。按全部全平类累加后，
//     剩余 = 持仓量 - Σ已卖，任一类先卖多少另一类就看到剩余多少，从根源杜绝跨类重卖。
//   - Σ在途：当日非终态卖单的**未成交余量**（SumOpenSellQty）——P2#13 只覆盖「fills 已落库」的跨轮场景；
//     M8 清仓与止损建议同轮触发时（M8 卖单 fills 尚未回报），两类各按全量各下一笔全额卖单，
//     第二笔只能靠柜台「证券不足」废单兜底。把在途卖量并入后，先到者占额度，后到者剩余=0 自然跳过。
//     §N-3（2026-09-22 傍晚批复验）：在途项旧口径对 `部成` 单按**整笔委托量**计，与本函数第一项
//     Σ已成交重复数了一遍同一笔成交（双扣 → 部成后剩余量恒 ≤0，当天永不补卖）；现按订单净额
//     （qty − 该单已成交）计，两项相加恰等于「该单占住的量」。买卖两侧「部成」定义同源，
//     见 store.SumOpenSellQty 与 docs/BUGFIX_BUDGET_FREEZE_LEDGER_20260918.md（买入侧 §BUDGET_FREEZE）。
//
// English: P2#13 + §P0-2/§P0-3 + §N-3 — today's un-sellable qty for a code: Σfilled across ALL full-close
// classes (stop-loss/take-profit/m8 use independent idempotency keys; aggregating every class makes
// remaining = held − Σsold so no cross-class double-sell) plus Σ open sell **unfilled remainder**
// (non-terminal tickets; §N-3 counts a 部成 ticket at qty−filled, never its whole qty, otherwise the
// filled part is deducted twice and the remainder can never be topped up the same day).
func (e *Engine) realSoldOrOpenQtyToday(realStore *store.DB, userID, tsCode string) int {
	if realStore == nil {
		return 0
	}
	total := 0
	for _, c := range fullCloseClasses {
		total += realStore.SumFilledQty(userID, realSellSignalID(tsCode, c))
	}
	// §P0-2 在途卖单：终态（已成/已撤/部撤/废单）与「发送失败」占位行都不计入。
	// 委托 created_at 为 RFC3339（yyyy-MM-ddT…+08:00），按北京时间「当日日期前缀」过滤。
	total += realStore.SumOpenSellQty(userID, tsCode, cntime.In(time.Now()).Format("2006-01-02"))
	return total
}

// pureTsCode 剥离交易所后缀，返回纯数字代码。
// 例如：600519.SH → 600519，000001.SZ → 000001，430047.BJ → 430047。
// 用于构建幂等键（signal_id）和比对持仓代码。
// §REPLAY-INPUTS 2026-11-28：实现收进 store.PureCode 单点（本仓曾有三份同职能实现），
// 这里保留函数名与语义**一字未改**——实盘幂等键的构造点全在本地，改语义等于换键。
func pureTsCode(tsCode string) string { return store.PureCode(tsCode) }

// sellRealPosition 通过控制器对单一实盘持仓下卖出单。行情缺失时跳过（宁可不卖不以错价报单）。
// §P1-4（2026-09-15）：卖出单注入 CurrentPrice/PrevClose 行情上下文——此前只填 StalenessMs，
// 风控闸 checkLimitPrice 因 PrevClose<=0 恒 fail-open，即使打开 limit_down_block_sell，
// 跌停日自动止损单照样发出（闸门宣称的能力与实际行为不符）。行情缺失时字段为 0，
// 涨跌停闸维持 fail-open（风险敞口可退出的立场不变），但有行情即生效。
// English: §P1-4 — sell orders now carry CurrentPrice/PrevClose so the limit-up/down risk gate
// (which fail-opens on PrevClose<=0) actually sees market context; without quotes the gate stays
// fail-open (positions remain exitable) instead of blocking protective sells.
//
// intradayT §DYN-T 批 8（W8-B 不变量 12）：可选位参，**仅日内回转编排传 true**。
// 为什么加在这里而不是另写一条卖出腿：这条函数是实盘部分卖的唯一原语（行情上下文、拒单不假成功、
// 实际报出量回报三件事都只有一份实现），复制一份就意味着有一天两份会漂移——而漂移的那一份
// 恰好是管着真金白银的那一份。卖出方向的净额语义由 T 编排自己保证，风控侧只把标志当留痕。
func (e *Engine) sellRealPosition(ctrl *trading.Controller, p store.RealPosition, qty int, signalID string, price float64, class, reason string, intradayT ...bool) (int, error) {
	cfg := ctrl.Config()
	if qty <= 0 || price <= 0 {
		// §TRADE-CARD：只有"本来要卖、但拿不到价"才留痕。qty<=0 是"本就没有量可卖"，
		// 记成"本轮未下单：缺价"会在卡上凭空造一条本该静默的动作。
		if qty > 0 {
			e.recordTradeAction(tradeAction{
				Kind: tradeActionSell, Code: p.TsCode, Class: class, Placed: false,
				Reason:    "未发出：拿不到可用现价（宁可不卖也不以错价报单）",
				At:        time.Now(),
				IntradayT: len(intradayT) > 0 && intradayT[0],
			})
		}
		return 0, nil
	}
	// §FACAI-BOX-SIGNALS（2026-12-18）：盒内策略自闭环时云端不往僵尸队列发幽灵卖单。
	if ctrl.StrategySelfLoop() {
		e.recordTradeAction(tradeAction{
			Kind: tradeActionSell, Code: p.TsCode, Class: class, Placed: false,
			Reason:    "盒内自闭环（QMT 内置策略执行）：云端仅出建议、不发单",
			At:        time.Now(),
			IntradayT: len(intradayT) > 0 && intradayT[0],
		})
		return 0, nil
	}
	req := trading.OrderRequest{
		SignalID:    signalID,
		Code:        p.TsCode,
		Name:        p.Name,
		Strategy:    p.Strategy,
		Side:        trading.SideSell,
		PriceType:   cfg.PriceType,
		Price:       price,
		Qty:         qty,
		Amount:      price * float64(qty),
		CreatedAt:   cntime.Now().Format(time.RFC3339),
		StalenessMs: e.quoteStalenessMs(p.TsCode),
	}
	// §DYN-T 批 8：日内回转的卖腿带留痕标志（可选位参不传＝战略/纪律卖出，保持 false）。
	if len(intradayT) > 0 {
		req.IntradayT = intradayT[0]
	}
	// §P1-4（2026-09-15）：直接取 fetcher 最近一轮实时快照注入 CurrentPrice/PrevClose——
	// 此前卖出单只填 StalenessMs，风控闸 checkLimitPrice 因 PrevClose<=0 恒 fail-open，
	// 即使打开 limit_down_block_sell，跌停日自动止损单照样发出。快照缺失时字段为 0，
	// 涨跌停闸维持 fail-open（风险敞口可退出的立场不变），但有行情即生效。
	if q := e.snapshotQuotes()[pureTsCode(p.TsCode)]; q != nil {
		req.CurrentPrice = q.Price
		req.PrevClose = q.PrevClose // §P1-5 显式昨收字段（>0 才有值；旧语义回退见下）
		if req.PrevClose <= 0 {
			req.PrevClose = q.Close
		}
	}
	res, err := ctrl.PlaceOrder(req)
	// §TRADE-CARD（2026-11-05）卖出方向的留痕与买入侧同一形状（见 trade_action_ledger.go 文件头）：
	// 卡上的 减/走 与交易级提醒只引用"这一笔真发出去了没"，不再引用开关状态。
	// 类别原样带上（止损/止盈/减仓/m8），因为同码同日多类各持独立幂等键，混成一条就分不清
	// 今天到底是止损 fired 还是只是减了一刀。
	recSell := func(placed bool, qty int, orderID, why string) {
		e.recordTradeAction(tradeAction{
			Kind: tradeActionSell, Code: p.TsCode, Class: class, OrderID: orderID, Placed: placed,
			Qty: qty, Price: price, Reason: why, At: time.Now(), IntradayT: req.IntradayT,
		})
	}
	if err != nil {
		log.Printf("[qmt] 自动卖出 %s(%s) 失败: %v", p.TsCode, p.Name, err)
		recSell(false, 0, "", "卖出调用失败："+err.Error())
		return 0, err
	}
	if res != nil && !res.OK {
		if strings.Contains(res.Err, "duplicate") {
			// §GAP2-W1 语义更新 + §H1-MG 修订：duplicate 现在只可能意味着"当日同类卖单已真实报出、
			// 或在途/已有成交"（发送失败、**已撤零成交**的单都会经 MarkRealOrderSendFailed /
			// ResetFailedRealOrder 的同键重放放行，不再以 duplicate 形态出现），
			// 因此幂等命中=目标已达成，静默返回是正确行为。
			// §T1-PARTIAL-W5：幂等命中按"本次期望量已达成"回报，调用方照常烧槽（不能因为
			// 没有新成交就把槽留着，否则同日会重复下同键单）。
			recSell(true, qty, res.OrderID, "当日同类卖单已在（幂等命中，本轮未重复下单）")
			return qty, nil
		}
		// §H4（2026-09-22 修复批）业务拒单不再假成功：网关 200+ok:false（券商拒单等）时
		// err 为 nil，旧实现只打日志就返回 nil——调用方把"没卖出去"当成功，幂等槽（realTrimDone）
		// 被假成功烧掉，当日永不再试。控制器已把占位行降级"发送失败"（§R3-1 P0-A，同键可重试），
		// 此处按失败返回错误，由调用方决定"槽不烧、下一轮重试"。
		reject := res.Err
		if reject == "" {
			reject = "网关未受理"
		}
		log.Printf("[qmt] 自动卖出 %s(%s) 被网关拒单: %s", p.TsCode, p.Name, reject)
		recSell(false, 0, res.OrderID, reject)
		return 0, fmt.Errorf("sell %s rejected: %s", p.TsCode, reject)
	}
	// §T1-PARTIAL-W5：回报**实际报出量**（风控减量档下会小于 qty），调用方据此判断有没有残量。
	// 取不到回填值（老路径）时按请求量处理——不制造"凭空多出来的残量"。
	placed := qty
	if res != nil && res.PlacedQty > 0 {
		placed = res.PlacedQty
	}
	orderID := ""
	if res != nil {
		orderID = res.OrderID
	}
	recSell(true, placed, orderID, "卖单已受理（≠成交）")
	log.Printf("[qmt] 自动卖出 %s(%s) %d股 @%.2f 类别=%s 原因=%s → %+v",
		p.TsCode, p.Name, placed, price, class, reason, res)
	return placed, nil
}

// autoExecuteRealSells §GAP1.1 的兼容入口（未指定轮次快照的调用方/测试用）：
// 以调用时刻的配置读取作为「本轮」快照。生产链路（pushRealAdvice）一律改走
// autoExecuteRealSellsRound 并吃轮首快照（§M9），杜绝同轮内各消费点各读各的。
func (e *Engine) autoExecuteRealSells(userID string, ctrl *trading.Controller, realStore *store.DB, advices []trading.PositionAdvice) {
	e.autoExecuteRealSellsRound(userID, ctrl, realStore, advices, e.sellUnifiedModeEngine())
}

// autoExecuteRealSellsRound 自动卖出执行体（§M9：sellMode=轮首快照，函数内不读配置）。
// §R3-1 P0-B 按账号过滤：此前读全表 RealPositions()——多账号部署下 A 账号的止损建议可能
// 匹配到 byCode 映射里 B 账号的同名持仓并真实卖出（资损级）。与建议生成路径的
// §GAP2-W2 收敛口径对齐，统一走 RealPositionsForUser(userID)。
// English: R3-1 P0-B — filter positions by account: the old full-table RealPositions() could pair
// account A's stop-loss advice with account B's same-code position and really sell it.
func (e *Engine) autoExecuteRealSellsRound(userID string, ctrl *trading.Controller, realStore *store.DB, advices []trading.PositionAdvice, sellMode string) {
	if realStore == nil || ctrl == nil {
		return
	}
	// FIX#14 显式化卖出静默门槛：mode≠auto 或 auto_sell=false 时，若有止损级建议却跳单——
	// 打一条节流告警让"为什么没自动卖"一眼可见（旧实现直接 return，用户以为自动卖出已开）。
	// English: FIX#14 surface the silent sell gate — when stop-loss class advice exists but auto mode
	// is off, log a throttled warning so "why didn't it auto-sell" is visible (the old early-return
	// made users believe auto-sell was on while nothing ever fired).
	cfg := ctrl.Config()
	gated := !ctrl.Enabled() || ctrl.Mode() != "auto" || !cfg.AutoSell
	if gated {
		for _, a := range advices {
			if a.Action == "止损" {
				reason := "qmt-disabled"
				if ctrl.Enabled() {
					if ctrl.Mode() != "auto" {
						reason = "mode-" + ctrl.Mode()
					} else if !ctrl.Config().AutoSell {
						reason = "auto_sell=false"
					}
				}
				log.Printf("[qmt-gate] %s(%s) 止损级建议未自动卖出: %s (mode=%s auto_sell=%v enabled=%v)",
					a.Code, a.Name, reason, ctrl.Mode(), ctrl.Config().AutoSell, ctrl.Enabled())
				opslog.DayOnce("auto-sell-gate:"+a.Code, func() {
					opslog.Logf("quant", "止损级建议未自动卖出 %s(%s) 原因=%s", a.Code, a.Name, reason)
				})
				break
			}
		}
		return
	}
	positions, err := realStore.RealPositionsForUser(userID)
	if err != nil || len(positions) == 0 {
		return
	}
	// §REFACTOR_UNIFIED_SELL P2 切闸：sell_unified_mode=on 时唯一执行出口=裁决层 pass 处置单
	//（Source=unified）。旧「止损级任意来源直放」后门与 short_tactic 直卖后门被来源闸一并关闭；
	// M8 组合回撤熔断不经本函数（checkM8RealDrawdown 直调 sellRealPosition，独立保险丝保留）。
	// §M9：判定取轮首快照入参，与同轮 runSellUnifiedJudge/投影同一口径——旧实现在此独立读配置，
	// shadow→on 翻转时本轮既关旧路又无投影（保护空轮）。
	// English: P2 gate — under mode=on only unified-adjudicator disposals may execute here; the
	// any-source stop-loss backdoor and the short_tactic direct-sell path are closed. M8 stays a
	// separate fuse outside this function. §M9: the mode is the round-start snapshot param.
	sellUnifiedOnly := sellMode == "on"
	byCode := make(map[string]store.RealPosition, len(positions))
	for _, p := range positions {
		byCode[pureTsCode(p.TsCode)] = p
	}
	// §HIGH-CHURN-FIX §13.1（owner 2026-12-03）：减仓半平的基数=可卖量，不是持仓量。
	// 循环外一次性装配（键是完整 TsCode），避免逐票重复查账。
	sellable := sellableQtyByCode(realStore, userID, positions)
	for _, a := range advices {
		p, ok := byCode[a.Code]
		if !ok || a.RefPrice <= 0 {
			continue
		}
		if sellUnifiedOnly && a.Source != trading.UnifiedSellSourceAction {
			continue
		}
		// §统一纪律：止损级建议任何来源都自动执行（保护性不变）；止盈/减仓仅在来源为统一纪律
		// 裁决引擎（Source=discipline）或统一卖出裁决层（Source=unified，§SELLPOINT-UNIFY P2）时
		// 自动执行——战法自带止盈止损降级为触发通知，不动作。
		// English: stop-loss advice auto-executes from any source (unchanged protection; in P2 on-mode
		// the source gate above already restricts to unified disposals only); TP/trim only auto-execute
		// from the discipline engine or the unified sell adjudicator.
		var class string
		var qty int
		// §B7（owner 2026-10-22）：auto_sell_all_sources=true 时战法自带来源也纳入执行；
		// 默认 false 保持“战法自带止盈/减仓只提醒”的旧行为，便于回滚。
		executableSellSource := a.Source == "discipline" || a.Source == trading.UnifiedSellSourceAction ||
			cfg.AutoSellAllSourcesOn()
		switch a.Action {
		case "止损":
			class = "止损"
		case "止盈":
			if !executableSellSource {
				continue
			}
			class = "止盈"
		case "减仓":
			if !executableSellSource {
				continue
			}
			class = "减仓"
		default:
			continue
		}
		// §修复 R6：日级幂等键 sell:<code>:<类别>:<交易日> 统计已成交数量，仅对"剩余未成交"部分补卖；
		// 信号键追加 :r<剩余量> 桶——剩余量变化才开新单，避免部成后死循环重复下单，
		// 也保证同日同剩余量不重复刷单（broker 仍在处理该笔时）。
		// §修复 P2#13：剩余量按「今日全部全平类已成交」扣减（止损+止盈+m8），不再只看本类——
		// 否则同日 止损 全平后 m8 再触发会对已空仓的持仓下第二单（超额卖出）。
		// §P0-2（2026-09-15）：再扣「今日在途卖单」——同轮 M8 清仓先占额度后，本函数即使看到
		// 陈旧持仓快照（M8 fills 未回报）也不会再对同一持仓发第二笔全额卖单。
		// §N-3（2026-09-22 傍晚批）同剩余量幂等桶的复核结论（本条不能盲改的唯一原因）：
		//   在途项由「整笔 qty」改成「未成交余量」后，桶键仍然安全，因为**一笔被受理的新卖单会
		//   等额抬高 Σ在途**——发单成功那一刻 remaining 就下降，同轮/下轮再算必然得到更小的剩余量，
		//   于是「同剩余量」这一条件只有在①无新单被受理（duplicate/失败）或②在途单结清（终态）时
		//   才可能重现，两种情形都不该再刷单/都已被唯一键拦下。反例（旧口径）恰是相反方向：部成
		//   推进把 remaining 压成负数，`:r` 桶永不刷新 → 少卖。
		//   唯一需要留意的残余形态：某桶订单被撤且零成交时 remaining 会回到该桶旧值，此时
		//   signal_id 唯一键命中已有行 → 走 ResetFailedRealOrder（§H1-MG 已撤零成交可重试）放行，
		//   不是新缺陷，也不在本条范围。
		base := realSellSignalID(p.TsCode, class)
		filled := e.realSoldOrOpenQtyToday(realStore, userID, p.TsCode)
		remaining := p.Qty - filled
		if remaining <= 0 {
			continue
		}
		// §统一纪律：减仓半平每码每日一次（纪律状态机每轮重放 ActionTrim，须去重防反复减半）。
		// English: trim halves at most once per code per day (the discipline state machine re-fires
		// ActionTrim every round — dedup prevents repeated halving).
		// §H4（2026-09-22 修复批）幂等槽「先成功后烧」：旧实现在下卖单前置 realTrimDone、随后
		// sellRealPosition 的错误又被 `_ =` 丢弃——卖单失败（熔断/风控拒单/网关业务拒单）时当日
		// 减仓槽位已烧，之后每轮重放全被去重拦截，减仓永久错过。现在预检只读不写，卖单成功返回
		// （含 duplicate 幂等命中=目标已达成）后才回写槽位；失败打 log+opslog，槽位不烧、下一轮可重试。
		trimDay := ""
		if class == "减仓" {
			e.mu.Lock()
			if e.realTrimDone == nil {
				e.realTrimDone = map[string]string{}
			}
			day := cntime.Now().Format("20060102")
			if e.realTrimDone[p.TsCode] == day {
				e.mu.Unlock()
				continue
			}
			e.mu.Unlock()
			trimDay = day
			// §HIGH-CHURN-FIX §13.1（owner 2026-12-03）：基数=可卖量（T+1 锁仓后），
			// 不是持仓量。三个来源取最小：remaining / 柜台可卖 / 持仓行 CanUseQty。
			// 取整手后为 0 但基数够一手 => 补一手；仍为 0（可卖连一手都不到）才弃权并留痕。
			lot := ordbudget.DefaultLot
			base := remaining
			if s, ok := sellable[p.TsCode]; ok && s < base {
				base = s
			}
			if p.CanUseQty != nil && *p.CanUseQty < base {
				base = *p.CanUseQty
			}
			if base < lot {
				log.Printf("[qmt] %s(%s) 减仓半平可卖量不足一手（remaining=%d 可卖=%d），弃权", p.TsCode, p.Name, remaining, base)
				opslog.DayOnce("real-trim-under-lot:"+pureTsCode(p.TsCode), func() {
					opslog.Logf("quant", "实盘减仓弃权 %s(%s) remaining=%d 可卖=%d（可卖量不足一手）", p.TsCode, p.Name, remaining, base)
				})
				continue
			}
			// §ADVICE-COMPLETE（2026-12-04）：整手算术与展示侧共用 ordbudget.HalfLots 一处，
			// 含"半仓不足一手补一手"的既有语义；base < lot 已在上方弃权，这里 qty 必 > 0。
			qty = ordbudget.HalfLots(base)
		} else {
			qty = remaining
		}
		sid := fmt.Sprintf("%s:r%d", base, qty)
		// §H4（2026-09-22 修复批）错误不再吞：卖单失败即 log + opslog 留档（5s 轮高频，opslog 按
		// 码+类别 1 分钟节流），幂等槽不烧，纪律状态机下一轮重放同键补卖（占位行已降级"发送失败"可重试）。
		placed, serr := e.sellRealPosition(ctrl, p, qty, sid, a.RefPrice, class, a.Reason)
		if serr != nil {
			log.Printf("[qmt] 实盘自动卖单失败 %s(%s) 类别=%s: %v（幂等槽未烧，下一轮可重试）", p.TsCode, p.Name, class, serr)
			opslog.OncePer("real-sell-fail:"+pureTsCode(p.TsCode)+":"+class, time.Minute, func() {
				opslog.Logf("quant", "实盘自动卖单失败 %s(%s) 类别=%s 建议原因=%s: %v", p.TsCode, p.Name, class, a.Reason, serr)
			})
			continue
		}
		if class == "减仓" {
			// §T1-PARTIAL-W5（owner 裁决 Q7「减量放行 + 残量意图」）：风控把本单砍到可卖量时，
			// 这次只卖掉了"能卖的那一截"，剩下的量还在账上。此时**不烧当日减仓槽**——烧了就等于
			// 宣告"今天的减仓已经做完"，残量要等到次日才有人管（正是 #3 要收掉的形态）。
			// 不烧槽的效果：下一轮 remaining 会按"已报量已占额度"重算出一个更小的 qty 和新 sid，
			// 若当日还有可卖量就继续卖；等到可卖量归零，T+1 闸会把 qty 拦成 0（两档都拒），
			// 那条腿自然停下，不会空转下零股单。
			// English: when risk clamped the order, only the sellable slice went out — do NOT burn the
			// daily trim slot, otherwise the remainder waits until tomorrow (exactly the #3 defect).
			if placed < qty {
				log.Printf("[qmt] 实盘减仓 %s(%s) 减量放行：期望 %d 股、实报 %d 股，残量 %d 股当日留待下一轮（当日减仓槽不烧）",
					p.TsCode, p.Name, qty, placed, qty-placed)
				opslog.OncePer("real-trim-clamped:"+pureTsCode(p.TsCode), time.Minute, func() {
					opslog.Logf("quant", "实盘减仓减量放行 %s(%s)：期望 %d 股、实报 %d 股（T+1 可卖量不足），残量 %d 股不烧槽",
						p.TsCode, p.Name, qty, placed, qty-placed)
				})
				continue
			}
			// §H4 卖单成功后才烧当日减仓槽（duplicate 幂等命中同样视为目标达成，一样烧槽）。
			e.mu.Lock()
			if e.realTrimDone == nil {
				e.realTrimDone = map[string]string{}
			}
			e.realTrimDone[p.TsCode] = trimDay
			e.mu.Unlock()
		}
	}
}

// sellableQtyByCode §PROD-T1（2026-09-18 生产实录）：为实盘持仓批量装配"今日可卖量"
// （ts_code → 可卖 = 持仓 − 当日买入成交，走 store.BuyableQtyForUserSell 账本口径，
// 与下单 T+1 硬闸 §WS-A 同源）。日期用北京时日历日（cntime 统一时区，防首尔时钟跨天错位）。
// English: §PROD-T1 — builds per-position sellable qty (held minus today's bought fills) for the
// T+1 advice gate, using the same ledger helper as the order guard; Beijing-time day boundary.
func sellableQtyByCode(db *store.DB, userID string, positions []store.RealPosition) map[string]int {
	day := cntime.In(time.Now()).Format("2006-01-02")
	out := make(map[string]int, len(positions))
	for _, p := range positions {
		out[p.TsCode] = db.BuyableQtyForUserSell(userID, p.TsCode, day)
	}
	return out
}

// checkM8RealDrawdown §GAP1.2 M8 组合回撤兜底（risk.M8Check 口径接线到实盘）：
// 每轮用实时快照计算实盘组合总市值（缺行情的持仓按成本价兜底计入），维护进程内峰值；
// 回撤超 rules.risk_ctrl.m8_portfolio_drawdown_pct 且 m8_enabled 时全部持仓自动卖出
// （类别 m8，按日幂等）。§GAP2-W1：空仓入口真正把峰值归零重新累计（旧实现注释宣称
// 归零实际提前 return 从不重置——清仓后再入场会被陈旧峰值立即判定回撤并连环强平）。
// §R4-7：峰值持久化到 accounts/<uid>/qmt_m8.json——旧实现峰值仅进程内存，盘中重启后
// 基线从当前市值重计，回撤保护存在窗口缺口（重启前的高点被遗忘）。
func (e *Engine) checkM8RealDrawdown(ctrl *trading.Controller, realStore *store.DB, positions []store.RealPosition, quotes map[string]*data.StockInfo) {
	if realStore == nil || len(positions) == 0 {
		// §GAP2-W1 双保险归零：本函数被独立调用（如未来其他链路）时空仓同样清零基线
		// （§R4-7：连同持久化文件一并归零）。
		if len(positions) == 0 {
			e.mu.Lock()
			e.m8PeakTotal = 0
			e.mu.Unlock()
			e.saveM8Peak(0)
		}
		return
	}
	e.mu.RLock()
	cfgMgr := e.cfgMgr
	userID := e.userID
	peak := e.m8PeakTotal
	e.mu.RUnlock()
	if cfgMgr == nil {
		return
	}
	// §R4-7 进程内无峰值（刚重启）时从持久化文件恢复，回撤保护跨重启连续
	if peak <= 0 {
		peak = e.loadM8Peak()
	}
	// §F-7（20260917 缺陷修复批）启用判定收敛：阈值归一/开关检查并入 risk.M8CheckWith
	// （全系统唯一实现，R7 正数归一口径原样保留），此处只做"未启用快速返回"的预检。
	if !cfgMgr.GetRulesFor(userID).RiskCtrl.M8Enabled {
		return
	}
	total := 0.0
	for _, p := range positions {
		price := p.CostPrice
		if q := quotes[pureTsCode(p.TsCode)]; q != nil && q.Price > 0 {
			price = q.Price // 有实时价用实时价；缺行情的持仓按成本价兜底，保证估值连续不漏仓
		}
		total += price * float64(p.Qty) // 组合总市值 = Σ(价×量)
	}
	if total <= 0 {
		return
	}
	newPeak := peak
	if total > peak {
		newPeak = total
	}
	if newPeak != peak {
		e.mu.Lock()
		e.m8PeakTotal = newPeak
		e.mu.Unlock()
		e.saveM8Peak(newPeak)
		peak = newPeak
	}
	// 组合回撤触发判定（§F-7：调用唯一权威实现 risk.M8CheckWith，原内联口径已并入）
	verdict := risk.M8CheckWith(cfgMgr.GetRulesFor(userID), total, peak)
	if verdict.Pass {
		return
	}
	log.Printf("[qmt] M8 兜底触发: 组合市值 %.0f 自峰值 %.0f %s —— 全部自动卖出",
		total, peak, verdict.Reason)
	// 2026-11-10 Q8（半自动模式）：qmt.enabled=false 时 M8 不自动下单（placeOrder 底层
	// 也会硬拒），但峰值维护照常、触发事件照常留痕——半自动下由 owner 在券商 App 人工处置。
	if !ctrl.Enabled() {
		opslog.DayOnce("m8-gate:qmt-disabled", func() {
			opslog.Logf("quant", "M8 兜底触发但 qmt.enabled=false（半自动）：不自动下单，请人工处置 组合市值=%.0f 峰值=%.0f", total, peak)
		})
		return
	}
	for _, p := range positions {
		price := p.CostPrice
		if q := quotes[pureTsCode(p.TsCode)]; q != nil && q.Price > 0 {
			price = q.Price
		}
		// §修复 R6：M8 清仓同样走剩余量补卖逻辑（按 code:day 桶统计已成交，剩余量>0 才发单）。
		// §修复 P2#13：剩余量按「今日全部全平类已成交」扣减（止损+止盈+m8），与止损路径同口径——
		// 防止 M8 在止损已全平后对空仓再下一单。
		// §P0-2（2026-09-15）：同轮互斥——M8 卖单一旦报出即在途占额度，同轮后执行的止损路径
		// （autoExecuteRealSells）看到剩余=0 自然跳过，杜绝同轮双笔全额卖单。
		base := realSellSignalID(p.TsCode, "m8")
		filled := e.realSoldOrOpenQtyToday(realStore, userID, p.TsCode)
		remaining := p.Qty - filled
		if remaining > 0 {
			sid := fmt.Sprintf("%s:r%d", base, remaining)
			// §H4（2026-09-22 修复批）同批止吞错：M8 清仓失败不再 `_ =` 静默——占位行已降级
			// "发送失败"，下一轮 M8 仍触发时同键可重试；这里补一条显式失败日志留证。
			// §T1-PARTIAL-W5：M8 是全平腿，钳位后剩下的量下一轮 M8 会按新 remaining 重算，
			// 这里只需把"实际只报了 placed 股"记下来，不需要另立残量意图（M8 每轮都重判）。
			placed, serr := e.sellRealPosition(ctrl, p, remaining, sid, price, "m8", verdict.Reason+"兜底清仓")
			if serr != nil {
				log.Printf("[qmt] M8 兜底清仓卖单失败 %s(%s): %v（下一轮 M8 触发可重试）", p.TsCode, p.Name, serr)
			} else if placed < remaining {
				log.Printf("[qmt] M8 兜底清仓 %s(%s) 减量放行：期望 %d 股、实报 %d 股，残量下一轮重判", p.TsCode, p.Name, remaining, placed)
			}
		}
	}
}

// qmtM8State §R4-7 M8 峰值持久化结构（accounts/<uid>/qmt_m8.json）。
// 保存实盘组合市值峰值，用于跨重启后继续计算组合回撤。
// 峰值在每次组合市值创新高时更新，空仓时归零重新累计。
type qmtM8State struct {
	PeakTotal float64 `json:"peak_total"` // 组合市值峰值（M8 回撤基线），单位：元
}

// m8StatePath 返回 M8 峰值持久化路径（accountsRoot/<uid>/qmt_m8.json）；
// accountsRoot/userID 缺失（旧装配/e2e）返回空串=不持久化，行为与旧版一致。
func (e *Engine) m8StatePath() string {
	e.mu.RLock()
	root, uid := e.accountsRoot, e.userID
	e.mu.RUnlock()
	if root == "" || uid == "" {
		return ""
	}
	return filepath.Join(root, uid, "qmt_m8.json")
}

// loadM8Peak 从持久化文件恢复峰值；文件缺失/损坏/路径不可用返回 0。
func (e *Engine) loadM8Peak() float64 {
	path := e.m8StatePath()
	if path == "" {
		return 0
	}
	// 读取失败/损坏按 0 处理（进程内峰值兜底，不影响主流程）。
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var st qmtM8State
	if json.Unmarshal(raw, &st) != nil || st.PeakTotal < 0 {
		return 0
	}
	return st.PeakTotal
}

// saveM8Peak 原子落盘峰值（temp+rename；失败仅影响下次重启的基线连续性，不阻断交易主流程）。
func (e *Engine) saveM8Peak(peak float64) {
	path := e.m8StatePath()
	if path == "" {
		return
	}
	raw, err := json.MarshalIndent(qmtM8State{PeakTotal: peak}, "", "  ")
	if err != nil {
		return
	}
	// 原子写：先建目录、写临时文件再 rename（损坏/失败仅影响重启基线连续性）。
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// refreshStalenessGauges §UPDLINK（2026-09-22 · AUDIT_E2E_FULL H-4 / 审计 N-1）：为告警评估器
// 喂两条"新鲜度"量规（在 RunAlertEvaluation 之前调用）。
//  1. quote_staleness_sec：此前全仓只有规则没有数据源（没有任何 SetGauge 写过这个键，规则
//     quote_stale 恒不触发＝死规则）。现按 fetcher 快照陈旧度真实写入，且**只在盘中采集**——
//     采集器盘后本就停轮、陈旧度必然无限增长，全天候写值会变成每晚一条 p2 噪音。
//  2. uplink_staleness_sec：距最近一次网关上行回报的秒数。H-4 事故里 SSE 广播锁被一次
//     double-close panic 永久占用，POST /api/qmt/report 全线挂死 1h45m、实盘账冻结成上午的旧
//     照片，而引擎自身日志一切正常（打分照常刷）——这条量规就是那 1h45m 静默期的替代品：
//     网关心跳每 60s 一发且不分盘后盘前，连续几分钟无入账即说明上行被堵（规则 uplink_stale p1）。
//
// 统一口径：未知/不适用（未配置采集器、从未采集、未开实盘、从未上报）一律写 0——既不伪造
// "新鲜"也不伪造"陈旧"；侧全是 gt 阈值，0 恒不触发。
// §DEADGAUGE（2026-09-23）追加：本函数是打分链每轮的「喂量规」入口，除两条新鲜度外还喂
// llm_cooldown_count（LLM 密钥池冷却只数）——函数名沿用历史，语义已扩为"周期量规刷新"。
// English: §UPDLINK — feed the two freshness gauges the alert evaluator consumes (quote snapshot age,
// sampled only during the session; and gateway uplink report age). Unknown/not-applicable writes 0,
// which never trips a gt rule.
func (e *Engine) refreshStalenessGauges() {
	// §B04-20261220 交易时段量规：0 休市/非连续竞价，1 交易中。
	// 告警规则用它做交易日历/休市抑制，避免收盘后 stale/degraded 噪声。
	sessionActive := int64(0)
	if data.IsTradingDay(cntime.Now()) && data.IsContinuousTrade(cntime.Now()) {
		sessionActive = 1
	}
	metrics.SetGauge("trading_session_active", sessionActive)
	quoteAge := int64(0)
	if data.IsActiveSession(time.Now()) {
		e.mu.RLock()
		f := e.fetcher
		e.mu.RUnlock()
		if f != nil {
			if s := int64(f.Staleness().Seconds()); s > 0 {
				quoteAge = s
			}
		}
	}
	metrics.SetGauge("quote_staleness_sec", quoteAge)

	// §SUBSCRIPTION-A（2026-11-01 出厂开）：券商 L1 主源的"通畅自证"量规。
	// 这批把开关默认打开，代价是"开着但一秒都没喂进来"从此没有现场证据——旧形状只剩一条
	// 60s 节流日志。判据只在盘中给（盘前 QMT 客户端还没起、休市日整天空闲都是正常态，
	// 全天候写值就是每天一条假故障，与 quote_staleness_sec「只在盘中采集」同一条纪律）；
	// 非盘中/未启用/未装配一律写 0，规则用 ge 2 判，0 与 1（健康）都不触发。
	feedCode := int64(0)
	if data.IsTradingDay(cntime.Now()) && data.IsContinuousTrade(cntime.Now()) {
		e.mu.RLock()
		ff := e.fetcher
		e.mu.RUnlock()
		if ff != nil {
			feedCode = ff.FeedAlertCode()
		}
	}
	metrics.SetGauge("feed_broker_state", feedCode)

	// §INDEX-BLIND（2026-11-02）关键读数盲区量规：0 不适用 / 1 齐 / 2 兜底中（后备腿或 LKG）/ 3 真盲区。
	// 同一条盘中纪律——非交易日与非盘中一律写 0（那种时段拿不到指数是正常态，写出来就是每天一条假故障）。
	// 判档函数是 e.blindAlertCode 单点（规则文案与用例都断同一套档），且本腿只是读数：
	// **不许**在这里动降级链、健康线或下单判定（owner 边界，§STARVE-STALE 的 J0 同规）。
	blindCode := int64(0)
	if data.IsTradingDay(cntime.Now()) && data.IsContinuousTrade(cntime.Now()) {
		blindCode = e.blindAlertCode(e.sizingContextFor(""))
	}
	metrics.SetGauge("sizing_blind_state", blindCode)

	// §292 A8-3（2026-12-02）资金流降频档位量规：0 满速 / 1 降频一档 / 2 兜底档。
	// 同一条盘中纪律（与 feed_broker_state / sizing_blind_state 同源）：非交易日与非盘中写 0——
	// 收盘后资金流腿本来就不采，那时档位停在上一次的值会被读成"现在还在降频"。
	// 规则 flow_downgraded 用 ge 2 判（一档降频是主动让路，不打扰人）。
	// 本腿只报不断：不许在这里动 TTL、重试或下单判定。
	flowDown := int64(0)
	if data.IsTradingDay(cntime.Now()) && data.IsContinuousTrade(cntime.Now()) {
		flowDown = int64(e.FlowDowngradeLevel())
	}
	metrics.SetGauge("flow_downgrade_state", flowDown)

	// §FRIEND-LEG（2026-11-02）远端执行腿可达性量规：0 不是远端腿 / 1 可达 / 2 不可达 / 3 撤销未触达。
	// 同一条盘中纪律（与 feed_broker_state / sizing_blind_state 同源）——非交易日与非盘中一律写 0：
	// 那台机器晚上关机、周末不开 QMT、长假整段空闲都是**正常态**，全天候写值就是每天一条假故障。
	// 取的是**全账号最坏档**（e.WorstFriendLegState 经注册表聚合，见 registry.worstFriendLegState）：
	// SetGauge 没有标签，进程级只有一个数，各引擎各写各的会把坏腿盖成好腿。
	// 0 的含义写死在这里：**"这台机器上没有任何远端腿"**——运营那台单机部署（remote_leg 键从没
	// 配过）恒 0，因此本批上线后现网一个配置都不改时这条规则永不报红（equals-legacy 的读数面）。
	// 本腿只是读数：不碰降级账本字段（st.Degrade 那一族）、不碰健康线 ok 判定、不碰熔断语义、
	// 不碰下单判定（owner 边界，§OBS-GUARD / §STARVE-STALE 同规）。
	// English: §FRIEND-LEG remote-execution-leg reachability gauge, sampled only during the session
	// and always the worst code across accounts (the gauge is label-free). 0 means "this machine has
	// no remote leg at all", so today's single-machine deployment never turns red.
	friendLeg := int64(0)
	if data.IsTradingDay(cntime.Now()) && data.IsContinuousTrade(cntime.Now()) {
		friendLeg = e.WorstFriendLegState()
	}
	metrics.SetGauge("friend_leg_state", friendLeg)
	// §MULTI-ACCT-B 批5（B-N10）：量规只到"运营看得到"，本人还得知道自己那条腿掉了。
	// 每个账号的推送在自己的引擎里做（这里 e 就是本账号），运营那份走默认别名。
	if own := e.QMTController(); own != nil {
		state := own.FriendLegState()
		e.pushFriendLegAlert(state)
		// A3-7：进程级 worst 只报最差那条，会掩盖好盒子；补一条按账号的量规，
		// uid 只保留字母数字，避免把特殊字符带进指标名（不新增告警规则，只给花名册/探针读）。
		if uid := e.liveOwner(); uid != "" {
			safe := strings.Map(func(r rune) rune {
				if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
					return r
				}
				return '_'
			}, uid)
			metrics.SetGauge("friend_leg_state_"+safe, int64(state))
		}
	}

	uplinkAge := int64(0)
	// QMTController/Snapshot 各自取锁，且本函数在 scoreCycle 顶部调用时 e.mu 已释放，无重入死锁。
	// §EXT-BRAIN-1104：外脑档位与上行停摆**同一次快照**取，避免两处各取一次锁、各判一套。
	externalBrain := int64(0)
	if c := e.QMTController(); c != nil {
		if snap := c.Snapshot(); snap.Enabled {
			externalBrain = snap.ExternalBrain
			if !snap.LastReportAt.IsZero() {
				if s := int64(time.Since(snap.LastReportAt).Seconds()); s > 0 {
					uplinkAge = s
				}
			}
		}
	}
	metrics.SetGauge("uplink_staleness_sec", uplinkAge)
	// 外脑档位只进读数（Prometheus 行 + /admin/status），**不进熔断判定、不动健康线**：
	// 行情可用性/通道状态与"能不能下单"在本仓一直是硬隔离的两条线（§SUBSCRIPTION 同取向）。
	// English: the tier is observability only — never an input to the breaker or the health line.
	metrics.SetGauge("external_brain_state", externalBrain)
	// §EXT-BRAIN-1104 降噪：档 3（通道断）/档 4（显式影子态）时把**纯通道派生**的两条规则
	// 放进静默域（首推照发、重复转日汇总），否则断一整天＝每条最多 48 推，
	// 一周后真告警被训练成噪音。
	// signal_zero_in_session 刻意**不**静默：它的成因是扫描/行情/库断了，与券商通道无关，
	// 桥断了它照样该响。档 2（读不到柜台）同样不静默：通道还通，只是读数旧。
	// English: only channel-derived rules fold when the channel is provably down; the
	// zero-signal rule keeps firing because its cause is unrelated to the broker link.
	if externalBrain >= int64(trading.ExternalBrainChannelDown) {
		metrics.QuietAlertRules([]string{"uplink_stale", "order_fail_rate"})
	} else {
		metrics.QuietAlertRules(nil)
	}

	// §DEADGAUGE（2026-09-23 傍晚批收尾）：LLM 密钥池冷却只数喂给规则 llm_cooldown（p2，阈值 >2）。
	// 该规则 09-15 注册至今没有任何赋值点 = 永不触发（audit N-1 死规则同族第三例）。冷却态取客户端
	// 内部真值（KeysInCooldown 与 pickKey 同一判据），未配置 LLM / 单 key 池恒 0 —— 与上面
	// 「未知/不适用写 0」统一口径一致，既不伪造"池子健康"也不伪造"池子在冷却"。
	llmCool := int64(0)
	if c := e.LLMClient(); c != nil {
		llmCool = int64(c.KeysInCooldown())
	}
	metrics.SetGauge("llm_cooldown_count", llmCool)

	// §CAL-GATE（2026-09-25 D-25-1）：交易日历两个量规——休市日判据的"可见性腿"。
	// 日历缺省方向是 fail-open（未加载时法定节假日被当交易日），所以"加载没有"必须
	// 是能被告警/看板读到的数：trading_calendar_loaded=0 即"当前所有时段判定只认周末"，
	// today_is_trading_day 给出今天按当前口径的判定结果（两者组合可直接抓"日历挂了"）。
	// 赋值在本函数（每 30s、会话门禁之前）——休市日也要喂，否则量规本身会在长假里变陈旧值。
	metrics.SetGauge("trading_calendar_loaded", boolGauge(data.CalendarLoaded()))
	metrics.SetGauge("today_is_trading_day", boolGauge(data.IsTradingDay(time.Now())))
	// §0929HB-1/-2（2026-09-29 全量审计批 ⑪-4）：两条"应有值缺失"型业务心跳的喂数点。
	// 都放在本函数（每 30s、会话门禁之前、休市日也喂）——原有告警全是"越界才报"型，
	// "引擎活着、监控绿着、当日一条信号都没有 / 有卖出却零已实现盈亏"这类静默失效没人管。
	// 计时/取数细节与口径见 internal/engine/heartbeat.go、internal/trading/heartbeat.go。
	e.feedSignalHeartbeatGauge(time.Now())
	// §ALERT-26（2026-11-29 owner 裁决 2）：个股资金流停更交易日龄，会话门禁之外每 30s 喂一次。
	// 与本函数内其他心跳同节拍、同位置（休市日照喂，非交易日写 0 收案，见 heartbeat.go）。
	e.feedStockFlowHeartbeat(time.Now())
	if c := e.QMTController(); c != nil {
		if snap := c.Snapshot(); snap.Enabled {
			c.RefreshRealizedPnlHeartbeat(time.Now())
		}
	}
	// 未加载时额外走 opslog 通道打一条人可读的健康行（每 24h 至多一条，不刷屏）：
	// 量规只有数字，日志里要能直接回答"现在是不是把法定节假日当交易日在跑"。
	// 注：本行的时间语义是"距上次执行 ≥24h"，若引擎只在盘中时段跑满节拍，
	// 实际播报间隔 ≥24h——只会更稀不会更密，符合"别淹掉真告警"的口径。
	if !data.CalendarLoaded() {
		opslog.OncePer("cal-gate-not-loaded", 24*time.Hour, func() {
			log.Printf("[cal] %s", data.TradingCalendarHealth())
		})
	}
}

// boolGauge 布尔→量规值（true=1/false=0），§CAL-GATE 起供本文件喂 0/1 型量规。
func boolGauge(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
