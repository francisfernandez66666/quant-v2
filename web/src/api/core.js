// ── API 封装层 index.js ──
// API wrapper layer index.js
// 提供与后端 REST 接口通信的所有方法，以及认证 / SSE / 会话管理
// Provides all methods for talking to the backend REST API, plus auth / SSE / session management
//
// 职责说明：
// Responsibilities:
// 1. 统一请求封装：拼接基础地址（原生壳官方域名/Web 同源）、附加 JWT 认证头、超时中断、401 自动登出；
// 1. Unified request wrapper: joins the base URL (official domain on native shell / same-origin on Web),
//    attaches the JWT header, timeout abort, auto-logout on 401;
// 2. 登录态管理：token / 账号在 localStorage 的读写与清除；历史服务器地址键仅保留兼容读写；
// 2. Auth state: read/write/clear token and account in localStorage; the legacy server URL key is kept for
//    compatibility only;
// 3. 业务接口：信号、状态、消息、持仓、板块热点、行情快照、个股评分、
//     IPO 日历、个股查询、资讯、自选股、交易动作、LLM 配置、战法参数、做空开关等；
// 3. Business endpoints: signals, status, alerts, holdings, sector hot, snapshot, evaluations,
//    IPO calendar, stock lookup, news, watchlist, trade actions, LLM config, strategy params, short toggle etc.;
// 4. SSE 长连接：订阅后端实时推送（如新信号），断线自动重连；
// 4. SSE long connection: subscribe to backend realtime pushes (e.g. new signals), auto-reconnect on drop;
// 5. 市场会话追踪：记录 session 期号，辅助判断非交易时段的首次加载。
// 5. Market session tracking: records session id to help decide first load in non-trading hours.
//
// ── 模块分组端点函数清单（导出函数索引，全部经 request() 走统一封装）──
//
// 【认证与登录态】
//   login()                 POST /api/auth/login        登录换取 token 并落盘账号/角色/权限
//   logout()                POST /api/auth/logout       服务端吊销会话 + 立即清本地凭据
//   clearAuth()             ——                          本地清除 token/账号/角色/权限
//   isLoggedIn() / getAccount() / getRole() / getPerms() / isAdmin() / hasPerm()
//                           ——                          本地登录态读取与权限判定
//   refreshMe()             GET  /api/auth/me           拉取并缓存最新角色/权限位
//   getStoredServer() / setStoredServer()
//                           ——                          历史服务器地址键的兼容读取/持久化（不参与 baseUrl 与请求拼接）
//
// 【通用请求封装】
//   request(path, opts)     ——                          统一 fetch：拼 baseUrl、自动附 Bearer 头、
//                                                       超时中断、401 清态广播、错误归一、同源回退重试
//
// 【策略信号与行情】
//   fetchSignals()          GET  /api/signals           策略信号列表
//   fetchMinute() / fetchDepth()
//                           GET  /api/minute | /api/depth/{code}
//                                                       分时（含 MACD）/ 盘口五档
//   fetchStatus() / fetchDashboard() / fetchEngineHealth()
//                           GET  /api/status | /api/dashboard | /api/engine_health
//                                                       系统状态 / 仪表盘 / 引擎健康
//   fetchSectorHot() / fetchSectorHotRecords()
//                           GET  /api/sector/hot[/records]   板块热点与轮次记录
//   fetchSnapshot() / fetchHotSnapshot()
//                           GET  /api/snapshot[/hot]    全市场 / 热门个股行情快照
//   fetchEvaluations()      GET  /api/evaluations       个股多维度战法评分
//   fetchStockLookup()      GET  /api/stock/lookup      个股速查（名称/现价）
//   fetchDataSourceHealth() / fetchNewsSourceHealth()
//                           GET  /api/data_source_health | /api/news_source_health
//                                                       行情/新闻数据源健康探测
//
// 【消息提醒】
//   fetchAlerts()           GET    /api/alerts          消息列表
//   clearAlerts()           DELETE /api/alerts          清空全部消息
//   deleteAlert(id)         DELETE /api/alerts/{id}     删除单条消息
//   reviewPositions()       POST   /api/review/positions   手动触发盘后持仓 LLM 复盘
//
// 【持仓管理】
//   fetchHoldings() / updateHoldings() / updateHoldingsBalance()
//                           GET|POST /api/holdings[/balance]   持仓列表与可用资金
//   addHoldingLot() / setHoldingCost() / closeHolding() / sellHoldingLot()
//                           POST /api/holdings/{code}/add|cost|close|sell
//                                                       加仓/改成本/清仓/减仓
//   fetchRealPositions() / fetchRealAdvice() / executeRealAction()
//                           GET|POST /api/positions/real|advice|execute
//                                                       实盘真实持仓 / 处理建议 / 手动委托
//
// 【实盘 QMT 网关】
//   fetchQMTState() / fetchQMTBroker() / switchQMTBroker()
//                           GET|POST /api/qmt/state|broker     互通健康 / 双路径通道切换
//   fetchQMTConfig() / updateQMTConfig()
//                           GET|POST /api/config/qmt           实盘参数局部更新与热生效
//   fetchQMTTrades() / fetchQMTOrders() / qmtHalt() / qmtCancel()
//                           GET|POST /api/qmt/trades|orders|halt|cancel/{id}
//                                                       流水 / 委托 / kill-switch / 撤单
//   qmtSettle() / fetchQMTSettleHistory()
//                           POST|GET /api/qmt/settle[/history] 交割单三方对账与历史
//   fetchFillAmendments() / createFillAmendment() / applyFillAmendment() / revokeFillAmendment()
//                           GET|POST /api/qmt/fill-amendments[/{id}/apply|/revoke]
//                                                       §FILL-AMEND 成交逐笔人工改判（提交→批准→撤销）
//   fetchFillConservation() GET  /api/qmt/fills/conservation   账本守恒自检（只读报数）
//   submitOrderReceipt()    POST /api/qmt/order-receipt       §4.2 人工回执（桥断后券商 App 手敲单的成交/撤单回填，账号级）
//
// 【模拟盘】
//   fetchPaperState() / fetchPaperPositions() / fetchPaperTrades() / fetchPaperOrders()
//   fetchPaperEquity() / fetchPaperSelfCheck()
//                           GET /api/paper/state|positions|trades|orders|equity|selfcheck
//                                                       模拟盘状态/持仓/成交/订单/净值/自检
//   fetchPaperStrategies() / updatePaperStrategies()
//                           GET|POST /api/paper/strategies     战法黑白名单
//   fetchPaperConfig() / updatePaperConfig()
//                           GET|POST /api/paper/config         撮合配置（改后热生效）
//   buyPaperPosition() / sellPaperPosition() / shortCoverPaper()
//                           POST /api/paper/buy|sell|short_cover
//                                                       手动买卖与融券买平（开仓由信号自动触发）
//   resetPaperPool() / configPaperPools() / resetPaper() / paperResetV2()
//                           POST /api/paper/pool/reset|pool/config|reset
//                                                       单池清盘 / 分仓配置 / 总清盘
//
// 【信号控制器、风控与开关】
//   fetchSignalVerdicts()   GET  /api/signalctl/verdicts   信号裁定留痕
//   fetchRiskGates()        GET  /api/risk/gates           风控闸口状态（admin）
//   actionSignal()          POST /api/action               信号买入/忽略
//   fetchShortStatus() / toggleShort()
//                           GET|POST /api/short/status|toggle   做空开关（做多总闸 /api/long/* 由后端保留，暂无 UI）
//   fetchNewsShowAllStatus() / toggleNewsShowAll()
//                           GET|POST /api/news/showall      资讯显示全部开关
//
// 【资讯、自选与日历】
//   fetchNews() / reanalyzeNews()
//                           GET|POST /api/news[/reanalyze]  资讯列表与手动 LLM 重推
//   fetchWatchlist() / addWatchlist() / removeWatchlist()
//                           GET|POST|DELETE /api/watchlist  自选股增删查
//   fetchIPOCalendar()      GET  /api/ipo/calendar          打新日历（按日本地缓存）
//
// 【LLM 与战法配置、诊断】
//   fetchLLMConfig() / setLLMConfig()
//                           GET|POST /api/config/llm        LLM 配置读写
//   fetchStrategyConfig() / setStrategyConfig()
//                           GET|POST /api/config/strategy   四战法参数读写
//   fetchLLMDebug() / fetchStageRecords() / fetchSignalLogs()
//                           GET  /api/llm-debug | /api/stage-records | /api/signal-logs
//                                                       LLM 诊断与盘后复盘数据
//   consultChat() / fetchConsultHistory() / clearConsultHistory()
//   fetchConsultProMode() / setConsultProMode()
//                           POST|GET|DELETE|PUT /api/consult*   股票咨询多轮对话与专业模式
//
// 【B5 研究候选与回测】
//   fetchResearchProgress() / getSchedulerStatus() / getResearchTaskLog() / fetchResearchFactors()
//                           GET  /api/research/progress | /api/scheduler/status
//                                | /api/research/task/{id}/log | /api/research/factors
//                                                       研究进度 / 调度快照 / 任务日志 / 因子元数据
//   fetchResearchCandidates() / approveResearchCandidate() / grayscaleResearchCandidate()
//   rejectResearchCandidate() / backtestResearchCandidate()
//                           GET|POST /api/research/candidates*   候选列表与审批/灰度/驳回/回测
//   cancelBacktest() / pauseBacktest() / resumeBacktest()
//                           POST /api/research/backtest/{id}/cancel|pause|resume
//                                                       回测任务的取消/暂停/恢复
//   backtestLibraryRule() / fetchBacktestStatus() / fetchRunningBacktests() / fetchAllBacktests()
//                           POST|GET /api/research/library/{id}/backtest | /api/research/backtest*
//                                                       战法库回测与任务状态查询
//   fetchResearchLibrary() / setResearchLibraryEnabled() / deleteResearchLibrary()
//   renameResearchLibrary()
//                           GET|POST /api/research/library*  战法库管理与启停
//   fetchBacktestToggle() / setBacktestToggle()
//                           GET|POST /api/research/backtest-toggle  全量回测总开关
//   fetchBacktestConfig() / saveBacktestConfig()
//                           GET|PUT  /api/research/backtest-config  回测增强配置
//   fetchOptimizations() / approveOptimization() / rejectOptimization()
//   fetchSweepPools() / saveSweepPool() / enqueueOptimize()
//                           GET|POST|PUT /api/research/optimizations* | sweep-pools
//                                | POST /api/backtest/optimize
//                                                       参数寻优结果与审批、扫参任务
//
// 【用户/账号、租户与运维日志（admin）】
//   fetchAdminUsers() / createAdminUser() / setAdminUserRole() / setAdminUserPerms()
//   setAdminUserPassword() / setAdminUserEnabled() / setAdminUserExpiry() / deleteAdminUser()
//   cleanupAdminUsers() / moveUserTenant()
//                           CRUD /api/admin/users*          用户与权限/密码/有效期管理
//   fetchAdminStrategyConfig() / setAdminStrategyConfig() / fetchAdminD1Config()
//   setAdminD1Config() / fetchAdminLongShortConfig() / setAdminLongShortConfig()
//   fetchAdminLLMConfig() / setAdminLLMConfig()
//                           GET|POST /api/admin/users/{id}/config/*   按账号读取/保存各配置
//   fetchTenants() / createTenant() / updateTenant() / fetchTenantUsage()
//                           GET|POST|PUT /api/tenants*      租户管理与配额用量
//   fetchOpslogDates() / fetchOpslog()
//                           GET  /api/opslog[/dates]        每日系统运行日志（admin）
//
// 【SSE 实时推送与会话追踪】
//   onSSE() / connectSSE() / disconnectSSE()
//                           POST /api/events/ticket + GET /api/events?ticket=...
//                                                       SSE 长连接（短时效票据鉴权）与回调分发
//   getLastSession() / setLastSession() / isNewSession() / isTradingSession()
//                           ——                              市场会话期号追踪（非交易时段仅首载）
//
//
// 路径拼接原理：接口函数均传入相对路径（如 '/api/signals'），
// URL joining: every API function takes a relative path (e.g. '/api/signals'),
// 最终请求地址 = baseUrl()（原生壳官方域名；Web 同源为空串）+ 相对路径，
// final request URL = baseUrl() (official domain on the native shell; empty string for Web same-origin) + relative path,
// 使前端代码与具体后端地址解耦。
// decoupling frontend code from a specific backend address.

