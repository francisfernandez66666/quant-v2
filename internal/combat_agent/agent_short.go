// agent_short.go：自 agent.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package combat_agent

import (
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/sector_agent"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// ScanShort 执行做空扫描：7b 板块利空→验证后个股→8b；8b 个股利空→直入战法（反向信号）。
// 仅当做空开关启用时执行，否则返回 nil。
//
// §SHORT-1 改造：不再复用做多看涨形态 runners（语义错位修复——看涨形态评分套利空个股
// 不产生"卖出时机"），改为消费专用做空四战法（高位滞涨/放量破位/龙头断板/利好兑现砸盘，
// 见 docs/SHORT_STRATEGIES_PLAN_20260912.md）；shortRunners 未注入时回退旧骨架路径保持兼容。
// 信号口径：通过门槛且当前账号持仓 → Action=sell（决策②：开关打开时走自动卖出通道）；
// 非持仓 → Action=watch（仅规避提示）。战法层开关 rules.strategy.short.enabled（默认开）
// 与全局 short_enabled 两层门任一关则管道静默。
//
// 扫描流程：
//  1. 检查做空开关 + 战法层开关，关闭则直接返回
//  2. 遍历已验证的利空板块，对板块内每只个股执行做空评分
//  3. 遍历个股直入列表，对每只个股执行做空评分
//  4. 对最终信号批量附加盘口因子
//
// 参数：
//   - input: 扫描输入，包含已验证板块、行情数据、D1评分、持仓集合等信息
//
// 返回值：
//   - 做空信号列表，为空时表示无信号
func (a *Agent) ScanShort(input ScanInput) []Signal {
	// 做空开关关闭 → 直接返回，不做任何做空扫描
	// English: short-selling disabled → return immediately without scanning.
	if !a.ShortEnabled() {
		return nil
	}
	// 战法层开关（缺省启用；显式 rules.strategy.short.enabled=false 时整条管道静默）
	if !a.shortTacticsEnabled() {
		return nil
	}
	if len(input.Sectors) == 0 && len(input.IndividualStocks) == 0 {
		return nil
	}

	a.mu.RLock()
	shortRunners := a.shortRunners
	longRunners := a.runners
	a.mu.RUnlock()

	// 做空战法未注入 → 回退旧骨架（复用做多 runners 的 evalAll 反向路径），保证行为兼容
	// English: no bear tactics injected → legacy skeleton fallback (reuse long runners via evalAll).
	if len(shortRunners) == 0 {
		if len(longRunners) == 0 {
			log.Printf("[combat_agent] ScanShort: 无策略策略")
			return nil
		}
		var legacy []Signal
		now := time.Now()
		for _, sector := range input.Sectors {
			if sector.Direction != "利空" {
				continue
			}
			for _, code := range sector.Stocks {
				if input.L1Blocked[code] {
					continue
				}
				legacy = append(legacy, a.evalAll(&input, longRunners, code, input.MarketData[code], &sector, "做空", sector.Name, now)...)
			}
		}
		for _, code := range input.IndividualStocks {
			if input.L1Blocked[code] {
				continue
			}
			legacy = append(legacy, a.evalAll(&input, longRunners, code, input.MarketData[code], nil, "做空", "个股", now)...)
		}
		a.attachDepthFactors(legacy)
		return legacy
	}

	var raw []Signal
	now := time.Now()

	// 7b 板块利空 → 验证后的个股走 8b
	// English: verified bear sectors feed their stocks through 8b.
	for _, sector := range input.Sectors {
		// 仅处理方向为"利空"的板块（利好走做多路径 ScanLong）
		// English: only bear-direction sectors are handled (bulls go through ScanLong).
		if sector.Direction != "利空" {
			continue
		}
		for _, code := range sector.Stocks {
			// L1 阻塞的个股跳过
			// English: skip L1-blocked stocks.
			if input.L1Blocked[code] {
				continue
			}
			raw = append(raw, a.evalShort(&input, shortRunners, code, input.MarketData[code], &sector, sector.Name, now)...)
		}
	}

	// 8b 个股利空 → 直入做空战法
	// English: 8b direct bear-stock inputs go straight into the bear tactics.
	for _, code := range input.IndividualStocks {
		if input.L1Blocked[code] {
			continue
		}
		raw = append(raw, a.evalShort(&input, shortRunners, code, input.MarketData[code], nil, "个股", now)...)
	}

	signals := raw
	// 对最终信号批量附加盘口因子（买卖压力/封单量，供战法与前端使用）
	// English: attach order-book factors (bid/ask pressure & seal volume) to final signals.
	a.attachDepthFactors(signals)
	// §MARKET_RISK_GATE P7 做空增强：风险日（Yellow/Red）恐慌对做空是顺势，做空 sell/watch 置信度小幅加成。
	// 仅做空门已开（本函数已被两层门把守）时生效。English: P7 short boost — risk days raise short confidence slightly.
	tier, _ := a.RiskTier()
	signals = applyRiskTierShortBoost(signals, tier)
	log.Printf("[combat_agent] ScanShort: %d 板块 %d 个股 → %d 做空信号", len(input.Sectors), len(input.IndividualStocks), len(signals))
	return signals
}

// shortTacticsEnabled 战法层开关：strategyCfg.rules.strategy.short.enabled（nil=默认启用）。
// （shortTacticsEnabled reports the tactic-layer switch, default enabled.）
func (a *Agent) shortTacticsEnabled() bool {
	a.mu.RLock()
	cfg := a.strategyCfg
	a.mu.RUnlock()
	if cfg == nil {
		return true
	}
	return cfg.Short.ShortTacticsEnabled()
}

// evalShort §SHORT-1 做空战法单股评分循环（与 evalAll 分离的卖出侧路径）。
//
// 与 evalAll 的差异（做多专属逻辑全部不适用）：
//   - 无动量提升门/D1 软加成/N形波形机/双响炮二波确认/动量兜底信号；
//   - 一次 buildShortData 派生共享输入，四个做空战法只读评分；
//   - sell/watch 由持仓事实决定：持仓 → sell（自动卖出候选），非持仓 → watch（规避提示）；
//   - ST 屏蔽与数据缺口留痕口径与 evalAll 一致。
//
// 参数：
//   - input: 扫描输入（News/HeldCodes/SectorLimitUpDrop/EmotionPhase/Scores 来源）
//   - runners: 做空战法运行器列表
//   - code: 股票代码
//   - md: 该股行情数据快照
//   - sector: 板块上下文（个股直入时为 nil）
//   - sectorName: 板块名（展示用）
//   - now: 本轮时间戳
//
// 返回值：
//   - 该股本轮做空信号列表（Direction=做空；持仓 sell / 非持仓 watch）
//
// （evalShort scores one stock through the bear tactics, emitting sell/watch signals.）
func (a *Agent) evalShort(input *ScanInput, runners []StrategyRunner, code string, md *strategy_engine.StockMarketData, sector *sector_agent.VerifiedSector, sectorName string, now time.Time) []Signal {
	if len(runners) == 0 || md == nil {
		return nil
	}
	// ST 个股屏蔽：不产生做空信号（与 evalAll 同口径）
	if IsSTStock(md.Name) {
		return nil
	}
	if input.Scores == nil {
		input.Scores = make(map[string]StockScores)
	}
	sc := input.Scores[code]
	sc.Code = code
	if sc.DataGaps == nil {
		sc.DataGaps = make(map[string]bool)
	}
	held := input.HeldCodes[code]
	sd := buildShortData(code, md, sector, input, sectorName, held, 0)

	// 同一份短路数据依次过各个做空战法：过关的产出信号进 sigs，
	// 未过关或评估报错只把原因记进 unSig 供决策解释，不影响其它战法继续评估。
	var sigs []Signal
	var unSig []string
	for _, runner := range runners {
		if runner.Strategy == nil {
			continue
		}
		// 逐个做空战法评估：报错记数据缺口并跳过，未达标只留原因不阻断后续战法。
		eval, err := runner.Strategy.Evaluate(code, sd)
		if err != nil || eval == nil {
			markDataGap(&sc, runner.Type, md)
			unSig = append(unSig, StrategyDisplayName(string(runner.Type))+":错误")
			continue
		}
		if eval.TotalScore > sc.ShortScore {
			sc.ShortScore = eval.TotalScore
		}
		if !eval.Pass {
			if eval.TotalScore > 0 || eval.Level == "nodata" {
				unSig = append(unSig, fmt.Sprintf("%s:%s(%.0f)", StrategyDisplayName(string(runner.Type)), eval.Level, eval.TotalScore))
			}
			continue
		}
		// 评估达标才生成信号；生成失败或无信号同样跳过，不影响其它战法。
		sig, err := runner.Strategy.GenerateSignal(code, eval)
		if err != nil || sig == nil {
			continue
		}
		// sell/watch 决策（决策②+非持仓安全侧）：仅对持仓股发卖出信号，非持仓降级观察
		action := string(sig.Action)
		if action != string(strategy.ActionSell) {
			action = "watch"
		} else if !held {
			action = "watch"
		}
		sigPrice := sig.Price
		if sigPrice <= 0 {
			sigPrice = md.Price
		}
		shSig := Signal{
			ID:           seqID(),
			Code:         code,
			Name:         orDefault(sig.Name, md.Name),
			Strategy:     StrategyDisplayName(string(runner.Type)),
			StrategyType: string(runner.Type),
			Direction:    "做空",
			Action:       action,
			Price:        sigPrice,
			Confidence:   sig.Confidence,
			ATR:          atr14Last(md.KLines),
			Reason:       sig.Reason,
			Sector:       sectorName,
			GeneratedAt:  now,
			Meta:         sig.Meta,
			// §0929DIM 做空腿同样带走维度理由：做多/做空两路只在这里有一次差异，
			// 漏拷其中一路会让做空信号的 D 列空白（与做多"看起来更好"的假象）。
			Reasons: sig.Reasons,
		}
		// 做空腿同样冻结行情：做多/做空两路在日志里的读数维度必须一致。
		freezeMarketQuote(&shSig, md)
		applyTechInputs(&shSig, md.KLines)
		sigs = append(sigs, shSig)
	}
	if len(sigs) > 0 {
		sc.SignalActive = true
	}
	if len(unSig) > 0 {
		log.Printf("[combat_agent] 做空评分 %s(%s) 总分%.0f | 未出: %s", code, md.Name, sc.ShortScore, strings.Join(unSig, ", "))
	}
	input.Scores[code] = sc
	return sigs
}

// SetMarketStopContext §DYN-SIZE P5：注入本轮市场态（大盘涨跌幅 + 趋势破位）与该账号定权配置。
// 引擎在每次 CheckPositionAlerts 之前调用（读数取自引擎侧 30s TTL 缓存，不额外打上游）。
// 未注入（零值 cfg）→ Enabled=false → 两态偏移恒不生效，有效阈值与改造前逐字一致。
// English: §DYN-SIZE P5 — injects this round's market context and the account's sizing config
// before each alert check. Zero-value cfg keeps the offset inert.
func (a *Agent) SetMarketStopContext(cfg config.SizingConfig, indexChangePct float64, indexTrendBroken bool) {
	a.mu.Lock()
	a.stopOffsetCfg = cfg
	a.stopIdxChange = indexChangePct
	a.stopIdxTrendBrok = indexTrendBroken
	a.mu.Unlock()
}

// stopOffsetContext 读回注入的市场态（零值安全）。
func (a *Agent) stopOffsetContext() (config.SizingConfig, float64, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.stopOffsetCfg, a.stopIdxChange, a.stopIdxTrendBrok
}

// CheckPositionAlerts 检查所有持仓的止盈止损条件，返回需要提醒的信号列表。
// 根据实时行情价格计算盈亏比例，触发止盈/止损阈值时生成提醒信号。
//
// 决策逻辑（按持仓方向）：
//   - 做多止盈：仍有做多信号 → 继续持有(降级提示)；无 → 硬止盈
//   - 做多止损：出现做空/利空信号 → 硬止损；未出现 → 可能洗盘，降级提示观察
//   - 做空止盈：仍有做空/利空信号 → 继续持有(降级提示)；无 → 硬止盈
//   - 做空止损：出现做多/利好信号 → 硬止损；未出现 → 降级提示观察
//
// 参数：
//   - rpt: 持仓报告，提供持仓明细
//   - marketAPI: 市场数据 API，提供实时报价
//   - quotes: 实时报价快照（code → 报价）
//   - scores: 当轮做多打分表（SignalActive=该股做多信号）
//   - bearHit: 客置参数：该股本轮命中利空板块/利空个股的 code→true 映射
//
// 返回值：
//   - 提醒信号列表（止盈/止损/跌幅提醒）
func (a *Agent) CheckPositionAlerts(rpt *report.Report, marketAPI *data.MarketAPI, quotes map[string]*data.StockInfo, scores map[string]StockScores, bearHit ...map[string]bool) []Signal {
	positions := rpt.HeldPositions()
	if len(positions) == 0 {
		return nil
	}

	// 可选：本轮利空(做空)信号命中集合（命中利空板块/利空个股）
	// English: optional bear-signal hit set for this round (hit bear sectors/stocks).
	var bears map[string]bool
	if len(bearHit) > 0 {
		bears = bearHit[0]
	}

	var alerts []Signal
	now := time.Now()

	// 当日跌幅提醒阈值：未配置(<=0)时默认 5%
	// English: daily-drop threshold defaults to 5% when unconfigured.
	dropPct := 5.0
	if p := a.PositionDailyDropPct(); p > 0 {
		dropPct = p
	}

	// §DYN-SIZE P5：市场态**每次调用读一次**（不是每个持仓读一次——§SIGBATCH 教训）。
	// 未注入（零值 cfg → Enabled=false）时 offsets 恒零值，有效阈值 = 配置阈值，与改造前逐字一致。
	stopCfg, idxChange, idxTrendBroken := a.stopOffsetContext()

	for _, pos := range positions {
		// §R4-6 行情取用快照化：优先取调用方注入的 5s 快照（主循环/近实时循环批量现成），
		// 缺失时才逐票兜底单查。此前逐持仓串行同步调 GetRealtimeQuote——持仓多时 5s 循环
		// 被上游限流拖长（N 次网络往返/轮）。
		// 快照缺失/无效/现价为 0（停牌未成交）时跳过该持仓，避免以无效价格误判止盈/止损
		// （如 0 价会算成 -100%）。English: §R4-6 — prefer the injected 5s snapshot (a batch the
		// callers already hold) and only fall back to per-position single fetches when missing,
		// instead of N serial network calls per 5s round. Missing/invalid/zero prices skip the
		// position to avoid false P/L judgments (a 0 price would compute as -100%).
		quote := quotes[pos.Code]
		if quote == nil || quote.Price <= 0 {
			var err error
			quote, err = marketAPI.GetRealtimeQuote(pos.Code)
			if err != nil || quote == nil || quote.Price <= 0 {
				continue
			}
		}

		// 按现价计算持仓盈亏比例（%）
		// English: compute the position P/L percentage against the current price.
		pnl := (quote.Price - pos.EntryPrice) / pos.EntryPrice * 100

		// 该股当前信号：做多信号=打分表 SignalActive(做多池)；做空/利空信号=命中利空板块映射
		// English: current same-direction signals — bull from the score table's SignalActive, bear from
		// the bear-sector hit map.
		hasBull := false
		if sc, ok := scores[pos.Code]; ok {
			hasBull = sc.SignalActive
		}
		hasBear := false
		if bears != nil {
			hasBear = bears[pos.Code]
		}
		isShort := pos.Direction == "做空"

		// §DYN-SIZE P5 两态止损/止盈偏移：单日冲击 → 放宽止损 / 上浮止盈；趋势破位 → 收紧止损。
		// 做空持仓 / N 形超短 / 个股独立崩坏（跌幅偏离大盘 ≥3pt）三条豁免见 stop_offset.go。
		// **绝不改写 pos.StopLossPct**（开仓冻结值）：只在判定点解析有效阈值——冻结值一旦被改，
		// 后续所有轮次都在"上一次修正"之上再修正，偏移会累积漂移。
		// English: resolve the effective thresholds at the decision point only; never mutate the frozen
		// pos.StopLossPct (cumulative drift would otherwise compound every round).
		offs := ComputeStopOffsets(StopOffsetInput{
			IndexChangePct:   idxChange,
			IndexTrendBroken: idxTrendBroken,
			StockChangePct:   quote.ChangePct,
			IsShort:          isShort,
			Strategy:         pos.Strategy,
		}, stopCfg)
		effSL, effTP := pos.StopLossPct+offs.SL, pos.TakeProfitPct+offs.TP
		if pos.StopLossPct > 0 && effSL < 0.5 {
			effSL = 0.5 // 收紧到贴地 = 配置异常，钳到 0.5pt 而非制造"下一轮必卖"
		}
		if pos.TakeProfitPct > 0 && effTP < 0.5 {
			effTP = 0.5
		}
		offNote := ""
		if offs.Applied {
			offNote = "（" + offs.Reason + "）"
		}

		// 当日跌幅提醒（独立于成本止损）：做多持仓当日跌幅超过阈值即提醒，
		// 与"按持仓成本盈亏"的止损逻辑分开，防止当日急跌但成本尚未破线时不提示。
		// 做空持仓下跌=获利方向，不触发。（English: daily-drop alert for long holdings — a daily decline
		// beyond the threshold triggers regardless of cost-based P/L, so an intraday plunge never goes
		// unreported even when cost P/L has not hit the stop-loss line yet. Shorts profit from drops, so
		// they are excluded.）
		if !isShort && quote.ChangePct <= -dropPct {
			dropSig := Signal{
				ID:          seqID(),
				Code:        pos.Code,
				Name:        pos.Name,
				Strategy:    pos.Strategy,
				Direction:   "提醒",
				Action:      "关注",
				AlertType:   "跌幅提醒",
				Price:       quote.Price,
				Confidence:  1.0,
				Reason:      fmt.Sprintf("当日跌幅%.2f%% 注意短期风险,关注是否止跌企稳", quote.ChangePct),
				GeneratedAt: now,
			}
			// 提醒件也要冻结生成时刻行情，信号日志里才看得到"当时跌了多少"。
			freezeStockQuote(&dropSig, quote)
			alerts = append(alerts, dropSig)
		}

		// 未设置止盈/止损阈值的持仓跳过止盈/止损检查（跌幅提醒不受此限制）
		// English: positions without take-profit/stop-loss thresholds skip those checks (daily-drop alert is exempt).
		if pos.TakeProfitPct <= 0 && pos.StopLossPct <= 0 {
			continue
		}

		// 触及止盈线 → 生成止盈提醒。
		// 做多：仍有做多信号→持有(降级提示)；无→硬止盈。做空：仍有做空信号→持有；无→硬止盈。
		// English: take-profit line hit — with a same-direction signal keep holding (downgraded hint),
		// otherwise issue a hard take-profit alert.
		if pos.TakeProfitPct > 0 && pnl >= effTP {
			alertType, action := "止盈", "止盈"
			reason := fmt.Sprintf("盈亏%.2f%% 触及止盈%.0f%%%s", pnl, effTP, offNote)
			keepSig := hasBear // 做空：有做空信号继续持有
			if !isShort {
				keepSig = hasBull // 做多：有做多信号继续持有
			}
			if keepSig {
				alertType, action = "提示", "关注"
				if isShort {
					reason = fmt.Sprintf("盈亏%.2f%% 已触止盈%.0f%%%s 但仍有做空信号,建议持有观察", pnl, effTP, offNote)
				} else {
					reason = fmt.Sprintf("盈亏%.2f%% 已触止盈%.0f%%%s 但仍有做多信号,建议持有观察", pnl, effTP, offNote)
				}
			}
			tpSig := Signal{
				ID:          seqID(),
				Code:        pos.Code,
				Name:        pos.Name,
				Strategy:    pos.Strategy,
				Direction:   "提醒",
				Action:      action,
				AlertType:   alertType,
				Price:       quote.Price,
				Confidence:  1.0,
				Reason:      reason,
				GeneratedAt: now,
			}
			freezeStockQuote(&tpSig, quote)
			alerts = append(alerts, tpSig)
		}

		// 触及止损线 → 分级止损提醒（FIX#12）：首触线且无反向确认 → 减仓（半仓自动退出）；
		// 出现反向确认信号或深度破位（-2×止损线）→ 硬止损（全清）。
		// 模拟盘/实盘卖出侧按 Signal 级别自动执行：减仓级自动半仓、止损级自动全平——
		// 彻底取代旧"降级关注洗盘"（只提醒不动作，造成"亏十几个点拿好几天不止损"）。
		// English: tiered stop-loss (FIX#12) — first line breach with no adverse confirmation trims
		// (half-position auto-exit); an adverse signal OR a deep breach (-2× the line) forces a hard
		// full close. The sell side auto-executes these levels (trim/close), replacing the old
		// "downgrade to watch" that only reminded without acting (the "held days at -13% never sold" bug).
		if pos.StopLossPct > 0 && pnl <= -effSL {
			alertType, action := "止损", "止损"
			reason := fmt.Sprintf("盈亏%.2f%% 触及止损%.0f%%%s", pnl, effSL, offNote)
			// 是否出现对持仓不利的确认信号（决定直接全清）
			// English: whether an adverse confirmation is present (decides a hard full close).
			hard := false
			if isShort {
				hard = hasBull // 做空止损：出现做多(利好)信号→硬止损
			} else {
				hard = hasBear // 做多止损：出现做空(利空)信号→硬止损
			}
			// 深度破位兜底：浮亏达到 2×**有效**止损线时无论有无确认一律全清（防止阴跌钝刀割肉）。
			// 以有效止损为基准而非配置值：止损已从 6% 放宽到 9% 时，深破线应是 18% 而不是 12%——
			// 否则"放宽止损"刚生效就被深破线反噬（双重放宽变双重收紧，owner 诉求被架空）。
			// English: the deep-breach backstop uses the EFFECTIVE stop, otherwise loosening 6%→9%
			// would be immediately undone by a 12% deep-breach line.
			if !hard && pnl <= -2*effSL {
				hard = true
			}
			if !hard {
				alertType, action = "减仓", "卖出"
				if isShort {
					reason = fmt.Sprintf("盈亏%.2f%% 已触止损%.0f%%%s 未现利好确认,先减半仓控制风险", pnl, effSL, offNote)
				} else {
					reason = fmt.Sprintf("盈亏%.2f%% 已触止损%.0f%%%s 未现利空/做空信号,先减半仓控制风险", pnl, effSL, offNote)
				}
			}
			slSig := Signal{
				ID:          seqID(),
				Code:        pos.Code,
				Name:        pos.Name,
				Strategy:    pos.Strategy,
				Direction:   "提醒",
				Action:      action,
				AlertType:   alertType,
				Price:       quote.Price,
				Confidence:  1.0,
				Reason:      reason,
				GeneratedAt: now,
			}
			freezeStockQuote(&slSig, quote)
			alerts = append(alerts, slSig)
		}
	}

	log.Printf("[combat_agent] CheckPositionAlerts: %d 持仓 → %d 提醒", len(positions), len(alerts))
	return alerts
}
