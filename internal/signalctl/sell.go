// sell.go — 卖出统一裁决通道（§SELLPOINT-UNIFY 2026-09-21，docs/REFACTOR_UNIFIED_SELL_20260921.md）。
//
// 架构定位：与买入确认窗完全对称的卖出侧唯一裁决器。五路探测器（战法退出/卖点评估/情绪退潮/
// 利空归因/价格探针）只产证据，全部处置结论（止盈/止损/减仓/观察）只能从本通道出——
// 三态裁定 pass=处置（全平 close/半平 trim）、hold=观察窗内等待、无结论=不动作，
// 与买入共用同一留痕环（record/JSONL），"为什么没卖/为什么卖了"同端点可查。
//
// 裁决语义（owner 已拍板，§六/§七实施基准；§STOP-LADDER 2026-11-20 增补；
// §SELL-LEG-GUARD 2026-12-01 改档 + 信号位移）：
//   - 硬线判定：**减仓线 −ReducePct（默认 −4）** / **清仓线 −StopLossPct（默认 −7）** /
//     固定止盈 +TakeProfitPct（**2026-12-10 §14.1 起出厂 0＝关闭**，0/负值一律读成「无止盈点」，
//     绝不再回落 15；止盈改由峰值回撤承担）/ 移动止盈=最高价−MaxPullbackPct（默认 7）/
//     深破兜底=清仓线×DeepStopMult（**2026-12-10 §CLOUD-BOX-UNIFY ITEM-8 起出厂 0＝取消**，
//     0/缺键一律读成「这条线不存在」，绝不再回落 2；−7% 清仓线已是最后一道）；
//     阶梯语义（owner 2026-12-01 改档）：−4% 只半平，−7% 才整仓离场；
//   - **信号不"延持"，而是"挪线"**（owner 2026-12-01 最终口径，D-8）：新鲜做多信号把止盈点调高、
//     止损/减仓点调低（更宽，让利润跑）；已确认做空信号反向收紧（更早落袋、更早离场）；
//     无信号＝出厂线，到线就执行。统一式 XEff = X + dir*ΔX，方向只在 dir 里出现一次。
//     清仓线也参与位移但**单独封顶**（D-6，最多 1 个点），且触线后结算仍无条件全平；
//     深破（单向棘轮，边界④）**不参与位移**，任何信号都解不开。
//   - 旧的"延持"（窗结算时信号在就顺延一格，最多 MaxExtends 次）**已退役**：它只能靠次数上限
//     兜底（000063 事故：−6.4% 一路延持 22 次拿到收盘），语义上仍是"价格越过线之后待在线外等"。
//     `MaxExtends` 键与 `Extends` 字段保留解析/读数兼容，恒为 0、不参与任何判定。
//   - 信号必须新鲜（边界⑥：产出时刻超 SellSignalMaxAgeSec 按无信号——既不能延持也不能挪线）；
//   - 触线≠即卖：首触锁定判定线与固定结算点（对齐 09:30 栅格，边界⑤不随价格波动滚动）。
//     窗的唯一作用是过滤盘中插针，不是"再等等看"的缓冲。
//   - 线位移后的窗解锁（§SELL-LEG-GUARD）：信号把线挪开后现价已回到**位移后**线的正确一侧 ⇒
//     解除观察窗（清线/首触/结算点/窗长，保留利润锚 HighPrice）；dir=0 时窗口语义逐字节不变。
//   - 利空即时硬清（语义①）：触止损线 + 利空且验证等级=双源（§八护栏4）→ 当轮直接全平、不等窗；
//     未触线或验证不足双源 → 无处置资格（预警由展示层投影，不在此出）。
//   - 结算处置后处置单每轮重放（幂等由执行层日级键兜底），已平仓代码由 PruneSellStates 清理。
//
// 修复的旧实现缺陷（internal/trading/discipline.go，本通道为唯一口径后旧路退役）：
//
//	a) 窗结算"有利空→延持"方向写反（discipline.go:200-206 vs 自身 :90/:156/:199 注释）；
//	b) 结算时命中"有信号延持"后 Settled=true/Confirmed=false 被顶部早退永久吞掉——
//	   一次延持即永久失明，之后信号消失、跌到深破都不再裁决。延持退役后这一形态整体消失，
//	   状态机每轮重评估。
package signalctl

import (
	"fmt"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
)

// SellLine 判定线类型：§POSITION-LAYER B4 随状态所有权一起落到 book，
// 这里保留类型别名与常量别名，外部调用点（`signalctl.SellLineTakeProfit` 等）逐字不改。
type SellLine = book.SellLine

const (
	SellLineNone       = book.SellLineNone
	SellLineStopLoss   = book.SellLineStopLoss
	SellLineTakeProfit = book.SellLineTakeProfit
	SellLineTrail      = book.SellLineTrail
	SellLineDeepBreach = book.SellLineDeepBreach
	SellLineReduce     = book.SellLineReduce
	// SellLineClear 尾随清仓线（§PAPER-PARITY 2026-12-08）：峰值武装后回撤达阈值即整仓清，
	// **不要求浮盈**——它是跌破成本后唯一还在的保护腿。
	SellLineClear = book.SellLineClear
)

// sellCostFloorPct 止盈成本闸的费用缓冲（百分点）：与载体 tp_fee_buffer_pct 同口径，
// 保证"平价出货"不会把手续费倒贴进去。
const sellCostFloorPct = 0.1

// 利空验证等级（§八护栏4：Blocked 验证等级绑定处置权限）。
// 未触线的利空一律无处置资格；触线即时硬清仅认 BearVerifiedDual。
const (
	// BearVerifiedDual 双源（同花顺+东财板块成分/事件数据）验证命中——具备即时硬清资格。
	BearVerifiedDual = "dual"
	// BearVerifiedSingle 仅单数据源命中——只预警。
	BearVerifiedSingle = "single"
	// BearUnverified LLM 提案/新题材首日未验证——只预警。
	BearUnverified = "unverified"
)

// SignalFresh 带新鲜度的方向信号（边界⑥：延持信号必须新鲜）。
// Active=信号是否产出，At=信号产出时刻（打分轮次时间戳；零值按不过期处理仅限测试/未注入）。
type SignalFresh struct {
	Active bool
	At     time.Time
}

// BearConfirm 利空确认输入（语义①+§八护栏）。Hit=本轮是否命中利空归因/D1 负面拦截。
type BearConfirm struct {
	Hit      bool
	Verified string // BearVerifiedDual / BearVerifiedSingle / BearUnverified
}

