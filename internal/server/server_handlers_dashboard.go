// server_handlers_dashboard.go：自 server.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/report"
)

// handleDataSourceHealth 处理 GET /api/data_source_health：返回各数据源健康探测结果。
// （handleDataSourceHealth returns the probing results of each data source.）
func (s *Server) handleDataSourceHealth(w http.ResponseWriter, r *http.Request) {
	if s.dc == nil {
		writeError(w, http.StatusServiceUnavailable, "data coordinator not wired")
		return
	}
	writeJSON(w, 200, s.dc.HealthCheck())
}

// handleNewsSourceHealth 处理 GET /api/news_source_health：返回新闻资讯源健康探测结果。
// （handleNewsSourceHealth returns the probing results of each news source.）
func (s *Server) handleNewsSourceHealth(w http.ResponseWriter, r *http.Request) {
	if s.dc == nil {
		writeError(w, http.StatusServiceUnavailable, "data coordinator not wired")
		return
	}
	writeJSON(w, 200, s.dc.NewsSourceHealth())
}

// handleDashboard 处理 GET /api/dashboard：返回看板聚合快照。
// 包括新闻事件、热门/利空板块、多空信号、最终信号、L1 评分与做多/做空开关状态；
// 若报表存在则附带统计指标与持仓日志。无数据时返回 waiting_for_data。
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	userID := requestUserID(r)
	data := s.dashFor(userID)
	if data == nil {
		writeJSON(w, 200, map[string]string{"status": "waiting_for_data"})
		return
	}
	resp := map[string]interface{}{
		"news_events":   data.NewsEvents,
		"hot_sectors":   data.HotSectors,
		"bear_sectors":  data.BearSectors,
		"bear_stocks":   data.BearStocks,
		"verified_bull": data.VerifiedBull,
		"verified_bear": data.VerifiedBear,
		"bull_signals":  data.BullSignals,
		"bear_signals":  data.BearSignals,
		"final_signals": data.FinalSignals,
		"l1_score":      data.L1Score,
		"l1_blocked":    data.L1Blocked,
		"long_enabled":  s.longOnFor(userID),
		"auction":       data.Auction, // §同花顺（新）竞价快照（9:15-9:26 窗口内非空）
		"short_enabled": s.shortOnFor(userID),
	}
	if data.Report != nil || s.rpt != nil {
		rpt := data.Report
		if rpt == nil {
			rpt = s.rpt // 落盘缓存不含 Report（json:"-"），回退到持久化报表库
		}
		total, holding, win, wr, avgW, avgL := rpt.Stats()
		resp["report_stats"] = map[string]interface{}{
			"total":        total,
			"holding":      holding,
			"win":          win,
			"win_rate":     wr,
			"avg_win_pct":  avgW,
			"avg_loss_pct": avgL,
			"by_strategy":  rpt.StatsByStrategy(""), // 按战法分组的胜率/盈亏比明细
		}
		resp["report_logs"] = rpt.List()
	}
	writeJSON(w, 200, resp)
}

// longToggleReq 做多开关请求体。
type longToggleReq struct {
	Enabled bool `json:"enabled"` // 是否启用做多
}

// handleLongToggle 处理 POST /api/long/toggle：切换做多开关（按账号持久化）并返回最新状态。
func (s *Server) handleLongToggle(w http.ResponseWriter, r *http.Request) {
	var req longToggleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	userID := s.operatorID()
	if s.cfg != nil {
		// §0929CFG-HIST：多空开关住在独立 KV 键（perUserLongShortKey）上，此前这条通道改坏了
		// 既无写前快照也无字段级审计——开关直接决定引擎收不收信号、做不做空，属于会影响下单方向的
		// 配置面，"谁在什么时候翻的"必须可回溯。
		trace := s.snapshotConfigWrite(userIDFor(r), userID, "longshort")
		cur := s.cfg.GetLongShortConfigFor(userID)
		cur.LongEnabled = req.Enabled
		// §0926E2E-W1B：持久化失败即中止并回 500——不翻运行时开关，避免"内存已开、磁盘没落、
		// 前端显示成功"的半态（重启回退旧值=静默降级）。
		if err := s.cfg.SetLongShortConfigFor(userID, cur); err != nil {
			log.Printf("[server] 账号 %s 做多开关保存失败: %v", userID, err)
			writeError(w, 500, "开关未保存（未落盘，本次不生效）: "+err.Error())
			return
		}
		trace.audit(s)
	}
	if c := s.ctrlFor(userID); c != nil {
		c.SetLongEnabled(req.Enabled)
	}
	log.Printf("[server] 账号 %s 做多开关: %v", userID, req.Enabled)
	writeJSON(w, 200, map[string]bool{"long_enabled": s.longOnFor("")})
}

