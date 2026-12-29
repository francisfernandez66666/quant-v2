// ── 仪表盘页面 Dashboard.jsx ──
// 聚合展示首页核心数据：策略信号统计、热门个股、宏观日历、IPO、热门板块、
// 最新资讯、按战法胜率归因、数据源健康与实盘链路状态。
// 使用 TDesign React 组件（Card / Table / Tag / Button / Dialog）。
import React, { useState, useEffect, useMemo, useRef } from 'react'
import { Card, Table, Tag, Button } from 'tdesign-react'
import * as api from '../api/index.js'
import { on } from '../sseBus.js'
import { createStaleGuard } from '../utils/staleGuard.js' // §M-10 轮询后到丢弃
import { useLoadLedger } from '../utils/loadLedger.js' // §F-14 读取失败按腿记账
import LoadFailBanner from '../components/LoadFailBanner.jsx' // §F-14 统一失败红条
import LogModal from '../components/LogModal.jsx'
import Disclaimer from '../components/Disclaimer.jsx'
import IcpFooter from '../components/IcpFooter'
import SentimentCard from '../components/SentimentCard.jsx'
import { PriceCell, PctCell } from '../components/priceFormat.jsx' // §C7 行情来源契约（live/trigger/cost/none）
import ExternalBrainTag from '../components/ExternalBrainTag.jsx' // §EXT-BRAIN-1104 外脑档位（还有没有手）
import CarrierUpdatePanel from '../components/CarrierUpdatePanel.jsx' // §CARRIER-UPDATE 载体期望版/回执/人工触发
import CarrierShadowPanel from '../components/CarrierShadowPanel.jsx'
import CarrierFleetPanel from '../components/CarrierFleetPanel.jsx' // §CARRIER-SHADOW 移植规则与引擎的按日对照（纯读数）
import ProtectiveDiagPanel from '../components/ProtectiveDiagPanel.jsx' // §PROTECTIVE-DIAG-UPLINK 保护诊断只读看板
import FlowFactorCard from '../components/FlowFactorCard.jsx' // §FLOW-QUADRANT 云端净流入 + 量能读数（纯读数）
import AbstainCodesCard from '../components/AbstainCodesCard.jsx' // §OPS-MATURITY ⑥ 当日弃权原因分布（纯读数）
import { canLiveTrading, canStrictAny, FUNDS_READ_PERMS } from '../utils/perm.js'

// 根据 IPO/上市日期计算倒计时或上市状态
function ipoCountdown(c) {
  const ds = c.listing_date || c.ipo_date
  if (!ds) return c.list_status === 'L' ? '已上市' : '即将上市'
  const t = new Date(+ds.slice(0, 4), +ds.slice(4, 6) - 1, +ds.slice(6, 8))
  const diff = Math.ceil((t - Date.now()) / 86400000)
  if (diff > 0) return `${diff}天后`
  if (diff === 0) return '📌今天'
  return `${-diff}天前`
}

// 将时间戳或 ISO 字符串统一格式化为 MM-DD HH:mm
function fmtNewsTime(dt) {
  // 空值直接返回空字符串
  if (dt === null || dt === undefined || dt === '') return ''
  const s = String(dt)
  // 纯数字视为 Unix 时间戳（秒），转换为 Date 对象
  if (/^\d+$/.test(s)) {
    const t = new Date(Number(s) * 1000)
    if (!isNaN(t.getTime())) {
      const mm = String(t.getMonth() + 1).padStart(2, '0')
      const dd = String(t.getDate()).padStart(2, '0')
      const hh = String(t.getHours()).padStart(2, '0')
      const mi = String(t.getMinutes()).padStart(2, '0')
      return `${mm}-${dd} ${hh}:${mi}`
    }
    return ''
  }
  // ISO 字符串截取 MM-DD HH:mm 部分
  return s.length >= 16 ? s.slice(5, 16) : s
}

// 格式化盈亏比，处理 Infinity、0 与空值
function fmtProfitFactor(pf) {
  if (pf === null || pf === undefined) return '--'
  if (pf === Infinity) return '∞'
  if (pf === 0) return '--'
  return pf.toFixed(2)
}

