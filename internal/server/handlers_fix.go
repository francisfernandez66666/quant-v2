// ── fix 兼容端点 ──
// 本文件提供与前端兼容的 HTTP API 处理函数，
// 将内部数据模型转换为前端期望的格式。
//
// ── 概述 ──
// 本文件是「fix 前端兼容层」的路由处理器集合（HTTP 处理句柄集），由 server 包统一注册，
// 覆盖信号、行情、持仓、热点、资讯、通知与 SSE 推流等前端页面所需的数据端点：
//   - 信号：handleFixSignals（/api/signals 最新策略信号+实时复核剔除）
//   - 行情：handleFixMinute（/api/minute 分时+MACD）、handleFixKLine（/api/kline K线）、
//     handleFixSnapshot（/api/snapshot 快照）、handleFixHotSnapshot（/api/snapshot/hot 热门快照）、
//     handleFixStockLookup（/api/stock/lookup 单票查询）、handleFixDepth（/api/depth/{code} 盘口）
//   - 持仓：handleFixGetHoldings（/api/holdings 持仓列表+盈亏）、handleFixSetHoldings（POST 全量同步）、
//     handleFixSetBalance（/api/holdings/balance 窄口径改可用资金）、handleFixPnlOffset
//     （POST /api/holdings/pnl-offset §E1 盈亏校准入库留痕）、handleFixAddHoldingLot（加仓）、
//     handleFixSetCost（改成本）、handleFixSellHolding（减仓）、handleFixCloseHolding（清仓）
//   - 热点/评分：handleFixSectorHot（/api/sector/hot 热门板块）、handleSectorHotRecords（热点轮次记录）、
//     handleFixEvaluations（/api/evaluations 多维评分）、handleFixStatus（/api/status 运行状态）、
//     handleFixEngineHealth（/api/engine_health 子系统健康）
//   - 资讯/日历：handleFixNews（/api/news 多源聚合+30s TTL）、handleFixIPOCalendar（/api/ipo/calendar）
//   - 自选股：handleFixGetWatchlist / handleFixAddWatchlist / handleFixRemoveWatchlist
//   - 操作/QMT：handleFixAction（/api/action 手动指令；qmt.enabled+manual=admin 实盘下单，
//     否则 noop stub）、handleFixNotifyTest（通知测试）
//   - 推流：handleSSETicket（签发 60s TTL 建链票据，§M5 起 TTL 内**可复用**——旧文案写"一次性"
//     会让下一次重连语义被误读，见 sse.go:38 的票结构说明）、handleFixSSE（/api/events SSE 长连接，含
//     票据/token 双通道鉴权、断线续传、15s 心跳）
//   - 消息中心：handleFixAlerts（/api/alerts）、handleClearAlerts、handleDeleteAlert
//
// 各 handler 共通约定：统一走 requestUserID/operatorID 做账号隔离；行情统一入口
// quote/quoteSnapshot/quoteDisplay（快照优先，避免轮询打爆数据源）；JSON 输出走 writeJSON/writeError。

package server

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/store"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// normImpactLevel 把影响级别归一为前端约定的中文（高/中/低），
// 兼容英文 high/medium/low 与已中文两种来源（标签着色统一）。
// English: normalize impact level to Chinese (高/中/低), accepting both English and Chinese inputs.
func normImpactLevel(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "high", "高":
		return "高"
	case "medium", "mid", "中":
		return "中"
	case "low", "低":
		return "低"
	}
	return v
}

// r2 四舍五入到 2 位小数（价格/百分比）。
func r2(v float64) float64 { return math.Round(v*100) / 100 }

// r0 四舍五入到整数（分数）。
func r0(v float64) float64 { return math.Round(v) }

// fixSignal 适配前端信号格式的结构体。
// 将内部 combat_agent.Signal 转换为前端期望的字段名和格式。
type fixSignal struct {
	Code     string `json:"code"`     // 股票代码
	Name     string `json:"name"`     // 股票名称
	Strategy string `json:"strategy"` // 触发策略
	// §C 归属字段：信号所属战法资金池（dragon/double_bump/…/fac_1/pat_2）与库规则 ID。
	// 前端据此决定是否显示「模拟买入」（非战法信号不可买）并把买入归入对应池。
	StrategyType string `json:"strategy_type,omitempty"` // 战法池类型
	StrategyID   string `json:"strategy_id,omitempty"`   // 库规则 ID
	// §SHORT-4 信号方向（做多/做空）：做空战法信号带方向下发，前端按做空开关显隐与打标。
	// English: §SHORT-4 signal direction — bear-tactic signals carry it so the frontend can badge and
	// gate short content by the short-enabled switch.
	Direction   string  `json:"direction,omitempty"` // 方向：做多/做空（空=做多历史兼容）
	TotalScore  float64 `json:"total_score"`         // 总分（0~100）
	RemindLevel string  `json:"remind_level"`        // 提醒级别：strong/observe/mute
	Level       string  `json:"level"`               // 固定"交易"
	Action      string  `json:"action"`              // 交易动作（buy 等）
	Price       float64 `json:"price"`               // 价格（live=现价；trigger=信号触发价；none=无值）
	// §N-12d：价格语义必须显式下发——旧实现把触发价塞进「现价」列，客户会拿它做交易判断。
	PriceKind    string  `json:"price_kind"`         // live / trigger / none
	QuoteAt      string  `json:"quote_at,omitempty"` // 现价快照时刻（仅 live）
	ChangePct    float64 `json:"change_pct"`         // 实时涨跌幅（%）
	CanOpen      bool    `json:"can_open"`           // 是否可开仓（置信度≥0.7 且为买入）
	D1           float64 `json:"d1"`                 // 维度1 评分
	D2           float64 `json:"d2"`                 // 维度2 评分
	D3           float64 `json:"d3"`                 // 维度3 评分
	D4           float64 `json:"d4"`                 // 维度4 评分
	D1Desc       string  `json:"d1_desc"`            // 维度1 说明（§0929DIM 优先战法理由，无则退回信号 Reason）
	D2Desc       string  `json:"d2_desc"`            // 维度2 说明（§0929DIM 优先战法理由，无则退回所属板块）
	D3Desc       string  `json:"d3_desc"`            // 维度3 说明（§0929DIM 战法理由，此前恒空）
	D4Desc       string  `json:"d4_desc"`            // 维度4 说明（§0929DIM 战法理由，此前恒空）
	SignalActive bool    `json:"signal_active"`      // 信号是否活跃

	// §FIX-0921 信号产生时间（2026-09-01 用户需求）：信号页新增「产生时间」列。
	// 内部 Signal.GeneratedAt 已有完整时间戳，此前未透出前端——用户无法判断信号新旧。
	GeneratedAt string `json:"generated_at,omitempty"` // 信号产生时间（"2006-01-02 15:04:05"；零值省略，前端显示 '-'）

	// 真实 D1 事件信息：区别于上面的 D1Desc（策略理由），单独展示新闻事件的 D1 分析
	// English: real D1 event info — distinct from D1Desc (strategy reason), shown separately as the
	// news-event D1 analysis (score 0~40, negative-filter flag, LLM reason, linked event title).
	D1Score   float64 `json:"d1_score"`   // D1 事件评分（0~40）
	D1Blocked bool    `json:"d1_blocked"` // D1 负面过滤拦截标记
	D1Reason  string  `json:"d1_reason"`  // D1 事件分析理由（LLM）
	D1Event   string  `json:"d1_event"`   // D1 关联事件名称

	// DepthFactors 盘口因子（买卖压力/封单量，免费五档 / Level-2 十档），供前端与战法展示使用
	// English: order-book factors (bid/ask pressure & seal volumes; 5 levels free / 10 with Level-2)
	DepthFactors *data.OrderBookFactors `json:"depth_factors,omitempty"`

	// §2.12（2026-11-04 外脑化 B1'）信号卡：两个键都是 **additive**（既有字段语义一个字没改）。
	//   · SignalID＝三通道（Web 弹窗 / 桌面通知 / 手机推送）共用的去重键，取引擎的 Signal.ID；
	//   · Card＝装配好的可执行卡（八字段 + 缺字段点名 + 可执行判定），
	//     口径与"股数从哪里来"在 signal_card.go 文件头，行为锁见 signal_card_test.go。
	// 为什么要在这里就判好"缺不缺"：设备侧各算一遍，就会有一端把"缺股数"折成 0 股显示，
	// 而 0 股在卡面上与"真的建议 0 股"长得一模一样（§M12-A 真 0 与不可不得同族）。
	SignalID string      `json:"signal_id,omitempty"`
	Card     *SignalCard `json:"card,omitempty"`
}

