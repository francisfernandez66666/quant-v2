// Package factor 实现"因子战法"（E6）：把自动研究（discover-factors）发现的因子组合
// 在实盘打分池消费，产出交易信号。与四大形态战法并列，同属 8a（利多）扫描链路。
//
// 本包实现了因子战法，这是一种基于量化因子的选股策略：
//   - 从自动研究系统（discover-factors）获取因子组合
//   - 在实盘打分池中对每只股票独立评分
//   - 支持多规则同时实盘，各规则独立评分
//   - 效果监测：记录信号数、命中/亏损计数与累计前向收益
//
// 数据口径：
//   - 实盘数据（StockMarketData）只有日K（open/high/low/close/vol/amount）
//   - 没有研究库的财务/估值字段
//   - 因此本战法只对"纯价量因子"（动量/波动率/流动性/技术指标）打分
//   - 估值/成长/质量/规模类因子因实盘缺数据记 0 分
//
// 打分逻辑：
//   - 对每只股票，各价量因子取其自身历史序列的当前分位（0~1，时序相对强弱）
//   - 复合分 = Σ w·dir·分位（w 权重、dir 方向 +1/-1），再归一化到 0~100
//   - 这是对横截面 IC 的单股时序近似，保证无需全池截面即可独立评分
//
// （English: implements the "factor strategy" (E6) — consumes factor combos discovered by
// discover-factors on the live scoring pool, producing trade signals alongside the four shape
// strategies under the 8a (bullish) scan. Live data only has daily bars, so only price-volume
// factors (momentum/volatility/liquidity/technical) are scored; valuation/growth/quality/size
// factors are skipped as 0 due to missing data. Each factor is scored by its current time-series
// percentile (0~1), and the composite = Σ w·dir·percentile, normalized to 0~100 — a per-stock
// time-series proxy for cross-sectional IC, scorable independently without a full cross-section.）
package factor

