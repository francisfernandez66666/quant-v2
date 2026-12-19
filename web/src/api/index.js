// ── API 封装层 index.js ──
// API wrapper layer index.js
// 提供与后端 REST 接口通信的所有方法，以及认证 / SSE / 会话管理
// Provides all methods for talking to the backend REST API, plus auth / SSE / session management
//
// 职责说明：
// Responsibilities:
// 1. 统一请求封装：自动拼接服务器地址、附加 JWT 认证头、超时中断、401 自动登出；
// 1. Unified request wrapper: auto-joins server URL, attaches JWT header, timeout abort, auto-logout on 401;
// 2. 登录态管理：token / 账号 / 服务器地址在 localStorage 的读写与清除；
// 2. Auth state: read/write/clear token, account and server URL in localStorage;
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
//                           ——                          后端服务器地址的读取与持久化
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
// 最终请求地址 = baseUrl()（用户配置的服务器地址）+ 相对路径，
// final request URL = baseUrl() (user-configured server) + relative path,
// 使前端代码与具体后端地址解耦，便于切换服务器。
// decoupling frontend code from a specific backend address so the server can be switched easily.

// 全局基础路径前缀（预留，当前为空串；实际前缀来自用户配置的服务器地址）
// Global base path prefix (reserved; currently empty since the real prefix comes from the user-configured server)
const BASE = ''

// localStorage 存储键名
// localStorage storage keys
// 统一带 'liangzai_' 前缀，避免键名与其他应用冲突
// Namespaced with 'liangzai_' prefix to avoid collisions with other apps
// STORAGE_KEY    存储 JWT 访问令牌
// STORAGE_KEY    holds the JWT access token
// STORAGE_SERVER 存储用户配置的后端服务器地址
// STORAGE_SERVER holds the user-configured backend server URL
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