// scoreToRemindLevel 将总分转换为前端提醒级别。
// >= 0.7 → "strong"（强信号），>= 0.4 → "observe"（观察），否则 → "mute"（静默）。
func scoreToRemindLevel(score float64) string {
	if score >= 0.7 {
		return "strong"
	}
	if score >= 0.4 {
		return "observe"
	}
	return "mute"
}

// signalGeneratedAtText 信号产生时间的展示文本（"2006-01-02 15:04:05"）；零值返回空串（前端显示 '-'）。
// English: renders the signal's generation timestamp for the Signals page; empty for zero time.
func signalGeneratedAtText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}

// toFixSignals 将内部 Signal 列表转换为前端 fixSignal 格式。
// signals: 内部策略信号列表。
// 返回前端兼容的信号列表，包含评分、级别、可开仓标志等字段。
func toFixSignals(signals []combat_agent.Signal) []fixSignal {
	out := make([]fixSignal, 0, len(signals))
	for _, s := range signals {
		// 信号→前端 fixSignal 组装：含 D1~D4 维度分、可开仓判定（置信度≥0.7 且 buy）。
		d1, d2, d3, d4 := dimScores(s)
		// §0929DIM 四维理由文本与四维分数同源取值（同一套战法→维度键映射），
		// 前端 D1~D4 每格都是"分数 + 这个分数的依据"。
		// English: §0929DIM — the four dimension descriptions are read with the same per-strategy key
		// mapping as the four scores, so each frontend cell shows the score plus its evidence.
		r1, r2, r3, r4 := dimDescs(s)
		// §N-12d：这里的 Price 是信号触发价，不是现价——先标 trigger，行情快照覆盖后才改标 live
		priceKind := "trigger"
		if s.Price <= 0 {
			priceKind = "none"
		}
		fs := fixSignal{
			Code:         s.Code,
			Name:         s.Name,
			Strategy:     s.Strategy,
			StrategyType: s.StrategyType,
			StrategyID:   s.StrategyID,
			TotalScore:   s.Confidence * 100,
			RemindLevel:  scoreToRemindLevel(s.Confidence),
			Level:        "交易",
			Action:       s.Action,
			Price:        s.Price,
			PriceKind:    priceKind,
			CanOpen:      s.Confidence >= 0.7 && s.Action == "buy",
			// D1~D4 维度评分、D1 阻断信息与事件标题、盘口因素。
			D1: d1,
			D2: d2,
			D3: d3,
			D4: d4,
			// D1~D4 说明（§0929DIM）：优先用战法算出的维度理由；
			// D1 无理由时退回信号 Reason（历史上 D1 列就是它），D2 无理由时退回板块名，
			// 保证未接入理由通道的战法（做空/因子/形态）显示不降级。
			D1Desc:       firstNonEmptyStr(r1, s.Reason),
			D2Desc:       firstNonEmptyStr(r2, s.Sector),
			D3Desc:       r3,
			D4Desc:       r4,
			SignalActive: true,
			D1Score:      s.D1Score,
			D1Blocked:    s.D1Blocked,
			D1Reason:     s.D1Reason,
			D1Event:      s.D1Event,
			DepthFactors: s.DepthFactors,
			GeneratedAt:  signalGeneratedAtText(s.GeneratedAt),
			// §2.12 去重键：引擎的信号 ID 此前在这条边界上被整段丢掉（与 §0929DIM
			// "理由文本在战法→信号边界被丢弃"同族）。三通道去重必须有它，没有就只能自己造键，
			// 而"设备侧自己造键"的表现是同一条信号在页面与手机上各弹一次。
			SignalID: s.ID,
		}
		// 2026-11-10 owner 需求：做空战法正式归入做空——四个做空战法（高位滞涨/放量破位/
		// 龙头断板/利好兑现砸盘）的信号在下发层统一归一 Direction="做空"，不受做空开关影响
		// （开关只管显隐与 sell 动作，不管分类）；「卖点评估」保持现有 direction 语义不动
		// （做空模式下它的徽标本身就是方向词"做空"，见 combat_agent/sell_side.go）。
		// 这是从前端的兜底 `(s.direction || '做多')` 收敛到后端单一出口的一步。
		if s.Strategy != "卖点评估" && combat_agent.IsShortTactic(s.StrategyType) {
			fs.Direction = "做空"
		} else {
			fs.Direction = s.Direction // 空=做多历史兼容（omitempty，前端按缺省做多处理）
		}
		out = append(out, fs)
	}
	return out
}

// firstNonEmptyStr 返回第一个非空串（全空则返回空串）。
// §0929DIM 用于"新口径优先、旧口径兜底"的维度说明取数，避免把没有接入理由通道的
// 战法的说明列直接清零。（firstNonEmptyStr picks the first non-empty string; used by §0929DIM so
// strategies without the reason channel keep their previous D1/D2 text.）
func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// dimDescs 按战法类型把 Reasons 里的维度理由映射到统一的 d1~d4 说明（前端 d1_desc~d4_desc）。
// 键映射必须与 dimScores **逐分支一致**——分数与理由读同一维，否则 D2 格会出现
// "N形的强度分 + 龙头的板块话术"这种跨维错配。
// 单键战法（因子/形态/做空系）只写了 "factor"/"pattern" 这类总述，没有四维键，
// 这里返回空串让调用方走兜底（D1=Reason、D2=Sector）。
// English: dimDescs maps per-strategy Reasons keys onto the unified d1~d4 descriptions. The mapping must
// match dimScores branch-for-branch, otherwise a cell pairs one strategy's score with another's text.
// Single-key strategies (factor/pattern/bear tactics) have no four-dimension text, so they fall back to
// Reason/Sector in the caller.
func dimDescs(s combat_agent.Signal) (string, string, string, string) {
	reasons := s.Reasons
	if len(reasons) == 0 {
		return "", "", "", ""
	}
	switch s.StrategyType {
	case "dragon":
		return reasons["f1_seal"], reasons["f2_resonance"], reasons["f3_premium"], reasons["f4_rs"]
	case "double_bump":
		return reasons["vol_score"], reasons["adjust_score"], reasons["ma_score"], reasons["adjust_depth"]
	case "dragon_return":
		return reasons["dragon_score"], reasons["pullback_score"], reasons["duck_score"], reasons["confirm_score"]
	default:
		// n_shape 原生用 d1/d2/d3/d4；其余战法无四维键 ⇒ 空串走兜底。
		return reasons["d1"], reasons["d2"], reasons["d3"], reasons["d4"]
	}
}

