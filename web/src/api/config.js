// ── API 封装层 config.js（§B-01 2026-12-21 自 index.js 按域拆出；index.js 保持 re-export 兼容）──
import { request, LLM_PROBE_TIMEOUT } from './core.js'

// ── LLM 配置 ──
// ── LLM config ──

/** 获取 LLM 配置 */
/** Fetch the LLM configuration */
// 对应 GET /api/config/llm，返回 { api_url, api_key, model } 等配置项
// Maps to GET /api/config/llm; returns { api_url, api_key, model } config items
export async function fetchLLMConfig() {
  return request('/api/config/llm')
}

/** 设置 LLM 配置（API URL / Key / 模型名） */
/** Set the LLM configuration (API URL / Key / model name) */
// 对应 POST /api/config/llm。
// 后端语义：先探测候选配置能否真的调通 → 通过才切换运行时并落库；探测确认配置有错则 409 拒绝
// （运行时与磁盘都不动，error 字段里是可显示的原因）。返回 { status, result }。
// Maps to POST /api/config/llm; the backend probes the candidate first and only swaps/persists when
// it works, returning 409 (with a human-readable reason) when the config is provably broken.
export async function setLLMConfig(cfg) {
  // timeout 必须显式给：后端会先探测候选配置（详见 LLM_PROBE_TIMEOUT 注释）。
  return request('/api/config/llm', { method: 'POST', data: cfg, timeout: LLM_PROBE_TIMEOUT })
}

/** 测试 LLM 连接（只探测，不改任何状态） */
/** Probe the LLM channel (read-only: changes nothing) */
// 对应 POST /api/config/llm/probe。不带 cfg 时探测**当前已生效**的配置；
// 带 cfg 时探测候选配置（与 setLLMConfig 同形，支持脱敏哨兵回填）。
// 返回 { status, result: { verified, probes[], api_url, model, ... } }。
// Maps to POST /api/config/llm/probe — probes the live config when cfg is omitted.
export async function probeLLMConfig(cfg) {
  // §2026-09-20：这里曾走通用默认 10s —— 后端要 45~90s，于是"测试连接"必然报「请求超时」。
  // 详见 LLM_PROBE_TIMEOUT 的注释。
  return request('/api/config/llm/probe', { method: 'POST', data: cfg || {}, timeout: LLM_PROBE_TIMEOUT })
}

/** 回滚到上一个已验证可用的 LLM 配置 */
/** Roll back to the last verified-working LLM config */
// 对应 POST /api/config/llm/rollback。热更新翻车（例如强制应用了不可用的配置）时的兜底动作，
// 不必重启、不必回忆上次填了什么。返回 { status, result }。
// Maps to POST /api/config/llm/rollback — the escape hatch after a bad hot update.
export async function rollbackLLMConfig() {
  // 回滚同样会重跑一次探测（handleRollbackLLMConfig → applyLLMSnapshot），所以也要长超时。
  return request('/api/config/llm/rollback', { method: 'POST', data: {}, timeout: LLM_PROBE_TIMEOUT })
}

// ── 战法参数配置 ──
// ── Strategy parameter config ──

/** 获取四个战法参数（dragon/double_bump/n_shape/dragon_return） */
/** Fetch the four strategy parameter sets (dragon/double_bump/n_shape/dragon_return) */
// 对应 GET /api/config/strategy，返回各战法的阈值参数
// Maps to GET /api/config/strategy; returns each strategy's threshold parameters
export async function fetchStrategyConfig() {
  return request('/api/config/strategy')
}

/** 保存四个战法参数并持久化到 config.json */
/** Save the four strategy parameter sets and persist them to config.json */
// 对应 POST /api/config/strategy，cfg 为四个战法的阈值参数对象
// Maps to POST /api/config/strategy; cfg is the threshold parameter object for the four strategies
export async function setStrategyConfig(cfg) {
  return request('/api/config/strategy', { method: 'POST', data: cfg })
}

