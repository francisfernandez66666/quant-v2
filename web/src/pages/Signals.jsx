// ── 策略信号页面 Signals.jsx ──
// 展示所有策略评级信号，支持按等级/战法筛选、查看 D1-D4 子维度评分、
// 确认买入/忽略操作、模拟买入归池、一键收藏自选、展开分时+盘口。
// 纯 TDesign React（Card / Table / Tag / Button / Select / Dialog），无自定义 CSS。
import React, { useState, useEffect, useRef } from 'react'
import { Table, Card, Tag, Button, Select, Dialog, MessagePlugin, Input, Tabs } from 'tdesign-react'
import * as api from '../api/index.js'
import { createStaleGuard } from '../utils/staleGuard.js' // §M-10 轮询后到丢弃
import MinuteView from '../components/MinuteView.jsx'
import LogModal from '../components/LogModal.jsx'
import StockDetailDrawer from '../components/StockDetailDrawer.jsx'
import { on } from '../sseBus.js'
// §0925EVE-W3-I（条目㉒/E2）：引入全站统一 confirmDialog——Android WebView 壳默认不弹
// window.prompt/confirm/alert（被静默忽略），模拟买入流程改走 TDesign Dialog 体例。
// English: §0925EVE-W3-I — shared TDesign confirmDialog; Android WebView shells silently
// swallow window.prompt/confirm/alert, so the paper-buy flow moves to the site-wide dialog idiom.
import { Loading, confirmDialog } from '../ui.jsx'
import SignalDecisionsCard from '../components/SignalDecisionsCard.jsx' // §DECISION-TODAY 今日动态仓位计算过程
import { useSearchParams } from 'react-router-dom' // §W-04 子页签写进 URL，刷新不丢、可分享
// 2026-11-10 owner 需求：板块过滤（科创/创业/北交所）前端兜底——与后端 StockBoardOf 同一份判定口径
import { filterByBoardFilter } from '../utils/boardFilter.js'

// 顶部快捷筛选：按 remind_level 划分（all/strong/observe/mute）
const FILTERS = [
  { key: 'all', label: '全部' },
  { key: 'strong', label: '可开仓' },
  { key: 'observe', label: '观察' },
  { key: 'mute', label: '静默' },
]

// 2026-11-10 owner 需求（方向归类）：四个做空战法（中文名=列表 strategy 展示名，
// 英文名=strategy_type 下发值）。direction 缺失时按战法类型判断方向——后端已归一
// direction 下发，这里是旧载荷/缓存的兜底，与 internal/combat_agent.IsShortTactic 同口径。
const SHORT_STRATEGIES = [
  '高位滞涨', '放量破位', '龙头断板', '利好兑现砸盘',
  'high_churn', 'break_down', 'leader_decay', 'good_news_fade',
]

// 判断一条信号是否做空战法信号：优先看 direction，缺失再按战法名/类型兜底
function isShortSignal(s) {
  if (!s) return false
  if (s.direction) return s.direction === '做空'
  return SHORT_STRATEGIES.includes(s.strategy) || SHORT_STRATEGIES.includes(s.strategy_type)
}

// 取长描述的前缀或前 6 个字符，用于 D-pill 展示
function shortDesc(s) {
  if (!s) return ''
  const idx = s.indexOf(',')
  return idx > 0 ? s.slice(0, idx) : s.slice(0, 6)
}

// 构造 D1 维度标签（事件摘要 + 评分 + 拦截标记）
function d1Tag(s) {
  const label = s.d1_event || s.d1_reason || ''
  const base = shortDesc(label) || '事件'
  const score = s.d1_score ? s.d1_score.toFixed(0) : ''
  const blocked = s.d1_blocked ? '·拦' : ''
  return [base, score, blocked].filter(Boolean).join('')
}

// §0929DIM2 四维格数值显示口径（owner 裁决：因子/形态战法本来没有四维，界面不撒谎也不隐藏）。
// 为什么不是"换成因子名"：因子名/阈值/样本量根本没随信号下发，换成它们是空头承诺；
// 为什么不是"整列隐藏"：D1~D4 在表里是**一个合并列**，隐藏会连坐四个真有四维的战法。
// 这里只修两处真实误导：
//   ① 过去四格一律 toFixed(0)——因子/形态格里的数是**原始强度值**（常落在 0~1），
//      0.62 会被显示成 "0"，看上去像"这个维度 0 分"，比空着更坏（0 是个假事实）；
//   ② 绝对值 ≤1 且非整数时按两位小数原样显示，整数（真四维分）保持取整不变。
// English: dimension cells used to render every value with toFixed(0); factor/pattern cells carry raw
// strength values around 0~1, so 0.62 displayed as "0" — a false zero. Sub-unit non-integers now keep
// two decimals; real integer scores are unchanged.
export function dimValueText(v) {
  if (v == null) return '—'
  if (Math.abs(v) <= 1 && !Number.isInteger(v)) return v.toFixed(2)
  return v.toFixed(0)
}

// 该行的 D3/D4 是否属于"这个战法不出四维"（单键总述战法：因子/形态/做空系）。
// 判据刻意取**说明文本**而不是战法名：战法名白名单会随新战法漂移，而"后端没给这两维依据"
// 正是界面要如实说出来的那件事。D3、D4 同时无依据才算该战法无四维，只缺一格按缺依据处理，
// 避免把"真四维战法漏了一个键"也打上"不适用"。
// 另加一条前置：这一维**真有数字**才谈得上"不适用"——两个格子都没数（d3/d4 缺失）时打标注
// 等于替用户猜战法类型，那属于"判据挑了不修也恒不命中的输入"同一个坑，直接不标。
// English: no-four-dimension mode is decided by missing evidence text on BOTH d3 and d4 (not by a
// strategy-name whitelist, which drifts); a single missing key on a real 4-dim tactic is not "不适用".
// Rows carrying no number at all in these two cells are excluded — annotating them would be guessing.
export function dimNaMode(row) {
  if (!row || row.d3 == null || row.d4 == null) return false
  return !row.d3_desc && !row.d4_desc
}