// dimScores 按战法类型把 Meta 里的维度评分映射到统一的 d1/d2/d3/d4（前端 D1~D4 列）。
// §寻优修复：各战法写入 Meta 的键不同——龙头 f1_seal/f2_resonance/f3_premium/f4_rs、
// 双响炮 vol_score/adjust_score/ma_score/adjust_depth、龙回头 dragon_score/pullback_score/
// duck_score/confirm_score、N形 d1/d2/d3/d4（唯一原生一致）。此前 toFixSignals 一律读
// Meta["d1"]，除 N形外全部读到 0，前端 D1~D4 整列为 0。
// English: maps per-strategy Meta dimension keys onto the unified d1/d2/d3/d4 used by the frontend's
// D1~D4 columns. Strategies write different keys (dragon: f1_seal/…; double_bump: vol_score/…;
// dragon_return: dragon_score/…; n_shape: d1..d4 natively); the old code read Meta["d1"] for every
// strategy, so all but n_shape rendered 0.
func dimScores(s combat_agent.Signal) (float64, float64, float64, float64) {
	meta := s.Meta
	if len(meta) == 0 {
		return 0, 0, 0, 0
	}
	switch s.StrategyType {
	case "dragon":
		return meta["f1_seal"], meta["f2_resonance"], meta["f3_premium"], meta["f4_rs"]
	case "double_bump":
		return meta["vol_score"], meta["adjust_score"], meta["ma_score"], meta["adjust_depth"]
	case "dragon_return":
		return meta["dragon_score"], meta["pullback_score"], meta["duck_score"], meta["confirm_score"]
	default:
		// n_shape 原生用 d1/d2/d3/d4；因子/形态战法由策略侧把 Top-4 因子贡献写入 d1..d4。
		return meta["d1"], meta["d2"], meta["d3"], meta["d4"]
	}
}

// filterStaleSignals 信号展示的实时复核（仅影响"当前信号"展示，不改写任何存储/日志）：
// 做多信号当日转绿(ChangePct<=0)、做空信号当日转红(ChangePct>=0) 视为已失效剔除；
// ST/*ST/S*ST/退市整理 个股信号一律剔除（风险警示）。
// 行情缺失时保留（fail-open，避免网络波动误撤）。返回筛选后的信号与剔除条数。
// （filterStaleSignals is the display-only live re-validation for the current-signals tab: a long
// signal whose stock turned red (ChangePct<=0), or a short signal whose stock turned green
// (ChangePct>=0), is stale and removed. ST/*ST/delisting stocks are always dropped (risk warning).
// Missing quotes keep the signal (fail-open).）
func filterStaleSignals(sigs []combat_agent.Signal, quotes map[string]*data.StockInfo) ([]combat_agent.Signal, int) {
	live := make([]combat_agent.Signal, 0, len(sigs))
	pruned := 0
	for _, sig := range sigs {
		if combat_agent.IsSTStock(sig.Name) {
			pruned++
			continue
		}
		if info, ok := quotes[sig.Code]; ok && info != nil && info.Price > 0 {
			if (sig.Direction == "做多" && info.ChangePct <= 0) ||
				(sig.Direction == "做空" && info.ChangePct >= 0) {
				pruned++
				continue
			}
		}
		live = append(live, sig)
	}
	return live, pruned
}

// handleFixSignals 处理 GET /api/signals 请求，返回最新策略信号列表（附实时股价/涨跌幅）。
func (s *Server) handleFixSignals(w http.ResponseWriter, r *http.Request) {
	dash := s.dashFor(requestUserID(r))
	if dash == nil {
		writeJSON(w, 200, []fixSignal{})
		return
	}
	// §SIGBATCH 现价补齐：先读 5s 快照，快照未收录的代码（观察件不进池）合并成
	// 每分片一次的批量上游请求，并在 3s 上限内有界等待。
	// 取代此前「每条信号一个 goroutine、各自 quoteDisplay 真打上游、无时限无并发上限」的写法：
	// 现网实录 271 条信号 ⇒ 每次 20s 轮询约 210 次上游调用 ⇒ 响应恒超前端超时 ⇒ 信号 tab 全空。
	// 缺价不改变列表内容（filterStaleSignals 对取不到行情的信号一律保留）。
	codes := make([]string, 0, len(dash.FinalSignals))
	for _, sig := range dash.FinalSignals {
		codes = append(codes, sig.Code)
	}
	quotes, qst := s.displayQuotes(codes)
	s.logDisplayQuotes("/api/signals", qst)
	live, pruned := filterStaleSignals(dash.FinalSignals, quotes)
	if pruned > 0 {
		log.Printf("[server] /api/signals 撤下 %d 条失效信号(仅展示层,不影响日志/存储)", pruned)
	}
	// 2026-11-10 owner 需求（需求6 板块过滤）：/api/signals 是交易推荐卡（随信号下发的可执行卡）
	// 与信号列表的唯一数据源，在这里按账号级板块过滤三开关（科创/创业/北交所）拦截已关闭板块的
	// 个股；判定用统一工具函数 config.StockBoardOf（与前端 utils/boardFilter.js 同一份口径）。
	// 注意：过滤只作用于下发展示面，不影响引擎内部打分与固化库。
	bf := s.boardFilterOnFor(requestUserID(r))
	kept := live[:0]
	for _, sig := range live {
		if bf.Allows(sig.Code) {
			kept = append(kept, sig)
		}
	}
	live = kept
	out := toFixSignals(live)
	// 逐票补充实时现价与涨跌幅（§N-12d：只有 >0 的真报价才允许覆盖触发价并改标 live）
	for i := range out {
		if info, ok := quotes[out[i].Code]; ok && info != nil && info.Price > 0 {
			out[i].Price = info.Price
			out[i].ChangePct = info.ChangePct
			out[i].PriceKind = "live"
			out[i].QuoteAt = cntime.Now().Format("2006-01-02 15:04:05")
		}
	}
	// §2.12（2026-11-04 外脑化 B1'）信号卡：逐条挂上"可执行卡片"（八字段 + 缺字段点名）。
	// 在**这里**装配而不是让前端各算一遍，是因为"缺什么"必须是后端一处判定：
	// 前端各端自己判会把"缺股数"折成 0 股，而 0 股在卡面上与"真建议 0 股"长得一模一样。
	s.attachSignalCards(requestUserID(r), out)
	writeJSON(w, 200, out)
}

// fixKLine 前端 K 线单条数据格式。
// （fixKLine is one frontend K-line bar.）
type fixKLine struct {
	Date   string  `json:"date"`   // 交易日（2006-01-02）
	Open   float64 `json:"open"`   // 开盘价（元，2 位小数）
	High   float64 `json:"high"`   // 最高价（元，2 位小数）
	Low    float64 `json:"low"`    // 最低价（元，2 位小数）
	Close  float64 `json:"close"`  // 收盘价（元，2 位小数）
	Volume float64 `json:"volume"` // 成交量（股，取整）
	Amount float64 `json:"amount"` // 成交额（元，取整）
}

// fixMinutePoint 分时数据点。MACD 三值由后端按分钟K线收盘价整条计算。
// fixMinutePoint is one intraday (分时) point; MACD values are computed on the whole minute series.
type fixMinutePoint struct {
	Time   string  `json:"time"`   // 时间（2006-01-02 15:04）
	Open   float64 `json:"open"`   // 开盘价
	High   float64 `json:"high"`   // 最高价
	Low    float64 `json:"low"`    // 最低价
	Close  float64 `json:"close"`  // 收盘价
	Volume float64 `json:"volume"` // 成交量（股）
	Amount float64 `json:"amount"` // 成交额（元）
	DIF    float64 `json:"dif"`    // MACD DIF（差离值）
	DEA    float64 `json:"dea"`    // MACD DEA（异同平均线）
	BAR    float64 `json:"bar"`    // MACD 柱（2*(DIF-DEA)）
}

