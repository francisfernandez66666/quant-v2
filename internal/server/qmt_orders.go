package server

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
	"sort"
	"strconv"
	"strings"
	"time"
)

// carrierSignalCodes 载体信号短码 → 战法名（真源 = local_executor_params.json 的
// signal_codes 烘参；§179 静态锁逐键核对两侧一致，改烘参必须同批改这里）。
// English: carrier short-code → strategy mapping, gate-locked against the baked params.
var carrierSignalCodes = map[string]string{
	// 2026-11-27：BK 仅用于反解历史委托备注，破位腿已退役，烘参里不再有 breakdown_sell。
	"BD": "break_down", "BK": "breakdown_sell", "DB": "double_bump",
	"D": "dragon", "DR": "dragon_return", "GN": "good_news_fade",
	"HC": "high_churn", "LD": "leader_decay", "LD1": "leader_decay_v2",
	"PT": "pattern_template", "PB": "pullback_buy", "SL": "stop_loss",
	"TP": "take_profit",
	// §TP-LADDER-20261124：止盈拆两段后多一个短码——TP 卖一半，TT 清剩余。
	// 两者都必须在这里登记，否则载体卖出的成交反解不出战法名（§179 静态锁逐键核对
	// local_executor_params.json 的 signal_codes，改名/漏登记会当场红）。
	"TT": "take_profit_clear",
	// §HUANGTAI-TP-AUDIT-20261207：止盈限价单超时重挂用独立短码 TPR（与 TP 并行计数）。
	// 归到 take_profit 腿：重挂成交卖掉的仍是"卖一半"那半仓，不推进阶梯 stage
	// （stage 只由真实成交推进）。不登记的话重挂成交在云端反解不出腿类，台账落 manual。
	"TPR": "take_profit",
	// factor_composite 家族（fac_*）共用 FC。
	"FC": "factor_composite",
	// §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：N 形战法的载体执行腿落地（rules_nshape.py），
	// 短码 NS 随烘参一起下发。不登记的话盒上 n_shape 的买入成交在云端反解不出战法名，
	// 台账会落 manual——"盒子买了、云端不知道是谁买的"正是这条表要防的形态。
	"NS": "n_shape",
	// §SIGNAL-ATTRIBUTION（2026-12-03）：做 T 的五枚短码（载体 local_executor.py 的
	// t_signal_codes 同源）。不登记的话，载体自闭环的 T 成交反解不出腿类，台账全落 manual。
	// 值刻意用**中文腿名**而不是战法名：做 T 不是战法，战法归属看底仓（见持仓页拼装）。
	"TB": "做T买入腿", "TS": "做T卖出腿", "XB": "做T卖出腿", "XS": "做T买入腿", "TC": "做T收盘清",
}

// orderReportSignalAttribution 委托回报的战法归因（§ORDER-ATTR 2026-12-15）。
//
// 与成交分支共用同一组反解函数（carrierRemarkShortCode / carrierTShortDir /
// carrierRemarkStrategy / fillSignalLabel），但**只做归因、不改 signal_id**。
// 规则：
//   - 备注为空 / 短码认不出 ⇒ 返回空（不猜）；
//   - T 腿短码（TB/TS/TC/XB/XS）：按委托方向归 t_buy（买入）/ t_sell（卖出），标签只留腿名；
//   - 战法短码：仅买入方向归 buy_strategy，标签为「战法中文名·买入」；
//   - 卖出腿不在此处归因（与成交腿既有取舍一致，退出归因仍由成交回报补齐）。
//
// English: §ORDER-ATTR — order-report strategy attribution reusing the fill-leg helpers;
// attribution only, never rewrites the order's placeholder signal_id.
func orderReportSignalAttribution(remark, orderSide string) (label, kind string) {
	text := strings.TrimSpace(remark)
	if text == "" {
		return "", ""
	}
	short := carrierRemarkShortCode(text)
	if short == "" {
		return "", ""
	}
	if _, ok := carrierTShortDir(short); ok {
		switch orderSide {
		case "买入":
			kind = store.SignalKindTBuy
		case "卖出":
			kind = store.SignalKindTSell
		default:
			return "", ""
		}
		return fillSignalLabel("", store.SignalLegName(kind)), kind
	}
	if strat := carrierRemarkStrategy(text); strat != "" && orderSide == "买入" {
		kind = store.SignalKindBuyStrategy
		return fillSignalLabel(strat, store.SignalLegName(kind)), kind
	}
	return "", ""
}