import (
	"math"
	"sort"
	"strconv"
	"sync"

	"quant-trading-v2/internal/data"
	factorlib "quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// 因子评分的**公共尺度与兜底档**（§DERIVE-CARRIER-1105 命名，2026-11-05）。
//
// 为什么要把它们从函数里提出来：载体（QMT 内置策略 / 本地执行器）把 scoreRule 整段移植成了
// rules_factor.py，它按 params 读走"缺省权重 / 缺省方向 / 缺省门槛 / 分值域 / 分位数最少几根样本"
// 这五件事。这五件事在 Go 都是**判据本身**（`w := 1.0`、`threshold = 70`、`(x+1)/2*100`、
// `len(vals) < 5`），不是配置项。散在函数里时载体侧只能抄——抄对了也仍是两本账：
// 这里把门槛调到 65，那份 70 不会跟着动，两条腿就在同一轮里用不同的线判同一个分。
// 现在判据与只读导出（derive_carrier.go）转调的是同一组常量。
//
// 最少 K 线根数**不在这里**：它与形态战法共用 strategy.ScoreMinBars（同一门槛、两个战法），
// 载体侧也只有一个 min_bars 键——两处各写一遍会漂成"因子要 30 根、形态要 25 根"。
// English: the factor scorer's own scale/fallback constants; the carrier reads the same names
// through derive_carrier.go instead of re-typing them.
const (
	factorDefaultBuyThreshold = 70.0  // 规则没带门槛时用它（<=0 视为没带）
	factorDefaultWeight       = 1.0   // 因子没配权重时按"等权"计入
	factorDefaultDirection    = 1.0   // 因子没配方向时按"越大越强"
	percentileMinSamples      = 5     // 时序分位最少样本数：不足则 NaN＝该因子不参与
	scoreDomainFloor          = 0.0   // 复合分下沿
	scoreDomainShift          = 1.0   // (x + shift)：把 0~1 的凸组合抬到 1~2 再折半
	scoreDomainDivisor        = 2.0   // / divisor
	scoreDomainFull           = 100.0 // 分值域上沿，也是置信度的分母
	finaDefaultScale          = 1.0   // 未登记财务因子的归一分母（原 default 分支 clamp01(v)）
)

// finaBand 财务因子归一化的**绝对区间**一档：Scale＝满分对应的分母；
// Offset 非零＝"越低越好"（先减后除，负债率那一档）。
// 为什么从 switch 提成表（与上面同一理由）：载体移植的是同一张表，而 case 表达式带不走。
// English: the absolute bands behind finaScore, as data, so the ported carrier reads the
// same rows the scorer compares against.
type finaBand struct {
	Scale  float64
	Offset float64
}

var finaBands = map[string]finaBand{
	"ROE":          {Scale: 20},
	"YoyNetProfit": {Scale: 30},
	"SUE":          {Scale: 30},
	"GrossMargin":  {Scale: 40},
	"NetMargin":    {Scale: 20},
	"DebtToAssets": {Scale: 100, Offset: 100}, // 负债率越低越好
	"EP_ttm":       {Scale: 1},
	"BP":           {Scale: 1},
	"SP_ttm":       {Scale: 1},
	"CFP_ttm":      {Scale: 1},
	"DP":           {Scale: 5},
}

// Rule 因子战法的评分规则（由 applied 的 discover-factors 候选构造）。
// 定义了一组因子的评分逻辑，包括因子列表、权重、方向和买入阈值。
//
// （Rule is the scoring rule for the factor strategy, built from an applied discover-factors candidate.）
type Rule struct {
	Factors    []string           // 因子 ID 列表
	Weights    map[string]float64 // factorID → 权重
	Directions map[string]int     // factorID → 方向（+1 看多 / -1 看空）
	// BuyThreshold 触发买入的复合分阈值（0~100，默认 70）。
	// English: composite threshold to fire a buy (0~100, default 70).
	BuyThreshold float64
	// EntryStyle left/right/unclassified；供侧策略分级，不改变因子打分。
	EntryStyle string
}

// ActiveRule 一条已应用的因子战法规则（战法库中的一条），带独立 ID/名称与运行统计（效果监测）。
// 这是因子战法的核心数据结构，包含了规则的完整信息：
//   - ID/Name: 规则标识
//   - CandID: 来源候选ID
//   - Rule: 评分规则（因子、权重、方向、阈值）
//   - 运行统计：信号数、命中/亏损计数、累计前向收益
//
// English: one applied factor-strategy rule (an entry in the strategy library), with its own ID, name
// and running stats for live effectiveness monitoring.
type ActiveRule struct {
	ID     string // 规则唯一 ID（如 "fac_<候选ID>"）
	Name   string // 规则显示名（如 "因子战法#1"）
	CandID int64  // 来源候选 ID（0=手动/兼容旧文件）
	Rule
	// 效果监测：本规则在实盘触发的信号数、命中/亏损计数与累计前向收益。
	// English: live-effect monitoring — signals fired, win/loss counts, cumulative forward return.
	SignalCount int
	// Win 表示"触发后 5 日（Horizon）收益为正"的次数；Loss 为负。
	Win  int
	Loss int // 触发后 5 日（Horizon）收益为负的次数
	// CumReturn 累计前向收益（触发股 5 日收益累加，监测战法实际效果用）。
	CumReturn float64
}

// FactorStrategy 因子战法策略：按一组 ActiveRule 对实盘个股打分并出信号。
// 支持多个规则同时实盘：每只股票对各规则独立评分，得分最高且过阈值的规则产出一条信号，
// 并以该规则的 Name 作为信号 strategy 名（去重键互不冲突）。
// 各规则触发情况计入运行统计供效果监测。
//
// English: scores live stocks per a set of ActiveRules and emits signals. Multiple rules run
// simultaneously: each rule scores a stock independently; the highest-scoring passing rule emits a
// signal named by that rule (distinct dedup keys). Per-rule triggers are counted for effectiveness monitoring.
type FactorStrategy struct {
	mu    sync.RWMutex
	rules []*ActiveRule
	// 本回合缓存：code → (winning rule id, winning eval)。GenerateSignal 取用。
	pending map[string]*pendingEval
}

// pendingEval 一次 Evaluate 的最高分规则结果，供 GenerateSignal 使用。
// 这是评分和信号生成之间的桥梁，保存了最高分规则的信息。
//
// English: the highest-scoring rule result of one Evaluate, consumed by GenerateSignal.
type pendingEval struct {
	rule *ActiveRule
	eval *strategy.Evaluation
}

// New 创建因子战法策略实例（默认未启用，需 SetRules 注入有效规则后生效）。
// 初始化策略结构，返回可直接使用的策略实例。
//
// English: creates a FactorStrategy; disabled until SetRules injects valid rules.
func New() *FactorStrategy {
	return &FactorStrategy{rules: nil, pending: make(map[string]*pendingEval)}
}

// SetRule 注入单条评分规则（兼容旧版：清空后加一条）。
// 空 Factors 视为禁用。
// 这是为了兼容旧版本的单规则接口。
//
// English: injects a single scoring rule (back-compat: clears then adds one). Empty Factors disables.
func (f *FactorStrategy) SetRule(r Rule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(r.Factors) == 0 {
		f.rules = nil
		return
	}
	f.rules = []*ActiveRule{{ID: "fac_0", Name: "因子战法", CandID: 0, Rule: r}}
}

// SetRules 注入多规则（战法库）。
// 仅保留 enabled 的规则（Factors非空）；空列表禁用整个策略。
// 这是因子战法的主要配置接口，支持同时运行多个规则。
//
// English: injects multiple rules (strategy library). Only enabled rules are kept; empty disables.
func (f *FactorStrategy) SetRules(rules []*ActiveRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = nil
	for _, r := range rules {
		if r == nil || len(r.Factors) == 0 {
			continue
		}
		if r.BuyThreshold <= 0 {
			r.BuyThreshold = factorDefaultBuyThreshold
		}
		if r.ID == "" {
			r.ID = "fac_auto"
		}
		if r.Name == "" {
			r.Name = "因子战法"
		}
		f.rules = append(f.rules, r)
	}
}

// Enabled 返回是否启用（已注入至少一条有效规则）。
// 用于判断因子战法是否可以执行评分。
//
// English: reports whether the strategy is enabled (at least one valid rule was injected).
func (f *FactorStrategy) Enabled() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.rules) > 0
}