// ── 分时数据缓存：保留每支股票最近一次成功拉取的分时，非交易时段/数据源抖动时回退展示，
//
//	避免“分时图空白”（用户预期能看到最近一次缓存的分时）。 ──
//
// 实盘机内存约束（4G）：缓存带容量上限与单条目 TTL，超出淘汰最旧条目、过期僵尸条目（退市/
// 长期无交易）自动丢弃，防止 map 随监控标的数量无限增长。
const (
	minuteCacheMax = 2000           // 分时缓存容量上限（股票数）
	minuteCacheTTL = 24 * time.Hour // 单条目存活上限
)

// minuteCacheMu 保护下面 minuteCache 分时缓存的读写锁；minuteCache 以股票代码为键，
// 缓存各标的最近一次成功拉取的分时（容量上限/条目 TTL 见上方 minuteCacheMax/minuteCacheTTL）。
var (
	minuteCacheMu sync.RWMutex
	minuteCache   = map[string]*minuteCacheEntry{}
)

// minuteCacheEntry 分时缓存条目：分时点序列 + 昨收 + 名称 + 缓存时间。
type minuteCacheEntry struct {
	Points    []fixMinutePoint // 分时点（含价格/量/MACD）
	PrevClose float64          // 昨收
	Name      string           // 名称
	At        time.Time        // 缓存时间
}

// minuteCacheKey §N-12c：缓存键必须带周期——旧实现只按 code，请求 15 分钟线失败时
// 会把上一次 1 分钟线的缓存当 15 分钟线返回，前端无从分辨。
func minuteCacheKey(code string, scale int) string {
	return fmt.Sprintf("%s|%d", code, scale)
}

// §N-12a 符号状态前置缓存：5 分钟内同一代码只查一次库（状态读数缓存，不是“结论”缓存）。
var (
	minuteSymbolStateMu sync.Mutex
	minuteSymbolState   = map[string]minuteSymbolStateEntry{}
)

type minuteSymbolStateEntry struct {
	At     time.Time
	NoData bool
}

// minuteSymbolNoData §N-12a：拨上游前用只读符号状态判断“这只票是否已退市”。
// 命中即直接报 no_symbol_data，一条上游都不拨——避免退市票制造四腿错误串、
// 也避免一条空体把同花顺整源软失败计数推高。
// ★长期无成交分支本轮**刻意不启用**：minute_klines 全局最大交易日停在 2026-09-24（N-02/F-22），
// 陈旧库会把全市场判成“长期无成交”，那是把一个缺陷换成更安静的缺陷。只保留 delist_date 硬判据。
func (s *Server) minuteSymbolNoData(code string) bool {
	now := time.Now()
	minuteSymbolStateMu.Lock()
	if e, ok := minuteSymbolState[code]; ok && now.Sub(e.At) < 5*time.Minute {
		minuteSymbolStateMu.Unlock()
		return e.NoData
	}
	minuteSymbolStateMu.Unlock()

	noData := false
	if s.researchDB != nil {
		if d, err := s.researchDB.StockDelistDate(code); err == nil && d != "" && d <= now.Format("20060102") {
			noData = true
		}
	}
	minuteSymbolStateMu.Lock()
	minuteSymbolState[code] = minuteSymbolStateEntry{At: now, NoData: noData}
	minuteSymbolStateMu.Unlock()
	return noData
}

// minuteCacheEvictLocked 在写锁内调用：超出容量上限时淘汰 At 最早的条目，将内存增长收敛在
// minuteCacheMax 以内。English: drop the stalest entry when over capacity (caller holds the write lock).
func minuteCacheEvictLocked() {
	if len(minuteCache) <= minuteCacheMax {
		return
	}
	var oldestKey string
	var oldestAt time.Time
	first := true
	for k, v := range minuteCache {
		if first || v.At.Before(oldestAt) {
			oldestKey, oldestAt = k, v.At
			first = false
		}
	}
	if oldestKey != "" {
		delete(minuteCache, oldestKey)
	}
}

// handleFixMinute 处理 GET /api/minute 请求，返回个股分钟级分时 + 成交量 + MACD。
// 参数：code 必填；scale 分钟数（默认 1）；count 点数（默认 241，即一整交易日分钟数）。
// 返回 { code, name, prev_close, points: [...] }。
func (s *Server) handleFixMinute(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		writeJSON(w, 400, map[string]interface{}{"error": "缺少 code 参数"})
		return
	}
	// scale：分钟粒度（默认 1）；非法值回退默认。
	scale := 1
	if raw := r.URL.Query().Get("scale"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			scale = n
		}
	}
	// count：请求点数（默认 241=一交易日分钟数）；上限 3000。
	count := 241
	if raw := r.URL.Query().Get("count"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	if count > 3000 {
		count = 3000
	}
	cacheKey := minuteCacheKey(code, scale)

	// §N-12a：符号状态前置——已退市/无记录命中即返回业务结果，一条上游都不拨
	if s.minuteSymbolNoData(code) {
		log.Printf("[server] /api/minute %s 命中符号状态（已退市），未拨上游", code)
		writeJSON(w, 200, map[string]interface{}{
			"code": code, "name": s.stockName(code), "prev_close": 0, "points": []fixMinutePoint{},
			"available": false, "reason_code": "no_symbol_data",
			"message": "该标的暂无分时数据（可能停牌/退市）",
		})
		return
	}

	// 分时取数按数据源优先级走：自建数据中心在位就用它，否则退回腾讯行情；
	// 两路都拿不到时才落到下面的缓存回退分支。
	var klines []data.KLine
	var err error
	if s.dc != nil {
		klines, err = s.dc.GetMinuteKLine(code, scale, count)
	} else if s.market != nil {
		klines, err = s.market.GetTencentMinuteKLine(code, scale, count)
	}
	if err != nil || len(klines) == 0 {
		// §N-12a：对外只给固定枚举 + 中文话术；逐腿诊断只进日志
		reasonCode, message := minuteFailureResponse(err, s.dc == nil && s.market == nil)
		log.Printf("[server] /api/minute %s scale=%d count=%d 失败 reason_code=%s: %v", code, scale, count, reasonCode, err)
		// 回退到最近一次成功缓存的分时（非交易时段/数据源抖动），标注 cached 与截至时刻
		minuteCacheMu.RLock()
		cached, ok := minuteCache[cacheKey]
		minuteCacheMu.RUnlock()
		if ok && len(cached.Points) > 0 && time.Since(cached.At) <= minuteCacheTTL {
			lastPointAt := cached.Points[len(cached.Points)-1].Time
			writeJSON(w, 200, map[string]interface{}{
				"code":          code,
				"name":          cached.Name,
				"prev_close":    r2(cached.PrevClose),
				"points":        cached.Points,
				"cached":        true,
				"cached_at":     cached.At.Format(time.RFC3339),
				"last_point_at": lastPointAt,
				"available":     true,
			})
			return
		}
		writeJSON(w, 200, map[string]interface{}{
			"code": code, "name": "", "prev_close": 0, "points": []fixMinutePoint{},
			"available": false, "reason_code": reasonCode, "message": message,
		})
		return
	}

	macd := data.CalcMACDSeries(klines)
	// 组装分时点：价格/成交量与 MACD 三线逐根对齐（DIF/DEA/BAR 保留两位小数）。
	points := make([]fixMinutePoint, 0, len(klines))
	for i, k := range klines {
		m := macd[i]
		points = append(points, fixMinutePoint{
			Time:   k.Date.Format("2006-01-02 15:04"),
			Open:   r2(k.Open),
			High:   r2(k.High),
			Low:    r2(k.Low),
			Close:  r2(k.Close),
			Volume: r0(k.Volume),
			Amount: r0(k.Amount),
			DIF:    math.Round(m.DIF*100) / 100,
			DEA:    math.Round(m.DEA*100) / 100,
			BAR:    math.Round(m.Bar*100) / 100,
		})
	}

	// 昨收价：优先取分时数据首根之前最近一根日线收盘，缺省用首根开盘价
	prevClose := 0.0
	if len(klines) > 0 && klines[0].Open > 0 {
		prevClose = klines[0].Open
	}
	if s.dc != nil {
		if daily, derr := s.dc.GetKLine(code, "101", 2); derr == nil && len(daily) > 0 {
			prevClose = daily[len(daily)-1].Close
		}
	} else if s.market != nil {
		if daily, derr := s.market.GetSinaKLine(code, 2); derr == nil && len(daily) > 0 {
			prevClose = daily[len(daily)-1].Close
		}
	}

	// 缓存本次成功拉取的分时，供非交易时段/数据源抖动回退（键含周期，§N-12c）
	nowAt := time.Now()
	minuteCacheMu.Lock()
	minuteCache[cacheKey] = &minuteCacheEntry{Points: points, PrevClose: prevClose, Name: s.stockName(code), At: nowAt}
	minuteCacheEvictLocked()
	minuteCacheMu.Unlock()

	lastPointAt := ""
	if len(points) > 0 {
		lastPointAt = points[len(points)-1].Time
	}
	writeJSON(w, 200, map[string]interface{}{
		"code":          code,
		"name":          s.stockName(code),
		"prev_close":    r2(prevClose),
		"points":        points,
		"available":     true,
		"last_point_at": lastPointAt,
	})
}

