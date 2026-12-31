// ── API 封装层 market.js（§B-01 2026-12-21 自 index.js 按域拆出；index.js 保持 re-export 兼容）──
import { request, getToken, baseUrl, REVIEW_TIMEOUT_MS } from './core.js'

// ── 策略信号 ──
// ── Strategy signals ──

/** 获取所有策略信号列表 */
/** Fetch the full list of strategy signals */
// 对应后端 GET /api/signals，返回策略信号数组（含 code、action、score 等字段）
// Maps to backend GET /api/signals; returns an array of strategy signals (code, action, score, etc.)
export async function fetchSignals() {
  return request('/api/signals', { timeout: 20000 })
}

// §TRADE-LIST（2026-11-11）：交易列表 = 全套脑侧规则跑完后的下单信号（stage=placed）。
// 弹窗提醒与「交易列表」tab 都只吃这一份——原始信号不再直接推卡（owner："而不是乱推送"）。
// 权限与 /api/signals/decisions 同面（trading_admin / quant_trade）；无权限 403 由调用方静默。
// §PRECALC（2026-11-11 owner）：同花顺 key 前台配置（admin/config_admin）。
// GET 只回 present+尾4位脱敏；POST 空 key=清除。researchd 30s tick 热生效。
export async function fetchHithinkKey() {
  return request('/api/admin/research/hithink-key')
}
export async function setHithinkKey(key) {
  return request('/api/admin/research/hithink-key', { method: 'POST', data: { key } })
}

export async function fetchTradeSignals() {
  return request('/api/signals/trades', { timeout: 20000 })
}

/** 获取个股分时数据（分时价格 + 成交量 + MACD） */
/** Fetch a stock's intraday (分时) data: price line + volume + MACD */
// 对应 GET /api/minute；code 必填，scale 分钟数（默认 1），count 点数（默认 241）；
// Maps to GET /api/minute; code is required, scale defaults to 1 minute, count defaults to 241;
// 返回 { code, name, prev_close, points: [{ time, open, high, low, close, volume, amount, dif, dea, bar }] }
// returns { code, name, prev_close, points: [{ time, open, high, low, close, volume, amount, dif, dea, bar }] }
export async function fetchMinute(code, scale, count) {
  // 守卫：code 为空或字符串 "undefined" 时直接抛清晰错误，避免把 undefined 打到后端造成「for undefined」
  if (!code || code === 'undefined') throw new Error('缺少股票代码，无法获取分时')
  const s = scale || 1
  const c = count || 241
  return request('/api/minute?code=' + encodeURIComponent(code) + '&scale=' + encodeURIComponent(s) + '&count=' + c)
}

/** 获取个股盘口快照（买卖五档 + 派生因子） */
/** Fetch a stock's order-book snapshot (5 bid/ask levels + derived factors) */
// 对应 GET /api/depth/{code}；返回 { code, name, price, prev_close, time, source, bids, asks, levels, factors }
// Maps to GET /api/depth/{code}; returns { code, name, price, prev_close, time, source, bids, asks, levels, factors }
// bids/asks 下标 0 为最优档（买一/卖一），长度 levels（免费源填充前五档，其余零值）
// bids/asks index 0 is the best level (bid1/ask1), length is `levels` (free source fills five, rest zero)
export async function fetchDepth(code) {
  // 守卫：同 fetchMinute，防止把 undefined 代码传给盘口接口
  if (!code || code === 'undefined') throw new Error('缺少股票代码，无法获取盘口')
  return request('/api/depth/' + encodeURIComponent(code), { timeout: 15000 })
}

// ── 系统状态 ──
// ── System status ──

/** 获取服务端运行状态（含扫描统计、运行时长等） */
/** Fetch the server runtime status (scan stats, uptime, etc.) */
// 对应 GET /api/status，返回 { signal_count, in_trade_time, ... }，
// Maps to GET /api/status; returns { signal_count, in_trade_time, ... },
// 顶部状态栏与 60s 状态轮询（App.refreshStatus）均依赖该接口
// used by the top status bar and the 60s status poll (App.refreshStatus)
export async function fetchStatus() {
  return request('/api/status')
}

// 中文：§FLOW-INGEST-PUSH 资金流采集点管理（仅平台运营者可见；后端仍强制 403）。
// 注意 requestInner 只序列化 opts.data，写操作必须用 data 而不是 body。
export async function fetchFlowCollectors() {
  return request('/api/flow/collectors')
}

export async function updateFlowCollector(payload) {
  return request('/api/flow/collectors', { method: 'POST', data: payload })
}

// 获取仪表盘汇总数据（含按战法分组的胜率统计）
// 对应 GET /api/dashboard，返回 { report_stats: { by_strategy: {...} }, ... }；
// by_strategy 按战法聚合胜率/平均盈亏/盈亏比，用于绩效归因展示。
/**
 * 获取仪表盘汇总数据 · 对应后端 GET /api/dashboard
 */
export async function fetchDashboard() {
  return request('/api/dashboard')
}

// 获取流程引擎子系统健康状况
// Fetch engine health status
// 对应 GET /api/engine_health，返回各子系统连通性
// Maps to GET /api/engine_health, returns connectivity of each subsystem
/**
 * 获取流程引擎子系统健康状况 · 对应后端 GET /api/engine_health
 */
export async function fetchEngineHealth() {
  return request('/api/engine_health')
}

// ── 消息提醒 ──
// ── Alerts ──

/** 获取所有提醒/告警消息 */
/** Fetch all reminder/alert messages */
// 对应 GET /api/alerts，返回消息数组；消息中心据此展示，未读数用于导航角标
// Maps to GET /api/alerts; returns an array of messages shown by the message center; unread count feeds the nav badge
//
// §PAGING-DEFAULT（2026-11-01）：后端缺省已改为 50 条/页（此前缺省 0 = 全量，现网实测一次
// 1,900,221 B / 4352 条 / 2.1 s）。需要更多请**显式**传 page_size（上限 5000）。
// 不传 = 只要第一页 50 条，这是安全的默认；想要全量必须自己说清楚。
// opts: { page, page_size, withMeta }；withMeta=true 时返回 { data, headers } 而非裸数组。
export async function fetchAlerts(opts = {}) {
  const page = Number(opts && opts.page) > 0 ? Math.floor(Number(opts.page)) : 1
  const rawSize = Number(opts && opts.page_size)
  const size = Number.isFinite(rawSize) && rawSize > 0 ? Math.min(Math.floor(rawSize), 5000) : 0
  const q = size > 0 ? '?page=' + page + '&page_size=' + size : ''
  return request('/api/alerts' + q, { timeout: 15000, withMeta: !!(opts && opts.withMeta) })
}

/** 只取告警总数（导航角标用） */
/** Fetch only the alert total (for the nav badge) */
// §PAGING-DEFAULT：角标只要一个数字。旧写法把 4352 条全拉下来再 .length——而且是在
// App 的**全局状态轮询**里每轮都做一次，等于每轮搬 249 KB（gzip）。改成取 1 条 + 读响应头。
// 头缺失（老后端/中间代理吞头）时退回按返回条数计：宁可角标偏小，也不让整轮轮询失败。
export async function fetchAlertTotal() {
  const res = await request('/api/alerts?page=1&page_size=1', { timeout: 15000, withMeta: true })
  const h = res && res.headers
  const raw = h && typeof h.get === 'function' ? h.get('X-Total-Count') : null
  const total = Number(raw)
  if (raw !== null && raw !== '' && Number.isFinite(total) && total >= 0) return total
  return Array.isArray(res && res.data) ? res.data.length : 0
}

