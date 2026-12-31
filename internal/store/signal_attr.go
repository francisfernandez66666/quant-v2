// signal_attr.go —— 信号腿身份的单点归因（§SIGNAL-ATTRIBUTION，2026-12-03）。
//
// 为什么必须单点：同一条成交在四处被展示（持仓页建议、台账、成交流水、盒侧契约），
// 每处各写一套前缀解析，必然出现"持仓页说减仓、台账说 manual"的两本账。
// 这里只回答两件事：**这条 signal_id 属于哪条腿（kind）**、**腿的中文名是什么**。
// 战法名不在这里拼——那要走 combat_agent.StrategyDisplayName（唯一口径），由展示层拼。
//
// 三类 id 形状（book.KeyForDay 的定义，改之前先看 book/book.go:40）：
//
//	buy:<裸码>:<战法>:<日>
//	sell:<裸码>:<腿>:<日>          （腿 = 止损/止盈/减仓/m8/tp/tt…）
//	t0:<裸码>:<方向>:<日>:<seq>     （方向 = buy_first / sell_first）
//
// English: single source of truth for signal-leg identity; display names are composed by callers
// (strategy Chinese name comes from combat_agent.StrategyDisplayName).
package store

import "strings"

// 腿类型（signal_kind）常量：前端按这些值分组/配色，不要用中文名做程序判断。
const (
	SignalKindBuyStrategy   = "buy_strategy"    // 战略买入/加仓
	SignalKindSellStop      = "sell_stop"       // 止损
	SignalKindSellTP        = "sell_tp"         // 止盈（含卖半）
	SignalKindSellTPClear   = "sell_tp_clear"   // 止盈清剩余
	SignalKindSellReduce    = "sell_reduce"     // 减仓
	SignalKindSellIdleExit  = "sell_idle_exit"  // 低波持仓分批离场（IX）
	SignalKindSellHighChurn = "sell_high_churn" // 高换手自动卖出（HC，§P2-ATTR）
	SignalKindSellFactor    = "sell_factor"     // 形态/因子战法卖出
	SignalKindSellLegacy    = "sell_other"      // 认不出腿类的卖出（m8/其它），不冒充
	SignalKindTBuy          = "t_buy"           // 做 T 买入腿（正 T 首腿 / 反 T 买回）
	SignalKindTSell         = "t_sell"          // 做 T 卖出腿（反 T 首腿 / 正 T 配对）
	SignalKindManual        = "manual"          // 人工/无法归因
)

// 价格来源（signal_price_source）：前端据此标注"这个价是精确的还是按线推的"。
const (
	SignalPriceSignal    = "signal"   // 云端下单时点的信号原值（orders 写入，最可信的一档）
	SignalPriceExact     = "exact"    // 载体备注回传（probe 通过后才有）
	SignalPriceLine      = "line"     // 按当日烘焙触发线推导
	SignalPriceTDecision = "decision" // T 开腿决策价
	SignalPriceMissing   = "missing"  // 取不到
)

// signalPriceSourceRank 信号价来源的可信度秩（数值越大越可信）。
// §ORDER-ATTR（2026-12-15）：委托状态回报合并 signal_* 时用于「来源不降级」——
// 仅当来值来源秩严格高于现值来源秩才允许覆盖价格与来源；同秩不覆盖。
// 合法来源只有 signal / exact / line / decision / missing 五档，未知串按 0 处理（最不可信）。
func signalPriceSourceRank(source string) int {
	switch source {
	case SignalPriceSignal:
		return 5
	case SignalPriceExact:
		return 4
	case SignalPriceLine:
		return 3
	case SignalPriceTDecision:
		return 2
	case SignalPriceMissing:
		return 1
	}
	return 0
}

