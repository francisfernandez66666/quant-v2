// 龙回头战法离场判定：止损/止盈T1T2/移动止损/破位/超期等出场逻辑（CheckExit）。
// 本文件实现了龙回头战法的退出逻辑，包含多种退出条件：
//   - 止损：浮亏达到止损百分比
//   - 止盈T1：到达目标价1（成本价）
//   - 止盈T2：到达目标价2（成本×1.25）
//   - 移动止损：从阶段最高点回撤超过阈值
//   - 破位：收盘跌破MA20×0.98
//   - 超期退出：持仓时间超过限制
package dragon_return

import (
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/strategy"
)

// CheckExit 判断龙回头策略是否触发退出信号。
// 按优先级依次检查多种退出条件，返回nil表示继续持有，返回ExitResult表示应该退出。
//
// 检查顺序（优先级从高到低）：
//  1. 止损：浮亏达到StopLossPct（默认-5%），支持ATR动态止损
//  2. 止盈T2：到达目标价2（默认成本×1.25）
//  3. 移动止损：从阶段最高点回撤超过TrailingDrawback（默认8%）
//  4. 破位：收盘跌破MA20×0.98，中期支撑失守
//  5. 止盈T1：到达目标价1（默认成本×1.0），保本兑现
//  6. 超期退出：持仓超过MaxHoldDays（默认8天）
//
// 返回值：
//   - nil: 继续持有
//   - *ExitResult: 触发退出，包含退出理由和优先级
//
// （CheckExit decides whether the Dragon Return strategy should exit.）
func CheckExit(ctx *strategy.ExitContext, cfg *config.DragonReturnConfig) *strategy.ExitResult {
	cost := ctx.CostPrice
	price := ctx.CurPrice
	// 成本或现价非法时无法评估，视为不退出（Cannot evaluate with invalid cost/price; hold）
	if cost <= 0 || price <= 0 {
		return nil
	}

	// 维护阶段最高价（优先取 EntryMeta 记录，其次取现价）（Track the stage high, preferring EntryMeta then live price）
	highest := cost
	if ctx.EntryMeta != nil {
		if h, ok := ctx.EntryMeta["highest_price"]; ok && h > highest {
			highest = h
		}
	}
	if price > highest {
		highest = price
	}

	// 盈亏率（P&L percentage）
	lossPct := (price - cost) / cost * 100

	// 止损：浮亏达到 StopLossPct（默认 -5%）立即止损离场（C4：ATR 动态止损启用时
	// 止损距离取 ATR×mult，否则回退 StopLossPct）。
	// English: stop-loss — exit immediately at −StopLossPct (default −5%); C4: the ATR dynamic stop
	// (ATR×mult) takes precedence when enabled, else fall back to StopLossPct.
	sl := -ctx.ATRStopPct(cfg.StopLossPct)
	if lossPct <= sl {
		return &strategy.ExitResult{Reason: "龙回头止损", Priority: strategy.P1}
	}

	// 止盈 T2：到达目标价2（默认成本×1.25），兑现主升利润（Take-profit T2: at cost×Target2Multiplier, default 1.25×）
	target2 := cost * cfg.Target2Multiplier
	if price >= target2 {
		return &strategy.ExitResult{Reason: "龙回头止盈T2", Priority: strategy.P2}
	}

	// 移动止损：从阶段最高点回撤超过 TrailingDrawback（默认 8%）且已盈利过 → 保护利润（Trailing stop: −TrailingDrawback from stage high after profit, default 8%）
	trailPct := (price - highest) / highest * 100
	trailThreshold := -cfg.TrailingDrawback
	if trailPct <= trailThreshold && highest > cost {
		return &strategy.ExitResult{Reason: "龙回头移动止盈", Priority: strategy.P2}
	}

	// 破位：收盘跌破 MA20×0.98，中期支撑失守离场（Breakdown: close below MA20×0.98 loses the mid-term support）
	if len(ctx.DailyK) >= 20 {
		var ma20Sum float64
		for i := len(ctx.DailyK) - 20; i < len(ctx.DailyK); i++ {
			ma20Sum += ctx.DailyK[i].Close
		}
		ma20 := ma20Sum / 20
		lastClose := ctx.DailyK[len(ctx.DailyK)-1].Close
		if lastClose < ma20*0.98 {
			return &strategy.ExitResult{Reason: "龙回头破位", Priority: strategy.P2}
		}
	}

	// 止盈 T1：到达目标价1（默认成本×1.0）且非深套状态（浮亏 <2%）→ 先保本兑现（Take-profit T1: at cost×1.0 when not deeply underwater (loss <2%) → lock in breakeven）
	target1 := cost * cfg.Target1Multiplier
	if price >= target1 && price < target2 && lossPct > -2 {
		return &strategy.ExitResult{Reason: "龙回头止盈T1", Priority: strategy.P2}
	}

	// 跌破回调低点：收盘低于 EntryMeta 记录的回调低点 → 形态失效（§4.4.3）
	if ctx.EntryMeta != nil && len(ctx.DailyK) > 0 {
		if low, ok := ctx.EntryMeta["pullback_low"]; ok && low > 0 {
			if last := ctx.DailyK[len(ctx.DailyK)-1]; last.Close > 0 && last.Close < low {
				return &strategy.ExitResult{Reason: "龙回头跌破回调低点", Priority: strategy.P2}
			}
		}
	}

	// 失败退出时间止损（fail_exit_days，0=off）与超期：统一用 ctx.Now，不回落 time.Now()
	// （§TZ-RACE-CI）；ctx.Now 零值时跳过时间类判据（历史回放不注入时钟）。
	if ctx.EntryAt != "" && !ctx.Now.IsZero() {
		if entryDate, err := time.ParseInLocation("2006-01-02", ctx.EntryAt, ctx.Now.Location()); err == nil {
			days := int(ctx.Now.Sub(entryDate).Hours() / 24)
			// 失败退出：确认后 fail_exit_days 内未创新高（阶段最高价始终未超过成本价）→ 清（§4.4.3）。
			if cfg.FailExitDays > 0 && days >= cfg.FailExitDays && highest <= cost {
				return &strategy.ExitResult{Reason: "龙回头失败退出(时间止损)", Priority: strategy.P3}
			}
			if days >= cfg.MaxHoldDays {
				return &strategy.ExitResult{Reason: "龙回头超期退出", Priority: strategy.P3}
			}
		}
	}

	return nil
}

// NeedUpdateHighest 龙回头策略需要更新最高价。
// 龙回头是中线策略，需要追踪阶段最高价用于移动止损计算，因此返回true。
//
// （NeedUpdateHighest reports that Dragon Return tracks the stage high price.）
func NeedUpdateHighest() bool { return true }
