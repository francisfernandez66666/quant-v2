// research_candidate_filters.test.jsx — §CAND-FILTER（§437）候选筛选与细因映射纯函数契约测试。
//
// 断言（对应方案 C1–C10 / C12）：
//  C1  筛选模块导出 filterCandidates / describeCandidateFilters / 三组选项常量；
//  C2  B4 主数字复用 ResearchPanels 导出的 b4MainValue，筛选层无第二套 reason 解析；
//  C3  pos/neg/zero/untested/na 五档互斥完备；
//  C4  非 factor 的 avg_excess=0 不落进 B4==0；
//  C5  多条件 AND 与关键词匹配；
//  C6  manual / pending 与后端口径一致；
//  C7  pruneSelection 只保留可见 ID；
//  C8  autoDecisionReasonLabel 覆盖 14 项 + 2 项跳过 + 空串，未知码原样返回；
//  C10 页面挂载筛选栏与 data-testid；
//  C12 状态筛选本地过滤、首屏拉全量且带 stale guard。
import { describe, it, expect, afterEach } from 'vitest'
import { cleanup } from '@testing-library/react'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import {
  B4_SIGN_OPTIONS, KIND_OPTIONS, AUTO_DECISION_OPTIONS, EMPTY_CANDIDATE_FILTERS,
  filterCandidates, describeCandidateFilters, matchesCandidateFilters,
  pruneSelection, toggleSelection, selectAllVisible, batchOptions,
} from '../utils/candidateFilters.js'
import { b4MainValue, autoDecisionReasonLabel } from '../pages/ResearchPanels.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const read = (...p) => fs.readFileSync(path.join(here, '..', ...p), 'utf8')
const filtersSrc = read('utils', 'candidateFilters.js')
const panelsSrc = read('pages', 'ResearchPanels.jsx')
const researchSrc = read('pages', 'Research.jsx')

afterEach(() => cleanup())

