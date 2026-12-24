// Package double_bump 实现双凸战法（Double Bump Strategy）。
//
// 本包实现了双凸战法，这是一种中线趋势延续策略，核心思想是：
// 识别股价在日线级别走出"首次放量突破 → 缩量调整 → 二次放量突破"的双凸形态。
//
// 市场模式：
//   - 首次放量突破：主力资金第一阶段建仓
//   - 缩量调整：洗盘和筹码沉淀
//   - 二次放量突破：主力资金第二阶段建仓后的加速拉升
//
// 三维评分体系：
//
//   - Vol 放量维度（权重来自配置）：
//     第一波突破量 > 20日均量 × FirstBreakVolumeMultiple 确认初涨；
//     第二波量 > 20日均量 × SecondBreakVolumeMultiple 确认延续。
//     双波放量说明资金持续介入，趋势健康。
//
//   - Adjust 调整维度（权重来自配置）：
//     调整深度 = (当日最高-最低) / 20日均价 × 100。
//     深度 < AdjustVolRatioMax×2 视为温和调整，反映抛压可控，筹码锁定良好。
//
//   - MA 均线维度（权重来自配置）：
//     MA5 > MA10 判定多头排列；收盘价 > MA5 确认短期趋势强势。
//     均线多头排列是趋势延续的基础条件。
//
//   - 第二波方向闸门（当日实时涨跌幅）：
//     第二波必须是向上结构 —— 当日 ChangePct > MinChangePct(默认0) 才计"第二波放量/调整"分；
//     水下/平盘（跌水日）被降为仅均线分，最多 watch，避免全天绿票误报双凸买入。
//
// 信号阈值：
//   - total ≥ 70 → full_chain（完整链，买入），置信度>0.8 → P1，其余 P2
//   - total ≥ 50 → brief（半确认），P3_5 观察
//   - total < 50 → watch，不操作
//
// 不适用 30%/80% 仓位限制（按 N 形仓位特殊规则，仅 90% 截断）。
//
// （English: implements the Double Bump continuation strategy scoring volume / pullback depth / MA, gated by intraday up-session direction, with 70/50 thresholds→
// full_chain/brief/watch, and only a 90% position ceiling instead of 30%/80% caps.）
package double_bump

import (
	"fmt"
	"log"
	"math"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategies/patternlib"
	"quant-trading-v2/internal/strategy"
)

// db* 评分阈值单点（§DERIVE-CARRIER-1105B）。
//
// 为什么集中命名在这里：载体的 qmt_gateway/rules_ladder.py 是从本包逐行移植的，它按
// LADDER_PARAM_KEYS 声明自己读哪些 params，构建闸 g9 因此要求每一枚都在烘进的参数文件里
// 有主人。这些数以前是**评分函数里的字面量**，外部进程拿不到，只能人手抄——抄对了也仍然
// 留下两本账（本包改档、载体那份不动，两条腿就在同一轮里用不同的线判同一个双响炮）。
// 权重与放量倍数**不在这里**：那是账号级配置（rules.strategy.double_bump），出厂值在
// config.defaultStrategyConfig，由本包的导出函数按"没配过的号会得到什么"取。
// English: the band/width constants the scorer itself reads; weights stay in the per-account
// config because they are knobs, not the tactic's shape.
const (
	dbMinBars           = 10   // 日K 根数硬闸：不足 10 根算不出基线，直接不评分
	dbWeakDayPct        = -1.5 // 当日走弱线（≤ 此值按 watch，二次波确认作废）
	dbLookbackBars      = 20   // 均量/均价基线的最大回看根数
	dbFirstWaveWindow   = 5    // 第一波的搜索窗口（近 5 根内）
	dbBreakRatio        = 1.05 // 收盘超过基线均价×此比例算"上破"
	dbAdjustWidthFactor = 2    // 窄幅带的宽度倍数（带 = AdjustVolRatioMax × 本倍数）
	dbMaShort           = 5    // 多头排列的短均线
	dbMaMid             = 10   // 多头排列的长均线
	dbMaAlignRatio      = 0.8  // 只排列未站稳 MA5 时给权重×80%
	dbFullChainMin      = 60.0 // full_chain（唯一转成买入的那一档）
	dbBriefMin          = 50.0 // brief（半确认，ActionWatch，不出单）
)

