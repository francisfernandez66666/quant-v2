// research_auto_decision.test.jsx — §AUTO-ADJUDICATE（2026-12-26）自动裁决只读展示与人工审批保留。
//
// 断言：
//  ① autoDecisionView 对 auto_approved / auto_rejected / skipped_* / manual 的文案映射；
//  ② AutoDecisionNote 只读渲染 B4 数据版本/主指标/坏复权计数，缺字段不崩；
//  ③ 人工审批按钮（审批并应用/驳回）保留，未被自动裁决替代；
//  ④ 自动裁决展示源码不含写请求。
import { describe, it, expect } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { render, screen } from '@testing-library/react'
import { autoDecisionView, AutoDecisionNote, autoDecisionReasonLabel } from '../pages/ResearchPanels.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const panels = fs.readFileSync(path.join(here, '..', 'pages', 'ResearchPanels.jsx'), 'utf8')
const research = fs.readFileSync(path.join(here, '..', 'pages', 'Research.jsx'), 'utf8')

describe('§AUTO-ADJUDICATE 前端只读展示', () => {
  it('autoDecisionView 映射自动通过/自动驳回/跳过/人工锁定', () => {
    expect(autoDecisionView({ auto_decision: 'auto_approved' }).label).toContain('自动通过')
    expect(autoDecisionView({ auto_decision: 'auto_rejected' }).label).toContain('自动驳回')
    expect(autoDecisionView({ auto_decision: 'skipped_zero' }).label).toContain('==0')
    expect(autoDecisionView({ auto_decision: 'skipped_no_metric' }).label).toContain('缺指标')
    expect(autoDecisionView({ auto_decision: 'auto_approved', decision_source: 'manual' }).label).toContain('人工已裁决')
    expect(autoDecisionView({ auto_decision: 'auto_approved', manual_decided_at: '2026-12-26 10:00:00' }).label).toContain('人工已裁决')
  })

  it('§CAND-AUDIT-DETAIL 非 factor 显式标注不适用 B4，不再混进缺指标文案', () => {
    const pattern = autoDecisionView({ kind: 'pattern', b4_applicable: false, auto_decision: 'skipped_no_metric' })
    expect(pattern.label).toContain('按 t/DSR 裁决')
    expect(pattern.label).not.toContain('缺指标')
    const depth = autoDecisionView({ kind: 'depth', b4_applicable: false, auto_decision: 'skipped_no_metric' })
    expect(depth.label).toContain('不适用 B4')
    expect(depth.label).toContain('无核心指标')
    const approved = autoDecisionView({ kind: 'pattern', b4_applicable: false, auto_decision: 'auto_approved' })
    expect(approved.label).toContain('核心指标达标')
    // 老响应缺 b4_applicable 时按 kind 兜底：factor 仍走 B4 文案
    const factor = autoDecisionView({ kind: 'factor', auto_decision: 'skipped_no_metric' })
    expect(factor.label).toContain('缺指标')
  })

  it('AutoDecisionNote 展示细因中文提示与原始枚举', () => {
    render(
      <AutoDecisionNote
        candidate={{ auto_decision: 'skipped_ineligible', auto_decision_reason: 'adj_basis_mismatch' }}
        p={{}}
      />,
    )
    const note = screen.getByTestId('auto-decision-note')
    expect(note.textContent).toContain('口径不匹配')
    expect(note.textContent).toContain('adj_basis_mismatch')
    expect(autoDecisionReasonLabel('bad_adj_stocks_nonzero')).toContain('坏复权股')
  })

  it('AutoDecisionNote 展示 B4 主指标、数据版本、horizon 与坏复权计数', () => {
    render(
      <AutoDecisionNote
        candidate={{
          auto_decision: 'auto_approved',
          decision_source: 'auto',
          b4_data_version: 'dv-20261226',
          b4_status: 'ok',
          b4_horizon: 5,
          avg_excess: 0.042,
          b4_bad_adj_stocks: 2,
          b4_skipped_events_bad_adj: 1,
        }}
        p={{
          fmtExcess: (v) => (v === null || v === undefined ? '—' : v.toFixed(4)),
          b4Excess: () => 0.042,
        }}
      />,
    )
    const note = screen.getByTestId('auto-decision-note')
    expect(note.textContent).toContain('自动通过（B4 > 0）')
    expect(note.textContent).toContain('dv-20261226')
    expect(note.textContent).toContain('0.0420')
    expect(note.textContent).toContain('5')
    expect(note.textContent).toContain('2')
  })

  it('AutoDecisionNote 旧响应缺字段全部占位不崩，全空时不渲染', () => {
    const { container } = render(<AutoDecisionNote candidate={{}} p={{}} />)
    expect(container.firstChild).toBeNull()

    render(<AutoDecisionNote candidate={{ auto_decision: 'auto_rejected', avg_excess: -0.01 }} p={{}} />)
    expect(screen.getByTestId('auto-decision-note').textContent).toContain('自动驳回（B4 < 0）')
  })

  it('人工审批与驳回按钮保留，且自动裁决模块无写请求', () => {
    expect(panels).toContain('审批并应用')
    expect(panels).toContain('驳回')
    expect(research).toContain('doApprove')
    expect(research).toContain('doReject')
    const start = panels.indexOf('export function AutoDecisionNote')
    const end = panels.indexOf('export function renderCandidate')
    const slice = start >= 0 ? panels.slice(start, end > start ? end : start + 4000) : ''
    expect(slice).not.toMatch(/method:\s*['"](POST|PUT|DELETE)['"]/)
    expect(slice).not.toMatch(/api\.\w+\(/)
  })
})
