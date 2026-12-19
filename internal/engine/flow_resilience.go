// flow_resilience.go — §292 §FLOW-RESILIENCE 资金流腿的进程内韧性状态（2026-12-02，A8-3..A8-6）。
//
// 与 data 包那份（flow_resilience.go：单飞/重试/失败率熔断）分工不同：
//   - data 包管"一次请求怎么取"（重试、熔断、降级主机）；
//   - 本文件管"多久取一次、取不到时能不能用旧值、读数怎么分家"（TTL 降频、LKG、相位错开、观测键）。
//
// 四条纪律（改动前必读）：
//  1. **降频不是停摆**：交易时段内永远保留 600s 的兜底探测（A8-3）。把腿彻底关掉等于
//     把"间歇抖动"变成"结构性缺数"，那是这批要修的问题本身。
//  2. **LKG 必须带年龄且必须标源**：用旧值时必须 `source=lkg` + `market_stale=true` +
//     `market_age_sec`；超过 `flowLKGMaxAge` 一律 NaN 弃权（与今天逐字节一致）。
//     "静默旧值"比"没有值"危险得多——它让下游以为这是刚取到的。
//  3. **相位错开只影响首次取数起点**：稳态仍是 base TTL，单账号部署的刷新节奏一个字节都不变。
//  4. **读数不加路由**：全部并进既有 `/api/status.flow`（契约台账与 §115 派生计数不动）。
//
// §ADAPTIVE-THROTTLE（2026-12-12）：降频档位**不再自己算一份**，改为 `data.Throttle()` 的镜像——
// `noteFlowRound` 只喂观测，档位由 registry 的 tier 派生；TTL 也优先问 registry（未观测过的 scope
// 回落今天的常量，Normal 档逐字节等于今天）。豁免名单见方案 §3.6.1 末段：LKG 年龄与"别人账本的
// 新鲜度"（sizingCtxTTL / buyReserveTTL / riskBreakRateTTL）**不参与**节奏调整。
//
// English: in-process resilience state for the money-flow legs — cadence downshift (A8-3),
// same-day LKG with explicit staleness (A8-4), first-fetch phase offset for 1:N (A8-5) and the
// three-state readout (A8-6). No new routes. §ADAPTIVE-THROTTLE: the downshift level is now a
// mirror of the throttle registry tier instead of a second bookkeeping copy.
package engine

import (
	"hash/fnv"
	"log"
	"time"

	"quant-trading-v2/internal/data"
)

const (
	// flowTTLSlow 降频一档：连续 3 轮整轮失败后 60s→180s。
	flowTTLSlow = 180 * time.Second
	// flowTTLFloor 降频二档（兜底探测）：连续 5 轮失败后 600s。**不是 0、不是停摆**。
	flowTTLFloor = 600 * time.Second
	// flowLKGMaxAge 同日 LKG 的最大可用年龄（与指数 LKG 同尺：10 分钟）。
	// 超窗 ⇒ 弃权（NaN），绝不无限期沿用旧值。
	flowLKGMaxAge = 10 * time.Minute
	// flowPhaseMaxSec 1:N 相位错开的上界（秒）：按 uid 哈希摊到 0..19s。
	// 为什么必须小于 base TTL 的三分之一：错开是为了"不同秒打同一接口"，
	// 若接近 TTL 就变成"不同引擎刷新周期不同"，那会让大盘读数在引擎之间漂移。
	// §ADAPTIVE-THROTTLE §3.6.2：Fast 档把 TTL 压到 30s 后，20s 会破掉"≤TTL/3"这条不变量，
	// 所以实际上界走 flowPhaseMaxSecFor（min(20s, ttl/3)），本常量只是它的上沿。
	flowPhaseMaxSec = 20
	// flowWriteMinInterval §ADAPTIVE-THROTTLE §5.5：同一 day 的行在 15s 内重复 upsert 直接跳过
	// （只写内存值，落库延后到下一个窗口）。**常量不是旋钮**：这是提速的副作用闸，不是配置面。
	flowWriteMinInterval = 15 * time.Second
)

const (
	// flowScope 资金流腿的 registry scope（方案 §3.2 命名 scope 表）。
	// 同一 scope 上的"多个消费者"共享一份状态：大盘 fflow 与板块 clist 打的是同一族上游。
	flowScope = "em:flow"
	// quoteFactorScope 量比腿取数缓存的上游 scope。量比腿吃的是指数日K（东财主腿 / 新浪兜底），
	// 与资金流不是同一个上游健康问题，因此单列一格（降速互不连坐）。
	quoteFactorScope = "em:quote"
)

// throttleRegistry 取本引擎的节流登记处。
// 装配期未注入时回落进程级单例（`bare &Engine{}` 的用例与旧装配路径都还能跑），
// 这样"这条腿有没有 registry"不会变成第二套判据。
func (e *Engine) throttleRegistry() *data.Registry {
	if e != nil && e.throttle != nil {
		return e.throttle
	}
	return data.Throttle()
}

