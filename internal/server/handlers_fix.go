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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/store"
	"quant-trading-v2/internal/trading"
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
			out[i].QuoteAt = time.Now().Format("2006-01-02 15:04:05")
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

// fixHolding 前端持仓格式的结构体。
// 包含持仓数量、成本价、现价、盈亏比例、止盈止损价等字段。
type fixHolding struct {
	Code      string  `json:"code"`       // 股票代码
	Name      string  `json:"name"`       // 股票名称
	Quantity  float64 `json:"quantity"`   // 持仓数量
	CostPrice float64 `json:"cost_price"` // 持仓成本价
	CurPrice  float64 `json:"cur_price"`  // 最新现价（兼容旧前端；来源见 price_kind）
	ChangePct float64 `json:"change_pct"` // 当日涨跌幅（%）
	PnlPct    float64 `json:"pnl_pct"`    // 持仓盈亏比例（%）
	// §C7 行情来源契约：live=真实现价 / cost=回退成本 / none=无价格。
	// quote_ok 表示是否有可用实时行情；change_ok/pnl_ok 分别表示涨跌幅/盈亏是否为有效读数。
	PriceKind     string       `json:"price_kind"`
	QuoteOK       bool         `json:"quote_ok"`
	ChangeOK      bool         `json:"change_ok"`
	PnlOK         bool         `json:"pnl_ok"`
	TakeProfitPct float64      `json:"take_profit_pct"` // 止盈百分比设置
	StopLossPct   float64      `json:"stop_loss_pct"`   // 止损百分比设置
	SignalActive  bool         `json:"signal_active"`   // 是否有活跃信号
	NSscore       float64      `json:"n_score"`         // N形策略评分
	DragonScore   float64      `json:"dragon_score"`    // 破局龙策略评分
	DbScore       float64      `json:"db_score"`        // 双凸策略评分
	DrScore       float64      `json:"dr_score"`        // 龙回头策略评分
	MScore        float64      `json:"m_score"`         // 动量策略评分
	TakeProfit    float64      `json:"take_profit"`     // 止盈目标价
	StopLoss      float64      `json:"stop_loss"`       // 止损价位
	HighestPrice  float64      `json:"highest_price"`   // 移动止盈基准（阶段最高价，开仓=入场价）
	RealizedPnl   float64      `json:"realized_pnl"`    // 该标的累计已实现盈亏（元）
	Lots          []report.Lot `json:"lots,omitempty"`  // 加仓批次明细
}

// handleFixGetHoldings 处理 GET /api/holdings 请求，返回当前持仓列表。
// 从执行日志中筛选状态为"持仓中"的记录，实时拉取最新股价计算盈亏。
// 同时关联信号数据，标注持仓是否有活跃信号。
//
// §E1 盈亏单轨（owner 裁决 2026-09-26）：响应新增 total_unrealized_pnl / pnl_offset / total_pnl
// 三个**后端算好的**汇总字段——旧版只给原料（各持仓现价/成本/数量 + total_realized_pnl），
// 总盈亏由前端逐 lots 自算再减 localStorage 里的私有校准值（Positions.jsx 旧 :173），
// 后端 summary 与前端展示是两套账。现在算式只在 paperPnlTotals 一处，前端只展示；
// 校准值本身收编进 pnl_offset_history 表（只追加留痕，见 store/pnl_offset.go）。
// pnl_offset 查库失败时 total_pnl 输出 null + pnl_offset_error 文案：绝不把"读数不可得"
// 折成 0 校准的假总数（§N-5 姿势），前端据此显示"—"。
func (s *Server) handleFixGetHoldings(w http.ResponseWriter, r *http.Request) {
	// §FIX-20261028-F01（2026-10-29）：本端点此前固定按运营账号返回（`s.operatorID()`），
	// 任何登录账号都能看到运营账号的持仓与可用资金（UAT 实弹：成员号与 admin 的读数
	// 逐字节同指纹，还拿到了 available_balance=42806.96）。现在按**请求者**取；
	// 无身份（内部调用/未登录装配）才回落运营账号。
	// 运营全量视角需要时走 /api/positions?scope=all（admin），本端点不再提供隐式全量。
	// §P1-11（2026-09-15）：available_balance 从 real_account 行读取（管理员手动改资金 /
	// 网关 account 回报共用一表），不再硬编码 0——此前编辑可用资金存不进、刷新即回 0。
	userID := requestUserID(r)
	if userID == "" {
		userID = s.operatorID()
	}
	acc, _ := s.realAccountFor(userID)
	holdings, realized, unrealized, offset, offErr := s.paperPnlTotals(userID)
	resp := map[string]interface{}{
		"holdings":             holdings,
		"available_balance":    r2(acc.AvailableCash),
		"total_realized_pnl":   realized,
		"total_unrealized_pnl": r2(unrealized),
		"pnl_offset":           r2(offset),
	}
	if offErr != nil {
		resp["total_pnl"] = nil
		resp["pnl_offset_error"] = "显示偏移量读数失败（总盈亏暂不可得，不代表没有校准记录）: " + offErr.Error()
	} else {
		resp["total_pnl"] = r2(realized + unrealized - offset)
	}
	writeJSON(w, 200, resp)
}

// paperPnlTotals §E1 纸面账户盈亏汇总的**唯一算式点**：GET /api/holdings 展示与「清零」端点
// 共用，杜绝两处各写一遍公式（那正是两套账的诞生方式）。
// 浮盈按**下发给前端的同一批字段**（r2 舍入后的 cost/cur/quantity）累加——保证前端把列表行
// 逐行相加与后端汇总**逐分对齐**，"单轨"才有可验证的含义。
// 返回值 offset 为当前生效的显示校准值；其查库错误单独回传（调用方决定降级展示，不静默折 0）。
//
// §FIX-20261028-F01（2026-10-29）：循环此前读 `ListFor("")` 后**不按账号过滤**，
// 于是 /api/holdings 对任何登录账号都返回全部账号的持仓行（UAT 实弹：成员号与 admin 的
// holdings 逐字节同指纹）。现在只取本账号；遗留 `user_id=<空串>` 的旧行归属运营账号
// （读时归一，不做数据迁移）。
// English: rows are scoped to userID; legacy rows with empty user_id belong to the operator.
func (s *Server) paperPnlTotals(userID string) (holdings []fixHolding, realized, unrealized, offset float64, offsetErr error) {
	logs := s.rpt.ListFor("")
	holdings = make([]fixHolding, 0)
	for _, l := range logs {
		if l.Status != "持仓中" {
			continue
		}
		owner := strings.TrimSpace(l.UserID)
		if owner == "" {
			owner = s.operatorID() // 账号级改造前的遗留行：按运营账号算
		}
		if userID != "" && owner != userID {
			continue
		}
		holdings = append(holdings, s.buildHolding(l, userID))
	}
	realized = r2(s.rpt.TotalRealizedPnl(userID))
	for _, h := range holdings {
		qty := h.Quantity
		if qty <= 0 {
			qty = 1 // 与旧前端自算同款兜底（quantity 缺失按 1），保证改前后读数可比
		}
		unrealized += (h.CurPrice - h.CostPrice) * qty
	}
	offset, offsetErr = s.realDB().LatestPnlOffset(userID)
	return holdings, realized, unrealized, offset, offsetErr
}

// fixPnlOffsetReq 「清零」校准请求（§E1）。二选一：reset=true 由后端按当前总盈亏取整入账
// （**不信任前端传来的算式结果**，这正是单轨的落点）；或显式 offset 值（带备注留痕）。
type fixPnlOffsetReq struct {
	Reset  bool    `json:"reset"`
	Offset float64 `json:"offset"`
	Note   string  `json:"note"`
}

// handleFixPnlOffset 处理 POST /api/holdings/pnl-offset（§E1，admin 守卫）：
// 把纸面总盈亏校准到 0（reset）或校准到指定偏移，**只追加留痕**（时间/操作账号/备注入库）。
// 旧版这一步只写 localStorage：换浏览器即丢、全程无痕，"手工校准"因而无法审计。
func (s *Server) handleFixPnlOffset(w http.ResponseWriter, r *http.Request) {
	var req fixPnlOffsetReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	// §MULTI-ADMIN：账户级写面按请求者归属，不再落到运营账号 operatorID。
	userID := requestUserID(r)
	if userID == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	_, realized, unrealized, oldOff, offErr := s.paperPnlTotals(userID)
	if offErr != nil {
		writeError(w, 500, "当前偏移量读数失败，拒绝校准（避免把错误读数摞进留痕账）: "+offErr.Error())
		return
	}
	newOff := req.Offset
	if req.Reset {
		newOff = r2(realized + unrealized) // 展示总盈亏 = realized+unrealized-newOff = 0
	}
	note := strings.TrimSpace(req.Note)
	if note == "" {
		if req.Reset {
			note = fmt.Sprintf("清零（原生效偏移 %.2f，校准前总盈亏 %.2f）", oldOff, r2(realized+unrealized-oldOff))
		} else {
			note = "手工指定偏移"
		}
	}
	rec, err := s.realDB().AddPnlOffset(store.PnlOffsetRecord{UserID: userID, Offset: r2(newOff), Note: note})
	if err != nil {
		writeError(w, 500, "save pnl offset failed: "+err.Error())
		return
	}
	// 留痕双写：DB 行为主账，opslog 让"有人动过盈亏读数"在日常运维日志里也看得见
	opslog.Logf("quant", "§E1 纸面盈亏校准：actor=%s target=%s 偏移 %.2f → %.2f（%s）", userID, userID, oldOff, rec.Offset, note)
	writeJSON(w, 200, map[string]interface{}{"status": "ok", "pnl_offset": rec.Offset, "id": rec.ID})
}

// fixSetBalanceReq 可用资金更新请求体（§P1-11）。
type fixSetBalanceReq struct {
	// §F2-20261114（owner 裁决）：指针位区分「键缺失」与「显式传 0」。
	// 旧写法 float64 的零值让两者解码后同形——探针发 {"_probe":true} 就会把可用资金写成 0。
	// 现在：键缺失 → 400；显式 0 → 合法（清零是正当业务动作）。
	AvailableBalance *float64 `json:"available_balance"` // 新的可用资金（必填）
}

// handleFixSetBalance 处理 POST /api/holdings/balance 请求（§P1-11，2026-09-15）：
// 仅更新可用资金，不动持仓表。此前前端改资金只能整表 POST /api/holdings（full-replace 语义，
// 服务端还显式丢弃 AvailableBalance 字段），并发下会把手改持仓列表整体回写覆盖——
// 现在资金编辑走这条窄口径端点，与持仓编辑彻底解耦。
// English: narrow-scope endpoint that only updates available cash (real_account row), never
// touching holdings — replacing the previous full-replace POST whose balance field was dropped.
func (s *Server) handleFixSetBalance(w http.ResponseWriter, r *http.Request) {
	var req fixSetBalanceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// §F2-20261114：`*float64` + nil 判空——键缺失（含 {"_probe":true} 这类无效载荷）一律 400；
	// 显式传 0 合法（用户把可用资金清零是正当业务动作，"必填且 >0" 的旧稿会禁掉它）。
	// 值本身不再做 >=0 校验：负数语义维持旧口径（资金不为负），仅在解引用后判。
	if req.AvailableBalance == nil {
		writeError(w, 400, "missing or invalid available_balance (key must be present)")
		return
	}
	if *req.AvailableBalance < 0 {
		writeError(w, 400, "available_balance must be >= 0")
		return
	}
	// §MULTI-ADMIN：写面按请求者归属；运营账号保留 legacy 全局行兜底，其他账号只看自己的行。
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	acc, _ := s.realAccountFor(uid)
	// 只改可用资金，保留冻结/总资产/市值（下一次网关 account 回报会整体覆盖，网关优先）
	acc.UserID = uid
	acc.AvailableCash = *req.AvailableBalance
	if err := s.realDB().UpsertRealAccount(acc); err != nil {
		writeError(w, 500, "save balance failed: "+err.Error())
		return
	}
	// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 5）**刻意不在本函数打接管指针**。
	// 方案 §5 曾把这一行误标为"对账写账户的第三处触发点"：本函数是纸面页
	// POST /api/holdings/balance——人手工改可用资金，不是柜台回报。若在此调用
	// markManualTakenOver，人改一次余额就把当日手动账判成"已被柜台接管"，下次桥断
	// asof 早于接管时刻 ⇒ 手动账读不到，等于把唯一的止血通道自己关掉。
	// 真源只有两条：qmt.go 的 positions 回报与 account 回报各自的**成功落库**分支。
	// English: no take-over mark here — this is a human balance edit, not a counter report.
	// Negative lock: TestManualTakenOverNotMarkedByManualBalanceEdit.
	opslog.Audit("holdings_balance_set", uid, uid, fmt.Sprintf("available_balance=%.2f", r2(acc.AvailableCash)))
	writeJSON(w, 200, map[string]interface{}{"status": "ok", "available_balance": r2(acc.AvailableCash)})
}

// realAccountFor 账户级资金读取：运营账号保留 user_id=” 的遗留全局行兜底；
// 其他账号只读自己的行，避免“没有自己的 real_account 行时读到运营/遗留资金”。
// English: account-scoped cash lookup — legacy global row only for the operator, own row otherwise.
func (s *Server) realAccountFor(uid string) (store.RealAccount, error) {
	if uid != "" && uid == s.operatorID() {
		return s.realDB().GetRealAccount(uid)
	}
	return s.realDB().GetRealAccountOwn(uid)
}

