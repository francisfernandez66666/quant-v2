// side_policy_flow.go — §SIDE-POLICY-20261124 云端资金流桶、09:30 缺口与 13:00 加急状态。
//
// 本文件把“不同时段净流入计数”收敛为固定 30 分钟桶，并负责把纯策略结果原子写给热更新链。
// 载体不做资金流采样、不算斜率，也不在本机写文件。
package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

type sideFlowSample struct {
	Net    float64
	Amount float64
	Source string
	At     time.Time
	// §SIDE-FLOW-PROXY 2026-11-26：本轮归一后的 delta（-1..1）。
	// 存在的理由：读面与 flowValid 只能凭**样本**判断"这一轮有没有读数"；
	// 借 regime.FlowMarketDelta 的有限性会把"今天写过一次库"误当成"这一轮有数"。
	Delta float64
}

type sideFlowBucket struct {
	Index   int
	Start   time.Time
	End     time.Time
	Delta   float64
	Partial bool
	// §SIDE-FLOW-PERSIST 2026-11-30：该桶的样本源。
	// 净流入是**累计量**，不同源的成交额分母不同，跨源相减不是趋势（2026-11-24 口径）。
	// 以前靠"换源清空全部桶"保证这一点，代价是一次抖动丢掉一天；现在由配对判据保证。
	Source string
}

type sideFlowState struct {
	Day             string
	Baseline        *sideFlowSample
	BucketStart     *sideFlowSample
	Last            *sideFlowSample
	CurrentBucket   int
	Buckets         []sideFlowBucket
	MorningAnchor   float64
	MorningAnchorAt time.Time
	GapPct          float64
	GapValid        bool
	GapAt           time.Time
	PMChecked       bool
	UrgentWritten   bool
	// 2026-11-25：开盘默认 bear，两条 urgent req 各当天最多一次——
	// ① 开盘先烘一次（缺数按弃权）；② 数据齐后再烘一次（反转/确认）。
	ColdStartBakeWritten bool
	DataCompleteBaked    bool
	LastMode             signalctl.SidePolicyMode
	Latch                signalctl.SidePolicyLatch
	// §SIDE-FLOW-PROXY 2026-11-26：大盘腿失败（时间窗内计数）→ 切板块合计 → 当日锁定。
	// ProxyMissFirst 是 2026-11-27 修的窗口起点：成功不清零，只让时间淘汰旧失败，
	// 否则时通时断（50% 占空比）下"连续 2 次"永远锁不上。
	ProxyMiss      int
	ProxyMissFirst time.Time
	ProxyLocked    bool
	// §SIDE-FLOW-FALLBACK 2026-11-27：最后一次**有效**板块合计的落库口径缓存。
	// 只在 aggregateSectorFlow 有效时写；三条腿都不中时按 age 上限决定能否继续用。
	AggDelta  float64
	AggNet    float64
	AggAmount float64
	AggAt     time.Time
	// §SIDE-INFLOW-EARLY 2026-11-26：当日早释/回落各最多一次（两个 bool，不加旋钮）。
	InflowReleased bool
	InflowFaded    bool
	// §SIDE-FLOW-PROXY 2026-11-26（§14.8）：上午锚由哪条腿写下。13:00 的 pmDelta
	// 只在同源时才做差——大盘腿的锚减板块合计的当期值是"跨源差值"，不是趋势。
	MorningAnchorSource string
	// §SIDE-PM-GATE 2026-11-26：13:00 那一档一旦被"数据齐全"确认过，当日粘滞。
	PMReleaseLatched bool
	PMReleaseWritten bool
	// §SIDE-FLOW-PERSIST 2026-11-30：两个纯读数位（不参与任何判定）。
	SrcSwitches int    // 当日样本源切换次数
	BucketClose string // 最近一次 closeBucket 的否决原因（""=正常收口）
}

func newSideFlowState() sideFlowState {
	return sideFlowState{CurrentBucket: -1, MorningAnchor: math.NaN(), GapPct: math.NaN(),
		LastMode: signalctl.SidePolicyBear}
}

func (s *sideFlowState) reset(day string) {
	*s = newSideFlowState()
	s.Day = day
}

const (
	sideAMOpenMin              = 9*60 + 30
	sideAMCloseMin             = 11*60 + 30
	sidePMOpenMin              = 13 * 60
	sidePMCloseMin             = 15 * 60
	sideBucketToleranceDivisor = 6 // 容差为桶长的 1/6：30min→±5min，改桶长时 tolerance 同步变化。
	sidePMCheckGraceEnd        = "13:05"
)

// sideBucketWindowAt 按配置桶长定位交易时段内的半开区间；午休不占桶号。
func sideBucketWindowAt(at time.Time, minutes int) (idx int, start time.Time, end time.Time, ok bool) {
	if minutes <= 0 {
		return -1, time.Time{}, time.Time{}, false
	}
	at = at.In(cntime.Loc)
	mins := at.Hour()*60 + at.Minute()
	base := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, cntime.Loc)
	idx = 0
	for _, session := range [][2]int{{sideAMOpenMin, sideAMCloseMin}, {sidePMOpenMin, sidePMCloseMin}} {
		for sm := session[0]; sm+minutes <= session[1]; sm += minutes {
			em := sm + minutes
			if mins >= sm && mins < em {
				return idx, base.Add(time.Duration(sm) * time.Minute), base.Add(time.Duration(em) * time.Minute), true
			}
			idx++
		}
	}
	return -1, time.Time{}, time.Time{}, false
}

func sideBucketWindow(at time.Time) (idx int, start time.Time, end time.Time, ok bool) {
	return sideBucketWindowAt(at, config.CarrierSideBucketMinutes())
}

// sideBucketWindowByIndex 用同一时段表反查桶边界，保证前后样本配对不另造一套时段规则。
func sideBucketWindowByIndex(day time.Time, want, minutes int) (start time.Time, end time.Time, ok bool) {
	if minutes <= 0 || want < 0 {
		return time.Time{}, time.Time{}, false
	}
	day = day.In(cntime.Loc)
	base := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, cntime.Loc)
	idx := 0
	for _, session := range [][2]int{{sideAMOpenMin, sideAMCloseMin}, {sidePMOpenMin, sidePMCloseMin}} {
		for sm := session[0]; sm+minutes <= session[1]; sm += minutes {
			if idx == want {
				return base.Add(time.Duration(sm) * time.Minute), base.Add(time.Duration(sm+minutes) * time.Minute), true
			}
			idx++
		}
	}
	return time.Time{}, time.Time{}, false
}

func sideBucketTolerance(minutes int) time.Duration {
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute / sideBucketToleranceDivisor
}