// handleLongStatus 处理 GET /api/long/status：返回运营数据归属账号当前做多开关状态。
func (s *Server) handleLongStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]bool{"long_enabled": s.longOnFor("")})
}

// shortToggleReq 做空开关请求体。
type shortToggleReq struct {
	Enabled bool `json:"enabled"` // 是否启用做空
}

// handleShortToggle 处理 POST /api/short/toggle：切换做空开关（按账号持久化）并返回最新状态。
func (s *Server) handleShortToggle(w http.ResponseWriter, r *http.Request) {
	var req shortToggleReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	userID := s.operatorID()
	if s.cfg != nil {
		// §0929CFG-HIST：与做多开关腿同姿势——写前快照 + 写后字段级审计（同一本账：perUserLongShortKey）。
		trace := s.snapshotConfigWrite(userIDFor(r), userID, "longshort")
		cur := s.cfg.GetLongShortConfigFor(userID)
		cur.ShortEnabled = req.Enabled
		// §0926E2E-W1B：持久化失败即中止并回 500（与做多开关腿同口径，防"内存已开磁盘没落"半态）。
		if err := s.cfg.SetLongShortConfigFor(userID, cur); err != nil {
			log.Printf("[server] 账号 %s 做空开关保存失败: %v", userID, err)
			writeError(w, 500, "开关未保存（未落盘，本次不生效）: "+err.Error())
			return
		}
		trace.audit(s)
	}
	if c := s.ctrlFor(userID); c != nil {
		c.SetShortEnabled(req.Enabled)
	}
	log.Printf("[server] 账号 %s 做空开关: %v", userID, req.Enabled)
	writeJSON(w, 200, map[string]bool{"short_enabled": s.shortOnFor("")})
}

// handleShortStatus 处理 GET /api/short/status：返回运营数据归属账号当前做空开关状态。
func (s *Server) handleShortStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]bool{"short_enabled": s.shortOnFor("")})
}

// newsShowAllReq 资讯"显示全部"开关请求体。
type newsShowAllReq struct {
	Enabled bool `json:"enabled"` // 是否显示全部资讯
}

// newsShowAllOn 读取引擎"资讯显示全部"开关；未接入引擎时回退默认（关闭）。
func (s *Server) newsShowAllOn(userID string) bool {
	if c := s.ctrlFor(userID); c != nil {
		return c.NewsShowAll()
	}
	return false
}

// handleNewsShowAllToggle 处理 POST /api/news/showall：切换"资讯显示全部"开关。
func (s *Server) handleNewsShowAllToggle(w http.ResponseWriter, r *http.Request) {
	var req newsShowAllReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	userID := requestUserID(r)
	if c := s.ctrlFor(userID); c != nil {
		c.SetNewsShowAll(req.Enabled)
	}
	// §F2-20261114 批次 2.3：A 类补审计的第 5 个（全局资讯开关会改变全站展示面）。
	opslog.Audit("destructive_write", auditActorID(r), "news/showall", "uid="+userID+" enabled="+strconv.FormatBool(req.Enabled))
	log.Printf("[server] 账号 %s 资讯显示全部开关: %v", userID, req.Enabled)
	writeJSON(w, 200, map[string]bool{"news_show_all": s.newsShowAllOn(userID)})
}