// holdingSource §C7 持仓价格来源三态：有有效行情=live；无行情但成本>0=cost（不是现价）；
// 两者都没有=none。pnl_ok 仅在 live 且成本可算时为 true。
// English: §C7 holding price source — live / cost fallback / none; pnl_ok only when live and a
// cost basis exists.
func holdingSource(info *data.StockInfo, entry float64) (cur, chg float64, kind string, quoteOK, changeOK, pnlOK bool) {
	if info != nil && info.Price > 0 {
		return info.Price, info.ChangePct, "live", true, true, entry > 0
	}
	if entry > 0 {
		return entry, 0, "cost", false, false, false
	}
	return 0, 0, "none", false, false, false
}

// buildHolding 将一条持仓执行日志组装为前端 fixHolding 格式：
// 实时拉取股价计算盈亏与当日涨跌，关联聚合器的评分/活跃信号，附上加仓批次明细。
func (s *Server) buildHolding(l report.ExecLog, userID string) fixHolding {
	pnl := 0.0
	name := l.Name
	// 实时拉取股价；失败时回退到开仓价（盈亏视为 0），但必须标 cost，不能再冒充现价。
	var info *data.StockInfo
	if q, err := s.quote(l.Code); err == nil && q != nil && q.Price > 0 {
		info = q
	}
	cur, chg, kind, quoteOK, changeOK, pnlOK := holdingSource(info, l.EntryPrice)
	if info != nil {
		if info.Name != "" {
			name = info.Name
		}
		// 顺带回填仓库里的旧名/空名，提升消息与展示一致性
		if name != "" && name != l.Name {
			s.rpt.Update(l.SignalID, func(x *report.ExecLog) { x.Name = name })
		}
	}
	// 盈亏比例 = (现价 - 成本价) / 成本价 * 100；只有 live 且成本可得时才是有效读数。
	if pnlOK {
		pnl = (cur - l.EntryPrice) / l.EntryPrice * 100
	}
	qty := l.Quantity
	if qty <= 0 {
		qty = 1
	}
	h := fixHolding{
		Code:          l.Code,
		Name:          name,
		Quantity:      qty,
		CostPrice:     r2(l.EntryPrice),
		CurPrice:      r2(cur),
		ChangePct:     r2(chg),
		PnlPct:        r2(pnl),
		PriceKind:     kind,
		QuoteOK:       quoteOK,
		ChangeOK:      changeOK,
		PnlOK:         pnlOK,
		TakeProfitPct: r2(l.TakeProfitPct),
		StopLossPct:   r2(l.StopLossPct),
		TakeProfit:    r2(l.EntryPrice * (1 + l.TakeProfitPct/100)),
		StopLoss:      r2(l.EntryPrice * (1 - l.StopLossPct/100)),
		HighestPrice:  r2(l.HighestPrice),
		RealizedPnl:   r2(l.RealizedPnl),
		Lots:          holdingLots(l),
	}
	dash := s.dashFor(userID)
	if dash != nil {
		// 优先取 8a/8b 持续打分分数；无打分记录时回退到最终信号置信度
		if sc, ok := dash.Scores[l.Code]; ok {
			h.SignalActive = sc.SignalActive
			h.NSscore = sc.NScore
			h.DragonScore = sc.DragonScore
			h.MScore = sc.MomentumScore
			h.DbScore = sc.DoubleBumpScore
			h.DrScore = sc.DragonReturnScore
		} else {
			for _, fs := range dash.FinalSignals {
				if fs.Code == l.Code {
					h.SignalActive = true
					h.NSscore = fs.Confidence * 100
					break
				}
			}
		}
	}
	return h
}

// holdingLots 返回持仓的加仓批次明细；无批次记录的旧数据用一条合成批次兜底
// （以现有开仓价/数量为准），保证前端明细始终有数据可展示。
func holdingLots(l report.ExecLog) []report.Lot {
	if len(l.Lots) > 0 {
		return l.Lots
	}
	qty := l.Quantity
	if qty <= 0 {
		qty = 1
	}
	return []report.Lot{{Price: l.EntryPrice, Quantity: qty, At: l.EntryAt}}
}

// fixSetHoldingsReq 手动设置持仓的请求结构体：待同步的持仓列表是本端点唯一有效载荷。
// available_balance 是**历史遗留字段**：§P1-11 之前改资金只能整表 POST /api/holdings，
// 而该端点从来没消费过它（full-replace 语义下顺手把资金也"同步"过去尤其危险）；
// 现在资金只认 POST /api/holdings/balance 窄口径。
// 该键**不进这个结构体**：一旦出现，typed 解码就会把"传了零值"和"没传"混成一类，
// 而本批要的恰恰是区分两者（判据来自处理器里的原始键集合，见 handleFixSetHoldings 注释）；
// 上送它的旧客户端不会报错——未声明的顶层键在 encoding/json 默认口径下直接被忽略，
// 但会在响应 ignored_fields 里被点名，"传了没生效"从读代码才知道变成可发现。
// English: available_balance is deliberately NOT a struct field — the handler inspects the raw
// top-level key set so it can tell "absent" from "sent as zero" and echo it back as ignored.
type fixSetHoldingsReq struct {
	Holdings []fixHolding `json:"holdings"` // 待同步的持仓列表（本端点唯一有效载荷）
}

// handleFixSetHoldings 处理 POST /api/holdings 请求，手动设置/同步持仓信息。
// 逻辑：遍历请求中的持仓列表 → 创建或更新执行日志 → 删除已不在列表中的手动持仓。
func (s *Server) handleFixSetHoldings(w http.ResponseWriter, r *http.Request) {
	// §0929CONTRACT-IGNORED：先解成「顶层键→原始 JSON」再解持仓列表。
	// 为什么要两步：typed 解码会把"没上送这个键"和"上送了零值"折叠成同一个结果，
	// 而 ignored_fields 回执要的恰恰是**键有没有出现过**（与 §D1 写通道同一条读法，
	// 也与 admin.go:451 / server.go:2083 的稀疏 merge 判据同构）。
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	var req fixSetHoldingsReq
	if raw, ok := body["holdings"]; ok {
		if err := json.Unmarshal(raw, &req.Holdings); err != nil {
			writeError(w, 400, "invalid request body")
			return
		}
	}
	// §MULTI-ADMIN：持仓写面按请求者归属；第二个 admin/成员不得改写运营账号的持仓。
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	// 手动持仓 ID 按请求者账号隔离：code_<uid>_fix（空账号兼容旧格式 code_fix）
	fixSuffix := "_fix"
	if uid != "" {
		fixSuffix = "_" + uid + "_fix"
	}
	// available_balance 在本端点**从来不被消费**（旧写法只有一行 `_ = req.AvailableBalance`，
	// 契约面上看不出来"这个字段传了没用"，前端注释还长期写着"含可用资金"）。
	// 现在把它显式丢掉并在响应里回执，调用方可程序化发现自己那笔资金改动没生效——
	// 资金只认 POST /api/holdings/balance 窄口径（§P1-11）。
	ignoredFields := []string{}
	if _, has := body["available_balance"]; has {
		ignoredFields = append(ignoredFields, "available_balance")
	}
	// §F2-20261114 B3：map 写面白名单（消费键只有 holdings；available_balance 是刻意忽略的旧字段）。
	// 其余未知键也一并如实回报，绝不静默吞；经 withIgnoredKeys 注入响应的 ignored_keys。
	for _, k := range unknownMapKeys(body, nil, "holdings", "available_balance") {
		ignoredFields = append(ignoredFields, k)
	}
	stashIgnoredKeys(r, ignoredFields)
	for _, h := range req.Holdings {
		// 定位持仓：优先手动 _fix；无 _fix 时回退到同代码的现有持仓（兼容信号创建的持仓，避免重复建档）
		id := h.Code + fixSuffix
		if s.rpt.FindBySignalID(id) == nil {
			if heldID := s.heldSignalIDByCode(h.Code, uid); heldID != "" {
				id = heldID
			}
		}
		existing := s.rpt.FindBySignalID(id)
		if existing == nil {
			s.rpt.LogSignal(id, h.Code, h.Name, "做多", "手动", h.CostPrice, h.TakeProfitPct, h.StopLossPct)
			s.rpt.AddLot(id, h.CostPrice, h.Quantity)
			s.rpt.Update(id, func(l *report.ExecLog) { l.UserID = uid })
		} else {
			now := time.Now()
			s.rpt.Update(id, func(l *report.ExecLog) {
				l.UserID = uid
				// 重新买入：若该记录此前已平仓/删除，先重置为持仓中并清空平仓信息，
				// 否则会被 handleFixGetHoldings 的“持仓中”过滤掉，导致刷新后持仓消失。
				if l.Status != "持仓中" {
					l.Status = "持仓中"
					l.ExitAt = nil
					l.ExitPrice = nil
					l.ProfitPct = nil
				}
				l.TakeProfitPct = h.TakeProfitPct
				l.StopLossPct = h.StopLossPct
				if h.Name != "" {
					l.Name = h.Name
				}
				// 仅当成本/数量被显式改动时才重建批次明细（编辑/覆盖）；
				// 否则保留 加仓 接口维护的真实批次，避免整表同步时误清零明细。
				costChanged := math.Abs(h.CostPrice-l.EntryPrice) > 0.005 ||
					math.Abs(h.Quantity-l.Quantity) > 0.5
				if len(l.Lots) == 0 || costChanged {
					l.EntryPrice = h.CostPrice
					l.Quantity = h.Quantity
					l.Lots = []report.Lot{{Price: h.CostPrice, Quantity: h.Quantity, At: now}}
				}
			})
		}
	}
	// 删除不在本次提交中的本账号手动持仓
	for _, l := range s.rpt.ListFor(uid) {
		if strings.HasSuffix(l.SignalID, fixSuffix) {
			found := false
			for _, h := range req.Holdings {
				if h.Code+fixSuffix == l.SignalID {
					found = true
					break
				}
			}
			if !found {
				s.rpt.Delete(l.SignalID)
			}
		}
	}
	// 回执本次被丢弃的字段：让"传了但没生效"在契约上是**可发现**的，而不是靠人读代码。
	opslog.Audit("holdings_set", uid, uid, fmt.Sprintf("n=%d", len(req.Holdings)))
	writeJSON(w, 200, map[string]any{"status": "ok", "ignored_fields": ignoredFields})
}

// addHoldingLotReq 加仓请求体：加仓价格与数量。
type addHoldingLotReq struct {
	Price    float64 `json:"price"`    // 加仓价格
	Quantity float64 `json:"quantity"` // 加仓数量
}

// heldSignalIDByCode 返回指定账号某代码当前最末一笔"持仓中"记录的信号 ID；无持仓返回空串。
func (s *Server) heldSignalIDByCode(code, userID string) string {
	for _, l := range s.rpt.HeldPositionsFor(userID) {
		if l.Code == code {
			return l.SignalID
		}
	}
	return ""
}