// SellInput 单持仓一轮探针的裁决输入。价格与信号由引擎每轮装配（行情快照+打分轮次时间戳）。
// Evidence 为探测器证据摘要（战法退出/卖点评估/情绪退潮命中说明），只进留痕理由、不参与处置判定。
type SellInput struct {
	Code       string
	EntryPrice float64 // 持仓成本
	HighPrice  float64 // 持仓期最高价（持久化侧传入，≤0 回退成本价）
	CurPrice   float64 // 现价（无效=停牌/缺失，本轮不下结论）
	Bull       SignalFresh
	Bear       BearConfirm
	Evidence   []string
	// AnchorPrice §ANCHOR-FIRST（2026-10-24 裁决二）首次买入价锚点。**W2 影子期专用**：
	// sellProbe 一行都没读它（判定链仍按 EntryPrice，切硬属 W3），它唯一的消费者是
	// CompareAnchor 产出的对照表。为什么不复用 EntryPrice 这个名字（方案 §4.2-4）：
	// EntryPrice 语义是"摊薄成本"，改名会把两个口径混成一个，正是裁决二要拆开的那件事。
	// 0=该账本该行没有锚点（存量未回填），对照表按 AnchorKnown=false 点名，不静默等同成本价。
	// English: §ANCHOR-FIRST first-buy anchor. In W2 nothing in sellProbe reads it — the only
	// consumer is the CompareAnchor shadow table. Deliberately not a rename of EntryPrice (diluted cost).
	AnchorPrice float64
	// UseAnchor §ANCHOR-FIRST-W3 风险线基准选择：true＝本笔按 AnchorPrice 判线（锚点未知时回落
	// EntryPrice）；false/nil＝按 EntryPrice（摊薄成本）判线，即 W2 及以前的全部行为。
	// 为什么是入参而不是在 sellProbe 里读配置：sellProbe 是 100% 可单测的纯函数、不读全局
	// （文件头纪律），开关只能由装配层翻译成入参带进来——这也让"同一笔输入只差开关"成为
	// 一条可写的等值锁（`TestSellProbeAnchorSwitch`）。
	// English: §ANCHOR-FIRST-W3 — true judges this position against the anchor (falling back to cost
	// when unknown); false keeps the diluted-cost basis. Injected by the assembly layer because
	// sellProbe is a pure function that never reads global config.
	UseAnchor bool
	// FlowRatio5D / FlowRatioToday §FLOW-FACTOR 净流入率（%）：引擎 annotateFlowFactors 每轮
	// 填充（5 日累计 / 当日实时）；0=未解析或功能未开 → 卖出加权维度弃权（不加权也不惩罚）。
	// 负值是合法读数（净流出）→ 确认窗时长×权重（§2.5，权重=买入偏离折半）。
	// English: transient net-inflow ratios (%) — zero means unresolved → the sell-weight dimension
	// abstains; negative values are valid readings that shorten the confirm window.
	FlowRatio5D    float64
	FlowRatioToday float64
}

// SellDisposal 处置单（仅 pass 裁定产生）：Action=close 全平 / trim 半平。
type SellDisposal struct {
	Code   string
	Action string
	Reason string
	Line   SellLine
	PnlPct float64
	At     time.Time
	Shadow bool // §P1 影子模式产出（只留痕不对接执行）
}

// 处置动作常量。
const (
	SellActionClose = "close"
	SellActionTrim  = "trim"
)

// StageSell 卖出裁决留痕层名（Decision.Stage）。
const StageSell = "sell_discipline"

// sellState / sellKey：状态本体与键的所有权已移到 book（§POSITION-LAYER B4）。
// 这里用别名保留包内原名：判定内核继续按原字段名原地改指针，
// 既有夹具的 `sellState{...}` 写法逐字可用；键构造按 vet 的跨包要求改为带字段名。
type sellState = book.SellState
type sellKey = book.SellKey

// sellParams 裁决参数（默认值兜底后的一次性快照）。maxExt=延持次数上限——**§SELL-LEG-GUARD D-8
// 起已退役**（信号改为"挪线"，不再有"越线后待在线外等"），字段与配置键保留解析只为兼容存量
// 参数文件与旧读数；`Extends` 恒 0，任何分支都不再读它。
//
// §DYN-SIZE P2 两个卖出加权字段（由 JudgeSellView 从 Regime 解析后注入，见 applySellBoost）：
// boost=档位（""=未加权）；dualOnSingle=单源利空即算 dual（L2+）。旧的 `noExtend`（取消延持）
// 随 D-8 一并退役——没有延持可取消，档位剩下的判定面是"缩短观察窗 + 放宽利空证据门槛"。
// L3 独有升级（owner 2026-10-16 授权）：boost==L3 时"首触止损未深破的半平"在**窗结算确认时**
// 升级为全平——判定点见 sellProbe 处置开关；已确认处置的重放不受影响（重放逐字节锁，见
// ConfirmedAction）——档位是配置轴，和价格深度一样不能在重放侧翻案。
// 三者恒为零值时 sellProbe 行为与改造前**逐字一致**——这是基准态反证锁。
type sellParams struct {
	sl, tp, pb, dm float64
	// reduce §STOP-LADDER 减仓线（%）：浮亏达此值先半平（默认 4）。0=该档不成立（与清仓线冲突
	// 或配置显式退化时），此时阶梯只剩止损清仓线与深破兜底。清仓线仍是 sl（默认 7）。
	// English: the trim step (default 4%); zero disables the step entirely, leaving only the
	// clear line (sl) and the deep-breach backstop.
	reduce     float64
	exitMin    int
	trailMin   int
	bullMaxAge time.Duration
	maxExt     int
	// ── §SELL-LEG-GUARD 信号位移（owner 2026-12-01，D-7） ──
	// 六枚一律是**正数量级**（百分点），方向由 dir 承载：XEff = X + dir*ΔX。
	// sigTP/sigSL/sigReduce/sigPB 是四个位移量；sigSLCap 是清仓线单独封顶（D-6）；
	// sigMax 是任何一条线的位移总量硬上限。
	// English: positive-magnitude shift deltas; direction lives in `dir` (XEff = X + dir*ΔX).
	sigTP, sigSL, sigReduce, sigPB float64
	sigSLCap, sigMax               float64
	// ── §DYN-SIZE P2 卖出加权 ──
	boost        string // L1/L2/L3（""=未命中）
	dualOnSingle bool   // 单源利空即算 dual（L2+）：放宽"触线即时硬清"的证据门槛
	// ── §FLOW-FACTOR 卖出加权 ──
	// flowWeight 净流出确认窗时长权重（0=未注入/不加权；<1=窗长×权重，与 boost 两维并存：
	// 档位改行为集、权重改时长）。由 JudgeSellView 从 SellInput 的两个比值解析后注入。
	// English: net-outflow confirm-window weight (0 = not injected); coexists with the boost tier.
	flowWeight float64
	// ── §PAPER-PARITY 2026-12-08（与载体 local_executor 的阶梯同参）──
	// clearRetr 尾随清仓回撤（%）；peakArm 峰值武装（%）；costGate 止盈成本闸。
	// 三者都进 DisciplineConfig，缺键按出厂默认（7/3/true）——存量快照没有这些键。
	// English: paper-side parity with the carrier ladder; zero keys fall back to 7/3/true.
	clearRetr float64
	peakArm   float64
	costGate  bool
}