// handleEngineInitStatus 处理 GET /api/engine/init-status：返回指定账号的引擎初始化进度。
// 前端登录后轮询该接口显示进度条 + 预计时间。
// English: handles GET /api/engine/init-status — returns the account's engine init progress
// for the frontend login progress bar + ETA.
func (s *Server) handleEngineInitStatus(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil {
		writeJSON(w, 200, map[string]interface{}{
			"initialized": true,
			"stage":       "ready",
			"percent":     100,
			"eta_seconds": 0,
		})
		return
	}
	resp := s.registry.InitStatusJSON(requestUserID(r))
	if resp == nil {
		resp = map[string]interface{}{
			"initialized": false,
			"percent":     0,
			"eta_seconds": 0,
			"stage":       "",
		}
	}
	writeJSON(w, 200, resp)
}

// handleNewsShowAllStatus 处理 GET /api/news/showall：返回"资讯显示全部"开关状态。
func (s *Server) handleNewsShowAllStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]bool{"news_show_all": s.newsShowAllOn(requestUserID(r))})
}

// boardFilterOnFor 返回指定账号的板块过滤三开关（cfg 未装配时回出厂默认：三板块全开）。
func (s *Server) boardFilterOnFor(userID string) config.BoardFilterConfig {
	if s.cfg == nil {
		return config.DefaultBoardFilterConfig()
	}
	return s.cfg.GetBoardFilterConfigFor(userID)
}

// handleBoardFilterStatus 处理 GET /api/board-filter/status（2026-11-10 owner 需求）：
// 返回板块过滤三开关状态（前端 Signals 页兜底过滤与设置页回显共用这一个读数）。
func (s *Server) handleBoardFilterStatus(w http.ResponseWriter, r *http.Request) {
	c := s.boardFilterOnFor(requestUserID(r))
	writeJSON(w, 200, map[string]bool{
		"star_enabled":    c.StarEnabled,
		"chinext_enabled": c.ChiNextEnabled,
		"bse_enabled":     c.BseEnabled,
	})
}

// boardFilterToggleReq 板块过滤开关请求体：board ∈ star|chinext|bse，enabled=目标状态。
type boardFilterToggleReq struct {
	Board   string `json:"board"`
	Enabled bool   `json:"enabled"`
}

// handleBoardFilterToggle 处理 POST /api/board-filter/toggle（2026-11-10 owner 需求）：
// 切换一个板块开关并按账号持久化，返回三开关全量状态。
// 与做多/做空开关同姿势：写前快照 + 写后字段级审计（config_write 面 boardfilter），
// 落库失败即 500 且不翻运行时值（防"内存已开、磁盘没落"半态）。
func (s *Server) handleBoardFilterToggle(w http.ResponseWriter, r *http.Request) {
	var req boardFilterToggleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	userID := requestUserID(r)
	if s.cfg != nil {
		var field string
		switch req.Board {
		case "star":
			field = "StarEnabled"
		case "chinext":
			field = "ChiNextEnabled"
		case "bse":
			field = "BseEnabled"
		default:
			writeError(w, 400, "board 必须是 star|chinext|bse 之一")
			return
		}
		trace := s.snapshotConfigWrite(userIDFor(r), userID, "boardfilter")
		cur := s.cfg.GetBoardFilterConfigFor(userID)
		switch req.Board {
		case "star":
			cur.StarEnabled = req.Enabled
		case "chinext":
			cur.ChiNextEnabled = req.Enabled
		case "bse":
			cur.BseEnabled = req.Enabled
		}
		if err := s.cfg.SetBoardFilterConfigFor(userID, cur); err != nil {
			log.Printf("[server] 账号 %s 板块过滤开关保存失败: %v", userID, err)
			writeError(w, 500, "开关未保存（未落盘，本次不生效）: "+err.Error())
			return
		}
		trace.audit(s)
		log.Printf("[server] 账号 %s 板块过滤开关 %s: %v", userID, field, req.Enabled)
	}
	c := s.boardFilterOnFor(userID)
	writeJSON(w, 200, map[string]bool{
		"star_enabled":    c.StarEnabled,
		"chinext_enabled": c.ChiNextEnabled,
		"bse_enabled":     c.BseEnabled,
	})
}