// handleFixAddHoldingLot 处理 POST /api/holdings/{code}/add 请求：对持仓增量买入加仓。
// 按代码定位持仓（兼容手动 _fix 与信号创建的持仓，避免产生重复记录），
// 追加一笔批次并重算加权平均成本；该股无持仓时直接创建手动持仓作为首笔。
func (s *Server) handleFixAddHoldingLot(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req addHoldingLotReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 || req.Quantity <= 0 {
		writeError(w, 400, "code and positive price/quantity required")
		return
	}
	uid := requestUserID(r)
	id := s.heldSignalIDByCode(code, uid)
	if id == "" {
		name := code
		if info, err := s.quote(code); err == nil && info.Name != "" {
			name = info.Name
		}
		// 新开仓使用唯一 ID（code+t时间戳），避免与已平仓的旧 _fix 记录复用同一 ID 导致批次错乱
		id = code + "_fix_" + strconv.FormatInt(time.Now().UnixNano(), 10)
		s.rpt.LogSignal(id, code, name, "做多", "手动", req.Price, 8, 5)
		s.rpt.Update(id, func(l *report.ExecLog) { l.UserID = uid })
		log.Printf("[server] 手动开仓 %s %s 价%.3f (id=%s uid=%s)", code, name, req.Price, id, uid)
	}
	s.rpt.AddLot(id, req.Price, req.Quantity)
	log.Printf("[server] 加仓 %s 价%.3f 量%.0f", code, req.Price, req.Quantity)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// handleFixSetCost 处理 POST /api/holdings/{code}/cost 请求：直接更新持仓成本价。
func (s *Server) handleFixSetCost(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req addHoldingLotReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	uid := requestUserID(r)
	id := s.heldSignalIDByCode(code, uid)
	if id == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	if req.Price <= 0 {
		writeError(w, 400, "positive price required")
		return
	}
	s.rpt.SetCostBasis(id, req.Price)
	log.Printf("[server] 更新成本 %s 成本%.3f", code, req.Price)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// closeHoldingReq 清仓请求体：清仓价。
type closeHoldingReq struct {
	Price float64 `json:"price"` // 清仓价
}

// sellHoldingReq 减仓请求体：卖出价与卖出数量。
type sellHoldingReq struct {
	Price    float64 `json:"price"`    // 卖出价
	Quantity float64 `json:"quantity"` // 卖出数量
}

// handleFixSellHolding 处理 POST /api/holdings/{code}/sell 请求：对该持仓减仓卖出部分数量。
// 按代码定位持仓，调用 SellLot 以 FIFO 扣减批次并重算加权平均成本；
// 卖出数量不足或超过当前持仓数量时返回 400。全部卖完时自动平仓（记录盈亏）。
// 返回减仓后更新过的持仓（供前端原地替换）。
func (s *Server) handleFixSellHolding(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req sellHoldingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 || req.Quantity <= 0 {
		writeError(w, 400, "code and positive price/quantity required")
		return
	}
	uid := requestUserID(r)
	var target report.ExecLog
	var targetID string
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			target = l
			targetID = l.SignalID
			break
		}
	}
	if targetID == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	qty := target.Quantity
	if qty <= 0 {
		qty = 1
	}
	if req.Quantity > qty {
		writeError(w, 400, "sell quantity exceeds held quantity")
		return
	}
	// 全部卖完时走清仓路径（记录完整盈亏与平仓状态）
	if req.Quantity >= qty {
		s.rpt.LogExit(targetID, req.Price, "手动减仓(全清)")
		log.Printf("[server] 减仓(全清) %s 价%.3f 量%.0f", code, req.Price, req.Quantity)
		writeJSON(w, 200, map[string]interface{}{"holding": nil, "closed": true, "code": code})
		return
	}
	s.rpt.SellLot(targetID, req.Price, req.Quantity)
	log.Printf("[server] 减仓 %s 价%.3f 量%.0f (剩余持仓)", code, req.Price, req.Quantity)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// handleFixCloseHolding 处理 POST /api/holdings/{code}/close 请求：按指定价格清仓该股持仓。
// 定位持仓（兼容手动 _fix 与信号持仓），调用 LogExit 记录真实盈亏并标记已平仓；
// 返回盈亏金额（(清仓价-成本)×数量）与盈亏比例，供前端展示。
func (s *Server) handleFixCloseHolding(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req closeHoldingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 {
		writeError(w, 400, "code and positive close price required")
		return
	}
	var target report.ExecLog
	for _, l := range s.rpt.HeldPositionsFor(requestUserID(r)) {
		if l.Code == code {
			target = l
			break
		}
	}
	if target.SignalID == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	qty := target.Quantity
	if qty <= 0 {
		qty = 1
	}
	amount := (req.Price - target.EntryPrice) * qty
	pct := 0.0
	if target.EntryPrice > 0 {
		pct = (req.Price - target.EntryPrice) / target.EntryPrice * 100
	}
	s.rpt.LogExit(target.SignalID, req.Price, "手动清仓")
	log.Printf("[server] 清仓 %s 价%.3f 量%.0f 成本%.3f 盈亏¥%.2f(%.2f%%)", code, req.Price, qty, target.EntryPrice, amount, pct)
	writeJSON(w, 200, map[string]interface{}{
		"status":        "ok",
		"code":          code,
		"name":          target.Name,
		"quantity":      qty,
		"cost_price":    r2(target.EntryPrice),
		"close_price":   r2(req.Price),
		"profit_pct":    r2(pct),
		"profit_amount": r2(amount),
	})
}

// thsTopFallbackBoards 返回同花顺首屏 top 板块列表（带 60s 缓存），
// 兜底板块每分钟轮动一次（前端 3s 轮询 /api/sector/hot 时不再逐次请求同花顺）。
func (s *Server) thsTopFallbackBoards() []data.SectorInfo {
	s.thsMu.Lock()
	defer s.thsMu.Unlock()
	if s.ths == nil {
		return nil
	}
	// 缓存命中（60s 内）：直接复用，避免高频刷新同花顺页面
	if len(s.thsBoards) > 0 && time.Since(s.thsBoardsAt) < time.Minute {
		out := make([]data.SectorInfo, len(s.thsBoards))
		copy(out, s.thsBoards)
		return out
	}
	list, err := s.ths.GetTopBoards()
	if err != nil {
		log.Printf("[server] 同花顺 top板块获取失败: %v", err)
		return nil
	}
	s.thsBoards = list
	s.thsBoardsAt = time.Now()
	out := make([]data.SectorInfo, len(list))
	copy(out, list)
	return out
}

// handleFixSectorHot 处理 GET /api/sector/hot 请求，返回热门板块列表。
// 数据出口：同花顺首屏 top-20 板块表（一级行业+概念），含同花顺涨跌幅/主力净流入。
// 优先展示 LLM 归因出的热点板块（仅保留能匹配到同花顺 top-20 的板块）；
// 当 LLM 未筛选出任何板块时，用同花顺板块行情表（行业+概念）兜底，取涨幅前十，
// 每分钟刷新一次实现板块轮动。
// normalizeTitle 归一标题：去空白、去标点、转小写，用于模糊匹配溯源原文。
// English: normalize a title (strip spaces/punctuation, lowercase) for fuzzy news matching.
func normalizeTitle(s string) string {
	repl := strings.NewReplacer(" ", "", "　", "", "，", "", "。", "", "、", "", "：", "",
		"·", "", "-", "", "—", "", "（", "", "）", "", "(", "", ")", "", "\"", "", "'", "")
	return strings.ToLower(repl.Replace(s))
}

// resolveSectorNewsItems 把板块的 LLM 改写新闻标题(news_titles) 反查回真实新闻事件，
// 直接把带正文的 news_items 透传给前端溯源弹窗，避免前端二次按标题精确匹配失败而显示空白。
// English: resolve a sector's LLM-rewritten news titles back to the real news events and embed
// the articles (with content) so the trace-to-source dialog never shows blank due to title mismatch.
func resolveSectorNewsItems(s *Server, userID string, dash *display.DashboardData, newsTitles []string) []map[string]interface{} {
	if len(newsTitles) == 0 {
		return []map[string]interface{}{}
	}
	events := make([]newsagent.NewsEvent, 0)
	if dash != nil {
		events = append(events, dash.NewsEvents...)
	}
	if c := s.ctrlFor(userID); c != nil {
		events = append(events, c.GetAllNewsEvents()...)
	}
	// 建立归一标题索引（含子串匹配），用于把改写标题映射到真实事件
	byNorm := make(map[string][]newsagent.NewsEvent, len(events))
	for _, e := range events {
		if e.Title == "" {
			continue
		}
		n := normalizeTitle(e.Title)
		byNorm[n] = append(byNorm[n], e)
	}
	seen := map[string]bool{}
	items := make([]map[string]interface{}, 0, len(newsTitles))
	for _, t := range newsTitles {
		if t == "" {
			continue
		}
		nt := normalizeTitle(t)
		var best *newsagent.NewsEvent
		// 1) 精确归一匹配；2) 子串包含匹配（改写标题与被改写标题互相包含）
		if list, ok := byNorm[nt]; ok {
			best = pickBestEvent(list)
		}
		if best == nil {
			for n, list := range byNorm {
				if strings.Contains(n, nt) || strings.Contains(nt, n) {
					if b := pickBestEvent(list); b != nil {
						best = b
						break
					}
				}
			}
		}
		if best == nil {
			// 即便正文缺失也保留改写标题，保证溯源弹窗至少展示 LLM 引用的标题而非空白
			items = append(items, map[string]interface{}{
				"title": t, "content": "", "source": "llm", "sectors": []string{}, "direction": "",
			})
			continue
		}
		if seen[best.Title] {
			continue
		}
		seen[best.Title] = true
		items = append(items, map[string]interface{}{
			"title":     best.Title,
			"content":   best.Content,
			"source":    best.Source,
			"sectors":   best.Sectors,
			"direction": best.Direction,
		})
	}
	return items
}

// pickBestEvent 从同标题候选中选正文最长的一条（优先有正文的可读溯源）。
// English: pick the candidate with the longest content (prefer readable articles).
func pickBestEvent(list []newsagent.NewsEvent) *newsagent.NewsEvent {
	if len(list) == 0 {
		return nil
	}
	best := &list[0]
	for i := 1; i < len(list); i++ {
		if len(list[i].Content) > len(best.Content) {
			best = &list[i]
		}
	}
	return best
}

// handleFixSectorHot 处理 GET /api/sector/hot：返回热门板块列表。
// 以同花顺板块行情表（首屏 top-20，按涨跌幅排序）为主，按名称精确匹配东财板块，
// 补涨停家数/成交额等字段；无实时数据时回退最近快照。
// English: handles GET /api/sector/hot — returns the hot-sector list built from the THS board
// quote table (top-20 by change%) matched to EastMoney boards for limit-up count/amount; falls
// back to the last snapshot when no live data is available.
func (s *Server) handleFixSectorHot(w http.ResponseWriter, r *http.Request) {
	dash := s.dashFor(requestUserID(r))
	// 同花顺板块行情表（首屏 top-20，按涨跌幅排序），按名称精确匹配
	sectorMap := map[string]data.SectorInfo{}
	thsBoards := s.thsTopFallbackBoards()
	for _, si := range thsBoards {
		sectorMap[si.Name] = si
	}
	out := make([]map[string]interface{}, 0)
	if dash != nil {
		for _, sec := range dash.HotSectors {
			si, ok := sectorMap[sec.Name]
			if !ok {
				continue
			}
			newsTitles := sec.NewsTitles
			if newsTitles == nil {
				newsTitles = []string{}
			}
			// 数据来源标识：本记录来自 LLM 归因（能从新闻中归因于该板块）
			source := "llm"
			out = append(out, map[string]interface{}{
				"name":          sec.Name,
				"code":          si.Code,
				"score":         r0(sec.Score),
				"change_pct":    r2(si.ChangePct),
				"d1":            0,
				"reason":        sec.Reason,
				"reason_detail": sec.Reason,
				"direction":     sec.Direction,
				"limitup_cnt":   si.LimitupCnt,
				"net_inflow":    r2(si.NetInflow),
				"news_titles":   newsTitles,
				// news_items：直接携带可溯源的正文（§热点板块溯源原文修复），前端优先展示
				"news_items": resolveSectorNewsItems(s, requestUserID(r), dash, newsTitles),
				// source 透传给前端弹窗，用于展示「信息来源/归因来源」标识
				"source": source,
			})
		}
	}
	// LLM 未筛选出热点板块（或匹配不到同花顺 top-20）：拿同花顺板块+概念兜底
	if len(out) == 0 {
		// 按涨跌幅从高到低取前十，实现轮动
		top := append([]data.SectorInfo(nil), thsBoards...)
		sort.SliceStable(top, func(i, j int) bool { return top[i].ChangePct > top[j].ChangePct })
		if len(top) > 10 {
			top = top[:10]
		}
		for _, si := range top {
			out = append(out, map[string]interface{}{
				"name":          si.Name,
				"code":          si.Code,
				"score":         0,
				"change_pct":    r2(si.ChangePct),
				"d1":            0,
				"reason":        "",
				"reason_detail": "同花顺板块兜底（LLM 本轮未归因出热点板块）",
				"direction":     "中性",
				"limitup_cnt":   si.LimitupCnt,
				"net_inflow":    r2(si.NetInflow),
				"news_titles":   []string{},
				"news_items":    []map[string]interface{}{},
				// source 透传给前端弹窗，用于展示「信息来源/归因来源」标识
				"source": "ths",
			})
		}
	}
	writeJSON(w, 200, out)
}

// quote 统一行情入口：优先读 fetcher 5s 快照（新浪批量，一次全池），
// 缺失时走 DataCoordinator 新浪→同花顺→东财 三级降级链。
// 所有展示价格的 handler 一律调用本函数，保证跨页同一时刻价格一致。
func (s *Server) quote(code string) (*data.StockInfo, error) {
	// §SUBSCRIPTION-A（owner 裁决 13）快照优先：开关开着时改走 HubQuote —— 它按**这一只票**的
	// 时刻判新鲜（混源时整份快照时间是错的），并且返回深拷贝：本函数的调用方（自选补价、
	// 展示装配）常就地改字段，直接交出快照里的共享指针等于让读路径写坏采集器自己的账。
	// 缺省关＝下面的旧路径逐字节不变（每问一次仍打一次外部源）。
	if s.fetcher != nil {
		if si, ok := s.fetcher.HubQuote(code, 0); ok {
			return si, nil
		}
	}
	if s.fetcher != nil {
		if snap := s.fetcher.Snapshot(); snap != nil {
			if si, ok := snap.Stocks[code]; ok && si != nil && si.Price > 0 {
				return si, nil
			}
		}
	}
	if s.dc != nil {
		return s.dc.GetQuote(code)
	}
	// market 未注入（如最小化测试构造/依赖缺失）时返回错误而非 nil receiver panic——
	// 此前 GetRealtimeQuote 内访问 m.quoteMu 直接 SIGSEGV，整个请求链崩溃。
	if s.market != nil {
		return s.market.GetRealtimeQuote(code)
	}
	return nil, fmt.Errorf("market quote unavailable")
}

// quoteSnapshot 只读行情入口：仅从 fetcher 5s 快照取价，缺失不回落真打上游。
// 供高频展示接口（/api/signals、/api/snapshot、/api/snapshot/hot 等）使用，
// 避免前端轮询每次逐票打行情接口造成数据源洪峰（同一份后端结果跨设备一致）。
// （English: read-only quote from the fetcher 5s snapshot; does NOT fall back to live upstream
// calls. Used by high-frequency display endpoints so frontend polling never thunders the data
// sources, keeping results consistent across devices.）
func (s *Server) quoteSnapshot(code string) *data.StockInfo {
	if s.fetcher == nil {
		return nil // 未接入采集器
	}
	snap := s.fetcher.Snapshot()
	if snap == nil {
		return nil
	}
	si, ok := snap.Stocks[code]
	if !ok || si == nil || si.Price <= 0 {
		return nil // 快照中缺失或价格无效
	}
	return si
}

// quoteDisplay 展示行情入口：优先读 fetcher 5s 快照（批量、跨页一致），
// 快照缺失（信号/热门个股刚出现尚未入池）时回落到实时行情（s.quote），
// 保证 /api/snapshot、/api/watchlist 等展示接口的现价/涨跌幅始终真实，而非 0.00%/陈旧价。
//
// ⚠ 回落**不是**廉价的：dc.GetQuote 是逐票四级降级链，每票至少打一次上游 HTTP 请求，
// 且 DataCoordinator 这一层没有行情缓存（5s TTL 缓存在 MarketAPI 上，dc.GetQuote 不经过它）。
// 因此本方法只能用于「代码数少」的单票/小列表路径；几百条规模的批量补价必须走
// s.displayQuotes（快照优先 + 未命中合并成每分片一次批量请求 + 有界等待），
// 否则信号条数一涨就会把响应拖过前端超时——现网 2026-10-13 信号 tab「请求超时」正是这条。
// （English: display quote entry: prefers the 5s snapshot, falls back to a LIVE per-symbol
// upstream chain when the symbol is not in the snapshot. That fallback has no cache at the
// coordinator level, so it is only affordable for small code lists — bulk display must go
// through displayQuotes, which batches and bounds the wait.）
func (s *Server) quoteDisplay(code string) *data.StockInfo {
	if si := s.quoteSnapshot(code); si != nil {
		return si // 优先 5s 快照（高频端点防抖）
	}
	// 快照缺失（信号/热门股刚出现）时降级为逐票实时价——真打上游，大批量禁用（见上方 ⚠）
	si, err := s.quote(code)
	if err != nil {
		return nil
	}
	return si
}

// displayQuoteBatchWait 展示侧批量补价的最长等待时间（§SIGBATCH）。
// 快照未命中的代码合并成批量上游请求，但绝不允许把整条响应拖过前端超时：
// 前端 /api/signals 是 20s AbortController + 20s 轮询，超过本上限就直接按「行情缺失」返回。
// 缺价不会刷掉任何信号行（filterStaleSignals 对取不到行情的信号是保留的），
// 因此本上限买的是「列表永远能渲染出来」，代价只是现价/涨跌幅的新鲜度。
const displayQuoteBatchWait = 3 * time.Second

// displayQuoteStats 一次展示补价的过程读数。
// 目的：把「有没有再逐票打爆上游」变成日志里天天可比的数字，而不是等用户报故障。
// （English: the readout that makes "did we start hammering the source per symbol again"
// visible in the logs instead of only in user reports.）
type displayQuoteStats struct {
	unique    int           // 待补价的唯一代码数
	snapshot  int           // 5s 快照直接命中数（零网络）
	batched   int           // 快照未命中、合并进批量请求的代码数
	chunks    int           // 批量上游请求数＝ceil(batched/BatchQuoteChunk)；逐票时代这个数等于 unique
	hits      int           // 批量结果命中数
	soloCalls int           // 批量没覆盖、实际打出去的逐票补齐次数（上限 displayQuoteSoloMax；0＝完全没再逐票）
	soloHits  int           // 逐票补齐里真拿到可用价的数量
	elapsed   time.Duration // 批量请求实际等待时长
	dropped   bool          // 是否因超过 displayQuoteBatchWait 而放弃等待（结果晚到也不采用）
	// warmed 本轮仍缺价、被钉进 fetcher 快照池的代码数（§BUG-SIGPRICE）：下一次 5s 刷新后
	// 这些代码就能零网络命中快照。它是"这轮为什么一片「—」、下一轮会不会好"的唯一读数。
	warmed int
	err    string // 批量失败原因（空＝本轮无错）
}

// failReason 批量补价失败原因；无错时给「无」，保证日志行每次都是完整读数。
func (st displayQuoteStats) failReason() string {
	if st.err == "" {
		return "无"
	}
	return st.err
}

// displayQuoteSoloMax 批量之后「逐票补齐腿」在一次请求里最多打几次逐票上游（§SIGBATCH）。
//
// 为什么批量还不够、又为什么必须有上限（本批门禁 §2 e2e 契约腿实跑逼出来的形状）：
// dc.BatchQuotes 只覆盖同花顺这一个源，于是两类代码批量必然拿不到价——
//
//	① 没有 coordinator 的装配：internal/e2e 的 HTTP 契约用例用 server.New(...) 构造服务、
//	   不调 srv.SetCoordinator(dc)，行情全部来自注入 transport 的 MarketAPI（fixture）。
//	   改前 handleFixSignals 的逐票 quoteDisplay 会经 s.quote → market.GetRealtimeQuote 拿到价，
//	   改成只走 dc 批量后 s.dc == nil ⇒ 批量直接返回错误，于是
//	   TestHTTPSignalsChangePct 当场红（600580 现价停在触发价 30.00，而不是 fixture 的 36.86）。
//	   现网 cmd/quant/main.go 是有 SetCoordinator 的（main.go:422），但「装配缺 dc 就整片没价」
//	   这件事本身是覆盖缺口：最小装配/未来把某个面的 dc 摘掉都会静默变成全表缺价。
//	② 同花顺覆盖不到的代码（北交所自 20260828 断更、停牌、以及分片部分返回）：
//	   改前这些行能靠逐票降级链补到价，改后只能空着。
//
// 上限买的是「降级腿可以存在，但不能再长出洪峰」：本批修的就是「代码数 × 逐票上游」这个乘积
// （75→271 条 ⇒ ≈210 次/请求 ⇒ 响应顶穿前端 20s）。补齐跑在批量同一个 goroutine 里，
// 因此同样受 displayQuoteBatchWait 约束；超出上限的代码本轮不补，按缺数渲染。
// 读数里新增「逐票补齐=N」：N=0 是常态，N 顶到上限说明批量源又覆盖不住了——
// 这件事必须天天看得见，而不是等下一次用户报「价格全是空的」。
// （English: a bounded per-symbol top-up leg for codes the batch cannot cover (sources the
// coordinator does not front, and rigs/deploys without a coordinator at all — the e2e HTTP
// contract test caught the missing leg). It runs in the same goroutine as the batch, so the
// 3s bound still applies, and the readout counts the calls so a growing reliance stays visible.）
const displayQuoteSoloMax = 30

// degradeQuote 逐票补齐入口：测试缝 degradeQuoteFn 注入时优先用缝（生产恒 nil 走 quoteDisplay）。
// 与 batchQuotes 同形：判据先缝后真源，否则用例数到的「补了几次」不代表真实路径。
func (s *Server) degradeQuote(code string) *data.StockInfo {
	if s.degradeQuoteFn != nil {
		return s.degradeQuoteFn(code)
	}
	return s.quoteDisplay(code)
}

// topUpQuotes 批量补齐腿：只对「批量没返回可用价」的代码逐票补，次数上限 displayQuoteSoloMax。
// 返回值第二个元素＝真的打出去了几次逐票请求（读数用它，不用 len(结果)——补不到价也要计数）。
// （English: per-symbol top-up for the codes the batch left unpriced, hard-capped; the second
// return value is the number of upstream calls actually made, which is what the readout prints.）
func (s *Server) topUpQuotes(codes []string, got map[string]*data.StockInfo) (map[string]*data.StockInfo, int) {
	out := make(map[string]*data.StockInfo)
	calls := 0
	for _, code := range codes {
		if code == "" {
			continue
		}
		if si := got[code]; si != nil && si.Price > 0 {
			continue // 批量已覆盖：不补
		}
		if calls >= displayQuoteSoloMax {
			break // 上限之外本轮不补（缺数渲染），乘积不许再长回洪峰
		}
		calls++
		if si := s.degradeQuote(code); si != nil && si.Price > 0 {
			out[code] = si
		}
	}
	return out, calls
}

// batchQuotes 批量上游入口：测试缝 batchQuoteFn 注入时优先用缝（§SIGBATCH，生产恒 nil 走 dc）。
// 注意本函数**刻意不回落逐票链**——回落就是本批要修掉的洪峰；
// 批量没覆盖的代码由 topUpQuotes 这条**有上限**的补齐腿处理（见 displayQuoteSoloMax）。
func (s *Server) batchQuotes(codes []string) (map[string]*data.StockInfo, error) {
	if s.batchQuoteFn != nil {
		return s.batchQuoteFn(codes)
	}
	if s.dc == nil {
		// 没有 coordinator 就没有批量入口（e2e/最小装配的形状）。这里返回错误而不是静默空表：
		// 读数要能说清「批量不可用，本轮全靠逐票补齐腿」，否则下一次覆盖变化又是隐性事故。
		return nil, fmt.Errorf("数据源未注入，无批量入口（本轮由逐票补齐腿兜底）")
	}
	return s.dc.BatchQuotes(codes)
}

// batchQuoteOutcome 批量请求的返回值（结果与错误一起经带缓冲 channel 交回主腿）。
type batchQuoteOutcome struct {
	quotes map[string]*data.StockInfo
	solo   map[string]*data.StockInfo // 逐票补齐腿补到的价（§SIGBATCH，上限见 displayQuoteSoloMax）
	calls  int                        // 逐票补齐真的打出去几次（读数用，含补不到价的尝试）
	err    error
}

// displayQuotes 展示侧批量取价：先读 fetcher 5s 快照（零网络），快照未收录的代码
// 合并成「每分片一次」的批量上游请求，并在 displayQuoteBatchWait 内有界等待。
//
// 它取代的是此前 handleFixSignals 的写法——为每条信号开一个 goroutine 各调一次
// quoteDisplay，而 quoteDisplay 在快照缺失时会真打上游（dc.GetQuote 是逐票四级链，
// 这一层没有任何行情缓存）。观察件本来就**不进**快照池（只有买入信号会被 EnsureStock 钉进池），
// 于是信号条数一涨就是「每次轮询几百次上游请求」：现网 2026-10-13 实录
// 75→271 条 ⇒ 约 210 次上游调用/请求 ⇒ 响应恒 ≥ 前端 20s 上限 ⇒ 信号 tab 永远「请求超时」。
//
// 并发安全：批量请求跑在独立 goroutine，结果只经 cap=1 的 channel 交回，
// 主腿超时返回后 goroutine 既不阻塞也不写任何共享 map，故不存在返回后的写竞态。
//
// 两条腿的分工（§SIGBATCH 二批，门禁 §2 e2e 契约腿逼出来的覆盖缺口）：
// 批量只覆盖同花顺一片，剩下的代码交给 topUpQuotes 的**有上限**逐票补齐腿
// （上限 displayQuoteSoloMax＝一次请求最多 30 次逐票上游）。补齐跑在同一个 goroutine 内，
// 因此照样受 displayQuoteBatchWait 约束；读数里「逐票补齐/补齐命中」两个计数把它单独摊开，
// 批量源哪天覆盖不住了（缺 dc、北交所、分片部分返回）日志当天就能看见，不用等用户报「价格全空」。
// （English: displayQuotes = snapshot first, then ONE batched upstream call per chunk for the
// symbols the snapshot does not carry, awaited under a bounded timeout, plus a *capped* per-symbol
// top-up leg for codes the batch itself cannot cover. The goroutine hands its result back over a
// cap-1 channel, so a timed-out handler never sees a late shared write.）
func (s *Server) displayQuotes(codes []string) (map[string]*data.StockInfo, displayQuoteStats) {
	quotes := make(map[string]*data.StockInfo, len(codes))
	st := displayQuoteStats{}
	misses := make([]string, 0, len(codes))
	seen := make(map[string]bool, len(codes))
	for _, code := range codes {
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		st.unique++
		if si := s.quoteSnapshot(code); si != nil {
			quotes[code] = si // 快照命中：零网络，跨设备一致
			st.snapshot++
			continue
		}
		misses = append(misses, code)
	}
	st.batched = len(misses)
	if len(misses) == 0 {
		return quotes, st
	}
	st.chunks = (len(misses) + data.BatchQuoteChunk - 1) / data.BatchQuoteChunk
	done := make(chan batchQuoteOutcome, 1)
	start := time.Now()
	go func() {
		q, err := s.batchQuotes(misses)
		// 逐票补齐腿（§SIGBATCH）：只补批量没返回可用价的代码，次数上限 displayQuoteSoloMax。
		// 必须跑在这同一个 goroutine 里——它在主腿的 select 之外，放进主腿就等于把
		// 「最多 30 次逐票上游」的耗时算进响应时间，3s 有界等待就白设计了。
		solo, calls := s.topUpQuotes(misses, q)
		done <- batchQuoteOutcome{quotes: q, solo: solo, calls: calls, err: err}
	}()
	timer := time.NewTimer(displayQuoteBatchWait)
	defer timer.Stop()
	select {
	case res := <-done:
		st.elapsed = time.Since(start)
		st.soloCalls = res.calls
		if res.err != nil {
			st.err = res.err.Error()
		}
		for _, code := range misses {
			if si := res.quotes[code]; si != nil && si.Price > 0 {
				quotes[code] = si
				st.hits++
				continue
			}
			// 批量没覆盖的，才看补齐腿的结果（两条腿分开计数，读数才分得清是谁补的）。
			if si := res.solo[code]; si != nil && si.Price > 0 {
				quotes[code] = si
				st.soloHits++
			}
		}
	case <-timer.C:
		// 放弃等待：不采用晚到结果，缺价行照常返回（现价留空由前端按缺数渲染）。
		st.elapsed = time.Since(start)
		st.dropped = true
		st.err = fmt.Sprintf("批量补价超过 %s，本轮放弃等待（列表照常返回，现价按缺数渲染）", displayQuoteBatchWait)
	}
	// §BUG-SIGPRICE（2026-10-27）：快照池里**只有买入信号**会被钉进去（见下方注释），
	// 于是"观察/静默"信号的现价只能靠每轮批量补价——现网 205 个代码里快照只有 28 个、
	// 批量 177 个一次请求超过 3s 被放弃，页面上就是一大片「—」。
	// 处置：把本轮仍缺价的代码钉进 fetcher 快照池（EnsureStock，零额外请求），
	// 下一次 5s 刷新它们就进快照，后续轮询直接命中。这是"让池子覆盖被展示的东西"，
	// 而不是"每次轮询都重打一次 177 只的批量"。
	for _, code := range misses {
		if si := quotes[code]; si != nil && si.Price > 0 {
			continue
		}
		if s.fetcher != nil {
			// 只登记不取价（TrackStock）：EnsureStock 会立刻逐票打上游，上百个代码就是一次轰炸。
			s.fetcher.TrackStock(code)
			st.warmed++
		}
	}
	return quotes, st
}

// logDisplayQuotes 把一次展示补价的过程读数按**同一条格式**写上日志（§SIGBATCH 的可见性腿）。
// 五个补价面共用它：/api/signals、/api/snapshot/hot、/api/snapshot、/api/evaluations、/api/watchlist。
// 为什么不各写一份 log.Printf：复制五份之后任何人调整一次口径（比如把「批量请求」改名）
// 就会让另外四份的读数再也无法横向对比，而这场事故的本体正是「上游被打爆而日志里看不出来」——
// 读数一旦分家，下次涨回来时又是靠用户报故障才发现。
// （English: one shared readout line for all five display-side quote surfaces, so the
// per-request upstream call count stays comparable day over day; divergent copies are how
// this incident stayed invisible.）
func (s *Server) logDisplayQuotes(endpoint string, st displayQuoteStats) {
	log.Printf("[server] %s 现价补齐 唯一代码=%d 快照命中=%d 批量代码=%d 批量请求=%d 批量命中=%d 逐票补齐=%d 补齐命中=%d 池预热=%d 等待=%dms 放弃等待=%v 原因=%s",
		endpoint, st.unique, st.snapshot, st.batched, st.chunks, st.hits, st.soloCalls, st.soloHits, st.warmed, st.elapsed.Milliseconds(), st.dropped, st.failReason())
}

// handleFixSnapshot 处理 GET /api/snapshot 请求，返回指定个股或全部自选股的实时快照数据。
// 支持 ?codes=600519,000001 参数指定代码列表，不传则返回自选股列表中的所有个股。
func (s *Server) handleFixSnapshot(w http.ResponseWriter, r *http.Request) {
	codes := r.URL.Query().Get("codes")
	var stockList []string
	if codes != "" {
		stockList = strings.Split(codes, ",")
	} else {
		stockList = s.watchlist.List(requestUserID(r))
	}
	// §SIGBATCH 与 /api/signals 同形缺陷：Watchlist 页一轮刷新会并发拨
	// /api/snapshot + /api/watchlist + /api/evaluations 三个接口，改前每个都是
	// 「逐个代码 quoteDisplay」，快照未命中即真打上游 ⇒ 一轮页面刷新＝自选股数×3 次上游请求。
	// 这里同样换成「快照优先 + 每分片一次批量 + 3s 有界等待」。
	// 取不到价的代码沿用改前语义跳过：本端点的行内容就是行情本身，没有行情就没有这一行
	// （页面按自选列表渲染，缺价在页面上表现为该行现价空，不是整页失败）。
	quotes, qst := s.displayQuotes(stockList)
	s.logDisplayQuotes("/api/snapshot", qst)
	out := make([]map[string]interface{}, 0)
	for _, code := range stockList {
		info := quotes[code]
		if info == nil {
			continue
		}
		chg := info.ChangePct
		out = append(out, map[string]interface{}{
			"code":       info.Code,
			"name":       info.Name,
			"price":      r2(info.Price),
			"change_pct": r2(chg),
			"sector":     info.Sector,
		})
	}
	if len(out) == 0 {
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	writeJSON(w, 200, out)
}

// quoteSource §C7 把「行情 + 触发价」折叠成前端可判的来源契约。
// live=有效实时价；trigger=只有信号触发价（不是现价）；none=两者都没有。
// English: §C7 folds (quote, trigger price) into the four-state contract the UI renders by.
func quoteSource(info *data.StockInfo, trigger float64) (price, chg float64, kind string, quoteOK, changeOK bool) {
	if info != nil && info.Price > 0 {
		return info.Price, info.ChangePct, "live", true, true
	}
	if trigger > 0 {
		return trigger, 0, "trigger", false, false
	}
	return 0, 0, "none", false, false
}

// handleFixHotSnapshot 处理 GET /api/snapshot/hot 请求，返回当前有信号的个股实时快照。
// 从 FinalSignals 中提取个股信息并拉取实时行情，去重后返回。
func (s *Server) handleFixHotSnapshot(w http.ResponseWriter, r *http.Request) {
	dash := s.dashFor(requestUserID(r))
	if dash == nil {
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	// §SIGBATCH 与 /api/signals 同源：本页由 Dashboard 60s 轮询，同样覆盖全部信号代码，
	// 必须走「快照优先 + 批量补价」，不能再逐票真打上游。
	codes := make([]string, 0, len(dash.FinalSignals))
	for _, sig := range dash.FinalSignals {
		codes = append(codes, sig.Code)
	}
	quotes, qst := s.displayQuotes(codes)
	s.logDisplayQuotes("/api/snapshot/hot", qst)
	out := make([]map[string]interface{}, 0)
	seen := map[string]bool{}
	for _, sig := range dash.FinalSignals {
		if seen[sig.Code] {
			continue
		}
		seen[sig.Code] = true
		info := quotes[sig.Code]
		// §C7（2026-10-22）：价格来源契约。取不到行情时不再把触发价冒充现价、也不再把
		// 缺失涨跌幅折成 0；前端按 price_kind 渲染。
		// English: §C7 price-source contract — a missing quote must not masquerade as a live price
		// or a flat 0%; the frontend renders by price_kind.
		price, chg, kind, quoteOK, changeOK := quoteSource(info, sig.Price)
		out = append(out, map[string]interface{}{
			"code":          sig.Code,
			"name":          sig.Name,
			"price":         r2(price),
			"change_pct":    r2(chg),
			"price_kind":    kind,
			"quote_ok":      quoteOK,
			"change_ok":     changeOK,
			"sector":        sig.Sector,
			"sector_reason": sig.Reason,
			"reason":        sig.Reason,
		})
	}
	writeJSON(w, 200, out)
}

// handleFixEvaluations 处理 GET /api/evaluations 请求，返回自选股的多维度评分评估数据。
// 包含 N-score、Dragon-score、DB-score、DR-score、M-score 五种评分及对应的通过阈值判断。
// 数据来源为 8a/8b 持续打分（dash.Scores），无打分记录时按 0 处理。
func (s *Server) handleFixEvaluations(w http.ResponseWriter, r *http.Request) {
	dash := s.dashFor(requestUserID(r))
	codes := s.watchlist.List(requestUserID(r))
	seen := map[string]bool{}
	out := make([]map[string]interface{}, 0)
	var scores map[string]combat_agent.StockScores
	if dash != nil {
		scores = dash.Scores
	}
	// §SIGBATCH 评分行的现价补齐同样走批量通道（改前逐票 quoteDisplay，与 /api/snapshot
	// 在同一轮前端刷新里并发）。这里必须**保留**取不到价的行：本端点的行内容是战法评分
	// （来自 8a/8b 持续打分），现价只是附挂字段，缺价不该把一只票从评分表里抹掉。
	quotes, qst := s.displayQuotes(codes)
	s.logDisplayQuotes("/api/evaluations", qst)
	for _, code := range codes {
		if seen[code] {
			continue
		}
		seen[code] = true
		nScore := 0.0
		dragonScore := 0.0
		dbScore := 0.0
		drScore := 0.0
		mScore := 0.0
		sigActive := false
		if sc, ok := scores[code]; ok {
			nScore = sc.NScore
			dragonScore = sc.DragonScore
			dbScore = sc.DoubleBumpScore
			drScore = sc.DragonReturnScore
			mScore = sc.MomentumScore
			sigActive = sc.SignalActive
		}
		info := quotes[code]
		name := code
		if info != nil && info.Name != "" {
			name = info.Name
		}
		// §C7：评分行没有触发价语义，取不到行情就是 none（行保留，数值可为 0）。
		price, chg, kind, quoteOK, changeOK := quoteSource(info, 0)
		out = append(out, map[string]interface{}{
			"code":          code,
			"name":          name,
			"price":         r2(price),
			"change_pct":    r2(chg),
			"price_kind":    kind,
			"quote_ok":      quoteOK,
			"change_ok":     changeOK,
			"n_score":       r0(nScore),
			"n_pass":        nScore >= 60,
			"dragon_score":  r0(dragonScore),
			"dragon_pass":   dragonScore >= 70,
			"db_score":      r0(dbScore),
			"db_pass":       dbScore >= 70,
			"dr_score":      r0(drScore),
			"dr_pass":       drScore >= 60,
			"m_score":       r0(mScore),
			"m_pass":        mScore >= 50,
			"signal_active": sigActive,
		})
	}
	if len(out) == 0 {
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	writeJSON(w, 200, out)
}

// handleFixIPOCalendar 处理 GET /api/ipo/calendar 请求，返回新股发行/上市日历数据。
// 数据来源：东方财富 IPO 日历接口（按天缓存，每天首次请求才远程拉取）。
func (s *Server) handleFixIPOCalendar(w http.ResponseWriter, r *http.Request) {
	list, err := s.ipoCalendar(time.Now())
	if err != nil {
		// 拉取失败返回空列表（前端显示空日历而非报错）。
		log.Printf("[ipo] 获取失败: %v", err)
		writeJSON(w, 200, []map[string]interface{}{})
		return
	}
	// 组装 IPO 日历条目（代码/名称/上市日/发行价/状态）。
	out := make([]map[string]interface{}, 0, len(list))
	for _, item := range list {
		out = append(out, map[string]interface{}{
			"code":         item.Code,
			"name":         item.Name,
			"listing_date": item.ListingDate,
			"ipo_date":     item.IPODate,
			"issue_price":  item.IssuePrice,
			"list_status":  item.ListStatus,
		})
	}
	writeJSON(w, 200, out)
}

// handleFixStockLookup 处理 GET /api/stock/lookup 请求，根据股票代码查询实时行情。
// 参数：?code=600519，返回代码、名称、最新价，以及涨跌幅与昨收。
//
// §P3-FE（FIX_PLAN_20261006 波 6 / 断言 P4-P5）补 change_pct + prev_close 两键的成因：
// 全局个股抽屉（web/src/components/StockDetailDrawer.jsx）每 5s 走本端点刷**现价**，
// 但**涨幅**一直用打开抽屉那一刻由宿主表格传入的 props 冻结值——于是抽屉能出现
// 「价格已经动了、涨幅还是开抽屉那一刻的数」这种自相矛盾读数，用户照涨幅做决策读到的是旧账。
// 前端当时没有可用字段可取，只能冻结；本轮把后端已有的 data.StockInfo.ChangePct/PrevClose
// （types.go:14-28，快照链早已填充）透出来，涨幅才谈得上同源。
// 两键的口径约定与全仓一致：change_pct 单位是百分数（1.23＝+1.23%，不是 0.0123），
// prev_close>0 才可信（types.go:22-25 的消费方规则），取不到行情时如实回 price=0 而非猜一个数。
//
// English: /api/stock/lookup now also carries change_pct and prev_close so the global
// stock-detail drawer can refresh the change percentage from the same 5s source as the price,
// instead of pinning the value captured when the drawer was opened.
func (s *Server) handleFixStockLookup(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		writeError(w, 400, "code required")
		return
	}
	info, err := s.quote(code)
	if err != nil {
		// 取不到行情：现价/涨幅/昨收一律回 0（前端以 price>0 作「有没有数」的判据，不许猜）
		writeJSON(w, 200, map[string]interface{}{"code": code, "name": "", "price": 0, "change_pct": 0, "prev_close": 0})
		return
	}
	// prev_close 兼容未改造的数据源装配点：PrevClose 缺失时回退旧 Close 字段（types.go:21-25 同规则）
	prev := info.PrevClose
	if prev <= 0 {
		prev = info.Close
	}
	writeJSON(w, 200, map[string]interface{}{
		"code":       info.Code,
		"name":       info.Name,
		"price":      r2(info.Price),
		"change_pct": r2(info.ChangePct),
		"prev_close": r2(prev),
	})
}

// handleFixStockNames 处理 GET /api/stock/names 请求：按 ?codes=a,b,c 批量返回代码→股票名。
//
// §0929FILL-NAME（FIX_PLAN_20260929 ⑦）：这是给「交易流水」页补的**只读旁证**通道。
// 实盘成交簿 fills 没有 name 列（见 internal/store/stock_names.go 文件头的完整交代），
// 本端点从本地 stocks 表（tushare stock_basic 落库）查名字，零网络、零迁移、零账本改动。
// 三条刻意的设计：
//
//	① 只走研究/实盘库的 stocks 表，绝不为了补名字去打行情上游——
//	   为 100 行展示数据制造 100 次外呼，正是本仓反复出事的「旁证拖垮主链路」形态；
//	② 查不到的代码**不出现在返回 map 里**（前端据此显示「—」），不给空串、不猜；
//	③ 查询失败如实 500 并落日志，不返回 200+空 map 把降级粉饰成「这个市场没有名字」。
//
// 名称在本系统全程只是展示旁证：不参与幂等锚（(order_id,traded_at,price,qty)+trade_id）、
// 不参与账目计算、不参与勘误定位——锚点里出现 name 会被 store 侧负锁钉红。
//
// English: read-only code→name side-evidence for the fills table, served from the local
// stocks table (no upstream quote calls). Unknown codes are simply absent from the map so the
// UI can render an honest "—"; a query failure is reported as 500 instead of a 200 with an
// empty map. Names never take part in the idempotency anchor or any accounting computation.
func (s *Server) handleFixStockNames(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("codes"))
	// 空参数＝合法的空集合（首屏没有成交行时前端就不会发请求，走到这里说明是显式问询）。
	names := map[string]string{}
	if raw == "" {
		writeJSON(w, 200, map[string]interface{}{"names": names})
		return
	}
	parts := strings.Split(raw, ",")
	if len(parts) > store.MaxStockNamesPerQuery {
		writeError(w, 400, "codes 数量超限（单次最多 "+strconv.Itoa(store.MaxStockNamesPerQuery)+" 个）")
		return
	}
	// 取库优先级：研究库 trading.db（stocks 由 dataload 灌）→ 实盘库 live.db（§OPT-3 拆分后
	// 旧部署仍可能把 stocks 留在单库）。两处都没有即如实返回空集合。
	db := s.researchDB
	if db == nil {
		db = s.liveDB
	}
	if db == nil {
		log.Printf("[server] /api/stock/names 无可用数据库，名称旁证降级为空集合")
		writeJSON(w, 200, map[string]interface{}{"names": names})
		return
	}
	got, err := db.StockNamesByCodes(parts)
	if err != nil {
		log.Printf("[server] /api/stock/names 查询失败: %v", err)
		writeError(w, 500, "股票名查询失败")
		return
	}
	for k, v := range got {
		names[k] = v
	}
	writeJSON(w, 200, map[string]interface{}{"names": names})
}

// handleFixDepth 处理 GET /api/depth/{code} 请求，返回个股盘口快照与派生因子。
// 免费数据源返回五档（Bids/Asks 按十档预分配，6~10 档为零值）；
// 战法可读 factors 字段（买卖压力、委比、封单量、价差、报价覆盖范围）。
func (s *Server) handleFixDepth(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code == "" {
		writeError(w, 400, "code required")
		return
	}
	ob, err := s.market.GetOrderBook(code)
	if err != nil {
		// §N-12e：原始错误只进日志，对客只给固定中文——不把内部实现细节端到屏幕上
		log.Printf("[server] /api/depth/%s 获取失败: %v", code, err)
		writeError(w, 502, "盘口数据暂时不可用，请稍后重试")
		return
	}
	levels := data.DepthLevels
	writeJSON(w, 200, map[string]interface{}{
		"code":       ob.Code,
		"name":       ob.Name,
		"price":      ob.Price,
		"prev_close": ob.PrevClose,
		"time":       ob.Time,
		"source":     ob.Source,
		"bids":       ob.Bids,
		"asks":       ob.Asks,
		"levels":     levels,
		"factors":    ob.Factors(5),
	})
}

// 兼容三种来源格式：已格式化的日期字符串（原样或截断）、epoch 秒（数字或纯数字字符串）、
// 以及纯日期 "YYYY-MM-DD"。防止任何源的 epoch 秒时间直接透传给前端展示成乱码。
// normalizeNewsTime coerces a news timestamp into "YYYY-MM-DD HH:MM". It accepts formatted
// date strings (passed through/truncated), epoch seconds (numeric or numeric-string), and
// bare dates, so raw epoch seconds can never leak to the frontend as garbage.
func normalizeNewsTime(datetime interface{}) string {
	switch v := datetime.(type) {
	case nil:
		return ""
	case float64:
		return newsTimeFromEpoch(int64(v))
	case int64:
		return newsTimeFromEpoch(v)
	case int:
		return newsTimeFromEpoch(int64(v))
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return ""
		}
		if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
			return newsTimeFromEpoch(sec)
		}
		// 已格式化：优先取 "MM-DD HH:MM"（长度足够时截掉秒）
		if len(s) >= 16 {
			return s[:16]
		}
		return s
	default:
		return fmt.Sprint(v)
	}
}

