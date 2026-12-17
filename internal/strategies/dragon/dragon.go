// Package dragon 实现破局龙战法（Dragon Strategy）。
//
// 本包实现了破局龙战法，这是一种超短线策略，核心思想是：
// 寻找板块内最先涨停的龙头股，在首次分歧/炸板后的回封或弱转强时介入。
//
// 市场模式：
//   - 龙头股在首次封板后可能出现开板分歧
//   - 若回封成功则构成二次介入机会
//   - 板块效应是龙头溢价的基础
//
// 四维评分体系（F1~F4）：
//
//   - F1 封板质量（权重来自配置）：涨幅 >9.5% 证明封板，成交量/成交额比值反映封板力度。
//     质量越高说明主力封板意愿越强，次日溢价概率越大。
//
//   - F2 板块共振（权重来自配置）：板块最强个股涨幅。
//     >3% 给满分，>1% 给半值。板块效应是龙头溢价的基础。
//
//   - F3 溢价率（权重来自配置）：个股涨幅偏离板块最强涨幅 2%+ 时给满分；
//     否则个股涨幅 >5% 给半值。反映个股在板块内的相对强度和辨识度。
//
//   - F4 RS 强度（权重来自配置）：近 5 日股价趋势强度。
//     5日涨幅 >10% 给满分，>5% 给半值。中期趋势向上增加持股信心。
//
// 信号阈值：
//   - total ≥ 70 → full_chain（完整链），置信度 >0.8 → P1，其余 P2
//   - total ≥ 50 → brief（半确认），P3_5 观察
//   - total < 50 → watch，不操作
//
// 买点说明：
//
//	P1_first_to_second：首封→二封（F1+F2 高分时）
//	P2_divergence：分歧转一致（F3 高分时）
//	P3_weak_to_strong：弱转强（F4 高分时）
//	P4_pullback：回调低吸（PullbackMaxPct 配置）
//
// （English: Implements the "Dragon" sector-leader strategy — enter the strongest limit-up stock of a sector on the
// first re-seal after divergence, scoring F1 seal quality / F2 sector resonance / F3 premium / F4 RS strength, with
// 70/50 thresholds→ full_chain/brief/watch and four buy-point categories.）
package dragon

import (
	"fmt"
	"math"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategies/patternlib"
	"quant-trading-v2/internal/strategy"
)

// dg* 评分阈值单点（§DERIVE-CARRIER-1105B）。
//
// 为什么集中命名在这里：载体的 qmt_gateway/rules_ladder.py 是从本包逐行移植的，它按
// LADDER_PARAM_KEYS 声明自己读哪些 params，构建闸 g9 因此要求每一枚都在烘进的参数文件里
// 有主人。这些数以前是**函数体里的字面量**，外部进程只能人手抄——抄对了也仍然留两本账
// （本包改档而载体那份不动，两边就在同一轮里用不同的线判同一条龙头信号）。
// 现在评分与理由文案（dragonSealDesc 等，本来就把同一条线复述一遍）读的是同一批常量。
// F1~F4 的**权重**不在这里：那是账号级配置（rules.strategy.dragon），出厂值在
// config.defaultStrategyConfig，由导出工具按"从没配过的号会得到什么"取。
// English: the thresholds below are read by the scorer itself; the F1-F4 weights stay in config
// because they are per-account knobs, and the exporter reads their factory defaults.
const (
	dgMinBars       = 5    // 日K 根数硬闸：不足 5 根连 RS 趋势都算不出来，直接不评分
	dgSealTolerance = 0.5  // "贴近封板"的容忍（板块涨停幅 − 0.5 个百分点）
	dgSealBaseRatio = 0.9  // F1 基础分＝权重×100×90%
	dgSealVolRatio  = 0.1  // F1 量额比最多再补 10%
	dgSectorFullPct = 3.0  // F2 板块最强涨幅满分线
	dgSectorHalfPct = 1.0  // F2 半值线
	dgWeightHalf    = 0.5  // F2/F3/F4 共用的"半值"比例
	dgPremiumPct    = 2.0  // F3 超板块溢价满分线（百分点）
	dgOwnGainPct    = 5.0  // F3 自身涨幅半值线
	dgRsWindow      = 5    // F4 趋势窗口（近 5 根）
	dgRsFullPct     = 10.0 // F4 满分线
	dgRsHalfPct     = 5.0  // F4 半值线
	dgFullChainMin  = 60.0 // full_chain（唯一会转成买入的那一档）
	dgBriefMin      = 50.0 // brief（半确认，ActionWatch，不出单）
)