// handleNewsReanalyze 处理 POST /api/news/reanalyze：手动 LLM 补推。
// 异步执行（拉取+LLM耗时），立即返回 202 表示已触发；结果打印到日志。
func (s *Server) handleNewsReanalyze(w http.ResponseWriter, r *http.Request) {
	// §UAT-D6 每次补推 = 全市场新闻拉取 + LLM 批量调用，按用户 6 次/分钟封顶。
	if !s.userRateLimit(r, "news-reanalyze", 6, time.Minute) {
		rejectRateLimit(w, time.Minute)
		return
	}
	c := s.ctrlFor(requestUserID(r))
	if c == nil {
		writeError(w, 503, "engine not ready")
		return
	}
	// §F2-20261114 D 类幂等：带 client_id 的重复点击在窗口内只触发一次补推
	// （每次补推 = 全市场拉取 + LLM 批量调用，真金白银的成本面）。不带 client_id
	// 走旧路径（rate limit 兜底），不破坏既有契约。
	if cid := r.URL.Query().Get("client_id"); cid != "" {
		if s.newsReanalyzeDedup(requestUserID(r), cid) {
			writeJSON(w, 202, map[string]interface{}{"accepted": true, "dedup": true})
			return
		}
	}
	log.Printf("[server] 触发手动LLM补推")
	writeJSON(w, 202, map[string]interface{}{"accepted": true})
	go func() {
		stat, err := c.ReanalyzeNews()
		if err != nil {
			log.Printf("[server] 补推失败: %v", err)
			return
		}
		log.Printf("[server] 补推完成: 原始%d 个股%d 板块%d IPO%d 一般%d 事件%d",
			stat["raw"], stat["stock"], stat["sector"], stat["ipo"], stat["general"], stat["events"])
	}()
}

// testAttributionReq 单条归因测试请求体：标题 + 可选正文摘要（供 LLM 价值链背景）。
type testAttributionReq struct {
	Title  string `json:"title"`            // 资讯标题
	Digest string `json:"digest,omitempty"` // 正文摘要（可选）
}

// handleNewsTestAttribution 处理 POST /api/news/test-attribution：单条新闻走 Stage2
// 归因测试（含产业链价值传导推导 + 差分事件拆分），返回拆分后的 NewsEvent。
// 用于快速验证"海外自产关键材料→利好国内上游"等归因逻辑是否正确产出个股。
func (s *Server) handleNewsTestAttribution(w http.ResponseWriter, r *http.Request) {
	c := s.ctrlFor(requestUserID(r))
	if c == nil {
		writeError(w, 503, "engine not ready")
		return
	}
	var req testAttributionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeError(w, 400, "title required")
		return
	}
	events, err := c.TestAttribution(req.Title, req.Digest)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if len(events) == 0 {
		writeJSON(w, 200, map[string]interface{}{
			"events": []interface{}{},
			"note":   "无事件产出：可能 LLM 判定中性/无 A 股归因，或 LLM 调用失败",
		})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"events": events})
}

// ── 持仓管理 ──

// createPositionReq 新建持仓请求体：股票代码/名称、方向、策略、开仓价及止盈止损百分比。
type createPositionReq struct {
	Code          string  `json:"code"`                      // 股票代码
	Name          string  `json:"name"`                      // 股票名称
	Direction     string  `json:"direction"`                 // 方向（long/short）
	Strategy      string  `json:"strategy"`                  // 触发策略
	EntryPrice    float64 `json:"entry_price"`               // 开仓价
	TakeProfitPct float64 `json:"take_profit_pct,omitempty"` // 止盈百分比
	StopLossPct   float64 `json:"stop_loss_pct,omitempty"`   // 止损百分比
}

// handleCreatePosition 处理 POST /api/positions：记录一条开仓信号到报表，返回生成的信号 ID。
func (s *Server) handleCreatePosition(w http.ResponseWriter, r *http.Request) {
	var req createPositionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if req.Code == "" || req.EntryPrice <= 0 {
		writeError(w, 400, "code and entry_price required")
		return
	}
	uid := requestUserID(r)
	id := fmt.Sprintf("POS%d", time.Now().UnixNano())
	s.rpt.LogSignal(id, req.Code, req.Name, req.Direction, req.Strategy, req.EntryPrice, req.TakeProfitPct, req.StopLossPct)
	s.rpt.Update(id, func(log *report.ExecLog) { log.UserID = uid })
	writeJSON(w, 201, map[string]string{"id": id})
}

