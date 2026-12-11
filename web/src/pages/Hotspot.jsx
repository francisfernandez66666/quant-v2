// ── 热点页面 Hotspot.jsx ──
// 展示热点板块（含异动原因弹窗）、全市场个股评分排名、宏观日历、IPO日历、热点资讯。
// 全面使用 TDesign 组件：Card / Table / Dialog / Tag / Button，纯内联样式，无自定义 CSS。
import React, { useState, useEffect, useRef, useMemo } from 'react'
import { Card, Table, Dialog, Tag, Button, Select, MessagePlugin } from 'tdesign-react'
import * as api from '../api/index.js'
import { on } from '../sseBus.js'
import { fetchSignalLogs, fetchStageRecords } from '../api/index.js'
import { useStaleGuard } from '../utils/staleGuard.js' // §P2-I 轮询后到丢弃（统一 hook）
import { useLoadLedger } from '../utils/loadLedger.js' // §P2-J 读取失败按腿记账（共用台账）
import LoadFailBanner from '../components/LoadFailBanner.jsx' // §P2-J 台账红条（单实现，testid 只有一处）
import PagedTable from '../components/PagedTable.jsx' // 受控分页（轮询刷新不再跳回第 1 页）
import { PriceCell, PctCell } from '../components/priceFormat.jsx' // §C7 行情来源契约（缺行情不再显示 ¥0.00）

// ── 工具函数 ──
// 截断异动原因为简短描述
function shortReason(r) {
  if (!r) return ''
  const idx = r.indexOf('，')
  return idx > 0 ? r.slice(0, idx) : r.slice(0, 18)
}

// 根据分数与阈值返回评分单元格颜色（红强 / 橙达标 / 灰偏低）
function scoreColorF(score, pass, strongMin) {
  if (!score || score <= 0) return 'var(--app-text-2)'
  if (score >= strongMin) return 'var(--app-up)'
  if (pass) return 'var(--td-warning-color)'
  return 'var(--app-text-2)'
}

// 安全读取字段值
function val(e, key) {
  const v = e[key]
  if (typeof v === 'string') return v || ''
  return v || 0
}

/**
 * 热点页面组件
 * 展示热点板块、全市场个股评分排名、宏观日历、IPO 日历与热点资讯。
 * @returns {JSX.Element}
 */