// DragonStrategy 破局龙战法策略结构。
// 使用 F1~F4 四维评分判断龙头股封板质量和参与机会。
// 这是一个超短线策略，专注于捕捉龙头股的二次介入机会。
//
// （DragonStrategy is the Dragon strategy struct.）
type DragonStrategy struct {
	cfg    *config.Manager // 配置管理器（热加载 DragonConfig）（Config manager, hot-reloads DragonConfig）
	userID string          // 账号 ID：非空时按该账号的策略配置读取，否则回退全局（Account ID: per-account strategy config when set, else global）
}

// New 创建破局龙战法策略实例。
// 初始化策略配置，返回可直接使用的策略实例。
//
// （New creates a Dragon strategy instance.）
func New(cfg *config.Manager) *DragonStrategy {
	return &DragonStrategy{cfg: cfg}
}

// SetUserID 设置账号 ID。
// 在多账号独立引擎场景下，各账号 runner 按本账号配置读取策略参数。
// 这允许不同账号使用不同的策略配置。
//
// English: sets the account ID so a per-account engine's runner reads that account's config.
func (d *DragonStrategy) SetUserID(userID string) {
	d.userID = userID
}

// strategyCfg 返回当前账号的破局龙配置。
// 优先使用账号级配置，若未设置则回退到全局配置。
// 这种设计支持多账号独立配置策略参数。
//
// English: returns the Dragon config for the current account (account override wins, else global).
func (d *DragonStrategy) strategyCfg() config.DragonConfig {
	if d.userID != "" && d.cfg != nil {
		return d.cfg.GetStrategyConfigFor(d.userID).Dragon
	}
	if d.cfg != nil {
		return d.cfg.Get().Strategy.Dragon
	}
	return config.DragonConfig{}
}

// Name 返回策略中文名称"破局龙战法"。
// 用于日志输出和前端展示。
//
// （Name returns the strategy display name "破局龙战法".）
func (d *DragonStrategy) Name() string {
	return "破局龙战法"
}

// Type 返回信号类型标识 SignalDragon。
// 用于信号分类和去重。
//
// （Type returns the signal type SignalDragon.）
func (d *DragonStrategy) Type() strategy.SignalType {
	return strategy.SignalDragon
}

// Evaluate 标准接口（占位）。
// 实际使用 EvaluateReal 传入结构化数据，这个方法仅作为 Strategy 接口的占位实现。
// 返回空结果，表示无数据可评分。
// §UAT-FIX 20260918：Level 由 nodata 改为 stub——生产仅 evalFor 的 md==nil/未特化两条防御
// 死路会到达此处，用独立等级便于日志区分"真缺数据"与"走了占位实现"。
// English: stub-level (not nodata) so the defensive evalFor fallback is observable in logs.
func (d *DragonStrategy) Evaluate(code string, data interface{}) (*strategy.Evaluation, error) {
	return &strategy.Evaluation{Pass: false, Level: "stub", Confidence: 0}, nil
}

