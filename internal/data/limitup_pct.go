package data

import "quant-trading-v2/internal/assetclass"

// LimitUpPct §R6 P1-4 分板块涨停近似阈值（百分比）——全系统唯一权威实现。
// 此前口径散落且不一致：paper.LimitUpPct 已分板块，但龙头战法 F1 封板判定硬编码 `>9.5%`
// （主板假设）——北交所 30% 板下 10% 远未封板却被误判"触及涨停"，导致 BJ 龙头误发信号。
// 现统一收敛到 data：模拟盘封板拒买（paper）、实盘 autoPlace 封板拒买（engine）、回测开盘即封板
// 判定（btreplay costOpenAtLimitUp）、龙头 F1 封板判定（dragon）均消费同一口径。
//
// 返回：双创（30/68 开头）→19.9、北交所（4/8/92 开头）→29.9、主板→9.9；
// 2026-07-06 起沪深主板 ST/*ST 涨跌幅限制为 10%（双创 ST 20%、北交 ST 30%），
// ST 与同板块普通股同值，不再按名称返回 0/4.9；权威 stk_limit/instrument 仍优先供精确板价。
// （English: authoritative board-aware limit-up threshold (%). Unified here so the paper/auto-place/
// backtest seal guards and the dragon F1 seal check share one semantic — fixing the old hardcoded 9.5
// that misread a 30% BJ board.）
// 板块归属的**写法表**集中在此（2026-11-05，§DERIVE-CARRIER-1105 补）。
//
// 为什么要把它们从 switch 里拿出来：载体（QMT 内置策略 / 本地执行器）移植同一条判准时，
// 需要的是"哪几个前缀算宽幅板、哪几个算北交所、ST 用什么字样认"这三张**表**，
// 而不是四档百分比——它自己也要按前缀分档。以前这些写法只活在 switch 的字面量里，
// 载体侧要么抄一份（抄对了也是两本账：改一处另一处不跟着动），要么自己猜。
// 现在判据与导出读的是同一组常量，改一次两边一起动。
// English: the board-spelling tables (ST marker, wide-board and BSE prefixes) are named here
// so the carrier reads the very same table this switch decides on.
// §POSITION-LAYER B1（2026-12-02）：三张写法表与四档幅度**已上收到 `internal/assetclass`**，
// 这里只保留同名包级变量转调，保证 derive 链（derive_carrier.go）与门禁锚点不动。
// 单点真源在 assetclass.STMarker / WideBoardPrefixes / BSEBoardPrefixes / LimitPct ——
// 决策链改一次，载体与门禁一起动；回潮在 data 里再写一份字面量会被 §288 ② 计数锁咬住。
const limitUpMarkerST = assetclass.STMarker

var limitUpWidePrefixes = assetclass.WideBoardPrefixes()

var limitUpBsePrefixes = assetclass.BSEBoardPrefixes()

// LimitUpPct 返回该代码对应的默认涨停幅度（%）：主板 10%、创业板/科创板 20%、北交所 30%；
// ST/*ST 与同板块普通股同档（2026-07-06 起沪深主板 ST 为 10%），不再宣称 ST 5%/4.9%。
// 实现已上收到 assetclass.LimitPct（B1 单点化），本函数保留名字与全部调用点。
func LimitUpPct(code, name string) float64 {
	return assetclass.LimitPct(code, name)
}
