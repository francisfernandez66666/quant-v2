package patternlib

import (
	"fmt"
	"math"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/strategy"
)

// GuardConfig 五战法共用的准入/退出守卫配置（2026-12-16 §3.2）。
//
// 单位约定：涨跌幅/回撤类全部为**比例**（0.03 = 3%），与 rules.strategy.* JSON 一致；
// 0 / 负值 = 该闸关闭（不是"阈值等于 0"）。派生到载体 params 的 *_pct 键是百分点，
// 由 rules_ladder 侧除以 100 后再进同名守卫，确保两侧口径同源。
type GuardConfig struct {
	OverheatMaxGainPct   float64 // 0=off，20 日涨幅上限（比例）
	ChaseMaxGapPct       float64 // 0=off，入场价距信号价上限（比例）
	FailExitDays         int     // 0=off，时间止损（交易日近似：自然日）
	FailExitDrawdownPct  float64 // 0=off，从阶段高点回撤止损（比例）
	MinAmount            float64 // 0=off，日成交额下限（元）
	MaxConsecutiveBoards int     // 0=off，连板上限
	OverheatAtrMult      float64 // 0=off，距 MA20 的 ATR 倍数上限
	OverheatWarnPct      float64 // 0=off，排序惩罚起点（比例）
}

// Entry 失败退出所需的入场上下文（与 strategy.ExitContext 解耦，便于纯函数测试）。
type Entry struct {
	EntryAt      string    // 入场日期 YYYY-MM-DD；空串跳过时间止损（§PROD-T1 语义）
	EntryPrice   float64   // 入场价
	HighestPrice float64   // 入场后阶段最高价
	Now          time.Time // 评估时刻（零值不判时间止损）
}

// pctGain 返回 (to-from)/from 的比例涨幅；from<=0 时返回 0。
func pctGain(from, to float64) float64 {
	if from <= 0 {
		return 0
	}
	return (to - from) / from
}

// MovingAvg 返回 bars 末尾 period 根的收盘均线；不足 period 时按可用根数求均（与
// 各战法既有 movingAvg 语义一致：n<period 回退末根收盘）。空表返回 0。
func MovingAvg(bars []data.KLine, period int) float64 {
	n := len(bars)
	if n == 0 || period <= 0 {
		return 0
	}
	if n < period {
		return bars[n-1].Close
	}
	sum := 0.0
	for i := n - period; i < n; i++ {
		sum += bars[i].Close
	}
	return sum / float64(period)
}

// ATR 返回末尾 period 根的日均波幅（TR 简单平均，Wilder 简化版；不足 period 用可用根数）。
// 空表或 period<=0 返回 0。
func ATR(bars []data.KLine, period int) float64 {
	n := len(bars)
	if n == 0 || period <= 0 {
		return 0
	}
	start := n - period
	if start < 1 {
		start = 1
	}
	if start >= n {
		return 0
	}
	sum := 0.0
	cnt := 0
	for i := start; i < n; i++ {
		high := bars[i].High
		low := bars[i].Low
		prevClose := bars[i-1].Close
		tr := math.Max(high-low, math.Max(math.Abs(high-prevClose), math.Abs(low-prevClose)))
		if tr > 0 || high > 0 || low > 0 {
			sum += tr
			cnt++
		}
	}
	if cnt == 0 {
		return 0
	}
	return sum / float64(cnt)
}

// Gain20 返回最近 20 个交易日的收盘涨幅比例（(Close[-1]-Close[-21])/Close[-21]）；
// 不足 21 根时用可用窗口首根；返回 (比例, 是否可得)。
func Gain20(bars []data.KLine) (float64, bool) {
	n := len(bars)
	if n < 2 {
		return 0, false
	}
	baseIdx := n - 21
	if baseIdx < 0 {
		baseIdx = 0
	}
	base := bars[baseIdx].Close
	if base <= 0 {
		return 0, false
	}
	return (bars[n-1].Close - base) / base, true
}

// ConsecutiveBoards 统计末尾连续涨停（连板）数。涨停阈值按代码/名称板感知
// （data.LimitUpPct），容忍 0.2 个百分点四舍五入误差；bars 为已完成 K 线。
// 第二个返回值 ok 表示板宽是否可得：ST 与同板块普通股同档（2026-07-06 起主板 ST 10%），
// 仅板宽异常（limit<=0）返回 (0,false)，调用方必须 fail-closed，
// 不得把 0 当阈值或把 0 当“没有连板”（§DRAGON-UPSTOP-FIX）。
func ConsecutiveBoards(bars []data.KLine, code, name string) (int, bool) {
	limit := data.LimitUpPct(code, name)
	if limit <= 0 {
		return 0, false
	}
	if len(bars) < 2 {
		return 0, true
	}
	threshold := (limit - 0.2) / 100.0
	count := 0
	for i := len(bars) - 1; i >= 1; i-- {
		prev := bars[i-1].Close
		if prev <= 0 {
			break
		}
		if bars[i].Close/prev-1 >= threshold {
			count++
		} else {
			break
		}
	}
	return count, true
}