// ── D1 事件规则配置（§P2-H，2026-10-06 修复批 波 6）──
//
// 后端两条通道早在 §0929CFG-D1 就收编成「稀疏 merge + 写前快照 + 字段级审计 + 如实 500」，
// 但前端**一个调用点都没有**（本批开工前 `grep -rn 'config/d1' web/src` 零命中）：
// 于是「D1 软加成权重/门槛、事件规则表」这些直接影响打分结果的参数只能靠脚本或翻 auth.json 改，
// 页面上看不见、改不动，运维也无法确认运行时吃的是全局还是某账号覆盖（effective_source 白回了）。
// 这一对函数就是把那条已存在但隐形的通道接上 UI，不动后端语义。
// English: §P2-H — the global D1 rule/boost config channel existed on the backend but had no
// frontend caller at all; these two wrappers wire it to the settings panel.
//
// GET /api/config/d1 载荷：{ rules: [{direction, score, blocked}], boost_weight,
// boost_threshold, effective_source: 'global'|'account' }
// POST /api/config/d1 走稀疏 merge：**没传=保留库中原值**，显式传某键一定更新该键，
// 未知键不参与合并并在响应 ignored_keys 里如实回报（不再静默把整份配置抹成零值）。
// 响应：{ status:'ok', ignored_keys:[...], effective_source:'global'|'account', rules_count:N }

/** 读取全局 D1 事件规则与软加成配置（GET /api/config/d1，admin） */
export async function fetchD1Config() {
  return request('/api/config/d1')
}

/**
 * 行情通道运行时配置（§SUBSCRIPTION-A，2026-11-01 裁决 4/12）
 * GET/POST /api/config/runtime，权限位 config_admin；POST 是**稀疏 merge**：
 * 只发想改的键，没发的键后端保留旧值（绝不用整段对象覆盖，那会把没显示的键清零）。
 * 返回体同时给"原始值 + 生效值"两栏与 restart_required：保存≠生效的键由后端点名，
 * 前端不猜。feed_state 是通道现状（ok/auth_failed/degraded:J1|J2|J3/not_wired）。
 */
/** Quote-feed runtime config (broker L1 switches); sparse-merge POST. */
export async function fetchRuntimeConfig() {
  return request('/api/config/runtime')
}

export async function updateRuntimeConfig(patch) {
  return request('/api/config/runtime', { method: 'POST', data: patch })
}

/** 保存全局 D1 事件规则与软加成配置（POST /api/config/d1，admin，稀疏 merge） */
export async function setD1Config(cfg) {
  return request('/api/config/d1', { method: 'POST', data: cfg })
}

// ── §N6-RISK 信号生成层开关（市场状态机 / 动态仓位 / 卖出加权 / 风险档门槛） ──
// GET /api/config/regime → { enhance, sizing, macro_gate }
// POST 稀疏 merge：body 可只带其中一段，未出现的键保留库中原值（admin）。
/** 读取风控与仓位开关（GET /api/config/regime；sizing 为账号级，enhance/macro_gate 为系统级） */
export async function fetchRegimeConfig(accountId) {
  const q = accountId ? '?account_id=' + encodeURIComponent(accountId) : ''
  return request('/api/config/regime' + q)
}

/** 保存风控与仓位开关（POST /api/config/regime，稀疏 merge；sizing 写目标账号，系统级段仅 admin） */
export async function setRegimeConfig(cfg, accountId) {
  const q = accountId ? '?account_id=' + encodeURIComponent(accountId) : ''
  return request('/api/config/regime' + q, { method: 'POST', data: cfg })
}

/** §C1-V2 概念库覆盖率/同步状态（GET /api/config/concept/status，admin） */
export async function fetchConceptStatus() {
  return request('/api/config/concept/status')
}

/** 获取 LLM 诊断调试数据 */
/** Fetch LLM diagnostic/debug data */
// 对应 GET /api/llm-debug，返回最近一次 LLM 决策的输入 / 输出，供 LLM 诊断页分析
// Maps to GET /api/llm-debug; returns the input / output of the latest LLM decision for the debug page
export async function fetchLLMDebug() {
  return request('/api/llm-debug')
}

