// sizing.go — §DYN-SIZE 动态仓位合成器（纯函数，无 IO）。
//
// 口径（docs/DYN_SIZE_FINAL_PLAN_20261016.md §2.3~§2.4）：
//
//	BuyScale  = clamp( min( Π权重因子 , m_上限因子1 , m_上限因子2 , ... ) , Floor , Cap )
//	Downgrade = 任一硬拦因子命中（情绪冰点 / 风险档Red / 个股LLM利空且风险档≥Yellow / 连续止损熔断）
//
// 为什么分层而不是纯连乘：权重类因子各自回答"这件事让仓位该多大"，乘性叠加是自然的；
// 上限类因子回答"不能超过某条线"，而波动高与相关性高往往是同一件事的两个投影，连乘会把同一
// 风险惩罚两次。故上限类各自算一个 0~1 乘子后**取 min**（沿用 pysystemtrade risk_overlay 的
// `mult = limit / max(limit, risk)`）。
//
// 弃权纪律：任何"不可得"的输入（NaN / 空串 / 0 / 日历未加载）→ 该因子**不进合成**，
// 既不当作 0 也不当作中性——把"未知"当"安全"是这套合成最危险的失败模式。
//
// English: §DYN-SIZE pure sizing synthesizer. Layered: weight/inclination factors multiply,
// risk-cap factors each yield a 0..1 multiplier and the smallest wins. Missing inputs abstain
// (never treated as 0 or as a neutral 1.0).
package signalctl

import (
	"fmt"
	"math"
	"strings"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
)

// 情绪相位常量（与 internal/data 的 DetectEmotionPhaseV2 输出一致；此处用字面量避免 signalctl
// 依赖整个 data 包）。冰点为硬拦，退潮/背离/高潮为金额权重。
const (
	phaseIce     = "冰点"
	phaseRetreat = "退潮"
	phaseDiverge = "背离"
	phaseClimax  = "高潮"
)

// SizingResult 动态仓位合成结果。
//
//   - Scale：建议缩放系数（基准态恒 1.0；已 clamp 到 [Floor, Cap]）；
//   - MarketScale：市场组因子 + 账户级上限 → 决定**目标总仓位**与 T 仓额度（§DYN-SIZE v4 §1.4）。
//     它刻意不含任何个股因子：账户级的「目标仓位」必须是一个逐票不漂移的数，
//     否则同一轮里 A 票质量高就能把全账户的目标抬起来，日内 T 池也无从定义。
//   - StockScale：个股组因子 → **只决定这一笔的大小**，不参与目标仓位；
//   - MissingKeyInput：关键市场读数（市场状态 / 情绪相位 / 大盘指数）任一弃权。
//     弃权因子不进合成 ⇒ 连乘结果偏向 1.0，而新模型里 1.0＝目标满仓 —— 数据盲区会比熊市（0.15）更激进。
//     因此这条命中时 MarketScale 封顶 0.50（owner 2026-10-26：「关键指标缺失时默认半仓」）。
//   - Downgrade：true=命中硬拦因子，调用方应把买入信号降级为 hold（不执行）；
//   - Reasons：命中的因子与取值（留痕/前端 tooltip）。
//
// English: the synthesis result — the legacy Scale (clamped, 1.0 in the baseline) plus the v4 split:
// MarketScale (market factors + account caps → target total position and the T quota), StockScale
// (stock factors → this trade's size only) and MissingKeyInput (any key market reading abstained →
// target capped at 0.50, because abstentions would otherwise lean the product toward 1.0 = full).
type SizingResult struct {
	Scale float64 `json:"scale"`
	// MarketFactor 纯市场组因子（仅市场组 8 因子聚合，夹 [Floor, Cap]，不含任何账户 cap）。
	// T 池/环境门/单票额度/资金帧 market_factor/账号 t_macro.market_factor 消费它。
	MarketFactor float64 `json:"market_factor,omitempty"`
	// MarketScale 有效动态仓位缩放：纯市场聚合 × 上限类（仅 riskBudgetCap）× 盲区帽；不含账户回撤。
	// 战略目标、单笔 BuyScale、PerTradePct、资金帧有效 market_scale 消费它。
	MarketScale float64 `json:"market_scale,omitempty"`
	// AccountScale 仅本账号 drawdownCap 的独立读数（0=关闭/不可得），不参与任何合成。
	AccountScale    float64 `json:"account_scale,omitempty"`
	StockScale      float64 `json:"stock_scale,omitempty"`
	MissingKeyInput bool    `json:"missing_key_input,omitempty"`
	// MissingKeyDims 缺的到底是哪几维（市场状态/情绪相位/大盘指数），§INDEX-BLIND（2026-11-02）补的出口。
	// 为什么不算重复：MissingKeyInput 只回答"封顶没封顶"，回答不了"该去查谁"。
	// 11-02 现网整天封顶半仓，而三键里掉的是大盘指数——这句话当时只能靠对时间线反推，
	// 因为 applyMissingKeyCap 明明算出了 missing，出口却只剩一枚 bool 和拼进 Reasons 的字符串。
	// English: which key readings are absent (not merely that some are) — the bool answers
	// "capped?", this answers "go check what".
	MissingKeyDims []string `json:"missing_key_dims,omitempty"`
	Downgrade      bool     `json:"downgrade,omitempty"`
	// FlowBlend §FLOW-BLEND 后置金额乘子（0.80~1.20，默认 1.0=中性）。
	// 三项（大盘/板块资金流、相对放量）合成后的**总幅度**恒定封顶 ±20%，
	// 只在单笔金额占比出口乘，不进定权因子组（避免幂平均稀释/Cap 截断）。缺值=1.0。
	FlowBlend float64 `json:"flow_blend,omitempty"`
	// TargetMultiplier 只作用于战略目标 room；MarketScale 与 T 额度不变。
	TargetMultiplier float64 `json:"target_multiplier,omitempty"`
	// TimeRamp D7（2026-11-25）：动态目标的分时释放因子（0.35/0.50/0.70/1.00）。
	// 它乘在 min(MS×TM, 天花板) **之外**，只决定"此刻放出多少"，不改规模语义；
	// T 额度与单笔基础比例都不消费它（fundsTargetCurRoom 恒 1.0）。
	// English: time-of-day release factor on the MS-derived target (D7).
	TimeRamp float64 `json:"time_ramp,omitempty"`
	// SidePolicyMode/Level/StyleWeight 供决策留痕与执行层复盘。
	SidePolicyMode  string   `json:"side_policy_mode,omitempty"`
	SidePolicyLevel int      `json:"side_policy_level,omitempty"`
	StyleWeight     float64  `json:"style_weight,omitempty"`
	Reasons         []string `json:"reasons,omitempty"`
	// §SECTOR-FACTOR P2 只读标量（**没有任何计算路径**，只供留痕与观察期分析）。
	// SectorObserve 只在该笔走 observe 分支时为真；SectorFactor/KellyFactor 用以数弃权率与相关性。
	// English: P2 read-only scalars for the sector factor; they never feed any computation.
	SectorState   string  `json:"sector_state,omitempty"`
	SectorFactor  float64 `json:"sector_factor,omitempty"`
	SectorObserve bool    `json:"sector_observe,omitempty"`
	KellyFactor   float64 `json:"kelly_factor,omitempty"`
}

