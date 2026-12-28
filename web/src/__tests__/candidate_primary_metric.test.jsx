// candidate_primary_metric.test.jsx — §NONFACTOR-CORE-METRIC（§445 C11）主指标块平级展示。
//
// 断言：
//  ① factor 分支保留 data-testid="b4-primary-metric"/"b4-primary-value"；
//  ② 非 factor 分支输出 data-testid="nonfactor-primary-metric"/"nonfactor-primary-value"；
//  ③ 两个主块都在 renderCandidate 的 factor/pattern 等所有分支之前渲染，且同规格大号样式。
import { describe, it, expect, afterEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { render, screen, cleanup } from '@testing-library/react'
import { B4PrimaryMetric, CandidatePrimaryMetric } from '../pages/ResearchPanels.jsx'
import { fmtExcess, signColor } from '../pages/ResearchHelpers.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const panels = fs.readFileSync(path.join(here, '..', 'pages', 'ResearchPanels.jsx'), 'utf8')

afterEach(() => cleanup())

describe('§NONFACTOR-CORE-METRIC 主指标块平级展示', () => {
  it('factor 分支保留 B4 主块 testid，非 factor 不渲染 B4 主块', () => {
    render(<B4PrimaryMetric candidate={{ kind: 'factor', b4_status: 'ok', avg_excess: 0.042 }} p={{ fmtExcess, signColor }} />)
    expect(screen.getByTestId('b4-primary-metric')).toBeTruthy()
    expect(screen.getByTestId('b4-primary-value').textContent).toBe('+4.20%')
    cleanup()
    render(<CandidatePrimaryMetric candidate={{ kind: 'factor', avg_excess: 0.042 }} p={{ fmtExcess, signColor }} />)
    expect(screen.queryByTestId('nonfactor-primary-metric')).toBeNull()
  })

  it('非 factor 分支输出 t_oos/DSR_oos 主块与阈值文案', () => {
    render(
      <CandidatePrimaryMetric
        candidate={{ kind: 'pattern', evidence: { t_oos: 3.6, dsr_oos: 0.97, n_oos: 80 } }}
        p={{ fmtExcess, signColor }}
      />,
    )
    const box = screen.getByTestId('nonfactor-primary-metric')
    expect(box.textContent).toContain('t_oos / DSR_oos')
    expect(box.textContent).toContain('t_oos≥3.0 且 DSR_oos≥0.95 → 自动裁决通过')
    expect(screen.getByTestId('nonfactor-primary-value').textContent).toContain('t=3.60')
    cleanup()
    render(<CandidatePrimaryMetric candidate={{ kind: 'depth' }} p={{ fmtExcess, signColor }} />)
    expect(screen.getByTestId('nonfactor-primary-metric').textContent).toContain('不适用 B4')
  })

  it('顶层透传的 t_oos/dsr_oos/n_oos 也能驱动主指标块（API 证据透传兼容）', () => {
    render(
      <CandidatePrimaryMetric
        candidate={{ kind: 'pattern', t_oos: 3.6, dsr_oos: 0.97, n_oos: 80 }}
        p={{ fmtExcess, signColor }}
      />,
    )
    const box = screen.getByTestId('nonfactor-primary-metric')
    expect(screen.getByTestId('nonfactor-primary-value').textContent).toContain('t=3.60')
    expect(box.textContent).toContain('DSR_oos 0.97')
    expect(box.textContent).toContain('N_oos 80')
    cleanup()
  })

  it('两个主块都在 renderCandidate 所有分支之前，且同规格大号样式', () => {
    const rcStart = panels.indexOf('export function renderCandidate(c, p) {')
    expect(rcStart).toBeGreaterThan(0)
    const rc = panels.slice(rcStart)
    const posB4 = rc.indexOf('<B4PrimaryMetric candidate={c} p={p} />')
    const posNF = rc.indexOf('<CandidatePrimaryMetric candidate={c} p={p} />')
    expect(posB4).toBeGreaterThan(0)
    expect(posNF).toBeGreaterThan(posB4)
    expect(posNF).toBeLessThan(rc.indexOf("{c.kind === 'factor' ? ("))
    expect(posNF).toBeLessThan(rc.indexOf(") : c.kind === 'pattern' ? ("))
    // 同规格大号主数字：fontSize 30 / fontWeight 800
    const b4Val = panels.indexOf('data-testid="b4-primary-value"')
    const nfVal = panels.indexOf('data-testid="nonfactor-primary-value"')
    expect(b4Val).toBeGreaterThan(0)
    expect(nfVal).toBeGreaterThan(0)
    const styleOf = (pos) => panels.slice(pos, pos + 200)
    expect(styleOf(b4Val)).toContain('fontSize: 30')
    expect(styleOf(b4Val)).toContain('fontWeight: 800')
    expect(styleOf(nfVal)).toContain('fontSize: 30')
    expect(styleOf(nfVal)).toContain('fontWeight: 800')
  })
})
