// funds_today.go — §FUNDS-TODAY（2026-10-28）当日资金帧的「信号仓侧」发布点与定权上下文。
//
// 背景（方案 §7.1 首日实测暴露的发布点缺陷）：
// 资金帧原先只在**实盘 T 循环**里写，于是「做 T 没开（sizing.t.enabled=false）/ 当天没做一笔 T」
// 的日子，卡片上永远是「今日尚未定权」——而信号仓的定权（MS / 目标 / 剩余）与 T 开不开毫无关系。
// 盘中引擎明明算出了 MS（stderr 有 MS=0.765 的日志），卡片却看不到。
//
// 本文件把两件事收口：
//  1. 定权上下文（MS / 盲区 / 指数涨跌）走**唯一计算出口** sizingContextFor：
//     同一轮里「资金帧发布」与「T 参数解析」都要用 MS，两处各算一次就有"同轮两个 MS"的漂移风险
//     （目标制一旦拿到两个不同的 MS，卡片上的目标与实际开腿用的额度就对不上）。短窗缓存解决这件事。
//  2. 目标/当前/剩余的**唯一公式** fundsTargetCurRoom：
//     信号仓资金帧与 T 额度共用同一套式子，杜绝"卡片显示剩余 3 万、T 腿按剩余 2 万算"的双账。
//
// 帧的写入分工（两侧各有写者，字段互不覆盖）：
//   - 信号仓侧（账户资金 + MS + 目标/当前/剩余）：**打分循环**每轮发布（去重 10s）——本文件。
//   - T 侧（额度/可用 T 现金/在途腿/当日 T 收益）：**T 循环**发布（见 intraday_t_live.go）。
//
// T 没跑时 T 侧保持上一帧并由 t_at 标出取数时刻（前端据此判"已过期"），**绝不伪造 0**。
package engine

import (
	"context"
	"fmt"
	"log"
	"math"
	"runtime/debug"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/metrics"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// pendingAgeSec §P1-1 在途单已滞留秒数：优先按撤单请求时刻，其次按委托创建时刻。
// 两个时间串都兼容 RFC3339 与 "2006-01-02 15:04:05" 两种存量格式；解析失败返回 0
// （宁可不显示时长，也不编一个假数字）。
func pendingAgeSec(now time.Time, pb store.PendingBuy) float64 {
	raw := pb.CancelRequestedAt
	if raw == "" {
		raw = pb.CreatedAt
	}
	if raw == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, cntime.Loc); err == nil {
			if sec := now.Sub(t).Seconds(); sec > 0 {
				return sec
			}
			return 0
		}
	}
	return 0
}

// sizingCtxTTL 定权上下文的缓存窗口。
//
// 取 10s：两个消费点（打分轮 5s 一跳 + 落盘）之间的最大间隔就是一轮打分周期，
// 窗口内复用同一份读数 ⇒ 同一轮里的资金帧与 T 额度必然拿到同一个 MS。
// 上界 10s 也意味着市场态变化后最多 10s 才反映到卡片上——MS 是慢变量，这个延迟可接受。
const sizingCtxTTL = 10 * time.Second

// sizingCtx 一份定权上下文：市场缩放、纯市场因子、账户回撤读数、关键读数缺失标记、大盘指数涨跌。
type sizingCtx struct {
	MS float64 // 有效动态仓位缩放（含 riskBudgetCap；不含账户回撤；<=0 视为尚未定权，回落 1.0）
	// MarketFactor §MARKET-SCALE-ACCOUNT-CAP：纯市场因子（不含 riskBudgetCap/账户回撤），
	// T 池/T 环境门/T 单票额度唯一消费它。
	MarketFactor float64
	// AccountScale 账户回撤 cap 独立读数（0=缺数/关闭/弃权；仅展示/诊断，不参与目标或 T）。
	AccountScale     float64
	TargetMultiplier float64 // 侧策略战略目标乘子；T 额度不消费
	// TimeRamp D7 释放因子（熊市 0.35/0.50/1.00；牛市恒 1.15，2026-12-02）；
	// T 额度与单笔基础比例不消费。
	TimeRamp float64
	// RampSource 这一档的名字（ramp_bull / ramp_bear_am 等），供资金帧 target_ramp_src 读面。
	RampSource string
	Missing    bool // 关键市场读数缺失（数据盲区）：目标封顶半仓且当天不做 T
	// MissingDims 缺的是哪几维（signalctl.MissingDim* 机读码）。§INDEX-BLIND：
	// 只有 Missing 的现场，操作者得自己猜"该去查状态机、情绪还是指数"——
	// 11-02 那次三键里掉的是大盘指数，而这句话只能靠对时间线反推出来。
	MissingDims []string
	// IndexSource / IndexStale 这一轮点位的来源与"是否回退值"（空=没取到；stale=陈旧但真实）。
	// 处置方向取决于**谁断了**：eastmoney 断→查上游可达性；sina/tencent 接管→说明主链在退；
	// 全空→三条腿一起断，那才是盲区。
	IndexSource string
	IndexStale  bool
	IndexPct    float64 // 大盘指数涨跌（%），T 的环境门用它
	At          time.Time
}