// BuyScale 单笔金额缩放（新模型口径）＝ MarketScale × StockScale。
//
// 为什么不用 Scale：Scale 在 power_mean 模式下是「组间幂平均」，把市场和个股两件事折成一个数，
// 无法回答「这只票差所以少买」与「市场差所以总仓位低」的区别；新仓位模型必须分开相乘。
// 代价（如实登记）：power_mean 模式下 MS×SS 比组间幂平均更严 ⇒ 单笔更小（安全侧），
// 而目标仓位用 MS（幂平均后的市场组值），符合 owner「按因子综合决定」的裁决方向。
//
// English: per-trade scale in the v4 model = MarketScale × StockScale; Scale stays a blended number
// (power-mean across groups in v3 mode) and can neither define an account-level target nor keep the
// per-stock effect separate.
func (s SizingResult) BuyScale() float64 {
	if s.MarketScale <= 0 || s.StockScale <= 0 {
		return s.Scale // 兜底：调用方拿到的是未拆分的老结果
	}
	return s.MarketScale * s.StockScale
}

// PerTradePct 单笔占比的生效值（owner 2026-10-27：「单笔占比按因子在 10%~30% 之间动」）。
//
//	eff = lo + (hi − lo) × k，k = MarketScale × StockScale（已有读数，不新造因子）
//	再硬夹 [lo, hi]（并先把 lo/hi/k 各自收进合法区间）
//
// 为什么这样映射：k=0（因子全灭）退到下限 lo——极端弱势仍允许按最小单位买（开不开仓由
// 其它闸决定）；k=1（全因子中性以上）到上限 hi；中间线性，不引入新自由度。
// 为什么必须硬夹：k 是多因子连乘，历史上出现过 >1（配置手滑）与负值（弃权分支返回异常）；
// 这是资金参数，越界必须由本函数兜住，而不是"相信上游"。
// 为什么要上下限两个数：只有下限时因子再好也只买 10%（小账户切出一堆碎单）；
// 只有上限时弱市也满额——两端都要钉住。
// English: effective per-trade share = lo + (hi−lo)×(MS×SS), clamped into [lo,hi].
func PerTradePct(marketScale, stockScale, lo, hi float64) float64 {
	return PerTradePctOf(marketScale*stockScale, lo, hi)
}

// PerTradePctOf 已知**合成因子 k**（= BuyScale = MarketScale × StockScale）时的单笔占比。
//
// 为什么要这个入口：纸面通道（paper.dynamicPaperQtyLocked）拿到的只有信号上带下来的
// BuyScale 一个数，拆不出 MS/SS；若让它自己写 `lo + (hi−lo)×k`，本公式就有两份实现，
// 日后调映射（例如改成幂函数）必然漏改一处——纸面与实盘的单笔差一倍，而两本账的收益曲线
// 都还是"正常"的，这种漂移最难发现。所以拆出 k 版，PerTradePct 只是它的薄包装。
//
// 入参归一化（lo/hi 区间、k 夹到 [0,1]、出口再夹一次）全部在这里，两个入口共享同一套护栏。
// English: the k-based entry point — paper only has BuyScale and cannot split MS/SS, so the mapping
// lives here once and PerTradePct is a thin wrapper over it.
func PerTradePctOf(k, lo, hi float64) float64 {
	// 两端先各自收进合法区间：≤0 回落出厂值，>0.50 一律钳到半仓（单笔不过半仓是硬边界）。
	// 这一步必须在下限/上限比较之前做，否则"lo=0.8, hi=0.9"会先被当成合法区间再双双钳掉，
	// 收敛结果依赖判断顺序（那种顺序依赖正是配置类缺陷的温床）。
	if lo <= 0 {
		lo = 0.10
	}
	if lo > 0.50 {
		lo = 0.50
	}
	if hi <= 0 {
		hi = 0.30
	}
	if hi > 0.50 {
		hi = 0.50
	}
	if hi < lo {
		hi = lo // 区间反了：抬上限而不是压下限，保证"配置错了也不会把单笔缩成 0"
	}
	// k = 市场组×个股组（都在 (0,1]）：越界一律夹到 [0,1]，负值是弃权分支返回异常的形态。
	if k < 0 {
		k = 0
	}
	if k > 1 {
		k = 1
	}
	// 线性映射 + 出口再夹一次：入参合法时这是恒等，入参异常时保证返回值永远落在 [lo,hi]。
	eff := lo + (hi-lo)*k
	if eff < lo {
		eff = lo
	}
	if eff > hi {
		eff = hi
	}
	return eff
}

