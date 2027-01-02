// ── 自动研究页面渲染片段（自 Research.jsx 拆出；保持 data-testid 与业务语义不变） ──
import React from 'react'
import { Button, Checkbox, Select, Tag } from 'tdesign-react'
import { queueHintText, taskTypeLabel } from '../utils/backtestJobDisplay.js'
import { CURRENT_ADJ_BASELINE, candidateEvidence, fmtExcess, signColor } from './ResearchHelpers.jsx'
import {
  AUTO_DECISION_OPTIONS, B4_SIGN_OPTIONS, KIND_OPTIONS, EMPTY_CANDIDATE_FILTERS,
  batchOptions,
} from '../utils/candidateFilters.js'

// §5.6.5 动态口径视图：优先取候选级字段，缺失时回落到候选列表响应级 adjMeta。
// 绝不用静态基线常量冒充后端返回的完整动态 tag；解析失败按 fail-closed 显示「口径未解析」。
export function adjBasisView(c, adjMeta) {
  const item = c || {}
  const meta = adjMeta || {}
  const cur = item.adj_basis_current || meta.adj_basis_current || ''
  const dv = item.adj_data_version || item.adj_basis_data_version
    || meta.adj_data_version || meta.adj_basis_data_version || ''
  const tail = (item.adj_tail_seq !== undefined && item.adj_tail_seq !== null && item.adj_tail_seq !== '')
    ? item.adj_tail_seq
    : ((meta.adj_tail_seq !== undefined && meta.adj_tail_seq !== null && meta.adj_tail_seq !== '') ? meta.adj_tail_seq : '')
  const err = item.basis_resolution_error || meta.basis_resolution_error || ''
  const stale = item.stale_adj_basis === true
  return { cur, dv, tail, err, stale, unresolved: !!err || !cur }
}

// 只读口径行：显示完整动态 tag / 数据版本 / tail_seq，并单独提示静态基线与失效状态。
export function AdjBasisLine({ candidate, adjMeta }) {
  const v = adjBasisView(candidate, adjMeta)
  return (
    <div data-testid="adj-basis-line" style={{ fontSize: 12, color: 'var(--app-muted)', margin: '4px 0', lineHeight: 1.6 }}>
      <span style={{ marginRight: 8 }}>口径：</span>
      {v.unresolved ? (
        <span style={{ color: 'var(--app-up)', fontWeight: 600 }}>
          口径未解析（fail-closed）{v.err ? '：' + v.err : ''}
        </span>
      ) : (
        <span>
          <code style={{ fontSize: 11 }}>{v.cur}</code>
          <span style={{ marginLeft: 8 }}>数据版本 {v.dv || '—'}</span>
          <span style={{ marginLeft: 8 }}>tail_seq {v.tail === '' ? '—' : v.tail}</span>
        </span>
      )}
      <span style={{ marginLeft: 8 }}>静态基线 {CURRENT_ADJ_BASELINE}</span>
      {v.stale && (
        <span style={{ marginLeft: 8, color: 'var(--app-up)' }}>基线口径已失效</span>
      )}
    </div>
  )
}

// 自动裁决细因 → 中文可读提示（含处置建议）；未知码原样返回不崩。
// 覆盖 14 项资格闸细因 + 2 项跳过细因 + 决策失败，以及非 factor 证据闸（G0-G7）细因。
export function autoDecisionReasonLabel(reason) {
  const code = String(reason || '').trim()
  if (!code) return ''
  if (code.startsWith('audit_lookup_error')) return '复权审计查询失败，检查数据服务'
  const map = {
    manual_locked: '人工已裁决锁定，不覆盖',
    adj_basis_mismatch: '口径不匹配，需重跑 B4',
    data_version_mismatch: '数据版本不匹配，需重跑 B4',
    missing_audit_run_id: '缺少复权审计批次，需重跑 B4',
    audit_run_not_formal_full_ok: '复权审计未通过 formal/full/ok，需重跑审计',
    b4_status_not_ok: 'B4 回测状态异常，需重跑 B4',
    bad_adj_stocks_nonzero: '坏复权股非零，检查数据',
    skipped_events_bad_adj_nonzero: '跳过事件含坏复权，检查数据',
    reason_bad_adj_nonzero: '命中原因含坏复权股，检查数据',
    reason_unverified_nonzero: '命中原因含未验证行，检查数据',
    batch_mismatch: '批次不匹配，需纳入本轮重跑批次',
    batch_missing: '未纳入本轮重跑批次',
    unexpected_status: '候选状态异常，不可自动裁决',
    skipped_zero: '主指标等于 0，不自动裁决',
    skipped_no_metric: '缺少核心指标，无法自动裁决',
    decision_failed: '审批副作用执行失败，已留档待重试',
    evidence_stale: '证据包过期或不属于当前候选/口径，需重跑回放',
    insufficient_triggers: '样本触发数不足，不自动裁决',
    dsr_below_threshold: 'DSR 未达门槛，不自动裁决',
    t_below_threshold: 't 值未达门槛，不自动裁决',
    wfe_below_threshold: 'WFE 未达门槛，不自动裁决',
    holdout_reused: '留出段已被复用，不自动裁决',
    p_value_bonf_failed: '多重检验校正后 p 值未过闸',
    pbo_not_acceptable: 'PBO 过拟合概率未过闸',
    monte_carlo_failed: 'Monte Carlo 检验未过闸',
    deflated_ir_failed: '通缩 IR 未过闸',
    expectancy_2x_cost_nonpositive: '2 倍成本后转负，自动驳回',
    corr_existing_too_high: '与现有策略相关性过高，不自动裁决',
    fidelity_or_pit_failed: '口径/PIT/fidelity 未过闸',
    out_of_window: '不在自动同步时段，待窗口处理',
    qmt_disabled: '账号未启用 QMT，跳过开关同步',
    grayscale_only_factor_pattern: '灰度仅支持因子/形态候选',
  }
  return map[code] || code
}