func (c sizingCtx) targetMultiplier() float64 {
	// 黄金坑回购期：资金卡与下单闸共用同一口径。**只抬不压**（owner 2026-12-02）：
	// bear 的 TM<1 归 1.0，bull 的 TM>1 保留（牛市可以顶穿 14:00 的中性化）。
	if signalctl.SideBuyFullRelease(c.At) {
		if c.TargetMultiplier > 1 {
			return c.TargetMultiplier
		}
		return 1.0
	}
	if c.TargetMultiplier <= 0 || math.IsNaN(c.TargetMultiplier) {
		return 1.0
	}
	return c.TargetMultiplier
}

// timeRamp D7 释放因子；0/NaN/Inf 一律 1.0（未注入 = 今天的行为）。
// 牛市 1.15 在盲区里也照原样放行（owner 2026-12-02：牛市可以顶穿盲区 50% 封顶）。
func (c sizingCtx) timeRamp() float64 {
	if c.TimeRamp <= 0 || math.IsNaN(c.TimeRamp) || math.IsInf(c.TimeRamp, 0) {
		return 1.0
	}
	return c.TimeRamp
}

// sizingContextFor 取该账号的定权上下文（短窗缓存）。
//
// 为什么缓存而不是每处现算：MS 是"目标仓位"的唯一乘数，同一轮里算两次就可能拿到两个值
// （主循环并发刷新情绪相位/市场态时两次采样点不同）——卡片上的目标与实际开腿用的额度会对不上，
// 而这两者一旦漂移，操作者看到的"剩余空间"就是假的。
//
// 缓存失效只靠时间窗（10s），不靠"配置变了"这类事件：sizing 配置盘中热改的下一轮即生效
// （窗口到期后重算），而 MS 本身是慢变量，10s 内的复用不会掩盖真实变化。
func (e *Engine) sizingContextFor(uid string) sizingCtx {
	if uid == "" {
		uid = e.liveOwner()
	}
	e.mu.RLock()
	c, ok := e.sizingCtxCache[uid]
	e.mu.RUnlock()
	if ok && !c.At.IsZero() && time.Since(c.At) < sizingCtxTTL {
		return c
	}
	r := e.regimeForAccount(uid)
	res := signalctl.ComputeSizing(r, combat_agent.Signal{})
	ms := res.MarketScale
	if ms <= 0 {
		ms = 1.0 // 未定权时的安全回落：与 T 参数解析旧行为逐字一致（目标按满额算，不凭空缩仓）
	}
	mf := res.MarketFactor
	if mf <= 0 {
		// 旧/不可得路径回落：先退到有效 MS，再不行按 1.0（与旧未定权兜底一致）。
		if res.MarketScale > 0 {
			mf = res.MarketScale
		} else {
			mf = 1.0
		}
	}
	acctScale := res.AccountScale // 0 保持 0（缺数/关闭/弃权），不伪造 1.0 进入展示
	// §INDEX-BLIND：来源与陈旧位与本轮 MS 同源取（引擎侧 30s 短窗缓存的伴随字段），
	// 这样卡片上的"谁给的点位"与"据此定的权"一定是同一份，不会一处新一处旧。
	e.mu.RLock()
	idxSrc, idxStale := e.idxQuoteSrc, e.idxQuoteStale
	e.mu.RUnlock()
	// D7：ramp 与 MS/TM 同一份快照取，卡片与开腿不会各算一次。
	ramp, rampSrc := signalctl.SideTimeRampWithSource(r.SidePolicy, time.Now())
	c = sizingCtx{
		MS:               ms,
		MarketFactor:     mf,
		AccountScale:     acctScale,
		TargetMultiplier: signalctl.TargetMultiplierForIntent(r.SidePolicy, "new"),
		TimeRamp:         ramp,
		RampSource:       rampSrc,
		Missing:          res.MissingKeyInput,
		MissingDims:      res.MissingKeyDims,
		IndexSource:      idxSrc,
		IndexStale:       idxStale,
		IndexPct:         r.IndexChangePct,
		At:               time.Now(),
	}
	// 盲区必须当场出声：NaN 这条路径今天**一行日志都不打**（只有回退成功才打 §BUG-INDEX），
	// 于是"整天封顶半仓"在日志里只留下"回退中"的尾巴，缺哪一维要靠对时间线反推。
	// 节流判据与推进基线分成两个函数（只读判定不许顺手把基线推走，§FIX-20261028-F02 同一条纪律）。
	if res.MissingKeyInput && e.blindLogDue(res.MissingKeyDims, c.At) {
		e.markBlindLogged(res.MissingKeyDims, c.At)
		log.Printf("[engine] §DYN-BLIND 关键读数缺失：dims=%v 目标封顶 %.0f%% 且当天不做 T；"+
			"index_source=%q index_stale=%v（60s 节流；先查这三条腿谁断了，别查闸门）",
			res.MissingKeyDims, signalctl.MissingKeyTargetCap()*100, idxSrc, idxStale)
	}
	e.mu.Lock()
	if e.sizingCtxCache == nil {
		e.sizingCtxCache = map[string]sizingCtx{}
	}
	e.sizingCtxCache[uid] = c
	e.mu.Unlock()
	return c
}