// DoubleBumpStrategy 双凸战法策略结构。
// 通过量能/调整深度/均线三维度评分识别双凸突破机会。
// 这是一个中线趋势延续策略，专注于捕捉主力资金两阶段建仓后的加速拉升。
//
// （Double Bump strategy struct.）
type DoubleBumpStrategy struct {
	cfg    *config.Manager // 配置管理器（热加载 DoubleBumpConfig）（Config manager, hot-reloads DoubleBumpConfig）
	userID string          // 账号 ID：非空时按该账号的策略配置读取，否则回退全局（Account ID: per-account strategy config when set, else global）
}

// New 创建双凸战法策略实例。
// 初始化策略配置，返回可直接使用的策略实例。
//
// （New creates a Double Bump strategy instance.）
func New(cfg *config.Manager) *DoubleBumpStrategy {
	return &DoubleBumpStrategy{cfg: cfg}
}

// SetUserID 设置账号 ID。
// 在多账号独立引擎场景下，各账号 runner 按本账号配置读取策略参数。
// 这允许不同账号使用不同的策略配置。
//
// English: sets the account ID so a per-account engine's runner reads that account's config.
func (d *DoubleBumpStrategy) SetUserID(userID string) {
	d.userID = userID
}

// strategyCfg 返回当前账号的双凸配置。
// 优先使用账号级配置，若未设置则回退到全局配置。
// 这种设计支持多账号独立配置策略参数。
//
// English: returns the Double Bump config for the current account (account override wins, else global).
func (d *DoubleBumpStrategy) strategyCfg() config.DoubleBumpConfig {
	if d.userID != "" && d.cfg != nil {
		return d.cfg.GetStrategyConfigFor(d.userID).DoubleBump
	}
	if d.cfg != nil {
		return d.cfg.Get().Strategy.DoubleBump
	}
	return config.DoubleBumpConfig{}
}

// Name 返回策略中文名称"双凸战法"。
// 用于日志输出和前端展示。
//
// （Name returns the strategy display name "双凸战法".）
func (d *DoubleBumpStrategy) Name() string {
	return "双凸战法"
}

// Type 返回信号类型标识 SignalDoubleBump。
// 用于信号分类和去重。
//
// （Type returns the signal type SignalDoubleBump.）
func (d *DoubleBumpStrategy) Type() strategy.SignalType {
	return strategy.SignalDoubleBump
}

// Evaluate 标准接口（占位）。
// 实际使用 EvaluateReal 传入结构化数据，这个方法仅作为 Strategy 接口的占位实现。
// 返回空结果，表示无数据可评分。
// §UAT-FIX 20260918：Level 用独立等级 stub（而非 nodata），便于区分"真缺数据"与"走了占位实现"。
// English: stub-level (not nodata) so the defensive evalFor fallback is observable in logs.
func (d *DoubleBumpStrategy) Evaluate(code string, data interface{}) (*strategy.Evaluation, error) {
	return &strategy.Evaluation{Pass: false, Level: "stub", Confidence: 0}, nil
}

