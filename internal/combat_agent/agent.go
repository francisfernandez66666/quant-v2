// Package combat_agent 战法引擎核心包：多策略信号执行与持仓监控。
// 本文件是 combat_agent 包的主入口文件，包含 Agent 核心结构体和主要业务逻辑。
//
// 核心功能：
//   - 多方向扫描：支持做多（ScanLong）、做空（ScanShort）、通用（Scan）三种扫描路径
//   - 持续打分：ScorePool 对打分池（持仓+自选）逐只执行四战法评分 + 动量分
//   - 持仓监控：CheckPositionAlerts 检查止盈止损条件，CheckPositionsExits 运行战法退出引擎
//   - 配置热更新：HotReload 支持策略参数热更新，无需重启进程
//
// 配套文件说明：
//   - types.go: 数据结构定义
//   - adapter.go: 数据适配层，将行情数据转换为战法输入
//   - momentum.go: 动量分计算
//   - nshape_input.go: N 形战法评分输入构造
//   - d1_scorer.go: D1 事件评分（LLM）
//   - expectation_gap.go: 预期差检测
//   - limit_up.go: 涨停龙头识别
//   - loader.go: 配置热加载
//   - runners.go: 战法运行器工厂
//   - dbwave.go: 双响炮日内状态机
//   - nwave.go: N 形日内状态机
//   - sell_side.go: 卖点评估
//   - position_exits.go: 战法退出引擎
//   - rule_exit_overrides.go: 规则级出场覆盖
//   - macro_gate.go: 宏观利空门控
package combat_agent

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/research"
	factorstrat "quant-trading-v2/internal/strategies/factor"
	"quant-trading-v2/internal/strategy"
)

// StrategyRunner 策略运行器，封装策略类型与策略实例。
// 每个运行器对应一种战法（如龙头战法、双响炮战法等），在扫描阶段按 Type 分发到真实评分逻辑。
// 运行器列表由 NewRunners 工厂函数创建，通过 SetRunners 注入 Agent。
//
// 字段说明：
//   - Type: 策略信号类型（如 SignalDragon 龙头战法），用于分发和日志标识
//   - Strategy: 策略接口实现，包含 Evaluate/GenerateSignal 等方法
type StrategyRunner struct {
	Type     strategy.SignalType // 策略信号类型（龙/双响炮/N形/龙回头）
	Strategy strategy.Strategy   // 策略接口实现
}