// 涨跌百分比配色（红涨绿跌）
function chgColor(v) {
  return (v || 0) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

/**
 * 仪表盘页面组件
 * 聚合展示策略信号、热门个股、宏观日历、IPO、热门板块、数据源与引擎健康等。
 * @returns {JSX.Element}
 */
// newsMark §M3（2026-09-22）新闻源健康点渲染：后端已改真实探测结构体
// （{status: ok|down|unknown, ...}，键名 cailanshe 修正拼写）。三态口径——
// ok=●（绿点）、down=○（确证失败）、unknown=–（从未探测，绝不伪装成健康）。
// （Tri-state glyph for M3's real probe payload: ok ● / down ○ / unknown –.）
const newsMark = (entry) =>
  entry?.status === 'ok' ? '●' : entry?.status === 'unknown' || !entry ? '–' : '○'

// §M-9（2026-09-22 修复批）数据源/引擎健康点统一三态（参照同文件 newsMark 样板）：
// true|'ok' → ●（确证健康）；false|down → ○（确证失败）；字段缺失/健康接口没拉到 → –（unknown）。
// 旧实现 `x ? '●' : '○'` 把「从未拉到/接口挂了」画成 ○，与真实故障同形（永远灰点的根因之一）。
// English: §M-9 — tri-state health glyph; a missing/never-fetched entry renders '–' (unknown),
// never a fake '○' that masquerades as a confirmed failure.
const healthMark = (v) => {
  if (v === undefined || v === null) return '–'
  if (typeof v === 'object') return v.status === 'ok' ? '●' : v.status === 'down' ? '○' : '–'
  return v ? '●' : '○'
}

// §UI-CLEAN：marketEnv 由 App 顶层的 score 事件源下发（与 MarketStatusBar 同源），
// 首页 Hero 的「建议仓位/相位/风险档」直接读它，不新开接口；直接 render 的用例走空对象兜底。
export default function Dashboard({ marketEnv = {} }) {
  // 策略信号列表（来自后端扫描结果）
  const [signals, setSignals] = useState([])
  // 引擎/扫描整体状态（含 uptime、scan_stats 等）
  const [status, setStatus] = useState({})
  // 2026-11-25：首页量能卡要显示「已占用动态仓位」；与资金卡同接口、同 10s 节奏。
  const [fundFrame, setFundFrame] = useState(null)
  // §OBSERVABILITY：管理员可见的 LLM 当日用量 + 前端错误聚合（/api/usage）。
  const [usage, setUsage] = useState(null)
  // 最新资讯与宏观日历事件
  const [newsItems, setNewsItems] = useState([])
  // 热门板块列表
  const [hotSectors, setHotSectors] = useState([])
  // 热门个股实时快照
  const [snapshotStocks, setSnapshotStocks] = useState([])
  // 快照拉取时刻（仅用于展示）
  const [snapshotTime, setSnapshotTime] = useState('')
  // IPO / 上市日历
  const [ipoCalendar, setIpoCalendar] = useState([])
  // 日志弹窗显隐
  const [showLog, setShowLog] = useState(false)
  // §UI-CLEAN 系统状态折叠：摘要行（实盘链路）常驻，其余运维读数默认收起
  const [sysOpen, setSysOpen] = useState(false)
  // 各行情数据源健康状态（东财/新浪/腾讯/同花顺）
  const [dataSourceHealth, setDataSourceHealth] = useState({})
  // §SHORT-4 做空统计卡（决策⑤）：short_enabled 关闭时不渲染任何做空内容
  const [shortEnabled, setShortEnabled] = useState(false)
  // 各新闻数据源健康状态（财联社/同花顺/新浪）
  const [newsSourceHealth, setNewsSourceHealth] = useState({})
  // 流程引擎各模块健康状态
  const [engineHealth, setEngineHealth] = useState({})
  // 按战法统计的胜率/盈亏比等归因数据
  const [strategyStats, setStrategyStats] = useState({})
  // 实盘/QMT 链路状态
  const [qmtState, setQmtState] = useState(null)
  // §GOLD-READOUT：首页黄金判断条（沪金/伦敦金看多还是看空），60s 轮询只读快照。
  const [goldReadout, setGoldReadout] = useState(null)
  const [goldReadoutErr, setGoldReadoutErr] = useState('')
  // §F-14：读取失败按腿记账——失败不再被 allSettled 静默吞成“空态”
  const { fails: loadFails, mark: markLoadFail, clear: clearLoadFail } = useLoadLedger()

  // 主数据刷新定时器（§F5 每 10s 兜底轮询，实时性靠 SSE）
  const timer = useRef(null)
  // QMT 状态刷新定时器（每 15s 轮询）
  const qmtTimer = useRef(null)
  // SSE 订阅取消函数
  const sseUnsub = useRef(null)
  // 页面可见性变化处理函数引用
  const visibilityHandler = useRef(null)

  // §M-10（2026-09-22 PM 批清扫）轮询请求代号守卫：10s 主轮询/15s QMT 轮询与 SSE 触发
  // 可交错，旧请求的迟到响应必须整包丢弃，不得覆盖更新一轮已写入的数据（数据倒挂）。
  const loadGuard = useRef(null)
  if (!loadGuard.current) loadGuard.current = createStaleGuard()
  const qmtGuard = useRef(null)
  if (!qmtGuard.current) qmtGuard.current = createStaleGuard()

  // 从引擎状态中提取扫描统计（监控个股数/板块数等），供指标卡与系统卡展示
  const scanStats = useMemo(() => status.scan_stats || {}, [status])

  // §UI-CLEAN Hero 读数：资金帧与 App 下发的市场相位，缺数一律画「—」不猜 0
  const liveFunds = fundFrame && fundFrame.live && fundFrame.live.funds ? fundFrame.live.funds : null
  // numOrNull：缺数/非法数一律回落 null，绝不折成 0——这是本仓资金卡一贯的缺数纪律
  const numOrNull = (v) => {
    if (v === null || v === undefined || v === '') return null
    const n = Number(v)
    return Number.isFinite(n) ? n : null
  }
  // moneyText：Hero 资金读数统一人民币整数展示；null 画「—」而不是 ¥0
  const moneyText = (v) => v === null ? '—' : '¥' + v.toLocaleString('zh-CN', { maximumFractionDigits: 0 })
  const mvNum = numOrNull(liveFunds && liveFunds.market_value)
  const cashNum = numOrNull(liveFunds && liveFunds.cash)
  const totalNum = numOrNull(liveFunds && liveFunds.total_asset)
  const usedPct = mvNum !== null && totalNum !== null && totalNum > 0 ? (mvNum / totalNum) * 100 : null
  const capPct = numOrNull(marketEnv.maxPosPct)

  // 统计强信号（strong）信号数量
  const strongCount = useMemo(() => signals.filter((s) => s.remind_level === 'strong').length, [signals])
  // 统计观察中（observe）信号数量
  const observeCount = useMemo(() => signals.filter((s) => s.remind_level === 'observe').length, [signals])
  // 统计静默（mute）信号数量
  const muteCount = useMemo(() => signals.filter((s) => s.remind_level === 'mute').length, [signals])
  // §SHORT-4 做空信号统计：sell=持仓走弱自动卖出 / watch(规避)=非持仓提示
  const bearCount = useMemo(() => (shortEnabled ? signals.filter((s) => s.direction === '做空').length : 0), [signals, shortEnabled])
  const bearSellCount = useMemo(() => (shortEnabled ? signals.filter((s) => s.direction === '做空' && s.action === 'sell').length : 0), [signals, shortEnabled])

  // 过滤出宏观日历与政策反制类资讯事件
  const calendarEvents = useMemo(
    () => newsItems.filter((n) => n.source === '宏观日历' || n.source === '政策反制'),
    [newsItems]
  )

  // 将按战法归因的统计对象扁平化为表格行数组
  const strategyRows = useMemo(
    () => Object.entries(strategyStats || {}).map(([name, s]) => ({ name, ...s })),
    [strategyStats]
  )

  // 拼接实盘/QMT 链路状态摘要文本（探测正常/模式/是否熔断）
  const qmtLine = useMemo(() => {
    const s = qmtState
    if (!s || !s.enabled) return ''
    const parts = []
    parts.push(s.last_probe_ok ? '●' : '○')
    parts.push(s.mode === 'auto' ? '自动' : '手动')
    parts.push(s.tripped ? '⚠熔断' + (s.trip_reason ? ':' + s.trip_reason : '') : '正常')
    // §MULTI-ACCT-B 批5：远端执行腿可达性分形文案。2 与 3 各有各的下一句话（一个去查链路，
    // 一个已经撤了钥匙但没打到那台机器），折成"腿异常"一句就是让人盲操作；
    // 0（这台机器没有远端腿）**不加任何词**——运营单机看到的那行字必须与今天一致。
    if (s.friend_leg_state === 2) parts.push('⚠远端腿不可达：查那台机器是否开机、QMT 与网关是否在、overlay 是否通')
    else if (s.friend_leg_state === 3) parts.push('⚠远端腿撤销未触达：当日已不再推新单，需人工停腿并清空待发指令')
    else if (s.friend_leg_state === 1) parts.push('远端腿正常')
    return parts.join(' ')
  }, [qmtState])

  // 加载实盘/QMT 状态（接口异常不阻断整页）
  // §M-10：15s 轮询与可见性恢复触发可交错，旧响应后到不得覆盖新快照。
  // §0929GATE-403：GET /api/qmt/state 在 adminMiddleware 下（server.go:776），成员账号
  // 每 60s 兜底轮询 + 可见性恢复都会固定吃一条 403（catch 吞掉后什么也不显示）。
  // 判据只写在这一个入口——四个调用点（挂载/定时器/恢复/定时器重建）全走它，
  // 不在定时器里各写一份，避免"有时拉有时不拉"的哑故障形态。
  // English: §0929GATE-403 — members no longer dial the admin-only QMT state endpoint;
  // the local role cache only decides whether to send, the backend remains the sole authority.
  async function loadQMT() {
    // §MULTI-ACCT-B 批5：判据换成 canLiveTrading()（trading_admin 或 quant_trade）——
    // GET /api/qmt/state 按请求者取账号自己的控制器，成员凭新位读到的就是自己那一本，
    // 早退语义（§0929GATE-403 不空打 403）一条没变。
    if (!canLiveTrading()) return
    const token = qmtGuard.current.begin()
    try {
      const st = await api.fetchQMTState()
      if (qmtGuard.current.isStale(token)) return
      // §N-1（2026-09-22 傍晚批）此前误写成 setQMTState（声明是 :111 的 setQmtState），
      // ReferenceError 被下面的空 catch 吞掉 → qmtState 恒 null → 「实盘链路」指示永不渲染，
      // 且 15s 轮询每 tick 静默抛一次。改名归位 + catch 不再声明未使用的形参。
      setQmtState(st)
    } catch { /* 接口异常不影响整页 */ }
  }

  // §M-9（2026-09-22 修复批）三个健康端点独立拉取函数：随 load() 进入 10s 轮询。
  // 旧实现仅挂载拉一次且 catch(()=>{}) 吞错——首次失败后 :383/:387 的健康点永远停在
  // 「○（伪故障）」，成功过之后也再不更新（永远展示陈旧快照）。失败时保留上次值，
  // 从未成功则由 healthMark 以 '–'（unknown）如实展示，不伪装成 ● 或 ○。
  // English: §M-9 — health probes now ride the 10s poll; a failed fetch keeps the last snapshot
  // and a never-fetched one shows the '–' unknown glyph instead of a fake state.
  async function loadHealth() {
    const names = ['数据源健康', '资讯源健康', '引擎健康']
    const [dsRes, nsRes, ehRes] = await Promise.allSettled([
      api.fetchDataSourceHealth(), api.fetchNewsSourceHealth(), api.fetchEngineHealth(),
    ])
    // §F-14：成功销案、失败点名；不再让三个健康腿的失败静默停在旧读数
    const results = [dsRes, nsRes, ehRes]
    results.forEach((r, i) => {
      if (r.status === 'fulfilled') clearLoadFail(names[i])
      else markLoadFail(names[i], r.reason && (r.reason.message || String(r.reason)))
    })
    if (dsRes.status === 'fulfilled' && dsRes.value) setDataSourceHealth(dsRes.value)
    if (nsRes.status === 'fulfilled' && nsRes.value) setNewsSourceHealth(nsRes.value)
    if (ehRes.status === 'fulfilled' && ehRes.value) setEngineHealth((ehRes.value.engine) || ehRes.value || {})
  }

  // §OBSERVABILITY：用量看板仅管理员可读（/api/usage 是 admin 端点）；失败不阻断主看板。
  async function loadUsage() {
    if (!api.isAdmin || !api.isAdmin()) return
    try {
      const u = await api.fetchUsage()
      if (u) setUsage(u)
    } catch (_) {
      // §P2-J 可吞：用量看板是辅助信息，失败不影响行情/信号主链路（主看板另有健康三态与失败红条）。
    }
  }

  // 并行加载仪表盘所需的信号、状态、新闻、板块、快照、IPO 与战法统计
  // §M-10：本轮代号先取后发——allSettled 返回时若已有更新的轮次在途/完成，整包丢弃。
  async function load() {
    const token = loadGuard.current.begin()
    // §M-9 健康端点并入主轮询（10s）；独立 allSettled，不阻断主数据
    loadHealth()
    loadUsage()
    const [sigRes, stRes, newsRes, secRes, snapRes, ipoRes, dashRes] = await Promise.allSettled([
      api.fetchSignals(), api.fetchStatus(), api.fetchNews(true), api.fetchSectorHot(),
      api.fetchHotSnapshot(), api.fetchIPOCalendar(), api.fetchDashboard(),
    ])
    if (loadGuard.current.isStale(token)) return // 后到的旧轮次响应：不得覆盖新数据
    // §F-14：七条腿逐条销案/点名——失败不许再被 allSettled 静默吞成空态
    const legNames = ['信号', '状态', '资讯', '板块', '快照', 'IPO', '战法统计']
    ;[sigRes, stRes, newsRes, secRes, snapRes, ipoRes, dashRes].forEach((r, i) => {
      if (r.status === 'fulfilled') clearLoadFail(legNames[i])
      else markLoadFail(legNames[i], r.reason && (r.reason.message || String(r.reason)))
    })
    // 逐项处理各接口返回结果，任一失败不阻断其他数据展示
    if (sigRes.status === 'fulfilled' && Array.isArray(sigRes.value)) setSignals(sigRes.value)
    if (stRes.status === 'fulfilled' && stRes.value) setStatus(stRes.value)
    if (newsRes.status === 'fulfilled' && Array.isArray(newsRes.value)) setNewsItems(newsRes.value)
    if (secRes.status === 'fulfilled' && Array.isArray(secRes.value)) setHotSectors(secRes.value)
    // 快照数据需同时更新股票列表与快照时间
    if (snapRes.status === 'fulfilled' && Array.isArray(snapRes.value) && snapRes.value.length) {
      setSnapshotStocks(snapRes.value)
      setSnapshotTime(new Date().toLocaleTimeString())
    }
    if (ipoRes.status === 'fulfilled' && Array.isArray(ipoRes.value)) setIpoCalendar(ipoRes.value)
    // 战法归因统计从仪表盘接口的 report_stats 中提取
    if (dashRes.status === 'fulfilled' && dashRes.value && dashRes.value.report_stats) {
      setStrategyStats(dashRes.value.report_stats.by_strategy || {})
    }
    // §SHORT-4 仪表盘接口自带 short_enabled，直接取用（失败保持 false=隐藏做空内容）
    if (dashRes.status === 'fulfilled' && dashRes.value) {
      setShortEnabled(!!dashRes.value.short_enabled)
    }
  }

  // SSE 推送到达时刷新仪表盘数据
  function handleSSE() {
    load()
  }

  // 2026-11-25：首页量能卡新增「已占用动态仓位」。读面权限与资金卡严格一致；
  // 测试里的 api mock 可能没有这个方法，缺方法就静默不画，不让纯展示卡变成报错源。
  useEffect(() => {
    if (typeof api.fetchFundsToday !== 'function' || !canStrictAny(FUNDS_READ_PERMS)) return undefined
    let alive = true
    // 资金帧只读拉取：卸载后不再回写状态，403 不记失败（无权限是常态，不是故障）。
    const loadFunds = async () => {
      try {
        const res = await api.fetchFundsToday()
        if (alive) { setFundFrame(res); clearLoadFail('funds_today') }
      } catch (e) {
        if (alive && !(api.isForbidden && api.isForbidden(e))) {
          markLoadFail('funds_today', e && e.message ? e.message : '资金帧读取失败')
        }
      }
    }
    loadFunds()
    // §0926E2E-17A：Dashboard 不设亚 60s 轮询，与主轮询同频。
    const fundsTimer = setInterval(loadFunds, 60000)
    return () => { alive = false; clearInterval(fundsTimer) }
  }, [])

  // §GOLD-READOUT：黄金判断条独立 60s 轮询；判断由后端 goldsignal 在 RunOnce 内装配。
  // 与全站轮询卫生同档（§0926E2E-17A：本页禁止亚 60s 轮询字面量，2C 机器上 30s 会叠加无谓外呼）。
  // 测试里的 api mock 可能没有这个方法，缺方法就直接不画，纯展示条不变成报错源。
  useEffect(() => {
    if (typeof api.fetchGoldReadout !== 'function') return undefined
    let alive = true
    // 黄金判断条拉取：后端没装配或读取失败时只留空态，不让展示条把整页打挂。
    const loadGold = async () => {
      try {
        const res = await api.fetchGoldReadout()
        if (alive) { setGoldReadout(res || null); setGoldReadoutErr('') }
      } catch (e) {
        if (alive) setGoldReadoutErr((e && e.message) || '黄金判断读取失败')
      }
    }
    loadGold()
    const goldTimer = setInterval(loadGold, 60000)
    return () => { alive = false; clearInterval(goldTimer) }
  }, [])

  // 页面挂载：加载数据、启动定时刷新、订阅 SSE、监听可见性变化；卸载时清理
  useEffect(() => {
    load()
    // 主数据兜底轮询（实时靠 SSE 事件）
    // §0926E2E-17A：10s 高频兜底对齐 §F5 的 60s 统一口径——本页实时性由 scan/message/score
    // 三类 SSE 事件驱动（下方订阅），轮询只是事件缺位时的安全网，10s 属历史遗留非需求。
    timer.current = setInterval(load, 60000)
    loadQMT()
    // QMT 链路状态兜底轮询：§0926E2E-17A 同口径由 15s 对齐 60s
    // （委托/熔断级实时变化另由 Quant 页的 qmt_report/qmt_halt SSE 通道承担）。
    qmtTimer.current = setInterval(loadQMT, 60000)
    api.connectSSE()
    sseUnsub.current = on(['scan', 'message', 'score'], handleSSE) // §UAT-D2 原订阅的 'tick' 后端从未广播（死订阅），移除
    visibilityHandler.current = () => {
      if (document.hidden) {
        if (timer.current) { clearInterval(timer.current); timer.current = null }
        if (qmtTimer.current) { clearInterval(qmtTimer.current); qmtTimer.current = null }
      } else {
        if (!timer.current) {
          load()
          // 恢复页面后重启主数据兜底轮询（§0926E2E-17A：60s，与挂载腿同值）
          timer.current = setInterval(load, 60000)
        }
        if (!qmtTimer.current) {
          loadQMT()
          // 恢复页面后重启 QMT 兜底轮询（§0926E2E-17A：60s）
          qmtTimer.current = setInterval(loadQMT, 60000)
        }
      }
    }
    document.addEventListener('visibilitychange', visibilityHandler.current)
    // §M-9（2026-09-22 修复批）三个健康端点不再单独"挂载拉一次 + catch 吞"：
    // 已并入 load()→loadHealth()，随挂载/兜底轮询（§0926E2E-17A 起为 60s）/SSE/可见性恢复统一刷新。
    return () => {
      if (timer.current) clearInterval(timer.current)
      if (qmtTimer.current) clearInterval(qmtTimer.current)
      if (visibilityHandler.current) document.removeEventListener('visibilitychange', visibilityHandler.current)
      if (sseUnsub.current) sseUnsub.current()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // 热点个股表格列定义：代码、名称、板块（含原因 title 悬浮）、现价、涨跌幅。
  // §C7：价格/涨跌按后端来源字段渲染，缺行情时显示 —（触发价）而不是 ¥0.00 / 0.00%。
  const hasLiveHot = snapshotStocks.some((r) => r && r.price_kind === 'live')
  const stockColumns = [
    { colKey: 'code', title: '代码', width: 90 },
    { colKey: 'name', title: '名称', width: 100 },
    { colKey: 'sector', title: '板块', ellipsis: true, cell: ({ row }) => <span title={row.sector_reason || ''}>{row.sector || '—'}</span> },
    { colKey: 'price', title: '现价', width: 130, cell: ({ row }) => <PriceCell value={row.price} kind={row.price_kind} triggerPrice={row.price} /> },
    { colKey: 'change_pct', title: '涨跌', width: 100, cell: ({ row }) => <PctCell value={row.change_pct} ok={row.change_ok} /> },
  ]

  // 按战法归因表格列定义：战法、样本数、已平仓、胜率、平均盈亏、盈亏比、持仓中
  const strategyColumns = [
    { colKey: 'strategy', title: '战法', width: 140, cell: ({ row }) => row.strategy || row.name },
    { colKey: 'total', title: '样本', width: 70 },
    { colKey: 'closed', title: '已平仓', width: 80 },
    { colKey: 'win_rate', title: '胜率', width: 80, cell: ({ row }) => (
      <span style={{ color: (row.win_rate || 0) >= 50 ? 'var(--app-up)' : 'var(--app-down)' }}>{(row.win_rate || 0).toFixed(1)}%</span>
    ) },
    { colKey: 'avg_win_pct', title: '平均盈', width: 80, cell: ({ row }) => <span style={{ color: 'var(--app-up)' }}>{(row.avg_win_pct || 0).toFixed(1)}%</span> },
    { colKey: 'avg_loss_pct', title: '平均亏', width: 80, cell: ({ row }) => <span style={{ color: 'var(--app-down)' }}>{(row.avg_loss_pct || 0).toFixed(1)}%</span> },
    { colKey: 'profit_factor', title: '盈亏比', width: 80, cell: ({ row }) => fmtProfitFactor(row.profit_factor) },
    { colKey: 'holding', title: '持仓中', width: 70 },
  ]

  // 渲染单条资讯卡片：时间、标题、利好/利空标签、影响等级、关联板块与个股
  function renderNewsItem(n, i) {
    // 资讯标题行：时间 + 标题
    const titleRow = (
      <div style={{ display: 'flex', gap: 8, fontSize: 13 }}>
        <span className="muted">{fmtNewsTime(n.datetime)}</span>
        <span>{n.title}</span>
      </div>
    )
    // 利好/利空标签
    const directionTag = n.direction && <Tag theme={n.direction === '利好' ? 'success' : n.direction === '利空' ? 'danger' : 'default'} size="small">{n.direction}</Tag>
    // 影响等级标签
    const impactTag = n.impact_level && <Tag size="small" variant="light">{n.impact_level}影响</Tag>
    // 关联板块标签列表
    const sectorTags = n.sectors?.length && n.sectors.map((sec) => <Tag key={sec} size="small" theme="primary" variant="light">{sec}</Tag>)
    // 关联个股标签列表
    const stockTags = n.stocks?.length && n.stocks.map((stk) => <Tag key={stk} size="small" theme="warning" variant="light">{stk}</Tag>)
    // 资讯标签行：利好/利空、影响等级、关联板块、关联个股
    const tagRow = (
      <div style={{ display: 'flex', gap: 6, marginTop: 4, flexWrap: 'wrap' }}>
        {directionTag}
        {impactTag}
        {sectorTags}
        {stockTags}
      </div>
    )
    // 卡片主体：标题行 + 标签行
    const cardBody = (
      <div key={'n' + i} style={{ padding: '6px 0', borderBottom: '1px solid #e7e7e7' }}>
        {titleRow}
        {tagRow}
      </div>
    )
    return cardBody
  }

  /* 仪表盘页面主渲染：指标卡 → 热门个股与资讯双栏 → 战法胜率表 → 系统状态 */
  return (
    <div className="page">
      {/* §F-14：读取失败红条（点名哪条腿；下方区块仍是上一轮读数）。日志按钮已收进 Hero 头部 */}
      <LoadFailBanner fails={loadFails} page="Dashboard" />

      {/* §F-23/D5：管理员可见的实盘通道状态——进程活着但通道断时，此屏与盘后屏必须字节可辨 */}
      {qmtState && qmtState.enabled && qmtState.last_probe_ok === false && (
        <div data-testid="live-unavailable-banner" style={{ marginBottom: 12, padding: '8px 12px', borderRadius: 6, background: 'var(--app-danger-bg, #fdecee)', border: '1px solid var(--app-warn-border)', color: 'var(--app-warn-text)', fontSize: 13 }}>
          ⚠ 实盘通道不可用：网关进程可能存活但券商交易通道未连接，实盘下单已暂停。请检查券商终端登录后重试。
        </div>
      )}

      {/* §UI-CLEAN 今日焦点 Hero：一屏唯一视觉焦点；数据全部复用已有 state，不新增接口 */}
      <div className="focus-hero">
        <div className="focus-head">
          <div>
            <span className="focus-title">今日焦点</span>
            <span className="focus-phase">{marketEnv.emotion || '等待相位'}</span>
          </div>
          <div className="focus-actions">
            <span className="focus-date">{new Date().toLocaleDateString('zh-CN', { month: '2-digit', day: '2-digit', weekday: 'short' })}</span>
            <Button theme="default" variant="outline" size="small" onClick={() => setShowLog(true)}>📋 日志</Button>
          </div>
        </div>
        <div className="focus-grid">
          <div className="focus-kpi">
            <div className="focus-kpi-label"><i style={{ background: 'var(--app-up)' }} />强信号</div>
            <div className="focus-kpi-value" style={{ color: 'var(--app-up)' }}>{strongCount}</div>
            <div className="focus-kpi-sub">观察中 {observeCount} · 静默 {muteCount}</div>
          </div>
          <div className="focus-kpi">
            <div className="focus-kpi-label"><i style={{ background: 'var(--td-warning-color)' }} />持仓市值</div>
            <div className="focus-kpi-value" style={{ color: 'var(--app-text)' }}>{moneyText(mvNum)}</div>
            <div className="focus-kpi-sub">仓位 {usedPct === null ? '—' : usedPct.toFixed(1) + '%'}</div>
          </div>
          <div className="focus-kpi">
            <div className="focus-kpi-label"><i style={{ background: 'var(--app-muted)' }} />可用资金</div>
            <div className="focus-kpi-value" style={{ color: 'var(--app-text)' }}>{moneyText(cashNum)}</div>
            <div className="focus-kpi-sub">总资产 {moneyText(totalNum)}</div>
          </div>
          <div className="focus-kpi">
            <div className="focus-kpi-label"><i style={{ background: 'var(--td-brand-color)' }} />建议仓位</div>
            <div className="focus-kpi-value" style={{ color: 'var(--td-brand-color)' }}>
              {capPct === null || capPct <= 0 ? '—' : '≤ ' + Math.round(capPct * 100) + '%'}
            </div>
            <div className="focus-kpi-sub">{marketEnv.emotion || '相位待更新'} · {marketEnv.riskTier ? '风险档 ' + marketEnv.riskTier : '风险档待更新'}</div>
          </div>
        </div>
        <div className="focus-foot">
          <span>监控 {scanStats.total_stocks || snapshotStocks.length || 0}</span>
          {shortEnabled && <span>做空信号 {bearCount} · 自动卖出 {bearSellCount}</span>}
          <span>行情源 {status.quote_source || '未就绪'}</span>
          <span>{snapshotTime ? '快照 ' + snapshotTime : '快照等待中'}</span>
        </div>
      </div>

      {/* §Dashboard 情绪面板 A：当前相位徽章 + 30 日色带 + 涨停/连板/建议仓位三指标 */}
      <SentimentCard />

      {/* §FLOW-QUADRANT（2026-11-20）：市场级净流入与量能读数。
          数据来自 GET /api/status 的 flow 键（不新开路由，Dashboard 本就每 60s 拉一次）。
          缺数由组件自己显示「弃权」——这里不兜底、不补 0，避免把未读数画成中性。 */}
      <div style={{ marginBottom: 16 }}>
        <FlowFactorCard flow={status.flow} funds={fundFrame && fundFrame.live && fundFrame.live.funds} />
      </div>

      {/* §OPS-MATURITY ⑥（2026-12-11）：当日弃权原因分布。
          与上面的 FlowFactorCard 相邻：两者都是「缺数要说清楚」的读数，但口径不同——
          资金流卡说的是市场级读数此刻有没有值，这张卡说的是全天有多少次决策因缺维度被封顶半仓。
          数据来自同一个 GET /api/status 的 abstain 键，不新开路由。 */}
      <div style={{ marginBottom: 16 }}>
        <AbstainCodesCard abstain={status.abstain} />
      </div>

      {/* 左栏热门个股 + 右栏资讯动态，双栏并列展示（窄屏单列，§F-20） */}
      <div className="dash-two-col">
        {/* 热门个股实时快照表格（带 LIVE 标签），无数据时显示等待提示 */}
        <Card title={<span>🔥 热门个股 {hasLiveHot
          ? <Tag theme="warning" size="small">LIVE</Tag>
          : <Tag theme="default" size="small">触发价/等待行情</Tag>}</span>}>
          {snapshotStocks.length ? (
            <div data-testid="hot-snapshot-table">
              <Table data={snapshotStocks} columns={stockColumns} rowKey="code" size="small" pagination={false} fixedHeader maxHeight={320} />
            </div>
          ) : (
            <div className="muted" style={{ padding: 24, textAlign: 'center' }}>
              {loadFails['快照'] ? '热门个股读取失败（见上方红条）' : '等待行情数据...'}
            </div>
          )}
          <div className="muted" style={{ marginTop: 8 }}>{snapshotTime}</div>
        </Card>

        {/* 最新动态面板：宏观日历、IPO日历、热门板块、资讯四块分区展示 */}
        <Card title="最新动态">
          {/* 宏观日历标题与黄金判断同一行：右侧给沪金/伦敦金当前看多/看空，窄屏自动换行。 */}
          <div style={{ display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap', margin: '8px 0 4px' }}>
            <span style={{ fontWeight: 600, fontSize: 13 }}>📅 宏观日历</span>
            <GoldBiasInline readout={goldReadout} error={goldReadoutErr} />
          </div>
          {calendarEvents.length ? calendarEvents.map((c, i) => (
            <div key={'c' + i} style={{ display: 'flex', gap: 10, padding: '4px 0', fontSize: 13 }}>
              <span className="muted">{c.datetime ? c.datetime.slice(5, 10) : ''}</span>
              <span>{c.title}</span>
            </div>
          )) : <div className="muted">暂无日历事件</div>}

          <Divider />

          <SectionLabel>📋 IPO日历</SectionLabel>
          {ipoCalendar.length ? ipoCalendar.map((c, i) => (
            <div key={'ipo' + i} style={{ display: 'flex', gap: 8, padding: '4px 0', fontSize: 13, alignItems: 'center' }}>
              <span className="muted">{c.listing_date ? c.listing_date.slice(5, 10) : (c.ipo_date ? c.ipo_date.slice(5, 10) : '')}</span>
              <span>{c.name}（{c.code}）</span>
              {c.issue_price && <span>¥{c.issue_price.toFixed(2)}</span>}
              <Tag size="small" theme={c.list_status === 'L' ? 'success' : 'default'} style={{ marginLeft: 'auto' }}>{ipoCountdown(c)}</Tag>
            </div>
          )) : <div className="muted">暂无IPO日历</div>}

          <Divider />

          {hotSectors.length > 0 && <SectionLabel>🔥 热门板块</SectionLabel>}
          {hotSectors.length > 0 && hotSectors.slice(0, 5).map((s, i) => (
            <div key={'s' + i} style={{ display: 'flex', gap: 10, padding: '4px 0', fontSize: 13, alignItems: 'center' }}>
              <span style={{ color: chgColor(s.change_pct), width: 64 }}>{(s.change_pct || 0) > 0 ? '+' : ''}{(s.change_pct || 0).toFixed(1)}%</span>
              <span>{s.name}</span>
              <span className="muted" style={{ marginLeft: 'auto' }}>净流入 {s.net_inflow ? (s.net_inflow / 1e8).toFixed(1) + '亿' : '—'}</span>
            </div>
          ))}

          <Divider />

          {/* 资讯列表：按时间倒序展示最新 15 条，含利好/利空/影响等级/关联板块标签 */}
          {newsItems.length > 0 && <SectionLabel>📰 资讯</SectionLabel>}
          {newsItems.slice(0, 15).map(renderNewsItem)}
          {/* 无数据时的空状态占位 */}
          {!newsItems.length && !hotSectors.length && !calendarEvents.length && (
            <div className="muted" style={{ padding: 16, textAlign: 'center' }}>等待数据...</div>
          )}
        </Card>
      </div>

      {/* 按战法胜率归因表格：展示各战法样本数、胜率、盈亏比等指标 */}
      {strategyRows.length > 0 && (
        <Card title="按战法胜率" style={{ marginBottom: 16 }}>
          <Table data={strategyRows} columns={strategyColumns} rowKey="name" size="small" pagination={false} />
        </Card>
      )}

      {/* 系统状态面板：qmtLine 摘要常驻（e2e 可见性契约），其余运维读数默认折叠 */}
      <Card title={
        <button type="button" className="system-toggle" aria-expanded={sysOpen} onClick={() => setSysOpen((v) => !v)}>
          系统状态<span className="system-hint">{sysOpen ? '点击收起' : '点击展开'}</span>
        </button>
      }>
        {qmtLine && <div className="system-summary"><span>实盘链路：{qmtLine}</span></div>}
        <div className={'system-body' + (sysOpen ? ' open' : '')}>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 6, fontSize: 13 }}>
          <span>运行 {status.uptime || '—'}</span>
          {/* §M-9（2026-09-22 修复批）健康点走 healthMark 三态：●=确证健康 / ○=确证故障 / –=未取到（unknown），
              旧的 `x ? '●' : '○'` 二态会把「接口没拉到」画成故障点、把「故障」与「无数据」混为一谈 */}
          <span>数据源：东财{healthMark(dataSourceHealth.eastmoney)} 新浪{healthMark(dataSourceHealth.sina)} 腾讯{healthMark(dataSourceHealth.tencent)} 同花顺{healthMark(dataSourceHealth.ths)}</span>
          {/* §DATA-RELIABILITY（2026-10-26）：把 /api/status 已有的 quote_source/quote_age_sec 上屏——
              东财熔断降级后用户至少能看到"现在用的是哪个源、数据多旧"，而不是只看到价格继续显示。
              仅交易时段对 >60s 的数据龄打「可能过期」，盘后不误报。 */}
          {(() => {
            const rawAge = status.quote_age_sec
            // 空值/null/非数一律归到"未知"而不是 0 秒，避免把没取到的行情年龄画成"刚刚更新"。
            const age = (rawAge === null || rawAge === undefined || rawAge === '') ? null : Number(rawAge)
            const hasAge = Number.isFinite(age)
            const stale = !!status.in_trade_time && hasAge && age > 60
            return (
              <span>
                行情源：{status.quote_source || '未就绪（盘外/降级）'}
                {hasAge ? ` · ${age}s 前` : ''}
                {stale ? <Tag theme="warning" size="small" style={{ marginLeft: 6 }}>数据可能过期</Tag> : null}
                {/* §SUBSCRIPTION-A（2026-11-01）券商行情通道状态上屏。
                    三个值必须互不相同：没开（字段为 null，整段不渲染）/ 被鉴权拒（auth_failed＝去补凭证）/
                    降级（degraded:J1|J2|J3＝去查网关与读数）。旧形状只有一条 60s 节流日志，
                    "开着但每轮 401"和"根本没开"在页面上看不出区别——那正是静默无效。
                    观察模式额外报「本可接管」：开不开主源由这个读数决定，不靠人盯日志。 */}
                {(() => {
                  const qf = status.quote_feed
                  if (!qf) return null
                  if (qf.state === 'auth_failed') {
                    return <Tag theme="danger" size="small" style={{ marginLeft: 6 }} title="行情通道被网关鉴权拒绝：确认运营账号在册凭证（与网关进程故障是两回事）">券商行情未认证</Tag>
                  }
                  // 出厂开之后最坏的一态：开关是开的、轮询一次都没跑（改过 qmt_feed_enabled 没重启，
                  // 或装配被停）。它不是"降级"（降级至少跑过），文案必须指向重启这条处置动作。
                  if (qf.state === 'not_polled') {
                    return <Tag theme="warning" size="small" style={{ marginLeft: 6 }} title="qmt_feed_enabled 已开但轮询没起来：改过该键需重启 quant；仍未起则查网关地址与运营账号在册凭证">券商行情未开始轮询</Tag>
                  }
                  if (qf.state && qf.state !== 'ok') {
                    return <Tag theme="warning" size="small" style={{ marginLeft: 6 }} title={`命中 ${qf.hits}/${qf.denominator} 只，连续失败 ${qf.consecutive_fail || 0} 轮`}>券商行情降级（{qf.state}）</Tag>
                  }
                  if (qf.would_override) {
                    return <Tag theme="default" size="small" style={{ marginLeft: 6 }} title={`覆盖率 ${Number(qf.coverage_pct || 0).toFixed(1)}%（分母口径 ${qf.denominator_source}）`}>{qf.ready_to_promote ? '券商行情本可接管（尚未开启）' : '券商行情观察中'}</Tag>
                  }
                  return null
                })()}
              </span>
            )
          })()}
          {/* §OBSERVABILITY（2026-10-26）：管理员可见的 LLM 当日用量与前端错误聚合（/api/usage）。 */}
          {usage && usage.llm && (
            <span>
              {usage.llm.available === false
                ? 'LLM 用量：未接入'
                : `LLM 今日：调用 ${usage.llm.calls || 0}${usage.llm.call_budget > 0 ? ` / ${usage.llm.call_budget}` : ''} 次 · token ${usage.llm.tokens || 0}${usage.llm.token_budget > 0 ? ` / ${usage.llm.token_budget}` : ''}`}
              {usage.client_errors && usage.client_errors.total > 0
                ? ` · 前端错误 ${usage.client_errors.total} 条（唯一 ${usage.client_errors.unique}）`
                : ''}
              {usage.client_errors && usage.client_errors.total > 0
                ? <Tag theme="warning" size="small" style={{ marginLeft: 6 }}>前端错误</Tag>
                : null}
            </span>
          )}
          {/* §DATA-RELIABILITY（2026-10-26）：东财按接口域熔断明细——只有连败/熔断中才显示，正常不占屏。 */}
          {(() => {
            const b = status.data_source_breakers || {}
            const parts = Object.entries(b)
              .filter(([, v]) => v && (v.open || Number(v.fail_streak) > 0))
              .map(([k, v]) => `${k}${v.open ? '熔断中' : `连败${v.fail_streak}`}`)
            if (!parts.length) return null
            return <span style={{ color: 'var(--app-warning, #e37318)' }}>数据源熔断：{parts.join(' / ')}</span>
          })()}
          {/* §ADAPTIVE-THROTTLE（2026-12-12）：上游自适应节流三档读数——只读一行、不加路由。
              四条口径：① 缺 `throttle` 键整行不渲染（旧后端兼容）；② 档位名与数字都来自后端，
              前端不重算象限；③ `cooldown_ms=0` 是"不在冷却"不是"未知"——未知只有键缺席这一种形态；
              ④ "限速中"只在 `rate < base_rate` 时出现：两者相等就是健康，把 3/s 说成被压会让人
              去查一个不存在的限速。熔断卡（data_source_breakers）是另一件事，形状一字不动。 */}
          {(() => {
            const t = status.throttle
            if (!t || !t.tiers) return null
            // 后端数值缺失一律按 0 参与本行计数；这里的 0 是"这一格没有"，不是"这一格健康"。
            const num = (v) => Number(v || 0)
            const tiers = t.tiers
            const slowN = num(tiers.slow) + num(tiers.floor)
            const scopes = Array.isArray(t.scopes) ? t.scopes : []
            // 档位排名只用于挑"最慢的那一格"展示，不参与任何判定
            const rank = { floor: 3, slow: 2, normal: 1, fast: 0 }
            let worst = null
            for (const s of scopes) {
              if (!s) continue
              const key = [rank[s.tier] === undefined ? 1 : rank[s.tier], num(s.cooldown_ms)]
              if (!worst || key[0] > worst.key[0] || (key[0] === worst.key[0] && key[1] > worst.key[1])) {
                worst = { s, key }
              }
            }
            // 负锁：只按 rate<base_rate 判"限速中"，冷却窗本身不改变速率（故障 1–2 次不动 rate）
            const limited = scopes.filter((s) => s && num(s.rate) < num(s.base_rate))
            return (
              <span data-testid="throttle-readout">
                节流：{slowN > 0 ? `慢档 ${slowN}` : '正常'}（快档 {num(tiers.fast)} / 正常 {num(tiers.normal)} / 慢档 {num(tiers.slow)} / 地板 {num(tiers.floor)}）
                {worst && worst.key[0] > 1 && (
                  <span className="muted">
                    {' '}· 最慢：{worst.s.scope}{num(worst.s.cooldown_ms) > 0 ? ` 冷却 ${Math.ceil(num(worst.s.cooldown_ms) / 1000)}s` : ''}
                  </span>
                )}
                {limited.length > 0 && (
                  <span style={{ color: 'var(--app-warning, #e37318)' }}> · 限速中 {limited.length} 个上游</span>
                )}
              </span>
            )
          })()}
          {/* §F-18：– 期间不是“故障”，而是尚未取到（首次探测进行中）；把口径写在屏上 */}
          <span className="muted" style={{ fontSize: 11 }}>– = 尚未取到（首次探测进行中或该腿从未成功），会自动刷新</span>
          <span>新闻：财联社{newsMark(newsSourceHealth.cailanshe)} 同花顺{newsMark(newsSourceHealth.kuaixun)} 新浪{newsMark(newsSourceHealth.sina)}</span>
          <span>快照 {scanStats.total_stocks || 0}股 / {scanStats.hot_sector_count || 0}板块</span>
          <span>原始 {scanStats.raw_signals || 0} → 最终 {scanStats.final_signals || 0}</span>
          <span>流程引擎：新闻抓取{healthMark(engineHealth.news_agent)} 策略引擎{healthMark(engineHealth.strategy_engine)} 板块验证{healthMark(engineHealth.sector_agent)} 战法扫描{healthMark(engineHealth.combat_agent)} LLM{healthMark(engineHealth.llm)} 同花顺{healthMark(engineHealth.ths)} 聚合器{healthMark(engineHealth.aggregator)}</span>
          {/* §UI-CLEAN：实盘链路已提到 Card 内常驻摘要，此处不再重复渲染同一文本。
              §EXT-BRAIN-1104：外脑档位仍贴在实盘链路这一行（同 friend_leg_state 三态的宿主行）。
              两个刻意的形状：
              ① 不挂进 qmtLine 那个 useMemo——那段文本的第一句是 `if (!s || !s.enabled) return ''`，
                 而档 4（显式影子态）恰恰是 enabled=false，挂进去等于影子态永远不显示；
              ② 只在真的拿到过快照时才交给组件（qmtState 为 null 是"还没取到"，
                 不是"读数未知"——把没取到渲染成未知会在全页首屏闪一块假告警，
                 §0925EVE-W3-E「读不到不装已知」在这里的反面形态）。
              档 0/1 由组件自己返回 null，健康的全局那一行字一个字都不多。 */}
          {qmtState && <ExternalBrainTag code={qmtState.external_brain} />}
          {/* §CARRIER-UPDATE：载体读数与「更新载体」按钮跟外脑档位同一宿主行。
              同样只在真的拿到过快照时才交给组件（qmtState=null 是"还没取到"，不是"未知"）；
              组件自己按 carrier.known / desired_ready 分形，未知绝不折成"已是最新"。
              这一行是纯读数＋人工触发，不参与任何熔断或资金判定。 */}
          {qmtState && <CarrierUpdatePanel carrier={qmtState.carrier} heartbeat={qmtState.box_heartbeat} />}
          {/* §CARRIER-SHADOW：移植规则与引擎的按日对照贴在同一宿主行（同一份 /state 读数，
              不新开路由）。这块屏是「武装」按钮前面唯一的证据，纯读数、无任何动作；
              known=false 时组件自己显示「读数未知」，绝不显示 0 天。 */}
          {qmtState && <CarrierShadowPanel shadow={qmtState.carrier_shadow} />}
          {/* §POSITION-LAYER A4-5：账号花名册（只读，同一份 /state 读数，不新开路由）。
              非平台运营者后端给 null ⇒ 组件整块不渲染；轮询跟着 loadQMT 的 60s，不另起定时器
              （§0926E2E-17A：首页新增轮询一律 ≥60s）。 */}
          {qmtState && <CarrierFleetPanel accounts={qmtState.carrier_accounts} />}
          {/* §PROTECTIVE-DIAG-UPLINK 保护诊断（只读，同一份 /state 读数；null 显暂无，不画 0） */}
          <ProtectiveDiagPanel diag={qmtState && qmtState.protective_diag} />
        </div>
        </div>
      </Card>

      {/* §F6 免责声明页脚（UAT 4.1） */}
      <Disclaimer variant="footer" />
      {/* ICP 备案号页脚（管局要求：首页底部展示备案号并链接工信部首页，沪ICP备2026045551） */}
      <IcpFooter variant="footer" />
      <LogModal visible={showLog} onClose={() => setShowLog(false)} />
    </div>
  )
}

// §GOLD-READOUT：方向 → 文案/配色（A股惯例红涨绿跌：看多红、看空绿、观望灰）。
function goldBiasLabel(d) {
  if (d === 'bullish') return '看多'
  if (d === 'bearish') return '看空'
  if (d === 'neutral') return '观望'
  return '—'
}
// 方向 → 配色：与 goldBiasLabel 共用同一套 A股惯例（看多红、看空绿），只映射颜色不改文案。
function goldBiasColor(d) {
  if (d === 'bullish') return 'var(--app-up)'
  if (d === 'bearish') return 'var(--app-down)'
  return 'var(--app-muted)'
}
// 判断时刻取后端 beijing_time（北京时间）；缺省回落 as_of，均只展示 HH:mm。
function goldBeijingHM(readout) {
  const s = readout && (readout.beijing_time || readout.as_of)
  if (!s) return ''
  const m = String(s).match(/(\d{2}):(\d{2})/)
  return m ? m[1] + ':' + m[2] : ''
}
// 单品种悬停详情：现价/涨跌幅/支撑压力；无行情如实说"暂无行情"，不补 0。
function goldInstrumentTip(it) {
  if (!it || !it.valid) return (it && it.name ? it.name : '') + '：暂无行情'
  const parts = [`${it.name || it.symbol} 现价 ${it.price}`]
  if (it.prev_ref > 0) parts.push(`涨跌 ${(it.change_pct >= 0 ? '+' : '') + Number(it.change_pct).toFixed(2)}%`)
  if (it.sr_ready) parts.push(`支撑 ${it.support} / 压力 ${it.resistance}`)
  else parts.push('支撑/压力位不可用')
  return parts.join(' · ')
}
// 黄金判断条：北京时间 + 沪金/伦敦金方向 + 宏观方向；缺数画「—」，失败明说不可用。
function GoldBiasInline({ readout, error }) {
  if (error && !readout) {
    return <span data-testid="gold-bias-inline" style={{ fontSize: 12, color: 'var(--app-warn-text)' }}>黄金判断不可用</span>
  }
  if (!readout) {
    return <span data-testid="gold-bias-inline" style={{ fontSize: 12, color: 'var(--app-muted)' }}>黄金判断读取中…</span>
  }
  // 后端还没跑过黄金轮询（或刚重启且不在交易窗口）时快照为空：明说"暂无数据"，不画假方向。
  if (!readout.beijing_time) {
    return <span data-testid="gold-bias-inline" style={{ fontSize: 12, color: 'var(--app-muted)' }}>黄金判断暂无数据</span>
  }
  const items = [
    { key: 'au0', label: '沪金', it: readout.au0 },
    { key: 'xau', label: '伦敦金', it: readout.xau },
  ]
  const hm = goldBeijingHM(readout)
  return (
    <span data-testid="gold-bias-inline" style={{ display: 'inline-flex', alignItems: 'center', gap: 10, flexWrap: 'wrap', fontSize: 12, color: 'var(--app-muted)' }}>
      {hm && <span>北京时间 {hm}</span>}
      {items.map(({ key, label, it }) => {
        const valid = !!(it && it.valid)
        const d = valid ? it.direction : 'none'
        return (
          <span key={key} title={goldInstrumentTip(it)} style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
            <span>{label}</span>
            <span style={{ fontWeight: 600, color: valid ? goldBiasColor(d) : 'var(--app-muted)' }}>
              {valid ? goldBiasLabel(d) : '—'}
            </span>
            {/* §GOLD-BIAS-SPLIT（2026-12-03）：技术面单独一栏。判断条要求宏观点头，
                宏观降级时永远显示"观望"；技术栏回答"盘面现在长什么样"，两者可同时出现。 */}
            {valid && it.tech_direction ? (
              <span data-testid="gold-tech-bias" style={{ color: 'var(--app-text-2)' }}>
                技术{goldBiasLabel(it.tech_direction)}
              </span>
            ) : null}
          </span>
        )
      })}
      {readout.macro && readout.macro.bias && (
        <span title={readout.macro.summary || ''}>宏观 {goldBiasLabel(readout.macro.bias)}</span>
      )}
    </span>
  )
}

// 板块小标题
function SectionLabel({ children }) {
  return <div style={{ fontWeight: 600, margin: '8px 0 4px', fontSize: 13 }}>{children}</div>
}
// 分隔线
function Divider() {
  return <div style={{ height: 1, background: 'var(--app-border)', margin: '10px 0' }} />
}
