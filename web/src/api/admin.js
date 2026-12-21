// ── API 封装层 admin.js（§B-01 2026-12-21 自 index.js 按域拆出；index.js 保持 re-export 兼容）──
import { request } from './core.js'

// ── 用户/账号管理（仅 admin）──
// ── User / account management (admin only) ──

/** 获取全部用户列表与权限位清单 */
/** Fetch the full user list and permission-bit catalog */
// 对应 GET /api/admin/users，返回 { users: [...], perms: [...] }；users 为公开视图（不含密码/令牌）
// Maps to GET /api/admin/users; returns { users: [...], perms: [...] }; users are public views (no password/token)
export async function fetchAdminUsers() {
  return request('/api/admin/users')
}

/** 创建用户（POST /api/admin/users） */
/** Create a user (POST /api/admin/users) */
export async function createAdminUser(data) {
  return request('/api/admin/users', { method: 'POST', data })
}

/** 设置用户角色（POST /api/admin/users/{id}/role） */
/** Set a user's role (POST /api/admin/users/{id}/role) */
export async function setAdminUserRole(id, role) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/role', { method: 'POST', data: { role } })
}

/** 整体覆盖用户权限位（POST /api/admin/users/{id}/perms） */
/** Replace a user's permission bits (POST /api/admin/users/{id}/perms) */
export async function setAdminUserPerms(id, perms) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/perms', { method: 'POST', data: { perms } })
}

/** 重置用户密码（POST /api/admin/users/{id}/password） */
/** Reset a user's password (POST /api/admin/users/{id}/password) */
export async function setAdminUserPassword(id, password) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/password', { method: 'POST', data: { password } })
}

/** 启用/禁用用户（POST /api/admin/users/{id}/enabled） */
/** Enable/disable a user (POST /api/admin/users/{id}/enabled) */
export async function setAdminUserEnabled(id, enabled) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/enabled', { method: 'POST', data: { enabled } })
}

/** 设置账号有效期（POST /api/admin/users/{id}/expiry，expires_days=0 表示永久） */
/** Set an account expiry (POST /api/admin/users/{id}/expiry; expires_days=0 means permanent) */
export async function setAdminUserExpiry(id, expiresDays) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/expiry', { method: 'POST', data: { expires_days: expiresDays } })
}

/** 删除用户（DELETE /api/admin/users/{id}，管理员不可删） */
/** Delete a user (DELETE /api/admin/users/{id}; the admin account cannot be deleted) */
export async function deleteAdminUser(id) {
  return request('/api/admin/users/' + encodeURIComponent(id), { method: 'DELETE' })
}

/** 批量清理脏账号（§U-5 POST /api/admin/users/cleanup）：过期账号 + 会话全部过期/已禁用的 temp_ 临时号。
 *  dryRun=true 仅预览不落刀（返回将被清理的清单）。 */
/** Bulk-reap stale accounts (§U-5): expired + dead/disabled temp_ temps; dryRun previews. */
// 对应 POST /api/admin/users/cleanup，body { dry_run }，返回 { deleted:[{id,username,reason}], count, dry_run }
export async function cleanupAdminUsers(dryRun = false) {
  return request('/api/admin/users/cleanup', { method: 'POST', data: { dry_run: !!dryRun } })
}

/** §MT 获取租户列表（GET /api/tenants，仅平台运营者角色可访问）
 *  返回全部租户及其配额/启用状态 */
export async function fetchTenants() {
  return request('/api/tenants')
}

/** §MT 创建租户（POST /api/tenants，可选随建租户管理员）
 *  data 为 { name, ... } 及可选的管理员账号信息，返回新租户对象 */
export async function createTenant(data) {
  return request('/api/tenants', { method: 'POST', data })
}

/** §MT 更新租户（PUT /api/tenants/{id}：name/enabled/quota 局部更新）
 *  仅传需要修改的字段，未传字段保持原值 */
export async function updateTenant(id, data) {
  return request('/api/tenants/' + encodeURIComponent(id), { method: 'PUT', data })
}

// §PERM-GATE/P2-FE-DEAD 20260918：以下死 wrapper 已删除（页面零调用）——
//   fetchTenantUsage（用量已由 fetchTenants 行内返回）、moveUserTenant（迁移无 UI，待定产品决策）、
//   fetchAdmin{D1,LongShort,LLM}Config / setAdmin…（按用户配置仅 strategy 有面板）。
// 对应后端路由（server.go:512/513/517-522）保留，供脚本/后续台账页使用。