// RuleCount 返回已注入的规则数量。
// 用于监控和调试。
//
// English: returns the number of injected rules.
func (f *FactorStrategy) RuleCount() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.rules)
}

// Name 返回策略中文名。
// 用于日志输出和前端展示。
func (f *FactorStrategy) Name() string { return "因子战法" }

// Type 返回信号类型 SignalFactor。
// 用于信号分类和去重。
func (f *FactorStrategy) Type() strategy.SignalType { return strategy.SignalFactor }

// Stats 返回各规则的运行统计快照（效果监测用）。
// 包含各规则的信号数、命中/亏损计数与累计前向收益。
// 用于监控因子战法的实际效果。
//
// English: returns a snapshot of each rule's running stats (for effectiveness monitoring).
func (f *FactorStrategy) Stats() []ActiveRule {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]ActiveRule, 0, len(f.rules))
	for _, r := range f.rules {
		out = append(out, *r)
	}
	return out
}

// Evaluate 对单只股票评分（实现 Strategy 接口）。
// 对每条启用规则独立评分，取最高分（且过阈值的）规则作为本次结果；未过阈值取最高原始分。
//
// 参数：
//   - code: 股票代码
//   - data: 必须为 *strategy_engine.StockMarketData 类型
//
// 返回值：
//   - *Evaluation: 评分结果，包含总分、是否通过、信号级别等
//
// 仅用日K价量因子，输出 Evaluation{TotalScore, Pass, Level, Confidence}。
//
// English: scores one stock (Strategy interface); data is *strategy_engine.StockMarketData.
// Evaluates each enabled rule independently and returns the highest-scoring passing rule (or highest
// raw score if none pass). Only price-volume factors are used from daily bars.
func (f *FactorStrategy) Evaluate(code string, data interface{}) (*strategy.Evaluation, error) {
	f.mu.RLock()
	rules := make([]*ActiveRule, len(f.rules))
	copy(rules, f.rules)
	f.mu.RUnlock()
	if len(rules) == 0 {
		return &strategy.Evaluation{TotalScore: 0, Pass: false, Level: "nodata", Details: map[string]float64{}}, nil
	}
	md, ok := data.(*strategy_engine.StockMarketData)
	if !ok || md == nil || len(md.KLines) < strategy.ScoreMinBars {
		return &strategy.Evaluation{TotalScore: 0, Pass: false, Level: "nodata",
			Details: map[string]float64{}, Reasons: map[string]string{"factor": "K线不足30根"}}, nil
	}
	// §NEWS-GATE（R7）：md.D1（带符号 −40~+40，evalFor 统一注入）随序列装配为 D1Event 因子输入。
	series := seriesFromKLines(md.KLines, md.Fina, md.D1)

	// 逐条启用规则各自独立打分，只保留原始分最高的一条作为本次结果（没有规则达标时也返回
	// 最高分，由上层门槛决定放不放行）；最高分连同其规则存进 pending，
	// 供随后的 GenerateSignal 还原"这条信号出自哪条规则"。
	best := &pendingEval{}
	var bestScore = -1.0
	for _, r := range rules {
		eval := f.scoreRule(r, series)
		if eval.TotalScore > bestScore {
			bestScore = eval.TotalScore
			best = &pendingEval{rule: r, eval: eval}
		}
	}
	f.mu.Lock()
	f.pending[code] = best
	f.mu.Unlock()
	return best.eval, nil
}