/** 清空消息中心全部消息 */
/** Clear all messages in the message center */
// 对应 DELETE /api/alerts，一次性删除所有提醒
// Maps to DELETE /api/alerts; deletes every alert at once
export async function clearAlerts() {
  // §F2-20261114（owner 裁决路 a）：破坏性清空必须带 query confirm；后端按账号隔离+鉴权
  return request('/api/alerts?confirm=CLEAR_ALERTS', { method: 'DELETE' })
}

/** 手工删除单条消息 */
/** Manually delete a single message */
// 对应 DELETE /api/alerts/{id}，id 经 encodeURIComponent 编码后拼入路径，
// Maps to DELETE /api/alerts/{id}; id is encoded with encodeURIComponent before being joined into the path,
// 防止特殊字符破坏 URL 结构
// so special characters cannot break the URL structure
export async function deleteAlert(id) {
  return request('/api/alerts/' + encodeURIComponent(id), { method: 'DELETE' })
}

/** §DAILY_REVIEW 手动触发当前账号盘后持仓 LLM 复盘，返回 {reviewed:N} */
/** §DAILY_REVIEW force-run the after-hours LLM position review for this account; returns {reviewed}. */
// 对应 POST /api/review/positions（同步执行，耗时数秒~数十秒；失败 502 抛错）。
export async function reviewPositions() {
  // §F7-20261114：后端实测 41.5s，通用 10s 必掐——本端点单独放宽到 120s（余量）
  return request('/api/review/positions', { method: 'POST', timeout: REVIEW_TIMEOUT_MS })
}

// ── 持仓管理 ──
// ── Holdings ──

/** 获取当前持仓列表及可用资金 */
/** Fetch the current holdings list and available cash */
// 对应 GET /api/holdings，返回 { holdings: [...], available_cash } 等
// Maps to GET /api/holdings; returns { holdings: [...], available_cash } etc.
export async function fetchHoldings() {
  return request('/api/holdings')
}

/** 实盘（AUTO_TRADING_PLAN M1）：真实持仓（来自 QMT 网关回报的 real_positions） */
/** Live trading (AUTO_TRADING_PLAN M1): real holdings fed by the QMT gateway reports */
// 对应 GET /api/positions/real，返回 { positions:[...], enabled, tripped, mode, manual:{...} }
// §2.12（2026-11-04）：多出一个 **additive** 的 `manual` 键（手动维护账，含
// {present, source:'manual', positions, account, asof, note:"手动维护，更新于 …"}）。
// positions / account 两个既有键的语义一个字没动——手动行**不**并进柜台行里，
// 否则这张表上任何"positions 非空 ⇒ 有仓"的判据都会把手敲当成证据。
export async function fetchRealPositions() {
  return request('/api/positions/real')
}

/** §HOLD-ONLY 2026-12-08：持仓人工标记（锁仓 / 防守 / 攻守池优先级） */
/** Position flags: hold-only (no net selling), defensive (skip the Stage-0 half sale) */
// 对应 GET /api/positions/flags，返回 { flags: { "<6位代码>": {hold_only,defensive,priority} } }
// 标记是"人工事实"，不由成交推导：清仓后由后端按日 Prune，前端不自行清理。
export async function fetchPositionFlags() {
  return request('/api/positions/flags')
}

/** 半字段更新一只票的标记：body 里不传的键＝不改（后端用 COALESCE 落库） */
// PATCH /api/positions/{code}/flags，body = { hold_only?:bool, defensive?:bool, priority?:0|1|2 }
// 注意：传 null 与不传等价（都是"这次不改"），想关掉必须显式传 false。
export async function setPositionFlag(code, patch) {
  // §FIX：统一走 data（request/requestInner 只读 opts.data 序列化到 body），
  // 此前误用 body: 导致请求体为空、后端 json.Decode 报 EOF（“invalid json: EOF”）
  return request(`/api/positions/${encodeURIComponent(code)}/flags`, {
    method: 'PATCH',
    data: patch || {},
  })
}

/** §2.12 手动维护账：桥断后由人手工录持仓与可用资金（账号级，非实盘下单通道） */
/** §2.12 manual book: hand-maintained positions / available cash (account-level, NOT an order path) */
// 对应 POST /api/qmt/manual-positions，body = {
//   positions: [{ ts_code, qty, cost_price? }, …] | 省略表示"这次不动持仓",
//   available_cash: number | 省略表示"这次不动资金",
//   total_asset?: number（必须与 available_cash 同批）,
//   asof?: "YYYY-MM-DD HH:MM:SS"（缺省由服务端取当前时刻）
// }
// 三条调用侧必须知道的边界（都在后端 internal/server/manual_book.go 文件头）：
//   · **全量** upsert：positions 传空数组＝清仓，所以"只想改资金"时必须**整个键不带**；
//     这是本封装层唯一能替调用方拦住"一次误清空持仓"的地方，故在下面显式判一次。
//   · 归属只认登录态：body 里带 user_id 不会被采信。
//   · 裁决 1 改判：经 resolver 显式选源参与买卖硬闸，但绝不写进 real_*（柜台账只由回报推进）。
export async function saveManualBook(body) {
  const b = { ...(body || {}) }
  if (b.positions !== undefined && b.positions !== null && !Array.isArray(b.positions)) {
    throw new Error('positions 必须是数组（或整个不带）：§2.12 手动账是全量语义')
  }
  if (b.positions === undefined && b.available_cash === undefined) {
    // 两个都不带＝一次什么都没改的提交；后端会 400，这里就地拦住不发出去
    throw new Error('positions 与 available_cash 至少带一项（全量 upsert 不接受空提交）')
  }
  return request('/api/qmt/manual-positions', { method: 'POST', data: b })
}

/** §4.2 人工回执：桥断后券商 App 手敲单的成交/撤单回填（账号级，按登录态归属、不动资金） */
/** §4.2 manual order receipt: backfill fills/cancels typed in the broker app after the bridge broke. */
// 对应 POST /api/qmt/order-receipt。请求体严格等同后端 orderReceiptReq 的五个字段：
//   signal_id（必填，幂等/审计唯一锚点）/ status / qty(int) / price(float) / note。
// 三条调用侧必须知道的边界（都在 internal/server/handlers_qmt_receipt.go 文件头与函数体）：
//   · status 只认 filled/partial/rejected/cancelled/not_placed 五档，其余后端 400；
//   · qty/price 不许为负；filled/partial 必须 qty>0 且 price>0（成交回执要落成交行）；
//   · 后端另有 user_id 字段但「收下但永不采信」（归属只由 requestUserID 决定）——
//     所以这里组装请求体时**不带 user_id**：传了等于诱导调用方自报身份，是伪造归属。
// 成功响应（200）：{ status:'ok', signal_id, order_id, before_status, after_status, fill_written, source }；
// 同键重放回 409、查无回 404、越权回 403，均由 request() 抛成带 status 的 Error（调用方不得吞错）。
export async function submitOrderReceipt(body) {
  const b = body || {}
  // 只挑后端契约里的五个字段组装：不 spread 整个入参，杜绝调用方顺手塞进多余/拼错字段。
  const data = {
    signal_id: b.signal_id,
    status: b.status,
    qty: b.qty,
    price: b.price,
    note: b.note,
  }
  return request('/api/qmt/order-receipt', { method: 'POST', data })
}