// EvaluateReal 执行双凸战法核心评分（2026-12-16 §4.1 目标判定链）。
//
// liveIncomplete 表示 kLines 末根可能是盘中合成的当日未完成 bar；cfg.ClosedBarsOnly
// 打开时形态窗口走 patternlib.CompleteBars（去掉未完成 bar），关闭时与旧路径逐字节一致。
// 所有新判据开关默认 0/false，关闭态不改变原信号；打开后才有回调深度/缩量/第二波阳线
// /过热/追高/流动性等硬闸。
func (d *DoubleBumpStrategy) EvaluateReal(code string, si *data.StockInfo, kLines []data.KLine, liveIncomplete ...bool) *strategy.Evaluation {
	live := len(liveIncomplete) > 0 && liveIncomplete[0]
	if si == nil || si.Price <= 0 {
		return nil
	}
	dbc := d.strategyCfg()
	// 形态窗口：完成 K（开关打开时剔除当日未完成 bar；关闭时原样）
	bars := patternlib.CompleteBars(kLines, live && dbc.ClosedBarsOnly)
	if len(bars) < dbMinBars {
		return nil
	}
	// 今日实时走弱（低开低走）时，双凸第二波确认被打破，不构成做多信号
	if si.ChangePct <= dbWeakDayPct {
		// 2026-12-24：双凸恢复形态特权（ramp 豁免 + T 池资格），走弱 watch 也带只读读数
		// PoolPrivileged=true；与 dragon 阻塞分支、n_shape 正常返回口径一致。
		return &strategy.Evaluation{TotalScore: 0, Pass: false, Level: "watch", Confidence: 0, PoolPrivileged: true}
	}
	// 方向闸：第二波必须是向上结构
	upSession := si.ChangePct > dbc.MinChangePct
	n := len(bars)

	// 计算回看期内均量和均价（去掉最后一根，作为第一波对比基准）
	avgVol := 0.0
	avgClose := 0.0
	lookback := int(math.Min(float64(n-1), dbLookbackBars))
	if lookback <= 0 {
		return nil
	}
	for i := n - lookback - 1; i < n-1; i++ {
		avgVol += bars[i].Volume
		avgClose += bars[i].Close
	}
	avgVol /= float64(lookback)
	avgClose /= float64(lookback)

	// 检测第一波放量突破（近5日内）：放量上破 5% 即视为第一波启动
	firstBreak := false
	firstBreakIdx := -1
	firstBreakVol := 0.0
	for i := n - dbFirstWaveWindow; i < n; i++ {
		if i < 0 || i >= n {
			continue
		}
		if bars[i].Close > avgClose*dbBreakRatio && bars[i].Volume > avgVol*dbc.FirstBreakVolumeMultiple {
			firstBreak = true
			firstBreakIdx = i
			firstBreakVol = bars[i].Volume
			break
		}
	}
	if !firstBreak {
		return nil
	}
	waveHigh := bars[firstBreakIdx].High

	// 第二波确认：第一波之后（可受 adjust_max_days 显式窗口限制）某根放量 K；
	// 开关打开时追加阳线（Close>Open）与 CLV（(C-L)/(H-L)）约束。
	volScore := 0.0
	secondBreak := false
	secondBreakIdx := -1
	secondNotBull := ""
	secondVol := 0.0
	clv := 0.0
	if upSession && firstBreakVol > 0 {
		limitEnd := n
		if dbc.AdjustMaxDays > 0 && firstBreakIdx+1+dbc.AdjustMaxDays < limitEnd {
			limitEnd = firstBreakIdx + 1 + dbc.AdjustMaxDays
		}
		for i := firstBreakIdx + 1; i < limitEnd; i++ {
			if bars[i].Volume <= avgVol*dbc.SecondBreakVolumeMultiple {
				continue
			}
			bar := bars[i]
			// 缺 open/high/low 的 bar 不伪造阳线/CLV：开关打开时直接跳过该候选
			if dbc.SecondWaveRequireBullBody {
				if bar.Open <= 0 {
					secondNotBull = "second_not_bull:open_missing"
					continue
				}
				if bar.Close <= bar.Open {
					secondNotBull = "second_not_bull:close_le_open"
					continue
				}
			}
			c := 0.0
			if bar.High > bar.Low {
				c = (bar.Close - bar.Low) / (bar.High - bar.Low)
			}
			if dbc.SecondWaveMinCLV > 0 {
				if bar.High <= bar.Low {
					secondNotBull = "second_not_bull:clv_unavailable"
					continue
				}
				if c < dbc.SecondWaveMinCLV {
					secondNotBull = fmt.Sprintf("second_not_bull:clv=%.2f<%.2f", c, dbc.SecondWaveMinCLV)
					continue
				}
			}
			volScore = dbc.VolumeWeight * strategy.ScoreScale
			secondBreak = true
			secondBreakIdx = i
			secondVol = bar.Volume
			clv = c
			break
		}
	}
	if !secondBreak {
		if secondNotBull != "" {
			return dbBlockedEval(secondNotBull, nil)
		}
		return nil
	}

	// 调整/回调深度与缩量（新开关）：第一波高点 → 第二波前最低点的回撤，以及调整期均量比
	pullbackLow := bars[secondBreakIdx].Low
	for i := firstBreakIdx + 1; i < secondBreakIdx; i++ {
		if bars[i].Low > 0 && bars[i].Low < pullbackLow {
			pullbackLow = bars[i].Low
		}
	}
	pullbackDepth := 0.0
	if waveHigh > 0 {
		pullbackDepth = (waveHigh - pullbackLow) / waveHigh
	}
	shrinkRatio := 0.0
	if secondBreakIdx > firstBreakIdx+1 && avgVol > 0 {
		adjSum := 0.0
		cnt := 0
		for i := firstBreakIdx + 1; i < secondBreakIdx; i++ {
			adjSum += bars[i].Volume
			cnt++
		}
		if cnt > 0 {
			shrinkRatio = (adjSum / float64(cnt)) / avgVol
		}
	}
	depthGateOn := dbc.AdjustMinDepthPct > 0 || dbc.AdjustMaxDepthPct > 0
	if depthGateOn {
		if dbc.AdjustMinDepthPct > 0 && pullbackDepth < dbc.AdjustMinDepthPct {
			return dbBlockedEval(fmt.Sprintf("adjust_block:depth=%.1f%%<%.1f%%", pullbackDepth*100, dbc.AdjustMinDepthPct*100), nil)
		}
		if dbc.AdjustMaxDepthPct > 0 && pullbackDepth > dbc.AdjustMaxDepthPct {
			return dbBlockedEval(fmt.Sprintf("adjust_block:depth=%.1f%%>%.1f%%", pullbackDepth*100, dbc.AdjustMaxDepthPct*100), nil)
		}
	}
	if dbc.AdjustVolShrinkMax > 0 && secondBreakIdx > firstBreakIdx+1 {
		if shrinkRatio <= 0 || shrinkRatio > dbc.AdjustVolShrinkMax {
			return dbBlockedEval(fmt.Sprintf("adjust_block:shrink=%.2f>%.2f", shrinkRatio, dbc.AdjustVolShrinkMax), nil)
		}
	}

	// 过热 / 流动性 / 追高守卫（纯函数 patternlib）
	gcfg := patternlib.GuardConfig{
		OverheatMaxGainPct:   dbc.OverheatMaxGainPct,
		ChaseMaxGapPct:       dbc.ChaseMaxGapPct,
		FailExitDays:         dbc.FailExitDays,
		FailExitDrawdownPct:  dbc.FailExitDrawdownPct,
		MinAmount:            dbc.MinAmount,
		MaxConsecutiveBoards: dbc.MaxConsecutiveBoards,
		OverheatWarnPct:      dbc.OverheatWarnPct,
	}
	if hit, why := patternlib.Overheated(bars, si, gcfg); hit {
		return dbBlockedEval(why, nil)
	}
	if hit, why := patternlib.LiquidityTooThin(si, gcfg); hit {
		return dbBlockedEval(why, nil)
	}
	signalPrice := bars[secondBreakIdx].Close
	if hit, why := patternlib.ChaseTooFar(signalPrice, si.Price, gcfg); hit {
		return dbBlockedEval(why, nil)
	}

	// 调整深度评分：新开关打开用真实回调深度（已在准入通过）；否则保留旧"当日振幅"路径
	lastBar := bars[n-1]
	amplitude := 0.0
	if avgClose > 0 {
		amplitude = (lastBar.High - lastBar.Low) / avgClose * strategy.ScoreScale
	}
	adjustScore := 0.0
	if depthGateOn {
		if upSession {
			adjustScore = dbc.PositionWeight * strategy.ScoreScale
		}
	} else if upSession && amplitude < dbc.AdjustVolRatioMax*dbAdjustWidthFactor {
		adjustScore = dbc.PositionWeight * strategy.ScoreScale
	}

	// 均线趋势（形态窗口用 bars 的收盘）
	maScore := 0.0
	ma5 := patternlib.MovingAvg(bars, dbMaShort)
	ma10 := patternlib.MovingAvg(bars, dbMaMid)
	if ma5 > ma10 {
		maScore = dbc.MAWeight * strategy.ScoreScale * dbMaAlignRatio
		if lastBar.Close > ma5 {
			maScore = dbc.MAWeight * strategy.ScoreScale
		}
	}

	total := math.Min(volScore+adjustScore+maScore, strategy.ScoreScale)
	pass := total >= dbBriefMin
	level := "watch"
	if total >= dbFullChainMin {
		level = "full_chain"
		pass = true
	} else if total >= dbBriefMin {
		level = "brief"
	}

	// 排序分（0~100，仅用于同日选股；§4.1.3 算式）
	volumeStrength := 0.0
	if avgVol > 0 && dbc.SecondBreakVolumeMultiple > 0 {
		volumeStrength = math.Min(secondVol/avgVol/dbc.SecondBreakVolumeMultiple, 1.5) / 1.5
	}
	pullbackQuality := dbPullbackQuality(pullbackDepth)
	maStrength := 0.0
	if ma5 > ma10 {
		maStrength = dbMaAlignRatio
		if lastBar.Close > ma5 {
			maStrength = 1.0
		}
	}
	gain20, _ := patternlib.Gain20(bars)
	overheatPenalty := patternlib.OverheatPenalty(gain20, dbc.OverheatWarnPct, dbc.OverheatMaxGainPct)
	rankScore := 35*volumeStrength + 25*pullbackQuality + 20*maStrength + 10*0.0 + 10*(1-overheatPenalty)

	lastVolRatio := 0.0
	if avgVol > 0 {
		lastVolRatio = lastBar.Volume / avgVol
	}

	log.Printf("[double_bump] %s 今日价=%.2f chg=%.2f%% K线n=%d 完成K=%d 最后一根日期=%v 量=%.0f 20日均量=%.0f 二突?volScore=%.0f adjustScore=%.0f maScore=%.0f total=%.0f upSession=%v",
		code, si.Price, si.ChangePct, len(kLines), n, lastBar.Date, lastBar.Volume, avgVol, volScore, adjustScore, maScore, total, upSession)

	reasons := map[string]string{
		"vol_score":    fmt.Sprintf("今量%.1f倍均量(需≥%.1f)", lastVolRatio, dbc.SecondBreakVolumeMultiple),
		"adjust_score": fmt.Sprintf("振幅%.1f%%(<%.1f%%算窄幅)", amplitude, dbc.AdjustVolRatioMax*dbAdjustWidthFactor),
		"ma_score":     doubleBumpMaDesc(ma5, ma10, lastBar.Close),
		"adjust_depth": fmt.Sprintf("当日振幅%.1f%%", amplitude),
	}
	if depthGateOn {
		reasons["adjust_score"] = fmt.Sprintf("回调深度%.1f%%(带%.1f%%~%.1f%%)", pullbackDepth*100, dbc.AdjustMinDepthPct*100, dbc.AdjustMaxDepthPct*100)
	}
	return &strategy.Evaluation{
		TotalScore: total,
		Details: map[string]float64{
			"vol_score":       volScore,
			"adjust_score":    adjustScore,
			"ma_score":        maScore,
			"adjust_depth":    amplitude,
			"rank_score":      rankScore,
			"pullback_depth":  pullbackDepth,
			"shrink_ratio":    shrinkRatio,
			"clv":             clv,
			"gain20":          gain20,
			"first_wave_high": waveHigh,
		},
		Reasons:    reasons,
		Pass:       pass,
		Level:      level,
		Confidence: total / strategy.ScoreScale,
		// 2026-12-24：双凸与 dragon/n_shape 同等享有 T 池/ramp 特权，此处仅输出只读读数，
		// 真正定量由 engine 的 patternStrategyKey / 载体 _PRIVILEGED_KINDS 唯一名单决定。
		PoolPrivileged: true,
	}
}

