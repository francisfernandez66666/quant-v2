// 文件：scoring_test.go
// 包名：combat_agent
// 所属模块：「对抗式/量化交易决策 agent（买卖信号、风控）」
// 模块职责：本文件属于 对抗式/量化交易决策 agent（买卖信号、风控），负责该模块下的具体实现；
//           下文各函数/类型/方法均附有中文说明（用途、参数、返回值、副作用）。
// 说明：本文件仅补充注释，未改动任何原有代码逻辑。

package combat_agent

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategies/n_shape"
	"quant-trading-v2/internal/strategy"
	"quant-trading-v2/internal/strategy_engine"
)

// mkKLines 根据收盘价序列构造测试用日K线。
// 开/高/低价在收盘价基础上做固定偏移，成交量随索引递增模拟温和放量。
// English: mkKLines builds test daily K-lines from a close-price series; open/high/low are fixed offsets from the close and volume grows with the index to simulate mild accumulation.
func mkKLines(closes []float64) []data.KLine {
	out := make([]data.KLine, len(closes))
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.Local)
	for i, c := range closes {
		out[i] = data.KLine{
			Date:   base.AddDate(0, 0, i),
			Open:   c - 0.2,
			High:   c + 0.5,
			Low:    c - 0.5,
			Close:  c,
			Volume: 100000 + float64(i)*1000,
		}
	}
	return out
}

// mkBullMarketData 构造一段强多头行情：收盘价持续上行 + 放量 + MACD 水上金叉红柱。
// 用于动量分/N形打分等需要"强势"特征的测试用例。
// English: mkBullMarketData builds a strongly bullish market: steadily rising closes + volume + MACD golden cross above zero with red bars; used by tests needing "strength" traits such as momentum/N-shape scoring.
func mkBullMarketData() *strategy_engine.StockMarketData {
	closes := make([]float64, 40)
	for i := range closes {
		closes[i] = 10 + float64(i)*0.3 // 持续上行
	}
	kl := mkKLines(closes)
	// 分钟K线也持续上行 → 分钟MACD 多头
	// English: Minute K-lines also rise steadily → bullish minute MACD.
	minCloses := make([]float64, 48)
	for i := range minCloses {
		// 加速上行而非严格线性：线性序列的 DIF-DEA 数学上≈0，浮点噪声会让 Bar>0 的平台相关。
		minCloses[i] = 10 + float64(i)*0.02 + float64(i*i)*0.0005
	}
	mkl := mkKLines(minCloses)
	return &strategy_engine.StockMarketData{
		Code:       "600000",
		Name:       "测试",
		Price:      10 + 39*0.3,
		ChangePct:  2.5,
		Quote:      &data.StockInfo{Price: 10 + 39*0.3, Volume: 3_000_000},
		KLines:     kl,
		MinuteMACD: data.CalcMACD(mkl),
	}
}

// TestMomentumScore 验证动量分核心行为：
// 强多头应得高分且不超过上限；空数据得 0 分；权重全 0 回退默认；结果取整。
// English: TestMomentumScore verifies core momentum-score behavior: a strong bull gets a high score within the cap; empty data scores 0; all-zero weights fall back to defaults; the result is rounded.
func TestMomentumScore(t *testing.T) {
	md := mkBullMarketData()
	s := MomentumScore(md, config.MomentumConfig{VolumePriceWeight: 40, MACDWeight: 30, TrendWeight: 30})
	if s < 70 {
		t.Fatalf("强多头动量分应>=70, got %.0f", s)
	}
	if s > 100 {
		t.Fatalf("动量分超上限: %.0f", s)
	}
	// 无量无趋势 → 低分
	// English: No volume and no trend → low score.
	flat := &strategy_engine.StockMarketData{Code: "000001", Price: 10}
	if MomentumScore(flat, config.MomentumConfig{}) != 0 {
		t.Fatalf("空数据动量分应为0")
	}
	// 权重全 0 → 回退默认 40/30/30，正常出分
	// English: All-zero weights → fall back to defaults 40/30/30 and score normally.
	if MomentumScore(md, config.MomentumConfig{}) != MomentumScore(md, config.MomentumConfig{VolumePriceWeight: 40, MACDWeight: 30, TrendWeight: 30}) {
		t.Fatalf("权重全0应回退默认")
	}
	// 分数应为整数
	// English: The score should be an integer.
	if math.Round(s) != s {
		t.Fatalf("动量分应为整数, got %v", s)
	}
}