// scoreRule 对单条规则打分。
// 这是因子评分的核心函数，计算每个因子的分位数，然后加权合成复合分。
//
// §B3 口径标注（owner 裁决 2026-09-26「保留三套但各自标注清楚」）：本函数是**口径 C「时序分位×权重」**
// ——实盘与回放（btreplay 经 ruleEvalAdapter 调同一 Evaluate）真正下单依据的口径：
// 价量因子取单股自身历史时序分位（与 research/scoring 的 ScoreValue 同定义、各一份实现），
// 财务因子取最新报告期值按绝对区间 clamp01 近似（无实时截面）。研究侧的预筛（口径 A，ic.CompositeICRange）
// 与候选超额证据（口径 B，discover.compositeScore）都不是这套算法——三套互不等价，总述见 scoring 包头。
// English: §B3 label — 口径 C (time-series percentile × weights), the one live/replay actually trades on;
// not equivalent to research 口径 A (cross-sectional z) / 口径 B (raw weighted sum then z).
func (f *FactorStrategy) scoreRule(r *ActiveRule, series *factorlib.StockSeries) *strategy.Evaluation {
	var total, used float64
	details := make(map[string]float64)
	for _, fid := range r.Factors {
		df, ok := factorlib.Get(fid)
		if !ok {
			continue
		}
		vals := df.Compute(series)
		if len(vals) == 0 {
			continue
		}
		// 财务类因子（质量/成长）用最新报告期数值直接归一化打分（横截面不可得，用绝对区间近似）；
		// 价量因子用时间序列分位。English: financial factors (quality/growth) are scored by the latest
		// value normalized to an absolute range (no live cross-section available); price-volume factors use
		// their time-series percentile.
		var pct float64
		if fid == "D1Event" {
			// §NEWS-GATE 2026-11-12（R7）：D1 事件带符号分特例——绝对带打分（事件分本身
			// 就是绝对量级，非时序分位）；负分/无事件**弃权**（利空的处置在信号层 news gate
			// 一票否决，因子层绝不把负值混入凸组合）。
			last := vals[len(vals)-1]
			if math.IsNaN(last) || last <= 0 {
				continue
			}
			pct = clamp01(last / 40)
		} else if factorlib.IsScalarFactor(fid) {
			// §REPLAY-INPUTS 2026-11-28（档 2）：市场级标量走**绝对带打分**，绝不进 percentile。
			// 位置是硬约束：必须在 D1Event 之后、isFinancialFactor 之前——
			// 门禁 §259 ③ 用 AST 抽本函数体比两个索引，挪位即红。
			// 为什么不能让标量腿落进下面的 percentile：指数涨 1.2% 是绝对尺度，
			// 折成"该序列自己 900 天里的分位"会在趋势市里天天读成高分（载体侧同取向，
			// rules_factor._scalar_score 也只在带内归一、从不排分位）。
			last := vals[len(vals)-1]
			pct = factorlib.ScalarScore(fid, last)
			if math.IsNaN(pct) {
				// 无带（未标定）或无读数 ⇒ 该因子弃权：不进 used、不进 total。
				// 折成 0 等于把"这条腿没数据"当成"这条腿给了最低分"，方向是反的。
				continue
			}
		} else if isFinancialFactor(df) {
			last := vals[len(vals)-1]
			if math.IsNaN(last) {
				continue
			}
			pct = finaScore(fid, last)
		} else {
			pct = percentile(vals)
		}
		if math.IsNaN(pct) {
			continue
		}
		dir := factorDefaultDirection
		if d, ok := r.Directions[fid]; ok {
			dir = float64(d)
		}
		w := factorDefaultWeight
		if wv, ok := r.Weights[fid]; ok {
			w = wv
		}
		contrib := w * dir * pct
		if dir < 0 {
			contrib = w * (1 - pct)
		}
		total += contrib
		used += w
		details[fid] = pct
	}
	if used <= 0 {
		return &strategy.Evaluation{TotalScore: 0, Pass: false, Level: "nodata",
			Details: details, Reasons: map[string]string{"factor": "无可用因子"}}
	}
	// 分值域 [50,100]（§B3 标注）：pct∈[0,1]，方向修正后每因子贡献为权重非负区间上的凸组合，
	// total/used∈[0,1]，(total/used+1)/2×100 恒 ≥50（现库权重均非负；若将来引入负权重此域会变宽）。
	// 后果之一：扫参门槛网格 40/45 两档对因子规则恒不过滤（哑火档），
	// 见 btreplay/sweep.go defaultPoolConfig 的 ScoreFrom 注释。
	score := (total/used + scoreDomainShift) / scoreDomainDivisor * scoreDomainFull
	if score < scoreDomainFloor {
		score = scoreDomainFloor
	}
	if score > scoreDomainFull {
		score = scoreDomainFull
	}
	threshold := r.BuyThreshold
	if threshold <= 0 {
		threshold = factorDefaultBuyThreshold
	}
	pass := score >= threshold
	level := "watch"
	if pass {
		level = "full_chain"
	}
	return &strategy.Evaluation{
		TotalScore: score, Pass: pass, Level: level,
		Confidence: score / scoreDomainFull,
		Details:    details,
		Reasons:    map[string]string{"factor": "因子复合分" + strconv.FormatFloat(score, 'f', 2, 64)},
	}
}