// dbPullbackQuality 回调深度在最优带（3%~6%）给 1，带外线性衰减到 0（§4.1.3 排序分）。
func dbPullbackQuality(depth float64) float64 {
	if depth <= 0 {
		return 0
	}
	lo, hi := 0.03, 0.06
	if depth >= lo && depth <= hi {
		return 1
	}
	if depth < lo {
		return patternlib.Clamp01(depth / lo)
	}
	span := hi
	if span <= 0 {
		return 0
	}
	return patternlib.Clamp01(1 - (depth-hi)/span)
}

// dbBlockedEval 构造被准入闸拦截的评估：Pass=false、Level=watch、Reasons 带阻断原因，
// 下游 GenerateSignal 因此只出观察/不产生买入意图，同时归因与影子读数可读。
func dbBlockedEval(reason string, details map[string]float64) *strategy.Evaluation {
	if details == nil {
		details = map[string]float64{}
	}
	return &strategy.Evaluation{
		TotalScore: 0,
		Details:    details,
		Reasons:    map[string]string{"block": reason},
		Pass:       false,
		Level:      "watch",
		Confidence: 0,
		// 2026-12-24：被准入闸拦截仍是双凸的评估结果，只读特权读数不因拦截丢失，
		// 与 dragon.go 的 blocked 闭包保持同一口径。
		PoolPrivileged: true,
	}
}