// TestNShapeScoreAlwaysReturns 验证 N 形输入构造的健壮性：
// 强多头行情下 WaveA/IntradayB/Ctx 均应非空且含关键字段，供打分不 panic。
// English: TestNShapeScoreAlwaysReturns verifies robustness of N-shape input construction: under a strong bull, WaveA/IntradayB/Ctx must all be non-nil with key fields so scoring does not panic.
func TestNShapeScoreAlwaysReturns(t *testing.T) {
	md := mkBullMarketData()
	wa := buildWaveA(md, nil)
	if wa == nil || wa.AClose <= 0 {
		t.Fatalf("WaveA 应包含昨日收盘: %+v", wa)
	}
	ib := buildIntradayB(md)
	if ib == nil || ib.CurPrice <= 0 {
		t.Fatalf("IntradayB 应有当前价: %+v", ib)
	}
	ctx := buildCtx(md, "", nil, "", 0)
	if ctx == nil {
		t.Fatalf("Ctx 不应为 nil")
	}
}

// TestBuildIntradayBEmptyKLines 回归验证（UAT 2026-09-01 抓到）：
// 空 KLines 时 buildIntradayB 不得 panic（曾因 `kl[:len(kl)-1]` 在 len=0 时越界崩溃整进程，
// 症状 panic: slice bounds out of range [:-1]）。
// English: TestBuildIntradayBEmptyKLines is a UAT regression test (2026-09-01): buildIntradayB must not
// panic on an empty KLines list — the unguarded `kl[:len(kl)-1]` slice previously crashed the process
// with "panic: slice bounds out of range [:-1]".
func TestBuildIntradayBEmptyKLines(t *testing.T) {
	md := &strategy_engine.StockMarketData{Code: "600000", Price: 10, KLines: nil}
	ib := buildIntradayB(md)
	if ib == nil {
		t.Fatal("buildIntradayB 应返回非 nil 结构")
	}
	if ib.AvgDailyVol != 0 {
		t.Fatalf("空K线时日均量应为 0, got %v", ib.AvgDailyVol)
	}
}

// TestEvalForNShape 验证 8a/8b 的 N 形打分路径：nil matcher 不 panic，且恒返回总分。
// 覆盖 adapter.go evalFor 中 N 形策略分支的完整数据适配链路。
// English: TestEvalForNShape verifies the 8a/8b N-shape scoring path: a nil matcher does not panic and a total score is always returned; covers the full data-adaptation chain of the N-shape branch in adapter.go evalFor.
func TestEvalForNShape(t *testing.T) {
	cfg := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	ns := n_shape.New(cfg, nil)
	eval, err := evalFor(StrategyRunner{Type: "n_shape", Strategy: ns}, "600000", mkBullMarketData(), nil, "", nil, "", 0)
	if err != nil {
		t.Fatalf("evalFor nshape err: %v", err)
	}
	if eval == nil {
		t.Fatalf("evalFor nshape 返回 nil")
	}
	_ = eval.TotalScore
}