// GenerateSignal 把最高分规则评分转为交易信号（实现 Strategy 接口）。
// 信号以该规则的 Name 作为 StrategyName，使消息中心去重键按规则独立；Reason 附规则名。
// 这种设计确保了多规则同时实盘时信号去重不会冲突。
//
// English: converts the highest-scoring rule's evaluation into a trade signal. The signal is named by
// that rule (StrategyName) so message-center dedup keys stay distinct per rule; Reason includes the rule name.
func (f *FactorStrategy) GenerateSignal(code string, eval *strategy.Evaluation) (*strategy.Signal, error) {
	if eval == nil || !eval.Pass {
		return nil, nil
	}
	f.mu.Lock()
	pe := f.pending[code]
	delete(f.pending, code)
	f.mu.Unlock()
	ruleName := "因子战法"
	candID := int64(0)
	entryStyle := "unclassified"
	threshold := factorDefaultBuyThreshold
	if pe != nil && pe.rule != nil {
		ruleName = pe.rule.Name
		candID = pe.rule.CandID
		entryStyle = pe.rule.EntryStyle
		if pe.rule.BuyThreshold > 0 {
			threshold = pe.rule.BuyThreshold
		}
		// 效果监测：该规则触发信号数 +1
		pe.rule.SignalCount++
	}
	prio := strategy.P3
	if eval.Confidence >= 0.8 {
		prio = strategy.P1
	} else if eval.Confidence >= 0.6 {
		prio = strategy.P2
	}
	meta := map[string]float64{"strategy_id": float64(candID)}
	// §D1-D4 修复：因子战法此前 Meta 只带 strategy_id，前端 D1~D4 全 0。
	// 现把贡献最大的 4 个因子分写入 d1..d4（前端维度列展示因子强度）。
	// English: factor signals previously carried only strategy_id in Meta, so the frontend D1~D4 all
	// rendered 0. Now the top-4 factor scores are written to d1..d4 for the dimension columns.
	for i, fid := range topFactorIDs(eval.Details, 4) {
		if i < 4 {
			meta[[]string{"d1", "d2", "d3", "d4"}[i]] = eval.Details[fid]
		}
	}
	return &strategy.Signal{
		Code: code, Type: strategy.SignalFactor, Action: strategy.ActionBuy,
		Priority: prio, Confidence: eval.Confidence,
		StrategyName: ruleName,
		Meta:         meta,
		Score:        eval.TotalScore,
		Threshold:    threshold,
		EntryStyle:   entryStyle,
		Reason:       ruleName + "触发: " + strconv.FormatFloat(eval.TotalScore, 'f', 2, 64),
	}, nil
}

