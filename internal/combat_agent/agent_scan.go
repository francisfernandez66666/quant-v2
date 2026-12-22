// agent_scan.go：自 agent.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package combat_agent

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/sector_agent"
	factorstrat "quant-trading-v2/internal/strategies/factor"
	patternstrat "quant-trading-v2/internal/strategies/pattern"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// FactorStats 返回因子 runner 的各规则运行统计（效果监测）。
// 返回值：
//   - 因子规则运行统计列表，包含规则 ID、触发次数、胜率等信息
func (a *Agent) FactorStats() []factorstrat.ActiveRule {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.runners {
		if fs, ok := a.runners[i].Strategy.(*factorstrat.FactorStrategy); ok {
			return fs.Stats()
		}
	}
	return nil
}

// RecordFactorForwardReturn 记录某条因子规则一条触发股的 Horizon 日前向收益（效果监测）。
// 用于评估因子规则的实际收益表现。
// 参数：
//   - ruleID: 因子规则 ID
//   - ret: Horizon 日前向收益率
func (a *Agent) RecordFactorForwardReturn(ruleID string, ret float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.runners {
		if fs, ok := a.runners[i].Strategy.(*factorstrat.FactorStrategy); ok {
			fs.RecordForwardReturn(ruleID, ret)
		}
	}
}

// ReloadPatternRules 从形态战法库 applied_patterns.json 重载全部启用规则并注入形态 runner（热生效）。
// 参数：
//   - dataDir: 数据目录路径，包含 applied_patterns.json 文件
//
// §0929LIB-WATCH：与因子腿同口径返回 error（库读失败不得被一行日志吞掉）。
// English: reloads enabled pattern rules and surfaces the load error to the caller.
func (a *Agent) ReloadPatternRules(dataDir string) error {
	rules, err := research.LoadEnabledPatternRules(dataDir)
	if err != nil {
		log.Printf("[combat_agent] 重载形态战法库失败: %v", err)
		return fmt.Errorf("形态战法库重载失败: %w", err)
	}
	a.mu.Lock()
	for i := range a.runners {
		if ps, ok := a.runners[i].Strategy.(*patternstrat.PatternStrategy); ok {
			ps.SetRules(rules)
			log.Printf("[combat_agent] 形态战法库已热重载: %d 条规则", len(rules))
		}
	}
	a.mu.Unlock()
	a.refreshExitOverrides(dataDir)
	return nil
}

// refreshExitOverrides 重建规则级出场覆盖注册表（§P2-d 实盘接线）。
// 因子+形态两库合并刷新——注册表是全局单份，单库刷新必须双读，否则会清掉另一侧的覆盖。
// §EXIT-RETAIN：注册表同样是全局单份，故"仍持有"的判定必须来自跨账号的聚合回调
// （engine.Registry.OpenPositionStrategyCounts 覆盖实盘 + 全部账号模拟盘），不能只看本账号持仓，
// 否则 A 账号热重载会把 B 账号因持仓而应保留的覆盖清掉。
// 参数：
//   - dataDir: 数据目录路径
func (a *Agent) refreshExitOverrides(dataDir string) {
	fe, e1 := research.ListAppliedFactorRules(dataDir)
	pe, e2 := research.ListAppliedPatternRules(dataDir)
	if e1 != nil && e2 != nil {
		log.Printf("[combat_agent] 出场覆盖注册表刷新失败: %v / %v", e1, e2)
		return
	}
	if fe == nil {
		fe = []research.AppliedFactorEntry{}
	}
	if pe == nil {
		pe = []research.AppliedPatternEntry{}
	}
	SetRuleExitOverrides(fe, pe, a.heldExitStrategyKeys())
	n := len(fe) + len(pe)
	log.Printf("[combat_agent] 出场覆盖注册表已同步: 因子 %d 条 / 形态 %d 条", len(fe), len(pe))
	_ = n
}

// SetExitHeldProvider 注入开放持仓策略键回调（§EXIT-RETAIN，由 engine.Registry 装配时调用一次）。
// 传 nil 表示不提供（退回"停用即失效"旧语义）。
// English: injects the open-position key provider used to retain exit overrides for disabled rules
// that still own positions (wired once by engine.Registry; nil restores the legacy behavior).
func (a *Agent) SetExitHeldProvider(fn func() HeldStrategyKeys) {
	a.mu.Lock()
	a.exitHeldFn = fn
	a.mu.Unlock()
}

// heldExitStrategyKeys 取当前开放持仓的策略键计数（未注入回调时返回 nil = 无持仓）。
// English: reads the open-position keys, nil when no provider was injected.
func (a *Agent) heldExitStrategyKeys() HeldStrategyKeys {
	a.mu.RLock()
	fn := a.exitHeldFn
	a.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// PatternStats 返回形态 runner 的各规则运行统计（效果监测）。
// 返回值：
//   - 形态规则运行统计列表，包含规则 ID、触发次数、胜率等信息
func (a *Agent) PatternStats() []patternstrat.ActivePattern {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.runners {
		if ps, ok := a.runners[i].Strategy.(*patternstrat.PatternStrategy); ok {
			return ps.Stats()
		}
	}
	return nil
}

// RecordPatternForwardReturn 记录某条形态规则一条触发股的 Horizon 日前向收益（效果监测）。
// 参数：
//   - ruleID: 形态规则 ID
//   - ret: Horizon 日前向收益率
func (a *Agent) RecordPatternForwardReturn(ruleID string, ret float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.runners {
		if ps, ok := a.runners[i].Strategy.(*patternstrat.PatternStrategy); ok {
			ps.RecordForwardReturn(ruleID, ret)
		}
	}
}

// SetShortEnabled 设置做空开关（线程安全）。
// 关闭时 ScanShort 直接返回 nil，开启时执行做空扫描。
// 参数：
//   - enabled: 是否启用做空功能
func (a *Agent) SetShortEnabled(enabled bool) {
	a.mu.Lock()
	a.shortEnabled = enabled
	a.mu.Unlock()
}

// SetPositionDailyDropPct 设置持仓当日跌幅提醒阈值(%)（线程安全，<=0 用默认 5）。
// 当持仓当日跌幅超过该阈值时，会产生跌幅提醒信号。
// 参数：
//   - pct: 跌幅阈值百分比，<=0 时使用默认值 5
func (a *Agent) SetPositionDailyDropPct(pct float64) {
	a.mu.Lock()
	a.positionDailyDropPct = pct
	a.mu.Unlock()
}

// PositionDailyDropPct 返回持仓当日跌幅提醒阈值(%)（线程安全；<=0 表示使用默认 5）。
// 返回值：
//   - 当前的跌幅提醒阈值百分比
func (a *Agent) PositionDailyDropPct() float64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.positionDailyDropPct
}