/** 获取当日全量 LLM/Stage 轮次记录（固化到磁盘，供复盘） */
/** Fetch today's full LLM/Stage round records (persisted to disk, for review) */
// 对应 GET /api/stage-records，返回当日全部轮次快照，用于事后复盘
// Maps to GET /api/stage-records; returns all of today's round snapshots for later review
// §FIX-0921b 超时放宽到 30s（2026-09-01 实录）：LLM 修好后单轮含 110 条原始标题 + 数十条
// Stage2 事件（含完整理由），20 轮响应可达 ~700KB——弱网下 10s 默认超时会杀掉正常响应，
// 页面表现为「暂无数据」白板。复盘类接口放宽超时，宁可多等也不误判为空。
export async function fetchStageRecords() {
  return request('/api/stage-records', { timeout: 30000 })
}

/** 获取信号批次记录（默认当日，可按天数跨交易日回溯，供复盘） */
/** Fetch signal batch records (today by default; cross-trading-day history via days, for review) */
// 对应 GET /api/signal-logs?days=N&batches=M[&before=ms]：
//   days    含今日（1=仅当日），后端默认 5、上限 30 —— 只决定"看几天"
//   batches 批次数上限，缺省 20、上限 200 —— **真正决定体积的是它**，不是 days
//   before  毫秒时间戳，只取比它**更老**的批次（「加载更早」翻页用）
// §PAYLOAD-BOUND（2026-11-01）：此前只传 days，后端没有批次闸 ⇒ days=30 一次返回 3183 批
// （未压缩 16.2 MB / gzip 1.9 MB / 4.2 s），缺省 days=5 也有 591 批 / 902 KB。现在两个参数都传。
// 跨日历史来自每日归档文件（signal_records_archive/day.json），旧批次不含实时行情，
// 涨跌幅按生成时刻冻结值展示，取不到就显示「—」。
// Maps to GET /api/signal-logs?days=N&batches=M[&before=ms]; `batches` — not `days` — is what bounds
// the payload. `before` pages backwards (older batches) for the review dialog.
export async function fetchSignalLogs(days = 5, opts = {}) {
  const n = Number(days)
  const d = Number.isFinite(n) && n > 0 ? Math.min(Math.floor(n), 30) : 5
  const rawB = Number(opts && opts.batches)
  const b = Number.isFinite(rawB) && rawB > 0 ? Math.min(Math.floor(rawB), 200) : 20
  const rawBefore = Number(opts && opts.before)
  const beforeQ = Number.isFinite(rawBefore) && rawBefore > 0 ? '&before=' + Math.floor(rawBefore) : ''
  // 路径必须**内联字面量**：契约台账的派生器靠 request() 的首参字面量前缀认路由，
  // 拼进变量再传会让这条调用在派生里"消失"（实测会让 LEDGER_LIES 从 0 变 1）。
  // §FIX-0921b 复盘类接口同样放宽 30s（信号批次含全量信号明细，弱网同理）
  return request('/api/signal-logs?days=' + d + '&batches=' + b + beforeQ, { timeout: 30000 })
}

// ── 做空开关 ──
// ── Shorting toggle ──

/** 查询当前做空状态 */
/** Query the current shorting status */
// 对应 GET /api/short/status，返回 { short_enabled } 布尔值
// Maps to GET /api/short/status; returns the boolean { short_enabled }
export async function fetchShortStatus() {
  return request('/api/short/status')
}

/** 切换做空开关 */
/** Toggle the shorting switch */
// 对应 POST /api/short/toggle，请求体 { enabled } 传入目标开关状态，后端持久化
// Maps to POST /api/short/toggle; the body { enabled } carries the target state, persisted by the backend
export async function toggleShort(enabled) {
  return request('/api/short/toggle', { method: 'POST', data: { enabled } })
}

// ── 资讯显示全部开关 ──
// ── "Show all news" toggle ──