// §5.17.3 自动裁决只读徽标映射：后端 auto_decision 枚举 → 文案/主题；
// 人工已裁决（decision_source=manual 或 manual_decided_at 非空）优先显示覆盖提示。
// 非 factor：有核心指标类型（pattern/weights/d1rule）按 t/DSR 裁决展示（同时保留不适用 B4 字样），
// depth 等无核心指标类型走「不适用 B4（无核心指标）」兜底；缺 kind 的旧响应保持原旧文案。
export function autoDecisionView(c) {
  const item = c || {}
  const manual = item.decision_source === 'manual' || !!item.manual_decided_at
  const code = item.auto_decision || ''
  if (manual) return { label: '人工已裁决（覆盖自动）', theme: 'primary', code, manual }
  const kind = item.kind || ''
  const knownNonFactor = kind === 'pattern' || kind === 'weights' || kind === 'd1rule' || kind === 'depth'
  const b4Applicable = item.b4_applicable === undefined ? !knownNonFactor : item.b4_applicable === true
  if (!b4Applicable || knownNonFactor) {
    // 非 factor 分支：按 kind 区分“有核心指标（t/DSR 等）”与“无核心指标（depth）”兜底
    const hasCore = kind === 'pattern' || kind === 'weights' || kind === 'd1rule'
    if (code === 'auto_approved') {
      return { label: hasCore ? '自动通过（核心指标达标）' : '自动通过', theme: 'success', code, manual }
    }
    if (code === 'auto_rejected') {
      return { label: hasCore ? '自动驳回（核心指标未达标）' : '自动驳回', theme: 'danger', code, manual }
    }
    if (code === 'skipped_zero') {
      return { label: '未自动裁决：==0', theme: 'warning', code, manual }
    }
    if (code === 'skipped_no_metric' || code === 'skipped_ineligible') {
      return {
        label: hasCore ? '未自动裁决：按 t/DSR 裁决（不适用 B4）' : '不适用 B4（无核心指标）',
        theme: 'warning', code, manual,
      }
    }
    if (!code && hasCore) {
      return { label: '待自动裁决（按 t/DSR 核心指标）', theme: 'default', code: '', manual }
    }
    if (!code && kind === 'depth') {
      return { label: '不适用 B4（无核心指标）', theme: 'default', code: '', manual }
    }
    return { label: '', theme: 'default', code: '', manual }
  }
  if (code === 'auto_approved') return { label: '自动通过（B4 > 0）', theme: 'success', code, manual }
  if (code === 'auto_rejected') return { label: '自动驳回（B4 < 0）', theme: 'danger', code, manual }
  if (code === 'skipped_zero') return { label: '未自动裁决：==0', theme: 'warning', code, manual }
  if (code === 'skipped_no_metric' || code === 'skipped_ineligible') {
    return { label: '未自动裁决：缺指标/质量异常/旧口径', theme: 'warning', code, manual }
  }
  return { label: '', theme: 'default', code: '', manual }
}

// §TQ-MTE-CONTROL / §TQ-SPEC-CURVE（2026-12-30）：多重检验证据徽标与规格曲线分布只读视图。
// 旧证据/缺字段一律显示「未校验」或「规格不全」，绝不画 0；审批展示强制中位/IQR 而非单一冠军。
const _numOrNull = (v) => (v === null || v === undefined || v === '' || !Number.isFinite(Number(v))) ? null : Number(v)
const _parseMaybeJSON = (v) => {
  let obj = v
  if (typeof obj === 'string' && obj) {
    try { obj = JSON.parse(obj) } catch (_) { obj = null }
  }
  return obj && typeof obj === 'object' ? obj : null
}

export function mteEvidenceView(raw) {
  const e = _parseMaybeJSON(raw) || {}
  const nEff = _numOrNull(e.n_eff ?? e.NEff)
  const highWater = _numOrNull(e.high_water_bar ?? e.HighWaterBar)
  const sealedEvaluated = e.sealed_evaluated === true || e.SealedEvaluated === true
  const mteChecked = e.mte_checked === true || e.MTEChecked === true ||
    (nEff !== null && highWater !== null && sealedEvaluated)
  return {
    mteChecked, sealedEvaluated, nEff, highWater,
    badges: mteChecked
      ? ['多重检验已校验', `有效试验 N_eff=${nEff === null ? '—' : nEff.toFixed(2)}`, `单调高水位=${highWater === null ? '—' : highWater.toFixed(3)}`]
      : ['未校验（多重检验）'],
  }
}

export function MTEEvidenceBadges({ evidence }) {
  const v = mteEvidenceView(evidence)
  return (
    <span data-testid="mte-evidence-badges" style={{ display: 'inline-flex', gap: 4, flexWrap: 'wrap' }}>
      {v.badges.map((b, i) => <Tag key={i} theme={v.mteChecked ? 'success' : 'warning'} size="small">{b}</Tag>)}
    </span>
  )
}

export function specCurveView(curve, ok) {
  const c = _parseMaybeJSON(curve)
  const missing = _numOrNull(c?.missing_count)
  const expected = _numOrNull(c?.expected_count)
  if (!c || ok === false || (missing !== null && missing > 0) || (expected !== null && expected <= 0)) {
    return { complete: false, label: '规格不全', positiveShare: null, medianSharpe: null, iqrSharpe: null, plateauOK: false }
  }
  return {
    complete: true,
    label: '全规格分布',
    expectedCount: expected,
    evaluatedCount: _numOrNull(c.evaluated_count),
    unavailableCount: _numOrNull(c.unavailable_count),
    positiveShare: _numOrNull(c.positive_share),
    medianSharpe: _numOrNull(c.median_sharpe),
    iqrSharpe: _numOrNull(c.iqr_sharpe),
    bestSharpe: _numOrNull(c.best_sharpe),
    plateauOK: c.plateau_ok === true,
    plateauNote: c.plateau_note || '',
  }
}

export function SpecCurvePanel({ curve, ok }) {
  const v = specCurveView(curve, ok)
  return (
    <div data-testid="spec-curve-panel" style={{ marginTop: 4 }}>
      <b>规格曲线分布</b>（审批看中位/IQR，不只展示单一最优）：
      {!v.complete ? (
        <span data-testid="spec-curve-incomplete" style={{ color: 'var(--app-muted)' }}>{v.label}</span>
      ) : (
        <span>
          {v.label} · 中位 Sharpe {v.medianSharpe === null ? '—' : v.medianSharpe.toFixed(3)} ·
          IQR {v.iqrSharpe === null ? '—' : v.iqrSharpe.toFixed(3)} ·
          正收益占比 {v.positiveShare === null ? '—' : (v.positiveShare * 100).toFixed(1) + '%'} ·
          平台区 {v.plateauNote || (v.plateauOK ? 'ok' : '不适用')}
        </span>
      )}
    </div>
  )
}

// 候选 B4 主指标：优先 reason 里追加式最新回测超额，其次才接受已回填的非零 avg_excess；
// 缺测保持 null，绝不拿 0 或发现期反推数冒充。导出供筛选层复用（唯一主数字实现）。
export function b4MainValue(c, p) {
  const item = c || {}
  const fromReason = p && typeof p.b4Excess === 'function' ? p.b4Excess(item) : null
  if (fromReason !== null && fromReason !== undefined && !isNaN(fromReason)) return Number(fromReason)
  const avg = Number(item.avg_excess)
  if (item.avg_excess !== undefined && item.avg_excess !== null && Number.isFinite(avg) && (item.b4_status === 'ok' || avg !== 0)) {
    return avg
  }
  return null
}