// topFactorIDs 返回 Details 中值最大的前 n 个因子 ID（值降序，跳过零/空）。
// English: returns the top-n factor IDs in Details by value (descending, skipping empty/zero).
func topFactorIDs(details map[string]float64, n int) []string {
	// kv 因子键值对（用于排序取 Top-N）。
	type kv struct {
		k string
		v float64
	}
	all := make([]kv, 0, len(details))
	for k, v := range details {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
	if len(all) > n {
		all = all[:n]
	}
	out := make([]string, 0, len(all))
	for _, e := range all {
		out = append(out, e.k)
	}
	return out
}

// RecordForwardReturn 记录某规则一条触发股的 5 日（Horizon）前向收益，用于效果监测。
// 在监控层（引擎/战法库）调用；正收益计入 Win，负计入 Loss，并累加 CumReturn。
// 这是因子战法效果监测的核心函数，用于评估规则的实际表现。
//
// English: records a rule's 5-day (Horizon) forward return for one triggered stock, for effect
// monitoring; positive returns count toward Win, negative toward Loss, and accumulate into CumReturn.
func (f *FactorStrategy) RecordForwardReturn(ruleID string, ret float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rules {
		if r.ID == ruleID {
			// 正收益计 Win、负收益计 Loss，并累加累计收益供效果监控
			if ret > 0 {
				r.Win++
			} else if ret < 0 {
				r.Loss++
			}
			r.CumReturn += ret
			return
		}
	}
}

// ResetStats 重置全部规则的运行统计。
// 用于定期清零统计，重新开始效果监测。
//
// English: resets all rules' running stats.
func (f *FactorStrategy) ResetStats() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rules {
		r.SignalCount, r.Win, r.Loss, r.CumReturn = 0, 0, 0, 0
	}
}