// EvaluateReal 执行破局龙战法核心评分。
// 这是破局龙战法的核心评分函数，实现F1~F4四维评分体系。
//
// 输入参数：
//   - code: 股票代码
//   - si: 个股实时信息（含价格/涨幅/成交量）
//   - kLines: 日K线数据（用于RS趋势计算）
//   - sectors: 板块信息列表（用于板块共振判断）
//
// 评分维度：
//   - F1 封板质量：涨幅贴近板块涨停（主板≈9.9、双创≈19.9、北交所≈29.9）即视为封板，用成交量/成交额比例衡量封板力度
//   - F2 板块共振：取所有板块最大涨幅
//   - F3 溢价率：个股涨幅超出板块最强涨幅 2%+ 说明辨识度突出
//   - F4 RS 强度：近 5 日趋势涨幅
//
// 返回值：
//   - nil: 数据不足无法评分
//   - *Evaluation: 评分结果，包含总分、各维度分数、是否通过等
//
// （English: Inputs are si (realtime info), kLines (daily bars for RS trend) and sectors (for resonance). Scores the
// seal quality F1, sector resonance F2, premium F3 and 5-day RS strength F4.）
func (d *DragonStrategy) EvaluateReal(code string, si *data.StockInfo, kLines []data.KLine, sectors []data.SectorInfo, liveIncomplete ...bool) *strategy.Evaluation {
	live := len(liveIncomplete) > 0 && liveIncomplete[0]
	if si == nil || si.Price <= 0 {
		return nil
	}
	dc := d.strategyCfg()
	// 形态窗口：开关打开时剔除盘中未完成 bar（§4.3.3）
	bars := patternlib.CompleteBars(kLines, live && dc.ClosedBarsOnly)
	if len(bars) < dgMinBars {
		return nil
	}
	n := len(bars)
	limitPct := data.LimitUpPct(code, si.Name)
	// §DRAGON-UPSTOP-FIX：板宽按板块前缀（ST 与同板块普通股同档）；仅 lp<=0 异常时整段弃权，
	// 不得用 0 参与封板阈值/连板判定。
	if limitPct <= 0 {
		return nil
	}

	// 准入守卫（过热/连板/流动性/追高），默认全关
	gcfg := patternlib.GuardConfig{
		OverheatMaxGainPct:   dc.OverheatMaxGainPct,
		ChaseMaxGapPct:       dc.ChaseMaxGapPct,
		FailExitDays:         dc.FailExitBars,
		MinAmount:            dc.MinAmount,
		MaxConsecutiveBoards: dc.MaxConsecutiveBoards,
	}
	blocked := func(reason string) *strategy.Evaluation {
		return &strategy.Evaluation{
			TotalScore:     0,
			Details:        map[string]float64{},
			Reasons:        map[string]string{"block": reason},
			Pass:           false,
			Level:          "watch",
			Confidence:     0,
			PoolPrivileged: true,
		}
	}
	if hit, why := patternlib.Overheated(bars, si, gcfg); hit {
		return blocked(why)
	}
	if hit, why := patternlib.LiquidityTooThin(si, gcfg); hit {
		return blocked(why)
	}
	// 追高：次日开盘/现价距信号日收盘超过 chase_max_gap_pct（0=off）
	if hit, why := patternlib.ChaseTooFar(bars[n-1].Close, si.Price, gcfg); hit {
		return blocked(why)
	}

	// F1 封板质量
	f1 := 0.0
	sealStrength := 0.0
	sealed := si.ChangePct > limitPct-dgSealTolerance
	if sealed && dc.SealVolumeMode > 0 {
		// 新式要求真正封住：现价 ≥ 涨停价×0.995
		prevClose := si.PrevClose
		if prevClose <= 0 && n >= 2 {
			prevClose = bars[n-2].Close
		}
		limitPrice := prevClose * (1 + limitPct/100)
		if limitPrice > 0 && si.Price < limitPrice*0.995 {
			sealed = false
		}
	}
	if sealed {
		f1 = dc.F1SealWeight * strategy.ScoreScale * dgSealBaseRatio
		switch dc.SealVolumeMode {
		case 1:
			// 成交额/20 日均额（剔除末根未完成/今日），clamp 0~1.5
			avgAmt := dragonAvgAmount(bars, db20Lookback)
			if avgAmt > 0 && si.Amount > 0 {
				sealStrength = math.Min(si.Amount/avgAmt, 1.5)
				f1 += (sealStrength / 1.5) * dgSealVolRatio * dc.F1SealWeight * strategy.ScoreScale
			}
		case 2:
			// 成交量/20 日均量，clamp 0~1.5
			avgVol := dragonAvgVolume(bars, db20Lookback)
			if avgVol > 0 && si.Volume > 0 {
				sealStrength = math.Min(si.Volume/avgVol, 1.5)
				f1 += (sealStrength / 1.5) * dgSealVolRatio * dc.F1SealWeight * strategy.ScoreScale
			}
		default:
			if si.Amount > 0 {
				sealStrength = float64(si.Volume) / si.Amount
				f1 += sealStrength * dgSealVolRatio * dc.F1SealWeight * strategy.ScoreScale
			}
		}
	}

	// F2 板块共振：旧式取最大涨幅；新式叠加板块宽度（涨停家数均值）
	f2 := 0.0
	bestSector := 0.0
	sectorMedian := 0.0
	breadth := 0.0
	totalLimitup := 0
	if len(sectors) > 0 {
		changes := make([]float64, 0, len(sectors))
		for _, sec := range sectors {
			changes = append(changes, sec.ChangePct)
			if sec.ChangePct > bestSector {
				bestSector = sec.ChangePct
			}
			totalLimitup += sec.LimitupCnt
		}
		sectorMedian = dragonMedian(changes)
		breadth = float64(totalLimitup) / float64(len(sectors))
	}
	if dc.SectorMinLimitup > 0 && totalLimitup < dc.SectorMinLimitup {
		return blocked(fmt.Sprintf("sector_block:limitup=%d<%d", totalLimitup, dc.SectorMinLimitup))
	}
	if dc.SectorBreadthMode > 0 {
		// 新式：涨停家数均值 + 最大涨幅共同决定（宽度 >0 且涨幅 >3% 满分；否则半值）
		if bestSector > dgSectorFullPct && breadth >= 1 {
			f2 = dc.F2ResonanceWeight * strategy.ScoreScale
		} else if bestSector > dgSectorHalfPct {
			f2 = dc.F2ResonanceWeight * strategy.ScoreScale * dgWeightHalf
		}
	} else {
		if bestSector > dgSectorFullPct {
			f2 = dc.F2ResonanceWeight * strategy.ScoreScale
		} else if bestSector > dgSectorHalfPct {
			f2 = dc.F2ResonanceWeight * strategy.ScoreScale * dgWeightHalf
		}
	}

	// F3 溢价率：新式用板块涨幅中位数作基准，缺失回退最大涨幅
	premiumBase := bestSector
	if dc.SectorBreadthMode > 0 && len(sectors) > 0 {
		premiumBase = sectorMedian
	}
	f3 := 0.0
	premium := 0.0
	if premiumBase > 0 {
		premium = si.ChangePct - premiumBase
	}
	if premiumBase > 0 && si.ChangePct > premiumBase+dgPremiumPct {
		f3 = dc.F3PremiumWeight * strategy.ScoreScale
	} else if si.ChangePct > dgOwnGainPct {
		f3 = dc.F3PremiumWeight * strategy.ScoreScale * dgWeightHalf
	}

	// F4 相对强度：旧式 5 日绝对涨幅；新式 20 日收益（横截面 RPS 由组合层注入）
	f4 := 0.0
	trend5 := 0.0
	rsRaw := 0.0
	if dc.RsMode > 0 {
		// 新式：组合层注入的 20 日横截面分位（0~100）优先；未注入时回退原始 20 日收益刻度。
		if si.RelativeStrength > 0 {
			rsRaw = si.RelativeStrength
			if rsRaw >= 80 {
				f4 = dc.F4RsWeight * strategy.ScoreScale
			} else if rsRaw >= 60 {
				f4 = dc.F4RsWeight * strategy.ScoreScale * dgWeightHalf
			}
			trend5 = rsRaw
		} else {
			if n >= 21 {
				base := bars[n-21].Close
				if base > 0 {
					rsRaw = (bars[n-1].Close - base) / base * strategy.ScoreScale
				}
			} else if n >= 2 && bars[0].Close > 0 {
				rsRaw = (bars[n-1].Close - bars[0].Close) / bars[0].Close * strategy.ScoreScale
			}
			if rsRaw > dgRsFullPct {
				f4 = dc.F4RsWeight * strategy.ScoreScale
			} else if rsRaw > dgRsHalfPct {
				f4 = dc.F4RsWeight * strategy.ScoreScale * dgWeightHalf
			}
			trend5 = rsRaw
		}
	} else if n >= dgRsWindow {
		base := bars[n-dgRsWindow].Close
		if base > 0 {
			trend5 = (bars[n-1].Close - base) / base * strategy.ScoreScale
		}
		if trend5 > dgRsFullPct {
			f4 = dc.F4RsWeight * strategy.ScoreScale
		} else if trend5 > dgRsHalfPct {
			f4 = dc.F4RsWeight * strategy.ScoreScale * dgWeightHalf
		}
	}

	// 四因子加权总分封顶 100，≥50 记 brief、≥60 记 full_chain（买入）
	total := math.Min(f1+f2+f3+f4, strategy.ScoreScale)
	pass := total >= dgBriefMin
	level := "watch"
	if total >= dgFullChainMin {
		level = "full_chain"
		pass = true
	} else if total >= dgBriefMin {
		level = "brief"
	}
	gain20, _ := patternlib.Gain20(bars)
	boards, ok := patternlib.ConsecutiveBoards(bars, code, si.Name)
	if !ok {
		return nil
	}
	rsRank := patternlib.Clamp01(rsRaw / dgRsFullPct)
	return &strategy.Evaluation{
		TotalScore: total,
		Details: map[string]float64{
			"f1_seal":            f1,
			"f2_resonance":       f2,
			"f3_premium":         f3,
			"f4_rs":              f4,
			"seal_strength":      sealStrength,
			"sector_breadth":     breadth,
			"premium":            premium,
			"rs_rank":            rsRank,
			"gain20":             gain20,
			"consecutive_boards": float64(boards),
		},
		Reasons: map[string]string{
			"f1_seal":      dragonSealDesc(si.ChangePct, limitPct),
			"f2_resonance": dragonSectorDesc(bestSector),
			"f3_premium":   dragonPremiumDesc(si.ChangePct, premiumBase),
			"f4_rs":        fmt.Sprintf("5日趋势%+.1f%%", trend5),
		},
		Pass:           pass,
		Level:          level,
		Confidence:     total / strategy.ScoreScale,
		PoolPrivileged: true,
	}
}