// updatePositionReq 更新持仓请求体：止盈/止损百分比与名称均可选，指针为 nil 表示不修改。
type updatePositionReq struct {
	TakeProfitPct *float64 `json:"take_profit_pct,omitempty"` // 新止盈百分比（nil=不修改）
	StopLossPct   *float64 `json:"stop_loss_pct,omitempty"`   // 新止损百分比（nil=不修改）
	Name          *string  `json:"name,omitempty"`            // 新名称（nil=不修改）
}

// ownsPosition §A2 归属校验：持仓记录属于当前登录用户（或 admin 全权）才可写。
// 此前三写接口（update/delete/exit）只认路径 id 不看归属——任意注册用户可改/删/
// 平仓他人持仓（IDOR）。空 UserID 的系统级记录仅 admin 可动。
// English: ownership gate for the position write APIs — closes an IDOR where any logged-in
// user could mutate another account's positions.
func (s *Server) ownsPosition(r *http.Request, id string) bool {
	u := userFromContext(r)
	if u == nil {
		return false
	}
	if u.Role == auth.RoleAdmin {
		return true
	}
	log := s.rpt.FindBySignalID(id)
	if log == nil {
		return true // 不存在：放行让下游自行处理，不提前泄露存在性
	}
	return log.UserID != "" && log.UserID == u.ID // 空 UserID=系统级记录，仅 admin 可动
}

// handleUpdatePosition 处理 PUT /api/positions/{id}：按 ID 更新持仓的止盈/止损/名称字段。
func (s *Server) handleUpdatePosition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.ownsPosition(r, id) {
		writeError(w, 403, "not your position")
		return
	}
	var req updatePositionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	s.rpt.Update(id, func(log *report.ExecLog) {
		if req.TakeProfitPct != nil {
			log.TakeProfitPct = *req.TakeProfitPct
		}
		if req.StopLossPct != nil {
			log.StopLossPct = *req.StopLossPct
		}
		if req.Name != nil {
			log.Name = *req.Name
		}
	})
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// exitPositionReq 平仓请求体：平仓价格。
type exitPositionReq struct {
	ExitPrice float64 `json:"exit_price"` // 平仓价格
}

// handleDeletePosition 处理 DELETE /api/positions/{id}：软删除指定持仓记录。
func (s *Server) handleDeletePosition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.ownsPosition(r, id) { // §A2
		writeError(w, 403, "not your position")
		return
	}
	s.rpt.Delete(id)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleExitPosition 处理 POST /api/positions/{id}/exit：按平仓价计算盈亏并标记止盈/止损。