// doubleBumpMaDesc 生成均线维度的理由文本（§0929DIM）：按评分同款判据说清
// 是"多头排列且站稳 MA5"、"仅多头排列"还是"均线未多头"，并带上 MA5/MA10 原值。
// （doubleBumpMaDesc words the MA-trend dimension with the same test the score uses, plus the raw
// MA5/MA10 values.）
func doubleBumpMaDesc(ma5, ma10, close float64) string {
	switch {
	case ma5 <= ma10:
		return fmt.Sprintf("均线未多头(MA5%.2f≤MA10%.2f)", ma5, ma10)
	case close > ma5:
		return fmt.Sprintf("多头排列且站稳MA5(%.2f/%.2f)", ma5, ma10)
	default:
		return fmt.Sprintf("多头排列未站稳MA5(收盘%.2f)", close)
	}
}

// movingAvg 计算移动平均线。
// 从 K 线列表末尾向前取 period 根收盘价计算均值。
// 用于计算MA5、MA10等均线指标。
//
// （movingAvg computes a moving average of closes.）
func movingAvg(kLines []data.KLine, n, period int) float64 {
	if n < period {
		return kLines[n-1].Close
	}
	sum := 0.0
	for i := n - period; i < n; i++ {
		sum += kLines[i].Close
	}
	return sum / float64(period)
}