/** §CARRIER-UPDATE 更新载体：把该账号的 request_state 置成 pending（运营人工触发） */
/** §CARRIER-UPDATE: ask the box to re-check/re-apply its carrier on the next poll. */
// 对应 POST /api/qmt/carrier/update（trading_admin 严格位，跨账号代点另判 user_admin）。
// 三条调用侧必须知道的边界（都在 internal/server/carrier.go 文件头）：
//   · 这是**控制动作**，不是"自己的账"：quant_trade 权限位进不来，别拿成员态去拨；
//   · 点了不等于装好了——这一下只置 pending，写文件/停策略/重启由物理机自己的脚本做，
//     所以页面绝不能把 200 渲染成"已更新成功"；
//   · 期望段没填齐（desired_ready=false）时后端会判红，按钮在这一档就应当禁用，
//     免得制造一个永远等不到答复的 pending 死格。
// 路径写成字面量开头：契约台账 §115 的派生器只认 request() 里的字面量地址。
export async function requestCarrierUpdate() {
  return request('/api/qmt/carrier/update', { method: 'POST', data: {} })
}

/** 实盘：持仓处理建议（加仓/减仓/止盈/止损） */
/** Live: position-handling advice (add/trim/take-profit/stop-loss) */
// 对应 GET /api/positions/advice，返回 { advices:[...], tripped }（主要数据走 SSE real_advice 实时推送）
export async function fetchRealAdvice() {
  return request('/api/positions/advice')
}

/** 实盘：执行 manual 下单（手动确认后的真实委托） */
/** Live: execute a manual order (real ticket after manual confirmation) */
// 对应 POST /api/positions/execute，body { code, side(必填 买入/卖出), action, qty, price, strategy, reason }
// §P2-15（2026-09-15）：封装层自动补 client_id 幂等键（UUID，后端 regClientID 校验格式）
// ——双击/网络重试同一次确认会带同一键，后端据此去重，不会重复下单；调用方显式传入时以调用方为准。
// §SIDE-AUTH-2（2026-09-23 夜间批）：side 必填，只接受 买入/卖出，缺/错在前端就地抛错、
// 不发请求。为什么前端也要拦：后端已把"空串缺省买入"的残余 fail-open 清零（缺方向 400），
// 方向是花真钱的字段——请求封装层是最后一处能机械化保证"发出的请求必带方向"的地方，
// vitest 锁此不变量（Positions.jsx 手动下单本就按用户点击显式传 买入/卖出，零行为影响）。
export async function executeRealAction(data) {
  const body = { ...data }
  if (body.side !== '买入' && body.side !== '卖出') {
    throw new Error('下单方向必填：side 必须显式传 买入/卖出（§SIDE-AUTH-2，缺方向的请求被前端拦截）')
  }
  if (!body.client_id && typeof crypto !== 'undefined' && crypto.randomUUID) {
    body.client_id = crypto.randomUUID()
  }
  return request('/api/positions/execute', { method: 'POST', data: body })
}

/** 实盘：互通健康快照（下行探测时延/上行回报新鲜度/熔断详情） */
/** Live: connectivity snapshot (downlink probe latency / uplink report freshness / breaker) */
// 对应 GET /api/qmt/state，返回 { enabled, mode, tripped, trip_reason, trip_at, gateway_url,
//   last_probe_at, last_probe_ok, last_latency_ms, last_report_at, last_report_kind }
// §EXT-BRAIN-1104 另带 external_brain（档位数字 0-4）与 external_brain_reason（给人看的一句话）：
// 前端只按数字分形（判档与文案的唯一真源在 utils/liveBrain.js），不解析那句 reason。
export async function fetchQMTState() {
  return request('/api/qmt/state')
}

/** 实盘：网关 active 通道与双路径状态（§QMT-DUAL） */
/** Live: gateway active broker and dual-path liveness (miniQMT / QMT bridge) */
// 对应 GET /api/qmt/broker，返回 { ok, broker, broker_connected, xt_connected, queued_connected }
export async function fetchQMTBroker() {
  return request('/api/qmt/broker')
}

/** 实盘：切换网关 active 通道（仅 admin；xt=miniQMT 兼容 / queued=QMT 内置桥兜底） */
/** Live: switch gateway active broker (admin only) */
// 对应 POST /api/qmt/broker，body { broker: 'xt' | 'queued' }
export async function switchQMTBroker(broker) {
  return request('/api/qmt/broker', { method: 'POST', data: { broker } })
}

/** 实盘配置：当前账号的实盘参数与战法白名单（token 脱敏回显） */
/** Live config: account's trading params and strategy whitelist (token masked) */
// 对应 GET /api/config/qmt，返回 { enabled, mode, gateway_url, token_masked, price_type,
//   fixed_amount, max_positions, initial_capital, strategies, daily_max_buys,
//   daily_budget_amount, auto_sell, miss_heartbeat_sec, known_strategies, halted }
export async function fetchQMTConfig(opts = {}) {
  // 2026-11-10 Q10：允许调用点显式放宽超时（设置页执行层风控面板传 20s）——
  // 服务端 GET 本身即时返回（qmt.go diag 实证），超时大概率出在传输/排队层，
  // 10s 默认值在这种场景下会把面板打成「读取失败，禁止保存」。
  return request('/api/config/qmt', opts)
}

/** 实盘配置保存：局部更新（仅传需要修改的字段，后端校验后进入待生效队列，交易时段自动生效；
 *  例外：显式携带 halted 属 kill-switch 语义（§U-3），立即生效不入队） */
/** Save live config: partial update — only send changed fields; backend validates then hot-reloads */
// 对应 POST /api/config/qmt；token 留空或传脱敏哨兵=保持原值
export async function updateQMTConfig(data) {
  return request('/api/config/qmt', { method: 'POST', data })
}

/** 实盘交易流水与整体盈亏（已实现/浮动/按战法归因） */
/** Live trade ledger and overall PnL (realized / unrealized / per-strategy attribution) */
// 对应 GET /api/qmt/trades，返回 { summary:{realized_pnl, unrealized_pnl, total_pnl,
//   trade_count, wins, losses}, by_strategy:[...], fills:[...最近100笔倒序] }
export async function fetchQMTTrades(page = 1, pageSize = 100) {
  // §F9：page/page_size 让「加载更早成交」可继续向历史翻；缺省仍是最近 100 笔。
  return request(`/api/qmt/trades?page=${encodeURIComponent(page)}&page_size=${encodeURIComponent(pageSize)}`)
}

/** §TRADE-LEDGER（2026-11-13）：交易台账（一行=一笔买入成交+闭环进度）。
 *  对应 GET /api/qmt/trade-results，返回 { rows, summary, total, page, page_size, total_pages }。 */
export async function fetchTradeResults(page = 1, pageSize = 100) {
  return request(`/api/qmt/trade-results?page=${encodeURIComponent(page)}&page_size=${encodeURIComponent(pageSize)}`)
}

