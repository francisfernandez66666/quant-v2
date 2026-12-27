// ── 自动研究候选列表筛选纯函数（§CAND-FILTER / 2026-12-27）──
// 零副作用、不依赖 TDesign，可直接在 vitest 中做矩阵断言。
// 所有筛选条件组合为 AND；B4 主数字唯一取自 ResearchPanels 导出的 b4MainValue，
// 本模块绝不重复解析 reason 文案（防止出现第二套正负口径）。
import { isAdjBasisStale } from '../pages/ResearchHelpers.jsx'

// B4 主指标符号筛选下拉选项（空串表示不过滤）。
export const B4_SIGN_OPTIONS = [
  { value: '', label: 'B4 全部' },
  { value: 'pos', label: 'B4 > 0' },
  { value: 'neg', label: 'B4 < 0' },
  { value: 'zero', label: 'B4 == 0' },
  { value: 'untested', label: 'B4 未测' },
  { value: 'na', label: '非 factor（不适用）' },
]

// 候选类型筛选下拉选项（与后端 candidate kind 枚举一致）。
export const KIND_OPTIONS = [
  { value: '', label: '全部类型' },
  { value: 'factor', label: '因子战法' },
  { value: 'pattern', label: '形态战法' },
  { value: 'weights', label: '权重' },
  { value: 'd1rule', label: 'D1 规则' },
  { value: 'depth', label: '深度' },
]

// 自动裁决状态筛选下拉选项（覆盖后端自动裁决枚举 + 人工锁 + 未裁决）。
export const AUTO_DECISION_OPTIONS = [
  { value: '', label: '全部裁决' },
  { value: 'auto_approved', label: '自动通过' },
  { value: 'auto_rejected', label: '自动驳回' },
  { value: 'skipped_zero', label: '跳过：=0' },
  { value: 'skipped_no_metric', label: '跳过：缺指标' },
  { value: 'skipped_ineligible', label: '跳过：不合格' },
  { value: 'pending', label: '未裁决（auto_decision 为空）' },
  { value: 'manual', label: '人工已裁决' },
]

// 默认筛选状态：所有维度为空/关闭，便于 reset 与测试复用。
export const EMPTY_CANDIDATE_FILTERS = {
  status: '',
  kind: '',
  b4Sign: '',
  autoDecision: '',
  qualityIssue: false,
  staleBasis: false,
  batch: '',
  keyword: '',
}

// 判断候选是否人工已裁决：与后端 decision_source/manual_decided_at 口径一致。
export function isManualDecided(c) {
  const x = c || {}
  return x.decision_source === 'manual' || !!x.manual_decided_at
}

// 判断候选是否命中质量异常（坏复权股或跳过事件非零）。
export function hasQualityIssue(c) {
  const x = c || {}
  return Number(x.b4_bad_adj_stocks) > 0 || Number(x.b4_skipped_events_bad_adj) > 0
}

// 提取当前列表里去重后的重跑批次选项（供筛选栏动态下拉）。
export function batchOptions(candidates) {
  const seen = new Set()
  const out = []
  for (const c of candidates || []) {
    const b = (c && c.rerun_batch_id) || ''
    if (b && !seen.has(b)) {
      seen.add(b)
      out.push(b)
    }
  }
  return out.sort()
}

