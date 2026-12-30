// research_spec_curve.test.jsx §TQ-SPEC-CURVE（2026-12-30）：全规格分布而非单一冠军。
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { SpecCurvePanel, specCurveView, renderReportSummary } from '../pages/ResearchPanels.jsx'

afterEach(() => cleanup())

describe('§TQ-SPEC-CURVE 规格曲线分布', () => {
  it('全规格展示中位数/IQR/正占比与平台区', () => {
    const curve = {
      expected_count: 32, evaluated_count: 32, unavailable_count: 0, missing_count: 0,
      positive_share: 0.5, median_sharpe: 0.42, iqr_sharpe: 0.31, best_sharpe: 2.1,
      plateau_ok: true, plateau_note: 'ok',
    }
    render(<SpecCurvePanel curve={curve} ok={true} />)
    const txt = screen.getByTestId('spec-curve-panel').textContent
    expect(txt).toContain('0.420')
    expect(txt).toContain('0.310')
    expect(txt).toContain('50.0%')
    expect(txt).toContain('平台区 ok')
    expect(specCurveView(curve, true).complete).toBe(true)
  })

  it('缺规格显示规格不全，报告摘要亦渲染分布段', () => {
    render(<SpecCurvePanel curve={{ expected_count: 32, missing_count: 1 }} ok={false} />)
    expect(screen.getByTestId('spec-curve-incomplete').textContent).toContain('规格不全')
    cleanup()
    render(<div>{renderReportSummary({ spec_curve: { expected_count: 2, missing_count: 0, median_sharpe: 0.2, iqr_sharpe: 0.1, positive_share: 0.5, plateau_note: 'not_applicable' }, spec_curve_ok: true })}</div>)
    expect(screen.getByTestId('spec-curve-panel').textContent).toContain('中位 Sharpe')
  })
})