// sellParamsOf 从纪律配置解析卖出裁决参数（缺省与 DefaultDisciplineConfig 同口径）。
//
// **固定止盈关闭语义**（§14.1，owner 2026-12-10）：`tp` 出厂 0，配置 `<=0` 一律读成「关闭」，
// 不再回落 15。`pnl>=sh.TP` 那条分支另有 `sh.TP > 0` 前置（见 sellProbe ③），否则 0 会让
// 「盈亏 ≥ 0」被当成止盈线，任何平价以上的票都会被误触发。
func sellParamsOf(cfg config.DisciplineConfig) sellParams {
	// §CLOUD-BOX-UNIFY ITEM-8（owner 2026-12-10）：深破兜底出厂关闭（dm=0）。−7% 清仓线
	// 本身就是最外侧的止损腿，再往下挂一条 −14% 的"深破"只会把本该在 −7% 走掉的仓留到 −14%，
	// 而两条线之间没有任何额外信息。置 0 后 ② 分支的 `p.dm > 0` 前置会让该线整体不存在。
	// §CLOUD-BOX-UNIFY ITEM-1（2026-12-10）：`trailMin` 的结构体缺省值必须与
	// `DefaultDisciplineConfig().TrailConfirmMin` 同口径（30）。此前这里硬写 45，
	// 而账号级纪律文档里的 `trail_confirm_min` 常是显式 0（前端全零表单保存的形态），
	// `cfg.TrailConfirmMin > 0` 守卫不生效 ⇒ 生效值仍是 45 —— 只改出厂默认等于没改。
	// English: the struct default must match the factory default (30); an explicit 0 in the
	// account document must land here, not on the old 45 literal.
	p := sellParams{sl: 7, reduce: 4, tp: 0, pb: 7, dm: 0, exitMin: 15, trailMin: 30, bullMaxAge: 5 * time.Minute, maxExt: 2,
		clearRetr: 7, peakArm: 3, costGate: true}
	if cfg.StopLossPct > 0 {
		p.sl = cfg.StopLossPct
	}
	if cfg.ReducePct > 0 {
		p.reduce = cfg.ReducePct
	}
	// §STOP-LADDER 冲突/退化处理：减仓线必须严格轻于清仓线，否则第一级永远不会单独命中
	// （价格先破清仓线就整仓走了）。此时把该档关掉而不是把两者夹成同一个数——"减半仓"与
	// "全平"绝不能落在同一个价位上，那会让同一笔输入产出哪个动作取决于 case 顺序。
	// English: a reduce line that is not strictly lighter than the clear line cannot exist on
	// the ladder; disable the step instead of folding two different actions onto one price.
	if p.reduce <= 0 || p.reduce >= p.sl {
		p.reduce = 0
	}
	if cfg.TakeProfitPct > 0 {
		p.tp = cfg.TakeProfitPct
	}
	if cfg.MaxPullbackPct > 0 {
		p.pb = cfg.MaxPullbackPct
	}
	if cfg.DeepStopMult > 0 {
		p.dm = cfg.DeepStopMult
	}
	// §CLOUD-BOX-UNIFY ITEM-8（owner 2026-12-10）：深破腿取消，出厂 0＝关闭。0/缺键**不再兜底成 2**
	// ——兜底会让"写 0 想关掉"变成"还是 −14%"，与 §14.1 取消固定止盈同一种陷阱。
	// English: 0 (or a missing key) means the deep-breach line does not exist; no fallback to 2.
	// §PAPER-PARITY：三枚新档位同样是"0/缺键＝出厂默认"，不把"没配"读成"关掉"。
	if cfg.ClearRetracePct > 0 {
		p.clearRetr = cfg.ClearRetracePct
	}
	if cfg.PeakArmPct > 0 {
		p.peakArm = cfg.PeakArmPct
	}
	if cfg.CostGateEnabled != nil {
		p.costGate = *cfg.CostGateEnabled
	}
	if cfg.ExitConfirmMin > 0 {
		p.exitMin = cfg.ExitConfirmMin
	}
	if cfg.TrailConfirmMin > 0 {
		p.trailMin = cfg.TrailConfirmMin
	}
	if cfg.SellSignalMaxAgeSec > 0 {
		p.bullMaxAge = time.Duration(cfg.SellSignalMaxAgeSec) * time.Second
	}
	// 延持上限三态：>0=显式配置；0=出厂默认 2（存量纪律快照没有该键，必须兜默认而非旁路——
	// 否则发版即静默恢复无限延持）；<0=显式恢复旧"无上限"行为（逃生阀）。
	//
	// §SELL-LEG-GUARD D-8（owner 2026-12-01）：**延持已退役**，此处仍解析只为兼容老参数文件
	// （删键会让 `derive --check` 报 orphan）。判定不再看它，读数改 `line_shift`。
	// English: D-8 — still parsed for backward compatibility, no longer used in adjudication.
	switch {
	case cfg.MaxExtends > 0:
		p.maxExt = cfg.MaxExtends
	case cfg.MaxExtends < 0:
		p.maxExt = 0
	}
	// §SELL-LEG-GUARD D-7：信号位移六枚正数量级旋钮（0/缺键＝出厂默认，稀疏语义）。
	p.sigTP, p.sigSL, p.sigReduce, p.sigPB = 3, 1, 1, 1
	p.sigSLCap, p.sigMax = 1, 3
	if cfg.SigShiftTPPts > 0 {
		p.sigTP = cfg.SigShiftTPPts
	}
	if cfg.SigShiftSLPts > 0 {
		p.sigSL = cfg.SigShiftSLPts
	}
	if cfg.SigShiftReducePts > 0 {
		p.sigReduce = cfg.SigShiftReducePts
	}
	if cfg.SigShiftPBPts > 0 {
		p.sigPB = cfg.SigShiftPBPts
	}
	if cfg.SigShiftSLCapPts > 0 {
		p.sigSLCap = cfg.SigShiftSLCapPts
	}
	if cfg.SigShiftMaxPts > 0 {
		p.sigMax = cfg.SigShiftMaxPts
	}
	// 做多信号新鲜度窗口：0＝复用 SellSignalMaxAgeSec（同一个窗口，不引入未标定的数）。
	if cfg.SigShiftSignalMaxAgeSec > 0 {
		p.bullMaxAge = time.Duration(cfg.SigShiftSignalMaxAgeSec) * time.Second
	}
	return p
}

// lineShift 一条持仓本轮生效的"位移后阈值"与归因读数（§SELL-LEG-GUARD D-7）。
//
// 四个阈值都是**位移后**的值（与 sellParams 同单位：正数量级百分点），Dir 是位移方向。
// Capped 记本轮是否撞到封顶（读数用：撞顶说明信号更强也挪不动了，是 D-6 在起作用）。
// English: post-shift thresholds for one position plus the attribution needed by the readout.
type lineShift struct {
	Dir    int     // +1 做多 / -1 做空 / 0 无信号
	TP     float64 // 位移后的止盈点（百分点）
	SL     float64 // 位移后的清仓线（百分点，正数=浮亏幅度）
	Reduce float64 // 位移后的减仓线（0=该档不成立）
	PB     float64 // 位移后的峰值回撤容忍（相对峰值价 %）
	Capped bool    // 本轮是否撞到封顶
	// Reduced 减仓线是否走了"仍须严格轻于清仓线"的兜底（`redEff = slEff*0.5`）。
	// 读数用：它一旦为真，说明有人把 Δ 调到了会让阶梯自相矛盾的量级，必须能在日志里看见。
	// English: true when the trim line had to be pulled back to `slEff*0.5` to keep the ladder.
	Reduced bool
}