// ComputeSizing §DYN-SIZE 主入口：对一条买入信号算动态仓位缩放。
//
// 纯函数：同一 (Regime, Signal) 必得同一结果，可 100% 单测。基准态（全部因子未命中）恒返回
// Scale=1.0 / Downgrade=false，与改造前逐字一致。
//
// English: the pure entry point. Baseline (no factor fires) always returns Scale=1.0 / no downgrade.
func ComputeSizing(r Regime, sig combat_agent.Signal) SizingResult {
	cfg := r.SizeCfg
	if cfg.Floor <= 0 || cfg.Cap <= 0 {
		cfg = cfg.WithDefaults() // 防御：调用方忘了 WithDefaults 也不会算出 0
	}

	// 1. 硬拦因子：命中即降级（不进连乘，避免"既降级又缩额"的双重惩罚）。
	if down, why := sizingHardBlock(r, sig, cfg); down {
		// 硬拦时目标仓位仍要给一个可读数：MarketScale 取地板（这笔不买，但账户级 T 池要能算），
		// StockScale 取中性 1.0（个股维度未参与）。
		return SizingResult{Scale: cfg.Floor, MarketFactor: cfg.Floor, MarketScale: cfg.Floor,
			AccountScale: drawdownCap(r.Account, cfg), StockScale: 1.0,
			Downgrade: true, Reasons: []string{why}}
	}

	// §DYN-SIZE-v3：分组幂平均口径。旧 product 路径原样保留在下方，供回滚与逐字回归。
	// English: v3 grouped power-mean path; the legacy product path below is kept byte-identical
	// for rollback and regression.
	if cfg.ModeOf() == "power_mean" {
		return computeSizingPowerMean(r, sig, cfg)
	}

	// 2. 权重/倾向类：乘性连乘 Π（弃权因子直接跳过）。
	// 同时按组分别求值（§1.4 拆分）：`w` 保持与改造前**逐字一致**的连乘顺序与理由文案，
	// pm/ps 只用于导出 MarketScale / StockScale，不参与 Scale 的计算。
	w := 1.0
	pm, ps := 1.0, 1.0
	var reasons []string
	mul := func(name string, v float64, market bool) {
		if v <= 0 {
			return // 弃权
		}
		w *= v
		if market {
			pm *= v
		} else {
			ps *= v
		}
		if v != 1.0 {
			reasons = append(reasons, fmt.Sprintf("%s×%.2f", name, v))
		}
	}
	// 组归属：市场组＝情绪/状态/风险档/宏观期/宏观前瞻/节前/大盘跌幅/广度（"今天这种行情该持多少"）；
	// 个股组＝质量/强度/波动/LLM/净流入（"这只票该买多少"）。分组是 §1.4 的根：
	// 只有市场组能决定目标仓位，个股因子不得逐票拖动账户级读数。
	mul("信号质量", qualityFactor(sig), false)
	mul("信号强度", kellyFactor(sig.Confidence, cfg), false)
	mul("个股波动率", volFactor(sig, cfg), false)
	mul("情绪相位", emotionFactor(r.EmotionPhase, cfg), true)
	mul("市场状态", stateFactor(r, cfg), true)
	mul("风险档", tierFactor(r.RiskTier, cfg), true)
	mul("宏观影响期", macroWindowFactor(r, cfg), true)
	mul("宏观前瞻", macroLeadFactor(r, cfg), true)
	mul("节前", holidayFactor(r.Holiday, cfg), true)
	mul("大盘跌幅", indexFactor(r.IndexChangePct, cfg), true)
	mul("LLM利空", llmFactor(sig, cfg), false)
	mul("广度", breadthFactor(r.BreadthUpRatio, cfg), true)
	// §FLOW-FACTOR：5 日净流入（主）+ 当日净流入（辅，幅度减半）→ 买入乘子。
	// 与信号质量/强度等同为个股组维度；比值未解析（0）→ 弃权，不进连乘。
	// English: 5-day (primary) and same-day (secondary) net-inflow buy multipliers; abstain when unresolved.
	mul("5日净流入", flow5DFactor(sig, cfg), false)
	mul("当日净流入", flowTodayFactor(sig, cfg), false)

	// 3. 上限类：各自 0~1 乘子取 min（不连乘——同一风险不得双罚）。
	// §DYN-SIZE v4：**总仓位上限（totalPosCap）移出合成**——它在新模型里是"目标仓位"的定义本身
	// （Tgt＝总资产×min(MarketScale,1)），再当乘子用会让同一个数罚两次，且半仓时恒等于 1.0 拦不住。
	// m 的初值必须是 +Inf 而不是 1.0：上限类只**向下**约束，若初值取 1.0 会把权重类的进攻档
	// （>1.0）一并压回 1.0，"允许进攻档 cap=1.15" 就永远不可达。
	// English: totalPosCap left the synthesis (it now defines the target, so as a multiplier it would
	// double-penalize and never bind at half position). m starts at +Inf, not 1.0 — caps only
	// constrain downward, and a 1.0 start would silently clip the attack tier (>1.0).
	m := math.Inf(1)
	for _, c := range []struct {
		name string
		v    float64
	}{
		{"风险预算", riskBudgetCap(r, cfg)},
	} {
		if c.v <= 0 {
			continue // 未启用/不可得 → 弃权
		}
		if c.v < m {
			m = c.v
		}
		if c.v < 1.0 {
			reasons = append(reasons, fmt.Sprintf("%s×%.2f", c.name, c.v))
		}
	}

	// 4. 分层合成 + 地板/上限。Scale 与改造前逐字一致（回归锁盯这里）。
	scale := math.Min(w, m)
	if scale < cfg.Floor {
		scale = cfg.Floor
		reasons = append(reasons, "触地板")
	}
	if scale > cfg.Cap {
		scale = cfg.Cap
		reasons = append(reasons, "触上限")
	}

	// 5. §1.4 拆分读数：纯市场因子（不含任何账户 cap）/ 有效 MarketScale（仅 riskBudgetCap）/ 账户读数和个股组。
	market := clampGroup(pm, m, cfg)
	marketFactor := clampF(pm, cfg.Floor, cfg.Cap)
	stock := clampGroup(ps, math.Inf(1), cfg)
	res := SizingResult{Scale: scale, MarketFactor: marketFactor, MarketScale: market,
		AccountScale: drawdownCap(r.Account, cfg), StockScale: stock, Reasons: reasons}
	applyMissingKeyCap(r, cfg, &res)
	return res
}

// clampGroup 把一个组值（再套账户上限 cap）夹到 [Floor, Cap]。
// 上限类只属于市场组：权益回撤与风险预算都是"账户级"约束，不该出现在个股缩放里。
// English: clamp a group value with the account caps into [Floor, Cap]; caps belong to the market
// group only (drawdown and risk budget are account-level, never per-stock).
func clampGroup(v, cap float64, cfg config.SizingConfig) float64 {
	if v > cap {
		v = cap
	}
	return clampF(v, cfg.Floor, cfg.Cap)
}

// applyMissingKeyCap §1.4 覆盖检查：关键市场读数弃权 → 目标封顶 0.50 并留痕。
//
// 只算三个"没它就不知道今天该持多少"的读数：市场状态机、情绪相位、大盘指数。
// 广度缺失（NaN）**不算弃权**——它已按 BreadthMissingScale 做小百分比降权（§N6-RISK 裁决），
// 再计一次就是同一件事罚两次。
//
// English: the three readings that define "how much to hold today"; breadth is deliberately excluded
// (it already takes its own haircut, counting it here would double-penalize one gap).
func applyMissingKeyCap(r Regime, cfg config.SizingConfig, res *SizingResult) {
	var codes []string
	// 只在"该维度被启用却拿不到读数"时计缺失；owner 主动关掉维度不算盲区（见 Regime 的 *Enabled 注释）。
	if r.MarketStateEnabled && r.MarketState == "" {
		codes = append(codes, MissingDimMarketState)
	}
	if r.EmotionEnabled && r.EmotionPhase == "" {
		codes = append(codes, MissingDimEmotionPhase)
	}
	if math.IsNaN(r.IndexChangePct) {
		codes = append(codes, MissingDimIndexChange)
	}
	if len(codes) == 0 {
		return
	}
	res.MissingKeyInput = true
	// 深拷贝一份：调用方（资金帧、决策快照、告警取值）会各自持有这枚切片，
	// 直接暴露内部 slice 就等于允别人在后面 append 时改到本函数的语义。
	res.MissingKeyDims = append([]string(nil), codes...)
	// 机读码进 JSON，人读标签进 Reasons：同源一张表（missingDimLabel），两处各写中文必漂。
	labels := make([]string, 0, len(codes))
	for _, c := range codes {
		labels = append(labels, missingDimLabel(c))
	}
	// 封顶值用常量而非配置：这条是数据盲区的安全垫，不给"放宽成 0.9"的口子（§8.8 之外的少数硬编码）。
	if cap := missingKeyTargetCap; res.MarketScale > cap {
		res.MarketScale = cap
	}
	if cap := missingKeyTargetCap; res.MarketFactor > cap {
		res.MarketFactor = cap
	}
	res.Reasons = append(res.Reasons, fmt.Sprintf("关键输入缺失(%s)→目标封顶%.0f%%",
		strings.Join(labels, "|"), missingKeyTargetCap*100))
}