func (s *Server) handleExitPosition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.ownsPosition(r, id) { // §A2
		// 越权保护放在最前面：持仓不属于当前账号时直接 403，不再触碰后面的平仓落库。
		writeError(w, 403, "not your position")
		return
	}
	var req exitPositionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// 平仓价必须显式给出且为正数：缺价平仓会让盈亏按 0 计，统计口径直接失真。
	if req.ExitPrice <= 0 {
		writeError(w, 400, "exit_price required")
		return
	}
	s.rpt.LogExit(id, req.ExitPrice, "手动平仓")
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleListPositions 处理 GET /api/positions：返回持仓记录与交易统计指标。
//
// §FIX-20261028-F01（2026-10-29）：本端点此前固定按运营账号返回**全量**运营账本
// （`ListFor("")`），任何登录账号都能读到全部持仓行——UAT 实弹里成员号拿到的行内
// 还带着别人的 user_id。现在默认只看本账号；admin 需要运营全量视角时必须显式带
// `?scope=all`（非 admin 带该参数一律忽略，不报错也不放行）。
// 遗留 `user_id=<空串>` 的旧行按"归属运营账号"处理（读时归一，不做数据迁移）。
// English: scoped to the requester by default; admins opt into the operator-wide view via
// ?scope=all. Legacy rows with empty user_id are attributed to the operator account.
func (s *Server) handleListPositions(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r)
	if uid == "" {
		uid = s.operatorID()
	}
	// 全量视角：仅 admin 且显式 ?scope=all 时开启
	scopeAll := false
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("scope")), "all") {
		if u := userFromContext(r); u != nil && u.Role == auth.RoleAdmin {
			scopeAll = true
		}
	}
	all := s.rpt.ListFor("")
	logs := make([]report.ExecLog, 0, len(all))
	for _, l := range all {
		if scopeAll {
			logs = append(logs, l)
			continue
		}
		owner := strings.TrimSpace(l.UserID)
		if owner == "" {
			owner = s.operatorID() // 遗留全局行归属运营账号
		}
		if owner == uid {
			logs = append(logs, l)
		}
	}
	if scopeAll {
		uid = s.operatorID() // 统计口径与列表口径必须同源
	}
	reportStats := map[string]interface{}{}
	total, holding, win, wr, avgW, avgL := s.rpt.StatsFor(uid)
	reportStats["total"] = total
	reportStats["holding"] = holding
	reportStats["win"] = win
	reportStats["win_rate"] = wr
	reportStats["avg_win_pct"] = avgW
	reportStats["avg_loss_pct"] = avgL
	reportStats["by_strategy"] = s.rpt.StatsByStrategy(uid) // 按账号、按战法分组的胜率明细
	writeJSON(w, 200, map[string]interface{}{
		"positions": logs,
		"stats":     reportStats,
		"scope":     map[bool]string{true: "all", false: "self"}[scopeAll],
	})
}

// ── 策略参数配置 ──

// handleGetStrategyConfig 处理 GET /api/config/strategy：返回全局策略参数配置。
// 战法参数全局共享（多账号一致），不按账号隔离。
// §N-4：响应体含 updated_at（§中-6 版本戳），前端保存时原样回传做写前比对。
func (s *Server) handleGetStrategyConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.cfg.GetStrategyConfig())
}

// handleSetStrategyConfig 处理 POST /api/config/strategy：稀疏 merge 保存全局策略参数配置。
//
// §N-4（2026-09-22 傍晚批 §CFGSMASH）**对外语义变更**：旧实现把 body 反序列化成完整
// StrategyConfig 后全量替换（json 缺键=零值），前端一次加载失败 + 一次整份保存即把五套战法
// 阈值落 0、已落库、重启救不回。现改为「**没传=保留旧值**」的稀疏 merge（逐字段递归，详见
// config.Manager.MergeStrategyConfig）；显式传某个键仍会更新该键（要清 0 请明写 0）。
// §中-6 乐观锁：body 可携带 GET 读到的 updated_at——与服务端当前版本不一致回 409
// （附 current_updated_at，前端提示"配置已被他人更新，请重载"）；不带 = 不比对（兼容脚本直 POST）。
// 端点注释即对外契约：响应回传本次写入后的新 updated_at。
// English: §N-4 — the write is now a SPARSE MERGE ("absent key keeps the stored value", the old
// decode-then-replace-all turned a failed page load + save into zeroed tactics); optional
// optimistic locking via updated_at, mismatch => 409 with current_updated_at.
func (s *Server) handleSetStrategyConfig(w http.ResponseWriter, r *http.Request) {
	// 先解成「顶层键→原始 JSON」而不是 typed struct：typed 解码会把缺失键折叠成零值，
	// 正是本缺陷的成因；RawMessage 保留了"键到底出现过没有"这一稀疏 merge 的唯一判据。
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// §F2-20261114：map 解码写面（无 json tag 可比）→ 显式键白名单，白名单外键如实回报
	// ignored_keys（配置面按设计接受任意键，不能拒绝，但绝不静默吞——09-29 事故同族）。
	// 白名单 = config.StrategyConfig 的 json tag 全集 + updated_at（客户端基线版本键）。
	stashIgnoredKeys(r, unknownMapKeys(body, reflect.TypeOf(config.StrategyConfig{}), "updated_at"))
	// §中-6：取出客户端基线版本（允许缺省=不比对），非法类型宽容忽略而非 400——
	// 版本只是比对输入，不值得为它拒绝一次合法参数写入。
	baseVersion := ""
	if raw, ok := body["updated_at"]; ok {
		var v string
		if err := json.Unmarshal(raw, &v); err == nil {
			baseVersion = v
		}
	}
	// §0929CFG-HIST（P1-2）：战法参数落的是账号级配置文档，此前**全仓只有实盘配置那条通道**
	// 真的做写前快照（config.SnapshotRules 唯一生产调用点在 qmt.go），本通道改坏了只能手工重敲、
	// 且没有任何证据说明是谁在什么时候改的。现在经统一入口落账号账。
	trace := s.snapshotConfigWrite(userIDFor(r), userIDFor(r), "strategy")
	merged, err := s.cfg.MergeStrategyConfig(body, baseVersion)
	if errors.Is(err, config.ErrStrategyVersionConflict) {
		// 后写不覆盖前写：回 409 让管理员重载后再改（静默覆盖=两个人互相"改没了"）。
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":              "战法参数已被其他操作更新（版本不一致），请重新加载后再保存",
			"current_updated_at": merged.UpdatedAt,
		})
		return
	}
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	// 操作留痕：merge 写改了哪些顶层键（不含数值正文，配合配置历史快照可追溯）。
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	opslog.Audit("config_strategy_merge", userIDFor(r), "strategy", fmt.Sprintf("keys=%v version=%s %s", keys, merged.UpdatedAt, trace.detail()))
	// §0929CFG-HIST：字段级 diff 审计（与实盘配置那条通道同一单入口），target 点名落的是账号账。
	trace.audit(s)
	writeJSON(w, 200, map[string]string{"status": "ok", "updated_at": merged.UpdatedAt})
}