/** 查询"资讯显示全部"开关状态 */
/** Query the "show all news" toggle state */
// 对应 GET /api/news/showall，返回 { news_show_all } 布尔值
// Maps to GET /api/news/showall; returns the boolean { news_show_all }
export async function fetchNewsShowAllStatus() {
  return request('/api/news/showall')
}

/** 切换"资讯显示全部"开关 */
/** Toggle the "show all news" switch */
// 对应 POST /api/news/showall，请求体 { enabled }；开启时弱档/中性资讯也出现在 /api/news
// Maps to POST /api/news/showall; body { enabled }; when enabled, weak/neutral news also appears in /api/news
export async function toggleNewsShowAll(enabled) {
  return request('/api/news/showall', { method: 'POST', data: { enabled } })
}

// ── 板块过滤三开关（科创/创业/北交所）──
// ── Board filter toggles (STAR / ChiNext / BSE) ──
// 2026-11-10 owner 需求：账号级板块过滤。star/chinext/bse 三布尔，true=显示该板块。
// 对应 GET /api/board-filter/status，返回 { star_enabled, chinext_enabled, bse_enabled }
// Maps to GET /api/board-filter/status; returns the three board switches.
export async function fetchBoardFilterStatus() {
  return request('/api/board-filter/status')
}

// 对应 POST /api/board-filter/toggle，请求体 { board: 'star'|'chinext'|'bse', enabled }，
// 返回更新后的三布尔全量状态（前端一次拿到一致快照）
// Maps to POST /api/board-filter/toggle; body { board, enabled }; returns the full updated state.
export async function toggleBoardFilter(board, enabled) {
  return request('/api/board-filter/toggle', { method: 'POST', data: { board, enabled } })
}

// ── 数据源健康状况 ──
// ── Data source health ──
// 对应 GET /api/data_source_health，返回各数据源健康探测结果
// Maps to GET /api/data_source_health
// 返回 { eastmoney: true|false, sina: true|false, tencent: true|false, ths: true|false }
// (由 DataCoordinator.HealthCheck 返回，包含东财/新浪/腾讯/同花顺四大数据源的健康探测结果)
/**
 * 获取行情数据源健康探测结果 · 对应后端 GET /api/data_source_health
 */
export async function fetchDataSourceHealth() {
  return request('/api/data_source_health')
}

// 对应 GET /api/news_source_health，返回新闻源健康探测结果
// Maps to GET /api/news_source_health
// §M3（2026-09-22）后端已从布尔表升级为真实探测结构体，键名修正 cainanshe→cailanshe：
// 返回 { cailanshe|kuaixun|sina: { status: 'ok'|'down'|'unknown', last_success_at?,
// consecutive_errors, total_errors } }——unknown=从未探测，消费端不得当作健康布尔用。
// （Since M3 the payload is a per-source struct with a tri-state status; 'unknown' means
// never probed and must not be rendered as healthy.）
/**
 * 获取新闻源健康探测结果 · 对应后端 GET /api/news_source_health
 */
export async function fetchNewsSourceHealth() {
  return request('/api/news_source_health')
}

// §ANCHOR-FIRST W2 影子对照表（只读）：成本口径 vs 首买价锚的逐票线位移动。
// 对应 GET /api/anchor-shadow?days=N（admin）。
/** 获取影子对照表（W2，只读） */
export async function fetchAnchorShadow(days = 20) {
  return request(`/api/anchor-shadow?days=${encodeURIComponent(days)}`)
}

