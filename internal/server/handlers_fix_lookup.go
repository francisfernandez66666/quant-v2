package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/store"
	"sort"
	"strconv"
	"strings"
	"time"
)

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
