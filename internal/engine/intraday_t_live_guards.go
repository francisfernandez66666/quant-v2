// intraday_t_live_guards.go：自 intraday_t_live.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package engine

import (
	"fmt"
	"math"
	"strings"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/trading"
)

// tLMinLot 取"非负候选"里的最小值；全是负数（＝该维度不可得）返回 0，调用方按 0 处理成不放行。
// 为什么不用现成的 sort/math.Min：调用点传的是三个不同来源的量（可卖量/单票帽/总量帽余量），
// 任一读不到时是 -1 而不是 0——0 在这里是合法值（"就是不能再卖"），必须与"没读数"区分开。
// English: min over non-negative candidates; -1 means "reading unavailable" and is skipped, so an
// all-(-1) input returns 0 — the caller treats "no reading" as "no room", never as a free pass.
func tLMinLot(vals ...int) int {
	best := -1
	for _, v := range vals {
		if v < 0 {
			continue
		}
		if best < 0 || v < best {
			best = v
		}
	}
	if best < 0 {
		return 0
	}
	return best
}

// tLOpenOrderStatus 委托是否仍可能继续成交（与 store.SumOpenSellQty 的同名口径同源）。
func tLOpenOrderStatus(status string) bool {
	switch status {
	case "已报", "部成", "已报待撤", "部成待撤", "未报", "待报":
		return true
	default:
		return false
	}
}

func tLRound2(v float64) float64 { return math.Round(v*100) / 100 }

// tLRound3 三位小数：分时均线类读数要能看出分厘差，两位会把 V 抹成现价。
func tLRound3(v float64) float64 { return math.Round(v*1000) / 1000 }

// tLRound4 四位小数：参与率常在 0.01% 量级（B1/B4 的观察量），两位会把整列抹成 0。
func tLRound4(v float64) float64 { return math.Round(v*10000) / 10000 }

// tLLegName 做 T 一腿的显示名。战法名前缀由持仓页拼（那里有持仓账本），
// 委托行只落"哪条腿"——本层拿不到底仓战法，就不在这里凭空补一个。
func tLLegName(dir string) string {
	if strings.EqualFold(dir, tLDirSell) {
		return "做T卖出腿"
	}
	return "做T买入腿"
}

func tLPrevCloseOf(q *data.StockInfo) float64 {
	if q == nil {
		return 0
	}
	if q.PrevClose > 0 {
		return q.PrevClose
	}
	return q.Close
}