// 全局基础路径前缀（预留，当前为空串；实际前缀来自 baseUrl()（原生壳官方域名/Web 同源空串））
// Global base path prefix (reserved; currently empty since the real prefix comes from baseUrl())
const BASE = ''

// localStorage 存储键名
// localStorage storage keys
// 统一带 'liangzai_' 前缀，避免键名与其他应用冲突
// Namespaced with 'liangzai_' prefix to avoid collisions with other apps
// STORAGE_KEY    存储 JWT 访问令牌
// STORAGE_KEY    holds the JWT access token
// STORAGE_SERVER 存储历史自定义服务器地址键（仅兼容读写，不再参与 baseUrl）
// STORAGE_SERVER is the legacy custom server URL key (compatibility read/write only; ignored by baseUrl)
// STORAGE_ACCOUNT 存储当前登录账号名
// STORAGE_ACCOUNT holds the currently logged in account name
const STORAGE_KEY = 'liangzai_token'
const STORAGE_SERVER = 'liangzai_server_url'
const STORAGE_ACCOUNT = 'liangzai_account'
const STORAGE_ROLE = 'liangzai_role'
// §F-11：会话到期时刻（RFC3339，来自登录响应 expires_at＝Session.Exp，与账号到期不是一回事）
const STORAGE_EXPIRES = 'liangzai_session_expires_at'
// STORAGE_ROLE 存储当前登录账号角色（admin/member），角色位图随登录响应写入
// STORAGE_ROLE holds the logged-in account role (admin/member); the role bitmap is written from the login response
const STORAGE_PERMS = 'liangzai_perms'
// §EVAL07：httpOnly cookie 会话模式标记（只记录"存在服务端 cookie 会话"，cookie 本身 JS 不可读）
const STORAGE_COOKIE_SESSION = 'liangzai_cookie_session'