describe('§CAND-FILTER 筛选纯函数', () => {
  it('C1 导出主入口与三组选项常量', () => {
    expect(typeof filterCandidates).toBe('function')
    expect(typeof describeCandidateFilters).toBe('function')
    expect(B4_SIGN_OPTIONS.map((o) => o.value)).toEqual(['', 'pos', 'neg', 'zero', 'untested', 'na'])
    expect(KIND_OPTIONS.map((o) => o.value)).toEqual(['', 'factor', 'pattern', 'weights', 'd1rule', 'depth'])
    expect(AUTO_DECISION_OPTIONS.map((o) => o.value)).toEqual([
      '', 'auto_approved', 'auto_rejected', 'skipped_zero', 'skipped_no_metric',
      'skipped_ineligible', 'pending', 'manual',
    ])
    expect(filterCandidates([], EMPTY_CANDIDATE_FILTERS, b4MainValue)).toEqual([])
  })

  it('C2 B4 主数字唯一实现来自 ResearchPanels.b4MainValue，筛选层不重复解析 reason', () => {
    expect(panelsSrc).toContain('export function b4MainValue')
    expect(researchSrc).toContain('b4MainValue')
    expect(researchSrc).toContain('filterCandidates(candidates, filterState, b4MainValue)')
    // 筛选层不许出现“最新回测超额”解析字面量（唯一出处在 ResearchHelpers.parseReason）
    const codeLines = filtersSrc.split('\n').filter((l) => !l.trim().startsWith('//'))
    expect(codeLines.join('\n')).not.toContain('最新回测超额')
  })

  it('C3 五档互斥完备：五条候选每档仅命中 1 条', () => {
    const list = [
      { id: 1, kind: 'factor', avg_excess: 0.012, b4_status: 'ok' },
      { id: 2, kind: 'factor', avg_excess: -0.008, b4_status: 'ok' },
      { id: 3, kind: 'factor', avg_excess: 0, b4_status: 'ok' },
      { id: 4, kind: 'factor', avg_excess: null, b4_status: '' },
      { id: 5, kind: 'pattern', avg_excess: 0 },
    ]
    for (const sign of ['pos', 'neg', 'zero', 'untested', 'na']) {
      const hit = filterCandidates(list, { b4Sign: sign }, b4MainValue)
      expect(hit.map((c) => c.id), 'b4Sign=' + sign).toHaveLength(1)
    }
    expect(filterCandidates(list, { b4Sign: 'pos' }, b4MainValue)[0].id).toBe(1)
    expect(filterCandidates(list, { b4Sign: 'neg' }, b4MainValue)[0].id).toBe(2)
    expect(filterCandidates(list, { b4Sign: 'zero' }, b4MainValue)[0].id).toBe(3)
    expect(filterCandidates(list, { b4Sign: 'untested' }, b4MainValue)[0].id).toBe(4)
    expect(filterCandidates(list, { b4Sign: 'na' }, b4MainValue)[0].id).toBe(5)
  })

  it('C4 非 factor 的 avg_excess=0 不落进 B4==0', () => {
    expect(filterCandidates([{ kind: 'pattern', avg_excess: 0 }], { b4Sign: 'zero' }, b4MainValue)).toEqual([])
    expect(filterCandidates([{ kind: 'pattern', avg_excess: 0, b4_status: 'ok' }], { b4Sign: 'zero' }, b4MainValue)).toEqual([])
    expect(filterCandidates([{ kind: 'pattern', avg_excess: 0 }], { b4Sign: 'na' }, b4MainValue)).toHaveLength(1)
  })

  it('C5 多条件 AND 组合与关键词匹配', () => {
    const base = {
      id: 42, kind: 'factor', status: 'proposed', avg_excess: 0.03, b4_status: 'ok',
      auto_decision: 'auto_approved', auto_decision_reason: 'decision_failed',
      decision_source: 'auto', rerun_batch_id: 'b1', factors: '["RDRatio"]',
      reason: '最新回测超额=0.0300', b4_bad_adj_stocks: 0, b4_skipped_events_bad_adj: 0,
      stale_adj_basis: false,
    }
    const other = { ...base, id: 43, kind: 'pattern', auto_decision: 'auto_rejected' }
    const flt = {
      kind: 'factor', b4Sign: 'pos', autoDecision: 'auto_approved',
      qualityIssue: false, staleBasis: false, batch: 'b1', keyword: '#42',
    }
    expect(filterCandidates([base, other], flt, b4MainValue).map((c) => c.id)).toEqual([42])
    expect(filterCandidates([base], { ...flt, keyword: 'rdratio' }, b4MainValue)).toHaveLength(1)
    expect(filterCandidates([base], { ...flt, keyword: 'decision_failed' }, b4MainValue)).toHaveLength(1)
    expect(filterCandidates([base], { ...flt, keyword: 'zzz' }, b4MainValue)).toEqual([])
    expect(filterCandidates([base], { ...flt, batch: 'b2' }, b4MainValue)).toEqual([])
    const summary = describeCandidateFilters([base, other], flt, b4MainValue)
    expect(summary.total).toBe(2)
    expect(summary.matched).toBe(1)
    expect(summary.byKind.factor).toBe(1)
    expect(summary.byB4Sign.pos).toBe(1)
    expect(summary.byAutoDecision.auto_approved).toBe(1)
  })

  it('C5 质量异常与口径失配布尔筛选', () => {
    const bad = { id: 1, kind: 'factor', avg_excess: 0.01, b4_bad_adj_stocks: 2, stale_adj_basis: true }
    const good = { id: 2, kind: 'factor', avg_excess: 0.01, b4_bad_adj_stocks: 0, stale_adj_basis: false }
    expect(filterCandidates([bad, good], { qualityIssue: true }, b4MainValue).map((c) => c.id)).toEqual([1])
    expect(filterCandidates([bad, good], { staleBasis: true }, b4MainValue).map((c) => c.id)).toEqual([1])
    expect(matchesCandidateFilters(good, { qualityIssue: true }, b4MainValue)).toBe(false)
  })

  it('C6 manual / pending 与后端口径一致', () => {
    const m1 = { id: 1, decision_source: 'manual', auto_decision: 'auto_approved' }
    const m2 = { id: 2, manual_decided_at: '2026-12-27 10:00:00' }
    const p = { id: 3, auto_decision: '' }
    const a = { id: 4, auto_decision: 'auto_rejected' }
    expect(filterCandidates([m1, m2, p, a], { autoDecision: 'manual' }, b4MainValue).map((c) => c.id)).toEqual([1, 2])
    expect(filterCandidates([m1, m2, p, a], { autoDecision: 'pending' }, b4MainValue).map((c) => c.id)).toEqual([3])
    expect(filterCandidates([m1, m2, p, a], { autoDecision: 'auto_rejected' }, b4MainValue).map((c) => c.id)).toEqual([4])
  })

  it('C7 pruneSelection 仅保留可见命中 ID；toggle/selectAll/batchOptions 正常', () => {
    expect(pruneSelection([1, 2, 3], [2])).toEqual([2])
    const visible = [{ id: 1 }, { id: 2 }, { id: 3 }]
    expect(pruneSelection(new Set([1, 3]), visible)).toEqual([1, 3])
    expect(toggleSelection([1], 2)).toEqual([1, 2])
    expect(toggleSelection([1, 2], 1)).toEqual([2])
    expect(selectAllVisible(visible)).toEqual([1, 2, 3])
    expect(batchOptions([{ rerun_batch_id: 'b2' }, { rerun_batch_id: '' }, { rerun_batch_id: 'b1' }, { rerun_batch_id: 'b2' }]))
      .toEqual(['b1', 'b2'])
  })

  it('C8 autoDecisionReasonLabel 覆盖 14 项细因 + 2 项跳过 + 空串，未知码原样返回', () => {
    const reasons = [
      'manual_locked', 'adj_basis_mismatch', 'data_version_mismatch', 'missing_audit_run_id',
      'audit_lookup_error:boom', 'audit_run_not_formal_full_ok', 'b4_status_not_ok',
      'bad_adj_stocks_nonzero', 'skipped_events_bad_adj_nonzero', 'reason_bad_adj_nonzero',
      'reason_unverified_nonzero', 'batch_mismatch', 'batch_missing', 'unexpected_status',
      'skipped_zero', 'skipped_no_metric',
    ]
    const cjk = /[\u4e00-\u9fff]/
    for (const r of reasons) {
      const out = autoDecisionReasonLabel(r)
      expect(out, r).not.toBe('')
      expect(out, r).not.toBe(r)
      expect(cjk.test(out), r).toBe(true)
    }
    expect(autoDecisionReasonLabel('')).toBe('')
    expect(autoDecisionReasonLabel(null)).toBe('')
    expect(autoDecisionReasonLabel('brand_new_unknown_code')).toBe('brand_new_unknown_code')
  })

  it('C10 页面挂载筛选栏与 data-testid，且选择态/批量栏在候选 tab', () => {
    expect(researchSrc).toContain('CandidateFilterBar')
    expect(researchSrc).toContain('candidate-filter-bar')
    expect(researchSrc).toContain('CandidateBatchBar')
    expect(researchSrc).toContain('data-testid="candidate-filter-bar"')
    // 卡片复选框通过 deps 注入，renderCandidate 原签名保持不变
    expect(panelsSrc).toContain('batchSelected')
    expect(panelsSrc).toContain('onBatchToggle')
  })

  it('C12 状态筛选本地过滤、首屏拉全量且 loadData 带 stale guard', () => {
    const items = [
      { id: 1, status: 'proposed' },
      { id: 2, status: 'applied' },
      { id: 3, status: 'rejected' },
    ]
    expect(filterCandidates(items, { status: 'applied' }, b4MainValue).map((c) => c.id)).toEqual([2])
    expect(filterCandidates(items, { status: '' }, b4MainValue)).toHaveLength(3)
    // 源码：只保留一次 fetchResearchCandidates('') 调用，状态筛选 onChange 不再触发重拉
    const calls = researchSrc.match(/fetchResearchCandidates\(/g) || []
    expect(calls.length).toBe(1)
    expect(researchSrc).toContain("fetchResearchCandidates('')")
    expect(researchSrc).toContain('createStaleGuard')
    const statusLine = researchSrc.split('\n').find((l) => l.includes('setFilterState((prev) => ({ ...prev, status: v || \'\' }))'))
    expect(statusLine).toBeTruthy()
    expect(statusLine).not.toContain('fetchResearchCandidates')
    expect(statusLine).not.toContain('loadData')
  })
})
