// B5 研究候选审批端点：GET 候选列表 / POST 审批(应用) / POST 驳回。
package server

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/store"
	"strconv"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/research"
	"time"
)

// handleResearchFactors 处理 GET /api/research/factors：返回全部已注册因子的元数据
// （ID / 中文名 / 大类 / 一句话解释），供前端自动研究页把因子规则渲染成可读文案。
// 由后端 `factor` 库直接提供，前端无需硬编码维护两份映射。
// （handleResearchFactors serves GET /api/research/factors — metadata for every registered factor
// (ID / Chinese name / category / one-line description), so the auto-research page can render factor
// rules as readable text. Sourced directly from the factor registry; the frontend keeps no duplicate map.）
func (s *Server) handleResearchFactors(w http.ResponseWriter, r *http.Request) {
	defs := factor.All()
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		out = append(out, map[string]any{
			"id":   d.ID,
			"name": d.Name,
			"cat":  d.Cat.CategoryName(),
			"desc": d.Desc,
		})
	}
	writeJSON(w, 200, map[string]any{"factors": out})
}

// handleResearchProgress 处理 GET /api/research/progress：返回研究库数据加载与研究任务进度。
// 统计：股票总数、行情覆盖天数/行数、财务覆盖、候选数、研究池可用股票数。
// 前端自动研究页据此渲染进度条（数据准备度）与候选产出状态。
// （handleResearchProgress serves GET /api/research/progress — the research DB data-loading and
// research-task progress: stock counts, daily coverage, financial coverage, candidate counts and
// how many stocks are research-ready. The auto-research page renders progress bars from this.）
// §2026-10-24 研究进度快照：接口含多次全表统计（daily 数百万行），冷缓存可达数十秒。
// 处理原则：每 Server 独立缓存（不用包级全局，避免测试/多实例串台）+ 落盘快照 +
// stale-while-revalidate + 单飞重算。进度只用于展示，不参与交易决策，允许短时间旧值。
const researchProgressTTL = 5 * time.Minute

// researchProgressSnapshotFile 快照文件名（研究目录下；无 researchDir 时不落盘）。
const researchProgressSnapshotFile = "research_progress_snapshot.json"

// researchProgressSnapshot 落盘结构。
type researchProgressSnapshot struct {
	AsOf time.Time      `json:"as_of"`
	Body map[string]any `json:"body"`
}

// researchProgressPath 快照路径；未配置研究目录返回空串。
func (s *Server) researchProgressPath() string {
	if s.researchDir == "" {
		return ""
	}
	return filepath.Join(s.researchDir, researchProgressSnapshotFile)
}

