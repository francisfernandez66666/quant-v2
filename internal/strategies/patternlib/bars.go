// Package patternlib 是五战法共用的形态判据基础设施（2026-12-16 五战法统一优化）。
//
// 本包只放纯函数：完成 K 过滤、过热/追高/流动性/失败退出守卫、横截面分位与稳健 z。
// 不依赖引擎、不读全局配置、不做 IO，便于 Go 与载体 Python 两侧逐式对齐（Python 侧
// 镜像在 qmt_gateway/rules_guards.py）。
package patternlib

import "quant-trading-v2/internal/data"

// CompleteBars 返回不含"当日未完成 bar"的切片；liveIncomplete=false 时原样返回。
//
// 盘中 attachLiveBar 会把当日实时价合成进末根，此时 high/low/open 只是半日值，
// 用它算振幅/形态/阳线会把半日噪音当成收盘形态（五战法 D1 数据时点缺口）。
// 开关关闭时（closed_bars_only=false）调用方仍可传 false 走旧路径，保证影子可比。
func CompleteBars(kl []data.KLine, liveIncomplete bool) []data.KLine {
	if liveIncomplete && len(kl) > 0 {
		return kl[:len(kl)-1]
	}
	return kl
}

// LastClosed 返回最后一根已完成 bar；无可用时返回零值+false。
func LastClosed(kl []data.KLine, liveIncomplete bool) (data.KLine, bool) {
	bars := CompleteBars(kl, liveIncomplete)
	if len(bars) == 0 {
		return data.KLine{}, false
	}
	return bars[len(bars)-1], true
}