func sideBucketDurationOK(dur time.Duration, minutes int) bool {
	if minutes <= 0 {
		return false
	}
	tol := sideBucketTolerance(minutes)
	return dur >= time.Duration(minutes)*time.Minute-tol && dur <= time.Duration(minutes)*time.Minute+tol
}

func validSideSample(s sideFlowSample) bool {
	return !math.IsNaN(s.Net) && !math.IsInf(s.Net, 0) && s.Amount > 0 && !s.At.IsZero()
}

// closeBucket 用前一桶最后一个有效样本收口；恰好落在边界上的样本也可作为桶末。
// 不拿后一桶首样 fabrication 成前桶终点，因此 09:59/10:01、11:29/13:00 都无需精确边界样本。
//
// §SIDE-FLOW-PERSIST 2026-11-30：收不了口的桶**照样 append**（Partial=true、Delta=NaN）并记下原因。
// 以前否决即 return ⇒ 桶号在序列里出现洞、且"为什么没斜率"在看板上完全不可见。
func (s *sideFlowState) closeBucket(closeSample, boundarySample sideFlowSample, minutes int) {
	if s.CurrentBucket < 0 || s.BucketStart == nil || !validSideSample(closeSample) {
		return
	}
	start, end, ok := sideBucketWindowByIndex(s.BucketStart.At, s.CurrentBucket, minutes)
	if !ok {
		return
	}
	if validSideSample(boundarySample) && !boundarySample.At.After(end) && boundarySample.At.After(closeSample.At) {
		closeSample = boundarySample
	}
	if closeSample.At.After(end) {
		return
	}
	dur := closeSample.At.Sub(s.BucketStart.At)
	if !sideBucketDurationOK(dur, minutes) {
		s.BucketClose = "duration"
		s.Buckets = append(s.Buckets, sideFlowBucket{
			Index: s.CurrentBucket, Start: start, End: end, Delta: math.NaN(),
			Partial: true, Source: closeSample.Source,
		})
		return
	}
	// 缓存样本的 Net/Amount 恒定（替补锁定后就是这种形态）⇒ 分母差为 0，做不出 delta。
	if closeSample.Amount <= s.BucketStart.Amount {
		s.BucketClose = "amount_flat"
		s.Buckets = append(s.Buckets, sideFlowBucket{
			Index: s.CurrentBucket, Start: start, End: end, Delta: math.NaN(),
			Partial: true, Source: closeSample.Source,
		})
		return
	}
	delta := signalctl.FlowPctToDelta(closeSample.Net-s.BucketStart.Net, closeSample.Amount-s.BucketStart.Amount)
	if math.IsNaN(delta) {
		s.BucketClose = "delta_nan"
		s.Buckets = append(s.Buckets, sideFlowBucket{
			Index: s.CurrentBucket, Start: start, End: end, Delta: math.NaN(),
			Partial: true, Source: closeSample.Source,
		})
		return
	}
	s.BucketClose = ""
	s.Buckets = append(s.Buckets, sideFlowBucket{
		Index: s.CurrentBucket, Start: start, End: end, Delta: delta,
		Partial: s.CurrentBucket == 0, Source: closeSample.Source,
	})
}

// observe 只接收 CNY 成交额分母的样本；首桶残桶保留展示但不进斜率，午休断相邻桶。
func (s *sideFlowState) observe(now time.Time, sample sideFlowSample, marketDelta float64) {
	if !validSideSample(sample) || !data.IndexAmountIsCNY(sample.Source) {
		return
	}
	// 必须写在**任何分支之前**：下面的换源分支会直接 return，
	// 晚一行就会让"锁定替补的那一轮"丢掉 delta（flowValid 立刻 false）。
	sample.Delta = marketDelta
	now = now.In(cntime.Loc)
	day := data.TradingDayDate(now)
	if s.Day != day {
		s.reset(day)
	}
	minutes := config.CarrierSideBucketMinutes()
	// 指数源切换后累计净额/成交额属于不同分母，旧桶不能与新样本做差。
	// §SIDE-FLOW-PERSIST 2026-11-30：只作废**正在进行的**那个桶（它跨了两个分母），
	// 已收口的桶各自带 Source 保留下来；斜率只取"最新两枚同源且相邻"的一对，
	// 所以跨源做差仍然被结构性禁止，但一次抖动不再清空一天的采样历史。
	// 上午锚、缺口与 13:00 latch 是独立证据，继续保留。
	// 注意：这里**不能 return** —— 落到下面的公共起桶逻辑，"起桶"才只有一处写法。
	if s.Last != nil && s.Last.Source != sample.Source {
		if s.BucketStart != nil && s.CurrentBucket >= 0 {
			s.BucketClose = "source_switch"
		}
		s.BucketStart, s.CurrentBucket = nil, -1
		s.Baseline = nil
		s.SrcSwitches++
	}
	if s.Baseline == nil {
		cp := sample
		s.Baseline, s.Last = &cp, &cp
		idx, _, _, ok := sideBucketWindow(now)
		if ok {
			s.CurrentBucket = idx
			cp2 := sample
			s.BucketStart = &cp2
		}
		return
	}
	previousLast := s.Last
	idx, _, _, ok := sideBucketWindow(now)
	cp := sample
	s.Last = &cp
	if !ok {
		if previousLast != nil {
			s.closeBucket(*previousLast, sample, minutes)
		}
		s.CurrentBucket = -1
		s.BucketStart = nil
		return
	}
	if s.CurrentBucket != idx {
		if previousLast != nil {
			s.closeBucket(*previousLast, sample, minutes)
		}
		s.CurrentBucket = idx
		cp := sample
		s.BucketStart = &cp
	}
	if now.Hour() == 11 && now.Minute() >= 0 && now.Minute() < 30 && !math.IsNaN(marketDelta) {
		s.MorningAnchor = marketDelta
		s.MorningAnchorAt = now
		// §14.8：记下这条锚属于哪条腿，13:00 只做同源差值。
		s.MorningAnchorSource = sample.Source
	}
}

// slopeDelta 返回最近两枚可用桶的斜率（NaN=不可得）；读数原因见 slopeDetail。
func (s *sideFlowState) slopeDelta() float64 {
	v, _ := s.slopeDetail()
	return v
}