/** 读取指定账号战法参数（GET /api/admin/users/{id}/config/strategy） */
export async function fetchAdminStrategyConfig(id) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/config/strategy')
}

/** 保存指定账号战法参数（POST /api/admin/users/{id}/config/strategy） */
export async function setAdminStrategyConfig(id, cfg) {
  return request('/api/admin/users/' + encodeURIComponent(id) + '/config/strategy', { method: 'POST', data: cfg })
}

/** §P2-f 参数优化：入队全库扫参任务（objective: profitFactor|winRate|avgWin；盘后窗口执行）。
 *  params 可选 {objective, start, end, top_n}；同 ref 幂等（已有排队/运行中返回现任务）。
 *  对应后端 POST /api/backtest/optimize。 */
export async function enqueueOptimize(params) {
  // §F2-20261114 D 类幂等：client_id 进 payload（后端留痕；同 objective 分槽本身幂等）
  const p = { ...(params || {}) }
  if (!p.client_id) p.client_id = 'optimize-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8)
  return request('/api/backtest/optimize', { method: 'POST', data: p })
}

/** §DAILY_OPSLOG 每日系统运行日志（管理员）：列出已有日志的日期与大小（倒序）。
 *  对应后端 GET /api/opslog/dates。 */
export async function fetchOpslogDates() {
  return request('/api/opslog/dates')
}

/** §DAILY_OPSLOG 每日系统运行日志（管理员）：读取某日内容（date=YYYYMMDD，缺省今天；
 *  tail 可选，服务端取最后 N 行，默认 2000）。对应后端 GET /api/opslog。 */
export async function fetchOpslog(date, tail) {
  const q = []
  if (date) q.push('date=' + encodeURIComponent(date))
  if (tail) q.push('tail=' + encodeURIComponent(tail))
  return request('/api/opslog' + (q.length ? '?' + q.join('&') : ''))
}

/** §P2-f 查询寻优结果列表（按任务倒序分组，含每行排名/参数/指标/审批状态）
 *  对应后端 GET /api/research/optimizations */
export async function fetchOptimizations() {
  return request('/api/research/optimizations')
}

/** §D1 各战法寻优参数池：列出全部自定义四维步进配置（未配置战法走引擎默认池）
 *  对应后端 GET /api/research/sweep-pools */
export async function fetchSweepPools() {
  return request('/api/research/sweep-pools')
}

/** §D1 保存单战法四维步进搜索空间（服务端校验组合数护栏，超 10 万拒绝）
 *  对应后端 PUT /api/research/sweep-pools，body 为单战法配置对象 */
export async function saveSweepPool(cfg) {
  return request('/api/research/sweep-pools', { method: 'PUT', data: cfg })
}

/** §P2-f 审批一条寻优排名：规则级参数覆盖写 applied_*.json + 热重载实盘生效
 *  对应后端 POST /api/research/optimizations/{id}/approve
 *  §回测自动增强 D：可选 params（Pareto 推荐解四维参数）覆盖冠军行参数 */
export async function approveOptimization(id, params) {
  const data = params ? { params } : undefined
  return request('/api/research/optimizations/' + id + '/approve', { method: 'POST', data })
}

/** §回测自动增强 D 读取回测增强配置（GET /api/research/backtest-config）
 *  返回 { config: BacktestConfig, enabled: bool } */
export async function fetchBacktestConfig() {
  return request('/api/research/backtest-config')
}

/** §回测自动增强 D 保存回测增强配置（PUT /api/research/backtest-config，服务端校验越界 400）
 *  body 为完整 BacktestConfig 对象 */
export async function saveBacktestConfig(cfg) {
  return request('/api/research/backtest-config', { method: 'PUT', data: cfg })
}

/** §P2-f 淘汰一条寻优排名
 *  对应后端 POST /api/research/optimizations/{id}/reject */
export async function rejectOptimization(id) {
  return request('/api/research/optimizations/' + id + '/reject', { method: 'POST' })
}

/** §v2 清盘：支持显式指定重置后初始资金（reset_to）与持仓上限
 *  对应后端 POST /api/paper/reset（body 原样透传后端，与 resetPaper() 共用同一路由） */