// blindLogThrottle §DYN-BLIND 的节流窗：60s 一条。
// 不节流就是每轮一条（打分 5s + 资金心跳 10s + T 参数各调一次），一天几万条把 stderr 冲烂；
// 完全节流又不行——盲区持续 3 小时与持续 30 秒在日志里必须看得出来，所以**维度组合变了立刻出声**。
const blindLogThrottle = 60 * time.Second

// blindLogDue 只读判定：这一组维度该不该出声（不推进任何基线）。
// 拆成"只读判定 + 唯一写入点"两个函数是 §FIX-20261028-F02 的纪律：
// 判定里顺手推基线，会让"因早退没打日志"也把下次出声的机会吃掉的（10-28 那天就是这样几乎不再发帧）。
func (e *Engine) blindLogDue(dims []string, now time.Time) bool {
	key := strings.Join(dims, "|")
	e.mu.RLock()
	defer e.mu.RUnlock()
	if key != e.blindLogKey {
		return true
	}
	return e.blindLogAt.IsZero() || now.Sub(e.blindLogAt) >= blindLogThrottle
}

// markBlindLogged 推进出声基线的**唯一**写入点（与 blindLogDue 成对，用例盯这对形状）。
func (e *Engine) markBlindLogged(dims []string, now time.Time) {
	e.mu.Lock()
	e.blindLogKey = strings.Join(dims, "|")
	e.blindLogAt = now
	e.mu.Unlock()
}

// blindAlertCode §INDEX-BLIND 告警量规的取值单点（0 不适用 / 1 齐 / 2 兜底中 / 3 真盲区）。
// 为什么把判据抽成函数而不是在喂数处现算：规则文案与用例都要能断同一套档位，
// 两处各写一遍就会出现"卡片说兜底、告警说盲区"的分家。
//   - 2（陈旧但真实）＝点位来自后备腿或 last-known-good 回退——该查"主链为什么在退"，钱照定权；
//   - 3（真盲区）＝关键读数缺失、目标已封顶半仓且当天不做 T——这才是需要立刻动手的那一档。
func (e *Engine) blindAlertCode(c sizingCtx) int64 {
	switch {
	case c.Missing:
		return 3 // 真盲区：目标封顶半仓、当日 T 整体关闭，钱正被挡住
	case c.IndexStale:
		return 2 // 吃 last-known-good：点位真实但旧，该查主链为什么在退
	case c.IndexSource == "":
		return 0 // 本轮没取到过指数读数（未装配/非盘中）：如实"不适用"，不冒充健康
	case c.IndexSource == data.IndexSourceEastMoney || c.IndexSource == data.IndexSourceBroker:
		return 1 // 主源在位（东财现取，或 §A7-3 的券商 L1）：健康
	default:
		return 2 // sina/tencent 外部后备腿接管：仍真实，但主链在退
	}
}