// ShortEnabled 返回当前做空是否启用（线程安全）。
// 返回值：
//   - true: 做空功能已启用
//   - false: 做空功能已禁用
func (a *Agent) ShortEnabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.shortEnabled
}

// HotReload 热更新策略参数（线程安全）。
// 当配置文件变更时，由 loader.go 调用此方法更新策略参数，无需重启进程。
// 参数：
//   - newCfg: 新的策略参数配置
func (a *Agent) HotReload(newCfg *config.StrategyConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.strategyCfg = newCfg
	log.Printf("[combat_agent] 策略参数已热更新")
}

// seqID 生成全局唯一信号 ID，格式：SIG + 纳秒时间戳。
// 返回值：
//   - 全局唯一信号 ID 字符串
func seqID() string {
	return fmt.Sprintf("SIG%d", time.Now().UnixNano())
}

// applyAuctionConfirmToSignals 开盘窗口竞价确认观察（§P1.2）：
// 仅当竞价强度回调已注入（Engine 在 Enhance.AuctionSignal 开启时调用 SetAuctionStrengthFn）
// 且处于开盘窗口（9:30-10:00）时，对买入信号追加"竞价强度X.X"观察字段，不改动分数。
// 目的是为纸面 A/B 度量"竞价强度是否值得加分"提供可观察样本，默认零加分零行为变化。
// English: open-window auction confirmation observation (P1.2). Only when the strength callback
// is injected (engine registers it with Enhance.AuctionSignal on) and we are inside the open
// window (9:30-10:00), appends an "auction-strength X.X" observation to buy signals without
// altering scores — a sample for a later paper A/B deciding whether to boost scores.
func (a *Agent) applyAuctionConfirmToSignals(sigs []Signal, now time.Time) {
	a.mu.RLock()
	fn := a.auctionStrengthFn
	a.mu.RUnlock()
	if fn == nil || len(sigs) == 0 {
		return
	}
	if !a.inOpenWindow(now) {
		return
	}
	for i := range sigs {
		if sigs[i].Action != "买入" && sigs[i].Action != "buy" {
			continue
		}
		s := fn(sigs[i].Code)
		if s <= 0 {
			continue
		}
		note := fmt.Sprintf("竞价强度%.1f", s)
		if sigs[i].Reason == "" {
			sigs[i].Reason = note
		} else {
			sigs[i].Reason = sigs[i].Reason + " | " + note
		}
	}
}

// inOpenWindow 开盘确认窗口：9:30-10:00（Asia/Shanghai）。
// English: open confirmation window 9:30-10:00 (Asia/Shanghai).
func (a *Agent) inOpenWindow(now time.Time) bool {
	h, m := now.Hour(), now.Minute()
	if h == 9 && m >= 30 {
		return true
	}
	return h == 10 && m == 0
}

// applyLaodengToSignals §R4-5 修复：对单只股票的信号应用 Laodeng 置信度修正（上限 1.0）。
// 旧实现对全量信号喂硬编码模拟值，不具备任何选股信息。现接真实数据逐股计算：
//   - pe: 引擎打分池预取的市盈率
//   - turnover: 实时快照换手率
//   - sector: 真实板块名或 "个股"
//   - 市值: 数据源缺失传 0，ScoreLaodeng 跳过该维度并归一化剩余权重
//
// 未配置/未启用/无信号时原地不动。
//
// 参数：
//   - sigs: 信号列表，将被原地修改置信度
//   - md: 行情数据快照
//   - pe: 个股动态市盈率
//   - sectorName: 板块名称
func (a *Agent) applyLaodengToSignals(sigs []Signal, md *strategy_engine.StockMarketData, pe float64, sectorName string) {
	a.mu.RLock()
	cfg := a.laodengCfg
	a.mu.RUnlock()
	if cfg == nil || !cfg.Enabled || len(sigs) == 0 {
		return
	}
	turnover := 0.0
	if md != nil && md.Quote != nil {
		turnover = md.Quote.Turnover
	}
	laodengScore := strategy.ScoreLaodeng(cfg, 0, pe, turnover, sectorName)
	if laodengScore <= 0 {
		return
	}
	for i := range sigs {
		sigs[i].Confidence *= (1 + laodengScore)
		// 置信度封顶 1.0，避免溢出
		if sigs[i].Confidence > 1 {
			sigs[i].Confidence = 1
		}
	}
}