// signalLineShift 把方向信号翻译成四条"位移后的线"（纯函数：不读全局、不取锁、不写状态）。
//
// 口径（owner 2026-12-01）：做多**调高止盈、调低止损/减仓**（让利润跑）；做空**调低止盈、
// 调高止损/减仓**（早落袋、早离场）。统一式 `XEff = X + dir*ΔX`——方向只在 Dir 里出现一次，
// 六个 Δ 一律正数，这样"方向写反"在结构上就只有一个地方可能出错。
//
// 五条硬边界（位移不许穿透，逐条对应方案 §6.0）：
//  1. 减仓线挪完仍须严格轻于清仓线（`redEff < slEff`）；万一将来有人把 Δ 调大，兜底
//     `redEff = slEff * 0.5` 把阶梯救回来，绝不出现"半仓与全平落在同一个价位"。
//  2. 深破线跟着清仓线走（`dm * slEff`），深破**本身不看信号、不位移**——它永远是最后一道。
//  3. 两道硬上限取更严者：总量 `sigMax`，清仓线另有 `sigSLCap`（D-6：最多挪 1 个点，四板统一）。
//  4. 清仓线**参与**位移（覆盖 2026-11-20「做多信号压不过清仓线」），幅度恒 ≤ 1 个百分点：
//     单笔最大亏损 7% → 8%，而不是"清仓线变成第二个止盈"。
//  5. 位移量为 0 的线原样返回（不产生 `x + 0` 的浮点噪声）。
//
// English: pure function mapping the signal direction to four shifted thresholds; the direction
// appears exactly once (Dir), all deltas are positive magnitudes.
func signalLineShift(dir int, p sellParams) lineShift {
	s := lineShift{Dir: dir, TP: p.tp, SL: p.sl, Reduce: p.reduce, PB: p.pb}
	if dir == 0 {
		return s
	}
	// shiftOne 位移一条线：先把 Δ 夹到"总量上限"与"该线单独封顶"里更严的那个，再按方向加减。
	shiftOne := func(base, delta, ownCap float64) float64 {
		if delta <= 0 || base <= 0 {
			return base
		}
		if p.sigMax > 0 && delta > p.sigMax {
			delta = p.sigMax
			s.Capped = true
		}
		if ownCap > 0 && delta > ownCap {
			delta = ownCap
			s.Capped = true
		}
		return base + float64(dir)*delta
	}
	// §14.1：固定止盈关闭（p.tp<=0）时这条位移必须保持 0——shiftOne 的 `base <= 0` 早退
	// 就是这里的结构性保证，任何方向/任何 Δ 都抬不动一条不存在的线。
	// English: with p.tp<=0 the shift must stay 0; shiftOne's `base <= 0` guard is that guarantee.
	s.TP = shiftOne(p.tp, p.sigTP, 0) // 止盈点只有总量上限（它本来就是"让利润跑"的那条）
	s.SL = shiftOne(p.sl, p.sigSL, p.sigSLCap)
	s.Reduce = shiftOne(p.reduce, p.sigReduce, 0)
	s.PB = shiftOne(p.pb, p.sigPB, 0)
	// 边界①：阶梯必须仍然"先减半、后清仓"。
	if s.Reduce > 0 && s.Reduce >= s.SL {
		s.Reduce = s.SL * 0.5
		s.Reduced = true
	}
	return s
}

// bullLive 做多信号是否"新鲜且活跃"（边界⑥）。At 零值=调用方未注入时间戳（测试/旧装配），
// 按不过期放行，与缺省宽松语义一致；生产接线必须注入打分轮次时刻。
func (in SellInput) bullLive(now time.Time, p sellParams) bool {
	if !in.Bull.Active {
		return false
	}
	if in.Bull.At.IsZero() {
		return true
	}
	return now.Sub(in.Bull.At) <= p.bullMaxAge
}

// bearHard 利空是否具备"触线即时硬清"资格（语义①+§八护栏4）：命中且双源验证。
//
// §DYN-SIZE P2：卖出加权 L2+ 时门槛放宽到**单源**（p.dualOnSingle）——"严买入宽卖出"的卖出侧
// 兑现。未验证（BearUnverified，LLM 提案/新题材首日）仍不给硬清资格：那是"可能有利空"，
// 不足以授权不等观察窗的即时清仓。
// English: §DYN-SIZE P2 — under an L2+ sell boost the bar drops to a single verified source;
// unverified bearish stays预警-only.
func (in SellInput) bearHard(p sellParams) bool {
	if !in.Bear.Hit {
		return false
	}
	if in.Bear.Verified == BearVerifiedDual {
		return true
	}
	return p.dualOnSingle && in.Bear.Verified == BearVerifiedSingle
}

// SellVerdict 单持仓一轮裁决的完整产出（§SELLPOINT-UNIFY P2 展示投影用）：
// Disposal=pass 处置单（nil=本轮无处置）、HoldReason=观察/解窗说明、Line/Settled/Extends=状态快照。
// Boost=§DYN-SIZE P2 本轮生效的卖出加权档位（""=未加权）。
type SellVerdict struct {
	Disposal   *SellDisposal
	HoldReason string
	Line       SellLine
	Settled    bool
	// Extends §SELL-LEG-GUARD D-8 起恒为 0（延持退役），保留字段只为读数兼容。
	Extends int
	// ShiftDir / ShiftCapped 本轮生效的信号位移方向与封顶标记（`line_shift` 读数的来源）。
	// English: the signal shift in force this round (direction + capped flag).
	ShiftDir    int
	ShiftCapped bool
	Boost       string // §DYN-SIZE P2：生效的卖出加权档位（""=未加权）
	// FlowWeight §FLOW-FACTOR：本轮生效的净流出卖出窗长权重（0=未命中/未注入）。
	// English: the net-outflow sell window weight in force this round (0 = not fired).
	FlowWeight float64
	Valid      bool // false=价格无效等不可裁决轮次（状态未动，展示层不得出卡）
}