// fundsTargetCurRoom 目标仓位 / 战略当前仓位 / 战略剩余空间 的**唯一公式**。
//
//   - target = 总资产 × min(MS, 天花板)
//   - cur    = Σ(持仓现价×数量) + 战略在途买单 − 正T买腿市值 + 反T卖腿市值
//     （T 腿按净额剔除：T 腿不占战略空间，反 T 卖掉的那部分底仓还欠着买回）
//   - room   = max(0, target − cur)
//
// 返回 ok=false 表示在途委托读数不可得（此时 cur 只按"只算持仓"给保守值，room 仍给保守值）。
// 资金帧与 T 可用现金共用这一个出口：同一份读数、同一套式子，面板与开腿不会各算一套。
func fundsTargetCurRoom(total, ms, ceiling float64,
	positions map[string]store.RealPosition, prices map[string]float64,
	pending []store.PendingBuy, book tLiveBook) (target, cur, room float64, ok bool) {
	return fundsTargetCurRoomWithScales(total, ms, ceiling, 1.0, 1.0, positions, prices, pending, book)
}

// fundsTargetCurRoomWithMultiplier 是战略目标专用出口；T 仍调上面的 TM=1 包装。
// target = total × min(MS × TM, ceiling)，TM 不参与单笔 MS×SS，也不进入 T 额度。
func fundsTargetCurRoomWithMultiplier(total, ms, ceiling, targetMultiplier float64,
	positions map[string]store.RealPosition, prices map[string]float64,
	pending []store.PendingBuy, book tLiveBook) (target, cur, room float64, ok bool) {
	return fundsTargetCurRoomWithScales(total, ms, ceiling, targetMultiplier, 1.0,
		positions, prices, pending, book)
}

// fundsTargetCurRoomWithScales 三个乘子的同源出口：MS（市场组）、TM（侧策略规模）、
// ramp（D7 时段释放）。
//
//	target = 总资产 × min(MS × TM, 天花板) × ramp
//
// ramp 乘在 math.Min **之外**、天花板生效之后（owner 2026-11-25 D7）：
// 它只决定"今天这个目标此刻放出来多少"，绝不改变 MS/TM 的规模语义，
// 也不进单笔基础比例。ramp 缺省/非正/NaN ⇒ 1.0（今天的行为）。
// T 走 fundsTargetCurRoom 包装（1.0/1.0），结构上不可能被 D7 缩小。
func fundsTargetCurRoomWithScales(total, ms, ceiling, targetMultiplier, ramp float64,
	positions map[string]store.RealPosition, prices map[string]float64,
	pending []store.PendingBuy, book tLiveBook) (target, cur, room float64, ok bool) {
	if ceiling <= 0 || ceiling > 1 {
		ceiling = 1.0
	}
	if targetMultiplier <= 0 || math.IsNaN(targetMultiplier) {
		targetMultiplier = 1.0
	}
	if ramp <= 0 || math.IsNaN(ramp) || math.IsInf(ramp, 0) {
		ramp = 1.0
	}
	ratio := math.Min(ms*targetMultiplier, ceiling) * ramp
	target = total * ratio
	var strat float64
	for code, pos := range positions {
		px := prices[code]
		if px <= 0 {
			px = pos.CostPrice
		}
		strat += px * float64(pos.Qty)
	}
	// 在途战略买单（非 t0: 前缀）同样占用目标空间；T 腿由账本按净额口径给。
	for _, pb := range pending {
		if pb.IntradayT {
			continue
		}
		strat += pb.Price * float64(pb.Remain)
	}
	strat = strat - book.BuyLegValue + book.SellLegValue
	if strat < 0 {
		strat = 0
	}
	if target-strat > 0 {
		room = target - strat
	}
	return target, strat, room, true
}