// slopeDetail 返回斜率与"为什么不可得"（""=可得）。
// 只取**最新一枚可算桶**与其前一枚；两者都必须非残桶、同源、桶号相邻且首尾相接：
//  1. 跨源一律弃权（净流入是累计量，分母不同）；
//  2. 索引/时间不相接一律弃权（午休与数据洞不能被硬凑成趋势）。
//
// 2026-11-30 施工修正：尾部**被否决的占位桶**（Partial=true，Delta=NaN）跳过不配对——
// 它只是"这个窗口没算出来"的诊断标记，跳过它不等于"拿更早的一对充数"，
// 配对仍必须落在最新那个完整对上。这条同时保住 PM 粘滞用例：一次全量断数
// 不许把已确认的 13:00 放行位掀回上午档。
func (s *sideFlowState) slopeDetail() (float64, string) {
	n := len(s.Buckets)
	if n < 2 {
		return math.NaN(), "buckets_lt2"
	}
	j := n - 1
	for j >= 0 && s.Buckets[j].Partial {
		j--
	}
	if j < 1 {
		return math.NaN(), "partial"
	}
	a, b := s.Buckets[j-1], s.Buckets[j]
	if a.Partial || b.Partial || b.Index != a.Index+1 {
		return math.NaN(), "partial"
	}
	if a.Source == "" || a.Source != b.Source {
		return math.NaN(), "source_mismatch"
	}
	// 相邻桶必须首尾相接；午休跨越会产生明显空隙，不能硬编码某个固定桶号来识别。
	gap := b.Start.Sub(a.End)
	tol := sideBucketTolerance(config.CarrierSideBucketMinutes())
	if gap < -tol || gap > tol {
		return math.NaN(), "time_gap"
	}
	return b.Delta - a.Delta, ""
}

func (s *sideFlowState) bucketDeltas() []float64 {
	out := make([]float64, 0, len(s.Buckets))
	for _, b := range s.Buckets {
		if !b.Partial {
			out = append(out, b.Delta)
		}
	}
	return out
}

func (e *Engine) sidePolicyEnabled() bool {
	return e.cfgMgr != nil && e.cfgMgr.Get().Runtime.SidePolicyEnabledOn()
}

// observeSideGapSeries 复用指数量能序列计算 09:30 缺口，避免为缺口再打一次上游。
func (e *Engine) observeSideGapSeries(now time.Time, series []data.IndexAmountDay, today string) {
	now = now.In(cntime.Loc)
	e.sideMu.Lock()
	defer e.sideMu.Unlock()
	if e.sideFlow.Day != data.TradingDayDate(now) {
		e.sideFlow.reset(data.TradingDayDate(now))
	}
	e.sideFlow.GapAt = now
	e.sideFlow.GapValid = false
	if len(series) < 2 {
		return
	}
	prev, cur := series[len(series)-2], series[len(series)-1]
	if cur.TradeDate == today && prev.TradeDate < today && cur.Open > 0 && prev.Close > 0 {
		e.sideFlow.GapPct = (cur.Open/prev.Close - 1) * 100
		e.sideFlow.GapValid = true
	}
}

// sideGapPct 返回当日 09:30 缺口；无有效读数时弃权，不拿零值冒充平开。
func (e *Engine) sideGapPct(now time.Time) (float64, bool) {
	now = now.In(cntime.Loc)
	day := data.TradingDayDate(now)
	e.sideMu.RLock()
	dayMismatch := e.sideFlow.Day != day
	cached, valid, at := e.sideFlow.GapPct, e.sideFlow.GapValid, e.sideFlow.GapAt
	e.sideMu.RUnlock()
	if dayMismatch {
		e.sideMu.Lock()
		if e.sideFlow.Day != day {
			e.sideFlow.reset(day)
		}
		e.sideMu.Unlock()
	}
	if valid || (!at.IsZero() && now.Sub(at) < 30*time.Second) {
		return cached, valid
	}
	gap := math.NaN()
	if e.indexAmountSeriesFn != nil {
		series, _, err := e.indexAmountSeriesFn(2, cntime.DayOf(now))
		if err == nil && len(series) >= 2 {
			prev, cur := series[len(series)-2], series[len(series)-1]
			if cur.TradeDate == cntime.DayOf(now) && prev.TradeDate < cur.TradeDate && cur.Open > 0 && prev.Close > 0 {
				gap = (cur.Open/prev.Close - 1) * 100
			}
		}
	} else if e.marketAPI != nil {
		if v, err := e.marketAPI.IndexOpenGapToday(cntime.DayOf(now)); err == nil {
			gap = v
		}
	}
	e.sideMu.Lock()
	e.sideFlow.GapAt = now
	e.sideFlow.GapPct = gap
	e.sideFlow.GapValid = !math.IsNaN(gap) && !math.IsInf(gap, 0)
	valid = e.sideFlow.GapValid
	e.sideMu.Unlock()
	return gap, valid
}

// SidePolicySnapshot 返回最近一轮侧策略快照；读面不直接读文件，测试也走同一访问器。
func (e *Engine) SidePolicySnapshot() signalctl.SidePolicyState {
	e.sideMu.RLock()
	defer e.sideMu.RUnlock()
	return e.sideState
}

// writeSidePolicyLatest 原子发布侧策略快照；内容未变时不写，进攻态心跳例外由 epoch 体现。
func (e *Engine) writeSidePolicyLatest(st signalctl.SidePolicyState, now time.Time) {
	if e.sideLatestPath == "" {
		return
	}
	body, err := json.Marshal(st)
	if err != nil {
		return
	}
	e.sideMu.Lock()
	defer e.sideMu.Unlock()
	changed := string(body) != e.sideLastBody
	if !changed {
		return
	}
	if err := data.AtomicWrite(e.sideLatestPath, body, 0o644); err != nil {
		fmt.Printf("SIDE_POLICY_LATEST_WRITE_FAIL %v\n", err)
		return
	}
	// §SIDE-BEAR-DIAG（2026-12-04）：状态**变化**时吐一行读数（不变不刷，5s 一轮不能刷屏）。
	// 这一行回答 owner 的"上午净流入+放量为什么还是熊"：bear_why 说是哪一档定的熊，
	// early_block 说早释卡在哪一步。两个值都来自 signalctl 的判定行，本层不重算。
	fmt.Printf("SIDE_POLICY_STATE mode=%s level=%d reason=%s bear_why=%s early_block=%s early_path=%s\n",
		st.Mode, st.Level, st.Reason, st.BearWhy, st.EarlyBlock, st.EarlyPath)
	// §A7-3：持租约者**同时**写根级真源（所有账号读这一份）。账号目录那份保留是为了
	// 迁移期盒子/热更链的旧读法（一个交易日后可以删）。
	e.writeMarketSidePolicy(st)
	e.sideLastBody = string(body)
	e.sideLastWrite = now
}