// TestBuildCtxD1Propagation 验证 D1 带符号评分透传：buildCtx 收到非零 D1Score 时
// 应写入 ctx.LLMD1Score（§NEWS-GATE 2026-11-12 带符号制 −40~+40，Blocked 标记已废除）。
// English: TestBuildCtxD1Propagation verifies signed D1 score propagation: buildCtx must write
// ctx.LLMD1Score (signed −40~+40 per §NEWS-GATE 2026-11-12; the Blocked flag is gone).
func TestBuildCtxD1Propagation(t *testing.T) {
	md := mkBullMarketData()
	// 1) 无 D1 → LLMD1Score 保持 0（缺省路径）
	// English: 1) No D1 → LLMD1Score stays 0 (default path).
	ctx := buildCtx(md, "", nil, "", 0)
	if ctx.LLMD1Score != 0 {
		t.Fatalf("无D1时 LLMD1Score 应为零, got %.2f", ctx.LLMD1Score)
	}
	// 2) 有正向 D1 → LLMD1Score 透传（带符号制正值）
	// English: 2) Positive D1 → LLMD1Score is passed through (signed positive).
	ctx = buildCtx(md, "", &D1Score{Code: "600000", Score: 20}, "利好事件", 0)
	if ctx.LLMD1Score != 20 {
		t.Fatalf("D1=20 应透传, got %.2f", ctx.LLMD1Score)
	}
	if ctx.EventDesc != "利好事件" {
		t.Fatalf("EventDesc 未透传: %q", ctx.EventDesc)
	}
	// 3) 负分 D1（明确利空）→ 负值透传（买入硬闸据此拦截）
	// English: 3) Negative D1 (explicit bearish) → negative passes through for the buy-side gate.
	ctx = buildCtx(md, "", &D1Score{Code: "600000", Score: -40}, "", 0)
	if ctx.LLMD1Score != -40 {
		t.Fatalf("D1=-40 应透传, got %.2f", ctx.LLMD1Score)
	}
	// 4) PE 透传（D3 超跌评分用）
	// English: 4) PE is passed through (used by D3 oversold scoring).
	ctx = buildCtx(md, "", nil, "", 15.5)
	if ctx.StockPE != 15.5 {
		t.Fatalf("StockPE 未透传: %.2f", ctx.StockPE)
	}
}

// failStrategy 恒不通过的战法桩（用于隔离测试动量信号的补发逻辑）。
// English: failStrategy is a strategy stub that always fails (used to isolate the momentum signal re-emission logic under test).
type failStrategy struct{}

// Name 返回战法名称（恒为"失败战法"）。
// English: Name returns the strategy name (always "失败战法"/failing strategy).
func (failStrategy) Name() string { return "失败战法" }

// Type 返回战法类型（恒为 N 形，便于走通用评分路径）。
// English: Type returns the strategy type (always N-shape, to take the generic scoring path).
func (failStrategy) Type() strategy.SignalType { return strategy.SignalNShape }

// Evaluate 恒返回未通过（Pass=false）且总分为 0 的评估，用于隔离测试动量信号的补发逻辑。
// English: Evaluate always returns a failing evaluation (Pass=false) with a total score of 0, used to isolate the momentum signal re-emission logic under test.
func (failStrategy) Evaluate(string, interface{}) (*strategy.Evaluation, error) {
	return &strategy.Evaluation{Pass: false, TotalScore: 0}, nil
}

// GenerateSignal 恒不产出信号，确保测试只关注动量补发信号。
// English: GenerateSignal always produces no signal, ensuring tests only focus on the re-emitted momentum signal.
func (failStrategy) GenerateSignal(string, *strategy.Evaluation) (*strategy.Signal, error) {
	return nil, nil
}