// min 返回两个整数中的较小值。
// 辅助函数，用于计算回看窗口大小。
//
// （min returns the smaller of two ints.）
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// GenerateSignal 将评分结果转化为交易信号。
// 根据评估结果的Level字段决定交易动作和优先级：
//   - full_chain: 买入信号，按置信度分P1/P2
//   - brief: 观察信号，P3_5优先级
//   - 其他: 默认观察
//
// 信号生成后，会将评分明细复制到Meta字段，供前端展示各维度分数。
//
// （GenerateSignal converts an evaluation into a trade signal.）
func (d *DoubleBumpStrategy) GenerateSignal(code string, eval *strategy.Evaluation) (*strategy.Signal, error) {
	// 默认：仅观察（watch / P3）（Default: watch only with P3）
	prio := strategy.P3
	action := strategy.ActionWatch

	// 级别到动作的映射：只有 full_chain 才转买入，置信度 >0.8 抬到 P1、否则 P2；
	// brief 保持观察但优先级抬到 P3_5；watch/未知级别沿用上面的默认 P3，不产生下单意图。
	switch eval.Level {
	case "full_chain":
		action = strategy.ActionBuy
		if eval.Confidence > 0.8 {
			prio = strategy.P1
		} else {
			prio = strategy.P2
		}
	case "brief":
		action = strategy.ActionWatch
		prio = strategy.P3_5
	}

	// 复制评分明细到 Meta（供前端展示各维度分数）（Copy score details into Meta for the frontend）
	meta := make(map[string]float64)
	for k, v := range eval.Details {
		meta[k] = v
	}

	// 组装信号：Reason 直接落级别串（前端据此显示形态处于哪一档），
	// Meta 带上评分明细，复盘时不必回读评分日志即可复原各因子贡献。
	return &strategy.Signal{
		Type:       strategy.SignalDoubleBump,
		Action:     action,
		Priority:   prio,
		Confidence: eval.Confidence,
		Reason:     eval.Level,
		Meta:       meta,
		// §0929DIM 维度理由与分值同进同出，前端 D 列不再只剩数字
		Reasons: strategy.CopyReasons(eval.Reasons),
	}, nil
}