// loadResearchProgressSnapshot 读取落盘快照；缺失/损坏返回 false。
func (s *Server) loadResearchProgressSnapshot() (map[string]any, time.Time, bool) {
	p := s.researchProgressPath()
	if p == "" {
		return nil, time.Time{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil || len(raw) == 0 {
		return nil, time.Time{}, false
	}
	var snap researchProgressSnapshot
	if json.Unmarshal(raw, &snap) != nil || snap.Body == nil {
		return nil, time.Time{}, false
	}
	at := snap.AsOf
	if at.IsZero() {
		if st, serr := os.Stat(p); serr == nil {
			at = st.ModTime()
		}
	}
	return snap.Body, at, true
}

// saveResearchProgressSnapshot 原子写快照（临时文件 + rename），失败只记日志。
func (s *Server) saveResearchProgressSnapshot(body map[string]any, at time.Time) {
	p := s.researchProgressPath()
	if p == "" || body == nil {
		return
	}
	raw, err := json.MarshalIndent(researchProgressSnapshot{AsOf: at, Body: body}, "", " ")
	if err != nil {
		log.Printf("[research] progress 快照序列化失败: %v", err)
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		log.Printf("[research] progress 快照写入失败: %v", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		log.Printf("[research] progress 快照替换失败: %v", err)
		_ = os.Remove(tmp)
	}
}

// progressResponse 复制一份响应并附上快照时间/是否旧值（增量字段，前端可忽略）。
func progressResponse(body map[string]any, at time.Time, stale bool) map[string]any {
	out := make(map[string]any, len(body)+2)
	for k, v := range body {
		out[k] = v
	}
	if !at.IsZero() {
		out["as_of"] = at.Format(time.RFC3339)
	}
	out["stale"] = stale
	return out
}

// startResearchProgressCompute 单飞启动一次后台重算；已有重算在跑时直接返回。
func (s *Server) startResearchProgressCompute() {
	if s.researchDB == nil {
		return
	}
	s.researchProgressMu.Lock()
	if s.researchProgressComputing {
		s.researchProgressMu.Unlock()
		return
	}
	if s.researchProgressBody != nil && time.Since(s.researchProgressAt) < researchProgressTTL {
		s.researchProgressMu.Unlock()
		return
	}
	done := make(chan struct{})
	s.researchProgressComputing = true
	s.researchProgressDone = done
	s.researchProgressMu.Unlock()

	go func() {
		body, err := s.computeResearchProgress()
		s.finishResearchProgressCompute(body, err, done)
	}()
}

// finishResearchProgressCompute 收口一次重算：成功才更新缓存并落盘；无论成败都释放单飞闸。
func (s *Server) finishResearchProgressCompute(body map[string]any, err error, done chan struct{}) {
	now := time.Now()
	s.researchProgressMu.Lock()
	s.researchProgressComputing = false
	if err == nil && body != nil {
		s.researchProgressBody = body
		s.researchProgressAt = now
	}
	if s.researchProgressDone == done {
		close(done)
		s.researchProgressDone = nil
	}
	s.researchProgressMu.Unlock()
	if err != nil {
		log.Printf("[research] progress 计算失败: %v", err)
		return
	}
	if body != nil {
		s.saveResearchProgressSnapshot(body, now)
	}
}

// WarmResearchProgress 启动后延迟预热一次进度快照（不阻塞启动）。
// 目的：避免部署后第一位打开自动研究页的用户吃到 40s 冷算；已有新鲜缓存则跳过。
func (s *Server) WarmResearchProgress(delay time.Duration) {
	if s.researchDB == nil {
		return
	}
	start := func() {
		s.researchProgressMu.Lock()
		fresh := s.researchProgressBody != nil && time.Since(s.researchProgressAt) < researchProgressTTL
		s.researchProgressMu.Unlock()
		if !fresh {
			s.startResearchProgressCompute()
		}
	}
	if delay <= 0 {
		start()
		return
	}
	time.AfterFunc(delay, start)
}

// handleResearchProgress 处理 GET /api/research/progress：返回研究库数据加载与研究任务进度。
// 统计：股票总数、行情覆盖天数/行数、财务覆盖、候选数、研究池可用股票数。
// 前端自动研究页据此渲染进度条（数据准备度）与候选产出状态。
func (s *Server) handleResearchProgress(w http.ResponseWriter, r *http.Request) {
	if s.researchDB == nil {
		writeError(w, 503, "研究库未接入")
		return
	}

	// 1) 内存缓存：新鲜直接回；旧值先回并触发后台重算（stale-while-revalidate）。
	s.researchProgressMu.Lock()
	if body := s.researchProgressBody; body != nil {
		at := s.researchProgressAt
		if time.Since(at) < researchProgressTTL {
			s.researchProgressMu.Unlock()
			writeJSON(w, 200, progressResponse(body, at, false))
			return
		}
		s.researchProgressMu.Unlock()
		s.startResearchProgressCompute()
		writeJSON(w, 200, progressResponse(body, at, true))
		return
	}
	s.researchProgressMu.Unlock()

	// 2) 没有内存值：尝试落盘快照；有旧快照先回，再后台重算。
	if body, at, ok := s.loadResearchProgressSnapshot(); ok {
		s.researchProgressMu.Lock()
		if s.researchProgressBody == nil {
			s.researchProgressBody = body
			s.researchProgressAt = at
		}
		body = s.researchProgressBody
		at = s.researchProgressAt
		s.researchProgressMu.Unlock()
		s.startResearchProgressCompute()
		writeJSON(w, 200, progressResponse(body, at, true))
		return
	}

	// 3) 既无缓存也无快照：若已有重算在跑，等它结束；否则同步算一次（首个请求仍可能慢，
	//    但结果会落盘，后续请求走快照/缓存；部署侧用 WarmResearchProgress 预热）。
	s.researchProgressMu.Lock()
	if s.researchProgressComputing {
		done := s.researchProgressDone
		s.researchProgressMu.Unlock()
		if done != nil {
			<-done
		}
		s.researchProgressMu.Lock()
		body := s.researchProgressBody
		at := s.researchProgressAt
		s.researchProgressMu.Unlock()
		if body != nil {
			writeJSON(w, 200, progressResponse(body, at, false))
			return
		}
		writeError(w, 500, "研究进度计算失败，请稍后重试")
		return
	}
	done := make(chan struct{})
	s.researchProgressComputing = true
	s.researchProgressDone = done
	s.researchProgressMu.Unlock()

	body, err := s.computeResearchProgress()
	s.finishResearchProgressCompute(body, err, done)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.researchProgressMu.Lock()
	at := s.researchProgressAt
	s.researchProgressMu.Unlock()
	writeJSON(w, 200, progressResponse(body, at, false))
}

// computeResearchProgress 真正的统计逻辑（纯计算，不写 ResponseWriter）。
// 所有错误向上返回，由 handler/异步重算决定如何呈现。
func (s *Server) computeResearchProgress() (map[string]any, error) {
	db := s.researchDB
	stocks, err := db.StockCodes()
	if err != nil {
		return nil, err
	}
	nStocks := len(stocks)

	// 行情覆盖：近一年有日线的股票数（研究可用的有效池）+ daily 总行数
	dailyRows, err := db.Count("daily", "")
	if err != nil {
		return nil, err
	}
	// 研究池：近一年（约 244 个交易日）有行情的股票数
	ready := 0
	if nStocks > 0 {
		ready, err = db.ReadyStockCount()
		if err != nil {
			return nil, err
		}
	}
	// 财务覆盖（近一年有财报的股票数，作为因子可用性代理）
	fin, err := db.Count("fina_indicator", "")
	if err != nil {
		return nil, err
	}
	// 候选产出
	cands, err := db.ListCandidates("")
	if err != nil {
		return nil, err
	}
	applied, proposed := 0, 0
	for _, c := range cands {
		switch c.Status {
		case "applied":
			applied++
		case "proposed":
			proposed++
		}
	}

	// 覆盖比例：研究池就绪 = 近一年有行情的股票 / 总股票
	readyPct := 0.0
	if nStocks > 0 {
		readyPct = float64(ready) / float64(nStocks)
	}
	log.Printf("[research] progress: stocks=%d ready=%d daily_rows=%d fin=%d cands=%d", nStocks, ready, dailyRows, fin, len(cands))
	// §数据源标识：前端徽标展示「同花顺（新）/ baostock」
	ds := "baostock"
	if s.cfg != nil {
		if ps := s.cfg.Get().Data.PrimarySource; ps == "hithink" { // §0925EVE-D1：字段裸读改加锁访问器
			ds = "同花顺（新）"
		}
	}
	// 汇总研究进度统计并返回：各数据源覆盖量、就绪比、候选/已应用数。
	return map[string]any{
		"stocks":       nStocks,
		"ready_stocks": ready,
		"ready_pct":    readyPct,
		"daily_rows":   dailyRows,
		"fin_rows":     fin,
		"candidates":   len(cands),
		"applied":      applied,
		"proposed":     proposed,
		"db_attached":  true,
		"data_source":  ds,
		"scheduler":    s.schedulerState(),
	}, nil
}

// handleSchedulerStatus 处理 GET /api/scheduler/status：读取 researchd 每 30s 写入的
// scheduler_status.json 可见性快照，让前端直接回答"为何卡排队"（禁用/交易时段/内存闸门/槽位占用/队列空）。
// 文件不存在时回退为"未知"，避免前端误判。English: returns researchd's visibility snapshot so the
// UI can explain why tasks are queued without server logs.
func (s *Server) handleSchedulerStatus(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.researchDir, "scheduler_status.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		writeJSON(w, 200, map[string]any{
			"ok":     false,
			"reason": "尚未获取到调度状态：researchd 未运行或未到首次写入（请确认 quant-research 服务已启动，且与 quant 共用同一 QUANT_DATA_DIR）",
		})
		return
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "调度状态解析失败"})
		return
	}
	st["ok"] = true
	writeJSON(w, 200, st)
}