/** 实盘：当日委托列表（§U-2 撤单 UI 数据源；仅当日，含 order_id 供撤单） */
/** Live: today's order tickets (data source for the cancel UI) */
// 对应 GET /api/qmt/orders，返回 [{ order_id, signal_id, code, side, status, price, qty, created_at }]
// §SUBSCRIPTION（2026-11-01）：后端识别开关打开后，每行还会带 `subscription`（是否申购类）与
// `subscription_reason`（only-segment / unlisted）。**这是标注字段，不是过滤条件**——
// 申购行照常出现在列表里（owner 裁决 7：能看，不隐藏）；开关关闭时两个键根本不下发，
// 所以前端必须按"字段缺席＝未知"处理，不许把 undefined 当成 false 之外的任何含义。
export async function fetchQMTOrders() {
  return request('/api/qmt/orders')
}

/**
 * 收盘对账读数（§CLOSE-RECON 的产品出口，§FIX-20261028-F06）。
 *
 * 对应 GET /api/qmt/close-snapshot（admin），返回三态：
 *   { available:true,  snapshot:{ day, at, orders_n, positions_n, trades_n } }
 *   { available:false, reason:"网关尚未产出收盘对账…" }
 *   502/503 时 request() 会抛出带后端文案的错误（调用方必须渲染失败态，不得显示 0）。
 * 为什么要这个包装：读数来自网关 /admin/status，Go 侧只透传不重算；界面拿到
 * available:false 与 502 是两件事（"还没产出" vs "网关读不到"），前端要分开显示。
 * English: close-reconciliation readout passthrough (available:false is NOT "zero trades").
 */
export async function fetchCloseSnapshot() {
  // §F8-20261114：同 pending-review，409 配置态透传 gateway_not_configured
  try {
    return await request('/api/qmt/close-snapshot')
  } catch (e) {
    if (e && e.status === 409) e.code = e.code || 'gateway_not_configured'
    throw e
  }
}

/** 实盘 kill-switch：置位/解除人工紧急停止（§R4-1/§U-2；资损级，仅 admin） */
/** Live kill-switch: engage/release manual emergency halt (admin only) */
// 对应 POST /api/qmt/halt，body { halted: true|false }，返回 { ok, halted, cancelled, failed }
// §0925EVE-A2：failed 为撤单失败明细数组 [{ order_id, reason }]，恒为数组（全成功时是 []）；
// 部分失败仍返回 200——停止交易没撤干净不是请求失败，但调用方必须把明细渲染给操作者。
// English: response now carries cancelled count + non-null failure list so partial halts stay visible.
export async function qmtHalt(halted) {
  return request('/api/qmt/halt', { method: 'POST', data: { halted } })
}

/** 实盘：手动撤单（§R4-1/§U-2，仅未成交委托可撤；已成交/已撤回 409） */
/** Live: manually cancel one order (unfilled only; terminal → 409) */
// 对应 POST /api/qmt/cancel/{order_id}
// §CANCEL-STATE（2026-10-28）：成功返回 **202 {ok:'1', status:'撤单中', order_id}**——
// 受理撤单请求 ≠ 交易所已撤成（集合竞价/已成交会被拒），终态由回报/委托表快照推进。
// 禁撤窗口内后端直接 409（不发请求），错误体含窗口标签。
export async function qmtCancel(orderId) {
  return request('/api/qmt/cancel/' + encodeURIComponent(orderId), { method: 'POST', data: {} })
}

/** 实盘：触发交割单三方对账（§WS-B/§U-2，report_only 仅比对 / sync_fills 补记缺失） */
/** Live: trigger settlement reconciliation (report_only / sync_fills) */
// 对应 POST /api/qmt/settle，body { day?, mode? }，返回 { ok, day, mode, diff }
export async function qmtSettle(data = {}) {
  return request('/api/qmt/settle', { method: 'POST', data })
}

/** 实盘：交割单对账历史（§WS-B/§U-2，最近差异快照） */
/** Live: settlement reconciliation history (recent diffs) */
// 对应 GET /api/qmt/settle/history，返回 { ok, diffs:[{day,missing_in_local,extra_in_local,mismatch,...}] }
export async function fetchQMTSettleHistory() {
  return request('/api/qmt/settle/history')
}

/** 实盘：成交勘误台账（§FILL-AMEND 2026-09-23，仅 admin） */
/** Live: fill-amendment ledger (admin only) */
// 对应 GET /api/qmt/fill-amendments?status=&limit=，返回 { ok, amendments:[{id,fill_id,amend_key,
//   orig_side,new_side,reason,operator,status,created_at,applied_at}] }
// status 留空=全部；'pending' 即"已提交、尚未批准"的影子条目（不改任何账目数字）。
export async function fetchFillAmendments(status = '', limit = 100) {
  const q = new URLSearchParams()
  if (status) q.set('status', status)
  if (limit) q.set('limit', String(limit))
  const suffix = q.toString() ? `?${q}` : ''
  return request('/api/qmt/fill-amendments' + suffix)
}

/** 实盘：提交一笔成交的人工改判（待批准影子态，§FILL-AMEND） */
/** Live: submit one pending per-fill side correction */
// 对应 POST /api/qmt/fill-amendments，body { fill_id, new_side, reason }。
// ⚠ 只带 fill_id：匹配锚点（trade_id / 复合键）由服务端从原始成交行读出，前端不自报锚点，
// 否则一个写歪的锚就是一条永久匹配不到成交的死勘误。reason 必填（后端 400）。
export async function createFillAmendment({ fillId, newSide, reason }) {
  return request('/api/qmt/fill-amendments', {
    method: 'POST',
    data: { fill_id: fillId, new_side: newSide, reason },
  })
}

/** 实盘：批准一笔勘误生效（唯一让账目数字变动的动作，§FILL-AMEND） */
/** Live: approve one amendment (the only action that moves the books) */
export async function applyFillAmendment(id) {
  return request(`/api/qmt/fill-amendments/${encodeURIComponent(id)}/apply`, { method: 'POST', data: {} })
}

/** 实盘：撤销一笔勘误（数字立刻回到柜台原始方向，§FILL-AMEND） */
/** Live: revoke an amendment (books snap back to the raw broker side) */
export async function revokeFillAmendment(id) {
  return request(`/api/qmt/fill-amendments/${encodeURIComponent(id)}/revoke`, { method: 'POST', data: {} })
}

/** 实盘：账本守恒自检（只读、只报数，绝不动账，§FILL-AMEND） */
/** Live: read-only book conservation self-check */
// 对应 GET /api/qmt/fills/conservation?day=YYYY-MM-DD，返回 { ok, report:{
//   user_id, day, applied_amendments, positions_checked, positions_ok, position_lines[],
//   cash:{checked, skip_reason, expected, actual, diff}, ok } }
export async function fetchFillConservation(day = '') {
  const suffix = day ? `?day=${encodeURIComponent(day)}` : ''
  return request('/api/qmt/fills/conservation' + suffix)
}

/** 模拟盘：总开关与绩效/信号质量统计 */
/** Paper trading: master switch plus performance/signal-quality stats */
// 对应 GET /api/paper/state，返回 { enabled, stats:{...} }
// Maps to GET /api/paper/state; returns { enabled, stats:{...} }
export async function fetchPaperState() {
  return request('/api/paper/state')
}