// seriesFromKLines 从日K + 财务指标构造 factorlib.StockSeries。
// 价量字段来自日K；财务字段（ROE/净利同比/毛利/净利/负债率/EPS）来自 md.Fina（最新报告期，缺失 0）。
// 使财务类因子（ROE 质量 / YoyNetProfit 成长 / SUE 等）在实盘打分时也有值。
// 这个函数是因子评分的数据准备函数，将原始数据转换为因子库需要的格式。
//
// English: builds a factorlib.StockSeries from daily bars + financials. Price/volume fields come from
// daily bars; financial fields (ROE/YoyNetProfit/margins/debt/EPS) come from md.Fina (latest report, 0
// when missing), so financial factors (ROE quality / YoyNetProfit growth / SUE etc.) score live too.
func seriesFromKLines(kl []data.KLine, fina *strategy_engine.FinancialData, d1 float64) *factorlib.StockSeries {
	n := len(kl)
	s := &factorlib.StockSeries{Dates: make([]string, n)}
	s.Open, s.High, s.Low, s.CloseHfq = make([]float64, n), make([]float64, n), make([]float64, n), make([]float64, n)
	s.CloseRaw = make([]float64, n)
	s.Vol, s.Amount = make([]float64, n), make([]float64, n)
	// §SURVEY 实盘日K序列没有估值/换手字段：这些切片必须**按 NaN 分配**而非留 nil——
	// 估值类因子（epTTM/bp…）按下标遍历 s.PeTTM[i]，nil 切片直接 index out of range
	// （战法库任一规则引用估值因子即打崩打分/回放链路，2026-09-23 排摸测试实踩）。
	// NaN 与 research.Assemble 的缺失语义一致：因子值全 NaN → scoreRule 自动跳过该成分。
	// English: valuation/turnover slices must exist as NaN-filled, not nil — value factors index
	// them per bar (nil ⇒ panic), and NaN matches the research Assemble missing-data semantics.
	s.Turnover = nanSlice(n)
	s.PeTTM, s.Pb, s.PsTTM, s.PcfTTM, s.DvTTM = nanSlice(n), nanSlice(n), nanSlice(n), nanSlice(n), nanSlice(n)
	s.TotalShare = nanSlice(n)
	// 财务字段为最新报告期常量（时间序列上逐日同值；缺失记 NaN 让因子返回 NaN 不参与复合分）
	var roe, yoyNP, gp, np, debt, eps []float64
	if fina != nil {
		// §TQ-PIT-VERSION（2026-12-30）：版本化装配只有 mask 对应位有效才装值，
		// 缺字段保持 nil/NaN 语义，不把 SQL NULL 的 0 当真实财务 0；旧非版本化路径不变。
		valid := func(bit uint64) bool { return !fina.PITVersioned || fina.ValidMask&bit != 0 }
		if valid(store.FinaMaskROE) {
			roe = constant(n, fina.Roe)
		}
		if valid(store.FinaMaskYoyNetProfit) {
			yoyNP = constant(n, fina.YoyNetProfit)
		}
		if valid(store.FinaMaskGrossMargin) {
			gp = constant(n, fina.GrossMargin)
		}
		if valid(store.FinaMaskNetMargin) {
			np = constant(n, fina.NetMargin)
		}
		if valid(store.FinaMaskDebtToAssets) {
			debt = constant(n, fina.DebtToAssets)
		}
		if valid(store.FinaMaskEPS) {
			eps = constant(n, fina.Eps)
		}
	}
	s.Roe = roe
	s.YoyNetProfit = yoyNP
	s.SingleQuarterNIYoy = yoyNP // 实盘无单季同比，用净利同比近似（SUE 降级）
	s.GrossMargin = gp
	s.NetMargin = np
	s.DebtToAssets = debt
	s.Eps = eps
	// §NEWS-GATE（R7）：D1 事件带符号分单日常量列；0（无事件/未评）一律 NaN（弃权语义，
	// 与「无事件≠0 分有效输入」的 D1 口径一致，负分拦截职责在信号层 news gate）。
	if d1 != 0 {
		s.D1 = constant(n, d1)
	} else {
		s.D1 = nanSlice(n)
	}
	for i, k := range kl {
		s.Dates[i] = k.Date.Format("20060102")
		s.Open[i], s.High[i], s.Low[i], s.CloseHfq[i] = k.Open, k.High, k.Low, k.Close
		s.CloseRaw[i] = k.Close
		s.Vol[i], s.Amount[i] = k.Volume, k.Amount
	}
	return s
}