export async function paperResetV2(body) {
  // §F2-20261114：同批恒带 confirm（body 原样透传 + 强制合并确认位）
  return request('/api/paper/reset', { method: 'POST', data: { ...(body || {}), confirm: 'RESET_PAPER' } })
}

/** §0925EVE-W3-G（FIX_PLAN ⑫ C3）第三态「待核对」清单（GET /api/qmt/pending-review，仅 admin）：
 *  网关 unresolved_orders 的人工核对入口，返回 {ok, orders:[{signal_id,code,side,qty,created_at,
 *  dispatch_in_flight}], unresolved_count, truncated, active, gateway_ts, failover_enable}。
 *  失败（网关不可达/未接入）后端如实 502/503 抛错——调用方必须区分「查询失败」与「确实没有」。 */
export async function qmtPendingReview() {
  // §F8-20261114：409 = 配置态「未接入柜台」，不再是网关故障 502——错误码透传给调用方分形。
  try {
    return await request('/api/qmt/pending-review')
  } catch (e) {
    if (e && e.status === 409) e.code = e.code || 'gateway_not_configured'
    throw e
  }
}

/** §0925EVE-W3-G 第三态人工确认（POST /api/qmt/order-confirm，仅 admin，后端每次尝试落 opslog 审计）：
 *  body={wire_ref:"<signal_id>", decision:"released"|"settled", order_id?, status?}
 *  released=柜台确无此单→删占位解锁（可重下单）；settled=柜台有此单→占位改正常终态（可回填委托号）。
 *  本操作永不重发订单；网关拒绝（400/404/409）带原因抛错，前端如实回显。 */
export async function qmtOrderConfirm(body) {
  return request('/api/qmt/order-confirm', { method: 'POST', data: body })
}

// ── §MANUAL-BOOK-UNIFY（2026-11-06 裁决 2/3/4）增量改账 ──
// 位置刻意放在文件末尾：契约台账 scripts/contract_ledger.tsv 的 evidence 带**行号**，
// 在文件中段插入函数会让它下面几百个调用点整体漂行号，一次插 20 行 ⇒ 75 行台账落点核不过。
// 新增导出一律追加到本文件末尾（或同步重算台账），不改既有行的行号。
/** §MANUAL-BOOK-UNIFY 增量改账：实仓 tab 桥断态的四个动作 + 改账新增 + 直接改资金（账号级，不下单） */
/** §MANUAL-BOOK-UNIFY incremental book adjustment: account-level, NO broker order is placed. */
// 与 saveManualBook 共用 POST /api/qmt/manual-positions，body = { adjust: [一条] }。
// 后端把 adjust 与 positions/available_cash 判成**互斥**（两种语义同时提交必有一个被吞，400 更安全），
// 且一次只收一条（批量逐笔提交，每笔都要能单独看见结果）。op ∈ add|reduce|tp|close|new|set_cash|set_anchor|edit_fields。
// 这里替调用方拦住"没填"与"填 0"的混淆：持仓类动作缺 qty/price 必被后端 400，
// 而 set_cash / edit_fields 的 0 是合法值，缺键才是没填。
export async function adjustManualBook(adjust) {
  const a = { ...(adjust || {}) }
  if (!a.op) throw new Error('改账必须带 op（add/reduce/tp/close/new/set_cash/set_anchor/edit_fields）')
  if (a.op === 'set_cash') {
    if (a.available_cash === undefined || a.available_cash === null) {
      throw new Error('直接改资金缺 available_cash（填 0 表示真的没有可用资金，与"没填"不是一回事）')
    }
  } else if (a.op === 'set_anchor') {
    // §MANUAL-ANCHOR-HIGH：只改首买锚点，**不需要**股数（与 set_cash 同属"不带数量"的动作）。
    // 少了这个分支，前端会先抛「改账缺数量」，而后端其实已经接受这个 op。
    if (a.price === undefined || a.price === null || !(Number(a.price) > 0)) {
      throw new Error('设锚点缺有效价格（用本笔成交价作首买锚点）')
    }
  } else if (a.op === 'edit_fields') {
    // §MANUAL-ANCHOR-HIGH（owner 2026-12-04）：直接编辑三格的事实存量。
    // 与 set_anchor 同属"不带股数/成交价"的动作；锚点/最高价允许 0（清空），
    // 成本价必须 >0；三格至少给一格（后端还会再校验一次，这里先挡明显空提交）。
    const has = ['anchor_price', 'highest_price', 'cost_price'].some(
      (k) => a[k] !== undefined && a[k] !== null)
    if (!has) throw new Error('直接编辑至少要给一格（锚点/最高价/成本价）')
    if (a.cost_price != null && !(Number(a.cost_price) > 0)) {
      throw new Error('成本价必须大于 0（清掉这一行请用「清仓」）')
    }
  } else {
    if (a.qty === undefined || a.qty === null) throw new Error('改账缺数量（"没填"与"0 股"是两回事）')
    if (a.price === undefined || a.price === null || !(Number(a.price) > 0)) throw new Error('改账缺有效成交价')
  }
  return request('/api/qmt/manual-positions', { method: 'POST', data: { adjust: [a] } })
}

