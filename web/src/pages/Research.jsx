// ── 自动研究页面 Research.jsx ──
// 研究候选审批、战法库管理、回测任务中心、参数寻优与资金池纪律配置。
// §ADJ-BASIS-2：战法库卡片对"复权口径基线已失效"的因子战法打红标（AdjBasisStaleTag）。
// §EXIT-RETAIN：出场参数覆盖跟着持仓走——停用确认文案与「持仓 N」标记见 libraryDisableConfirmBody。
// 全量使用 TDesign React 组件（Card / Table / Tag / Button / Dialog / Tabs / Select / Input）。
import React, { useState, useEffect, useRef, useMemo } from 'react'
import {
  Card, Table, Tag, Button, Dialog, Select, Input, InputNumber,
  Tabs, MessagePlugin,
} from 'tdesign-react'
import PagedTable from '../components/PagedTable.jsx' // 受控分页（轮询刷新不再跳回第 1 页）
import ToggleSw from '../components/ToggleSw'
import ParetoChart from '../components/ParetoChart'
import SectorQuadrantChart from '../components/SectorQuadrantChart'
import BacktestConfigPanel from '../components/BacktestConfigPanel'
import * as api from '../api/index.js'
import { showToast, confirmDialog } from '../ui.jsx'
// §P2-I（2026-10-06 修复批 波 6）轮询「后到丢弃」统一入口：本页有四条独立轮询腿
// （研究进度+任务列表 60s、战法库任务 5s、单候选回测进度 5s×N、任务日志 4s），
// 全部是「同一端点反复重拉、后发的响应直接 setXxx 覆盖」的形态——上一轮慢响应迟到会把
// 刚推进的任务状态画回旧值（进度条倒退、已完成又变回运行中）。
// createStaleGuard 用于「按候选 id 动态生成」的那条腿（实例存在 ref 映射里，跨渲染复用）；
// useStaleGuard 用于固定几条腿（内部 useRef 惰性初始化，严禁写成 useRef(createStaleGuard())）。
import { createStaleGuard, useStaleGuard } from '../utils/staleGuard.js' // §P2-I 轮询后到丢弃（统一 hook）
// §W10.6 影子象限归因的统计口径（纯函数）：页面只渲染，差异数由后端给的 shadow_state 推。
import { sectorShadowSummary, groupQuadrant, buildQuadrantPoints } from '../utils/sectorQuadrant.js'


// §ADJ-BASIS-2（2026-09-23）当前复权口径基线版本，与 Go 侧 internal/research/windowed.go 的
// AdjBaselineVersion 同源——**改复权取数口径时两边一起 bump**（后端条目带着旧戳就会被判 stale）。
const CURRENT_ADJ_BASELINE = 'hfq-forward-fill-1'

// 失效判定：以后端载入侧算出的 stale_adj_basis 为准；老后端/缺字段时退到"戳不等于当前基线"。
// §ADJ-BASIS-2P（2026-09-23）形态战法同样参与——其条件（AtrRatio14/Brk60 一类）取的就是
// CloseHfq 派生面板，口径一换历史依据一样作废，只标因子战法会留下半边盲区。
// English: trust the server-computed verdict; fall back to a stamp mismatch when the field is
// absent. Patterns are covered too — their conditions read the same Hfq-derived panels.
export function isAdjBasisStale(s) {
  if (!s) return false
  if (typeof s.stale_adj_basis === 'boolean') return s.stale_adj_basis
  return s.adj_basis !== CURRENT_ADJ_BASELINE
}

// §ADJ-BASIS-2 基线口径失效标记：该战法的 weights/buy_threshold 是在 §ADJ 修正前的
// 复权口径（HfqBars 未做前向填充 ≈ 不复权价）面板上拟合的，历史依据已失效。
// 后端字段：GET /api/research/library 每条带 adj_basis（落盘时的口径版本）+ stale_adj_basis（载入侧判定）。
// 导出供单测直接渲染（整页挂载 Research 需要 mock 十余个端点，与本断言无关）。
// English: badge for strategies whose fitted parameters were derived on the pre-fix price basis.
export function AdjBasisStaleTag({ strategy }) {
  if (!isAdjBasisStale(strategy)) return null
  return (
    <Tag theme="danger" title="参数是在修正前的复权口径上拟合的：这条战法的历史依据已失效，需重跑寻优+审批（缺省仅标记告警，不停投）">
      基线口径已失效
    </Tag>
  )
}

// §SIZING-EVO 灰度判定 → 标签文案/主题（导出供单测直接断言，免挂整页）。
// pending 必须显式说"观测中"：观察期未满/前向收益未回填都不是"没通过"，混成一种会误导审批。
// English: grayscale verdict → label/theme; "pending" is its own state, never folded into "rejected".
export function evoVerdictBadge(v) {
  const k = (v && v.verdict) || 'pending'
  if (k === 'promote') return { label: '达标待晋升', theme: 'success' }
  if (k === 'reject') return { label: '回拒', theme: 'danger' }
  return { label: '观测中', theme: 'warning' }
}

// §SIZING-EVO 运行报告 → 一行摘要（前端与运维日志同口径）。
// English: one-line summary for a persisted run report (same wording as the CLI log).
export function evoRunSummary(kind, rep) {
  const r = rep || {}
  if (kind === 'weekly') {
    if (r.entered) return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标，最优 ' + r.entered + ' 进灰度'
    if (r.skipped) return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标 · ' + r.skipped
    return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标'
  }
  return '晋升 ' + ((r.promoted || []).length) + ' / 待人工 ' + ((r.awaiting_human || []).length) +
    ' / 回拒 ' + ((r.rejected || []).length) + ' / 观测中 ' + ((r.pending || []).length) +
    (r.demoted ? ' · 已降级 ' + (r.demoted.rule_id || '') : '')
}

// 把开放持仓数（后端 open_positions）归一成正整数：缺字段/老后端按 0 计。
function heldPositionsOf(s) {
  const n = Number(s && s.open_positions)
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : 0
}

// §EXIT-RETAIN（2026-09-23）停用确认文案。**出场参数覆盖跟着持仓走，不跟着启停开关走**：
// 后端 internal/combat_agent/rule_exit_overrides.go 只要还有开放持仓是在这条战法下开的，
// 它的移动止盈/最长持有就继续对这些持仓生效，停用只切断新的买入信号。
// 有持仓时文案必须把两件事说明白：①停用只停新买入；②已有持仓仍按本战法的出场参数离场、
// 不会掉回全局默认（8%/15 天）。open_positions 由 GET /api/research/library 逐条下发
// （命中本条 ID 或显示名的开放持仓数，实盘全账户 + 全部模拟盘账户）。
// 导出供单测直接断言（整页挂载 Research 需 mock 十余个端点，与本断言无关）。
// English: exit-parameter overrides follow the position, not the enable flag — the confirmation
// must state that disabling cuts new buys only while held positions keep this rule's exit params.
export function libraryDisableConfirmBody(s) {
  const held = heldPositionsOf(s)
  const name = (s && s.name) || ''
  if (held > 0) {
    return '确定停用战法 ' + name + ' ？停用只切断新的买入信号；该战法名下仍有 ' + held
      + ' 笔开放持仓，这些持仓会继续按本战法的出场参数（移动止盈/最长持有）离场，不会改按全局默认。'
      + '若要立即撤销该出场覆盖，只能平掉这些持仓或删除本战法。'
  }
  return '确定停用战法 ' + name + ' ？停用后不再产生新的买入信号（当前没有开放持仓挂在该战法下）。'
}

// §EXIT-RETAIN 持仓挂靠在标记：>0 时展示，让"停用了但出场覆盖仍在生效"这件事在卡片上可见。
// 沿用本文件既有 Tag 写法（同 AdjBasisStaleTag），不做额外样式。
export function LibraryHeldTag({ strategy }) {
  const held = heldPositionsOf(strategy)
  if (held <= 0) return null
  return (
    <Tag theme="warning" title="有开放持仓按本战法的出场参数（移动止盈/最长持有）离场；即使停用，这些持仓的出场覆盖依然生效">
      持仓 {held}
    </Tag>
  )
}

// 将小数格式化为带百分号的字符串（如 12.34%）
function fmtPctGlobal(v) {
  if (v === null || v === undefined || isNaN(v)) return '-'
  return Number(v).toFixed(2) + '%'
}