// constant 返回长度为 n、值均为 v 的切片（财务字段时间序列常量）。
// 用于将财务指标扩展为与日K线等长的时间序列。
//
// English: returns a length-n slice filled with v (a constant financial series).
func constant(n int, v float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// nanSlice 长度 n 的全 NaN 切片（缺失语义，见 seriesFromKLines 注释的防崩说明）。
// English: an all-NaN length-n slice (missing-data semantics, see seriesFromKLines).
func nanSlice(n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}
	return out
}

// percentile 返回序列末值在整体序列中的分位（0~1）；序列过短/无有效值返回 NaN。
// 用于把因子当前值映射为"相对自身历史"的相对强弱。
// 这是因子评分的核心函数，实现了时序相对强弱的计算。
//
// English: returns the percentile rank (0~1) of the last value within the series; NaN when too short
// or no valid values. Maps a factor's current value to its relative strength vs its own history.
func percentile(vals []float64) float64 {
	if len(vals) < percentileMinSamples {
		return math.NaN()
	}
	last := vals[len(vals)-1]
	if math.IsNaN(last) {
		return math.NaN()
	}
	var valid []float64
	for _, v := range vals[:len(vals)-1] {
		if !math.IsNaN(v) {
			valid = append(valid, v)
		}
	}
	if len(valid) == 0 {
		return math.NaN()
	}
	sort.Float64s(valid)
	// 末值在历史中的秩（比它小的比例）
	below := 0
	for _, v := range valid {
		if v < last {
			below++
		}
	}
	return float64(below) / float64(len(valid))
}

// isFinancialFactor 判断某因子是否为财务类（质量/成长/估值）。
// 这类因子在实盘用最新值直接打分，因为没有横截面排名数据。
//
// English: reports whether a factor is financial (quality/growth/value), scored live by its latest value.
func isFinancialFactor(df factorlib.Def) bool {
	switch df.Cat {
	case factorlib.CatQuality, factorlib.CatGrowth, factorlib.CatValue:
		return true
	}
	return false
}

// finaScore 把财务类因子最新值归一化到 0~1（绝对区间近似，缺横截面排名）。
// 越高分代表该指标越"强"：
//   - ROE/净利同比/毛利/净利：越高越好
//   - 负债率：越低越好
//
// 这是财务因子评分的辅助函数，将绝对值转换为相对强弱。
//
// English: normalizes a financial factor's latest value to 0~1 (absolute-range approximation, no live
// cross-section). Higher = stronger (high ROE/YoyNetProfit/margins good; low debt good).
func finaScore(fid string, v float64) float64 {
	if math.IsNaN(v) {
		return math.NaN()
	}
	// 判据读的是包级表 finaBands（与只读导出同一份）；未登记的因子按原 default 分支
	// 直接 clamp01(v)，也就是除以 finaDefaultScale。
	band, ok := finaBands[fid]
	if !ok {
		band = finaBand{Scale: finaDefaultScale}
	}
	if band.Offset != 0 {
		v = band.Offset - v // 越低越好那一档（负债率）
	}
	return clamp01(v / band.Scale)
}

// clamp01 把值截断到 [0,1]。
// 辅助函数，确保评分在有效范围内。
//
// English: clamps a value into [0,1].
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