// BumpPhase 双凸形态状态机阶段。
// 跟踪从 first → adjust → second → third 的完整周期。
// 用于识别个股当前所处的双凸形态阶段。
//
// （BumpPhase is the Double Bump formation state machine.）
type BumpPhase int

// 双凸形态阶段取值。
const (
	PhaseFirst  BumpPhase = 1  // 第一波突破（首次放量拉升）（First breakout: first scaling rally）
	PhaseAdjust BumpPhase = 2  // 调整阶段（缩量回调，等待第二波）（Adjust: volume-shrunk pullback awaiting second wave）
	PhaseSecond BumpPhase = 3  // 第二波突破（再次放量拉升，确认双凸）（Second breakout: scaling rally confirming the double bump）
	PhaseThird  BumpPhase = 4  // 第三波延伸（强势延续，可能出现第三波）（Third wave extension: strong continuation）
	PhaseIDF    BumpPhase = -1 // 形态失效（放量滞涨或破位）（Formation invalid: high volume stalling or breakdown）
)

// DetectPhase 检测个股当前所处的双凸形态阶段。
// 使用最新K线判断当前处于哪个阶段：
//   - PhaseFirst: 第一波突破（刚启动）
//   - PhaseAdjust: 缩量调整（蓄势待发）
//   - PhaseSecond: 第二波突破（确认双凸）
//   - PhaseIDF: 形态失效（放量滞涨或破位）
//
// 需要至少 20 根 K 线来计算均线和量能。
//
// （DetectPhase identifies the current Double Bump phase.）
func (d *DoubleBumpStrategy) DetectPhase(code string, kLines []data.KLine) BumpPhase {
	// K 线不足 20 根时无法计算均量/均线，保守判定为第一波阶段（With <20 bars, conservatively assume first wave）
	if len(kLines) < 20 {
		return PhaseFirst
	}
	dbc := d.strategyCfg()
	n := len(kLines)

	// 计算 20 日均量和均价（不含当日）（Compute 20-day average volume/close, excluding today）
	avgVol := 0.0
	avgClose := 0.0
	for i := n - 20; i < n-1; i++ {
		avgVol += kLines[i].Volume
		avgClose += kLines[i].Close
	}
	avgVol /= 20
	avgClose /= 20

	// 当日量价特征（用于阶段判定）（Today's volume/price features for phase detection）
	lastVol := kLines[n-1].Volume
	lastClose := kLines[n-1].Close
	// 放量突破：收盘上破 5% 且成交量超第一波阈值（Breakout: close +5% on volume above the first-break multiple）
	isBreakout := lastClose > avgClose*1.05 && lastVol > avgVol*dbc.FirstBreakVolumeMultiple

	// 缩量调整：成交量低于均量 70%（第二波前的蓄势）（Shrink: volume below 70% of average, gearing up for the second wave）
	isShrink := lastVol < avgVol*0.7

	// 形态失效：放量滞涨（量超 1.5 倍但收跌）（Invalidation: volume >1.5× but closing down）
	isIDF := lastVol > avgVol*1.5 && lastClose < kLines[n-2].Close

	// 优先判定失效（破坏性事件优先于形态推进）（Check invalidation first — destruction beats progression）
	if isIDF {
		return PhaseIDF
	}
	if isBreakout {
		// 近 10 日内出现过放量突破 → 本次是第二波；否则是刚启动的第一波（A breakout within the last 10 bars → second wave, else first wave）
		for i := n - 10; i < n-1; i++ {
			if i < 0 {
				continue
			}
			if kLines[i].Close > avgClose*1.05 && kLines[i].Volume > avgVol*dbc.FirstBreakVolumeMultiple {
				return PhaseSecond
			}
		}
		return PhaseFirst
	}
	if isShrink {
		return PhaseAdjust
	}
	return PhaseFirst
}