// minuteFailureResponse §N-12a：把分钟链失败折成对外的固定 reason_code + 中文话术。
// 逐腿诊断只进日志；这里绝不拼接 err.Error()（旧实现把 push2 主机名/熔断器内部串端给客户）。
func minuteFailureResponse(err error, noSource bool) (string, string) {
	if errors.Is(err, data.ErrNoMinuteData) || err == nil {
		return "no_symbol_data", "该标的暂无分时数据（可能停牌/退市）"
	}
	if noSource {
		return "minute_sources_unavailable", "行情数据源未初始化（服务未接入行情链路）"
	}
	return "minute_sources_unavailable", "行情源暂时不可用，请稍后重试"
}

// stockName 返回个股名称（持仓记录已知则用之，否则返回空串）。
func (s *Server) stockName(code string) string {
	if s.rpt != nil {
		for _, h := range s.rpt.List() {
			if h.Code == code && h.Name != "" {
				return h.Name
			}
		}
	}
	return ""
}

// handleFixKLine 处理 GET /api/kline 请求，返回个股 K 线数据。
// 参数：code 必填（股票代码）；period 周期（默认 "101" 日线）；count 数量（默认 90，上限 500）。
// 数据源：DataCoordinator（新浪日线 → 东财）。
func (s *Server) handleFixKLine(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		writeJSON(w, 400, map[string]interface{}{"error": "缺少 code 参数"})
		return
	}
	// period：K线周期编码（默认 "101" 日线）。
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "101"
	}
	// count：请求K线根数（默认 90）；上限 500。
	count := 90
	if raw := r.URL.Query().Get("count"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	if count > 500 {
		count = 500
	}

	// K 线取数与分时同源策略：dc 优先、行情兜底；拿不到就直接返回空数组而非报错，
	// 让前端图表保持「有坐标轴、无数据」的可读状态。
	var klines []data.KLine
	var err error
	if s.dc != nil {
		klines, err = s.dc.GetKLine(code, period, count)
	} else if s.market != nil {
		klines, err = s.market.GetKLine(code, period, count)
	}
	if err != nil || len(klines) == 0 {
		log.Printf("[server] /api/kline %s 获取失败: %v", code, err)
		writeJSON(w, 200, []fixKLine{})
		return
	}

	// 出参裁剪成前端约定的 fixKLine 结构：价格两位、量额取整、日期统一 YYYY-MM-DD，
	// 不让带时区的 time.Time 直接参与 JSON 序列化。
	out := make([]fixKLine, 0, len(klines))
	for _, k := range klines {
		out = append(out, fixKLine{
			Date:   k.Date.Format("2006-01-02"),
			Open:   r2(k.Open),
			High:   r2(k.High),
			Low:    r2(k.Low),
			Close:  r2(k.Close),
			Volume: r0(k.Volume),
			Amount: r0(k.Amount),
		})
	}
	writeJSON(w, 200, out)
}