/** 模拟盘：当前持仓（含实时估值价/浮盈/信号价参照） */
/** Paper trading: open positions (with live mark price, floating P/L and signal-price reference) */
// 对应 GET /api/paper/positions
export async function fetchPaperPositions() {
  return request('/api/paper/positions')
}

/** 模拟盘：成交记录（最新在前） */
/** Paper trading: fill records (newest first) */
// 对应 GET /api/paper/trades
export async function fetchPaperTrades() {
  return request('/api/paper/trades')
}

/** 模拟盘：订单生命周期记录（信号→订单→成交/拒绝 全留痕，最新在前） */
/** Paper order-lifecycle records (signal→order→outcome audit, newest first) */
// 对应 GET /api/paper/orders，返回当日全部订单生命周期留痕记录（最新在前）
// §FIX-20261028-F13（2026-10-29）：服务端已做**传输层**分页（响应体仍是裸数组，
// 总数走响应头 X-Total-Count）。这里透传 limit/offset，并把总数以 `total` 暴露给调用方——
// 不传参数时服务端缺省 500 行，旧调用点无需改动即可受益（600KB → <200KB）。
// 注意：`request()` 目前只返回 body，所以总数通过第二个返回值给出；调用方按需取用。
export async function fetchPaperOrders(limit, offset) {
  return request('/api/paper/orders' + paperOrdersQuery(limit, offset))
}

// §FIX-20261028-F13 查询串拼装单独一个函数：契约台账派生（§115）要求 request() 首参
// 直接以路径字面量开头，路径整段落进变量会让该调用点脱离射程（Q1/Q3 双双失明）。
// English: keep the literal path inline in request() so the contract-ledger derivation
// still sees the call site; only the query string is computed.
function paperOrdersQuery(limit, offset) {
  const q = []
  if (limit !== undefined && limit !== null) q.push('limit=' + encodeURIComponent(limit))
  if (offset !== undefined && offset !== null) q.push('offset=' + encodeURIComponent(offset))
  return q.length ? '?' + q.join('&') : ''
}

// §FIX-20261028-F13：需要总数时用这个变体（返回 { orders, total }）。
// 为什么单独一个函数：主调用点（Paper.jsx 的委托表）只要数组，改它的返回形状会波及 3 处 setState；
// 需要分页信息的调用方显式选这个。
export async function fetchPaperOrdersPage(limit, offset) {
  const path = '/api/paper/orders' + paperOrdersQuery(limit, offset)
  // 走 fetch 直连才能读响应头（request() 只解 body）。鉴权头与 baseUrl 与 request() 同源。
  // 鉴权头与 request() 同源：本地有 token 就带 Bearer（只读 GET，不需要 Content-Type）
  const token = getToken() || ''
  const headers = token ? { Authorization: 'Bearer ' + token } : {}
  const res = await fetch(baseUrl() + path, { headers, credentials: 'include' })
  if (!res.ok) {
    const err = await res.json().catch(() => ({}))
    throw new Error(err.error || ('委托列表读取失败（HTTP ' + res.status + '）'))
  }
  const orders = await res.json()
  const total = Number(res.headers.get('X-Total-Count'))
  return { orders: Array.isArray(orders) ? orders : [], total: Number.isFinite(total) ? total : null }
}

/** 模拟盘：净值曲线 */
/** Paper trading: equity curve */
// 对应 GET /api/paper/equity
export async function fetchPaperEquity() {
  return request('/api/paper/equity')
}

/** 模拟盘：自检诊断（持仓/成交/订单/净值是否为空 + paper.json 文件状态）
 *  对应 GET /api/paper/selfcheck，用于排查模拟盘"数据为空"的成因
 */
/** Paper trading: self-check diagnostics (positions/trades/orders/equity emptiness + paper.json file state).
 * 对应 GET /api/paper/selfcheck */
export async function fetchPaperSelfCheck() {
  return request('/api/paper/selfcheck')
}

/** §SIGNAL_CONTROLLER 模拟盘战法开关面板：GET /api/paper/strategies
 * 返回 { strategies, blacklist, shadow_blacklist, known_strategies:[{id,name,kind}] } */
export async function fetchPaperStrategies() {
  return request('/api/paper/strategies')
}

/** §SIGNAL_CONTROLLER 保存模拟盘战法白名单/黑名单：POST /api/paper/strategies
 * 空 strategies = 默认全集（内置四形态+已启用库规则；动量需显式开启） */
export async function updatePaperStrategies(strategies, blacklist) {
  return request('/api/paper/strategies', { method: 'POST', data: { strategies, blacklist } })
}

/** §F-4（20260917 缺陷修复批）模拟盘撮合配置（总开关/自动卖出/单笔资金/做空预算等，改后即热生效）
 * 对应 GET /api/paper/config：{enabled, auto_sell, fixed_amount, max_positions, initial_capital,
 *  short_enabled, short_capital, engine_enabled, engine_auto_sell} */
export async function fetchPaperConfig() {
  return request('/api/paper/config')
}

/** §F-4 局部更新撮合配置：POST /api/paper/config（只传要改的字段，未传字段保持原值） */
export async function updatePaperConfig(cfg) {
  return request('/api/paper/config', { method: 'POST', data: cfg })
}

/** §SIGNAL_CONTROLLER 信号控制器裁定留痕：GET /api/signalctl/verdicts?limit=N
 * 返回 { verdicts:[{channel,verdict,stage,code,strategy,reason,shadow,at}], count } */
export async function fetchSignalVerdicts(limit) {
  return request('/api/signalctl/verdicts?limit=' + (limit || 50))
}

/** §F-5（20260917 缺陷修复批）风控闸口状态：GET /api/risk/gates?day=YYYY-MM-DD（admin）。
 * 返回 { day, gates:[{user_id,gate,hits,last_reason,updated_at}], switches:{...}, time } */
export async function fetchRiskGates(day) {
  return request('/api/risk/gates' + (day ? '?day=' + encodeURIComponent(day) : ''))
}

/** §D-1（GAP_VERIFY_20260917_PM）夜间信号质量研究报告历史：GET /api/research/paper-reports?limit=N（admin）。
 * 返回 { reports:[{date,user_id,created_at,summary:{generated_at,trades,daily,attribution,emotion}}], count } */
export async function fetchPaperResearchReports(limit) {
  return request('/api/research/paper-reports?limit=' + (limit || 30))
}

/** §D-3（GAP_VERIFY_20260917_PM）规则配置快照列表：GET /api/config/history（admin）。
 * 返回 { snapshots:[{snapshot_ts,path}] }；?diff=TS 返回 { snapshot_ts, diff }（行级文本 diff） */
export async function fetchConfigHistory(diffTs) {
  return request('/api/config/history' + (diffTs ? '?diff=' + encodeURIComponent(diffTs) : ''))
}

/** §D-3 规则配置回滚：POST /api/config/rollback {snapshot_ts}（admin，原子恢复+审计） */
export async function rollbackConfig(snapshotTs) {
  return request('/api/config/rollback', { method: 'POST', data: { snapshot_ts: snapshotTs } })
}