// 三枚关键读数的机读码（§INDEX-BLIND：进 JSON、进告警文案、进前端标签的唯一口径）。
const (
	MissingDimMarketState  = "market_state"
	MissingDimEmotionPhase = "emotion_phase"
	MissingDimIndexChange  = "index_change"
)

// missingDimLabel 机读码 → 现场人读的中文名。新增维度只改这一处，Reasons 与卡片不会分家。
func missingDimLabel(code string) string {
	switch code {
	case MissingDimMarketState:
		return "市场状态"
	case MissingDimEmotionPhase:
		return "情绪相位"
	case MissingDimIndexChange:
		return "大盘指数"
	}
	// 未知码原样回显：宁可得出一句看不懂的文案，也不许编一个中文维度名指错处置方向。
	return code
}

// missingKeyTargetCap 关键市场读数缺失时的目标仓位封顶（0.50＝半仓，owner 2026-10-26 裁决）。
const missingKeyTargetCap = 0.50

// MissingKeyTargetCap 同一枚封顶值的导出读数：出声腿（§DYN-BLIND 日志与告警文案）要报"封顶到多少"，
// 而自己再写一份 0.50 就是"同一个量在两个地方各算一遍"——那正是本仓锤过的双账形态。
// English: exported view of the same cap so logging/alerting never re-declares the constant.
func MissingKeyTargetCap() float64 { return missingKeyTargetCap }

// sizingFactor 一个已求值的仓位因子（v<=0 表示弃权）。
// English: one evaluated sizing factor; v<=0 means abstain.
type sizingFactor struct {
	name string
	v    float64
}

// powerMean 幂平均：p=0 退化为几何平均；空集返回 1.0（中性）。
// 公式：((Σv_i^p)/n)^(1/p)。只接受 v>0，调用方负责过滤弃权。
// English: power mean; p=0 is the geometric mean and an empty set is neutral (1.0).
func powerMean(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 1.0
	}
	if p == 0 {
		prod := 1.0
		for _, v := range vals {
			prod *= v
		}
		return math.Pow(prod, 1/float64(len(vals)))
	}
	sum := 0.0
	for _, v := range vals {
		sum += math.Pow(v, p)
	}
	return math.Pow(sum/float64(len(vals)), 1/p)
}

// sizingGroup 对一组因子做幂平均并套组 floor；返回组值和可读理由。
// 组内全部弃权 → 组值 1.0（不奖不罚），理由明确写"无"。
// English: power-mean one factor group, apply its floor, and return a readable reason.
// An all-abstain group is neutral (1.0) and says so explicitly.
func sizingGroup(name string, floor float64, factors []sizingFactor, p float64) (float64, string) {
	vals := make([]float64, 0, len(factors))
	parts := make([]string, 0, len(factors))
	for _, f := range factors {
		if f.v <= 0 {
			continue
		}
		vals = append(vals, f.v)
		if f.v != 1.0 {
			parts = append(parts, fmt.Sprintf("%s×%.2f", f.name, f.v))
		}
	}
	if len(vals) == 0 {
		return 1.0, fmt.Sprintf("%s:无→1.00", name)
	}
	g := powerMean(vals, p)
	floored := false
	if floor > 0 && g < floor {
		g = floor
		floored = true
	}
	if len(parts) == 0 {
		parts = append(parts, "中性")
	}
	reason := fmt.Sprintf("%s:%s→%.3f", name, strings.Join(parts, "|"), g)
	if floored {
		reason += "(触地板)"
	}
	return g, reason
}

