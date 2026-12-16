// ── 量化交易页 Quant.jsx ──
// 页面用途：实盘链路总开关、执行方式、仓位纪律与战法白名单的统一管理界面。
// 主要功能：查看广州单机实盘链路状态/熔断；配置总开关、执行模式、委托价格、心跳超时、网关与 Token；
//          设定最大持仓/单票金额/预算等仓位纪律；按战法开关实盘准入并展示交易流水与归因盈亏。
//          §U-2（2026-09-14）：链路状态卡内置 kill-switch 紧急停止按钮、当日委托卡支持逐笔撤单、
//          §0925EVE-W3-G（2026-09-25）：新增「待核对委托」卡——网关第三态人工改判（released/settled）
//          的产品化出口（GET /api/qmt/pending-review + POST /api/qmt/order-confirm，均 admin+审计）。
//          日终结算卡一键三方对账并回看差异历史——三者后端早已就绪，本轮补上前端入口。
//          刷新策略（§0926E2E-17A 收编）：SSE 事件（qmt_report/real_order/qmt_halt/
//          settlement_diff/positions_clear_guard）驱动即时刷新 + 四类定时器 60s 兜底轮询
//          （对齐 §F5 统一口径，替代原 链路状态/当日委托 10s、交易流水 30s 高频轮）；
//          配置修改提交后待交易时段生效。
//          §MANUAL-SYNC（2026-10-28）：当日委托里券商 App 手下的单以 ext:<委托号> 落账并标「手动」；
//          状态由网关每 10s 与券商委托表对账推进，例行自动撤单不碰手动单（紧急停止仍全撤）。
//          §M13（2026-09-22 修复批 K）：权限判定改走 api.isForbidden()（HTTP 状态码），
//          且任一 admin 端点回 403 时立即停掉全部轮询定时器——成员停在本页不再持续刷 403 灌 opslog。
// 使用 TDesign React 组件（Card / Form / Input / Button / Tag / Table）。
import React, { useState, useEffect, useRef, useMemo } from 'react'
import ToggleSw from '../components/ToggleSw'
import FillAmendPanel from '../components/FillAmendPanel'
import { Card, Form, Input, Button, Tag, Table, MessagePlugin, Tabs } from 'tdesign-react'
import PagedTable from '../components/PagedTable.jsx' // 受控分页（轮询刷新不再跳回第 1 页）
import * as api from '../api/index.js'
// §0926E2E-17A：接入 §F5 事件总线，实盘链路 SSE 事件驱动本页即时刷新
import { on as sseOn } from '../sseBus.js'
import { confirmDialog } from '../ui.jsx'
// §P2-I（2026-10-06 修复批 波 6）轮询「后到丢弃」统一入口：本页四条 60s 兜底轮询
// （链路状态/当日委托/待核对清单/交易流水）外加五类 SSE 事件即时重拉，同一条腿上一轮还在途时
// 下一轮已经发出，旧响应迟到会把刚刷出来的委托状态/在途标记盖回上一轮值——实盘页的数据倒挂
// 直接参与决策（撤单按钮的可用性、待核对清单的条数），比一般页面更要命。
// 每条腿各持一个守卫实例（代号序列独立：状态腿的慢响应不该拖委托腿作废）。
import { useStaleGuard } from '../utils/staleGuard.js' // §P2-I 轮询后到丢弃（统一 hook）
import { usePolling } from '../utils/usePolling.js' // §N-09 统一可见性轮询生命周期
import { fmtCNY2 } from '../utils'
import { verdictDisplay, sizingDisplay } from './quantVerdicts.js'
import FundsOverviewCard from '../components/FundsOverviewCard.jsx' // §FUNDS-TODAY 信号仓/T仓资金一帧
import CapConsistencyCard from '../components/CapConsistencyCard.jsx' // §CAP-CONSISTENCY 仓位帽三层只读自检
import TRoundsCard from '../components/TRoundsCard.jsx' // §W-04 T 仓子页：T 回合明细（实盘账本）
import ExternalBrainTag from '../components/ExternalBrainTag.jsx' // §EXT-BRAIN-1104 外脑档位（还有没有手）
import { useSearchParams } from 'react-router-dom' // §W-04 子页签写进 URL，刷新不丢、可分享
import { canStrict, canLiveTrading, LIVE_TRAADING_PERMS } from '../utils/perm.js'

// 战法分组标签：form=内置形态战法、factor=因子战法、pattern=形态自动发现战法。
// 后端 /api/config/qmt 的 known_strategies 为 [{id,name,kind}]；因子/形态战法审批注入后自动出现。
// 战法类型展示名映射：形态（内置）/因子/形态自动发现，用于标签渲染
const KIND_LABELS = {
  form: '形态战法（内置）',
  factor: '因子战法',
  pattern: '形态自动发现战法',
}
// 战法类型展示顺序：按 内置→因子→自动发现 排列 tab
const KIND_ORDER = ['form', 'factor', 'pattern']

// §4.2 人工回执状态五档：value 是后端 orderReceiptStatusMap 认的原值（照抄，不另造词），
// label 是给运维看的人话（括号里保留原值便于对照券商回单）。
// 改这张表必须同步 internal/server/handlers_qmt_receipt.go 的 orderReceiptStatusMap，
// 否则前端发出去的 status 会被后端 400 挡在门口。
const RECEIPT_STATUS_OPTIONS = [
  { value: 'filled', label: '已成 filled' },
  { value: 'partial', label: '部成 partial' },
  { value: 'rejected', label: '废单 rejected' },
  { value: 'cancelled', label: '已撤 cancelled' },
  { value: 'not_placed', label: '发送失败 not_placed' },
]

// 本地缓存键：切换 tab 时先显示上次成功加载的配置，避免开关/参数瞬间跳回默认值。
// 键含当前账号名（多账号隔离），防止 A 账号的表单缓存串给 B 账号显示。
const STORAGE_QMT_FORM_BASE = 'liangzai_qmt_form'

// cachedFormKey 返回当前账号专属的缓存键（多账号隔离：拼接账号名）。
function cachedFormKey() {
  const acc = (typeof api.getAccount === 'function' && api.getAccount()) || ''
  return acc ? STORAGE_QMT_FORM_BASE + ':' + acc : STORAGE_QMT_FORM_BASE
}

// readCachedForm 读取当前账号本地缓存的实盘表单配置。
// §F22 修复：不再回退到无账号后缀的旧全局键 —— 那会让切换账号时 B 账号看到 A 账号缓存的
// gateway_url/token（D5 漂移场景下的隐私/安全事故）。旧键仅一次性清理，读时不采纳。
// English: F22 — never fall back to the un-scoped legacy key; account B must not see A's cached
// gateway/token. The legacy global key is purged on read.
function readCachedForm() {
  try {
    // 一次性清理旧全局键（迁移遗留），避免下一个账号读到
    const legacy = localStorage.getItem(STORAGE_QMT_FORM_BASE)
    if (legacy) localStorage.removeItem(STORAGE_QMT_FORM_BASE)
    const raw = localStorage.getItem(cachedFormKey())
    if (raw) return JSON.parse(raw)
  } catch (_) {}
  return null
}

// writeCachedForm 把实盘表单配置写入本地缓存（当前账号专属键）。
function writeCachedForm(form) {
  try {
    localStorage.setItem(cachedFormKey(), JSON.stringify(form))
  } catch (_) {}
}