// handleFixStatus 处理 GET /api/status 请求，返回系统运行状态。
// 包含：运行时长、当前交易时段（早盘/午盘/非交易）、信号数量、扫描统计信息。
func (s *Server) handleFixStatus(w http.ResponseWriter, r *http.Request) {
	uptime := time.Since(s.startTime).Round(time.Second).String()
	userID := requestUserID(r)
	dash := s.dashFor(userID)
	rawCount := 0
	matCount := 0
	hotCount := 0
	finalCount := 0
	monitored := 0
	session := 99
	// §ENH-5 批E：行情快照来源回显（"QMT-L1"=Level-1 feed 生效；其余为新浪/同花顺等降级链）
	// 与快照陈旧度——供 nightly/Playwright 断言 feed 链路，纯观察不参与任何判定。
	quoteSource := ""
	// quoteMixed §SUBSCRIPTION-A3：与整份标称源不一致的票数（逐票标记关闭时恒 0）
	quoteMixed := 0
	// quoteFeed §SUBSCRIPTION-A 行情通道状态（nil＝这条通道从没跑过，前端按"未启用"显示）
	quoteFeed := map[string]interface{}(nil)
	quoteAgeSec := 0.0
	breakers := map[string]map[string]any{}
	if s.dc != nil {
		breakers = s.dc.BreakerDetail()
	}
	if dash != nil {
		rawCount = len(dash.NewsEvents)
		matCount = rawCount
		hotCount = len(dash.HotSectors)
		finalCount = len(dash.FinalSignals)
	}
	// §扫描统计语义修正：total_stocks 应为监控个股数（fetch 快照股票数），
	// 此前误用 NewsEvents 条数（新闻事件数），前端「监控个股」卡与「快照 N 股」展示错标。
	if s.fetcher != nil {
		if snap := s.fetcher.Snapshot(); snap != nil {
			monitored = len(snap.Stocks)
			quoteSource = snap.Source
			// §SUBSCRIPTION-A3 混源诚实账：整份 Source 只能说"本轮谁主导"，后备源兜了几只必须单独报。
			// 否则"券商为主源"在现场无法证伪——上次"现价一片「—」"三连带、两个页面价格不一致，根因都是
			// 装配点分散 + 单一源名，缺的就是这个第一现场读数。逐票标记关着时恒 0（不编造）。
			for _, si := range snap.Stocks {
				if si != nil && si.Src != "" && si.Src != snap.Source {
					quoteMixed++
				}
			}
		}
		quoteAgeSec = s.fetcher.Staleness().Seconds()
		// §SUBSCRIPTION-A（追加裁决 14/15 + 2026-11-01「出厂开必须能自证通畅」）：行情通道必须有一个
		// **状态位**可读。
		// 缺陷本体：旧实现里 feed 的成败只剩一条 60s 节流日志 ⇒ "开着但每次 401"与"根本没开"
		// 在现网看不出区别（静默无效），而运维要区分的是"补钥匙"还是"查网关进程"。
		// 现在把状态、轮次、覆盖率、分母来源、量纲对齐判定与"观察模式本可以改写多少只/是否已连续达标
		// 可开主源"一次性摆出来：开不开 primary、开得到没开成，都由读数回答，不由感觉回答。
		// 判"该不该出这个对象"以**策略是否启用**为准，而不是以有没有读数为准：
		// 出厂开却一轮都没跑（装配断/需重启）时，若这里还是 nil，前端就只能显示"未启用"——
		// 那正好把本批要抓的静默无效藏回去了。nil 只留给"确实没开"这一态。
		if st := s.fetcher.FeedStatsNow(); s.fetcher.FeedPolicyNow().Enabled || st.Rounds > 0 || st.Pool > 0 || st.Hits > 0 || st.ConsecutiveFail > 0 {
			quoteFeed = map[string]interface{}{
				"state":  s.fetcher.QuoteFeedState(), // ok / auth_failed / degraded:J1|J2|J3|J0
				"rounds": st.Rounds,                  // 进程内累计轮询轮次；0＝启用了却一轮都没跑
				"hits":   st.Hits,
				// returned/empty_rounds 是 2026-11-02 补的"看得见"两栏：回包零条（网关活着、HTTP 200、
				// ticks:{}，上游 xtdata 没有服务可连）过去在任何一档都不沾，于是被编码成健康。
				// 连续空到档 ⇒ state 显示 degraded:J0、告警值 3（处置＝查网关与 xtdata）。
				// 注意 J0 只进读数与告警：数据面的退回本来就在发生（命中才改写、覆盖率闸要求 hits>0
				// 所以全局基线不推进、连续失败即刻缩池），这里不改变它。
				"returned":           st.Returned,
				"empty_rounds":       st.EmptyRounds,
				"denominator":        st.Denominator,
				"pool":               st.Pool,
				"coverage_pct":       st.CoveragePct,
				"denominator_source": st.DenominatorSource, // tradable / pool（pool＝分母不可信，如实标）
				"refreshed_global":   st.RefreshedGlobal,
				"would_override":     st.WouldOverride,  // 观察模式下：本轮本可以改写价格
				"ready_to_promote":   st.ReadyToPromote, // 连续达标 ≥3 轮 ⇒ 可以考虑开 primary
				"coverage_rounds":    st.CoverageRounds,
				"consecutive_fail":   st.ConsecutiveFail,
				"missing_price_pct":  st.MissingPricePct,
				// 量纲两栏是"券商价当家"的最后一道未知数：观测单位档与配置系数是否一致。
				// 不一致时本轮不接管量/额（VWAP＝额÷量，错一档就是错 100 倍，直接进委托装配），
				// 现场必须看得见这个判定，而不是等到成交均价对不上再回头查。
				"volume_observed_unit": st.VolumeObservedUnit,
				"volume_aligned":       st.VolumeAligned,
			}
		}
	}
	now := time.Now()
	// §FLOW-QUADRANT（2026-11-20）云端净流入 + 量能读数上屏（首页仪表盘）。
	// 纯读面：只读当日 flow_factor_daily 一行 + 板块行数，缺数一律 null（弃权），绝不折成 0。
	// 放在 /api/status 而不是新开路由：契约台账与 §115 派生计数一个字都不动。
	// English: read-only flow/volume readout for the dashboard; no new route, no fake zeros.
	flowReadout := s.flowStatusReadout(now)
	// §292 A8-6：资金流腿的三态分家读数（失败连击 / 重试次数 / 降频档位 / 是否陈旧）并进同一子对象。
	// 不加路由（契约台账与 §115 派生计数一个字不动）；引擎不在位时这些键整个缺席——
	// 缺席＝"没有这条腿"，与"有腿但读数为 0"必须分得开。
	if c := s.ctrlFor(userID); c != nil {
		if p, ok := c.(interface{ FlowResilience() map[string]any }); ok {
			for k, v := range p.FlowResilience() {
				flowReadout[k] = v
			}
		}
	}
	// §OPS-MATURITY ⑥（2026-12-11）：今日弃权原因分布（当日全天因缺关键读数被封顶的次数）。
	// 只读 signal_decisions.reason 的 `关键读数缺失(缺:a|b)` 标记，不走资金帧（那是瞬时快照），
	// 也不新开路由；缺数一律 available=false（不编全 0）。前端据 data-testid="abstain-codes" 展示。
	// English: per-day abstain-cause distribution, aggregated from signal_decisions.reason only.
	abstainReadout := s.abstainStatusReadout(userID, now)
	// §KLINE-ASOF（2026-12-12）：日K落日观测（review/consult 两路 expected/asof/stale/available）。
	// 复用 §292 flow 的 ctrl 接口探测模式；引擎不在位/未实现该接口 ⇒ 空 map（腿缺席），不编 0。
	// 只读：不参与任何下单/风控判定。
	klineAsOfReadout := map[string]any{}
	if c := s.ctrlFor(userID); c != nil {
		if p, ok := c.(interface{ KLineFreshness() map[string]any }); ok {
			klineAsOfReadout = p.KLineFreshness()
		}
	}
	// 交易时段判定统一走 data 包（含周末/休市）：9:15 集合竞价开盘，15:30 收盘后进入静默释放期。
	// session 枚举：0=盘前 1=上午盘 2=午间 3=下午盘 4=盘后 5=休市。
	// in_trade_time = 上午/下午交易时段；active = 完整活跃覆盖窗 9:15~15:30（首尔服务器此间活跃、其余静默释放性能）。
	// §COST-BASIS（2026-12-04）：成本漂移巡检（库内 cost_price vs fills 重放值）。
	// 只读、10 分钟 TTL（成本漂移是天级问题，不需要跟着 5s 轮询扫库）；
	// 空切片也是一个诚实的读数（"扫过了，没有不一致"），与"没扫"用同一个形状。
	costDrift := []store.CostDriftRow{}
	if db := s.realDB(); db != nil && userID != "" {
		if rows := db.CachedCostDrifts(userID, 5, 10*time.Minute); len(rows) > 0 {
			costDrift = rows
		}
	}
	// §PATTERN-TPOOL §1.2⑥ 读数：该账号 T 池开关的**生效值**（不是原始配置值）。
	// 与启动清单那一行同一个真源（GetSizingConfigFor → TPoolIdentityEnabledOf，缺键=关），
	// 但启动清单是进程级一次性，这里是账号级每次现读——owner 改完下一轮就能在屏上看到。
	// 缺这个键时前端无法区分"形态战法没生效"与"这轮没有形态信号"。
	tPoolIdentity := false
	if s.cfg != nil {
		sc, _ := s.cfg.GetSizingConfigFor(userID)
		tPoolIdentity = sc.TPoolIdentityEnabledOf()
	}
	cur := data.CurrentSession(now)
	session = int(cur)
	inTrade := cur == data.SessionMorningTrade || cur == data.SessionAfternoonTrade
	active := data.IsFullTradingHours(now)
	writeJSON(w, 200, map[string]interface{}{
		"uptime":             uptime,
		"session":            session,
		"session_label":      cur.String(),
		"in_trade_time":      inTrade,
		"active":             active,
		"signal_count":       finalCount,
		"quote_source":       quoteSource,
		"quote_source_mixed": quoteMixed,
		// §COST-BASIS：最多 5 条 {code,db,replayed}；空数组＝巡检通过（不是"没接"）。
		"cost_drift": costDrift,
		// §PATTERN-TPOOL：形态战法能否吃 T 池的生效值（缺键=关，钱路径保守）。
		"t_pool_identity_enabled": tPoolIdentity,
		"quote_age_sec":           quoteAgeSec,
		// §SUBSCRIPTION-A 行情通道状态；nil=这条通道从没跑过（feed 未启用），前端按"未启用"显示，
		// 不许把 nil 折成 ok（同 §M2 的 -1=未知 取向）。
		"quote_feed":           quoteFeed,
		"data_source_breakers": breakers,
		// §ADAPTIVE-THROTTLE：自适应上游节流器的只读读数（一个键、一处汇总，不新增路由）。
		// 形状见 docs/PLAN_ADAPTIVE_THROTTLE_20261212.md §3.7。四条口径：
		// ① tier 给枚举名 + 数字两栏；② cooldown_ms=0 是"不在冷却"（未知＝该 scope 缺席）；
		// ③ rate 是当前生效值、base_rate 是出厂上限（相等＝健康）；④ 既有熔断二态形状一字不改。
		"throttle": data.Throttle().Snapshot(),
		// §FLOW-QUADRANT：云端净流入（market_pct/market_delta）+ 量能（vol_state/r_yest/r_ma5）
		// + 合成金额乘子预览 + 板块读数行数。缺数一律 null 且 *_known=false——
		// 前端据此显示"今日无读数（弃权）"，绝不画成 0 或"平量"。
		"flow": flowReadout,
		// §OPS-MATURITY ⑥：今日弃权原因分布 {available,day,total,codes:[{code,count,label}]}。
		// 未读数/无行时 available=false，前端显示"今日无弃权读数"，绝不画成 0 次。
		"abstain": abstainReadout,
		// §KLINE-ASOF：日K落日观测；空 map=两腿都没跑过（与 flow 的 nil 缺席语义不同，别套用）。
		"kline_asof": klineAsOfReadout,
		// §A7（20260918 审计批）：下发后端二进制 git 指纹。部署脚本对后端与前端 dist 用同一
		// checkout 构建（deploy_seoul.sh LDFLAGS 同源），故该值即"服务端配套前端版本"；
		// APK 内嵌 assets 的构建指纹与之比对不一致时顶栏横幅告警。未注入时为 "unknown"，
		// 前端约定 unknown/dev 一律不参与比对（避免本地裸 go build 误报）。
		// English: §A7 — backend git fingerprint doubles as the server-side companion frontend
		// version (same checkout builds both); the APK compares its embedded build id against it.
		"build_commit": s.buildCommit,
		"scan_stats": map[string]interface{}{
			"total_stocks":     monitored,
			"hot_sector_count": hotCount,
			"raw_signals":      rawCount,
			"material_events":  matCount,
			"final_signals":    finalCount,
		},
	})
}