// flowTTLForLevel 把降频等级映射成当前 TTL（纯函数，供取数闸与读数共用一处）。
//
// **刻意保持纯 level 映射**：既有用例与 `market_ttl_sec` 读数钉的就是 0/1/2 三档常量；
// registry 接管后另有 `flowTTL()` 走 tier，两者分工见下。
func flowTTLForLevel(level int) time.Duration {
	switch {
	case level >= 2:
		return flowTTLFloor
	case level == 1:
		return flowTTLSlow
	default:
		return flowMoneyTTL
	}
}

// flowTTL 本引擎资金流腿当前应使用的取数间隔。
//
// 两级取值：registry 已经观测过 `em:flow` ⇒ 问它（Fast 档会加速、Slow/Floor 会降速）；
// 尚未观测过（刚启动 / 开关关闭）⇒ 回落今天的 level 常量，行为与旧版逐字节一致。
func (e *Engine) flowTTL() time.Duration {
	reg := e.throttleRegistry()
	if reg == nil || !reg.Registered(flowScope) {
		e.flowMoneyMu.RLock()
		level := e.flowDowngrade
		e.flowMoneyMu.RUnlock()
		return flowTTLForLevel(level)
	}
	return reg.TTL(flowScope, flowMoneyTTL, flowTTLSlow, flowTTLFloor)
}

// flowFactorTTLNow 量比腿当前的取数缓存 TTL（§3.6.1 的 `flowFactorTTL` 那一行）。
//
// registry 已观测过 quoteFactorScope ⇒ 问它（Fast 加速 / Slow·Floor 降速）；
// 尚未观测过（刚启动 / 开关关闭）⇒ 回落今天的常量，行为逐字节一致。
func (e *Engine) flowFactorTTLNow() time.Duration {
	reg := e.throttleRegistry()
	if reg == nil || !reg.Registered(quoteFactorScope) {
		return flowFactorTTL
	}
	return reg.TTL(quoteFactorScope, flowFactorTTL, flowFactorTTL*3, flowFactorTTL*6)
}

// flowDowngradeOfTier 把 registry 的四档压成既有读数用的 0/1/2 三档。
//
// 映射必须显式写：`int(TierOf)` 是 0/1/2/3，直接落进 `flowDowngrade` 会让 3（Floor）
// 被 `flowTTLForLevel` 当成 600s 却与 Fast=0 混淆——那会让读数显示"满速"而实际已降到底。
func flowDowngradeOfTier(t data.Tier) int {
	switch t {
	case data.TierSlow:
		return 1
	case data.TierFloor:
		return 2
	default: // Fast / Normal 都是"没有降频"
		return 0
	}
}

// flowPhaseMaxSecFor 相位错开的上界 = min(flowPhaseMaxSec, ttl/3)。
// Fast 档 TTL=30s 时上界缩到 10s，否则"错开 19s"会落在下一个刷新周期里，等于没起作用。
func flowPhaseMaxSecFor(ttl time.Duration) time.Duration {
	win := time.Duration(flowPhaseMaxSec) * time.Second
	if third := ttl / 3; third < win {
		win = third
	}
	return win
}

// flowPhaseOffset 按 uid 算首次取数的相位错开（0..上界-1 秒，上界随 ttl 缩）。
// 空 uid（共享引擎无成员/旧装配）返回 0＝不错开，行为与今天一致。
func flowPhaseOffset(uid string, ttl time.Duration) time.Duration {
	if uid == "" {
		return 0
	}
	win := flowPhaseMaxSecFor(ttl)
	if win <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return time.Duration(h.Sum32()%uint32(win/time.Second)) * time.Second
}

// noteFlowRound 记录一轮取数的整轮成败，驱动降频等级。
//
// 「整轮失败」的判据是**两条腿都没拿到任何值**：只缺一条腿（大盘拿到、板块没拿到）仍是成功轮——
// 那正是"间歇切断"下的可用态，把它算失败会让降频在最需要刷新的时候把频率压下去。
// 等级变化只打一行点名日志（不许每轮刷）。
//
// §ADAPTIVE-THROTTLE §4.2：成败判据**只喂观测**，档位从 registry 的 tier 派生（不再自己算第二本账）。
func (e *Engine) noteFlowRound(roundOK bool) {
	reg := e.throttleRegistry()
	e.flowMoneyMu.Lock()
	old := e.flowDowngrade
	if roundOK {
		e.flowFailStreak = 0
		e.flowOKStreak++
	} else {
		e.flowOKStreak = 0
		e.flowFailStreak++
	}
	e.flowMoneyMu.Unlock()
	// 观测紧贴成败判定（§338 ⑤ 相邻三行锁）：读侧档位必须是"这一次观测之后"的结论。
	if roundOK {
		reg.Observe(flowScope, data.Outcome{OK: true})
	} else {
		reg.Observe(flowScope, data.Outcome{Fail: true})
	}
	level := flowDowngradeOfTier(reg.TierOf(flowScope))
	e.flowMoneyMu.Lock()
	e.flowDowngrade = level
	fail, ok := e.flowFailStreak, e.flowOKStreak
	e.flowMoneyMu.Unlock()
	if level != old {
		log.Printf("[flowfactor] §FLOW-RESILIENCE level=%d ttl=%v fail_streak=%d ok_streak=%d tier=%s",
			level, e.flowTTL(), fail, ok, reg.TierOf(flowScope).String())
	}
}