// handleResearchEventFactor 处理 GET /api/research/event-factor：返回 §ENH-4 事件因子检验
// 报告（cmd/research event-layers 落盘的 event_factor_report.json，FactorReport 数组）。
// 未生成时返回 {exists:false}，前端事件因子卡显示引导语，不报 500。
// English: serves the event-factor validation report produced by the research CLI.
func (s *Server) handleResearchEventFactor(w http.ResponseWriter, r *http.Request) {
	raw, err := os.ReadFile(filepath.Join(s.researchDir, "event_factor_report.json"))
	if err != nil || len(raw) == 0 {
		writeJSON(w, 200, map[string]any{"exists": false})
		return
	}
	// 体积守卫：逐日 IC 行可能很大，超 4MB 视为异常文件，按未生成处理并透传标记。
	if len(raw) > 4*1024*1024 {
		writeJSON(w, 200, map[string]any{"exists": false, "too_large": true})
		return
	}
	// 重序列化前校验 JSON 合法性，防被外部工具写坏导致前端 JSON.parse 崩。
	var check any
	if json.Unmarshal(raw, &check) != nil {
		writeJSON(w, 200, map[string]any{"exists": false, "corrupt": true})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(raw)
}

// handleResearchTaskLog 处理 GET /api/research/task/{id}/log：读取 researchd 为每条研究任务
// 落盘的 task_logs/task_<id>.log（子进程 stdout/stderr），让前端直接查看回测/研究日志，
// 无需 SSH 翻服务器。文件不存在时返回 exists=false。English: serves the per-task log file so the
// UI can show backtest/research output without server access.
func (s *Server) handleResearchTaskLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, 400, "missing id")
		return
	}
	logPath := filepath.Join(s.researchDir, "task_logs", "task_"+id+".log")
	raw, err := os.ReadFile(logPath)
	if err != nil {
		writeJSON(w, 200, map[string]any{"exists": false, "log": ""})
		return
	}
	// 限制返回体积：超过 200KB 只取末尾，避免一次性拖垮前端/接口。
	const maxBytes = 200 * 1024
	if len(raw) > maxBytes {
		raw = raw[len(raw)-maxBytes:]
	}
	writeJSON(w, 200, map[string]any{"exists": true, "log": string(raw)})
}