// writeSideUrgentReq 写加急请求。13:00 用 no_new（带 latch）；牛熊反转用
// reversal（不带 latch，只让热更链按最新快照立刻重烘）。同日每类由调用方去重。
func (e *Engine) writeSideUrgentReq(now time.Time, reason, kind, until string) bool {
	if e.sideUrgentReqPath == "" {
		return false
	}
	day := data.TradingDayDate(now.In(cntime.Loc))
	req := map[string]interface{}{
		"request_id": fmt.Sprintf("%s-%s-%s", day, kind, reason),
		"day":        day, "kind": kind, "until": until,
		"reason": reason, "created_at": now.In(cntime.Loc).Format(time.RFC3339),
	}
	body, err := json.Marshal(req)
	if err != nil {
		return false
	}
	if err := data.AtomicWrite(e.sideUrgentReqPath, body, 0o644); err != nil {
		fmt.Printf("SIDE_POLICY_URGENT_WRITE_FAIL %v\n", err)
		return false
	}
	// §A7-10：侧策略是**市场级**事件 ⇒ 脏表写 market:true（所有账号都要重烘）。
	e.markCarrierUrgent(now, "side_policy", true)
	return true
}

// finiteSideFloat §SIDE-FLOW-PROXY 2026-11-26：engine 侧的有限值判据（signalctl 的同名工具未导出）。
func finiteSideFloat(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// ---------------------------------------------------------------------------
// §SIDE-FLOW-PERSIST 2026-11-30：当日采样状态落盘 / 恢复。
//
// 目的：一次上游抖动或一次 `systemctl restart quant` 不再把当天的桶、上午锚、
// 13:00 latch 与替补粘滞位全部清零（原来要从零再攒 2 个完整桶才可能拿到斜率）。
//
// 三条硬口径：
//  1. 只落**当日**状态；`Day` 不等于今天的文件整份忽略（不是清空——旧文件留着无害）。
//  2. 所有可能为 NaN 的浮点一律用 `*float64`：`json.Marshal` 遇 NaN/Inf 直接报错，
//     那样落盘会在最常见的首轮（MorningAnchor=NaN）静默失效。
//  3. `Last` 整份不参与 durable 指纹（它每轮都变），否则每 5 秒写一次盘；
//     语义变化（桶/锚/latch/粘滞位）立即写，其余靠 60s 心跳刷新在途样本。
// ---------------------------------------------------------------------------

const (
	sideFlowPersistVersion = 1
	sideFlowPersistEvery   = 60 * time.Second // 心跳刷在途样本的间隔；语义变化不等它
	sideFlowMaxBuckets     = 16               // 一天 8 个桶，留一倍余量
)

// sideFlowPersistSample 是落盘的样本（Net/Amount/Delta 均可 NaN ⇒ 指针）。
type sideFlowPersistSample struct {
	Net    *float64  `json:"net,omitempty"`
	Amount *float64  `json:"amount,omitempty"`
	Delta  *float64  `json:"delta,omitempty"`
	Source string    `json:"source"`
	At     time.Time `json:"at"`
}

// sideFlowPersistBucket 是落盘的已收口桶（含被否决的占位桶）。
type sideFlowPersistBucket struct {
	Index   int       `json:"index"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Delta   *float64  `json:"delta,omitempty"`
	Partial bool      `json:"partial,omitempty"`
	Source  string    `json:"source,omitempty"`
}

// sideFlowPersist 是 `accounts/<uid>/side_flow_state.json` 的整体形态。
// 缺口（GapPct/GapAt）刻意不落盘：它由指数日 K 现算、30 秒 TTL，恢复后会自动重取。
type sideFlowPersist struct {
	V                    int                       `json:"v"`
	Day                  string                    `json:"day"`
	Buckets              []sideFlowPersistBucket   `json:"buckets,omitempty"`
	BucketStart          *sideFlowPersistSample    `json:"bucket_start,omitempty"`
	Last                 *sideFlowPersistSample    `json:"last,omitempty"`
	MorningAnchor        *float64                  `json:"morning_anchor,omitempty"`
	MorningAnchorAt      time.Time                 `json:"morning_anchor_at,omitempty"`
	MorningAnchorSource  string                    `json:"morning_anchor_source,omitempty"`
	Latch                signalctl.SidePolicyLatch `json:"latch,omitempty"`
	InflowReleased       bool                      `json:"inflow_released,omitempty"`
	InflowFaded          bool                      `json:"inflow_faded,omitempty"`
	PMReleaseLatched     bool                      `json:"pm_release_latched,omitempty"`
	PMReleaseWritten     bool                      `json:"pm_release_written,omitempty"`
	ColdStartBakeWritten bool                      `json:"cold_start_bake_written,omitempty"`
	DataCompleteBaked    bool                      `json:"data_complete_baked,omitempty"`
	PMChecked            bool                      `json:"pm_checked,omitempty"`
	UrgentWritten        bool                      `json:"urgent_written,omitempty"`
	ProxyMiss            int                       `json:"proxy_miss,omitempty"`
	ProxyMissFirst       time.Time                 `json:"proxy_miss_first,omitempty"`
	ProxyLocked          bool                      `json:"proxy_locked,omitempty"`
	AggDelta             *float64                  `json:"agg_delta,omitempty"`
	AggNet               *float64                  `json:"agg_net,omitempty"`
	AggAmount            *float64                  `json:"agg_amount,omitempty"`
	AggAt                time.Time                 `json:"agg_at,omitempty"`
	SrcSwitches          int                       `json:"src_switches,omitempty"`
	BucketClose          string                    `json:"bucket_close,omitempty"`
	LastMode             string                    `json:"last_mode,omitempty"`
}

// sideFlowPtr 只在有限值时给出指针：NaN/Inf 落 nil（JSON 里缺席 ⇒ 恢复时按 NaN 处理）。
func sideFlowPtr(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	cp := v
	return &cp
}

// sideFlowDeref 与 sideFlowPtr 对称：缺席即用调用方给的默认值（通常是 NaN）。
func sideFlowDeref(p *float64, def float64) float64 {
	if p == nil {
		return def
	}
	return *p
}

// fmtSampleAt 把样本时刻压成读数串；nil（没有样本）与 00:00:00 必须能分开。
func fmtSampleAt(s *sideFlowSample) string {
	if s == nil || s.At.IsZero() {
		return "none"
	}
	return s.At.In(cntime.Loc).Format("15:04:05")
}

// sideFlowPersistView 组装落盘视图；调用方必须持 sideMu（读 e.sideFlow）。
func (e *Engine) sideFlowPersistView() sideFlowPersist {
	st := &e.sideFlow
	p := sideFlowPersist{
		V: sideFlowPersistVersion, Day: st.Day,
		MorningAnchor: sideFlowPtr(st.MorningAnchor), MorningAnchorAt: st.MorningAnchorAt,
		MorningAnchorSource: st.MorningAnchorSource, Latch: st.Latch,
		InflowReleased: st.InflowReleased, InflowFaded: st.InflowFaded,
		PMReleaseLatched: st.PMReleaseLatched, PMReleaseWritten: st.PMReleaseWritten,
		ColdStartBakeWritten: st.ColdStartBakeWritten, DataCompleteBaked: st.DataCompleteBaked,
		PMChecked: st.PMChecked, UrgentWritten: st.UrgentWritten,
		ProxyMiss: st.ProxyMiss, ProxyMissFirst: st.ProxyMissFirst, ProxyLocked: st.ProxyLocked,
		AggDelta: sideFlowPtr(st.AggDelta), AggNet: sideFlowPtr(st.AggNet),
		AggAmount: sideFlowPtr(st.AggAmount), AggAt: st.AggAt,
		SrcSwitches: st.SrcSwitches, BucketClose: st.BucketClose, LastMode: string(st.LastMode),
	}
	if st.Last != nil {
		p.Last = &sideFlowPersistSample{Net: sideFlowPtr(st.Last.Net), Amount: sideFlowPtr(st.Last.Amount),
			Delta: sideFlowPtr(st.Last.Delta), Source: st.Last.Source, At: st.Last.At}
	}
	if st.BucketStart != nil {
		p.BucketStart = &sideFlowPersistSample{Net: sideFlowPtr(st.BucketStart.Net),
			Amount: sideFlowPtr(st.BucketStart.Amount), Delta: sideFlowPtr(st.BucketStart.Delta),
			Source: st.BucketStart.Source, At: st.BucketStart.At}
	}
	for _, b := range st.Buckets {
		p.Buckets = append(p.Buckets, sideFlowPersistBucket{
			Index: b.Index, Start: b.Start, End: b.End, Delta: sideFlowPtr(b.Delta),
			Partial: b.Partial, Source: b.Source,
		})
	}
	return p
}

// persistSideFlowLocked 落盘当日采样状态；调用方必须持 sideMu **写锁**。
// 写入策略：durable 指纹（不含 Last）变了就写；否则每 sideFlowPersistEvery 刷一次心跳。
func (e *Engine) persistSideFlowLocked(now time.Time) {
	if e.sideFlowPath == "" || e.sideFlow.Day == "" {
		return
	}
	p := e.sideFlowPersistView()
	durable := p
	durable.Last = nil
	durableBody, err := json.Marshal(durable)
	if err != nil {
		return
	}
	if string(durableBody) == e.sideFlowSaved && now.Sub(e.sideFlowSavedAt) < sideFlowPersistEvery {
		return
	}
	body, err := json.Marshal(p)
	if err != nil {
		fmt.Printf("[engine] §SIDE-FLOW-PERSIST 序列化失败: %v\n", err)
		return
	}
	if err := data.AtomicWrite(e.sideFlowPath, body, 0o644); err != nil {
		fmt.Printf("[engine] §SIDE-FLOW-PERSIST 落盘失败 %s: %v\n", e.sideFlowPath, err)
		return
	}
	e.sideFlowSaved, e.sideFlowSavedAt = string(durableBody), now
}

// restoreSideFlowState 读当日采样状态。任何不合规都**整份忽略**（回到今天的行为），
// 绝不做"半张表生效"：桶一旦带错源或错窗口，斜率就是假的。
// 返回 state 与一行读数（""=没有可恢复文件，调用方保持默认状态）。
func restoreSideFlowState(path string, now time.Time) (sideFlowState, string) {
	st := newSideFlowState()
	if path == "" {
		return st, ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return st, ""
	}
	var p sideFlowPersist
	if json.Unmarshal(raw, &p) != nil || p.V != sideFlowPersistVersion {
		return st, "corrupt"
	}
	day := data.TradingDayDate(now)
	if p.Day != day {
		return st, "day_mismatch"
	}
	minutes := config.CarrierSideBucketMinutes()
	// 桶：按序接收，遇到第一个不合规就停（桶是追加写的，坏的只会在尾部）。
	for _, b := range p.Buckets {
		if len(st.Buckets) >= sideFlowMaxBuckets {
			break
		}
		// Source 必须非空且是 CNY 分母：空源桶会被 slopeDetail 的同源判据**永久排除**，
		// 表现为"文件里明明有桶、斜率永远不可得"——最典型的静默失效形状，必须当坏件丢掉。
		if b.Source == "" || !data.IndexAmountIsCNY(b.Source) {
			break
		}
		start, end, ok := sideBucketWindowByIndex(now, b.Index, minutes)
		if !ok || b.Start.Before(start.Add(-sideBucketTolerance(minutes))) ||
			b.Start.After(start.Add(sideBucketTolerance(minutes))) || !b.End.Equal(end) {
			break
		}
		st.Buckets = append(st.Buckets, sideFlowBucket{
			Index: b.Index, Start: b.Start, End: b.End,
			Delta: sideFlowDeref(b.Delta, math.NaN()), Partial: b.Partial, Source: b.Source,
		})
	}
	// 样本：At 必须是今天、不在未来、不超过 8 小时；否则丢（宁可丢，不可拿隔夜样本做差）。
	valid := func(s *sideFlowPersistSample) *sideFlowSample {
		if s == nil || s.Source == "" || !data.IndexAmountIsCNY(s.Source) || s.At.IsZero() ||
			data.TradingDayDate(s.At) != day || s.At.After(now.Add(time.Minute)) ||
			now.Sub(s.At) > 8*time.Hour || s.Amount == nil || *s.Amount <= 0 || s.Net == nil {
			return nil
		}
		cp := sideFlowSample{Net: *s.Net, Amount: *s.Amount, Source: s.Source, At: s.At,
			Delta: sideFlowDeref(s.Delta, math.NaN())}
		return &cp
	}
	st.Last = valid(p.Last)
	st.BucketStart = valid(p.BucketStart)
	if st.BucketStart != nil {
		if idx, _, _, ok := sideBucketWindowAt(st.BucketStart.At, minutes); ok {
			st.CurrentBucket = idx
		} else {
			st.BucketStart, st.CurrentBucket = nil, -1
		}
	}
	st.Baseline = st.Last
	// 上午锚：与 updateSidePolicy 里的 anchorValid 同条件（今天 + 11:00–11:29 + 有源）。
	if p.MorningAnchor != nil && !p.MorningAnchorAt.IsZero() &&
		data.TradingDayDate(p.MorningAnchorAt) == day &&
		p.MorningAnchorAt.Hour() == 11 && p.MorningAnchorAt.Minute() < 30 {
		st.MorningAnchor, st.MorningAnchorAt = *p.MorningAnchor, p.MorningAnchorAt
		st.MorningAnchorSource = p.MorningAnchorSource
	}
	if p.Latch.Kind == "no_new" {
		st.Latch = p.Latch
	}
	st.InflowReleased, st.InflowFaded = p.InflowReleased, p.InflowFaded
	st.PMReleaseLatched, st.PMReleaseWritten = p.PMReleaseLatched, p.PMReleaseWritten
	st.ColdStartBakeWritten, st.DataCompleteBaked = p.ColdStartBakeWritten, p.DataCompleteBaked
	st.PMChecked, st.UrgentWritten = p.PMChecked, p.UrgentWritten
	st.ProxyMiss, st.ProxyLocked = p.ProxyMiss, p.ProxyLocked
	if !p.ProxyMissFirst.After(now) {
		st.ProxyMissFirst = p.ProxyMissFirst
	}
	if p.AggAmount != nil && *p.AggAmount > 0 && p.AggNet != nil && !p.AggAt.IsZero() {
		st.AggNet, st.AggAmount, st.AggAt = *p.AggNet, *p.AggAmount, p.AggAt
		st.AggDelta = sideFlowDeref(p.AggDelta, signalctl.FlowPctToDelta(*p.AggNet, *p.AggAmount))
	}
	st.SrcSwitches, st.BucketClose = p.SrcSwitches, p.BucketClose
	switch p.LastMode {
	case "bear":
		st.LastMode = signalctl.SidePolicyBear
	case "range":
		st.LastMode = signalctl.SidePolicyRange
	case "bull":
		st.LastMode = signalctl.SidePolicyBull
	}
	st.Day = day
	return st, fmt.Sprintf("day=%s buckets=%d last=%s src_switches=%d proxy_locked=%v",
		day, len(st.Buckets), fmtSampleAt(st.Last), st.SrcSwitches, st.ProxyLocked)
}

// sampleSideFlow 是 sideFlow.observe 的**唯一**调用点（2026-11-26 §SIDE-FLOW-PROXY）。
//
// 三条纪律：
//  1. 大盘腿成功且未锁定 ⇒ 用大盘样本；
//  2. 大盘腿在 side_proxy_miss_window_sec 时间窗内失败 side_flow_proxy_after_rounds 次
//     ⇒ 切板块合计并**当日锁定**；成功不清零，锁定后即使大盘腿恢复也不切回——
//     observe 在换源时只作废**正在进行的**那个桶（两个分母不能相减），已收口的桶
//     随 `Source` 保留、斜率只认同源相邻的一对（§SIDE-FLOW-PERSIST 2026-11-30）。
//  3. 本轮 clist 熔断但最后一次有效板块合计仍在 side_agg_max_age_sec 内 ⇒
//     用那份缓存造同源自样本（`em:sector_agg`），不弃权；超龄或从未有效 ⇒ 不采样。
//     样本自然过期 ⇒ flowValid=false ⇒ 冷启动 bear（fail-closed）。
func (e *Engine) sampleSideFlow(now time.Time, mkt sideFlowSample, mktOK bool,
	netSum, amtSum float64, nBoards int) {
	// §A7：跟随者不采样（桶只在持租约者那里攒，否则 N 个引擎各攒一份、各算一条斜率）。
	if !e.sideHolder(now) {
		return
	}
	// 总闸读数：生产恒走 config 的编译期常量；引擎字段只在测试里注入 false，
	// 用来钉住"关掉替补腿就回到旧行为（大盘腿失败即不采样）"这条退路。
	proxyOn := config.CarrierSideFlowProxyEnabled()
	if e.sideProxyEnabledFn != nil {
		proxyOn = e.sideProxyEnabledFn()
	}
	after := config.CarrierSideFlowProxyAfterRounds()
	if after < 1 {
		after = 1
	}
	window := time.Duration(config.CarrierSideProxyMissWindowSec()) * time.Second
	aggMaxAge := time.Duration(config.CarrierSideAggMaxAgeSec()) * time.Second
	e.sideMu.Lock()
	// §SIDE-FLOW-PERSIST 2026-11-30：LIFO ⇒ 后注册的先执行，所以**先注册解锁、再注册落盘**，
	// 实际执行顺序是"落盘 → 解锁"（persistSideFlowLocked 假定调用方持写锁）。
	// 挂在**函数级**而不是 observe 之后：ProxyMiss/ProxyLocked 的推进点在 observe 之外。
	defer e.sideMu.Unlock()
	defer e.persistSideFlowLocked(now)
	if mktOK && !e.sideFlow.ProxyLocked {
		// 成功不清零 ProxyMiss：时通时断时"连续失败"永远达不到阈值。
		e.sideFlow.observe(now, mkt, mkt.Delta)
		return
	}
	if !proxyOn {
		return
	}
	// 走到这里说明本轮大盘腿没成功（或已锁定替补）：无论 clist 是否有效，
	// 都按时间窗记一次失败。计数只有这一处，避免"两本账"。
	if !e.sideFlow.ProxyLocked {
		if e.sideFlow.ProxyMissFirst.IsZero() || now.Sub(e.sideFlow.ProxyMissFirst) > window {
			e.sideFlow.ProxyMissFirst, e.sideFlow.ProxyMiss = now, 0
		}
		e.sideFlow.ProxyMiss++
		if e.sideFlow.ProxyMiss >= after {
			e.sideFlow.ProxyLocked = true
		}
	}
	// 本轮 clist 聚合无效 ⇒ 用最后一次有效板块合计（落库口径）兜底；
	// 超龄 / 从未有效 ⇒ 不采样，样本自然过期后 fail-closed。
	proxyDelta := signalctl.FlowPctToDelta(netSum, amtSum)
	if nBoards < sectorAggMinBoards || math.IsNaN(proxyDelta) {
		aggDelta := signalctl.FlowPctToDelta(e.sideFlow.AggNet, e.sideFlow.AggAmount)
		fresh := !e.sideFlow.AggAt.IsZero() && now.Sub(e.sideFlow.AggAt) <= aggMaxAge &&
			finiteSideFloat(e.sideFlow.AggDelta) && finiteSideFloat(aggDelta) &&
			e.sideFlow.AggAmount > 0 && math.Abs(aggDelta-e.sideFlow.AggDelta) < 1e-9
		if fresh {
			e.sideFlow.observe(now, sideFlowSample{
				Net: e.sideFlow.AggNet, Amount: e.sideFlow.AggAmount,
				Source: "em:sector_agg", At: now, Delta: e.sideFlow.AggDelta,
			}, e.sideFlow.AggDelta)
		}
		return
	}
	if !e.sideFlow.ProxyLocked {
		return
	}
	e.sideFlow.observe(now, sideFlowSample{
		Net: netSum, Amount: amtSum, Source: "em:sector_agg", At: now,
	}, proxyDelta)
}

// updateSidePolicy 在资金流/指数读数装配后调用；13:00 两路独立就绪，任一命中立即写 req。
func (e *Engine) updateSidePolicy(now time.Time, regime *signalctl.Regime) {
	now = now.In(cntime.Loc)
	// §A7（2026-12-02）：市场级侧策略只有持租约的引擎能**采样与决策**；其余引擎只跟随根级真源。
	// 放在函数最前面（defer 之前）：跟随者连"采样状态落盘"都不该跑，否则 N 份
	// side_flow_state.json 会各自成斜率。
	if !e.sideHolder(now) {
		e.followMarketSide(now)
		return
	}
	day := data.TradingDayDate(now)
	// §SIDE-FLOW-PERSIST 2026-11-30：函数级落盘（自取一次写锁，返回前执行）。
	// 本函数有 9 处粘滞位/锁存写入与两处早退，逐点挂必漏；durable 指纹相同即不写。
	defer func() {
		e.sideMu.Lock()
		e.persistSideFlowLocked(now)
		e.sideMu.Unlock()
	}()
	enabled := e.sidePolicyEnabled()
	e.sideMu.Lock()
	if e.sideFlow.Day != day {
		e.sideFlow.reset(day)
	}
	latch := e.sideFlow.Latch
	if latch.Kind == "no_new" && hhmmSideAt(now) >= config.CarrierSidePMBlockUntil() {
		latch = signalctl.SidePolicyLatch{}
		e.sideFlow.Latch = latch
	}
	slope, slopeWhy := e.sideFlow.slopeDetail()
	buckets := e.sideFlow.bucketDeltas()
	bucketSrc := ""
	if n := len(e.sideFlow.Buckets); n > 0 {
		bucketSrc = e.sideFlow.Buckets[n-1].Source
	} else if e.sideFlow.Last != nil {
		bucketSrc = e.sideFlow.Last.Source
	}
	srcSwitches, bucketClose := e.sideFlow.SrcSwitches, e.sideFlow.BucketClose
	morningAnchor, morningAt := e.sideFlow.MorningAnchor, e.sideFlow.MorningAnchorAt
	morningSrc := e.sideFlow.MorningAnchorSource
	pmChecked, urgentWritten := e.sideFlow.PMChecked, e.sideFlow.UrgentWritten
	released, faded := e.sideFlow.InflowReleased, e.sideFlow.InflowFaded
	pmReleaseLatched := e.sideFlow.PMReleaseLatched
	e.sideMu.Unlock()

	// 缺口只参与权重/剧本，不单独触发资金安全硬闸。
	gap, gapValid := e.sideGapPct(now)
	idxPct, idxDay, idxStale := e.indexChangePctNow(now)
	indexValid := !math.IsNaN(idxPct) && !math.IsInf(idxPct, 0) && !idxStale && idxDay == day
	marketDelta := math.NaN()
	deltaSource := ""
	flowValid := false
	asOf := now
	e.sideMu.RLock()
	last := e.sideFlow.Last
	e.sideMu.RUnlock()
	// 样本是唯一的新鲜度真源：regime 里的有限值只说明"今天写过库"，
	// 不代表这一轮有读数（observe 停一轮，90 s 后样本就过期）。
	sampleFresh := last != nil && data.IndexAmountIsCNY(last.Source) &&
		!last.At.IsZero() && now.Sub(last.At) <= 90*time.Second
	if sampleFresh {
		asOf = last.At
		if strings.HasPrefix(last.Source, "em:sector_agg") {
			// 替补源：delta 只能来自样本本身。regime 那份是大盘腿的，
			// 混用等于"读 A 的数、贴 B 的标签"。
			if finiteSideFloat(last.Delta) {
				marketDelta, deltaSource = last.Delta, "sector_agg"
			}
		} else if regime != nil && finiteSideFloat(regime.FlowMarketDelta) {
			marketDelta, deltaSource = regime.FlowMarketDelta, "index"
		}
	}
	flowValid = sampleFresh && !math.IsNaN(marketDelta)
	anchorValid := !math.IsNaN(morningAnchor) && !morningAt.IsZero() &&
		morningAt.Hour() == 11 && morningAt.Minute() < 30 && data.TradingDayDate(morningAt) == day &&
		// §14.8：锚与当期必须同源，否则 13:00 的 pmDelta 是跨源差值，不是趋势。
		last != nil && morningSrc == last.Source
	pmDelta := math.NaN()
	if flowValid && anchorValid {
		pmDelta = marketDelta - morningAnchor
	}
	// §SIDE-INFLOW-EARLY 2026-11-26：量态与 blend 用的是同一个真源
	// （signalctl.VolSurgeDeltaOf：放量 +1 / 缩量 -1 / 平量 0），不另算一遍。
	volSurge, volValid := math.NaN(), false
	if regime != nil && finiteSideFloat(regime.VolSurgeDelta) {
		volSurge, volValid = regime.VolSurgeDelta, true
	}
	st := signalctl.DecideSidePolicy(signalctl.SidePolicyInput{
		Enabled: enabled, MarketState: regimeMarketState(regime), MarketDelta: marketDelta,
		SlopeDelta: slope, BucketDeltas: buckets, GapPct: gap, IndexChangePct: idxPct,
		PMFlowIntensityDelta: pmDelta, IndexValid: indexValid, FlowValid: flowValid,
		PMAnchorValid: anchorValid, Latch: latch, AsOf: asOf, Now: now,
		VolSurgeDelta: volSurge, VolValid: volValid,
		InflowReleased: released, InflowFaded: faded, PMReleaseLatched: pmReleaseLatched,
	})
	st.DeltaSource = deltaSource
	if enabled && !flowValid && !indexValid && math.IsNaN(slope) && !gapValid {
		st = signalctl.FailClosedSidePolicy(day, now, "side_policy_input_missing")
	}
	// 只读诊断：把钳制前的净流入百分比带出来，现场才能分清
	// 「-1 满档」到底是 -3.1% 还是 -30%。不参与任何判定，也不进烘参 digest。
	// 放在 FailClosed 之后，避免被整体替换的分支吞掉。
	if last != nil && last.Amount > 0 {
		st.FlowPctRaw = last.Net / last.Amount * 100
	}
	// §SIDE-FLOW-PERSIST 2026-11-30：六个读数字段（零逻辑），放在 FailClosed 之后——
	// 那个分支整体替换 st（与它今天吞掉 DeltaSource 同形，属既有行为，本批不顺手改）。
	st.SlopeKnown = flowValid && finiteSideFloat(slope)
	st.SlopeUnavail = slopeWhy
	st.BucketSrc = bucketSrc
	st.BucketCount = len(buckets)
	st.SrcSwitches = srcSwitches
	st.BucketClose = bucketClose
	if st.TargetMultiplier > 1 || st.LeftWeight > 1 || st.RightWeight > 1 {
		step := int64(config.CarrierSideFreshnessHeartbeatSec())
		epoch := now.Unix() / step
		st.FreshnessEpoch = epoch
		st.AsOf = time.Unix(epoch*step, 0).In(cntime.Loc)
		st.AsOfUnix = st.AsOf.Unix()
	}
	if !enabled {
		// disabled 快照仍带当日身份，读面才能把"明确未启用"与"文件缺失"分开。
		st.Day = day
		st.AsOf = time.Time{}
	}
	st = signalctl.ApplySidePolicyFreshness(st, now)

	// 当轮刚翻面的三个标记：只用于"要不要写一次加急"，不进任何状态。
	releasedNow, fadedNow, pmReleaseNow := false, false, false
	// §SIDE-INFLOW-EARLY 状态机：当日早释/回落各最多一次。
	if enabled && flowValid {
		e.sideMu.Lock()
		if st.Reason == "inflow_reversal_early" && !e.sideFlow.InflowReleased {
			e.sideFlow.InflowReleased = true
			releasedNow = true
		}
		if e.sideFlow.InflowReleased && !e.sideFlow.InflowFaded &&
			!math.IsNaN(marketDelta) && marketDelta < config.CarrierSideInflowFadeDelta() {
			e.sideFlow.InflowFaded = true
			fadedNow = true
		}
		e.sideMu.Unlock()
	}
	// §SIDE-PM-GATE：确认过就当日粘滞——下午读数抖动不许让 PM 档反复翻面
	// （每次翻面都改 digest ⇒ 一次客户端有序重启）。
	e.sideMu.Lock()
	if st.PMRelease && !e.sideFlow.PMReleaseLatched {
		e.sideFlow.PMReleaseLatched = true
		pmReleaseNow = true
	}
	pmWritten := e.sideFlow.PMReleaseWritten
	e.sideMu.Unlock()
	// range 的 ramp 恒 1.0，这一档对它不起作用 ⇒ 不为它多烘一次（多一次客户端重启）。
	if pmReleaseNow && !pmWritten &&
		(st.Mode == signalctl.SidePolicyBear || st.Mode == signalctl.SidePolicyBull) {
		if e.writeSideUrgentReq(now, "pm_release", "reversal", "15:00") {
			e.sideMu.Lock()
			e.sideFlow.PMReleaseWritten = true
			e.sideMu.Unlock()
		}
	}
	if regime != nil {
		regime.SidePolicy = st
	}
	e.sideMu.Lock()
	e.sideState = st
	e.sideMu.Unlock()
	e.writeSidePolicyLatest(st, now)

	// 2026-11-25 owner：两条 urgent req，各当天最多一次——
	// ① 开盘先烘一次：不管数据齐不齐，先把"缺数按弃权 + 35% 动态仓位"的剧本推下去；
	// ② 数据齐后再烘一次：这是反转/确认（bear/range/bull 都烘），别等 13:00 常规轮。
	e.sideMu.RLock()
	coldDone, dataDone := e.sideFlow.ColdStartBakeWritten, e.sideFlow.DataCompleteBaked
	e.sideMu.RUnlock()
	if enabled && !coldDone {
		if e.writeSideUrgentReq(now, "cold_start_open", "reversal", "15:00") {
			e.sideMu.Lock()
			e.sideFlow.ColdStartBakeWritten = true
			e.sideMu.Unlock()
		}
	}
	if releasedNow {
		e.writeSideUrgentReq(now, "inflow_reversal_early", "reversal", "15:00")
	}
	// owner 2026-11-26：收回也加急（"该收紧的时候不要等下一班"）。
	// 安全的前提是 InflowFaded 当日粘性 ⇒ 一天最多一次，不存在"收回→再放开→再收回"。
	if fadedNow {
		e.writeSideUrgentReq(now, "inflow_fade", "reversal", "15:00")
	}
	if enabled && !dataDone && !releasedNow && !released &&
		flowValid && indexValid && !math.IsNaN(slope) {
		if e.writeSideUrgentReq(now, "data_complete_reversal", "reversal", "15:00") {
			e.sideMu.Lock()
			e.sideFlow.DataCompleteBaked = true
			e.sideMu.Unlock()
		}
	}
	e.sideMu.Lock()
	e.sideFlow.LastMode = st.Mode
	e.sideMu.Unlock()

	// 未启用或当日已处理过 checkpoint 时，不再重复写加急请求。
	if !enabled || pmChecked || urgentWritten {
		return
	}
	hhmm := hhmmSideAt(now)
	if hhmm < config.CarrierSidePMCheckFrom() || hhmm > sidePMCheckGraceEnd {
		return
	}
	indexHit := indexValid && idxPct <= config.CarrierSidePMIndexDropPct()
	flowHit := flowValid && anchorValid && !math.IsNaN(pmDelta) && pmDelta <= -config.CarrierSideFlowPMDelta()
	if !indexHit && !flowHit {
		if indexValid && flowValid && anchorValid {
			e.sideMu.Lock()
			e.sideFlow.PMChecked = true
			e.sideMu.Unlock()
		}
		return
	}
	reason := "pm1300_index_drop"
	if indexHit && flowHit {
		reason = "pm1300_both"
	} else if flowHit {
		reason = "pm1300_flow_drop"
	}
	latch = signalctl.SidePolicyLatch{Kind: "no_new", Until: config.CarrierSidePMBlockUntil(), Reason: reason}
	st.Latch = latch
	if until, err := time.Parse("15:04", latch.Until); err == nil {
		st.LatchUntilUnix = time.Date(now.Year(), now.Month(), now.Day(), until.Hour(), until.Minute(), 0, 0, cntime.Loc).Unix()
	}
	st.AllowNew = false
	st.Reason = "pm1300_latch"
	if regime != nil {
		regime.SidePolicy = st
	}
	e.sideMu.Lock()
	e.sideState = st
	e.sideMu.Unlock()
	e.writeSidePolicyLatest(st, now)
	if !e.writeSideUrgentReq(now, reason, "no_new", config.CarrierSidePMBlockUntil()) {
		return
	}
	e.sideMu.Lock()
	e.sideFlow.Latch = latch
	e.sideFlow.PMChecked = true
	e.sideFlow.UrgentWritten = true
	e.sideMu.Unlock()
}

func regimeMarketState(r *signalctl.Regime) string {
	if r == nil {
		return ""
	}
	return r.MarketState
}

func hhmmSideAt(t time.Time) string { return t.In(cntime.Loc).Format("15:04") }
