// ── API 封装层 research.js（§B-01 2026-12-21 自 index.js 按域拆出；index.js 保持 re-export 兼容）──
import { request, ADJ_QUALITY_TIMEOUT_MS } from './core.js'

// ── 股票咨询（多轮对话）──
// ── Stock consultation (multi-turn chat) ──

/** 发送咨询消息，获取 LLM 多轮对话回复 */
/** Send a consultation message and get the LLM multi-turn reply */
// 对应 POST /api/consult，请求体 { message }；返回 { reply }
// Maps to POST /api/consult; body { message }; returns { reply }
// LLM 推理耗时较长，单独使用 120s 超时避免提前中止
// LLM inference takes a while, so a dedicated 120s timeout avoids premature aborts
export async function consultChat(message) {
  return request('/api/consult', { method: 'POST', data: { message }, timeout: 120000 })
}

/** 获取当日咨询对话历史 */
/** Fetch today's consultation chat history */
// 对应 GET /api/consult/history，返回咨询消息数组
// Maps to GET /api/consult/history; returns an array of consultation messages
export async function fetchConsultHistory() {
  return request('/api/consult/history')
}

/** 清空当日咨询对话历史 · 对应后端 DELETE /api/consult/history
 *  Clear today's consultation chat history */
// 对应 DELETE /api/consult/history，清空当日咨询对话
// Maps to DELETE /api/consult/history; clears today's consultation messages
export async function clearConsultHistory() {
  // §F2-20261114（owner 裁决路 a）：同 alerts，query confirm
  return request('/api/consult/history?confirm=CLEAR_CONSULT_HISTORY', { method: 'DELETE' })
}

/** 获取专业模式开关状态 */
/** Fetch the pro-mode toggle state */
// 对应 GET /api/consult/pro-mode，返回 { enabled } 布尔值
// Maps to GET /api/consult/pro-mode; returns the boolean { enabled }
export async function fetchConsultProMode() {
  return request('/api/consult/pro-mode')
}

/** 切换专业模式开关 */
/** Toggle pro mode */
// 对应 PUT /api/consult/pro-mode，请求体 { enabled }；开启后咨询会注入全部实时行情。
// Maps to PUT /api/consult/pro-mode; body { enabled }; when enabled, consultations inject full realtime quotes.
// §FIX-9a(2026-09-19)：删除"盘中每 15 分钟限流一次"承诺——该限流已于 §生产 20260916
// 整体移除（带数据咨询改默认能力），请求路径仅保留 12 次/分钟的用户频控。
export async function setConsultProMode(enabled) {
  return request('/api/consult/pro-mode', { method: 'PUT', data: { enabled } })
}

// ── B5 研究候选 ──
// ── B5 research candidates ──

/** 获取研究处理进度（GET /api/research/progress） */
/** Fetch the research processing progress (GET /api/research/progress) */
// 返回 { stocks, ready_stocks, ready_pct, daily_rows, fin_rows, candidates, applied, proposed, db_attached }
// Returns { stocks, ready_stocks, ready_pct, daily_rows, fin_rows, candidates, applied, proposed, db_attached }
export async function fetchResearchProgress() {
  // §2026-10-24：冷缓存重算可能数十秒；服务端已加快照/单飞，前端仍给比默认 10s 更宽的窗口。
  return request('/api/research/progress', { timeout: 15000 })
}

/** 获取研究调度可见性快照（GET /api/scheduler/status） */
/** Fetch the scheduler visibility snapshot (GET /api/scheduler/status) */
// 返回 researchd 每 30s 写入的调度状态：enabled / beijing_now / in_trading_window /
// mem_avail_mb / mem_gate_open / busy / reason，用于前端直接解释"为何卡排队"。
// Returns researchd's 30s visibility snapshot so the UI can explain why tasks are queued.
export async function getSchedulerStatus() {
  return request('/api/scheduler/status')
}