// schedulerState 读取 research_state.json 的最近步骤结果（阶段2.4 状态上报）：
// 返回 {day, step_index, done, last_step, last_status, last_error, last_at}；文件缺失返回 null。
// 前端自动研究页据此展示「夜间作业最近一步：discover_factors / done|error|timeout」，
// 杜绝"dataload 卡 21h、step_index 停在 0"这类静默故障无感知。
// English: reads the latest step outcome from research_state.json ({day, step_index, done, last_step,
// last_status, last_error, last_at}); null when absent. The auto-research page shows it so silent
// stalls (a dataload once hung 21h with step_index stuck at 0) become visible.
func (s *Server) schedulerState() map[string]any {
	if s.researchDir == "" {
		return nil // 未配置研究目录
	}
	b, err := os.ReadFile(filepath.Join(s.researchDir, "research_state.json"))
	if err != nil {
		return nil // 无状态文件
	}
	var st map[string]any
	if json.Unmarshal(b, &st) != nil {
		return nil // 状态文件损坏按缺失处理
	}
	return st
}

// resolveCandidatesAdjBasis §ADJ-DYN-BASIS 在候选列表请求边界刷新当前动态口径
// （data_versions scope=ths_adj_factor）；失败时清空当前值并返回错误（fail-closed）。
// 同步返回 tail_seq 供前端展示，绝不拿静态基线常量冒充当前完整 tag。
func resolveCandidatesAdjBasis(db *store.DB) (curTag, dataVersion string, tailSeq int64, basisErr string) {
	if err := research.RefreshAdjBasis(db); err != nil {
		return "", "", 0, err.Error()
	}
	cur, ok := research.CurrentAdjBasis()
	if !ok || cur.Tag == "" {
		return "", "", 0, research.ErrAdjBasisUnavailable.Error()
	}
	curTag, dataVersion = cur.Tag, cur.DataVersion
	if dv, err := db.ActiveDataVersion("ths_adj_factor"); err == nil {
		tailSeq = dv.TailSeq
	}
	return curTag, dataVersion, tailSeq, ""
}