const db20Lookback = 20

// dragonAvgAmount 返回末根之前 lookback 根的平均成交额（剔除今日/未完成末根）。
func dragonAvgAmount(bars []data.KLine, lookback int) float64 {
	n := len(bars)
	if n < 2 || lookback <= 0 {
		return 0
	}
	end := n - 1
	start := end - lookback
	if start < 0 {
		start = 0
	}
	if end <= start {
		return 0
	}
	sum := 0.0
	for i := start; i < end; i++ {
		sum += bars[i].Amount
	}
	return sum / float64(end-start)
}

// dragonAvgVolume 返回末根之前 lookback 根的平均成交量。
func dragonAvgVolume(bars []data.KLine, lookback int) float64 {
	n := len(bars)
	if n < 2 || lookback <= 0 {
		return 0
	}
	end := n - 1
	start := end - lookback
	if start < 0 {
		start = 0
	}
	if end <= start {
		return 0
	}
	sum := 0.0
	for i := start; i < end; i++ {
		sum += bars[i].Volume
	}
	return sum / float64(end-start)
}

// dragonMedian 返回切片中位数（空表返回 0）。
func dragonMedian(vals []float64) float64 {
	n := len(vals)
	if n == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	for i := 1; i < len(cp); i++ {
		for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
			cp[j], cp[j-1] = cp[j-1], cp[j]
		}
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// dragonSealDesc 生成 F1 封板质量的维度理由（§0929DIM）。
// 判据与上面 f1 打分严格同源：涨幅是否贴近该板块涨停阈值（主板≈9.9、双创≈19.9、北交所≈29.9），
// 达标就报出"涨幅/阈值"两个原值，未达标如实写未贴板——不复用评分结果反推文案。
// （dragonSealDesc words the F1 seal check using the same inputs as the score itself: today's gain
// against the board's limit-up threshold, reporting both raw values when sealed.)
func dragonSealDesc(changePct, limitPct float64) string {
	if changePct > limitPct-dgSealTolerance {
		return fmt.Sprintf("涨幅%.1f%%贴板(阈%.1f%%)", changePct, limitPct)
	}
	return fmt.Sprintf("涨幅%.1f%%未贴板(阈%.1f%%)", changePct, limitPct)
}

// dragonSectorDesc 生成 F2 板块共振的维度理由（§0929DIM）：直接报板块最强涨幅档位。
// （dragonSectorDesc words the F2 resonance check from the strongest sector gain.)
func dragonSectorDesc(bestSector float64) string {
	switch {
	case bestSector > dgSectorFullPct:
		return fmt.Sprintf("板块共振%.1f%%", bestSector)
	case bestSector > dgSectorHalfPct:
		return fmt.Sprintf("板块偏弱%.1f%%", bestSector)
	default:
		return fmt.Sprintf("板块无共振%.1f%%", bestSector)
	}
}

// dragonPremiumDesc 生成 F3 溢价率的维度理由（§0929DIM）：个股涨幅相对最强板块的位置。
// （dragonPremiumDesc words the F3 premium check: stock gain relative to the strongest sector.)
func dragonPremiumDesc(changePct, bestSector float64) string {
	switch {
	case bestSector > 0 && changePct > bestSector+dgPremiumPct:
		return fmt.Sprintf("超板块%.1fpp辨识度高", changePct-bestSector)
	case changePct > dgOwnGainPct:
		return fmt.Sprintf("自身涨%.1f%%未超板块", changePct)
	default:
		return fmt.Sprintf("自身涨%.1f%%无溢价", changePct)
	}
}

// GenerateSignal 将评分结果转化为交易信号。
// 根据评估结果的Level字段决定交易动作和优先级：
//   - full_chain: 买入信号，按置信度分P1/P2
//   - brief: 观察信号，P3_5优先级
//   - 其他: 默认观察
//
// 信号生成后，会将评分明细复制到Meta字段，供前端展示F1~F4分数。
//
// （GenerateSignal converts an evaluation into a trade signal.）
func (d *DragonStrategy) GenerateSignal(code string, eval *strategy.Evaluation) (*strategy.Signal, error) {
	// 默认：仅观察（watch / P3）（Default: watch only with P3）
	prio := strategy.P3
	action := strategy.ActionWatch

	switch eval.Level {
	case "full_chain":
		// 完整链确认：买入信号，按置信度分 P1/P2（Full-chain confirmation: buy, tiered by confidence to P1/P2）
		action = strategy.ActionBuy
		if eval.Confidence > 0.8 {
			prio = strategy.P1
		} else {
			prio = strategy.P2
		}
	case "brief":
		// 半确认：保持观察，P3_5（Half confirmation: keep watching at P3_5）
		action = strategy.ActionWatch
		prio = strategy.P3_5
	}

	// 复制评分明细到 Meta（供前端展示 F1~F4 分数）（Copy score details into Meta for the frontend）
	meta := make(map[string]float64)
	for k, v := range eval.Details {
		meta[k] = v
	}

	// 组装信号：Reason 用级别串（full_chain/brief/watch）而不是自由文本，
	// 下游风控与前端按串匹配即可稳定判断这条龙头信号的确信档位。
	return &strategy.Signal{
		Type:       strategy.SignalDragon,
		Action:     action,
		Priority:   prio,
		Confidence: eval.Confidence,
		Reason:     eval.Level,
		Meta:       meta,
		// §0929DIM F1~F4 的判定依据文本随信号一起过界，前端 D 列才有话可显示
		Reasons: strategy.CopyReasons(eval.Reasons),
	}, nil
}

// BuyPoints 返回四类买点对应的权重映射。
// 用于仓位管理和分段建仓决策，不同买点对应不同的建仓策略：
//   - P1_first_to_second: 首封→二封（F1+F2高分时）
//   - P2_divergence: 分歧转一致（F3高分时）
//   - P3_weak_to_strong: 弱转强（F4高分时）
//   - P4_pullback: 回调低吸（PullbackMaxPct配置）
//
// （BuyPoints returns weight mappings for the four buy-point categories.）
func (d *DragonStrategy) BuyPoints(cfg config.DragonConfig) map[string]float64 {
	return map[string]float64{
		"P1_first_to_second": cfg.F1SealWeight + cfg.F2ResonanceWeight, // 首封→二封（First seal → second seal）
		"P2_divergence":      cfg.F3PremiumWeight,                      // 分歧转一致（Divergence → convergence）
		"P3_weak_to_strong":  cfg.F4RsWeight,                           // 弱转强（Weak to strong）
		"P4_pullback":        cfg.PullbackMaxPct,                       // 回调低吸最大幅度（Max pullback dip-buying range）
	}
}