// orDefault 返回 a 非空时的值，否则回退到 b。
// 这是一个通用的字符串默认值辅助函数，用于处理可能为空的字符串字段。
// 参数：
//   - a: 主值，优先返回
//   - b: 默认值，当 a 为空时返回
//
// 返回值：
//   - 如果 a 非空则返回 a，否则返回 b
func orDefault(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// libraryIDFromMeta 从策略信号的 Meta["strategy_id"]（候选 ID）转换成战法库规则 ID。
// 前缀按 runner 类型区分：
//   - factor 类型 → "fac_<id>"
//   - pattern 类型 → "pat_<id>"
//
// 这个转换确保效果监测能正确归属信号到具体规则。
// 参数：
//   - sig: 策略信号，包含 Meta 信息
//   - t: 策略类型，用于确定前缀
//
// 返回值：
//   - 规则 ID 字符串（如 "fac_1"、"pat_2"）
//   - 无 strategy_id 或 ≤0 时返回空串
func libraryIDFromMeta(sig *strategy.Signal, t strategy.SignalType) string {
	if sig == nil {
		return ""
	}
	v, ok := sig.Meta["strategy_id"]
	if !ok || v <= 0 {
		return ""
	}
	prefix := "fac_"
	if t == strategy.SignalPattern {
		prefix = "pat_"
	}
	return prefix + strconv.FormatInt(int64(v), 10)
}

// strategyLabel 将战法类型转换为日志用的简称。
// 用于日志输出，简化战法类型的显示。
// 参数：
//   - t: 策略信号类型
//
// 返回值：
//   - 对应的单字符简称（龙/双/N/回/因/形）
//   - 未知类型返回原始类型字符串
func strategyLabel(t strategy.SignalType) string {
	switch t {
	case strategy.SignalDragon:
		return "龙"
	case strategy.SignalDoubleBump:
		return "双"
	case strategy.SignalNShape:
		return "N"
	case strategy.SignalDragonReturn:
		return "回"
	case strategy.SignalFactor:
		return "因"
	case strategy.SignalPattern:
		return "形"
	}
	return string(t)
}

// nShapeReason 为 N 形信号附加 D1 事件信息，使信号可读性更强。
// 将战法自身原因、LLM 的 D1 分析理由、个股关联事件名称三段按序拼接。
//
// 拼接格式：base | D1: <reason> | 事件: <eventDesc>
// 空字段会被跳过，不参与拼接。
//
// 参数：
//   - base: 战法自身原因（如 left_signal/full_chain）
//   - d1: D1 评分结果，包含 LLM 分析理由
//   - eventDesc: 个股关联事件的名称（新闻标题）
//
// 返回值：
//   - 拼接后的完整原因字符串
func nShapeReason(base string, d1 *D1Score, eventDesc string) string {
	var parts []string
	if base != "" {
		parts = append(parts, base)
	}
	if d1 != nil && d1.Reason != "" {
		parts = append(parts, "D1: "+d1.Reason)
	}
	if eventDesc != "" {
		parts = append(parts, "事件: "+eventDesc)
	}
	return strings.Join(parts, " | ")
}

// nShapeTag 将 N 形评分级别映射到信号标记（一突/二突）。
// 参数：
//   - eval: N 形评分结果，包含 Level 字段
//
// 返回值：
//   - "一突"：当 Level 为 "left_signal" 时
//   - "二突"：当 Level 为 "right_signal" 时
//   - 空字符串：其他级别
func nShapeTag(eval *strategy.Evaluation) string {
	if eval == nil {
		return ""
	}
	switch eval.Level {
	case "left_signal":
		return "一突"
	case "right_signal":
		return "二突"
	}
	return ""
}

// Agent 战法引擎核心，管理多策略运行器与配置热更新。
// 所有字段通过 mu 读写锁保护，保证并发扫描/热更新安全。
// Agent 是整个战法引擎的中枢，负责：
//   - 管理多个策略运行器（龙头/双响炮/N形/龙回头等）
//   - 处理配置热更新（策略参数、做空开关、D1 配置等）
//   - 维护日内状态机（N 形一突/二突、双响炮第二波确认）
//   - 管理动量分提升门槛（跨交易日隔离重置）
//   - 提供扫描入口（ScanLong/ScanShort/Scan/ScorePool）
//   - 检查持仓止盈止损（CheckPositionAlerts/CheckPositionsExits）
//
// 字段说明：
//   - mu: 读写锁，保护并发访问
//   - strategyCfg: 策略参数配置（含动量分权重等，可热更新）
//   - laodengCfg: Laodeng 评分配置（nil 表示未启用）
//   - runners: 多策略运行器列表（做多/通用扫描共用）
//   - shortRunner: 做空策略运行器（预留）
//   - shortEnabled: 做空功能开关（关闭时 ScanShort 直接返回 nil）
//   - positionDailyDropPct: 持仓当日跌幅提醒阈值(%)，<=0 时用默认 5
//   - waves: N 形一突/二突日内状态机（跨 5s 周期）
//   - dbwaves: 双响炮第二波日内确认状态机（跨 5s 周期）
//   - diagMu: 保护 nDiag 的并发读写
//   - nDiag: 本轮 N 形候选诊断条目
//   - momentumPrev: 动量分提升门槛，记录上一轮动量分
//   - momentumPrevDay: 动量分记录的交易日
//   - momentumPrevMu: 动量分记录的互斥锁
//   - d1Boost: D1 软加成配置（C1）
//   - atrEnabled/atrMult: C4 ATR 动态止损参数
//   - emotionBlock: C5 情绪周期禁止开仓的阶段列表
//   - depthFn: 盘口因子获取回调
type Agent struct {
	mu          sync.RWMutex           // 读写锁，保护并发访问
	strategyCfg *config.StrategyConfig // 策略参数配置（含动量分权重等，可热更新）
	// §DYN-SIZE P5 止损/止盈两态偏移的注入态（引擎每轮在 CheckPositionAlerts 前刷新）。
	// 为什么走注入而不是在 Agent 里自己拉指数：大盘读数引擎侧已有 30s 短 TTL 缓存
	// （fillIndexReadings），Agent 再独立拉一遍就是重复打上游（§SIGBATCH 教训）。
	// 零值（Enabled=false）→ 两态偏移恒不生效（零行为变更）。
	// English: §DYN-SIZE P5 — the market context for the two-state stop offset, refreshed by the
	// engine before each CheckPositionAlerts call so the index reading is not fetched twice.
	stopOffsetCfg    config.SizingConfig
	stopIdxChange    float64               // 大盘最近一个交易日涨跌幅 %（NaN=不可得）
	stopIdxTrendBrok bool                  // 趋势破位
	laodengCfg       *config.LaodengConfig // Laodeng 评分配置（nil 表示未启用）
	runners          []StrategyRunner      // 多策略运行器列表（做多/通用扫描共用）
	shortRunner      StrategyRunner        // 做空策略运行器（预留，历史字段保留兼容）
	// shortRunners §SHORT-1 做空四战法运行器列表（ScanShort 专用；空时回退复用做多 runners 旧骨架行为）。
	// （shortRunners are the bear-side tactic runners used by ScanShort; empty falls back to legacy skeleton.）
	shortRunners []StrategyRunner
	shortEnabled bool // 做空功能开关（关闭时 ScanShort 直接返回 nil）
	// positionDailyDropPct 持仓当日跌幅提醒阈值(%)；<=0 时用默认 5。
	// （positionDailyDropPct is the holding daily-drop alert threshold in percent; <=0 falls back to 5.）
	positionDailyDropPct float64

	waves   *WaveTracker       // N 形一突/二突日内状态机（跨 5s 周期）（N-shape first/second breakout intraday state machine, across 5s cycles）
	dbwaves *DoubleBumpWatcher // 双响炮第二波日内确认状态机（跨 5s 周期）（Double-Bump second-wave intraday confirmation machine, across 5s cycles）
	diagMu  sync.Mutex         // 保护 nDiag 的并发读写（guards concurrent reads/writes of nDiag）
	nDiag   []NDiag            // 本轮 N 形候选诊断条目（engine 每轮 DrainNDiag 收口）（this round's N-shape candidate diagnostics, drained each round）

	// 动量分提升门槛：每只股票记录上一轮动量分，仅当"提升/未明显回落"时才视为有实质改善。
	// 跨交易日隔离重置，避免把前一日高动量带到今天。
	// English: momentum-gate delta tracking — the prior-round momentum score per code; only a rise (or a
	// fall within tolerance) counts as a meaningful improvement. Reset across trading days.
	momentumPrev    map[string]float64
	momentumPrevDay string
	momentumPrevMu  sync.Mutex

	// §P4 缺陷1：放量派发「连续两轮命中」确认状态（code→连续命中轮数，跨交易日整表清零）。
	// （per-code consecutive distribution-trip counter for the two-round confirmation gate.）
	distHits map[string]int
	distDay  string
	distMu   sync.Mutex

	// d1Boost D1 软加成配置（C1）：BoostWeight>0 时对非 N 战法总分做加成；负面 blocked 硬 veto。
	// 由 Engine 在构建/热更时注入（见 SetD1Config），零值视为未启用。
	// English: C1 D1 soft-boost settings — when BoostWeight>0, non-N strategy totals get boosted;
	// a blocked D1 hard-vetoes the stock. Injected by the Engine (SetD1Config); zero = disabled.
	d1Boost config.D1Config

	// atrStop C4 ATR 动态止损参数：atrEnabled 开关 + atrMult 倍数（止损距离 = atrMult×ATR）。
	// 由 Engine/loader 注入（见 SetATRStop），未注入时回退固定百分比止损。
	// English: C4 ATR dynamic-stop params — atrEnabled switch + atrMult multiplier (stop distance =
	// atrMult×ATR). Injected by the Engine/loader (SetATRStop); unset falls back to fixed percent.
	atrEnabled bool
	atrMult    float64

	// emotionBlock C5 情绪周期禁止开仓的阶段列表（见 SetEmotionBlockPhases）；空时回退默认 ["衰退"]。
	// English: C5 emotion phases that forbid buying (SetEmotionBlockPhases); empty falls back to ["衰退"].
	emotionBlock []string

	// §MARKET_RISK_GATE P3：引擎每轮合成并下发的市场风险档（空/Yellow/Red）+ 触发原因。
	// 信号路径 applyRiskTier 与做空增强/自动买谨慎层/持仓预警/F2 徽标共用同一档位（单一真相源）。
	// English: the risk tier (empty/Yellow/Red) + trigger reasons computed by the Engine each cycle and
	// pushed down here — shared as the single source of truth by the signal path, short boost, auto-buy
	// caution layer, held-position alerts, and the F2 badge.
	riskTier        string
	riskTierReasons []string

	// depthFn 盘口因子获取回调（由 Server/Engine 注入，nil 表示不拉取）。
	// 信号生成后对通过战法的个股拉取一次盘口因子（买卖压力/封单量），供战法与前端共同使用。
	// English: order-book factor fetcher injected by Server/Engine (nil disables). After signal
	// generation, per-signal depth factors (bid/ask pressure, seal volume) are fetched once for
	// strategies and the frontend alike.
	depthFn func(code string) *data.OrderBookFactors

	// auctionStrengthFn 竞价强度分回调（§P1.2；由 Engine 仅在 Enhance.AuctionSignal 开启时注入，
	// nil 表示不消费）。开盘窗口（9:30-10:00）内对买入信号追加强度观察字段（不改变分数）。
	// English: auction strength-score callback (P1.2; injected by the Engine only when
	// Enhance.AuctionSignal is on, nil consumes nothing). Appends an observation field to buy
	// signals within the open window (9:30-10:00) without changing scores.
	auctionStrengthFn func(code string) float64

	// exitHeldFn 开放持仓策略键回调（§EXIT-RETAIN；由 engine.Registry 装配时注入，nil 表示未知持仓）。
	// 重建规则级出场覆盖注册表时用它判断"被停用的规则是否仍有开放持仓"——出场参数跟随持仓而非启用开关，
	// 所以停用（含 research 自动降级这类无人值守路径）不会改写存量持仓的止盈/超期口径。
	// 不注入时语义退化为旧的"停用即失效"（held 为空），单测/独立装配零影响。
	// English: callback supplying the open-position strategy keys (injected by engine.Registry) so a
	// disabled rule that still owns positions keeps governing their exits; nil falls back to the legacy
	// "disable = drop immediately" behavior.
	exitHeldFn func() HeldStrategyKeys
}

// New 创建战法引擎实例。
// 初始化 Agent 结构体，创建空的运行器列表和状态机容器。
// 参数：
//   - cfg: 策略参数配置，包含动量分权重、止盈止损参数等
//
// 返回值：
//   - 初始化后的 Agent 指针
func New(cfg *config.StrategyConfig) *Agent {
	return &Agent{
		strategyCfg:  cfg,
		runners:      make([]StrategyRunner, 0),
		waves:        NewWaveTracker(),
		dbwaves:      NewDoubleBumpWatcher(),
		momentumPrev: make(map[string]float64),
	}
}

// SetDepthFactorFn 注入盘口因子获取回调（nil 禁用）。
// 信号生成后对通过战法的个股拉取一次盘口因子（买卖压力/封单量），供战法与前端共同使用。
// 参数：
//   - fn: 盘口因子获取函数，接收股票代码，返回盘口因子
func (a *Agent) SetDepthFactorFn(fn func(code string) *data.OrderBookFactors) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.depthFn = fn
}