// ScanLong 执行做多扫描：7a 板块利好→验证后个股→8a；8a 个股利好→直入战法。
// 返回做多信号列表，若输入的板块/个股为空或无可运行策略则返回 nil。
//
// 扫描流程：
//  1. 遍历已验证的利好板块，对板块内每只个股执行评分
//  2. 遍历个股直入列表，对每只个股执行评分
//  3. 对最终信号批量附加盘口因子
//
// 参数：
//   - input: 扫描输入，包含已验证板块、行情数据、D1评分等信息
//
// 返回值：
//   - 做多信号列表，为空时表示无信号
func (a *Agent) ScanLong(input ScanInput) []Signal {
	a.mu.RLock()
	runners := a.runners
	a.mu.RUnlock()

	// 无可运行策略，或板块/个股输入均为空 → 无扫描对象，直接返回
	// English: no runner configured or both sector/stock inputs empty → nothing to scan.
	if len(runners) == 0 || (len(input.Sectors) == 0 && len(input.IndividualStocks) == 0) {
		return nil
	}

	var raw []Signal
	now := time.Now()

	// 7a 板块利好 → 验证后的个股走 8a（同时记录持续打分）
	// English: verified bull sectors feed their stocks through 8a (also recording persistent scores).
	for _, sector := range input.Sectors {
		// 仅处理方向为"利好"的板块（利空走做空路径 ScanShort）
		// English: only bull-direction sectors are handled (bears go through ScanShort).
		if sector.Direction != "利好" {
			continue
		}
		for _, code := range sector.Stocks {
			// L1 过滤阻塞的个股跳过，不再进入战法评分
			// English: skip stocks blocked by the L1 filter.
			if input.L1Blocked[code] {
				continue
			}
			raw = append(raw, a.evalAll(&input, runners, code, input.MarketData[code], &sector, "做多", sector.Name, now)...)
		}
	}

	// 8a 个股利好 → 直入战法（同时记录自选/持仓持续打分）
	// 个股直入场景无板块上下文，sector 传 nil 交给战法自行降级处理
	// English: 8a direct stock inputs go straight to the strategies; no sector context, nil sector lets
	// strategies degrade gracefully.
	for _, code := range input.IndividualStocks {
		if input.L1Blocked[code] {
			continue
		}
		raw = append(raw, a.evalAll(&input, runners, code, input.MarketData[code], nil, "做多", "个股", now)...)
	}

	// Laodeng 置信度修正已下沉到 evalAll 内按真实数据逐股应用（§R4-5），此处不再统一套常数
	signals := raw
	// 对最终信号批量附加盘口因子（买卖压力/封单量，供战法与前端使用）
	// English: attach order-book factors (bid/ask pressure & seal volume) to final signals.
	a.attachDepthFactors(signals)
	// §3.3 组合层横截面分位：当日池统一只算一次；rank_min_pct=0 时零行为变更。
	signals = a.applyRankGate(signals)
	log.Printf("[combat_agent] ScanLong: %d 板块 %d 个股 → %d 做多信号", len(input.Sectors), len(input.IndividualStocks), len(signals))
	return signals
}