// §DYN-T 日内回转（做 T）只读面，两张账本分开取：
//   · GET /api/paper/t-rounds —— 纸面账本（走引擎，含"拦在哪一步"的分布，那只在内存里）；
//   · GET /api/t-live/rounds  —— 实盘账本（读账号私有文件，state 有 ok/missing/corrupt 三态）。
// 「做 T 收益」是独立口径（六轮 T6-5）：pnl.net/gross 只统计 done 轮，任何总收益卡片都不许把它加进去。
// English: read-only §DYN-T endpoints; T P&L is standalone and must not fold into total return.
/** 获取纸面做 T 回转（只读） */
export async function fetchPaperTRounds(params = {}) {
  const q = new URLSearchParams()
  if (params.day) q.set('day', String(params.day))
  if (params.limit) q.set('limit', String(params.limit))
  // 查询串与路径写在同一段模板字面量里（`?${…}`）：§115 的契约台账按「? 之前才是路径」派生，
  // 拆成 `'/api/paper/t-rounds' + suffix` 两段会被读成 `/api/paper/t-rounds*`，
  // 于是「前端拨了、服务端没注册」的幽灵调用判红——台账与代码分家的形态。
  return request(`/api/paper/t-rounds?${q.toString()}`)
}

/** 获取实盘做 T 回转账本（只读，admin） */
export async function fetchLiveTRounds(params = {}) {
  const q = new URLSearchParams()
  if (params.day) q.set('day', String(params.day))
  if (params.limit) q.set('limit', String(params.limit))
  // 同上：路径与查询串同段，保证 §115 派生出的就是注册串本身。
  return request(`/api/t-live/rounds?${q.toString()}`)
}

/** 获取当日「动态仓位」计算快照（只读；含被拦/未下单信号，day 缺省今天）。 */
export async function fetchSignalDecisions(day) {
  const q = new URLSearchParams()
  if (day) q.set('day', String(day))
  // 查询串与路径同段（与 fetchLiveTRounds 同姿势）：§115 的派生按“? 之前才是路径”识别。
  return request(`/api/signals/decisions?${q.toString()}`)
}

/** 获取当日实盘「信号仓 / T 仓」资金一帧（只读）。§SPLIT-FUNDS-READ：只回实盘，纸面另取。 */
export async function fetchFundsToday() {
  return request('/api/funds/today')
}

/**
 * §SPLIT-FUNDS-READ（2026-11-18）纸面目标仓位读数（与实盘资金帧拆开）。
 * 纸面不涉真实资金，不做轮询——由 FundsOverviewCard 在打开纸面内容时单次按需取。
 * 响应：{ available, readout? , reason? }，readout 结构与旧 funds/today 的 paper.readout 逐字一致。
 */
export async function fetchPaperTarget() {
  return request('/api/paper/target')
}

// §DYN-SIZE v4 / §ANCHOR-FIRST 签字面（六轮 T4-8/B8：dry-run 未签字不写盘）。
// 两个 GET 永远只读、可反复查；两个 POST 必须带 authorize=签字 token 才写资金参数。
// token 的唯一真源在后端（internal/server/signoff_api.go 的 v4SignoffToken），前端只从
// 报告里读回来再原样提交——写死一份字面量就会出现"页面显示已签字、后端认的是另一个词"。
// English: the sign-off surface. The token is echoed by the report and sent back verbatim;
// the frontend never hardcodes a second copy of it.
/** 获取 v4 仓位配置迁移的 dry-run 报告（admin，只读） */
export async function fetchSizingV4Plan() {
  return request('/api/config/sizing-v4-plan')
}

/** 按报告签字并落盘 v4 迁移（admin，写资金参数） */
export async function applySizingV4Migration(authorize) {
  return request('/api/config/sizing-v4-apply', { method: 'POST', data: { authorize } })
}

/** 获取存量锚点回填的 dry-run 计划（admin，只读） */
export async function fetchAnchorBackfillPlan() {
  return request('/api/paper/anchor-backfill-plan')
}

/** 按报告签字并落盘锚点回填（admin，写判线基准） */
export async function applyAnchorBackfill(authorize) {
  return request('/api/paper/anchor-backfill', { method: 'POST', data: { authorize } })
}

// §OBSERVABILITY：运行用量看板（LLM 当日调用/token、数据源健康、前端错误聚合）。
// 对应 GET /api/usage（admin）。
/** 获取运行用量看板 */
export async function fetchUsage() {
  return request('/api/usage')
}