// §NATIVEAUTH（2026-09-22 C批）：探测移动端原生壳注入的安全存储桥 window.AndroidAuth
// §NATIVEAUTH (2026-09-22 batch C): detect the native-shell bridge window.AndroidAuth for secure token storage
// 桥只存在于新版 APK 内嵌 WebView（getToken/setToken(str):bool/clearToken():bool 三个同步方法），
// 纯浏览器与旧 APK 均无此桥，自然回落 localStorage 路径，行为完全不变。
// The bridge only exists inside the new APK's embedded WebView (three sync methods:
// getToken/setToken(str):bool/clearToken():bool); plain browsers & old APK have none and fall back to localStorage.
// 为什么不做 origin 判定：原生注入本身即信任边界（只对 appassets 内嵌页注入），
// Why no origin check: the native injection itself is the trust boundary (injected only into the appassets page),
// token 由此落入 EncryptedSharedPreferences（AndroidKeyStore 托管主密钥），root/adb-backup 的静态读取面收小；
// the token then lives in EncryptedSharedPreferences (master key held by AndroidKeyStore), shrinking the static
// read surface via root/adb-backup;
// JS 运行时可达性与 localStorage 等价（威胁模型不劣化）。
// JS-runtime reachability stays equivalent to localStorage (no threat-model regression).
function nativeAuthBridge() {
  return (typeof window !== 'undefined' && window.AndroidAuth &&
          typeof window.AndroidAuth.setToken === 'function') ? window.AndroidAuth : null
}

// 基础地址解析：Web 端只走同源，原生壳固定回退官方域名
// Base URL resolution: Web always uses same-origin, the native shell falls back to the official domain
export function baseUrl() {
  // §F-02（2026-12-25）：Web 端只走同源，历史 liangzai_server_url 一律忽略；
  // 原生壳 appassets 源固定回退官方域名，避免请求打到无效的 appassets 源。
  if (typeof location !== 'undefined' && location.origin &&
      location.origin.indexOf('appassets.androidplatform.net') >= 0) {
    return 'https://quant-trading.top'
  }
  return ''
}

// 读取当前 JWT 令牌：原生桥优先，无桥回落 localStorage
// Reads the JWT token: native secure-storage bridge first, falls back to localStorage when absent
// 说明：令牌由登录接口写入，后续每个请求都会携带该令牌完成鉴权
// Note: the token is written by the login endpoint; every later request carries it for authentication
// §NATIVEAUTH（2026-09-22 C批）迁移语义：新版 APK 首启且用户未重新登录时，桥内为空但
// §NATIVEAUTH (2026-09-22 batch C) migration semantics: on the new APK's first launch without a re-login,
// localStorage 里还留着旧版明文 token —— 读到即自动上桥迁移（setToken 成功才删本地明文副本），
// the bridge is empty while localStorage still holds the legacy plaintext token — migrate it up on read
// 失败则暂留 localStorage 继续返回旧值，保证升级后不掉登录态。
// (setToken success is required before removing the local plaintext copy; on failure keep and return it,
//  so an upgrade never drops the logged-in state).
// 导出供 Settings.jsx 替换对 'liangzai_token' 的直读（诊断展示当前 token）。
// Exported so Settings.jsx replaces its direct 'liangzai_token' read (diagnostic token display).
export function getToken() {
  const bridge = nativeAuthBridge()
  if (!bridge) return localStorage.getItem(STORAGE_KEY)
  try {
    const native = bridge.getToken()
    if (native) return native
  } catch (e) {
    // 桥调用异常（理论上不该发生）：回落 localStorage，鉴权不因桥故障而中断
    // Bridge call threw (shouldn't happen in theory): fall back to localStorage, auth survives bridge faults
    if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.getToken 异常，回落 localStorage:', e && e.message)
    return localStorage.getItem(STORAGE_KEY)
  }
  // 桥内为空 → 迁移旧版明文 token 上桥
  // Bridge empty → migrate the legacy plaintext token up to the bridge
  const legacy = localStorage.getItem(STORAGE_KEY)
  if (!legacy) return null
  try {
    if (bridge.setToken(legacy)) {
      localStorage.removeItem(STORAGE_KEY) // 明文已入加密存储，立即清除历史副本
      return legacy
    }
  } catch (e) {
    if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.setToken 迁移失败:', e && e.message)
  }
  return legacy // 上桥失败：暂留 localStorage 明文（下次读取再尝试迁移），登录态优先
}