// handleFixEngineHealth 处理 GET /api/engine_health 请求，返回流程引擎各子系统健康状况。
// （handleFixEngineHealth handles GET /api/engine_health, returning the health status of each engine subsystem.）
func (s *Server) handleFixEngineHealth(w http.ResponseWriter, r *http.Request) {
	ctrl := s.ctrlFor(requestUserID(r))
	// 模拟盘子系统：流程引擎的信号/估值分发目标，账户级引擎存在且启用即健康。
	// English: paper subsystem — the pipeline's signal/mark dispatch target; healthy when the
	// account-level engine exists and is enabled.
	pe := s.paperEngineFor(requestUserID(r))
	status := map[string]bool{
		"news_agent":      ctrl != nil && ctrl.GetAllNewsEvents() != nil,
		"strategy_engine": ctrl != nil && ctrl.GetStageRecords() != nil,
		"sector_agent":    ctrl != nil && ctrl.GetHotRecords() != nil,
		"combat_agent":    ctrl != nil && ctrl.GetSignalLogs() != nil,
		"llm":             ctrl != nil && s.runtimeLLM != "",
		"ths":             s.ths != nil,
		"fetcher":         s.fetcher != nil,
		"aggregator":      ctrl != nil,
		"paper":           pe != nil && pe.Enabled(),
	}
	writeJSON(w, 200, status)
}

