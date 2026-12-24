// pattern_pool.go — §PATTERN-TPOOL（2026-12-04）形态战法的 T 池可占用额。
// 2026-12-24：龙头/N 形/双凸三类形态战法享有池资格（patternStrategyKey 唯一名单；
// 2026-12-16 §1.5 曾收窄为两类，2026-12-24 owner 裁决恢复 double_bump）。
//
// owner 口径：`T仓 = 总资产 − max(动态, 战略) − 形态战法超额`，形态战法**不另开**一条仓位通道，
// 它只是把「实际战略净额超过动态/战略预留的那部分」从 T 池里扣掉，然后允许形态战法把这部分
// 买进来。所以这里**不引入任何新算式**：
//
//	pool = A − max(D, S, StratNet)      // StratNet ≤ max(D,S) 时与旧值逐字节相同
//
// 唯一算式住在 internal/book.TPoolRoomOf（T 腿与战略门共用同一个产出点）；
// 本函数是薄包装，只做参数搬运——任何"顺手就地重算"（哪怕逐值等价）都是第二本账，
// 门禁 §300 第 8 条盯着这件事。
package engine

import "quant-trading-v2/internal/book"

// patternPoolRoom 返回形态战法可额外占用的 T 池余额（负数按 0，由 book 侧夹）。
//
// 形参名用 tl（tLiveBook 的缩写）而不是 book：internal/engine 已 import internal/book，
// 形参叫 book 会把包名遮蔽掉，函数体里就调不到 book.TPoolRoomOf。
func patternPoolRoom(total, ms, tm, ceiling, ramp float64, tl tLiveBook, stratNet float64) float64 {
	return book.TPoolRoomOf(book.TPoolInput{
		Total:    total,
		Ceiling:  ceiling,
		MS:       ms,
		TM:       tm,
		Ramp:     ramp,
		BuyLeg:   tl.BuyLegValue,
		SellLeg:  tl.SellLegValue,
		StratNet: stratNet,
	})
}