// 将登录成功后返回的 token、账号等信息持久化：token 原生桥优先，账号/角色/权限仍留 localStorage
// Persists the token / account returned after a successful login: token goes to the native bridge first,
// account/role/perms stay in localStorage
// @param {string} token      - JWT 访问令牌
// @param {string} token      - JWT access token
// @param {string} account    - 登录账号名（可空）
// @param {string} account    - logged-in account name (may be empty)
// @param {string} expiresAt  - 令牌过期时间（预留参数，当前未使用，用于将来做本地过期校验）
// @param {string} expiresAt  - token expiry time (reserved, currently unused, for future local expiry checks)
// §NATIVEAUTH（2026-09-22 C批）：有桥时 token 只写原生加密存储、不再写 STORAGE_KEY，
// §NATIVEAUTH (2026-09-22 batch C): with the bridge, the token is written only to native secure storage
// 并顺手 removeItem(STORAGE_KEY) 清掉历史明文副本（旧版本残留）；
// and the leftover plaintext copy from older versions is removed;
// account/role/perms 为非敏感展示信息维持 localStorage（无迁移价值）。
// account/role/perms are non-sensitive display info and stay in localStorage (not worth migrating).
// 无桥（纯浏览器/旧 APK）行为完全不变。导出供 native_auth 单测直接驱动写入路径。
// Without the bridge (plain browser / old APK) behavior is unchanged. Exported for the native_auth unit tests.
export function storeAuth(token, account, expiresAt, role, perms) {
  // §EVAL07：显式 token 模式登录会清掉残留的 cookie 会话标记（双模式互斥）
  localStorage.removeItem(STORAGE_COOKIE_SESSION)
  const bridge = nativeAuthBridge()
  if (bridge) {
    let stored = false
    try {
      stored = !!bridge.setToken(token)
    } catch (e) {
      if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.setToken 异常，回落 localStorage:', e && e.message)
    }
    if (stored) {
      localStorage.removeItem(STORAGE_KEY) // 清历史明文副本：token 已落 EncryptedSharedPreferences
    } else {
      localStorage.setItem(STORAGE_KEY, token) // 上桥失败兜底：宁可留明文也不丢登录态
    }
  } else {
    localStorage.setItem(STORAGE_KEY, token)
  }
  localStorage.setItem(STORAGE_ACCOUNT, account || '')
  localStorage.setItem(STORAGE_ROLE, role || 'user')
  localStorage.setItem(STORAGE_PERMS, JSON.stringify(perms || []))
  // §F-11：把服务端会话到期时刻真实落盘（旧版收了第三参却从未使用）
  localStorage.setItem(STORAGE_EXPIRES, expiresAt || '')
  // §M-11（2026-09-22 修复批）登录账号上桥：移动端原生壳据此派生并即时重设极光别名
  // （quant_<uid>），换账号不再停留在默认别名 quant_owner（定向推送变广播的根因）。
  // 旧版 APK 无 setAccount 方法——typeof 守卫后静默跳过，行为与迁移前一致。
  // English: §M-11 — report the logged-in account to the native shell so it can re-derive and
  // re-register the per-user JPush alias; old APKs without the method are skipped silently.
  if (bridge && typeof bridge.setAccount === 'function') {
    try { bridge.setAccount(account || '') } catch (e) {
      if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.setAccount 异常（不影响登录态）:', e && e.message)
    }
  }
}

/**
 * §EVAL07 httpOnly cookie 会话登录成功后的本地非敏感状态落盘：
 * token 不在 JS/ localStorage 落盘，只记录账号/角色/权限与 cookie 会话存在标记。
 */
export function storeCookieAuth(account, expiresAt, role, perms) {
  const bridge = nativeAuthBridge()
  localStorage.removeItem(STORAGE_KEY)
  localStorage.setItem(STORAGE_COOKIE_SESSION, '1')
  localStorage.setItem(STORAGE_ACCOUNT, account || '')
  localStorage.setItem(STORAGE_ROLE, role || 'user')
  localStorage.setItem(STORAGE_PERMS, JSON.stringify(perms || []))
  localStorage.setItem(STORAGE_EXPIRES, expiresAt || '')
  if (bridge && typeof bridge.setAccount === 'function') {
    try { bridge.setAccount(account || '') } catch (e) {
      if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.setAccount 异常（不影响登录态）:', e && e.message)
    }
  }
}

/** §EVAL07 当前是否处于 httpOnly cookie 会话模式。 */
export function isCookieSession() {
  return localStorage.getItem(STORAGE_COOKIE_SESSION) === '1'
}

/**
 * §M-11（2026-09-22 修复批）把当前账号重新上报原生壳（登录态恢复路径用）。
 * 场景：App 冷启动、token 已持久化（storeAuth 在上一进程已跑过，但旧版 APK 升级 / 首装
 * 迁移场景壳侧可能从未收到过账号）——恢复登录态时补报一次，壳侧按期望别名幂等对账，
 * 无变化不会重复触发 setAlias。无桥（纯浏览器/旧 APK）为空操作。
 * English: re-report the current account to the native shell on session restore; the shell
 * dedupes against its desired-alias record, and is a no-op without the bridge.
 */
export function syncPushAccount() {
  const bridge = nativeAuthBridge()
  if (!bridge || typeof bridge.setAccount !== 'function') return
  try { bridge.setAccount(getAccount() || '') } catch (_) { /* 推送别名失败不影响会话 */ }
}

/**
 * 清除本地存储的认证信息（退出登录时调用）
 * Clears locally stored auth info (called on logout)
 * 同时移除 token 与账号，使 isLoggedIn() 立即失效
 * Removes both token and account so isLoggedIn() immediately becomes false
 */
// 清空本地登录态（token/账号/角色/权限）
// §NATIVEAUTH（2026-09-22 C批）：有桥时同步 clearToken()——localStorage 与原生加密存储双清，
// §NATIVEAUTH (2026-09-22 batch C): with the bridge also call clearToken() — clearing both
// 防残票（只清一边会留下可用令牌成"残票"，退出后仍可被请求携带续用）。
// localStorage and native secure storage, so no residual token survives logout.
export function clearAuth() {
  const bridge = nativeAuthBridge()
  if (bridge) {
    try {
      bridge.clearToken()
    } catch (e) {
      if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.clearToken 异常:', e && e.message)
    }
    // §M-11（2026-09-22 修复批）登出同步下桥：账号别名退回壳侧默认值（quant_owner），
    // 登出后设备不再挂在前一账号的定向推送别名上。
    if (typeof bridge.setAccount === 'function') {
      try { bridge.setAccount('') } catch (e) {
        if (typeof console !== 'undefined') console.warn('[api] AndroidAuth.setAccount(登出) 异常:', e && e.message)
      }
    }
  }
  localStorage.removeItem(STORAGE_KEY)
  localStorage.removeItem(STORAGE_ACCOUNT)
  localStorage.removeItem(STORAGE_ROLE)
  localStorage.removeItem(STORAGE_PERMS)
  localStorage.removeItem(STORAGE_EXPIRES)
  localStorage.removeItem(STORAGE_COOKIE_SESSION)
}