// evalAll 对单只股票跑全部战法评分：无论 Pass 与否都记录原始分到 input.Scores
// （8a/8b 持续打分），只对通过的战法生成信号并返回。这是 8a/8b 打分与信号输出的统一入口。
//
// 核心流程：
//  1. ST 个股屏蔽：名称以 ST/*ST/S*ST/退 开头的股票不产生任何信号
//  2. 提取 D1 评分、事件描述、PE 等共享数据
//  3. 并发调用各战法评分（龙头/双响炮/N形/龙回头）
//  4. 对通过的战法生成信号，未通过的记录原因
//  5. 处理 N 形一突/二突日内状态机
//  6. 处理双响炮第二波日内确认
//  7. 应用动量分提升门槛
//  8. 应用情绪周期过滤
//  9. 应用宏观利空门控
//  10. 附加盘口因子
//  11. 应用 Laodeng 置信度修正
//
// 参数：
//   - input: 扫描输入（包含行情数据、D1评分等）
//   - runners: 策略运行器列表
//   - code: 股票代码
//   - md: 行情数据快照
//   - sector: 板块上下文（nil 表示个股直入）
//   - direction: 方向（做多/做空）
//   - sectorName: 板块名称
//   - now: 当前时间（统一信号生成时间）
//
// 返回值：
//   - 该股票本轮生成的信号列表
func (a *Agent) evalAll(input *ScanInput, runners []StrategyRunner, code string, md *strategy_engine.StockMarketData, sector *sector_agent.VerifiedSector, direction, sectorName string, now time.Time) []Signal {
	// 无可运行策略或行情数据缺失 → 无法评分
	// English: no runner or missing market data → cannot score.
	if len(runners) == 0 || md == nil {
		return nil
	}
	// ST 个股屏蔽：名称以 ST/*ST/S*ST/退 开头（含风险警示/退市整理）的股票不产生任何信号，
	// 评分本身仍写入 StockScores（8a/8b 打分量保留，但不出交易/提醒信号）。
	// English: block ST-listed stocks — names prefixed with ST/*ST/S*ST/退 (risk-warning or delisting)
	// produce no signals; their scores are still recorded in StockScores but never surface as signals.
	if IsSTStock(md.Name) {
		if input.Scores == nil {
			input.Scores = make(map[string]StockScores)
		}
		sc := StockScores{Code: code, DataGaps: make(map[string]bool)}
		sc.UpdatedAt = now
		input.Scores[code] = sc
		log.Printf("[combat_agent] 跳过 ST 个股 %s(%s): 不产生信号", code, md.Name)
		return nil
	}
	// 惰性初始化打分输出表，避免 nil map 写入 panic
	// English: lazily initialize the score output map to avoid nil-map writes.
	if input.Scores == nil {
		input.Scores = make(map[string]StockScores)
	}
	sc := StockScores{Code: code, DataGaps: make(map[string]bool)}
	// 提取 N 形战法消费的 D1 评分 / 事件描述 / PE（仅一次，供各战法共享）
	// English: fetch D1 score / event description / PE for the N-shape strategy (once, shared by all).
	var d1 *D1Score
	if ds, ok := input.D1Scores[code]; ok {
		d1 = &ds
	}
	// §W5-v3 LLM 解耦（owner 口径）+ §NEWS-GATE 2026-11-12 带符号化：D1<0（明确利空）的
	// 个股信号照常产出（只做参考标注），拦截职责移交买入侧 news gate（engine 层一票否决）。
	// N 形自身的 D1 硬闸不受影响（scorer 内部实现）。此处仅保留打分占位与日志。
	// English: §W5-v3 LLM decoupling + §NEWS-GATE signed scale — stocks with D1<0 still produce
	// signals (annotated only); vetoing moved to the engine-level buy-side news gate.
	llmBlocked := d1 != nil && d1.Score < 0
	if llmBlocked {
		if input.Scores == nil {
			input.Scores = make(map[string]StockScores)
		}
		scb := StockScores{Code: code, DataGaps: make(map[string]bool), UpdatedAt: now}
		input.Scores[code] = scb
		log.Printf("[combat_agent] D1 负面提示(不拦截) %s: %s", code, d1.Reason)
	}
	eventDesc := strings.Join(newsTitlesOf(input.News, code), "；")
	// PE 由上层 Engine 预取填充（input.PE 为空表示该股无 PE，N 形 D3 走斐波那契兜底）
	// English: PE is prefetched by the upper Engine; empty means no PE, D3 falls back to Fibonacci.
	var pe float64
	if input.PE != nil {
		pe = input.PE[code]
	}
	var sigs []Signal
	// §N-RELAX 观察信号单独收集：观察（有分可看、未过买入闸）不进 sigs 主流——
	// 若混入，会把 SignalActive（持仓止盈止损降级的"仍有做多信号"判据）和动量 Q2
	// 的"四战法均未出信号"补位判据全部撑开：一条置信 2% 的观察就能把硬止盈压成
	// "持有观察"、把动量信号顶掉，观察就反向劫持了持仓管理与补位（2026-10-12 e2e 现形）。
	// 观察在函数末尾、全部判据算完后才并入返回值。
	// English: §N-RELAX observations are collected separately — mixing them into sigs would open
	// SignalActive (the "still-bullish" input to take-profit/stop-loss downgrades) and the momentum
	// Q2 fallback gate to a 2%-confidence observation, hijacking position management. They are
	// merged into the return value only after all gates have been evaluated.
	var obsSigs []Signal
	var unSig []string // 未出信号战法的原因（诊断：为何非龙头战法不出信号）

	// 动量分单独计算（量价+MACD+走势），作为 8a/8b 打分量的一部分；
	// 提前到循环前算出，供"动量提升才提醒"门槛对 double_bump/龙头/龙回头 逐战法放行判断。
	// English: momentum score (volume-price + MACD + trend) computed up front so the "improvement-only"
	// momentum gate can be applied per strategy (double-bump / dragon / dragon-return) inside the loop.
	momCfg := a.momentumWeights()
	momentumScore := MomentumScore(md, momCfg)
	momentumValid := momentumDataValid(md)
	// §4.5.3 动量准入四闸（成交额/涨幅/量比/追高）；默认全 0=off，零行为变更。
	momAdmission := momentumAdmissionOK(md, momCfg, now)
	// 注意：本轮动量分在循环结束后才 record（见函数末尾），先以"上一轮"历史值做提升门槛比较，
	// 再写入本轮新值供下一轮比较。若在循环前提前覆盖，会丢失上一轮基准导致门槛失效。
	// English: this round's momentum is only recorded at the end of evalAll (see below), so the
	// improvement gate first compares against the *previous* baseline, then stores this round's value for
	// next round. Recording it earlier would overwrite the baseline before comparison and break the gate.

	// §D1-STAMP（2026-12-13）：带符号 D1 分在并发评分之前只写一次。
	// evalFor 会并行跑同一只股票的各战法，若每个 goroutine 都往同一份 md.D1 写，
	// 即使写的是同值也会被 -race 判成数据竞争（CI 的 UTC + -race 稳定红）。
	// 同轮同股同值，提前 stamp 与原先逐 goroutine 赋值语义完全一致。
	// English: stamp the signed D1 once before parallel scoring — writing the same md.D1 from every
	// goroutine is a data race under -race even when the value is identical; stamping early is
	// semantically the same.
	if md != nil && d1 != nil {
		md.D1 = d1.Score
	}

	// 战法评分并发化：同一只股票的各战法评分彼此独立（无共享可变状态），
	// 并发调用 evalFor 后按原 runner 顺序合并处理，保证信号顺序与波状态机确定性。
	// English: each strategy's scoring on one stock is independent, so scoring is parallelized and results
	// are merged in runner order to keep signal order and wave-state-machine determinism.
	type evalResult struct {
		eval *strategy.Evaluation
		err  error
	}
	n := len(runners)
	res := make([]evalResult, n)
	var wg sync.WaitGroup
	for i, runner := range runners {
		if runner.Strategy == nil {
			continue
		}
		wg.Add(1)
		go func(i int, r StrategyRunner) {
			defer wg.Done()
			ev, err := evalFor(r, code, md, sector, input.EmotionPhase, d1, eventDesc, pe)
			res[i] = evalResult{eval: ev, err: err}
		}(i, runner)
	}
	wg.Wait()

	for i, runner := range runners {
		// 策略实例为空则跳过该运行器
		// English: skip runners without a strategy instance.
		if runner.Strategy == nil {
			continue
		}
		// 按战法类型分发到真实评分逻辑（adapter.go evalFor，并发结果按序取用）
		// English: dispatch to the real scoring logic (evalFor in adapter.go), consuming concurrent
		// results in runner order.
		eval, err := res[i].eval, res[i].err
		// 评分失败或返回空结果 → 该战法视为 0 分，不产出信号；同时标记数据缺口
		// English: scoring error or empty result means 0 score, no signal, and a data-gap marker.
		if err != nil || eval == nil {
			markDataGap(&sc, runner.Type, md)
			if err != nil {
				unSig = append(unSig, strategyLabel(runner.Type)+":错误("+err.Error()+")")
			} else {
				unSig = append(unSig, strategyLabel(runner.Type)+":无结果")
			}
			continue
		}
		// 战法各自数据不满足硬性门槛时（如 K 线不足被降级为 0）标记缺口
		// English: mark a gap when a strategy's hard data requirement is unmet (e.g. insufficient K-lines).
		if eval.TotalScore == 0 && strategyDataInsufficient(runner.Type, md) {
			markDataGap(&sc, runner.Type, md)
		}
		// 按战法类型归档原始总分到 StockScores（前端展示用，即使未通过也记录）
		// English: archive the raw total score per strategy type (for display, even when not passed).
		switch runner.Type {
		case strategy.SignalNShape:
			sc.NScore = eval.TotalScore
		case strategy.SignalDragon:
			sc.DragonScore = eval.TotalScore
		case strategy.SignalDoubleBump:
			sc.DoubleBumpScore = eval.TotalScore
		case strategy.SignalDragonReturn:
			sc.DragonReturnScore = eval.TotalScore
		}
		// C1 D1 软加成：对 非N 战法（龙头/双响炮/龙回头），当 D1 分达到加成门槛时，
		// 总分 ×(1+BoostWeight×D1/40)（封顶 100）并重判 pass/level，让强事件股越过买入门槛；
		// N 形已有自身 D1 硬闸，不再叠加。负数/未启用时保持不变。
		// English: C1 D1 soft boost — for non-N strategies, a D1 score above the boost threshold
		// multiplies the total by (1+BoostWeight×D1/40), capped at 100, then re-derives pass/level so a
		// strong-event stock clears its buy gate. N-shape already has its own D1 hard gate and is skipped.
		if runner.Type != strategy.SignalNShape && d1 != nil && d1.Score >= 0 {
			a.applyD1Boost(runner.Type, eval, d1)
		}
		// N 形候选：推进一突/二突日内状态机，并尊重 D 硬闸 + 总分门槛。
		// 一突/二突标记需 d1>0 且 总分≥60（与 full_chain 的 Valid 硬闸一致）才 Pass；
		// 否则即使波形确认也不发信号（避免光迅这类 d1=4、total=26 的低分被强制推荐）。
		// English: for N-shape candidates advance the intraday left/right breakout state machine while
		// respecting the D1 hard-gate AND the total-score gate — both labels need d1>0 and total ≥60 to
		// Pass (matching full_chain's Valid gate); otherwise no signal fires even with wave confirmation
		// (prevents low-score stocks like total=26 from being force-recommended).
		if runner.Type == strategy.SignalNShape && eval != nil {
			left, right := a.waves.Eval(code, md)
			d1 := 0.0
			if v, ok := eval.Details["d1"]; ok {
				d1 = v
			}
			// 与 N 形 Valid 硬闸保持一致：总分≥60 且 D1>0 才可发信号
			// English: consistent with the N-shape Valid gate — total ≥60 and D1>0 required.
			minTotal := 60.0
			totalOK := eval.TotalScore >= minTotal
			tag := ""
			switch {
			case right && d1 > 0 && totalOK:
				eval.Level = "right_signal"
				eval.Pass = true
				eval.Details["right_signal"] = 1
				tag = "二突"
			case left && d1 > 0 && totalOK:
				eval.Level = "left_signal"
				eval.Pass = true
				eval.Details["left_signal"] = 1
				tag = "一突"
			}
			reason := eval.Level
			if d1 <= 0 {
				reason = "d1=0"
			} else if !totalOK {
				reason = "total_below"
			} else if !eval.Pass {
				reason = "wave_not_confirmed"
			}
			a.recordNDiag(NDiag{Code: code, Name: md.Name, D1: d1, Total: eval.TotalScore,
				Level: eval.Level, Tag: tag, Pass: eval.Pass, Reason: reason})
			// §N-RELAX（owner 2026-10-12 裁决「只要有分就可观察，分数高就买入信号」）前半：
			// D1 有分（有实质事件）但未过买入闸（总分<60）的候选，不再只进诊断日志——
			// 产一条 watch 观察信号进消息中心（消息中心按 code@策略 日级去重，不会刷屏），
			// 让"今天有事件分的票"可见可跟踪；买入资格仍完全由分数闸管
			// （黄金窗 ≥60＋一突/二突、10 点后 ≥80，见 risk_tier.go §N-RELAX 注释）。
			// D1=0（无实质事件）仍不出任何信号：无事件的票没有观察价值，只会刷屏。
			// English: §N-RELAX (owner ruling 2026-10-12, "any score → observable; high score → buy") —
			// a candidate with a substantive D1 event but below the buy gate now emits a watch signal
			// (message center dedups daily per code@strategy) instead of diag-only; D1=0 stays silent.
			if d1 > 0 && !eval.Pass {
				meta := make(map[string]float64, len(eval.Details))
				for k, v := range eval.Details {
					meta[k] = v
				}
				// 观察件显式打标（Meta["observe"]=1）：看板冲突裁决（resolveConflict）据此把
				// 观察列为最低优先级——绝不顶掉实信号，避免 2% 置信的观察按"最新胜"挤掉
				// 同股高置信的预期差/龙头信号（Action=watch 不是独有判据，预期差提醒也是 watch）。
				// English: tag the observation explicitly (Meta["observe"]=1) so the dashboard conflict
				// resolver treats it as lowest precedence — it never displaces a real signal
				// (Action=watch is not a sufficient discriminator; the gap reminder is also watch).
				meta["observe"] = 1
				obsSig := Signal{
					ID:           seqID(),
					Code:         code,
					Name:         md.Name,
					Strategy:     StrategyDisplayName(string(runner.Type)),
					StrategyType: string(runner.Type),
					Direction:    direction,
					Action:       "watch",
					Tag:          tag,
					Price:        md.Price,
					Confidence:   eval.Confidence,
					ATR:          atr14Last(md.KLines),
					// 读数纪律：d1 允许 LLM 小数分（如 0.3），用 %.0f 会把 0.3 四舍五入成"d1=0"，
					// 让"有分才发"的守卫在理由文字里自相矛盾（2026-10-12 e2e 现形）。统一 %.1f。
					// English: d1 may be a fractional LLM score (e.g. 0.3); %.0f rounds it to "0" and
					// contradicts the d1>0 guard in the reason text. Always %.1f.
					Reason: fmt.Sprintf("N形观察: d1=%.1f 总分=%.1f（低于60买入线，有事件待强化）",
						d1, eval.TotalScore),
					Sector:      sectorName,
					GeneratedAt: now,
					Meta:        meta,
					Reasons:     strategy.CopyReasons(eval.Reasons),
				}
				// 生成时刻冻结涨跌幅/昨收：观察件同样进信号日志，复盘要看当时动量。
				freezeMarketQuote(&obsSig, md)
				obsSigs = append(obsSigs, obsSig)
			}
		}
		// 未通过战法硬性/评分门槛；二突/一突已在上面被提为 Pass → 只记分不出信号
		// English: strategy below hard/score gates (left/right already promoted to Pass above) →
		// record score only, no signal.
		if !eval.Pass {
			unSig = append(unSig, fmt.Sprintf("%s:%s(%.0f)", strategyLabel(runner.Type), eval.Level, eval.TotalScore))
			continue
		}
		// 双响炮第二波日内确认（叠加在 volScore>0 硬闸之上）：即便日K评分已满 volScore，
		// 也要等日内状态机推进到第二波突破（PhaseSecond）才放行买入；未到第二波则记分并提示"待二波"。
		// 竞价/盘前（Volume=0）无真实成交，状态机不推进 → 不会误放行假双凸。
		// English: Double-Bump second-wave intraday confirmation stacked on the volScore>0 hard gate —
		// even when the daily-bar score already has volScore, the buy only fires once the intraday state
		// machine reaches the second breakout (PhaseSecond); otherwise record the score and note "待二波".
		// Pre-open (Volume=0) has no real trades, so the machine won't advance and can't falsely confirm.
		if runner.Type == strategy.SignalDoubleBump {
			if !mdEmpty(md) {
				dbc := a.doubleBumpConfig()
				if !a.dbwaves.Confirm(code, md, dbc) {
					unSig = append(unSig, strategyLabel(runner.Type)+":待二波")
					continue
				}
			}
		}
		// 动量分"提升才提醒"门槛：仅套用 非N形 战法（double_bump/龙头/龙回头），N 形不套用。
		// 开启时，动量分未提升/明显回落（且数据有效）则拦截该战法信号，避免反复刷同一条提醒。
		// English: the momentum "improvement-only" gate applies only to non-N strategies (double-bump /
		// dragon / dragon-return); N-shape is exempt. When enabled and momentum hasn't improved (with valid
		// data), the strategy signal is withheld to avoid re-flooding the same alert.
		if a.momentumGateEnabled() && runner.Type != strategy.SignalNShape {
			if !a.momentumImproved(code, momentumScore, momentumValid) {
				unSig = append(unSig, strategyLabel(runner.Type)+":动量未提升")
				continue
			}
		}
		// 通过的战法生成交易信号，失败或为空则跳过
		// English: passed strategies generate a trade signal; skip on failure or empty result.
		sig, err := runner.Strategy.GenerateSignal(code, eval)
		if err != nil || sig == nil {
			unSig = append(unSig, strategyLabel(runner.Type)+":信号生成失败")
			continue
		}
		// 操作类型缺省为 watch（仅观察），避免空 action
		// English: default action to watch (observation only) to avoid an empty action.
		action := string(sig.Action)
		if action == "" {
			action = "watch"
		}
		// C5 情绪周期过滤扩展到四战法：当前阶段禁止开仓时（如"衰退"），
		// 买入信号一律降级为 watch 观察（仅提醒不交易），与 N 形既有情绪硬闸口径一致。
		// English: C5 extends the emotion-cycle filter to all four strategies — under a block-buy phase
		// (e.g. 衰退), every buy signal downgrades to watch (alert-only), consistent with N-shape's gate.
		if input.EmotionPhase != "" && (action == "买入" || action == "buy") && a.emotionBlocksBuy(input.EmotionPhase) {
			action = "watch"
			sigReason := sig.Reason
			sigReason = "情绪[" + input.EmotionPhase + "]禁止开仓: " + sigReason
			sig.Reason = sigReason
		}
		// B2 式固化可撤销修正：策略 GenerateSignal 常不填触发价（Price=0），导致上层
		// invalidateBrokenSignals 因"触发价无效"跳过，固化信号跌破现价也不会被撤销。
		// 这里用现价 md.Price 兜底触发价，使"现价跌破触发价→撤销固化"的校验真正生效。
		// English: fix for pinned-signal invalidation — GenerateSignal often leaves the trigger price
		// (Price) as 0, so invalidateBrokenSignals skips it and a pinned buy wouldn't be revoked when the
		// price breaks below. Falling back to the live price md.Price makes the "below-trigger -> revoke" check work.
		sigPrice := sig.Price
		if sigPrice <= 0 {
			sigPrice = md.Price
		}
		sigReason := sig.Reason
		if runner.Type == strategy.SignalNShape {
			// N 形信号附上 D1 事件信息（LLM 理由 + 事件名称），见 nShapeReason
			// English: N-shape signals carry the D1 event info (LLM reason + event name), see nShapeReason.
			sigReason = nShapeReason(sigReason, d1, eventDesc)
			// B2 盘中确认门：纯 full_chain（形态 Pass，无 一突/二突 波形确认）要求盘中真实成交
			// （今日成交量 Volume>0）才视为可操作买入；竞价/盘前成交量=0（无真实成交）时
			// 降级为 watch 观察，杜绝基于竞价/存量的"假买入信号"，等 9:30 实盘放量后再由
			// 状态机/下一轮评分确认升级。已提升为 left_signal/right_signal 的信号不受门控。
			// English: B2 intraday-confirmation gate — a pure full_chain (pattern Pass with no 一突/二突
			// wave confirmation) is only an actionable buy once real intraday volume exists (Volume>0).
			// Pre-open/call-auction volume is 0 (no real trades), so it degrades to watch, blocking
			// false buys from auction/stale data; signals promoted to left/right are not gated.
			if eval.Level == "full_chain" && (md == nil || md.Quote == nil || md.Quote.Volume <= 0) {
				action = "watch"
				sigReason = "待盘中确认: " + sigReason
			}
		}
		// §C 规则细分池：库规则信号（factor/pattern runner）的 StrategyID 即模拟盘
		// 资金池 key（fac_1/pat_2 各自独立分仓与纪律）；StrategyType 同步改填规则 ID，
		// paper.OnSignals 按它归池——未开池的规则信号安全跳过（不入仓）。
		sigID := libraryIDFromMeta(sig, runner.Type)
		poolType := string(runner.Type)
		if sigID != "" && (runner.Type == strategy.SignalFactor || runner.Type == strategy.SignalPattern) {
			poolType = sigID
		}
		// §名称规整：内置战法未显式命名时用规范展示名（龙头/双响炮/N形/龙回头），
		// 不再回退英文 runner 类型；库规则沿用规则名。
		displayName := sig.StrategyName
		if displayName == "" {
			displayName = StrategyDisplayName(string(runner.Type))
		}
		outSig := Signal{
			ID:           seqID(),
			Code:         code,
			Name:         orDefault(sig.Name, md.Name),
			Strategy:     displayName,
			StrategyID:   sigID,
			StrategyType: poolType,
			Direction:    direction,
			Action:       action,
			Tag:          nShapeTag(eval),
			Price:        sigPrice,
			Confidence:   sig.Confidence,
			Score:        sig.Score,
			Threshold:    sig.Threshold,
			EntryStyle:   sig.EntryStyle,
			ATR:          atr14Last(md.KLines),
			Reason:       sigReason,
			Sector:       sectorName,
			GeneratedAt:  now,
			Meta:         sig.Meta,
			// §0929DIM 各维度理由文本过「战法→信号」边界的落点：与 Meta 同批拷贝，
			// 前端 d1_desc~d4_desc 由此而来（此前只有分数过界，说明整列空白）。
			Reasons: sig.Reasons,
		}
		// 生成时刻冻结涨跌幅/昨收（信号日志历史批次复盘的动量读数）。
		freezeMarketQuote(&outSig, md)
		// §C4 技术过滤输入：同一份日 K 上算 KDJ/长均线（临时字段，不广播）。
		applyTechInputs(&outSig, md.KLines)
		sigs = append(sigs, outSig)
	}
	// 动量分已在循环前计算并写入下方 sc（保持 8a/8b 打分量输出一致）
	// English: momentum score was already computed before the loop; assign it to keep 8a/8b output stable.
	sc.MomentumScore = momentumScore
	sc.MomentumValid = momentumValid
	sc.SignalActive = len(sigs) > 0

	// Q2: 动量分达到阈值且四战法均未出信号时，补一条动量信号（§动量入模拟盘）：
	//   ≥ 买入阈值 → Action=buy（经信号控制器准入后归池撮合，归 momentum 池）
	//   ≥ 观察阈值但 < 买入阈值 → Action=watch（仅观察不自动交易）
	// §SIGNAL_CONTROLLER 20260917：动量与其他战法同权——信号产生不设交易闸，
	// 能不能交易由 signalctl 白名单裁决（动量永不在默认全集内，必须用户在战法开关面板显式开启）。
	// English: §SIGNAL_CONTROLLER — momentum produces signals like every other strategy; whether they
	// trade is decided solely by the signal controller whitelist (momentum is never in the default set).
	// 门控 sc.MomentumValid：竞价/盘前今日成交量=0 时动量数据不完整（无真实成交），
	// 不发存量历史数据凑出来的动量信号，等 9:30 实盘有成交量后再出。
	// English: Q2 — when momentum reaches the threshold but no other strategy fired, emit a momentum
	// signal: buy at/above the buy threshold (routed to the paper momentum pool after controller
	// admission), watch between the watch and buy thresholds. Gated on MomentumValid (pre-open volume
	// of 0 = incomplete data).
	// §FIVE-STRATEGIES 2026-12-16：动量默认只做排序加分，不单独出买点
	// （momentum_standalone_enabled=false）；regime 闸打开时指数在 MA20 下方且情绪衰退不补信号。
	momStandalone := a.momentumStandaloneEnabled()
	momRegimeOK := a.momentumRegimeOK(md)
	if len(sigs) == 0 && momStandalone && momRegimeOK && momAdmission && sc.MomentumValid && sc.MomentumScore >= a.momentumSignalThreshold() {
		action := "watch"
		reasonPrefix := ""
		if sc.MomentumScore >= a.momentumBuySignalThreshold() {
			action = "buy"
			reasonPrefix = fmt.Sprintf("强动量%.0f≥%.0f ", sc.MomentumScore, a.momentumBuySignalThreshold())
		}
		mSig := Signal{
			ID:           seqID(),
			Code:         code,
			Name:         md.Name,
			Strategy:     StrategyDisplayName(string(strategy.SignalMomentum)),
			StrategyType: string(strategy.SignalMomentum),
			Direction:    direction,
			Action:       action,
			Price:        md.Price,
			Confidence:   sc.MomentumScore / 100.0,
			Reason:       fmt.Sprintf("%s动量%.0f 量价齐升(MA+MACD+走势)", reasonPrefix, sc.MomentumScore),
			Sector:       sectorName,
			GeneratedAt:  now,
			// §4.5.5 组合层分位与失败退出读同一份动量分（standalone 关闭时不发信号，零行为变更）。
			// rank_score 只由组合层横截面分位写入（0~1）；这里保留绝对分与诊断读数。
			Meta:    momentMeta(md, momCfg, sc.MomentumScore),
			Reasons: map[string]string{},
		}
		freezeMarketQuote(&mSig, md)
		sigs = append(sigs, mSig)
		sc.SignalActive = true
	} else if len(sigs) == 0 && sc.MomentumScore >= a.momentumSignalThreshold() && !sc.MomentumValid {
		// 竞价/盘前数据不完整时不发 watch，但保留可排查日志
		// English: pre-open/incomplete data suppresses the momentum watch but keeps an audit log.
		log.Printf("[combat_agent] 动量%.0f达阈值但成交前数据不完整(Volume<=0/MACD缺), 暂不发动量watch: %s",
			sc.MomentumScore, code)
	}
	sc.UpdatedAt = now
	input.Scores[code] = sc
	// 在全部战法/动量门槛判定完成后，才记录本轮动量分作为下一轮的提升基准。
	// English: only after all strategies & the momentum gate have been evaluated, store this round's
	// momentum score as the baseline for next round's improvement check.
	a.momentumRecord(code, momentumScore)

	// §MARKET_RISK_GATE P3 风险档门控（applyMacroGate 泛化）：引擎每轮合成的市场风险档（情绪+市场状态+宏观
	// 三源合一）在此收紧做多买入信号——Yellow 门槛上浮、Red 硬拦 N 形/动量。总开关显式关闭时回退旧 E1 纯交割日语义。
	// English: P3 risk-tier gate (generalized applyMacroGate) — the tier computed by the Engine each cycle
	// tightens long buys (Yellow raises the bar, Red hard-blocks N-shape/momentum); when the master switch
	// is explicitly off it falls back to the legacy E1 delivery-day behavior.
	sigs = a.applyRiskRegime(sigs)
	// 战法评分日志：code + 各维度分 + 是否命中（FLOW 全流程日志要求）
	// 附加"未出"原因（diagnostic）：各战法未出信号的具体原因，便于排查非龙头为何不出分/不发声。
	// English: scoring log — code + each dimension score + hit flag (FLOW requirement), plus a diagnostic
	// for why each strategy produced no signal, to debug why non-leaders stay silent.
	unSigNote := ""
	if len(unSig) > 0 {
		unSigNote = " | 未出: " + strings.Join(unSig, " ")
	}
	log.Printf("[combat_agent] 评分 %s(%s) 龙=%.0f 双=%.0f N=%.0f 回=%.0f 动量=%.0f 命中=%v%s",
		code, md.Name, sc.DragonScore, sc.DoubleBumpScore, sc.NScore, sc.DragonReturnScore, sc.MomentumScore, sc.SignalActive, unSigNote)
	// §W5-v3 LLM 参考标注收口：非 N 战法信号统一携带 d1_ref 参考分（Meta，浮点，带符号）；
	// D1<0（明确利空）个股在 Reason 尾部追加"⚠️LLM利空提示"——信息不丢，但不改写级别、
	// 不在生成层拦截（拦截在买入侧 news gate，engine 层）。
	// English: §W5-v3 — non-N signals carry a signed d1_ref reference score; D1<0 stocks get an
	// LLM-caution suffix on Reason without any level rewrite (veto lives in the engine news gate).
	if len(sigs) > 0 {
		for i := range sigs {
			if sigs[i].StrategyType == string(strategy.SignalNShape) {
				continue // N 形由自身硬闸消费 D1，无需参考标注
			}
			if d1 != nil {
				if sigs[i].Meta == nil {
					sigs[i].Meta = make(map[string]float64)
				}
				sigs[i].Meta["d1_ref"] = d1.Score
				if llmBlocked && !strings.Contains(sigs[i].Reason, "LLM利空提示") {
					sigs[i].Reason += " ⚠️LLM利空提示:" + d1.Reason
				}
			}
		}
	}
	// §R4-5 Laodeng 置信度修正：按该股真实 PE/换手率/板块名逐股计算（未启用时 no-op）。
	// English: §R4-5 — apply the Laodeng confidence correction per stock using real PE/turnover/sector.
	a.applyLaodengToSignals(sigs, md, pe, sectorName)
	// §P1.2 开盘窗口竞价强度观察（仅注入回调且处于 9:30-10:00 时追加观察字段，不加分）。
	a.applyAuctionConfirmToSignals(sigs, now)
	// §N-RELAX 收尾：观察信号在 SignalActive/动量 Q2/风险档/LLM 参考标注等全部判据算完后并入。
	// 观察是纯展示/消息中心件（Action=watch），不再参与任何闸门判定。
	// English: §N-RELAX merge observations only after all gates (SignalActive / momentum Q2 / risk
	// tier / LLM ref) have been evaluated — they are display/message-center-only (Action=watch).
	sigs = append(sigs, obsSigs...)
	return sigs
}