// SetAuctionStrengthFn 注入竞价强度分回调（§P1.2；nil 禁用）。
// 仅由 Engine 在 Enhance.AuctionSignal 开启时调用；开盘窗口内对买入信号追加
// "竞价强度X.X"观察字段（不改变分数，默认仅此观察，供后续纸面 A/B 度量是否加分）。
// English: injects the auction strength callback (P1.2; nil disables). Called by the Engine only
// when Enhance.AuctionSignal is on; within the open window the hook appends an
// "auction-strength X.X" observation field to buy signals (no score change by default — this
// observation feeds a later paper A/B to decide whether to boost scores).
func (a *Agent) SetAuctionStrengthFn(fn func(code string) float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.auctionStrengthFn = fn
}

// attachDepthFactors 对信号列表批量附加盘口因子（并发拉取）。
// 回调未注入或拉取失败时信号保留零值因子，战法/前端均须容忍缺失。
// 优化：同一代码只拉一次（同一轮多战法命中同股共用因子），避免重复请求。
//
// 参数：
//   - signals: 信号列表，将被原地修改以附加盘口因子
func (a *Agent) attachDepthFactors(signals []Signal) {
	if len(signals) == 0 {
		return
	}
	a.mu.RLock()
	fn := a.depthFn
	a.mu.RUnlock()
	if fn == nil {
		return
	}
	// 同一代码只拉一次（同一轮多战法命中同股共用因子）
	// English: fetch once per code (signals of the same stock share the factor).
	seen := make(map[string]int)
	var idx []int
	for i, s := range signals {
		if s.Code == "" {
			continue
		}
		if _, ok := seen[s.Code]; !ok {
			seen[s.Code] = i
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return
	}
	// res 并发盘口拉取结果：下标 + 盘口因子。
	type res struct {
		i int
		f *data.OrderBookFactors
	}
	ch := make(chan res, len(idx))
	var wg sync.WaitGroup
	for _, i := range idx {
		code := signals[i].Code
		wg.Add(1)
		go func(i int, c string) {
			defer wg.Done()
			ch <- res{i, fn(c)}
		}(i, code)
	}
	wg.Wait()
	close(ch)
	for r := range ch {
		if r.f != nil {
			signals[r.i].DepthFactors = r.f
		}
	}
}

// DrainNDiag 收口并清空本轮 N 形诊断条目（engine 每轮打分后调用并打印）。
// 返回值：
//   - 本轮所有 N 形候选诊断条目列表
func (a *Agent) DrainNDiag() []NDiag {
	a.diagMu.Lock()
	defer a.diagMu.Unlock()
	out := a.nDiag
	a.nDiag = nil
	return out
}

// recordNDiag 追加一条 N 形候选诊断（仅 N 形战法路径调用）。
// 参数：
//   - d: N 形诊断条目，包含代码、评分、拦截原因等信息
func (a *Agent) recordNDiag(d NDiag) {
	a.diagMu.Lock()
	defer a.diagMu.Unlock()
	a.nDiag = append(a.nDiag, d)
}

// SetLaodengConfig 设置 Laodeng 评分配置（线程安全）。
// Laodeng 评分用于对信号置信度进行修正，基于市盈率、换手率、板块等因素。
// 参数：
//   - cfg: Laodeng 评分配置，nil 表示禁用
func (a *Agent) SetLaodengConfig(cfg *config.LaodengConfig) {
	a.mu.Lock()
	a.laodengCfg = cfg
	a.mu.Unlock()
}

// SetD1Config 注入 D1 软加成配置（C1）：负面硬 veto + 高分软加成（线程安全）。
// 当 D1 分达到加成门槛时，对非 N 战法总分进行软加成，让强事件股越过买入门槛。
// §NEWS-GATE 2026-11-12：负面 D1（Score<0，明确利空）会硬 veto 该股票（原 Blocked 布尔改为负分语义）。
// 参数：
//   - cfg: D1 配置，包含 BoostWeight、BoostThreshold 等参数
func (a *Agent) SetD1Config(cfg *config.D1Config) {
	if cfg == nil {
		return
	}
	a.mu.Lock()
	a.d1Boost = *cfg
	a.mu.Unlock()
}

// SetATRStop 注入 C4 ATR 动态止损参数（线程安全）。
// enabled=false 时回退固定百分比止损，enabled=true 时使用 ATR 动态止损。
// 参数：
//   - enabled: 是否启用 ATR 动态止损
//   - mult: ATR 倍数（止损距离 = atrMult × ATR）
func (a *Agent) SetATRStop(enabled bool, mult float64) {
	a.mu.Lock()
	a.atrEnabled = enabled
	a.atrMult = mult
	a.mu.Unlock()
}

// atrStopParams 读取 ATR 动态止损参数（线程安全）。
// 返回值：
//   - enabled: 是否启用 ATR 动态止损
//   - mult: ATR 倍数，未启用时为 0（回退固定百分比）
func (a *Agent) atrStopParams() (enabled bool, mult float64) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.atrEnabled, a.atrMult
}