// 涨跌配色（红涨绿跌）：盈亏 >=0 用红色，<0 用绿色
function pnlColor(v) {
  return (v || 0) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

// §0929FILL-NAME 成交流水名称列的两个常量（放模块作用域：负锁要能在不挂载组件的情况下读死口径）
// FILL_NAME_BATCH 单批问后端的代码数上限（后端 /api/stock/names 同值拒超限；
// 流水最多 100 笔去重后远小于此，留上限只为防"以后有人把别的清单也塞进来"）。
const FILL_NAME_BATCH = 200
// fillNameKey 名称映射的唯一键形态：去空白 + 大写归一。
// 写入侧（问完后端合并进 map）与读取侧（表格单元格取数）必须走同一个函数——
// 两处各写一份归一化，迟早一份大写一份小写，名称列就变成"有时有名有时没名"的哑故障。
// English: the single normalization used by both the write and read side of the name map;
// two hand-written variants would silently desynchronize and make the column flicker.
function fillNameKey(code) {
  return String(code || '').trim().toUpperCase()
}


/**
 * 量化交易主页面组件。
 * state：链路运行状态（enabled / 心跳 / 延迟 / 熔断等）。
 * form：实盘链路与仓位纪律的可编辑表单数据（保存时整体回写后端）。
 * tokenInput：鉴权 Token 明文输入，留空表示沿用原值。
 * knownStrategies：后端已知的全部战法标识列表。
 * strategyOn：各战法是否允许进入实盘的开关映射。
 * strategyDirty：战法开关是否被改动（控制保存按钮可用性）。
 * saving：保存中标志（禁用按钮、防重复提交）。
 * trades：交易流水与整体/分战法盈亏汇总。
 * amountsInput：各战法自定义单票金额（留空则用全局 fixed_amount）。
 * 副作用：挂载时拉取配置/状态/流水，并以定时器轮询刷新。
 */
export default function Quant() {
  // §W-04：子页签状态写进 URL query（?tab=t）。用 URL 而不是组件内 state，是为了刷新后
  // 仍停在 T 仓页——owner 的诉求是"别占用之前的页面"，那 T 仓就必须是一个能直达的落点。
  const [sp, setSp] = useSearchParams()
  const tab = sp.get('tab') === 't' ? 't' : 'live'
  const setTab = (v) => setSp(v === 't' ? { tab: 't' } : {}, { replace: true })
  // 链路运行状态（启用态/模式/心跳/延迟/熔断等），10s 轮询刷新
  const [state, setState] = useState(null)
  // §QMT-DUAL 网关 active 通道与双路径状态（broker: xt=miniQMT兼容 / queued=QMT桥兜底）
  const [broker, setBroker] = useState(null)
  // 通道切换请求进行中（按钮 loading，防重复提交）
  const [switchingBroker, setSwitchingBroker] = useState(false)
  // 首屏表单初值：优先取本账号 localStorage 缓存，无缓存时用内置默认值（避免开关闪回默认）
  const cachedForm = readCachedForm()
  // 实盘配置表单数据（按分组整体回写后端；用户编辑必须走 setFormUser 置脏位）
  const [form, setForm] = useState(cachedForm || {
    enabled: false, mode: 'manual', price_type: 'market', auto_sell: false,
    // §GOLD-ACCOUNT-SWITCH（2026-12-03）：黄金实盘两把锁——本账号开关 + 平台白名单。
    // 两枚都回显：白名单未批时开关即便打开也不放行，屏上必须说清是哪一把没开。
    gold_live_enabled: false, gold_live_approved: false,
    gateway_url: '', token_masked: '',
    fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
    daily_max_buys: 20, daily_budget_amount: 100000, miss_heartbeat_sec: 120,
    max_order_amount: 0,
    // owner 2026-10-12 裁决两闸 + 延持上限（0=出厂默认，负数=显式关闭该闸）
    min_buy_price: 5, min_order_amount: 5000, max_extends: 2,
  })

  // §UAT-D3（2026-09-16）修复「loadConfig 晚到回填冲掉用户输入」竞态：
  // 旧实现 fetchQMTConfig() 响应落地即无条件 setForm(nextForm)——挂载期慢响应 / 保存后刷新
  // 都可能把用户刚敲进单笔金额帽/预算的字符覆盖掉（uat_full.spec.mjs:109-111 曾自注「未修项」，
  // 测试被迫用服务端权威 toPass 重试兜底）。现约定：用户编辑一律走 setFormUser 置脏位，
  // loadConfig 检测到脏位则跳过表单覆盖（halted 安全态仍照常回显），重新进页/刷新即恢复权威值。
  // English: mark user edits; a late GET /api/config/qmt response must never clobber typed input.
  const userEditedRef = useRef(false)
  function setFormUser(updater) {
    userEditedRef.current = true
    setForm(updater)
  }

  // 通用 UI 状态
  // 鉴权 Token 明文输入（留空=沿用原值）
  const [tokenInput, setTokenInput] = useState('')
  // 后端已知战法列表（归一化为 {id,name,kind}）
  const [strategyList, setStrategyList] = useState([])
  // 各战法实盘准入开关映射 {id: bool}
  const [strategyOn, setStrategyOn] = useState({})
  // 战法开关是否被改动（控制保存按钮可用性）
  const [strategyDirty, setStrategyDirty] = useState(false)
  // §SHORT-4 做空战法状态：全局做空开关 + 模拟盘融券池开设标记
  const [shortEnabled, setShortEnabled] = useState(false)
  const [shortPoolOn, setShortPoolOn] = useState(false)
  const [saving, setSaving] = useState(false)
  // 交易流水数据（summary 汇总 + by_strategy 分战法 + fills 成交明细），30s 轮询刷新
  const [trades, setTrades] = useState(null)
  // §F9：服务端分页——当前页、已加载的更早成交、总笔数（加载更多时追加并去重）
  const [tradesPage, setTradesPage] = useState(1)
  const [olderFills, setOlderFills] = useState([])
  const [tradesTotal, setTradesTotal] = useState(0)
  const [tradesLoadingMore, setTradesLoadingMore] = useState(false)
  // §0929FILL-NAME 成交流水的「名称」旁证映射 {代码(大写)→股票名}。
  // 账本里没有这个名字（fills 表无 name 列），它是前端按代码向本地股票池表问出来的**展示旁证**：
  // 只进单元格渲染，绝不进提交体、锚点或任何账目计算（幂等锚仍是 (order_id,traded_at,price,qty)+trade_id）。
  const [fillNames, setFillNames] = useState({})
  // 已经问过的代码集合（含"问过但库里没名字"的）：代码→名称在本系统内是稳定事实，
  // 问过就不再重复问，防 60s 轮询把同一批代码反复打后端。
  const fillNameTriedRef = useRef(null)
  // §FILL-AMEND（2026-09-23）逐笔改判的目标成交行（null=对话框关闭）。
  // 状态放在本页、面板组件持有提交/台账/守恒的全部动作：流水表要点「改判」才能把行传进对话框，
  // 而台账与账目重算的刷新又得回过来调 loadTrades——两边都需要一个共同持有者。
  const [amendTarget, setAmendTarget] = useState(null)
  // §U-2（2026-09-14）运维三件套前端入口：kill-switch 紧急停止 / 当日委托手动撤单 / 交割单对账。
  // 此前这些能力后端端点齐备但页面零入口（撤单尤其因缺 order_id 列表而无从挂按钮）。
  // English: §U-2 frontend entries for the three ops capabilities that previously had backend
  // endpoints but no UI — kill-switch halt, manual cancel (now fed by the orders list), settlement.
  const [orders, setOrders] = useState(null)        // 当日委托（含 order_id / status）
  // §M-9（2026-09-22 修复批）委托列表 error 独立态：旧实现 loadOrders 失败既不 setOrders
  // 也不记错误，:939 的分支永远停在「加载委托列表…」——错误被伪装成永久加载态。
  // English: §M-9 — a failed orders fetch sets ordersError so the card shows a retryable
  // error instead of hanging on the loading placeholder forever.
  const [ordersError, setOrdersError] = useState('')
  // §FIX-20261028-F05（2026-10-29）：生效的禁撤/禁挂窗口（北京时间，来自 /api/config/qmt）。
  // 缺陷本体：窗口只在事后 409 文案里出现，客户点撤单前完全看不到"现在不许撤"。
  // 缺键时保持空对象（不渲染该段），绝不渲染 undefined。
  const [qmtWindows, setQmtWindows] = useState({})
  // §FIX-20261028-F06（2026-10-29）：收盘对账读数（透传网关 /admin/status 的 close_snapshot）。
  // 三态严格分离：null+err=查询失败（可见）／available:false=尚未产出／available:true=读数在。
  // 失败与"没产出"绝不渲染成 0 笔——那是把"不知道"说成"没有成交"。
  const [closeRecon, setCloseRecon] = useState(null)
  const [closeReconErr, setCloseReconErr] = useState('')
  // §0925EVE-W3-G（FIX_PLAN ⑫ C3）第三态「待核对委托」面板：网关对「已交给通道、结算结果不明」
  // 的委托保留「待核对」占位，此前只能 curl 打网关 /admin/status + /admin/order-confirm 收敛。
  // 三态分离沿用 §M-9 教训：pendingReview==null 且 pendingReviewError 非空 =「查询失败」
  // （失败态必须可见）；pendingReview 为空数组 =「确实没有待核对单」——两者绝不混渲染。
  // English: §0925EVE-W3-G — the third-state pending-review panel; read failure and an
  // genuinely empty list are separate visible states (never an empty array masking an error).
  const [pendingReview, setPendingReview] = useState(null)
  const [pendingReviewError, setPendingReviewError] = useState('')
  const [pendingReviewMeta, setPendingReviewMeta] = useState(null) // {unresolved_count, truncated, gateway_ts}
  const [confirmBusy, setConfirmBusy] = useState(false)            // 人工改判请求中（防连点双击改判）
  // §SIGNAL_CONTROLLER 信号裁定留痕（实盘/模拟盘两通道 hold/block 与原因，30s 随流水刷新）
  const [verdicts, setVerdicts] = useState([])
  // §F-5（20260917 缺陷修复批）风控闸口状态（下单前全部风控闸的当日命中与开关，闸数以
  // risk.AllRiskGates() 为准，30s 随流水刷新）
  const [riskGates, setRiskGates] = useState(null)
  // §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽三层一致性只读读数（与风控闸卡同源账号、同轮刷新）
  const [capConsistency, setCapConsistency] = useState(null)
  // §KLINE-ASOF（2026-12-12）日K落日只读观测（复盘/咨询两路 expected/asof/stale/available），随流水轮次刷新
  const [klineAsOf, setKlineAsOf] = useState(null)
  const [killBusy, setKillBusy] = useState(false)   // kill-switch 请求中
  const [settleBusy, setSettleBusy] = useState(false)
  const [settle, setSettle] = useState(null)        // 最近一次对账结果/历史
  const [halted, setHalted] = useState(false)       // kill-switch 当前态（来自 config.halted）
  // §4.2 人工回执表单：五个字段严格对齐后端 orderReceiptReq，账号级入口刻意不落权限严格位。
  // status 默认 filled、qty/price 留空串（提交前才转数字），note 默认空——不带 user_id。
  const [receiptForm, setReceiptForm] = useState({ signal_id: '', status: 'filled', qty: '', price: '', note: '' })
  const [receiptBusy, setReceiptBusy] = useState(false) // 提交中：防连点把同一锚点重复回执
  // §N-09：admin 只读轮询总开关（进入/退出本页或权限止血时切换）
  const [pollingActive, setPollingActive] = useState(false)

  // 战法自定义金额输入（按 strategyId → 金额）
  const [amountsInput, setAmountsInput] = useState({})
  // 战法日预算分配（按 strategyId → 元/日）
  const [allocInput, setAllocInput] = useState({})
  // 配置加载失败提示：加载失败时表单停留在本地缓存值，若无提示用户会误把
  // 缓存当成服务器真实状态，误以为"开关被自动关闭"。显式告警消除歧义。
  const [loadErr, setLoadErr] = useState('')
  // 后端鉴权拒绝（403）：量化交易仅管理员可访问，后端据此决定，前端只负责展示。
  // English: backend denied (403) — quant trading is admin-only; the frontend just renders the denial.
  const [forbidden, setForbidden] = useState(false)
  // §0929GATE-403：「刷新身份并重试」按钮的在途态（只防连点重复请求，不参与权限判定）。
  const [retryBusy, setRetryBusy] = useState(false)
  // 是否已从服务器同步完成：首屏先显示「同步中」占位，避免把本地缓存的旧值
  // 误当成服务器真实状态（用户反馈「开关刷新后变回关闭」多源于此闪烁）。
  // English: whether config has synced from server; show a placeholder first paint
  // so a stale cached value can never be mistaken for the server's truth.
  const [syncing, setSyncing] = useState(true)

  // §P2-I：四条轮询腿各一枚代号守卫（腿与腿的响应速度不同，共用一枚会让快腿的新一轮
  // 把慢腿仍在途的正当响应误判成「后到的旧轮次」而丢弃，那是另一种数据丢失）。
  // 实例必须来自 useStaleGuard()（内部 useRef 惰性初始化），严禁写成 useRef(createStaleGuard())。
  const stateGuard = useStaleGuard()
  const ordersGuard = useStaleGuard()
  const pendingGuard = useStaleGuard()
  const tradesGuard = useStaleGuard()
  // §N-09：四条 admin 只读轮询统一走 usePolling——后台暂停、恢复补一次、卸载/止血清理。
  usePolling(loadState, 60000, pollingActive)
  usePolling(loadOrders, 60000, pollingActive)
  // §FIX-20261028-F06：收盘对账同频刷新（收盘后才有值；盘中也照询，读到 available:false 即"未产出"）
  usePolling(loadCloseRecon, 60000, pollingActive)
  usePolling(loadPendingReview, 60000, pollingActive)
  usePolling(loadTrades, 60000, pollingActive)
  // §0926E2E-17A：实盘链路 SSE 事件的取消订阅句柄（挂载注册、stopPolling/卸载回收）
  const sseQmtUnsub = useRef(null)

  // §M-6（2026-09-22 修复批）轮询/在飞链失效标志：stopPolling() 过去只 clearInterval，
  // 管不住已经跑在半路的 promise 链——Quant.jsx loadTrades 是「trades → verdicts → risk/gates」
  // 串行链，403 落地时链尾 fetchRiskGates 照发；React.StrictMode（main.jsx:19）双挂载更让
  // 两条链各漏一发（本轮唯一红 MP-3 的代码半）。现在 stopPolling 同时置位本标志，
  // 链上每一步 await 前后都查它，置位后整条链早退。
  // English: §M-6 — clearInterval alone cannot stop in-flight promise chains; the mount effect
  // resets this flag (StrictMode double-invoke), stopPolling sets it, and every chain step
  // checks it before firing the next request.
  const pollingDeadRef = useRef(false)

  // 按 kind 分组（form → factor → pattern），便于分别展示"形态战法 / 因子战法"
  const strategyGroups = useMemo(() => {
    const g = { form: [], factor: [], pattern: [] }
    strategyList.forEach((s) => {
      const k = g[s.kind] ? s.kind : 'form'
      g[k].push(s)
    })
    return KIND_ORDER.map((kind) => ({ kind, label: KIND_LABELS[kind] || kind, items: g[kind] })).filter((x) => x.items.length)
  }, [strategyList])
  // 全部战法是否都处于开启状态（全部开启时白名单传空数组表示不设限）
  const allStrategyOn = useMemo(() => strategyList.length > 0 && strategyList.every((s) => strategyOn[s.id]), [strategyList, strategyOn])
  // 生成当前战法开关状态的提示文案（全部允许 / 已开启数量）
  const strategyHint = useMemo(() => {
    const onCount = strategyList.filter((s) => strategyOn[s.id]).length
    if (allStrategyOn) return '当前：全部允许'
    return `当前：${onCount}/${strategyList.length} 允许进入实盘`
  }, [strategyList, strategyOn, allStrategyOn])

  // §F9：当前页 + 已加载的更早成交合并去重（新成交插队导致页边界移动时不重复）。
  const allFills = useMemo(() => {
    const seen = new Set()
    return [...((trades && trades.fills) || []), ...olderFills].filter((f) => {
      const k = f && (f.order_id || `${f.code}|${f.traded_at}|${f.price}|${f.qty}`)
      if (!k || seen.has(k)) return false
      seen.add(k)
      return true
    })
  }, [trades, olderFills])

  // 金额格式化：正数补 + 号并保留两位小数
  function fmtMoney(v) {
    const n = Number(v) || 0
    return (n > 0 ? '+' : '') + n.toFixed(2)
  }
  // §M13（FIX_PLAN_20260922，2026-09-22 修复批 K）轮询止血三件套 ──────────────────
  // 缺陷原文：本页所有端点（/api/config/qmt、/api/qmt/state|orders|trades|broker|settle、
  //   /api/risk/gates）都挂在 adminMiddleware 上；成员账号首屏拿到 403、页面渲染「无权限」面板，
  //   但挂载副作用里起的四条轮询继续跑——每轮都会三发 403 灌进 opslog，审计面被噪声淹没。
  //   §N-09 起四条轮询由 usePolling 随 pollingActive 统一开关；stopPolling 置 false 即全部停摆。
  // stopPolling 幂等清除全部轮询定时器（定时器句柄置 null，重复调用安全）。
  // §M-6（2026-09-22 修复批）同时置位 pollingDeadRef——clearInterval 只能挡「下一次定时触发」，
  // 挡不住已在飞的 promise 链；标志位让链上未执行的步骤全部早退（含 StrictMode 双挂载的第二条链）。
  function stopPolling() {
    pollingDeadRef.current = true
    // §N-09：四条轮询由 usePolling 随 pollingActive 关闭，这里只止血 SSE 订阅
    setPollingActive(false)
    // §0926E2E-17A：SSE 事件刷新同样是取数触发源——止血（403/卸载）时必须一并退订，
    // 否则成员账号仍会因服务端事件回调去拉 admin 端点，绕开 §M13 的止血语义。
    if (sseQmtUnsub.current) { sseQmtUnsub.current(); sseQmtUnsub.current = null }
  }
  // noteForbidden §M13/§A5：任一 admin 端点回 403 即认定当前会话无权限——停轮询 + 落无权限面板。
  // 判定一律走 api.isForbidden(e)（HTTP 状态码），不再用 e.message.indexOf('无权限')：
  // adminMiddleware 回中文「无权限」、permMiddleware 回英文 "no permission: <perm>"，
  // 按文案匹配对英文 403 必然漏判（E2E MP-2 用例即锁这组差异）。
  // §M-6 补充：非 403（500/503 等）在这里返回 false，调用方照常走各自降级分支——
  // 「服务异常」绝不能被分流成「无权限」（fetchShortStatus/fetchPaperState 挂载拉取同此口径）。
  // English: §M13 — any 403 from the admin endpoints halts all polling and renders the
  // forbidden panel; detection is status-code based (api.isForbidden), never message-text based.
  function noteForbidden(e) {
    if (!api.isForbidden(e)) return false
    stopPolling()
    setForbidden(true)
    return true
  }

  // ── §0929GATE-403（FIX_PLAN_20260929 ⑨-1）成员首屏 403 风暴预过滤 ──────────────
  // 锤实的现状：成员停在「实盘交易」页首屏连吃 9 条 403——/api/qmt/state、/api/qmt/orders、
  // /api/qmt/trades、/api/qmt/broker、/api/qmt/settle/history、/api/qmt/pending-review、
  // /api/config/qmt、/api/risk/gates、/api/qmt/fill-amendments(+conservation)。
  // 后端判得**对**（实盘面本就不对普通用户开放），缺的是前端明知道会被拒还照样拨：
  // 既脏了 opslog（§M13 当年正是为这条上止血），又让成员看到一片"加载失败"而不是一句"无权"。
  //
  // 判据来源＝/api/auth/me 写进本地缓存的角色（App 每次登录/刷新都会写 api.refreshMe()）。
  // 两条刻意边界，防把这条"减负"改成"新故障"：
  //   ① **后端仍是唯一裁决**。本地缓存只决定"要不要发这个请求"，不决定权限本身；
  //      因此无权限面板上保留「刷新身份并重试」出口——refreshMe 后若已升为管理员，
  //      本页照常加载。否则"角色刚被提升、缓存仍是旧值"会把管理员永久锁在门外。
  //   ② **只预过滤只读端点**。写端点（保存/撤单/勘误/开关）一处不动，它们的入口早由
  //      §0926E2E-17d 灰化处理，尺寸与判据都留在那条锁里。
  //
  // English: members no longer dial the admin-only read endpoints they will be refused by;
  // the backend stays the sole authority (the local role cache only gates whether we send),
  // which is why the denial panel keeps a "refresh identity and retry" escape hatch, and why
  // write-side entries are untouched (already greyed out by §0926E2E-17d).
  function adminReadsAllowed() {
    return canStrict('trading_admin')
  }

  // §MULTI-ACCT-B 批5（2026-11-02）liveReadsAllowed：本页的**进页判据**与**运营判据**分成两个入口。
  //   · adminReadsAllowed()＝trading_admin＝运营级：待核对清单/人工改判、交割单对账、
  //     通道切换、勘误台账、风险闸读数（/api/risk/gates 仍锁在 trading_admin）；
  //   · liveReadsAllowed()＝trading_admin 或 quant_trade：链路状态、当日委托、成交流水、
  //     通道态读数（GET /api/qmt/broker）、自己的 QMT 配置（后端共 12 条换成"任一位放行"）。
  // 为什么必须分开而不是把 adminReadsAllowed 直接放宽：放宽一处会让 quant_trade 成员一挂载
  // 就连打 pending-review / settle/history / broker 三条注定 403 的请求，noteForbidden 当场
  // 把整页判成"无权限"并停轮询——那正是 §0929GATE-403 花一整批消灭的形态。
  // 判据仍然单点：两条都只在 perm.js 里读显式位，页面不碰 localStorage 角色。
  function liveReadsAllowed() {
    return canLiveTrading()
  }

  // startAdminReads 拉起本页全部实盘只读链路：首轮取数 + 60s 兜底轮询 + SSE 事件即时刷新。
  // 幂等：先 stopPolling 再重建，「刷新身份并重试」重复点击不会叠出两套定时器（§M13 同族）。
  function startAdminReads() {
    stopPolling()
    pollingDeadRef.current = false
    // §N-09：先开轮询总开关，再由 usePolling 建定时器；首轮取数仍在这里立即打
    setPollingActive(true)
    loadState()
    loadOrders()
    loadPendingReview()
    loadSettleHistory()
    loadBroker()
    loadTrades()
    // §N-09：订阅实盘链路 SSE 事件（后端早已对当前账号定向广播）。
    // §MULTI-ACCT-B 批5：这里换成 liveReadsAllowed——quant_trade 成员的事件只刷新自己的
    // 状态/委托/流水；待核对那一腿在自己的 loader 里按 adminReadsAllowed 早退，不会漏发。
    sseQmtUnsub.current = sseOn(
      ['qmt_report', 'real_order', 'qmt_halt', 'settlement_diff', 'positions_clear_guard'],
      () => {
        if (pollingDeadRef.current || !liveReadsAllowed()) return // §M13/§0929GATE-403
        loadState(); loadOrders(); loadPendingReview(); loadTrades()
      },
    )
    loadConfig().catch((e) => {
      // §0929GATE-403：403 走止血分流（不弹"加载失败"误导成员），其余错误照旧 toast
      if (!noteForbidden(e)) MessagePlugin.error('加载实盘配置失败：' + (e && e.message ? e.message : e))
    })
  }

  // retryAsAdmin 「刷新身份并重试」：向服务器重新确认权限位（缓存可能是旧值），命中即拉起取数链。
  // 这里刻意不"乐观地点亮页面"——只有 /api/auth/me 真回相应权限位才解除预过滤。
  async function retryAsAdmin() {
    if (retryBusy) return
    setRetryBusy(true)
    try {
      const me = await api.refreshMe()
      // §MULTI-ACCT-B 批5：判定从"含 trading_admin"换成"含实盘读位之一（trading_admin 或
      // quant_trade）"，与挂载入口 liveReadsAllowed 同一判据源（perm.js），不在这里各抄一份。
      const perms = (me && Array.isArray(me.perms)) ? me.perms : []
      if (perms.some((p) => LIVE_TRAADING_PERMS.indexOf(p) >= 0)) {
        setForbidden(false)
        startAdminReads()
        MessagePlugin.success('身份已刷新，正在加载实盘数据')
      } else {
        MessagePlugin.warning('服务器确认当前账号无实盘权限，实盘数据不开放')
      }
    } catch (e) {
      MessagePlugin.error('身份刷新失败：' + (e && e.message ? e.message : e))
    } finally {
      setRetryBusy(false)
    }
  }

  // 拉取实盘配置并回填表单/战法开关/自定义金额；白名单为空数组时默认全部开启。
  // 失败时置 loadErr 告警（页面顶部显示），并向上抛出由调用方决定是否 toast。
  // §UAT-D3 force=true：保存成功后的主动刷新（用户输入即服务端权威值，绕过脏守卫）。
  async function loadConfig(force) {
    setSyncing(true)
    try {
      const c = await api.fetchQMTConfig()
      setLoadErr('')
      // 以服务端值为准组装表单快照（缺省字段回退默认值），待脏守卫判定后整体回填
      const nextForm = {
        enabled: !!c.enabled, mode: c.mode || 'manual', price_type: c.price_type || 'market',
        auto_sell: !!c.auto_sell, gateway_url: c.gateway_url || '', token_masked: c.token_masked || '',
        gold_live_enabled: !!c.gold_live_enabled, gold_live_approved: !!c.gold_live_approved,
        fixed_amount: c.fixed_amount ?? 10000, max_positions: c.max_positions ?? 10,
        initial_capital: c.initial_capital ?? 100000,
        daily_max_buys: c.daily_max_buys ?? 20, daily_budget_amount: c.daily_budget_amount ?? 100000,
        miss_heartbeat_sec: c.miss_heartbeat_sec ?? 120,
        max_order_amount: c.max_order_amount ?? 0,
        // owner 2026-10-12 裁决两闸 + 延持上限（缺省回退出厂默认口径）
        min_buy_price: c.min_buy_price ?? 5,
        min_order_amount: c.min_order_amount ?? 5000,
        max_extends: c.max_extends ?? 2,
      }
      // §UAT-D3 脏守卫：用户已编辑表单时，晚到的 GET 响应不得覆盖输入（见上方 userEditedRef 注释）。
      // 合法全量回填时机：首次加载 / 保存成功或失败后的刷新（patch 内显式 force）。
      if (!force && userEditedRef.current) {
        setHalted(!!c.halted) // 安全态与本地编辑无关，照常回显
        setSyncing(false)
        return
      }
      userEditedRef.current = false
      setForm(nextForm)
      writeCachedForm(nextForm)
      // §U-2 kill-switch 当前态随配置回显（config.halted），供紧急停止按钮显示"置位/解除"
      setHalted(!!c.halted)
      // §FIX-20261028-F05：窗口串随配置一起回显（服务端回的是**生效值**，不是配置原文；
      // 空串即"该侧没有额外配置"，界面按缺省不渲染）。脏守卫分支也回填——它只读安全态。
      setQmtWindows({
        no_cancel_windows: c.no_cancel_windows || '',
        no_new_order_windows: c.no_new_order_windows || '',
      })
      // 后端 known_strategies 可能为对象数组 [{id,name,kind}]（新）或纯 ID 数组（旧），统一归一
      let list = []
      if (Array.isArray(c.known_strategies)) {
        list = c.known_strategies.map((x) => {
          // W3 2026-12-09：carrier_supported 必须随归一化一起传下去，
          // 否则徽章永远不出现（mapper 丢字段是最常见的假绿形状）。
          if (typeof x === 'string') return { id: x, name: x, kind: 'form', carrier_supported: true }
          return {
            id: x.id,
            name: x.name || x.id,
            kind: x.kind || 'form',
            carrier_supported: x.carrier_supported !== false,
          }
        })
      }
      setStrategyList(list)

      // 初始化策略开关状态：若后端无已启用列表则默认全开，否则按列表匹配。
      // §20260917 严格开关：动量（momentum）不在"默认全开"之列——旧配置的空白名单
      // 语义是"内置四形态+库规则全部允许"，动量当时根本没有开关入口；现它必须显式
      // 出现在白名单里才算开启（后端空白名单同样不放行动量，双端口径一致）。
      const wl = Array.isArray(c.strategies) ? c.strategies : []
      const on = {}
      list.forEach((v) => { on[v.id] = wl.length === 0 ? v.id !== 'momentum' : wl.includes(v.id) })
      setStrategyOn(on)

      // 初始化策略金额输入框：从配置读取已有金额，未设置的留空
      const sa = c.strategy_amounts || {}
      const ai = {}
      list.forEach((v) => { ai[v.id] = sa[v.id] ?? '' })
      setAmountsInput(ai)

      // 初始化战法日预算分配：从配置读取，未设置的留空
      const alloc = c.strategy_allocs || {}
      const aloc = {}
      list.forEach((v) => { aloc[v.id] = alloc[v.id] ?? '' })
      setAllocInput(aloc)
      setStrategyDirty(false)
      setSyncing(false)
    } catch (e) {
      // §M13/§A5：后端 403（无权限）时展示「无权限」面板并停掉全部轮询；
      // 判定改为状态码（api.isForbidden），旧写法 e.message.indexOf('无权限') 对
      // permMiddleware 的英文 "no permission: xxx" 会漏判——这里同时是文案解耦点。
      if (noteForbidden(e)) {
        setSyncing(false)
        return
      }
      setLoadErr('实盘配置加载失败（' + (e && e.message ? e.message : '网络异常') + '）——下方开关显示的是本机缓存，不代表服务器真实状态')
      setSyncing(false)
      throw e
    }
  }

  // 拉取交易流水（含汇总与分战法/成交流水），仅在返回合法时更新
  // §M-6（2026-09-22 修复批）串行链每步执行前查 pollingDeadRef：本函数是
  // 「fetchQMTTrades → fetchSignalVerdicts → fetchRiskGates」三步 await 链，
  // 旧实现 403 停轮询后在飞的链仍会走到链尾发出 /api/risk/gates（双挂载 ×2 发，MP-3 真漏网点）。
  async function loadTrades() {
    if (pollingDeadRef.current) return // §M-6 链入口即失效（forbidden/卸载后不再发起任何一步）
    // §P2-I：本轮代号在发起任何 await 之前盖章；下面三步链每一段回写 state 前都判后到。
    // 注意与 §M-6 的 pollingDeadRef 是两件事：那个管「这条链已被止血作废」，本代号管
    // 「同一条腿的上一轮响应迟到」——摘掉任一个都会留半边盲区（M-6 反证腿已各自在位）。
    const token = tradesGuard.begin()
    try {
      const t = await api.fetchQMTTrades()
      if (pollingDeadRef.current) return // §M-6 上一步 await 期间 403 落地 → 链尾禁发
      if (tradesGuard.isStale(token)) return // §P2-I 后到的旧轮次：流水与后续两步的回写一并作废
      if (t && t.summary) {
        setTrades(t)
        setTradesTotal(t.pagination ? Number(t.pagination.total) || 0 : (Number(t.summary.trade_count) || 0))
      }
      // §0929FILL-NAME 流水到账后按代码补名称旁证（fire-and-forget：名称列不许拖慢流水渲染）
      resolveFillNames(((t && t.fills) || []).map((f) => f && f.code))
    } catch (e) {
      noteForbidden(e) // §M13：403 即停轮询（此端点在 adminMiddleware 下）
      if (pollingDeadRef.current) return
    }
    try {
      const v = await api.fetchSignalVerdicts(50)
      if (pollingDeadRef.current) return // §M-6
      if (tradesGuard.isStale(token)) return // §P2-I
      if (v && Array.isArray(v.verdicts)) setVerdicts(v.verdicts)
    } catch (_) {
      if (pollingDeadRef.current) return // §M-6：verdicts 失败不再连带放行链尾 admin 端点
    }
    // §KLINE-ASOF：日K落日只读观测。必须排在 `adminReadsAllowed()` 早退**之前**——本页对
    // trading_admin 与 quant_trade 都开放，/api/status 也是全员可读；放在链尾会让成员账号
    // 整行缺席。纯观测腿：失败只让本行缺席，不影响流水/闸口（§OBS-GUARD）。
    try {
      const st = await api.fetchStatus()
      if (pollingDeadRef.current) return
      if (tradesGuard.isStale(token)) return
      if (st && st.kline_asof && typeof st.kline_asof === 'object') setKlineAsOf(st.kline_asof)
    } catch (_) { /* 只读观测缺席：静默降级 */ }
    // §F-5 风控闸口状态（非 admin/无实盘账本时后端 403/503，静默降级不显示卡片）
    // §M13：其中 403 不再"静默"——它是权限判定信号，必须参与停轮询；503 等其他错误仍降级。
    // §MULTI-ACCT-B 批5：/api/risk/gates 属运营面（风险闸配置读数），本批没对 quant_trade 开放，
    // 因此这一步整段跳过——不跳过就会在链尾发一条注定 403 的请求，把刚进来的成员整页打回无权限面板。
    if (!adminReadsAllowed()) return
    try {
      const g = await api.fetchRiskGates()
      if (pollingDeadRef.current) return // §M-6：链尾响应落地时已失效则不再回写 state
      if (tradesGuard.isStale(token)) return // §P2-I：链尾同样在后到判据之外，否则旧闸口读数覆盖新读数
      if (g && Array.isArray(g.gates)) setRiskGates(g)
    } catch (e) { noteForbidden(e) }
    // §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽三层一致性：与风控闸卡同账号、同轮刷新。
    // 纯只读观测腿——它失败只让本卡缺席，绝不影响上面的闸口/流水读数（§OBS-GUARD：只读腿没有停机权）。
    try {
      const c = await api.fetchRiskCaps()
      if (pollingDeadRef.current) return
      if (tradesGuard.isStale(token)) return
      if (c && Array.isArray(c.rows)) setCapConsistency(c)
    } catch (_) { /* 只读自检缺席：静默降级，不拖累其它卡片 */ }
  }

  // §F9：向更早的成交翻一页（只在用户点「加载更早成交」时发，不参与 60s 轮询）。
  async function loadMoreTrades() {
    if (tradesLoadingMore) return
    setTradesLoadingMore(true)
    try {
      const next = tradesPage + 1
      const t = await api.fetchQMTTrades(next, 100)
      if (t && Array.isArray(t.fills)) {
        setOlderFills((prev) => prev.concat(t.fills))
        setTradesPage(next)
        if (t.pagination && t.pagination.total != null) setTradesTotal(Number(t.pagination.total) || 0)
        resolveFillNames(t.fills.map((f) => f && f.code))
      }
    } catch (e) {
      noteForbidden(e)
    } finally {
      setTradesLoadingMore(false)
    }
  }

  // §0929FILL-NAME 按成交代码补「名称」旁证映射（只问没问过的代码，一批一次请求）。
  // 三条纪律：
  //   ① 问过即记档（含"库里没有名字"的代码）——代码→名称在本系统内是稳定事实，
  //      60s 轮询不许反复为同一批代码打后端；
  //   ② 查询失败**静默**降级：名称列继续显示「—」，不弹窗、不调 noteForbidden、不停轮询。
  //      这条是展示旁证，它的故障不许牵动实盘主链路的数据面（§M13 的止血只认真权限信号）；
  //   ③ 返回的名称只合并进渲染用的 map，绝不写进任何提交体/定位锚（勘误入口仍只带 fill_id）。
  // English: side-evidence name resolution — ask once per code, degrade silently, and never let
  // the resolved names leak into any submit body or identity anchor.
  async function resolveFillNames(codes) {
    if (!fillNameTriedRef.current) fillNameTriedRef.current = new Set()
    const tried = fillNameTriedRef.current
    // 归一 + 去重 + 剔除问过的（fillNameKey 是写入/读取共用的唯一形态）
    const fresh = []
    const seen = new Set()
    for (const c of codes) {
      const key = fillNameKey(c)
      if (!key || tried.has(key) || seen.has(key)) continue
      seen.add(key)
      fresh.push(key)
    }
    if (fresh.length === 0) return
    // 单批上限：只把**真正发出去**的代码记档，超限的留到下一轮（记档而未发＝名称永久失踪）
    const batch = fresh.slice(0, FILL_NAME_BATCH)
    batch.forEach((k) => tried.add(k))
    try {
      const res = await api.fetchStockNames(batch)
      if (pollingDeadRef.current) return // 卸载/止血后不回写 state（§M-6 同口径）
      const map = res && res.names ? res.names : {}
      const merged = {}
      Object.keys(map).forEach((k) => {
        const key = fillNameKey(k)
        const v = map[k]
        if (key && v) merged[key] = v
      })
      if (Object.keys(merged).length === 0) return
      setFillNames((prev) => ({ ...prev, ...merged }))
    } catch (_) {
      // 旁证通道故障：名称列保持「—」，主链路数据照常展示（见上方纪律②）
    }
  }

  // 拉取链路运行状态（心跳/延迟/熔断等）
  async function loadState() {
    // §M13：/api/qmt/state 在 adminMiddleware 下，成员 403 要能触发停轮询（10s 定时器的主要噪声源）
    // §P2-I：熔断/心跳这类读数一旦显示出来就代表"链路当下是这个状态"，旧轮次迟到把已解除的熔断
    // 又画回来，用户会以为还要再等一次——故同样纳入后到丢弃。
    const token = stateGuard.begin()
    try {
      const s = await api.fetchQMTState()
      if (stateGuard.isStale(token)) return // §P2-I 后到的旧轮次整包丢弃
      setState(s)
    } catch (e) { noteForbidden(e) }
  }

  // §QMT-DUAL 拉取网关 active 通道与双路径在线态（broker/xt_connected/queued_connected）
  async function loadBroker() {
    // §FRIEND-LEG-READ（11-03 owner 裁）：GET /api/qmt/broker 对 quant_trade 开放——
    // 它是**按请求者**取自己那台网关的通道态，其中批 4 的契约三读数（contract_fp/contract_ok/
    // gateway_version）是朋友判断"我这台腿只报不接单"的唯一入口；**切通道（POST）仍要 trading_admin**。
    if (!liveReadsAllowed()) return
    try { setBroker(await api.fetchQMTBroker()) } catch (e) { noteForbidden(e) } // §M13 同上
  }

  // §U-2 拉取当日委托列表（撤单按钮的数据源，含 order_id 与状态）；10s 随链路状态轮询
  async function loadOrders() {
    // §P2-I：本轮代号在 await 之前盖章；旧轮次的委托表不得覆盖新轮次（撤单按钮的可用性按状态判，
    // 已撤的单被旧读数画回「已报」会诱导再点一次撤销）。
    const token = ordersGuard.begin()
    try {
      const o = await api.fetchQMTOrders()
      if (pollingDeadRef.current) return // §M-6：失效后不回写
      if (ordersGuard.isStale(token)) return // §P2-I 后到的旧轮次整包丢弃
      setOrders(Array.isArray(o) ? o : [])
      setOrdersError('') // §M-9 成功即清错误态
    } catch (e) {
      // 无实盘库时 503：静默降级（保留上次列表，不打断页面）；403 则落无权限面板并停轮询（§M13）
      if (!noteForbidden(e)) {
        // §M-9（2026-09-22 修复批）非 403 的失败也要留痕：列表尚空时渲染可重试错误，
        // 不再让「加载委托列表…」无限转圈冒充加载态。
        setOrdersError(e && e.message ? String(e.message) : '委托列表加载失败（网络/服务异常）')
      }
    }
  }

  // 拉取收盘对账读数（§FIX-20261028-F06）。403 走无权限面板；502/503 记可见错误。
  // 注意：读失败与 available:false 必须分开——前者是"读不到"，后者是"还没产出"。
  async function loadCloseRecon() {
    // §MULTI-ACCT-B 批5：GET /api/qmt/close-snapshot（收盘对账读数）**不在**放行的 11 条里
    // （它是收盘人工对账的一部分），按 adminReadsAllowed 早退。
    if (!adminReadsAllowed()) return
    try {
      const r = await api.fetchCloseSnapshot()
      setCloseRecon(r || null)
      setCloseReconErr('')
    } catch (e) {
      if (noteForbidden(e)) return
      setCloseReconErr(e && e.message ? String(e.message) : '收盘对账读数不可得')
    }
  }

  // §U-2 kill-switch 紧急停止/解除：置位前二次确认（撤销一切在途未成交委托 + 拒绝新单），
  // 走专用 /api/qmt/halt（立即生效，不入开关队列）；成功后刷新配置与委托列表。
  async function toggleKillSwitch() {
    if (killBusy) return
    const engage = !halted
    const msg = engage
      ? '确认紧急停止（kill-switch）？\n将立即拒绝一切新下单（自动+手动），并对全部在途未成交委托发出撤单请求（是否撤成以交易所确认为准）。'
      : '确认解除紧急停止？\n解除后恢复正常下单（熔断仍按健康探测独立生效）。'
    if (!(await confirmDialog(msg, engage ? '紧急停止确认' : '解除停止确认'))) return
    setKillBusy(true)
    try {
      const r = await api.qmtHalt(engage)
      // §0925EVE-A2（2026-09-25）：kill-switch 的响应新增 failed 撤单失败明细数组。
      // 部分失败后端仍回 200（紧急停止动作本身已生效），但"撤销 N 笔"再也不能冒充
      // "全部撤干净"——有未撤成的单就换 warning 文案点名笔数与单号清单，操作者当场可决策。
      // 全成功时后端保证 failed 是空数组（非 null），这里仍防御性判一次，兼容旧版响应体。
      // §CANCEL-STATE（2026-10-28）：后端 cancelled 的含义已收窄为"撤单请求已发出笔数"
      // （交易所是否撤成要等回报/快照），故文案改为"已发出撤单请求，等待交易所确认"，
      // 不再声称"已撤销 N 笔"——那会把受理当成交。
      // 失败侧措辞与 SSE 运维告警腿（web/src/utils.js）保持同一句「N 笔撤单请求未发出」：
      // failed 的事实是"撤单请求根本没发出去"，委托仍挂在券商那边；两边同词，
      // 操作者扫一眼 Toast 与全局告警不会读成两件事。
      const failed = engage && r && Array.isArray(r.failed) ? r.failed : []
      if (failed.length) {
        const ids = failed.map((f) => (f && f.order_id ? f.order_id : '-')).join('、')
        MessagePlugin.warning(`已置位紧急停止，已发出 ${r.cancelled != null ? r.cancelled : 0} 笔撤单请求（等待交易所确认），但 ${failed.length} 笔撤单请求未发出（${ids}）——仍在途，请人工处置`)
      } else {
        MessagePlugin.success(engage ? `已置位紧急停止，已发出 ${r && r.cancelled != null ? r.cancelled : 0} 笔撤单请求，等待交易所确认` : '紧急停止已解除')
      }
      await loadConfig()
      await loadOrders()
    } catch (e) {
      MessagePlugin.error('操作失败：' + (e && e.message ? e.message : e))
    } finally {
      setKillBusy(false)
    }
  }

  // §U-2 手动撤单：仅未成交委托（已报/部成/部成待撤等）可撤；终态由后端 409 拒绝并如实回显。
  // §CANCEL-STATE（2026-10-28）：后端语义改为 **202 + {status:"撤单中"}**——撤单请求被受理
  // 不等于交易所已撤成功（集合竞价/已成交会被交易所拒），终态由回报/快照推进。
  // 因此前端不再提示"已提交"就算完，而是明示"等待交易所确认"，并把该行刷成撤单中。
  async function cancelOrder(orderId) {
    if (!(await confirmDialog(`确认撤单 ${orderId}？\n已成交/已撤/废单将返回错误。`, '撤单确认'))) return
    try {
      const r = await api.qmtCancel(orderId)
      const st = (r && r.status) ? r.status : '撤单中'
      MessagePlugin.success(`撤单请求已发出（状态：${st}），等待交易所确认`)
      await loadOrders()
    } catch (e) {
      MessagePlugin.error('撤单失败：' + (e && e.message ? e.message : e))
    }
  }

  // §4.2 人工回执提交：桥断后券商 App 手敲单的成交/撤单回填。字段严格按后端契约，
  // 前端就地校验只做「后端同样会拒」的那几条（不发注定 400 的请求），其余交给后端裁决。
  // 成功/失败都要有可读反馈：成功回显后端落账事实，失败把后端中文 error 原样吐出，**绝不吞错**。
  async function submitOrderReceipt() {
    // 防连点：同 signal_id 第二次回执后端一律 409，前端先挡住重复点击更省一次往返。
    if (receiptBusy) return
    // 锚点必填且去空白：signal_id 是幂等与审计唯一锚点，空锚点发出去必然 400。
    const sid = String(receiptForm.signal_id || '').trim()
    if (!sid) {
      MessagePlugin.warning('signal_id 必填（它是幂等与审计的唯一锚点，可从「当日委托」卡取）')
      return
    }
    // status 只允许后端 orderReceiptStatusMap 认的五档，拼错/漏选就地挡下（后端会 400）。
    const status = receiptForm.status
    if (!RECEIPT_STATUS_OPTIONS.some((o) => o.value === status)) {
      MessagePlugin.warning('回执状态不在后端允许的五档内')
      return
    }
    // qty/price 转数字：空串按 0 处理，非数字或负数就地挡下（后端同样「不许为负」）。
    const qty = Number(receiptForm.qty === '' ? 0 : receiptForm.qty)
    const price = Number(receiptForm.price === '' ? 0 : receiptForm.price)
    if (!Number.isFinite(qty) || !Number.isFinite(price) || qty < 0 || price < 0) {
      MessagePlugin.warning('qty/price 必须是数字且不许为负')
      return
    }
    // 成交类回执必须带量价：没有量价的「成交」后端会 400，前端先提示，省一次白跑。
    if ((status === 'filled' || status === 'partial') && (qty <= 0 || price <= 0)) {
      MessagePlugin.warning('成交回执（filled/partial）必须带 qty>0 与 price>0（否则无法落成交行）')
      return
    }
    setReceiptBusy(true)
    try {
      // 只提交后端契约的五个字段；user_id 一律不传（归属只由登录态决定，见 api 层注释）。
      const r = await api.submitOrderReceipt({ signal_id: sid, status, qty, price, note: receiptForm.note || '' })
      // 成功反馈回显后端落账事实：锚点、after 状态、有没有真的落成交行（不谎称「已撤/已成交」）。
      MessagePlugin.success(`人工回执已入账：${sid} → ${(r && r.after_status) || status}`
        + `${r && r.fill_written ? '（已落成交行）' : '（未落成交行）'}`)
    } catch (e) {
      // 不吞错：request() 已把后端 {error:...} 的中文文案放进 e.message，原样回显。
      // 409 重放 / 403 越权 / 404 查无 / 400 校验失败 / 5xx 全部走这一条，绝不静默当成功。
      MessagePlugin.error('人工回执失败：' + (e && e.message ? e.message : e))
    } finally {
      // 无论成败都解锁按钮：卡在 busy 会让运维以为「还在提交」而不敢重试。
      setReceiptBusy(false)
    }
  }

  // §0925EVE-W3-G 拉取第三态「待核对」清单（透传网关 /admin/status unresolved_orders）。
  // 失败分流与 loadOrders 的 §M-9 口径一致：403 走 noteForbidden（停轮询落无权限面板）；
  // 其余失败（502 网关读失败 / 503 未接入）记入 pendingReviewError——**可见的失败态**，
  // 绝不清空清单冒充「没有待核对单」（清单为空是有资金安全含义的断言）。
  async function loadPendingReview() {
    // §MULTI-ACCT-B 批5：GET /api/qmt/pending-review **不在**放行的 11 条里（人工改判属运营），
    // 早退而不是发出去吃 403——轮询与 SSE 都经过这里，一处守卫覆盖全部触发源（§0929GATE-403 同族）。
    if (!adminReadsAllowed()) return
    // §P2-I：待核对清单是资金安全断言（清单为空＝"没有在途悬单"），旧轮次迟到把已改判完的
    // 一条又画回来，会让人重走一次人工改判；故同样纳入后到丢弃。
    const token = pendingGuard.begin()
    try {
      const r = await api.qmtPendingReview()
      if (pollingDeadRef.current) return // §M-6：失效后不回写
      if (pendingGuard.isStale(token)) return // §P2-I 后到的旧轮次整包丢弃
      setPendingReview(Array.isArray(r.orders) ? r.orders : [])
      setPendingReviewMeta({
        count: r.unresolved_count != null ? r.unresolved_count : (Array.isArray(r.orders) ? r.orders.length : 0),
        truncated: !!r.truncated,
        gateway_ts: r.gateway_ts || '',
      })
      setPendingReviewError('') // 成功即清错误态
    } catch (e) {
      if (!noteForbidden(e)) {
        // §F8-20261114：409 gateway_not_configured 是「未接入柜台」的配置态，不是查询失败——
        // 独立文案，避免把"没接实盘"渲染成"网关坏了"。
        if (e && (e.code === 'gateway_not_configured' || e.status === 409)) {
          setPendingReviewError('该账号未接入柜台网关（未启用实盘或未填 gateway_url）')
        } else {
          setPendingReviewError(e && e.message ? String(e.message) : '待核对清单查询失败（网络/服务异常）')
        }
      }
    }
  }

  // §0925EVE-W3-G 人工改判一条待核对委托：released=柜台确无此单（删占位解锁）/
  // settled=柜台有此单（占位改写正常终态）。confirmDialog 二次确认后转发网关；
  // 后端每次尝试都落 opslog 审计行（特权人工改判），本操作永不重发订单。
  async function confirmPendingOrder(row, decision) {
    if (confirmBusy) return
    const anchor = row.signal_id || '(缺锚点)'
    const msg = decision === 'released'
      ? `人工改判「柜台确无此单」→ 删除待核对占位、解锁该信号（不重发任何订单）。\n\n信号: ${anchor}\n委托: ${row.code || '-'} ${row.side || '-'} ${row.qty || 0} 股\n创建: ${row.created_at || '-'}\n\n前提：你已在券商/柜台侧核实该委托不存在。此操作将记入审计日志。确认执行？`
      : `人工改判「柜台已有此单」→ 待核对占位改写为正常终态（默认已撤，不重发）。\n\n信号: ${anchor}\n委托: ${row.code || '-'} ${row.side || '-'} ${row.qty || 0} 股\n创建: ${row.created_at || '-'}\n\n前提：你已在券商/柜台侧核实该委托存在。此操作将记入审计日志。确认执行？`
    if (!(await confirmDialog(msg, '待核对委托人工改判'))) return
    setConfirmBusy(true)
    try {
      const r = await api.qmtOrderConfirm({ wire_ref: row.signal_id, decision })
      MessagePlugin.success(decision === 'released'
        ? `已删除待核对占位并解锁信号 ${anchor}（可重新下单）`
        : `占位已转正常终态（${(r && r.status) || '已撤'}），同信号再下单走幂等返回`)
      await loadPendingReview()
      await loadOrders() // 委托卡同步刷新：settled 改写的是同一批账本行
    } catch (e) {
      // 网关拒绝/传输失败都如实回显（改判没有发生），不静默、不重试
      MessagePlugin.error('人工改判失败：' + (e && e.message ? e.message : e))
    } finally {
      setConfirmBusy(false)
    }
  }

  // §U-2/§WS-B 交割单三方对账（report_only 仅比对）：拉券商交割单↔本地账本，差异落库并告警。
  async function runSettle(mode = 'report_only') {
    if (settleBusy) return
    setSettleBusy(true)
    try {
      const r = await api.qmtSettle({ mode })
      // §OPS-MATURITY ④：本轮是否因对账实质差异自动停单 + 顺带撤销的在途委托笔数。
      // 缺省（未开 settle_diff_auto_halt）恒 false，界面据此不显示停单横幅。
      setSettle({
        result: r && r.diff ? r.diff : null,
        ok: true,
        mode,
        autoHalted: !!(r && r.auto_halted),
        autoCancelled: (r && r.auto_cancelled) || 0,
      })
      MessagePlugin.success('对账完成')
      await loadSettleHistory()
    } catch (e) {
      MessagePlugin.error('对账失败：' + (e && e.message ? e.message : e))
    } finally {
      setSettleBusy(false)
    }
  }

  // 对账历史（最近差异快照）
  async function loadSettleHistory() {
    // §MULTI-ACCT-B 批5：GET /api/qmt/settle/history（交割单三方对账历史）属运营面，早退。
    if (!adminReadsAllowed()) return
    try {
      const h = await api.fetchQMTSettleHistory()
      if (h && Array.isArray(h.diffs)) setSettle((s) => ({ ...(s || {}), history: h.diffs }))
    } catch (e) { noteForbidden(e) } // §M13：/api/qmt/settle/history 亦在 adminMiddleware 下
  }

  // §QMT-DUAL 切换网关 active 通道（xt=miniQMT兼容主路径 / queued=QMT内置桥兜底）。
  // 切换执行路径属高危操作：二次确认后调用后端（仅 admin），成功后刷新状态。
  async function switchBrokerTo(target) {
    if (switchingBroker) return
    if (broker && broker.broker === target) return  // 已在该通道，无需切换
    const targetName = target === 'queued' ? 'QMT桥(兜底)' : 'miniQMT(兼容)'
    if (!(await confirmDialog(
      `确认将实盘执行路径切换为「${targetName}」？\n切换后新订单将走该通道；切回需再次手动操作。`,
      '切换执行通道',
    ))) return
    setSwitchingBroker(true)
    try {
      // 调用后端切换接口（仅 admin），成功后刷新状态
      await api.switchQMTBroker(target)
      MessagePlugin.success(`已切换为${targetName}`)
      await loadBroker()
    } catch (e) {
      MessagePlugin.error('切换失败：' + (e && e.message ? e.message : e))
    } finally {
      setSwitchingBroker(false)
    }
  }

  // 标记战法开关被改动
  function markStrategyDirty() { setStrategyDirty(true) }

  // 通用保存：回写指定字段到后端，成功提示并重新拉取配置。
  // 失败时除提示外，还回滚到后端真实配置——否则界面显示与实际不一致，
  // 刷新/切tab重新挂载后配置"跳回"，造成开关丢了的现象。
  async function patch(fields, okTip) {
    // §0926E2E-17d：成员会话（forbidden 已由 403 锤实）不再向 admin 写端点发起保存——
    // 控件同步已灰化，这里是逻辑层的第二道闸（防键盘可达/将来漏标的调用点）。
    if (forbidden) { MessagePlugin.warning(ADMIN_ONLY_HINT); return }
    setSaving(true)
    try {
      await api.updateQMTConfig(fields)
      MessagePlugin.success(okTip || '已保存')
      await loadConfig(true) // §UAT-D3 保存成功=用户输入即服务端权威值，强制回填（清脏位）
    } catch (e) {
      MessagePlugin.error('保存失败：' + (e && e.message ? e.message : e))
      try { await loadConfig() } catch (_) {}
    } finally {
      setSaving(false)
    }
  }

  // 切换执行模式：点击立即保存到后端（全自动需二次确认），不再依赖"保存"按钮
  async function saveMode(mode) {
    if (saving) return
    if (mode === 'auto' && !(await confirmDialog('确认切换为「全自动」？信号将不经人工确认直接下单（受熔断/纪律约束）。', '切换全自动'))) return
    setFormUser((f) => ({ ...f, mode }))
    await patch({ mode }, mode === 'auto' ? '已切换为全自动' : '已切换为手动确认')
  }

  // 切换委托价格：点击立即保存到后端
  async function savePriceType(priceType) {
    if (saving) return
    setFormUser((f) => ({ ...f, price_type: priceType }))
    await patch({ price_type: priceType }, '委托价格已保存')
  }

  // 切换自动卖出：点击立即保存到后端
  async function saveAutoSell(v) {
    if (saving) return
    setFormUser((f) => ({ ...f, auto_sell: v }))
    await patch({ auto_sell: v }, v ? '已开启自动卖出' : '已关闭自动卖出')
  }

  // 保存实盘总开关：直接保存（不再用阻塞式二次确认，避免“开关一拨就弹回关闭”）。
  // 启用后下发真实交易指令属高危操作，故用非阻塞告警提示用户确认网关地址正确。
  // English: save immediately (no blocking confirm that could snap the switch back);
  // a non-blocking warning reminds the admin that enabling routes real orders to the gateway.
  async function saveSwitches(v) {
    if (saving) return
    await patch(
      { enabled: v },
      v
        ? '实盘链路启用已提交：将按下方参数向广州网关下发真实交易指令，待交易时段生效'
        : '实盘链路停用已提交，待交易时段生效',
    )
  }

  // §GOLD-ACCOUNT-SWITCH：账号级黄金实盘开关。它只表达"本账号想开"；
  // 是否真放行还要过平台白名单（form.gold_live_approved，只读回显），两把锁缺一不放行。
  // 白名单写面在 /api/config/runtime 且仅平台运营者可写，本页不提供越权入口。
  async function saveGoldLive(v) {
    if (saving) return
    setFormUser((f) => ({ ...f, gold_live_enabled: v }))
    await patch(
      { gold_live_enabled: v },
      v
        ? '黄金实盘账号开关已开启；是否放行还取决于平台白名单'
        : '黄金实盘账号开关已关闭',
    )
  }

  // 保存网关连接参数（网关地址/心跳超时/Token）；模式与价格已改为点击即存，不再随此保存
  async function saveExec() {
    const fields = {
      gateway_url: form.gateway_url, miss_heartbeat_sec: form.miss_heartbeat_sec,
    }
    if (tokenInput) fields.token = tokenInput
    await patch(fields, '网关连接参数已保存')
  }

  // 保存仓位纪律（最大持仓/单票金额/初始资金/日买笔数上限/日预算/单笔金额绝对帽/
  // 最低买入价与单笔成交额两闸/卖出延持上限——owner 2026-10-12 裁决）
  async function saveCaps() {
    await patch({
      max_positions: form.max_positions, fixed_amount: form.fixed_amount,
      initial_capital: form.initial_capital, daily_max_buys: form.daily_max_buys,
      daily_budget_amount: form.daily_budget_amount, max_order_amount: form.max_order_amount,
      min_buy_price: form.min_buy_price, min_order_amount: form.min_order_amount,
      max_extends: form.max_extends,
    }, '仓位纪律已保存')
  }

  // 保存战法白名单与自定义金额/预算：全部开启时传空数组表示不设白名单（含因子/形态战法）
  async function saveStrategies() {
    // 2026-12-16 §7.5.1：全选发显式全集（不再发 []）；全不选拦住"至少保留一项"
    const values = strategyList.filter((s) => strategyOn[s.id]).map((s) => s.id)
    if (values.length === 0) {
      window.alert('至少保留一项战法开关')
      return
    }
    const amounts = {}
    for (const v of strategyList) {
      const n = parseFloat(amountsInput[v.id])
      if (!Number.isNaN(n) && n > 0) amounts[v.id] = n
    }
    const allocs = {}
    for (const v of strategyList) {
      const a = parseFloat(allocInput[v.id])
      if (!Number.isNaN(a) && a > 0) allocs[v.id] = a
    }
    return patch(
      { strategies: values, strategy_amounts: amounts, strategy_allocs: allocs },
      '战法开关、仓位与资金分配已保存',
    )
  }

  // 挂载副作用：依赖数组 []——仅在首次挂载执行一次，后续刷新由下方兜底定时器 + SSE 事件
  // 双通道驱动（四类定时器 60s 兜底、qmt_report 等事件即时刷新，§0926E2E-17A）；
  // 卸载时统一清除，避免内存泄漏与重复请求。
  // 配置加载失败在调用处 catch 提示，不阻塞轮询。
  // §M13 补充：forbidden 语义由 noteForbidden() 在任一 admin 端点回 403 时触发——
  // 它会调用与卸载清理同一个 stopPolling()，所以"成员停在页面被 403 灌 opslog"这条路被掐断；
  // 定时器句柄统一在这里赋值，回调里的清理只认句柄，不存在"清了旧的留下新的"竞态。
  useEffect(() => {
    // §M-6（2026-09-22 修复批）StrictMode 双挂载兼容：React 18 dev 下 effect 会
    // mount→cleanup→remount 同实例跑一遍，cleanup 走 stopPolling 把 pollingDeadRef 置了 true；
    // 第二次挂载必须在这里复位，否则整页轮询被自己的止血标志锁死。
    pollingDeadRef.current = false
    // §SHORT-4 做空开关与融券池状态探测（开关与模拟盘 short_book.enabled）
    // §M-6（2026-09-22 修复批）：两个挂载期拉取的 catch(()=>{}) 改为参与 noteForbidden 判定——
    // 403 是权限信号（应停轮询落无权限面板），旧实现直接吞掉；非 403（500/503）仍静默降级，
    // noteForbidden 内按状态码分流，绝不会被服务异常误判成无权限。
    // English: §M-6 — the swallowed catches now feed noteForbidden (status-code based), so a 403
    // halts polling; any non-403 error still degrades silently and cannot fake "forbidden".
    // 这两条挂在 authMiddleware 下（成员同样可读），因此**不参与** §0929GATE-403 的预过滤。
    api.fetchShortStatus().then((r) => { if (!pollingDeadRef.current) setShortEnabled(!!r.short_enabled) }).catch((e) => { noteForbidden(e) })
    api.fetchPaperState().then((r) => { if (!pollingDeadRef.current) setShortPoolOn(!!(r.short_book && r.short_book.enabled)) }).catch((e) => { noteForbidden(e) })
    // §0929GATE-403：只读链路按权限位决定是否拉起（零权限位成员直接落无权限面板，零请求）。
    // 判据只有这一个入口（startAdminReads），不在定时器回调里各写一份——两处判据分叉
    // 就是"有时加载有时不加载"的哑故障形态。
    // §MULTI-ACCT-B 批5：入口判据从 adminReadsAllowed 换成 liveReadsAllowed（含 quant_trade）；
    // 运营专属的三条腿（待核对/对账历史/通道态）在各自 loader 内按 adminReadsAllowed 再早退，
    // 所以"进得来页"与"看得见运营面"是两道独立闸，不是一句 isAdmin。
    if (liveReadsAllowed()) {
      startAdminReads()
    } else {
      setForbidden(true)
    }
    // 卸载时清除定时器，防止内存泄漏与重复请求（§M13：与 forbidden 停用共用同一清理函数）
    return () => { stopPolling() }
  }, [])

  // 执行模式 / 委托价格 的分段切换按钮样式工厂：active 为当前选中项（高饱和蓝，避免选中态过浅）
  const segBtn = (active) => ({
    marginRight: 8,
    padding: '5px 14px', borderRadius: 6, fontSize: 13, cursor: 'pointer',
    border: active ? '1px solid #1d4ed8' : '1px solid #cfd9ec',
    color: active ? '#ffffff' : 'var(--app-text-2)',
    background: active ? 'var(--td-brand-color)' : 'transparent',
    fontWeight: active ? 600 : 400,
  })

  // §0926E2E-17d 成员可见 admin 入口灰化：本页写侧端点全在 adminMiddleware 下，
  // 成员会话（noteForbidden 已被任一 403 置位 forbidden）此前仍能看到可点的开关与保存按钮——
  // 点了必 403（§M13 会止血，但"能点却必失败"本身就是缺陷，审计报告 §五-17 灰化条点名）。
  // 灰化≠删除：入口尺寸原样保留（读面板照常），只是按已锤实的 403 证据禁用并给出 tooltip 原因；
  // 管理员会话 forbidden 恒 false，一切行为与改前逐字节一致。
  const ADMIN_ONLY_HINT = '仅管理员可操作：当前账号对这些端点无权限（403）'
  // §MULTI-ACCT-B 批5：operatorOnly＝只持 quant_trade（进得了页，但运营专属面不适用）。
  // forbidden 与 operatorOnly 的区别必须留着不能合并：前者是"整页无权限"（隐藏数据、灰化全页），
  // 后者只灰化**通道切换**这一类运营动作——本页的其余写口（保存配置/紧急停止/撤自己的单）
  // 正是本批后端放行给 quant_trade 的，灰化它们等于把新位做成哑权限。
  const operatorOnly = !adminReadsAllowed()
  const operatorHint = '仅交易管理（trading_admin）可操作：当前账号的量化交易权限不含通道切换'
  const forbiddenHintProps = forbidden
    ? { disabled: true, title: ADMIN_ONLY_HINT, style: { opacity: 0.5, cursor: 'not-allowed' } }
    : {}
  // segBtnForbidden 给分段切换（span 形态按钮）用的样式补丁：禁指针+半透明，onClick 侧另有早退守卫。
  const segBtnForbiddenPatch = forbidden ? { pointerEvents: 'none', opacity: 0.5 } : {}

  // 分战法盈亏表列定义：realized_pnl 按涨跌配色渲染
  const byStrategyColumns = [
    { colKey: 'strategy', title: '战法', width: 140 },
    { colKey: 'buys', title: '买入额', width: 110 },
    { colKey: 'sells', title: '卖出额', width: 110 },
    {
      colKey: 'realized_pnl', title: '已实现盈亏', width: 120,
      cell: ({ row }) => <span style={{ color: pnlColor(row.realized_pnl) }}>{fmtMoney(row.realized_pnl)}</span>,
    },
    { colKey: 'trade_count', title: '笔数', width: 80 },
  ]

  // 成交流水表列定义：time 去掉 ISO 的 T 并截取至秒；side 买入红/卖出绿
  // §FILL-AMEND（2026-09-23）两处扩展：
  //   ① 方向列在已改判的行上额外标「原 X」——不标的话，运维按柜台回单核对时会看到
  //      "页面卖 / 回单买"却找不到差异来源，最容易二次改错；
  //   ② 末列「改判」是逐笔勘误入口（只提交待批准影子条目，批准才动账，见 FillAmendPanel）。
  const fillsColumns = [
    { colKey: 'time', title: '时间', width: 130, cell: ({ row }) => (row.traded_at || '').replace('T', ' ').slice(5, 19) },
    { colKey: 'code', title: '代码', width: 90 },
    // §0929FILL-NAME 名称列：账本（fills 表）本就没有股票名，这一列是前端按代码向本地股票池
    // 表问出来的**展示旁证**，只为让人工核对柜台回单时不必再拿代码反查名字。
    // 三条硬边界（与 store 侧负锁同源，改一处必须同时改另一处）：
    //   ① 名称不参与幂等锚（(order_id,traded_at,price,qty)+trade_id）——券商名称是自由文本，
    //      当锚用就会重演 §M4：同笔回报因两处名字不一致而判不出重复，账上多记一笔；
    //   ② 不参与任何金额/方向计算，也不进勘误提交体（提交仍只带 fill_id，锚由服务端从原始行读出）；
    //   ③ 查不到就显示「—」，不给空串、不猜——「没有名字」和"系统藏了名字"必须长得不一样。
    {
      colKey: 'name', title: '名称', width: 100,
      cell: ({ row }) => <span style={{ color: 'var(--app-faint)' }}>{fillNames[fillNameKey(row.code)] || '—'}</span>,
    },
    {
      colKey: 'side', title: '方向', width: 120,
      cell: ({ row }) => (
        <span>
          <span style={{ color: row.side === '买入' ? 'var(--app-up)' : 'var(--app-down)' }}>{row.side}</span>
          {row.amended && row.orig_side && row.orig_side !== row.side ? (
            <span style={{ fontSize: 11, color: 'var(--app-text-2)', marginLeft: 4 }} title={`勘误理由：${row.amend_reason || '—'}`}>原{row.orig_side}</span>
          ) : null}
        </span>
      ),
    },
    { colKey: 'price', title: '价格', width: 90 },
    { colKey: 'qty', title: '数量', width: 80 },
    { colKey: 'amount', title: '金额', width: 100, cell: ({ row }) => fmtCNY2(row.amount) },
    { colKey: 'strategy', title: '战法', width: 140, cell: ({ row }) => <span style={{ color: 'var(--app-text-2)' }}>{row.strategy}</span> },
    {
      colKey: 'amend', title: '操作', width: 90,
      cell: ({ row }) => (
        // 无 id 的行不给入口：改判只能按 fills.id 定位，自报锚点会造出匹配不到成交的死勘误
        row.id ? (
          <Button size="extra-small" variant="outline" onClick={() => setAmendTarget(row)}>
            {row.amended ? '已改判' : '改判'}
          </Button>
        ) : <span style={{ fontSize: 11, color: 'var(--app-muted-2)' }}>—</span>
      ),
    },
  ]

  // 渲染"总开关与执行方式"表单内容：总开关、执行模式、委托价格、自动卖出、心跳超时、网关地址、Token
  function renderExecForm() {
    // 实盘总开关：启用/停用实盘链路
    const masterSwitch = (
      <Form.FormItem label="实盘总开关">
        {syncing ? (
          <span style={{ fontSize: 13, color: 'var(--app-muted-2)' }}>同步中…</span>
        ) : (
          <ToggleSw checked={form.enabled} disabled={forbidden} onChange={(v) => { setFormUser({ ...form, enabled: v }); saveSwitches(v) }} />
        )}
        {/* 同步状态指示：红=加载失败（当前展示本地缓存），绿=已同步服务器 */}
        <span style={{ color: loadErr ? 'var(--app-up)' : 'var(--app-down)', fontSize: 11, marginLeft: 10 }}>
          {loadErr ? '⚠ 未同步服务器（下方为本地缓存，非真实状态）' : '已同步服务器 ✓'}
        </span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10, display: 'block', marginTop: 4 }}>
          关闭后引擎不再向网关传递任何信号/建议（纸面盘不受影响）
        </span>
      </Form.FormItem>
    )
    // §GOLD-ACCOUNT-SWITCH：黄金 ETF 实盘开关（账号级）。
    // 关键：只回显开关不够——两把锁的与必须同时可见，否则运营者开了开关却以为已放行。
    // 白名单由平台运营者在 /api/config/runtime 写入，本页只读展示，绝不提供越权入口。
    const goldSwitch = (
      <Form.FormItem label="黄金 ETF 实盘">
        <ToggleSw
          checked={!!form.gold_live_enabled}
          disabled={forbidden || syncing}
          onChange={(v) => saveGoldLive(v)}
        />
        <Tag theme={form.gold_live_approved ? 'success' : 'default'} variant="light-outline" style={{ marginLeft: 10 }}>
          {form.gold_live_approved ? '平台白名单已批' : '平台白名单未批'}
        </Tag>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, display: 'block', marginTop: 4 }}>
          两把锁同时打开才放行黄金 ETF 实盘：本账号开关 + 平台白名单（后者仅平台运营者可改）。
          未放行时黄金信号只进模拟盘与消息，不进真实委托。
        </span>
      </Form.FormItem>
    )
    // 执行模式：手动确认（每单前端确认）或全自动（信号直接下单）
    const execMode = (
      <Form.FormItem label="执行模式">
        <span style={{ ...segBtn(form.mode === 'manual'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => saveMode('manual')}>手动确认</span>
        <span style={{ ...segBtn(form.mode === 'auto'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => saveMode('auto')}>全自动</span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>点击立即生效并保存；手动=每单前端确认；自动=信号直接下单</span>
      </Form.FormItem>
    )
    // 委托价格：对手价（市价）或限价
    const priceType = (
      <Form.FormItem label="委托价格">
        <span style={{ ...segBtn(form.price_type === 'market'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => savePriceType('market')}>对手价</span>
        <span style={{ ...segBtn(form.price_type === 'limit'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => savePriceType('limit')}>限价</span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>点击立即生效并保存</span>
      </Form.FormItem>
    )
    // 自动卖出：自动模式下止损/清仓级建议自动全仓卖出
    const autoSell = (
      <Form.FormItem label="自动卖出">
        <ToggleSw checked={form.auto_sell} disabled={forbidden} onChange={(v) => { setFormUser({ ...form, auto_sell: v }); saveAutoSell(v) }} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>自动模式下止损/清仓级建议自动全仓卖出；止盈/减仓保持提醒</span>
      </Form.FormItem>
    )
    // §SHORT-4 做空战法自动卖出状态（决策②⑤）：开关与顶部全局做空开关同源；
    // 状态行提示触发条件（全自动+自动卖出）与模拟盘融券池开设情况。
    // English: §SHORT-4 bear-tactic auto-sell status — same source as the global short toggle;
    // shows the live execution gate (auto mode + auto_sell) and the paper margin-short pool state.
    const shortTactics = (
      <Form.FormItem label="做空战法">
        <ToggleSw checked={shortEnabled} onChange={async (v) => {
          try {
            const r = await api.toggleShort(v)
            setShortEnabled(!!r.short_enabled)
            MessagePlugin.success(r.short_enabled ? '做空已开启' : '做空已关闭')
          } catch (_) { MessagePlugin.error('做空开关切换失败') }
        }} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>
          持有个股命中做空战法（高位滞涨/放量破位/龙头断板/利好兑现砸盘）自动卖出
          {form.mode === 'auto' && form.auto_sell ? '（当前满足：全自动+自动卖出）' : '（需「全自动 + 自动卖出」才代执行，否则 P1 强提醒手动处理）'}
          {shortPoolOn ? '；模拟盘融券池已开设' : ''}
        </span>
      </Form.FormItem>
    )
    // 心跳超时：连续失联超过该值触发熔断暂停下单（30-3600秒）
    const heartbeat = (
      <Form.FormItem label="心跳超时(秒)">
        <Input style={{ width: 140 }} type="number" value={form.miss_heartbeat_sec} min={30} max={3600}
          onChange={(v) => setFormUser({ ...form, miss_heartbeat_sec: parseInt(v, 10) })} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>连续失联超过该值触发熔断暂停下单（30-3600）</span>
      </Form.FormItem>
    )
    // 网关地址配置
    const gatewayUrl = (
      <Form.FormItem label="网关地址">
        <Input style={{ flex: 1, minWidth: 240 }} value={form.gateway_url} placeholder="http://<网关主机>:8789"
          onChange={(v) => setFormUser({ ...form, gateway_url: v })} />
      </Form.FormItem>
    )
    // 鉴权Token配置：显示为脱敏形态，留空保持原值
    const tokenConfig = (
      <Form.FormItem label="鉴权Token">
        <Input style={{ flex: 1, minWidth: 240 }} type="password" value={tokenInput} placeholder={form.token_masked || '未设置'}
          onChange={(v) => setTokenInput(v)} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>显示为脱敏形态；留空表示保持原值不变</span>
      </Form.FormItem>
    )
    // 保存按钮
    const saveBtn = (
      <Form.FormItem>
        <Button theme="primary" onClick={saveExec} loading={saving} {...forbiddenHintProps}>保存网关参数</Button>
      </Form.FormItem>
    )
    return (
      <Form labelWidth={120} labelAlign="right">
        {/* 表单字段：主开关/执行模式/价格类型/自动卖出/心跳/网关URL/Token/保存 */}
        {masterSwitch}
        {goldSwitch}
        {execMode}
        {priceType}
        {autoSell}
        {shortTactics}
        {heartbeat}
        {gatewayUrl}
        {tokenConfig}
        {saveBtn}
      </Form>
    )
  }

  // 渲染仓位纪律参数网格：最大持仓数、单票金额、初始资金、日买笔数上限、日预算
  function renderPositionDiscipline() {
    // 最大持仓数：1-50，双端校验
    const maxPos = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>最大持仓数</label>
        <Input type="number" value={form.max_positions} min={1} max={50} onChange={(v) => setFormUser({ ...form, max_positions: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>1-50，双端校验；默认 budget_mode=dynamic 下不生效；把本账号口径切回 legacy 才生效</span>
      </div>
    )
    // 单票金额：每次买入投入金额
    const fixedAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单票金额(元)</label>
        <Input type="number" value={form.fixed_amount} min={0} step={500} onChange={(v) => setFormUser({ ...form, fixed_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>默认 budget_mode=dynamic 下由总资产×动态缩放决定；切回 legacy 才按固定金额</span>
      </div>
    )
    // 初始资金：用于仓位约束预检
    const initCap = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>初始资金(元)</label>
        <Input type="number" value={form.initial_capital} min={0} step={10000} onChange={(v) => setFormUser({ ...form, initial_capital: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>用于仓位约束预检</span>
      </div>
    )
    // 单日买入笔数上限：0=不设限，按当日【已成交】笔数计（2026-09-18 口径修正：未成交/被废的报单不占额度）
    const dailyBuys = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单日买入笔数上限</label>
        <Input type="number" value={form.daily_max_buys} min={0} onChange={(v) => setFormUser({ ...form, daily_max_buys: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=不设限，按当日已成交笔数计；默认 dynamic 下不生效；切回 legacy 才生效</span>
      </div>
    )
    // 单日买入预算：0=不设限，超出拒绝新买入
    const dailyBudget = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单日买入预算(元)</label>
        <Input type="number" value={form.daily_budget_amount} min={0} step={10000} onChange={(v) => setFormUser({ ...form, daily_budget_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=不设限；默认 dynamic 下不生效；切回 legacy 才生效</span>
      </div>
    )
    // §AUDIT-PM 2026-09-15 单笔金额绝对帽：0=关，手动/自动单统一封顶（保存即生效，不等开关队列）
    const maxOrderAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单笔金额绝对帽(元)</label>
        <Input type="number" value={form.max_order_amount} min={0} step={10000} onChange={(v) => setFormUser({ ...form, max_order_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=关；买卖双向封顶，防胖手误</span>
      </div>
    )
    // owner 2026-10-12 裁决：最低买入价闸——现价低于该值的杂毛股不做自动买入
    const minBuyPrice = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>最低买入价(元)</label>
        <Input type="number" value={form.min_buy_price} step={1} onChange={(v) => setFormUser({ ...form, min_buy_price: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认5元；负数=关闭本闸；杂毛低价股不买</span>
      </div>
    )
    // owner 2026-10-12 裁决：单笔最低成交额闸——股价×最终股数低于该值的碎单不做自动买入
    const minOrderAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单笔最低成交额(元)</label>
        <Input type="number" value={form.min_order_amount} step={500} onChange={(v) => setFormUser({ ...form, min_order_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认5000元；负数=关闭；默认 dynamic 下不再拒买；切回 legacy 才恢复该闸</span>
      </div>
    )
    // owner 2026-10-12 裁决：卖出延持次数上限——止损触线后战法喊买最多延持这么多次
    const maxExtends = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>卖出延持上限(次)</label>
        <Input type="number" value={form.max_extends} min={-1} step={1} onChange={(v) => setFormUser({ ...form, max_extends: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认2次；负数=不设上限；超限按无信号处置</span>
      </div>
    )
    return (
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(200px, 1fr))', gap: 12 }}>
        {/* 仓位纪律字段：最大持仓/单票金额/初始资金/日买笔数/日预算/单笔绝对帽/两把买入闸/延持上限 */}
        {maxPos}
        {fixedAmt}
        {initCap}
        {dailyBuys}
        {dailyBudget}
        {maxOrderAmt}
        {minBuyPrice}
        {minOrderAmt}
        {maxExtends}
      </div>
    )
  }

  // 渲染战法开关列表：按类型分组，每项含名称、ID、自定义金额、准入开关
  function renderStrategyGroups() {
    if (strategyGroups.length === 0) {
      return <div style={{ color: 'var(--app-text-2)', fontSize: 13, padding: '8px 2px' }}>暂无可用战法</div>
    }
    // 渲染单个战法组：标题 + 战法项列表
    function renderGroup(grp) {
      // 战法组标题：蓝色左边框 + 类型名称
      const groupTitle = (
        <div style={{ fontSize: 13, fontWeight: 700, color: 'var(--td-brand-color)', margin: '4px 0 6px', paddingLeft: 4, borderLeft: '3px solid #1d4ed8' }}>
          {grp.label}
        </div>
      )
      // 渲染单个战法项：名称+ID、自定义金额输入、日预算分配输入、准入开关
      function renderItem(s) {
        return (
          <div key={s.id} style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, padding: '9px 4px', borderBottom: '1px solid #ededed' }}>
            {/* 战法名称+ID */}
            <div>
              <div style={{ fontSize: 13, color: 'var(--app-text)' }}>
                {s.name}
                {s.carrier_supported === false && (
                  <span data-testid="strategy-carrier-unsupported"
                        title="载体（QMT 内置策略）未实现该战法：开关只影响云端模拟盘，盒上不会下单"
                        style={{ marginLeft: 6, fontSize: 10, padding: '1px 5px',
                                 borderRadius: 3, background: '#fff4e5', color: '#a15c00' }}>
                    载体未支持
                  </span>
                )}
              </div>
              <div style={{ fontFamily: 'monospace', fontSize: 11, color: 'var(--app-text-2)', marginTop: 2 }}>{s.id}</div>
            </div>
            {/* 金额输入+日预算分配输入+开关：单次金额、日预算上限、开关控制准入状态 */}
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, flex: 1, justifyContent: 'flex-end' }}>
              <Input style={{ width: 80 }} type="number" min={0} step={500} value={amountsInput[s.id] ?? ''} placeholder="全局"
                onChange={(v) => setAmountsInput({ ...amountsInput, [s.id]: v })} />
              <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>元/次</span>
              <Input style={{ width: 80 }} type="number" min={0} step={1000} value={allocInput[s.id] ?? ''} placeholder="不限"
                onChange={(v) => setAllocInput({ ...allocInput, [s.id]: v })} />
              <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>元/日</span>
              <ToggleSw checked={!!strategyOn[s.id]} onChange={(v) => { setStrategyOn({ ...strategyOn, [s.id]: v }); markStrategyDirty() }} />
            </div>
          </div>
        )
      }
      return (
        <div key={grp.kind} style={{ marginBottom: 14 }}>
          {groupTitle}
          {/* 渲染该分组下所有策略项（含开关/阈值/手续费配置） */}
          {grp.items.map(renderItem)}
        </div>
      )
    }
    return strategyGroups.map(renderGroup)
  }

  // 渲染盈亏汇总指标卡：总盈亏、已实现、浮动盈亏、成交笔数、胜负统计
  function renderSummaryCards() {
    // 总盈亏指标卡
    const totalPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.total_pnl) }}>{fmtMoney(trades.summary.total_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>总盈亏</div>
      </div>
    )
    // 已实现盈亏指标卡
    const realizedPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.realized_pnl) }}>{fmtMoney(trades.summary.realized_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>已实现</div>
      </div>
    )
    // 浮动盈亏指标卡
    const unrealizedPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.unrealized_pnl) }}>{fmtMoney(trades.summary.unrealized_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>浮动盈亏</div>
      </div>
    )
    // 成交笔数指标卡
    const tradeCount = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: 'var(--app-text)' }}>{trades.summary.trade_count}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>成交笔数</div>
      </div>
    )
    // 卖出胜负统计卡
    const winLoss = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: 'var(--app-text)' }}>{trades.summary.wins}胜 / {trades.summary.losses}负</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>卖出胜负</div>
      </div>
    )
    return (
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(120px, 1fr))', gap: 10, marginBottom: 12 }}>
        {totalPnl}
        {realizedPnl}
        {unrealizedPnl}
        {tradeCount}
        {winLoss}
      </div>
    )
  }

  // §REAL-TCA（2026-12-11 ITEM-③）当日成交 TCA 读数行：买/卖中位滑点 bp、90 分位、信号→成交延迟。
  // 三条纪律（与后端 RealTCA 的指针字段配合，缺一不可）：
  //   ① bp 方向：买贵为正、卖便宜为正（与后端 SlippageCalib 同向，前端不许再翻符号）；
  //   ② priced===0 ⇒ **不显示 0.00 bp**，而显示「今日无可用信号价样本」——0 bp 会被误读成完美成交；
  //   ③ 缺某个字段（后端 omitempty）⇒ 该格显示「—」，绝不 Number(undefined) 变 0。
  // English: render today's real TCA row; never show 0.00 bp when priced===0 (would read as perfect fills).
  function renderTCA() {
    const tca = trades && trades.tca
    if (!tca) return null
    // 买卖滑点用带符号的 bp 文案；undefined/null 一律「—」。
    const bpCell = (v) => (v == null ? '—' : `${v >= 0 ? '+' : ''}${Number(v).toFixed(2)} bp`)
    const secCell = (v) => (v == null ? '—' : `${Number(v).toFixed(1)} s`)
    return (
      // TDesign Card 不透传 data-*，用原生 div 承载 testid（e2e/用例定位锚）。
      <div data-testid="qmt-tca" style={{ marginBottom: 12, padding: 10, borderRadius: 8, border: '1px solid #eef0f3', background: 'var(--app-surface-2)' }}>
        <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 6 }}>
          今日成交质量（TCA）· 买 {tca.buys ?? 0} 笔 / 卖 {tca.sells ?? 0} 笔 · 参与 {tca.priced ?? 0} 笔{tca.skipped ? ` · 缺信号价跳过 ${tca.skipped} 笔` : ''}
        </div>
        {tca.priced ? (
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(130px, 1fr))', gap: 8, fontSize: 12 }}>
            <div>买入滑点中位：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.buy_med_bps)}</b></div>
            <div>买入滑点 P90：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.buy_p90_bps)}</b></div>
            <div>卖出滑点中位：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.sell_med_bps)}</b></div>
            <div>卖出滑点 P90：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.sell_p90_bps)}</b></div>
            <div>信号→成交延迟中位：<b style={{ fontFamily: 'monospace' }}>{secCell(tca.median_latency_s)}</b></div>
          </div>
        ) : (
          // 无可用样本：明确说是"没读数"而不是"0 滑点"（与后端指针缺席口径一致）。
          <div style={{ fontSize: 12, color: 'var(--app-text-2)' }}>今日无可用信号价样本——成交缺少信号价，TCA 暂不计算（不代表 0 滑点）</div>
        )}
      </div>
    )
  }

  /* 渲染链路状态卡：实盘启用态/运行模式、网关地址、熔断、下行探测心跳、上行回报新鲜度、
     §QMT-DUAL 执行路径（xt=miniQMT兼容 / queued=QMT桥兜底）与二次确认切换。数据来自 10s 轮询的 state 与 broker。
     English: render the link-status card — enabled/mode, gateway, circuit-breaker, downlink probe,
     uplink report freshness, and the §QMT-DUAL active path with a guarded (confirm-in-switchBrokerTo) switch. */
  function renderChainStatusCard() {
    // 首轮轮询未到达：state 为 null，显示占位避免读取未定义字段
    if (!state) {
      return (
        <Card title="链路状态" style={{ marginBottom: 14 }}>
          <span style={{ fontSize: 13, color: 'var(--app-muted-2)' }}>链路状态加载中…（§0926E2E-17A：SSE 事件驱动 + 60s 兜底轮询）</span>
        </Card>
      )
    }
    // 单行信息条目：固定宽标签 + 值（用函数返回 JSX，避免在渲染函数内定义组件导致子树反复重挂载）
    const row = (k, node) => (
      <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8, padding: '7px 0', borderBottom: '1px solid var(--app-border)', fontSize: 13 }}>
        <span style={{ width: 92, flexShrink: 0, color: 'var(--app-text-2)' }}>{k}</span>
        <span style={{ flex: 1, minWidth: 0, wordBreak: 'break-all' }}>{node}</span>
      </div>
    )
    // 运行模式中文标签（auto/manual，未知值原样展示）
    const modeLabel = state.mode === 'auto' ? '全自动' : (state.mode === 'manual' ? '手动确认' : (state.mode || '—'))
    // 熔断：已熔断展示红 Tag + 原因/时间，正常展示绿 Tag
    const breaker = state.tripped ? (
      <>
        <Tag theme="danger">已熔断</Tag>
        <span style={{ fontSize: 12, color: 'var(--app-up)', marginLeft: 8 }}>
          {state.trip_reason || '原因未知'}{state.trip_at ? `（${state.trip_at}）` : ''}
        </span>
      </>
    ) : <Tag theme="success">正常</Tag>
    // 下行探测（quant→gateway 连通性）：在线态 + 延迟 + 最近探测时间。
    // 零值时间戳（0001-…/缺失）= 引擎自启动还没探过测（探测只在连续竞价窗口跑，
    // 见 scoring_loop pushRealAdvice 的 IsContinuousTrade 门——桥心跳由 QMT tick 驱动，
    // 盘前/竞价/午休静默属正常，计入失联会每天误熔）——休市属正常，
    // 不能报"失联"（与真断线告警混淆）。
    const probeNever = !state.last_probe_at || String(state.last_probe_at).startsWith('0001-')
    const probe = (
      <span style={{ fontSize: 12 }}>
        {probeNever
          ? <Tag theme="default" title="下行探测仅在连续竞价时段（9:30-11:30 / 13:00-14:57）运行；休市/刚重启后无探测记录属正常">休市未探测</Tag>
          : (state.last_probe_ok ? <Tag theme="success">连通</Tag> : <Tag theme="danger">失联</Tag>)}
        {!probeNever && typeof state.last_latency_ms === 'number' ? <span style={{ marginLeft: 8 }}>延迟 {state.last_latency_ms}ms</span> : null}
        {!probeNever && state.last_probe_at ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>· {state.last_probe_at}</span> : null}
      </span>
    )
    // 上行回报（gateway→quant 心跳/成交回执）新鲜度
    const report = state.last_report_at ? (
      <span style={{ fontSize: 12 }}>
        最近 {state.last_report_at}
        {state.last_report_kind ? <span style={{ color: 'var(--app-text-2)' }}>（{state.last_report_kind}）</span> : null}
      </span>
    ) : <span style={{ fontSize: 12, color: 'var(--app-text-2)' }}>暂无回报（非交易时段属正常）</span>
    // §QMT-DUAL 执行路径：双通道在线态 + active 高亮 + 切换按钮（switchBrokerTo 内含二次确认，防误切）
    const active = broker && broker.broker === 'queued' ? 'queued' : 'xt'
    const path = (
      <span style={{ fontSize: 12, display: 'inline-flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
        <Tag theme={active === 'xt' ? 'primary' : 'default'}>miniQMT兼容{broker && broker.xt_connected ? ' ●' : ' ○'}</Tag>
        <Tag theme={active === 'queued' ? 'primary' : 'default'}>QMT桥兜底{broker && broker.queued_connected ? ' ●' : ' ○'}</Tag>
        <Button size="xs" variant="outline" theme="warning" loading={switchingBroker} disabled={active === 'xt' || forbidden || operatorOnly} title={forbidden ? ADMIN_ONLY_HINT : (operatorOnly ? operatorHint : undefined)} onClick={() => switchBrokerTo('xt')}>切到 miniQMT</Button>
        <Button size="xs" variant="outline" theme="warning" loading={switchingBroker} disabled={active === 'queued' || forbidden || operatorOnly} title={forbidden ? ADMIN_ONLY_HINT : (operatorOnly ? operatorHint : undefined)} onClick={() => switchBrokerTo('queued')}>切到 QMT桥</Button>
        <span style={{ color: 'var(--app-text-2)' }}>当前：{active === 'queued' ? 'QMT桥兜底' : 'miniQMT兼容'}</span>
        {/* §LEG-CONTRACT-GATE 读面上屏（11-03）：契约三读数是指纹门禁的"报"那一半——
            朋友只持 quant_trade 时，"我这台腿是不是只报不接单"只能从这里看见。
            三态必须各给一句：键缺席=这版网关没发这个字段（**不许**当成"契约没问题"，
            §0925EVE-W3-E 的"读不到不装已知"），false=只拒 /order /cancel 不碰健康线与熔断。 */}
        {broker && broker.ok === true && (broker.contract_ok === true
          ? <Tag theme="success">契约相符{broker.gateway_version ? `（${broker.gateway_version}）` : ''}</Tag>
          : broker.contract_ok === false
            ? <Tag theme="danger">契约不符：只报不接单，需升版后重启</Tag>
            : <Tag theme="default">契约未上报（该网关未发此字段）</Tag>)}
      </span>
    )
    return (
      <Card title="链路状态" style={{ marginBottom: 14 }}>
        {/* 实盘链路行：启用态 + 运行模式 */}
        {row('实盘链路', <>
          {state.enabled ? <Tag theme="success">已启用</Tag> : <Tag theme="default">未启用</Tag>}
          <span style={{ fontSize: 12, color: 'var(--app-text-2)', marginLeft: 8 }}>模式：{modeLabel}</span>
          {/* §EXT-BRAIN-1104：外脑档位贴在实盘链路行（紧跟上面的启用态与下面的熔断行）。
              它和熔断是两件事——熔断=钱的安全闸，外脑=引擎还有没有手——但值班要能一眼分开，
              所以不复用 breaker 那句。档 0/1（没配网关 / 通道正常）时组件返回 null，
              健康态一行字都不多，今天这条行的渲染形状不变。 */}
          <span style={{ marginLeft: 8 }}><ExternalBrainTag code={state.external_brain} /></span>
        </>)}
        {/* 网关地址行：广州单机网关 URL */}
        {row('网关地址', state.gateway_url || '—')}
        {/* 熔断行：健康探测触发的自动熔断（与 kill-switch 人工紧急停止相互独立） */}
        {row('熔断', breaker)}
        {/* §M12-A（2026-09-22）资金三态横幅：口径不可得（对账回报超30分钟/未接账本）时自动买入
            已 fail-close 暂停——不提示的话运维侧只会看到"没有买入"，容易误判成没有信号。
            English: §M12-A banner — auto-buy is fail-closed while the cash basis is stale/unknown. */}
        {/* §MANUAL-SYNC（2026-10-28）资金快照行：恒显示最近值与快照时刻——资金/持仓已 10s 一采，
            只给「过期」横幅会让「没变化」与「没更新」分不清；cash_at 为空（未接账本/读失败）时不出时刻。
            English: always render the cash basis with its snapshot timestamp so a static value is not
            mistaken for a stalled feed; cash_at is omitted when the ledger is unavailable. */}
        {row('可用资金', <span style={{ fontSize: 12 }}>
          {state.cash_stale ? <Tag theme="warning">口径不可得</Tag> : null}
          <span style={{ marginLeft: 8, color: 'var(--app-up)' }}>{Number(state.cash || 0).toFixed(2)}</span>
          {state.cash_stale
            ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>对账回报过期，自动买入已暂停（手动下单不受影响）</span>
            : null}
          {state.cash_at
            ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>快照 {String(state.cash_at).slice(11, 19)}</span>
            : null}
        </span>)}
        {/* §U-2 kill-switch（人工紧急停止）状态与入口：置位=拒绝一切新单+撤销在途委托，立即生效 */}
        {row('紧急停止', <>
          {halted ? <Tag theme="danger">已置位</Tag> : <Tag theme="success">未启用</Tag>}
          <Button
            size="xs" variant="outline"
            theme={halted ? 'success' : 'danger'}
            loading={killBusy}
            disabled={forbidden}
            title={forbidden ? ADMIN_ONLY_HINT : undefined}
            onClick={toggleKillSwitch}
            style={{ marginLeft: 10, ...(forbidden ? { opacity: 0.5, cursor: 'not-allowed' } : {}) }}
          >
            {halted ? '解除停止' : '紧急停止'}
          </Button>
          <span style={{ fontSize: 11, color: 'var(--app-text-2)', marginLeft: 8 }}>
            {halted ? '当前拒绝一切下单（自动+手动）' : '立即拒绝一切新下单并对在途未成交委托发出撤单请求（待交易所确认）'}
          </span>
        </>)}
        {row('下行探测', probe)}
        {row('上行回报', report)}
        {/* §FRIEND-LEG-READ（11-03 owner 裁）：这一行改成**按 liveReadsAllowed 渲染**——
            GET /api/qmt/broker 已对 quant_trade 开放（它按请求者取自己那台网关），朋友需要看得见
            自己的通道态与契约读数。批5 那版整行隐藏是当时权限面下的正确取舍（读不到还画"○○"
            就是编造），不是缺陷。切换按钮仍锁 trading_admin：disabled + operatorHint。 */}
        {liveReadsAllowed() && row('执行路径', path)}
      </Card>
    )
  }

  // §U-2 委托可撤状态集（未成交/在途形态）；终态（已成/已撤/部撤/废单/发送失败）不显示撤单按钮
  // §CANCEL-STATE（2026-10-28）：**「撤单中」刻意不在此集合**——撤单请求已发出但交易所尚未
  // 确认，再点一次只是重复发撤单（交易所会拒），反而把"已请求"与"已撤成"两个事实搅在一起。
  // 该行要等交易所回报或委托表快照推进到 已撤/部撤/已成（或 §CANCEL-REJECT 退回已报）才恢复可撤。
  const CANCELABLE = new Set(['已报', '部成', '已报待撤', '部成待撤'])
  // 委托状态 Tag 配色：终态绿/灰，在途蓝；「撤单中」用橙（等待交易所确认，非终态）
  const orderTagTheme = (st) => (
    st === '已成' ? 'success'
      : (st === '已撤' || st === '部撤' || st === '废单' || st === '发送失败') ? 'danger'
        : (st === '撤单中' || st === '已报待撤' || st === '部成待撤') ? 'warning'
          : 'primary'
  )
  // §CANCEL-STATE 撤单请求留痕：把"何时、谁（manual/sweep/halt）发的撤单请求"挂在状态标签上，
  // 操作者据此区分"我撤的、等确认"与"系统例行撤的、也在等确认"，不必翻日志。
  // §TRADE-CARD（2026-11-05）补两档来源，并把旧的 sweep 文案收窄成它真正的含义：
  //   - signal_gone  信号消失即撤（买入挂单跟着信号走，宽限秒数在 qmt.signal_gone_cancel_sec）
  //   - close_sweep  收盘清单（每天到点清场，与"这单挂太久"是两件不同的事）
  // 缺这两档时 unknown 分支会把英文原值直接顶到屏上——运维看到的是键名而不是人话。
  const cancelTraceText = (row) => {
    const at = String(row.cancel_requested_at || '').replace('T', ' ').slice(0, 19)
    const src = String(row.cancel_source || '')
    if (!at && !src) return ''
    // §BUY-REPRICE（2026-11-05）加 vwap_reprice 一档：撤它是为了按新的市场参考价重挂，
    // 不是"不想要这笔仓"。缺这档时新来源会以英文原值顶到屏上，运维得自己去猜。
    const who = { manual: '手动', sweep: '例行超时撤单', halt: '紧急停止', gateway: '网关回报', signal_gone: '信号消失即撤', signal_reversed: '信号反转即撤', close_sweep: '收盘清单', vwap_reprice: 'VWAP 改价重挂' }[src] || src
    return `撤单请求：${at}${who ? '（来源：' + who + '）' : ''}${row.cancel_reason ? ' 原因：' + row.cancel_reason : ''}`
  }

  /* §U-2 渲染"当日委托"卡：order_id/代码/方向/价格/数量/状态 + 未成交行的撤单按钮。
     数据 10s 轮询（与链路状态同频）；成交推进依赖网关回报（order 事件单调状态机 §R4-4）。 */
  function renderOrdersCard() {
    const cols = [
      { colKey: 'order_id', title: '委托号', width: 140, cell: ({ row }) => (
        <span style={{ fontSize: 12 }}>
          {row.order_id}
          {/* §MANUAL-SYNC：券商 App 手动单以 ext:<委托号> 落账（网关从柜台委托表同步），
              标记出来避免和系统单混淆；例行自动撤单不碰它们，紧急停止仍会全撤。 */}
          {/* §G-2（2026-12-16）：过渡口径——「手动」只标"ext: 且备注里反解不出战法标签"的行
              （载体单同样是 ext:，但 signal_label 非空时不再被误标成手动）；真判据是导出里的
              「委托来源」字段，留给下一批动信封契约时做。 */}
          {String(row.signal_id || '').startsWith('ext:') && !row.signal_label
            ? <Tag size="small" theme="warning" style={{ marginLeft: 4 }}>手动</Tag>
            : null}
          {/* §SUBSCRIPTION（2026-11-01 裁决 7）：申购类委托行**要能看见，不隐藏**，只标注。
              券商 App 里的新股/新债申购也会被列进当日委托表（qty/price 常为 0），
              标出来是为了"这行不是系统漏撤的在途单"，而不是把它藏起来。
              标注来自后端派生（订阅开关打开后才有该字段），前端不自己猜代码段。 */}
          {row.subscription
            ? <Tag size="small" theme="default" style={{ marginLeft: 4 }} title={`判定依据：${row.subscription_reason || 'only-segment'}`}>申购</Tag>
            : null}
        </span>
      ) },
      { colKey: 'code', title: '代码', width: 100 },
      { colKey: 'side', title: '方向', width: 70, cell: ({ row }) => <span style={{ color: row.side === '买入' ? 'var(--app-up)' : 'var(--app-down)' }}>{row.side}</span> },
      // §ORDER-ATTR（2026-12-16）：战法列——有标签直接显示；ext: 无标签＝备注里没有可反解短码
      // （显示「未捕获」）；其余（sys 占位键解析不出战法）显示「—」，不猜不伪造。
      { colKey: 'signal_label', title: '战法', width: 110, cell: ({ row }) => {
        const lbl = row.signal_label || ''
        if (lbl) return <span style={{ fontSize: 12 }}>{lbl}</span>
        return String(row.signal_id || '').startsWith('ext:')
          ? <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }} title="委托备注里没有可反解的战法短码">未捕获</span>
          : <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }}>—</span>
      } },
      { colKey: 'price', title: '价格', width: 80 },
      { colKey: 'qty', title: '数量', width: 70 },
      { colKey: 'status', title: '状态', width: 90, cell: ({ row }) => (
        // §CANCEL-STATE：撤单中/已报待撤/部成待撤带「撤单请求」留痕提示（title 属性）
        <Tag size="small" theme={orderTagTheme(row.status)} title={cancelTraceText(row) || undefined}>{row.status}</Tag>
      ) },
      { colKey: 'created_at', title: '时间', width: 130, cell: ({ row }) => <span style={{ fontSize: 12 }}>{(row.created_at || '').replace('T', ' ').slice(5, 19)}</span> },
      {
        // 操作列：仅在可撤状态（CANCELABLE）显示撤单按钮，终态显示占位"—"
        // §SUBSCRIPTION：申购登记行不显示撤单按钮——后端护栏（缺省关）本来就不会对它发撤单，
        // 按钮能点而请求必被柜台拒，那是"UI 承诺了后端不兑现"的形状。护栏开相关闭同源。
        colKey: 'op', title: '操作', width: 90,
        cell: ({ row }) => (row.subscription
          ? <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }} title="申购登记行不参与撤单（柜台不接受撤它）">—</span>
          : CANCELABLE.has(row.status)
            ? <Button size="xs" variant="outline" theme="danger" disabled={forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => cancelOrder(row.order_id)}>撤单</Button>
            : <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }}>—</span>),
      },
    ]
    return (
      <Card title="当日委托" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>状态由网关回报单调推进（已报→部成/已成/已撤），并每 10s 与券商当日委托表对账（手动单标记「手动」）；撤单请求发出后显示「撤单中」，须等交易所确认才转已撤/部撤/已成（期间不可重复撤单）；10s 刷新。券商委托表里的新股/新债申购行标成「申购」并照常列出（不隐藏，但不参与撤单与成交对账）。</div>
        {/* §FIX-20261028-F05：把**生效的**禁撤/禁挂窗口摆到操作者眼前。
            此前窗口只在事后 409 文案里出现（14:57 点撤单才知道"这个时段不能撤"）。
            缺键（旧后端/未接实盘）时整段不渲染——不渲染 undefined，也不编造窗口。 */}
        {(qmtWindows.no_cancel_windows || qmtWindows.no_new_order_windows) ? (
          <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
            时段闸（北京时间）：禁撤窗口 {qmtWindows.no_cancel_windows || '—'}；禁挂窗口 {qmtWindows.no_new_order_windows || '—'}。窗口内的请求会被直接拒绝，不会送到交易所。
          </div>
        ) : null}
        {/* §M-9（2026-09-22 修复批）三态分离：loading（orders==null 且无错误）/
            error（可重试提示，不再无限「加载中」）/ 空（今日暂无委托）/ 有数据（表格）。 */}
        {orders == null && ordersError ? (
          <div style={{ color: 'var(--td-warning-color)', fontSize: 13, padding: '6px 2px' }}>
            ⚠ {ordersError}
            <Button size="xs" variant="outline" theme="warning" style={{ marginLeft: 10 }} onClick={loadOrders}>重试</Button>
          </div>
        ) : orders == null ? (
          <div style={{ color: 'var(--app-text-2)', fontSize: 13 }}>加载委托列表…</div>
        ) : orders.length ? (
          <PagedTable data={orders} columns={cols} rowKey="order_id" size="small"
            pagination={{ pageSize: 10, showJumper: true, total: orders.length }} />
        ) : (
          <div style={{ padding: '8px 2px', color: 'var(--app-text-2)', fontSize: 13 }}>今日暂无实盘委托</div>
        )}
        {/* §FIX-20261028-F06：收盘对账读数（透传网关 close_snapshot）。
            三态严格分开：失败（可见）／尚未产出（available:false）／读数在。
            任何一态都不允许渲染成 "orders=0"——"没读/没产出"与"0 笔"是两件事。 */}
        <div style={{ fontSize: 11, marginTop: 10, paddingTop: 8, borderTop: '1px solid var(--app-border-2, #e5e6eb)', color: 'var(--app-text-2)' }}>
          {/* §MULTI-ACCT-B 批5：只持 quant_trade 时 loader 直接早退（closeRecon 恒 null），
              若仍走 !closeRecon 分支就永远显示"读取中…"——那是**冒充在读**。这一态单独点名。 */}
          {operatorOnly ? (
            <span>收盘对账：当前权限（量化交易）不含该读数</span>
          ) : closeReconErr ? (
            <span style={{ color: 'var(--td-warning-color)' }}>⚠ 收盘对账：{closeReconErr}</span>
          ) : !closeRecon ? (
            <span>收盘对账：读取中…</span>
          ) : !closeRecon.available ? (
            <span>收盘对账：{closeRecon.reason || '尚未产出'}</span>
          ) : (
            <span>
              收盘对账：{closeRecon.snapshot?.day || '—'} {String(closeRecon.snapshot?.at || '').replace('T', ' ').slice(5, 19)}
              {' · '}委托 {closeRecon.snapshot?.orders_n ?? '—'}
              {' · '}持仓 {closeRecon.snapshot?.positions_n ?? '—'}
              {' · '}成交 {closeRecon.snapshot?.trades_n ?? '—'}
            </span>
          )}
        </div>
      </Card >
    )
  }

  /* §4.2 渲染「人工回执」卡：桥断后券商 App 手敲单的成交/撤单回填入口。
     挂在「当日委托」卡之后——signal_id 从那张卡里取，回执推进的正是那些委托行。
     五个输入严格对应后端 orderReceiptReq：signal_id / status / qty / price / note，
     不带 user_id（账号级路由按登录态归属，自报身份后端永不采信）。
     后端是账号级 authMiddleware、刻意不落严格位，所以本卡不加权限隐藏：
     这是成员回填自己账号的回执，锁进实盘权限面反而把桥断后唯一收账通道关死。 */
  function renderOrderReceiptCard() {
    return (
      <Card title="人工回执（桥断后手敲单回填）" style={{ marginBottom: 14 }}>
        {/* 用途说明：把「不动资金、按账号归属、同键只收一次」三条边界摆到操作者眼前。 */}
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
          QMT 桥断后，券商 App 手工下的单、以及机器侧已发但无回报的单，用本表单把成交/部成/废单/已撤/未成交回填。
          只推进本账号委托与成交两本账，不动账户资金；归属按登录账号，别人的 signal_id 不收；同 signal_id 第二次回执一律拒（409）。
        </div>
        {/* 表单行：五个字段一个不多一个不少，均带中文 placeholder 便于定位与核对。 */}
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 10, alignItems: 'center' }}>
          <Input style={{ width: 260 }} value={receiptForm.signal_id} placeholder="signal_id（必填，来自当日委托）"
            onChange={(v) => setReceiptForm({ ...receiptForm, signal_id: v })} />
          {/* status 用原生下拉把取值钉死在后端五档，杜绝手敲拼错键名被后端 400。 */}
          <select data-testid="receipt-status" aria-label="回执状态" value={receiptForm.status}
            onChange={(e) => setReceiptForm({ ...receiptForm, status: e.target.value })}
            style={{ height: 32, padding: '0 8px', borderRadius: 3, border: '1px solid var(--app-border-2, #dcdcdc)' }}>
            {RECEIPT_STATUS_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>{o.label}</option>
            ))}
          </select>
          <Input style={{ width: 130 }} type="number" min={0} value={receiptForm.qty} placeholder="成交数量 qty"
            onChange={(v) => setReceiptForm({ ...receiptForm, qty: v })} />
          <Input style={{ width: 130 }} type="number" min={0} step={0.01} value={receiptForm.price} placeholder="成交价格 price"
            onChange={(v) => setReceiptForm({ ...receiptForm, price: v })} />
          <Input style={{ width: 220 }} value={receiptForm.note} placeholder="备注 note（可选）"
            onChange={(v) => setReceiptForm({ ...receiptForm, note: v })} />
          {/* 提交按钮：busy 时禁用防连点；成功/失败反馈统一走 MessagePlugin（与本页撤单/对账同款）。 */}
          <Button theme="primary" loading={receiptBusy} disabled={receiptBusy} onClick={submitOrderReceipt}>提交人工回执</Button>
        </div>
        {/* 量价提示：只有成交类回执才要求 qty>0/price>0，非成交类带上量价后端忽略但不拒。 */}
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 8 }}>
          filled/partial 必须带 qty&gt;0 与 price&gt;0（要落成交行）；rejected/cancelled/not_placed 可不带量价。qty/price 不许为负。
        </div>
      </Card>
    )
  }

  /* §0925EVE-W3-G（FIX_PLAN ⑫ C3）渲染"待核对委托"卡：网关第三态（已交通道、结算结果不明）
     的人工收敛面板。每行两个处置按钮（柜台无此单=released / 柜台有此单=settled），
     confirmDialog 二次确认后走 POST /api/qmt/order-confirm（后端落 opslog 审计）。
     四态渲染严格分离（§M-9 同族口径）：失败态可见 ≠ 空态"确实没有" ≠ 加载 ≠ 有单。 */
  function renderPendingReviewCard() {
    const cols = [
      { colKey: 'signal_id', title: '信号锚点(signal_id)', width: 230, cell: ({ row }) => <span style={{ fontSize: 12, wordBreak: 'break-all' }} title={row.signal_id}>{row.signal_id}</span> },
      { colKey: 'code', title: '代码', width: 100 },
      { colKey: 'side', title: '方向', width: 70, cell: ({ row }) => <span style={{ color: row.side === '买入' ? 'var(--app-up)' : 'var(--app-down)' }}>{row.side}</span> },
      { colKey: 'qty', title: '数量', width: 70 },
      { colKey: 'created_at', title: '创建时间', width: 130, cell: ({ row }) => <span style={{ fontSize: 12 }}>{(row.created_at || '').replace('T', ' ').slice(5, 19)}</span> },
      {
        // 取证位：仍在派发队列 = 桥迟早回报、可能自动收敛；不在 = 只能人工核对柜台后改判
        colKey: 'dispatch_in_flight', title: '派发队列', width: 110,
        cell: ({ row }) => (row.dispatch_in_flight
          ? <Tag size="small" theme="warning">仍在队列</Tag>
          : <Tag size="small" theme="danger">已离队·须核柜台</Tag>),
      },
      {
        colKey: 'op', title: '人工处置', width: 220,
        cell: ({ row }) => (
          <div style={{ display: 'flex', gap: 6 }}>
            <Button size="xs" variant="outline" theme="danger" disabled={confirmBusy || forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => confirmPendingOrder(row, 'released')}>柜台无此单</Button>
            <Button size="xs" variant="outline" theme="primary" disabled={confirmBusy || forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => confirmPendingOrder(row, 'settled')}>柜台有此单</Button>
          </div>
        ),
      },
    ]
    return (
      <Card title="待核对委托（第三态人工收敛）" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
          网关对「已交给通道、结算结果不明」的委托保留待核对占位（宁拒不双卖）；须先到券商柜台侧核实，
          再逐笔人工改判。改判不重发任何订单，每次尝试均记入审计日志。30s 刷新。
        </div>
        {pendingReview == null && pendingReviewError ? (
          // 失败态必须可见：查询失败 ≠ 没有待核对单——绝不空数组冒充（§M-9 委托卡同族教训）
          <div style={{ color: 'var(--td-warning-color)', fontSize: 13, padding: '6px 2px' }}>
            ⚠ 待核对清单查询失败：{pendingReviewError}
            <Button size="xs" variant="outline" theme="warning" style={{ marginLeft: 10 }} onClick={loadPendingReview}>重试</Button>
          </div>
        ) : pendingReview == null ? (
          <div style={{ color: 'var(--app-text-2)', fontSize: 13 }}>加载待核对清单…</div>
        ) : pendingReview.length ? (
          <>
            <PagedTable data={pendingReview} columns={cols} rowKey="signal_id" size="small"
              pagination={{ pageSize: 10, showJumper: true, total: pendingReview.length }} />
            {pendingReviewMeta && pendingReviewMeta.truncated && (
              // 网关单页最多回 20 条：计数>清单长度时明说"仍有未展示行"，防"页面空=风险小"误读
              <div style={{ marginTop: 6, fontSize: 12, color: 'var(--td-warning-color)' }}>
                ⚠ 全量待核对 {pendingReviewMeta.count} 笔，本清单仅前 {pendingReview.length} 条（网关单页上限 20），请用 curl /admin/status 核对余量或逐轮处置
              </div>
            )}
          </>
        ) : (
          // 空态只在「读成功且确实为 0」时渲染——与上面的失败态互斥
          <div style={{ padding: '8px 2px', color: 'var(--app-text-2)', fontSize: 13 }}>
            无待核对委托（网关确认 unresolved=0{pendingReviewMeta && pendingReviewMeta.gateway_ts ? ' · 网关采样 ' + pendingReviewMeta.gateway_ts : ''}）
          </div>
        )}
      </Card>
    )
  }

  /* §U-2/§WS-B 渲染"日终结算"卡：一键三方对账（券商交割单↔本地账本）+ 最近差异历史。
     report_only 仅比对不落补记；差异非空时后端已 P1 告警。 */
  function renderSettleCard() {
    const diff = settle && settle.result
    return (
      <Card title="日终结算对账" style={{ marginBottom: 14 }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 10, flexWrap: 'wrap' }}>
          <Button size="small" theme="primary" variant="outline" loading={settleBusy} disabled={forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => runSettle('report_only')}>立即对账</Button>
          <span style={{ fontSize: 11, color: 'var(--app-text-2)' }}>拉券商交割单与本地委托/成交三方比对，差异自动 P1 告警（休市/盘后运行最佳）</span>
        </div>
        {/* §OPS-MATURITY ④：对账实质差异已触发自动停单——醒目横幅，提示 owner 先核差异再解除 halt。
            缺省只告警不停单（settle_diff_auto_halt 未开时恒不显示）。 */}
        {settle && settle.autoHalted && (
          <div data-testid="settle-auto-halt-banner" style={{ fontSize: 12, marginBottom: 10, padding: '8px 10px', borderRadius: 6, border: '1px solid var(--app-warn-border)', background: 'var(--app-warn-bg)', color: 'var(--app-warn-text)' }}>
            ⚠️ 对账差异触发自动停单：已暂停新开仓并撤销 {settle.autoCancelled || 0} 笔在途委托——请先核对差异，再在链路卡解除「紧急停止」。
          </div>
        )}
        {/* 最近一次对账结果摘要：本地缺失/多余/不符笔数 + 费用差与现金差 */}
        {diff && (
          <div style={{ fontSize: 12, marginBottom: 10, padding: '8px 10px', borderRadius: 6, border: '1px solid var(--app-border)', background: 'var(--app-bg-2, transparent)' }}>
            最近对账 {diff.day || '—'}：本地缺失 {(diff.missing_in_local || []).length} · 本地多余 {(diff.extra_in_local || []).length} · 不符 {(diff.mismatch || []).length} · 费用差 {(diff.fee_diff || 0).toFixed(2)} · 现金差 {(diff.cash_diff || 0).toFixed(2)}
          </div>
        )}
        {settle && Array.isArray(settle.history) && settle.history.length ? (
          <Table
            data={settle.history} rowKey={(r) => r.day + r.mode} size="small" pagination={false}
            columns={[
              { colKey: 'day', title: '交易日', width: 110 },
              { colKey: 'missing', title: '本地缺失', width: 90, cell: ({ row }) => (row.missing_in_local || []).length },
              { colKey: 'extra', title: '本地多余', width: 90, cell: ({ row }) => (row.extra_in_local || []).length },
              { colKey: 'mismatch', title: '不符', width: 70, cell: ({ row }) => (row.mismatch || []).length },
              { colKey: 'fee_diff', title: '费用差', width: 90, cell: ({ row }) => <span style={{ color: pnlColor(-(row.fee_diff || 0)) }}>{(row.fee_diff || 0).toFixed(2)}</span> },
              // §OPS-MATURITY ④：该日是否因实质差异自动停单（读库 auto_halted 独立列，非重算）。
              { colKey: 'auto_halted', title: '自动停单', width: 90, cell: ({ row }) => (row.auto_halted ? <span style={{ color: 'var(--td-warning-color)' }}>已停单</span> : <span style={{ color: 'var(--app-text-2)' }}>—</span>) },
              { colKey: 'mode', title: '模式', width: 110 },
            ]}
          />
        ) : (
          <div style={{ color: 'var(--app-text-2)', fontSize: 12 }}>暂无对账记录——收盘后点「立即对账」建立日结留痕</div>
        )}
      </Card>
    )
  }

  /* 量化交易页面主渲染：链路状态卡 → 总开关与执行方式 → 仓位纪律 → 战法开关 → 交易流水 */
  return (
    <div className="page">
      {/* 页面标题与说明 */}
      <div style={{ fontSize: 20, fontWeight: 700, marginBottom: 4 }}>📈 量化交易</div>
      <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 14 }}>实盘链路参数、仓位纪律与战法白名单（修改提交后，待下一交易时段自动生效）</div>

      {/* 配置加载失败警告：提示用户当前显示的是本地缓存值 */}
      {loadErr && (
        <div style={{ marginBottom: 12, padding: '8px 12px', borderRadius: 6, background: 'var(--app-warn-bg)', border: '1px solid var(--app-warn-border)', color: 'var(--app-warn-text)', fontSize: 12 }}>
          ⚠️ {loadErr}
        </div>
      )}

      {/* 无权限访问提示：普通用户无法操作量化交易页面 */}
      {forbidden && (
        <div style={{ marginBottom: 12, padding: '18px 16px', borderRadius: 8, background: '#fff7e6', border: '1px solid #ffd591', color: 'var(--td-warning-color)', fontSize: 13 }}>
          {/* §0929GATE-403：首句「无权限访问量化交易」是既有验收锚（Playwright uat_full 的 tester 腿 +
              m13/w4d/w5a 三组 vitest 锁都按它定位），改写会把已收口的链路判成回归；
              新增的「实盘数据未拉取」后半句才说清这次的语义变化——预过滤后成员会话一条 admin
              请求都没发过，这里既不是"加载失败"也不是一次真实的 403 往返。 */}
          <div>🔒 无权限访问量化交易：实盘数据未拉取。当前登录「{api.getAccount() || '未知'}」为普通用户，
            该页面仅管理员账号可见；本页已按角色跳过实盘只读接口（未发出注定被 403 的请求，也不再刷"加载失败"）。</div>
          {/* 出口一：角色缓存可能是旧值（刚被提升/刚换登录），向后端重确认后照常加载——
              后端仍是唯一裁决，这里只是让本地预过滤有可撤销的余地，不是前端自授权限。
            出口二：换管理员账号，原文案保留该指引。 */}
          <div style={{ marginTop: 10, display: 'flex', alignItems: 'center', gap: 10, flexWrap: 'wrap' }}>
            <Button size="small" variant="outline" loading={retryBusy} onClick={retryAsAdmin}>刷新身份并重试</Button>
            <span style={{ fontSize: 12, color: 'var(--app-text-2)' }}>若刚被提升为管理员可点左侧按钮；否则请使用管理员账号（用户名 admin）登录后再进行管理。</span>
          </div>
        </div>
      )}

      {/* §W-04 子页签：资金卡与 T 回合收敛到「T 仓」子页，主页面只留实盘与配置。
          destroyOnHide 是硬要求——切走即卸载，保证同一时刻只有一个 10s 轮询器打 /api/funds/today。
          （两处挂载＝两个轮询器，接口读数会被打成一倍流量，且两个组件各自缓存互不可见。） */}
      <Tabs value={tab} onChange={setTab}>
        <Tabs.TabPanel value="live" label="实盘与配置">
      {/* 链路状态卡片：显示网关地址/熔断状态/紧急停止(kill-switch)/运行模式/执行路径切换 */}
      {renderChainStatusCard()}

      {/* §U-2 当日委托卡：撤单按钮的宿主（order_id 数据源） */}
      {renderOrdersCard()}

      {/* §4.2 人工回执卡：紧跟当日委托，signal_id 从上方委托行取，回填的是同一批账本行 */}
      {renderOrderReceiptCard()}

      {/* §0925EVE-W3-G 待核对委托卡：第三态人工改判入口（网关 /admin/* 的产品化出口）。
          §MULTI-ACCT-B 批5：人工改判不在 quant_trade 权限内（清单与 order-confirm 都锁在
          trading_admin），整卡隐藏而不是画一个"加载中"的空壳——loader 已按位早退，永远等不到值。 */}
      {!operatorOnly && renderPendingReviewCard()}

      {/* 总开关与执行方式卡片：实盘开关、执行模式、委托价格、自动卖出等配置 */}
      <Card title="总开关与执行方式" style={{ marginBottom: 14 }}>
        {renderExecForm()}
      </Card>

      {/* 仓位纪律卡片：最大持仓数、单票金额、初始资金、日买笔数上限、日预算 */}
      <Card title="仓位纪律" style={{ marginBottom: 14 }}>
        {renderPositionDiscipline()}
        <div style={{ display: 'flex', justifyContent: 'flex-end', marginTop: 10 }}>
          <Button theme="primary" onClick={saveCaps} loading={saving} {...forbiddenHintProps}>保存仓位纪律</Button>
        </div>
      </Card>

      {/* 战法开关卡片：按类型分组展示各战法的准入开关与自定义金额 */}
      <Card title="战法开关" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 12 }}>关闭的战法信号不会进入实盘链路；「全部开启」= 默认全集（内置四形态+已审批库规则），动量战法需在此显式开启。因子/形态战法需先在「自动研究」页审批应用后才会出现在此处。模拟盘撮合的独立开关在「模拟盘 → 设置 → 战法开关」。</div>
        {renderStrategyGroups()}
        <div style={{ display: 'flex', alignItems: 'center', gap: 12, justifyContent: 'flex-end', marginTop: 10 }}>
          <span style={{ fontSize: 11, color: 'var(--app-text-2)' }}>{strategyHint} · 仓位留空/0 = 使用全局单票金额 · 默认 budget_mode=dynamic 下战法金额不生效；把本账号口径切回 legacy 才生效</span>
          <Button theme="primary" disabled={!strategyDirty || saving || forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={saveStrategies}>
            {saving ? '保存中…' : (strategyDirty ? '保存战法开关 *' : '已同步')}
          </Button>
        </div>
      </Card>

      {/* §SIGNAL_CONTROLLER 信号裁定留痕卡：为何"提醒了却没成交"——白名单/黑名单/持续性确认窗的结构化答案。
          §SELLPOINT-UNIFY（2026-09-21）：卖出统一裁决（stage=sell_discipline）与买入共用本环，
          文案按环节翻译（处置/观察窗预警 vs 拦截/待确认），映射抽到 quantVerdicts.js 由 vitest 锁死。 */}
      <Card title="信号裁定留痕" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 8 }}>
          信号控制器对买入信号的拦截与观察记录（白名单/个股·板块黑名单/持续性确认窗），以及卖出纪律裁决留痕
          （触线进窗=观察窗预警、窗结算处置=卖出「处置」行；shadow 灰度期处置行不执行只投影）；消息中心对应条目带 ⛔ 标注。
        </div>
        {verdicts && verdicts.length ? (
          <PagedTable data={verdicts} rowKey={(r) => String(r.at) + r.channel + r.code + r.verdict} size="small" pagination={{ pageSize: 10, total: verdicts.length }}
            columns={[
              { colKey: 'at', title: '时间', width: 150, cell: ({ row }) => (row.at || '').slice(11, 19) },
              { colKey: 'stage', title: '环节', width: 70, cell: ({ row }) => {
                  const d = verdictDisplay(row)
                  return <Tag theme={d.stageLabel === '卖出' ? 'primary' : 'default'} variant="light-outline">{d.stageLabel}</Tag>
                } },
              { colKey: 'channel', title: '通道', width: 70, cell: ({ row }) => (row.channel === 'live' ? '实盘' : '模拟') },
              { colKey: 'verdict', title: '裁定', width: 110, cell: ({ row }) => {
                  const d = verdictDisplay(row)
                  return <Tag theme={d.theme}>{d.label}</Tag>
                } },
              { colKey: 'code', title: '代码', width: 90 },
              { colKey: 'strategy', title: '战法', width: 120 },
              // §DYN-SIZE 缩放/加权列：买入金额 = 基准 × buy_scale；卖出加权 = sell_boost 档位。
              // 悬停看命中的定权/加权因子（sizing_reasons）。
              { colKey: 'buy_scale', title: '缩放/加权', width: 110, cell: ({ row }) => {
                  const s = sizingDisplay(row)
                  if (!s.label) return <span style={{ color: 'var(--app-text-2)' }}>—</span>
                  return <span title={s.tip}><Tag theme={s.theme} variant="light-outline">{s.label}</Tag></span>
                } },
              { colKey: 'reason', title: '原因', cell: ({ row }) => <span title={row.reason}>{row.reason}</span> },
            ]}
          />
        ) : (
          <div style={{ padding: '6px 2px', color: 'var(--app-text-2)', fontSize: 12 }}>暂无拦截/待确认/卖出裁决记录——买卖信号都直接过了裁定</div>
        )}
      </Card>

      {/* §F-5（20260917 缺陷修复批）风控闸口卡：下单前 risk.Gate 全部风控闸的当日命中明细与开关态。
          旧缺口：GET /api/risk/gates 有数据面无消费方——闸拦了什么只有 opslog 可查，UI 不可见。 */}
      {riskGates && (
        <Card title="风控闸口状态" style={{ marginBottom: 14 }}>
          <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 8 }}>
            下单前最后防线（ST/黑名单/单笔帽/T+1/涨跌停/陈旧价/日亏/集中度/买法纪律/战法准入/持仓数）当日命中记录 · {riskGates.day} {riskGates.time}
          </div>
          {/* §RISK-GATES-EXPLICIT（2026-12-11 ITEM-②）：今日主要被哪道闸拦。
              后端已按当日命中次数聚合出 top_gate（闸名取自 risk.AllRiskGates 同一份清单），
              前端只做展示、**不重算**——否则"哪道闸最常拦人"这个排行会出现两套口径。
              没有命中时整行不渲染：把"今天一次都没拦"画成"0 次"只会让人以为闸坏了。 */}
          {riskGates.top_gate && riskGates.top_gate.gate ? (
            <div data-testid="risk-top-gate" style={{ fontSize: 12, marginBottom: 8, color: 'var(--app-text-1)' }}>
              今日主要拦截：<b>{riskGates.top_gate.gate}</b> × {riskGates.top_gate.hits}
              {riskGates.top_gate.reason ? `（${riskGates.top_gate.reason}）` : ''}
            </div>
          ) : null}
          {/* §0926E2E-4B 缺配置告警条：六闸默认关是 owner 裁决（出厂开闸会在存量账号产生新拒单），
              但"一条都没配"的裸奔状态必须一屏可见。只信后端 gates_config_unset（生效配置判定），
              不在前端复制判定逻辑（口径漂移先例：白名单显示名比对失配）。 */}
          {riskGates.gates_config_unset && (
            <div style={{ background: 'rgba(227,119,0,0.12)', border: '1px solid rgba(227,119,0,0.45)', color: 'var(--app-text-1)', borderRadius: 4, padding: '8px 10px', marginBottom: 8, fontSize: 12 }}>
              ⚠ 该账号六道默认关风控闸（日亏熔断/单票集中度/陈旧价/涨停追买/单笔金额帽/价格复核）全部未配置——
              新委托只受常开硬闸（跌停追卖/黑名单/笔数预算等）约束。建议按 docs/RUNBOOK_QMT_DAILY.md §4.3 评估开闸；保持默认关同样是有效决策，此条仅确认你知情。
            </div>
          )}
          {/* 闸口开关状态标签组：any_enabled 为主开关（蓝/灰），其余开=绿、关=灰 */}
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', marginBottom: 8 }}>
            {Object.entries(riskGates.switches || {}).map(([k, v]) => (
              <Tag key={k} theme={k === 'any_enabled' ? (v ? 'primary' : 'default') : (v ? 'success' : 'default')} variant="light-outline">
                {k}{v ? ' 开' : ' 关'}
              </Tag>
            ))}
          </div>
          {/* 兼容后端历史 null 值：gates 为 null 时按空数组处理，避免 TypeError 拖垮整页渲染 */}
          {(riskGates.gates || []).length ? (
            <PagedTable data={(riskGates.gates || [])} rowKey={(r) => r.user_id + r.gate} size="small" pagination={{ pageSize: 8, total: (riskGates.gates || []).length }}
              columns={[
                { colKey: 'gate', title: '闸口', width: 150 },
                { colKey: 'hits', title: '当日命中', width: 90, cell: ({ row }) => <Tag theme="danger" variant="light">{row.hits}</Tag> },
                { colKey: 'user_id', title: '账号', width: 130 },
                { colKey: 'last_reason', title: '最近原因', cell: ({ row }) => <span title={row.last_reason}>{row.last_reason}</span> },
                { colKey: 'updated_at', title: '更新', width: 150, cell: ({ row }) => (row.updated_at || '').slice(5, 16) },
              ]}
            />
          ) : (
            <div style={{ padding: '6px 2px', color: 'var(--app-text-2)', fontSize: 12 }}>今日暂无风控闸命中——所有实盘委托都通过了下单前闸门</div>
          )}
        </Card>
      )}

      {/* §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽三层一致性只读自检：与风控闸卡同账号、同轮刷新。
          只标明显矛盾、绝不自动改值——分层是设计（账号级可收紧、载体级可放宽）。 */}
      <CapConsistencyCard caps={capConsistency} />

      {/* §KLINE-ASOF（2026-12-12）日K落日只读观测：复盘/咨询两路的数据截止日是否跟上期望交易日。
          纯观测腿——滞后只如实显示，不拦单、不改数据；两腿都没跑过时整行不渲染。 */}
      {klineAsOf && (klineAsOf.review || klineAsOf.consult) && (
        <Card style={{ marginBottom: 14 }}>
          <div data-testid="kline-asof" style={{ fontSize: 12, color: 'var(--app-text-1)' }}>
            <b>日K口径（数据截止 vs 期望交易日）：</b>
            {['review', 'consult'].map((leg) => {
              const row = klineAsOf[leg]
              if (!row) return null
              const label = leg === 'review' ? '盘后复盘' : '股票咨询'
              // 后端读数是 YYYYMMDD，展示统一 YYYY-MM-DD；空串不编造
              const fmtDay = (d) => (typeof d === 'string' && /^\d{8}$/.test(d)
                ? `${d.slice(0, 4)}-${d.slice(4, 6)}-${d.slice(6, 8)}` : '—')
              return (
                <span key={leg} style={{ marginLeft: 14 }}>
                  {label}：{!row.available ? '未提供' : (
                    <>截止 {fmtDay(row.asof)} / 期望 {fmtDay(row.expected)}
                      {row.stale ? <b style={{ color: 'var(--td-warning-color)' }}>（滞后）</b> : '（当日）'}</>
                  )}
                </span>
              )
            })}
          </div>
        </Card>
      )}

      {/* 交易流水与整体盈亏卡片：汇总指标 + 分战法盈亏表 + 成交流水表 */}
      <Card title="交易流水与整体盈亏" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 12 }}>已实现=加权成本重放；浮动=市值-成本×数量；30s 刷新</div>
        {trades && trades.summary ? (
          <>
            {renderSummaryCards()}
            {/* §REAL-TCA（2026-12-11 ITEM-③）：当日实盘成交 TCA 读数行（买/卖滑点 bp + 延迟）。 */}
            {renderTCA()}
            {/* 分战法盈亏统计表：各战法的买入额/卖出额/已实现盈亏/笔数 */}
            {(trades.by_strategy || []).length ? (
              <div style={{ marginBottom: 12 }}>
                <Table data={trades.by_strategy} columns={byStrategyColumns} rowKey="strategy" size="small" pagination={false} />
              </div>
            ) : (
              <div style={{ padding: '8px 2px', color: 'var(--app-text-2)', fontSize: 13 }}>暂无成交——实盘成交后此处出现按战法归因的盈亏统计（飞轮回流数据源）</div>
            )}
            {/* 成交流水明细表：时间、代码、名称（§0929FILL-NAME 前端旁证）、方向、价格、数量、金额、战法 */}
            {allFills.length ? (
              <>
                <PagedTable data={allFills} columns={fillsColumns} rowKey="order_id" size="small"
                  // §FIX-20260902 补 total=长度：tdesign 未传 total 时分页默认 0 → 页脚「共 0 条」且无法翻页
                  pagination={{ pageSize: 10, showJumper: true, total: allFills.length }} />
                {tradesTotal > allFills.length && (
                  <Button size="small" variant="outline" loading={tradesLoadingMore} onClick={loadMoreTrades} style={{ marginTop: 8 }}>
                    加载更早成交（已显示 {allFills.length}/{tradesTotal}）
                  </Button>
                )}
              </>
            ) : null}
          </>
        ) : (
          <div style={{ color: 'var(--app-text-2)', fontSize: 13 }}>加载交易流水…</div>
        )}
      </Card>

      {/* §FILL-AMEND（2026-09-23）成交勘误台账 + 账本守恒自检（均 admin-only）。
          §0929GATE-403：这两个端点此前由本面板无条件挂载即拨，成员即使看到无权限面板也会先吃两条 403；
          现按 adminReadsAllowed() 传结论，判据仍只有那一个入口，组件内不再自行查角色。 */}
      <FillAmendPanel fills={(trades && trades.fills) || []} target={amendTarget}
        onCloseTarget={() => setAmendTarget(null)} onChanged={loadTrades}
        canQuery={adminReadsAllowed()} />

      {/* §U-2/§WS-B 日终结算对账卡（三方比对 + 差异历史）。
          §MULTI-ACCT-B 批5：/api/qmt/settle* 属运营面（对券商交割单动账本口径），不随 quant_trade 开放。 */}
      {!operatorOnly && renderSettleCard()}
        </Tabs.TabPanel>

        <Tabs.TabPanel value="t" label="T 仓" destroyOnHide>
          {/* §FUNDS-TODAY + §SPLIT-FUNDS-READ（2026-11-18）：当日信号仓 / T 仓资金。
              实盘（funds/today，10s 轮询）与纸面（paper/target，按需单次）已拆成两条独立请求——
              纸面要过 paper 写锁，不再让它把实盘 MS 拖成"数据日 —"。整卡保留在 T 仓 tab
              （destroyOnHide）：切走卸载、再开重挂载即触发纸面按需重取。 */}
          <FundsOverviewCard />
          <TRoundsCard defaultTab="live" />
        </Tabs.TabPanel>
      </Tabs>
    </div>
  )
}