// carrierRemarkStrategy 从委托备注反解战法名：`v24-FC600519` → factor_composite。
// 规则 = 剥掉载体版本前缀（v\d+-）后，对余串做**最长前缀匹配**（LD1 三字符须压过 LD）；
// 匹配不到返回空串（未知不冒充，台账落 manual）。
// English: reverse-resolve the strategy from a carrier order remark; longest-prefix match
// after stripping the version prefix, empty when unknown.
func carrierRemarkStrategy(remark string) string {
	text := strings.TrimSpace(remark)
	// §CARRIER-ATTRIB（2026-11-19 owner「归因到具体的战法号 160」）：载体从 v122 起会把
	// 命中的因子规则号写进备注中段（`v121-20261119-fac_160-FC000034`），短码仍在**最后一段**
	// （幂等键靠它）。规则号比短码精确一档（FC 只说明"因子综合"），所以优先返回它。
	// 只认 `fac_<纯数字>`：备注是幂等键的载体，绝不解析任意字符串（中文/厂商号一律当噪声）。
	// English: prefer the `fac_<digits>` segment the carrier now writes; it is one notch more
	// precise than the FC short code, and anything else in the remark is noise.
	if tag := carrierRemarkRuleTag(text); tag != "" {
		return tag
	}
	// §REPORT-STAMP（2026-11-19）：备注形如 `v109-20261119-FC000034`——版本号自身带一个日期段，
	// 所以**不能只剥第一个连字符**（旧实现剥完剩 `20261119-FC000034`，永远匹配不到信号短码，
	// 于是载体成交的 signal_id 恒空、交易台账按战法归因全空）。这里按连字符逐段右剥，
	// 取第一个能匹配到已知短码的尾巴。
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		cand := ""
		for code := range carrierSignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(cand) {
				cand = code
			}
		}
		if cand != "" {
			return carrierSignalCodes[cand]
		}
	}
	return ""
}

// carrierTShortDir 做 T 短码 → t0 的"首腿方向"（buy_first/sell_first）。
// TB（正T首买）/TS（正T配对卖）属 buy_first 轮次；XB（反T首卖）/XS（反T买回）属 sell_first；
// TC（收盘清）归 buy_first 轮次的收摊动作。返回 ok=false 表示"这不是 T 短码"。
func carrierTShortDir(short string) (string, bool) {
	code := strings.ToUpper(strings.TrimSpace(short))
	if len(code) < 2 {
		return "", false
	}
	switch code[:2] {
	case "TB", "TS", "TC":
		return "buy_first", true
	case "XB", "XS":
		return "sell_first", true
	}
	return "", false
}

// carrierRemarkShortCode 从委托备注里取出**信号短码**（`v168-20261124-TP600519` → `TP600519`）。
//
// 与 carrierRemarkStrategy 共用同一张短码表，但返回短码本身而不是战法名：卖出成交的
// 阶梯归因必须分清 TP（卖半）与 TT（清剩余），而两者在战法名上都属止盈家族。
// 取第一条「短码 + 全数字」的连字符尾巴；认不出返回空串（未知不冒充）。
func carrierRemarkShortCode(remark string) string {
	text := strings.TrimSpace(remark)
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != '-' {
			continue
		}
		tail := text[i:]
		best := ""
		for code := range carrierSignalCodes {
			if strings.HasPrefix(tail, code) && len(code) > len(best) {
				best = code
			}
		}
		if best == "" {
			continue
		}
		rest := tail[len(best):]
		if rest == "" {
			continue
		}
		ok := true
		for j := 0; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return tail
		}
	}
	return ""
}