// CheckIDFReturn 检查是否出现形态失效后的反转信号。
// 在双凸形态失效后，捕捉可能的修复反弹买点。
//
// 判断逻辑：
//  1. 最近两根K线收涨（连续两日阳线确认反转力度）
//  2. 最近两根K线成交量均放大（大于20日均量×1.2，资金回流）
//  3. 近期（近5日）曾出现单日跌幅>3%的深跌（存在超跌修复空间）
//
// 三个条件同时满足时返回true，表示可能出现反转。
//
// （CheckIDFReturn detects a reversal signal after invalidation.）
func (d *DoubleBumpStrategy) CheckIDFReturn(code string, kLines []data.KLine) bool {
	if len(kLines) < 5 {
		return false
	}
	n := len(kLines)

	// 条件1：最近两根 K 线均收涨（连续两日阳线确认反转力度）（Condition 1: both last bars close up, confirming reversal force）
	if kLines[n-1].Close <= kLines[n-2].Close || kLines[n-2].Close <= kLines[n-3].Close {
		return false
	}

	// 条件2：最近两根 K 线成交量均放大（大于 20 日均量×1.2，资金回流）（Condition 2: both bars expand volume (>1.2× the 20-day avg), capital returning）
	avgVol := 0.0
	for i := n - 20; i < n-2; i++ {
		if i < 0 {
			continue
		}
		avgVol += kLines[i].Volume
	}
	// 回看均值分母：最多 18 根（去掉最近两根被比较的K线），不足则按实际可用数（Denominator caps at 18 bars excluding the two compared bars）
	avgVol /= float64(min(18, n-2))

	if kLines[n-1].Volume < avgVol*1.2 || kLines[n-2].Volume < avgVol*1.2 {
		return false
	}

	// 条件3：近期（近 5 日）曾出现单日跌幅 >3% 的深跌（存在超跌修复空间）（Condition 3: a >3% single-day drop in the last 5 days left oversold room）
	for i := n - 5; i < n-2; i++ {
		if i < 1 {
			continue
		}
		dropPct := (kLines[i-1].Close - kLines[i].Close) / kLines[i-1].Close * 100
		if dropPct > 3 {
			return true
		}
	}

	return false
}