// Overheated 过热闸：20 日涨幅上限 / 连板上限 / 距 MA20 的 ATR 倍数上限，任一触发返回
// (true, 原因)。三个子闸各自 0=off；原因文案直接进 Evaluation.Reasons。
func Overheated(bars []data.KLine, si *data.StockInfo, cfg GuardConfig) (bool, string) {
	if len(bars) == 0 {
		return false, ""
	}
	if cfg.OverheatMaxGainPct > 0 {
		if gain, ok := Gain20(bars); ok && gain > cfg.OverheatMaxGainPct {
			return true, fmt.Sprintf("overheat_block:20日涨幅%.1f%%>%.1f%%", gain*100, cfg.OverheatMaxGainPct*100)
		}
	}
	if cfg.MaxConsecutiveBoards > 0 && si != nil {
		boards, ok := ConsecutiveBoards(bars, si.Code, si.Name)
		if !ok {
			// §DRAGON-UPSTOP-FIX：连板子闸启用但板宽不可得 ⇒ fail-closed 拦下。
			return true, "板宽不可得：连板过热闸无法判定"
		}
		if boards > cfg.MaxConsecutiveBoards {
			return true, fmt.Sprintf("overheat_block:连板%d>%d", boards, cfg.MaxConsecutiveBoards)
		}
	}
	if cfg.OverheatAtrMult > 0 {
		ma20 := MovingAvg(bars, 20)
		atr := ATR(bars, 14)
		if ma20 > 0 && atr > 0 {
			lastClose := bars[len(bars)-1].Close
			dist := (lastClose - ma20) / atr
			if dist > cfg.OverheatAtrMult {
				return true, fmt.Sprintf("overheat_block:距MA20 %.1f倍ATR>%.1f", dist, cfg.OverheatAtrMult)
			}
		}
	}
	return false, ""
}

// ChaseTooFar 追高闸：(curPrice-signalPrice)/signalPrice > cfg.ChaseMaxGapPct 时返回 true。
// 追高是"不买这个价"，与过热的"不选"分开（§2.4）。
func ChaseTooFar(signalPrice, curPrice float64, cfg GuardConfig) (bool, string) {
	if cfg.ChaseMaxGapPct <= 0 || signalPrice <= 0 || curPrice <= 0 {
		return false, ""
	}
	gap := (curPrice - signalPrice) / signalPrice
	if gap > cfg.ChaseMaxGapPct {
		return true, fmt.Sprintf("chase_block:距信号价%.1f%%>%.1f%%", gap*100, cfg.ChaseMaxGapPct*100)
	}
	return false, ""
}

// LiquidityTooThin 流动性闸：日成交额低于下限时返回 true。
func LiquidityTooThin(si *data.StockInfo, cfg GuardConfig) (bool, string) {
	if cfg.MinAmount <= 0 || si == nil {
		return false, ""
	}
	if si.Amount < cfg.MinAmount {
		return true, fmt.Sprintf("liquidity_block:成交额%.0f<%.0f", si.Amount, cfg.MinAmount)
	}
	return false, ""
}

// FailExit 失败退出（§2.5）：时间止损 + 阶段高点回撤止损。命中返回 ExitResult。
// EntryAt 为空时跳过时间止损（沿用 §PROD-T1 语义）；Now 为零值时同样不判时间。
func FailExit(entry Entry, bars []strategy.KLine, cfg GuardConfig) *strategy.ExitResult {
	if cfg.FailExitDrawdownPct > 0 && entry.HighestPrice > 0 {
		cur := entry.HighestPrice
		if len(bars) > 0 && bars[len(bars)-1].Close > 0 {
			cur = bars[len(bars)-1].Close
		}
		if dd := (entry.HighestPrice - cur) / entry.HighestPrice; dd >= cfg.FailExitDrawdownPct {
			return &strategy.ExitResult{
				Reason:   fmt.Sprintf("失败退出:回撤%.1f%%≥%.1f%%", dd*100, cfg.FailExitDrawdownPct*100),
				Priority: strategy.P2,
			}
		}
	}
	if cfg.FailExitDays > 0 && entry.EntryAt != "" && !entry.Now.IsZero() {
		entryDate, err := time.ParseInLocation("2006-01-02", entry.EntryAt, entry.Now.Location())
		if err == nil {
			days := int(entry.Now.Sub(entryDate).Hours() / 24)
			if days >= cfg.FailExitDays {
				return &strategy.ExitResult{
					Reason:   fmt.Sprintf("失败退出:时间止损%d日≥%d", days, cfg.FailExitDays),
					Priority: strategy.P3,
				}
			}
		}
	}
	return nil
}

// Clamp01 把值夹到 [0,1]（排序分惩罚项共用）。
func Clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// OverheatPenalty 排序分过热惩罚：gain20 从 warn 到 max 线性升到 1；warn/max 任一 <=0 返回 0。
func OverheatPenalty(gain20, warn, max float64) float64 {
	if warn <= 0 || max <= warn {
		return 0
	}
	return Clamp01((gain20 - warn) / (max - warn))
}