/** §D-3 战法参数快照列表：GET /api/research/strategies/snapshots（auth）。
 * 返回 { snapshots:[{snapshot_ts,path}] } */
export async function fetchStrategySnapshots() {
  return request('/api/research/strategies/snapshots')
}

/** §D-3 战法参数回滚：POST /api/research/strategies/rollback {snapshot_ts}（admin） */
export async function rollbackStrategyParams(snapshotTs) {
  return request('/api/research/strategies/rollback', { method: 'POST', data: { snapshot_ts: snapshotTs } })
}

/** 模拟盘：手动买入（信号页"模拟买入"按钮触发）。qty>0 时按用户输入价格/数量成交（静态记账，
 *  qty 单位为股数——调用方负责手数×100 换算，见 §FIX-1(20260919)），price=0 回退实时价；
 *  qty<=0 回退固定金额整手（旧行为）。 */
/** Paper trading: manual buy (signal-page "paper buy" button). qty>0 fills the typed price/count in
 *  SHARES (callers convert lots ×100, see §FIX-1 20260919); price=0 falls back to the live quote;
 *  qty<=0 falls back to fixed-amount whole lots. */
// 对应 POST /api/paper/buy，data: { code, name, strategy, strategy_type, strategy_id, signal_price, price, qty }
// §C 归属字段：信号页模拟买入传原信号的 strategy_type/strategy_id，买入归入对应战法资金池；
// 纯手动（持仓页）不传 → 其他池（旧行为）。
export async function buyPaperPosition(code, name, strategy, signalPrice, price, qty, strategyType, strategyId) {
  return request('/api/paper/buy', {
    method: 'POST',
    data: {
      code, name, strategy,
      strategy_type: strategyType || '', strategy_id: strategyId || '',
      signal_price: signalPrice || 0, price: price || 0, qty: qty || 0,
    },
  })
}

/** 模拟盘：手动卖出。qty>0 时按指定数量减仓（股数，调用方手数×100 换算；price>0 用输入价，
 *  price=0 回退实时价；qty>=持仓=清仓），qty<=0 时按实时价清仓（旧行为）。 */
/** Paper trading: manual sell. qty>0 trims the typed count in SHARES (callers convert lots ×100;
 *  price>0 uses the typed price, price=0 falls back to the live quote; qty>=position closes it),
 *  qty<=0 closes at the live price (legacy). */
// 对应 POST /api/paper/sell，data: { code, price, qty }
export async function sellPaperPosition(code, price, qty) {
  return request('/api/paper/sell', { method: 'POST', data: { code, price: price || 0, qty: qty || 0 } })
}

/** §SHORT-4 模拟盘：融券买回平仓（price=0 走实时价）。返回 { ok, realized } */
// 对应 POST /api/paper/short_cover，data: { code, price }
export async function shortCoverPaper(code, price) {
  return request('/api/paper/short_cover', { method: 'POST', data: { code, price: price || 0 } })
}

/** 模拟盘：单池清盘（只清指定战法资金池的持仓与持久化表现，不影响其余池与全局净值/成交） */
/** Paper trading: reset a single strategy pool (clears only that pool's positions & persisted perf;
 *  other pools and the global equity/fill log are untouched) */
// 对应 POST /api/paper/pool/reset，data: { pool }
export async function resetPaperPool(pool) {
  // §F2-20261114（owner 裁决）：破坏性写面必须带 confirm 字面量
  return request('/api/paper/pool/reset', { method: 'POST', data: { pool: pool || '', confirm: 'RESET_POOL' } })
}

/** 模拟盘：分仓池级配置（全局持仓上限 + 每池持仓上限/资金分配，与全局资金/上限解耦可自定义）。
 *  总和守恒：Σ池资金=总现金，Σ池上限≤全局上限（前端校验）。 */
/** Paper trading: pool-level config (global position cap + per-pool caps/cash allocation, decoupled
 *  from the global capital/cap and customizable). Conservation: Σpool cash = total cash,
 *  Σpool caps ≤ the global cap (checked on the frontend). */
// 对应 POST /api/paper/pool/config，data: { max_positions, max_distinct_stocks, pool_caps, pool_rules, pool_allocs }
// §A3 新增 poolRules：每池买入纪律 {key:{max_daily_buys,cooldown_minutes,min_score,budget_pct_per_day}}；
// 传 {} 有语义（清空全部池规则）；null/undefined = 不触碰纪律设置。
// §第3步 追加 maxDistinctStocks（放在末位以保证既有调用向后兼容）：持有股票种类数硬上限，
// 不受预算模式影响；null/undefined = 不触碰，>=0 生效（0=不设限）。
export async function configPaperPools(maxPositions, poolCaps, poolAllocs, poolRules, maxDistinctStocks) {
  // §反馈解耦：各字段按"是否传入"独立生效——null=不触碰该类设置；
  // poolAllocs 传空对象 {} 是有语义的（显式清除自定义恢复均分），不能与 null 混淆。
  const data = {}
  if (maxPositions !== null && maxPositions !== undefined && maxPositions >= 0) {
    data.max_positions = maxPositions
  }
  if (maxDistinctStocks !== null && maxDistinctStocks !== undefined && maxDistinctStocks >= 0) {
    data.max_distinct_stocks = maxDistinctStocks
  }
  if (poolCaps && Object.keys(poolCaps).length) data.pool_caps = poolCaps
  if (poolAllocs !== null && poolAllocs !== undefined) data.pool_allocs = poolAllocs
  if (poolRules !== null && poolRules !== undefined) data.pool_rules = poolRules
  return request('/api/paper/pool/config', { method: 'POST', data })
}

/** 模拟盘：清盘重置（按最后估值价平仓，重置现金/成交/净值；initialCapital>0 时自定义初始资金，
 *  maxPositions>0 时自定义持仓上限，0=不设限） */
/** Paper trading: liquidate and reset (liquidate at last mark, reset cash/trades/equity; a positive
 *  initialCapital also customizes the starting capital; a positive maxPositions sets a position cap,
 *  0 = unlimited) */
// 对应 POST /api/paper/reset
export async function resetPaper(initialCapital, maxPositions) {
  const data = { confirm: 'RESET_PAPER' } // §F2-20261114：清盘/注入两分支都必带 confirm
  if (initialCapital > 0) data.initial_capital = initialCapital
  if (maxPositions > 0) data.max_positions = maxPositions
  return request('/api/paper/reset', { method: 'POST', data })
}

/** 更新持仓数据（仅持仓整表；可用资金不走这里） */
/** Full-table holdings sync only — available cash never travels on this endpoint */
// 对应 POST /api/holdings，data.holdings 为完整持仓快照，整体覆盖保存（后端会把没出现在
// 载荷里的本账号手动持仓删档）。
// §0929CONTRACT-IGNORED：旧注释写"含可用资金"是假的——该端点从来不消费 available_balance
// （§P1-11 起资金只认 /api/holdings/balance），现在带上它后端会在响应 ignored_fields 里点名。
// Maps to POST /api/holdings; the legacy available_balance field is echoed back as ignored.
export async function updateHoldings(data) {
  return request('/api/holdings', { method: 'POST', data })
}

