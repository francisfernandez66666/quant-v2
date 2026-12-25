// agent_momentum.go：自 agent.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package combat_agent

import (
	"quant-trading-v2/internal/cntime"
	"strings"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// 返回量价/MACD/走势三者的权重配置，供 MomentumScore 使用。
// 返回值：
//   - 动量分权重配置，包含量价权重、MACD权重、走势权重等
func (a *Agent) momentumWeights() config.MomentumConfig {
	a.mu.RLock()
	cfg := a.strategyCfg
	a.mu.RUnlock()
	// 配置缺失时回退默认权重：量价40 + MACD30 + 走势30
	if cfg == nil {
		return config.MomentumConfig{VolumePriceWeight: 40, MACDWeight: 30, TrendWeight: 30, SignalThreshold: 60}
	}
	return cfg.Momentum
}

// momentumSignalThreshold 读取动量分触发信号的阈值（默认 60）。
// 当动量分达到该阈值时，会产生动量信号（watch 或 buy）。
// 返回值：
//   - 动量分触发阈值
func (a *Agent) momentumSignalThreshold() float64 {
	w := a.momentumWeights()
	if w.SignalThreshold <= 0 {
		return 60
	}
	return w.SignalThreshold
}

// momentumBuySignalThreshold 读取动量买入阈值（默认 75，且不低于 watch 阈值）。
// 当动量分达到该阈值时，会产生 buy 级信号进入模拟盘动量池自动撮合。
// 返回值：
//   - 动量买入阈值
func (a *Agent) momentumBuySignalThreshold() float64 {
	w := a.momentumWeights()
	if w.BuySignalThreshold <= 0 {
		return 75
	}
	if w.BuySignalThreshold < a.momentumSignalThreshold() {
		return a.momentumSignalThreshold()
	}
	return w.BuySignalThreshold
}

// momentumGateEnabled 读取动量分"提升才提醒"门槛开关（默认开）。
// 开关经前端 Settings 动量分组切换，随策略配置热更新即时生效。
// 返回值：
//   - true: 启用动量提升门槛
//   - false: 禁用动量提升门槛
func (a *Agent) momentumGateEnabled() bool {
	w := a.momentumWeights()
	return w.MomentumGateEnabled
}

// momentumStandaloneEnabled 动量是否允许单独出买点（新键，默认 false=只做排序/加分）。
func (a *Agent) momentumStandaloneEnabled() bool {
	w := a.momentumWeights()
	return w.MomentumStandaloneEnabled
}

// momentumRegimeOK regime 闸（momentum_regime_gate，默认 false=旧行为）：
// 打开时指数收盘在 MA20 上方或情绪非衰退才允许动量补信号。
func (a *Agent) momentumRegimeOK(md *strategy_engine.StockMarketData) bool {
	w := a.momentumWeights()
	if !w.MomentumRegimeGate {
		return true
	}
	if md != nil && len(md.KLines) >= 20 {
		closes := make([]float64, len(md.KLines))
		for i, k := range md.KLines {
			closes[i] = k.Close
		}
		ma20 := 0.0
		for _, c := range closes[len(closes)-20:] {
			ma20 += c
		}
		ma20 /= 20
		if ma20 > 0 && closes[len(closes)-1] < ma20 {
			return false
		}
	}
	return true
}

// momentumDeltaTol 读取动量分回落容忍差（默认 5）。
// 当动量分回落幅度小于该值时，仍视为"未明显回落"，允许信号产生。
// 返回值：
//   - 动量分回落容忍差
func (a *Agent) momentumDeltaTol() float64 {
	w := a.momentumWeights()
	if w.MomentumDeltaTol <= 0 {
		return 5
	}
	return w.MomentumDeltaTol
}

// doubleBumpConfig 读取双响炮配置（nil 防护，回退零值结构）。
// 返回值：
//   - 双响炮战法配置
func (a *Agent) doubleBumpConfig() config.DoubleBumpConfig {
	a.mu.RLock()
	cfg := a.strategyCfg
	a.mu.RUnlock()
	if cfg == nil {
		return config.DoubleBumpConfig{}
	}
	return cfg.DoubleBump
}

// applyD1Boost 对非 N 战法评分做 D1 软加成（C1）：当 D1 分 ≥ BoostThreshold 时，
// 总分 ×(1+BoostWeight×D1/40)（封顶 100），并按各战法自身门槛重判 pass/level，
// 让强事件股（如高确定性研报）跨越买入阈值。原始总分写入 Details["d1_raw"]，
// 加成量写入 Details["d1_boost"]（前端可见，透明可追溯）。N 形战法有独立 D1 硬闸，不叠加。
//
// §W5-v3 标注化改造（owner 口径：LLM 不参与非 N 战法信号产生）：
// 只把"D1 参考分/旧公式理论加成值"写入 Details 供前端展示，绝不修改 TotalScore/Pass/Level——
// 信号的观察与买入级别完全由原始量价分数决定。函数名保留以减少调用方改动。
//
// 参数：
//   - t: 策略类型
//   - eval: 策略评分结果，将被原地修改
//   - d1: D1 评分结果
func (a *Agent) applyD1Boost(t strategy.SignalType, eval *strategy.Evaluation, d1 *D1Score) {
	a.mu.RLock()
	cfg := a.d1Boost
	a.mu.RUnlock()
	if d1 == nil || d1.Score < 0 { // §NEWS-GATE：负分（明确利空）不做加成，只留参考
		return
	}
	if eval.Details == nil {
		eval.Details = make(map[string]float64)
	}
	eval.Details["d1_ref"] = d1.Score // 参考分（展示层）
	if cfg.BoostWeight > 0 && d1.Score >= cfg.BoostThreshold {
		ref := eval.TotalScore * (cfg.BoostWeight * d1.Score / 40) * 100 // 旧公式理论增量（百分点），仅供对照
		if ref > 0 {
			eval.Details["d1_ref_boost"] = ref
		}
	}
	_ = t
}

// d1BoostTiers 返回非 N 战法的级别重判函数，门槛与 strategies/* 评分实现保持一致：
//   - dragon / double_bump：≥60 full_chain(买入)，≥50 brief(观察)
//   - dragon_return：≥85 accelerate，≥75 main，≥60 first
//
// 参数：
//   - t: 策略类型
//
// 返回值：
//   - levelFn: 级别重判函数，接收评分返回（级别，是否通过）
//   - ok: 是否支持该策略类型的级别重判
func d1BoostTiers(t strategy.SignalType) (func(score float64) (string, bool), bool) {
	switch t {
	case strategy.SignalDragon, strategy.SignalDoubleBump:
		return func(s float64) (string, bool) {
			if s >= 60 {
				return "full_chain", true
			}
			if s >= 50 {
				return "brief", true
			}
			return "", false
		}, true
	case strategy.SignalDragonReturn:
		return func(s float64) (string, bool) {
			if s >= 85 {
				return "accelerate", true
			}
			if s >= 75 {
				return "main", true
			}
			if s >= 60 {
				return "first", true
			}
			return "", false
		}, true
	}
	return nil, false
}

// mdEmpty 判断行情快照是否为空（nil 或缺现价）。
// 参数：
//   - md: 行情数据快照
//
// 返回值：
//   - true: 行情数据无效
//   - false: 行情数据有效
func mdEmpty(md *strategy_engine.StockMarketData) bool {
	return md == nil || md.Price <= 0
}

// momentumPrevious 读取该股上一轮动量分（跨交易日隔离出重置）。
// 返回（上一轮动量分, 是否已有记录）。
// 参数：
//   - code: 股票代码
//
// 返回值：
//   - 上一轮动量分
//   - 是否已有记录
func (a *Agent) momentumPrevious(code string) (float64, bool) {
	a.momentumPrevMu.Lock()
	defer a.momentumPrevMu.Unlock()
	day := data.TradingDayDate(cntime.Now())
	if a.momentumPrevDay != day {
		// 跨交易日：重置历史，避免把上一交易日的动量带到今天
		// English: new trading day resets history so yesterday's momentum isn't carried into today.
		a.momentumPrev = make(map[string]float64)
		a.momentumPrevDay = day
		return 0, false
	}
	v, ok := a.momentumPrev[code]
	return v, ok
}

// momentumRecord 记录该股本轮动量分（供下一轮提升门槛比较）。
// 参数：
//   - code: 股票代码
//   - score: 本轮动量分
func (a *Agent) momentumRecord(code string, score float64) {
	a.momentumPrevMu.Lock()
	defer a.momentumPrevMu.Unlock()
	day := data.TradingDayDate(cntime.Now())
	if a.momentumPrevDay != day {
		a.momentumPrev = make(map[string]float64)
		a.momentumPrevDay = day
	}
	a.momentumPrev[code] = score
}

// momentumImproved 判断动量分相对上一轮是否"提升/未明显回落"。
// 当前 ≥ 上一轮 − 容忍差 时视为未明显回落。
//
// 参数：
//   - code: 股票代码
//   - cur: 当前动量分
//   - valid: 动量数据是否有效
//
// 返回值：
//   - true: 动量分提升或未明显回落（或无上一轮记录）
//   - false: 动量分明显回落
func (a *Agent) momentumImproved(code string, cur float64, valid bool) bool {
	// 动量数据无效（竞价/盘前 Volume=0 等）→ 跳过门槛放行
	// English: invalid momentum data (auction/pre-open Volume=0) -> skip the gate and let it through.
	if !valid {
		return true
	}
	prev, has := a.momentumPrevious(code)
	if !has {
		// 无上一轮记录（本轮为该股首轮评分）→ 视为起点，放行
		// English: no prior record (first round for this code this session) -> treated as a baseline, pass.
		return true
	}
	return cur >= prev-a.momentumDeltaTol()
}

// strategyDataInsufficient 判断某战法类型的输入数据是否不足。
// 不足时得分 0 不代表真实 0 分，而是数据缺失导致的降级。
//
// 参数：
//   - t: 策略类型
//   - md: 行情数据快照
//
// 返回值：
//   - true: 数据不足，评分降级为 0
//   - false: 数据充足，评分真实
func strategyDataInsufficient(t strategy.SignalType, md *strategy_engine.StockMarketData) bool {
	if md == nil {
		return true
	}
	switch t {
	case strategy.SignalDragon:
		// 龙头需要实时价 + 至少 5 根日K（RS 趋势）
		return md.Price <= 0 || len(md.KLines) < 5
	case strategy.SignalDoubleBump:
		// 双响炮需要至少 20 根日K（均线与量能）
		return len(md.KLines) < 20
	case strategy.SignalDragonReturn:
		// 龙回头需要至少 30 根日K（主升段/回调）
		return len(md.KLines) < 30
	case strategy.SignalNShape:
		// N 形需要实时价 + 日K + 分钟K(MACD)
		return md.Price <= 0 || len(md.KLines) < 2 || len(md.MinuteKLine) < 2
	default:
		return false
	}
}

// IsSTStock 判断个股是否为风险警示/退市整理股票（ST / *ST / S*ST / SST / 退 开头）。
// 用于战法信号层屏蔽：此类股票不产生交易/提醒信号。
//
// 参数：
//   - name: 股票名称
//
// 返回值：
//   - true: 是 ST/退市股票
//   - false: 不是 ST/退市股票
func IsSTStock(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	// 统一大写比对，覆盖 *ST / S*ST / SST / ST 与 "退市" 前缀
	// compare upper-cased to cover *ST / S*ST / SST / ST and the "退市" prefix
	u := strings.ToUpper(n)
	for _, p := range []string{"*ST", "S*ST", "SST", "ST", "退"} {
		if strings.HasPrefix(u, p) {
			// 前缀后必须紧跟汉字（A股 ST 命名规范），避免误伤英文含 ST 字母的名称
			// the char right after the prefix must be a CJK char (A-share ST naming rule),
			// so English names merely containing the letters "ST" are not blocked
			rest := []rune(n[len(p):])
			return len(rest) == 0 || isCJK(rest[0])
		}
	}
	return false
}

// isCJK 判断 rune 是否中文字符（基本区 \u4e00-\u9fff 起始范围，含扩展容纳常用名）。
// 参数：
//   - r: 待判断的 rune
//
// 返回值：
//   - true: 是中文字符
//   - false: 不是中文字符
func isCJK(r rune) bool {
	return r >= 0x4e00 && r <= 0x9fff
}

// momentumDataValid 判断动量分所需数据是否完整。
// 量价 + 走势 + MACD 任一缺失即视为不完整。
//
// 参数：
//   - md: 行情数据快照
//
// 返回值：
//   - true: 动量数据完整
//   - false: 动量数据不完整
func momentumDataValid(md *strategy_engine.StockMarketData) bool {
	if md == nil || md.Quote == nil {
		return false
	}
	q := md.Quote
	if q.Price <= 0 || q.Volume <= 0 || len(md.KLines) < 5 {
		return false
	}
	// 分钟 MACD 需有有效数据
	m := md.MinuteMACD
	return !(m.DIF == 0 && m.DEA == 0 && m.Bar == 0)
}

// markDataGap 记录某战法因数据不足而降级的数据缺口，供前端区分真实 0 分与无数据。
// 参数：
//   - sc: 股票评分结果，将被原地修改
//   - t: 策略类型
//   - md: 行情数据快照
func markDataGap(sc *StockScores, t strategy.SignalType, md *strategy_engine.StockMarketData) {
	if sc.DataGaps == nil {
		sc.DataGaps = make(map[string]bool)
	}
	sc.DataGaps[string(t)] = true
}