// 涨跌配色（红涨绿跌）
function chgColor(v) {
  return (v || 0) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

// 通用表头排序器工厂（§修复 P2#23 提取为纯函数，供排序单测覆盖）：
// sorterStr 按字符串字段字典序比较（代码/名称/策略/产生时间，时间串 YYYY-MM-DD HH:MM:SS 字典序即时间序）；
// sorterNum 按数值字段比较（现价/总分）。返回的排序器直接用于 TDesign 列配置 sorter 字段。
// English: generic header-sorter factories (P2#23 extracted as pure functions for the sorting unit tests):
// sorterStr compares a string field lexicographically (code/name/strategy/generated_at — the
// "YYYY-MM-DD HH:MM:SS" timestamp string sorts correctly in lexicographic order); sorterNum compares a
// numeric field (price/total score). Both plug straight into the TDesign column sorter config.
export function sorterStr(key) {
  return (a, b) => String(a[key] == null ? '' : a[key]).localeCompare(String(b[key] == null ? '' : b[key]), 'zh-CN')
}

// 2026-11-11 owner 需求：数值列点击后不是按数字大小排而是乱序。根因是旧比较器直接相减，
// 只要有一格是格式化串（"¥22.68" / "89.5%" / "—"）或 null，NaN 比较结果会被 JS sort 当成 0，
// 于是整表保持引擎下发顺序（看似乱序）。这里统一做数值解析 + 缺值沉底 + 稳定兜底。
// English: numeric-aware comparator; unparsable/missing values sink to the bottom so one
// formatted cell can never poison the ordering of the whole column.
export function numVal(v) {
  if (v == null || v === '') return null
  if (typeof v === 'number') return Number.isFinite(v) ? v : null
  const cleaned = String(v).replace(/[^0-9.+\-]/g, '')
  if (!cleaned) return null   // 纯占位符（—/-/空）清洗后为空串，不能当 0
  const n = Number(cleaned)
  return Number.isFinite(n) ? n : null
}
export function sorterNum(key) {
  return (a, b) => {
    const x = numVal(a[key]); const y = numVal(b[key])
    if (x == null && y == null) return String(a.code || '').localeCompare(String(b.code || ''))
    if (x == null) return 1      // 缺值永远沉底，升/降序都在底部
    if (y == null) return -1
    if (x === y) return String(a.code || '').localeCompare(String(b.code || ''))
    return x - y
  }
}

/**
 * 策略信号页面组件
 * 展示策略评级信号，支持等级/战法筛选、D1-D4 维度展示、买入/忽略、模拟买入与日志。
 * @returns {JSX.Element}
 */
export default function Signals() {
  // §W-04：与量化页同款——子页签写进 URL，刷新后仍停在「动态仓位」。
  const [sp, setSp] = useSearchParams()
  const tab = (sp.get('tab') === 'decisions' || sp.get('tab') === 'trades') ? sp.get('tab') : 'signals'
  const setTab = (v) => setSp(v === 'decisions' || v === 'trades' ? { tab: v } : {}, { replace: true })
  // 策略信号列表
  const [signals, setSignals] = useState([])
  // §TRADE-LIST（2026-11-11）：交易列表（placed 决策）单独拉取；无权限/为空 ⇒ tab 不渲染
  const [tradeItems, setTradeItems] = useState([])
  const tradeCount = tradeItems.length
  // 已展开分时图的信号代码集合
  const [klineOpen, setKlineOpen] = useState(new Set())
  // 当前等级筛选（all/strong/observe/mute）
  const [activeFilter, setActiveFilter] = useState('all')
  // 当前战法筛选
  const [activeStrategy, setActiveStrategy] = useState('all')
  // §F1 代码/名称搜索关键字（此前 Signals 页没有搜索框，信号多时只能肉眼扫表）
  const [q, setQ] = useState('')
  // §F1 首屏加载态：区分"还没取到数据"与"取到了但没有信号"
  const [loading, setLoading] = useState(true)
  // §M-9（2026-09-22 修复批）三态分离：error 独立成态。旧实现首载失败被 catch 吞掉后
  // 落到 :466 的 empty="暂无信号"，用户把「后端 500」读成「今天真没信号」。
  // English: §M-9 — load errors render their own retryable banner instead of the empty state.
  const [loadErr, setLoadErr] = useState('')
  // 买入/忽略确认弹窗显隐
  const [showConfirm, setShowConfirm] = useState(false)
  // 日志弹窗显隐
  const [showLog, setShowLog] = useState(false)
  // 移动端底部操作面板对应的信号
  const [sheetSignal, setSheetSignal] = useState(null)
  // §F3 全局个股详情抽屉目标（{code,name,price,changePct}），null=关闭
  const [detail, setDetail] = useState(null)
  // 模拟盘是否启用（决定是否显示「模拟买入」）
  const [paperOn, setPaperOn] = useState(false)
  // §PERM-GATE 20260918：模拟买入走 POST /api/paper/buy（admin 守卫，server.go:600），
  // 成员显示按钮必 403；仅管理员渲染入口。
  const admin = api.isAdmin()
  // §SHORT-4 做空开关（决策⑤）：关闭时列表整体隐藏做空信号；开启后追加方向筛选与红徽标
  const [shortEnabled, setShortEnabled] = useState(false)
  // 2026-11-10 owner 需求：板块过滤三开关读数（科创/创业/北交所，null=未取到→不过滤，与历史行为一致）
  const [boardFilterCfg, setBoardFilterCfg] = useState(null)
  // 当前方向筛选（all/做多/做空，仅做空开关开启时生效）
  const [activeDir, setActiveDir] = useState('all')
  // 待确认交易的信号对象
  const [tradeTarget, setTradeTarget] = useState({})
  // 待确认交易动作（buy=买入 / ignore=忽略）
  const [tradeAction, setTradeAction] = useState('')
  // §0925EVE-W3-I（E2）模拟买入弹窗的目标信号（null=关闭）：替代原 window.prompt 逐步问询
  const [paperTarget, setPaperTarget] = useState(null)
  // §0925EVE-W3-I（E2）模拟买入弹窗的受控表单：price=买入价文本（留空按实时价）、qty=手数文本
  const [paperForm, setPaperForm] = useState({ price: '', qty: '1' })
  // §F5 兜底轮询定时器（20s，此前 5s；新信号主要靠 SSE scan 即时刷新）
  const timer = useRef(null)

  // §M-10 轮询请求代号守卫（本页单一 load 通道）
  const loadGuard = useRef(null)
  if (!loadGuard.current) loadGuard.current = createStaleGuard()
  // 页面可见性变化处理函数
  const visHandler = useRef(null)
  // §修复 P2#23：受控排序——所有列可点击表头排序（此前表格完全没有 sorter，点表头无反应），
  // 受控状态保证轮询整体替换信号列表时用户选择的排序不被重置。
  // 2026-11-10 owner 需求（排序修复）：受控 data 下 TDesign 内部排序被父组件数据覆盖、点表头
  // 无反应——sort 状态现在只管图标与方向，数据排序在渲染层自行应用（见 filteredSignals 之后）。
  // English: P2#23 — controlled sort; since 2026-11-10 the sort state drives an explicit
  // render-layer sort of the data (TDesign's internal sort is clobbered by controlled `data`).
  const [sort, setSort] = useState(null)

  // 从信号列表中提取全部战法名称作为筛选下拉选项（去重）
  const strategyOptions = Array.from(new Set(signals.map((s) => s.strategy).filter(Boolean)))

  // §SHORT-4 做空显隐（决策⑤）：开关关闭时做空战法信号不进列表；开启后按方向筛选。
  // 2026-11-10 owner 需求：方向判定不再用 `(s.direction || '做多')` 盲兜底（做空战法信号
  // direction 缺失时会漏进做多筛选）——缺失时按战法类型判断（isShortSignal）。
  // English: direction fallback now consults the bear-tactic list instead of assuming 做多.
  const dirScoped = shortEnabled
    ? signals.filter((s) => activeDir === 'all' || (s.direction || (isShortSignal(s) ? '做空' : '做多')) === activeDir)
    : signals.filter((s) => !isShortSignal(s))
  // 按等级筛选、战法筛选，并过滤掉「预期差」非标准评级信号
  let filteredSignals = dirScoped
    .filter((s) => (activeFilter !== 'all' ? s.remind_level === activeFilter : true))
    .filter((s) => (activeStrategy !== 'all' ? s.strategy === activeStrategy : true))
    // 过滤掉「预期差」战法（非标准评级信号，不在列表展示）
    .filter((s) => s.strategy !== '预期差')
  // 2026-11-10 owner 需求：板块过滤前端兜底（后端已在 /api/signals 下发层过滤；
  // 这里挡旧一轮轮询载荷与缓存残留，口径与后端 StockBoardOf 一致）
  if (boardFilterCfg) {
    filteredSignals = filterByBoardFilter(filteredSignals, boardFilterCfg)
  }
  // §F1 搜索框生效：代码或名称模糊匹配（空串时不过滤）
  if (q.trim()) {
    const kw = q.trim().toLowerCase()
    filteredSignals = filteredSignals.filter((s) =>
      (s.code || '').toLowerCase().includes(kw) || (s.name || '').toLowerCase().includes(kw))
  }

  // 2026-11-10 owner 需求（排序修复）：受控 data 下 TDesign 的内部排序会被父组件下一轮渲染
  // 重新下发的未排序 data 覆盖（useSorter 的 tData 受控同步回弹），点表头"看起来没反应"。
  // 改为渲染层自行应用排序：sort 状态仍由表头 onSortChange 维护，数据在这里排好再交给
  // Table——20s 轮询整体替换 signals 后排序保持（状态在，每次渲染都按当前 sort 重排）。
  // English: TDesign's internal sort is clobbered by the controlled `data` prop on re-render;
  // apply the sort ourselves so header clicks take effect and survive the polling replace.
  const sorters = {
    code: sorterStr('code'),
    name: sorterStr('name'),
    price: sorterNum('price'),
    change_pct: sorterNum('change_pct'),
    strategy: sorterStr('strategy'),
    strategy_type: sorterStr('strategy_type'),
    direction: sorterStr('direction'),
    level: sorterStr('level'),
    remind_level: sorterStr('remind_level'),
    action: sorterStr('action'),
    generated_at: sorterStr('generated_at'),
    total_score: sorterNum('total_score'),
    d1: sorterNum('d1'), d2: sorterNum('d2'), d3: sorterNum('d3'), d4: sorterNum('d4'),
    confidence: sorterNum('confidence'),
  }
  // TDesign 的 sort 可能是数组（multipleSort）或对象；取最新一项，避免 sortBy 取不到时
  // 整表回落成引擎原始顺序（owner 看到的"点了没排/乱序"）。
  const active = Array.isArray(sort) ? sort[sort.length - 1] : sort
  const sortBy = active && (active.sortBy || active.colKey)
  let sortedSignals = filteredSignals
  if (sortBy && sorters[sortBy]) {
    const cmp = sorters[sortBy]
    sortedSignals = [...filteredSignals].sort(active.descending ? (a, b) => cmp(b, a) : cmp)
  }

  // 根据操作结果弹出成功/失败提示
  function showFeedback(msg, type) {
    if (type === 'ok') MessagePlugin.success(msg)
    else MessagePlugin.error(msg)
  }

  // 判断信号是否来自研究战法库（有独立资金池）
  function hasStrategyPool(s) {
    if (!s) return false
    const id = s.strategy_id || ''
    if (id.startsWith('fac_') || id.startsWith('pat_')) return true
    return !!s.strategy_type
  }

  // 打开买入/忽略确认弹窗
  function confirmTrade(s, action) {
    setTradeTarget(s)
    setTradeAction(action)
    setShowConfirm(true)
  }

  // 执行买入或忽略操作并刷新信号列表
  // §F-1/F-3（20260917）：忽略带战法定位（后端墓碑，绝不触下单）；买入在链路未启用时收到
  // status=noop+原因，明确提示而非伪装成功。
  async function doAction(action) {
    try {
      const res = await api.actionSignal(tradeTarget.code, action, tradeTarget.strategy)
      setShowConfirm(false)
      if (res && res.status === 'noop') {
        MessagePlugin.warning(res.reason || '实盘链路未启用，本次操作未执行；模拟成交请用「模拟买入」')
      } else if (res && res.status === 'ignored') {
        MessagePlugin.success('已忽略 ' + tradeTarget.code)
      }
      await load()
    } catch (e) {
      setShowConfirm(false)
      MessagePlugin.error('操作失败: ' + e.message)
    }
  }

  // 展开/收起指定代码的分时图
  function toggleKline(code) {
    setKlineOpen((prev) => {
      const next = new Set(prev)
      if (next.has(code)) next.delete(code)
      else next.add(code)
      return next
    })
  }

  // 移动端点击行时打开底部操作面板
  function onRowTap(s) {
    if (window.innerWidth > 768) return
    setSheetSignal(s)
  }

  // 将信号对应个股加入自选股
  async function collectToWatchlist(s) {
    try {
      await api.addWatchlist(s.code)
      showFeedback('已收藏 ' + s.code, 'ok')
    } catch (e) {
      showFeedback('收藏失败: ' + e.message, 'err')
    }
  }

  // §0925EVE-W3-I（条目㉒/E2）在模拟盘按指定价格/数量买入该信号个股。
  // 旧实现用 window.prompt/window.confirm/window.alert 三连问询，Android WebView 壳对原生
  // 对话框默认静默忽略（移动壳是真实使用面），流程在手机上直接卡死。改为受控 Dialog +
  // 输入框：本函数只负责打开弹窗并按原默认值预填（实时价 s.price||s.close、1 手），
  // 提交流程见 submitPaperBuy；业务口径（手→股 ×100、留空价按实时价）完全不变。
  // English: §0925EVE-W3-I — paper buy now opens a controlled TDesign Dialog pre-filled with
  // the same defaults; submission logic lives in submitPaperBuy. WebView shells ignore native prompts.
  function paperBuy(s) {
    setPaperTarget(s)
    setPaperForm({ price: String(s.price || s.close || '') })
  }

  // §0925EVE-W3-I（E2）模拟买入弹窗「确认」：校验手数 → confirmDialog 二次确认（沿用原确认
  // 文案）→ 提交后端。失败/非法输入用 MessagePlugin 提示且弹窗保留可修改（旧 alert 后流程即断）。
  async function submitPaperBuy() {
    if (!paperTarget) return

    // §DYN-SIZE-v3：手动买入不再手填股数，数量由动态仓位（池权益×缩放+35%额度+现金）决定。
    const price = parseFloat(paperForm.price)

    // 价格为空按实时价成交，有价格则用指定价格；二次确认后才提交。
    const confirmMsg = (!isNaN(price) && price > 0)
      ? `确认模拟买入 ${paperTarget.code} ${paperTarget.name || ''} @${price.toFixed(2)}？数量按动态仓位计算。`
      : `确认模拟买入 ${paperTarget.code} ${paperTarget.name || ''}？将按实时价成交，数量按动态仓位计算。`
    if (!(await confirmDialog(confirmMsg, '模拟买入确认'))) return

    // 关闭输入弹窗（取消/关闭可留弹窗改数值，仅真正提交后收起）
    setPaperTarget(null)

    // qty 传 0：后端 dynamic 模式走动态预算（legacy 模式回退固定金额）。
    try {
      await api.buyPaperPosition(paperTarget.code, paperTarget.name || '', paperTarget.strategy || '', paperTarget.price || 0, isNaN(price) || price <= 0 ? 0 : price, 0, paperTarget.strategy_type || '', paperTarget.strategy_id || '')
      MessagePlugin.success(`已模拟买入 ${paperTarget.code}`)
    } catch (e) {
      MessagePlugin.error(e.message || '模拟买入失败')
    }
  }

  // 加载当前策略信号列表
  // §M-9（2026-09-22 修复批）失败置 error 态（可重试横幅），成功清态；
  // 轮询期间的瞬时失败保留旧列表，只在列表尚空时展示错误分支，避免闪扰。
  async function load() {
    // §M-10（2026-09-22 PM 批清扫）：20s 轮询与 SSE/操作触发可交错，
    // 旧请求的迟到响应不得覆盖更新一轮数据（整包丢弃，loading 态由最新一轮收口）。
    const token = loadGuard.current.begin()
    try {
      const list = await api.fetchSignals()
      if (loadGuard.current.isStale(token)) return
      setSignals(list)
      setLoadErr('')
      // §TRADE-LIST：403（无权限）静默 ⇒ 交易列表 tab 不渲染；有权限则每轮跟随刷新
      try {
        const t = await api.fetchTradeSignals()
        if (loadGuard.current.isStale(token)) return
        setTradeItems(Array.isArray(t.trades) ? t.trades : [])
      } catch (_) {
        if (loadGuard.current.isStale(token)) return
        setTradeItems([])
      }
    } catch (e) {
      if (loadGuard.current.isStale(token)) return
      setLoadErr(e && e.message ? String(e.message) : '信号列表加载失败（网络/服务异常）')
    }
    if (loadGuard.current.isStale(token)) return
    // §F1 首屏 loading 结束（后续 5s 轮询不重复转 loading，仅首帧需要）
    setLoading(false)
  }

  // 探测模拟盘开关状态
  async function probePaper() {
    try { setPaperOn(!!(await api.fetchPaperState()).enabled) } catch (_) {}
  }

  // §SHORT-4 探测做空开关（关闭时隐藏全部做空内容）
  async function probeShort() {
    try { setShortEnabled(!!(await api.fetchShortStatus()).short_enabled) } catch (_) {}
  }

  // 2026-11-10 owner 需求：探测板块过滤三开关（关闭的板块在列表兜底过滤；取不到=不过滤）
  async function probeBoardFilter() {
    try { setBoardFilterCfg(await api.fetchBoardFilterStatus()) } catch (_) { setBoardFilterCfg(null) }
  }

  // §F5 SSE 新信号/扫描到达时刷新列表（改走 App 单连接扇出的事件总线，不再各页自建 SSE 连接）
  const unsubBus = useRef(null)
  // 事件总线回调：收到「新信号」或「完成一轮扫描」事件时重新拉取信号列表
  function handleSSE(msg) {
    if (msg.signal || msg.type === 'scan') load()
  }

  // 挂载时加载信号、探测模拟盘、启动轮询与 SSE；处理页面可见性变化
  useEffect(() => {
    load()
    probePaper()
    probeShort()
    probeBoardFilter()
    // §F5 兜底轮询由 5s 降为 20s（信号看板需较实时）；新信号主要靠 SSE `scan` 即时刷新
    timer.current = setInterval(load, 20000)
    visHandler.current = () => {
      if (document.hidden) {
        if (timer.current) { clearInterval(timer.current); timer.current = null }
      } else if (!timer.current) {
        load()
        timer.current = setInterval(load, 20000)
      }
    }
    document.addEventListener('visibilitychange', visHandler.current)
    // §F5 订阅事件总线（App 拥有唯一 SSE 连接并分发）
    unsubBus.current = on(['scan', 'message'], handleSSE)

    // 清理：清除轮询定时器、移除可见性监听、取消事件总线订阅
    return () => {
      if (timer.current) clearInterval(timer.current)
      if (visHandler.current) document.removeEventListener('visibilitychange', visHandler.current)
      if (unsubBus.current) unsubBus.current()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // 信号表格列定义：代码、名称、现价/涨跌、策略、总分、等级、
  // D1-D4 维度评分、分时展开按钮、买入/忽略/模拟买入/收藏操作
  // 排序：代码/名称/策略/generated_at 字符串比较，现价/涨跌/总分数值比较（§修复 P2#23 补齐）
  const columns = [
    // 代码列：支持按代码字符串排序
    { colKey: 'code', title: '代码', width: 85, sorter: sorterStr('code') },

    // 名称列：个股简称，无名称时显示 '-'
    { colKey: 'name', title: '名称', width: 95, sorter: sorterStr('name'), cell: ({ row }) => row.name || '-' },

    {
      colKey: 'price', title: '现价/涨跌', width: 130, sorter: sorterNum('price'),
      // §N-12d：只有 price_kind=live 才是现价；trigger 是信号触发价，必须显示为 — 并注明，
      // 旧写法把触发价渲染成「¥xx.xx +0.00%」，客户会当成真实现价。
      // §HISQUOTE（2026-10-22）：缺行情显示「无行情」而不是 ¥0.00 / 0.00%。两处独立判据——
      //   · price_kind 非 live（trigger/none）；
      //   · price_kind 缺失或为 live 但 price<=0（旧载荷/上游漏填）→ 同样按无行情处理。
      // 涨跌幅缺失（null/undefined）显示「—」，只有真的 0 才显示 0.00%：缺数≠平盘。
      cell: ({ row }) => {
        const kind = row.price_kind || 'live'
        const price = Number(row.price)
        const hasLive = kind === 'live' && price > 0
        if (!hasLive) {
          const isTrigger = kind === 'trigger' && price > 0
          return (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
              <span style={{ color: 'var(--app-faint)' }} data-testid="sig-no-live-price">—</span>
              <span className="muted" style={{ fontSize: 11 }}>
                {isTrigger ? '触发价 ¥' + price.toFixed(2) : '无行情'}
              </span>
            </div>
          )
        }
        const chg = row.change_pct
        const hasChg = chg !== null && chg !== undefined && Number.isFinite(Number(chg))
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
            <span title={row.quote_at ? '行情截至 ' + row.quote_at : undefined}>¥{price.toFixed(2)}</span>
            <span
              style={{ color: hasChg ? chgColor(chg) : 'var(--app-faint)' }}
              data-testid={hasChg ? undefined : 'sig-live-chg-empty'}
            >
              {hasChg ? `${Number(chg) > 0 ? '+' : ''}${Number(chg).toFixed(2)}%` : '—'}
            </span>
          </div>
        )
      },
    },
    {
      colKey: 'strategy', title: '策略', width: 120, sorter: sorterStr('strategy'),
      // §SHORT-4 做空战法信号：红「空」徽标 + 动作中文（卖出=持有个股走弱平仓 / 规避=非持仓）
      cell: ({ row }) => (row.direction === '做空' ? (
        <span style={{ display: 'inline-flex', gap: 4, alignItems: 'center' }}>
          <Tag theme="danger" size="small">空</Tag>
          <span>{row.strategy}</span>
          <Tag theme={row.action === 'sell' ? 'danger' : 'warning'} size="small" variant="light">{row.action === 'sell' ? '卖出' : '规避'}</Tag>
        </span>
      ) : row.strategy),
    },
    {
      // §FIX-0921 信号产生时间列（2026-09-01 用户需求）：展示信号生成时间戳，
      // 用户可判断信号新旧（此前只有现价/策略，无法区分是早盘还是午后产生的信号）
      colKey: 'generated_at', title: '产生时间', width: 155,
      sorter: sorterStr('generated_at'),
      cell: ({ row }) => <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>{row.generated_at || '-'}</span>,
    },
    {
      colKey: 'total_score', title: '总分', width: 70, sorter: sorterNum('total_score'),
      cell: ({ row }) => (row.total_score != null ? row.total_score.toFixed(0) : '—'),
    },
    {
      // 2026-12-16 §3.3/§5.3：横截面分位 rank_score 与准入阻断原因（block_*）只读展示
      colKey: 'rank_score', title: '排序分位/阻断', width: 130,
      cell: ({ row }) => {
        const rs = row.rank_score != null ? row.rank_score : (row.meta && row.meta.rank_score)
        const block = row.block_reason || (row.reasons && row.reasons.block) || ''
        return (
          <span style={{ fontSize: 12 }}>
            {rs != null ? `分位 ${Number(rs).toFixed(2)}` : '—'}
            {block ? <span style={{ color: 'var(--app-down)', marginLeft: 6 }}>{block}</span> : null}
          </span>
        )
      },
    },

    // 信号等级列：按 level/remind_level 映射为 交易/观望/可开仓/观察/静默 标签
    {
      colKey: 'level', title: '等级', width: 90,
      cell: ({ row }) => {
        const lv = row.level === '交易' ? '交易'
          : row.level === '观望' ? '观望'
          : row.remind_level === 'strong' ? '可开仓'
          : row.remind_level === 'observe' ? '观察' : '静默'
        const theme = row.remind_level === 'strong' ? 'danger' : row.remind_level === 'observe' ? 'warning' : 'default'
        return <Tag theme={theme} size="small">{lv}</Tag>
      },
    },

    // D1-D4 维度评分列：四色标签（红/黄/蓝/绿）展示各维度分数与描述
    // §0929DIM2：数值口径走 dimValueText（不再把 0~1 的原始强度值取整成 0），
    // 单键总述战法（因子/形态/做空系）的 D3/D4 明确标注「不适用」并说明格子里是什么。
    {
      colKey: 'detail', title: 'D1/D2/D3/D4', minWidth: 220,
      cell: ({ row }) => {
        const na = dimNaMode(row)
        // 「不适用」只说明"这一维没有依据文本"，格子里那个数仍然如实留着（它对战法内部排序有意义，
        // 抹掉会让这一行看起来像缺数据）。
        const naTag = (
          <em style={{ fontStyle: 'normal', color: 'var(--td-text-color-placeholder)' }}>不适用</em>
        )
        return (
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', alignItems: 'center' }}>
            {/* D1 事件维度（红） */}
            <span title={'D1事件: ' + (row.d1_reason || row.d1_event || '无事件') + (row.d1_blocked ? '（负面拦截）' : '')}
              style={{ color: 'var(--app-up)', background: 'rgba(227,77,89,0.10)', padding: '0 5px', borderRadius: 3, whiteSpace: 'nowrap' }}>
              {row.d1_score && (row.d1_reason || row.d1_event)
                ? <em style={{ fontStyle: 'normal' }}>{d1Tag(row)}</em>
                : dimValueText(row.d1)}
            </span>
            {/* D2 龙头/动量维度（黄）：无依据文本时后端兜底板块名，故不打「不适用」 */}
            <span title={'D2: ' + (row.d2_desc || '')} style={{ color: 'var(--td-warning-color)', background: 'rgba(250,173,20,0.10)', padding: '0 5px', borderRadius: 3, whiteSpace: 'nowrap' }}>
              {dimValueText(row.d2)}{row.d2_desc && <em style={{ fontStyle: 'normal' }}>{shortDesc(row.d2_desc)}</em>}
            </span>
            {/* D3 N形/结构维度（蓝） */}
            <span title={na ? 'D3: 该战法不出四维评分，这里是它自己的原始强度值（无维度依据）' : 'D3: ' + (row.d3_desc || '')}
              style={{ color: 'var(--app-accent)', background: 'rgba(79,195,247,0.10)', padding: '0 5px', borderRadius: 3, whiteSpace: 'nowrap' }}>
              {dimValueText(row.d3)}{row.d3_desc ? <em style={{ fontStyle: 'normal' }}>{shortDesc(row.d3_desc)}</em> : (na ? naTag : null)}
            </span>
            {/* D4 基本面/回踩维度（绿） */}
            <span title={na ? 'D4: 该战法不出四维评分，这里是它自己的原始强度值（无维度依据）' : 'D4: ' + (row.d4_desc || '')}
              style={{ color: 'var(--app-down)', background: 'rgba(0,168,112,0.10)', padding: '0 5px', borderRadius: 3, whiteSpace: 'nowrap' }}>
              {dimValueText(row.d4)}{row.d4_desc ? <em style={{ fontStyle: 'normal' }}>{shortDesc(row.d4_desc)}</em> : (na ? naTag : null)}
            </span>
          </div>
        )
      },
    },

    // 分时展开按钮列：点击展开/收起该信号个股的分时图
    {
      colKey: 'kline', title: '分时', width: 80,
      cell: ({ row }) => (
        <Button size="small" variant="outline" theme="primary"
          onClick={(e) => { e.stopPropagation(); toggleKline(row.code) }}>
          {klineOpen.has(row.code) ? '收起' : '分时'}
        </Button>
      ),
    },

    // 操作列：买入/忽略/模拟买入/收藏按钮，按信号状态与模拟盘开关动态显示
    {
      colKey: 'action', title: '操作', width: 180,
      cell: ({ row }) => (
        <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
          {/* 主操作：买入（可开仓）/忽略（已标记）/无操作。
              §H3（2026-09-22）：POST /api/action 已升 adminMiddleware——ignore 写的是运营账号
              引擎的信号簿（ctrlFor 恒取 operator），成员按钮点了只会 403，对非管理员隐藏。 */}
          {admin && row.can_open ? (
            <Button size="small" theme="danger" onClick={(e) => { e.stopPropagation(); confirmTrade(row, 'buy') }}>买入</Button>
          ) : admin && row.action === 'buy' ? (
            <Button size="small" variant="outline" theme="default" onClick={(e) => { e.stopPropagation(); confirmTrade(row, 'ignore') }}>忽略</Button>
          ) : (
            <span className="muted">—</span>
          )}
          {/* 模拟买入：仅已准入+有策略池的信号 */}
          {admin && paperOn && row.can_open && hasStrategyPool(row) && (
            <Button size="small" variant="outline" theme="success" onClick={(e) => { e.stopPropagation(); paperBuy(row) }}
              title="模拟买入归入该信号所属战法资金池（非战法信号不可买）">模拟买入</Button>
          )}
          {/* 收藏按钮：已忽略信号可收藏到自选股 */}
          {!row.can_open && row.action !== 'buy' && (
            <Button size="small" variant="outline" theme="default" onClick={(e) => { e.stopPropagation(); collectToWatchlist(row) }}>收藏</Button>
          )}
        </div>
      ),
    },
  ]

  // 移动端底部操作面板按钮统一样式
  function sheetBtnStyle(color) {
    return {
      width: '100%', padding: 14, borderRadius: 8, border: 'none',
      background: 'var(--app-surface-2)', color, fontSize: 16, cursor: 'pointer', marginBottom: 8, textAlign: 'center',
    }
  }

  {/* 页面整体布局：顶部筛选工具栏 + 信号表格 + 移动端底部操作面板 + 确认弹窗 + 日志弹窗 */}
  return (
    <div className="page">
      {/* §W-04 子页签：宽表「今日动态仓位」原本压在信号表上方，把信号列表挤到首屏之外。
          destroyOnHide 保证切走即卸载（该卡自带轮询，不在后台偷跑）。 */}
      <Tabs value={tab} onChange={setTab}>
        <Tabs.TabPanel value="signals" label="信号列表">
      {/* 工具栏卡片：页面标题 + 等级筛选按钮组 + 战法下拉筛选 + 日志入口 */}
      <Card style={{ marginBottom: 16 }}>
        <div className="toolbar" style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
          <h2 style={{ fontSize: 18, fontWeight: 600, margin: 0 }}>策略信号</h2>
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
            {/* 等级筛选按钮组：全部/强/达标/观察 */}
            {FILTERS.map((f) => (
              <Button key={f.key} size="small" variant={activeFilter === f.key ? 'base' : 'outline'}
                theme={activeFilter === f.key ? 'primary' : 'default'} onClick={() => setActiveFilter(f.key)}>
                {f.label}
              </Button>
            ))}
            {/* §F1 代码/名称搜索框（与收藏筛选同口径：命中代码或名称任一） */}
            <Input size="small" value={q} onChange={(v) => setQ(v)} placeholder="搜索代码/名称" clearable style={{ width: 150 }} />
            {/* §SHORT-4 方向筛选（仅做空开启时出现） */}
            {shortEnabled && (
              <Select value={activeDir} onChange={(v) => setActiveDir(v)} size="small" style={{ width: 110 }}
                options={[{ label: '全部方向', value: 'all' }, { label: '做多', value: '做多' }, { label: '做空', value: '做空' }]} />
            )}
            {/* 战法下拉筛选 */}
            <Select value={activeStrategy} onChange={(v) => setActiveStrategy(v)} size="small" style={{ width: 160 }}
              options={[{ label: '全部策略', value: 'all' }, ...strategyOptions.map((st) => ({ label: st, value: st }))]} />
            {/* 日志入口按钮 */}
            <Button size="small" variant="outline" theme="primary" onClick={() => setShowLog(true)}>📋 日志</Button>
          </div>
        </div>
      </Card>

      {/* §M-9（2026-09-22 修复批）错误态独立横幅：轮询失败但仍有旧列表时保留数据展示、另给可重试提示；
          空列表分支见下方 Table empty 三态（loading / error / empty 互不共用）。 */}
      {loadErr && (
        <div style={{ marginBottom: 12, padding: '8px 12px', borderRadius: 6, background: 'var(--app-warn-bg, #fff7e6)', border: '1px solid var(--app-warn-border, #ffd591)', color: 'var(--td-warning-color)', fontSize: 12, display: 'flex', alignItems: 'center', gap: 10 }}>
          <span>⚠ 信号加载失败：{loadErr}（下方列表为上一次成功数据或空，不代表服务器现状）</span>
          <Button size="small" variant="outline" theme="warning" onClick={load}>重试</Button>
        </div>
      )}


      {/* 信号表格：展示筛选后的策略信号列表，支持表头排序、展开行时图、行点击触发移动端面板。
          2026-11-10 owner 需求：data 改传渲染层已排序的 sortedSignals（受控 data 下 TDesign
          内部排序会被父组件数据覆盖，见上方排序修复注释）；sort/onSortChange 继续管图标态。 */}
      <Card>
        <Table
          rowKey="code"
          data={sortedSignals}
          columns={columns}
          sort={sort}
          // 2026-11-11 owner 实锤：TDesign 的 sort 可能是数组（多列排序），旧代码只取
          // sort[0] ⇒ 再点其它列时排序键被第一列「锁住」，列表不动。显式关掉多列排序，
          // 并把回调归一成单对象（取最新一次点击），保证每次点击都换列生效。
          multipleSort={false}
          onSortChange={(val) => setSort(Array.isArray(val) ? (val[val.length - 1] || null) : (val || null))}
          size="small"
          expandedRow={({ row }) => (
            <MinuteView code={row.code} name={row.name} />
          )}
          expandedRowKeys={[...klineOpen]}
          onExpandChange={(keys) => setKlineOpen(new Set(keys))}
          onRowClick={(ctx) => onRowTap(ctx.row)}
          // §FIX-20260902 信号一页全显：此前 pagination={{ pageSize:10, totalContent:true }}
          // 把第 11+ 条信号藏到第 2 页，且 tdesign 未传 total 时页脚错显「共 0 条数据」、
          // 下一页按钮不可用——「全部 vs 分战法」数量对不上的根因。改为关闭分页直接展示全部。
          pagination={false}
          // §F1 长列表固定表头：滚动时列名不再消失（信号一页全显后尤其需要）
          fixedHeader
          maxHeight="calc(100vh - 268px)"
          // §M-9（2026-09-22 修复批）空行三态分离：loading=加载中 / error=失败可重试（上方横幅已含
          // 详情，这里只给短文案）/ 真空=「暂无信号」。旧实现错误伪装成空态。
          empty={loading ? '加载信号中…' : loadErr ? '信号加载失败，请点上方「重试」' : '暂无信号'}
        />
      </Card>
        </Tabs.TabPanel>

        {/* §TRADE-LIST（2026-11-11 owner 需求）：交易列表 = 全套脑侧规则（动态仓位/额度帽/
            关键读数拦截…）跑完后 stage=placed 的**下单信号**。有就显示这个 tab，一条都没有
            就不渲染（"没有就不显示"）；弹窗提醒同样只推这份清单（SignalCardModal 同源）。 */}
        {/* 2026-11-11 owner：admin 找不到这个 tab——改为**常显**，空态说明「今日暂无实盘
            下单信号」，避免「有数据才渲染」让 tab 蒸发。 */}
        <Tabs.TabPanel value="trades" label={`交易列表 ${tradeCount}`}>
          <div data-testid="trade-list-note" className="muted" style={{ marginBottom: 8 }}>
            以下每条都已通过全套脑侧规则（信号准入 → 动态仓位 → 三道额度帽 → 关键读数），
            是**下单信号**而非原始提醒；盒内 12 闸（确认窗/VWAP/集中度等）仍是下单前最后一道。
          </div>
          {tradeCount === 0 ? (
            <Card>
              <div data-testid="trade-list-empty" className="muted" style={{ padding: '18px 0', textAlign: 'center' }}>
                今日暂无实盘下单信号（全套规则 placed 为空）· 纸面/被拦的决策请看「动态仓位」tab
              </div>
            </Card>
          ) : (
          <Card>
            <Table rowKey={(r) => `${r.signal_id}|${r.code}`} data={tradeItems} size="small" bordered
              columns={[
                { colKey: 'at', title: '计算时刻', width: 110, cell: ({ row }) => <span style={{ fontSize: 12 }}>{String(row.at || '').replace('T', ' ').slice(11, 19) || '—'}</span> },
                { colKey: 'code', title: '代码', width: 95, cell: ({ row }) => <b>{row.code}</b> },
                { colKey: 'name', title: '名称', width: 100, cell: ({ row }) => String(row.card?.stock_name || '—') },
                { colKey: 'channel', title: '通道', width: 80, cell: ({ row }) => <Tag size="small" variant="light" theme={row.channel === 'manual' ? 'warning' : 'primary'}>{row.channel === 'manual' ? '手动' : row.channel === 'paper' ? '纸面' : '实盘'}</Tag> },
                { colKey: 'strategy_key', title: '战法', width: 120, ellipsis: true },
                // §TRADE-LIST（2026-11-11 owner）：必须写清楚买入还是卖出——方向取信号卡 side（买入/卖出）
                // §SIDE-VOCAB（2026-11-20）：词表补了 观察/持有（引擎真实在发的 action=watch）。
                // 非买卖两档不许染成绿色（绿色在这里是"卖出"的意思），否则观察卡看着像一张卖单。
                { colKey: 'side', title: '方向', width: 80, cell: ({ row }) => { const side = String(row.card?.side || ''); const theme = side.indexOf('买') >= 0 ? 'danger' : side.indexOf('卖') >= 0 ? 'success' : 'default'; return <Tag size="small" variant="light" theme={theme}>{side || '—'}</Tag> } },
                { colKey: 'qty', title: '股数', width: 80, cell: ({ row }) => `${Number(row.qty) || 0} 股` },
                { colKey: 'price', title: '参考价', width: 90, cell: ({ row }) => row.price_kind === 'live' ? `¥${Number(row.price).toFixed(2)}` : '—' },
                { colKey: 'money', title: '金额', width: 110, cell: ({ row }) => `¥${(Number(row.notional) || 0).toLocaleString('zh-CN', { maximumFractionDigits: 0 })}` },
                { colKey: 'target', title: '目标 / 当前 / 剩余', width: 170, cell: ({ row }) => <span style={{ fontSize: 12 }}>{`${Number(row.target || 0).toLocaleString('zh-CN', { maximumFractionDigits: 0 })} / ${Number(row.cur_strat || 0).toLocaleString('zh-CN', { maximumFractionDigits: 0 })} / ${Number(row.room || 0).toLocaleString('zh-CN', { maximumFractionDigits: 0 })}`}</span> },
                { colKey: 'weak', title: '读数', width: 110, cell: ({ row }) => row.missing_key_input || row.cash_stale ? <Tag size="small" theme="warning" variant="light">弱提醒 · 缺读数</Tag> : <Tag size="small" theme="success" variant="light">完整</Tag> },
              ]}
            />
          </Card>
          )}
        </Tabs.TabPanel>
        <Tabs.TabPanel value="decisions" label="动态仓位" destroyOnHide>
          {/* §DECISION-TODAY：今日动态仓位计算过程（因子→目标→额度帽→结果/拒因；含被拦信号）。
              原在信号列表上方，宽表把列表挤到首屏之外；owner 2026-10-29 要求单独开一个子页。 */}
          <SignalDecisionsCard />
        </Tabs.TabPanel>
      </Tabs>

      {/* 移动端底部操作面板：点击行时弹出，提供买入/模拟买入/忽略/收藏/分时等快捷操作。
          §W-04：面板与两个 Dialog 留在 Tabs **外层**——它们不属于任何一页，
          跟着页面生命周期走（切页签时买入弹窗不该被卸载）。 */}
      {sheetSignal && (
        <div style={{
          position: 'fixed', inset: 0, zIndex: 300, background: 'rgba(0,0,0,0.6)',
          display: 'flex', alignItems: 'flex-end',
        }} onClick={() => setSheetSignal(null)}>
          <div style={{
            width: '100%', background: 'var(--app-surface)', borderRadius: '14px 14px 0 0',
            padding: '10px 12px calc(10px + env(safe-area-inset-bottom, 0px))',
          }} onClick={(e) => e.stopPropagation()}>
            <div style={{ fontSize: 14, color: 'var(--app-muted-2)', textAlign: 'center', padding: '8px 0 12px', borderBottom: '1px solid #eef0f3', marginBottom: 8 }}>
              {sheetSignal.code} {sheetSignal.name || ''} · {sheetSignal.strategy}
            </div>
            {sheetSignal.can_open && (
              <button style={sheetBtnStyle('#FF4D4F')} onClick={() => { const s = sheetSignal; setSheetSignal(null); confirmTrade(s, 'buy') }}>买入</button>
            )}
            {/* 模拟买入按钮：仅当信号可开仓且模拟盘已开启且信号属于某战法资金池时显示 */}
            {sheetSignal.can_open && admin && paperOn && hasStrategyPool(sheetSignal) && (
              <button style={sheetBtnStyle('#52c41a')} onClick={() => { const s = sheetSignal; setSheetSignal(null); paperBuy(s) }}>模拟买入</button>
            )}
            {sheetSignal.action === 'buy' && (
              <button style={sheetBtnStyle('var(--app-accent)')} onClick={() => { const s = sheetSignal; setSheetSignal(null); confirmTrade(s, 'ignore') }}>忽略</button>
            )}
            {!sheetSignal.can_open && sheetSignal.action !== 'buy' && (
              <button style={sheetBtnStyle('var(--app-accent)')} onClick={() => { const s = sheetSignal; setSheetSignal(null); collectToWatchlist(s) }}>收藏</button>
            )}
            <button style={sheetBtnStyle('var(--app-accent)')} onClick={() => { toggleKline(sheetSignal.code); setSheetSignal(null) }}>
              {klineOpen.has(sheetSignal.code) ? '收起分时' : '展开分时'}
            </button>
            {/* §F3 详情：打开全局个股详情抽屉（实时价+分时/盘口+同码相关信号） */}
            <button style={sheetBtnStyle('#722ed1')} onClick={() => { const s = sheetSignal; setSheetSignal(null); if (s) setDetail({ code: s.code, name: s.name, price: (s.price_kind === 'live' || !s.price_kind) ? s.price : null, changePct: s.change_pct }) }}>详情</button>
            <button style={{ ...sheetBtnStyle('var(--app-muted)'), background: 'var(--app-divider)' }} onClick={() => setSheetSignal(null)}>取消</button>
          </div>
        </div>
      )}

      {/* 交易确认弹窗：展示信号代码/名称/策略/总分/价格，确认后执行买入或忽略 */}
      <Dialog visible={showConfirm} onClose={() => setShowConfirm(false)} header="确认交易"
        onConfirm={() => doAction(tradeAction)} confirmBtn="确认" cancelBtn="取消">
        <p><strong>{tradeTarget.code}</strong> {tradeTarget.name}</p>
        <p>策略: {tradeTarget.strategy}</p>
        <p>总分: {tradeTarget.total_score != null ? tradeTarget.total_score.toFixed(0) : '—'}</p>
        <p>价格: {tradeTarget.price ? '¥' + tradeTarget.price.toFixed(2) : '—'}</p>
      </Dialog>

      {/* §0925EVE-W3-I（条目㉒/E2）模拟买入受控弹窗：替代 window.prompt 问询价格/手数，
          默认值与旧 prompt 一致（实时价预填、1 手）；确认后进 submitPaperBuy 校验+二次确认+提交 */}
      <Dialog visible={!!paperTarget} onClose={() => setPaperTarget(null)} header="模拟买入"
        onConfirm={submitPaperBuy} confirmBtn="确认" cancelBtn="取消">
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div>
            <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 4 }}>标的</div>
            <div>{paperTarget ? `${paperTarget.code} ${paperTarget.name || ''}` : ''}</div>
          </div>
          <div>
            <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 4 }}>买入价（元，留空用实时价）</div>
            <Input value={paperForm.price} onChange={(v) => setPaperForm((f) => ({ ...f, price: v }))} placeholder="留空按实时价成交" />
          </div>
          <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
            数量：按动态仓位自动计算（总资产/池权益 × 缩放，再受行业/单票 35% 额度与现金约束）
          </div>
        </div>
      </Dialog>

      <LogModal visible={showLog} onClose={() => setShowLog(false)} />

      {/* §F3 全局个股详情抽屉：行点开，实时价 + 分时/盘口 + 同码相关信号 */}
      <StockDetailDrawer open={!!detail} code={detail?.code} name={detail?.name}
        price={detail?.price} changePct={detail?.changePct}
        related={{ signals }} onClose={() => setDetail(null)} />
    </div>
  )
}