/** §P1-11（2026-09-15）仅更新可用资金 */
/** §P1-11: update available cash only — narrow endpoint, never touches the holdings list */
// 对应 POST /api/holdings/balance；与整表 saveHoldings 解耦，避免并发整表覆盖
// Maps to POST /api/holdings/balance; decoupled from the full-replace holdings sync
export async function updateHoldingsBalance(availableBalance) {
  return request('/api/holdings/balance', { method: 'POST', data: { available_balance: availableBalance } })
}

/** §E1（2026-09-26 盈亏单轨）纸面「清零」：后端按自己的算式把显示偏移入账（append-only 留痕） */
/** §E1: paper "reset to zero" — the backend computes and appends the display offset (audit trail row) */
// 对应 POST /api/holdings/pnl-offset {"reset":true}；旧版只写 localStorage('pnl_offset')，
// 换浏览器即丢、无痕迹；现在校准动作本身入库，opslog 同步留痕。返回 {pnl_offset, id}。
// Maps to POST /api/holdings/pnl-offset; replaces the old localStorage-only calibration.
export async function resetPaperPnlOffset(note) {
  return request('/api/holdings/pnl-offset', { method: 'POST', data: { reset: true, note: note || '' } })
}

/** 增量买入/加仓：追加一笔(价格,数量)，后端按加权平均重算成本与累计数量 */
/** Incremental buy / add: append a lot (price, quantity); backend recalculates weighted-average cost and total quantity */
// 对应 POST /api/holdings/{code}/add，返回 { holding: {...} }
// Maps to POST /api/holdings/{code}/add; returns { holding: {...} }
export async function addHoldingLot(code, price, quantity) {
  return request('/api/holdings/' + encodeURIComponent(code) + '/add', { method: 'POST', data: { price, quantity } })
}

/** 更新成本价：直接设置该持仓成本（批次明细重建为一条合成批次） */
/** Update the cost price: set the holding cost directly (lot details are rebuilt as one synthetic lot) */
// 对应 POST /api/holdings/{code}/cost，返回 { holding: {...} }
// Maps to POST /api/holdings/{code}/cost; returns { holding: {...} }
export async function setHoldingCost(code, price) {
  return request('/api/holdings/' + encodeURIComponent(code) + '/cost', { method: 'POST', data: { price } })
}

/** 清仓：按清仓价卖出该持仓，后端计算并记录盈亏 */
/** Close out: sell the holding at the close price; backend computes and records the P&L */
// 对应 POST /api/holdings/{code}/close，返回 { profit_pct, profit_amount, ... }
// Maps to POST /api/holdings/{code}/close; returns { profit_pct, profit_amount, ... }
export async function closeHolding(code, price) {
  return request('/api/holdings/' + encodeURIComponent(code) + '/close', { method: 'POST', data: { price } })
}

/** 减仓：按卖出价卖出部分数量（FIFO 扣减批次，重算加权成本） */
/** Trim position: sell a partial quantity at the sell price (FIFO lot deduction, recalculated weighted cost) */
// 对应 POST /api/holdings/{code}/sell，返回 { holding: {...} }；全部卖出时返回 { closed: true }
// Maps to POST /api/holdings/{code}/sell; returns { holding: {...} }, or { closed: true } when fully sold
export async function sellHoldingLot(code, price, quantity) {
  return request('/api/holdings/' + encodeURIComponent(code) + '/sell', { method: 'POST', data: { price, quantity } })
}

// ── 板块热点 ──
// ── Sector hotspots ──

/** 获取热门板块数据 */
/** Fetch hot sector data */
// 对应 GET /api/sector/hot，返回当前热门板块及其涨幅等
// Maps to GET /api/sector/hot; returns the current hot sectors and their gains etc.
export async function fetchSectorHot() {
  return request('/api/sector/hot')
}

/** 获取当日热点板块轮次记录（历史快照） */
/** Fetch today's hot sector rotation records (historical snapshots) */
// 对应 GET /api/sector/hot/records，返回各轮次板块快照，用于复盘
// Maps to GET /api/sector/hot/records; returns per-round sector snapshots for review
export async function fetchSectorHotRecords() {
  return request('/api/sector/hot/records')
}

// ── 行情快照 ──
// ── Market snapshot ──

/** 获取全市场行情快照 */
/** Fetch the whole-market quote snapshot */
// 对应 GET /api/snapshot，返回全市场标的的最新行情
// Maps to GET /api/snapshot; returns the latest quotes for all instruments
export async function fetchSnapshot() {
  return request('/api/snapshot')
}

/** 获取热门个股快照 */
/** Fetch the hot-stock snapshot */
// 对应 GET /api/snapshot/hot，返回热度较高的个股行情子集
// Maps to GET /api/snapshot/hot; returns a subset of quotes for high-turnover stocks
export async function fetchHotSnapshot() {
  return request('/api/snapshot/hot')
}

// ── 个股评分 ──
// ── Stock evaluations ──

/** 获取全市场个股多维度评分（N形/龙头/双凸/回头/动量） */
/** Fetch whole-market multi-dimension stock scores (N-shape / dragon / double-bump / dragon-return / momentum) */
// 对应 GET /api/evaluations，返回个股在各战法维度下的评分结果
// Maps to GET /api/evaluations; returns per-stock scores for each strategy dimension
export async function fetchEvaluations() {
  return request('/api/evaluations')
}

// ── IPO 日历 ──
// ── IPO calendar ──

// 本地缓存键：用于按天缓存 IPO 日历，减少不必要的后端请求
// Local cache key for caching the IPO calendar per day to reduce unnecessary backend requests
const IPO_CACHE_KEY = 'ipo_calendar_cache_v1'

/**
 * 获取 IPO 日历数据（按日缓存：同一天内首次调用才请求后端，其余直接读缓存）
 * Fetch IPO calendar data (cached per day: only the first call of a day hits the backend, later reads use the cache)
 * 原理：
 * How it works:
 *  - 以当天日期（YYYY-MM-DD，UTC 日期）作为缓存标识；
 *  - the current date (YYYY-MM-DD, UTC) is used as the cache key;
 *  - 命中缓存且数据结构合法则直接返回本地数据，避免重复请求；
 *  - a valid cached structure returns the local data directly, avoiding duplicate requests;
 *  - 未命中则请求 GET /api/ipo/calendar，成功后把当天日期与数据一并写回 localStorage。
 *  - otherwise it requests GET /api/ipo/calendar and writes back both the date and data to localStorage on success.
 */
// 打新日历：近两周新股（外部数据源，失败返回空）
export async function fetchIPOCalendar() {
  const today = new Date().toISOString().slice(0, 10)
  try {
    const raw = localStorage.getItem(IPO_CACHE_KEY)
    if (raw) {
      const d = JSON.parse(raw)
      // 命中当日缓存则直接返回，避免重复请求
      // Return the cached data when it matches today, avoiding a duplicate request
      if (d.date === today && Array.isArray(d.data)) return d.data
    }
  } catch (_) {}
  const data = await request('/api/ipo/calendar')
  try {
    // 拉取成功后按当天日期写入缓存
    // Write the cache under today's date after a successful fetch
    localStorage.setItem(IPO_CACHE_KEY, JSON.stringify({ date: today, data }))
  } catch (_) {}
  return data
}

// ── 个股查询 ──
// ── Stock lookup ──