/** §D7 自助退出：先向服务端吊销当前 Bearer 对应的会话（POST /api/auth/logout）。
 *  本地 clearAuth 立即执行（不 await 网络），避免用户快速重登时旧请求把新令牌误清；
 *  网络请求带 captured token 走 fetch 直连，不走 request() 的 getToken() 路径。
 *  English: clears local state synchronously then revokes server-side using the captured token. */
// 登出：通知后端作废会话并清本地凭据
export async function logout() {
  const base = baseUrl()
  // §NATIVEAUTH（2026-09-22 C批）：改走 getToken() 而非直读 localStorage——token 在原生路径下
  // §NATIVEAUTH (2026-09-22 batch C): read via getToken() instead of raw localStorage — under the native
  // bridge the token lives in secure storage, a direct localStorage read would miss it and the server-side
  // session would never be revoked（拿不到票 → 服务端会话不吊销）。
  // §EVAL07：cookie 会话模式无本地 token，仍须 POST logout 带 cookie 吊销服务端会话并清 cookie。
  // 必须在 clearAuth() 前捕获（快照 token / cookie 模式供吊销请求使用）。
  // Must capture before clearAuth() (snapshot token carried by the revoke request).
  const token = getToken()
  const cookieMode = isCookieSession()
  clearAuth() // 立即清，网络请求带快照 token / cookie 继续跑
  if (!token && !cookieMode) return
  try {
    const headers = { 'Content-Type': 'application/json' }
    if (token) headers.Authorization = 'Bearer ' + token
    await fetch(base + '/api/auth/logout', {
      method: 'POST',
      headers,
      credentials: 'include',
    })
  } catch (e) {
    if (typeof console !== 'undefined') console.warn('[api] 服务端 logout 网络失败:', e && e.message)
  }
}

/** §Dashboard 情绪面板 A：最近 N 交易日市场情绪/风险档快照（默认 30）。
 *  数据源 market_risk_daily，引擎每交易日落一行；前端消费点：情绪色带 + 涨停/连板指标。
 *  English: sentiment history for the Dashboard sentiment card (defaults to last 30 sessions). */
export async function fetchEmotionHistory(days) {
  return request('/api/market/emotion/history?days=' + (days || 30))
}

/** §Dashboard 情绪面板 B：情绪×战法回测矩阵（backtest_event_results 分相聚合）。
 *  返回 { phases, min_events, rows:[{candidate_id, kind, name, horizons, cells:[{phase,events,thin,avg_excess,hit_rate,avg_limit_up}], total_events}] }
 *  English: emotion × strategy backtest matrix, bucketed per-candidate by daily sentiment phase. */
export async function fetchEmotionStrategyMatrix() {
  return request('/api/research/emotion-strategy-matrix')
}

/** §Dashboard 黄金判断条：最近一轮 goldsignal 双源读数 + 宏观方向（纯只读）。
 *  返回 { as_of, beijing_time, macro:{bias,summary,...},
 *    au0:{symbol,name,price,prev_ref,change_pct,support,resistance,sr_ready,valid,direction},
 *    xau:{...} }；direction ∈ bullish/bearish/neutral。
 *  English: read-only gold readout (macro bias + AU0/XAU quotes and per-instrument direction). */
export async function fetchGoldReadout() {
  return request('/api/gold/readout')
}

/**
 * 检查当前是否存在有效的登录令牌
 * Checks whether a login token currently exists
 * 说明：只判断 token 是否存在（非空），不校验其真实有效性；
 * Note: only checks the token's presence (non-empty), not its real validity;
 *       令牌是否过期由后端返回 401 时统一判定（见 request()）。
 *       actual expiry is judged when the backend returns 401 (see request()).
 * @returns {boolean} true 表示已登录
 * @returns {boolean} true if logged in
 */
// 是否已登录（存在 token 即视为已登录）
export function isLoggedIn() {
  return !!getToken() || isCookieSession()
}

/**
 * 获取当前登录账号名
 * Returns the current logged-in account name
 * @returns {string} 账号名，未登录时返回空字符串
 * @returns {string} account name, empty string when not logged in
 */
// 本地缓存的登录账号名
export function getAccount() {
  return localStorage.getItem(STORAGE_ACCOUNT) || ''
}

/**
 * 获取当前登录用户角色（admin / user）
 * Returns the current logged-in user's role (admin / user)
 */
// 本地缓存的角色（缺省 user）
export function getRole() {
  return localStorage.getItem(STORAGE_ROLE) || 'user'
}

/**
 * 获取当前登录用户的权限位列表
 * Returns the current logged-in user's permission bits
 * @returns {string[]} 权限位数组
 */
// 本地缓存的细粒度权限列表
export function getPerms() {
  try {
    return JSON.parse(localStorage.getItem(STORAGE_PERMS) || '[]')
  } catch (_) {
    return []
  }
}

/**
 * 当前用户是否为管理员
 * Whether the current user is an admin
 */
// 是否管理员角色
export function isAdmin() {
  return getRole() === 'admin'
}

/**
 * 当前用户是否拥有指定权限位（管理员隐式全部）
 * Whether the current user holds a permission bit (admin implies all)
 * @param {string} perm - 权限位名
 */
// 权限判定：管理员恒真，其余查权限表
export function hasPerm(perm) {
  if (isAdmin()) return true
  return getPerms().indexOf(perm) >= 0
}

/**
 * 当前用户是否显式持有指定权限位（admin 不隐式放行）。
 * 资金/交易/用户/配置/运维五组敏感动作使用；research_approve 继续用 hasPerm 兼容旧口径。
 * Whether the user explicitly holds the bit (no admin-role bypass).
 * @param {string} perm - 权限位名
 */
export function hasStrictPerm(perm) {
  return getPerms().indexOf(perm) >= 0
}

/**
 * 拉取并缓存当前登录用户信息（角色/权限位）
 * Fetches and caches the current user's profile (role / permission bits)
 * 对应后端 GET /api/auth/me；成功后把 role/perms 写回 localStorage，
 * 供 isAdmin()/hasPerm() 在换账号后读到最新权限
 * @returns {Promise<object>} { id, username, role, perms, enabled }
 */