// regimeTargetAccount 解析并鉴权 /api/config/regime 的目标账号。
// 缺省 account_id = 当前登录账号；admin 可操作任意账号；普通账号只能操作自己，否则 403。
// English: resolves and authorizes the target account — defaults to the caller; admins may target
// anyone, ordinary accounts only themselves (403 otherwise).
func (s *Server) regimeTargetAccount(w http.ResponseWriter, r *http.Request) (target string, ok bool) {
	u := userFromContext(r)
	if u == nil {
		writeError(w, 401, "unauthorized")
		return "", false
	}
	target = strings.TrimSpace(r.URL.Query().Get("account_id"))
	if target == "" {
		target = u.ID
	}
	if !u.IsAdmin() && target != u.ID {
		opslog.Audit("config_regime_forbidden", u.ID, target, "非管理员尝试读写他人账号 sizing")
		writeError(w, 403, "无权限：只能读写自己的仓位配置")
		return "", false
	}
	return target, true
}

// regimeConfigPayload 组装 GET/POST 的统一回显：账号身份 + effective shadow + 三段配置。
// §A2：无论库里的 shadow 省略还是显式 false/true，回显一律是 effective 布尔值，前端不再猜默认。
// English: shared response — account identity, effective shadow (always explicit), and the three
// config sections; the UI never has to infer the shadow default from a missing key.
func (s *Server) regimeConfigPayload(target string, dedicated bool) map[string]interface{} {
	sc, _ := s.cfg.GetSizingConfigFor(target)
	eff := sc.ShadowOn()
	sc.Shadow = &eff
	// §DYN-T 回显专用：把 T 段填成**区间校验后的生效值**。
	// 只在读侧做（WithTEffective 明确不进写盘路径）：物化回显值一旦落盘，
	// 就等于把今天的出厂默认钉成每个账号的显式配置，日后改默认再也传不下去
	// （`mode`/`max_total_position_pct` 被物化坑过一次，方案 §1.7）。
	// 前端必须按"稀疏提交"配合：只发用户真正改过的键，别把这份回显原样 POST 回来。
	sc = sc.WithTEffective()
	return map[string]interface{}{
		"account_id":          target,
		"sizing_scope":        "account",
		"sizing_has_override": dedicated,
		"enhance":             s.cfg.GetEnhanceConfig(),
		"sizing":              sc,
		"macro_gate":          s.cfg.GetStrategyConfig().MacroGate,
		"concept":             s.cfg.GetConceptConfig(),
	}
}