func tLFirstNonEmpty(vals ...string) string {
	for _, s := range vals {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// tLPremiumPct 委托价相对分时均线的溢价%（orders 归因列，与战略买入同口径）；V 不可得时留 0。
func tLPremiumPct(orderPrice, v float64, ok bool) float64 {
	if !ok || v <= 0 {
		return 0
	}
	return tLRound2((orderPrice - v) / v * 100)
}

func tLOrderID(res *trading.OrderResult) string {
	if res == nil {
		return ""
	}
	return res.OrderID
}

func orDashTL(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// splitTLStep 把 "step4 xxx" 拆成 (step4, xxx)，供留痕按步骤归一（§8.9）。
func splitTLStep(s string) (string, string) {
	if i := strings.Index(s, " "); i > 0 {
		return s[:i], s[i+1:]
	}
	return "step?", s
}

// tLFeeBufferPctDefault 冻结款费用缓冲的兜底值（与 paper.TParams.FeeBufferPct 的出厂值同数）：
// 配置层给不出该值时用它，而不是给 0——0 缓冲会让"差几毛钱买不回"变成一次半态。
const tLFeeBufferPctDefault = 0.6

// ── §W-09 行情门：形态门（入口）+ 量能门（逐票）────────────────────────────────
//
// 两道门回答的是同一个问题的两面："现在这种行情该不该做 T"。
// 现有的 MS 数值门（MinMarketScale / SellEnvMinMarketScale）与大盘急跌门**都留着**，
// 它们管的是"该买多少"与"今天是不是在砸"，表达不了"盘整还是趋势"——
// 牛市里 MS 可以很高（该重仓但不该做 T），震荡市里 MS 也可以中等（该做 T）。

// regimeBlock 行情门·形态（§W-09）：只有盘整行情才做 T；牛/熊一律关闭。
//
// **弃权而不是 fail-closed**：读数为空串（T 行情门关 / 状态机从未产生读数）时放行并出声。
// 若空串按"不通过"处理，默认配置下所有账号的 T 会立刻全停，而现象是"T 不做了"
// 这种最难归因的形态。owner 关掉状态机是显式选择，不能反过来把 T 永久关死。
// 反过来 `default` 分支（未知状态字符串）必须 fail-closed——那不是"没配"，是"配了但值不认识"。
//
// 读数来源是 **T 专属字段** MarketState/MarketStateAt（来自 tRegimeNow，不是定权的 lastMarketState）。
// 读后者等于把 enhance.market_state_enabled 这个全局开关重新绑回 T 门上。
//
// 本函数只管**入口**（不开新腿）。出口由 accelReason 的 "regime" 分支负责，动作是**配平**
// 不是"结掉"——熊市里把正 T 腿结掉＝少卖一笔等量底仓＝敞口反而变大（§W-09「两个出口」）。
// 两个函数共用同一个读数与新鲜度门，但**不许合并**：合并就会有人把"结掉"当成"配平"。
func (r *tLiveRound) regimeBlock() string {
	st, at := r.p.MarketState, r.p.MarketStateAt
	if st != "" && (at.IsZero() || r.now.Sub(at) > tRegimeStale) {
		r.st.noteBlock("step0", fmt.Sprintf(
			"行情门弃权：市场状态读数过期（%q，%.0f 分钟前，票 %d/%d）——主循环可能已停",
			st, r.now.Sub(at).Minutes(), r.p.MarketStateVotes, r.p.MarketStateVotesTotal), "")
		return ""
	}
	switch st {
	case tLRegimeRange:
		// 票数不足时状态机已把结论降级成 range（research/market_state.go 的安全阀）——放行结论不变，
		// 但要留一行，否则复盘时分不清"真震荡"和"票太少"。这就是 owner 第 3 条裁决的全部落地。
		// **零票单独一条**：votes==0 是兜底 range（状态机无任何有效输入），比 2/6 更不可信、
		// 也更安静。写成 `votes > 0 && ...` 就会把它静默放行，于是"数据源全挂"看起来像"真震荡"。
		switch {
		case r.p.MarketStateVotes == 0:
			r.st.noteBlock("step0", "行情门放行（**零票**：状态机无任何有效输入 ⇒ 这是兜底 range，不是真震荡）——先查炸板池/指数斜率/广度数据源", "")
		case r.p.MarketStateVotes < tRegimeMinVotes:
			r.st.noteBlock("step0", fmt.Sprintf(
				"行情门放行（研判质量不足：票 %d/%d < %d ⇒ 状态机已降级为 range，非真震荡）",
				r.p.MarketStateVotes, r.p.MarketStateVotesTotal, tRegimeMinVotes), "")
		}
		return ""
	case tLRegimeBear:
		if r.p.SidePolicyEnabled && r.p.SidePolicyMode == "bear" {
			return ""
		}
		return fmt.Sprintf("行情门：市场状态=%s，非盘整行情不做 T", st)
	case tLRegimeBull:
		return fmt.Sprintf("行情门：市场状态=%s，非盘整行情不做 T", st)
	case "":
		r.st.noteBlock("step0", "行情门弃权：T 行情门已关（t.regime_gate_enabled=false）或读数从未产生，牛熊关闭 T 未生效", "")
		return ""
	default:
		return fmt.Sprintf("行情门：未知市场状态 %q，按不做 T 处理（fail-closed）", st)
	}
}

// volumeBlock 行情门·量能（§W-09）：放量的票不做 T。
//
// 读数不可得 ⇒ 不做该票的 T——与流动性前置同一纪律（"读不到"不按"没放量"放行）。
// 与 minuteBasis 的降级**刻意不同**（分钟链自己取不到只降级、不拦）：那条是**校验腿**，
// 这条是**准入判据**。判据缺了就不能判"通过"，校验腿缺了只是少一道复核。
//
// 只收 code、不收 q：量比是"当日累计量 ÷ 20 日均量"，累计量从读数源里取（与快照同源），
// 这里再传一个 q 会让后人以为用的是 q.Volume 直算（那样就不折算时间窗了，早盘的放量永远测不出来）。
func (r *tLiveRound) volumeBlock(code string) string {
	if r.p.VolRatioMax <= 0 {
		return "" // 0 合法＝不设该条（整条门的开关）
	}
	if r.p.VolRatio == nil {
		return "量比读数无源（未接 VolRatio），按不过处理"
	}
	ratio, ok := r.p.VolRatio(code)
	if !ok || ratio <= 0 {
		return "量比读数不可得，按不过处理"
	}
	if ratio >= r.p.VolRatioMax {
		return fmt.Sprintf("放量：折算量比 %.2f ≥ %.2f（放量行情不做 T）", ratio, r.p.VolRatioMax)
	}
	return ""
}

// ── §W-06-R4 盘中加速配平（三个触发源、一个出口）────────────────────────────────
//
// 三个触发源共用一个出口，因为**动作完全相同**：发第二腿、回到开腿前的敞口、不等价差。
// 分开写三份判断只会让"到底谁触发的"在日志里分不清，而复盘时这三个的成本完全不同
// （止损是成本、让位信号是成本、行情翻转是成本，但成因不同，混在一起会得出错误结论）。

// roundSpreadPctNow 假设此刻按 price 平掉本笔 T，这笔 T 的价差率（%）与本金。
// ok=false：首腿未成交 / 本金 ≤ 0（没有"这笔 T"可算）。
//
// 口径（§W-06-R4 v3，owner 2026-10-29 22:40 定调「做 T 的唯一口径是价差」）：
//
//	价差   = 卖额 − 买额（已配平部分按成交价、未配平部分按 price 折算）
//	本金   = 首腿成交额（正 T 用买额、反 T 用卖额）
//	价差率 = 价差 / 本金 × 100
//
// **不含费用**。费用模型是 fillPnl 的事，混进来就变成第二份口径（v2 版就是这么被推翻的）：
// 门禁 #21 与 ACC-16 一起钉住"本函数体不得出现 roundFee / 费率常量"。
// 正反 T 同一算式：卖额−买额 对两侧都成立，不需要按方向分分支（v1 版两条分支、符号相反，
// 抄反一个就静默失效，那是它被废掉的原因）。
func (r *tLiveRound) roundSpreadPctNow(rnd *TRoundLive, price float64) (pct, notional float64, ok bool) {
	if rnd == nil || price <= 0 {
		return 0, 0, false
	}
	matched := rnd.BuyFilled
	if rnd.SellFilled < matched {
		matched = rnd.SellFilled
	}
	var buyAmt, sellAmt float64
	if rnd.Dir == tLDirBuy {
		if rnd.BuyFilled <= 0 || rnd.BuyPrice <= 0 {
			return 0, 0, false
		}
		buyAmt = rnd.BuyPrice * float64(rnd.BuyFilled)
		sellAmt = rnd.SellPrice*float64(matched) + price*float64(rnd.BuyFilled-matched)
		notional = buyAmt
	} else {
		if rnd.SellFilled <= 0 || rnd.SellPrice <= 0 {
			return 0, 0, false
		}
		sellAmt = rnd.SellPrice * float64(rnd.SellFilled)
		buyAmt = rnd.BuyPrice*float64(matched) + price*float64(rnd.SellFilled-matched)
		notional = sellAmt
	}
	if notional <= 0 {
		return 0, 0, false
	}
	return (sellAmt - buyAmt) / notional * 100, notional, true
}

// accelReason 该腿此刻是否值得"跳过价差门、立即配平"（§W-06-R4 v3）。
// 返回 ""（照常等价差）/ "stop"（本笔价差率跌破止损线）/ "verdict"（有卖出裁决）/
//
//	"regime"（行情已离开 range）。
//
// 这里**只读**，不判"该不该卖"：裁决的生成是 combat_agent 的事，行情判定是状态机的事。
// T 层再判一次"该不该卖"就是第二份卖出逻辑（门禁 #25 钉住本函数不得引 combat_agent/Disposal）。
//
// 腿龄门只加在 "stop" 上（防开腿瞬间的报价抖动被当成止损），不加在 verdict/regime 上——
// 刚开腿就出现裁决或行情翻转，正是最该立刻配平的情形。
func (r *tLiveRound) accelReason(rnd *TRoundLive, price float64) string {
	if rnd == nil {
		return ""
	}
	// S1：本笔止损。与入口的"止损线"同口径（纯价差率），且必须先过**止血门 + 腿龄门**。
	// 止血（!p.Enabled）期间不许走这条：§8.11.5 的止血是"停开新腿、在途腿照常收摊"，
	// 而"因为亏到线主动卖底仓"是一个**新动作**。漏了这个判断 ⇒ ACC-4 红。
	// 注意 verdict/regime 在止血期间**仍然生效**——它们不是止损，是"回到开腿前"。
	if r.p.Enabled && r.p.RoundStopPct > 0 && r.olderThan(rnd, tLPremiseGrace) {
		if pct, _, ok := r.roundSpreadPctNow(rnd, price); ok && pct <= -r.p.RoundStopPct {
			return paper.TAccelStop
		}
	}
	// S2：卖出裁决（TTL 5min，tSellVerdictActive 内部判）。
	if r.e != nil && r.e.tSellVerdictActive(rnd.Code) {
		return paper.TAccelVerdict
	}
	// S3：行情翻转。与 regimeBlock 同一读数、同一新鲜度门（过期的 bear 不许拿来配平）。
	st, at := r.p.MarketState, r.p.MarketStateAt
	if st != "" && !at.IsZero() && r.now.Sub(at) <= tRegimeStale {
		if st == "bull" || (st == "bear" && !(r.p.SidePolicyEnabled && r.p.SidePolicyMode == "bear")) {
			return paper.TAccelRegime
		}
	}
	return ""
}

// premiseGone 盘中"必须改终态"的判定（§W-06-R4 v3）。返回 ("", "") 表示"继续按 T 处理"。
//
// **只处理 P3（熔断日反 T）**：那是"买回通道被关、配平做不了"的情形，只能转战略减仓。
// 其余三个触发源（stop/verdict/regime）都是"提前配平"，在 accelReason 里，不走这里。
// **不许把它们留一份在这里**——那就有两个入口，同一 tick 里会抢同一笔腿；
// 更致命的是写在这里的动作是"结掉"（不卖底仓），熊市里等于**敞口变大**（§W-09「两个出口」）。
//
// 守卫（每一条都是资损方向）：
//  1. 尾盘（force=true）⇒ 不判：尾盘那条路是为"不隔夜"设计的，动作与文案都不同；
//  2. 第二腿在途 ⇒ 不判（撤单与成交有竞态，早转会造无主成交）；
//  3. 腿龄 < tLPremiseGrace ⇒ 不判（报价抖动 + 成交回填延迟会拿错价格基准）；
//  4. t.enabled=false 的止血轮 ⇒ 不判（止血停新动作，不是提前结掉在途腿）。
func (r *tLiveRound) premiseGone(rnd *TRoundLive) (state, why string) {
	if r.force || !r.p.Enabled || r.hasPendingPair(rnd) || !r.olderThan(rnd, tLPremiseGrace) {
		return "", ""
	}
	// P3：熔断日。尾盘的 allowBuyBack 对 dayBlocked 一律封买回通道，盘中不提前封会自相矛盾
	// （同一笔腿"盘中买回、尾盘不许买回"）。只对反 T：正 T 在熔断日提前结掉＝不卖底仓＝敞口更大。
	if rnd.Dir == tLDirSell && r.dayBlocked && rnd.SellFilled > 0 {
		return tLStatusUnwound, "盘中收摊：熔断日买回通道关闭 ⇒ 反T卖腿转战略减仓（与尾盘 allowBuyBack 的 dayBlocked 分支同口径）"
	}
	return "", ""
}

// tLAccelSuffix 失败文案的加速标签后缀（§W-06-R4）。空标签返回空串，
// 于是非加速路径的既有文案**逐字不变**（ACC-12 的反向断言依赖这一点）。
func tLAccelSuffix(accelTag string) string {
	if accelTag == "" {
		return ""
	}
	return "（accel=" + accelTag + "）"
}