// handleResearchCandidates 处理 GET /api/research/candidates：列出候选（默认全部）。
// （handleResearchCandidates lists research candidates, optionally filtered by status.）
func (s *Server) handleResearchCandidates(w http.ResponseWriter, r *http.Request) {
	if s.researchDB == nil {
		writeError(w, 503, "研究库未接入")
		return
	}
	status := r.URL.Query().Get("status")
	cands, err := s.researchDB.ListCandidates(status)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	// §ADJ-DYN-BASIS：候选列表顶层透出当前完整动态口径 tag / data_version / tail_seq，
	// 未解析时 fail-closed 暴露 basis_resolution_error；候选级同时带当前 tag 与 stale 判定。
	curTag, curDV, tailSeq, basisErr := resolveCandidatesAdjBasis(s.researchDB)
	// 通用回测证据（§8.6-B / §PATTERN-CAND-CARD）：factor 候选看 B4 回填的 avg_excess；
	// pattern 候选的回放结果在任务行 result_text/result_num——统一按"两类型最新任务是否 done"
	// 判定已测，把回放汇总文本与结果数值附带给前端展示；Num 来自 best.ResultNum，
	// 供前端 realBacktestExcess 判断回放是否产出真超额（0 表示只有报告、无数值）。
	type btEvidence struct {
		Done bool    `json:"backtest_done"`
		Text string  `json:"backtest_result_text,omitempty"`
		Num  float64 `json:"result_num"`
	}
	evid := map[int64]btEvidence{}
	for _, c := range cands {
		var best *store.ResearchTask
		for _, typ := range []string{store.TaskBacktestCandidate, store.TaskBacktestStrategy} {
			t, err := s.researchDB.LatestTaskByRef(typ, c.ID)
			if err == nil && t != nil && (best == nil || t.ID > best.ID) {
				best = t
			}
		}
		if best != nil && best.Status == store.TaskDone {
			evid[c.ID] = btEvidence{Done: true, Text: best.ResultText, Num: best.ResultNum}
		}
	}
	out := make([]map[string]any, 0, len(cands))
	for _, c := range cands {
		// §PATTERN-CAND-CARD：补 guard/params/fidelity 供形态候选卡渲染证据与输入保真水印；
		// avg_excess 保持原值透传（不做重算/推断），缺测时它就是 0，与前端「未测」一致。
		stale := c.AdjBasis != "" && (curTag == "" || c.AdjBasis != curTag)
		m := map[string]any{
			"id": c.ID, "kind": c.Kind, "status": c.Status,
			"factors": c.Factors, "weights": c.Weights, "metric": c.Metric,
			"ic_mean": c.ICMean, "ir": c.IR, "avg_excess": c.AvgExcess,
			"horizon": c.Horizon, "reason": c.Reason, "created_at": c.CreatedAt,
			"guard": c.Guard, "params": c.Params, "fidelity": c.Fidelity,
			// §ADJ-DYN-BASIS 候选级当前口径字段（与列表顶层同源；优先级供前端视图直接消费）。
			"adj_basis_current": curTag, "adj_data_version": curDV,
			"adj_basis_data_version": curDV, "adj_tail_seq": tailSeq,
			"stale_adj_basis": stale,
			// §5.17.3 自动裁决只读字段（旧响应缺字段前端兼容；不改变人工端点契约）。
			"auto_decision": c.AutoDecision, "auto_decided_at": c.AutoDecidedAt,
			"decision_source": c.DecisionSource, "manual_decided_at": c.ManualDecidedAt,
			"adj_basis_stored": c.AdjBasis, "b4_data_version": c.B4DataVersion,
			"b4_audit_run_id": c.B4AuditRunID, "b4_status": c.B4Status,
			"b4_bad_adj_stocks": c.B4BadAdjStocks, "b4_skipped_events_bad_adj": c.B4SkippedEventsBadAdj,
			"b4_horizon": c.B4Horizon, "b4_completed_at": c.B4CompletedAt,
			"rerun_batch_id": c.RerunBatchID,
		}
		if ev, ok := evid[c.ID]; ok {
			m["backtest_done"] = true
			m["backtest_result_num"] = ev.Num
			if ev.Text != "" {
				m["backtest_result_text"] = ev.Text
			}
		}
		out = append(out, m)
	}
	resp := map[string]any{
		"candidates":             out,
		"adj_basis_current":      curTag,
		"adj_data_version":       curDV,
		"adj_basis_data_version": curDV,
		"adj_tail_seq":           tailSeq,
	}
	if basisErr != "" {
		resp["basis_resolution_error"] = basisErr
	}
	writeJSON(w, 200, resp)
}