// newsTimeFromEpoch 将 epoch 秒转为 "YYYY-MM-DD HH:MM"。
// 非法/越界值返回空串，避免 0001-01-01 之类的脏数据展示。
func newsTimeFromEpoch(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

// handleFixNews 处理 GET /api/news 请求，返回热点资讯（混合数据源，独立于 LLM Stage）。
// 数据来源（按序混合去重）：
//  1. 原始新闻流：同花顺快讯（主源）+ 新浪财经（兜底），"有啥刷啥"不依赖 LLM；
//  2. 已打标事件：引擎持久化的新闻事件（聚合器展示缓存，跨轮次累计）；
//  3. 宏观日历事件：自动生成，影响级别高/中/低，仅显示近 14 天内。
//
// 原始新闻（未打标）以 source 区分展示，已打标事件带 direction/sectors/stocks 等标签。
// newsTTL 资讯接口 TTL 缓存时长：30 秒。
// 资讯页 3s 轮询时命中缓存，避免每次请求直接打同花顺/新浪新闻源造成数据源洪峰。
// （English: news endpoint TTL cache duration, 30s. The hotspot page polls every 3s; the cache
// absorbs the bursts so the news sources are not hit on every request.）
const newsTTL = 30 * time.Second

// handleFixNews 处理 GET /api/news：聚合多来源资讯列表，30s TTL 缓存吸收前端 3s 轮询洪峰；
// ?all=true 返回全量合并视图（缓存键含 userID，防止跨账号响应串号）。
func (s *Server) handleFixNews(w http.ResponseWriter, r *http.Request) {
	all := r.URL.Query().Get("all") == "true"
	// §GAP2-W2 缓存键加入 userID（I-7 根修）：旧键只有 "all"/""，30s 内 B 会拿到
	// 以 A 引擎状态生成的合并视图（跨账号响应串号）。
	cacheKey := "all|" + requestUserID(r)
	if !all {
		cacheKey = "|" + requestUserID(r)
	}

	// TTL 缓存：30s 内命中直接返回上次 JSON 响应（原始新闻流 + 事件合并结果均被缓存）
	// English: within the 30s TTL serve the cached JSON; otherwise recompute below.
	s.newsMu.Lock()
	if s.newsCache != nil && time.Since(s.newsCacheAt) < newsTTL {
		if body, ok := s.newsCache[cacheKey]; ok {
			s.newsMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Write(body)
			return
		}
	}
	s.newsMu.Unlock()

	// 1. 原始新闻流：同花顺快讯(主) → 新浪(兜底)，标题截断去重合并
	rawNews := make([]data.NewsItem, 0, 60)
	rawSeen := make(map[string]bool)
	addRaw := func(items []data.NewsItem, err error) {
		if err != nil {
			return
		}
		for _, n := range items {
			if n.Title == "" {
				continue
			}
			key := truncateTitle(n.Title, 60)
			if rawSeen[key] {
				continue
			}
			rawSeen[key] = true
			rawNews = append(rawNews, n)
		}
	}
	addRaw(s.market.GetTonghuashunNews(40))
	addRaw(s.market.GetSinaNews(40))

	// 2. 已打标事件：all=true 读取持久化全量已打标新闻（含中性/一般，跨轮次累计）
	var events []newsagent.NewsEvent
	if c := s.ctrlFor(requestUserID(r)); all && c != nil {
		events = c.GetAllNewsEvents()
	}
	// 再补充看板内存中的本轮事件（去重标题），保证实时事件不遗漏
	seen := make(map[string]bool)
	for _, e := range events {
		seen[e.Title] = true
	}
	if cur := s.dashFor(requestUserID(r)); cur != nil {
		for _, e := range cur.NewsEvents {
			if !seen[e.Title] {
				events = append(events, e)
				seen[e.Title] = true
			}
		}
	}

	// 3. 合并输出：先已打标事件（带标签），再补原始新闻（仅标题/来源/时间）
	// 已打标事件的标题优先于原始流同名标题（原始流中已被 LLM 打标的去重掉）
	tagged := make(map[string]bool)
	out := make([]map[string]interface{}, 0, len(events)+len(rawNews))
	for _, e := range events {
		item := map[string]interface{}{
			"id":           e.Title,
			"title":        e.Title,
			"content":      e.Content,
			"datetime":     normalizeNewsTime(e.Datetime),
			"source":       e.Source,
			"direction":    e.Direction,
			"sentiment":    e.Direction,
			"impact_level": normImpactLevel(e.ImpactLevel),
			"sectors":      e.Sectors,
			"stocks":       e.CleanedStocks,
			"score":        e.Score,
			"tagged":       true,
		}
		out = append(out, item)
		// 记录已打标新闻标题（截断至 60 字），后续原始新闻展示时跳过重复项。
		tagged[truncateTitle(e.Title, 60)] = true
	}
	for _, n := range rawNews {
		if tagged[truncateTitle(n.Title, 60)] {
			continue // 已被 LLM 打标，不重复展示原始版
		}
		out = append(out, map[string]interface{}{
			"id":           n.Title,
			"title":        n.Title,
			"content":      n.Content,
			"datetime":     normalizeNewsTime(n.Datetime),
			"source":       n.Source,
			"direction":    "",
			"sentiment":    "",
			"impact_level": "",
			"sectors":      []string{},
			"stocks":       []string{},
			"score":        0,
			"tagged":       false,
		})
	}

	// 追加宏观日历事件（按天缓存）
	now := time.Now()
	macroEvents := s.macroEvents(now)
	for _, me := range macroEvents {
		// 仅展示近 14 天内的事件（已开始超过 1 天的直接丢弃）
		daysLeft := int(me.Date.Sub(now).Hours() / 24)
		if daysLeft < -1 || daysLeft > 14 {
			continue
		}
		// 影响级别转中文标签：high→高 / medium→中 / 其余→低
		label := "低"
		if me.Impact == "high" {
			label = "高"
		} else if me.Impact == "medium" {
			label = "中"
		}
		// 剩余天数文案：已开始→进行中 / 今天→今日 / 未来→N天后
		leftStr := ""
		switch {
		case daysLeft < 0:
			leftStr = "进行中"
		case daysLeft == 0:
			leftStr = "今日"
		default:
			leftStr = fmt.Sprintf("%d天后", daysLeft)
		}
		out = append(out, map[string]interface{}{
			"title":        me.Title,
			"datetime":     me.Date.Format("2006-01-02"),
			"source":       "宏观日历",
			"direction":    "",
			"impact_level": label,
			"content":      leftStr,
			"sectors":      []string{},
			"stocks":       []string{},
		})
	}
	// 按事件时间倒序（最新在前）：datetime 已统一为 "YYYY-MM-DD HH:MM"（宏观日历为 "YYYY-MM-DD"），
	// 字符串字典序即时间序；空时间排最后。
	// （Sort news by event time descending: datetime is normalized to "YYYY-MM-DD HH:MM" (macro
	// calendar uses "YYYY-MM-DD"), so string order equals time order; empty timestamps go last.）
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := out[i]["datetime"].(string), out[j]["datetime"].(string)
		if di == "" {
			return false
		}
		if dj == "" {
			return true
		}
		return di > dj
	})
	// 写入 TTL 缓存后返回（仅缓存最近一次 all 与默认视图）
	// English: store into the TTL cache then respond.
	if body, err := json.Marshal(out); err == nil {
		s.newsMu.Lock()
		if s.newsCache == nil {
			s.newsCache = make(map[string][]byte)
		}
		s.newsCache[cacheKey] = body
		s.newsCacheAt = time.Now()
		s.newsMu.Unlock()
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, out)
}