/**
 * 根据代码查询个股信息（名称、现价等）
 * Look up stock info by code (name, current price, etc.)
 * 说明：code 经 encodeURIComponent 编码后作为查询参数拼入 URL，
 * Note: code is encoded with encodeURIComponent and appended as a query parameter,
 *       避免股票代码中的特殊字符干扰请求。
 *       so special characters in the code do not break the request.
 * @param {string} code - 股票代码
 * @param {string} code - the stock code
 * 对应后端 GET /api/stock/lookup?code=...，返回个股名称/现价等基础信息
 */
// 个股速查：行情快照（抽屉头部数据源）
export async function fetchStockLookup(code) {
  return request('/api/stock/lookup?code=' + encodeURIComponent(code))
}

/**
 * 批量查询「代码→股票名」旁证（只读本地股票池表，不打行情上游）
 * Batch lookup of code→stock name from the local universe table (no upstream quote call).
 * §0929FILL-NAME（FIX_PLAN_20260929 ⑦）：实盘成交簿 fills 没有 name 列，「交易流水」页此前只能看代码，
 * 人工核对柜台回单要拿代码去反查名字。这里补的是**展示旁证**：
 * 名称永不参与幂等锚（(order_id,traded_at,price,qty)+trade_id）、账目计算与勘误定位。
 * 返回 { names: { '600000.SH': '浦发银行' } }——查不到的代码**没有键**，调用侧据此显示「—」，
 * 不许把缺键当空串（空串会让单元格变成"看起来像名字"的空白）。
 * @param {string[]} codes - 股票代码数组（后端单次上限 200 个）
 * 对应后端 GET /api/stock/names?codes=a,b,c
 */
// 代码→股票名批量旁证（成交流水名称列）
export async function fetchStockNames(codes) {
  const list = (Array.isArray(codes) ? codes : []).filter((c) => c && String(c).trim())
  // 空集合直接给空结果：一个请求都不发（首屏无成交时不该为名称列打后端）
  if (list.length === 0) return Promise.resolve({ names: {} })
  return request('/api/stock/names?codes=' + encodeURIComponent(list.join(',')))
}

// ── 资讯 ──
// ── News ──

/**
 * 获取新闻资讯
 * Fetch news
 * @param {boolean} [all] - 是否获取全部（含历史）资讯；true 时追加 ?all=true 查询参数
 * @param {boolean} [all] - whether to fetch all (including historical) news; appends ?all=true when true
 * 对应后端 GET /api/news（all=true 时追加 ?all=true，返回含历史的全部资讯）
 */
// 资讯列表（all=true 含未过滤条目）
export async function fetchNews(all) {
  return request(all ? '/api/news?all=true' : '/api/news')
}

/**
 * 手动 LLM 补推：强制重新拉取最近新闻并重跑 Stage0+Stage2 分析。
 * Manual LLM re-push: force a refetch of recent news and rerun the Stage0+Stage2 analysis.
 * 用于早盘/盘中 LLM 上游抖动导致整批新闻未被分析时的补救。
 * A remedy for when upstream LLM flakiness during the morning/intraday caused a whole batch to be left unanalyzed.
 * 异步执行，返回 202 表示已触发。
 * Runs asynchronously; a 202 response means it has been triggered.
 * 对应后端 POST /api/news/reanalyze
 */
// 手动触发一次新闻重新归因
export async function reanalyzeNews() {
  // §F2-20261114 D 类幂等：带 client_id，重复点击在服务端 5 分钟窗口内只触发一次补推
  const cid = 'reanalyze-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8)
  return request('/api/news/reanalyze?client_id=' + encodeURIComponent(cid), { method: 'POST' })
}

// ── 自选股 ──
// ── Watchlist ──

/** 获取自选股列表 */
/** Fetch the watchlist */
// 对应 GET /api/watchlist，返回自选股数组
// Maps to GET /api/watchlist; returns an array of watchlist stocks
export async function fetchWatchlist() {
  return request('/api/watchlist')
}

/** 添加自选股 */
/** Add a watchlist stock */
// 对应 POST /api/watchlist，请求体 { code } 传入股票代码
// Maps to POST /api/watchlist; the body { code } carries the stock code
export async function addWatchlist(code) {
  return request('/api/watchlist', { method: 'POST', data: { code } })
}

/** 移除自选股 */
/** Remove a watchlist stock */
// 对应 DELETE /api/watchlist，请求体 { code } 传入股票代码
// Maps to DELETE /api/watchlist; the body { code } carries the stock code
export async function removeWatchlist(code) {
  return request('/api/watchlist', { method: 'DELETE', data: { code } })
}

// ── 交易动作 ──
// ── Trade actions ──

/** 对某信号执行买入 / 忽略操作 */
/** Perform a buy / ignore action on a signal */
// 对应 POST /api/action，请求体 { code, action, strategy }；
// Maps to POST /api/action; the body is { code, action, strategy };
// action 取 'buy'（买入）或 'ignore'（忽略，§F-1：带战法定位墓碑，绝不触达实盘下单通道）
// action is 'buy' or 'ignore' (§F-1: ignore carries the strategy key for tombstoning and can never place orders)
export async function actionSignal(code, action, strategy) {
  return request('/api/action', { method: 'POST', data: { code, action, strategy: strategy || '' } })
}

// ── 市场时段追踪（非交易时段仅首次加载） ──
// ── Market session tracking (first load only in non-trading hours) ──
// 原理：后端按市场会话（session）推送数据，前端以模块级变量 _lastSession
// How it works: the backend pushes data per market session; the frontend keeps the last consumed
// 记录最近一次消费的会话期号。当会话号发生变化（进入新的一天或新交易时段）时，
// session number in the module-level _lastSession. When the session number changes (a new day or new trading session),
// 视为“新会话”，用于控制在非交易时段内只做一次数据加载，避免重复请求。
// it counts as a "new session" and limits non-trading hours to a single load, avoiding duplicate requests.

// 模块级会话期号缓存：-1 表示尚未记录任何会话
// Module-level cached session number: -1 means no session recorded yet
let _lastSession = -1

/** 获取上次记录的会话期号 */
/** Get the previously recorded session number */
export function getLastSession() { return _lastSession }

/** 设置当前会话期号 */
/** Set the current session number */
export function setLastSession(s) { _lastSession = s }

/** 判断当前会话是否为不同于上次的新会话 */
/** Whether the given session is new compared with the last one */
// 原理：与会话号不一致则为新会话，并同步更新记录；相同则返回 false
// How it works: a different session number is a new session and updates the record; identical numbers return false
export function isNewSession(session) {
  if (session === _lastSession) return false
  _lastSession = session
  return true
}

/** 判断某会话是否为交易时段（早盘=1，午盘=3） */
/** Whether a session is a trading session (morning=1, afternoon=3) */
// 说明：session 为后端约定的枚举值，1 表示早盘交易时段、3 表示午盘交易时段
// Note: session is a backend-defined enum; 1 = morning trading session, 3 = afternoon trading session
export function isTradingSession(session) {
  return session === 1 || session === 3 // SessionMorningTrade=1, SessionAfternoonTrade=3
}

/** §CAPITAL-TURNOVER-OBS（2026-12-31）资金周转/持仓年龄/信号热度只读读数 */
export function fetchCapitalHealth() {
  return request('/api/positions/capital-health')
}