// handleResearchApprove 处理 POST /api/research/candidates/{id}/approve：审批通过并应用权重。
// （handleResearchApprove approves a candidate; for weight candidates the set is written
// to applied_rules.json so live strategies pick it up.）
func (s *Server) handleResearchApprove(w http.ResponseWriter, r *http.Request) {
	s.approveCandidate(w, r, "approve")
}

// handleResearchReject 处理 POST /api/research/candidates/{id}/reject：驳回候选。
func (s *Server) handleResearchReject(w http.ResponseWriter, r *http.Request) {
	s.approveCandidate(w, r, "reject")
}

// handleResearchGrayscale 处理 POST /api/research/candidates/{id}/grayscale：
// §Phase2 自动灰度分级——候选进入灰度观察（写 grayscale_rules.json，仅 paper 盘消费，不上实盘）。
func (s *Server) handleResearchGrayscale(w http.ResponseWriter, r *http.Request) {
	s.approveCandidate(w, r, "grayscale")
}

// approveCandidate 审批/驳回候选的公共实现：更新候选状态；审批时按候选类型
// （weights/factor/pattern）写应用配置并热重载引擎，驳回仅改状态。
func (s *Server) approveCandidate(w http.ResponseWriter, r *http.Request, action string) {
	if s.researchDB == nil {
		writeError(w, 503, "研究库未接入")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, 400, "无效 id")
		return
	}
	c, err := s.researchDB.CandidateByID(id)
	if err != nil {
		writeError(w, 404, "候选不存在")
		return
	}
	// §0929LIB-WATCH：战法库已落盘但没能注入运行引擎时的失败原因（在末尾响应里如实回报，
	// 审批"通过"不等于实盘"换上了"；版本戳轮询会在库重新可读后自动重试）。
	var reloadErr error
	switch action {
	case "approve", "reject":
		// §AUTO-ADJUDICATE：人工与自动共用统一审批服务 DecideCandidate（不复制 Apply 副作用逻辑）。
		req := research.DecisionRequest{
			CandidateID: id,
			Action:      research.DecisionAction(action),
			Source:      "manual",
		}
		res, derr := research.DecideCandidate(s.researchDB, s.researchDir, req)
		if derr != nil {
			writeError(w, 500, derr.Error())
			return
		}
		if res.ReloadRequired {
			reloadErr = s.reloadLibraries()
		}
		log.Printf("[research] 候选 #%d 人工%s完成 %s -> %s", id, action, res.OldStatus, res.NewStatus)
	case "grayscale":
		// §Phase2 自动灰度分级：仅 factor/pattern 支持；写入灰度库（paper 观察），不改实盘。
		// English: Phase-2 grayscale — factor/pattern only; enters the grayscale library (paper observation),
		// the live 8a/8b injection is untouched.
		if c.Kind != "factor" && c.Kind != "pattern" {
			writeError(w, 400, "灰度仅支持 factor/pattern 候选（kind="+c.Kind+"）")
			return
		}
		if err := research.ApplyGrayscale(s.researchDir, c); err != nil {
			writeError(w, 500, "写入灰度库失败: "+err.Error())
			return
		}
		if err := s.researchDB.UpdateCandidateStatus(id, research.StatusGrayscale); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		// §Phase3 paper A/B 对照组：为灰度候选开立独立规则池并标记 B 组，
		// 与回测最优（A 组）并行实测。池 key 与库规则同规则（fac_<id>/pat_<id>）。
		// English: Phase-3 paper A/B — carve a dedicated rule pool for the grayscale candidate and tag
		// it group B, running head-to-head against the backtest champion (group A). Pool key follows
		// the library-rule convention (fac_<id>/pat_<id>).
		if pe := s.paperEngineFor(requestUserID(r)); pe != nil {
			poolKey := "fac_" + strconv.FormatInt(id, 10)
			if c.Kind == "pattern" {
				poolKey = "pat_" + strconv.FormatInt(id, 10)
			}
			pe.EnsurePool(poolKey)
			pe.SetPoolABGroup(poolKey, "B")
		}
		log.Printf("[research] 候选 #%d 进入灰度观察（paper 盘，B 组对照）", id)
	}
	// §0929LIB-WATCH：字段形状稳定——reload_error 恒在（成功为空串），前端可无条件判
	// "这次审批有没有真的把战法换到运行中的引擎上"。
	writeJSON(w, 200, map[string]string{"status": "ok", "reload_error": errText(reloadErr)})
}