/** 获取某条研究/回测任务的运行日志（GET /api/research/task/{id}/log） */
/** Fetch a research/backtest task's run log (GET /api/research/task/{id}/log) */
// 返回 { exists: bool, log: string }——researchd 把子进程输出写到 QUANT_DATA_DIR/task_logs/task_<id>.log，
// 前端弹窗直接展示，免去 SSH 翻服务器。Returns the per-task log so the UI can show it without server access.
export async function getResearchTaskLog(id) {
  return request('/api/research/task/' + id + '/log')
}

/** 获取 §ENH-4 事件因子检验报告（GET /api/research/event-factor） */
/** Fetch the event-factor validation report (news_score@stock/@sector IC/layer studies) */
// 正常返回 FactorReport 数组；未生成时返回 { exists: false }（cmd/research event-layers 落盘后才有）。
export async function fetchResearchEventFactor() {
  return request('/api/research/event-factor')
}

/** 获取全部因子元数据（GET /api/research/factors） */
/** Fetch factor metadata (GET /api/research/factors) */
// 返回 { factors: [{ id, name, cat, desc }, ...] }，供自动研究页把因子规则渲染成中文可读文案
// Returns { factors: [{ id, name, cat, desc }, ...] } so the auto-research page can render factor rules in Chinese
export async function fetchResearchFactors() {
  return request('/api/research/factors')
}

/** 获取研究候选列表（可选按状态过滤） */
/** Fetch the research candidate list (optionally filtered by status) */
// 对应 GET /api/research/candidates?status=...，返回 { candidates: [...] }
// Maps to GET /api/research/candidates?status=...; returns { candidates: [...] }
export async function fetchResearchCandidates(status) {
  const q = status ? '?status=' + encodeURIComponent(status) : ''
  return request('/api/research/candidates' + q)
}

/** 获取最新战法排摸产物（GET /api/research/strategy-survey，只读 strategy_survey.json 最新一份） */
/** Fetch the latest strategy survey artifact (read-only). */
export async function fetchResearchStrategySurvey() {
  return request('/api/research/strategy-survey')
}

/** 批量操作研究候选（POST /api/research/candidates/batch） */
/** Batch-apply an action to research candidates (POST /api/research/candidates/batch) */
// action ∈ approve|reject|grayscale|backtest；ids 为 1..50 个正整数；逐条结果由后端汇总返回。
// 字面量路径供契约台账双向核对；请求体走 opts.data（api 层只序列化 data，不认 body）。
export async function batchResearchCandidates(action, ids) {
  return request('/api/research/candidates/batch', { method: 'POST', data: { action, ids } })
}

/** 审批通过候选并应用权重（POST /api/research/candidates/{id}/approve） */
/** Approve a candidate and apply its weights (POST /api/research/candidates/{id}/approve) */
// §FUYAO-S3-SHADOW-APPROVAL：opts.data 仅在显式提供时透传（requestInner 只序列化 opts.data，
// 不能传原始请求体字段否则会发空请求体）；legacy 调用不传 opts 保持无请求体。
// English: opts.data is forwarded only when explicitly provided; legacy callers send no payload.
export async function approveResearchCandidate(id, opts = {}) {
  // 保持 method 字面量内联，确保契约台账派生器能识别为 POST 路由。
  return request(
    '/api/research/candidates/' + encodeURIComponent(id) + '/approve',
    opts.data !== undefined ? { method: 'POST', data: opts.data } : { method: 'POST' },
  )
}

/** §SHADOW-ARM-TRANSITION（§460）已应用 legacy live 条目显式人工转为条目级 shadow 观察
 *  POST /api/research/candidates/{id}/arm，body { rule_arm: 'shadow', confirm_transition: true } */
export async function transitionResearchArm(id, opts = {}) {
  return request(
    '/api/research/candidates/' + encodeURIComponent(id) + '/arm',
    { method: 'POST', data: opts.data || { rule_arm: 'shadow', confirm_transition: true } },
  )
}