// flowWriteDue 本次是否允许落库（§5.5 写库最小间隔）。
//
// 只压**写库**频率，不压取数：内存里的 mktPct/secPct 已经是最新值，`/api/status.flow`
// 与 sectorDeltaFor 读的都是内存，所以提速期间读面不会看到 15s 前的旧数。
// 跨日（day 变了）一律立即放行——昨天的时刻对今天没有约束力。
func (e *Engine) flowWriteDue(now time.Time, day string) bool {
	e.flowMoneyMu.Lock()
	defer e.flowMoneyMu.Unlock()
	if e.flowWriteDay != day || e.flowWriteAt.IsZero() {
		return true
	}
	return now.Sub(e.flowWriteAt) >= flowWriteMinInterval
}

// markFlowWrite 记下本次落库时刻（写失败也记：判据是"上游被打了没有"，不是"库里有没有"）。
func (e *Engine) markFlowWrite(now time.Time, day string) {
	e.flowMoneyMu.Lock()
	e.flowWriteAt, e.flowWriteDay = now, day
	e.flowMoneyMu.Unlock()
}

// storeFlowLKG 记住本轮成功的大盘/板块读数（同日 LKG 的唯一写口）。
// 只记成功值：失败轮不覆盖旧值（否则 LKG 会被自己的失败洗掉）。
func (e *Engine) storeFlowLKG(now time.Time, today string, mktPct, mktDelta, secPct, secDelta *float64) {
	e.flowMoneyMu.Lock()
	defer e.flowMoneyMu.Unlock()
	if e.flowLKFDay != today {
		// 跨日整份作废：昨天的读数今天没有任何意义（资金流按交易日 keyed）。
		e.flowLKFDay = today
		e.flowLKFMktOK, e.flowLKFSecOK = false, false
		e.flowLKFMktPct, e.flowLKFMktDelta = 0, 0
		e.flowLKFSecPct, e.flowLKFSecDelta = 0, 0
	}
	if mktPct != nil && mktDelta != nil {
		e.flowLKFMktPct, e.flowLKFMktDelta = *mktPct, *mktDelta
		e.flowLKFMktOK = true
	}
	if secPct != nil && secDelta != nil {
		e.flowLKFSecPct, e.flowLKFSecDelta = *secPct, *secDelta
		e.flowLKFSecOK = true
	}
	e.flowLKFAt = now
}

// flowLKGWithinAge 判断 LKG 是否仍在可用窗口内（同日 + 年龄 ≤ flowLKGMaxAge + 至少一条腿有值）。
// 最后那条不是冗余：跨日清空后 `flowLKFAt` 仍会被写成"刚才"，只看时间会得到一个
// "窗口内但里面什么都没有"的状态，读数与判据会各说各话。
func (e *Engine) flowLKGWithinAge(now time.Time, today string) bool {
	e.flowMoneyMu.RLock()
	defer e.flowMoneyMu.RUnlock()
	if e.flowLKFDay != today || e.flowLKFAt.IsZero() {
		return false
	}
	if !e.flowLKFMktOK && !e.flowLKFSecOK {
		return false
	}
	age := now.Sub(e.flowLKFAt)
	return age >= 0 && age <= flowLKGMaxAge
}

