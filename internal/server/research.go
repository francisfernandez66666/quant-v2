// B5 研究候选审批端点：GET 候选列表 / POST 审批(应用) / POST 驳回。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/riskmodel"
	"quant-trading-v2/internal/store"
	"strconv"
	"strings"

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
	st, reason, _ := readSchedulerSnapshot(s.researchDir)
	if st == nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": reason})
		return
	}
	writeJSON(w, 200, st)
}

// readSchedulerSnapshot §516 §QUEUE-REASON-UI：读 scheduler_status.json 的**唯一实现**
// （handleSchedulerStatus 与 handleBacktestList 同源）。返回 (快照含 ok=true, 失败原因, 年龄秒)。
// 文件缺失/解析失败 → st=nil + reason 文案（调用方按旧形状回包，不伪造 reason）。
func readSchedulerSnapshot(researchDir string) (map[string]any, string, int64) {
	path := filepath.Join(researchDir, "scheduler_status.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "尚未获取到调度状态：researchd 未运行或未到首次写入（请确认 quant-research 服务已启动，且与 quant 共用同一 QUANT_DATA_DIR）", 0
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, "调度状态解析失败", 0
	}
	st["ok"] = true
	age := int64(1 << 30)
	if ts, ok := st["ts"].(float64); ok && ts > 0 {
		age = cntime.Now().Unix() - int64(ts)
	}
	return st, "", age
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

// parseCandidateEvidence §NONFACTOR-CORE-METRIC（2026-12-28）解析 research_tasks.result_text 里的
// 非因子回放证据包（单行 JSON）。只接受带 t_oos 或 dsr_oos 键的对象；旧摘要文本/畸形 JSON 返回 nil，
// 绝不伪造指标。English: parses non-factor replay evidence JSON; invalid/legacy text returns nil.
func parseCandidateEvidence(text string) map[string]any {
	raw := strings.TrimSpace(text)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return nil
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(raw), &ev); err != nil || ev == nil {
		return nil
	}
	_, hasT := ev["t_oos"]
	_, hasDSR := ev["dsr_oos"]
	if !hasT && !hasDSR {
		return nil
	}
	return ev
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
		Done     bool           `json:"backtest_done"`
		Text     string         `json:"backtest_result_text,omitempty"`
		Num      float64        `json:"result_num"`
		Kind     string         `json:"backtest_result_kind,omitempty"`
		Evidence map[string]any `json:"evidence,omitempty"`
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
			ev := parseCandidateEvidence(best.ResultText)
			// §CAND-EVIDENCE：证据包必须归属当前候选；串候选/非法 JSON 一律 fail-closed。
			if ev != nil {
				if cid, ok := ev["candidate_id"].(float64); ok && int64(cid) > 0 && int64(cid) != c.ID {
					ev = nil
				}
			}
			be := btEvidence{Done: true, Text: best.ResultText, Num: best.ResultNum}
			if ev != nil {
				be.Kind = "evidence"
				be.Evidence = ev
			}
			evid[c.ID] = be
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
			"auto_decision": c.AutoDecision, "auto_decision_reason": c.AutoDecisionReason,
			"auto_decided_at": c.AutoDecidedAt,
			// §CAND-AUDIT-DETAIL：B4 仅因子类适用（唯一口径来自 kind）；非 factor 明确不适用。
			"b4_applicable":   c.Kind == "factor",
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
			if ev.Kind != "" {
				m["backtest_result_kind"] = ev.Kind
			}
			if ev.Text != "" {
				m["backtest_result_text"] = ev.Text
			}
			if ev.Evidence != nil {
				// §NONFACTOR-CORE-METRIC：候选列表透出证据包，前端主指标块据此展示真实 t_oos/DSR_oos，
				// 不再因只读 backtest_result_num/text 而恒显示「未测」。同时顶层复制核心标量兼容既有筛选/卡片。
				m["evidence"] = ev.Evidence
				for _, k := range []string{
					"t_oos", "dsr_oos", "n_oos", "expectancy_oos_pct", "expectancy_2x_cost_pct",
					"wfe", "p_value_bonf", "sharpe_oos", "mdd_oos", "calmar_oos", "win_rate",
					"profit_factor", "holdout_used", "fidelity", "oos_start", "oos_end",
					"tested_combos", "corr_existing", "pbo", "adj_basis_current",
					// §TQ-MTE-CONTROL：多重检验防御读数同步白名单透传（缺字段=未校验，不画 0）。
					"research_contract_id", "n_eff", "high_water_bar", "mte_checked", "sealed_evaluated",
				} {
					if v, ok := ev.Evidence[k]; ok {
						m[k] = v
					}
				}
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

// candidateActionPayload 单条/批量审批动作的附加参数（可选）。
type candidateActionPayload struct {
	// RuleArm 显式条目级 arm 意图（仅 approve 且 factor 接受 live/shadow）。
	RuleArm string
	// UserID 请求者账号（灰度 paper B 组池归属；空则跳过池操作）。
	UserID string
	// Start / End / TopK / MinStocks 回测参数（批量使用默认 20230801）。
	Start     string
	End       string
	TopK      int
	MinStocks int
}

// candidateActionResult 单条动作结果（不携带 HTTP 响应；由调用方决定响应形状）。
type candidateActionResult struct {
	ID             int64  `json:"id"`
	Status         string `json:"status"` // ok | failed | skipped
	OldStatus      string `json:"old_status,omitempty"`
	NewStatus      string `json:"new_status,omitempty"`
	AppliedKind    string `json:"applied_kind,omitempty"`
	ReloadRequired bool   `json:"reload_required,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Error          string `json:"error,omitempty"`
	TaskID         int64  `json:"task_id,omitempty"`
	TaskStatus     string `json:"task_status,omitempty"`
}

// errGrayscaleUnsupported 灰度仅支持 factor/pattern（调用方映射 400 或逐条 skipped）。
var errGrayscaleUnsupported = errors.New("灰度仅支持 factor/pattern 候选")

// applyCandidateAction 单条/批量公共执行器：按 action 复用审批服务/灰度/既有入队函数。
// 不写 HTTP 响应、不直接调用 Apply*；失败时不回滚已成功的其它条目由调用方汇总。
func (s *Server) applyCandidateAction(id int64, action string, payload candidateActionPayload) (candidateActionResult, error) {
	res := candidateActionResult{ID: id}
	if s.researchDB == nil {
		return res, errors.New("研究库未接入")
	}
	c, err := s.researchDB.CandidateByID(id)
	if err != nil {
		return res, err
	}
	switch action {
	case "approve", "reject":
		res.OldStatus = c.Status
		req := research.DecisionRequest{
			CandidateID: id,
			Action:      research.DecisionAction(action),
			Source:      "manual",
			RuleArm:     payload.RuleArm,
		}
		dr, derr := research.DecideCandidate(s.researchDB, s.researchDir, req)
		if derr != nil {
			return res, derr
		}
		// §APPROVED-SWITCH-AUTOBAKE（§446）：人工审批通过（非 shadow）且 auto_switch_enabled 生效（缺省开）时
		// 由 server 单写者把 fac_/pat_ 追加进 admin/facai2026 白名单并排重烘。
		if action == "approve" && payload.RuleArm != "shadow" &&
			(dr.NewStatus == store.CandApproved || dr.NewStatus == store.CandApplied) {
			s.syncApprovedRuleToAccounts(c, "manual_approve")
		}
		// §P1-CLI-APPROVAL-MANUAL-LOCK-MISSING：HTTP 人工否决由单写者立即撤两账号白名单
		// 并排 carrier_urgent；CLI/自动审批由 DecideCandidate 入 G7 撤开关队列统一消费。
		if action == "reject" && (c.Kind == "factor" || c.Kind == "pattern") {
			ruleID := "fac_" + strconv.FormatInt(c.ID, 10)
			if c.Kind == "pattern" {
				ruleID = "pat_" + strconv.FormatInt(c.ID, 10)
			}
			research.SyncRejectedRuleNow(s.cfg, s.auth, ruleID)
		}
		res.Status = "ok"
		res.OldStatus = dr.OldStatus
		res.NewStatus = dr.NewStatus
		res.AppliedKind = dr.AppliedKind
		res.ReloadRequired = dr.ReloadRequired
		return res, nil
	case "grayscale":
		if c.Kind != "factor" && c.Kind != "pattern" {
			return res, errGrayscaleUnsupported
		}
		// §500 §APPROVAL-INTENT-OUTBOX：灰度不再绕过统一审批服务直写状态/灰度库——
		// 经 DecideCandidate(DecisionGrayscale) 走人工锁/意图账/审计同一副作用路径；
		// ApplyGrayscale 幂等（grayscale.go 同 candidate_id 不重复追加）。
		req := research.DecisionRequest{
			CandidateID: id,
			Action:      research.DecisionGrayscale,
			Source:      "manual",
		}
		dr, derr := research.DecideCandidate(s.researchDB, s.researchDir, req)
		if derr != nil {
			return res, derr
		}
		// 展示层 A/B 分组保留在 HTTP 层、于服务成功后执行（不入审批副作用账）。
		if payload.UserID != "" {
			if pe := s.paperEngineFor(payload.UserID); pe != nil {
				poolKey := "fac_" + strconv.FormatInt(id, 10)
				if c.Kind == "pattern" {
					poolKey = "pat_" + strconv.FormatInt(id, 10)
				}
				pe.EnsurePool(poolKey)
				pe.SetPoolABGroup(poolKey, "B")
			}
		}
		res.Status = "ok"
		res.OldStatus = dr.OldStatus
		res.NewStatus = dr.NewStatus
		return res, nil
	case "backtest":
		start := payload.Start
		if start == "" {
			start = "20230801"
		}
		opt := candidateBacktestOptions{Start: start, End: payload.End, TopK: payload.TopK, MinStocks: payload.MinStocks}
		var taskID int64
		var t *store.ResearchTask
		if c.Kind == "pattern" {
			taskID, t, err = s.enqueuePatternCandidateBacktest(id, opt)
		} else {
			p := map[string]any{"start": start}
			if payload.End != "" {
				p["end"] = payload.End
			}
			if payload.TopK > 0 {
				p["top-k"] = payload.TopK
			}
			if payload.MinStocks > 0 {
				p["min-stocks"] = payload.MinStocks
			}
			taskID, t, err = s.enqueueBacktestTask(store.TaskBacktestCandidate, id, p)
		}
		if err != nil {
			return res, err
		}
		res.Status = "ok"
		res.OldStatus = c.Status
		res.NewStatus = c.Status
		res.TaskID = taskID
		res.TaskStatus = "queued"
		if t != nil {
			res.TaskStatus = apiStatusOf(t.Status)
		}
		return res, nil
	}
	return res, fmt.Errorf("未知动作: %s", action)
}

// approveCandidate 审批/驳回/灰度单条实现：解析 body/路径后调用公共执行器并写单条响应。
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
	if _, err := s.researchDB.CandidateByID(id); err != nil {
		writeError(w, 404, "候选不存在")
		return
	}
	// §FUYAO-S3-SHADOW-APPROVAL：approve 支持可选 JSON body {"rule_arm":"shadow"|"live"}。
	// 空 body/ContentLength==0 保持 legacy 行为；非空 body 严格 4KB 上限、拒绝未知字段/
	// 尾随垃圾/多 JSON 值/类型不符（400，不回落 legacy）。reject/grayscale 忽略 body。
	ruleArm := ""
	if action == "approve" && r.Body != nil && r.ContentLength != 0 {
		body := http.MaxBytesReader(w, r.Body, 4096)
		dec := json.NewDecoder(body)
		dec.DisallowUnknownFields()
		var bodyReq struct {
			RuleArm string `json:"rule_arm"`
		}
		if err := dec.Decode(&bodyReq); err != nil {
			if !errors.Is(err, io.EOF) {
				writeError(w, 400, "无效请求体: "+err.Error())
				return
			}
		} else {
			if bodyReq.RuleArm == "" {
				writeError(w, 400, `请求体仅接受 {"rule_arm":"shadow"|"live"}`)
				return
			}
			var extra any
			if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
				if err == nil {
					writeError(w, 400, "请求体只能包含一个 JSON 对象")
				} else {
					writeError(w, 400, "无效请求体: "+err.Error())
				}
				return
			}
			ruleArm = bodyReq.RuleArm
		}
	}
	res, derr := s.applyCandidateAction(id, action, candidateActionPayload{
		RuleArm: ruleArm, UserID: requestUserID(r),
	})
	if derr != nil {
		// arm 校验失败 400、冲突 409；灰度类型不符 400；不存在 404；其余内部错误 500。
		switch {
		case errors.Is(derr, research.ErrRuleArmInvalid),
			errors.Is(derr, research.ErrRuleArmManualOnly),
			errors.Is(derr, research.ErrRuleArmFactorOnly),
			errors.Is(derr, errGrayscaleUnsupported):
			writeError(w, 400, derr.Error())
		case errors.Is(derr, research.ErrRuleArmConflict):
			writeError(w, 409, derr.Error())
		case errors.Is(derr, store.ErrCandidateNotFound):
			writeError(w, 404, "候选不存在")
		default:
			writeError(w, 500, derr.Error())
		}
		return
	}
	// §0929LIB-WATCH：字段形状稳定——reload_error 恒在（成功为空串），前端可无条件判
	// "这次审批有没有真的把战法换到运行中的引擎上"。§FUYAO-S3-SHADOW-APPROVAL：
	// 显式 arm 成功时附加 rule_arm 回显（legacy 请求响应结构保持不变）。
	var reloadErr error
	if res.ReloadRequired {
		reloadErr = s.reloadLibraries()
	}
	resp := map[string]string{"status": "ok", "reload_error": errText(reloadErr)}
	if ruleArm != "" {
		resp["rule_arm"] = ruleArm
	}
	switch action {
	case "approve", "reject":
		log.Printf("[research] 候选 #%d 人工%s完成 %s -> %s", id, action, res.OldStatus, res.NewStatus)
	case "grayscale":
		log.Printf("[research] 候选 #%d 进入灰度观察（paper 盘，B 组对照）", id)
	}
	writeJSON(w, 200, resp)
}

// handleResearchArmTransition 处理 POST /api/research/candidates/{id}/arm：
// §SHADOW-ARM-TRANSITION（§460）已应用 legacy live 条目显式人工转换为条目级 shadow。
func (s *Server) handleResearchArmTransition(w http.ResponseWriter, r *http.Request) {
	const armRoute = "/api/research/candidates/{id}/arm"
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
	if c == nil {
		writeError(w, 404, "候选不存在")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 4096)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var req struct {
		RuleArm           string `json:"rule_arm"`
		ConfirmTransition bool   `json:"confirm_transition"`
	}
	if err := dec.Decode(&req); err != nil {
		writeError(w, 400, "无效请求体（"+armRoute+"）: "+err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, 400, "请求体只能包含一个 JSON 对象")
		return
	}
	if req.RuleArm != "shadow" || !req.ConfirmTransition {
		writeError(w, 400, `请求体仅接受 {"rule_arm":"shadow","confirm_transition":true}`)
		return
	}
	basis, ok := research.CurrentAdjBasis()
	if !ok {
		writeError(w, 503, "复权口径未就绪")
		return
	}
	if err := research.TransitionFactorArm(s.researchDB, s.researchDir, c, basis, req.RuleArm, requestUserID(r)); err != nil {
		switch {
		case errors.Is(err, research.ErrRuleArmManualOnly),
			errors.Is(err, research.ErrRuleArmFactorOnly):
			writeError(w, 400, err.Error())
		case errors.Is(err, research.ErrRuleArmConflict):
			writeError(w, 409, err.Error())
		default:
			writeError(w, 500, err.Error())
		}
		return
	}
	reloadErr := s.reloadLibraries()
	log.Printf("[research] 候选 #%d 条目级 arm 转换为 shadow（保留运行统计）", id)
	writeJSON(w, 200, map[string]string{"status": "ok", "rule_arm": "shadow", "reload_error": errText(reloadErr)})
}

// handleResearchCandidatesBatch 处理 POST /api/research/candidates/batch：
// 校验 action/ids（1..50 个正整数、去重、重复拒绝），逐条调用公共执行器汇总结果，
// 任一 res.ReloadRequired 只触发一次热重载；部分失败不回滚已成功项。
func (s *Server) handleResearchCandidatesBatch(w http.ResponseWriter, r *http.Request) {
	if s.researchDB == nil {
		writeError(w, 503, "研究库未接入")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil {
		writeError(w, 400, "读取请求体失败: "+err.Error())
		return
	}
	if len(raw) > 4096 {
		writeError(w, 400, "请求体过大")
		return
	}
	var req struct {
		Action string  `json:"action"`
		IDs    []int64 `json:"ids"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, 400, "无效请求体: "+err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, 400, "请求体只能包含一个 JSON 对象")
		return
	}
	switch req.Action {
	case "approve", "reject", "grayscale", "backtest":
	default:
		writeError(w, 400, "未知动作（仅 approve/reject/grayscale/backtest）")
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, 400, "ids 不能为空")
		return
	}
	if len(req.IDs) > 50 {
		writeError(w, 400, "ids 最多 50 个")
		return
	}
	seen := make(map[int64]bool, len(req.IDs))
	for _, id := range req.IDs {
		if id <= 0 {
			writeError(w, 400, "ids 必须为正整数")
			return
		}
		if seen[id] {
			writeError(w, 400, "ids 不能重复")
			return
		}
		seen[id] = true
	}
	payload := candidateActionPayload{UserID: requestUserID(r)}
	out := make([]candidateActionResult, 0, len(req.IDs))
	succeeded, failed, skipped := 0, 0, 0
	needReload := false
	for _, id := range req.IDs {
		res, aerr := s.applyCandidateAction(id, req.Action, payload)
		res.ID = id
		if aerr != nil {
			if errors.Is(aerr, errGrayscaleUnsupported) {
				res.Status = "skipped"
				res.Reason = "grayscale_only_factor_pattern"
				skipped++
			} else {
				res.Status = "failed"
				res.Error = aerr.Error()
				failed++
			}
		} else {
			succeeded++
			if res.ReloadRequired {
				needReload = true
			}
		}
		out = append(out, res)
	}
	var reloadErr error
	if needReload {
		reloadErr = s.reloadLibraries()
	}
	resp := map[string]any{
		"action":          req.Action,
		"requested":       len(req.IDs),
		"succeeded":       succeeded,
		"failed":          failed,
		"skipped":         skipped,
		"reload_required": needReload,
		"results":         out,
	}
	if reloadErr != nil {
		resp["reload_error"] = reloadErr.Error()
	}
	writeJSON(w, 200, resp)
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