// 从 localStorage 读取服务器基础地址
// Reads the base server URL from localStorage
// 说明：所有请求均基于该地址拼接相对路径；未配置时返回空串，表示使用同源相对请求
// Note: every request joins relative paths onto this base; returns '' when unset, meaning same-origin relative requests
// 追加兜底：在移动端 WebView（https://appassets.androidplatform.net 同源内嵌）里，
// 若 localStorage 尚无 server_url（例如首次安装且 JS 初始化早于原生注入），
// 直接回退到默认服务器地址，避免请求打到 appassets 无效源而报 "Failed to fetch"。
// (Fallback for the mobile WebView: when running on the appassets origin with no stored
// server URL yet, use the default server so fetches don't hit the invalid appassets origin.)
function baseUrl() {
  const stored = localStorage.getItem(STORAGE_SERVER)
  if (stored) return stored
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
  // 必须在 clearAuth() 前捕获（快照 token 供吊销请求使用）。
  // Must capture before clearAuth() (snapshot token carried by the revoke request).
  const token = getToken()
  clearAuth() // 立即清，网络请求带快照 token 继续跑
  if (!token) return
  try {
    await fetch(base + '/api/auth/logout', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + token },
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
  return !!getToken()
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
 * 获取持久化的服务器地址
 * Returns the persisted server URL
 * @returns {string} 服务器地址，未配置时返回空字符串
 * @returns {string} server URL, empty string when not configured
 */
// 读取本地保存的后端服务器地址
export function getStoredServer() {
  return localStorage.getItem(STORAGE_SERVER) || ''
}

/**
 * 持久化保存服务器地址
 * Persists the server URL
 * 说明：写入 localStorage，供 baseUrl() 在拼接所有请求时读取
 * Note: written to localStorage; read by baseUrl() when building every request
 * @param {string} url - 服务器地址
 * @param {string} url - server URL
 */
// 保存后端服务器地址到本地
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
const LLM_PROBE_TIMEOUT = 120000

/** 导出供单测锁"前端超时 ≥ 后端探测预算"这条契约（改了后端预算就必须同步改这里）。 */
export const LLM_PROBE_TIMEOUT_MS = LLM_PROBE_TIMEOUT

/**
 * 统一的 HTTP 请求封装，自动附加认证头、处理 401 过期
 * Unified HTTP request wrapper that auto-attaches the auth header and handles 401 expiry
 * 原理：
 * How it works:
 *  - URL = baseUrl() + path，即用户配置的服务器地址拼接相对路径；
 *  - URL = baseUrl() + path, i.e. the user-configured server URL joined with the relative path;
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

  // 单次请求执行：base 为基础地址（可为自定义服务器或同源空串）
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
    // 网络层失败：GET 允许先在同源/自定义地址间回退一次，再重试一次
    if (base !== '' && method === 'GET') {
      try {
        if (typeof console !== 'undefined') {
          console.warn('[api] 自定义服务器地址不可达，回退同源请求:', base + path)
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
}
function loginErrorMessage(raw, status) {
  const key = String(raw || '').trim()
  if (LOGIN_ERR_TEXT[key]) return LOGIN_ERR_TEXT[key]
  if (status === 429) return '尝试过于频繁，请稍后再试'
  return '登录失败，请稍后重试'
}

// 登录：换取 token 并落盘账号/角色/权限
export async function login(username, password) {
  const url = baseUrl() + '/api/auth/login'
  let res
  try {
    res = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username, password }),
    })
  } catch (e) {
    // 网络层失败（地址错/DNS/跨域）：原始异常进控制台，对客给可操作的中文话术
    console.warn('[login] network error:', e)
    throw new Error('连不上服务器，请检查服务器地址或网络')
  }
  if (!res.ok) {
    // 非 2xx 响应时提取后端错误信息并抛出（原始串只进日志）
    const err = await res.json().catch(() => ({}))
    console.warn('[login] backend error:', err.error || res.status, 'status=', res.status)
    throw new Error(loginErrorMessage(err.error, res.status))
  }
  const data = await res.json()
  // 登录成功后持久化 token 与账号
  // Persist token and account after a successful login
  storeAuth(data.token, data.account, data.expires_at, data.role, data.perms)
  return data
}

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
  const res = await fetch(baseUrl() + path, { headers })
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

// ── SSE 服务端推送事件 ──
// ── SSE server push events ──
// 原理：SSE（Server-Sent Events）是单向服务端推送协议，基于浏览器 EventSource 实现长连接。
// How it works: SSE (Server-Sent Events) is a one-way server-push protocol using the browser's EventSource for a long-lived connection.
// 与 WebSocket 不同，SSE 仅由服务端向客户端推送，连接成本低且自带重连，适合行情 / 信号类通知。
// Unlike WebSocket, SSE only pushes server-to-client with low connection cost and built-in reconnection, ideal for quotes / signals.
//  - 建立连接前先读取 token，并以查询参数 ?token=... 带给后端完成鉴权；
//  - the token is read before connecting and sent to the backend as a ?token=... query param for auth;
//  - 收到消息后按 JSON 解析，广播给所有已注册回调（sseCallbacks）；
//  - incoming messages are parsed as JSON and broadcast to all registered callbacks (sseCallbacks);
//  - 连接出错时不再主动 close：§H6 起优先让浏览器原生自动重连接管（携带 Last-Event-ID 走服务端补发），
//    仅实例被判 CLOSED 后退避手动重建。
//  - §H6: on error the browser's native reconnect takes over first (it alone carries the
//    Last-Event-ID header for server-side replay); manual backoff-rebuild only after a fatal CLOSED.

// 当前 SSE 连接对象（EventSource 实例），null 表示未连接
// The current SSE connection object (an EventSource instance); null means disconnected
let sse = null
// 已注册的 SSE 消息回调列表，新增信号等推送会依次通知所有回调
// List of registered SSE callbacks; pushes such as new signals notify each callback in turn
let sseCallbacks = []
// SSE 连续重连次数，用于退避重连与登录态失效探测（成功收到消息后重置为 0）
let sseRetry = 0
// §P1-10（2026-09-15）进行中的建链 promise（connectSSE 并发守卫用，见 connectSSE 内注释）
let sseConnecting = null
// §H6（2026-09-22 修复批）：兜底重建定时器。仅当 EventSource 被判 CLOSED、需要手动换票重建时
// 使用；同一轮断开只允许挂一个定时器（去重），退出登录时由 disconnectSSE 一并清除。
let sseReconnectTimer = null
// §M5（2026-09-22 PM 批）：客户端记录的最后一个事件序号（EventSource 的 lastEventId，
// 来自服务端 `id:` 行）。手动换票重建的新 EventSource 附加不了 Last-Event-ID 请求头
// （该头只有浏览器原生重连会自动携带），故把续读位置以 `?last_event_id=` query 带进
// 重建 URL，服务端补发环按 (账号, 序号) 查询（handlers_fix.go handleFixSSE）。
// 注意：disconnectSSE 不清此值——CLOSED 兜底重建正是「disconnectSSE → 退避 → connectSSE」
// 一条链，在这里清等于又把续读位置丢了。
// English: §M5 — last seen SSE event id, replayed on manual rebuild via the ?last_event_id=
// query (headers are reserved for the browser's native reconnect).
let sseLastEventId = ''

/**
 * 注册 SSE 消息回调，返回取消注册的函数
 * Register an SSE message callback; returns an unsubscribe function
 * @param {Function} fn - 消息处理回调，入参为解析后的消息对象
 * @param {Function} fn - the handler callback receiving the parsed message object
 * @returns {Function} unsubscribe - 调用后将该回调从列表中移除
 * @returns {Function} unsubscribe - removes this callback from the list when invoked
 */
// 注册 SSE 消息回调，返回注销函数
export function onSSE(fn) {
  sseCallbacks.push(fn)
  return () => { sseCallbacks = sseCallbacks.filter(f => f !== fn) }
}

/** 建立与后端的 SSE 长连接，接收实时推送 */
/** Establish the SSE long connection to the backend to receive realtime pushes */
// 说明：
// Notes:
//  - 已有连接或未登录时直接返回（幂等操作，避免重复建连）；
//  - returns immediately if already connected or not logged in (idempotent, avoids duplicate connections);
//  - §WS-F C4a：先 POST /api/events/ticket 取 60s 短时效票据，再以
//    connection URL = baseUrl() + '/api/events?ticket=' + encodeURIComponent(ticket) 建链；
//    §M5 起票据 TTL 内可复用——浏览器原生重连只会原样重发同一 URL，旧「消费即废」语义
//    让每次重连必然 401，唯一带 Last-Event-ID 头的通道被掐死。
//  - §WS-F C4a: mint a 60s ticket at POST /api/events/ticket, then connect with
//    baseUrl() + '/api/events?ticket='. Since §M5 the ticket stays valid (read-only, account-bound)
//    for the rest of its TTL so the browser's native reconnect — which replays the exact same URL —
//    succeeds instead of dying on a guaranteed 401.
//  - 收到消息时解析 JSON 并依次调用 sseCallbacks 中的回调；同时记录 lastEventId（§M5 重建续传用）；
//  - received messages are parsed as JSON and dispatched to each callback in sseCallbacks;
//  - onerror 触发时：§H6 起不再手动 close+新建——非 CLOSED 态交给浏览器原生自动重连
//    （原生重连会自动携带 Last-Event-ID 头，服务端据此补发断流期间错过的事件）；
//    仅当 EventSource 被彻底关闭（CLOSED，如票据 60s TTL 已耗尽后重连 401）才手动换票重建，
//    并以 ?last_event_id= query 携带续读位置（§M5），补发环不再对重建路径不可达。
//  - English: §H6 — on error the client now lets the browser's native auto-reconnect run untouched
//    (native reconnect is the only path that carries the Last-Event-ID header the server's replay
//    ring reads); a manual close-and-recreate happens only after the EventSource fatally CLOSED.
export async function connectSSE() {
  if (sse) return
  // §P1-10（2026-09-15）：建链并发守卫。connectSSE 在取票据（await POST /api/events/ticket）
  // 期间 sse 仍为 null，Dashboard/LLMDebug 等页面 effect 或 onerror 重连若在此窗口并发调用，
  // 会各自通过 null 检查开出第二条 EventSource——后端将看到同一 token 的重复连接，事件被双份投递。
  // 现以模块级 connecting promise 兜住：窗口内的并发调用直接复用同一次建链结果。
  // English: race guard. The ticket fetch awaits while `sse` is still null, so concurrent
  // connectSSE() calls (two page effects, or an onerror reconnect) would each pass the null
  // check and open duplicate EventSources. A module-level connecting promise dedupes them.
  if (sseConnecting) return sseConnecting
  const run = async () => {
    const token = getToken()
    // 未登录时不建立连接
    // Do not connect when not logged in
    if (!token) return
  // 每次（重）建链都新签一张票：旧票即便 TTL 内可复用也可能已过期，换新的最稳
  // Mint a fresh ticket per (re)connect; the previous one may have expired
    let ticket = ''
    try {
      const resp = await request('/api/events/ticket', { method: 'POST' })
      ticket = resp && resp.ticket ? resp.ticket : ''
    } catch (e) {
      // §A6（20260918 审计批）：取票失败不再整体静默——旧行为下 SSE 链路断裂但页面
      // 毫无痕迹，只能靠 60s 轮询兜底续命；留 warn 便于控制台直确认"实时通道没通"。
      // English: §A6 — log ticket-mint failure instead of silently losing the realtime channel.
      if (typeof console !== 'undefined') console.warn('[api] SSE 票据签发失败，实时推送暂不可用:', (e && e.message) || e)
    }
    if (!ticket) {
      // 票据签发失败（如 token 失效）：走一次探测，交给上层统一回到登录态
      // Ticket mint failed (e.g. dead token): probe once and let the app return to login
      request('/api/status').catch(() => {})
      return
    }
    // 说明：浏览器 EventSource 会自动携带 Last-Event-ID 头（来自服务端 `id:` 行），
    //       服务端据此实现断线续传（见 handleFixSSE 读取 Last-Event-ID）。
    // Note: the browser EventSource automatically sends the Last-Event-ID header
    //       (from the server's `id:` line), enabling reconnect resume server-side.
    // §H6 保住的是「原生重连带请求头」这条通道；§M5 补上另一条：手动换票重建附加不了
    // 请求头，改以 `?last_event_id=` query 携带同一续读位置，服务端两种载体共用补发环。
    let url = baseUrl() + '/api/events?ticket=' + encodeURIComponent(ticket)
    if (sseLastEventId) url += '&last_event_id=' + encodeURIComponent(sseLastEventId)
    sse = new EventSource(url)
    // §H6：实例身份守卫——旧实例（已被替换/关闭）迟到的回调不应再操作当前连接状态
    const es = sse
    sse.onmessage = (e) => {
      // 成功收到一条消息即重置重连计数（连接已恢复）
      sseRetry = 0
      // §M5：记录续读位置（服务端 `id:` 行），CLOSED 重建时以 query 带回
      if (e.lastEventId) sseLastEventId = e.lastEventId
      try {
        const msg = JSON.parse(e.data)
        sseCallbacks.forEach(fn => fn(msg))
      } catch (_) {}
    }
    sse.onerror = () => {
      // §H6（2026-09-22 修复批）冷启动丢补发：旧实现在此先 disconnectSSE() 手动 close、
      // 再 setTimeout 新建 EventSource——恰好打断了浏览器原生自动重连通道。Last-Event-ID
      // 请求头只有原生重连才会自动携带（服务端补发环 sse.go SubscribeFor(lastID) 只认这个），
      // close+new 后服务端永远收不到该头，断流期间错过的事件无法恢复。
      // 现策略：只要实例还没被判 CLOSED（CONNECTING 表示浏览器正按其 `retry:` 提示自行
      // 退避重连），绝不触碰连接、也不手动重建，把补发机会完整留给原生通道；期间仅按
      // 计数做登录态探测（token 失效时 request() 广播 auth:expired → App 层登出并
      // disconnectSSE，从而终止无限重连，§P1-9 语义不变）。
      // English: §H6 — never close-and-resurrect while the browser's native reconnect (the only
      // carrier of the Last-Event-ID header) is still alive; manual rebuild is a fatal-CLOSED fallback.
      if (sse !== es) return
      if (sse.readyState !== 2 /* EventSource.CLOSED */) {
        sseRetry++
        // 连续多次原生重连仍失败时，探测一次登录态：若 token 已失效（401），
        // request() 内部会 clearAuth 并广播 auth:expired，App 层据此回到登录页，
        // 从而终止对过期 token 的无限重连。
        if (sseRetry === 5) {
          request('/api/status').catch(() => {})
        }
        return
      }
      // 走到这里说明 EventSource 已被浏览器彻底放弃（CLOSED，典型：断流超过票据 60s TTL 后
      // 重连收到 401）——原生通道已不可用，只能手动换票重建兜底。§M5：重建 URL 带
      // ?last_event_id=（见 connectSSE 建链处），补发环对这条路径同样可达，断流期间
      // 错过的事件不再永久丢失。
      // English: §M5 — the fatal-CLOSED manual rebuild carries the resume position as a query, so the
      // server's replay ring is reachable on this path too (previously events missed during the
      // outage were silently dropped, the "known degradation" the old comment conceded).
      disconnectSSE()
      sseRetry++
      // 退避延迟：3s 起，指数增长并封顶 30s，避免网络异常时无限快速重连风暴
      // Backoff delay: starts at 3s, grows exponentially and caps at 30s to avoid a reconnect storm
      const delay = Math.min(3000 * Math.pow(1.6, sseRetry - 1), 30000)
      // §H6：去重守卫——同一次断开的连环 error 只挂一个重建定时器
      if (sseReconnectTimer) return
      sseReconnectTimer = setTimeout(() => {
        sseReconnectTimer = null
        connectSSE()
      }, delay)
    }
  }
  // §P1-10 记录进行中的建链 promise，finally 里清除——成功/失败都不留悬挂守卫
  sseConnecting = run()
  try {
    await sseConnecting
  } finally {
    sseConnecting = null
  }
}

/** 断开 SSE 长连接 */
/** Disconnect the SSE long connection */
// 说明：关闭连接并将 sse 置空，使下次 connectSSE() 可以重新建立连接
// Note: closes the connection and nulls `sse` so the next connectSSE() can reconnect
export function disconnectSSE() {
  if (sse) { sse.close(); sse = null }
  // §H6：主动断开（登出/卸载）时同步清掉待触发的兜底重建定时器，
  // 避免旧定时器在退出登录后把连接复活（登录页挂死连接）。
  // English: §H6 — an explicit disconnect also cancels a pending backoff rebuild so a
  // stale timer cannot resurrect the stream after logout.
  if (sseReconnectTimer) { clearTimeout(sseReconnectTimer); sseReconnectTimer = null }
}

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

/** 审批通过候选并应用权重（POST /api/research/candidates/{id}/approve） */
/** Approve a candidate and apply its weights (POST /api/research/candidates/{id}/approve) */
export async function approveResearchCandidate(id) {
  return request('/api/research/candidates/' + encodeURIComponent(id) + '/approve', { method: 'POST' })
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