/** 候选进入灰度观察（POST /api/research/candidates/{id}/grayscale，仅 factor/pattern） */
/** Grayscale a candidate for paper observation (POST /api/research/candidates/{id}/grayscale) */
export async function grayscaleResearchCandidate(id) {
  return request('/api/research/candidates/' + encodeURIComponent(id) + '/grayscale', { method: 'POST' })
}

/** 驳回候选（POST /api/research/candidates/{id}/reject） */
/** Reject a candidate (POST /api/research/candidates/{id}/reject) */
export async function rejectResearchCandidate(id) {
  return request('/api/research/candidates/' + encodeURIComponent(id) + '/reject', { method: 'POST' })
}

/** 对指定候选发起一次全量回测（POST /api/research/candidates/{id}/backtest，异步）。
 *  队列化改造（docs/RESEARCH_TASK_QUEUE_PLAN.md）：本接口只把 high 优先级任务写入
 *  research_tasks 队列即返回，由 researchd worker 在盘后窗口唯一执行——盘中提交会保持
 *  "queued" 状态排队，绝不进入交易时段。同候选已有排队/运行任务时幂等返回现态。
 *  params 可选 {start,end,top_k,min_stocks}：自定义回测时长与选股数（阶段3.3，透传执行参数）。
 *  English: enqueues a high-priority candidate backtest; the researchd worker runs it after hours.
 *  Same-ref duplicates return the existing task idempotently. Optional params pass through. */
// 对研究候选发起回测（可选参数覆盖）
export async function backtestResearchCandidate(id, params) {
  const qs = new URLSearchParams()
  if (params) {
    if (params.start) qs.set('start', params.start)
    if (params.end) qs.set('end', params.end)
    if (params.top_k) qs.set('top_k', params.top_k)
    if (params.min_stocks) qs.set('min_stocks', params.min_stocks)
  }
  const q = qs.toString()
  return request('/api/research/candidates/' + encodeURIComponent(id) + '/backtest' + (q ? '?' + q : ''), { method: 'POST' })
}

/** 取消回测任务（阶段3.2；队列化改造后语义扩展）：
 *  运行中 → worker kill 子进程并标 interrupted（断点缓存有效，可续跑）；
 *  排队中(queued) → 直接置 cancelled 终态（尚未开始执行，无断点概念）。
 *  English: cancel — running rows are killed+interrupted (checkpoints stay valid); queued rows are
 *  cancelled outright (never started). */
// 取消运行中的回测任务
export async function cancelBacktest(id) {
  return request('/api/research/backtest/' + encodeURIComponent(id) + '/cancel', { method: 'POST' })
}

/** 暂停回测子进程（SIGSTOP，任务标 paused）（阶段3.2） */
/** Pause a backtest child process (SIGSTOP; job marked paused) */
export async function pauseBacktest(id) {
  return request('/api/research/backtest/' + encodeURIComponent(id) + '/pause', { method: 'POST' })
}

/** 恢复已暂停的回测（SIGCONT，任务回到 running）（阶段3.2） */
/** Resume a paused backtest (SIGCONT; job back to running) */
export async function resumeBacktest(id) {
  return request('/api/research/backtest/' + encodeURIComponent(id) + '/resume', { method: 'POST' })
}

/** 战法库回测：对一条已应用规则（fac_<n>/pat_<n>）跑历史回放回测（阶段3.4，异步，结果进回测 tab）。
 *  params 可选 {start,end,maxstocks,quality}；quality=true 用质控池（剔 ST/退市/连亏/地量股） */
/** Library-rule backtest: replay one applied rule over history (async; result lands in the backtest tab) */
export async function backtestLibraryRule(id, params) {
  const qs = new URLSearchParams()
  if (params) {
    if (params.start) qs.set('start', params.start)
    if (params.end) qs.set('end', params.end)
    if (params.maxstocks) qs.set('maxstocks', params.maxstocks)
    if (params.quality) qs.set('quality', params.quality ? 'true' : 'false')
  }
  const q = qs.toString()
  return request('/api/research/library/' + encodeURIComponent(id) + '/backtest' + (q ? '?' + q : ''), { method: 'POST' })
}