// JudgeSellView 与 JudgeSell 同一次裁决，但回传完整三态视图（P2 切闸后 engine 投影/执行都吃它）。
// （JudgeSellView performs the same adjudication as JudgeSell and returns the full verdict view.）
func (c *Controller) JudgeSellView(ch Channel, account string, in SellInput, pol Policy, now time.Time) SellVerdict {
	p := sellParamsOf(pol.Discipline)

	// §DYN-SIZE P2 卖出加权：从市场环境快照解析档位并注入裁决参数。
	// 影子模式（灰度期）只留痕不下发——与买入侧 applySizing 同纪律：观察期先积累"会加权几次"，
	// 不提前改变资金行为（卖出加权会缩短确认窗/放宽利空证据门槛，直接改变成交时点）。
	// English: §DYN-SIZE P2 — resolve the sell-boost tier from the regime and inject it into the
	// adjudication params; shadow mode records only (same discipline as the buy-side applySizing).
	boost, boostReasons := ComputeSellBoost(pol.Regime)
	boostShadow := boost != "" && pol.Regime.SizeCfg.ShadowOn()
	if boost != "" && !boostShadow {
		p.boost = boost
		p.dualOnSingle = SellBoostApplies(boost)
	}

	// §FLOW-FACTOR 卖出侧：净流出 → 确认窗时长×权重（不缩量）。与 boost 两维并存：
	// tier 改行为集、权重改时长。影子模式只留痕不下发（与 boost / 买入侧同纪律）。
	// English: net outflow shortens the confirm window by a weight (never the size); shadow records only.
	flowW := flowSellWeight(in, pol.Regime.SizeCfg)
	flowShadow := flowW > 0 && flowW < 1 && pol.Regime.SizeCfg.ShadowOn()
	if flowW > 0 && flowW < 1 && !flowShadow {
		p.flowWeight = flowW
	}

	key := sellKey{Ch: ch, Account: account, Code: in.Code}

	// §POSITION-LAYER B4：账本归 book 持有，Controller 只通过接口读写。
	// Update 把"取旧指针 → 内核原地改 → 写回"圈在同一把账本锁里；
	// 下面这段判定与留痕代码逐字沿用旧实现，仅把锁的宿主从 Controller 换成账本。
	var st *sellState
	var disposal *SellDisposal
	var holdReason string
	var record Decision
	c.sellStatesFor().Update(key, func(prev *sellState) (*sellState, bool) {
		existed := prev != nil
		// §H2（2026-09-22 修复批）：sellProbe 对传入状态**原地修改**并返回同一指针，
		// 旧实现直接拿 prev 做跃迁比较 → `st.Line != prev.Line`/Settled/SettleStart 三判据
		// 恒假，除首见外的所有跃迁（进窗锁定、位移解窗、深破升级）都不入裁定环，
		// 留痕面只剩处置、观察面全盲。比较前先值拷贝一份旧快照。
		// English: §H2 — sellProbe mutates the given state in place and returns the same pointer;
		// snapshot prev by value before the call, otherwise the transition-detection compares a
		// struct with itself and every hold-stage record silently vanishes.
		var prevSnap sellState
		if prev != nil {
			prevSnap = *prev
		}
		st, disposal, holdReason = sellProbe(prev, in, now, p)
		if st == nil {
			// 价格无效等不可裁决轮次：状态原样保留（含首见时的占位不落）。
			return nil, false
		}
		// 留痕只在状态跃迁时打点（5s 探针节奏下"窗内等待"重复态不入环防刷屏）；处置必留痕。
		record = Decision{Channel: ch, Account: account, Code: in.Code, Strategy: "卖出纪律", SKey: "sell_discipline", At: now, Stage: StageSell}
		switch {
		case disposal != nil:
			record.Verdict = VerdictPass
			record.Reason = disposal.Reason
		case !existed || st.Line != prevSnap.Line || !st.SettleStart.Equal(prevSnap.SettleStart) || st.Settled != prevSnap.Settled:
			if holdReason != "" {
				record.Verdict = VerdictHold
				record.Reason = holdReason
			}
		}
		// §DYN-SIZE P2 卖出加权留痕：命中即挂档位 + 触发条件（影子期标 [shadow]，只观察不下发）；
		// 处置理由前置档位前缀——审计侧要能一眼分清"基准口径卖的"与"加权口径卖的"。
		if boost != "" {
			record.SellBoost = boost
			record.SizingReasons = boostReasons
			if boostShadow {
				record.Shadow = true
				record.SizingReasons = append([]string{"[shadow]拟加权"}, boostReasons...)
			} else if disposal != nil {
				disposal.Reason = "[" + boost + "卖出加权] " + disposal.Reason
				record.Reason = disposal.Reason
			}
		}
		// §FLOW-FACTOR 卖出加权留痕：命中即挂权重（影子期标 [shadow]，只观察不下发）；处置理由
		// 前置前缀——审计侧要能分清"基准口径卖的"与"净流出加权卖的"。
		if flowW > 0 && flowW < 1 {
			note := fmt.Sprintf("净流出卖出加权窗长×%.2f", flowW)
			if flowShadow {
				record.Shadow = true
				record.SizingReasons = append(record.SizingReasons, "[shadow]"+note)
			} else {
				record.SizingReasons = append(record.SizingReasons, note)
				if disposal != nil {
					disposal.Reason = "[净流出加权] " + disposal.Reason
					record.Reason = disposal.Reason
				}
			}
		}
		return st, true
	})
	if st == nil {
		// 不可裁决轮次：账本未写、不留痕、不出卡（与改造前早退逐字等价）。
		return SellVerdict{}
	}
	if record.Verdict != "" {
		c.record(record)
	}
	return SellVerdict{Disposal: disposal, HoldReason: holdReason, Line: st.Line, Settled: st.Settled, Extends: st.Extends,
		ShiftDir: st.ShiftDir, ShiftCapped: st.ShiftCapped, Boost: boost, FlowWeight: flowW, Valid: true}
}

// JudgeSell 卖出裁决唯一入口（单持仓一轮探针）。返回处置单或 nil；三态裁定自动留痕。
// 状态机跨轮保存在 Controller（按 通道+账号+代码 隔离），平仓后由 PruneSellStates 清理。
// English: the single sell adjudication entry — probe one position once; returns a disposal (pass)
// or nil (hold/no-line). State survives rounds inside the Controller, keyed per channel+account+code.
func (c *Controller) JudgeSell(ch Channel, account string, in SellInput, pol Policy, now time.Time) *SellDisposal {
	return c.JudgeSellView(ch, account, in, pol, now).Disposal
}

// SellHighAnchor 回读某持仓裁决状态机当前的**移动止盈锚点**（持仓期最高价，含内核每轮自抬的部分）。
// 无状态/无锚点回 0（调用方按"无锚点"处理，不得据此把账本高点写成 0）。
// 为什么需要这个只读口（§N-7 2026-09-22 傍晚批复验）：内核 sellState.HighPrice 是"播种 + 每轮自抬"
// 的运行期真值，live 账本列 real_positions.highest_price 此前只被建仓价/成交价写过，期间最高价
// 从未入账 → 重启即回落到建仓价，涨过 15% 再回落的仓位移动止盈永不触发。回写账本需要把这份
// 运行期真值取出来，而 sellState 是包内私有类型，只能由本包提供受控只读访问器（不让 engine
// 直接改状态，避免绕过裁决的单调语义）。
// English: §N-7 — read-only accessor for the kernel's live trailing-stop anchor (the high it has
// raised during this process), so the engine can persist it back to the ledger.
func (c *Controller) SellHighAnchor(ch Channel, account, code string) float64 {
	if st := c.sellStatesFor().State(sellKey{Ch: ch, Account: account, Code: code}); st != nil {
		return st.HighPrice
	}
	return 0
}

// PruneSellStates 清理该通道/账号下本轮已不在持仓的裁决状态（重新入场从零开始）。
// English: drop sell-judge states for codes no longer held (re-entry starts fresh).
func (c *Controller) PruneSellStates(ch Channel, account string, held map[string]bool) {
	c.sellStatesFor().Prune(func(k sellKey) bool {
		// 键字段随所有权迁到 book 后改为导出字段，隔离口径逐字不变。
		return k.Ch == ch && k.Account == account && !held[k.Code]
	})
}

// ResetSell 清空全部卖出裁决状态（引擎重启/账号切换用；nil 安全）。
func (c *Controller) ResetSell() {
	c.sellStatesFor().Reset()
}