// carrierTPLegOfShort 把止盈短码归到两条腿（tp = 卖一半 / tt = 清剩余）。
// 其他短码返回空串——卖出成交的归因只在两条止盈腿上补，别的卖出不写假身份。
func carrierTPLegOfShort(short string) string {
	for code, name := range carrierSignalCodes {
		if !strings.HasPrefix(short, code) {
			continue
		}
		rest := short[len(code):]
		if rest == "" {
			continue
		}
		ok := true
		for j := 0; j < len(rest); j++ {
			if rest[j] < '0' || rest[j] > '9' {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		switch name {
		case "take_profit":
			return "tp"
		case "take_profit_clear":
			return "tt"
		}
	}
	return ""
}

// carrierSellFillSignalID 拼卖出成交的阶梯归因键 `sell:<码>:<tp|tt>:<交易日>`。
//
// 单独成函数只为让"日键取自**成交时刻**"这件事能被单测钉住：跨日时段它是载体
// 重启后回哪一档的唯一证据，若按服务器当天拼，昨天卖掉一半的票今天会被当成
// Stage 0 再卖一半。日期形态不像 `YYYY-MM-DD` 时返回空串（不补归因），
// 绝不写一个 `sell:600519:tp:10:01:51` 这种会把日键读面弄脏的键。
// English: build the ladder attribution key for a carrier sell fill; empty when the
// stamp is not a plain day, so a garbled day can never poison the replay.
func carrierSellFillSignalID(code, leg, tradedAt string) string {
	if code == "" || leg == "" {
		return ""
	}
	day := tradeDayOfTradedAt(tradedAt)
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return ""
	}
	// §POSITION-LAYER B6：卖出幂等键同走 `book.KeyFor`（形态逐字不变）。
	return book.KeyForDay(book.NsSell, code, leg, day, 0)
}

// carrierRemarkRuleTag 备注中段的因子规则号（`fac_160`），没有则空串。
//
// 判定只有一条：某一段是 `fac_` + 全数字。其余（版本段/日期段/短码段/任何怪串）一律跳过。
func carrierRemarkRuleTag(remark string) string {
	for _, seg := range strings.Split(remark, "-") {
		if !strings.HasPrefix(seg, "fac_") {
			continue
		}
		digits := seg[4:]
		if digits == "" {
			continue
		}
		ok := true
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				ok = false
				break
			}
		}
		if ok {
			return seg
		}
	}
	return ""
}

// tradeDayOfTradedAt 从成交时间串提取买入交易日（前 10 位，北京日）。
func tradeDayOfTradedAt(tradedAt string) string {
	if len(tradedAt) >= 10 {
		return tradedAt[:10]
	}
	return tradedAt
}

// reportStampFromParts 把「只有时分秒」的柜台时间补成完整北京时间戳（日期取自回报时刻）。
//
// §REPORT-STAMP（2026-11-19 实盘取证）：载体自闭环这条腿的委托/成交导出只有 `HH:MM:SS`
// （`report_uplink._build_order_events` 的 `created_at = row["time"]`），而 Go 侧此前原样落库。
// 于是 orders.created_at 变成 `10:01:51` 这种形态，代价不是"显示难看"而是**整天不可见**：
//
//	· `/api/orders` 与所有 day-keyed 读面按 `strings.HasPrefix(created_at, "2026-11-19")` 过滤
//	  ⇒ 当日真实委托/成交一条都读不到（现网 11-19 实测：云端 orders today=0、fills today=0，
//	  而柜台上真下了 9 笔单）；
//	· 日报花费、当日预算、`SweepOrders(day)`、收盘对账同样按日前缀取值 ⇒ 全部漏账（漏账方向
//	  是"少算已花"，会放任重复买入）。
//
// 归一规则只在**确实缺日期**时介入：带 `YYYY-MM-DD` 前缀的原样返回（旧网关口径逐字节不变）。
// 兜底顺序 = raw 自身 → at（回报时刻，RFC3339 或已是本地格式）→ 服务器当前北京时间。
// English: §REPORT-STAMP — the carrier export only carries HH:MM:SS; combining it with the report
// time keeps every day-keyed read (orders list, day budget, sweep, close reconciliation) honest.
func reportStampFromParts(raw, at string) string {
	return reportStampAt(raw, at, cntime.Now())
}

// reportStampAt 是 reportStampFromParts 的纯函数内核：base 显式传入（旧入口传 cntime.Now()），
// 规则一字未改——带日期原样返回；缺日期才用 base 的日期拼 raw 的时刻。
// 拆出来是为了让 reportStampStrict 能按测试传入的 now 判"未来"，同时也保证旧口径只有一份实现。
func reportStampAt(raw, at string, base time.Time) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 10 && t[4] == '-' && t[7] == '-' {
		return t
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, strings.TrimSpace(at)); err == nil {
			base = parsed.In(base.Location())
			break
		}
	}
	clock := normalizeClock(t)
	if clock == "" {
		return base.Format("2006-01-02 15:04:05")
	}
	return base.Format("2006-01-02") + " " + clock
}