// computeSizingPowerMean v3 合成：市场组/个股组各自幂平均，再组间幂平均；上限类仍取 min。
// English: v3 synthesis — market and stock groups each power-meaned, then combined; caps still min.
func computeSizingPowerMean(r Regime, sig combat_agent.Signal, cfg config.SizingConfig) SizingResult {
	p := cfg.PowerPOf()
	market := []sizingFactor{
		{"情绪相位", emotionFactor(r.EmotionPhase, cfg)},
		{"市场状态", stateFactor(r, cfg)},
		{"风险档", tierFactor(r.RiskTier, cfg)},
		{"宏观影响期", macroWindowFactor(r, cfg)},
		{"宏观前瞻", macroLeadFactor(r, cfg)},
		{"节前", holidayFactor(r.Holiday, cfg)},
		{"大盘跌幅", indexFactor(r.IndexChangePct, cfg)},
		{"广度", breadthFactor(r.BreadthUpRatio, cfg)},
	}
	// P2 的 observe 读数要复用同一个标量，先抓成局部变量（§4.2）。
	// English: capture Kelly as a local so the P2 observe reading can reuse the same scalar.
	kf := kellyFactor(sig.Confidence, cfg)
	stock := []sizingFactor{
		{"信号质量", qualityFactor(sig)},
		{"信号强度", kf}, // 原逻辑不变，只是换了变量名
		{"个股波动率", volFactor(sig, cfg)},
		{"LLM利空", llmFactor(sig, cfg)},
		// §FLOW-FACTOR：两个净流入维度同属个股组（都是"这只票本身"的证据）。
		// 5 日是主、当日是辅（当日档位幅度减半）；未解析 → 0，sizingGroup 按弃权跳过。
		{"5日净流入", flow5DFactor(sig, cfg)},
		{"当日净流入", flowTodayFactor(sig, cfg)},
	}
	// §SECTOR-FACTOR：板块四象限（只吃离散 state，不吃 rps20 —— 后者与战法动量同源）。
	// 弃权（开关关/无读数）返回 0；真开进组成为第 7 项；observe 只算读数、绝不进组。
	// 唯一形状是**条件 append**：P2 的 observe 必须"照算但不进 vals"，写死在字面量里就没法在
	// 不改 StockScale 的前提下取读数（§4.2）。
	// English: sector quadrant is a pure std factor; on => 7th element, observe => compute-only.
	sectorOn := cfg.SectorFactorOn()
	sectorObs := !sectorOn && cfg.SectorFactorObserveOn()
	sf := 0.0
	if sectorOn {
		sf = sectorFactor(sig, cfg)
		stock = append(stock, sizingFactor{"板块", sf})
	} else if sectorObs {
		sf = sectorFactorRaw(sig, cfg.SectorFactorAmpOf()) // ★ 必须走 raw：走 sectorFactor 在 enabled=false 下恒 0
	}
	mg, mr := sizingGroup("市场组", cfg.GroupFloor("market"), market, p)
	sg, sr := sizingGroup("个股组", cfg.GroupFloor("stock"), stock, p)
	raw := powerMean([]float64{mg, sg}, p)
	reasons := []string{mr, sr, fmt.Sprintf("组间→%.3f", raw)}

	// 上限类仍取 min（与旧路径同口径：只向下约束，不连乘）。
	// §DYN-SIZE v4：总仓位上限已移出合成（改为目标仓位定义），此处只剩权益回撤与风险预算。
	m := math.Inf(1)
	for _, c := range []struct {
		name string
		v    float64
	}{
		{"风险预算", riskBudgetCap(r, cfg)},
	} {
		if c.v <= 0 {
			continue
		}
		if c.v < m {
			m = c.v
		}
		if c.v < 1.0 {
			reasons = append(reasons, fmt.Sprintf("%s×%.2f", c.name, c.v))
		}
	}

	scale := math.Min(raw, m)
	if scale < cfg.Floor {
		scale = cfg.Floor
		reasons = append(reasons, "触地板")
	}
	if scale > cfg.Cap {
		scale = cfg.Cap
		reasons = append(reasons, "触上限")
	}
	// 拆分读数：mg（含 riskBudgetCap）→ MarketScale 决定目标仓位；纯 mg → MarketFactor；sg → StockScale。
	res := SizingResult{
		Scale:         scale,
		MarketFactor:  clampF(mg, cfg.Floor, cfg.Cap),
		MarketScale:   clampGroup(mg, m, cfg),
		AccountScale:  drawdownCap(r.Account, cfg),
		StockScale:    clampGroup(sg, math.Inf(1), cfg),
		Reasons:       reasons,
		SectorFactor:  sf,
		SectorObserve: sectorObs,
		KellyFactor:   kf,
	}
	// §SECTOR-FACTOR P2：state 名只能反查，不能从 Meta 拿（Meta 只装 delta）。
	// 反查必须**先确认 delta 查得到**（ok==true）再反查——否则 delta=0 会被误标成 latent
	// （弃权与 latent 的 delta 都是 0，正是 §3.3 铁律 3 要守住的坑）。
	// English: reverse-lookup the state name only after the delta lookup succeeds (0 is ambiguous).
	if dv, ok := metaDelta(sig.Meta, MetaSectorQuadrantDelta); ok {
		if name, k := SectorStateOfDelta(dv); k {
			res.SectorState = name
		}
	}
	applyMissingKeyCap(r, cfg, &res)
	return res
}

// sizingHardBlock 硬拦因子判定：命中即降级为 hold（不进金额连乘）。
// English: hard-block factors — a hit downgrades the buy to hold instead of scaling it.
func sizingHardBlock(r Regime, sig combat_agent.Signal, cfg config.SizingConfig) (bool, string) {
	// 情绪冰点：整体无承接，买入一律不执行（与既有 applyRiskTier 的动作降级同向）。
	if r.EmotionPhase == phaseIce {
		return true, "情绪冰点"
	}
	// 风险档 Red：默认**不硬拦**，由 tier_scales.Red（默认 0.30）收束仓位 + 信号层置信度门槛；
	// 只有 red_block_new_buy=true（应急阀）才整笔拒绝。owner 2026-10-21：收束优先，不全拒。
	// English: Red is not a hard block by default — it scales size via tier_scales.Red and the
	// confidence gate; only the explicit red_block_new_buy emergency switch rejects outright.
	if r.RiskTier == combat_agent.RiskTierRed && r.RedBlockNewBuy {
		return true, "风险档Red禁止新开仓"
	}
	// 个股 LLM 利空 且 风险档≥Yellow：个股有负面事件、大盘也在收紧 → 硬拦。
	if sig.D1Blocked && (r.RiskTier == combat_agent.RiskTierYellow || r.RiskTier == combat_agent.RiskTierRed) {
		return true, "个股LLM利空+风险档≥Yellow"
	}
	// 连续止损熔断（freqtrade StoplossGuard 语义）：回看窗内止损达阈值 → 暂停新开仓。
	if cfg.StoplossGuardCount > 0 && r.Account.WindowStopLosses >= cfg.StoplossGuardCount {
		return true, fmt.Sprintf("连续止损熔断(%d次)", r.Account.WindowStopLosses)
	}
	// 长假前最后一日禁止新开仓（owner 风险偏好项，默认关）。
	if cfg.HolidayBlockNewOn() && isLongHolidayLastDay(r.Holiday) {
		return true, "长假前最后一日禁止新开仓"
	}
	// §FLOW-QUADRANT 四象限硬闸（owner 裁决6）：禁抄底(熊+放量+posRel高)/禁加仓(牛+缩量+posRel高)。
	// 量比字段 r.RYest/r.RMa5 为 NaN（探针未回/当日无数据）时 DecideQuadrant 归平量→Neutral，
	// 硬闸 fail-open 不误伤；Reduce(减仓)是卖出动作，不在这里拦，走卖出侧独立通道。
	// 2026-12-01 黄金坑回购期：14:00 后侧策略不再控制买入，这道闸与载体
	// flow_quadrant_block 同义，必须同步放行；其余硬闸保持原样。
	if !SideBuyFullRelease(r.AsOf) {
		qd := DecideQuadrant(QuadrantInput{
			MarketState: r.MarketState, TotalPosPct: r.Account.TotalPosPct,
			TargetPosPct: r.MaxPosPct, RYest: r.RYest, RMa5: r.RMa5,
		})
		if qd.Decision == QuadrantBlockBuy {
			return true, "四象限硬闸(" + qd.Reason + ")"
		}
	}
	return false, ""
}

// ── §DYN-SIZE 卖出加权（L1/L2/L3，方案 §2.5） ──────────────────────────────────────