// sellProbe 纯函数裁决内核：返回更新后的状态 + 处置单（pass）或观察/解窗理由（hold）。
// st 为 nil 时按输入价格新建状态。绝不在本函数内取锁/读全局——100% 可单测。
func sellProbe(st *sellState, in SellInput, now time.Time, p sellParams) (*sellState, *SellDisposal, string) {
	if in.EntryPrice <= 0 || in.CurPrice <= 0 {
		return st, nil, "" // 无有效成本/现价不下结论（停牌/行情缺失，状态保留）
	}
	// §ANCHOR-FIRST-W3 基准价：开关打开且锚点有效时用锚点，否则一律回落摊薄成本。
	// 三处消费点（高水初始值、盈亏%、移动止盈资格）共用这一个 basis，避免"改了两处漏一处"
	// 那种半切硬形态——半切硬比不切硬更危险：读数会同时反映两套口径，没人能解释线位为什么动了。
	// English: §ANCHOR-FIRST-W3 — one basis for all three consumers (high-water seed, pnl%, trailing
	// eligibility); a half-switched basis is worse than no switch because readings mix two rulers.
	basis := in.EntryPrice
	if in.UseAnchor && in.AnchorPrice > 0 {
		basis = in.AnchorPrice
	}
	if st == nil {
		high := in.HighPrice
		if high <= 0 {
			high = basis
		}
		st = &sellState{HighPrice: high}
	}
	if in.CurPrice > st.HighPrice {
		st.HighPrice = in.CurPrice
	}
	pnl := (in.CurPrice - basis) / basis * 100
	bullLive := in.bullLive(now, p)
	evi := evidenceSuffix(in.Evidence)

	// ① 已确认处置：每轮重放同一处置单（执行层日级幂等兜底），理由含最新证据。
	// §0926E2E-11A（2026-09-26 全量评价批，裁决=A+B）确认时刻新鲜度闸：只重放**北京当日历日**
	// 确认的结论。真实风险形态=同进程 sell_unified_mode shadow→on 热切换时，shadow 期已
	// Confirmed 的同键状态被直接当成 live 处置单执行（sellStates 纯内存、重启即清，跨进程
	// 无此窗口）；跨日同理——今天的价不该为昨天的判断背书。过期结论不重放也不清除留裸，
	// 而是复位状态机、本轮起按最新价格重裁（HighPrice 利润锚保留）。
	// English: replay only same-Beijing-day confirmations; a stale confirmed state (e.g. left over
	// from shadow mode before a hot switch to on, or from a previous day) is reset and re-adjudicated.
	if st.Settled && st.Confirmed {
		if sellConfirmedStale(st.ConfirmedAt, now) {
			st.Settled, st.Confirmed = false, false
			st.ConfirmedAt, st.ConfirmedAction = time.Time{}, ""
			st.Line, st.FirstTouch, st.SettleStart, st.Extends = SellLineNone, time.Time{}, time.Time{}, 0
		} else {
			return st, confirmedReplay(st, in.Code, pnl, now, p, evi), ""
		}
	}

	// ② 本轮命中判定线（含观察窗内的利空即时硬清与深破升级——状态机在窗内持续运转，
	//    修复旧实现"一次延持永久失明"缺陷 b）。
	//
	// §SELL-LEG-GUARD（owner 2026-12-01）：判定线一律取**位移后**的线（sh），而不是 p 里的出厂线。
	// 做多信号把止盈点抬高、把止损/减仓点压低（更宽）；做空信号反之（更紧）。方向只在这里算一次。
	// 做空信号（已确认的利空）优先于做多信号：风险读数永远压过机会读数——两条同时成立时按做空挪线。
	//
	// 位移只影响**本轮是否越线**（③ 的首触判定）与**已开窗是否该解**（见下方"线位移后的窗解锁"），
	// 不改变窗的时序（边界⑤"窗内价格反复不滚动"；D-6"清仓线一旦触线，结算仍无条件全平"）。
	// 这不是"延持"：延持是"价格越过线之后还待在线外等"，位移是"线本身在别处"——两者在
	// 读数上必须能分开（`line_shift` vs 已退役的 `Extends`）。
	// English: the shift decides whether the line is crossed this round and whether an open window
	// must be released because the price is back inside the shifted line. That is not deferral.
	dir := 0
	if bullLive {
		dir = 1
	}
	if in.Bear.Hit && in.Bear.Verified != BearUnverified {
		dir = -1
	}
	sh := signalLineShift(dir, p)
	st.ShiftDir, st.ShiftCapped = sh.Dir, sh.Capped
	line := SellLineNone
	switch {
	// §CLOUD-BOX-UNIFY ITEM-8：`p.dm > 0` 是「深破腿取消」的结构性前置——dm=0 时若只写
	// `pnl <= -sh.SL*p.dm`，那条式子退化成 `pnl <= 0`，任何浮亏票都会被判成深破并**无条件全平**
	// （比原来的 −14% 激进得多，方向正好相反）。0 不是"立即深破"，是"这条线不存在"。
	case p.dm > 0 && pnl <= -sh.SL*p.dm:
		line = SellLineDeepBreach
	case pnl <= -sh.SL:
		if in.bearHard(p) {
			// 语义①：触止损线 + 双源验证利空 → 当轮直接硬清，不等窗（首触/窗内/位移轮均即时）。
			// §DYN-SIZE P2：卖出加权 L2+ 时门槛放宽到单源（p.dualOnSingle），理由文案随之区分。
			st.Line = firstOf(st.Line, SellLineStopLoss)
			st.Settled, st.Confirmed = true, true
			st.ConfirmedAt, st.ConfirmedAction = now, SellActionClose
			bearWhy := "触止损线且利空双源验证，即时硬清"
			if p.dualOnSingle && in.Bear.Verified != BearVerifiedDual {
				// 档位由 JudgeSellView 留痕时统一挂前缀，此处只说明"门槛被放宽"这一事实。
				bearWhy = "触止损线且利空单源验证（加权放宽），即时硬清"
			}
			return st, &SellDisposal{Code: in.Code, Action: SellActionClose, Line: st.Line, PnlPct: pnl, At: now,
				Reason: bearWhy + evi}, ""
		}
		line = SellLineStopLoss
	case sh.Reduce > 0 && pnl <= -sh.Reduce:
		// §STOP-LADDER 第一级：−4% 减仓（不是清仓）。信号不再"延持"这一级，而是把这条线本身
		// 挪开（做多 −5%、做空 −3%）——线一挪，价格就仍在线的正确一侧，可解释、可复算。
		// English: §STOP-LADDER step 1 — trim at the shifted −4% line; signals move the line
		// itself instead of deferring past it.
		line = SellLineReduce
	case p.peakArm > 0 && pnl <= 0 && st.HighPrice > 0 &&
		st.HighPrice >= basis*(1+p.peakArm/100) &&
		(st.HighPrice-in.CurPrice)/st.HighPrice*100 >= p.clearRetr:
		// §PAPER-PARITY：尾随清仓（保护腿）——**只在跌破成本后成立**。
		// 这是 2026-12-08 那个"洞"：成本到 −4% 之间原本一条腿都没有，跌停 −1.88% 时
		// 三条线一条没碰。有浮盈时仍由止盈/移动止盈那条线管，不在这里抢——
		// 否则"卖一半让利润跑"会被整仓清仓顶掉，那是另一个方向的错。
		line = SellLineClear
	// §14.1：`sh.TP > 0` 是「固定止盈关闭」的结构性前置——tp=0 时若只写 `pnl >= sh.TP`，
	// 任何盈亏非负的票都会被判成止盈线（0 不是"立即止盈"，是"这条线不存在"）。
	case sh.TP > 0 && pnl >= sh.TP && !(p.costGate && pnl < sellCostFloorPct):
		// 止盈点也是位移后的（做多 18%、做空 12%）。旧实现"止盈线有活跃做多信号⇒延持不开窗"
		// 已随 D-8 退役：做多信号此刻已经把这条线抬到 18%，能到 18% 就按 18% 执行。
		// §PAPER-PARITY 成本闸：止盈线在成本附近不成立（平价出货＝倒贴手续费）。
		// English: the take-profit line is the shifted one; the old "bull ⇒ defer" is retired.
		line = SellLineTakeProfit
		if st.HighPrice > 0 && (st.HighPrice-in.CurPrice)/st.HighPrice*100 >= sh.PB {
			line = SellLineTrail
		}
	}
	// §ANCHOR-FIRST-W3：移动止盈的"已有利润"判据同样换 basis——这里是第四条消费点。
	// 漏掉它就会出现"止损线按锚点、移动止盈资格按成本"的混口径（方案 §4.2-4 明令整批换）。
	if line == SellLineNone && st.Line == SellLineNone && st.HighPrice > basis &&
		(st.HighPrice-in.CurPrice)/st.HighPrice*100 >= sh.PB {
		line = SellLineTrail // 已有利润、回撤超阈值 → 移动止盈（洗盘过滤窗更长）
	}

	// ③ 首触锁定：判定线 + 固定结算点（对齐 09:30 栅格一次锁死，边界⑤）。
	// §DYN-SIZE P2：卖出加权 L2+ 时观察窗**减半**（下限 1 分钟）——风险来临时缩短"再等等看"的
	// 暴露时间；窗长只影响结算点，判定线/栅格对齐口径不变。
	// §FLOW-FACTOR：净流出权重先乘（下限 1 分钟），L2+ 减半再叠——两个维度描述两件事
	// （失血程度 / 系统性风险），窗长取两者叠加后的值；只影响首触这一刻锁定的窗长。
	if st.Line == SellLineNone {
		if line == SellLineNone {
			return st, nil, ""
		}
		st.Line = line
		st.FirstTouch = now
		st.WindowMin = p.exitMin
		if line == SellLineTrail {
			st.WindowMin = p.trailMin
		}
		st.WindowMin = flowWindowMin(st.WindowMin, p.flowWeight)
		flowNote := ""
		if p.flowWeight > 0 && p.flowWeight < 1 {
			flowNote = fmt.Sprintf("，净流出加权窗长×%.2f", p.flowWeight)
		}
		if SellBoostApplies(p.boost) {
			st.WindowMin = st.WindowMin / 2
		}
		if st.WindowMin < 1 {
			st.WindowMin = 1
		}
		st.SettleStart = alignSettleSell(now, st.WindowMin)
		return st, nil, fmt.Sprintf("命中%s(盈亏%.2f%%)，进入%d分钟观察窗%s", st.Line, pnl, st.WindowMin, flowNote) + evi
	}

	// 线升级（任意线型→深破）：§C2（2026-09-22 修复批）旧的升级判定只认 StopLoss→DeepBreach，
	// 线已锁定为 TakeProfit/Trail 时砸穿深破线不进深破分支、落到下方 bullLive 分支——
	// 边界④（深破无条件全清）在两类盈利线下被架空（FIX#12 事故形态）。现为本轮判定命中
	// 深破即无条件覆写线型；Settled/Confirmed 一并清零是对存量持久化状态的防御（正常路径
	// 到不了已确认态，① 已提前重放返回）。窗时序不动，结算口径按新线（⑤ 无条件全清）。
	// English: §C2 — a fresh deep-breach verdict upgrades st.Line from ANY locked line
	// (StopLoss/TakeProfit/Trail) to DeepBreach unconditionally; boundary-④ full clear must
	// not be bypassed just because a profit line was locked first.
	if line == SellLineDeepBreach {
		st.Line = SellLineDeepBreach
		st.Settled, st.Confirmed = false, false
		st.ConfirmedAt, st.ConfirmedAction = time.Time{}, "" // 旧结论作废连时间戳一起清（防"未确认态带确认时刻"畸形）
	}

	// 线位移后的窗解锁（§SELL-LEG-GUARD §6.0 / owner 2026-12-01）：信号把线挪开之后，若现价已经
	// 回到**位移后**的线的正确一侧，说明"越线"这件事在位移后不再成立 ⇒ 解除观察窗，等价格重新
	// 越线再开新窗。没有这一步，"信号在就把线挪走"对**已开窗**的仓位等于零效果（线挪了，窗照旧
	// 按老线结算），又退回 owner 明确否掉的"越了线就得走"。
	// 三条边界：
	//   ① 只对 `sh.Dir != 0` 的轮次生效——无信号时"窗内价格反复不滚动、线不解锁"的插针过滤
	//      口径（边界⑤）一个字节都不动；价格自己飘回线内不算解锁。
	//   ② 深破不参与（lineBeyond 对深破恒 true）：它是单向棘轮（边界④），价格回血或信号都解不开。
	//   ③ 解锁只清线/首触/结算点与窗长，`HighPrice` 利润锚保留——重新越线时移动止盈仍按真实峰值算。
	// English: release an open window once a signal has moved the line and the price is back on the
	// correct side of the *shifted* line. dir=0 keeps the spike-filter semantics byte-identical, and
	// deep breach (a one-way ratchet) is never released.
	if st.Line != SellLineNone && sh.Dir != 0 && !lineBeyond(st.Line, pnl, st, basis, in.CurPrice, sh) {
		st.Line, st.FirstTouch, st.SettleStart, st.WindowMin = SellLineNone, time.Time{}, time.Time{}, 0
		return st, nil, "信号位移后现价回到线内，解除观察窗" + evi
	}

	// ④ 未到结算点：窗内等待。
	if now.Before(st.SettleStart) {
		return st, nil, fmt.Sprintf("观察窗内等待信号（结算点 %s）", st.SettleStart.Format("15:04:05"))
	}

	// ⑤ 窗结算。深破无条件全清（边界④，不看任何信号）。
	if st.Line == SellLineDeepBreach {
		st.Settled, st.Confirmed = true, true
		st.ConfirmedAt, st.ConfirmedAction = now, SellActionClose
		return st, &SellDisposal{Code: in.Code, Action: SellActionClose, Line: st.Line, PnlPct: pnl, At: now,
			Reason: "深破窗结算，无条件全平离场" + evi}, ""
	}
	// §STOP-LADDER 清仓线同样无条件全平。§SELL-LEG-GUARD D-6（owner 2026-12-01）改口：
	// 清仓线**参与位移**（做多 −8%、做空 −6%，幅度恒 ≤ 1 个点），但一旦触线，结算仍无条件全平
	// ——位移改的是"线在哪"，不是"触线后能不能再等"。为什么它走观察窗而不是触线即清：窗的作用
	// 是过滤盘中插针（首触锁定结算点），与"触线后是否可以被信号豁免"是两件事，插针过滤保留。
	// English: D-6 — the clear line itself shifts (≤1 point), but touching it still settles
	// unconditionally; the window stays purely as the intrabar-spike filter.
	if st.Line == SellLineClear {
		// 尾随清仓与止损一样：一旦触线，结算无条件整仓离场（不被信号豁免）。
		st.Settled, st.Confirmed = true, true
		st.ConfirmedAt, st.ConfirmedAction = now, SellActionClose
		return st, &SellDisposal{Code: in.Code, Action: SellActionClose, Line: st.Line, PnlPct: pnl, At: now,
			Reason: "尾随清仓窗结算，整仓离场" + evi}, ""
	}
	if st.Line == SellLineStopLoss {
		st.Settled, st.Confirmed = true, true
		st.ConfirmedAt, st.ConfirmedAction = now, SellActionClose
		return st, &SellDisposal{Code: in.Code, Action: SellActionClose, Line: st.Line, PnlPct: pnl, At: now,
			Reason: shiftReason("止损清仓线窗结算，无条件全平", sh) + evi}, ""
	}
	// §SELL-LEG-GUARD D-8（owner 2026-12-01）：**延持已退役**。旧实现"窗结算仍有做多信号 ⇒
	// 结算点顺延一格（最多 MaxExtends 次）"的语义缺陷是"价格越过线之后一直待在线的错误一侧"，
	// 只能靠次数上限兜底（000063 事故：−6.4% 一路延持 22 次拿到收盘）。现在信号的作用已经
	// 体现在②的**线位移**上（做多把清仓线挪到 −8%、止盈点挪到 18%），线一挪，价格就仍在线的
	// 正确一侧——什么时候出由线说了算，可解释、可复算、可回滚。
	// 因此这里直接落到处置，不再有"再等一格"的分支。
	// English: D-8 — deferral is retired; the signal's effect is the line shift in ②, so the
	// settle path goes straight to disposal.
	//
	// 处置：止盈/移动止盈全平；止损首触未深破半平（与旧口径一致）。
	// §DYN-SIZE L3（owner 2026-10-16 授权）：加权到 L3 时半平**升级为全平**（trim→close）——
	// "严买入宽卖出"在风险环境下的最高档：首触止损即整仓离场，不再留半仓暴露。升级只发生在
	// 确认这一刻；已确认处置按 ConfirmedAction 重放（逐字节一致，见 ①），档位变更不翻案。
	st.Settled, st.Confirmed = true, true
	d := &SellDisposal{Code: in.Code, Line: st.Line, PnlPct: pnl, At: now, Action: SellActionClose}
	switch st.Line {
	case SellLineTakeProfit, SellLineTrail:
		d.Reason = shiftReason("止盈窗结算无信号，止盈离场", sh) + evi
	case SellLineReduce:
		if SellBoostEscalatesTrim(p.boost) {
			d.Reason = shiftReason("减仓线窗结算无信号，首触减仓升级全平（trim→close）", sh) + evi
		} else {
			d.Action = SellActionTrim
			d.Reason = shiftReason("减仓线窗结算无信号，减半仓", sh) + evi
		}
	default:
		d.Reason = shiftReason("止损窗结算无信号，止损离场", sh) + evi
	}
	// §SELL-LEG-GUARD D-8：延持已退役，`capped` / `noExtend` 两条"按无信号处置"的理由前缀随之
	// 消失——现在不存在"信号在但额度用完"这种形态，理由里出现它反而是假读数。
	// 位移的归因由 `line_shift` 读数（ShiftDir/ShiftCapped）与上面的 shiftReason 承担。
	st.ConfirmedAction = d.Action // 固化动作，后续重放逐字一致
	st.ConfirmedAt = now          // §0926E2E-11A：确认时刻落戳，重放新鲜度闸的判据
	return st, d, ""
}