// staleStampTolerance 缺日期回报的"未来"容忍窗：柜面时钟偏差/批量导出/网络延迟超过 10 分钟
// 的"未来时刻"不可能是真单。只在缺日期时判，带日期的行原样放行。
const staleStampTolerance = 10 * time.Minute

// reportStampStrict 在 reportStampAt 之上加一道"未来戳"裁决。
// 只有"缺日期"的输入才会被裁决：带日期的原样返回（旧网关口径逐字节不变）。
// 缺日期 + 拼出来的时刻晚于 now+tolerance ⇒ 这一行不属于今天，拒收。
// 为什么不能"自动退一天"：我们没有证据说明它属于哪一天（可能是昨天，也可能是更早的
// 一次粘滞导出），猜错日就是把一笔历史委托记成另一天的账。宁可不入账 + 留痕。
func reportStampStrict(raw, at string, now time.Time) (string, bool) {
	t := strings.TrimSpace(raw)
	if len(t) >= 10 && t[4] == '-' && t[7] == '-' {
		return t, true // 带日期：不裁决
	}
	stamp := reportStampAt(raw, at, now)
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", stamp, now.Location())
	if err != nil {
		return stamp, true // 解析不出就不拦：兜底闸只拦"确定的未来"
	}
	if parsed.After(now.Add(staleStampTolerance)) {
		return "", false
	}
	return stamp, true
}