/** 查询回测任务状态（GET /api/research/backtest/{id}） */
/** Query a backtest job's status (GET /api/research/backtest/{id}) */
export async function fetchBacktestStatus(id) {
  return request('/api/research/backtest/' + encodeURIComponent(id))
}

/** 查询运行中的回测任务列表（GET /api/research/backtest/running，页面刷新后恢复轮询） */
/** Fetch running backtest jobs (GET /api/research/backtest/running; used to resume polling after a refresh) */
export async function fetchRunningBacktests() {
  return request('/api/research/backtest/running')
}

/** 查询全部回测任务列表（GET /api/research/backtest/list，回测 tab 进度查看，含夜间全量） */
/** Fetch all backtest jobs (GET /api/research/backtest/list; backtest-tab progress view, includes nightly runs) */
export async function fetchAllBacktests() {
  return request('/api/research/backtest/list')
}

// ── 战法库（已应用因子战法管理 + 效果监测）──
// Strategy library: applied factor-strategy management + effectiveness monitoring

/** 获取战法库（GET /api/research/library） */
/** Fetch the strategy library (GET /api/research/library) */
export async function fetchResearchLibrary() {
  return request('/api/research/library')
}

/** 启用/禁用战法库某条（POST /api/research/library/{id}/enable|disable） */
/** Enable/disable a library strategy (POST .../{id}/enable|disable) */
export async function setResearchLibraryEnabled(id, enabled) {
  return request('/api/research/library/' + encodeURIComponent(id) + (enabled ? '/enable' : '/disable'), { method: 'POST' })
}

/** 删除战法库某条（POST /api/research/library/{id}/delete） */
/** Delete a library strategy (POST /api/research/library/{id}/delete) */
export async function deleteResearchLibrary(id) {
  return request('/api/research/library/' + encodeURIComponent(id) + '/delete', { method: 'POST' })
}

/** 重命名战法库某条（POST /api/research/library/{id}/rename，body {name}） */
/** Rename a library strategy (POST /api/research/library/{id}/rename, body {name}) */
export async function renameResearchLibrary(id, name) {
  return request('/api/research/library/' + encodeURIComponent(id) + '/rename', { method: 'POST', data: { name } })
}

// ── §SIZING-EVO 仓位进化（动态仓位 + 因子加权的自动回测研究回路）──
// Sizing evolution loop: shadow-store progress, grayscale verdicts, applied config.

/** 获取仓位进化面板数据（GET /api/research/sizing-evo，只读） */
/** Fetch the sizing-evolution panel payload (GET /api/research/sizing-evo, read-only) */
export async function fetchSizingEvo() {
  return request('/api/research/sizing-evo')
}

/** 查询全量回测全局开关（GET /api/research/backtest-toggle） */
/** Get the global full-backtest toggle (GET /api/research/backtest-toggle) */
export async function fetchBacktestToggle() {
  return request('/api/research/backtest-toggle')
}

/** 设置全量回测全局开关（POST /api/research/backtest-toggle，body {enabled}） */
/** Set the global full-backtest toggle (POST /api/research/backtest-toggle, body {enabled}) */
export async function setBacktestToggle(enabled) {
  return request('/api/research/backtest-toggle', { method: 'POST', data: { enabled } })
}

// ── §5.13 复权数据质量看板（只读）──
// Adj quality dashboard (read-only): GET /api/data_quality/adj
/** 获取复权数据质量看板快照（GET /api/data_quality/adj，只读；响应为 AdjQualitySnapshot） */
/** §ADJ-QUALITY-LATENCY：使用专用 120s 长超时，避免前端先于后端 abort；不改通用 10s 默认。 */
export async function fetchAdjQuality() {
  return request('/api/data_quality/adj', { timeout: ADJ_QUALITY_TIMEOUT_MS })
}

// §TQ-RISKMODEL（2026-12-30）：账号级只读组合风险日报（仅 caller 当前 uid）。
export function fetchPortfolioRisk() {
  return request('/api/research/portfolio-risk')
}