// handleResearchPortfolioRisk §TQ-RISKMODEL（2026-12-30）：账号级只读组合风险日报。
// 身份只取自登录态（userFromContext）；任何 user/user_id/uid/account 越权或 scope=family 一律 403；
// 未登录 401。缺报告返回 available=false，绝不回落到别的账号或写 0。
func (s *Server) handleResearchPortfolioRisk(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r)
	if u == nil {
		writeError(w, 401, "missing identity")
		return
	}
	day := strings.TrimSpace(r.URL.Query().Get("day"))
	if day == "" {
		day = cntime.DayCompactOf(cntime.Now())
	}
	if len(day) != 8 {
		writeError(w, 400, "invalid day")
		return
	}
	for _, ch := range day {
		if ch < '0' || ch > '9' {
			writeError(w, 400, "invalid day")
			return
		}
	}
	for _, key := range []string{"user", "user_id", "uid", "account"} {
		if v := strings.TrimSpace(r.URL.Query().Get(key)); v != "" && v != u.ID {
			writeError(w, 403, "account scope denied")
			return
		}
	}
	if sc := strings.TrimSpace(r.URL.Query().Get("scope")); sc != "" && sc != "account" {
		writeError(w, 403, "family scope denied")
		return
	}
	alias := riskmodel.UserAliasHash(u.ID)
	unavailable := func() {
		writeJSON(w, 200, map[string]any{
			"available": false, "scope": "account", "user_alias_hash": alias,
			"trade_date": day, "as_of": day, "note": "样本不足·未评估",
		})
	}
	if s.researchDir == "" {
		unavailable()
		return
	}
	reportPath := filepath.Join(s.researchDir, "reports", fmt.Sprintf("portfolio_risk_%s_%s.json", day, alias))
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		// 报告文件缺席时只读同账号 DB 行；无任何行返回 available=false。
		if s.researchDB == nil {
			unavailable()
			return
		}
		row, rerr := s.researchDB.GetPortfolioRiskDaily(day, u.ID)
		if rerr != nil || row == nil {
			unavailable()
			return
		}
		writeJSON(w, 200, map[string]any{
			"available": true, "scope": "account", "user_alias_hash": alias,
			"trade_date": row.TradeDate, "as_of": row.TradeDate,
			"generated_at": row.GeneratedAt, "input_hash": row.InputHash,
			"pred_vol": row.PredVol, "pred_te": row.PredTE, "cvar95": row.CVaR95,
			"scenario_loss_2024_2":    row.ScenarioLoss2024_2,
			"scenario_loss_2026_7":    row.ScenarioLoss2026_7,
			"scenario_loss_2024_8_5":  row.ScenarioLoss2024_8_5,
			"nonlinear_size_exposure": row.NonlinearSizeExposure,
			"liquidity_exposure":      row.LiquidityExposure, "samples": row.Samples,
		})
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		writeError(w, 500, "风险报告解析失败")
		return
	}
	out["scope"] = "account"
	out["user_alias_hash"] = alias
	out["available"] = true
	writeJSON(w, 200, out)
}