// 刷新当前用户角色/权限缓存
export async function refreshMe() {
  const me = await request('/api/auth/me')
  localStorage.setItem(STORAGE_ROLE, me.role || 'user')
  localStorage.setItem(STORAGE_PERMS, JSON.stringify(me.perms || []))
  return me
}

/**
 * §A5（20260918 审计批）错误是否为后端 403（无权限）。
 * 依赖 request() 在非 2xx 抛错上挂载的 status；网络层错误无 status 一律 false。
 * English: §A5 — true only for backend 403 responses surfaced by request().
 * @param {Error|any} e - request() 抛出的错误对象
 */
export function isForbidden(e) {
  return !!(e && e.status === 403)
}

/**
 * 读取历史兼容的服务器地址键（历史兼容，不参与请求地址拼接）
 * Reads the legacy server URL key (compatibility only; not used to build request URLs)
 * @returns {string} 服务器地址，未配置时返回空字符串
 * @returns {string} server URL, empty string when not configured
 */
// 读取本地保存的历史后端服务器地址
export function getStoredServer() {
  return localStorage.getItem(STORAGE_SERVER) || ''
}

/**
 * 持久化保存历史服务器地址键（历史兼容，不参与请求地址拼接）
 * Persists the legacy server URL key (compatibility only; not used to build request URLs)
 * 说明：仅保留兼容读写，baseUrl() 不再读取该值
 * Note: kept for compatibility only; baseUrl() no longer reads this value
 * @param {string} url - 服务器地址
 * @param {string} url - server URL
 */
// 保存后端服务器地址到本地（历史兼容）
export function setStoredServer(url) {
  localStorage.setItem(STORAGE_SERVER, url)
}

// ── 通用请求封装 ──
// ── Generic request wrapper ──

/** 请求超时时间（毫秒），防止慢接口把页面卡在空状态 */
/** Request timeout (ms) to keep slow endpoints from leaving the page stuck empty */
// 说明：超过该时长仍未得到响应，则通过 AbortController 中止请求并抛出“请求超时”
// Note: if no response within this window, the request is aborted via AbortController and "请求超时" (request timeout) is thrown
const REQUEST_TIMEOUT = 10000

// §F7-20261114：复盘端点专用超时（后端实测 41.5s + 余量；导出供单测锁定 ≥41500 且 > REQUEST_TIMEOUT）。
export const REVIEW_TIMEOUT_MS = 120000

// §ADJ-QUALITY-LATENCY：复权质量看板专用长超时（云端改前实测 53.13s；不触碰通用 REQUEST_TIMEOUT）。
export const ADJ_QUALITY_TIMEOUT_MS = 120000
/**
 * LLM 配置类接口（测试连接 / 保存 / 回滚）的请求超时。
 * Request timeout for LLM-config endpoints (probe / save / rollback), in ms.
 *
 * 为什么必须单独给这三个接口一个长超时：后端在它们里面**真的出网逐把探测**候选密钥
 * （internal/llm/probe.go：单把 DefaultProbeTimeout=45s、并发 4 路、总预算
 * ProbeMaxTotalBudget=90s）。用通用默认 10s 的后果是"后端还在探测、浏览器已经放弃"，
 * 用户看到「探测失败: 请求超时」，而后端日志里那次探测其实是成功的
 * （2026-09-20 生产实录：后端 probe=53975ms/58214ms/59421ms，前端 10s 断）。
 *
 * 取值依据：必须 ≥ 后端总预算（90s），再留出等 llmApplyMu 互斥锁 + 网络往返的余量。
 * 后端已有硬上界 ⇒ 这里**不会**在正常路径上先到点，超时只可能发生在真异常时。
 *
 * Why these three endpoints need their own longer timeout: the backend performs *real* network
 * probes inside them (45s per key, 4 concurrent, 90s total budget). With the generic 10s default
 * the browser gives up while the server is still probing — the user sees "请求超时" even though
 * the probe succeeded server-side. Must be ≥ the backend budget (90s) plus lock/round-trip slack.
 */
export const LLM_PROBE_TIMEOUT = 120000

/** 导出供单测锁"前端超时 ≥ 后端探测预算"这条契约（改了后端预算就必须同步改这里）。 */
export const LLM_PROBE_TIMEOUT_MS = LLM_PROBE_TIMEOUT

/**
 * 统一的 HTTP 请求封装，自动附加认证头、处理 401 过期
 * Unified HTTP request wrapper that auto-attaches the auth header and handles 401 expiry
 * 原理：
 * How it works:
 *  - URL = baseUrl() + path，即原生壳官方域名或同源空串拼接相对路径；
 *  - URL = baseUrl() + path, i.e. the official domain on the native shell or empty string for Web same-origin + relative path;
 *  - 若本地存在 token，则自动附加 Authorization: Bearer <token> 请求头；
 *  - if a token exists locally, the Authorization: Bearer <token> header is attached automatically;
 *  - 使用 AbortController + setTimeout 实现超时中断，超时后抛“请求超时”；
 *  - an AbortController + setTimeout implements the timeout; "请求超时" (request timeout) is thrown on abort;
 *  - 响应为 401 时视为令牌过期，自动清除本地登录态并抛出“登录已过期”；
 *  - a 401 response means the token expired: local auth state is cleared and "登录已过期" (login expired) is thrown;
 *  - 默认以 JSON 格式发送 / 接收数据。
 *  - data is sent / received as JSON by default.
 * @param {string} path - API 路径（相对路径）
 * @param {string} path - API path (relative)
 * @param {object} [opts] - 可选参数 { method, data, headers }
 * @param {object} [opts] - optional args { method, data, headers }
 *   method:  HTTP 方法，默认 GET
 *   method:  HTTP method, GET by default
 *   data:    请求体对象，会被 JSON.stringify 序列化后作为 body
 *   data:    request body object, serialized by JSON.stringify as body
 *   headers: 附加请求头，与默认头合并（同名可覆盖默认值）
 *   headers: extra headers merged with defaults (same key overrides the default)
 * @returns {Promise<object>} 响应 JSON
 * @returns {Promise<object>} response JSON
 */
// §N-10（2026-10-20）：同源 GET 并发去重 + 有界重试 + 外部取消。
// 为什么需要去重：StrictMode 双跑、可见性恢复、SSE 触发会叠出重复 GET；落地即清，不做 TTL 缓存。
const inflightGets = new Map()
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
// 可重试状态：仅网关瞬时故障；POST/PUT/DELETE 是写路径，永不重试。
const RETRYABLE_STATUS = new Set([502, 503, 504])

