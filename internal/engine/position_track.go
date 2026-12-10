// position_track.go 纸面开仓的止盈/止损映射（C3 遗产，阶段1.2 两本账合一后保留）：
// 模拟盘 fillLocked 成交后由 registry.paperMirror 经 SetMirror 回调写 report 持仓账，
// 本文件仅保留战法→止盈/止损百分比的映射函数供镜像使用（paper 为唯一真实账本，
// rpt 由镜像保持一致 → CheckPositionsExits 离场路径照常生效）。
//
// 各战法默认止盈止损：
//   - dragon（龙头）：止盈 10%，止损 8%（买入后回撤清仓阈值）
//   - double_bump（双响炮）：止盈 15%，止损 8%
//   - n_shape（N形）：止盈 10%，止损 8%（硬止损比例）
//   - dragon_return（龙回头）：止盈 25%，止损 5%
//
// English: TP/SL mapping for paper opens (C3 legacy, kept after the unified-book refactor): after a
// paper fillLocked, registry.paperMirror writes the report holding book via the SetMirror callback.
// Only the strategy→TP/SL percent mapping remains here for the mirror (paper is the single source of
// truth; rpt stays consistent via mirroring so CheckPositionsExits keeps working).
package engine

import (
	"quant-trading-v2/internal/config"
)

// paperOpenTpSl 返回模拟盘镜像开仓的统一止盈/止损百分比（单位：百分数）。
// §统一纪律 E：不再按战法各自默认（龙头10/8、龙回头25/5、动量10/8…），统一走
// rules.paper.discipline 总纪律（**止盈默认 0＝关闭**、止损 −7）；战法自带止盈止损降级为触发通知。
// §14.1（2026-12-10 取消固定止盈）：止盈**不许回落 15**——0 原样透传，镜像写进 report 的
// TakeProfitPct=0，下游 CheckPositionsExits/CheckPositionAlerts 的 `>0` 判据自然关闭止盈腿。
// 止损的兜底保留（止损不是本轮要关的腿）。ATR 动态止损仍由调用方覆盖。
// English: returns the unified TP/SL percent for a paper open (percent units). TP default 0 = disabled
// (§14.1) and must not fall back to 15; SL still falls back to −7. ATR dynamic stop still overrides.
func paperOpenTpSl(disc config.DisciplineConfig) (tp, sl float64) {
	tp = disc.TakeProfitPct // 0＝关闭，原样透传（§14.1：绝不回落 15）
	sl = disc.StopLossPct
	if sl <= 0 {
		sl = 7
	}
	return
}