// 卖出加权档位常量。"" = 未命中（卖出裁决走基准口径，与改造前逐字一致）。
const (
	// SellBoostL1 只标注：理由/级别升级 + 消息中心高亮，不改判定。
	SellBoostL1 = "L1"
	// SellBoostL2 缩短确认窗 + 单源利空即算 dual（owner 裁决的默认档）。
	// 旧的"取消延持"随 §SELL-LEG-GUARD D-8 退役（延持整个没了，信号改为挪线）。
	SellBoostL2 = "L2"
	// SellBoostL3 L2 全部 + 把"首触止损未深破半平"升级为全平（trim→close，扩大自动卖出面）。
	// owner 2026-10-16 明示授权（此前按裁决范围只到 L2，该档曾与 L2 同真属刻意的灰度预留）。
	SellBoostL3 = "L3"
)

// ComputeSellBoost 计算卖出加权档位（纯函数）。
//
// 需求（owner 原话）："宏观事件来临或者大盘情绪不佳 → 买入降权、卖出加权"、"节假日或周末前
// 最后一两个交易日严买入宽卖出"。触发条件任一命中即加权（全部列出，便于审计归因）：
//
//  1. 情绪相位 ∈ {冰点, 退潮}——整体无承接；
//  2. 风险档 ∈ {Red, Yellow}——系统性风险；
//  3. 大盘跌幅 ≤ −2%——集体资金出逃；
//  4. 节前窗口（周末/小长假/长假的节前第 1~2 个交易日）——防假期砸盘；
//  5. 账户连续止损熔断（回看窗内止损达阈值）——自己的实亏最直接；
//  6. 宏观事件影响期内且影响等级 high。
//
// 返回 ("", nil) 的三种情形：总开关关 / 档位显式关（off/none/0）/ 无触发。全部"不可得"读数
// （NaN / 空串 / 日历未加载）一律**不触发**——卖出加权是"更早离场"的授权，不能凭未知给出。
//
// English: sell-boost tier from any of six triggers. A disabled master switch, an explicit off, or
// no trigger all return "". Missing readings never trigger — this authorizes an earlier exit, so
// "unknown" must not be spent as if it were risk.
func ComputeSellBoost(r Regime) (string, []string) {
	cfg := r.SizeCfg
	if !cfg.EnabledOn() {
		return "", nil // 总开关关（账号级显式关闭）：零行为变更
	}
	if cfg.Floor <= 0 || cfg.Cap <= 0 {
		cfg = cfg.WithDefaults()
	}
	lvl := cfg.SellBoostLevelOf()
	if lvl == "" {
		return "", nil // 显式关闭
	}
	reasons := sellBoostTriggers(r, cfg)
	if len(reasons) == 0 {
		return "", nil
	}
	return lvl, reasons
}

// sellBoostTriggers 逐条判定卖出加权触发条件，返回命中说明（空=未命中）。
// English: evaluates each sell-boost trigger and returns the fired ones.
func sellBoostTriggers(r Regime, cfg config.SizingConfig) []string {
	var out []string
	if r.EmotionPhase == phaseIce || r.EmotionPhase == phaseRetreat {
		out = append(out, "情绪相位="+r.EmotionPhase)
	}
	switch r.RiskTier {
	case combat_agent.RiskTierRed, combat_agent.RiskTierYellow:
		out = append(out, "风险档="+r.RiskTier)
	}
	// 大盘跌幅：NaN=读数不可得 → 不触发；零值（快照未装配）=0 > −2 → 自然不触发。
	if !math.IsNaN(r.IndexChangePct) && r.IndexChangePct <= -2 {
		out = append(out, fmt.Sprintf("大盘%.1f%%", r.IndexChangePct))
	}
	// 节前：只在有效节前窗内（与 holidayFactor 的 PreHolidayN<=2 门同口径）；日历未加载不触发。
	if h := r.Holiday; h.CalendarLoaded && h.ClosedRun >= 2 && h.PreHolidayN >= 1 && h.PreHolidayN <= 2 {
		out = append(out, fmt.Sprintf("节前第%d日(休市%d天)", h.PreHolidayN, h.ClosedRun))
	}
	if cfg.StoplossGuardCount > 0 && r.Account.WindowStopLosses >= cfg.StoplossGuardCount {
		out = append(out, fmt.Sprintf("连续止损%d次", r.Account.WindowStopLosses))
	}
	for _, e := range r.MacroEvents {
		if e.InWindow && e.Impact == "high" {
			out = append(out, "宏观事件影响期:"+e.Title)
			break // 只记一条，避免同轮多事件刷屏
		}
	}
	return out
}

// SellBoostApplies 该档位是否达到 L2（缩短确认窗 / 单源利空即算 dual）。
// English: whether the tier reaches L2 (shorter confirm window, single-source bear counts as dual).
func SellBoostApplies(lvl string) bool { return lvl == SellBoostL2 || lvl == SellBoostL3 }

// SellBoostEscalatesTrim 该档位是否把"首触止损未深破的半平"升级为全平（trim→close，L3 独有）。
// 与 SellBoostApplies 分成两个函数是刻意的：L2/L3 共享判定面，只有 L3 加码，调用点要能分别
// 断言"没到 L3 就不许动 trim"。
// English: whether the tier escalates the first-touch half-trim into a full close (L3 only).
// Kept separate from SellBoostApplies so call sites can assert "below L3 the trim is untouched".
func SellBoostEscalatesTrim(lvl string) bool { return lvl == SellBoostL3 }

// qualityFactor 个股信号质量（归一化权重）：复用 research.SignalQualityTable 的 Weight 输出。
// 引擎把该权重解析后写入 Signal.QualityWeight（<=0 = 未解析 → 弃权）。
// 表本身已 ±10% 限幅，这里再兜一层防越界配置。
// English: per-signal quality weight (from SignalQualityTable, resolved by the engine onto the
// signal); <=0 means unresolved → abstain.
func qualityFactor(sig combat_agent.Signal) float64 {
	if sig.QualityWeight <= 0 {
		return 0
	}
	return clampF(sig.QualityWeight, 0.9, 1.1)
}

// kellyFactor 个股信号强度 → Fractional Kelly 缩放。
//
// f = λ(2p−1)（López de Prado 半凯利），λ 默认 0.5。本层把 edge=(2p−1)∈[0,1] 线性映射到
// [0.6, 1.15]：`mult = clamp(0.6 + λ·edge·1.1, 0.6, 1.15)`——λ=0.5、p=1.0 恰好触 1.15 上限。
// p < KellyMinProb（默认 0.52）视为无优势 → 固定 0.6。p<=0（置信度不可得）→ 弃权。
// English: signal strength → fractional-Kelly scale; λ controls aggression; p<min → no edge (0.6).
func kellyFactor(p float64, cfg config.SizingConfig) float64 {
	if p <= 0 {
		return 0 // 置信度不可得 → 弃权
	}
	if p < cfg.KellyMinProb {
		return 0.6 // 无优势：不因"低置信"而完全放弃，但显著缩额
	}
	edge := 2*p - 1
	if edge < 0 {
		edge = 0
	}
	if edge > 1 {
		edge = 1
	}
	return clampF(0.6+cfg.KellyLambda*edge*1.1, 0.6, 1.15)
}