// candidateResearchRuleID §APPROVED-SWITCH-AUTOBAKE（§446）：候选类型 → 战法开关 ID。
// English: maps candidate kind to applied strategy switch ID (factor/weights/d1rule → fac_, pattern → pat_).
func candidateResearchRuleID(c *store.Candidate) string {
	if c == nil {
		return ""
	}
	if c.Kind == "pattern" {
		return "pat_" + strconv.FormatInt(c.ID, 10)
	}
	switch c.Kind {
	case "factor", "weights", "d1rule":
		return "fac_" + strconv.FormatInt(c.ID, 10)
	}
	return ""
}

// syncApprovedRuleToAccounts §446：auto_switch_enabled 生效（缺省开，显式 false 关）时自动追加开关；
// server 单写者调 ApplyStrategyAppend。开关关或非白名单类型直接返回，不发生任何写盘。
func (s *Server) syncApprovedRuleToAccounts(c *store.Candidate, actor string) {
	if s == nil || s.cfg == nil || s.auth == nil || c == nil {
		return
	}
	rules := s.cfg.Get()
	if rules == nil || !rules.Research.AutoSwitchOn() {
		return
	}
	ruleID := candidateResearchRuleID(c)
	if ruleID == "" {
		return
	}
	knownSet := s.knownStrategyIDSet()
	known := func(id string) bool { return knownSet[id] }
	for _, uid := range research.SwitchSyncUIDs {
		if _, reason, err := research.ApplyStrategyAppend(s.cfg, s.auth, s.researchDir, actor, uid, ruleID, known); err != nil {
			log.Printf("[research] §APPROVED-SWITCH-AUTOBAKE 追加开关失败 uid=%s rule=%s: %v", uid, ruleID, err)
		} else if reason != "appended" && reason != "unchanged" {
			log.Printf("[research] §APPROVED-SWITCH-AUTOBAKE 跳过 uid=%s rule=%s reason=%s", uid, ruleID, reason)
		}
	}
}

// StartSwitchSyncConsumer §446：周期消费 CLI 写入的待同步队列（5s 节奏；队列空零写）。
// 调用点在 cmd/quant/main.go（紧邻 StartLibraryWatcher）。
func (s *Server) StartSwitchSyncConsumer(ctx context.Context) {
	if s == nil || s.cfg == nil || s.auth == nil {
		return
	}
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				knownSet := s.knownStrategyIDSet()
				known := func(id string) bool { return knownSet[id] }
				if err := research.ConsumeSwitchSync(s.cfg, s.auth, "", known); err != nil {
					log.Printf("[research] §APPROVED-SWITCH-AUTOBAKE 队列消费失败: %v", err)
				}
			}
		}
	}()
}
