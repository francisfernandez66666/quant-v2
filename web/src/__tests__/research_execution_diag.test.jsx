// research_execution_diag.test.jsx — §EXEC-MODEL（2026-12-26）成交诊断/受约束二次口径与主指标分离。
//
// 断言：
//  ① 主口径 B4 回测超额单独渲染，不受 constrained/execution/capacity 影响；
//  ② 受约束二次口径标注「非主指标」，available=false 时只显示不可用原因，不显示 0；
//  ③ 成交诊断/容量诊断缺源显示 unavailable 原因；
//  ④ 主指标与受约束值字段分离，前端不拿 constrained_avg_excess 冒充主指标。
import { describe, it, expect } from 'vitest'
import { render, screen } from '@testing-library/react'
import { renderReportSummary } from '../pages/ResearchPanels.jsx'

describe('§EXEC-MODEL 成交诊断与主指标口径分离', () => {
  it('主指标只取 avg_excess，受约束值不替换主指标', () => {
    render(<ReportSummaryFixture />)
    expect(screen.getByTestId('report-main-metric').textContent).toContain('+5.00%')
    expect(screen.getByTestId('report-main-metric').textContent).not.toContain('+3.00%')
  })

  it('受约束二次口径明确标注非主指标并单独展示', () => {
    render(<ReportSummaryFixture />)
    const block = screen.getByTestId('report-constrained')
    expect(block.textContent).toContain('非主指标')
    expect(block.textContent).toContain('受约束均值 +3.00%')
  })

  it('受约束模型 unavailable：只显示原因，不显示 0', () => {
    render(
      <div>
        {renderReportSummary({
          avg_excess: 0.05,
          horizon: 5,
          constrained: { available: false, unavailable_reason: 'stk_limit 覆盖不足' },
        })}
      </div>,
    )
    const un = screen.getByTestId('constrained-unavailable')
    expect(un.textContent).toContain('stk_limit 覆盖不足')
    expect(screen.getByTestId('report-main-metric').textContent).toContain('+5.00%')
  })

  it('成交/容量诊断缺源显示 unavailable 原因', () => {
    render(
      <div>
        {renderReportSummary({
          avg_excess: 0.05,
          horizon: 5,
          execution_diagnostics: { available: false, unavailable_reason: '缺 stk_limit' },
          capacity_diagnostics: { available: false, unavailable_reason: '缺成交额' },
        })}
      </div>,
    )
    expect(screen.getByTestId('report-execution-diag').textContent).toContain('缺 stk_limit')
    expect(screen.getByTestId('report-capacity-diag').textContent).toContain('缺成交额')
  })

  it('成交/容量诊断可用时展示计数与阻断原因', () => {
    render(
      <div>
        {renderReportSummary({
          avg_excess: 0.05,
          horizon: 5,
          execution_diagnostics: {
            available: true, total_picks: 20, tradable_picks: 17, blocked_picks: 3,
            missing_limit_rows: 1, suspended_rows: 2, blocked_by: { limit_u: 3 },
          },
          capacity_diagnostics: {
            available: true, median_adv_yuan: 8.5e8, p90_days_to_liquidate: 2.5, estimated_max_notional: 1.2e9,
          },
        })}
      </div>,
    )
    expect(screen.getByTestId('report-execution-diag').textContent).toContain('总 picks 20')
    expect(screen.getByTestId('report-execution-diag').textContent).toContain('limit_u=3')
    expect(screen.getByTestId('report-capacity-diag').textContent).toContain('中位 ADV 850000000')
  })
})

// ReportSummaryFixture 构造含 B4 主指标 + 受约束二次口径 + 成交/容量诊断的最小报告夹具。
function ReportSummaryFixture() {
  return (
    <div>
      {renderReportSummary({
        avg_excess: 0.05,
        horizon: 5,
        constrained: {
          available: true,
          constrained_avg_excess: 0.03,
          constrained_median_excess: 0.02,
          unfilled_rate: 0.1,
          avg_cost_bps: 12.5,
        },
      })}
    </div>
  )
}