// lineBeyond 判断"已锁定的判定线"在**位移后**的阈值下是否仍被现价越过分
// （§SELL-LEG-GUARD §6.0：线被挪开后，现价是否回到了线内）。
//
// 只服务于窗解锁这一处，刻意不抽成通用"是否命中"函数：首触命中顺序（深破 → 清仓 → 减仓 →
// 止盈 → 移动止盈）是有优先级的，复用它会把那个顺序藏进第二个地方。
// 深破恒返回 true：单向棘轮（边界④），任何信号都解不开。
// English: whether the locked line is still crossed under the shifted thresholds; deep breach is a
// one-way ratchet and always reports true.
func lineBeyond(line SellLine, pnl float64, st *sellState, basis, cur float64, sh lineShift) bool {
	switch line {
	case SellLineDeepBreach:
		return true
	case SellLineStopLoss:
		return pnl <= -sh.SL
	case SellLineReduce:
		return sh.Reduce > 0 && pnl <= -sh.Reduce
	case SellLineTakeProfit:
		// §14.1：止盈关闭（sh.TP<=0）时这条线不存在 ⇒ 窗一律解锁，交给移动止盈兜底。
		return sh.TP > 0 && pnl >= sh.TP
	case SellLineTrail:
		return st.HighPrice > basis && st.HighPrice > 0 &&
			(st.HighPrice-cur)/st.HighPrice*100 >= sh.PB
	case SellLineClear:
		// 尾随清仓是单向棘轮：信号位移不解除它（它不参与位移），与深破同性质。
		return true
	}
	return true
}