// §WIRING-C 2026-11-17：云端「强制刷新实盘账」——逼物理机把当前持仓/可用余额再报一次覆盖。
// 对应 POST /api/qmt/carrier/force-report（trading_admin 严格位，跨账号代点另判 user_admin）。
// 它只登记一次"请盒子下次轮询强发"的意图，此刻不直接改任何账（响应里 message 已说明）。
export async function requestCarrierForceReport(userId) {
  const data = userId ? { user_id: userId } : {}
  return request('/api/qmt/carrier/force-report', { method: 'POST', data })
}

// ── §W10 板块四象限（板块轮动 tab 只读读面）──
// Sector-quadrant read-only endpoints for the 板块轮动 tab: observations, historical
// evaluations and the approved shadow parameter file.

/** 获取最新一日板块四象限观测（GET /api/research/sector-quadrant/obs，只读） */
/** Fetch the newest sector-quadrant observation day (read-only) */
export async function fetchSectorQuadrantObs() {
  return request('/api/research/sector-quadrant/obs')
}

/** 获取历史评估（GET /api/research/sector-quadrant/evals?limit=N，只读） */
/** Fetch historical sector-quadrant evaluations (read-only) */
export async function fetchSectorQuadrantEvals(limit = 20) {
  return request('/api/research/sector-quadrant/evals?limit=' + encodeURIComponent(limit))
}

/** 获取审批后写入的影子参数（GET /api/research/sector-quadrant/shadow，只读；无则 exists=false） */
/** Fetch the approved shadow parameters (read-only; exists=false when none) */
export async function fetchSectorQuadrantShadow() {
  return request('/api/research/sector-quadrant/shadow')
}

// ── §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽三层一致性只读自检 ──
// 仓位上限在仓里独立存于三处（账号风险闸 / 载体占比帽 / T 帽）。本端点把它们并排摆出来并标出明显矛盾，
// **只读、绝不改值**：分层是设计，自动对齐会抹掉合法组合（判据全在 internal/config/cap_consistency.go）。
// English: read-only three-layer position-cap consistency readout (never mutates any cap value).
/** 获取仓位帽三层一致性读数（GET /api/risk/caps，trading_admin；只读） */
/** Fetch the three-layer position-cap consistency readout (read-only) */
export async function fetchRiskCaps() {
  return request('/api/risk/caps')
}

// ── §PARAMS-AUDIT（2026-12-11 ITEM-①）烘参逐键 diff 只读读面 ──
// 烘焙器每次出一版都会把 `<版本>.json` 快照与 `<版本>.diff.json` 逐键差异落盘；本函数读那份差异。
// 读面纪律：文件缺失时后端返回 `available=false`（不是 404/500），所以调用方可以无条件拉，
// 并把「没有 diff 文件」如实显示成空态，绝不折成「本版零变更」。
// English: read the per-version baked-params diff. Missing file yields available=false, never a
// 404/500 — callers may poll unconditionally and must render the empty state verbatim.
/** 获取某版本烘参 diff（GET /api/qmt/carrier/params-diff?version=，trading_admin；缺省最新版，只读） */
/** Fetch the baked-params diff for a version (defaults to the latest; read-only) */
export async function fetchCarrierParamsDiff(version) {
  const q = version ? '?version=' + encodeURIComponent(version) : ''
  return request('/api/qmt/carrier/params-diff' + q)
}