// TestScorePoolMomentumSignal 验证 Q2：四战法均不通过但动量分达阈值时，ScorePool 补发动量信号。
// §动量入模拟盘：≥ 买入阈值(默认75) → buy（带 StrategyType=momentum 归动量池）；
// 观察阈值 ≤ 分 < 买入阈值 → watch。
// §20260917 严格开关：动量信号受 rules.strategy.momentum.enabled 显式门控，测试须显式开启。
// English: verifies Q2 — buy at/above the buy threshold (StrategyType=momentum, routed to the paper
// momentum pool), watch between thresholds. Trading admission lives in the signal controller now
// (§SIGNAL_CONTROLLER), so the agent must always produce these signals like any other strategy.
func TestScorePoolMomentumSignal(t *testing.T) {
	mc := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	mc.Momentum.SignalThreshold = 60
	mc.Momentum.BuySignalThreshold = 75
	// 2026-12-16 §4.5：动量默认只做排序加分，旧"补信号"用例显式打开 standalone 保持覆盖
	mc.Momentum.MomentumStandaloneEnabled = true
	a := New(mc)
	a.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})

	md := mkBullMarketData()
	// 强多头动量分应>=70，超过阈值 60
	// English: The strong-bull momentum score should be >=70, above the threshold of 60.
	if MomentumScore(md, mc.Momentum) < 60 {
		t.Fatalf("测试数据动量分不足60, 无法触发信号")
	}
	scores, sigs := a.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": md}, nil, "")

	sc, ok := scores["600000"]
	if !ok {
		t.Fatalf("缺少打分结果")
	}
	if !sc.MomentumValid {
		t.Fatalf("强多头数据应判为动量数据完整")
	}
	// 动量分 ≥75 → buy 级信号，携带 StrategyType=momentum（模拟盘归动量池）
	// English: score >=75 → buy signal carrying StrategyType=momentum.
	if len(sigs) != 1 || sigs[0].Strategy != "动量" || sigs[0].Action != "buy" {
		t.Fatalf("动量%d≥买入阈值75应发buy信号, got %+v", int(sc.MomentumScore), sigs)
	}
	if sigs[0].StrategyType != "momentum" {
		t.Fatalf("动量buy信号应携带 StrategyType=momentum, got %q", sigs[0].StrategyType)
	}

	// 买入阈值抬到分数之上 → 回落为 watch 档
	// English: raising the buy threshold above the score downgrades to the watch tier.
	mc2 := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	mc2.Momentum.SignalThreshold = 60
	mc2.Momentum.BuySignalThreshold = 99
	mc2.Momentum.MomentumStandaloneEnabled = true
	a2 := New(mc2)
	a2.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})
	_, sigsWatch := a2.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": md}, nil, "")
	if len(sigsWatch) != 1 || sigsWatch[0].Action != "watch" {
		t.Fatalf("低于买入阈值应回落watch, got %+v", sigsWatch)
	}
}

// TestScorePoolMomentumNoTradePreOpen 验证竞价/盘前（今日成交量为 0）即使历史数据强势也不发动量 watch。
// 场景：强多头 MACD+走势（动量分仍会≥60）但 Quote.Volume=0，MomentumValid 应为 false，信号被抑制。
// English: TestScorePoolMomentumNoTradePreOpen verifies that during auction/pre-open (today's volume is 0) no momentum watch is emitted even with strong historical data. Scenario: strong-bull MACD+trend (momentum score still >=60) but Quote.Volume=0, so MomentumValid must be false and the signal is suppressed.
func TestScorePoolMomentumNoTradePreOpen(t *testing.T) {
	mc := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	mc.Momentum.SignalThreshold = 60
	a := New(mc)
	a.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})

	md := mkBullMarketData()
	// 模拟竞价阶段：未成交，今日成交量=0（价格/均线/MACD 仍沿用存量数据）
	// English: Simulate the auction phase: no fills, today's volume=0 (price/MA/MACD still reuse stored data).
	md.Quote.Volume = 0
	if MomentumScore(md, mc.Momentum) < 60 {
		t.Fatalf("存量数据强势时动量分仍应>=60(验证场景前提)")
	}
	scores, sigs := a.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": md}, nil, "")

	sc, ok := scores["600000"]
	if !ok {
		t.Fatalf("缺少打分结果")
	}
	if sc.MomentumValid {
		t.Fatal("成交量为0应判为动量数据不完整")
	}
	for _, s := range sigs {
		if s.Strategy == "动量" {
			t.Fatalf("成交前不应发动量watch信号: %+v", s)
		}
	}
}