// pendingBuysNote §P1-1：在途买单的一句话摘要（最多 4 笔），供决策快照的「原因」点名占用来源。
// T 腿不在此列（它有自己的读数区，混进来会把两种占用混成一句话）。
func pendingBuysNote(pend []store.PendingBuy) string {
	var parts []string
	for _, pb := range pend {
		if pb.IntradayT {
			continue
		}
		tag := "在途"
		if pb.CancelRequestedAt != "" {
			tag = "撤单中"
		}
		parts = append(parts, fmt.Sprintf("%s×%d@%.2f %s", pureTsCode(pb.Code), pb.Remain, pb.Price, tag))
		if len(parts) >= 4 {
			break
		}
	}
	return strings.Join(parts, "；")
}

// StartFundsLoop §FUNDS-TODAY（2026-10-30）：资金帧的独立 10s 心跳。
//
// 为什么必须从打分循环里摘出来：2026-10-30 实测单轮 scoreCycle 在行情源降级/东财熔断时
// 被拉长到 4~15 分钟，而发布点原本在 scoreCycle 顶部 ⇒ 资金卡上的"可用资金/冻结"最长
// 十几分钟不刷新；期间券商已撤单释放资金、页面仍显示冻结，操作人据此判断"没释放"。
// 资金帧只需要账户快照 + 持仓 + 在途委托（三次小查询）和一份行情快照，与打分重活完全无关。
//
// 幂等：每个引擎只起一条 goroutine（fundsLoopOn 标记）；10s 去重仍在 publishSignalFunds 内，
// 与打分轮的发布互不重复写盘。非交易时段不刷新（保持上一帧，由 at/cash_at 标出取数时刻）。
// English: a dedicated 10s ticker for the funds frame, decoupled from the (sometimes multi-minute)
// scoring cycle; idempotent per engine and gated to active sessions.
func (e *Engine) StartFundsLoop(ctx context.Context) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.fundsLoopOn {
		e.mu.Unlock()
		return
	}
	e.fundsLoopOn = true
	e.mu.Unlock()
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !data.IsActiveSession(time.Now()) {
					continue
				}
				// 只读观测腿**不许成为交易链的停机原因**：2026-11-02 盘中实录，这一腿里
				// publishTFundsHeartbeat 踩到 nil 控制器，10s 一跳每跳必崩，现网 130+ 次重启、
				// 整天零买入评估——资金帧少一帧只是卡片难看，进程被打死是没人在管持仓。
				// recover 按**每一跳**收在循环内：挂在 goroutine 顶部只兜第一次，之后心跳静默
				// 停摆＝另一种"降级报成功"（§读不到就说读不到 的同一条纪律）。
				e.runFundsTickGuarded()
			}
		}
	}()
}

// runFundsTickGuarded 一跳的取值与发布，panic 只丢这一跳（不丢心跳、更不丢进程）。
// 栈原样落 stderr：今天的定位完全靠它，吞掉异常文本等于把下次排障退回盲猜。
func (e *Engine) runFundsTickGuarded() {
	defer func() {
		if r := recover(); r != nil {
			metrics.PanicRecovered()
			log.Printf("[funds] 资金心跳 panic（本跳跳过，不影响下单链）: %v\n%s", r, debug.Stack())
		}
	}()
	e.publishSignalFunds(e.liveOwner(), e.snapshotQuotes())
	// §FUNDS-TODAY：T 侧也走同一心跳——它原本挂在打分轮上，慢轮时 t_at 会长时间不动。
	e.publishTFundsHeartbeat(e.liveOwner())
}

// tRegimeFundsFields 返回写进资金帧的市场状态与年龄秒（T 行情门读数，与 t_gate_open 同源）。
//
// 缺状态或未写过时刻（零值）时返回空串/0，配合 JSON omitempty 就是"缺键"而不是假 0；
// 年龄钳到非负，避免注入时钟或时钟回拨把未来时刻算成负数。
func (e *Engine) tRegimeFundsFields(now time.Time) (string, float64) {
	if e == nil {
		return "", 0
	}
	state, at, _, _ := e.tRegimeNow()
	if state == "" || at.IsZero() {
		return "", 0
	}
	age := now.Sub(at).Seconds()
	if age < 0 {
		age = 0
	}
	return state, age
}