// §P2-15（2026-09-15）：导出 request 供单测直接驱动四个错误分支（401 清态/超时/同源回退/非 JSON 错误体）
// §N-10：外层只做 GET 去重（键含 method+url+token，避免把 A 账号响应喂给 B 账号）。
export async function request(path, opts = {}) {
  const method = String(opts.method || 'GET').toUpperCase()
  const dedupe = method === 'GET' && !opts.signal && opts.dedupe !== false
  const token = getToken() || ''
  const key = method + ' ' + baseUrl() + path + '|' + token
  if (dedupe && inflightGets.has(key)) return inflightGets.get(key)
  const p = requestInner(path, opts)
  if (dedupe) {
    inflightGets.set(key, p)
    const done = () => { if (inflightGets.get(key) === p) inflightGets.delete(key) }
    p.then(done, done)
  }
  return p
}

// requestInner 单轮请求实现：每次尝试独立 AbortController（超时/外部取消），
// GET 允许一次重试（网络错误或 502/503/504），其余方法一律只发一次。
// 2026-11-10 Q10（设置读取超时 debug）：对设置页配置类 GET 打一次性耗时读数
// （console.info，[q10-timing] 前缀）。根因排查的背景：GET /api/config/qmt 服务端
// 即时返回（qmt.go diag 实证）而前端报「请求超时」——耗时读数把「handler 慢」与
// 「传输/排队慢」分开，云端排查时浏览器 console 与服务端日志两侧对比即可定位。
const Q10_TIMING_PREFIX = '[q10-timing]'
const Q10_TIMING_MATCH = /^\/api\/(config\/|qmt\/state|alerts)/
function q10Now() {
  return (typeof performance !== 'undefined' && performance.now) ? performance.now() : Date.now()
}
async function requestInner(path, opts = {}) {
  // 拼接完整请求地址：服务器基础地址 + 相对路径
  const base = baseUrl()
  const method = String(opts.method || 'GET').toUpperCase()
  const timeoutMs = opts.timeout || REQUEST_TIMEOUT
  const q10T0 = Q10_TIMING_MATCH.test(path) ? q10Now() : 0
  let retried = false

  // 单次请求执行：base 为基础地址（可为官方域名或同源空串）
  const doFetch = async (tryBase) => {
    const url = tryBase + path
    // 合并请求头：默认 JSON 头在前，opts.headers 同名可覆盖默认值
    const headers = { 'Content-Type': 'application/json', ...opts.headers }
    // 鉴权：本地持有 token 则自动附加 Authorization: Bearer 头
    const token = getToken()
    if (token) headers['Authorization'] = 'Bearer ' + token
    // §N-10：每次尝试独立 controller；外部 signal（页面卸载）只取消本次请求
    const ctrl = new AbortController()
    const timer = setTimeout(() => ctrl.abort(), timeoutMs)
    const onAbort = () => ctrl.abort()
    if (opts.signal) {
      if (opts.signal.aborted) ctrl.abort()
      else opts.signal.addEventListener('abort', onAbort, { once: true })
    }
    try {
      return await fetch(url, {
        method,
        headers,
        body: opts.data ? JSON.stringify(opts.data) : undefined,
        signal: ctrl.signal,
        // §EVAL07：httpOnly cookie 会话（原生壳/同源场景）随请求发送
        credentials: 'include',
      })
    } finally {
      clearTimeout(timer)
      if (opts.signal) opts.signal.removeEventListener('abort', onAbort)
    }
  }

  // 一次有界重试：GET 专属；300ms 抖动避免同时重试打爆上游
  const retryOnce = async (fn) => {
    retried = true
    await sleep(300 + Math.floor(Math.random() * 150))
    if (opts.signal && opts.signal.aborted) {
      const err = new Error('请求已取消')
      err.name = 'AbortError'
      throw err
    }
    return fn()
  }

  let res
  try {
    res = await doFetch(base)
  } catch (e) {
    // 2026-11-10 Q10：超时/网络失败同样出耗时读数（定位「服务端即时返回但前端超时」的关键侧写）
    if (q10T0 && typeof console !== 'undefined') {
      console.info(Q10_TIMING_PREFIX, method, path, '失败', Math.round(q10Now() - q10T0) + 'ms', 'timeout=' + timeoutMs, (e && e.name) || '')
    }
    // 外部取消（页面卸载）：原样抛出 AbortError，调用方不弹错误提示
    if (e && e.name === 'AbortError') {
      if (opts.signal && opts.signal.aborted) throw e
      throw new Error('请求超时')
    }
    // 网络层失败：GET 允许先在官方域名/同源间回退一次，再重试一次
    if (base !== '' && method === 'GET') {
      try {
        if (typeof console !== 'undefined') {
          console.warn('[api] 默认服务器地址不可达，回退同源请求:', base + path)
        }
        res = await doFetch('')
      } catch (e2) {
        if (!retried && method === 'GET') return retryOnce(() => doFetch(''))
        throw e2 || e
      }
    } else if (!retried && method === 'GET') {
      return retryOnce(() => doFetch(base))
    } else {
      throw e
    }
  }

  // §N-10：GET 的 5xx 瞬时故障重试一次；POST/PUT/DELETE 永不重发（计费/写路径）
  if (!retried && method === 'GET' && RETRYABLE_STATUS.has(res.status)) {
    res = await retryOnce(() => doFetch(base))
  }

  // 2026-11-10 Q10：成功拿到响应头即出耗时读数（含状态码与是否重试）
  if (q10T0 && typeof console !== 'undefined') {
    console.info(Q10_TIMING_PREFIX, method, path, 'HTTP ' + res.status, Math.round(q10Now() - q10T0) + 'ms', retried ? '(重试轮次)' : '')
  }

  // 401 表示令牌过期，清除本地登录态
  // 401 means the token expired; clear local auth state
  if (res.status === 401) {
    clearAuth()
    // 广播"登录过期"事件，让 App 层监听后退出登录回到登录页（配合 SSE 无限重连的兜底）
    if (typeof window !== 'undefined') {
      window.dispatchEvent(new Event('auth:expired'))
    }
    const expired = new Error('登录已过期')
    expired.status = 401 // §A5：过期同样携带状态码，便于调用方分支
    throw expired
  }
  // 非 2xx：尝试解析后端错误信息，解析失败则给出明确状态码提示，
  // Non-2xx: try to parse the backend error message; fall back to a clear status-code note if parsing fails,
  // 避免下游 res.json() 对 HTML 等非 JSON 响应抛出的隐晦异常。
  // avoiding cryptic errors from downstream res.json() on non-JSON responses such as HTML.
  if (!res.ok) {
    let msg = '请求失败 ' + res.status
    let code = ''
    try {
      const e = await res.json()
      if (e && e.error) msg = e.error
      // §FIX-9d(2026-09-19)：后端错误体新增机读 code（如 llm_not_configured/consult_budget_exceeded），
      // 随错误对象透传——调用方从此不再拿 message 做"配置"等关键字猜测。
      if (e && e.code) code = e.code
    } catch (_) {}
    // §A5（20260918 审计批）：错误对象挂载 HTTP 状态码——此前调用方只能拿 message 做关键字
    // 匹配（如 e.message.indexOf('无权限')），无法机读判定 403；现页面/守卫可用 isForbidden()
    // 把"数据首拉即 403"统一重路由到 /403。
    // English: §A5 — non-2xx errors now carry res.status so callers can test 403 programmatically.
    const err = new Error(msg)
    err.status = res.status
    err.code = code
    throw err
  }
  // 成功响应：解析 JSON 返回给调用方（后端接口约定均为 JSON 体）
  const body = await res.json()
  // §PAGING（2026-11-01）：需要读分页响应头（X-Total-Count / X-Has-More / X-Page-Size）的
  // 调用方传 opts.withMeta=true，拿 { data, headers }；**默认仍返回裸 body**，
  // 既有全部调用点行为一字不变（改默认形状会当场炸掉几十个消费点）。
  // English: opt-in { data, headers } for paged endpoints; default shape stays the bare body.
  if (opts.withMeta) {
    return { data: body, headers: res.headers }
  }
  return body
}