export default function Hotspot() {
  const [sectors, setSectors] = useState([])
  const [evals, setEvals] = useState([])
  const [news, setNews] = useState([])
  const [ipoCalendar, setIpoCalendar] = useState([])
  const [reasonTarget, setReasonTarget] = useState(null)
  const [showLog, setShowLog] = useState(false)
  const [logSignals, setLogSignals] = useState([])
  const [logStages, setLogStages] = useState([])
  // 日志批次选择：'all'=平铺全部；数字=只看该轮批次（下拉框按批次区分）
  const [logBatch, setLogBatch] = useState('all')
  const [reanalyzing, setReanalyzing] = useState(false)

  const [sortKey, setSortKey] = useState('')
  const [sortDir, setSortDir] = useState(-1)

  const loadingRef = useRef(false)      // 加载互斥标记（防止重复请求）
  const timerRef = useRef(null)         // 轮询定时器句柄
  const unsubSSERef = useRef(null)      // SSE 取消订阅函数引用
  const visHandlerRef = useRef(null)    // 页面可见性事件处理器引用
  // §P2-I（2026-10-06 修复批 波 6）30s 兜底轮询 + SSE 事件 + 可见性刷新三条腿会交错，
  // 旧请求的迟到响应必须整包丢弃，否则把刚刷出来的板块/评分盖回上一轮值。
  const loadGuard = useStaleGuard()
  // §P2-J 同族（吞错可见化）：每条数据腿的失败状态按腿名记账，页面上出红条。
  // 台账实现走 utils/loadLedger.js 的同一份 hook——本页五路数据各有独立容错，"资讯挂了"和
  // "板块挂了"的处置不同（板块挂了排名还有意义，双挂则整页读数过期），所以按腿记名而不是
  // 一个全局 bool；实现收在一处也是门禁红条锁只认一个常量的前提。
  // English: §P2-J — per-leg failure ledger from the shared hook, surfaced as a red banner.
  const { fails: loadFails, mark: markLoadFail, clear: clearLoadFail } = useLoadLedger()

  // 用 ref 保存最新评分数据，避免轮询闭包引用旧值
  const evalsRef = useRef([])
  useEffect(() => { evalsRef.current = evals }, [evals])

  // 切换排序键或方向
  function setSort(key) {
    if (sortKey === key) setSortDir((d) => d * -1)
    else { setSortKey(key); setSortDir(-1) }
  }

  // 过滤非日历类资讯
  const newsItems = useMemo(() => news.filter((n) => n.source !== '宏观日历' && n.source !== '政策反制'), [news])
  // 过滤宏观日历与政策反制事件
  const calendarEvents = useMemo(() => news.filter((n) => n.source === '宏观日历' || n.source === '政策反制'), [news])

  // 资讯按标题建索引，供板块弹窗匹配「原文」
  // 按标题建索引：标题→新闻原文，供板块弹窗精确匹配关联新闻
  const newsByTitle = useMemo(() => {
    const m = {} // 标题→新闻原文的索引表
    for (const n of news) if (n.title) m[n.title] = n
    return m
  }, [news])
  // 按标题（精确→模糊包含）查找关联新闻原文
  function findNews(title) {
    if (!title) return null
    if (newsByTitle[title]) return newsByTitle[title]
    const t = title.replace(/\s/g, '')
    for (const k of Object.keys(newsByTitle)) {
      const kk = k.replace(/\s/g, '')
      if (kk && (kk.includes(t) || t.includes(kk))) return newsByTitle[k]
    }
    return null
  }

  // 按板块名反查资讯库原文：板块归因的 news_titles 与资讯库标题常不一致（LLM 改写/截断），
  // 标题匹配失败时退而展示「资讯库中 sectors 命中本板块」的原文，保证点开能溯源看到原文（修复：点开啥也没有）。
  // English: when title matching fails, surface news whose `sectors` contains this sector name.
  // 按板块名建索引：板块名→命中该板块的全部新闻原文，用于标题匹配失败时的兜底溯源
  const newsBySector = useMemo(() => {
    const m = {} // 板块名→新闻数组的索引表
    for (const n of news) {
      for (const sec of (n.sectors || [])) {
        if (!sec) continue
        if (!m[sec]) m[sec] = []
        m[sec].push(n)
      }
    }
    return m
  }, [news])
  // 按板块名反查资讯库原文：返回所有 sectors 命中该板块的新闻（去重），供异动原因弹窗溯源展示
  function findNewsBySector(name) {
    if (!name) return []
    const out = []
    const seen = new Set()
    for (const k of Object.keys(newsBySector)) {
      if (!k) continue
      if (k === name || k.includes(name) || name.includes(k)) {
        for (const n of newsBySector[k]) {
          if (!seen.has(n.title)) { seen.add(n.title); out.push(n) }
        }
      }
    }
    return out
  }

  // 根据上市日期计算 IPO 倒计时（相对今天的天数差，含「今天/已上市/即将上市」）
  function ipoCountdown(c) {
    const ds = c.listing_date || c.ipo_date
    if (!ds) return c.list_status === 'L' ? '已上市' : '即将上市'
    const t = new Date(+ds.slice(0, 4), +ds.slice(4, 6) - 1, +ds.slice(6, 8))
    const diff = Math.ceil((t - Date.now()) / 86400000) // 86400000 = 一天的毫秒数
    if (diff > 0) return `${diff}天后`
    if (diff === 0) return '📌今天'
    return `${-diff}天前`
  }

  // 将时间戳或字符串统一格式化为 YYYY-MM-DD HH:mm:ss（用于日志/弹窗时间）
  function fmtLogTime(dt) {
    if (dt === null || dt === undefined || dt === '') return ''
    const s = String(dt)
    const d = /^\d+$/.test(s) ? new Date(Number(s) * 1000) : new Date(s)
    if (isNaN(d.getTime())) return s
    // 两位补零：月/日/时/分/秒统一两位展示
    const p = (n) => String(n).padStart(2, '0')
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
  }

  // 将时间戳或字符串统一格式化为 MM-DD HH:mm
  function fmtNewsTime(dt) {
    if (dt === null || dt === undefined || dt === '') return ''
    const s = String(dt)
    if (/^\d+$/.test(s)) {
      // 秒级时间戳：按本地时区格式化为 MM-DD HH:mm（列表时间列）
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
    return s.length >= 16 ? s.slice(5, 16) : s
  }

  // 按排序键计算展示列表，默认按最高维度分倒序
  const sortedEvals = useMemo(() => {
    if (!evals || !evals.length) return []
    const arr = [...evals]
    const sk = sortKey
    // 未指定排序键：取 N形/龙头/双凸/回头/动量 五维最高分降序，强势股置顶
    if (!sk) {
      return arr.sort((a, b) => {
        const sa = Math.max(a.n_score || 0, a.dragon_score || 0, a.db_score || 0, a.dr_score || 0, a.m_score || 0)
        const sb = Math.max(b.n_score || 0, b.dragon_score || 0, b.db_score || 0, b.dr_score || 0, b.m_score || 0)
        return sb - sa
      })
    }

    // 指定了排序键：字符串列走 localeCompare，数值列直接相减，末了乘方向系数实现升/降序切换
    const dir = sortDir
    return arr.sort((a, b) => {
      const va = val(a, sk)
      const vb = val(b, sk)
      if (typeof va === 'string') return va.localeCompare(vb) * dir
      return (va - vb) * dir
    })
  }, [evals, sortKey, sortDir])

  // 加载热点板块、个股评分、新闻与 IPO 日历
  async function load() {
    // 互斥守卫 + 各数据源独立容错拉取：评分（仅交易时段或首空）、板块、资讯、IPO 日历
    if (loadingRef.current) return
    loadingRef.current = true
    // §P2-I：本轮代号在发起任何请求前盖章，下面每一段写 state 之前先判后到
    const token = loadGuard.begin()
    try {
      // 拉取个股五维评分：非交易时段仅在首屏为空时补拉一次，避免无谓刷新
      try {
        const st = await api.fetchStatus()
        if (loadGuard.isStale(token)) return // §P2-I 后到的旧轮次：整包丢弃
        api.setLastSession(st.session)
        if (api.isTradingSession(st.session) || !evalsRef.current.length) {
          try {
            const e = await api.fetchEvaluations()
            if (loadGuard.isStale(token)) return
            if (e) { setEvals(e); clearLoadFail('个股评分') }
          } catch (err) { markLoadFail('个股评分', err && err.message) }
        }
      } catch (err) { markLoadFail('交易时段状态', err && err.message) }
      // 板块热点：优先取结构化日志 records（含归因），失败再退化到旧接口
      let fromRecords = false
      try {
        const recs = await api.fetchSectorHotRecords()
        if (loadGuard.isStale(token)) return
        if (Array.isArray(recs) && recs.length) {
          setSectors(recs[0].sectors || [])
          fromRecords = true
          clearLoadFail('热点板块')
        }
      } catch (err) { markLoadFail('热点板块', err && err.message) }
      // 结构化记录不可得：回退到旧版 fetchSectorHot 兜底
      if (!fromRecords) {
        try {
          const s = await api.fetchSectorHot()
          if (loadGuard.isStale(token)) return
          if (s) { setSectors(s); clearLoadFail('热点板块') }
        } catch (err) { markLoadFail('热点板块（含旧接口兜底）', err && err.message) }
      }
      // 资讯库与 IPO 日历并列拉取，任一失败不影响其余板块
      try {
        const n = await api.fetchNews(true)
        if (loadGuard.isStale(token)) return
        if (n) { setNews(n); clearLoadFail('热点资讯') }
      } catch (err) { markLoadFail('热点资讯', err && err.message) }
      try {
        const ipo = await api.fetchIPOCalendar()
        if (loadGuard.isStale(token)) return
        if (ipo) { setIpoCalendar(ipo); clearLoadFail('IPO 日历') }
      } catch (err) { markLoadFail('IPO 日历', err && err.message) }
    } finally {
      loadingRef.current = false
    }
  }

  // SSE 推送到达时刷新热点数据
  function handleSSE() { load() }

  // 触发新闻重新分析
  async function onReanalyze() {
    // 触发后端异步重分析：接受即延迟 1.5s 拉取一次最新结果
    if (reanalyzing) return
    setReanalyzing(true)
    try {
        const res = await api.reanalyzeNews()
        if (res && res.accepted !== false) {
          // 重新分析为异步任务，1.5s 后拉取一次最新结果
          setTimeout(() => load(), 1500)
        }
        clearLoadFail('重新分析')
    } catch (err) { markLoadFail('重新分析', err && err.message) } finally {
      setReanalyzing(false)
    }
  }

  // 打开日志弹窗并加载信号与 Stage 日志
  async function openLog() {
    setShowLog(true)
    setLogBatch('all')
    try {
      const sl = await fetchSignalLogs()
      setLogSignals(Array.isArray(sl) ? sl : [])
      clearLoadFail('信号日志')
    } catch (err) { setLogSignals([]); markLoadFail('信号日志', err && err.message) }
    try {
      const st = await fetchStageRecords()
      setLogStages(Array.isArray(st) ? st : [])
      clearLoadFail('Stage 日志')
    } catch (err) { setLogStages([]); markLoadFail('Stage 日志', err && err.message) }
  }

  // 挂载时加载数据、启动兜底轮询与事件总线订阅；处理页面可见性变化；卸载时清理
  // §F5 兜底轮询由 5s 降为 30s（实时性靠 SSE 事件）；页面隐藏时暂停轮询省电，恢复可见立即刷新
  useEffect(() => {
    load()
    timerRef.current = setInterval(load, 30000)

    visHandlerRef.current = () => {
      if (document.hidden) {
        if (timerRef.current) { clearInterval(timerRef.current); timerRef.current = null }
      } else {
        if (!timerRef.current) {
          load()

    timerRef.current = setInterval(load, 30000) // §F5 每 30s 兜底轮询刷新热点/评分/新闻/IPO
        }
      }
    }

    document.addEventListener('visibilitychange', visHandlerRef.current)
    unsubSSERef.current = on(['message', 'scan', 'score'], handleSSE)

    return () => {
      if (timerRef.current) clearInterval(timerRef.current)
      if (visHandlerRef.current) document.removeEventListener('visibilitychange', visHandlerRef.current)
      if (unsubSSERef.current) { unsubSSERef.current(); unsubSSERef.current = null }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // 板块卡片网格列
  const sectorColumns = [
    { colKey: 'name', title: '板块', width: 120 },
    { colKey: 'reason', title: '异动原因', width: 200, ellipsis: true, cell: ({ row }) => row.reason ? <span style={{ color: 'var(--app-accent)' }}>{shortReason(row.reason)}</span> : null },
    { colKey: 'score', title: '评分', width: 80, cell: ({ row }) => <span style={{ color: 'var(--td-warning-color)' }}>{Math.round((row.score || 0) * 100)}分</span> },
    { colKey: 'change_pct', title: '涨幅', width: 90, cell: ({ row }) => <span style={{ color: (row.change_pct || 0) >= 0 ? 'var(--app-up)' : 'var(--app-down)', fontWeight: 700 }}>{(row.change_pct || 0) > 0 ? '+' : ''}{(row.change_pct || 0).toFixed(2)}%</span> },
    { colKey: 'meta', title: '涨停/流入', width: 180, cell: ({ row }) => (
      <span style={{ color: 'var(--app-text-2)', fontSize: 13 }}>
        {row.d1 > 0 && <Tag size="small" style={{ marginRight: 6 }}>D1 {row.d1.toFixed(0)}</Tag>}
        <span>涨停 {row.limitup_cnt || 0}</span>
        <span style={{ marginLeft: 8 }}>流入 {row.net_inflow ? (row.net_inflow / 1e8).toFixed(1) + '亿' : '—'}</span>
      </span>
    ) },
  ]

  // 个股评分排名列
  const evalColumns = [
    { colKey: 'code', title: '代码', width: 90, sorter: (a, b) => (a.code || '').localeCompare(b.code || ''), cell: ({ row }) => <span style={{ color: 'var(--app-accent)', fontFamily: 'monospace' }}>{row.code}</span> },
    { colKey: 'name', title: '名称', width: 90, sorter: (a, b) => (a.name || '').localeCompare(b.name || ''), cell: ({ row }) => <span style={{ color: 'var(--app-faint)' }}>{row.name || '-'}</span> },
    // §C7：缺数行排最后，不把“没读到”当成最低价；价格/涨跌按来源渲染。
    { colKey: 'price', title: '现价', width: 90, sorter: (a, b) => {
      const ap = a.price_kind === 'live' ? a.price : null
      const bp = b.price_kind === 'live' ? b.price : null
      if (ap == null && bp == null) return 0
      if (ap == null) return 1
      if (bp == null) return -1
      return ap - bp
    }, cell: ({ row }) => <PriceCell value={row.price} kind={row.price_kind} /> },
    { colKey: 'change_pct', title: '涨跌', width: 100, sorter: (a, b) => (a.change_pct || 0) - (b.change_pct || 0), cell: ({ row }) => <PctCell value={row.change_pct} ok={row.change_ok} /> },
    { colKey: 'n_score', title: 'N≥60', width: 70, sorter: (a, b) => (a.n_score || 0) - (b.n_score || 0), cell: ({ row }) => <span style={{ color: scoreColorF(row.n_score, row.n_score >= 60, 80), fontWeight: 600 }}>{row.n_score > 0 ? row.n_score.toFixed(0) : '—'}</span> },
    { colKey: 'dragon_score', title: '龙≥60', width: 70, sorter: (a, b) => (a.dragon_score || 0) - (b.dragon_score || 0), cell: ({ row }) => <span style={{ color: scoreColorF(row.dragon_score, row.dragon_score >= 60, 80), fontWeight: 600 }}>{row.dragon_score > 0 ? row.dragon_score.toFixed(0) : '—'}</span> },
    { colKey: 'db_score', title: '凸≥60', width: 70, sorter: (a, b) => (a.db_score || 0) - (b.db_score || 0), cell: ({ row }) => <span style={{ color: scoreColorF(row.db_score, row.db_score >= 60, 80), fontWeight: 600 }}>{row.db_score > 0 ? row.db_score.toFixed(0) : '—'}</span> },
    { colKey: 'dr_score', title: '回≥60', width: 70, sorter: (a, b) => (a.dr_score || 0) - (b.dr_score || 0), cell: ({ row }) => <span style={{ color: scoreColorF(row.dr_score, row.dr_score >= 60, 80), fontWeight: 600 }}>{row.dr_score > 0 ? row.dr_score.toFixed(0) : '—'}</span> },
    { colKey: 'm_score', title: '量≥50', width: 70, sorter: (a, b) => (a.m_score || 0) - (b.m_score || 0), cell: ({ row }) => <span style={{ color: scoreColorF(row.m_score, row.m_score >= 50, 70), fontWeight: 600 }}>{row.m_score > 0 ? row.m_score.toFixed(0) : '—'}</span> },
  ]

  // 宏观日历列
  const calendarColumns = [
    { colKey: 'date', title: '日期', width: 90, cell: ({ row }) => <span style={{ color: 'var(--app-muted)' }}>{row.date}</span> },
    { colKey: 'title', title: '事件', cell: ({ row }) => <span style={{ color: 'var(--app-text)' }}>{row.title}</span> },
  ]
  const calendarData = calendarEvents.map((c, i) => ({ id: 'c' + i, date: c.datetime ? c.datetime.slice(5, 10) : '', title: c.title })) // 取 MM-DD 作为日期列

  // IPO 日历列
  const ipoColumns = [
    { colKey: 'date', title: '日期', width: 90, cell: ({ row }) => <span style={{ color: 'var(--app-muted)' }}>{row.date}</span> },
    { colKey: 'name', title: '名称', width: 160, cell: ({ row }) => <span style={{ color: 'var(--app-text)' }}>{row.name}（{row.code}）</span> },
    { colKey: 'price', title: '发行价', width: 90, cell: ({ row }) => row.issue_price ? <span style={{ color: 'var(--app-accent)' }}>¥{row.issue_price.toFixed(2)}</span> : null },
    { colKey: 'status', title: '状态', width: 100, cell: ({ row }) => <Tag size="small" theme={row.statusTheme}>{row.status}</Tag> },
  ]
  // 将 IPO 日历转为表格行数据并附加上市倒计时状态与标签主题
  const ipoData = ipoCalendar.map((c, i) => ({ id: 'ipo' + i, date: c.listing_date ? c.listing_date.slice(5, 10) : (c.ipo_date ? c.ipo_date.slice(5, 10) : ''), name: c.name, code: c.code, issue_price: c.issue_price, status: ipoCountdown(c), statusTheme: c.list_status === 'L' ? 'default' : 'warning' }))

  // 资讯标签解析：根据情绪/方向/影响等级生成 TDesign Tag 的 {text, theme} 列表
  // 归一影响级别：后端部分来源可能下发英文 high/medium/low，统一成中文 高/中/低
  function normImpact(v) {
    if (!v) return ''
    const m = { high: '高', medium: '中', low: '低' }
    return m[String(v).toLowerCase()] || v
  }
  // 将单条资讯解析为标签列表（情绪/方向/影响级别），供热点资讯表格渲染彩色 Tag
  function newsTags(n) {
    const tags = []
    // sentiment 与 direction 常相等（后端 sentiment 复用了 direction 值），仅在不同时展示避免重复；
    // 颜色映射同时兼容「正面/负面」与「利好/利空」两种取值
    if (n.sentiment && n.sentiment !== n.direction) {
      const theme = (n.sentiment === '正面' || n.sentiment === '利好') ? 'success' : (n.sentiment === '负面' || n.sentiment === '利空') ? 'danger' : 'default'
      tags.push({ text: n.sentiment, theme })
    }
    if (n.direction) { const theme = n.direction === '利好' ? 'success' : n.direction === '利空' ? 'danger' : 'default'; tags.push({ text: n.direction, theme }) }
    const il = normImpact(n.impact_level)
    if (il) { const theme = il === '高' ? 'warning' : il === '中' ? 'primary' : 'default'; tags.push({ text: il + '影响', theme }) }
    return tags
  }
  // 资讯列
  const newsColumns = [
    { colKey: 'time', title: '时间', width: 100, cell: ({ row }) => <span style={{ color: 'var(--app-muted)' }}>{row.time}</span> },
    { colKey: 'title', title: '标题', cell: ({ row }) => <span style={{ color: 'var(--app-faint)' }}>{row.title}</span> },
    { colKey: 'tags', title: '标签', width: 280, cell: ({ row }) => (
      <span style={{ display: 'flex', flexWrap: 'wrap', gap: 4 }}>
        {row.tags.map((t, i) => <Tag key={i} size="small" theme={t.theme}>{t.text}</Tag>)}
        {(row.sectors || []).map((sec) => <Tag key={'s' + sec} size="small" theme="primary" variant="light">{sec}</Tag>)}
        {(row.stocks || []).map((stk) => <Tag key={'k' + stk} size="small" theme="warning" variant="light">{stk}</Tag>)}
      </span>
    ) },
  ]
  // 将资讯列表转成表格行数据（格式化时间并解析情绪/方向/影响标签、板块、个股）
  const newsData = newsItems.map((n, i) => ({ id: 'n' + i, time: fmtNewsTime(n.datetime), title: n.title, tags: newsTags(n), sectors: n.sectors, stocks: n.stocks }))

  return (
    <div className="page">
      {/* §P2-J 同族（吞错可见化，2026-10-06 修复批 波 6）：五路数据任一读取失败都在此点名。
          旧形态是每条腿 `catch (_) {}` 各吞一次——板块挂了显示上一轮、资讯挂了显示空列表，
          页面本身没有任何一处说"这不是最新的"，用户只能靠"今天怎么没有热点"反推链路坏了。
          红条只报"哪条腿没读到 + 原因"，**不清空既有数据**（§0929 ④「未落库不得脏缓存」同族：
          把旧读数抹掉只会让"失败"变成"今天真的没有"，那是更坏的可观测性）。
          English: §P2-J — per-leg failure banner; it names the failed legs without clearing the
          last good readings. */}
      {Object.keys(loadFails).length > 0 && <LoadFailBanner fails={loadFails} page="Hotspot" />}
      {/* 板块一：热点板块网格，点击卡片打开异动原因溯源弹窗 */}
      <Card>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
          <span>🔥 热点板块</span>
          <Button size="small" variant="outline" theme="primary" onClick={openLog}>📋 日志</Button>
        </div>
        {sectors.length ? (
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(150px, 1fr))', gap: 12 }}>
            {/*
             * 板块卡片网格：名称 + 异动原因摘要 + 评分 + 涨跌幅 + D1/涨停/流入 */}
            {sectors.map((s) => (
              <Card key={s.code} bordered={false} style={{ background: 'var(--app-surface-2)', border: '1px solid #eef0f3' }}>
                {/* 卡片主体：整卡可点，打开该板块的异动原因弹窗 */}
                <div onClick={() => setReasonTarget(s)} style={{ cursor: 'pointer' }}>

                <div style={{ fontSize: 14, fontWeight: 600, color: 'var(--app-text)' }}>{s.name}</div>
                {s.reason && <div style={{ fontSize: 11, color: 'var(--app-muted)', marginTop: 4, minHeight: 28, overflow: 'hidden' }}>{shortReason(s.reason)}</div>}
                <div style={{ fontSize: 16, fontWeight: 700, color: 'var(--td-warning-color)', marginTop: 4 }}>{Math.round((s.score || 0) * 100)}分</div>
                <div className={(s.change_pct || 0) >= 0 ? 'up' : 'down'} style={{ fontWeight: 700, marginTop: 2 }}>
                  {(s.change_pct || 0) > 0 ? '+' : ''}{(s.change_pct || 0).toFixed(2)}%
                </div>

                {/* 底行指标：D1 归因标签（>0 才显示）+ 涨停家数 + 主力净流入（亿元） */}
                <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 6 }}>
                  {(s.d1 || 0) > 0 && <span style={{ display: 'inline-block', background: 'rgba(79,195,247,0.15)', color: 'var(--app-accent)', borderRadius: 4, padding: '1px 5px', marginRight: 6 }}>D1 {s.d1.toFixed(0)}</span>}
                  <span>涨停 {s.limitup_cnt || 0}</span>
                  <span style={{ marginLeft: 8 }}>流入 {s.net_inflow ? (s.net_inflow / 1e8).toFixed(1) + '亿' : '—'}</span>
                </div>
                </div>
              </Card>
            ))}
          </div>
        ) : (
          <div className="muted" style={{ padding: 24, textAlign: 'center' }}>暂无热点板块数据</div>
        )}
      </Card>

      {/* 板块异动原因弹窗 */}
      <Dialog visible={!!reasonTarget} header={reasonTarget ? reasonTarget.name : ''} onClose={() => setReasonTarget(null)} confirmBtn="知道了" cancelBtn="">
        {reasonTarget && (
          <div>
            {/* 信息来源 / 归因来源标识：根据后端透传的 source 字段渲染 */}
            <div style={{ marginBottom: 14 }}>
              <div style={{ fontWeight: 600, marginBottom: 6 }}>信息来源</div>
              <div style={{ fontSize: 13 }}>
                {reasonTarget.source === 'llm' ? (
                  <span style={{ display: 'inline-block', background: 'rgba(0,168,112,0.15)', color: 'var(--app-down)', borderRadius: 4, padding: '2px 8px' }}>LLM 归因</span>
                ) : reasonTarget.source === 'ths' ? (

                  <span style={{ display: 'inline-block', background: 'rgba(250,173,20,0.15)', color: 'var(--td-warning-color)', borderRadius: 4, padding: '2px 8px' }}>同花顺板块兜底</span>
                ) : (
                  <span style={{ display: 'inline-block', background: 'rgba(153,153,153,0.15)', color: 'var(--app-muted-2)', borderRadius: 4, padding: '2px 8px' }}>未知来源</span>
                )}
              </div>
            </div>

            <div style={{ marginBottom: 14 }}>
              <div style={{ fontWeight: 600, marginBottom: 6 }}>板块异动原因</div>
              <div style={{ fontSize: 13, color: 'var(--app-text)', whiteSpace: 'pre-wrap', lineHeight: 1.6 }}>{reasonTarget.reason_detail || reasonTarget.reason || '暂无'}</div>
            </div>

            {/* 触发新闻：优先用后端直接溯源的 news_items（含正文），标题二次匹配失败时按板块名兜底 */}
            <div>
              {(() => {
                const items = reasonTarget.news_items && reasonTarget.news_items.length ? reasonTarget.news_items : null
                if (items) {
                  return (
                    <div>
                      <div style={{ fontWeight: 600, marginBottom: 6 }}>触发新闻（{items.length}条）</div>
                      {items.map((art, i) => (
                        <div key={i} style={{ marginBottom: 12, borderLeft: '3px solid #4fc3f7', paddingLeft: 10 }}>
                          <div style={{ fontSize: 13, fontWeight: 600, color: 'var(--app-text)' }}>{i + 1}. {art.title}</div>

                          <div style={{ fontSize: 12, color: 'var(--app-text-2)', marginTop: 4, whiteSpace: 'pre-wrap', lineHeight: 1.6 }}>{art.content || '（该资讯暂未收录正文）'}</div>
                        </div>
                      ))}
                    </div>
                  )
                }

                // 兜底：旧逻辑（标题匹配 + 板块名反查）
                const titles = reasonTarget.news_titles || []
                return (
                  <div>
                    <div style={{ fontWeight: 600, marginBottom: 6 }}>触发新闻{titles.length ? `（${titles.length}条）` : ''}</div>

                    {titles.length ? (
                      titles.map((t, i) => {
                        const art = findNews(t)
                        return (
                          <div key={i} style={{ marginBottom: 12, borderLeft: '3px solid #4fc3f7', paddingLeft: 10 }}>
                            <div style={{ fontSize: 13, fontWeight: 600, color: 'var(--app-text)' }}>{i + 1}. {t}</div>
                            {art ? (
                              <div style={{ fontSize: 12, color: 'var(--app-text-2)', marginTop: 4, whiteSpace: 'pre-wrap', lineHeight: 1.6 }}>{art.content || '（资讯库无正文）'}</div>
                            ) : (
                              <div style={{ fontSize: 12, color: 'var(--app-muted-2)', marginTop: 4 }}>（未在资讯库匹配到原文）</div>
                            )}

                          </div>
                        )
                      })
                    ) : (

                      <div style={{ fontSize: 13, color: 'var(--app-muted)' }}>暂无关联新闻（来源未提供相关触发新闻）</div>
                    )}

                    {titles.length > 0 && !titles.every((t) => findNews(t)) ? (
                      (() => {
                        const related = findNewsBySector(reasonTarget.name)
                        if (!related.length) return null
                        return (
                          <div style={{ marginTop: 10 }}>
                            <div style={{ fontWeight: 600, marginBottom: 6, color: 'var(--td-brand-color)' }}>板块相关原文（按板块名匹配，{related.length}条）</div>
                            {related.map((art, i) => (
                              <div key={'r' + i} style={{ marginBottom: 12, borderLeft: '3px solid #FAAD14', paddingLeft: 10 }}>
                                <div style={{ fontSize: 13, fontWeight: 600, color: 'var(--app-text)' }}>{art.title}</div>
                                <div style={{ fontSize: 12, color: 'var(--app-text-2)', marginTop: 4, whiteSpace: 'pre-wrap', lineHeight: 1.6 }}>{art.content || '（资讯库无正文）'}</div>
                              </div>
                            ))}

                          </div>
                        )
                      })()

                    ) : null}

                  </div>
                )
              })()}

            </div>
          </div>
        )}
      </Dialog>

      {/* 运行日志弹窗：将结构化日志渲染为人人可读的摘要，避免原始 JSON 对非技术人员不可读。
          批次下拉框：按轮次（批次）区分，默认平铺全部；选定某轮只展示该批次信号+分析。 */}
      <Dialog visible={showLog} header="运行日志" onClose={() => setShowLog(false)} confirmBtn="关闭" cancelBtn="">
        <div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 14 }}>
            <span style={{ fontSize: 13, color: 'var(--app-muted)' }}>按批次查看</span>
            <Select
              value={logBatch}
              onChange={(v) => setLogBatch(v)}
              size="small"
              style={{ width: 280 }}
              options={[
                { label: `全部批次（信号 ${logSignals.length} 轮 / 分析 ${logStages.length} 轮）`, value: 'all' },
                ...Array.from({ length: Math.max(logSignals.length, logStages.length) }, (_, i) => {
                  // 每轮批次标签：优先信号流水时间，其次分析流水时间
                  const t = (logSignals[i] && logSignals[i].process_time) || (logStages[i] && logStages[i].process_time) || ''
                  return { label: `第 ${i + 1} 轮 · ${fmtLogTime(t)}`, value: String(i) }
                }),
              ]}
            />
          </div>

           {/* 单批次视图：渲染指定轮次的信号日志 + 新闻分析阶段记录 */}
           {logBatch !== 'all' ? (() => {
             const bi = Number(logBatch)
             const log = logSignals[bi]
             const d = logStages[bi]
             return (
               <div>
                 <div style={{ fontWeight: 600, marginBottom: 6 }}>第 {bi + 1} 轮 · 信号批次</div>

                 {!log ? (
                   <div style={{ fontSize: 13, color: 'var(--app-muted)', marginBottom: 12 }}>该批次暂无信号日志</div>
                 ) : (
                   <div style={{ marginBottom: 16, border: '1px solid #eef0f3', borderRadius: 6, padding: 10 }}>
                     <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 6 }}>
                       {fmtLogTime(log.process_time)} · 扫描新闻 {log.raw_count || 0} 条 · 产出信号 {log.signals ? log.signals.length : 0} 个
                     </div>

                     <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                       {(log.signals || []).map((sg, j) => (
                         <div key={j} style={{ fontSize: 12, background: 'var(--app-surface-2)', borderRadius: 4, padding: '6px 8px' }}>
                           <span style={{ fontFamily: 'monospace', color: 'var(--app-text)', fontWeight: 600 }}>{sg.code} {sg.name}</span>
                           <span style={{ marginLeft: 6, color: sg.direction === '做空' ? 'var(--app-up)' : 'var(--app-down)' }}>{sg.direction}</span>
                           <span style={{ marginLeft: 6, color: 'var(--td-brand-color)' }}>{sg.action}</span>
                           <span style={{ marginLeft: 6, color: 'var(--app-text-2)' }}>{sg.strategy}</span>
                           {sg.price > 0 && <span style={{ marginLeft: 6, color: 'var(--app-text-2)' }}>触发价 ¥{sg.price}</span>}
                           {sg.reason && <div style={{ color: 'var(--app-muted)', marginTop: 3 }}>原因：{sg.reason}</div>}
                         </div>
                       ))}
                     </div>
                   </div>
                 )}

                 {/* 单批次新闻分析：展示该轮初筛模式、原始→命中数量、命中事件列表 */}
                 <div style={{ fontWeight: 600, marginBottom: 6 }}>第 {bi + 1} 轮 · 新闻分析</div>

                 {!d ? (
                   <div style={{ fontSize: 13, color: 'var(--app-muted)' }}>该批次暂无阶段记录</div>
                 ) : (
                   <div style={{ border: '1px solid #eef0f3', borderRadius: 6, padding: 10 }}>
                     <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 6 }}>
                       {fmtLogTime(d.process_time)} · 初筛模式 {d.stage1_mode || '-'}：原始 {d.raw_count || 0} 条 → 命中 {d.selected_count || 0} 条
                     </div>

                     <div style={{ fontSize: 12, color: 'var(--app-text)', fontWeight: 600, marginBottom: 4 }}>命中事件：</div>
                     {(d.stage2_events || []).map((ev, j) => (
                       <div key={j} style={{ fontSize: 12, borderLeft: '3px solid #FAAD14', paddingLeft: 8, margin: '4px 0', color: 'var(--app-text-2)' }}>
                         <span style={{ fontWeight: 600, color: 'var(--app-text)' }}>{ev.title}</span>
                         <span style={{ marginLeft: 6, color: ev.direction === '利好' ? 'var(--app-down)' : ev.direction === '利空' ? 'var(--app-up)' : 'var(--app-muted)' }}>{ev.direction}</span>
                         {(ev.sectors || []).length > 0 && <span style={{ marginLeft: 6, color: 'var(--app-accent)' }}>{ev.sectors.join(' / ')}</span>}
                       </div>
                     ))}
                     {(!d.stage2_events || d.stage2_events.length === 0) && (
                       <div style={{ fontSize: 12, color: 'var(--app-muted-2)' }}>本轮无命中事件（原始标题 {d.raw_titles ? d.raw_titles.length : 0} 条未通过筛选）</div>
                     )}
                   </div>
                 )}
               </div>
             )
           })() : (

             // 全部批次视图：平铺所有轮次的信号日志与新闻分析
             <div>

               {/* 全部批次：信号日志轮次列表 */}
                {/* 信号批次轮次列表：每轮含初筛模式/原始数/命中数 */}
                <div style={{ marginBottom: 14 }}>
                  <div style={{ fontWeight: 600, marginBottom: 6 }}>信号批次（共 {logSignals.length} 轮）</div>
                 {logSignals.length === 0 && <div style={{ fontSize: 13, color: 'var(--app-muted)' }}>暂无信号日志</div>}

                  {logSignals.map((log, i) => (
                    <div key={i} style={{ marginBottom: 12, border: '1px solid #eef0f3', borderRadius: 6, padding: 10 }}>
                      {/* 轮次摘要：第几轮/时间/扫描新闻数/产出信号数 */}
                      <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 6 }}>
                        第 {i + 1} 轮 · {fmtLogTime(log.process_time)} · 扫描新闻 {log.raw_count || 0} 条 · 产出信号 {log.signals ? log.signals.length : 0} 个
                      </div>

                      {/* 信号条目列表：代码/名称/方向/策略/触发价/原因 */}
                      <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                       {(log.signals || []).map((sg, j) => (
                         <div key={j} style={{ fontSize: 12, background: 'var(--app-surface-2)', borderRadius: 4, padding: '6px 8px' }}>
                           <span style={{ fontFamily: 'monospace', color: 'var(--app-text)', fontWeight: 600 }}>{sg.code} {sg.name}</span>
                           <span style={{ marginLeft: 6, color: sg.direction === '做空' ? 'var(--app-up)' : 'var(--app-down)' }}>{sg.direction}</span>
                           <span style={{ marginLeft: 6, color: 'var(--td-brand-color)' }}>{sg.action}</span>
                           <span style={{ marginLeft: 6, color: 'var(--app-text-2)' }}>{sg.strategy}</span>
                           {sg.price > 0 && <span style={{ marginLeft: 6, color: 'var(--app-text-2)' }}>触发价 ¥{sg.price}</span>}
                           {sg.reason && <div style={{ color: 'var(--app-muted)', marginTop: 3 }}>原因：{sg.reason}</div>}
                         </div>
                       ))}
                     </div>
                   </div>
                 ))}
               </div>

               {/* 全部批次：新闻分析轮次列表 */}
               <div>
                 <div style={{ fontWeight: 600, marginBottom: 6 }}>新闻分析轮次（共 {logStages.length} 轮）</div>
                 {logStages.length === 0 && <div style={{ fontSize: 13, color: 'var(--app-muted)' }}>暂无阶段记录</div>}

                 {logStages.map((d, i) => (
                   <div key={i} style={{ marginBottom: 12, border: '1px solid #eef0f3', borderRadius: 6, padding: 10 }}>
                     <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 6 }}>
                        第 {i + 1} 轮 · {fmtLogTime(d.process_time)} · 初筛模式 {d.stage1_mode || '-'}：原始 {d.raw_count || 0} 条 → 命中 {d.selected_count || 0} 条
                      </div>

                       {/* 命中事件列表：每轮筛选结果的事件标题/方向/关联板块 */}
                       <div style={{ fontSize: 12, color: 'var(--app-text)', fontWeight: 600, marginBottom: 4 }}>命中事件：</div>
                      {(d.stage2_events || []).map((ev, j) => (
                        <div key={j} style={{ fontSize: 12, borderLeft: '3px solid #FAAD14', paddingLeft: 8, margin: '4px 0', color: 'var(--app-text-2)' }}>
                          {/* 事件卡片：标题/方向/关联板块 */}
                          <span style={{ fontWeight: 600, color: 'var(--app-text)' }}>{ev.title}</span>
                          <span style={{ marginLeft: 6, color: ev.direction === '利好' ? 'var(--app-down)' : ev.direction === '利空' ? 'var(--app-up)' : 'var(--app-muted)' }}>{ev.direction}</span>
                          {(ev.sectors || []).length > 0 && <span style={{ marginLeft: 6, color: 'var(--app-accent)' }}>{ev.sectors.join(' / ')}</span>}
                        </div>
                      ))}
                      {/* 无命中事件提示 */}
                      {(!d.stage2_events || d.stage2_events.length === 0) && (
                       <div style={{ fontSize: 12, color: 'var(--app-muted-2)' }}>本轮无命中事件（原始标题 {d.raw_titles ? d.raw_titles.length : 0} 条未通过筛选）</div>
                     )}
                   </div>
                 ))}
               </div>
             </div>
            )}
        </div>
      </Dialog>

      {/* 个股评分排名：按战法维度评分排序，≥80 强色/≥门槛 达标/偏低 */}
      <Card style={{ marginTop: 14 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
          <span>📊 个股评分排名</span>
          <span className="muted">N形≥60 / 龙头≥60 / 双凸≥60 / 回头≥60 / 动量≥50</span>
        </div>
        {evals.length ? (
          <div data-testid="eval-table">
            <PagedTable
              data={sortedEvals}
              columns={evalColumns}
              rowKey="code"
              size="small"
              // §FIX-20260902 补 total=长度：不传 total 时 tdesign 分页显示「共 0 条」且下一页不可用
              pagination={{ pageSize: 20, showJumper: true, total: sortedEvals.length }}
            />
          </div>
        ) : (
          <div className="muted" style={{ padding: 24, textAlign: 'center' }}>等待评估结果...</div>
        )}
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 10, fontSize: 11, color: 'var(--app-muted)', marginTop: 10 }}>
          <span style={{ color: 'var(--app-up)' }}>≥80 强势</span>
          <span style={{ color: 'var(--td-warning-color)' }}>≥门槛 达标</span>
          <span style={{ color: 'var(--app-text-2)' }}>&lt;门槛 偏低</span>

          <span>|</span>
          <span>N形≥60操作, 龙头≥60买入/≥50观察, 双凸≥60买入/50-60观察, 回头≥60入场, 动量≥50关注</span>
          <span>|</span>
          <span>点击表头排序</span>
        </div>
      </Card>

      {/* 宏观日历 */}
      <Card style={{ marginTop: 14 }}>
        <div style={{ fontWeight: 600, marginBottom: 12 }}>📅 宏观日历</div>
        {calendarData.length ? (
          <Table data={calendarData} columns={calendarColumns} rowKey="id" size="small" pagination={false} maxHeight={200} />
        ) : (
          <div className="muted" style={{ padding: 16, textAlign: 'center' }}>暂无日历事件</div>
        )}
      </Card>

      {/* IPO 日历 */}
      <Card style={{ marginTop: 14 }}>
        <div style={{ fontWeight: 600, marginBottom: 12 }}>📋 IPO日历</div>
        {ipoData.length ? (
          <Table data={ipoData} columns={ipoColumns} rowKey="id" size="small" pagination={false} maxHeight={200} />
        ) : (
          <div className="muted" style={{ padding: 16, textAlign: 'center' }}>暂无IPO日历</div>
        )}
      </Card>

      {/* 热点资讯 */}
      <Card style={{ marginTop: 14 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
          <span>📰 热点资讯</span>
          {/* §H3（2026-09-22）：POST /api/news/reanalyze 已升 adminMiddleware（写全局引擎+烧 LLM 额度），
              手动补推按钮对非管理员隐藏，成员不再看到必然 403 的入口 */}
          {api.isAdmin() && (
            <Button size="small" variant="outline" theme="primary" disabled={reanalyzing} onClick={onReanalyze}>
              {reanalyzing ? '补推中…' : '🔁 手动补推'}
            </Button>
          )}
        </div>
        {newsData.length ? (
          <Table data={newsData} columns={newsColumns} rowKey="id" size="small" pagination={false} maxHeight={400} />
        ) : (
          <div className="muted" style={{ padding: 16, textAlign: 'center' }}>暂无资讯</div>
        )}
      </Card>
    </div>
  )
}