// normalizeClock 把 `H:MM:SS` / `HH:MM:SS` 补成两位时区无关的时刻串；不是时刻形态返回空串。
func normalizeClock(t string) string {
	if t == "" || !strings.Contains(t, ":") {
		return ""
	}
	parts := strings.Split(t, ":")
	if len(parts) != 3 {
		return ""
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return ""
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 60 {
		return ""
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
}

// reportDayKey 从完整时间戳取 yyyymmdd（用于按日唯一的占位信号键）。
func reportDayKey(stamp string) string {
	if len(stamp) >= 10 && stamp[4] == '-' && stamp[7] == '-' {
		return stamp[0:4] + stamp[5:7] + stamp[8:10]
	}
	return cntime.Now().Format("20060102")
}

// qmtStrategyOf 从 signal_id 解析战法归属：buy:<码>:<战法>:<日> → 战法名；其余（sell:/manual@）→ manual。
// 卖出盈亏按持仓当前的入场战法归因（重放状态维护），卖出自身 signal_id 里的类目是退出原因而非来源战法。
// §TRADE-LEDGER：实现下沉到 store.StrategyOfSignalID（台账写入侧同一把尺子），此处委托。
// English: derives the strategy tag from a buy signal_id; the parse lives in store so the
// ledger writer and this reader share one implementation.
func qmtStrategyOf(signalID string) string {
	return store.StrategyOfSignalID(signalID)
}

// handleTradeResults GET /api/qmt/trade-results：§TRADE-LEDGER 交易台账（一行 = 一笔买入
// 成交 + 闭环进度：战法/成交价/挂单价/笔数语义=行粒度/卖出腿/已分摊盈亏）。
// 过滤：day(yyyymmdd)/strategy/status；分页同 §F9 姿势。归属按 uid（§OWNER-SCOPE 同口径）。
func (s *Server) handleTradeResults(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	uid := userIDFor(r)
	if uid == "" {
		// 台账是账面读数，无账号归属时宁可空回也不泄漏他人流水（与 fills 归属过滤同取向）。
		writeJSON(w, 200, map[string]interface{}{"total": 0, "rows": []any{}})
		return
	}
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 100, 500)
	rows, total, err := db.TradeResultsForUser(uid,
		strings.TrimSpace(q.Get("strategy")), strings.TrimSpace(q.Get("status")),
		strings.TrimSpace(q.Get("day")), pageSize, (page-1)*pageSize)
	if err != nil {
		writeError(w, 500, "read trade results: "+err.Error())
		return
	}
	// §SIGNAL-PRICE-DERIVE：台账行的 signal_label 由 store 侧只能拿到「腿中文名」——
	// 战法中文名要走 combat_agent（store 不能 import，成环）。这里补齐展示标签，
	// 与成交流水/委托页共用同一套拼法（fillSignalLabel）。
	for i := range rows {
		if rows[i].SignalLabel != "" {
			continue
		}
		kind := rows[i].SignalKind
		if kind == "" || kind == store.SignalKindManual {
			continue
		}
		rows[i].SignalLabel = fillSignalLabel(rows[i].Strategy, store.SignalLegName(kind))
	}
	// summary：按战法聚合**全过滤窗口**（SQL GROUP BY，不是当前页）——T10 的数据源，
	// 与 /api/qmt/trades 的 by_strategy 在共同时间窗内一致（同一 fills 链，T3 已锁单笔数学）。
	summary, err := db.TradeResultsSummary(uid,
		strings.TrimSpace(q.Get("strategy")), strings.TrimSpace(q.Get("status")),
		strings.TrimSpace(q.Get("day")))
	if err != nil {
		writeError(w, 500, "read trade results summary: "+err.Error())
		return
	}
	totalPages := 0
	if pageSize > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	// §HUANGTAI P5（2026-12-07）：卖出腿扁平化成独立行，与买入行**同一张表、同一套列语义**
	// 展示（方向列由前端按 row_kind 渲染）。为什么不让前端自己从买入行的 sell_qty 反算：
	// 一笔卖出可以摊到多条买入行，反算只能得到「买入行少赚了多少」，正是皇台事故里
	// 「亏损卖出看起来像少赚」的那个形状。
	//
	// 口径说明（写进响应体，前端不再猜）：
	//   - rows      = 买入行（分页）；sell_rows = 卖出腿（不分页，按同一 day/strategy 过滤）；
	//   - display_total = total + len(sell_rows)：页头「共 N 行」按屏幕行数算，
	//     否则卖出腿那几行会让总数对不上；
	//   - status 过滤只作用于买入行（腿没有 open/closed 语义），响应里 has_status_filter 说明。
	sellRows, lerr := db.SellLegsFilteredForUser(uid,
		strings.TrimSpace(q.Get("day")), strings.TrimSpace(q.Get("strategy")))
	if lerr != nil {
		// 卖出腿读失败不许把整张台账打死（它是新增证据面，缺了买入行仍然可读）。
		log.Printf("[server] §HUANGTAI P5 卖出腿读取失败（买入行照常返回）user=%s: %v", uid, lerr)
		sellRows = nil
	}
	// 卖出腿不需要补中文标签：Strategy 是买入行的战法键（如 dragon），与买入行同一套前端映射。
	displayTotal := total + len(sellRows)
	setPaginationHeaders(w, total, page, pageSize)
	writeJSON(w, 200, map[string]interface{}{
		"rows": rows, "total": total, "page": page, "page_size": pageSize,
		"total_pages": totalPages, "summary": summary,
		"sell_rows": sellRows, "sell_row_count": len(sellRows),
		"display_total":     displayTotal,
		"has_status_filter": strings.TrimSpace(q.Get("status")) != "",
	})
}

// handleQMTTrades 处理 GET /api/qmt/trades：交易流水 + 整体盈亏 + 按战法归因统计。
// 盈亏口径：
//   - 已实现：按时间升序重放全部成交（加权成本法），买入成本摊入佣金、卖出 pnl 扣
//     fee+stamp_tax（§F1，2026-09-22 起与 paper 含费口径一致）；
//   - 浮动：real_positions 的 市值-数量×成本（市值为最近一次网关对账快照）；
//   - 总盈亏 = 已实现 + 浮动；胜/亏按单笔卖出 pnl 正负计数。
//   - 金额统计优先取落库 Amount（§F12 单口径），旧格式回报回退 Price×Qty。
//
// 飞轮数据面：by_strategy 即「research 出战法 → 信号 → 实盘结果」回流评估的输入源，
// research 侧可直接读同一 researchDB 的 fills/orders 表或消费本端点。
//
// §FILL-AMEND（2026-09-23）：本端点的成交来源 RealFills 已改走 fills_effective 视图，即
// **按生效方向重放**（人工勘误批准后自动跟着变）。刻意不另写一套"勘误后重放"逻辑：
// 加权的成本基准、超卖钳制（sellQty 钳到重放量、超出部分按持仓账定价）这两条防线都建立在
// 同一条按时间升序的成交流上，任何旁路都会让"改判方向"绕过钳制而凭空造出已实现盈亏。
// 勘误只改方向，金额沿用落库 Amount（§F12 单口径），所以 amt 腿与钳制量都不需要特判。
// English: §FILL-AMEND — the replay consumes the amendment-resolved direction (via the
// fills_effective view) through the very same time-ordered stream, so the weighted cost basis and the
// oversell clamp keep applying to a re-booked fill; only the side changes, the amount stays the
// stored turnover.
// English: GET /api/qmt/trades — fill ledger, overall PnL (realized via weighted-cost replay,
// unrealized from the live book) and per-strategy attribution feeding the research flywheel.
func (s *Server) handleQMTTrades(w http.ResponseWriter, r *http.Request) {
	uid := userIDFor(r)
	db := s.realDB()
	if db == nil {
		// §白板修复：同 handleRealPositions——200+{"error"} 会让前端把错误体当成功数据
		// 渲染（trades.summary 为 undefined → TypeError → 整页白屏）。改 503 走前端失败分支。
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	allFills, err := db.RealFills()
	if err != nil {
		writeError(w, 500, "read fills: "+err.Error())
		return
	}
	// 归属过滤：空 user_id = 遗留全局行，对所有人可见（§GAP1.10 口径）；
	// 非空行只保留本账号的，避免跨账号流水泄漏。
	fills := make([]store.RealFill, 0, len(allFills))
	for _, f := range allFills {
		if f.UserID == "" || f.UserID == uid {
			fills = append(fills, f)
		}
	}
	// 按成交时间升序排序：盈亏重放（加权成本法）必须按时间序计算才准确。
	sort.Slice(fills, func(i, j int) bool { return fills[i].TradedAt < fills[j].TradedAt })

	// 当前实盘账本持仓：①计算浮动盈亏（unrealized）；②为"对账来源持仓"（成交簿无买入记录）的
	// 卖出提供成本基准（§2026-09-08 验证②）。
	positions, err := db.RealPositionsForUser(uid)
	if err != nil {
		writeError(w, 500, "read positions: "+err.Error())
		return
	}
	// posCost：当前实盘持仓的每股成本（代码→成本价），供"成交簿无买入口"的卖出定价。
	posCost := make(map[string]float64, len(positions))
	for _, p := range positions {
		posCost[p.TsCode] = p.CostPrice
	}

	// posState 持仓累计状态：数量 + 成本 + 归属战法。
	type posState struct {
		qty      int
		cost     float64
		strategy string
	}
	stratState := map[string]*posState{}
	// stratStat 按战法汇总的成交统计（JSON 输出给前端）。
	type stratStat struct {
		Buys     float64 `json:"buys"`
		Sells    float64 `json:"sells"`
		Realized float64 `json:"realized_pnl"`
		Count    int     `json:"trade_count"`
	}
	byStrat := map[string]*stratStat{}
	statFor := func(k string) *stratStat {
		v := byStrat[k]
		if v == nil {
			v = &stratStat{}
			byStrat[k] = v
		}
		return v
	}

	realized := 0.0 // 累计已实现盈亏
	wins, losses := 0, 0
	for _, f := range fills {
		ps := stratState[f.Code] // 取该代码的重放状态（无则初始化空状态）
		if ps == nil {
			ps = &posState{}
			stratState[f.Code] = ps
		}
		amt := f.Price * float64(f.Qty) // 本笔成交金额（买卖同式，直接进战法统计）
		// §F12（2026-09-22 修复批）：统计金额优先取**落库 Amount**（柜台成交额口径），
		// 消除「重算 Price×Qty vs 库内 Amount」双口径漂移；旧格式回报 Amount<=0 回退重算值
		// （与 SumBuyFilledAmountByDay 的回退姿势一致）。
		if f.Amount > 0 {
			amt = f.Amount
		}
		// §F1 费用腿：买入佣金摊入重放成本（与 ApplyRealFill 同式），卖出已实现盈亏扣
		// fee+stamp_tax——与 paper 口径（buy: cost+fee；sell: net=gross-fee）对齐，
		// 实盘/模拟两账盈亏从此同基准，不再系统性偏乐观。
		switch f.Side {
		case "买入":
			// 买入：新数量摊薄加权成本 =（旧成本×旧量+本笔含费金额）/ 新量。
			newQty := ps.qty + f.Qty
			costAmt := f.Price*float64(f.Qty) + f.Fee
			if newQty > 0 {
				ps.cost = (ps.cost*float64(ps.qty) + costAmt) / float64(newQty)
			}
			ps.qty = newQty
			ps.strategy = qmtStrategyOf(f.SignalID) // 记录该持仓的入场战法（卖出据此归因）
			buyStat := statFor(ps.strategy)
			buyStat.Buys += amt
			buyStat.Count++
		case "卖出":
			// 卖出：按持仓剩余量钳制成交，计已实现盈亏（扣卖出费用腿）与胜负次数。
			sellQty := f.Qty
			if sellQty > ps.qty {
				sellQty = ps.qty // 超卖钳制（与 ApplyRealFill 同口径）
			}
			sellPnl := (f.Price-ps.cost)*float64(sellQty) - (f.Fee + f.StampTax)
			// §2026-09-08 验证②修复：超出成交簿买量的部分（对账来源持仓）无重放成本基准——
			// 旧实现 sellQty=0 → pnl=0 → 一律 wins++，把亏损退出伪造成"胜"并吞掉已实现盈亏。
			// 改用当前实盘账本成本 pricing；账本亦无该持仓（已全仓卖光）则放弃定价，不计胜/负
			// 与已实现盈亏——无基准的退出不应被当成结果计数。
			extra := f.Qty - sellQty
			pricable := sellQty > 0
			if extra > 0 {
				if pc, ok := posCost[f.Code]; ok {
					sellPnl += (f.Price - pc) * float64(extra)
					pricable = true
				}
			}
			if pricable {
				realized += sellPnl
				if sellPnl >= 0 {
					wins++
				} else {
					losses++
				}
			}
			// 战法标签：卖出单无内嵌战法时沿用买入时状态，空回退 manual。
			k := ps.strategy
			if k == "" {
				k = "manual"
			}
			sellStat := statFor(k)
			sellStat.Sells += amt
			if pricable {
				sellStat.Realized += sellPnl // 无成本基准的退出不计入战法盈亏
			}
			sellStat.Count++
			ps.qty -= sellQty // 重放扣减持仓量（可为 0，不删除状态以便后续同码成交）
		}
	}

	// 浮动盈亏 = Σ（最新市值 − 持仓量×成本价）；市值取最近一次网关对账快照的 Amount。
	unrealized := 0.0
	for _, p := range positions {
		unrealized += p.Amount - float64(p.Qty)*p.CostPrice
	}

	// §F9（2026-10-26）：流水分页读取。默认仍是最新 100 笔（保持旧行为），
	// 但 page/page_size 可继续向更早翻，响应带 total/total_pages/has_more，
	// 不再让第 101 笔静默消失。English: page/page_size paging over newest-first fills.
	page, pageSize := parsePageParams(r, 100, 500)
	total := len(fills)
	fromNewest := (page - 1) * pageSize
	lo := total - fromNewest - pageSize
	if lo < 0 {
		lo = 0
	}
	hi := total - fromNewest - 1
	hasMore := fromNewest+pageSize < total
	outFills := make([]map[string]interface{}, 0, pageSize)
	for i := hi; i >= lo && i >= 0; i-- {
		f := fills[i]
		// 标签策略：买入直接从 signal_id 解析；卖出沿用重放状态里的入场战法；兜底 manual。
		strat := stratState[f.Code]
		tag := "manual"
		if f.Side == "买入" {
			tag = qmtStrategyOf(f.SignalID)
		} else if strat != nil && strat.strategy != "" {
			tag = strat.strategy
		}
		outFills = append(outFills, map[string]interface{}{
			// §FILL-AMEND（2026-09-23）id 是勘误入口的定位锚：前端提交勘误只带 fill_id，
			// 锚点（trade_id/复合键）由服务端从原始行读出——不给 id 就没有逐笔改判入口。
			"id":       f.ID,
			"order_id": f.OrderID, "code": f.Code, "side": f.Side, "price": f.Price,
			"qty": f.Qty, "amount": f.Amount, "traded_at": f.TradedAt,
			"signal_id": f.SignalID, "strategy": tag,
			// §SIGNAL-PRICE-DERIVE（2026-12-03）：成交侧的信号四列原样透传。前端按
			// signal_price_source 决定显示数字还是「—」（missing 绝不画 0.00）。
			"signal_price":        f.SignalPrice,
			"signal_label":        f.SignalLabel,
			"signal_kind":         f.SignalKind,
			"signal_price_source": f.SignalPriceSource,
			// §F1：费用腿回显——此前 trades 含费重算但流水不展示 fee/stamp_tax，
			// 前端对不上账时无从核对；RealFills 现已带回两列。
			"fee": f.Fee, "stamp_tax": f.StampTax,
			// §FILL-AMEND 勘误回显：side 已是**生效方向**（RealFills 走 fills_effective 视图），
			// orig_side 保留柜台原始方向；amended=true 时前端把这一行标成"人工改判"，
			// 避免下一个读账的人按原始方向去核对柜台回单却找不到差异来源。
			"orig_side":    f.OrigSide,
			"amended":      f.AmendID > 0,
			"amend_id":     f.AmendID,
			"amend_reason": f.AmendReason,
			"amend_key":    f.AmendKey,
			"trade_id":     f.TradeID,
		})
	}

	// 按战法名排序输出统计列表（含胜率与已实现盈亏）。
	stratList := make([]map[string]interface{}, 0, len(byStrat))
	names := make([]string, 0, len(byStrat))
	for k := range byStrat {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		st := byStrat[k]
		stratList = append(stratList, map[string]interface{}{
			"strategy":     k,
			"buys":         math.Round(st.Buys*100) / 100,
			"sells":        math.Round(st.Sells*100) / 100,
			"realized_pnl": math.Round(st.Realized*100) / 100,
			"trade_count":  st.Count,
		})
	}
	setPaginationHeaders(w, total, page, pageSize)
	totalPages := 0
	if pageSize > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	// §REAL-TCA（2026-12-11）：当日实盘成交 TCA（信号价 → 成交价的 bp 偏离 + 信号到成交延迟）。
	// 只算**当日**，只读 fills_effective；读失败不去打断整个成交页（降级为缺席，前端显示"读数未知"），
	// 但绝不会伪造 0 bp——RealTCA 用指针字段，无样本时序列化即为缺席。
	tca, tcaErr := db.RealFillSlippage(cntime.DayOf(cntime.Now()), uid)
	tcaOut := interface{}(nil)
	if tcaErr == nil && tca != nil {
		tcaOut = tca
	}
	writeJSON(w, 200, map[string]interface{}{
		"summary": map[string]interface{}{
			"realized_pnl":   math.Round(realized*100) / 100,
			"unrealized_pnl": math.Round(unrealized*100) / 100,
			"total_pnl":      math.Round((realized+unrealized)*100) / 100,
			"trade_count":    len(fills),
			"wins":           wins,
			"losses":         losses,
		},
		"by_strategy": stratList,
		"tca":         tcaOut, // §REAL-TCA：nil 表示当日 TCA 不可得（读库失败），与"无样本"由字段区分
		"fills":       outFills,
		"pagination": map[string]interface{}{
			"page":        page,
			"page_size":   pageSize,
			"total":       total,
			"total_pages": totalPages,
			"has_more":    hasMore,
		},
	})
}

// tradableLiveFor §POSITION-LAYER A6-6（2026-12-02 owner D3）：该账号能否实盘这只资产。
//
//	① 资产默认可实盘（`assetclass.SpecOf(...).TradableLive`：A 股 true、黄金类 false）；
//	② 该账号自己开了黄金实盘（`qmt.gold_live_enabled`，缺省 false）；
//	③ 该 uid 在平台白名单（`rules.runtime.gold_live_approved_uids`，缺省空表）。
//
// 与引擎侧 `Engine.tradableLiveFor` 是**同一套判据的两处入口**（一个判手动单、一个判自动单），
// 参数顺序/语义必须逐字相同；门禁 §290 有一条等值锁盯着这件事。
// 非黄金资产不看 ②③：今天的行为一字不变（§274 的个股路径不受影响）。
func (s *Server) tradableLiveFor(uid, code, name string) bool {
	goldLive := s.cfg != nil && uid != "" &&
		s.cfg.GoldLiveEnabledFor(uid) && s.cfg.GoldLiveApprovedFor(uid)
	// B9：与引擎问同一个集合（持仓层单点），不许在这里再写一份"黄金类就放/就拦"。
	return book.AllowedAssetsOf(goldLive)[assetclass.SpecOf(code, name).Class]
}