// truncateTitle 将标题按 rune 截断到 maxLen（保留中文字符完整性），用于标题去重归一化 key。
func truncateTitle(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) > maxLen {
		return string(runes[:maxLen])
	}
	return s
}

// handleFixGetWatchlist 处理 GET /api/watchlist 请求，返回自选股列表及其实时行情。
func (s *Server) handleFixGetWatchlist(w http.ResponseWriter, r *http.Request) {
	list := s.watchlist.List(requestUserID(r))
	// §SIGBATCH 同形收编：自选列表的现价也走批量通道（改前逐票 quoteDisplay）。
	// 取不到价的行照旧保留（名称退回代码、现价为 0），因为这一页的行内容是「自选里有这只」，
	// 不是「这只现在有价」。
	quotes, qst := s.displayQuotes(list)
	s.logDisplayQuotes("/api/watchlist", qst)
	out := make([]map[string]interface{}, 0)
	for _, code := range list {
		info := quotes[code]
		name := code
		price := 0.0
		chg := 0.0
		if info != nil {
			name = info.Name
			price = info.Price
			chg = info.ChangePct
		}
		out = append(out, map[string]interface{}{
			"code":       code,
			"name":       name,
			"price":      price,
			"change_pct": chg,
		})
	}
	writeJSON(w, 200, map[string]interface{}{"stocks": out})
}