// publishSignalFunds 发布当日资金帧的**信号仓侧**。
//
// 谁在写：打分循环（每轮调用，去重 10s）。为什么不是 T 循环：信号仓的定权与做 T 开不开无关——
// sizing.t.enabled=false 或当天没做一笔 T 的日子，信号仓的 MS/目标/剩余照样有值（方案 §7.1）。
//
// 写什么：账户资金快照（现金/冻结/总资产/市值 + 快照时刻）+ 定权三件套（MS/目标/当前/剩余）。
// T 侧字段**不在这里动**：T 没跑时保持上一帧并由 t_at 标出取数时刻，不伪造 0。
func (e *Engine) publishSignalFunds(uid string, quotes map[string]*data.StockInfo) {
	if e == nil || uid == "" {
		return
	}
	st := e.tLiveFor(uid)
	if st == nil {
		return // 无 T 账本目录＝无资金帧落点（纯内存/测试环境），不硬造
	}
	now := e.nowTime()
	// 去重 10s：打分轮 5s 一跳，而资金帧落盘是整份 T 账本的原子写，不需要 5s 一帧。
	if !e.fundsPublishDue(uid, now) {
		return
	}
	db := e.realStoreForFunds()
	if db == nil {
		return // 实盘账本不可得：没有持仓/资金读数就不写帧（宁可无帧，不要假帧）
	}

	// 账户级读数：可用资金走控制器（与 T 循环同一份券商快照 + 30min 新鲜度口径），
	// 冻结/市值/总资产取账本快照（updated_at 一并透出，前端据此区分"金额没变"与"快照没更新"）。
	var acc store.RealAccount
	if a, err := e.cashAccount(uid); err == nil {
		acc = a
	}
	cash, cashOK := 0.0, false
	if ctrl := e.QMTController(); ctrl != nil {
		cash, cashOK = ctrl.AvailableCash()
	} else {
		cash = acc.AvailableCash // 无控制器＝没有新鲜度口径（cash_ok=false），金额仍按快照给
	}
	total := acc.TotalAsset
	if total <= 0 {
		if v := e.totalAssetsFor(uid); v > 0 {
			total = v
		}
	}

	// 持仓与现价：与 T 回合同源（缺价按成本价兜底，缺价持仓**不进 prices**，
	// 让 T 侧判定链据此 fail-close；市值仍按成本价计入，不漏仓）。
	positions := map[string]store.RealPosition{}
	prices := map[string]float64{}
	poses, err := db.RealPositionsForUser(uid)
	if err != nil {
		return // 持仓读不到 ≠ 空仓：宁可不写帧，也不要写一份"看起来空仓"的假帧
	}
	for _, pos := range poses {
		if pos.Qty <= 0 {
			continue
		}
		code := pureTsCode(pos.TsCode)
		positions[code] = pos
		if q := quotes[code]; q != nil && q.Price > 0 {
			prices[code] = q.Price
		} else if pos.CurPrice > 0 {
			prices[code] = pos.CurPrice
		}
	}

	// T 腿净额（T 账本）：正 T 买腿从战略仓位里剔掉、反 T 卖腿加回——与 T 回合同一份账本读数。
	book := st.bookValue(prices)

	// 战略在途买单：只取非 T 腿（T 腿由账本按净额口径给）。
	var pending []store.PendingBuy
	if pb, perr := db.PendingBuys(uid, data.TradingDayDate(now)); perr == nil {
		pending = pb
	}

	ctx := e.sizingContextFor(uid)
	sc := e.sizingConfigFor(uid)
	target, cur, room, _ := fundsTargetCurRoomWithScales(total, ctx.MS, sc.MaxTotalPositionPct,
		ctx.targetMultiplier(), ctx.timeRamp(), positions, prices, pending, book)

	// §P1-1（2026-10-30）：把"战略当前"里的在途买单单独拆出来（含最久一笔的状态/时长）。
	// 事故当天 cur=58,838 而持仓只有 22,238，卡片上却看不出差额是谁占的。
	var pendAmt float64
	pendN := 0
	pendNote := ""
	var oldestSec float64
	for _, pb := range pending {
		if pb.IntradayT {
			continue // T 腿有独立读数区，不混进战略在途
		}
		pendAmt += pb.Price * float64(pb.Remain)
		pendN++
		ageSec := pendingAgeSec(now, pb)
		if pendNote == "" || ageSec > oldestSec {
			oldestSec = ageSec
			status := "在途"
			if pb.CancelRequestedAt != "" {
				status = "撤单中"
			}
			if ageSec > 0 {
				pendNote = fmt.Sprintf("%s ×%d %s %.1f 分钟", pureTsCode(pb.Code), pb.Remain, status, ageSec/60)
			} else {
				pendNote = fmt.Sprintf("%s ×%d %s", pureTsCode(pb.Code), pb.Remain, status)
			}
		}
	}

	st.updateFunds(func(f *tLiveFunds) {
		f.At = now.Format(time.RFC3339)
		f.Cash = cash
		f.FrozenCash = acc.FrozenCash
		f.TotalAsset = total
		f.MarketValue = acc.MarketValue
		f.CashAt = acc.UpdatedAt
		f.CashOK = cashOK
		f.Target = target
		f.CurStrat = cur
		f.Room = room
		f.MarketScale = ctx.MS
		f.MarketFactor = ctx.MarketFactor
		f.AccountScale = ctx.AccountScale
		f.TargetMultiplier = ctx.TargetMultiplier
		f.TargetCeiling = sc.MaxTotalPositionPct
		f.TargetRamp = ctx.timeRamp()
		f.TargetRampSrc = ctx.RampSource
		f.IndexPct = ctx.IndexPct // §LIVE-T-20261116：大盘涨跌同帧烘给物理机 T 方向门
		f.MissingKey = ctx.Missing
		// §INDEX-BLIND：维度与来源同帧写出去（读改写同一个 f，字段互不覆盖的分工不变）。
		f.MissingKeyDims = append([]string(nil), ctx.MissingDims...)
		f.IndexSource = ctx.IndexSource
		f.IndexStale = ctx.IndexStale
		// §T-REGIME (2026-12-19): market state + age for the carrier's t_macro bake.
		f.MarketState, f.MarketStateAgeSec = e.tRegimeFundsFields(now)
		f.PendingBuyAmount = pendAmt
		f.PendingBuyN = pendN
		f.PendingBuyNote = pendNote
	})
	// §FIX-20261028-F02：帧写成功之后才推进去重基线（此前基线在 due 判定里无条件前进，
	// 导致 5s 节拍下几乎不再发帧）。放在 updateFunds 之后，任何早退都不会误推进基线。
	e.markFundsPublished(uid, now)
}