// volFactor 个股波动率（vol targeting）：低波动股放大、高波动股缩小。
// 直接复用信号上已携带的 ATR14（Signal.ATR 的注释原文即"供仓位管理与动态止损参考"），
// 零新增上游成本。ATR/现价 不可得 → 弃权。
// English: volatility targeting from the ATR already carried on the signal; missing → abstain.
func volFactor(sig combat_agent.Signal, cfg config.SizingConfig) float64 {
	if sig.ATR <= 0 || sig.Price <= 0 {
		return 0
	}
	atrPct := sig.ATR / sig.Price * 100
	if atrPct <= 0 {
		return 0
	}
	return clampF(cfg.VolTargetPct/atrPct, cfg.VolClampLo, cfg.VolClampHi)
}

// emotionFactor 情绪相位金额权重（冰点已走硬拦，此处不处理）。
// English: emotion-phase money weight (冰点 is handled by the hard block).
func emotionFactor(phase string, cfg config.SizingConfig) float64 {
	if phase == "" || phase == phaseIce {
		return 0 // 空=弃权；冰点=硬拦（防御性跳过）
	}
	if v, ok := cfg.EmotionScales[phase]; ok {
		return v
	}
	return 0 // 未知相位 → 弃权（不当作中性）
}

// stateFactor 市场状态金额权重。**只用离散状态档**，不再乘 MaxPosPct——后者由同一状态机派生，
// 二次相乘属"同一风险双罚"（方案 §5 测试锁明确禁止）。
// English: market-state weight from the discrete state only; MaxPosPct is deliberately excluded
// (it derives from the same state machine — multiplying again would double-penalize one risk).
func stateFactor(r Regime, cfg config.SizingConfig) float64 {
	if r.MarketState == "" {
		return 0 // 状态机关闭 → 弃权
	}
	if v, ok := cfg.StateScales[r.MarketState]; ok {
		return v
	}
	return 0
}

// tierFactor 风险档金额权重。空档=已知中性 1.0；Red 默认 0.30（可配），不再返回 0——
// 硬拦只走 sizingHardBlock 且需 red_block_new_buy=true。
// English: risk-tier money weight. Empty = neutral; Red defaults to 0.30 (configurable), never 0
// here — hard blocking lives only in sizingHardBlock behind red_block_new_buy.
func tierFactor(tier string, cfg config.SizingConfig) float64 {
	switch tier {
	case combat_agent.RiskTierRed:
		if v, ok := cfg.TierScales[combat_agent.RiskTierRed]; ok {
			if v <= 0 {
				return 0 // 显式 0/脏值 = 该维弃权（进化器可关；默认 0.30 只在缺键时生效）
			}
			return v
		}
		return 0.30
	case combat_agent.RiskTierYellow:
		if v, ok := cfg.TierScales["Yellow"]; ok {
			return v
		}
		return 0
	}
	return 1.0
}

// macroWindowFactor 宏观事件影响期缩放（取最严的一条）。无影响期事件 → 弃权。
// English: macro impact-window scale (the strictest event wins); no in-window event → abstain.
func macroWindowFactor(r Regime, cfg config.SizingConfig) float64 {
	worst := 0.0
	for _, e := range r.MacroEvents {
		if !e.InWindow {
			continue
		}
		v, ok := cfg.MacroWindowScales[e.Impact]
		if !ok {
			continue
		}
		if worst == 0 || v < worst {
			worst = v
		}
	}
	return worst
}

// macroLeadFactor 宏观事件**前瞻**缩放：事件前 N 个**交易日**渐进收仓（取最严的一条）。
//
//	DaysToEvent==0（事件当日）→ MacroEventDayScale（默认 0.30）
//	1 ≤ DaysToEvent ≤ MacroLeadDays → MacroLeadCurve[MacroLeadDays − DaysToEvent]
//	   （默认 [T-5 0.90, T-4 0.85, T-3 0.80, T-2 0.70, T-1 0.50]）
//
// 距离必须是**交易日**：跨周末/长假用自然日会把国庆 8 天算成 8 个"交易日"（方案 §5 测试锁）。
// English: forward-looking macro scaling by trading-day distance (T-day 0.30, then the curve);
// natural-day distance is a bug across weekends/long holidays.
func macroLeadFactor(r Regime, cfg config.SizingConfig) float64 {
	worst := 0.0
	for _, e := range r.MacroEvents {
		d := e.DaysToEvent
		var v float64
		switch {
		case d == 0:
			v = cfg.MacroEventDayScale
		case d >= 1 && d <= cfg.MacroLeadDays:
			idx := cfg.MacroLeadDays - d
			if idx >= 0 && idx < len(cfg.MacroLeadCurve) {
				v = cfg.MacroLeadCurve[idx]
			}
		}
		if v <= 0 {
			continue
		}
		if worst == 0 || v < worst {
			worst = v
		}
	}
	return worst
}

// isLongHolidayLastDay 是否长假前最后一个交易日（用于"禁止新开仓"硬拦）。
// English: whether today is the last trading day before a long holiday.
func isLongHolidayLastDay(h HolidayWindow) bool {
	return h.CalendarLoaded && h.ClosedRun >= 5 && h.PreHolidayN == 1
}

// holidayFactor 节前因子：周末严买入（0.85）、小长假（节前1日 0.70 / 2日 0.85）、
// 长假（节前1日 0.40 / 2日 0.60 / 3日 0.75）。日历未加载 → **弃权**（绝不把未知当普通日）。
// English: pre-holiday factor — weekend 0.85, short break 0.70/0.85, long break 0.40/0.60/0.75;
// calendar not loaded → abstain (never treat "unknown" as a normal day).
func holidayFactor(h HolidayWindow, cfg config.SizingConfig) float64 {
	if !h.CalendarLoaded {
		return 0
	}
	if h.PreHolidayN <= 0 {
		return 1.0 // 已知普通日
	}
	key := ""
	switch {
	case h.ClosedRun >= 5: // 长假
		if h.PreHolidayN <= 3 {
			key = fmt.Sprintf("long%d", h.PreHolidayN)
		}
	case h.ClosedRun >= 3: // 小长假
		if h.PreHolidayN <= 2 {
			key = fmt.Sprintf("small%d", h.PreHolidayN)
		}
	case h.ClosedRun == 2: // 周末
		// 只在"周末前最后一两个交易日"生效：PreHolidayN 是从今日起连续可交易的天数，
		// 周二时该值为 4（周二/三/四/五）——若不加此门，周末因子会从周二就开始压低仓位。
		if h.PreHolidayN <= 2 {
			key = "weekend"
		}
	}
	if key == "" {
		return 1.0 // 节前窗口之外 → 已知中性
	}
	if v, ok := cfg.HolidayScales[key]; ok {
		return v
	}
	return 1.0
}