// watchlistReq 自选股操作的请求结构体。
type watchlistReq struct {
	Code string `json:"code"` // 股票代码
}

// §2026-10-24 自选代码校验：当前只开放 A 股股票。
// 规则与前端 web/src/utils/stockCode.js 同源；指数/基金/可转债等资产类型待证券解析器落地后
// 再开放，这里先明确拒绝，避免 110043（沪市转债）、510300（ETF）、399001（指数）被当股票写入。
// 返回裸 6 位代码（存储仍沿用旧格式，避免一次性改账本/缓存结构）。
func normalizeWatchStockCode(raw string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return "", fmt.Errorf("请输入股票代码")
	}
	code, market := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		parts := strings.Split(s, ".")
		if len(parts) != 2 {
			return "", fmt.Errorf("股票代码格式不正确")
		}
		code, market = parts[0], parts[1]
	} else if len(s) == 8 && (strings.HasPrefix(s, "SH") || strings.HasPrefix(s, "SZ") || strings.HasPrefix(s, "BJ")) {
		market, code = s[:2], s[2:]
	}
	if len(code) != 6 || !allAsciiDigits(code) {
		return "", fmt.Errorf("股票代码须为 6 位数字（可带 .SH/.SZ/.BJ 后缀）")
	}
	// §GOLD-WATCHLIST：黄金相关ETF精确 20 只按代码放行（名称兜底只在实盘拦截侧生效），其余基金/指数/转债仍拒。
	// 必须放在 aStockMarket 之前：ETF 的 51/15/517 段在个股判定里返回空串。
	// 只认黄金代码段，个股段永不命中；自选本身不产生实盘单（实盘由分发闸拦截）。
	if goldMarket := assetclass.GoldETFMarket(code); goldMarket != "" {
		if market != "" && market != goldMarket {
			return "", fmt.Errorf("市场与代码不匹配：%s 应为 %s", code, goldMarket)
		}
		return code, nil
	}
	expected := aStockMarket(code)
	if expected == "" {
		return "", fmt.Errorf("暂只支持 A 股股票代码（指数/基金/可转债后续开放）")
	}
	if market != "" && market != expected {
		return "", fmt.Errorf("市场与代码不匹配：%s 应为 %s", code, expected)
	}
	return code, nil
}