// ScorePool 近实时 8a/8b 持续打分入口：对打分池（持仓+自选）逐只执行四战法评分 + 动量分，
// 无论是否通过都记录原始分；Pass 的战法生成信号返回（由调用方决定是否广播）。
// 与 ScanLong/ScanShort 共用 evalAll，保证打分口径一致。
//
// 参数：
//   - codes: 打分池代码列表（持仓+自选）
//   - md: 行情数据映射（code → 行情快照）
//   - d1Scores: 最近一轮 D1 评分缓存（主循环产出，近实时循环复用）
//   - emotionPhase: 情绪阶段，供 N 形情绪硬闸使用
//
// 返回值：
//   - scores: 打分结果映射（code → 各战法原始分）
//   - sigs: 本轮通过战法产生的信号列表
func (a *Agent) ScorePool(codes []string, md map[string]*strategy_engine.StockMarketData, d1Scores map[string]D1Score, emotionPhase string) (map[string]StockScores, []Signal) {
	a.mu.RLock()
	runners := a.runners
	a.mu.RUnlock()
	if len(runners) == 0 {
		return nil, nil
	}
	scores := make(map[string]StockScores, len(codes))
	// 组装最小化 ScanInput（共享只读字段）
	// English: assemble a minimal ScanInput (shared read-only fields).
	input := &ScanInput{MarketData: md, Scores: scores, D1Scores: d1Scores, EmotionPhase: emotionPhase}
	now := time.Now()
	// 股票级并发：每只股票独立 goroutine 走 evalAll，各自持有本地 Scores map 避免并发写同一 map；
	// 波态机/diag 均由内部互斥锁保护，结果按下标归位以保持确定性顺序。
	// English: parallelize per stock — each goroutine runs evalAll with its own local Scores map
	// (no concurrent writes to a shared map); wave machines / diagnostics are mutex-protected, and
	// results are placed back by index so the final signal order stays deterministic.
	type poolResult struct {
		has bool
		sc  StockScores
		sig []Signal
	}
	results := make([]poolResult, len(codes))
	var wg sync.WaitGroup
	for i, code := range codes {
		// L1 阻塞的股票跳过打分
		// English: skip L1-blocked stocks.
		if input.L1Blocked[code] {
			continue
		}
		wg.Add(1)
		go func(i int, code string) {
			defer wg.Done()
			local := &ScanInput{MarketData: md, Scores: make(map[string]StockScores), D1Scores: d1Scores, EmotionPhase: emotionPhase}
			sig := a.evalAll(local, runners, code, md[code], nil, "做多", "个股", now)
			sc, ok := local.Scores[code]
			results[i] = poolResult{has: ok, sc: sc, sig: sig}
		}(i, code)
	}
	wg.Wait()
	var sigs []Signal
	for i, code := range codes {
		if results[i].has {
			scores[code] = results[i].sc
		}
		sigs = append(sigs, results[i].sig...)
	}
	return scores, sigs
}

// momentumWeights 读取动量分权重配置（nil 防护，缺省回退 40/30/30）。
// momentMeta 组装动量信号 Meta：绝对分 + §4.5.3 诊断读数（rank_score 留给组合层分位）。
func momentMeta(md *strategy_engine.StockMarketData, w config.MomentumConfig, score float64) map[string]float64 {
	meta := MomentumReadout(md, w)
	meta["momentum_score"] = score
	meta["absolute_rank_score"] = score
	return meta
}