// indexFactor 大盘跌幅映射（带宽固定 -1% / -2%，缩放值可配）。
//   - ≥ -1%      → IndexScaleThresholds["-1"]（默认 1.00）
//   - -1% ~ -2%  → ["-2"]（默认 0.70）
//   - ≤ -2%      → ["deep"]（默认 0.40）
//
// NaN（大盘读数不可得）→ 弃权。
// English: index-drop mapping with fixed bands and configurable scales; NaN → abstain.
func indexFactor(chg float64, cfg config.SizingConfig) float64 {
	if math.IsNaN(chg) {
		return 0
	}
	switch {
	case chg >= -1:
		return scaleOr(cfg.IndexScaleThresholds, "-1", 1.00)
	case chg > -2:
		return scaleOr(cfg.IndexScaleThresholds, "-2", 0.70)
	default:
		return scaleOr(cfg.IndexScaleThresholds, "deep", 0.40)
	}
}

// llmFactor 个股 LLM 利空缩放（首次接入买入侧；风险档≥Yellow 时该股已走硬拦）。
// English: per-stock LLM-bearish scale (the risk-tier≥Yellow case is a hard block already).
func llmFactor(sig combat_agent.Signal, cfg config.SizingConfig) float64 {
	if !sig.D1Blocked {
		return 0 // 无利空 → 弃权
	}
	return cfg.LLMBearishScale
}

// breadthFactor 市场广度映射（带宽固定 0.30 / 0.50）：<0.30→0.70；0.30~0.50→0.85；否则 1.00。
// NaN（广度不可得）→ 弃权。
// English: breadth mapping with fixed bands; NaN → abstain.
func breadthFactor(up float64, cfg config.SizingConfig) float64 {
	// §N6-RISK（2026-10-21 owner 裁决）：读数**缺失（NaN）**不再弃权，而是按
	// BreadthMissingScale 做小百分比降权（默认 0.90），数据恢复后自动回到真实广度档。
	// 只降这一处，不叠加状态档——避免把"数据没到"当成"市场转熊"再罚一次。
	// English: a missing (NaN) breadth reading applies a small haircut (default 0.90) instead of
	// abstaining; the real factor returns as soon as the reading does. Applied exactly once.
	if math.IsNaN(up) {
		v := cfg.BreadthMissingScale
		// 平面字段无三态（缺键与显式 0 不可分）：沿用"非正兜 0.90"。广度维度的参与面
		// 因此不可配置关闭（结构恒开）——强度由 BreadthMissingScale 本身调节。
		// English: a plain float has no tri-state (absent vs explicit 0 are indistinguishable),
		// so a non-positive value keeps the 0.90 haircut; breadth participation is always on.
		if v <= 0 {
			v = 0.90
		}
		return v
	}
	// 0 是 float64 零值（快照未装配）也是"全跌"的合法读数，无法区分——沿用旧口径弃权，
	// 全跌由情绪相位与大盘跌幅因子覆盖；只有 NaN 才是"取数缺失"，走上面的降权。
	// English: 0 is ambiguous (zero value vs everything-down) → keep the legacy abstain; only NaN
	// means "reading missing" and takes the haircut above.
	if up <= 0 {
		return 0
	}
	switch {
	case up < 0.30:
		return 0.70
	case up < 0.50:
		return 0.85
	default:
		return 1.0
	}
}

// drawdownCap 账户权益回撤熔断乘子（同上口径）。未启用或回撤不可得 → 弃权。
// English: account equity-drawdown cap multiplier; disabled/unknown → abstain.
func drawdownCap(a AccountState, cfg config.SizingConfig) float64 {
	limit := cfg.MaxDrawdownPctOf()
	if limit <= 0 || a.EquityDrawdown <= 0 {
		return 0
	}
	if a.EquityDrawdown <= limit {
		return 1.0
	}
	return limit / a.EquityDrawdown
}

// riskBudgetCap 风险预算守恒上限乘子（§2.6 配套，owner 已裁决强制）。
//
// 为什么它是**上限类**而不是权重类：它回答的是"不能超过某条线"——止损从 6% 放宽到 9% 时，
// 同一笔金额的最大亏损被悄悄放大 50%，必须同比例缩仓（6/9 = 0.67）把预算拉回来。它与"大盘跌幅"
// 这类权重因子描述的是同一件事的两个投影（同一次股灾），连乘会把同一个风险罚两次。
//
// 收紧（offset<0）时系数 >1，但**只向下修正**（恒 ≤1）——收紧本身已降低风险，不应借此加杠杆。
// 未启用（`sl_offset_risk_budget_keep=false`）/ 基准止损不可得 / 无偏移 → 弃权。
// English: the risk-budget-conservation cap. Loosening 6%→9% would inflate a single trade's max
// loss by 50%, so the position shrinks by 6/9. Only downward (tightening never sizes up); abstains
// when disabled, when the base stop is unknown, or when there is no offset.
func riskBudgetCap(r Regime, cfg config.SizingConfig) float64 {
	if !cfg.RiskBudgetKeepOn() {
		return 0 // owner 关掉了守恒 → 弃权（只放宽不缩仓）
	}
	if r.StopLossOffsetPct <= 0 || r.BaseStopLossPct <= 0 {
		return 0 // 无放宽 / 基准不可得 → 弃权（不放杠杆）
	}
	eff := r.BaseStopLossPct + r.StopLossOffsetPct
	if eff <= 0 {
		return 0
	}
	sc := r.BaseStopLossPct / eff
	if sc >= 1.0 {
		return 0 // 恒 ≤1：等于 1 时不进合成（不写"×1.00"的无意义理由）
	}
	return sc
}

// clampF 把 v 夹到 [lo, hi]（lo>hi 时返回 hi，防配置写反）。
func clampF(v, lo, hi float64) float64 {
	if lo > hi {
		lo, hi = hi, lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// scaleOr 读映射键。**显式 0 = 该维弃权**（abstain）：进化器（sizing_evo C 组合层）关掉
// 一个因子的唯一手段就是把它所有档位写 0，这里必须放行而不是兜底成默认值——否则"关因子"
// 在配置层表达不出来。缺键或负值（脏值）才用默认。
// English: reads a map key; an explicit 0 means abstain (the evo loop's only way to switch a
// factor off), a missing key or negative dirty value falls back to the default.
func scaleOr(m map[string]float64, key string, def float64) float64 {
	if v, ok := m[key]; ok {
		if v == 0 {
			return 0
		}
		if v > 0 {
			return v
		}
	}
	return def
}