// SetEmotionBlockPhases 注入 C5 情绪周期禁止开仓阶段列表（线程安全；nil 回退默认 ["衰退"]）。
// 当情绪阶段处于禁止列表时，买入信号会降级为 watch（仅观察不交易）。
// 参数：
//   - phases: 禁止开仓的情绪阶段列表，nil 或空时回退默认 ["衰退"]
func (a *Agent) SetEmotionBlockPhases(phases []string) {
	a.mu.Lock()
	a.emotionBlock = phases
	a.mu.Unlock()
}

// emotionBlocksBuy 判断某情绪阶段是否禁止开仓（C5）。
// 空配置回退默认仅"衰退"阶段禁止开仓。
// 参数：
//   - phase: 当前情绪阶段
//
// 返回值：
//   - true: 该阶段禁止开仓
//   - false: 该阶段允许开仓
func (a *Agent) emotionBlocksBuy(phase string) bool {
	if phase == "" {
		return false
	}
	a.mu.RLock()
	phases := a.emotionBlock
	a.mu.RUnlock()
	if len(phases) == 0 {
		phases = []string{"衰退"}
	}
	for _, p := range phases {
		if p == phase {
			return true
		}
	}
	return false
}

// SetRunners 设置策略运行器列表（线程安全）。
// 运行器列表由 NewRunners 工厂函数创建，通过此方法注入 Agent。
// 参数：
//   - runners: 策略运行器列表，包含龙头/双响炮/N形/龙回头等战法
func (a *Agent) SetRunners(runners []StrategyRunner) {
	a.mu.Lock()
	a.runners = runners
	a.mu.Unlock()
}