// 自动裁决依据区：只读展示数据版本/B4 主指标/horizon 与质量告警；旧响应缺字段全部降级为占位不崩。
export function AutoDecisionNote({ candidate, p }) {
  const c = candidate || {}
  const badge = autoDecisionView(c)
  const dv = c.b4_data_version || ''
  const val = b4MainValue(c, p)
  const horizon = c.b4_horizon || c.horizon || ''
  const bad = Number(c.b4_bad_adj_stocks) || 0
  const skipped = Number(c.b4_skipped_events_bad_adj) || 0
  const fmtEx = p && typeof p.fmtExcess === 'function' ? p.fmtExcess : (v) => (v === null || v === undefined || isNaN(v) ? '—' : Number(v).toFixed(2) + '%')
  const hasAny = badge.label || c.b4_data_version || c.b4_status || c.auto_decision || c.manual_decided_at || c.decision_source
  if (!hasAny && bad <= 0 && skipped <= 0) return null
  // 细因中文提示：把后端 auto_decision_reason 翻译成可执行建议，未知码原样展示
  const reasonLabel = autoDecisionReasonLabel(c.auto_decision_reason)
  return (
    <div data-testid="auto-decision-note" style={{ display: 'flex', flexWrap: 'wrap', gap: 6, alignItems: 'center', margin: '4px 0', fontSize: 12 }}>
      {badge.label && <span data-testid="auto-decision-badge"><Tag theme={badge.theme}>{badge.label}</Tag></span>}
      <MTEEvidenceBadges evidence={c.evidence || c.auto_evidence || c.backtest_evidence || c.mte} />
      {reasonLabel && (
        <span data-testid="auto-decision-reason" style={{ color: 'var(--app-muted)' }}>
          细因：{reasonLabel}
          <span style={{ marginLeft: 4 }}>({c.auto_decision_reason})</span>
        </span>
      )}
      {(c.b4_data_version || c.b4_status || c.auto_decision || c.manual_decided_at) && (
        <span style={{ color: 'var(--app-muted)' }}>
          判定依据：当前数据版本 {dv || '—'} · B4 主指标 {val === null ? '—' : fmtEx(val)} · h={horizon === '' ? '—' : horizon} · 人工可覆盖
        </span>
      )}
      {(bad > 0 || skipped > 0) && (
        <span data-testid="auto-decision-quality-warning"><Tag theme="danger">质量告警：坏复权股 {bad} / 跳过事件 {skipped}</Tag></span>
      )}
    </div>
  )
}

// §B4-PRIMARY（2026-12-26）：B4 主指标置顶主块 —— 自动审批唯一符号判据（avg_excess）。
// 所有候选卡（因子/形态/其它分支）顶部都醒目展示大号正负着色数字与裁决含义，不埋在折叠区；
// 发现期反推（未扣成本、未回测）不在此冒充，仍只在下方详情中单独标注。
export function B4PrimaryMetric({ candidate, p }) {
  const c = candidate || {}
  const opts = p || {}
  const val = b4MainValue(c, opts)
  const fmtEx = typeof opts.fmtExcess === 'function' ? opts.fmtExcess : fmtExcess
  const sc = typeof opts.signColor === 'function' ? opts.signColor : signColor
  const horizon = c.b4_horizon || c.horizon || '5'
  const verdictText = val === null ? '未测（先跑 B4 全链路回测）'
    : val > 0 ? 'B4 > 0 → 自动裁决通过'
      : val < 0 ? 'B4 < 0 → 自动裁决驳回'
        : 'B4 = 0 → 不自动裁决'
  // 非 factor 候选不显示 B4 主块（由 CandidatePrimaryMetric 展示 t/DSR 主块）
  const kind = (c && c.kind) || ''
  if (kind && (kind === 'pattern' || kind === 'weights' || kind === 'd1rule' || kind === 'depth')) return null
  return (
    <div data-testid="b4-primary-metric" style={{ border: '1px solid var(--app-border, #e7e7e7)', borderRadius: 6, padding: '8px 12px', margin: '6px 0 10px', background: 'var(--app-bg-2, #fafafa)' }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, flexWrap: 'wrap' }}>
        <span style={{ fontWeight: 700, fontSize: 13 }}>B4 主指标</span>
        <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>自动裁决唯一依据（只看正负：avg_excess）</span>
      </div>
      <div data-testid="b4-primary-value" style={{ fontSize: 30, fontWeight: 800, lineHeight: 1.25, color: val === null ? 'var(--app-faint)' : sc(val) }}>
        {val === null ? '未测' : fmtEx(val)}
      </div>
      <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
        事件等权 · 扣成本 · 基准 000300.SH · h={horizon} · {verdictText}
      </div>
    </div>
  )
}

// 从候选对象读取非 factor 核心指标（t_oos / DSR_oos），兼容顶层字段与嵌套 evidence/证据 JSON 字符串。
function nonFactorMetricValues(c) {
  const item = c || {}
  let ev = item.evidence || item.auto_evidence || item.backtest_evidence || null
  if (typeof ev === 'string' && ev) {
    try { ev = JSON.parse(ev) } catch (_) { ev = null }
  }
  const pick = (keys) => {
    for (const obj of [item, ev]) {
      if (!obj) continue
      for (const k of keys) {
        if (obj[k] !== undefined && obj[k] !== null && obj[k] !== '' && Number.isFinite(Number(obj[k]))) return Number(obj[k])
      }
    }
    return null
  }
  const nOos = pick(['n_oos', 'NOOS'])
  return {
    tOos: pick(['t_oos', 'TOOS']),
    dsrOos: pick(['dsr_oos', 'DSROOS']),
    nOos,
    evidence: candidateEvidence(item),
  }
}