// handleFixAlerts 处理 GET /api/alerts 请求，返回系统告警列表。
// 数据来源：消息中心持久化存储（引擎每轮同步 止盈/止损/策略信号/持仓提示）。
// 未接入引擎时回退到实时看板 + 持仓日志。结果按时间倒序排列。
func (s *Server) handleFixAlerts(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	// §PAGING-DEFAULT（2026-11-01）：缺省 size 曾是 0，而 pageBounds 对 size<=0 返回 [0,total)
	// ⇒ 「分页机制存在、缺省行为等于没分页」。现网实测 /api/alerts 一次 1,900,221 B / 4352 条 /
	// 2.1 s，而消息中心首屏只用得上最近几十条。
	// 缺省改 50；上限放到 5000 是给「消息中心一次要看全量做本地筛选」的既有调用留的显式出口——
	// 想拿全量必须**明写** page_size，不能再靠"不传参"默认拿到。
	// English: default 50 (was 0 = no paging); callers that truly need everything must say page_size explicitly.
	page, size := parsePageParams(r, 50, 5000)
	// §B6（2026-11-05 通知增强）：消息中心「新闻」tab 走**同一个读接口**加 query 参数分流，
	// 刻意不开新路由——契约台账与 §115 五组派生计数因此一个字都不动（施工图 §5A.4 的"零新路由"）。
	// 缺省（不带 kind）＝既有行为减去新闻行：利多非持仓不进信号流，这正是它不去的地方。
	// English: §B6 — the news tab rides a query parameter on the existing route (no new route, so the
	// contract ledger and §115 counts stay untouched); the default view excludes news rows.
	wantKind := strings.TrimSpace(r.URL.Query().Get("kind"))
	// keepKind 分流判据只有一处：?kind=news 只要新闻行、不带参只要非新闻行、
	// 其它显式值只要该种类（不给"kind=all"这种能一次拿两类的口子——两类混排正是本次要消除的）。
	// English: one predicate: news-only when kind=news, news-free by default, exact-kind otherwise.
	keepKind := func(k string) bool {
		if wantKind == "" {
			return k != data.KindNews
		}
		return k == wantKind
	}
	writePaged := func(out []map[string]interface{}) {
		total := len(out)
		start, end, _ := pageBounds(total, page, size)
		if size > 0 {
			out = out[start:end]
		}
		setPaginationHeaders(w, total, page, size)
		writeJSON(w, 200, out)
	}
	ctrl := s.ctrlFor(uid)
	if ctrl != nil {
		// §GAP2-W2 账户隔离读侧：只返回 公共 ∪ 本人私有 的消息，
		// 朋友的持仓止盈止损提醒不再混入 owner 视图（反之亦然）。
		msgs := ctrl.GetMessagesFor(uid)
		if msgs == nil {
			msgs = []data.MessageItem{}
		}
		out := make([]map[string]interface{}, 0, len(msgs))
		for _, m := range msgs {
			if !keepKind(m.Kind) {
				continue // §B6 新闻行与信号流分流，互不混排
			}
			name := m.Name
			// 消息中心名称为空或等于代码时，用行情权威名回填（一次性迁移，持久化到存储）
			if name == "" || name == m.Code {
				if info, err := s.quote(m.Code); err == nil && info.Name != "" && info.Name != m.Code {
					name = info.Name
					ctrl.RefreshMessageName(m.Code, name)
				}
			}
			// 同时回传 generated_at（完整日期时间）与时间串：前端消息中心按 generated_at 展示
			// 「YYYY-MM-DD HH:MM:SS」，避免只显示时分导致用户无法判断消息新旧（实录：消息中心无日期）。
			// English: also return generated_at (full datetime) alongside the time string so the
			// message center can render a date, not just HH:MM:SS.
			out = append(out, map[string]interface{}{
				"id":           m.ID,
				"code":         m.Code,
				"name":         name,
				"type":         m.Level,
				"level":        m.Level,
				"action":       m.Action,
				"strategy":     m.Strategy,
				"time":         m.Time,
				"generated_at": m.GeneratedAt,
				"title":        m.Title,
				"body":         m.Body,
				"direction":    m.Direction,
				"kind":         m.Kind, // §B6 种类（""=既有消息；"news"=当日新闻行）
			})
		}
		// §FIX-0921 ctrl 路径同样按 generated_at 倒序（此前 ctrl 路径完全无排序，
		// 按存储文件顺序（最旧在前）返回——消息中心「不更新」的另一半根因。
		sort.Slice(out, func(i, j int) bool {
			return alertGeneratedAtKey(out[i]["generated_at"]) > alertGeneratedAtKey(out[j]["generated_at"])
		})
		writePaged(out)
		return
	}

	dash := s.dashFor(requestUserID(r))
	if dash == nil {
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	// §B6 兜底这条腿（看板告警信号 + 持仓日志）产的全部是 kind="" 的既有消息：
	// 显式带 kind（含 ?kind=news）时如实回空集，而不是把非新闻行冒充成新闻行。
	// English: §B6 — the fallback leg only carries classic messages, so an explicit kind query
	// returns an honest empty set instead of dressing up signal rows as news rows.
	if wantKind != "" {
		setPaginationHeaders(w, 0, page, size)
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	out := make([]map[string]interface{}, 0)
	// 兜底路径：先用看板告警信号，再补充持仓日志中的在持/已平仓记录
	for _, a := range dash.AlertSignals {
		lvl := a.AlertType
		if lvl == "" {
			lvl = "策略信号"
		}
		// 告警信号转消息条目（标题用级别+代码）。
		item := map[string]interface{}{
			"id":           a.ID,
			"code":         a.Code,
			"name":         a.Name,
			"type":         lvl,
			"level":        lvl,
			"action":       a.Action,
			"strategy":     a.Strategy,
			"time":         a.GeneratedAt.Format("15:04:05"),
			"generated_at": a.GeneratedAt,
			"title":        fmt.Sprintf("%s %s", lvl, a.Code),
			"body":         a.Reason,
			"direction":    a.Direction,
			"kind":         "", // §B6 兜底路径不产新闻行（新闻行只活在消息中心存储里）
		}
		out = append(out, item)
	}
	// §FIX-20261028-F01（2026-10-29，第 4 处）：提醒流此前把**全部账号**的持仓记录
	// 转成「持仓提示」条目——成员打开消息中心就能看到别人的代码/名称/盈亏。
	// 这里与 /api/positions、/api/holdings 同口径：只取本账号（遗留空 user_id 行归运营账号）。
	alertUID := requestUserID(r)
	if alertUID == "" {
		alertUID = s.operatorID()
	}
	for _, l := range s.rpt.ListFor("") {
		owner := strings.TrimSpace(l.UserID)
		if owner == "" {
			owner = s.operatorID()
		}
		if owner != alertUID {
			continue
		}
		// 仅展示持仓中或已平仓的记录，平仓记录用当前盈亏补全提示文本
		if l.Status == "持仓中" || l.ExitAt != nil {
			alertType := "持仓提示"
			// 盈亏百分比文本（无数据时留空）。
			pct := ""
			if l.ProfitPct != nil {
				pct = fmt.Sprintf("%.1f%%", *l.ProfitPct)
			}
			item := map[string]interface{}{
				"id":           l.SignalID,
				"code":         l.Code,
				"name":         l.Name,
				"type":         alertType,
				"level":        alertType,
				"action":       l.Status,
				"strategy":     l.Strategy,
				"time":         l.EntryAt.Format("15:04:05"),
				"generated_at": l.EntryAt,
				"title":        fmt.Sprintf("%s %s", l.Status, l.Code),
				"body":         fmt.Sprintf("策略:%s 入场:%.2f %s", l.Strategy, l.EntryPrice, pct),
				"direction":    l.Direction,
			}
			out = append(out, item)
		}
	}
	// §FIX-0921 消息中心排序修复（2026-09-01 实录）：此前按 "time"（仅 HH:MM:SS）字符串倒序，
	// 跨日期完全错乱——8/25 的 14:56 会排在今天 13:23 之前，用户看到旧消息置顶即误判
	// 「消息中心不更新」。现按 generated_at（完整时间戳）倒序：ctrl 路径为字符串（RFC3339，
	// 同一 +08:00 时区下可直接字典序比较），看板兜底路径为 time.Time，统一归一化后比较。
	sort.Slice(out, func(i, j int) bool {
		return alertGeneratedAtKey(out[i]["generated_at"]) > alertGeneratedAtKey(out[j]["generated_at"])
	})
	writePaged(out)
}

// alertGeneratedAtKey 把消息条目的 generated_at 归一化为可比较的时间键。
// ctrl 路径存字符串（RFC3339Nano），看板兜底路径存 time.Time；缺失/未知类型返回空串（排最后）。
// English: normalizes a message entry's generated_at (string in ctrl path, time.Time in dashboard
// fallback) into a lexicographically comparable key; unknown/missing values sort last.
func alertGeneratedAtKey(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case time.Time:
		return t.Format("2006-01-02T15:04:05.000000000Z07:00")
	default:
		return ""
	}
}

// handleClearAlerts 处理 DELETE /api/alerts 请求：清空消息中心全部消息（按账号）。
// §F2-20261114（owner 裁决路 a）：必须带 `?confirm=CLEAR_ALERTS`，且只清调用者自己账号的消息
// （归属来自登录态 requestUserID，不来自请求体/query，confirm 不是免鉴权钥匙）。
func (s *Server) handleClearAlerts(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("confirm") != "CLEAR_ALERTS" {
		writeError(w, 400, "missing or invalid confirm (expected CLEAR_ALERTS)")
		return
	}
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "无法确定账号")
		return
	}
	// §F2-20261114 路 a 附加硬要求 ①：按账户清空。ctrlFor 内部按 operatorID 取共享引擎
	// （看板数据系统级共享），会清掉别人的消息；实盘/账号级读写一律走 liveCtrlFor(uid)。
	ctrl := s.liveCtrlFor(uid)
	if ctrl == nil {
		writeJSON(w, 200, map[string]string{"status": "no_engine"})
		return
	}
	ctrl.ClearMessages()
	opslog.Audit("destructive_write", auditActorID(r), "alerts/clear", "ok")
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleDeleteAlert 处理 DELETE /api/alerts/{id} 请求：手工删除单条消息（按账号）。
func (s *Server) handleDeleteAlert(w http.ResponseWriter, r *http.Request) {
	ctrl := s.ctrlFor(requestUserID(r))
	if ctrl == nil {
		writeJSON(w, 200, map[string]string{"status": "no_engine"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, 400, map[string]string{"error": "missing id"})
		return
	}
	ctrl.DeleteMessage(id)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSectorHotRecords 处理 GET /api/sector/hot/records 请求，返回当日热点板块轮次记录（按账号）。
func (s *Server) handleSectorHotRecords(w http.ResponseWriter, r *http.Request) {
	ctrl := s.ctrlFor(requestUserID(r))
	if ctrl == nil {
		writeJSON(w, 200, []data.HotRecord{})
		return
	}
	recs := ctrl.GetHotRecords()
	if recs == nil {
		recs = []data.HotRecord{}
	}
	// 就地倒序，最新轮次的热点记录排在最前
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	writeJSON(w, 200, recs)
}