// ── 认证接口 ──
// ── Authentication ──

/**
 * 登录：提交用户名密码，存储返回的 token
 * Login: submit username/password, store the returned token
 * 说明：登录接口不使用统一 request() 封装，因为登录时尚未持有 token，
 * Note: login does not use the unified request() wrapper because no token is held yet,
 *       且需要单独处理非 2xx 响应的错误信息提取（后端返回 err 字段）。
 *       and it extracts the error message from non-2xx responses separately (backend returns an err field).
 * @param {string} username - 用户名
 * @param {string} username - username
 * @param {string} password - 密码
 * @param {string} password - password
 * 对应后端 POST /api/auth/login，请求体 { username, password }
 * @returns {Promise<object>} { token, account, expires_at }
 */
// §F-09：登录失败的中文话术表。原始英文串继续进控制台（可诊断性不换），只把对客文案中文化。
// §FIX-20261028-F04（2026-10-29）：后端对"账号到期/停用"改为回 403 + {error:"account_expired"|
// "account_disabled"}（不再与口令错同形），这里必须同批登记，否则新码会落到兜底句
// 「登录失败，请稍后重试」，用户仍然看不到"该续期了"。防枚举口径不变：口令错/用户不存在
// 仍是 401 invalid credentials，文案仍是「账号或密码不正确」。
const LOGIN_ERR_TEXT = {
  'invalid credentials': '账号或密码不正确',
  'username and password required': '请填写账号和密码',
  'invalid request body': '请求格式不正确，请重试',
  'account_expired': '账号已过期，请联系管理员续期',
  'account_disabled': '账号已停用，请联系管理员',
  // §EVAL07 第二因子分码（仅在口令通过后出现）
  'mfa_required': '请输入两步验证码',
  'mfa_invalid': '验证码错误或已过期',
  'mfa_not_enrolled': '账号未绑定两步验证器，请联系管理员',
}
function loginErrorMessage(raw, status) {
  const key = String(raw || '').trim()
  if (LOGIN_ERR_TEXT[key]) return LOGIN_ERR_TEXT[key]
  if (status === 429) return '尝试过于频繁，请稍后再试'
  return '登录失败，请稍后重试'
}

// 登录：请求 httpOnly cookie 会话（X-Use-Cookie: 1，响应不含 token），兼容旧 token 响应回退。
// 第二因子：账号启用 MFA 时首轮无 code 返回 mfa_required，前端据此展示验证码输入后再调一次。
export async function login(username, password, code) {
  const url = baseUrl() + '/api/auth/login'
  const body = { username, password }
  if (code !== undefined && code !== null && String(code).trim() !== '') body.code = String(code).trim()
  let res
  try {
    res = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Use-Cookie': '1' },
      credentials: 'include',
      body: JSON.stringify(body),
    })
  } catch (e) {
    // 网络层失败（网络不可达/DNS/连接失败）：原始异常进控制台，对客给可操作的中文话术
    console.warn('[login] network error:', e)
    throw new Error('连不上服务器，请检查网络后重试')
  }
  if (!res.ok) {
    // 非 2xx 响应时提取后端错误信息并抛出（原始串只进日志）
    const err = await res.json().catch(() => ({}))
    console.warn('[login] backend error:', err.error || res.status, 'status=', res.status)
    const e = new Error(loginErrorMessage(err.error, res.status))
    e.code = err.error || ''
    e.status = res.status
    e.mfa_required = !!(err.mfa_required || err.error === 'mfa_required' || err.error === 'mfa_invalid')
    throw e
  }
  const data = await res.json()
  // §EVAL07：正常走 httpOnly cookie 模式（响应无 token）；若旧后端/测试桩仍回 token 则兼容落盘。
  if (data && data.token) {
    storeAuth(data.token, data.account, data.expires_at, data.role, data.perms)
  } else {
    storeCookieAuth(data.account, data.expires_at, data.role, data.perms)
  }
  return data
}

// ── MFA / TOTP 管理（§EVAL07）──
/** 读取当前账号两步验证状态（不含种子/恢复码）。 */
export async function fetchMFAStatus() {
  return request('/api/auth/mfa/status')
}

/** 开始绑定 TOTP：返回一次性 secret + otpauth URI（不落本地存储）。 */
export async function enrollMFA() {
  return request('/api/auth/mfa/enroll', { method: 'POST' })
}

/** 确认绑定：校验 6 位动态码并启用 MFA，响应一次性返回恢复码。 */
export async function confirmMFA(code) {
  return request('/api/auth/mfa/confirm', { method: 'POST', data: { code: String(code || '').trim() } })
}

/** 停用 MFA：校验有效动态码或一次性恢复码。 */
export async function disableMFA(code) {
  return request('/api/auth/mfa/disable', { method: 'POST', data: { code: String(code || '').trim() } })
}