// fundsPublishDue 判断该账号是否到了再发一帧的时刻（去重 10s）。
//
// §FIX-20261028-F02（2026-10-29）：本函数是**纯只读判定**，绝不推进去重基线。
// 旧实现在这里（含返回 false 的分支）写 `fundsPublishedAt[uid]=now`，而调用节拍是打分循环的
// 5s ticker ⇒ `now-last≈5s` 永远小于 10s 窗口 ⇒ 除首帧外几乎不会再发布，盘中"今日资金"卡
// 长期停留在上午的帧而接口 `at` 却是新的（假新鲜）。
// 基线只能由 markFundsPublished 在**帧真正写成功之后**推进——与帧写入同生共死，
// 否则下方 `db==nil` / 持仓读失败这两处早退会让"基线前进但帧没写"，换一种姿势继续饿死。
// English: read-only gate; the baseline is advanced only after a frame is actually written.
func (e *Engine) fundsPublishDue(uid string, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	last, ok := e.fundsPublishedAt[uid]
	return !ok || now.Sub(last) >= 10*time.Second
}

// markFundsPublished 记录"这一帧真的写成功了"，推进去重基线（唯一写入点）。
// English: advances the de-dup baseline; the only place allowed to write fundsPublishedAt.
func (e *Engine) markFundsPublished(uid string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fundsPublishedAt == nil {
		e.fundsPublishedAt = map[string]time.Time{}
	}
	e.fundsPublishedAt[uid] = now
}

// realStoreForFunds 取实盘账本（资金帧的持仓/资金读数源）。
func (e *Engine) realStoreForFunds() *store.DB {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.realStore
}