// shiftReason 把位移归因挂到处置理由后面（dir=0 时原样返回，保持无信号轮次的文案逐字不变）。
// 审计侧要能回答"这条 −8% 才砍的线是谁挪的"——没有这半句，事后只能靠日志时间反推。
// English: append the shift attribution to a disposal reason; dir=0 leaves the text untouched.
func shiftReason(base string, sh lineShift) string {
	if sh.Dir == 0 {
		return base
	}
	tag := "做多信号位移"
	if sh.Dir < 0 {
		tag = "做空信号位移"
	}
	if sh.Capped {
		tag += "（已封顶）"
	}
	return fmt.Sprintf("%s（%s：止盈%.1f%%/清仓%.1f%%/减仓%.1f%%/回撤%.1f%%）",
		base, tag, sh.TP, sh.SL, sh.Reduce, sh.PB)
}

// sellConfirmedStale §0926E2E-11A 重放新鲜度判定：确认时刻与本轮时刻是否已跨**北京日历日**。
// ConfirmedAt 零值一律按过期处理——那是新鲜度闸上线前遗留的无时间戳状态（或测试直插），
// 宁可重裁也不为来历不明的结论放行执行；生产路径每次确认都写 now，不会踩到零值。
// English: true when the confirmation is from a different Beijing calendar day (or carries no
// timestamp at all — treated as stale, re-adjudicate rather than execute an undated verdict).
func sellConfirmedStale(at, now time.Time) bool {
	if at.IsZero() {
		return true
	}
	return cntime.DayOf(at) != cntime.DayOf(now)
}

// confirmedReplay 重放已确认处置：动作取确认时固化的 ConfirmedAction（价格再深也不改写
// trim→close），理由仅按当前盈亏快照刷新文案。调用前置条件=① 处的当日新鲜度闸已放行
// （sellConfirmedStale=false），此处不再判过期。
func confirmedReplay(st *sellState, code string, pnl float64, now time.Time, p sellParams, evi string) *SellDisposal {
	action := st.ConfirmedAction
	if action == "" { // 兜底：存量状态无固化动作时按线型回退
		// L3 升级同样适用于这条兜底路（与窗结算确认口径一致：存量状态也不留半仓）。
		// §STOP-LADDER：只有减仓线是半平；止损清仓线与深破一律全平。
		if st.Line == SellLineReduce && !SellBoostEscalatesTrim(p.boost) {
			action = SellActionTrim
		} else {
			action = SellActionClose
		}
	}
	d := &SellDisposal{Code: code, Line: st.Line, PnlPct: pnl, At: now, Action: action}
	switch st.Line {
	case SellLineTakeProfit, SellLineTrail:
		d.Reason = "止盈离场（窗结算无信号）" + evi
	case SellLineDeepBreach:
		d.Reason = "深破止损离场" + evi
	case SellLineStopLoss:
		d.Reason = "止损清仓线离场" + evi
	default:
		if action == SellActionTrim {
			d.Reason = "减仓线首触未清仓，减半仓" + evi
		} else {
			d.Reason = "止损离场" + evi
		}
	}
	return d
}

// alignSettleSell 触发时刻对齐到 09:30 锚定的固定窗栅格，取下一格为结算点（锁死不滚动）。
// （与旧 trading.alignSettle 同算法；迁移完成后旧实现随五路拼装一并退役。）
func alignSettleSell(t time.Time, winMin int) time.Time {
	if winMin <= 0 {
		winMin = 15
	}
	base := time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, t.Location())
	off := int(t.Sub(base).Minutes())
	if off < 0 {
		off = 0
	}
	next := (off/winMin + 1) * winMin
	return base.Add(time.Duration(next) * time.Minute)
}

// firstOf 已有线取旧线（锁定语义），无线取新触发。
func firstOf(cur, detected SellLine) SellLine {
	if cur != SellLineNone {
		return cur
	}
	return detected
}

// evidenceSuffix 证据摘要拼进理由（只影响展示/留痕，不参与处置判定）。
func evidenceSuffix(evi []string) string {
	s := ""
	for _, e := range evi {
		if e != "" {
			s += "；" + e
		}
	}
	return s
}
