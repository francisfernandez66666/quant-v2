// side_policy.go — §SIDE-POLICY-20261124 熊市左右侧比例与牛市镜像剧本。
//
// 本文件只放纯判据：输入资金流、斜率、09:30 缺口、13:00 checkpoint 与市场状态，
// 输出两级买入准入、战略目标乘子和左右侧单笔权重。执行器不得另写一份阈值或公式。
package signalctl

import (
	"math"
	"strings"
	"time"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
)

// SidePolicyMode 市场剧本；legacy 表示总闸关闭，逐字回到旧行为。
type SidePolicyMode string

const (
	SidePolicyLegacy SidePolicyMode = "legacy"
	SidePolicyBear   SidePolicyMode = "bear"
	SidePolicyBull   SidePolicyMode = "bull"
	SidePolicyRange  SidePolicyMode = "range"
)

// SidePolicyLatch 13:00 加急锁；只在同一北京日、until 之前有效。
type SidePolicyLatch struct {
	Kind   string `json:"kind,omitempty"`
	Until  string `json:"until,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// SidePolicyInput 是纯策略层的全部输入；valid 位把“缺数”和“真零”分开。
type SidePolicyInput struct {
	Enabled              bool
	MarketState          string
	MarketDelta          float64
	SlopeDelta           float64
	BucketDeltas         []float64
	GapPct               float64
	IndexChangePct       float64
	PMFlowIntensityDelta float64
	IndexValid           bool
	FlowValid            bool
	PMAnchorValid        bool
	Latch                SidePolicyLatch
	AsOf                 time.Time
	Now                  time.Time
	// §SIDE-INFLOW-EARLY 2026-11-26：量态与"当日已释放/已回落"。
	// VolSurgeDelta 与 blend 用的是同一个真源（signalctl.VolSurgeDeltaOf：放量 +1 / 缩量 -1 / 平量 0）。
	VolSurgeDelta  float64
	VolValid       bool
	InflowReleased bool
	InflowFaded    bool
	// §SIDE-PM-GATE 2026-11-26：13:00 那一档是否已被"数据齐全"确认过（engine 侧当日粘滞）。
	PMReleaseLatched bool
}

// SidePolicyState 是市场级输出；个股级强左侧例外再由 BuyAdmission 判定。
type SidePolicyState struct {
	Enabled              bool            `json:"enabled"`
	Day                  string          `json:"day,omitempty"`
	Mode                 SidePolicyMode  `json:"mode"`
	Level                int             `json:"level"`
	AllowNew             bool            `json:"allow_new"`
	AllowAdd             bool            `json:"allow_add"`
	TargetMultiplier     float64         `json:"target_multiplier"`
	LeftWeight           float64         `json:"left_weight"`
	RightWeight          float64         `json:"right_weight"`
	MarketDelta          float64         `json:"market_delta,omitempty"`
	SlopeDelta           float64         `json:"slope_delta,omitempty"`
	GapPct               float64         `json:"gap_pct,omitempty"`
	PMFlowIntensityDelta float64         `json:"pm_flow_intensity_delta,omitempty"`
	Latch                SidePolicyLatch `json:"latch,omitempty"`
	Reason               string          `json:"reason"`
	AsOf                 time.Time       `json:"asof"`
	AsOfUnix             int64           `json:"asof_ts,omitempty"`
	LatchUntilUnix       int64           `json:"latch_until_ts"`
	FreshnessEpoch       int64           `json:"freshness_epoch,omitempty"`
	// §SIDE-FLOW-PROXY 2026-11-26：这条腿到底用了哪份数（index / sector_agg）。
	// 零值是"没有读数"，所以"有没有值"只能靠它判——market_delta 的 0 是合法中性值。
	DeltaSource string `json:"delta_source,omitempty"`
	// §SIDE-PM-GATE 2026-11-26：13:00 那一档今天是否已被"数据齐全"确认过。
	PMRelease bool `json:"pm_release,omitempty"`
	// §SIDE-FLOW-PERSIST 2026-11-30：斜率读数补洞（六个纯读数字段，**都不参与判定**）。
	// slope_delta 的 0 是**合法值**（平），所以"有没有斜率"不能靠 0 判断；
	// slope_unavail 说明为什么不可得（buckets_lt2 / partial / source_mismatch / time_gap）。
	SlopeKnown   bool   `json:"slope_known,omitempty"`
	SlopeUnavail string `json:"slope_unavail,omitempty"`
	BucketSrc    string `json:"bucket_src,omitempty"` // 最近一枚已收口桶的样本源
	BucketCount  int    `json:"bucket_count,omitempty"`
	SrcSwitches  int    `json:"src_switches,omitempty"` // 当日样本源切换次数
	BucketClose  string `json:"bucket_close,omitempty"` // 最近一次收口结果（""=正常收口）
	// §SIDE-BEAR-DIAG（2026-12-04）：**纯读数**三键，不参与任何判定。
	//   BearWhy    为什么落熊：regime（market_state=bear）/ outflow（strongOut）/ slope（worsening）/
	//              cold_start（读数缺失走冷启动）。不能从 Reason 反推——bear_regime 之后会被
	//              bear_tighten / bear_no_new 覆盖，读面那层还会被 ApplySidePolicyFreshness 改写成
	//              side_policy_stale 三档。
	//   EarlyBlock 早释卡在哪一步（""=没卡住）：reversal_off / bull_takeover / no_flow / faded /
	//              delta_low / vol_not_surge / index_bad。只在"本来会判熊"时填——
	//              mode 本来就是 range/bull 时留空（那不叫被卡住，叫根本不需要早释）。
	//   EarlyPath  早释走的是哪一支：hold（earlyHold）/ strong_in（第二支）/ ""。
	// stale 时这三键是**上一份快照**的值（ApplySidePolicyFreshness 只改 Mode/Level/...）；
	// 前端必须在 status=stale 时同时显示"读数过期"。
	BearWhy    string `json:"bear_why,omitempty"`
	EarlyBlock string `json:"early_block,omitempty"`
	EarlyPath  string `json:"early_path,omitempty"`
	// FlowPctRaw 未钳制的净流入/成交额百分比（如 -3.10），仅供现场读数。
	// market_delta 仍按 3% 满档钳到 [-1,1]，本字段**不参与任何判定**。
	FlowPctRaw float64 `json:"flow_pct_raw,omitempty"`
}

// SideSignal 是准入层需要的最小信号字段；不依赖订单 remark 或账户意图推断。
type SideSignal struct {
	EntryStyle string
	Score      float64
	Threshold  float64
}

// SideObservation 强左侧连续观察的一次记录。
type SideObservation struct {
	At    time.Time
	Score float64
}

func finiteSide(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func clampSide(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func legacySideState() SidePolicyState {
	return SidePolicyState{
		Enabled: false, Mode: SidePolicyLegacy, Level: 0,
		AllowNew: true, AllowAdd: true, TargetMultiplier: 1.0,
		LeftWeight: 1.0, RightWeight: 1.0, Reason: "side_policy_disabled",
	}
}

func hhmmSide(t time.Time) string { return t.Format("15:04") }

func latchActiveSide(l SidePolicyLatch, now time.Time) bool {
	if l.Kind != "no_new" || strings.TrimSpace(l.Until) == "" {
		return false
	}
	until, err := time.Parse("15:04", l.Until)
	if err != nil {
		return false
	}
	cur, err := time.Parse("15:04", hhmmSide(now))
	if err != nil {
		return false
	}
	return cur.Before(until)
}

// DecideSidePolicy 是熊市/牛市剧本的唯一纯函数。缺数不补零，bear 条件压过 bull。
func DecideSidePolicy(in SidePolicyInput) SidePolicyState {
	if !in.Enabled {
		return legacySideState()
	}
	if in.Now.IsZero() {
		in.Now = in.AsOf
	}
	// valid 位与有限值必须同时成立：陈旧指数/资金流即使缓存里还有数，也不能参与对应判据。
	marketOK := in.FlowValid && finiteSide(in.MarketDelta)
	slopeOK := in.FlowValid && finiteSide(in.SlopeDelta)
	gapOK := in.IndexValid && finiteSide(in.GapPct)
	indexOK := in.IndexValid && finiteSide(in.IndexChangePct)
	st := SidePolicyState{
		Enabled: true, Day: in.Now.Format("20060102"), Mode: SidePolicyRange, Level: 0,
		AllowNew: true, AllowAdd: true, TargetMultiplier: 1.0,
		LeftWeight: 1.0, RightWeight: 1.0, Latch: in.Latch,
		AsOf: in.AsOf, Reason: "side_policy_neutral",
	}
	if !st.AsOf.IsZero() {
		st.AsOfUnix = st.AsOf.Unix()
	}
	if st.Latch.Until != "" {
		if until, err := time.Parse("15:04", st.Latch.Until); err == nil {
			st.LatchUntilUnix = time.Date(in.Now.Year(), in.Now.Month(), in.Now.Day(),
				until.Hour(), until.Minute(), 0, 0, in.Now.Location()).Unix()
		}
	}
	if marketOK {
		st.MarketDelta = in.MarketDelta
	}
	if slopeOK {
		st.SlopeDelta = in.SlopeDelta
	}
	if gapOK {
		st.GapPct = in.GapPct
	}
	if in.FlowValid && in.PMAnchorValid && finiteSide(in.PMFlowIntensityDelta) {
		st.PMFlowIntensityDelta = in.PMFlowIntensityDelta
	}
	strongOut := marketOK && in.MarketDelta <= -config.CarrierSideFlowStrongDelta()
	strongIn := marketOK && in.MarketDelta >= config.CarrierSideFlowStrongDelta()
	worsening := slopeOK && in.SlopeDelta <= -config.CarrierSideFlowSlopeStep()
	improving := slopeOK && in.SlopeDelta >= config.CarrierSideFlowSlopeStep()
	lowGap := gapOK && in.GapPct <= config.CarrierSideGapLowPct()
	indexRise := indexOK && in.IndexChangePct >= config.CarrierSidePMIndexRisePct()
	// 高开缺口只在 13:00 前用开盘价口径；午后开盘缺口是早盘的陈旧读数，
	// 继续拿它判 highGap 会把「早盘高开 + 下午指数在跌」误判成强势，进而把
	// bear 从 L1 顶到 L2（2026-12-01 现场：gap=+1.44、index=-0.56）。
	// 午后改用同帧实时指数涨幅，阈值复用既有 indexRise（不新增旋钮）。
	highGap := gapOK && in.GapPct >= config.CarrierSideGapHighPct()
	if hhmmSide(in.Now) >= config.CarrierSideRampPMCheckAt() {
		highGap = indexRise
	}

	morningDeteriorating := false
	if marketOK && slopeOK && in.MarketDelta < 0 && in.SlopeDelta < 0 && len(in.BucketDeltas) >= 2 {
		a, b := in.BucketDeltas[len(in.BucketDeltas)-2], in.BucketDeltas[len(in.BucketDeltas)-1]
		morningDeteriorating = finiteSide(a) && finiteSide(b) && a < 0 && b < 0
	}

	bearMode := strings.TrimSpace(in.MarketState) == "bear" || strongOut || worsening
	bullMode := strings.TrimSpace(in.MarketState) == "bull" && strongIn && improving
	// 2026-11-25 owner 修正：开盘"默认熊市"只是数据未齐时的**临时剧本**，不是收紧——
	// 允许 new/add，总动态仓位封在 35%（bear AM ramp 0.35 × TM 1.0）。
	// 缺失的输入一律按弃权（绝不落 range 满仓）；数据齐后再由开盘/反转两条
	// urgent req 链立刻重烘一次。
	// §SIDE-INFLOW-EARLY 2026-11-26：量态与早释判据。
	// 阈值 side_inflow_vol_min = 1.0 与 VolSurgeDeltaOf 的放量档逐字同源，不新造"放量"定义。
	volSurge := in.VolValid && finiteSide(in.VolSurgeDelta) &&
		in.VolSurgeDelta >= config.CarrierSideInflowVolMin()
	// 维持：只要求净流入没掉回中性以下。量能会自然衰减，当持续条件会让它白天反复翻面。
	earlyHold := in.InflowReleased && !in.InflowFaded && marketOK &&
		in.MarketDelta >= config.CarrierSideInflowFadeDelta()

	// 2026-11-27 §SIDE-FLOW-FALLBACK：早释是有读数时的优先出口，必须在冷启动之前。
	// earlyHold / strongIn 自身都带 marketOK，所以这段放在 !marketOK 之前也不会
	// 成为"曾经释放过就盲持"的粘性出口——真缺数时两个条件都假，照旧落冷启动。
	//
	// 2026-11-30 §SIDE-BULL-OVER-EARLY（owner 裁决）：早释原本无条件先 return，
	// 而它的成立条件（净流入 + 放量 + 指数）在下午往往比 bull 更早、更容易满足 ⇒
	// 状态机已经翻 bull、斜率也确认改善时，剧本仍被钉在 range/1.00，bull 的
	// L2/L3 目标乘子（1.10/1.15）结构性拿不到。改成"bull 成立就让位"：
	// 只让位给**已经确认**的 bull（market_state=bull 且 strongIn 且 slope 改善），
	// 斜率缺失时 bullMode 仍为假，早释语义不变（这正是它当初存在的理由）。
	reversalOn := config.CarrierSideInflowReversalEnabled()
	if reversalOn && !bullMode &&
		(earlyHold || (!in.InflowFaded && strongIn && volSurge && indexOK)) {
		es := earlyRangeState(in, "inflow_reversal_early", st.LatchUntilUnix)
		// §SIDE-BEAR-DIAG：哪一支生效必须在读面说得清——两支的阈值差 0.30，
		// 混成一个"早释成功"就没法判断当天是"强流入放行"还是"曾经释放过就维持"。
		if earlyHold {
			es.EarlyPath = "hold"
		} else {
			es.EarlyPath = "strong_in"
		}
		return es
	}
	// 真正缺数才走冷启动。过去 `!marketOK || !slopeOK` 把"有读数但没斜率"也当缺数，
	// 上午大半天即使板块合计 +2%、市场态 range 也被压成 35%。斜率缺失只让
	// worsening/improving 为假，直接进入下面的 switch 拿 range/bear_regime。
	if !marketOK {
		cold := SidePolicyState{
			Enabled: true, Day: st.Day, Mode: SidePolicyBear, Level: 0,
			AllowNew: true, AllowAdd: true, TargetMultiplier: 1.0,
			LeftWeight: 1.0, RightWeight: 1.0, Latch: in.Latch,
			Reason: "side_policy_cold_start_bear", AsOf: in.AsOf,
		}
		if !cold.AsOf.IsZero() {
			cold.AsOfUnix = cold.AsOf.Unix()
		}
		cold.LatchUntilUnix = st.LatchUntilUnix
		cold.PMRelease = in.PMReleaseLatched
		// §SIDE-BEAR-DIAG：冷启动的 BearWhy 恒 cold_start（Reason 可能是 cold_start_bear 或
		// pm1300_latch，两处都要标）；缺数时早释两支都不可能成立 ⇒ EarlyBlock=no_flow。
		cold.BearWhy = "cold_start"
		cold.EarlyBlock = "no_flow"
		if latchActiveSide(in.Latch, in.Now) {
			cold.AllowNew = false
			cold.Reason = "pm1300_latch"
		}
		return cold
	}
	// §SIDE-BEAR-DIAG：读面三键只在"落熊"时才有意义。
	// BearWhy 按 bearMode 的 || 短路顺序赋值（regime 先于 outflow 先于 slope），
	// **不许**事后用 MarketDelta 反推——反推会把"market_state=bear 且净流入为正"误报成 outflow。
	// EarlyBlock 只在 bearMode 为真时算：mode 本来就是 range/bull 时两个字段都留空。
	if bearMode {
		switch {
		case strings.TrimSpace(in.MarketState) == "bear":
			st.BearWhy = "regime"
		case strongOut:
			st.BearWhy = "outflow"
		case worsening:
			st.BearWhy = "slope"
		}
		st.EarlyBlock = sideEarlyBlock(reversalOn, bullMode, earlyHold, in.InflowFaded, strongIn, volSurge, indexOK)
	}
	switch {
	case bearMode:
		st.Mode, st.Reason = SidePolicyBear, "bear_regime"
	case bullMode:
		st.Mode, st.Reason = SidePolicyBull, "bull_mirror"
	default:
		st.Mode, st.Reason = SidePolicyRange, "range_regime"
	}

	// bear 的 L1 只禁新仓；L2 禁普通加仓，并用目标第一/第二档区分收紧深度。
	if st.Mode == SidePolicyBear {
		if strongOut || morningDeteriorating {
			st.Level = 1
		}
		// highGap 单独升 L2 必须有斜率确认；斜率读不到时最多 L1。
		// 2026-12-01 现场 slope_unavail=partial 却因早盘高开被顶到 L2，
		// 导致 TM=0.85 / 禁 add，属于「缺数反而更严」的误判。
		if worsening || (highGap && !strongIn && slopeOK) {
			st.Level = 2
		}
		switch st.Level {
		case 2:
			st.TargetMultiplier = config.CarrierSideBearTargetL1()
			if slopeOK && in.SlopeDelta <= -2*config.CarrierSideFlowSlopeStep() {
				st.TargetMultiplier = config.CarrierSideBearTargetL2()
			}
		case 1:
			st.TargetMultiplier = 1.0
		}
		st.AllowNew = st.Level == 0 && !(strongOut || morningDeteriorating || latchActiveSide(st.Latch, in.Now))
		// L1 只禁新仓；L2 才禁普通加仓，强稳定左侧例外仍由 BuyAdmission 单独裁决。
		st.AllowAdd = st.Level < 2
		if highGap && !strongIn {
			st.RightWeight = config.CarrierSideWeightLo()
		}
		if lowGap && marketOK && in.MarketDelta > 0 {
			st.LeftWeight = config.CarrierSideWeightHi()
		}
		if !st.AllowNew {
			st.Reason = "bear_no_new"
		} else if st.Level > 0 {
			st.Reason = "bear_tighten"
		}
	} else if st.Mode == SidePolicyBull {
		// 资金流与斜率已完成镜像确认；指数大涨只决定放宽档位，不新增 new/add 硬闸。
		// 因而 L1 可达，指数弃权时也不会被缓存值悄悄抬到 L2/L3。
		st.Level = 1
		if indexRise {
			st.Level = 2
		}
		if indexRise && highGap {
			st.Level = 3
		}
		switch st.Level {
		case 3:
			st.TargetMultiplier = config.CarrierSideBullTargetL3()
		case 2:
			st.TargetMultiplier = config.CarrierSideBullTargetL2()
		default:
			st.TargetMultiplier = config.CarrierSideBullTargetL1()
		}
		st.AllowNew = !latchActiveSide(st.Latch, in.Now)
		st.AllowAdd = true
		if highGap && strongIn {
			st.RightWeight = config.CarrierSideWeightHi()
		}
		if lowGap && strongIn {
			st.LeftWeight = config.CarrierSideWeightHi()
		}
		if !st.AllowNew {
			st.Reason = "pm1300_latch"
		}
	}

	// §SIDE-INFLOW-EARLY 2026-11-26：已释放的当日不再被 bear 收回。
	// 净流入仍在（≥ fade）就维持 range 100%；只有真实恶化或 13:00 latch 才允许收回。
	// 位置是硬约束：必须在这整段 bear/bull 明细之后、末尾 latch 段之前。
	if config.CarrierSideInflowReversalEnabled() && earlyHold &&
		st.Mode == SidePolicyBear && !worsening && !latchActiveSide(st.Latch, in.Now) {
		st.Mode, st.Level = SidePolicyRange, 0
		st.TargetMultiplier = 1.0
		st.AllowNew, st.AllowAdd = true, true
		// 与早释用同一个串：digest 含 reason，换串 = 盒子客户端再重启一次。
		st.Reason = "inflow_reversal_early"
	}

	// §SIDE-PM-GATE 2026-11-26：13:00 那一档从"时钟事件"改成"数据事件"。
	// 赋值只能在这里：switch 之前 st.Mode 还是构造字面量里的 range，判不出档位；
	// 而 range 的 ramp 恒 1.0，翻面对它没有行为效果却会改 digest ⇒ 白多一次客户端重启。
	pmGate := hhmmSide(in.Now) >= config.CarrierSideRampPMCheckAt()
	if (st.Mode == SidePolicyBear || st.Mode == SidePolicyBull) && pmGate &&
		(in.PMReleaseLatched ||
			(marketOK && indexOK && in.PMAnchorValid && !latchActiveSide(st.Latch, in.Now))) {
		st.PMRelease = true
	}

	if latchActiveSide(st.Latch, in.Now) {
		st.AllowNew = false
		st.Reason = "pm1300_latch"
	}

	if st.TargetMultiplier > 1 || st.LeftWeight > 1 || st.RightWeight > 1 {
		if !in.AsOf.IsZero() {
			st.FreshnessEpoch = in.AsOf.Unix() / int64(config.CarrierSideFreshnessHeartbeatSec())
		}
	}
	return st
}

// sideEarlyBlock §SIDE-BEAR-DIAG：早释卡在哪一步（纯函数，判定顺序与早释条件的短路同序）。
//
//	reversal_off  早释总闸关（配置）
//	bull_takeover bull 已确认 ⇒ 早释让位（§SIDE-BULL-OVER-EARLY）
//	faded         净流入回落（只拦第二支；earlyHold 命中的那天不算"被回落拦下"）
//	delta_low     净流入没到 strongIn
//	vol_not_surge 量能没到放量档
//	index_bad     指数腿坏/缺
//
// 只读调用方已经算好的局部变量，**不重算任何阈值**（第二份 0.50/1.0/+0.20 就是第二本账）。
func sideEarlyBlock(reversalOn, bullMode, earlyHold, faded, strongIn, volSurge, indexOK bool) string {
	switch {
	case !reversalOn:
		return "reversal_off"
	case bullMode:
		return "bull_takeover"
	case !earlyHold && faded:
		return "faded"
	case !earlyHold && !strongIn:
		return "delta_low"
	case strongIn && !volSurge:
		return "vol_not_surge"
	case strongIn && volSurge && !indexOK:
		return "index_bad"
	}
	return ""
}

// earlyRangeState §SIDE-INFLOW-EARLY 的唯一出口：range + 100%。
//
// 为什么是 range 而不是 bull：bull 要 slope 确认"改善"（今天 11:00 前根本没有斜率），
// 且 bull AM 只放 70%；range 的 ramp 恒 1.0 —— 这正是"净流入 + 放量已成立，
// 不该再按缺数收紧"的语义。它不是"看多"，是"数据未齐但不该压着"。
func earlyRangeState(in SidePolicyInput, reason string, latchUntil int64) SidePolicyState {
	st := SidePolicyState{
		Enabled: true, Day: in.Now.Format("20060102"), Mode: SidePolicyRange, Level: 0,
		AllowNew: true, AllowAdd: true, TargetMultiplier: 1.0,
		LeftWeight: 1.0, RightWeight: 1.0, Latch: in.Latch,
		Reason: reason, AsOf: in.AsOf, LatchUntilUnix: latchUntil,
	}
	if !st.AsOf.IsZero() {
		st.AsOfUnix = st.AsOf.Unix()
	}
	if finiteSide(in.MarketDelta) {
		st.MarketDelta = in.MarketDelta
	}
	if in.FlowValid && finiteSide(in.SlopeDelta) {
		st.SlopeDelta = in.SlopeDelta
	}
	// 13:00 latch 必须压过早释：no-new 是钱路径上的硬闸，不能被一条资金流读数穿透。
	if latchActiveSide(in.Latch, in.Now) {
		st.AllowNew = false
		st.Reason = "pm1300_latch"
	}
	return st
}

// FailClosedSidePolicy 在总闸开启但关键输入缺失时返回 bear L1，禁止新仓但保留普通加仓与 T。
func FailClosedSidePolicy(day string, now time.Time, reason string) SidePolicyState {
	st := SidePolicyState{Enabled: true, Day: day, Mode: SidePolicyBear, Level: 1,
		AllowNew: false, AllowAdd: true, TargetMultiplier: 1,
		LeftWeight: 1, RightWeight: 1, Reason: reason, AsOf: now, AsOfUnix: now.Unix()}
	return st
}

// ApplySidePolicyFreshness 对启用态做时间 fail-closed：缺时刻/未来时刻/跨日落 L1；
// 进攻态过期回落 L1，限制态当日保留，避免 TTL 到点反而放松已经收紧的仓位。
func ApplySidePolicyFreshness(st SidePolicyState, now time.Time) SidePolicyState {
	if !st.Enabled {
		return st
	}
	reason := ""
	if st.AsOf.IsZero() {
		reason = "side_policy_asof_missing"
	} else if now.IsZero() || st.AsOf.After(now) {
		reason = "side_policy_asof_invalid"
	} else if st.Day != "" && st.Day != data.TradingDayDate(now) {
		// §REPLAY-INPUTS 2026-11-28 修正：这里原来是 `now.Format("20060102")`（**日历日**），
		// 而写入口（DecideSidePolicy / 载体烘焙 / 测试夹具）一律用 `data.TradingDayDate(now)`
		// （**交易日**，周末与节假日回滚到上一交易日）。两把尺只在交易日相等——
		// 后果是休市日任何状态都被判 stale_day 回落 L1，且现网看不出来；
		// internal/engine 两条用例（TestLiveSideStrongLeft… / TestLiveLegacyStyle…）
		// 在周末必红就是这条暴露出来的（2026-11-28 实测复现并定性）。
		// 取向：**日判据与写入口同源**，而不是让夹具去迁就日历日——后者等于把缺陷藏进测试里。
		reason = "side_policy_stale_day"
	}
	if reason != "" {
		return failClosedSideState(st, now, reason)
	}
	aggressive := st.Mode == SidePolicyBull || st.TargetMultiplier > 1 || st.LeftWeight > 1 || st.RightWeight > 1
	if aggressive && now.Sub(st.AsOf) > time.Duration(config.CarrierSidePolicyTTLSec()*float64(time.Second)) {
		return failClosedSideState(st, now, "side_policy_stale")
	}
	return st
}

// failClosedSideState 统一回落 bear L1；保留原快照时刻，供读面区分真实缺失与策略收紧。
func failClosedSideState(st SidePolicyState, now time.Time, reason string) SidePolicyState {
	st.Mode, st.Level = SidePolicyBear, 1
	st.AllowNew, st.AllowAdd = false, true
	st.TargetMultiplier, st.LeftWeight, st.RightWeight = 1.0, 1.0, 1.0
	st.Reason = reason
	if now.IsZero() {
		now = time.Now()
	}
	st.AsOf, st.AsOfUnix = now, now.Unix()
	return st
}

// TargetMultiplierForIntent 战略 new/add 读 policy；T 腿永远 TM=1，避免误伤 T 额度。
func TargetMultiplierForIntent(st SidePolicyState, intent string) float64 {
	if intent == "t_leg" || intent == "reduce" {
		return 1.0
	}
	if !st.Enabled {
		return 1.0
	}
	return st.TargetMultiplier
}

// rampTable 分时释放的出厂表（D7 2026-11-25）。
//
// 全部来自 carrier_knobs.go → derive，本文件不写第二个数字。表不合法（缺键/非正/
// 越界/时刻解析失败）⇒ **整表**回落这里，绝不半张表生效（与 §T-TURNOVER-TIER
// 的"整表回落出厂档"同一条纪律）。
type rampTable struct {
	// Bull（2026-12-02）：牛市**单格**释放倍率（1.15），与钟点无关——牛熊由净流入+量能定，
	// 不由时段定。BullMax 是它的合法上限（bear 两格仍必须 ≤1）。
	Bull, BullMax     float64
	BearAM, BearPM    float64
	PMCheckAt, FullAt string
}

func rampTableOf() rampTable {
	return rampTable{
		Bull:      config.CarrierSideRampBull(),
		BullMax:   config.CarrierSideRampBullMax(),
		BearAM:    config.CarrierSideRampBearAM(),
		BearPM:    config.CarrierSideRampBearPM(),
		PMCheckAt: config.CarrierSideRampPMCheckAt(),
		FullAt:    config.CarrierSideRampFullAt(),
	}
}

// rampTableValid 一档都不许漏：任何一个值非正就整表作废。
// 2026-12-02 起两段判据不同：bear 的 AM/PM 必须 ≤1（释放不超过满额），
// bull 的 1.15 是**有意**大于 1 的（穿透 ceiling 到 115%），但必须有上限
// （BullMax）——否则一个坏读数能把目标放大到任意倍数。
func (t rampTable) valid() bool {
	if !finiteSide(t.Bull) || t.Bull <= 0 ||
		!finiteSide(t.BullMax) || t.BullMax <= 0 || t.Bull > t.BullMax {
		return false
	}
	for _, v := range []float64{t.BearAM, t.BearPM} {
		if !finiteSide(v) || v <= 0 || v > 1 {
			return false
		}
	}
	for _, s := range []string{t.PMCheckAt, t.FullAt} {
		if _, err := time.Parse("15:04", s); err != nil {
			return false
		}
	}
	return true
}

// SideTimeRamp D7：把"今天允许持有 MS 派生目标的百分之几"算成一个无量纲因子。
//
// 表全部来自 PARAMS（carrier_knobs.go → derive），本函数不写任何数字。
//
//	mode == bull ⇒ 1.15（owner 2026-12-02：牛熊由净流入+量能定，**不看时段**）；
//	mode ∉ {bull,bear}（range / legacy / 关闭）⇒ 1.0，即今天的行为；
//	mode == bear 且 now >= full_at            ⇒ 1.0（无条件，不查 latch）；
//	mode == bear 且 now <  pm_check_at        ⇒ 0.35（AM 档）；
//	mode == bear 且 pm_check_at <= now < full_at ⇒ latch/未确认则守 AM，否则 0.50。
//
// ⚠️ 刻意保留的一个巧合：latch.Until = 14:00 与 full_at = 14:00 是同一个时刻，
// 于是"坏信号"对最终目标的影响只在 13:00–14:00 这一个小时内有效。这是 owner 的
// 原话"14:00 后不管有没有都释放剩余"，不是 bug。
func SideTimeRamp(st SidePolicyState, now time.Time) float64 {
	f, _ := SideTimeRampWithSource(st, now)
	return f
}

// SideTimeRampWithSource 同 SideTimeRamp，另返回一档的来源名（供资金帧 target_ramp_src）。
func SideTimeRampWithSource(st SidePolicyState, now time.Time) (float64, string) {
	if !config.CarrierSideRampEnabled() {
		return 1.0, "ramp_off"
	}
	if !st.Enabled || (st.Mode != SidePolicyBull && st.Mode != SidePolicyBear) {
		return 1.0, "ramp_off"
	}
	t := rampTableOf()
	if !t.valid() {
		// 表不合法 ⇒ 不释放（1.0 = D7 之前的行为）。
		// 注意 Go 侧没有"第二份出厂表"可回落：数值的唯一家就是 carrier_knobs.go，
		// 它本身坏了就没有第三个真源。方向取"不缩"是安全的（不因坏读数砍仓）。
		// 载体侧不同：rules_sizing.SIZING_DEFAULTS 是独立的出厂表，那边做**整表**回落。
		return 1.0, "ramp_off"
	}
	// ★ 2026-12-02：牛市只有一格，与钟点/latch/PM 确认**全都无关**（owner 裁决）。
	// 放在最前面是刻意的：任何时段判据的改动都碰不到它，读面也只有 ramp_bull 一个来源名。
	if st.Mode == SidePolicyBull {
		return t.Bull, "ramp_bull"
	}
	hhmm := hhmmSide(now)
	if hhmm >= t.FullAt {
		return 1.0, "ramp_full"
	}
	if hhmm < t.PMCheckAt {
		return t.BearAM, "ramp_bear_am"
	}
	// 13:00–14:00：latch 活跃 ⇒ 保持上午档（"暂不释放剩余"）。
	// §SIDE-PM-GATE 2026-11-26：latch 之外还要求"下午读数已被确认"——
	// 没确认就留在上午档，来源名必须与 latch 可分（等数据 vs 有坏信号）。
	if latchActiveSide(st.Latch, now) {
		return t.BearAM, "ramp_bear_am"
	}
	if !st.PMRelease {
		return t.BearAM, "ramp_bear_am_pm_pending"
	}
	return t.BearPM, "ramp_bear_pm"
}

// SideBuyFullRelease 判断当前时刻是否已进入 14:00 后的黄金坑回购期。
//
// 这是 owner 2026-12-01 终版口径的唯一机器判据：bear / range / bull 三态一视同仁，
// 过了 side_ramp_full_at 之后侧策略不再控制买入权限，也不再缩放目标与单笔金额。
// 只校验 full_at 这一格，避免某个无关档位坏掉反而挡住硬放开（fail-closed 仅针对
// 时刻本身不可解析的情形）。与 SideTimeRamp 的整表回落纪律互不干扰。
func SideBuyFullRelease(now time.Time) bool {
	if now.IsZero() {
		return false
	}
	full := config.CarrierSideRampFullAt()
	if _, err := time.Parse("15:04", full); err != nil {
		return false
	}
	return hhmmSide(now) >= full
}

// CombineSideWeight 把现有 flow blend 与风格权重合成后夹在同一个 ±20% 边界内。
func CombineSideWeight(flowBlend, styleWeight float64) float64 {
	if !finiteSide(flowBlend) || flowBlend <= 0 {
		flowBlend = 1.0
	}
	if !finiteSide(styleWeight) || styleWeight <= 0 {
		styleWeight = 1.0
	}
	return clampSide(flowBlend*styleWeight, config.CarrierSideWeightLo(), config.CarrierSideWeightHi())
}

// strongLeftScore 只判信号强度与持仓/止盈边界；连续稳定性由 StrongLeftSignal 单独判。
func strongLeftScore(sig SideSignal, heldQty float64, tpFired bool) bool {
	if sig.EntryStyle != "left" || heldQty <= 0 || tpFired || !finiteSide(sig.Threshold) || sig.Threshold <= 0 {
		return false
	}
	need := max(1, config.CarrierSideLeftScoreFloor())
	if finiteSide(sig.Threshold) {
		need = max(need, sig.Threshold+config.CarrierSideLeftScoreMargin())
	}
	return finiteSide(sig.Score) && sig.Score >= need
}

// StrongLeftSignal 判断分数强度与连续观察稳定性；缺 score/threshold 一律不例外。
func StrongLeftSignal(sig SideSignal, heldQty float64, tpFired bool, obs []SideObservation, now time.Time) bool {
	if !strongLeftScore(sig, heldQty, tpFired) {
		return false
	}
	need := max(1, config.CarrierSideLeftScoreFloor())
	if finiteSide(sig.Threshold) {
		need = max(need, sig.Threshold+config.CarrierSideLeftScoreMargin())
	}
	rounds := config.CarrierSideLeftStableRounds()
	if rounds <= 1 {
		return true
	}
	if len(obs) < rounds {
		return false
	}
	tail := obs[len(obs)-rounds:]
	for i, o := range tail {
		if !finiteSide(o.Score) || o.Score < need {
			return false
		}
		if i > 0 {
			gap := tail[i].At.Sub(tail[i-1].At)
			if gap < time.Duration(config.CarrierSideLeftStableGapSec()*float64(time.Second)) {
				return false
			}
			if tail[i-1].Score-o.Score > config.CarrierSideLeftStableMaxDrop() {
				return false
			}
		}
	}
	return !now.IsZero() && now.Sub(tail[len(tail)-1].At) <= time.Duration(config.CarrierSideFreshnessHeartbeatSec()*float64(time.Second))
}

// strongRightRebuy 极强右侧回买：右侧入场 + 分数比门槛高出
// CarrierSideRightRebuyMargin 个点。不要求"稳定"——稳定性是左侧的概念，
// 右侧买点要的是强度；缺任一枚读数一律不放行。
//
// D6-a 2026-11-25（owner：「极强的一次买入机会出现，可以重新买入」）：它**只**
// 解除 tp_rebuy_block 这一条。same_symbol_day 与 bear L1 的 side_policy_no_new
// 都排在它外面/后面，穿透不出去（§239 ㊳/㊴/㊶ 三枚锁盯着这件事）。
func strongRightRebuy(sig SideSignal) bool {
	if sig.EntryStyle != "right" {
		return false
	}
	if !finiteSide(sig.Score) || !finiteSide(sig.Threshold) || sig.Threshold <= 0 {
		return false
	}
	if !config.CarrierSideRightRebuyEnabled() {
		return false
	}
	return sig.Score >= sig.Threshold+config.CarrierSideRightRebuyMargin()
}

// BuyAdmission 执行两级准入；sameSymbolDay 与 tpFired 是外部硬闸，例外不能穿透。
//
// 2026-12-01 黄金坑回购期（owner 终版）：过了 full_at 之后侧策略准入整体让路，
// 但让路点刻意放在 same_symbol_day / tp_rebuy_block 之后——这两条不是侧策略，
// 仍按原口径拦，防止放开侧策略顺带穿透止盈回买与同日重复买入的硬闸。
func BuyAdmission(st SidePolicyState, intent string, heldQty float64, sig SideSignal, tpFired, sameSymbolDay, stable bool, now time.Time) (bool, string) {
	if intent == "t_leg" || intent == "reduce" {
		return true, ""
	}
	if sameSymbolDay {
		return false, "same_symbol_day"
	}
	if tpFired {
		// Owner 2026-11-25（D6-a）：极强右侧买点可以重买当天止盈过的票。
		// 刻意写成"只跳过这一条拒绝"而不是 return true —— L1/L2 与 same_symbol_day
		// 都在外面，穿透不出去（§239 有负锁）。只对 intent == "new" 生效：
		// add 已有左侧例外，再开一条右侧门等于把 L2 改成"任一侧、分数够"。
		if intent != "new" || !strongRightRebuy(sig) {
			return false, "tp_rebuy_block"
		}
	}
	// 14:00 后侧策略（bear / range / bull 三态）一律不再拦买入。
	if SideBuyFullRelease(now) {
		return true, ""
	}
	if !st.Enabled {
		return true, ""
	}
	switch intent {
	case "new":
		if st.AllowNew {
			return true, ""
		}
		return false, "side_policy_no_new"
	case "add":
		if st.AllowAdd {
			return true, ""
		}
		if strongLeftScore(sig, heldQty, tpFired) && stable {
			return true, ""
		}
		return false, "side_policy_tighten"
	default:
		return true, ""
	}
}