// SignalKindOf 从 signal_id 解析腿类型；认不出返回 manual（不猜）。
func SignalKindOf(signalID string) string {
	ns, _, leg, _ := splitSignalID(signalID)
	switch ns {
	case "buy":
		return SignalKindBuyStrategy
	case "sell":
		switch strings.ToLower(strings.TrimSpace(leg)) {
		case "sl", "stop_loss", "止损":
			return SignalKindSellStop
		case "tp", "take_profit", "止盈":
			return SignalKindSellTP
		case "tt", "take_profit_clear", "清仓止盈":
			return SignalKindSellTPClear
		case "rd", "reduce", "减仓":
			return SignalKindSellReduce
		case "idle_exit", "低波离场":
			return SignalKindSellIdleExit
		case "hc", "high_churn", "高换手卖出":
			return SignalKindSellHighChurn
		case "m8":
			return SignalKindSellLegacy
		default:
			// 形态/因子战法的卖出腿：短码已由载体备注反解成 buy:... 之外的前缀时，
			// 这里只做保守归类，具体战法名由调用方从短码映射。
			if leg != "" {
				return SignalKindSellFactor
			}
			return SignalKindSellLegacy
		}
	case "t0":
		// t0:<码>:buy_first|sell_first:<日>:<seq>：首腿方向决定买卖，但配对腿方向相反，
		// 仅凭 id 分不出"这是首腿还是配对腿"——因此统一按方向归类为买/卖腿，
		// 前端展示时再叠加"正T/反T"（来自 TRoundLive.Dir）。
		if strings.EqualFold(strings.TrimSpace(leg), "buy_first") {
			return SignalKindTBuy
		}
		if strings.EqualFold(strings.TrimSpace(leg), "sell_first") {
			return SignalKindTSell
		}
		return SignalKindManual
	}
	return SignalKindManual
}

// SignalLegName 腿的中文名（展示层直接用；与 SignalKindOf 一一对应）。
func SignalLegName(kind string) string {
	switch kind {
	case SignalKindBuyStrategy:
		return "买入"
	case SignalKindSellStop:
		return "止损"
	case SignalKindSellTP:
		return "止盈"
	case SignalKindSellTPClear:
		return "止盈清仓"
	case SignalKindSellReduce:
		return "减仓"
	case SignalKindSellIdleExit:
		return "低波离场"
	case SignalKindSellHighChurn:
		return "高换手卖出"
	case SignalKindSellFactor:
		return "战法卖出"
	case SignalKindSellLegacy:
		return "卖出"
	case SignalKindTBuy:
		return "做T买入腿"
	case SignalKindTSell:
		return "做T卖出腿"
	}
	return "手工"
}

// SignalLabelOf 一次性回答「这条 signal_id 是哪条腿、腿的中文名、战法稳定键」。
//
// 为什么不把战法中文名也拼在这里（与方案 §2.4 第 5 条的 `(kind,label,reason)` 签名有意偏离）：
// `combat_agent` 依赖 `strategy_engine`，而 `strategy_engine` 依赖 `store` ⇒ store 反向 import
// `combat_agent` 会立刻成环。这里只返回**稳定键**（`buy:` 的第 3 段，如 `dragon`/`fac_160`），
// 中文显示名由调用方走 `combat_agent.StrategyDisplayName`（唯一口径）拼；卖出腿的"来源战法"
// 属于持仓入场战法，store 也拿不到（要读 real_positions），同样由调用方补。
// `reason` 需要读当日 signal_records 文件，store 没有数据目录，也不在此包内做文件 IO。
//
// English: answers leg kind + Chinese leg name + strategy stable key. The strategy DISPLAY name and
// the signal `reason` are deliberately left to the caller (combat_agent / disk read) to avoid a
// store→combat_agent import cycle and file IO inside the store package.
func SignalLabelOf(signalID string) (kind, legName, strategyKey string) {
	kind = SignalKindOf(signalID)
	legName = SignalLegName(kind)
	if kind == SignalKindBuyStrategy {
		if _, _, leg, _ := splitSignalID(signalID); leg != "" {
			strategyKey = leg
		}
	}
	return kind, legName, strategyKey
}

// splitSignalID 拆 `<ns>:<code>:<leg>:<day>[:<seq>]`；t0 的 leg 是方向、sell 的 leg 是腿类。
// 认不出形状时返回空，由调用方落 manual。
func splitSignalID(signalID string) (ns, code, leg, day string) {
	parts := strings.Split(strings.TrimSpace(signalID), ":")
	if len(parts) < 4 {
		return "", "", "", ""
	}
	return strings.ToLower(parts[0]), parts[1], parts[2], parts[3]
}