// §NONFACTOR-CORE-METRIC（§445）：非 factor 候选主指标块 —— 与 factor 的 B4 主块同规格置顶大号。
// pattern/weights/d1rule 展示 t_oos / DSR_oos 与阈值裁决文案；depth 无核心指标显式提示不适用。
// factor 候选返回 null（由 B4PrimaryMetric 渲染），两类主块互不重复。
export function CandidatePrimaryMetric({ candidate, p }) {
  const c = candidate || {}
  const opts = p || {}
  const kind = c.kind || ''
  if (kind === 'factor' || !kind) return null
  if (kind === 'depth') {
    return (
      <div data-testid="nonfactor-primary-metric" style={{ border: '1px solid var(--app-border, #e7e7e7)', borderRadius: 6, padding: '8px 12px', margin: '6px 0 10px', background: 'var(--app-bg-2, #fafafa)' }}>
        <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, flexWrap: 'wrap' }}>
          <span style={{ fontWeight: 700, fontSize: 13 }}>非 factor 核心指标</span>
          <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>按类型单独评估（无 B4 / t / DSR 核心指标）</span>
        </div>
        <div data-testid="nonfactor-primary-value" style={{ fontSize: 30, fontWeight: 800, lineHeight: 1.25, color: 'var(--app-faint)' }}>
          —
        </div>
        <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
          不适用 B4 · 深度候选无核心指标，不进入自动裁决
        </div>
      </div>
    )
  }
  const { tOos, dsrOos, nOos } = nonFactorMetricValues(c)
  const fmt = typeof opts.fmt === 'function' ? opts.fmt : (v) => (v === null || v === undefined || !Number.isFinite(Number(v)) ? '—' : Number(v).toFixed(2))
  const tReady = tOos !== null
  const dsrReady = dsrOos !== null
  const verdictText = !tReady && !dsrReady ? '未测（先跑样本外回放生成证据包）'
    : (tReady && tOos >= 3.0 && dsrReady && dsrOos >= 0.95) ? 't_oos≥3.0 且 DSR_oos≥0.95 → 自动裁决通过'
      : ((tReady && tOos < 0) ? 't_oos<0 → 自动裁决驳回'
        : '未达门槛 → 不自动裁决（跳过）')
  const tColor = !tReady ? 'var(--app-faint)' : (tOos >= 3.0 ? 'var(--app-up)' : (tOos < 0 ? 'var(--app-down)' : 'var(--app-text-1)'))
  return (
    <div data-testid="nonfactor-primary-metric" style={{ border: '1px solid var(--app-border, #e7e7e7)', borderRadius: 6, padding: '8px 12px', margin: '6px 0 10px', background: 'var(--app-bg-2, #fafafa)' }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, flexWrap: 'wrap' }}>
        <span style={{ fontWeight: 700, fontSize: 13 }}>核心指标（t_oos / DSR_oos）</span>
        <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>自动裁决唯一依据（样本外·扣成本·逐笔净额）</span>
      </div>
      <div data-testid="nonfactor-primary-value" style={{ fontSize: 30, fontWeight: 800, lineHeight: 1.25, color: tColor }}>
        {tReady ? 't=' + fmt(tOos) : '未测'}
      </div>
      <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>
        DSR_oos {dsrReady ? fmt(dsrOos) : '—'} · N_oos {nOos !== null ? nOos : '—'} · {verdictText}
      </div>
    </div>
  )
}

// 从 reason 提取 B4 诊断键值（回测中位/头部贡献），仅展示存在项。
function b4DiagLines(c) {
  const reason = (c && c.reason) || ''
  const out = []
  const med = reason.match(/回测中位=(-?\d+\.?\d*)/)
  if (med) out.push('回测中位 ' + med[1])
  const top = reason.match(/头部贡献=([^\s]+)/)
  if (top) out.push('头部贡献 ' + top[1])
  return out
}

// 读取数值时兼容 snake_case 与 Go 默认导出的大小写字段名。
function pickNum(obj, keys) {
  if (!obj) return null
  for (const k of keys) {
    if (obj[k] !== undefined && obj[k] !== null && obj[k] !== '') {
      const n = Number(obj[k])
      if (Number.isFinite(n)) return n
    }
  }
  return null
}

function pickStr(obj, keys) {
  if (!obj) return ''
  for (const k of keys) {
    if (obj[k] !== undefined && obj[k] !== null && obj[k] !== '') return String(obj[k])
  }
  return ''
}

function pickBool(obj, keys) {
  if (!obj) return undefined
  for (const k of keys) {
    if (typeof obj[k] === 'boolean') return obj[k]
  }
  return undefined
}

// 从 AvgExcess（map/数组/单值）按 horizon 取 B4 主指标；缺测返回 null 不伪造 0。
function horizonValue(m, h) {
  if (m === null || m === undefined) return null
  if (typeof m === 'number') return Number.isFinite(m) ? m : null
  if (Array.isArray(m)) {
    const v = h === '' || h === undefined ? m[0] : m[Number(h)]
    return typeof v === 'number' && Number.isFinite(v) ? v : null
  }
  if (typeof m === 'object') {
    const keys = [String(h), Number(h), String(h === '' ? 5 : h)]
    for (const k of keys) {
      if (m[k] !== undefined && m[k] !== null && Number.isFinite(Number(m[k]))) return Number(m[k])
    }
    const vals = Object.values(m).filter((v) => typeof v === 'number' && Number.isFinite(v))
    return vals.length ? vals[0] : null
  }
  return null
}