// flowResilienceReadout §A8-6：三态分家的读数（并进 `/api/status.flow`，不加路由）。
//
// 为什么必须分家：`market_known=false` 今天把"上游挂了""熔断中""从没采过"折成一档，
// 现场只能猜。这里把"失败连击、重试次数、降频档位、是否陈旧"各给一栏。
func (e *Engine) FlowResilience() map[string]any {
	e.flowMoneyMu.RLock()
	failStreak, okStreak, level := e.flowFailStreak, e.flowOKStreak, e.flowDowngrade
	stale, age, src := e.flowMktStale, e.flowMktAge, e.flowMktSrc
	e.flowMoneyMu.RUnlock()
	e.mu.RLock()
	nodes := e.flowNodes
	e.mu.RUnlock()
	out := map[string]any{
		"market_fail_streak":     failStreak,
		"market_ok_streak":       okStreak,
		"market_retry_count":     data.FlowRetryTotal(),
		"market_downgrade_level": level,
		"market_ttl_sec":         int(e.flowTTL().Seconds()),
		"market_stale":           stale,
		"market_age_sec":         int(age.Seconds()),
		"market_src":             src, // fflow / lkg / box:<uid> / ""（本轮还没采到）
		// §A7-6 / B7：谁持资金流写库租约、让出了多少轮、跟随快照读失败多少次。
		// 两个计数是进程内累计（重启归零）；-1 表示"没有租约文件/文件坏"，与 pid=0 分开。
		"flow_writer_skipped":     e.flowWriterSkipped.Load(),
		"flow_snapshot_read_fail": e.flowSnapshotReadFail.Load(),
		// §5.5：因 15s 最小间隔跳过落库的轮数（与"让出写库权"分开计——两者原因不同，
		// 折成一档就看不出"整库在提速"还是"多个引擎在抢租约"）。
		"flow_write_skipped": e.flowWriteSkipped.Load(),
	}
	leasePID, leaseAge := e.flowLeaseReadout(time.Now())
	if leasePID != "" {
		out["flow_lease_owner_pid"] = leasePID
		out["flow_lease_age_sec"] = leaseAge
	}
	// §A8-7：节点链读数并进同一子对象（market_node_fail 只在装配了节点链时出现——
	// 缺席＝"没有这条腿"，与"有腿但 0 次失败"必须分得开）。
	if st := nodes.Stats(); st != nil {
		out["market_node_fail"] = st["node_fail"]
		out["market_nodes"] = st["nodes"]
		out["market_nodes_active"] = st["active"]
		// 节点真取到过数才覆盖 src：否则会把"配置了几台盒子"读成"读数来自盒子"。
		if s, _ := st["src"].(string); s != "" {
			out["market_src"] = s
		}
	}
	return out
}

// FlowDowngradeLevel 当前降频档位（0 满速 / 1 180s / 2 600s），供告警量规读。
// 单列一个只读方法而不是让调用方去读 FlowResilience() 的 map：量规每 30s 喂一次，
// 走 map 会顺带把节点统计与重试计数都构造一遍（那些是给 HTTP 读数用的）。
func (e *Engine) FlowDowngradeLevel() int {
	e.flowMoneyMu.RLock()
	lv := e.flowDowngrade
	e.flowMoneyMu.RUnlock()
	return lv
}

// markFlowMktFresh 记录本轮大盘读数是新鲜的（清掉陈旧标记）。
func (e *Engine) markFlowMktFresh() { e.markFlowMktFreshSrc("fflow") }

// markFlowMktFreshSrc §FLOW-INGEST-PUSH：云端命中标 source=cloud，legacy 仍标 fflow。
func (e *Engine) markFlowMktFreshSrc(src string) {
	e.flowMoneyMu.Lock()
	e.flowMktStale, e.flowMktAge, e.flowMktSrc = false, 0, src
	e.flowMoneyMu.Unlock()
}

// markFlowMktLKG 记录本轮大盘读数来自 LKG，并返回年龄（秒）。
// 年龄在这里一次算清：调用方要拿它同时写库（source）与读数（market_age_sec）。
func (e *Engine) markFlowMktLKG(now time.Time) {
	e.flowMoneyMu.Lock()
	age := now.Sub(e.flowLKFAt)
	if age < 0 {
		age = 0
	}
	e.flowMktStale, e.flowMktAge, e.flowMktSrc = true, age, "lkg"
	e.flowMoneyMu.Unlock()
}

// flowMktSourceTag 写库用的 source 值：陈旧时必须带 lkg 标记（列面是现成的"读数来自哪"）。
// 今天现网只写过 "eastmoney_fflow"，这里追加一个后缀值，不改变既有取值的语义。
func flowMktSourceTag(stale bool) string {
	if stale {
		return "eastmoney_fflow_lkg"
	}
	return "eastmoney_fflow"
}

// sectorMapWithinAge 判断上一份板块逐票表是否仍在可用窗口内（同日 + 年龄 ≤ flowLKGMaxAge）。
// 与大盘 LKG 同一把尺：短窗内沿用、超窗即弃权，绝不无限期拿旧板块表给逐票打分。
func (e *Engine) sectorMapWithinAge(now time.Time, today string) bool {
	e.flowMoneyMu.RLock()
	defer e.flowMoneyMu.RUnlock()
	if e.sectorDeltaDay != today || len(e.sectorDeltaMap) == 0 || e.sectorDeltaAt.IsZero() {
		return false
	}
	age := now.Sub(e.sectorDeltaAt)
	return age >= 0 && age <= flowLKGMaxAge
}
