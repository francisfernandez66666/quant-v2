// 双凸战法离场判定：止盈/派发/破位/移动止损/超期等出场逻辑（CheckExit）。
// 本文件实现了双凸战法的退出逻辑，包含多种退出条件：
//   - 放量派发：主力出货信号
//   - 跌破MA5：短期趋势转弱
//   - 达到止盈线：浮盈达到目标百分比
//   - 最高价回撤：从阶段最高点回撤超过阈值
//   - 调整超期：持仓时间超过限制
package double_bump

import (
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/strategy"
)

// DefaultTakeProfitPct 双凸战法的出厂止盈点（百分点）。
//
// 2026-11-24 §TP-LADDER：这个 15 原来只作为 CheckExit 里的内联兜底存在，载体要同一枚数
// （烘进 params.tp_double_bump_take_profit_pct）时无处可转调，只能人手抄一份——那正是
// "第二本账"的形状。现在它是包内唯一一份：CheckExit 的兜底改用它，载体的导出腿也读它。
// English: factory take-profit point for the double-bump tactic (points). Single home for the
// number that used to be an inline fallback in CheckExit only.
const DefaultTakeProfitPct = 15.0

// CheckExit 判断双凸策略是否触发退出信号。
// 按优先级依次检查多种退出条件，返回nil表示继续持有，返回ExitResult表示应该退出。
//
// 检查顺序（优先级从高到低）：
//  1. 扫参统一出场（TrailingDrawbackPct/MaxHoldDays）
//  2. C4 ATR硬止损：启用且日K充足时，跌破ATR×mult立即离场
//  3. 放量派发：成交量>近4日均量×1.5且收阴，主力出货信号
//  4. 跌破MA5：短期趋势转弱
//  5. 达到止盈线：浮盈达到DoubleBumpTakeProfitPct（默认15%）
//  6. 最高价回撤：从阶段最高点回撤8%且已盈利过
//  7. 调整超期：持仓超过AdjustDaysOverflow（默认10天）
//
// 返回值：
//   - nil: 继续持有
//   - *ExitResult: 触发退出，包含退出理由和优先级
//
// （CheckExit decides whether the Double Bump strategy should exit.）
func CheckExit(ctx *strategy.ExitContext, cfg *config.DoubleBumpConfig) *strategy.ExitResult {
	// §扫参统一出场（STRATEGY_OPTIMIZE_PLAN）：配置了 trailing_drawback_pct/max_hold_days
	// 时优先执行——与扫参排名同口径；未配置(0)时完全走既有规则，行为零变更。
	if res := strategy.ApplyTrailingHoldExit(ctx, cfg.TrailingDrawbackPct, cfg.MaxHoldDays); res != nil {
		return res
	}
	cost := ctx.CostPrice
	price := ctx.CurPrice
	// 成本或现价非法时无法评估，视为不退出（Cannot evaluate with invalid cost/price; hold）
	if cost <= 0 || price <= 0 {
		return nil
	}

	// 当前持仓盈亏率（%，正=盈利）（Current P&L percentage, positive = profit）
	pnlPct := (price - cost) / cost * 100

	// C4 ATR 硬止损：启用且日K充足时，跌破 ATR×mult 立即离场（避免双凸回撤过大）。
	// English: C4 ATR hard stop — when active and bars suffice, exit once price breaks below ATR×mult.
	if ctx.ATRStopMult > 0 && ctx.ATR > 0 && pnlPct <= -ctx.ATRStopPct(8) {
		return &strategy.ExitResult{Reason: "双凸ATR止损", Priority: strategy.P1}
	}

	// 维护阶段最高价（优先取 EntryMeta 中记录的，其次取现价）（Track the stage high, preferring EntryMeta then live price）
	highest := cost
	if ctx.EntryMeta != nil {
		if h, ok := ctx.EntryMeta["highest_price"]; ok && h > highest {
			highest = h
		}
	}
	if price > highest {
		highest = price
	}

	// 有足够日K线（≥5根）才进行量价形态类检查（派发/破MA5）（Require ≥5 daily bars for volume/price formation checks）
	if len(ctx.DailyK) >= 5 {
		last := ctx.DailyK[len(ctx.DailyK)-1]
		prev := ctx.DailyK[len(ctx.DailyK)-2]

		// 派发信号：放量（>近4日均量×1.5）且收阴 → 主力出货，立即离场（Distribution: >1.5× 4-day avg volume with a down close → exit now）
		if last.Volume > 0 {
			avgVol := 0.0
			for i := len(ctx.DailyK) - 5; i < len(ctx.DailyK)-1; i++ {
				avgVol += ctx.DailyK[i].Volume
			}
			avgVol /= 4
			if avgVol > 0 && last.Volume > avgVol*1.5 && last.Close < prev.Close {
				return &strategy.ExitResult{Reason: "双凸派发信号", Priority: strategy.P1}
			}
		}

		// 跌破 MA5：短期趋势转弱，减仓离场（Break below MA5: short-term trend weakening, exit）
		var ma5Sum float64
		for i := len(ctx.DailyK) - 5; i < len(ctx.DailyK); i++ {
			ma5Sum += ctx.DailyK[i].Close
		}
		ma5 := ma5Sum / 5
		if last.Close < ma5 {
			return &strategy.ExitResult{Reason: "双凸破MA5", Priority: strategy.P2}
		}
	}

	// 止盈：浮盈达到 DoubleBumpTakeProfitPct（默认 15%）落袋（Take profit: unrealized gain ≥ DoubleBumpTakeProfitPct, default 15%）
	tp := cfg.DoubleBumpTakeProfitPct
	if tp <= 0 {
		tp = DefaultTakeProfitPct
	}
	if pnlPct >= tp {
		return &strategy.ExitResult{Reason: "双凸止盈", Priority: strategy.P2}
	}

	// 移动止损：回撤阈值走策略参数 fail_exit_drawdown_pct（比例，0=旧 8%），
	// 不再写死 8%（§2.5 / §4.1.5）。
	trailLimit := 0.08
	if cfg.FailExitDrawdownPct > 0 {
		trailLimit = cfg.FailExitDrawdownPct
	}
	trailPct := (price - highest) / highest
	if trailPct <= -trailLimit && highest > cost {
		return &strategy.ExitResult{Reason: "双凸回撤退出", Priority: strategy.P2}
	}

	// 形态失效：收盘跌破第一波高点（EntryMeta 记录的 first_wave_high，§4.1.3）
	if ctx.EntryMeta != nil && len(ctx.DailyK) > 0 {
		if wf, ok := ctx.EntryMeta["first_wave_high"]; ok && wf > 0 {
			if last := ctx.DailyK[len(ctx.DailyK)-1]; last.Close > 0 && last.Close < wf {
				return &strategy.ExitResult{Reason: "双凸跌破第一波高点", Priority: strategy.P2}
			}
		}
	}

	// 失败退出时间止损（fail_exit_days，0=off）：优先于旧调整超期；零值 EntryAt 跳过。
	if cfg.FailExitDays > 0 && ctx.EntryAt != "" && !ctx.Now.IsZero() {
		if entryDate, err := time.ParseInLocation("2006-01-02", ctx.EntryAt, ctx.Now.Location()); err == nil {
			days := int(ctx.Now.Sub(entryDate).Hours() / 24)
			if days >= cfg.FailExitDays {
				return &strategy.ExitResult{Reason: "双凸失败退出(时间止损)", Priority: strategy.P3}
			}
		}
	}

	// 调整超期：持仓天数超过 AdjustDaysOverflow（默认 10 天）强制离场；统一用 ctx.Now，
	// 不再回落 time.Now()（UTC/本地时区误差，§TZ-RACE-CI）。
	if ctx.EntryAt != "" && !ctx.Now.IsZero() {
		if entryDate, err := time.ParseInLocation("2006-01-02", ctx.EntryAt, ctx.Now.Location()); err == nil {
			days := int(ctx.Now.Sub(entryDate).Hours() / 24)
			overflow := cfg.AdjustDaysOverflow
			if overflow <= 0 {
				overflow = 10
			}
			if days >= overflow {
				return &strategy.ExitResult{Reason: "双凸调整超期", Priority: strategy.P3}
			}
		}
	}

	return nil
}

// NeedUpdateHighest 双凸策略需要更新最高价。
// 双凸是中线策略，需要追踪阶段最高价用于移动止损计算，因此返回true。
//
// （NeedUpdateHighest reports that Double Bump tracks the stage high price.）
func NeedUpdateHighest() bool { return true }