// 按单条筛选条件判断候选是否命中（AND 语义，全部通过才为 true）。
// b4Primary 为唯一 B4 主数字实现（b4MainValue），必须由调用方传入。
export function matchesCandidateFilters(c, filters, b4Primary) {
  const item = c || {}
  const f = filters || {}
  // 状态本地过滤：空串为全部，否则精确匹配 status
  if (f.status && item.status !== f.status) return false
  // 类型精确匹配
  if (f.kind && item.kind !== f.kind) return false
  // B4 五档：非 factor 只命中 na，其余档对非 factor 恒假（避免 avg_excess=0 误当 B4==0）
  if (f.b4Sign) {
    const isFactor = item.kind === 'factor'
    if (f.b4Sign === 'na') {
      if (isFactor) return false
    } else {
      if (!isFactor) return false
      const raw = typeof b4Primary === 'function' ? b4Primary(item) : null
      const v = raw === null || raw === undefined || Number.isNaN(Number(raw)) ? null : Number(raw)
      if (f.b4Sign === 'pos' && !(v !== null && v > 0)) return false
      if (f.b4Sign === 'neg' && !(v !== null && v < 0)) return false
      if (f.b4Sign === 'zero' && !(v !== null && v === 0)) return false
      if (f.b4Sign === 'untested' && v !== null) return false
    }
  }
  // 自动裁决：manual/pending 与后端口径一致，其余按枚举精确匹配
  if (f.autoDecision) {
    const manual = isManualDecided(item)
    if (f.autoDecision === 'manual') {
      if (!manual) return false
    } else if (f.autoDecision === 'pending') {
      if (manual || item.auto_decision) return false
    } else if (item.auto_decision !== f.autoDecision) {
      return false
    }
  }
  // 可选布尔筛选：质量异常
  if (f.qualityIssue && !hasQualityIssue(item)) return false
  // 可选布尔筛选：复权口径基线已失效（复用 ResearchHelpers 的唯一判定）
  if (f.staleBasis && !isAdjBasisStale(item)) return false
  // 批次精确匹配
  if (f.batch && item.rerun_batch_id !== f.batch) return false
  // 关键词：大小写不敏感子串，覆盖 id/reason/factors/细因/批次
  const kw = typeof f.keyword === 'string' ? f.keyword.trim().toLowerCase() : ''
  if (kw) {
    const idStr = String(item.id === undefined || item.id === null ? '' : item.id)
    const hay = [
      idStr,
      '#' + idStr,
      item.reason || '',
      item.factors || '',
      item.auto_decision_reason || '',
      item.rerun_batch_id || '',
    ].join(' ').toLowerCase()
    if (!hay.includes(kw)) return false
  }
  return true
}

// 主筛选入口：返回命中过滤后的候选数组（不修改入参）。
export function filterCandidates(candidates, filters, b4Primary) {
  const list = Array.isArray(candidates) ? candidates : []
  return list.filter((c) => matchesCandidateFilters(c, filters, b4Primary))
}

// 统计摘要：总条数、命中条数以及命中的类型/B4 档/自动裁决分布。
export function describeCandidateFilters(list, filters, b4Primary) {
  const all = Array.isArray(list) ? list : []
  const matched = filterCandidates(all, filters, b4Primary)
  const byKind = {}
  const byB4Sign = {}
  const byAutoDecision = {}
  for (const c of matched) {
    const kind = (c && c.kind) || 'unknown'
    byKind[kind] = (byKind[kind] || 0) + 1
    const raw = typeof b4Primary === 'function' ? b4Primary(c) : null
    const v = raw === null || raw === undefined || Number.isNaN(Number(raw)) ? null : Number(raw)
    let sign = 'untested'
    if (c && c.kind !== 'factor') sign = 'na'
    else if (v !== null) sign = v > 0 ? 'pos' : (v < 0 ? 'neg' : 'zero')
    byB4Sign[sign] = (byB4Sign[sign] || 0) + 1
    const manual = isManualDecided(c)
    const dec = manual ? 'manual' : ((c && c.auto_decision) || 'pending')
    byAutoDecision[dec] = (byAutoDecision[dec] || 0) + 1
  }
  return { total: all.length, matched: matched.length, byKind, byB4Sign, byAutoDecision }
}

// 选择裁剪：只保留仍在当前筛选命中集合中的已选 ID，防止“看不见却被批量操作”。
// selected 可为数组或 Set；visible 可为候选对象数组、ID 数组或 Set。
export function pruneSelection(selected, visible) {
  const sel = selected instanceof Set ? Array.from(selected) : (Array.isArray(selected) ? selected : [])
  const vis = new Set()
  if (visible instanceof Set) {
    for (const x of visible) vis.add(Number(x))
  } else if (Array.isArray(visible)) {
    for (const x of visible) {
      vis.add(Number(x && typeof x === 'object' ? x.id : x))
    }
  }
  const out = []
  const seen = new Set()
  for (const id of sel) {
    const n = Number(id)
    if (vis.has(n) && !seen.has(n)) {
      seen.add(n)
      out.push(n)
    }
  }
  return out
}

// 切换单条选择：命中则移除，未命中则加入，返回新数组（保持原顺序）。
export function toggleSelection(selected, id) {
  const sel = selected instanceof Set ? Array.from(selected) : (Array.isArray(selected) ? selected : [])
  const n = Number(id)
  if (sel.includes(n)) return sel.filter((x) => Number(x) !== n)
  return [...sel, n]
}

// 全选当前可见候选：返回去重后的可见 ID 数组。
export function selectAllVisible(visible) {
  const out = []
  const seen = new Set()
  for (const x of visible || []) {
    const n = Number(x && typeof x === 'object' ? x.id : x)
    if (!Number.isNaN(n) && !seen.has(n)) {
      seen.add(n)
      out.push(n)
    }
  }
  return out
}