// §P3-FE（20261006 修复批）着色函数唯一化：本页原先并存两个正负着色入口——
// signColor（旧 :210 起，正→--app-up 红）与 signClass（旧 :205 起，返回 pos/neg 类名再由调用点
// 自己翻译成颜色）。两个出口对同一事实各翻一次，翻错一次就没人发现：任务表（旧 :1181）与候选卡
// （旧 :1405）正是把 signClass 的 'pos' 手动配成了 --app-down（绿），于是「跑赢基准」显示成跌色、
// 「跑输」显示成涨色，同页旧 :1348 的 signColor 却是正确的「正→红」，一屏之内两套语义自相矛盾。
// 现删掉 signClass，全页正负数值只准走本函数一个出口（门禁 §113 P3 负锁：同页出现第二个
// 着色函数即红）。语义真值来自 styles.css:114-115：--app-up=#e34d59（A股涨红）、
// --app-down=#00a870（A股跌绿）。
// 提到模块作用域并 export 是给单测直接喂数值做等值断言用（整页挂载要 mock 十余端点，与本条断言无关，
// 与本页 isAdjBasisStale/AdjBasisStaleTag 的同款做法一致）；组件内不另留一份，仍只有一个定义。
// English: §P3-FE — the single sign→color outlet for the whole page; hoisted to module scope and
// exported so unit tests can assert the mapping equal to the CSS token names without mounting the page.
export function signColor(v) {
// 根据正负返回红/绿颜色（红涨绿跌），全页唯一正负着色出口
  if (v === null || v === undefined || isNaN(v)) return 'var(--app-faint)'
  return Number(v) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

// §P3-FE 回测超额唯一格式化出口（对应断言 P6/P7）：后端 avg_excess 是「净收益 − 基准」的**小数比率**
// （internal/backtest/chain.go:452-458 由 CloseHfq/Open 比差得出，0.0523 即 5.23%），旧实现两处
// 各写各的：完成 toast（旧 :1033）自己乘 100 取两位加百分号，任务表（旧 :1181）、候选卡（旧 :1348/:1405）
// 与战法库（旧 :1326）却直接 fmt(v) 把 0.0523 当裸数字显示——同一候选「弹窗说 5.23%、表里说 0.0523」，
// 用户无法判断单位。现全页 avg_excess 只走本函数（门禁 §113 P6 等值锁：toast 与表格串完全相等）。
// English: §P3-FE — one formatter for the ratio-valued backtest excess, shared by the toast and the
// tables so the same candidate can no longer read "5.23%" in one place and "0.0523" in another.
export function fmtExcess(v) {
// 将回测超额（小数比率）统一渲染为带符号百分比（两位小数），空值/非数回退占位符
  if (v === null || v === undefined || isNaN(v)) return '-'
  const n = Number(v)
  // 常量 n：局部定义
  return (n >= 0 ? '+' : '') + (n * 100).toFixed(2) + '%'
}

/**
 * 自动研究页面组件
 * 管理研究候选审批、战法库、回测任务、参数寻优与研究设置。
 * @returns {JSX.Element}
 */
export default function Research() {
  // ── 基础状态：加载/loading、候选列表、无库标记、状态筛选、整体进度 ──
  const [loading, setLoading] = useState(false)
  const [candidates, setCandidates] = useState([])
  const [noDB, setNoDB] = useState(false)
  const [statusFilter, setStatusFilter] = useState('')
  const [progress, setProgress] = useState(null)
  // §2026-10-24 研究进度读取失败可见：旧实现 catch 只 console.error，页面无提示也无重试。
  const [progressError, setProgressError] = useState('')
  // ── 战法库状态：库列表、加载标记、展开指定战法 ──
  const [library, setLibrary] = useState([])
  const [loadingLibrary, setLoadingLibrary] = useState(false)
  // ── 回测状态：各候选的加载/运行/结果/进度与任务列表 ──
  const [backtestLoading, setBacktestLoading] = useState({})
  const [backtestState, setBacktestState] = useState({})
  const [backtestResult, setBacktestResult] = useState({}); const [backtestManifest, setBacktestManifest] = useState({})
  const [backtestProgress, setBacktestProgress] = useState({})
  const [backtestJobs, setBacktestJobs] = useState([])
  // ── 手动发起全量回测的表单状态：候选选择/开始结束日期/选股数/最小样本 ──
  const [btLoading, setBtLoading] = useState(false)
  const [btPickId, setBtPickId] = useState(0)
  const [btStart, setBtStart] = useState('')
  const [btEnd, setBtEnd] = useState('')
  const [btTopK, setBtTopK] = useState('')
  const [btMinStocks, setBtMinStocks] = useState('')
  // ── 页面状态：当前标签 / 渲染兜底错误 / 战法改名 ──
  const [activeTab, setActiveTab] = useState('candidates')
  const [renderError, setRenderError] = useState('')
  const [editingName, setEditingName] = useState({})
  const [nameDraft, setNameDraft] = useState({})
  const [backtestEnabled, setBacktestEnabled] = useState(false)
  // §PRECALC：同花顺 key 前台配置（admin/config_admin）
  const [hithinkKeyInput, setHithinkKeyInput] = useState('')
  const [hithinkKeyState, setHithinkKeyState] = useState('未配置')
  useEffect(() => {
    if (!api.hasPerm('config_admin')) return
    api.fetchHithinkKey().then((r) => {
      setHithinkKeyState(r && r.present ? `已配置（尾4位 ${r.tail}）` : '未配置')
    }).catch(() => {})
  }, [])
  async function saveHithinkKey() {
    try {
      await api.setHithinkKey(hithinkKeyInput.trim())
      const r = await api.fetchHithinkKey()
      setHithinkKeyState(r && r.present ? `已配置（尾4位 ${r.tail}）` : '未配置')
      setHithinkKeyInput('')
      showToast('同花顺 key 已保存，30s 内热生效')
    } catch (e) { showToast((e && e.message) || '保存失败') }
  }


  // ── 参数寻优中心状态：子标签 / 优化目标 / 任务列表 / 当前选中战法 / 抽屉 ──
  const [candSubTab, setCandSubTab] = useState('patterns')
  const [optObjective, setOptObjective] = useState('profitFactor')
  const [optTasks, setOptTasks] = useState([])
  const [loadingOpts, setLoadingOpts] = useState(false)
  const [optLaunching, setOptLaunching] = useState(false)
  const [optSelected, setOptSelected] = useState('')
  const [paretoPick, setParetoPick] = useState(null) // §回测自动增强 D：Pareto 图点选中的解明细
  const [optDrawerOpen, setOptDrawerOpen] = useState(false)
  const [schedStatus, setSchedStatus] = useState(null) // 研究调度可见性快照（为何卡排队）
  // 任务运行日志弹窗（前端直接看 researchd 落盘的 task_<id>.log，免去 SSH）
  const [logOpen, setLogOpen] = useState(false)
  const [logId, setLogId] = useState(0)
  const [logContent, setLogContent] = useState('')
  const [logExists, setLogExists] = useState(true)
  const [logLoading, setLogLoading] = useState(false)
  const logTimer = useRef(null)
  // 常量 logTimer：局部定义
  const [cfgSweep, setCfgSweep] = useState({})
  const [cfgRule, setCfgRule] = useState({})
  const [expandedStrategy, setExpandedStrategy] = useState('')
  const strategyRefs = useRef({})
  // 常量 strategyRefs：局部定义
  const [showMetricHelp, setShowMetricHelp] = useState(false)
  const [adviceOpen, setAdviceOpen] = useState(0)
  // §ENH-4 事件因子报告（news_score@stock/@sector）：由服务器端 research event-layers 落盘，前端只读展示
  const [eventFactor, setEventFactor] = useState(null) // null=未加载；数组=报告；{exists:false}=未生成
  // §SIZING-EVO 仓位进化面板：开关/影子库进度/灰度判定/生效配置/净流入档位/最近运行报告
  const [evoStatus, setEvoStatus] = useState(null)
  const [loadingEvo, setLoadingEvo] = useState(false)
  const [evoError, setEvoError] = useState('')

  // §W10 板块四象限（板块轮动 tab）：观测/历史评估/影子参数三块只读数据。
  // 拆成三个 state 而不是一个对象——三块独立失败，一块读不到不该让整页空白。
  const [sqObs, setSqObs] = useState(null)
  const [sqEvals, setSqEvals] = useState(null)
  const [sqShadow, setSqShadow] = useState(null)
  const [loadingSq, setLoadingSq] = useState(false)
  const [sqError, setSqError] = useState('')
  // 每日四象限图当前选中的观测日（空串＝跟随最新一天）。逐日图用选择器切换，一次只把
  // 一张图放大画清楚，避免十几个小卡片把坐标轴挤到看不清；名单仍完整列出该日全部板块。
  const [quadDay, setQuadDay] = useState('')

  const canApprove = api.hasPerm('research_approve')
  // 常量 canApprove：局部定义

  const tabs = [
  // 顶部主导航标签定义（待审批候选 / 战法库 / 回测 / 仓位进化 / 设置）
    { value: 'candidates', label: '待审批候选' },
    { value: 'library', label: '战法库' },
    { value: 'backtests', label: '回测' },
    { value: 'sizingevo', label: '仓位进化' },
    // §W10 板块四象限：观测→评估→优化→候选的落地面（只读 + 候选走既有审批流）。
    { value: 'sectorquad', label: '板块轮动' },
    { value: 'settings', label: '设置' },
  ]
  // §ENH-4 首次进入"回测"tab 拉一次事件因子报告；接口异常按未生成降级（卡内给引导语）
  useEffect(() => {
    if (activeTab === 'backtests' && eventFactor === null) {
      api.fetchResearchEventFactor()
        .then((r) => setEventFactor(r))
        .catch(() => setEventFactor({ exists: false }))
    }
  }, [activeTab, eventFactor])
  // §SIZING-EVO 每次进入"仓位进化"tab 都重拉（灰度判定随时间推进，缓存会误导）
  useEffect(() => {
    if (activeTab === 'sizingevo') loadEvoStatus()
  }, [activeTab])
  // §W10 每次进入"板块轮动"tab 都重拉（观测按日更新、优化任务会写新评估行，缓存必然过期）
  useEffect(() => {
    if (activeTab === 'sectorquad') loadSectorQuadrant()
  }, [activeTab])
  const builtinPatterns = [
  // 内置形态战法枚举（双响炮/龙头/龙回头/N形），用于回测与战法库归类
    { id: 'double_bump', name: '双响炮' },
    { id: 'dragon', name: '龙头' },
    { id: 'dragon_return', name: '龙回头' },
    { id: 'n_shape', name: 'N形（日K近似）' },
  ]

  // 轮询 / 计时器：backtestPollers 按候选 id 缓存单候选回测轮询；libPollTimer 为战法库回测轮询；pollTimer 为研究进度轮询
  const backtestPollers = useRef({})
  const libPollTimer = useRef(null)
  // 常量 libPollTimer：局部定义
  const pollTimer = useRef(null)
  // §RESEARCH-POLL-CAP-20261112（owner：前端加载/轮询限流加回来）：
  // 进度接口冷缓存重算可能超过一次请求窗口，60s 轮询与手动刷新叠加会并发打后端；
  // 用 in-flight 标记做单飞去重，慢请求没回来就不再发第二个。
  const progressInFlight = useRef(false)
  // 常量 pollTimer：局部定义
  // §P2-I：四条轮询腿的代号守卫。固定腿各一枚（progress/backtests/log），
  // 按候选 id 动态起的那条把实例存进 ref 映射（同一 id 复用同一枚，代号序列才连续；
  // 每渲染 new 一枚＝守卫恒不判红＝假绿）。
  const progressGuard = useStaleGuard()
  const backtestsGuard = useStaleGuard()
  const libraryGuard = useStaleGuard()
  const logGuard = useStaleGuard()
  const pollGuards = useRef({})
  // 常量 pollGuards：局部定义
  /**
   * 取（或首次创建）某候选回测轮询的代号守卫。
   * @param {number|string} id 候选 id
   * @returns {{begin: () => number, isStale: (token: number) => boolean}}
   */
  function backtestGuard(id) {
    // 按 id 惰性建实例：clearPoll 时一并删除，重开任务等于新腿
    if (!pollGuards.current[id]) pollGuards.current[id] = createStaleGuard()
    return pollGuards.current[id]
  }

  const setStrategyRef = (key) => (el) => { if (el) strategyRefs.current[key] = el }
  // 生成设置各战法 ref 的回调，便于滚动定位到具体战法配置项

  // ===== 通用工具 =====
  function pct(v) {
    if (v === null || v === undefined || isNaN(v)) return 0
    return Math.min(100, Math.round(v * 100))
  }
  function fmtRows(v) {
  // 格式化计数：千分位展示样本/持仓等整数
    if (v === null || v === undefined || isNaN(v)) return '-'
    return Number(v).toLocaleString('zh-CN')
  }
  function fmt(v) {
  // 格式化数值：保留 4 位小数（因子/权重精度用）
    if (v === null || v === undefined || isNaN(v)) return '-'
    return Number(v).toFixed(4)
  }
  // §P3-FE：正负着色唯一出口＝模块作用域的 signColor（本组件不再另写一份）
  function fmtNum(v, digits) {
  // 格式化数值：指定小数位，空值返回占位符
    if (v === null || v === undefined || isNaN(v)) return '-'
    const d = digits === undefined ? 0 : digits
    // 常量 d：局部定义
    return Number(v).toFixed(d)
  }

  // ===== 因子元数据 =====
  const factorMeta = useRef({})
  async function loadFactorMeta() {
  // 加载全部因子元数据（id/名称/分类/说明）供战法规则渲染
    try {
      const res = await api.fetchResearchFactors()
      // 常量 res：局部定义
      if (res && Array.isArray(res.factors)) {
        for (const f of res.factors) {
          if (f && f.id) factorMeta.current[f.id] = f
        }
      }
    } catch (e) {
      // §A6（20260918 审计批）：拉取失败不再整体静默——因子名回退显示原始 id，
      // 同时留 console 痕迹，避免"元数据接口挂了但页面看不出异常"的隐性降级。
      // English: §A6 — surface the fetch failure instead of silently degrading.
      if (typeof console !== 'undefined') console.warn('[research] 因子元数据拉取失败，因子名回退原始 id:', e && e.message)
    }
  }
  function factorName(id) {
  // 将因子 id 转换为中文可读名称
    const m = factorMeta.current[id]
    // 常量 m：局部定义
    return (m && m.name) ? m.name : id
  }

  function weightList(c) {
  // 解析战法权重对象为可读的「因子名×权重」列表
    try {
      const w = JSON.parse(c.weights || '{}')
      // 常量 w：局部定义
      const wm = (w && typeof w === 'object' && w.weights && typeof w.weights === 'object' && !Array.isArray(w.weights)) ? w.weights : w
      // 常量 wm：局部定义
      if (!wm || typeof wm !== 'object') return []
      const entries = Object.entries(wm).filter(([, v]) => typeof v === 'number' && isFinite(v))
      // 常量 entries：局部定义
      return entries.sort((a, b) => b[1] - a[1])
    } catch (_) { return [] }
  }
  function depthSummary(c) {
  // 汇总盘口扫描深度指标为简要文案
    try { return JSON.parse(c.weights || '{}') } catch (_) { return {} }
  }
  function kindLabel(k) {
  // 将研究类型（factor/pattern/weights/depth）翻译为中文标签
    const m = { factor: '因子战法', pattern: '形态战法', weights: '权重优化', depth: '盘口扫描' }
    // 常量 m：局部定义
    return m[k] || k
  }
  function factorDirs(c) {
  // 解析因子方向（多/空）为可读文案
    try {
      const w = JSON.parse(c.weights || '{}')
      // 常量 w：局部定义
      if (w && typeof w === 'object' && w.directions && typeof w.directions === 'object') return w.directions
    } catch (_) {}
    return {}
  }
  function factorRule(c) {
  // 将因子规则对象渲染为可读的中文规则描述
    const dirs = factorDirs(c)
    // 常量 dirs：局部定义
    const wm = {}
    // 常量 wm：局部定义
    try {
      const w = JSON.parse(c.weights || '{}')
      // 常量 w：局部定义
      const weightsObj = (w && w.weights && typeof w.weights === 'object' && !Array.isArray(w.weights)) ? w.weights : w
      // 常量 weightsObj：局部定义
      Object.assign(wm, weightsObj)
    } catch (_) {}
    return Object.entries(wm)
      .filter(([, v]) => typeof v === 'number' && isFinite(v))
      .map(([id, weight]) => ({ id, label: factorName(id), weight, dir: (typeof dirs[id] === 'number' && dirs[id] < 0) ? -1 : 1 }))
      .sort((a, b) => b.weight - a.weight)
  }
  function parseReason(c, key) {
  // 解析命中原因字段，拆出模式/方向/阈值等子项
    const reason = c.reason || ''
    // 常量 reason：局部定义
    const pats = {
    // 常量 pats：局部定义
      '样本内IR': /样本内IR=(-?\d+\.?\d*)/,
      '样本外IR': /样本外IR=(-?\d+\.?\d*)/,
      反推超额: /反推超额=(-?\d+\.?\d*)/,
    }
    // §B4-FRESH-EXCESS（2026-11-28 owner）：B4 回测每次回填都会追加一个新的
    // `最新回测超额=`，reason 是追加式文本，因此必须取**最后一次**；取第一次会永远显示
    // 首次回测的老数字（现场「战法1 固定 16.4%」就是这么来的）。
    if (key === '最新回测超额') {
      const all = reason.match(/最新回测超额=(-?\d+\.?\d*)/g) || []
      if (!all.length) return null
      return parseFloat(all[all.length - 1].split('=')[1])
    }
    const m = reason.match(pats[key])
    // 常量 m：局部定义
    return m ? parseFloat(m[1]) : null
  }
  // 详情条目的「多赚 X%」：B4 真回测有值就用最新回测超额；没有才回退发现阶段的反推超额。
  function latestExcess(c) {
    const fresh = parseReason(c, '最新回测超额')
    return fresh === null ? parseReason(c, '反推超额') : fresh
  }
  function fmtPct(v) {
  // 将 0~1 比率格式化为百分比字符串
    if (v === null || v === undefined || isNaN(v)) return '-'
    const s = (v * 100).toFixed(1)
    // 常量 s：局部定义
    return (v >= 0 ? '+' : '') + s + '%'
  }
  // §P3-FE：回测超额的唯一格式化出口＝模块作用域的 fmtExcess（本组件不再另写一份）
  function verdict(c) {
  // 根据样本内/样本外阈值判定战法回测结论（通过/失败）
    const insample = parseReason(c, '样本内IR')
    // 常量 insample：局部定义
    const outsample = parseReason(c, '样本外IR')
    // 常量 outsample：局部定义
    const gen = latestExcess(c)
    // 常量 gen：局部定义
    const thr = 0.3
    // 常量 thr：局部定义
    const passed = (insample !== null ? insample >= thr : true) &&
    // 常量 passed：局部定义
                   (outsample !== null ? outsample >= thr : true) &&
                   (gen !== null ? gen > 0 : true)
    if (passed) return { ok: true, text: '电脑用两段互不相干的历史行情分别验证过，这条规律都能跑赢，不是碰运气。' }
    return { ok: false, text: '这条规律在验证中没站稳，不建议直接拿来实盘。' }
  }
  function plainLines(c) {
  // 将候选理由多行文本拆分为纯文本行数组
    const insample = parseReason(c, '样本内IR')
    // 常量 insample：局部定义
    const outsample = parseReason(c, '样本外IR')
    // 常量 outsample：局部定义
    const gen = latestExcess(c)
    // 常量 gen：局部定义
    const lines = []
    // 常量 lines：局部定义
    if (insample !== null) lines.push('先拿前半段历史行情回放：这套打分的选股效果明显（稳定度 ' + fmt(insample) + '，越高越靠谱）。')
    if (outsample !== null) lines.push('再拿一段完全没参与挑规律的行情回放：效果仍然明显（稳定度 ' + fmt(outsample) + '）。这一步是防止规律只对老数据灵、换市场就失灵。')
    if (gen !== null) lines.push('最后对比「按这套规律选出的股票」和「随便买」：选的比平均多赚 ' + fmtPct(gen) + '，说明规律确实挑得出好股票。')
    if (lines.length === 0) lines.push(/通过护栏/.test(c.reason || '') ? '电脑验证通过，这条规律可以试试。' : '这条规律未通过验证。')
    return lines
  }
  function btTested(c) {
  // 判断该候选是否已跑过回测
    if (typeof c.backtest_done === 'boolean') return c.backtest_done
    return c.avg_excess !== 0
  }
  function btPct(id) {
  // 根据回测结果计算并显示回测进度百分比
    const p = backtestProgress[id]
    // 常量 p：局部定义
    if (!p) return '0%'
    const n = parseInt(p, 10)
    // 常量 n：局部定义
    return (isNaN(n) ? 0 : Math.max(0, Math.min(100, n))) + '%'
  }

  // ===== 进度 / 候选 =====
  // 拉取研究处理进度（数据准备度、日线/财务行数、候选计数），更新进度卡片
  async function loadProgress() {
    // §RESEARCH-POLL-CAP-20261112：单飞去重——上一轮还没回来就别再发一轮，
    // 避免慢接口叠加成并发风暴（前端加载变慢的直接成因之一）。
    if (progressInFlight.current) return
    progressInFlight.current = true
    // §P2-I：本轮代号先盖章；后到的旧进度整包丢弃（否则进度条会从「90%」倒回「40%」）
    const token = progressGuard.begin()
    try {
      let p
      try {
        p = await api.fetchResearchProgress()
      } catch (e) {
        // §2026-10-24：冷缓存重算可能超过一次请求窗口，退避后重试一次（仍受 staleGuard 约束）。
        if (progressGuard.isStale(token)) return
        await new Promise((r) => setTimeout(r, 2000))
        if (progressGuard.isStale(token)) return
        p = await api.fetchResearchProgress()
      }
      if (progressGuard.isStale(token)) return // §P2-I 后到的旧轮次
      if (p) {
        setProgress(p)
        setProgressError('')
      }
    } catch (e) {
      if (progressGuard.isStale(token)) return
      setProgressError(String((e && e.message) || e || '研究进度读取失败'))
      console.error('Research 进度加载失败', e)
    } finally {
      progressInFlight.current = false
    }
  }
  // 按当前状态筛选拉取研究候选列表；研究库未接入时进入 noDB 空状态
  async function loadData() {
    setLoading(true)
    try {
      const res = await api.fetchResearchCandidates(statusFilter || '')
      // 常量 res：局部定义
      if (res && Array.isArray(res.candidates)) {
        setCandidates(res.candidates)
        setNoDB(false)
      }
    } catch (e) {
      if (e && e.message && e.message.indexOf('研究库未接入') >= 0) {
        setNoDB(true)
        setCandidates([])
      } else { console.error('Research 加载失败', e) }
    } finally { setLoading(false) }
  }
  async function loadAll() {
  // 并行加载候选/战法库/回测/进度等全部研究数据
    setLoading(true)
    await loadProgress()
    await loadData()
    await loadSchedStatus()
    setLoading(false)
  }
  // 读取研究调度可见性快照：让前端直接展示"为何卡排队"（禁用/交易时段/内存闸门/槽位占用）。
  async function loadSchedStatus() {
    try {
      const res = await api.getSchedulerStatus()
      // 常量 res：局部定义
      setSchedStatus(res || null)
    } catch (e) { setSchedStatus(null) }
  }
  // 打开任务运行日志弹窗：拉取 task_<id>.log，运行中的任务每 4s 自动刷新。
  async function openLog(id) {
    setLogId(id); setLogOpen(true); setLogLoading(true)
    // §P2-I：日志弹窗打开即拉一次，随后每 4s 重拉；两次请求都写同一个 logContent，
    // 慢的那次后到就会让日志「往回跳几行」——用户正在对照排错时序，跳行比不刷新更坏。
    const token = logGuard.begin()
    try {
      const res = await api.getResearchTaskLog(id)
      // 常量 res：局部定义
      if (logGuard.isStale(token)) return // §P2-I 后到的旧轮次：整包丢弃（含下面的定时器重建）
      setLogExists(res && res.exists !== false)
      setLogContent((res && res.log) || '')
    } catch (e) {
      if (logGuard.isStale(token)) return // §P2-I：旧轮次的失败同样不得写「无日志」
      setLogExists(false); setLogContent('')
    } finally { if (!logGuard.isStale(token)) setLogLoading(false) }
    if (logTimer.current) clearInterval(logTimer.current)
    logTimer.current = setInterval(async () => {
      // §P2-I：定时腿每一轮各盖一个新代号，判据与首拉共用同一枚 logGuard
      const t = logGuard.begin()
      try {
        const res = await api.getResearchTaskLog(id)
        // 常量 res：局部定义
        if (logGuard.isStale(t)) return // §P2-I 后到的旧轮次不得覆盖新日志
        setLogExists(res && res.exists !== false)
        setLogContent((res && res.log) || '')
      } catch (e) { /* 静默，关闭时清理 */ }
    }, 4000)
  }
  function closeLog() {
  // 关闭任务运行日志弹窗并停止轮询
    if (logTimer.current) { clearInterval(logTimer.current); logTimer.current = null }
    setLogOpen(false)
  }
  function statusLabel(s) {
  // 将候选审批状态翻译为中文标签
    const m = { proposed: '待审批', approved: '已审批', applied: '已应用', rejected: '已驳回', grayscale: '灰度观察' }
    // 常量 m：局部定义
    return m[s] || s
  }
  function guardMeta(g) {
  // §C2 护栏档位展示元数据：分级色标（strong=绿/standard=蓝/weak=黄/reject=红/旧数据无档=灰）
    const m = {
      strong: { label: '强护栏', theme: 'success' },
      standard: { label: '标准', theme: 'primary' },
      weak: { label: '弱护栏·观察', theme: 'warning' },
      reject: { label: '未过护栏', theme: 'danger' },
    }
    // 常量 m：局部定义
    return m[g] || { label: '标准', theme: 'default' }
  }
  function paramsLines(c) {
  // §C4 参数快照渲染：把 params JSON 展开为可读的键值行（精确复现审批战法）
    if (!c.params) return []
    // 常量 c：局部定义
    try {
      const p = JSON.parse(c.params)
      // 常量 p：局部定义
      return Object.entries(p).map(([k, v]) => ({ k, v: Array.isArray(v) ? v.join(',') : String(v) }))
    } catch (_) { return [] }
  }

  // §0925EVE-W3-I（条目 E4b）审批三动作（通过/驳回/灰度）统一收口：接口成功后重新拉取候选
  // 列表与进度计数（页面既有 loadData/loadProgress），不再就地改 c.status——旧写法只改内存
  // 对象不触发重渲染，且后端真实落库状态（如 applied/灰度细分）可能与前端硬编码值不一致；
  // 接口失败时只报错，列表状态保持服务端原样，绝不假改。
  // English: §0925EVE-W3-I — approve/reject/grayscale now refetch the candidate list + progress via
  // the page's existing loaders instead of mutating the in-memory status (which never re-rendered
  // and could diverge from the server); failures leave the list untouched.
  async function refetchCandidatesAfterAction() {
    await loadData()
    await loadProgress()
    // §STATUS-TOGGLE：审批/驳回会改战法库（apply/remove + 热重载），候选列表刷新了但
    // 战法库不刷就会出现「候选已驳回、库里还在跑」的假象（后端已同步移除，前端得跟上）。
    await loadLibrary()
  }

  // 审批并通过接口应用某条研究候选（写回后端并热更新状态），权限不足时回退
  async function doApprove(c) {
    try {
      await api.approveResearchCandidate(c.id)
      showToast('候选 #' + c.id + ' 已审批并应用', 'success')
      await refetchCandidatesAfterAction() // §0925EVE-W3-I：refetch 取服务端权威状态
    } catch (e) { showToast('审批失败: ' + (e.message || e), 'error') }
  }
  async function doReject(c) {
  // 驳回某研究候选（调用后端拒绝接口）
    try {
      await api.rejectResearchCandidate(c.id)
      showToast('候选 #' + c.id + ' 已驳回', 'success')
      await refetchCandidatesAfterAction() // §0925EVE-W3-I：同上
    } catch (e) { showToast('驳回失败: ' + (e.message || e), 'error') }
  }
  async function doGrayscale(c) {
  // 候选进入灰度观察（§Phase2）：写入灰度库、仅 paper 盘消费，不上实盘 8a/8b
    try {
      await api.grayscaleResearchCandidate(c.id)
      showToast('候选 #' + c.id + ' 已进入灰度观察（模拟盘实测）', 'success')
      await refetchCandidatesAfterAction() // §0925EVE-W3-I：同上
    } catch (e) { showToast('灰度失败: ' + (e.message || e), 'error') }
  }

  // ===== 战法库 =====
  function ruleFactors(s) {
    const dirs = s.directions || {}
    // 常量 dirs：局部定义
    const wm = s.weights || {}
    // 常量 wm：局部定义
    return Object.entries(wm)
      .filter(([, v]) => typeof v === 'number' && isFinite(v))
      .map(([id, weight]) => ({ id, label: factorName(id), weight, dir: (typeof dirs[id] === 'number' && dirs[id] < 0) ? -1 : 1 }))
      .sort((a, b) => b.weight - a.weight)
  }
  function condLabel(c) {
  // 将扫参条件（min/max/step）翻译为中文可读文案
    const name = factorName(c.factor || '')
    // 常量 name：局部定义
    const min = (c.min !== undefined && c.min !== null) ? c.min : '-∞'
    // 常量 min：局部定义
    const max = (c.max !== undefined && c.max !== null) ? c.max : '+∞'
    // 常量 max：局部定义
    return name + ' ∈ [' + min + ', ' + max + ')'
  }
  async function loadLibrary() {
  // 加载战法库列表与生效状态
    // §P2-I：战法库在「回测完成」回调里会被重拉，同时用户手动刷新也走本函数——
    // 后到的旧库列表会把刚注入的新战法条目抹掉（表现为"跑完回测战法却不见了"）。
    const token = libraryGuard.begin()
    setLoadingLibrary(true)
    try {
      const res = await api.fetchResearchLibrary()
      // 常量 res：局部定义
      if (libraryGuard.isStale(token)) return // §P2-I 后到的旧轮次：整包丢弃
      if (res && Array.isArray(res.library)) setLibrary(res.library)
    } catch (e) { console.error('战法库加载失败', e) }
    // §P2-I：spinner 复位同样判后到（旧轮次不得关掉新一轮的加载态）
    finally { if (!libraryGuard.isStale(token)) setLoadingLibrary(false) }
  }
  // §SIZING-EVO 拉仓位进化面板：只读端点，失败保留旧数据并给可重试错误条。
  async function loadEvoStatus() {
    setLoadingEvo(true)
    setEvoError('')
    try {
      const res = await api.fetchSizingEvo()
      setEvoStatus(res || null)
    } catch (e) {
      setEvoError((e && (e.message || e.toString())) || '未知错误')
    } finally {
      setLoadingEvo(false)
    }
  }
  // §W10 板块轮动三块并拉：观测/评估/影子参数各自独立降级——任何一块失败只影响它自己，
  // 三块整体失败才在页顶给一条可重试错误（不要把"评估还没跑过"当成读取失败）。
  async function loadSectorQuadrant() {
    setLoadingSq(true)
    setSqError('')
    try {
      const [obs, evals, shadow] = await Promise.all([
        api.fetchSectorQuadrantObs().catch(() => null),
        api.fetchSectorQuadrantEvals().catch(() => null),
        api.fetchSectorQuadrantShadow().catch(() => null),
      ])
      setSqObs(obs)
      setSqEvals(evals)
      setSqShadow(shadow)
      if (!obs && !evals && !shadow) setSqError('三块读数均未取到（检查 live.db 与权限）')
    } catch (e) {
      setSqError((e && (e.message || e.toString())) || '未知错误')
    } finally {
      setLoadingSq(false)
    }
  }
  async function toggleLibrary(s) {
  // 启用/禁用某条战法库记录。§EXIT-RETAIN：停用方向先确认，并说清楚"只断新开仓、
  // 名下持仓仍按本战法出场参数离场"——避免把「停用」误读成「改按全局默认止盈」。
    if (s.enabled && !(await confirmDialog(libraryDisableConfirmBody(s)))) return
    try {
      await api.setResearchLibraryEnabled(s.id, !s.enabled)
      s.enabled = !s.enabled
      showToast('战法 ' + s.name + (s.enabled ? ' 已启用（已注入 8a/8b 实盘）' : ' 已停用'), 'success')
    } catch (e) { showToast('操作失败: ' + (e.message || e), 'error') }
  }
  async function removeLibrary(s) {
  // 删除某条战法库记录
    if (!(await confirmDialog('确定删除战法 ' + s.name + ' ？删除后不再注入 8a/8b 实盘。'))) return
    try {
      await api.deleteResearchLibrary(s.id)
      setLibrary((l) => l.filter((x) => x.id !== s.id))
      showToast(s.name + ' 已删除', 'success')
    } catch (e) { showToast('删除失败: ' + (e.message || e), 'error') }
  }
  function startRename(s) {
  // 进入某战法库的改名编辑态
    setEditingName((e) => ({ ...e, [s.id]: true }))
    setNameDraft((d) => ({ ...d, [s.id]: s.name }))
  }
  async function saveName(s) {
  // 保存某战法库记录的新名称
    const name = (nameDraft[s.id] || '').trim()
    // 常量 name：局部定义
    setEditingName((e) => ({ ...e, [s.id]: false }))
    if (!name || name === s.name) return
    try {
      await api.renameResearchLibrary(s.id, name)
      s.name = name
      showToast('战法已重命名为 ' + name, 'success')
    } catch (e) { showToast('改名失败: ' + (e.message || e), 'error') }
  }

  // ===== 回测开关 =====
  async function loadBacktestToggle() {
    try {
      const res = await api.fetchBacktestToggle()
      // 常量 res：局部定义
      if (res && typeof res.enabled === 'boolean') setBacktestEnabled(res.enabled)
    } catch (e) { console.error('加载回测开关失败', e) }
  }
  async function saveBacktestToggle(val) {
  // 保存全量回测全局开关状态
    try {
      await api.setBacktestToggle(val)
      showToast('全量回测全局开关已' + (val ? '开启' : '关闭'), 'success')
    } catch (e) {
      showToast('保存失败: ' + (e.message || e), 'error')
      setBacktestEnabled(!val)
    }
  }

  // ===== 单候选回测 + 轮询 =====
  // 对单条候选发起全链路回测，并启动进度轮询；接口调用携带开始/结束日期、选股数与最小样本数
  async function doBacktest(c) {
    if (backtestPollers.current[c.id]) return
    setBacktestLoading((b) => ({ ...b, [c.id]: true }))
    setBacktestState((b) => ({ ...b, [c.id]: 'running' }))
    try {
      // 携带断点续跑/区间参数发起后端回测任务
      await api.backtestResearchCandidate(c.id, {
        start: btStart.trim(),
        end: btEnd.trim(),
        top_k: parseInt(btTopK, 10) || 0,
        min_stocks: parseInt(btMinStocks, 10) || 0,
      })
    } catch (e) {
      // 启动失败：复位状态并提示
      setBacktestLoading((b) => ({ ...b, [c.id]: false }))
      setBacktestState((b) => ({ ...b, [c.id]: 'error' }))
      showToast('回测启动失败: ' + (e.message || e), 'error')
      return
    }
    // 成功发起后启动进度轮询
    pollBacktest(c)
  }
  async function doCancelBacktest(id) {
  // 取消（中断/置失效）某回测任务
    if (!(await confirmDialog('取消候选 #' + id + ' 的回测？（已算完的事件保留缓存，续跑只算剩余）'))) return
    try { await api.cancelBacktest(id); loadBacktests() } catch (e) { showToast('取消失败: ' + (e.message || e), 'error') }
  }
  async function doPauseBacktest(id) {
  // 暂停运行中的回测子进程（SIGSTOP）
    try { await api.pauseBacktest(id); loadBacktests() } catch (e) { showToast('暂停失败: ' + (e.message || e), 'error') }
  }
  async function doResumeBacktest(id) {
  // 恢复已暂停的回测（SIGCONT）
    try { await api.resumeBacktest(id); loadBacktests() } catch (e) { showToast('恢复失败: ' + (e.message || e), 'error') }
  }

  // ===== 寻优 =====
  function optObjectiveLabel(o) {
    return { profitfactor: '盈亏比', profitFactor: '盈亏比', winrate: '胜率', winRate: '胜率', avgwin: '平均盈利', avgWin: '平均盈利', expectancy: '期望收益' }[o] || (o || '-')
  }
  async function loadOptimizations() {
  // 加载参数寻优任务列表
    if (loadingOpts) return
    setLoadingOpts(true)
    try {
      const res = await api.fetchOptimizations()
      // 常量 res：局部定义
      setOptTasks(res.optimizations || [])
    } catch (e) { console.warn('寻优结果加载失败', e) }
    finally { setLoadingOpts(false) }
  }
  // 发起全库战法参数寻优，提交目标函数后进入研究队列（盘后窗口执行）
  // §W6 修复：响应带 objective/ref_id，若与当前 optObjective 不同说明命中同 objective 幂等
  //   → 提示"当前目标已有任务在跑"而不是假装新入队；配合 W8 前端过滤让列表卡片与详情同 objective。
  // §F2 修复：try/finally 保证 optLaunching 复位；此前只有成功路径复位，网络异常/后端 500
  //   会让按钮永远转圈。
  // English: F2/W6 — always reset optLaunching; surface the "duplicate objective already queued"
  // case instead of a fake "queued" toast.
  async function startOptimize() {
    if (!(await confirmDialog('发起全库战法参数寻优？\n目标：' + optObjectiveLabel(optObjective) + '，盘后窗口执行，完成后回到「优化结果」tab 刷新。'))) return
    setOptLaunching(true)
    try {
      const res = await api.enqueueOptimize({ objective: optObjective })
      // 目标函数回显：后端应答优先
      const objEcho = (res && res.objective) || optObjective
      showToast('已加入研究队列（task #' + (res && res.task_id) + '，目标 ' + objEcho + '）——盘后窗口执行，进度见「回测」tab。', 'success')
      // §W6：入队成功后主动刷新任务列表（此前只 setOptLaunching 不刷新，用户看不到队列位次）
      loadOptimizations()
    } catch (e) {
      showToast('发起失败: ' + (e.message || e), 'error')
    } finally {
      setOptLaunching(false)
    }
  }
  // §F5 修复：本地 mutation `r.status='approved'` 只改内存对象，列表 useMemo 依赖
  // [optTasks]，不重取数据 → 用户刷新前按钮状态与实际后端不一致（reject 同）。
  // 加 loadOptimizations() 强制重取，与 approve/reject 后端落库同步。
  async function approveOpt(r, overrideParams) {
  // 审批通过某条寻优排名（写入 applied 配置并热加载）；
  // §回测自动增强 D：overrideParams=Pareto 推荐解参数时以推荐解覆盖冠军行（body 透传后端）
    const p = overrideParams || r.params || {}
    const msg = '把参数应用到「' + r.strategy + '」？\n止盈线 ' + fmtNum(p.take_profit_pct) + '% · 止损线 ' +
    // 常量 msg：局部定义
      fmtNum(p.stop_loss_pct) + '% · 兜底 ' + fmtNum(p.hold_days) + ' 天' +
      ((p || {}).min_score ? ' · 门槛 ' + fmtNum(p.min_score) : '') + '\n审批后立即热重载生效。'
    if (!(await confirmDialog(msg))) return
    try {
      const res = await api.approveOptimization(r.id, overrideParams)
      r.status = 'approved'
      showToast(overrideParams ? '已应用推荐解参数' : '已应用参数', 'success')
      // §RFIX-3 应用守卫：后端在「阈值覆盖上调 + 候选预期触发=0」时返回非阻断 warning，
      // 审批人当场知晓该战法应用后可能仍零信号（fac_1 阈值95 静默零信号数月教训）。
      if (res && res.warning) showToast(res.warning, 'error')
      loadOptimizations() // §F5：后端 params 列 override 已回写，重取才能同步前端
    } catch (e) { showToast('入库失败: ' + (e.message || e), 'error') }
  }
  async function rejectOpt(r) {
  // 淘汰某条寻优排名
    try {
      await api.rejectOptimization(r.id)
      r.status = 'rejected'
      showToast('已淘汰', 'success')
      loadOptimizations() // §F5：同上，重取以刷新列表卡片状态
    } catch (e) { showToast('操作失败: ' + (e.message || e), 'error') }
  }

  const optStrategies = useMemo(() => {
  // 常量 optStrategies：局部定义
    if (!optTasks.length) return []
    // §W8 修复：仅展示「当前 objective 的最新任务」的冠军，不再跨任务按 bestExp 合并
    // ——旧逻辑把「胜率冠军（exp=0.3%, n=800）」和「盈亏比冠军（exp=1.5%, n=3）」
    // 折叠成一条（后者胜出），用户看不到自己刚提交的 objective 的实际结果。
    // English: W8 — restrict to the currently-selected objective; the previous cross-task
    // bestExp merge hid the user's just-submitted objective's champion.
    const objWant = (optObjective || 'profitFactor').toLowerCase()
    const byKey = new Map()
    // optTasks 由后端按 task_id DESC 排序，第一次命中的即该 objective 的最新任务
    for (const t of optTasks) {
      const tObj = (t.objective || '').toLowerCase()
      if (tObj && tObj !== objWant) continue
      const rows = t.results || []
      for (const r of rows) {
        const key = r.strategy_kind || r.strategy
        if (byKey.has(key)) continue // 同 objective 最新任务已收，旧任务不覆盖
        byKey.set(key, {
          key,
          label: r.strategy,
          bestExp: (r.expectancy !== undefined && r.expectancy !== null) ? Number(r.expectancy) : null,
          samples: (r.trigger_count !== undefined && r.trigger_count !== null) ? Number(r.trigger_count) : null,
        })
      }
    }
    return [...byKey.values()]
  }, [optTasks, optObjective])
  const optCur = useMemo(() => {
  // 常量 optCur：局部定义
  // §W8 修复：同 objective 过滤（前端 optStrategies 与 optCur 用同一 objective，
  // 避免卡片与详情抽屉数字不一致）
    const objWant = (optObjective || 'profitFactor').toLowerCase()
    for (const t of optTasks) {
      // 任务目标小写化做关键词匹配
      const tObj = (t.objective || '').toLowerCase()
      if (tObj && tObj !== objWant) continue
      // 结果集中定位本战法对应条目
      const hit = (t.results || []).find((r) => (r.strategy_kind || r.strategy) === optSelected)
      if (hit) return { ...hit, task_id: t.task_id }
    }
    return null
  }, [optTasks, optSelected, optObjective])
  const optCurHeat = useMemo(() => {
  // 常量 optCurHeat：局部定义
    const empty = { tps: [], sls: [], map: {} }
    // 常量 empty：局部定义
    if (!optCur || !optCur.grid_json) return empty
    try {
      const extra = JSON.parse(optCur.grid_json)
      // 常量 extra：局部定义
      const cells = extra.grid || []
      // 常量 cells：局部定义
      const tps = [...new Set(cells.map((c) => Number(c.tp)))].sort((a, b) => a - b)
      // 常量 tps：局部定义
      const sls = [...new Set(cells.map((c) => Number(c.sl)))].sort((a, b) => a - b)
      // 常量 sls：局部定义
      const map = {}
      // 常量 map：局部定义
      cells.forEach((c) => { map[c.tp + '|' + c.sl] = c.expectancy })
      return { tps, sls, map }
    } catch { return empty }
  }, [optCur])
  function heatVal(tp, sl) {
  // 计算止盈/止损组合在热力图中的热度期望值
    const v = optCurHeat.map[tp + '|' + sl]
    // 常量 v：局部定义
    return (v === undefined || v === null) ? null : v
  }
  function heatColor(exp) {
  // 根据热度期望值返回热力图配色
    if (exp === null || exp === undefined || isNaN(Number(exp))) return 'transparent'
    const clamped = Math.max(-5, Math.min(5, exp))
    // 常量 clamped：局部定义
    const alpha = 0.12 + Math.abs(clamped) / 5 * 0.55
    // 常量 alpha：局部定义
    return clamped >= 0 ? `rgba(34,197,94,${alpha.toFixed(2)})` : `rgba(239,68,68,${alpha.toFixed(2)})`
  }
  const optCurBatches = useMemo(() => {
  // 常量 optCurBatches：局部定义
    if (!optCur || !optCur.grid_json) return []
    try { return JSON.parse(optCur.grid_json).batches || [] } catch { return [] }
  }, [optCur])
  // §回测自动增强 D：解析冠军行 grid_json 的 pareto / slippage_calib 容器（旧任务产物无此键→null）
  const optCurPareto = useMemo(() => {
  // 常量 optCurPareto：局部定义（{gates, front, recommended, champion_key}；缺键=null）
    if (!optCur || !optCur.grid_json) return null
    try { return JSON.parse(optCur.grid_json).pareto || null } catch { return null }
  }, [optCur])
  const optCurCalib = useMemo(() => {
  // 常量 optCurCalib：局部定义（滑点校准审计 {source, base_bps, buy_extra_bps, sample_*}）
    if (!optCur || !optCur.grid_json) return null
    try { return JSON.parse(optCur.grid_json).slippage_calib || null } catch { return null }
  }, [optCur])
  // 切换战法/刷新排名时清掉 Pareto 点选明细（避免跨战法残留）
  useEffect(() => { setParetoPick(null) }, [optSelected])
  const optCurPoolKey = useMemo(() => {
  // 常量 optCurPoolKey：局部定义
    if (!optCur) return ''
    if ((optCur.strategy_kind || '').startsWith('fac_')) return 'factor'
    if ((optCur.strategy_kind || '').startsWith('pat_')) return 'pattern'
    return ({ '双响炮': 'double_bump', '龙头': 'dragon', 'N形': 'n_shape', '龙回头': 'dragon_return' })[optCur.strategy] || ''
  }, [optCur])
  const sweepComboEstimate = useMemo(() => {
  // 常量 sweepComboEstimate：局部定义
    const c = cfgSweep
    // 常量 c：局部定义
    const nF = (f, t, s) => (s > 0 && t >= f) ? Math.round((t - f) / s) + 1 : 1
    // 常量 nF：局部定义
    const nI = (f, t, s) => (s > 0 && t >= f) ? Math.floor((t - f) / s) + 1 : 1
    // 常量 nI：局部定义
    return nF(+c.tp_from || 0, +c.tp_to || 0, +c.tp_step || 0) *
           nF(+c.sl_from || 0, +c.sl_to || 0, +c.sl_step || 0) *
           nI(+c.hold_from || 0, +c.hold_to || 0, +c.hold_step || 0) *
           nF(+c.score_from || 0, +c.score_to || 0, +c.score_step || 0)
  }, [cfgSweep])
  async function toggleDrawer() {
  // 打开/关闭参数寻优抽屉，初始化默认扫参范围
    if (optDrawerOpen) { setOptDrawerOpen(false); return }
    const def = { tp_from: 5, tp_to: 30, tp_step: 5, sl_from: 3, sl_to: 15, sl_step: 3, hold_from: 2, hold_to: 30, hold_step: 2, score_from: 40, score_to: 95, score_step: 5 }
    // 常量 def：局部定义
    setCfgSweep(def)
    try {
      const res = await api.fetchSweepPools()
      // 常量 res：局部定义
      const mine = (res.pools || []).find((p) => p.strategy === (optCur ? optCur.strategy : ''))
      // 常量 mine：局部定义
      if (mine) setCfgSweep({ ...def, ...mine, tp_from: mine.tp_from, tp_to: mine.tp_to, tp_step: mine.tp_step, sl_from: mine.sl_from, sl_to: mine.sl_to, sl_step: mine.sl_step, hold_from: mine.hold_from, hold_to: mine.hold_to, hold_step: mine.hold_step, score_from: mine.score_from, score_to: mine.score_to, score_step: mine.score_step })
    } catch {}
    setCfgRule({ max_daily_buys: 0, cooldown_minutes: 0, min_score: 0, budget_pct_per_day: 0 })
    try {
      const ps = await api.fetchPaperState()
      // 常量 ps：局部定义
      const pk = optCurPoolKey
      // 常量 pk：局部定义
      const pool = ((ps.strategy_pools) || []).find((p) => p.key === pk)
      // 常量 pool：局部定义
      if (pool && pool.buy_rule) setCfgRule({ max_daily_buys: pool.buy_rule.max_daily_buys || 0, cooldown_minutes: pool.buy_rule.cooldown_minutes || 0, min_score: pool.buy_rule.min_score || 0, budget_pct_per_day: pool.buy_rule.budget_pct_per_day || 0 })
    } catch {}
    setOptDrawerOpen(true)
  }
  async function saveSweepPool() {
  // 保存单战法四维步进搜索空间（服务端校验组合数护栏）
    if (!optCur) return
    try {
      const res = await api.saveSweepPool({ strategy: optCur.strategy, ...cfgSweep })
      // 常量 res：局部定义
      showToast(`参数池已保存——预估 ${Number(res.combos).toLocaleString()} 组合`, 'success')
    } catch (e) { showToast('保存失败: ' + (e.message || e), 'error') }
  }
  async function savePoolDiscipline() {
  // 保存分仓池买入纪律（日限/冷却/最低分/日预算%）
    const pk = optCurPoolKey
    // 常量 pk：局部定义
    if (!pk) { showToast('未知战法无法映射资金池', 'warning'); return }
    const r = cfgRule
    // 常量 r：局部定义
    const rule = { max_daily_buys: parseInt(r.max_daily_buys, 10) || 0, cooldown_minutes: parseInt(r.cooldown_minutes, 10) || 0, min_score: parseFloat(r.min_score) || 0, budget_pct_per_day: parseFloat(r.budget_pct_per_day) || 0 }
    // 常量 rule：局部定义
    try {
      await api.configPaperPools(null, null, null, { [pk]: rule })
      showToast('池纪律已保存并即时生效', 'success')
    } catch (e) { showToast('保存失败: ' + (e.message || e), 'error') }
  }

  // ===== 回测任务中心 =====
  function toggleAdvice(id) { setAdviceOpen((a) => (a === id ? 0 : id)) }
  function jobParams(j) {
  // 拼接回测任务的展示参数（起止/止盈/止损/持仓天数等；优化类展示寻优目标）
    if (!j.params_json) return ''
    try {
      const p = JSON.parse(j.params_json)
      // 常量 p：局部定义
      const parts = []
      // 常量 parts：局部定义
      if (j.strategy_kind === 'optimize' && p.objective) parts.push('寻优目标·' + p.objective)
      if (p.start) parts.push(p.start + '~' + (p.end || '今'))
      if (p.top_k) parts.push('每次选 ' + p.top_k + ' 只')
      if (p.min_stocks) parts.push('最少样本 ' + p.min_stocks)
      if (p.maxstocks) parts.push('池子 ' + p.maxstocks + ' 只')
      return parts.join(' · ')
    } catch { return '' }
  }
  function initiatingRule(j) {
  // 回测任务的「发起规则」：标识是哪类规则/配置触发了本次回测（因子/形态/参数寻优/候选/夜间调度）
    const sk = j.strategy_kind || ''
    if (sk === 'optimize') {
      let obj = ''
      try { const p = JSON.parse(j.params_json || '{}'); if (p.objective) obj = '·' + p.objective } catch { /* 忽略解析失败 */ }
      return '参数寻优' + obj
    }
    if (sk.startsWith('fac_')) return '因子战法·' + (libraryJobLabel(j) || sk)
    if (sk.startsWith('pat_')) return '形态战法·' + (libraryJobLabel(j) || sk)
    if (j.kind === 'library') return libraryJobLabel(j) || '战法库'
    if (j.kind === 'candidate') return '候选 #' + j.candidate_id
    if (j.kind === 'nightly') return '夜间全量调度'
    return j.kind || '-'
  }
  function metricAdvices(j) {
  // 从回测结果文本解析出指标改进建议列表
    const out = []
    // 常量 out：局部定义
    const lines = (j.result_text || '').split('\n')
    // 常量 lines：局部定义
    for (const line of lines) {
      const m = line.match(/^【(.+?)】胜率 ([\d.]+)% 盈亏比 ([\d.]+) 触发 (\d+) 持仓 ([\d.]+)天/)
      // 常量 m：局部定义
      if (!m) continue
      const [, name, wrS, pfS, nS, holdS] = m
      const wr = parseFloat(wrS), pf = parseFloat(pfS), n = parseInt(nS, 10), hold = parseFloat(holdS)
      // 常量 wr：局部定义
      const ev = wr / 100 * pf - (1 - wr / 100)
      // 常量 ev：局部定义
      const tips = []
      // 常量 tips：局部定义
      if (n < 50) tips.push('触发仅 ' + n + ' 次，统计意义弱——扩大回测区间再下结论')
      if (wr < 40) tips.push('胜率 ' + wr.toFixed(1) + '% 偏低：提高入场门槛（寻优里选门槛80）或叠加情绪/D1 过滤，宁缺毋滥')
      if (pf < 1.0) tips.push('盈亏比 ' + pf.toFixed(2) + ' <1：平均亏损吃掉平均盈利——收紧止损（更早认错）或让利润奔跑（放宽止盈）')
      else if (pf >= 1.2 && wr >= 45) tips.push('胜率与盈亏比均衡，具备小仓位实盘验证价值')
      if (hold > 10) tips.push('平均持仓 ' + hold.toFixed(1) + ' 天偏长：缩短最大持仓天数，提高资金周转')
      if (ev > 0.05 && tips.length === 0) tips.push('各项健康：期望为正且无短板——保持参数，控制单笔仓位即可')
      out.push('【' + name + '】' + (tips.length ? tips.join('；') : '暂无明显短板'))
    }
    return out
  }
  function ruleNum(id) {
  // 根据战法 id 反推内置规则编号
    const n = parseInt(String(id || '').replace(/^[a-z]+_/, ''), 10)
    // 常量 n：局部定义
    return Number.isFinite(n) ? n : -1
  }
  function latestLibJob(sk, num) {
  // 取某战法最近一次回测任务
    let best = null
    for (const j of backtestJobs) {
      if (j.kind !== 'library' || (j.strategy_kind || '') !== sk) continue
      if (num >= 0 && j.candidate_id !== num) continue
      if (!best || (j.id || 0) > (best.id || 0)) best = j
    }
    return best
  }
  function summarizeJob(j) {
  // 将回测任务结果摘要为单行可读文案
    if (!j) return '未回测'
    if (j.status === 'running') return '回测中 ' + jobPct(j)
    if (j.status === 'queued') return '排队中·盘后执行'
    if (j.status === 'interrupted') return '已中断·可续跑'
    if (j.status === 'error') return '回测失败'
    const line = (j.result_text || '').split('\n')[0] || ''
    // 常量 line：局部定义
    return line.replace(/^【[^】]*】/, '').trim() || '已完成'
  }
  function queueHint(j) {
  // 根据任务状态生成排队原因提示
    const ahead = backtestJobs.filter((x) => x.status === 'running' || (x.status === 'queued' && (x.id || 0) < (j.id || 0))).length
    // 常量 ahead：局部定义
    return ahead > 0 ? `排队中：前方还有 ${ahead} 个任务，将按优先级依次执行` : '已加入队列，将在非交易时段自动执行（交易日盘后起 / 非交易日全天；绝不进入盘中）'
  }
  function libraryJobLabel(j) {
  // 生成战法库回测任务的中文标签
    if (j.candidate_id === 0) return '夜间全量回放'
    return builtinLabel(j.candidate_id)
  }
  async function rerunLibrary(j) {
  // 对战法库规则重新发起一次回测
    const sk = j.strategy_kind
    // 常量 sk：局部定义
    const id = ['double_bump', 'dragon', 'dragon_return', 'n_shape'].includes(sk) ? sk : (sk === 'factor' ? 'fac_' : 'pat_') + j.candidate_id
    // 常量 id：局部定义
    try { await api.backtestLibraryRule(id, { quality: true }); startLibPoll(); await loadBacktests() } catch (e) { showToast('发起失败: ' + (e.message || e), 'error') }
  }
  function builtinLabel(num) {
  // 将内置规则编号转换为战法中文名
  // §W6 objective 分槽：990-994 分别对应 盈亏比/胜率/平均盈利/期望收益/卡玛比率 扫参任务
    const m = {
      901: '双响炮', 902: '龙头', 903: '龙回头', 904: 'N形',
      990: '全库寻优·盈亏比', 991: '全库寻优·胜率', 992: '全库寻优·平均盈利',
      993: '全库寻优·期望收益', 994: '全库寻优·卡玛比率',
    }
    // 常量 m：局部定义
    if (m[num]) return m[num]
    // 1000-1099 段：W6 未知 objective 的 FNV 散列兜底
    if (num >= 1000 && num < 1100) return '全库寻优·其他'
    return ('规则 ' + num)
  }
  function selectStrategy(key) {
  // 选中某战法进入参数寻优配置
    setExpandedStrategy((e) => (e === key ? '' : key))
    const el = strategyRefs.current[key]
    // 常量 el：局部定义
    if (expandedStrategy !== key && el && el.scrollIntoView) el.scrollIntoView({ behavior: 'smooth', block: 'center' })
  }
  async function doLibraryBacktest(s) {
  // 对指定战法库记录发起回测任务
    if (!(await confirmDialog(`回测战法「${s.name || s.id}」？（历史日K回放，结果进「回测」tab）`))) return
    try {
      await api.backtestLibraryRule(s.id, { start: btStart.trim(), end: btEnd.trim(), quality: true })
      setActiveTab('backtests')
      await loadBacktests()
      startLibPoll()
    } catch (e) { showToast('发起失败: ' + (e.message || e), 'error') }
  }
  async function doLibraryBacktestAll() {
  // §P4-ALL 2026-11-27：一键全量重测所有战法（因子规则 + 形态规则 + 内置五形态）。
  // 后端 library/{id}/backtest 的 id 传 "all" 即入队一条 backtest_strategy(kind=all)，
  // 与 CLI `research backtest-strategy --strategy all` 走同一条 btreplay 执行路径。
    if (!(await confirmDialog('全量重测所有战法？（因子规则+形态规则+内置五形态，盘后执行，耗时较长）'))) return
    try {
      await api.backtestLibraryRule('all', { start: btStart.trim(), end: btEnd.trim(), quality: true })
      setActiveTab('backtests')
      await loadBacktests()
      startLibPoll()
    } catch (e) { showToast('发起失败: ' + (e.message || e), 'error') }
  }
  function startLibPoll() {
  // 启动战法库回测轮询（定时刷新任务状态）
    if (libPollTimer.current) return
    // 每 5000ms = 5 秒轮询一次战法库回测任务，直至无运行中任务时停止
    libPollTimer.current = setInterval(async () => {
      await loadBacktests()
      const busy = backtestJobs.some((j) => j.kind === 'library' && (j.status === 'running' || j.status === 'paused' || j.status === 'queued'))
      // 常量 busy：局部定义
      if (!busy) { clearInterval(libPollTimer.current); libPollTimer.current = null }
    }, 5000)
  }
  function pollBacktest(c) {
  // 轮询单候选回测任务进度并刷新结果
    const id = c.id
    // 常量 id：局部定义
    if (backtestPollers.current[id]) return
    // §P2-I：本腿按候选 id 各持一枚守卫（同一 id 的连续轮询共用代号序列，不同候选互不牵连）
    const g = backtestGuard(id)
    // 常量 g：局部定义
    // 每 5000ms = 5 秒轮询一次单候选回测进度与结果，完成时回填超额收益并刷新战法库
    backtestPollers.current[id] = setInterval(async () => {
      // 本轮代号必须在 fetch 之前盖章；j.status==='done' 这一段会**永久**回填结果并停轮询，
      // 于是旧轮次后到的后果比进度条倒退更重：把上一轮的 avg_excess 写进 backtestResult 并
      // 弹一次「回测完成」toast，用户会拿错数去审批。
      const token = g.begin()
      try {
        const j = await api.fetchBacktestStatus(id)
        // 常量 j：局部定义
        if (g.isStale(token)) return // §P2-I 后到的旧轮次：进度/完成/失败三段回写一并作废
        if (j.progress) {
          // 有进度：同步进度条与任务列表
          setBacktestProgress((p) => ({ ...p, [id]: j.progress }))
          syncJobIntoList(j)
        }
        // 完成：停止轮询、回填超额、本地任务同步完成态并刷新战法库
        if (j.status === 'done') {
          clearPoll(id)
          setBacktestLoading((b) => ({ ...b, [id]: false }))
          setBacktestState((b) => ({ ...b, [id]: 'done' }))
          setBacktestProgress((p) => ({ ...p, [id]: null }))
          setBacktestResult((r) => ({ ...r, [id]: j.avg_excess })); if (j.manifest_summary) setBacktestManifest((m) => ({ ...m, [id]: j.manifest_summary }))
          c.avg_excess = j.avg_excess
          syncJobIntoList({ status: 'done', candidate_id: id, progress: '100%', avg_excess: j.avg_excess })
          // §P3-FE P6：toast 与任务表/候选卡同走 fmtExcess，缺数不再谎报「0%」而是「-」占位
          showToast('候选 #' + id + ' 回测完成，回测超额 ' + fmtExcess(j.avg_excess), 'success')
          loadLibrary()
        } else if (j.status === 'error') {
          // 失败：停止轮询并提示错误
          clearPoll(id)
          setBacktestLoading((b) => ({ ...b, [id]: false }))
          setBacktestState((b) => ({ ...b, [id]: 'error' }))
          setBacktestProgress((p) => ({ ...p, [id]: null }))
          syncJobIntoList({ status: 'error', candidate_id: id, progress: '100%', error: j.error })
          showToast('候选 #' + id + ' 回测失败: ' + (j.error || ''), 'error')
        }
      } catch (e) { /* §P2-J 可吞：单候选进度轮询的一轮失败由下一轮（5s 后）自证，任务终态（done/error）与超时兜底都在后端记账；此处不弹错也不置败，是为了避免 5s 一响的噪声把真告警淹掉 */ }
    }, 5000)
  }
  function clearPoll(id) {
  // 清除指定候选的回测轮询定时器
    if (backtestPollers.current[id]) { clearInterval(backtestPollers.current[id]); delete backtestPollers.current[id] }
    // §P2-I：守卫实例随定时器一并回收（否则长时间开着本页会攒下与候选数同阶的死实例；
    // 下一轮 pollBacktest 会重新建一枚，代号序列从头开始——本腿已停，没有"旧轮次"可言）
    if (pollGuards.current[id]) delete pollGuards.current[id]
  }
  async function restoreRunningBacktests() {
  // 页面刷新后恢复仍在运行的回测轮询
    try {
      const res = await api.fetchRunningBacktests()
      // 常量 res：局部定义
      const jobs = (res && res.jobs) || []
      // 常量 jobs：局部定义
      for (const j of jobs) {
        if (j.kind !== 'candidate') continue
        if (j.status !== 'running' && j.status !== 'queued') continue
        const cand = candidates.find((x) => x.id === j.candidate_id)
        // 常量 cand：局部定义
        const c = cand || { id: j.candidate_id, kind: 'factor' }
        // 常量 c：局部定义
        setBacktestLoading((b) => ({ ...b, [c.id]: true }))
        setBacktestState((b) => ({ ...b, [c.id]: 'running' }))
        if (j.progress) setBacktestProgress((p) => ({ ...p, [c.id]: j.progress }))
        pollBacktest(c)
      }
    } catch (e) { console.error('恢复运行中回测任务失败', e) }
  }
  // 拉取全部回测任务并去重（按 kind:candidate_id），用于回测任务中心表格展示
  async function loadBacktests() {
    // §P2-I：任务列表由 60s 兜底轮询与 5s 战法库轮询**两条定时器**共同驱动，
    // 交错窗口就在本页身上——旧一轮的 jobs 数组后到会把新一轮刚推进的「已完成」盖回「运行中」。
    const token = backtestsGuard.begin()
    setBtLoading(true)
    try {
      const res = await api.fetchAllBacktests()
      // 常量 res：局部定义
      if (backtestsGuard.isStale(token)) return // §P2-I 后到的旧轮次：整包丢弃
      if (res && Array.isArray(res.jobs)) {
        const seen = new Set()
        // 常量 seen：局部定义
        setBacktestJobs(res.jobs.filter((j) => {
          const k = (j.kind || 'candidate') + ':' + j.candidate_id
          // 常量 k：局部定义
          if (seen.has(k)) return false
          seen.add(k)
          return true
        }))
      }
    } catch (e) { console.error('加载回测任务失败', e) }
    // §P2-I：spinner 的复位也必须判后到——旧轮次回来时新一轮正在 loading，
    // 无条件 setBtLoading(false) 等于把别人的进度条关掉（假「加载完成」）。
    finally { if (!backtestsGuard.isStale(token)) setBtLoading(false) }
  }
  function syncJobIntoList(j) {
  // 将回测任务状态合并进任务列表（更新或追加）
    setBacktestJobs((jobs) => {
      const jk = j.kind || 'candidate'
      // 常量 jk：局部定义
      const idx = jobs.findIndex((x) => (x.kind || 'candidate') === jk && x.candidate_id === j.candidate_id)
      // 常量 idx：局部定义
      const merged = { ...(idx >= 0 ? jobs[idx] : { id: j.task_id }), ...j, kind: jk }
      // 常量 merged：局部定义
      if (idx >= 0) { const copy = jobs.slice(); copy[idx] = merged; return copy }
      return [merged, ...jobs]
    })
  }
  function doBacktestById(id) {
  // 根据任务 id 查询并展示回测详情
    const c = candidates.find((x) => x.id === id)
    // 常量 c：局部定义
    if (c) doBacktest(c)
    else showToast('候选 #' + id + ' 不存在（请先刷新候选列表）', 'warning')
  }
  function btStatusLabel(s) {
  // 将回测任务状态翻译为中文标签
    const m = { running: '运行中', paused: '已暂停', done: '已完成', error: '失败', interrupted: '已中断', queued: '排队中·盘后执行', preempted: '已中断' }
    // 常量 m：局部定义
    return m[s] || s
  }
  function ctrlId(j) {
  // 生成回测任务控制的唯一键
    return j.kind === 'library' ? 1000000000 + j.candidate_id : j.candidate_id
  }
  function jobPct(j) {
  // 计算回测任务整体进度百分比
    const p = j.progress || '0%'
    // 常量 p：局部定义
    const n = parseInt(p, 10)
    // 常量 n：局部定义
    return (isNaN(n) ? 0 : Math.max(0, Math.min(100, n))) + '%'
  }
  const btCandidates = useMemo(() => candidates.filter((c) => (c.kind === 'factor' || c.kind === 'pattern') && c.status === 'proposed'), [candidates])
  // 常量 btCandidates：局部定义

  // 分组
  const libGroupFactors = useMemo(() => library.filter((s) => s.kind !== 'pattern'), [library])
  const libGroupPatterns = useMemo(() => library.filter((s) => s.kind === 'pattern'), [library])
  // 常量 libGroupPatterns：局部定义
  const ruleGroups = useMemo(() => [
  // 常量 ruleGroups：局部定义
    { key: 'factor', title: '因子战法', items: libGroupFactors },
    { key: 'pattern', title: '形态战法', items: libGroupPatterns },
  ].filter((g) => g.items.length), [libGroupFactors, libGroupPatterns])

  // 回测任务表列（使用 Table 承载数据网格）
  const btColumns = useMemo(() => [
    { colKey: 'kind', title: '类型', width: 90, cell: ({ row }) => {
      const k = row.kind === 'nightly' ? '' : (row.kind === 'library' ? 'kind-pattern' : 'kind-factor')
      // 常量 k：局部定义
      const label = row.kind === 'nightly' ? '夜间全量' : (row.kind === 'library' ? '战法库' : '单候选')
      // 常量 label：局部定义
      return <Tag theme={row.kind === 'nightly' ? 'warning' : (row.kind === 'library' ? 'primary' : 'default')}>{label}</Tag>
    } },
    { colKey: 'candidate', title: '对象', width: 120, cell: ({ row }) => {
      if (row.kind === 'candidate') return <span>#{row.candidate_id}</span>
      if (row.kind === 'library') return <span>{libraryJobLabel(row)}</span>
      return <span>夜间全量</span>
    } },
    { colKey: 'status', title: '状态', width: 110, cell: ({ row }) => {
      const st = row.status
      // 常量 st：局部定义
      const theme = st === 'done' ? 'success' : st === 'error' ? 'danger' : st === 'queued' ? 'warning' : st === 'running' ? 'primary' : 'default'
      // 常量 theme：局部定义
      return <Tag theme={theme}>{btStatusLabel(st)}</Tag>
    } },
    { colKey: 'started_at', title: '发起时间', width: 150, cell: ({ row }) => <span style={{ fontSize: 12, color: '#bbb' }}>{row.started_at || (row.status === 'queued' ? '排队中' : (row.finished_at || '-'))}</span> },
    { colKey: 'params', title: '参数', minWidth: 160, cell: ({ row }) => <span style={{ fontSize: 12, color: 'var(--app-faint)' }}>{jobParams(row) || '-'}</span> },
    { colKey: 'rule', title: '发起规则', minWidth: 140, cell: ({ row }) => <span style={{ fontSize: 12, color: 'var(--app-faint)' }}>{initiatingRule(row)}</span> },
    // 进度列：运行中渲染进度条，完成展示超额收益，失败/其他展示占位
    { colKey: 'progress', title: '进度', width: 140, cell: ({ row }) => {
      if (row.status === 'running' || row.status === 'paused' || row.status === 'queued') {
        return (
          <div>
            <div style={{ height: 6, background: 'var(--app-border)', borderRadius: 3, overflow: 'hidden' }}>
              <div style={{ width: jobPct(row), height: '100%', background: '#4caf50' }} />
            </div>
            <span style={{ fontSize: 11, color: 'var(--app-faint)' }}>{jobPct(row)}</span>
          </div>
        )
      }
      // 已完成且非战法库任务：展示回测超额（§P3-FE：涨红跌绿走唯一出口 signColor，单位走 fmtExcess）
      if (row.status === 'done' && row.kind !== 'library') {
        return <span style={{ color: signColor(row.avg_excess) }}>{fmtExcess(row.avg_excess)}</span>
      }
      // 其余：失败标记或占位
      return <span style={{ color: 'var(--app-faint)' }}>{row.error ? '失败' : '-'}</span>
    } },
    // 操作列：无权限或非候选/战法库任务不渲染；按状态给出 暂停/继续/取消/续跑/日志
    { colKey: 'actions', title: '操作', width: 180, cell: ({ row }) => {
      // 无审批权限不放操作入口
      if (!canApprove) return null
      // 仅候选回测与战法库回测可操作
      if (row.kind !== 'candidate' && row.kind !== 'library') return null
      return (
        <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
          {row.status === 'running' && <Button size="small" theme="warning" onClick={() => doPauseBacktest(ctrlId(row))}>暂停</Button>}
          {row.status === 'paused' && <Button size="small" theme="warning" onClick={() => doResumeBacktest(ctrlId(row))}>继续</Button>}
          {(row.status === 'running' || row.status === 'paused' || row.status === 'queued') &&
            <Button size="small" theme="danger" onClick={() => doCancelBacktest(ctrlId(row))}>取消</Button>}
          {row.kind === 'candidate' && row.status !== 'queued' && row.status !== 'running' && row.status !== 'paused' &&
            <Button size="small" onClick={() => doBacktestById(row.candidate_id)}>{row.status === 'interrupted' ? '续跑' : '重新回测'}</Button>}
          {row.kind === 'library' && row.strategy_kind && row.status !== 'queued' && row.status !== 'running' && row.status !== 'paused' &&
            <Button size="small" onClick={() => rerunLibrary(row)}>{row.status === 'interrupted' ? '重跑' : '重新回测'}</Button>}
          {row.id > 0 && <Button size="small" variant="outline" onClick={() => openLog(row.id)}>日志</Button>}
        </div>
      )
    } },
  ], [backtestJobs, canApprove])

  // 寻优热力网格表列
  const heatColumns = useMemo(() => {
    const cols = [{ colKey: 'tp', title: '止盈\\止损', width: 100, fixed: 'left', cell: ({ row }) => <b>{fmtNum(row.tp)}%</b> }]
    // 常量 cols：局部定义
    optCurHeat.sls.forEach((sl) => {
      cols.push({ colKey: 'sl_' + sl, title: fmtNum(sl) + '%', cell: ({ row }) => {
        const v = row['sl_' + sl]
        // 常量 v：局部定义
        return <span style={{ background: heatColor(v), padding: '2px 6px', borderRadius: 3, display: 'inline-block' }}>{heatVal(row.tp, sl) !== null ? fmtNum(heatVal(row.tp, sl), 2) : '—'}</span>
      } })
    })
    return cols
  }, [optCurHeat])
  const heatData = useMemo(() => {
  // 常量 heatData：局部定义
    return optCurHeat.tps.map((tp) => {
      const r = { tp }
      // 常量 r：局部定义
      optCurHeat.sls.forEach((sl) => { r['sl_' + sl] = heatVal(tp, sl) })
      return r
    })
  }, [optCurHeat])

  // ===== 生命周期 =====
  // 启动研究进度定时轮询
  // §A6（20260918 审计批）频率 30s→60s 收敛：研究任务/回测由 researchd 独立进程执行
  // （cmd/researchd），API 进程内无该生命周期事件可广播（复核证实：全仓 SSE 广播 type 词表
  // 仅 scan/message/score/qmt_*/real_*/trigger/settlement_diff/positions_clear_guard，
  // 无 backtest/research 事件），跨进程感知只有轮询一条路——旧「接 useSseRefresh」方案不成立，
// §RESEARCH-POLL-CAP-20261112 起进一步收敛到 90s（历史：30s → 60s → 90s），
// 且隐藏页整轮跳过；任务态自查轮询（libPollTimer/backtestPollers）仅在忙时存在且自停。
// English: §A6 — researchd is a separate process with no SSE channel into the API server,
// so page-level polling stays; cadence converged 30s → 60s → 90s with hidden-tab skip.
  function startPolling() {
    if (pollTimer.current) return
    // 每 60 秒同时刷新「研究进度」与「回测任务列表」：回测任务列表此前未纳入轮询，
    // 导致任务排队 → 运行 → 完成的状态变化在前端不刷新（长时间停在「排队中」）。
    // §RESEARCH-POLL-CAP-20261112（owner：前端轮询限流加回来）：60s → 90s；
    // 页面隐藏（切走标签/最小化）时整轮跳过，不做无意义的后台请求。
    // 不按交易时段判定——限流常驻，时段退避由 scheduler.NightlyEligible 负责。
    pollTimer.current = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return
      loadProgress()
      loadBacktests()
    }, 90000)
  }
  function stopPolling() {
  // 停止全部研究轮询定时器（组件卸载时清理）
    if (pollTimer.current) { clearInterval(pollTimer.current); pollTimer.current = null }
  }

  // 首屏挂载：拉因子元数据、研究列表与因子库、回测开关，启动 60s 轮询并续跑重启前未完成的回测；
  // 卸载时统一停掉研究轮询、因子库轮询与各回测任务的独立定时器，避免离开页面后仍打后端。
  useEffect(() => {
    loadFactorMeta()
    loadAll()
    loadLibrary()
    loadBacktestToggle()
    startPolling()
    loadBacktests()
    restoreRunningBacktests()
    return () => {
      stopPolling()
      if (libPollTimer.current) { clearInterval(libPollTimer.current); libPollTimer.current = null }
      Object.keys(backtestPollers.current).forEach(clearPoll)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // ===== 渲染片段 =====
  // 渲染单条研究候选卡片：展示战法构成、电脑验证结论、关键指标与审批/回测操作按钮
  function renderCandidate(c) {
    return (
      // 卡片标题行：候选编号 + 类型/状态/风控标签 + 创建时间
      <Card key={c.id} style={{ marginBottom: 12 }} title={<span>#{c.id} <Tag theme="primary">{kindLabel(c.kind)}</Tag> <Tag theme={c.status === 'proposed' ? 'warning' : 'success'}>{statusLabel(c.status)}</Tag> {c.guard && c.guard !== 'standard' && <Tag theme={guardMeta(c.guard).theme}>{guardMeta(c.guard).label}</Tag>} <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>{c.created_at}</span></span>}>
        {/* §0926E2E-12A 输入保真水印：候选自带近似输入声明时置顶展示（后端 fidelity 字段，
            生成端只给真吃日K回放输入的候选打章）——审批依据先说清自己的边界。 */}
        {c.fidelity ? (
          <div style={{ background: 'rgba(227,119,0,0.10)', border: '1px solid rgba(227,119,0,0.4)', borderRadius: 4, padding: '6px 10px', margin: '2px 0 10px', fontSize: 12, color: 'var(--app-text-1)' }}>
            输入保真：{c.fidelity}
          </div>
        ) : null}
        {c.kind === 'factor' ? (
           // 因子战法分支：解释玩法与电脑验证结论
           <div>
            {/* 战法玩法说明：因子打分规则（红看多绿看空） */}
            <div style={{ fontWeight: 600, margin: '6px 0', fontSize: 13 }}>这条战法在做什么</div>
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4, margin: '4px 0' }}>
              {factorRule(c).map((f) => (
                <Tag key={f.id} style={{ margin: '2px 4px' }}>
                  <span style={{ color: f.dir < 0 ? 'var(--app-down)' : 'var(--app-up)' }}>{f.dir < 0 ? '看空' : '看多'}</span> {f.label} {f.weight.toFixed(2)}
                </Tag>
              ))}
            </div>
            {
              /* 通俗解释玩法与使用注意事项 */
            }
            <div style={{ fontSize: 13, color: 'var(--app-text-2)', lineHeight: 1.7, margin: '4px 0' }}>
              玩法：每天给所有股票按上面 {factorRule(c).length} 个指标打分，分数最高的前一批会被标记为「值得买」，赌它们接下来 {c.horizon} 个交易日能涨。
              {factorRule(c).some((f) => f.dir < 0) && <span> 注意：带「看空」的指标是反着用的——这项数值越高，反而越说明不该买。</span>}
            </div>
            {/* 电脑验证结论：是否推荐与逐条可读解释 */}
            <div style={{ fontWeight: 600, margin: '6px 0', fontSize: 13 }}>这条规律靠谱吗？（电脑验证过）</div>
            <div style={{ margin: '6px 0' }}>
              <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
                <Tag theme={verdict(c).ok ? 'success' : 'danger'}>{verdict(c).ok ? '✅ 可以试试' : '⚠️ 建议别用'}</Tag>
                <span style={{ fontSize: 13, color: 'var(--app-text-2)' }}>{verdict(c).text}</span>
              </div>
              {plainLines(c).map((l, i) => (
                <div key={i} style={{ display: 'flex', gap: 6, fontSize: 13, color: 'var(--app-text-2)', margin: '4px 0' }}><span style={{ color: 'var(--app-muted)' }}>{i + 1}.</span><span>{l}</span></div>
              ))}
            </div>
            {/* 关键指标折叠区（默认收起） */}
            <details style={{ border: '1px solid #e7e7e7', borderRadius: 6, padding: 8, marginTop: 6 }}>
              <summary style={{ cursor: 'pointer' }}>想看具体数字？展开</summary>
              {
                /* 六项关键指标 + 参数快照 */
              }
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>样本内测试</span><span>前一段历史回放：IR {fmt(parseReason(c, '样本内IR'))}</span></div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>样本外测试</span><span>另一段没用过的历史回放：IR {fmt(parseReason(c, '样本外IR'))}</span></div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }} title={parseReason(c, '最新回测超额') === null ? '发现阶段反推值，尚未跑 B4 回测' : 'B4 全链路回测最新回填值'}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>超额收益</span><span>高分股比全市场平均多赚 {fmtPct(latestExcess(c))}</span></div>
              {/* §RFIX-4 口径统一：候选 ir 字段自 2026-09-19 起存「样本内IR」（与 reason 同源，
                  §RFIX-2 方向拟合后恒为可解释带符号值）；旧数据行仍为优化器口径，以 reason 为准 */}
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>样本内 IR</span><span>{fmt(c.ir)}（参考，历史行以命中原因标注为准）</span></div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>全样本 IC</span><span>{fmt(c.ic_mean)}（参考）</span></div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}><span style={{ color: 'var(--app-muted)', minWidth: 90 }}>全链路回测</span><span>{btTested(c) ? (c.backtest_result_text || fmtExcess(c.avg_excess)) : '未测'}</span></div>
              {paramsLines(c).length > 0 && (
                <div style={{ borderTop: '1px dashed #e7e7e7', marginTop: 6, paddingTop: 6 }}>
                  {/* 参数快照：复现该战法所需参数 */}
                  <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>参数快照（复现用）：</div>
                  {paramsLines(c).map((p, i) => (
                    // 逐一列出参数键值
                    <div key={i} style={{ display: 'flex', gap: 8, fontSize: 12, margin: '2px 0' }}>
                      <span style={{ color: 'var(--app-muted)', minWidth: 90 }}>{p.k}</span><span>{p.v}</span>
                    </div>
                  ))}
                </div>
              )}
            </details>
          </div>
        ) : (
          // 非因子战法分支：仅展示核心指标与权重标签
          <div>
            {/* 核心指标：IR / IC / 回测超额 / 前瞻天数 */}
            <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>IR</span><span style={{ color: signColor(c.ir), fontWeight: 600 }}>{fmt(c.ir)}</span></div>
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>IC</span><span style={{ color: signColor(c.ic_mean), fontWeight: 600 }}>{fmt(c.ic_mean)}</span></div>
              {/* §P3-FE P8/P9 同族：未跑回测时 avg_excess 恒为 0，旧口径会把它染色成「+0.00% 涨红」
                  冒充一次真实结果；现按页面既有判定 btTested 分缺测/已测两态，缺测走弱化色 + 占位文案 */}
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>回测超额</span><span style={{ color: btTested(c) ? signColor(c.avg_excess) : 'var(--app-faint)', fontWeight: 600 }}>{btTested(c) ? fmtExcess(c.avg_excess) : '未测'}</span></div>
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>前瞻天数</span><span style={{ fontWeight: 600 }}>{c.horizon}</span></div>
            </div>
            {
              /* 组合权重标签（如有静态因子权重） */
            }
            {weightList(c).length > 0 && (
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4, margin: '6px 0' }}>
                {weightList(c).map((w) => (
                  <Tag key={w[0]} style={{ margin: '2px 4px' }}>{w[0]} {w[1].toFixed(3)}</Tag>
                ))}
              </div>
            )}
          </div>
        )}

        {c.kind === 'depth' && (
          // 盘口深度战法分支：按个股展示买1/卖1与托压单标签
          <div style={{ marginTop: 8 }}>
            {Object.entries(depthSummary(c)).map(([code, s]) => (
              <div key={code} style={{ margin: '4px 0' }}>
                <span style={{ fontWeight: 600 }}>{code}</span>
                <span className="muted" style={{ marginLeft: 8 }}>买1 {s.bid1} / 卖1 {s.ask1}</span>
                {/* 托单为绿色支撑、压单为红色压力 */}
                {(s.orders || []).map((o) => (
                  <Tag key={o.level + o.kind} theme={o.kind === 'support' ? 'success' : 'danger'} style={{ margin: '2px' }}>
                    {o.kind === 'support' ? '托' : '压'}单 档{o.level} {o.price} / {o.volume}手 ({(o.share_pct * 100).toFixed(0)}%)
                  </Tag>
                ))}
              </div>
            ))}
          </div>
        )}

        {canApprove && (
          // §STATUS-TOGGLE（2026-11-28 owner）：已通过/已驳回也要能互改——新回测结果出来后
          // 用户要能据新数据翻转决策。后端 approve 幂等、reject 会同步从战法库移除，
          // 所以这里不再把按钮限制在 proposed 状态。
          <div style={{ marginTop: 10, display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
            <Button theme="primary" size="small" onClick={() => doApprove(c)}>{c.status === 'proposed' ? '审批并应用' : '改通过并应用'}</Button>
            <Button theme="warning" size="small" onClick={() => doGrayscale(c)}>灰度观察</Button>
            <Button theme="danger" size="small" onClick={() => doReject(c)}>{c.status === 'proposed' ? '驳回' : '改驳回'}</Button>
            {c.kind === 'factor' && (
              // 因子候选：发起/重跑全链路回测，按钮带 loading
              <Button theme="warning" size="small" loading={!!backtestLoading[c.id]} onClick={() => doBacktest(c)}>
                {backtestLoading[c.id] ? '回测中...' : (c.avg_excess ? '重新回测' : '全量回测')}
              </Button>
            )}
            {backtestLoading[c.id] && (
              // 回测进行中：细进度条 + 百分比文案
              <div style={{ flex: 1, minWidth: 160 }}>
                <div style={{ height: 6, background: 'var(--app-border)', borderRadius: 3, overflow: 'hidden' }}>
                  <div style={{ width: btPct(c.id), height: '100%', background: '#4caf50' }} />
                </div>
                <span style={{ fontSize: 11, color: 'var(--app-faint)' }}>全链路回测 {backtestProgress[c.id] || '0%'}</span>
              </div>
            )}
            {/* 已出结果：回填的回测超额局部展示（§P3-FE：与任务表同源 signColor + fmtExcess） */}
            {backtestResult[c.id] && <span style={{ color: signColor(backtestResult[c.id]) }}>回测超额 {fmtExcess(backtestResult[c.id])}</span>}{backtestManifest[c.id] && <span style={{ color: '#666', fontSize: 12, marginLeft: 8 }} title="研究运行清单（代码/配置/数据/因子版本）">{backtestManifest[c.id]}</span>}
          </div>
        )}
        {!canApprove && c.status === 'proposed' && <div style={{ marginTop: 10, color: 'var(--app-muted)', fontSize: 12 }}>无审批权限（需管理员授予 research_approve）</div>}
      </Card>
    )
  }

  // 渲染战法库分组（因子战法 / 形态战法）：展示每个战法的名称、条件、收益统计与启停/回测/删除操作
  function renderLibraryGroup(g) {
    return (
      <div key={g.key} style={{ marginBottom: 16 }}>
        {/* 分组标题：因子战法/形态战法 + 条目数 */}
        <div style={{ fontWeight: 600, margin: '8px 0', fontSize: 14 }}>{g.title}（{g.items.length}）</div>
        {g.items.map((s) => {
          const expanded = expandedStrategy === 'rule:' + s.id
          // 常量 expanded：局部定义
          return (
            <Card key={s.id} style={{ marginBottom: 10 }}>
              {/* 战法卡片头部：名称（可改名）+ 类型/启停标签 + ID/应用时间 */}
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                {editingName[s.id]
                  ? <Input value={nameDraft[s.id]} onChange={(v) => setNameDraft((d) => ({ ...d, [s.id]: v }))} onEnter={saveName(s)} onBlur={saveName(s)} style={{ width: 160 }} />
                  : <b>{s.name}</b>}
                {canApprove && !editingName[s.id] && <Button size="small" variant="text" theme="primary" onClick={() => startRename(s)}>改名</Button>}
                <Tag theme={s.kind === 'pattern' ? 'primary' : 'default'}>{s.kind === 'pattern' ? '形态' : '因子'}</Tag>
                <Tag theme={s.enabled ? 'success' : 'default'}>{s.enabled ? '已启用' : '已停用'}</Tag>
                {/* §ADJ-BASIS-2 因子战法专属：复权口径基线已失效 → 红标（形态战法不吃复权因子面板，不判） */}
                <AdjBasisStaleTag strategy={s} />
                {/* §EXIT-RETAIN 有开放持仓挂靠 → 标记（停用时其出场覆盖仍对这些持仓生效） */}
                <LibraryHeldTag strategy={s} />
                <span style={{ fontSize: 11, color: 'var(--app-text-2)', marginLeft: 'auto' }}>{s.id}｜{s.applied_at}</span>
              </div>
              {/* 战法条件/因子标签：形态战法展示扫参条件，因子战法展示多空因子列表 */}
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4, marginTop: 6 }}>
                {s.kind === 'pattern'
                  ? (s.conds || []).map((c, i) => <Tag key={i} style={{ margin: '2px' }}>{condLabel(c)}</Tag>)
                  : ruleFactors(s).map((f) => (
                    <Tag key={f.id} style={{ margin: '2px' }}>
                      <span style={{ color: f.dir < 0 ? 'var(--app-down)' : 'var(--app-up)' }}>{f.dir < 0 ? '看空' : '看多'}</span> {f.label}
                    </Tag>
                  ))}
              </div>
              {/* 收益统计条：信号总数/胜/负/累计前向收益
                  §P3-FE P1（styles.css:114-115 涨红跌绿）：旧实现把「胜」配 --app-down（绿）、
                  「负」配 --app-up（红）、累计前向收益配 `>=0 ? --app-down : --app-up`，与同页 :1364
                  的 signColor 语义正好相反，也与 Dashboard.jsx:298-300 相反——同一套账在两个页面红绿互换。
                  现统一：盈利侧（胜、正收益）→ 红，亏损侧（负、负收益）→ 绿，且正负数值只走 signColor。 */}
              <div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 6 }}>
                <span>信号 <b>{s.signal_count}</b></span>
                <span style={{ marginLeft: 8 }}>胜 <b style={{ color: s.win > 0 ? 'var(--app-up)' : 'var(--app-faint)' }}>{s.win}</b></span>
                <span style={{ marginLeft: 8 }}>负 <b style={{ color: s.loss > 0 ? 'var(--app-down)' : 'var(--app-faint)' }}>{s.loss}</b></span>
                <span style={{ marginLeft: 8 }}>累计前向收益 <b style={{ color: signColor(s.cum_return) }}>{fmtPct(s.cum_return)}</b></span>
              </div>
              {/* 操作按钮组：启停/回测/详情/删除（仅审批权限可见） */}
              {canApprove && (
                <div style={{ marginTop: 8, display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                  <Button size="small" theme="primary" variant="outline" title="停用后该战法退出实盘白名单（下次载体重投生效）" onClick={() => toggleLibrary(s)}>{s.enabled ? '停用' : '启用'}</Button>
                  <Button size="small" theme="warning" onClick={() => doLibraryBacktest(s)}>回测此战法</Button>
                  <Button size="small" variant="outline" onClick={() => selectStrategy('rule:' + s.id)}>{expanded ? '收起详情' : '详情'}</Button>
                  <Button size="small" theme="danger" onClick={() => removeLibrary(s)}>删除</Button>
                  {/* §P5 2026-11-27：启停不再只是研究侧开关——停用的战法会从载体实盘白名单里摘掉
                      （carrier_hot_reload 重建快照时按 enabled 过滤），但生效时机是下一次载体重投。 */}
                  <span style={{ fontSize: 11, color: 'var(--app-muted)' }}>停用/启用会同步实盘白名单，下次载体重投生效</span>
                </div>
              )}
              {/* 展开态：显示该战法最近一次回测报告文本 */}
              {expanded && (
                <pre style={{ marginTop: 8, fontSize: 12, color: 'var(--app-faint)', whiteSpace: 'pre-wrap' }}>
                  {latestLibJob(s.kind, ruleNum(s.id)) && latestLibJob(s.kind, ruleNum(s.id)).result_text
                    ? latestLibJob(s.kind, ruleNum(s.id)).result_text
                    : '暂无回测报告——点「回测此战法」发起'}
                </pre>
              )}
            </Card>
          )
        })}
      </div>
    )
  }

  // ===== §SIZING-EVO 仓位进化面板 =====
  // 动态仓位 + 因子加权的自动回测研究回路（与战法回测完全独立：自己的影子库/灰度/状态）。
  // 数据源：GET /api/research/sizing-evo（只读）。评估本身在 research sizing-evo CLI 里跑，
  // 本页只展示"现在是什么状态、候选判成什么、生效哪套参数"。
  function renderSizingEvo() {
    if (evoError) {
      return (
        <Card>
          <div style={{ color: 'var(--app-up)', fontSize: 13 }}>读取失败：{evoError}</div>
          <Button style={{ marginTop: 8 }} size="small" theme="primary" variant="outline" onClick={loadEvoStatus}>重试</Button>
        </Card>
      )
    }
    if (!evoStatus) {
      return <Card>{loadingEvo ? '加载中…' : '暂无数据（首次进入请点刷新）'}</Card>
    }
    const s = evoStatus
    const counts = s.counts || {}
    const grayscale = s.grayscale || []
    const applied = s.applied
    const demoted = s.demoted || []
    const ff = s.flow_factor || {}
    const b5 = ff.buy_5d_bands || {}
    const s5 = ff.buy_5d_scales || {}
    const bt = ff.buy_today_bands || {}
    const st = ff.buy_today_scales || {}
    const sb = ff.sell_bands || {}
    const ss = ff.sell_scales || {}
    const minSamples = s.min_samples || 200
    const coldPct = Math.min(100, minSamples > 0 ? (s.samples || 0) / minSamples * 100 : 0)
    const num = (v, d) => (v === null || v === undefined || isNaN(v) ? '-' : Number(v).toFixed(d === undefined ? 2 : d))
    const verdictTag = (v) => {
      const b = evoVerdictBadge(v)
      return <Tag theme={b.theme} size="small">{b.label}</Tag>
    }
    const th = { fontSize: 12, color: 'var(--app-muted)', textAlign: 'left', padding: '4px 8px', borderBottom: '1px solid var(--app-divider)' }
    const td = { fontSize: 12, padding: '4px 8px', borderBottom: '1px solid var(--app-divider)' }
    const bandTable = (title, rows) => (
      <div style={{ flex: '1 1 240px', minWidth: 240 }}>
        <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 4 }}>{title}</div>
        <table style={{ width: '100%', borderCollapse: 'collapse' }}>
          <thead><tr><th style={th}>档位</th><th style={th}>阈值</th><th style={th}>乘子</th></tr></thead>
          <tbody>
            {rows.map((r) => (
              <tr key={title + r[0]}>
                <td style={td}>{r[0]}</td>
                <td style={td}>{r[1]}</td>
                <td style={{ ...td, color: r[2] >= 1 ? 'var(--app-up)' : 'var(--app-down)', fontWeight: 600 }}>{num(r[2], 3)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    )
    return (
      <div style={{ marginTop: 12 }}>
        {/* ① 开关与进度 */}
        <Card style={{ marginBottom: 12 }}>
          <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', alignItems: 'center' }}>
            <Tag theme={s.enabled ? 'success' : 'default'}>{s.enabled ? '进化已启用' : '进化未启用（出厂默认关）'}</Tag>
            <Tag theme={s.auto_promote ? 'warning' : 'default'}>{s.auto_promote ? '自动晋升' : '人工闸：只产候选+留痕'}</Tag>
            <span style={{ fontSize: 12 }}>灰度队列 <b>{grayscale.length}</b> / {s.grayscale_max}</span>
            <span style={{ fontSize: 12 }}>影子库 <b>{counts.settled || 0}</b> / {counts.total || 0} 已结算 · {counts.days || 0} 交易日</span>
            <span style={{ fontSize: 12 }}>观察期 {s.observation_days} 交易日</span>
            <Button size="small" variant="outline" loading={loadingEvo} onClick={loadEvoStatus}>刷新</Button>
          </div>
          <div style={{ marginTop: 10 }}>
            <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
              冷启动进度（可用样本 {s.samples || 0} / 门槛 {minSamples}；不足时进化器不动任何配置）
            </div>
            <div style={{ height: 8, background: 'var(--app-divider)', borderRadius: 4, overflow: 'hidden', marginTop: 4 }}>
              <div style={{ width: coldPct + '%', height: '100%', background: 'linear-gradient(90deg,#4caf50,#64b5f6)' }} />
            </div>
          </div>
          <div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 8, lineHeight: 1.6 }}>
            回路与战法回测完全独立：影子库 = 每轮定权的结构化快照（Regime+信号画像+scale），前向收益 5 交易日回填。
            周度 L1 快筛达标候选进灰度 → shadow 通道照算观测 N 个交易日 → 夜间 L2 判晋升/回拒；生效配置连续衰退自动回默认。
            手动触发：<code>research sizing-evo --weekly</code> / <code>research sizing-evo --nightly</code>。
          </div>
        </Card>

        {/* ② 灰度候选 + 实时 L2 判定 */}
        <Card title={<span>灰度候选 <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>（shadow 通道照算，只留痕不下发）</span></span>} style={{ marginBottom: 12 }}>
          {grayscale.length === 0 ? (
            <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>暂无候选——周度 L1 出现达标候选后会进这里。</div>
          ) : (
            <table style={{ width: '100%', borderCollapse: 'collapse' }}>
              <thead>
                <tr>
                  <th style={th}>候选</th><th style={th}>进入日</th><th style={th}>已观测</th><th style={th}>判定</th>
                  <th style={th}>IC-IR</th><th style={th}>胜率</th><th style={th}>盈亏比</th><th style={th}>回撤</th>
                  <th style={th}>参数</th><th style={th}>说明</th>
                </tr>
              </thead>
              <tbody>
                {grayscale.map((g) => {
                  const v = g.verdict || {}
                  return (
                    <tr key={g.cand_id}>
                      <td style={{ ...td, fontFamily: 'monospace' }}>{g.cand_id}</td>
                      <td style={td}>{g.entered_at}</td>
                      <td style={td}>{v.observed_days || 0} 日</td>
                      <td style={td}>{verdictTag(v)}</td>
                      <td style={{ ...td, color: signColor(v.ir || 0) }}>{num(v.ir, 3)}</td>
                      <td style={td}>{num(v.win_rate, 1)}%</td>
                      <td style={td}>{num(v.profit_factor, 2)}</td>
                      <td style={td}>{num(v.max_drawdown_pct, 1)}%</td>
                      <td style={{ ...td, fontFamily: 'monospace', fontSize: 11 }}>
                        {Object.entries(g.params || {}).map(([k, val]) => k + '=' + val).join(' · ') || '基线'}
                      </td>
                      <td style={{ ...td, fontSize: 11, color: 'var(--app-muted)' }}>{v.reason || g.note || '-'}</td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          )}
        </Card>

        {/* ③ 生效配置 + 降级记录 */}
        <Card title="生效配置" style={{ marginBottom: 12 }}>
          {applied ? (
            <div style={{ fontSize: 12, lineHeight: 1.9 }}>
              <div>
                <Tag theme="success" size="small">已生效</Tag>
                <span style={{ marginLeft: 8, fontFamily: 'monospace' }}>{applied.cand_id}</span>
                <span style={{ marginLeft: 8, color: 'var(--app-muted)' }}>应用日 {applied.applied_at} · {applied.auto ? '自动晋升' : '人工审批'}</span>
              </div>
              <div style={{ fontFamily: 'monospace', marginTop: 4 }}>
                {Object.entries(applied.params || {}).map(([k, val]) => k + '=' + val).join(' · ') || '（基线）'}
              </div>
            </div>
          ) : (
            <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
              出厂默认配置（尚未晋升任何候选）。降级时也会自动回到这里——默认配置是安全港。
            </div>
          )}
          {demoted.length > 0 && (
            <div style={{ marginTop: 10 }}>
              <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 4 }}>降级记录（最近 {demoted.length} 条）</div>
              <table style={{ width: '100%', borderCollapse: 'collapse' }}>
                <thead><tr><th style={th}>候选</th><th style={th}>时间</th><th style={th}>原因</th></tr></thead>
                <tbody>
                  {demoted.slice(-5).reverse().map((d, i) => (
                    <tr key={d.cand_id + d.at + i}>
                      <td style={{ ...td, fontFamily: 'monospace' }}>{d.cand_id}</td>
                      <td style={td}>{d.at}</td>
                      <td style={{ ...td, color: 'var(--app-muted)' }}>{d.reason}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>

        {/* ④ 净流入因子档位（当前生效） */}
        <Card title={<span>净流入因子档位 <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>（归一化 = 主力净流入 / 流通市值；卖出权重 = 买入偏离折半，作用于卖出确认窗时长）</span></span>} style={{ marginBottom: 12 }}>
          <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
            {bandTable('5 日净流入（主因子）', [
              ['强流入', '≥ ' + (b5.strong_in_pct ?? '-') + '%', s5.strong_in],
              ['弱流入', '≥ ' + (b5.mild_in_pct ?? '-') + '%', s5.mild_in],
              ['中性', '中间区间', s5.neutral],
              ['弱流出', '≤ ' + (b5.mild_out_pct ?? '-') + '%', s5.mild_out],
              ['强流出', '≤ ' + (b5.strong_out_pct ?? '-') + '%', s5.strong_out],
            ])}
            {bandTable('当日净流入（辅因子）', [
              ['强流入', '≥ ' + (bt.strong_in_pct ?? '-') + '%', st.strong_in],
              ['弱流入', '≥ ' + (bt.mild_in_pct ?? '-') + '%', st.mild_in],
              ['中性', '中间区间', st.neutral],
              ['弱流出', '≤ ' + (bt.mild_out_pct ?? '-') + '%', st.mild_out],
              ['强流出', '≤ ' + (bt.strong_out_pct ?? '-') + '%', st.strong_out],
            ])}
            {bandTable('卖出加权（确认窗时长×权重）', [
              ['5日强流出', '≤ ' + (sb.strong_out_pct ?? '-') + '%', ss.strong_out],
              ['5日弱流出', '≤ ' + (sb.mild_out_pct ?? '-') + '%', ss.mild_out],
              ['当日强流出', '同 5 日阈值', ss.today_strong_out],
              ['当日弱流出', '同 5 日阈值', ss.today_mild_out],
            ])}
          </div>
        </Card>

        {/* ⑤ 最近运行报告 */}
        <Card title="最近运行">
          {(() => {
            const wr = s.weekly_report
            const nr = s.nightly_report
            const line = (label, rep, body) => (
              <div style={{ fontSize: 12, marginBottom: 8 }}>
                <b>{label}</b>
                {rep ? (
                  <span style={{ color: 'var(--app-muted)', marginLeft: 8 }}>
                    {rep.at} · {body(rep.report || {})}
                  </span>
                ) : (
                  <span style={{ color: 'var(--app-faint)', marginLeft: 8 }}>未跑过（执行 research sizing-evo --{label === '周度 L1' ? 'weekly' : 'nightly'}）</span>
                )}
              </div>
            )
            return (
              <div>
                {line('周度 L1', wr, (r) => evoRunSummary('weekly', r))}
                {line('夜间 L2', nr, (r) => evoRunSummary('nightly', r))}
              </div>
            )
          })()}
        </Card>
      </div>
    )
  }

  // §W10 板块轮动面板：①当前象限表 ②历史评估 ③影子参数（审批后写入，观察期内归因用）。
  // 三块都只渲染、不重算：象限标签直接取后端 state 列（烘参按生效阈值算出的），
  // 前端再判一次必然与载体漂。缺数（fwd5/amp）后端给 null，这里显示「—」，绝不画 0。
  function renderSectorQuadrant() {
    if (sqError) {
      return (
        <Card>
          <div style={{ color: 'var(--app-up)', fontSize: 13 }}>读取失败：{sqError}</div>
          <Button style={{ marginTop: 8 }} size="small" theme="primary" variant="outline" onClick={loadSectorQuadrant}>重试</Button>
        </Card>
      )
    }
    if (!sqObs && !sqEvals && !sqShadow) {
      return <Card>{loadingSq ? '加载中…' : '暂无数据（首次进入请点刷新）'}</Card>
    }
    const quadrantLabel = (s) => ({
      offense: '进攻', overheat: '过热', latent: '潜伏', retreat: '退潮', unknown: '未知',
    }[s] || s || '未知')
    const quadrantTheme = (s) => ({
      offense: 'success', overheat: 'warning', latent: 'default', retreat: 'danger', unknown: 'default',
    }[s] || 'default')
    const num = (v, d) => (v === null || v === undefined || isNaN(v) ? '—' : Number(v).toFixed(d === undefined ? 2 : d))
    const th = { fontSize: 12, color: 'var(--app-muted)', textAlign: 'left', padding: '4px 8px', borderBottom: '1px solid var(--app-divider)' }
    const td = { fontSize: 12, padding: '4px 8px', borderBottom: '1px solid var(--app-divider)' }
    const eff = (sqObs && sqObs.effective) || {}
    const obsSectors = (sqObs && sqObs.sectors) || []
    const evals = (sqEvals && sqEvals.evals) || []
    const shadow = sqShadow && sqShadow.exists ? sqShadow.shadow : null
    // 影子象限是后端按影子阈值对同一批原始读数重算的（W10.6 归因），前端只渲染。
    // 只有观察期内的日子才带这一列；没有影子文件时整列不出现（不画全 0 的空表）。
    const shadowInfo = sectorShadowSummary(obsSectors)
    const hasShadowCol = shadowInfo.hasShadow
    const shadowDiff = shadowInfo.diff
    // 四象限的展示顺序与配色。语义与后端 state 一一对应，前端不参与判定：
    // 进攻＝强且未过热 / 过热＝强但拥挤 / 潜伏＝弱强度低拥挤 / 退潮＝弱势。
    const QUADS = [
      { key: 'offense', label: '进攻', color: 'var(--app-up)', desc: '强度高、拥挤度未过热，可作为进攻方向' },
      { key: 'overheat', label: '过热', color: '#ed7b2f', desc: '强度高但拥挤度已高，只做减法、不追高' },
      { key: 'latent', label: '潜伏', color: '#0052d9', desc: '强度未起、拥挤度低，等启动信号' },
      { key: 'retreat', label: '退潮', color: 'var(--app-down)', desc: '强度弱，清仓回避、不新开仓' },
    ]
    // 逐日分布来自后端 `days`（最近 N 个真实观测日，升序）。后端升级前没有这个键，
    // 这里按空序列降级成一句说明，绝不拿当日数据伪造历史；若 `days` 缺但当日观测有行，
    // 用当日这一行兜底成单日序列（不是伪造历史，只是把"今天"画出来）。
    const obsDays = sqObs && Array.isArray(sqObs.days) ? sqObs.days : []
    const chartDays = obsDays.length > 0
      ? obsDays
      : (sqObs && sqObs.ok && obsSectors.length > 0 ? [{ day: sqObs.day, sectors: obsSectors }] : [])
    // 选中日：用户点过就在列表里找，找不到（或没点过）就跟随最新一天。
    const activeDay = chartDays.find((d) => d.day === quadDay) || chartDays[chartDays.length - 1] || null
    // 图的点位/轴由纯函数单点决定（含"缺拥挤度退宽度轴"的降级），页面只渲染。
    const activeChart = activeDay ? buildQuadrantPoints(activeDay.sectors, eff) : null
    // 名单完整列出该日全部板块（不折叠、不截断）；分组口径仍只认 groupQuadrant 一处。
    const activeGroups = activeDay ? groupQuadrant(activeDay.sectors) : null
    // 表格字段说明：只解释口径，数字仍全部由后端给出（前端不重算）。
    const fieldNotes = [
      'RPS20：板块成员的 20 日收益中位数在全市场板块里的排名分（0–100，越高越强）',
      '动量5 / 动量20：成员 5 / 20 日涨跌幅的中位数（%）',
      '拥挤度：板块成交额占比在所有板块中的排名分（0–100，越高越拥挤）',
      '宽度：站上自身 MA20 的成员占比（0–1）',
      '象限：由 rps / 拥挤度 / 宽度三档阈值组合判定，由后端计算，前端只显示',
      '前瞻5日：该板块成员在此后 5 个交易日的收益中位数（未回填显示「—」）',
      '振幅：成员当日 (最高−最低)/昨收 的中位数（%）',
      '持仓票：本板块里我当前持有的票',
    ]
    return (
      <div style={{ marginTop: 12 }}>
        {/* ① 当前象限表：每行一个板块，四维读数 + 象限 + 前瞻收益 + 本板块持仓票。 */}
        <Card style={{ marginBottom: 12 }} title={<span>当前板块四象限 {sqObs && sqObs.day ? <Tag size="small" style={{ marginLeft: 6 }}>{sqObs.day}</Tag> : null}</span>}>
          {!sqObs || !sqObs.ok ? (
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>观测读数未取到（{sqObs && sqObs.reason ? sqObs.reason : '今日尚未烘焙'}）</div>
          ) : obsSectors.length === 0 ? (
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>今日暂无观测行</div>
          ) : (
            <>
              <div style={{ fontSize: 12, color: 'var(--app-faint)', marginBottom: 6 }}>
                分类阈值 rps≥{num(eff.rps_strong, 1)} · crowd≥{num(eff.crowd_hot, 1)} · breadth≥{num(eff.breadth_line, 2)} · 成组≥{eff.min_members ?? 5} 只
              </div>
              {hasShadowCol && (
                <div style={{ fontSize: 12, color: 'var(--app-faint)', marginBottom: 6 }} data-testid="sector-shadow-line">
                  影子参数自 {sqObs.shadow_since || '—'} 起观察：{shadowDiff} / {shadowInfo.compared} 个板块会判成不同象限（只归因，不影响实盘）
                </div>
              )}
              <table style={{ width: '100%', borderCollapse: 'collapse' }}>
                <thead>
                  <tr>
                    <th style={th}>板块</th><th style={th}>RPS20</th><th style={th}>动量5</th><th style={th}>动量20</th>
                    <th style={th}>拥挤度</th><th style={th}>宽度</th><th style={th}>象限</th>
                    {hasShadowCol && <th style={th}>影子象限</th>}
                    <th style={th}>前瞻5日</th><th style={th}>振幅</th><th style={th}>持仓票</th>
                  </tr>
                </thead>
                <tbody>
                  {obsSectors.map((o) => (
                    <tr key={o.sector}>
                      <td style={td}>{o.sector}</td>
                      <td style={td}>{num(o.rps20, 1)}</td>
                      <td style={td}>{num(o.mom5, 2)}</td>
                      <td style={td}>{num(o.mom20, 2)}</td>
                      <td style={td}>{num(o.crowd_pct, 1)}</td>
                      <td style={td}>{num(o.breadth, 2)}</td>
                      <td style={td}><Tag theme={quadrantTheme(o.state)} size="small">{quadrantLabel(o.state)}</Tag></td>
                      {hasShadowCol && (
                        <td style={td}>
                          {o.shadow_state == null ? '—' : (
                            <Tag
                              theme={o.shadow_state === o.state ? 'default' : quadrantTheme(o.shadow_state)}
                              size="small"
                              variant={o.shadow_state === o.state ? 'light' : 'dark'}
                            >{quadrantLabel(o.shadow_state)}</Tag>
                          )}
                        </td>
                      )}
                      <td style={{ ...td, color: o.fwd5_pct == null ? 'var(--app-muted)' : (o.fwd5_pct >= 0 ? 'var(--app-up)' : 'var(--app-down)') }}>{num(o.fwd5_pct, 2)}{o.fwd5_pct != null ? '%' : ''}</td>
                      <td style={td}>{num(o.amp_pct, 2)}{o.amp_pct != null ? '%' : ''}</td>
                      <td style={td}>{(o.held || []).map((h) => h.name || h.code).join('、') || '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {/* 字段口径说明：解释每一列算什么，避免把「未回填」的「—」读成 0。 */}
              <div style={{ marginTop: 8, fontSize: 11, color: 'var(--app-muted)', lineHeight: 1.7 }} data-testid="sector-field-notes">
                {fieldNotes.map((t) => <div key={t}>· {t}</div>)}
              </div>
            </>
          )}
        </Card>

        {/* ④ 每日四象限分布：逐日一张可放大的坐标系散点图（x=拥挤度/宽度，y=RPS20 强度），
            阈值虚线取后端 effective 阈值，点色只映射后端 state。下方按象限完整列出该日全部板块
            （不折叠、不截断）。一次只放大展示选中的一天，避免十张小图把坐标轴挤到看不清。 */}
        <Card style={{ marginBottom: 12 }} title="每日四象限分布（最近观测日）">
          <div style={{ fontSize: 12, color: 'var(--app-muted)', marginBottom: 8 }} data-testid="sector-quad-legend">
            {QUADS.map((q) => (
              <span key={q.key} style={{ marginRight: 16, whiteSpace: 'nowrap', display: 'inline-block' }}>
                <span style={{ display: 'inline-block', width: 8, height: 8, borderRadius: 2, background: q.color, marginRight: 4 }} />
                <b style={{ color: 'var(--app-text)' }}>{q.label}</b>：{q.desc}
              </span>
            ))}
          </div>
          {chartDays.length === 0 ? (
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>暂无逐日观测（需要至少一个观测日的读数；升级后端后自动出现）</div>
          ) : (
            <>
              {chartDays.length > 1 && (
                <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginBottom: 10 }} data-testid="sector-quad-day-selector">
                  {chartDays.map((d) => {
                    const on = activeDay && activeDay.day === d.day
                    return (
                      <Button
                        key={d.day}
                        size="small"
                        variant={on ? 'base' : 'outline'}
                        theme={on ? 'primary' : 'default'}
                        onClick={() => setQuadDay(d.day)}
                      >
                        {d.day}{sqObs && sqObs.day === d.day ? ' · 最新' : ''}
                      </Button>
                    )
                  })}
                </div>
              )}
              <SectorQuadrantChart
                data={activeChart}
                quads={QUADS}
                day={activeDay.day}
                isLatest={!!(sqObs && sqObs.day === activeDay.day)}
              />
              <div style={{ fontSize: 11, color: 'var(--app-faint)', margin: '8px 0 4px' }} data-testid="sector-quad-names">
                按象限列出该日全部板块（不折叠）：颜色与图上点位一致，由后端 state 决定。
              </div>
              <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(240px, 1fr))', gap: 10 }}>
                {QUADS.map((q) => {
                  const list = activeGroups[q.key] || []
                  return (
                    <div key={q.key} style={{ border: '1px solid var(--app-border)', borderTop: '3px solid ' + q.color, borderRadius: 6, padding: '6px 8px', background: 'var(--app-surface)' }}>
                      <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 4 }}>
                        {q.label} <span style={{ color: 'var(--app-muted)', fontWeight: 400 }}>{list.length}</span>
                      </div>
                      <div style={{ fontSize: 12, lineHeight: 1.7, color: 'var(--app-text)', wordBreak: 'break-word' }}>
                        {list.length === 0 ? '—' : list.map((x) => x.sector).join('、')}
                      </div>
                    </div>
                  )
                })}
                {activeGroups.unknown.length > 0 && (
                  <div style={{ border: '1px solid var(--app-border)', borderTop: '3px solid #909399', borderRadius: 6, padding: '6px 8px', background: 'var(--app-surface)' }}>
                    <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 4 }}>
                      未知 <span style={{ color: 'var(--app-muted)', fontWeight: 400 }}>{activeGroups.unknown.length}</span>
                    </div>
                    <div style={{ fontSize: 12, lineHeight: 1.7, color: 'var(--app-text)', wordBreak: 'break-word' }}>
                      {activeGroups.unknown.map((x) => x.sector).join('、')}
                    </div>
                  </div>
                )}
              </div>
            </>
          )}
        </Card>

        {/* ② 历史评估：优化任务每跑一次写一行，目标函数按象限加权。 */}
        <Card style={{ marginBottom: 12 }} title="历史评估（优化任务）">
          {evals.length === 0 ? (
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>尚无评估记录（人工派 <code>sector_quadrant_opt</code> 任务后生成）</div>
          ) : (
            <table style={{ width: '100%', borderCollapse: 'collapse' }}>
              <thead>
                <tr>
                  <th style={th}>时间</th><th style={th}>进攻收益</th><th style={th}>过热收益</th><th style={th}>潜伏收益</th>
                  <th style={th}>退潮收益</th><th style={th}>做T可行率</th><th style={th}>最大回撤</th><th style={th}>目标函数</th>
                </tr>
              </thead>
              <tbody>
                {evals.map((e) => (
                  <tr key={e.id}>
                    <td style={td}>{e.created_at || e.id}</td>
                    <td style={td}>{num(e.offense_ret, 2)}</td>
                    <td style={td}>{num(e.overheat_ret, 2)}</td>
                    <td style={td}>{num(e.latent_ret, 2)}</td>
                    <td style={td}>{num(e.retreat_ret, 2)}</td>
                    <td style={td}>{num((e.offense_t_rate || 0) * 100, 1)}%</td>
                    <td style={td}>{num(e.max_dd, 2)}</td>
                    <td style={{ ...td, fontWeight: 600 }}>{num(e.objective, 3)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Card>

        {/* ③ 影子参数：审批后先写这里、观察 5 个交易日再切硬（不影响实盘直到切硬）。 */}
        <Card title="影子参数（审批后写入，观察期归因）">
          {!shadow ? (
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>暂无影子参数（候选审批通过后写入 sector_quadrant_shadow.json）</div>
          ) : (
            <div style={{ fontSize: 12, lineHeight: 1.9 }}>
              <div>候选 #{shadow.candidate_id} · 写入 {shadow.applied_at} · 观察 {shadow.observe_days} 个交易日 · 状态 {shadow.status}</div>
              <div>影子：rps≥{num((shadow.shadow || {}).rps_strong, 1)} · crowd≥{num((shadow.shadow || {}).crowd_hot, 1)} · breadth≥{num((shadow.shadow || {}).breadth_line, 2)} · 成组≥{(shadow.shadow || {}).min_members ?? 5}</div>
              <div>生效：rps≥{num((shadow.effective || {}).rps_strong, 1)} · crowd≥{num((shadow.effective || {}).crowd_hot, 1)} · breadth≥{num((shadow.effective || {}).breadth_line, 2)} · 成组≥{(shadow.effective || {}).min_members ?? 5}</div>
              {shadow.note && <div style={{ color: 'var(--app-faint)' }}>{shadow.note}</div>}
            </div>
          )}
        </Card>

        <div style={{ marginTop: 8 }}>
          <Button size="small" variant="outline" onClick={loadSectorQuadrant}>刷新</Button>
        </div>
      </div>
    )
  }

  // ===== 兜底渲染错误 =====
  if (renderError) {
    return (
      <div className="page">
        <div style={{ background: '#fef2f2', color: 'var(--app-up)', border: '1px solid #fecaca', borderRadius: 6, padding: '8px 12px', marginBottom: 8, fontSize: 12 }}>
          页面渲染出错（不影响其他标签页）：<code>{renderError}</code>
          <Button style={{ marginLeft: 8 }} size="small" onClick={() => setRenderError('')}>关闭</Button>
        </div>
      </div>
    )
  }

  return (
    <div className="page">
      {/* 页面头部：标题 + 状态筛选下拉 + 刷新按钮 */}
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12, flexWrap: 'wrap', gap: 8 }}>
        <h2>自动研究</h2>
        <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
          <Select
            value={statusFilter}
            onChange={(v) => { setStatusFilter(v); loadData() }}
            style={{ width: 140 }}
//
            options={[
              { label: '全部', value: '' },
              { label: '待审批', value: 'proposed' },
              { label: '已应用', value: 'applied' },
              { label: '已审批', value: 'approved' },
              { label: '已驳回', value: 'rejected' },
            ]}
          />
          <Button theme="default" variant="outline" loading={loading} onClick={loadAll}>刷新</Button>
        </div>
      </div>

      {/* 研究调度状态横幅：展示排队原因/回测队列深度/系统资源（红=拦截、蓝=排队、绿=空闲） */}
      {schedStatus && (
        <div style={{
          background: (schedStatus.reason || '').includes('拦截') || (schedStatus.reason || '').includes('禁用') ? '#fef2f2'
            : schedStatus.busy ? '#eff6ff' : '#f0fdf4',
          color: (schedStatus.reason || '').includes('拦截') || (schedStatus.reason || '').includes('禁用') ? 'var(--app-up)'
            : schedStatus.busy ? 'var(--td-brand-color)' : '#15803d',
          border: '1px solid',
          borderColor: (schedStatus.reason || '').includes('拦截') || (schedStatus.reason || '').includes('禁用') ? '#fecaca'
            : schedStatus.busy ? '#bfdbfe' : '#bbf7d0',
          borderRadius: 6, padding: '8px 12px', marginBottom: 12, fontSize: 13
        }}>
          <b>研究调度状态</b>：{schedStatus.reason}
          {/* 回测队列深度提示 */}
          {(backtestJobs || []).filter((j) => j.status === 'queued' || j.status === 'running').length > 0 && (
            <span style={{ color: 'var(--td-brand-color)', marginLeft: 8 }}>
              （回测队列：{(backtestJobs || []).filter((j) => j.status === 'queued' || j.status === 'running').length} 个任务排队/执行中）
            </span>
          )}
          {/* 系统资源详情：交易时段/内存/闸门/槽位 */}
          <span style={{ color: 'var(--app-muted)', marginLeft: 8 }}>
            （北京时间 {schedStatus.beijing_now} · 交易时段={schedStatus.in_trading_window ? '是' : '否'} · 内存可用 {schedStatus.mem_avail_mb}MB · 闸门={schedStatus.mem_gate_open ? '开' : '关'} · 槽位={schedStatus.busy ? '占用' : '空闲'}）
          </span>
          {/* §REPLAY-INPUTS 档 3b：夜间链有没有在等个股资金流采集，必须在这一行看得见。
              只留在 researchd 日志里的形态是"今晚零产出，第二天没人知道是闸拦的还是队列坏了"。
              键缺席（旧 researchd 未升级）时整行不渲染——不拿 undefined 冒充"关"。 */}
          {('moneyflow_gate_on' in schedStatus) && (
            <div data-testid="moneyflow-gate" style={{ color: 'var(--app-muted)', marginTop: 4 }}>
              资金流采集闸={schedStatus.moneyflow_gate_on ? '开' : '关'}
              {' · '}今日采集标记
              ={schedStatus.moneyflow_marker_day ? `${schedStatus.moneyflow_marker_day}（${schedStatus.moneyflow_marker_status || '无状态'}）` : '无（未跑或读不到）'}
            </div>
          )}
        </div>
      )}

      {/* 主标签页导航：待审批候选/战法库/回测/设置 */}
      <Tabs value={activeTab} onChange={(v) => setActiveTab(v)}>
        <Tabs.TabPanel value="candidates" label="待审批候选">
          <div style={{ marginTop: 12 }}>
              {/* 候选子标签切换：形态候选/参数寻优结果 */}
              <div style={{ marginBottom: 8, display: 'flex', gap: 8 }}>
              <Button variant={candSubTab === 'patterns' ? 'base' : 'outline'} size="small" onClick={() => setCandSubTab('patterns')}>形态候选</Button>
              <Button variant={candSubTab === 'optimize' ? 'base' : 'outline'} size="small" onClick={() => { setCandSubTab('optimize'); loadOptimizations() }}>优化结果</Button>
            </div>

            {candSubTab === 'patterns' && (
              <div>
                {progressError && (
                  <div style={{ marginBottom: 12, padding: '8px 12px', borderRadius: 6, background: 'var(--app-warn-bg, #fff7e6)', border: '1px solid var(--app-warn-border, #ffd591)', color: 'var(--td-warning-color)', fontSize: 12, display: 'flex', alignItems: 'center', gap: 10 }}>
                    <span>⚠ 研究进度读取失败：{progressError.slice(0, 160)}</span>
                    <Button size="small" variant="outline" theme="warning" onClick={() => loadProgress()}>重试</Button>
                  </div>
                )}
                {/* 研究处理进度卡片：数据准备度/日线行数/财务行数/候选统计 */}
                {progress && (
                  <Card style={{ marginBottom: 12 }} title={<span>研究处理进度 {progress.db_attached && <Tag theme="success" size="small">数据源: {progress.db_attached}</Tag>}</span>}>
                    {/* 进度指标网格：数据准备度/日线行数/财务行数/候选统计 */}
                    <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill,minmax(200px,1fr))', gap: 12 }}>
                      <div>
                        <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>数据准备度（近一年有行情 / 全市场）</div>
                        <div style={{ height: 8, background: 'var(--app-divider)', borderRadius: 4, overflow: 'hidden', marginTop: 4 }}>
                          <div style={{ width: pct(progress.ready_pct) + '%', height: '100%', background: 'linear-gradient(90deg,#4caf50,#64b5f6)' }} />
                        </div>
                        <div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 4 }}>{progress.ready_stocks} / {progress.stocks} 只（{pct(progress.ready_pct)}%）</div>
                      </div>
                      <div><div style={{ fontSize: 12, color: 'var(--app-muted)' }}>日线数据</div><div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 4 }}>{fmtRows(progress.daily_rows)} 行</div></div>
                      <div><div style={{ fontSize: 12, color: 'var(--app-muted)' }}>财务指标</div><div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 4 }}>{fmtRows(progress.fin_rows)} 行</div></div>
                        {/* 候选统计：总数/已应用/待审批 */}
                        <div>
                          <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>研究候选</div>
                        <div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 4 }}>
                          <Tag style={{ margin: '0 2px' }}>{progress.candidates} 条</Tag>
                          {progress.applied && <Tag theme="success" size="small" style={{ margin: '0 2px' }}>已应用 {progress.applied}</Tag>}
                          {progress.proposed && <Tag theme="warning" size="small" style={{ margin: '0 2px' }}>待审批 {progress.proposed}</Tag>}
                        </div>
                      </div>
                    </div>
                  </Card>
                )}

                {noDB && <Card>研究库未接入（需后端开启 B5 研究闭环）</Card>}
                {!noDB && candidates.length === 0 && <Card>暂无候选，先在命令行跑 research optimize 产出</Card>}
                {candidates.map(renderCandidate)}
              </div>
            )}

            {candSubTab === 'optimize' && (
              <Card>
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', flexWrap: 'wrap', gap: 8 }}>
                    <div style={{ fontWeight: 600 }}>参数寻优中心<span style={{ fontSize: 12, color: 'var(--app-muted)' }}>（每战法独立寻优池：止盈×止损×持仓×门槛 步进网格，批内选优+批间 PK）</span></div>
                  <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
                    <Select value={optObjective} onChange={(v) => setOptObjective(v)} style={{ width: 150 }} options={[
                      { label: '目标：盈亏比', value: 'profitFactor' },
                      { label: '目标：胜率', value: 'winRate' },
                      { label: '目标：平均盈利', value: 'avgWin' },
                      { label: '目标：期望收益', value: 'expectancy' },
                    ]} />
                    <Button theme="warning" loading={optLaunching} onClick={startOptimize}>{optLaunching ? '已入队…' : '⚙ 发起全库寻优'}</Button>
                    <Button theme="default" variant="outline" onClick={loadOptimizations}>刷新</Button>
                  </div>
                </div>

                {optStrategies.length > 0 && (
                  <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', margin: '8px 0' }}>
                    {optStrategies.map((s) => (
                      <Button key={s.key} variant={optSelected === s.key ? 'base' : 'outline'} size="small" onClick={() => setOptSelected(s.key)}>
                        {s.label}
                        {s.samples !== null && (
                          <span style={{ color: 'var(--app-faint)', marginLeft: 4, fontSize: 11 }}>样本{s.samples}</span>
                        )}
                        {/* §P3-FE P1 同族反向点：期望收益（bestExp，单位已是百分数）正值应显涨红 */}
                        <span style={{ color: signColor(s.bestExp ?? 0) }}>
                          {s.bestExp !== null ? ((s.bestExp >= 0 ? '+' : '') + fmtNum(s.bestExp, 2) + '%') : ''}
                        </span>
                      </Button>
                    ))}
                  </div>
                )}

                {loadingOpts && <div style={{ padding: 20, textAlign: 'center', color: 'var(--app-muted)' }}>加载中...</div>}
                {!loadingOpts && !optCur && <Card>暂无寻优结果——点右上「发起全库寻优」，任务进研究队列，完成后排名自动落库到这里。</Card>}

                {!loadingOpts && optCur && (
                  <div style={{ marginTop: 8 }}>
                    {/* 当前选中战法的寻优结果卡片：参数/指标/操作按钮 */}
                    <Card title={<span style={{ fontWeight: 600 }}>{optCur.strategy} {!optCur.strategy_kind && <Tag theme="default">内置</Tag>} {optCur.status === 'approved' && <Tag theme="success">已应用</Tag>} {optCur.status === 'rejected' && <Tag theme="default">已淘汰</Tag>}</span>}>
                      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginBottom: 8 }}>
                        {optCur.status === 'pending' && (
                          <>
                            {optCur.strategy_kind
                              ? <Button size="small" theme="primary" onClick={() => approveOpt(optCur)}>加入战法库</Button>
                              : <Button size="small" theme="primary" onClick={() => approveOpt(optCur)} title="写入该战法的止盈线/止损线/持仓天（config 热生效），门槛同步下发对应资金池纪律">应用参数</Button>}
                            <Button size="small" theme="danger" onClick={() => rejectOpt(optCur)}>淘汰</Button>
                          </>
                        )}
                        <Button size="small" variant="outline" style={{ marginLeft: 'auto' }} onClick={toggleDrawer}>⚙ 参数池 / 池纪律</Button>
                      </div>
                      {optCur.params ? (
                      // 寻优结果指标网格：止盈/止损/持仓/门槛/胜率/盈亏比/期望/样本/实盘复核
                      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill,minmax(120px,1fr))', gap: 8 }}>
                        <div><label>止盈线</label><b>{fmtNum((optCur.params || {}).take_profit_pct)}%</b></div>
                        <div><label>止损线</label><b>{fmtNum((optCur.params || {}).stop_loss_pct)}%</b></div>
                        <div><label>持仓天数</label><b>{fmtNum((optCur.params || {}).hold_days)}天</b></div>
                        <div><label>门槛分数</label><b>{(optCur.params || {}).min_score ? fmtNum(optCur.params.min_score) : '—'}</b></div>
                        <div><label>胜率</label><b>{fmtNum(optCur.win_rate, 1)}%</b></div>
                        <div><label>盈亏比</label><b>{fmtNum(optCur.profit_factor, 2)}</b></div>
                        {/* §P3-FE P1 同族反向点：期望收益正值显涨红；正数补 '+' 号与上方策略按钮读数同形 */}
                        <div><label>期望收益</label><b style={{ color: signColor(optCur.expectancy) }}>{optCur.expectancy >= 0 ? '+' : ''}{fmtNum(optCur.expectancy, 2)}%</b></div>
                        <div><label>触发样本</label><b>{(optCur.trigger_count !== undefined && optCur.trigger_count !== null) ? optCur.trigger_count : '—'}</b></div>
                        <div><label>实盘复核</label><b>{optCur.win_rate !== undefined ? fmtNum(optCur.win_rate, 1) + '% / ' + fmtNum(optCur.profit_factor, 2) + ' / ' + fmtNum(optCur.expectancy, 2) + '%' : '—'}</b></div>
                        {/* 模拟盘实测结果（若已启用自动撮合则显示） */}
                        {optCur.pool_stats && <div><label>模拟盘实测</label><b>{fmtNum(optCur.pool_stats.win_rate_pct, 1)}% / {optCur.pool_stats.expectancy >= 0 ? '+' : ''}{fmtNum(optCur.pool_stats.expectancy, 2)}% / {optCur.pool_stats.filled_buys}笔</b></div>}
                      </div>
                      ) : (
                        <div style={{ color: 'var(--app-up)', padding: '4px 0' }}>窗口内未触发买入信号（无有效组合），该战法本轮无可优化参数。</div>
                                             )}
                    </Card>

                    {/* §回测自动增强 A.4：成本口径审计（滑点来源可追溯，不依赖 Pareto 开关） */}
                    {optCurCalib && (
                      <div style={{ marginTop: 6, fontSize: 11, color: 'var(--app-muted)' }}>
                        成本口径：滑点基准 <b>{fmtNum(optCurCalib.base_bps, 1)}bp</b>
                        {optCurCalib.buy_extra_bps ? <>（买 +{fmtNum(optCurCalib.buy_extra_bps, 1)}bp）</> : null}
                        {' '}来源 {optCurCalib.source === 'paper_median' ? '模拟盘实测中位数' : '配置默认'}
                        {optCurCalib.n_buy !== undefined ? `（实测买${fmtNum(optCurCalib.buy_bps, 1)}bp / 卖${fmtNum(optCurCalib.sell_bps, 1)}bp，样本 ${optCurCalib.n_buy}/${optCurCalib.n_sell}）` : ''}
                      </div>
                    )}

                    {/* 寻优结果摘要：最优参数/胜率/盈亏比/期望收益/触发样本/实盘复核/模拟盘实测 */}
                    <div style={{ marginTop: 10, fontWeight: 600, fontSize: 14 }}>止盈×止损 热力网格<span style={{ fontSize: 11, color: 'var(--app-muted)' }}>（格值 %：该格跨持仓/门槛最优期望；点击格高亮）</span></div>
                    {optCurHeat.tps.length ? (
                      <Table data={heatData} columns={heatColumns} rowKey="tp" size="small" pagination={false} />
                    ) : <Card style={{ padding: 8 }}>本行无网格数据（旧任务产物，重新寻优后生成）。</Card>}

                    {/* §回测自动增强 D：Pareto 前沿（旧任务产物无 pareto 键→不渲染，champion 降级为现有展示） */}
                    {optCurPareto && (
                      <div style={{ marginTop: 10 }}>
                        <div style={{ fontWeight: 600, fontSize: 14 }}>
                          Pareto 前沿
                          <span style={{ fontSize: 11, color: 'var(--app-muted)' }}>（胜率×盈亏比×夏普×卡玛四维非支配解集 · {optCurPareto.front?.length || 0}/{optCurPareto.total ?? '—'} 候选）</span>
                        </div>
                        <ParetoChart
                          front={optCurPareto.front || []}
                          champion={optCur}
                          recommended={optCurPareto.recommended}
                          gates={optCurPareto.gates}
                          onPick={(p) => setParetoPick(p)}
                        />
                        {/* 推荐解操作条：与冠军不一致时提供「应用推荐解」（approve 携带参数覆盖） */}
                        {optCurPareto.recommended && optCur.status === 'pending' && (
                          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', marginTop: 6, fontSize: 12 }}>
                            <Tag theme="danger" variant="light">推荐解</Tag>
                            <span>止盈 {fmtNum(optCurPareto.recommended.params?.take_profit_pct)}% · 止损 {fmtNum(optCurPareto.recommended.params?.stop_loss_pct)}% · 持仓 {fmtNum(optCurPareto.recommended.params?.hold_days)}天 · 门槛 {fmtNum(optCurPareto.recommended.params?.min_score)} → 胜率 {fmtNum(optCurPareto.recommended.win_rate, 1)}% / 盈亏比 {fmtNum(optCurPareto.recommended.profit_factor)} / 夏普 {fmtNum(optCurPareto.recommended.sharpe)}</span>
                            <Button size="small" theme="danger" variant="outline"
                              onClick={() => approveOpt(optCur, optCurPareto.recommended.params)}>应用推荐解</Button>
                          </div>
                        )}
                        {paretoPick && (
                          <div style={{ marginTop: 6, fontSize: 12, background: 'var(--app-surface-2)', border: '1px solid #eee', borderRadius: 4, padding: '4px 8px' }}>
                            <b>选中解</b>：止盈 {fmtNum(paretoPick.params?.take_profit_pct)}% · 止损 {fmtNum(paretoPick.params?.stop_loss_pct)}% ·
                            持仓 {fmtNum(paretoPick.params?.hold_days)}天 · 门槛 {fmtNum(paretoPick.params?.min_score)} · 期望 {fmtNum(paretoPick.expectancy, 2)}% ·
                            样本 {paretoPick.trigger_count ?? '—'} · 夏普 {fmtNum(paretoPick.sharpe)} · 卡玛 {fmtNum(paretoPick.calmar)}
                            <Button size="small" variant="text" style={{ marginLeft: 8 }} onClick={() => setParetoPick(null)}>收起</Button>
                          </div>
                        )}
                      </div>
                    )}

                    {optCurBatches.length > 0 && (
                      <details style={{ marginTop: 8 }}>
                        <summary style={{ cursor: 'pointer', fontSize: 12, color: 'var(--app-muted)' }}>批次冠军明细（{optCurBatches.length} 批淘汰赛过程）</summary>
                        {/* 批次冠军表：每批的止盈/止损/持仓/门槛/目标值 */}
                        <Table
                          size="small"
                          pagination={false}
                          rowKey="batch"
                          data={optCurBatches.map((b) => ({ ...b }))}
                          columns={[
                            { colKey: 'batch', title: '批', cell: ({ row }) => '#' + row.batch },

                            { colKey: 'tp', title: '止盈%', cell: ({ row }) => fmtNum(row.tp) },

                            { colKey: 'sl', title: '止损%', cell: ({ row }) => fmtNum(row.sl) },

                            { colKey: 'hold_days', title: '持仓天', cell: ({ row }) => fmtNum(row.hold_days) },

                            { colKey: 'min_score', title: '门槛', cell: ({ row }) => fmtNum(row.min_score) },

                            { colKey: 'objective', title: '目标值', cell: ({ row }) => fmtNum(row.objective, 3) },
                          ]}
                        />
                      </details>
                    )}
                  </div>
                )}
              </Card>
            )}
          </div>
        </Tabs.TabPanel>

        {/* 战法库标签页：已应用因子/形态战法列表与操作 */}
        <Tabs.TabPanel value="library" label="战法库">
          <div style={{ marginTop: 12 }}>
            {/* 战法库顶部操作栏：参数寻优入口 + 刷新按钮 */}
            <Card title="战法库（已应用因子战法）" style={{ marginBottom: 12 }}>
              <div style={{ display: 'flex', gap: 8 }}>
                <Button theme="warning" size="small" onClick={() => { setActiveTab('candidates'); setCandSubTab('optimize'); loadOptimizations() }}>⚙ 参数寻优</Button>
                <Button theme="default" variant="outline" size="small" loading={loadingLibrary} onClick={loadLibrary}>刷新</Button>
              </div>
            </Card>

            {/* 内置形态战法快捷卡片：双响炮/龙头/龙回头/N形，点击可展开详情 */}
            <div style={{ display: 'flex', gap: 10, flexWrap: 'wrap', margin: '8px 0' }}>
              {builtinPatterns.map((b) => (
                <Card key={'card-' + b.id} style={{ flex: '1 1 140px', borderColor: expandedStrategy === 'bt:' + b.id ? '#4c8dff' : undefined }}>
                  <div onClick={() => selectStrategy('bt:' + b.id)} style={{ cursor: 'pointer' }}>
                  <div style={{ fontWeight: 700, fontSize: 13 }}>{b.name}</div>
                  <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>{summarizeJob(latestLibJob(b.id, -1))}</div>
                  </div>
                </Card>
              ))}
            </div>

            {/* 内置形态战法详情列表：每个战法一张卡片，展示最新回测状态与操作 */}
            <div style={{ fontWeight: 600, margin: '8px 0', fontSize: 14 }}>内置形态战法（{builtinPatterns.length}）</div>
            {builtinPatterns.map((b) => {
              const expanded = expandedStrategy === 'bt:' + b.id
              // 常量 expanded：局部定义
              const job = latestLibJob(b.id, -1)
              // 常量 job：局部定义
              return (
                <Card key={'bt-' + b.id} ref={setStrategyRef('bt:' + b.id)} style={{ marginBottom: 10 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 8 }}>
                    <b style={{ fontSize: 13, fontWeight: 600 }}>{b.name}</b>
                    <Tag>内置</Tag>
                    <Tag theme="success">实盘常驻</Tag>
                    <span style={{ fontSize: 11, color: 'var(--app-text-2)', marginLeft: 'auto' }}>最新: {summarizeJob(job)}</span>
                  </div>
                  <div style={{ display: 'flex', gap: 8, marginTop: 6, flexWrap: 'wrap' }}>
                    <Button size="small" theme="warning" onClick={() => doLibraryBacktest(b)}>回测此战法</Button>
                    <Button size="small" variant="outline" onClick={() => selectStrategy('bt:' + b.id)}>{expanded ? '收起详情' : '详情'}</Button>
                  </div>
                  {expanded && (
                    <div style={{ marginTop: 8 }}>
                      {/* 内置战法回测状态：未回测/运行中/结果/失败 */}
                      {!job && <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>尚未回测——点「回测此战法」发起历史日K回放（结果进「回测」tab）</div>}
                      {job && job.status === 'running' && <div>回测中 {jobPct(job)}</div>}
                      {job && job.result_text && <pre style={{ fontSize: 12, color: 'var(--app-faint)', whiteSpace: 'pre-wrap' }}>{job.result_text}</pre>}
                      {job && job.status === 'error' && <div style={{ color: 'var(--app-up)' }}>上次回测失败：{job.error}</div>}
                    </div>
                  )}
                </Card>
              )
            })}

            {ruleGroups.length === 0 && <Card>暂无已应用因子/形态战法。审批通过的候选会自动加入战法库并注入实盘。</Card>}
            {ruleGroups.map(renderLibraryGroup)}
          </div>
        </Tabs.TabPanel>

        <Tabs.TabPanel value="backtests" label="回测">
          <div style={{ marginTop: 12 }}>
            {/* 发起全量回测表单：起止日期/选股数/最小样本/候选选择 */}
            <Card title="发起 / 重跑全量回测" style={{ marginBottom: 12 }}>
              <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
                <Input value={btStart} onChange={(v) => setBtStart(v)} placeholder="开始 20230801" style={{ width: 130 }} />
                <Input value={btEnd} onChange={(v) => setBtEnd(v)} placeholder="结束(留空=今天)" style={{ width: 150 }} />
                <Input value={btTopK} onChange={(v) => setBtTopK(v)} placeholder="选股数" style={{ width: 90 }} />
                <Input value={btMinStocks} onChange={(v) => setBtMinStocks(v)} placeholder="最小样本" style={{ width: 100 }} />
              </div>
              {/* 候选选择与发起回测按钮 */}
              <div style={{ display: 'flex', gap: 8, marginTop: 8, alignItems: 'center', flexWrap: 'wrap' }}>
                <Select value={btPickId} onChange={(v) => setBtPickId(v)} disabled={btLoading} style={{ width: 260 }} options={[
                  { label: '选择待审批因子候选', value: 0, disabled: true },
                  ...btCandidates.map((c) => ({ label: `#${c.id} ${c.kind === 'pattern' ? '形态战法' : '因子战法'}（${c.kind === 'pattern' ? ('触发 ' + (c.triggers ?? '规则')) : ('IC ' + fmt(c.ic_mean) + '，IR ' + fmt(c.ir))}）`, value: c.id })),
                ]} />
                <Button theme="warning" disabled={btPickId === 0} onClick={() => doBacktestById(btPickId)}>发起全量回测</Button>
                <Button theme="primary" variant="outline" onClick={doLibraryBacktestAll}>全量重测所有战法</Button>
                <Button theme="default" variant="outline" loading={btLoading} onClick={loadBacktests}>刷新列表</Button>
              </div>
              <div style={{ marginTop: 8, fontSize: 12, color: 'var(--app-muted)' }}>
                任务统一走研究队列：手动回测为高优先级，夜间自动研究为低优先级；高优先级到来会自动让路（被抢占任务断点续跑）。所有任务仅在盘后窗口执行。
              </div>
            </Card>

            {/* §ENH-4 事件因子检验卡：news_score@stock/@sector 的 IC/IR/单调性结论（research event-layers 产出） */}
            <Card title="事件因子检验（新闻冲击分）" style={{ marginTop: 12 }}>
              {eventFactor === null && <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>加载中…</span>}
              {Array.isArray(eventFactor) && eventFactor.length > 0 && (
                <PagedTable
                  data={eventFactor}
                  rowKey={(r) => r.id + ':' + r.horizon}
                  size="small"
                  pagination={{ pageSize: 8, total: eventFactor.length }}
                  columns={[
                    { colKey: 'id', title: '因子', cell: ({ row }) => `${row.name}（${row.id}）` },
                    { colKey: 'horizon', title: '前瞻天数', width: 90 },
                    { colKey: 'ic_mean', title: 'IC均值', cell: ({ row }) => <span style={{ color: signColor(row.ic_mean) }}>{fmt(row.ic_mean)}</span> },
                    { colKey: 'ir', title: 'IR', cell: ({ row }) => <span style={{ color: signColor(row.ir) }}>{fmt(row.ir)}</span> },
                    { colKey: 'days', title: '有效日', cell: ({ row }) => (Array.isArray(row.ic) ? row.ic.length : 0), width: 80 },
                    { colKey: 'mono', title: '分层单调', cell: ({ row }) => (row.monotonic ? (row.monotonic_dir > 0 ? '是（递增）' : '是（递减）') : '否') },
                  ]}
                />
              )}
              {(eventFactor && !Array.isArray(eventFactor)) || (Array.isArray(eventFactor) && eventFactor.length === 0) ? (
                <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
                  尚未生成报告：需在服务器上执行 <code>research event-layers</code>（依赖每日新闻事件换日归档，批 B 起自动积累）。
                </div>
              ) : null}
            </Card>

            <Card title="指标说明">
              <Button size="small" variant="text" theme="primary" onClick={() => setShowMetricHelp(!showMetricHelp)}>{showMetricHelp ? '收起指标说明' : '📖 这些指标是什么意思？（点开看解释）'}</Button>
              {showMetricHelp && (
                <div style={{ fontSize: 12, color: 'var(--app-faint)', marginTop: 8, lineHeight: 1.8 }}>
                  <div><b>触发信号数</b>：历史区间里该战法一共发出过多少次买入机会。太少(&lt;50)说明统计意义弱。</div>
                  <div><b>胜率</b>：赚钱笔数占比。短线战法 40%~50% 就不错——靠盈亏比赚钱。</div>
                  <div><b>盈亏比</b>：平均每笔赚的 ÷ 平均每笔亏的。&gt;1 才有意义，&gt;1.2 算优秀。</div>
                  <div><b>平均持仓天数</b>：资金占用效率。</div>
                  <div><b>回测超额</b>：相对基准(指数)的超额收益（B4 全链路口径），&gt;0 跑赢大盘。</div>
                </div>
              )}
            </Card>

            {backtestJobs.length === 0 && <Card style={{ marginTop: 12 }}>暂无回测任务。选择上方候选发起全量回测，或等待夜间调度器产出。</Card>}
            {backtestJobs.length > 0 && (
              <Card style={{ marginTop: 12 }} title="回测任务">
                {/* §FIX-20260902 补 total=长度：不传 total 时 tdesign 分页错显「共 0 条」且无法翻页 */}
                <PagedTable data={backtestJobs} columns={btColumns} rowKey={(r) => (r.kind || 'candidate') + ':' + r.candidate_id} size="small" pagination={{ pageSize: 10, showJumper: true, total: backtestJobs.length }} />
              </Card>
            )}
          </div>
        </Tabs.TabPanel>

        <Tabs.TabPanel value="sizingevo" label="仓位进化">
          {renderSizingEvo()}
        </Tabs.TabPanel>

        <Tabs.TabPanel value="sectorquad" label="板块轮动">
          {renderSectorQuadrant()}
        </Tabs.TabPanel>

        <Tabs.TabPanel value="settings" label="设置">
          <div style={{ marginTop: 12 }}>
            {/* 研究调度设置：全量回测全局开关 */}
            <Card title="研究调度设置">
              <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                <div style={{ flex: 1 }}>
                  <div style={{ fontSize: 13, fontWeight: 600 }}>全量回测全局开关</div>
                  <div style={{ fontSize: 12, color: 'var(--app-muted)', marginTop: 4, lineHeight: 1.5 }}>开启后，夜间自动研究在发现因子候选后会追加一次 B4 全链路回测（回填回测超额）；关闭则只做发现、不做回测，省时省 CPU。</div>
                </div>
                <ToggleSw checked={backtestEnabled} onChange={(v) => { setBacktestEnabled(v); saveBacktestToggle(v) }} />
                <Tag theme={backtestEnabled ? 'success' : 'default'}>{backtestEnabled ? '已开启' : '已关闭'}</Tag>
              </div>
            </Card>

            {/* §PRECALC（2026-11-11 owner 需求）：同花顺 API key 前台配置——研究库主源
                （ths_daily）与预计算兜底的取数凭据。只回显是否已配置+尾4位；保存后
                researchd 30s 内热生效（夜间链 hithink_sync 步自动注入）。
                §HITHINK-UI-20261112：原实现把这张卡嵌套在「研究调度设置」Card 内部
                （</Card></Card> 双层闭合），嵌套卡渲染被吞 → owner 前端找不到设置入口。
                拆为同级卡片，入口恒可见。 */}
            <Card title="研究数据源（同花顺）" style={{ marginTop: 12 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap' }}>
                <div style={{ flex: 1, minWidth: 260 }}>
                  <div style={{ fontSize: 13, fontWeight: 600 }}>HITHINK_FINANCE_API_KEY</div>
                  <div style={{ fontSize: 12, color: 'var(--app-muted)', marginTop: 4, lineHeight: 1.5 }}>
                    同花顺（新）API key：夜间 hithink_sync 步（ths_daily 主源日线）与数据源路由取数凭据。
                    保存后 30s 内热生效；留空保存=清除。当前：{hithinkKeyState}
                  </div>
                </div>
                <Input style={{ width: 320 }} value={hithinkKeyInput} placeholder="粘贴同花顺 API key"
                  onChange={(v) => setHithinkKeyInput(String(v ?? ''))} />
                <Button theme="primary" onClick={saveHithinkKey}>保存</Button>
              </div>
            </Card>

            {/* §回测自动增强 D：回测可信度增强配置（滑点校准/流动性门控/Pareto 前沿） */}
            <BacktestConfigPanel />
          </div>
        </Tabs.TabPanel>
      </Tabs>

      {/* 寻优参数池 / 池纪律 设置弹窗 */}
      <Dialog visible={optDrawerOpen} onClose={() => setOptDrawerOpen(false)} header="参数池 / 池纪律" onConfirm={undefined}>
        {/* 参数池四维步进搜索空间配置：止盈/止损/持仓天数/门槛的起止与步长 */}
        <div style={{ fontWeight: 600, margin: '8px 0', fontSize: 14 }}>该战法寻优参数池（步进搜索空间，保存后下次寻优生效）</div>
        <div style={{ display: 'grid', gridTemplateColumns: 'repeat(3,1fr)', gap: 8 }}>
          <label>止盈起<input type="number" step="1" value={cfgSweep.tp_from ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, tp_from: +e.target.value }))} /></label>
          <label>止盈终<input type="number" step="1" value={cfgSweep.tp_to ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, tp_to: +e.target.value }))} /></label>
          <label>步长<input type="number" step="1" min="0.5" value={cfgSweep.tp_step ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, tp_step: +e.target.value }))} /></label>
          <label>止损起<input type="number" step="1" value={cfgSweep.sl_from ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, sl_from: +e.target.value }))} /></label>
          <label>止损终<input type="number" step="1" value={cfgSweep.sl_to ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, sl_to: +e.target.value }))} /></label>
          <label>步长<input type="number" step="1" min="0.5" value={cfgSweep.sl_step ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, sl_step: +e.target.value }))} /></label>
          {/* 持仓天数步进配置 */}
          <label>持仓起(天)<input type="number" step="1" value={cfgSweep.hold_from ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, hold_from: +e.target.value }))} /></label>
          <label>持仓终(天)<input type="number" step="1" value={cfgSweep.hold_to ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, hold_to: +e.target.value }))} /></label>
          <label>步长(天)<input type="number" step="1" min="1" value={cfgSweep.hold_step ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, hold_step: +e.target.value }))} /></label>
          <label>门槛起<input type="number" step="5" value={cfgSweep.score_from ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, score_from: +e.target.value }))} /></label>
          <label>门槛终<input type="number" step="5" value={cfgSweep.score_to ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, score_to: +e.target.value }))} /></label>
          <label>步长<input type="number" step="1" min="1" value={cfgSweep.score_step ?? 0} onChange={(e) => setCfgSweep((c) => ({ ...c, score_step: +e.target.value }))} /></label>
        </div>
        <div style={{ fontSize: 12, margin: '6px 0' }}>
          预估组合数 <b>{sweepComboEstimate.toLocaleString()}</b>（引擎按 ≤5000 组合/批 分批全量模拟后批冠军 PK）
          {sweepComboEstimate > 100000 && <span style={{ color: 'var(--app-up)' }}>超上限 100000，请放宽步长</span>}
        </div>
        <Button theme="primary" onClick={saveSweepPool}>保存参数池</Button>

        <div style={{ marginTop: 14, fontWeight: 600, fontSize: 14 }}>对应资金池买入纪律（模拟盘实时生效）</div>
        <div style={{ display: 'grid', gridTemplateColumns: 'repeat(4,1fr)', gap: 8 }}>
          <label>日限买<input type="number" min="0" step="1" value={cfgRule.max_daily_buys ?? 0} onChange={(e) => setCfgRule((c) => ({ ...c, max_daily_buys: +e.target.value }))} /></label>
          <label>冷却(分)<input type="number" min="0" step="5" value={cfgRule.cooldown_minutes ?? 0} onChange={(e) => setCfgRule((c) => ({ ...c, cooldown_minutes: +e.target.value }))} /></label>
          <label>最低分<input type="number" min="0" max="100" step="1" value={cfgRule.min_score ?? 0} onChange={(e) => setCfgRule((c) => ({ ...c, min_score: +e.target.value }))} /></label>
          <label>日预算%<input type="number" min="0" max="100" step="5" value={cfgRule.budget_pct_per_day ?? 0} onChange={(e) => setCfgRule((c) => ({ ...c, budget_pct_per_day: +e.target.value }))} /></label>
        </div>
        <div style={{ fontSize: 11, color: 'var(--app-muted)', margin: '4px 0' }}>
          目标池：<b>{optCurPoolKey || '（未知战法不下发）'}</b>；全零=清除该池纪律。
        </div>
        <Button theme="primary" onClick={savePoolDiscipline}>保存池纪律</Button>
        <div style={{ marginTop: 12, textAlign: 'right' }}>
          <Button theme="default" onClick={() => setOptDrawerOpen(false)}>关闭</Button>
        </div>
      </Dialog>

      {/* 任务运行日志弹窗：前端直接查看 researchd 落盘的 task_<id>.log，免去 SSH 翻服务器 */}
      <Dialog visible={logOpen} onClose={closeLog} header={'任务运行日志 #' + logId} onConfirm={undefined}>
        {logLoading && <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>加载中…</div>}
        {!logLoading && !logExists && (
          <div style={{ fontSize: 13, color: 'var(--app-muted)' }}>暂无日志（任务尚未执行，或 researchd 未写入 task_logs）。</div>
        )}
        {/* 日志正文：等宽字体终端样式，运行中任务每 4 秒自动刷新 */}
        {!logLoading && logExists && (
          <pre style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-all', maxHeight: 420, overflow: 'auto', background: '#0d1117', color: '#c9d1d9', padding: 12, borderRadius: 6, fontSize: 12, lineHeight: 1.6 }}>
            {logContent || '（日志为空）'}
          </pre>
        )}
        <div style={{ fontSize: 11, color: 'var(--app-muted)', marginTop: 6 }}>运行中任务每 4 秒自动刷新；关闭弹窗停止刷新。</div>
        <div style={{ marginTop: 12, textAlign: 'right' }}>
          <Button theme="default" onClick={closeLog}>关闭</Button>
        </div>
      </Dialog>
    </div>
  )
}