// §5.6.7/§7.2.8 回测报告摘要渲染：主口径「B4 回测超额」与「受约束二次口径/成交诊断」
// 严格分开标注；受约束模型 available=false 只显示不可用原因，绝不显示 0 或替换主指标。
export function renderReportSummary(report, opts) {
  const r = report || {}
  const p = opts || {}
  const fmtEx = typeof p.fmtExcess === 'function'
    ? p.fmtExcess
    : (v) => (v === null || v === undefined || isNaN(v) ? '—' : fmtExcess(v))
  const horizon = (r.horizon !== undefined && r.horizon !== null && r.horizon !== '')
    ? r.horizon
    : ((p.horizon !== undefined && p.horizon !== null && p.horizon !== '') ? p.horizon : '')
  const main = horizonValue(r.avg_excess !== undefined ? r.avg_excess : r.b4_avg_excess, horizon)
  const constrained = r.constrained || r.constrained_report || null
  const exec = r.execution_diagnostics || r.execution_diag || null
  const cap = r.capacity_diagnostics || r.capacity_diag || null
  const cAvail = pickBool(constrained, ['available'])
  const cReason = pickStr(constrained, ['unavailable_reason', 'UnavailableReason'])
  const cVal = pickNum(constrained, ['constrained_avg_excess', 'ConstrainedAvgExcess'])
  const cMedian = pickNum(constrained, ['constrained_median_excess', 'ConstrainedMedianExcess'])
  const cUnfilled = pickNum(constrained, ['unfilled_rate', 'UnfilledRate'])
  const cCost = pickNum(constrained, ['avg_cost_bps', 'AvgCostBps'])
  const eAvail = pickBool(exec, ['available'])
  const eReason = pickStr(exec, ['unavailable_reason', 'UnavailableReason'])
  const eTotal = pickNum(exec, ['total_picks', 'TotalPicks'])
  const eTradable = pickNum(exec, ['tradable_picks', 'TradablePicks'])
  const eBlocked = pickNum(exec, ['blocked_picks', 'BlockedPicks'])
  const eMissing = pickNum(exec, ['missing_limit_rows', 'MissingLimitRows'])
  const eSusp = pickNum(exec, ['suspended_rows', 'SuspendedRows'])
  const aAvail = pickBool(cap, ['available'])
  const aReason = pickStr(cap, ['unavailable_reason', 'UnavailableReason'])
  const aMedian = pickNum(cap, ['median_adv_yuan', 'MedianADV'])
  const aP90 = pickNum(cap, ['p90_days_to_liquidate', 'P90DaysToLiquidate'])
  const aMax = pickNum(cap, ['estimated_max_notional', 'EstimatedMaxNotional'])
  const blockedBy = (exec && (exec.blocked_by || exec.BlockedBy)) || null
  return (
    <div data-testid="research-report-summary" style={{ fontSize: 12, lineHeight: 1.8, borderTop: '1px dashed var(--app-border)', marginTop: 8, paddingTop: 6 }}>
      {/* 主口径单独一块：事件等权、理想成交，不允许被受约束值替换 */}
      <div data-testid="report-main-metric">
        <b>主口径 · B4 回测超额</b>（事件等权、理想成交）：{main === null ? '—' : fmtEx(main)}
      </div>
      {(r.spec_curve || r.specCurve) && <SpecCurvePanel curve={r.spec_curve || r.specCurve} ok={r.spec_curve_ok} />}
      {/* 受约束二次口径/成交诊断：独立区块，明确标注非主指标 */}
      <div data-testid="report-constrained" style={{ marginTop: 4 }}>
        <b>受约束二次口径/成交诊断</b>（非主指标）：
        {constrained ? (
          cAvail === false ? (
            <span data-testid="constrained-unavailable" style={{ color: 'var(--app-up)' }}>
              不可用：{cReason || '未说明原因'}
            </span>
          ) : (
            <span>
              受约束均值 {cVal === null ? '—' : fmtEx(cVal)}
              {cMedian !== null && <span> · 中位 {fmtEx(cMedian)}</span>}
              {cUnfilled !== null && <span> · 未成交率 {(cUnfilled * 100).toFixed(1)}%</span>}
              {cCost !== null && <span> · 平均成本 {cCost.toFixed(1)} bps</span>}
            </span>
          )
        ) : (
          <span style={{ color: 'var(--app-muted)' }}>未运行完整成交模型（仅主口径）</span>
        )}
      </div>
      {exec && (
        <div data-testid="report-execution-diag" style={{ marginTop: 4 }}>
          <b>成交诊断</b>：
          {eAvail === false ? (
            <span style={{ color: 'var(--app-up)' }}>不可用：{eReason || '未说明原因'}</span>
          ) : (
            <span>
              总 picks {eTotal === null ? '—' : eTotal} · 可成交 {eTradable === null ? '—' : eTradable} · 阻断 {eBlocked === null ? '—' : eBlocked} · 缺涨跌停 {eMissing === null ? '—' : eMissing} · 停牌 {eSusp === null ? '—' : eSusp}
              {blockedBy && typeof blockedBy === 'object' && Object.keys(blockedBy).length > 0 && (
                <span> · 阻断原因 {Object.entries(blockedBy).map(([k, v]) => k + '=' + v).join('、')}</span>
              )}
            </span>
          )}
        </div>
      )}
      {cap && (
        <div data-testid="report-capacity-diag" style={{ marginTop: 4 }}>
          <b>容量诊断</b>：
          {aAvail === false ? (
            <span style={{ color: 'var(--app-up)' }}>不可用：{aReason || '未说明原因'}</span>
          ) : (
            <span>
              中位 ADV {aMedian === null ? '—' : aMedian} · P90 清仓天数 {aP90 === null ? '—' : aP90} · 估算上限 {aMax === null ? '—' : aMax}
            </span>
          )}
        </div>
      )}
    </div>
  )
}

// 兼容别名：组件式报告摘要面板。
export function ReportSummaryPanel({ report, opts }) {
  return renderReportSummary(report, opts)
}