// SetShortRunners §SHORT-1 设置做空战法运行器列表（线程安全）。
// 由 NewShortRunners 工厂创建注入（高位滞涨/放量破位/龙头断板/利好兑现砸盘）；
// 未注入时 ScanShort 回退旧骨架行为（复用做多 runners），保证行为兼容。
// 参数：
//   - runners: 做空战法运行器列表
//
// （SetShortRunners injects the bear-side tactic runners used by ScanShort.）
func (a *Agent) SetShortRunners(runners []StrategyRunner) {
	a.mu.Lock()
	a.shortRunners = runners
	a.mu.Unlock()
}

// ReloadFactorRules 从战法库 applied_factors.json 重载全部启用规则并注入因子 runner（热生效）。
// 供战法库的启用/禁用/删除/新增审批后调用，无需重启。
// 参数：
//   - dataDir: 数据目录路径，包含 applied_factors.json 文件
//
// 注意：若因子 runner 不存在则忽略，不会影响其他战法。
// §0929LIB-WATCH（09-29 全量审计批 P1-3）：起返回 error——库文件读/解析失败过去只 log 一行
// 就 return，调用方（server 的热重载与新的版本戳轮询）无法区分"重载成功"与"库已经坏了"，
// 于是"降级即时生效"这句话在失败时是假的（§ROBUST 降级报成功族）。读库失败必须上抛，
// 由上层决定是否推进版本戳（不推进＝下轮重试，绝不把坏库认成新库）。
// English: reloads enabled factor rules; returns the load error so callers can tell a corrupt
// library from a successful reload instead of trusting a silent log line.
func (a *Agent) ReloadFactorRules(dataDir string) error {
	rules, err := research.LoadEnabledFactorRules(dataDir)
	if err != nil {
		log.Printf("[combat_agent] 重载因子战法库失败: %v", err)
		return fmt.Errorf("因子战法库重载失败: %w", err)
	}
	a.mu.Lock()
	for i := range a.runners {
		if fs, ok := a.runners[i].Strategy.(*factorstrat.FactorStrategy); ok {
			fs.SetRules(rules)
			log.Printf("[combat_agent] 因子战法库已热重载: %d 条规则", len(rules))
		}
	}
	a.mu.Unlock()
	a.refreshExitOverrides(dataDir) // §P2-d：同步重建规则级出场覆盖（含形态库，避免单侧刷新互相覆盖）
	return nil
}