// allAsciiDigits 仅接受 ASCII 数字（避免全角/Unicode 数字混入代码）。
func allAsciiDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// aStockMarket 按 A 股股票代码段返回市场；非股票（指数/基金/可转债）返回空串。
// 北交所：43/83/87/92 开头；沪市：600/601/603/605/688/689；深市：000/001/002/003/300/301。
func aStockMarket(code string) string {
	for _, p := range []string{"600", "601", "603", "605", "688", "689"} {
		if strings.HasPrefix(code, p) {
			return "SH"
		}
	}
	for _, p := range []string{"000", "001", "002", "003", "300", "301"} {
		if strings.HasPrefix(code, p) {
			return "SZ"
		}
	}
	for _, p := range []string{"43", "83", "87", "92"} {
		if strings.HasPrefix(code, p) {
			return "BJ"
		}
	}
	return ""
}

// handleFixAddWatchlist 处理 POST /api/watchlist 请求，添加个股到自选股。
// 返回新增股票的行情数据（名称/现价/涨跌幅），前端可直接追加行，无需整表重载。
func (s *Server) handleFixAddWatchlist(w http.ResponseWriter, r *http.Request) {
	var req watchlistReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	code, err := normalizeWatchStockCode(req.Code)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if !s.watchlist.Add(requestUserID(r), code) {
		writeJSON(w, 200, map[string]interface{}{"status": "ok", "duplicate": true})
		return
	}
	// §FIX-20261028-F10（2026-10-29）：把新自选股纳入 fetcher 5s 监控池，并**只做有界补价**。
	// 缺陷本体：旧注释声称"避免本请求真打行情接口"，实现却调 `quoteDisplay`——它在 5s 快照
	// 未命中时降级为逐票**同步打上游**（quote 直连）；新加的票此刻必然不在快照池里，于是
	// 每次加新票都真打一次上游：健康时 2.6–3.1s，行情链劣化时 >15s，前端 10s 超时判失败，
	// 而 Add 已经落库 ⇒ 用户看到"添加失败"、重试却得到 duplicate:true（幽灵写入）。
	// 现在：只在快照池里等一小会儿（addQuoteWait，上限 1.2s），拿不到就返回 quote:"pending"，
	// 由前端按缺价占位渲染，下一次 5s 轮询自然补齐。
	if s.fetcher != nil {
		s.fetcher.EnsureStock(code)
	}
	info := s.quoteDisplayBounded(code, addQuoteWait)
	name := code
	price := 0.0
	chg := 0.0
	quoteState := "pending"
	if info != nil {
		name = info.Name
		price = info.Price
		chg = info.ChangePct
		quoteState = "ok"
	}
	// 加自选后同步消息中心该股的名称（旧名/空名刷新为权威名）
	if name != "" {
		if c := s.ctrlFor(requestUserID(r)); c != nil {
			c.RefreshMessageName(code, name)
		}
	}
	// quote 键显式告知"这一行还没有行情"（而不是让前端把 0 当现价）。
	// 不改既有四键，只加一个键：旧前端忽略它，新前端用它决定是否显示「—」。
	writeJSON(w, 200, map[string]interface{}{
		"status": "ok",
		"quote":  quoteState,
		"stock":  map[string]interface{}{"code": code, "name": name, "price": price, "change_pct": chg},
	})
}

// addQuoteWait 添加自选时等待快照池补价的上限。
//
// 取值理由：前端请求超时 10s（api/index.js REQUEST_TIMEOUT），这里必须远小于它；
// 同时 5s 快照轮询在多数情况下赶不上一次请求，所以"等不到"是常态而不是异常——
// 稳定的做法是快速返回 quote:"pending"，让下一次轮询补齐，绝不为了填一个数字去打上游。
const addQuoteWait = 1200 * time.Millisecond

// quoteDisplayBounded 有界补价：只读 5s 快照池，最多等 wait，**绝不调 s.quote 打上游**。
// English: bounded quote lookup that only reads the 5s snapshot pool (never hits upstream).
func (s *Server) quoteDisplayBounded(code string, wait time.Duration) *data.StockInfo {
	if si := s.quoteSnapshot(code); si != nil {
		return si
	}
	if wait <= 0 {
		return nil
	}
	deadline := time.Now().Add(wait)
	tick := 50 * time.Millisecond
	for time.Now().Before(deadline) {
		time.Sleep(tick)
		if si := s.quoteSnapshot(code); si != nil {
			return si
		}
	}
	return nil
}

// handleFixRemoveWatchlist 处理 DELETE /api/watchlist 请求，从自选股中移除个股。
func (s *Server) handleFixRemoveWatchlist(w http.ResponseWriter, r *http.Request) {
	var req watchlistReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		writeError(w, 400, "code required")
		return
	}
	// 删除侧兼容历史脏数据：能归一就归一，不能归一的旧代码仍允许按原文删除，
	// 否则修复前写入的非法代码会变成“删不掉”。
	if norm, err := normalizeWatchStockCode(code); err == nil {
		code = norm
	}
	// §FIX-20261028-F11（2026-10-29）：旧实现丢弃 Remove 的返回值、恒回 {"status":"ok"}，
	// 于是"代码形态对不上（历史脏数据/后缀差异）而实际没删"也报成功；前端又按成功做本地移除
	// ⇒ 客户看到「已移除」、刷新后又回来（本轮 UAT 里 EU-03/H-16 的红项就是被这条放大成
	// "站点删不掉"的）。现在如实回：删掉了 200+removed:true，没这个码 404 not_in_watchlist。
	if s.watchlist.Remove(requestUserID(r), code) {
		writeJSON(w, 200, map[string]interface{}{"status": "ok", "removed": true})
		return
	}
	writeError(w, http.StatusNotFound, "not_in_watchlist")
}

// handleFixAction 处理 POST /api/action 请求，接收用户手动操作指令（买入/卖出等）。
// AUTO_TRADING_PLAN M1：qmt.enabled 且 manual 模式时，该端点为前端确认后的实盘下单入口
// （signal_id 幂等 + 熔断前置校验）；未启用实盘时保持兼容的空操作 stub（仅日志）。
// English: POST /api/action — manual operation command. Under AUTO_TRADING_PLAN M1, when qmt.enabled and
// mode=manual this is the frontend-confirmed live order entry (signal_id idempotent + breaker pre-check);
// otherwise it stays a no-op stub (log only) for compatibility.
func (s *Server) handleFixAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string  `json:"code"`
		Action   string  `json:"action"`
		Strategy string  `json:"strategy"`  // §F-1 忽略定位用：信号所属战法（空=忽略该 code 当日全部）
		SignalID string  `json:"signal_id"` // 信号 ID（幂等键）
		Price    float64 `json:"price"`     // 参考价
		Qty      int     `json:"qty"`       // 股数
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	user := userFromContext(r)
	// §P2#29 防御：nil 检查前置——旧实现先取 user.ID（1945）再判空（1950），
	// user 为 nil 时解引用直接 panic。现先判空再取 ID。
	// English: P2#29 defensive — the nil check now runs before dereferencing user.ID; the old order
	// panicked on a nil user.
	if user == nil {
		writeError(w, 401, "unauthorized")
		return
	}
	// §F-1（20260917 缺陷修复批）action 白名单前置：旧实现把"其余一律视为买入"，
	// 信号页「忽略」按钮发 action=ignore，在 qmt enabled+manual+admin 下会被静默转成
	// 真实买入委托（100 股/实时价）——P0 级资金安全缺陷。现只允许 买入/卖出 进入下单通道，
	// 忽略走信号墓碑（任何模式可用，不触下单），其余 action 直接 400。
	// English: §F-1 — strict action whitelist. Previously any unrecognized action (including
	// "ignore" from the Signals page) fell through to the BUY side of the live-order branch,
	// so clicking "忽略" could place a real 100-share order. Now only buy/sell can reach the
	// order path; ignore tombstones the signal (order-path-free); anything else is rejected.
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "买入", "buy":
		action = "buy"
	case "卖出", "卖", "sell":
		action = "sell"
	case "忽略", "ignore":
		action = "ignore"
	default:
		writeError(w, 400, "不支持的操作: "+req.Action+"（仅支持 买入/卖出/忽略）")
		return
	}
	if action == "ignore" {
		if req.Code == "" {
			writeError(w, 400, "code required")
			return
		}
		removed := 0
		if c := s.ctrlFor(user.ID); c != nil {
			removed = c.IgnoreSignal(req.Code, req.Strategy)
		}
		opslog.Audit("signal_ignore", user.ID, req.Code, fmt.Sprintf("strategy=%s removed=%d", req.Strategy, removed))
		writeJSON(w, 200, map[string]interface{}{"status": "ignored", "removed": removed})
		return
	}
	ctrl := s.qmtCtrlFor(user.ID)
	if ctrl != nil && ctrl.Enabled() && ctrl.Mode() == "manual" {
		// §GAP1.8（A5）：实盘下单分支独立权限位——仅 admin 可触发真实下单。
		// §F-3 修正旧注释漂移：本端点从未有过"模拟买入"分支，模拟成交走 /api/paper/buy。
		// English: §GAP1.8 (A5) — the live-order branch requires admin. §F-3: this endpoint never had a
		// paper-buy branch (that lives on /api/paper/buy); the old comment claimed otherwise.
		if !user.IsAdmin() {
			writeError(w, 403, "admin required for live orders")
			return
		}
		if req.Code == "" {
			writeError(w, 400, "code required")
			return
		}
		side := trading.SideBuy
		if action == "sell" {
			side = trading.SideSell
		}
		// 未传价格时取实时行情价；仍未取得则拒绝。
		price := req.Price
		if price <= 0 {
			if q, err := s.quote(req.Code); err == nil && q != nil && q.Price > 0 {
				price = q.Price
			}
		}
		if price <= 0 {
			writeError(w, 400, "price unavailable")
			return
		}
		// 未传数量默认一手（100 股）。§D4 修复：卖出侧显式 qty<100 拒单，避免静默放大；
		// qty=0（未填）仍回落到一手，保持既有默认行为兼容。
		// English: sub-lot explicit sells are rejected 400; unspecified qty still defaults to one lot.
		qty := req.Qty
		if qty < 0 {
			qty = 0
		}
		if qty == 0 {
			qty = 100
		} else if qty < 100 && side == trading.SideSell {
			writeError(w, 400, "卖出不支持零股（qty<100）；如需清仓请用清仓动作")
			return
		}
		// 未传幂等键时生成 manual@code@时间戳 唯一键。
		signalID := req.SignalID
		if signalID == "" {
			signalID = "manual@" + req.Code + "@" + time.Now().Format("20060102150405")
		}
		// §CANCEL-STATE（2026-10-28）+ 交易日维度（2026-10-31）：手动委托走统一前置闸
		//（"现在不能挂单"与"这笔单被风控拒"是两回事；休市日更不是"等 09:30 再试"）。
		if msg := ctrl.ManualOrderRefusal(ctrl.Now(), false); msg != "" {
			writeError(w, 409, msg)
			return
		}
		res, err := ctrl.PlaceOrder(trading.OrderRequest{
			SignalID: signalID, Code: normalizeTsCode(req.Code), Name: s.stockName(req.Code),
			Side: side, PriceType: ctrl.Config().PriceType, Price: price, Qty: qty,
			Amount: float64(qty) * price, CreatedAt: time.Now().Format(time.RFC3339),
		})
		if err != nil {
			writeError(w, 400, "order rejected: "+err.Error())
			return
		}
		log.Printf("[action] %s %s(%s) qty=%d price=%.2f → %+v", side, req.Code, s.stockName(req.Code), qty, price, res)
		// §FIX-20261028-F19a（2026-10-29）：手动直发单也要落一条决策快照，否则"今日动态仓位"
		// 永远只有引擎自动买入的行（本轮现网连续三日 0 行，客户看不到自己手动下单的依据）。
		// 口径必须诚实：这条路径**不经过**动态预算，所以 MS/SS/目标/剩余一律留 0，
		// reason 写明"不经动态预算"——绝不拿账户级读数凑一个看起来像引擎算出来的 MS。
		s.persistManualDecision(user, req.Code, qty, price, side, signalID, res.OrderID)
		// §H3（2026-09-22 修复批）：手动实盘指令必须落操作人审计（旧实现只进 stdout 日志，
		// 进程重启即失忆；ignore 分支本有 opslog.Audit，此路补齐同姿势）。
		opslog.Audit("live_order", user.ID, req.Code, fmt.Sprintf("action=%s qty=%d price=%.2f signal=%s order=%s",
			side, qty, price, signalID, res.OrderID))
		writeJSON(w, 200, res)
		return
	}
	// §F-3：链路未启用/非手动模式时不再伪装成功——显式 noop 语义 + 原因，前端可提示
	// "模拟买入请用模拟买入"。旧实现在此返回 {"status":"ok"}，用户点了"买入"看到成功
	// 但什么也没发生（假反馈）。English: §F-3 — no more silent success; the stub now reports
	// status=noop with an explicit reason so the frontend can tell the user nothing was placed.
	log.Printf("[action] %s %s (qmt 未启用/非 manual，noop)", action, req.Code)
	writeJSON(w, 200, map[string]string{"status": "noop", "reason": "实盘链路未启用或非手动模式；模拟成交请使用模拟买入"})
}