// TestScorePoolMomentumBelowThreshold 验证低于阈值的动量不产生信号。
// English: TestScorePoolMomentumBelowThreshold verifies that momentum below the threshold produces no signal.
func TestScorePoolMomentumBelowThreshold(t *testing.T) {
	m := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	m.Momentum.SignalThreshold = 60
	a := New(m)
	a.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})

	// 非强势行情：平走 + 缩量 → 动量分必然 < 60
	// English: A non-strong market: flat movement + shrinking volume → momentum score is necessarily < 60.
	muted := &strategy_engine.StockMarketData{
		Code:  "600000",
		Name:  "测试",
		Price: 10,
		Quote: &data.StockInfo{Price: 10, Volume: 100},
	}
	_, sigs := a.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": muted}, nil, "")
	for _, s := range sigs {
		if s.Strategy == "动量" {
			t.Fatalf("低动量不应发信号: %+v", s)
		}
	}
}

// TestScorePoolMomentumAlwaysEmitted §SIGNAL_CONTROLLER 职责分离回归（2026-09-17 裁决：
// "产，跟所有战法一样，根据我交易的开关来决定是否交易"）：
// 动量信号产生端不设任何交易闸——达阈值即产 buy 信号（StrategyType=momentum）；
// 能否成交完全由 signalctl 白名单在消费端裁决（动量永不在默认全集内）。
// English: per the 2026-09-17 ruling, momentum emits signals like every other strategy;
// whether they trade is decided solely by the signal controller whitelist downstream.
func TestScorePoolMomentumAlwaysEmitted(t *testing.T) {
	mc := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	mc.Momentum.SignalThreshold = 60
	mc.Momentum.BuySignalThreshold = 75
	// 2026-12-16 §4.5：动量默认只做排序加分，旧"补信号"用例显式打开 standalone 保持覆盖
	mc.Momentum.MomentumStandaloneEnabled = true
	a := New(mc)
	a.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})

	md := mkBullMarketData()
	if MomentumScore(md, mc.Momentum) < 75 {
		t.Fatalf("测试数据动量分不足75, 无法验证恒产语义")
	}
	scores, sigs := a.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": md}, nil, "")
	if len(sigs) != 1 || sigs[0].StrategyType != "momentum" || sigs[0].Action != "buy" {
		t.Fatalf("动量达买入阈值应恒产 buy 信号（准入裁决归信号控制器）, got %+v", sigs)
	}
	if sc := scores["600000"]; sc.MomentumScore < 75 || !sc.MomentumValid {
		t.Fatalf("动量分应正常写入打分结果, got %+v", sc)
	}
}

// TestMomentumStandaloneDisabledByDefault 2026-12-16 §4.5：standalone 默认 false，
// 动量达买入阈值也不单独补信号（只做排序/加分）；显式打开后才补发。
func TestMomentumStandaloneDisabledByDefault(t *testing.T) {
	mc := config.NewManager(filepath.Join(t.TempDir(), "config.json")).GetStrategyConfig()
	mc.Momentum.SignalThreshold = 60
	mc.Momentum.BuySignalThreshold = 75
	mc.Momentum.MomentumStandaloneEnabled = false
	a := New(mc)
	a.SetRunners([]StrategyRunner{{Type: strategy.SignalNShape, Strategy: failStrategy{}}})
	md := mkBullMarketData()
	_, sigs := a.ScorePool([]string{"600000"}, map[string]*strategy_engine.StockMarketData{"600000": md}, nil, "")
	for _, s := range sigs {
		if s.StrategyType == "momentum" {
			t.Fatalf("standalone=false 时不得补发动量信号: %+v", s)
		}
	}
}