// handleStrategySnapshots §WS-H C2：GET /api/research/strategies/snapshots —— 列出历史参数快照
// （applied_*.json / grayscale_rules.json 的写前自动快照，最新在前），前端回滚选择用。
// English: WS-H C2 — lists historical strategy-parameter snapshots (newest first) for rollback selection.
func (s *Server) handleStrategySnapshots(w http.ResponseWriter, r *http.Request) {
	if s.researchDir == "" {
		writeError(w, 503, "研究目录未接入")
		return
	}
	list, err := research.ListSnapshots(s.researchDir)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"snapshots": list})
}

// handleStrategyRollback §WS-H C2：POST /api/research/strategies/rollback {snapshot_ts}
// —— 从历史快照原子恢复四类策略规则文件，记 opslog 审计。
// 仅管理员可操作。English: WS-H C2 — restores the four strategy-rule files from a historical
// snapshot (atomic), records an opslog audit. Admin only.
func (s *Server) handleStrategyRollback(w http.ResponseWriter, r *http.Request) {
	if s.researchDir == "" {
		writeError(w, 503, "研究目录未接入")
		return
	}
	var req struct {
		SnapshotTS string `json:"snapshot_ts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SnapshotTS == "" {
		writeError(w, 400, "需要 snapshot_ts")
		return
	}
	if err := research.RestoreSnapshot(s.researchDir, req.SnapshotTS); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	log.Printf("[research] 参数回滚到快照 %s（操作者=%s）", req.SnapshotTS, userIDFor(r))
	writeJSON(w, 200, map[string]string{"status": "ok", "snapshot_ts": req.SnapshotTS})
}

// handlePaperResearchReports 处理 GET /api/research/paper-reports?limit=30：夜间信号质量研究
// 报告历史（§D-1 GAP_VERIFY_20260917_PM：paper_research_reports 有写无读补齐读端）。
// 报告正文含全账号 daily/归因聚合（生成侧即跨账号），故端点 admin-only，不做行级过滤——
// 子账号越权在数据内容层就无法隔离（与 §WS-E 敏感管线隔离同一口径）。
// English: serves the nightly paper-research report history. The report payload aggregates
// cross-account daily/attribution data by construction, so the endpoint is admin-only — row
// filtering cannot isolate content anyway (same policy as the §WS-E sensitive pipelines).
func (s *Server) handlePaperResearchReports(w http.ResponseWriter, r *http.Request) {
	if s.researchDB == nil {
		writeError(w, 503, "研究库未接入")
		return
	}
	limit := 30
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	reports, err := s.researchDB.ListPaperResearchReports("", limit)
	if err != nil {
		writeError(w, 500, "读取研究报告失败: "+err.Error())
		return
	}
	// 正文以字符串入库，这里逐行解回对象，前端拿到的就是结构化报告（解失败的行保留原文并标注）。
	out := make([]map[string]any, 0, len(reports))
	for _, rp := range reports {
		item := map[string]any{
			"date": rp.Date, "user_id": rp.UserID, "created_at": rp.CreatedAt,
		}
		var body any
		if err := json.Unmarshal([]byte(rp.Summary), &body); err != nil {
			item["summary_text"] = rp.Summary
		} else {
			item["summary"] = body
		}
		out = append(out, item)
	}
	writeJSON(w, 200, map[string]any{"reports": out, "count": len(out)})
}