// persistManualDecision 落一条 channel=manual 的当日决策快照（§FIX-20261028-F19a）。
//
// 只写"实际发生的下单事实 + 诚实的空读数"：数量/金额取本次请求实际下出的值；
// 动态定权字段（MS/SS/单笔/目标/当前/剩余）在该路径上不存在，一律留 0 并在 reason 说明。
// 落库失败只 log，不阻断下单（观测面不得反过来拦资金路径——与 engine 侧同一纪律）。
func (s *Server) persistManualDecision(user *auth.User, code string, qty int, price float64, side, signalID, orderID string) {
	if user == nil {
		return
	}
	db := s.realDB()
	if db == nil {
		return
	}
	day := data.TradingDayDate(time.Now())
	if err := db.UpsertSignalDecision(store.SignalDecision{
		UserID:   user.ID,
		Day:      day,
		Channel:  "manual",
		SignalID: signalID,
		Code:     normalizeTsCode(code),
		Strategy: "manual",
		At:       time.Now().Format(time.RFC3339),
		Stage:    "manual",
		Qty:      qty,
		Notional: float64(qty) * price,
		Reason:   "手动直发，不经动态预算（无 MS/SS/目标读数）；方向=" + side + " 委托号=" + orderID,
	}); err != nil {
		log.Printf("[action] 手动单决策快照落库失败（不阻断下单）: code=%s err=%v", code, err)
	}
}

// handleFixNotifyTest 处理 POST /api/notify-test 请求，通知测试接口。
// §C9-清扫（2026-09-22 PM 批）：旧实现是空 stub——只 log 一行就回 {"status":"ok"}，
// 用户点了「测试通知」永远看到成功但什么都没发（§F-3 同款假反馈）。现升级为真实探测：
// 经 Notifier.TestChannels 逐通道（Webhook/推送网关/ntfy）同步试发一条测试消息，
// 返回每通道成败；通知器未注入（独立 server 测试模式）显式回 noop+原因，不再伪装。
// English: §C9 — the former no-op stub (always "ok", sent nothing) now performs a real
// per-channel connectivity probe via TestChannels; absent notifier replies noop with a reason.
//
// §N-2（2026-09-22 傍晚批 §NOTIFYADMIN）加固三层：
//  1. 路由档位已抬到 adminMiddleware（见 server.go 注册处）——本端点打全局推送通道，成员不可触发；
//  2. 进程内 60s 最小间隔频控：命中回 429 + Retry-After 秒数。选全进程而非按账号，因为噪声
//     受害者是 owner 的一套通道，多管理员各限各的等于没限（§零 教训「一个入口已保护≠全部入口收口」）；
//     频控放在 notifier 判空之前——noop 路径同样计数限流，语义统一、不给探测外的刷屏留缝。
//  3. 每次调用（受理/限流拒绝均算）写 opslog 审计：出了告警风暴时能回答"谁在什么时候打的"。
func (s *Server) handleFixNotifyTest(w http.ResponseWriter, r *http.Request) {
	actor := auditActorID(r) // §0926E2E-W1D：nil-safe（旧链式 .ID 在中间件挂错形态下会 panic 整条请求）
	// ② 频控：进程内最小间隔 60s，未到间隔直接拒绝，不触任何通道。
	const notifyTestMinInterval = 60 * time.Second
	s.notifyTestMu.Lock()
	since := time.Since(s.notifyTestLastAt)
	if !s.notifyTestLastAt.IsZero() && since < notifyTestMinInterval {
		retry := int64((notifyTestMinInterval - since).Seconds())
		if retry < 1 {
			retry = 1
		}
		s.notifyTestMu.Unlock()
		// 被限流的尝试同样留审计痕迹（事后取证要能区分"没打"和"打了但被闸住"）。
		opslog.Audit("notify_test", actor, "channels", fmt.Sprintf("deny: rate_limited retry_after=%ds", retry))
		w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("通知测试过于频繁，请 %d 秒后再试（全进程 60s 最小间隔）", retry))
		return
	}
	s.notifyTestLastAt = time.Now() // 受理即计时（含稍后失败的尝试），避免失败重试变成连发
	s.notifyTestMu.Unlock()

	if s.notifier == nil {
		opslog.Audit("notify_test", actor, "channels", "noop: notifier_not_injected")
		writeJSON(w, 200, map[string]string{"status": "noop", "reason": "通知服务未接入（独立服务模式），无可测通道"})
		return
	}
	channels := s.notifier.TestChannels(notify.Message{
		Level:   notify.LevelHigh,
		Title:   "通知通道测试",
		Content: "这是一条来自「测试通知」按钮的连通性探测消息；收到即表示该通道可用。",
	})
	if len(channels) == 0 {
		opslog.Audit("notify_test", actor, "channels", "noop: no_channel_configured")
		writeJSON(w, 200, map[string]string{"status": "noop", "reason": "未配置任何通知通道（Webhook/推送网关/ntfy 均为空）"})
		return
	}
	ok := true
	results := make(map[string]string, len(channels))
	for name, err := range channels {
		if err != nil {
			ok = false
			results[name] = "失败: " + err.Error()
			continue
		}
		results[name] = "ok"
	}
	status := "ok"
	if !ok {
		status = "partial"
	}
	// ③ 每次真实探测写审计：事件=notify_test，结果带逐通道成败（不含消息正文，防敏感外泄）。
	opslog.Audit("notify_test", actor, "channels", fmt.Sprintf("%s channels=%d", status, len(channels)))
	log.Printf("[notify] 通知测试完成 status=%s channels=%d", status, len(channels))
	writeJSON(w, 200, map[string]interface{}{"status": status, "channels": results})
}

// handleSSETicket 处理 POST /api/events/ticket（需认证）：签发一个 60s 有效、绑定当前账号的
// SSE 建链票据；§M5 起票据在 TTL 内可复用（原生重连原样重发同 URL，消费即废会让其必然 401）。
// 理由：浏览器 EventSource 无法自定义 Authorization 头，直接走 URL query token 会进 access log
// 且长期有效；票据把暴露面收敛到 ≤60s、只授予本账号只读事件流。
// English: §M5 — mint a 60s ticket bound to the authenticated user, reusable within the TTL so the
// browser's native EventSource reconnect (same URL) keeps working and can carry Last-Event-ID.
func (s *Server) handleSSETicket(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	s.sweepSSETickets()
	tk := s.newSSETicket(uid)
	writeJSON(w, 200, map[string]interface{}{
		"ticket":     tk,
		"expires_in": int(sseTicketTTL / time.Second),
	})
}

// handleFixSSE 处理 GET /api/events 请求，建立 Server-Sent Events (SSE) 连接。
// 用于向前端推送实时事件更新。需要 token 认证。
// 连接建立后：15 秒发送一次心跳保活，有数据时立即推送。
// 账号隔离：按 token 解析 userID，仅订阅该账号定向事件；断线续传：读取 Last-Event-ID 补发漏掉的事件。
// ctxSSEUserKey SSE 建链已认证账号的上下文键（由 sseTicketMiddleware 写入）。
//
// §P2-1（2026-11-01）：此前鉴权写在 handleFixSSE 体内，**注册层看不出它有鉴权**——
// `s.mux.HandleFunc("GET /api/events", s.handleFixSSE)` 和一条完全公开的路由长得一模一样，
// 未来新增同风格路由时极易漏检。现在把解析提到中间件层，注册行自己就说明了它有门槛。
type ctxSSEUserKey struct{}

// sseUserIDFromContext 取中间件已解析的账号；空串表示未经中间件（直调/测试路径）。
func sseUserIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxSSEUserKey{}).(string); ok {
		return v
	}
	return ""
}

// resolveSSEUserID 解析 SSE 建链凭证，返回 (账号ID, 失败文案)；账号为空即失败。
//
// §WS-F C4a 鉴权：优先短时效票据（推荐，URL 不留长期 token；§M5 起 TTL 内可复用，
// 原生重连不再必然 401）；兼容旧客户端 token query 回退。无票据亦无 token → 401；
// 票据过期/伪造 → 401。
// §0926E2E-W2B：token query 回退带**退役截止**（sseQueryTokenDeadline，2026-10-15 CST）——
// 长期凭证进 URL 的形态不能无限期存在，到期后该分支只拒不鉴。
// English: resolves the SSE credential — 60s ticket first (reusable within TTL since §M5), then the
// legacy `?token=` fallback until its retirement deadline. Empty id means rejected.
func (s *Server) resolveSSEUserID(r *http.Request) (string, string) {
	if tk := r.URL.Query().Get("ticket"); tk != "" {
		s.sweepSSETickets()
		if uid, ok := s.useSSETicket(tk); ok && uid != "" {
			return uid, ""
		}
		return "", "invalid or expired ticket"
	}
	if tokenStr := r.URL.Query().Get("token"); tokenStr != "" {
		// §0926E2E-W2B 退场闸：过截止点后**不再走 ValidateToken**——即便手里是有效长期凭证也 401。
		// 每次命中打 [security] 告警日志（带截止日与 IP）：退役若误伤未升级客户端，日志是
		// 唯一的取证面；owner 按该日志确认零残留前不得再放宽（宁缺勿滥的收口纪律）。
		if !sseQueryTokenDeadline.After(time.Now()) {
			log.Printf("[security] SSE 遗留 ?token= 通道已到期退役（deadline=%s）：ip=%s 仍在使用，请升级客户端改走 /api/events/ticket",
				sseQueryTokenDeadline.Format("2006-01-02 15:04:05 MST"), clientIP(r))
			return "", "token query channel retired; use POST /api/events/ticket"
		}
		if u := s.auth.ValidateToken(tokenStr); u != nil {
			return u.ID, ""
		}
		return "", "invalid token"
	}
	return "", "missing ticket or token"
}

// sseTicketMiddleware 把 SSE 建链鉴权提到注册层：解析失败即 401，成功则把账号写进上下文。
// 行为与原 handler 内联实现逐字一致（fail-closed、票据优先、遗留 token 有退役截止）。
func (s *Server) sseTicketMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, msg := s.resolveSSEUserID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxSSEUserKey{}, uid)))
	}
}

// handleFixSSE 消息中心 SSE 长连接入口（/api/fix/sse）。
//
// 身份两道：正常路径由 sseTicketMiddleware 把 userID 塞进 context；直调（测试/旧注册形态）
// 时在这里兜底解析，保证"注册层有门槛"与"handler 自己不裸奔"同时成立——只靠中间件的话，
// 任何绕过注册表的调用都会变成无鉴权的长连接。
// 拿不到身份一律 401 直接返回，绝不下发事件流（空流会让前端以为"连上了但没消息"）。
func (s *Server) handleFixSSE(w http.ResponseWriter, r *http.Request) {
	// §P2-1：正常路径由 sseTicketMiddleware 注入；直调（测试/旧注册形态）时在此兜底解析，
	// 保证"注册层有门槛"与"handler 自身也不会裸奔"两件事同时成立。
	userID := sseUserIDFromContext(r.Context())
	if userID == "" {
		uid, msg := s.resolveSSEUserID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, msg)
			return
		}
		userID = uid
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// 读取 Last-Event-ID 头实现断线续传：>0 时按账号补发历史中该序号之后的事件。
	// §M5：手动换票重建的新 EventSource 附加不了请求头（该头只有浏览器原生重连会自动携带），
	// 故补发序号另收 query 形态 `?last_event_id=`——仅在请求头缺席时生效，头优先保持
	// SSE 协议原生语义。补发环本就按 (userID, lastID) 在服务端查询（SubscribeFor），
	// 两种载体共用同一条补发路径。
	// English: §M5 — accept the resume position as ?last_event_id= when the native header is absent
	// (manual rebuild cannot set headers); the header keeps precedence for protocol semantics.
	var lastID uint64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		fmt.Sscanf(v, "%d", &lastID)
	} else if v := r.URL.Query().Get("last_event_id"); v != "" {
		fmt.Sscanf(v, "%d", &lastID)
	}
	ch := s.sse.SubscribeFor(userID, lastID)
	defer s.sse.UnsubscribeFor(userID, ch)

	// §D2 修复：priming flush——Go ResponseWriter 有默认 2KB 缓冲，SubscribeFor 后若无事件
	// 抵达，浏览器 EventSource 的 onopen 要等到 15s 心跳或第一条真实事件才触发；期间 UI
	// 显示"连接中"、后端 SSE tickets 已消耗但未真正确认，用户以为服务卡住。
	// 立即写一行 SSE 注释帧 + retry 提示 + flush，客户端 Event 通道进入 OPEN 状态；
	// 注释帧浏览器不派发事件（只作 keepalive 语义）。
	// English: D2 — priming flush immediately after subscribe so EventSource.onopen fires now
	// instead of up to 15s later; retry hint tells the browser how fast to reconnect.
	fmt.Fprintf(w, "retry: 5000\n: quant-sse ready\n\n")
	flusher.Flush()

	ctx := r.Context()
	// 发送心跳保活
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			// 先写事件序号（供客户端断线续传），再写数据与空行
			if ev.ID > 0 {
				fmt.Fprintf(w, "id: %d\n", ev.ID)
			}
			fmt.Fprintf(w, "data: %s\n\n", ev.Data)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}