// §CAND-FILTER（§443）候选筛选栏：类型/B4 档/自动裁决/质量/口径/批次/关键词 + 计数摘要 + 全选。
// 所有条件通过 onChange(patch) 上交页面统一维护，切换 tab 不清空，重置按钮全清。
export function CandidateFilterBar({ filters, onChange, onReset, summary, onSelectAll, onClearSelect, selectedCount }) {
  const f = filters || {}
  const s = summary || { total: 0, matched: 0 }
  const batches = Array.isArray(f.batchOptions) ? f.batchOptions : []
  const patch = (k, v) => { if (typeof onChange === 'function') onChange({ ...f, [k]: v }) }
  const batchSelOpts = [{ value: '', label: '全部批次' }, ...batches.map((b) => ({ value: b, label: '批次 ' + b }))]
  return (
    <div style={{ border: '1px solid var(--app-border, #e7e7e7)', borderRadius: 6, padding: '8px 10px', marginBottom: 10, background: 'var(--app-bg-2, #fafafa)' }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <Select aria-label="筛选类型" data-testid="candidate-filter-kind" value={f.kind || ''} onChange={(v) => patch('kind', v)} style={{ width: 130 }} options={KIND_OPTIONS} />
        <Select aria-label="筛选 B4 主指标" data-testid="candidate-filter-b4" value={f.b4Sign || ''} onChange={(v) => patch('b4Sign', v)} style={{ width: 150 }} options={B4_SIGN_OPTIONS} />
        <Select aria-label="筛选自动裁决" data-testid="candidate-filter-auto" value={f.autoDecision || ''} onChange={(v) => patch('autoDecision', v)} style={{ width: 170 }} options={AUTO_DECISION_OPTIONS} />
        <Select aria-label="筛选重跑批次" data-testid="candidate-filter-batch" value={f.batch || ''} onChange={(v) => patch('batch', v)} style={{ width: 170 }} options={batchSelOpts} />
        <label style={{ display: 'inline-flex', alignItems: 'center', gap: 4, fontSize: 12 }}>
          <Checkbox checked={!!f.qualityIssue} onChange={(v) => patch('qualityIssue', !!v)} aria-label="只看质量异常" />质量异常
        </label>
        <label style={{ display: 'inline-flex', alignItems: 'center', gap: 4, fontSize: 12 }}>
          <Checkbox checked={!!f.staleBasis} onChange={(v) => patch('staleBasis', !!v)} aria-label="只看口径失配" />口径失配
        </label>
        <input
          aria-label="关键词筛选"
          data-testid="candidate-filter-keyword"
          placeholder="ID / 原因 / 因子 / 细因 / 批次"
          value={f.keyword || ''}
          onChange={(e) => patch('keyword', e.target.value)}
          style={{ padding: '5px 8px', border: '1px solid var(--app-border, #d0d0d0)', borderRadius: 4, fontSize: 12, width: 220 }}
        />
        <Button size="small" variant="outline" onClick={() => { if (typeof onReset === 'function') onReset() }} data-testid="candidate-filter-reset">清空筛选</Button>
        <Button size="small" variant="outline" onClick={() => { if (typeof onSelectAll === 'function') onSelectAll() }} data-testid="candidate-select-all">全选当前 {s.matched} 条</Button>
        {selectedCount > 0 && (
          <Button size="small" variant="outline" onClick={() => { if (typeof onClearSelect === 'function') onClearSelect() }} data-testid="candidate-select-clear">取消全选（已选 {selectedCount}）</Button>
        )}
        <span data-testid="candidate-filter-summary" style={{ fontSize: 12, color: 'var(--app-muted)', marginLeft: 'auto' }}>
          共 {s.total} 条 / 命中 {s.matched} 条
        </span>
      </div>
    </div>
  )
}

// §CAND-BATCH（§444）批量操作栏：仅在 canApprove 时由页面渲染；按钮触发页面统一二次确认。
// 上限 50 条防误选全库触发长时间热重载，超限时禁用并提示。
export function CandidateBatchBar({ selectedCount, onBatchAction, busy }) {
  const n = Number(selectedCount) || 0
  const overLimit = n > 50
  const disabled = busy || n <= 0 || overLimit
  return (
    <div data-testid="candidate-batch-bar" style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center', marginBottom: 10 }}>
      <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>已选 {n} 条{overLimit ? '（超过单批上限 50，请减少选择）' : ''}</span>
      <Button size="small" theme="primary" disabled={disabled} loading={!!busy} onClick={() => onBatchAction && onBatchAction('approve')}>批量审批并应用</Button>
      <Button size="small" theme="danger" disabled={disabled} onClick={() => onBatchAction && onBatchAction('reject')}>批量驳回</Button>
      <Button size="small" theme="warning" disabled={disabled} onClick={() => onBatchAction && onBatchAction('grayscale')}>批量灰度观察</Button>
      <Button size="small" theme="warning" variant="outline" disabled={disabled} onClick={() => onBatchAction && onBatchAction('backtest')}>批量发起回测</Button>
    </div>
  )
}

// 渲染单条候选卡片：展示主指标、战法构成、验证结论、关键指标与人工审批/回测按钮。
// §CAND-FILTER：卡片标题前缀可注入 Checkbox（经 researchPanelDeps 传入 batchSelected/onBatchToggle），
// 保持 renderCandidate(c, p) 原签名不变。
export function renderCandidate(c, p) {
  const { AdjBasisLine: BasisLine, Button, Card, Tag, adjMeta, autoDecisionView: autoView, backtestLoading, backtestManifest, backtestProgress, backtestResult, b4Excess, btPct, btTested, canApprove, condLabel, depthSummary, doApprove, doApproveShadow, doTransitionArm, needsArmTransition, doBacktest, doGrayscale, doReject, factorRule, fmt, fmtExcess, fmtPct, genExcess, guardMeta, kindLabel, paramsLines, parseReason, patternEvidence, plainLines, realBacktestExcess, signColor, statusLabel, verdict, weightList } = p
  // 批量选择态：页面注入 batchSelected（数组）与 onBatchToggle(id)，未注入时不渲染复选框
  const batchSel = Array.isArray(p.batchSelected) ? p.batchSelected : []
  const batchOn = typeof p.onBatchToggle === 'function' ? p.onBatchToggle : null
  const checked = batchSel.map((x) => Number(x)).includes(Number(c.id))
  // 口径行组件：测试显式注入或回落到本文件默认实现
  const BasisLineComp = BasisLine || AdjBasisLine
  // §PATTERN-CAND-CARD：形态候选的证据聚合（发现期数字与 avg_excess 彻底分家）
  const ev = c.kind === 'pattern' ? patternEvidence(c) : null
  // §NONFACTOR-CORE-METRIC：样本外回放证据包（有则展示净期望/t/DSR，不再显示「未测」）
  const replayEv = candidateEvidence(c)
    return (
      // 卡片标题行：批量选择复选框（可选）+ 候选编号 + 类型/状态/风控标签 + 创建时间
      <Card key={c.id} style={{ marginBottom: 12 }} title={<span>{batchOn && <Checkbox data-testid={'candidate-select-' + c.id} checked={checked} onChange={() => batchOn(c.id)} aria-label={'选择候选 #' + c.id} style={{ marginRight: 8 }} />}#{c.id} <Tag theme="primary">{kindLabel(c.kind)}</Tag> <Tag theme={c.status === 'proposed' ? 'warning' : 'success'}>{statusLabel(c.status)}</Tag> {c.guard && c.guard !== 'standard' && <Tag theme={guardMeta(c.guard).theme}>{guardMeta(c.guard).label}</Tag>} <span style={{ fontSize: 12, color: 'var(--app-muted)' }}>{c.created_at}</span></span>}>
        {/* §0926E2E-12A 输入保真水印：候选自带近似输入声明时置顶展示（后端 fidelity 字段，
            生成端只给真吃日K回放输入的候选打章）——审批依据先说清自己的边界。 */}
        {c.fidelity ? (
          <div style={{ background: 'rgba(227,119,0,0.10)', border: '1px solid rgba(227,119,0,0.4)', borderRadius: 4, padding: '6px 10px', margin: '2px 0 10px', fontSize: 12, color: 'var(--app-text-1)' }}>
            输入保真：{c.fidelity}
          </div>
        ) : null}
        {/* §B4-PRIMARY B4 主指标置顶（自动裁决唯一符号依据；发现期反推不在此冒充） */}
        <B4PrimaryMetric candidate={c} p={p} />
        {/* §NONFACTOR-CORE-METRIC 非 factor 核心指标主块（与 B4 同规格置顶，factor 返回 null） */}
        <CandidatePrimaryMetric candidate={c} p={p} />
        {/* §5.6.5 动态口径只读行：完整 tag 来自后端，缺字段/解析失败 fail-closed */}
        <BasisLineComp candidate={c} adjMeta={adjMeta} />
        {/* §5.17.3 自动裁决只读徽标/判定依据/质量告警（人工按钮仍在下方原样保留） */}
        <AutoDecisionNote candidate={c} p={p} />
        {/* §5.6.7 若候选携带回测报告诊断，主口径与受约束二次口径分栏展示 */}
        {(c.report || c.constrained || c.execution_diagnostics || c.capacity_diagnostics) && renderReportSummary(c.report ? { ...c, ...c.report } : c, p)}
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
              {/* §5.6.2 B4 主口径：事件池、口径 C、次日开盘、扣成本、基准 000300.SH；无值显示「未测」，绝不回退反推值 */}
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }} title={parseReason(c, '最新回测超额') === null ? 'B4 全链路回测超额：事件池（板块涨停潮）→ 口径 C → 次日开盘入场 → 扣成本 → 基准 000300.SH；未回测显示「未测」，不与发现期反推混用' : 'B4 全链路回测超额（取自 reason 最新回测超额= 最后一次回填）'}>
                <span style={{ color: 'var(--app-muted)', minWidth: 90 }}>B4 回测超额</span>
                <span style={{ color: b4Excess(c) === null ? 'var(--app-faint)' : signColor(b4Excess(c)), fontWeight: 600 }}>
                  {b4Excess(c) === null ? '未测' : fmtExcess(b4Excess(c))}
                </span>
              </div>
              {/* B4 诊断行：reason 含回测中位/头部贡献时仅追加展示 */}
              {b4DiagLines(c).length > 0 && (
                <div style={{ fontSize: 12, color: 'var(--app-muted)', margin: '2px 0 4px 98px' }} data-testid="b4-diag-lines">
                  {b4DiagLines(c).join(' · ')}
                </div>
              )}
              {/* §5.6.2 发现期反推参考值：全市场 Top20% vs 其余、5 日收盘到收盘、未扣成本，不能当作回测收益 */}
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }} title="发现期反推超额（参考，未扣成本）：全市场 Top20% vs 其余、5 日收盘到收盘；口径与 B4 回测不同，不能直接比较或当作回测收益">
                <span style={{ color: 'var(--app-muted)', minWidth: 90 }}>发现期反推超额（参考，未扣成本）</span>
                <span style={{ color: genExcess(c) === null ? 'var(--app-faint)' : signColor(genExcess(c)) }}>
                  {genExcess(c) === null ? '—' : fmtExcess(genExcess(c))}
                </span>
              </div>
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
        ) : c.kind === 'pattern' ? (
          // §PATTERN-CAND-CARD：形态候选专属证据卡（与因子口径分家，发现期数字独立命名）
          <div>
            {/* 战法玩法说明：AND 条件区间标签 + 次日买入持有 + 基准口径 */}
            <div style={{ fontWeight: 600, margin: '6px 0', fontSize: 13 }}>这条战法在做什么</div>
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4, margin: '4px 0' }}>
              {ev.conds.map((x, i) => <Tag key={i} style={{ margin: '2px 4px' }}>{condLabel(x)}</Tag>)}
            </div>
            <div style={{ fontSize: 13, color: 'var(--app-text-2)', lineHeight: 1.7, margin: '4px 0' }}>
              玩法：同时满足上面 {ev.conds.length} 个条件时标记买入，次日买入并持有 {c.horizon} 个交易日；
              基准＝全样本同 {c.horizon} 日前瞻均值（发现阶段统计，尚未回测）。
            </div>
            {/* 电脑验证结论：触发次数 / 命中率 / 样本外超额 + 后段行情偏重提示 */}
            <div style={{ fontWeight: 600, margin: '6px 0', fontSize: 13 }}>这条规律靠谱吗？（发现阶段，尚未回测）</div>
            <div style={{ margin: '6px 0', fontSize: 13, color: 'var(--app-text-2)', lineHeight: 1.7 }}>
              <div>触发次数：{ev.triggers ?? '-'} · 命中率：{ev.hitRate !== null ? (ev.hitRate * 100).toFixed(0) + '%' : '-'}</div>
              <div>样本外超额：{ev.sampleOut !== null ? <span style={{ color: signColor(ev.sampleOut) }}>{fmtExcess(ev.sampleOut)}</span> : '-'}</div>
              {ev.riskNote && <div style={{ color: 'var(--app-muted)' }}>{ev.riskNote}</div>}
            </div>
            {/* 关键指标折叠区（默认收起）：发现期数字与回测超额分列 */}
            <details style={{ border: '1px solid #e7e7e7', borderRadius: 6, padding: 8, marginTop: 6 }}>
              <summary style={{ cursor: 'pointer' }}>想看具体数字？展开</summary>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>发现期前瞻超额</span>
                <span style={{ color: ev.excess !== null ? signColor(ev.excess) : 'var(--app-faint)' }}>{ev.excess !== null ? fmtExcess(ev.excess) : '-'}（发现阶段，未回测）</span>
              </div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>样本外超额</span>
                <span style={{ color: ev.sampleOut !== null ? signColor(ev.sampleOut) : 'var(--app-faint)' }}>{ev.sampleOut !== null ? fmtExcess(ev.sampleOut) : '-'}</span>
              </div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>触发次数</span><span>{ev.triggers ?? '-'}</span>
              </div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>命中率</span><span>{ev.hitRate !== null ? (ev.hitRate * 100).toFixed(0) + '%' : '-'}</span>
              </div>
              <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>IR / IC</span>
                <span style={{ color: 'var(--app-faint)' }}>{ev.ir !== null || ev.ic !== null ? (fmt(ev.ir) + ' / ' + fmt(ev.ic)) + '（形态不适用）' : '—（形态不适用）'}</span>
              </div>
              {/* §NONFACTOR-CORE-METRIC：有样本外证据包时展示真实回放读数（净期望/t/DSR/WFE），
                  不把 ResultNum=t_oos 冒充「回测超额」；缺证据才走下方「未测」占位。 */}
              {replayEv ? (
                <>
                  <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                    <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>样本外净期望</span>
                    <span style={{ fontWeight: 600, color: signColor(Number(replayEv.expectancy_oos_pct) || 0) }}>
                      {replayEv.expectancy_oos_pct !== undefined && replayEv.expectancy_oos_pct !== null ? ((Number(replayEv.expectancy_oos_pct) >= 0 ? '+' : '') + Number(replayEv.expectancy_oos_pct).toFixed(2) + '%') : '—'}
                    </span>
                    <span style={{ color: 'var(--app-muted)' }}>N_oos {replayEv.n_oos ?? '—'}</span>
                  </div>
                  <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                    <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>2倍成本净期望</span>
                    <span>{replayEv.expectancy_2x_cost_pct !== undefined && replayEv.expectancy_2x_cost_pct !== null ? ((Number(replayEv.expectancy_2x_cost_pct) >= 0 ? '+' : '') + Number(replayEv.expectancy_2x_cost_pct).toFixed(2) + '%') : '—'}</span>
                    <span style={{ color: 'var(--app-muted)' }}>WFE {replayEv.wfe !== undefined && replayEv.wfe !== null ? Number(replayEv.wfe).toFixed(2) : '—'}</span>
                  </div>
                  {replayEv.oos_start && replayEv.oos_end && (
                    <div style={{ display: 'flex', gap: 8, fontSize: 12, margin: '4px 0', color: 'var(--app-muted)' }}>
                      <span style={{ minWidth: 110 }}>样本外区间</span><span>{replayEv.oos_start} ~ {replayEv.oos_end} · 试验数 {replayEv.tested_combos ?? '—'}</span>
                    </div>
                  )}
                </>
              ) : (
                <>
                  {/* §PATTERN-CAND-CARD：「回测超额」只认真实回测证据，缺测一律「未测」 */}
                  <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                    <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>回测超额</span>
                    <span style={{ color: realBacktestExcess(c) === null ? 'var(--app-faint)' : signColor(realBacktestExcess(c)), fontWeight: 600 }}>{realBacktestExcess(c) === null ? '未测' : fmtExcess(realBacktestExcess(c))}</span>
                  </div>
                  {btTested(c) && realBacktestExcess(c) === null && c.backtest_result_text && (
                    <div style={{ display: 'flex', gap: 8, fontSize: 13, margin: '4px 0' }}>
                      <span style={{ color: 'var(--app-muted)', minWidth: 110 }}>全链路回测</span><span>{c.backtest_result_text}</span>
                    </div>
                  )}
                </>
              )}
              {paramsLines(c).length > 0 && (
                <div style={{ borderTop: '1px dashed #e7e7e7', marginTop: 6, paddingTop: 6 }}>
                  {/* 参数快照：复现该战法所需参数 */}
                  <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>参数快照（复现用）：</div>
                  {paramsLines(c).map((p, i) => (
                    <div key={i} style={{ display: 'flex', gap: 8, fontSize: 12, margin: '2px 0' }}>
                      <span style={{ color: 'var(--app-muted)', minWidth: 90 }}>{p.k}</span><span>{p.v}</span>
                    </div>
                  ))}
                </div>
              )}
            </details>
          </div>
        ) : (
          // 非因子非形态战法分支：仅展示核心指标与权重标签
          <div>
            {/* 核心指标：IR / IC / 回测超额 / 前瞻天数 */}
            <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>IR</span><span style={{ color: signColor(c.ir), fontWeight: 600 }}>{fmt(c.ir)}</span></div>
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>IC</span><span style={{ color: signColor(c.ic_mean), fontWeight: 600 }}>{fmt(c.ic_mean)}</span></div>
              {/* §P3-FE P8/P9 / §PATTERN-CAND-CARD 同族：未跑回测时 avg_excess 恒为 0，
                  旧口径会把它染色成「+0.00% 涨红」冒充真实结果；现统一走 realBacktestExcess
                  只认真实回测证据，缺测走弱化色 + 「未测」占位 */}
              <div style={{ display: 'flex', gap: 6 }}><span style={{ color: 'var(--app-muted)', fontSize: 13 }}>回测超额</span><span style={{ color: realBacktestExcess(c) === null ? 'var(--app-faint)' : signColor(realBacktestExcess(c)), fontWeight: 600 }}>{realBacktestExcess(c) === null ? '未测' : fmtExcess(realBacktestExcess(c))}</span></div>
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
            {/* §FUYAO-S3-SHADOW-APPROVAL（§436）：仅 factor 候选可创建条目级 shadow 观察条目；
                只观察不下单，实盘仍需量化 tab 白名单+载体投递，不改全局 rule_arm。 */}
            {c.kind === 'factor' && doApproveShadow && (
              needsArmTransition && needsArmTransition(c) ? (
                <Button data-testid="transition-arm-btn" theme="warning" variant="outline" size="small" onClick={() => doTransitionArm(c)}>转为 shadow 观察</Button>
              ) : (
                <Button data-testid="approve-shadow-btn" theme="warning" variant="outline" size="small" onClick={() => doApproveShadow(c)}>通过并 shadow 观察</Button>
              )
            )}
            <Button theme="warning" size="small" onClick={() => doGrayscale(c)}>灰度观察</Button>
            <Button theme="danger" size="small" onClick={() => doReject(c)}>{c.status === 'proposed' ? '驳回' : '改驳回'}</Button>
            {(c.kind === 'factor' || c.kind === 'pattern') && (
              // §PATTERN-CAND-CARD：因子与形态候选都可发起/重跑回测（形态走 TaskBacktestStrategy
              // 候选直读回放），按钮带 loading；avg_excess 为 0 时显示「全量回测」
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

export function renderLibraryGroup(g, p) {
  const { AdjBasisStaleTag, Button, Card, Input, LibraryHeldTag, Tag, canApprove, condLabel, doLibraryBacktest, editingName, expandedStrategy, fmtPct, latestLibJob, nameDraft, removeLibrary, ruleFactors, ruleNum, saveName, selectStrategy, setNameDraft, signColor, startRename, toggleLibrary } = p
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

export function renderSizingEvo(p) {
  const { Button, Card, Tag, evoError, evoRunSummary, evoStatus, evoVerdictBadge, loadEvoStatus, loadingEvo, signColor } = p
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

export function renderSectorQuadrant(p) {
  const { Button, Card, SectorQuadrantChart, Tag, buildQuadrantPoints, groupQuadrant, loadSectorQuadrant, loadingSq, quadDay, sectorShadowSummary, setQuadDay, sqError, sqEvals, sqObs, sqShadow } = p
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

// §516 §QUEUE-REASON-UI：回测任务表上方排队提示条（存在 queued/running 且调度器 busy 时显示）。
// 不画 0%、未知不当空闲：scheduler 缺失/陈旧时回退静态文案；非回测占槽高亮。
export function BacktestQueueBanner({ jobs, sched }) {
  const list = jobs || []
  const active = list.filter((j) => j.status === 'queued' || j.status === 'running')
  if (!active.length) return null
  const st = sched || {}
  const scheduler = st.scheduler || null
  if (!scheduler || !scheduler.busy) return null
  const busy = st.busy || null
  const reason = String(scheduler.reason || '').trim()
  const highlight = !!(busy && !busy.is_backtest)
  const text = queueHintText(active[0], scheduler, !!st.stale, busy)
  return (
    <div data-testid="bt-queue-banner"
      style={{ marginBottom: 8, padding: '6px 10px', borderRadius: 6, fontSize: 12,
        background: highlight ? 'var(--app-warn-bg, #fff7e6)' : 'var(--app-fill, #f5f5f5)',
        color: highlight ? '#ad6800' : 'var(--app-muted)' }}>
      {text}
      {busy && !busy.is_backtest && reason ? `（占槽：${taskTypeLabel(busy.type || '')}）` : ''}
    </div>
  )
}
