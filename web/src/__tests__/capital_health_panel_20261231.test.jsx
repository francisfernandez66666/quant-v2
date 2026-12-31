// capital_health_panel_20261231.test.jsx — §CAPITAL-TURNOVER-OBS 前端只读卡片锁。
import { describe, it, expect } from 'vitest'
import { render, screen } from '@testing-library/react'
import { capitalHealthView, CapitalHealthPanel } from '../pages/PositionsTopquant20261230.jsx'

describe('capitalHealthView', () => {
  it('缺数一律 null / —，绝不画 0', () => {
    const v = capitalHealthView({ available: true, holding_ages: [], turnover_20_session: null })
    expect(v.turnover20).toBeNull()
    expect(v.medianAge).toBeNull()
    expect(v.maxAge).toBeNull()
    expect(v.heatLines).toEqual([])
    render(<CapitalHealthPanel report={{ available: true, day: '20261231', turnover_20_session: null, turnover_skip_reason: 'checkpoint_or_eod_absent' }} />)
    expect(screen.getByTestId('positions-capital-health').textContent).toContain('—')
    expect(screen.getByTestId('capital-health-unavailable').textContent).toContain('checkpoint_or_eod_absent')
  })

  it('有数时展示真实交易龄与周转率', () => {
    const v = capitalHealthView({
      available: true, day: '20261231', turnover_20_session: 1.42,
      holding_ages: [
        { code: '000513', hold_sessions: 7, calendar_complete: true },
        { code: '600519', hold_sessions: 12, calendar_complete: true },
      ],
      signal_heat: { lines: ['SIGNAL_HEAT v=1 day=20261231 sym=000513'] },
    })
    expect(v.turnover20).toBe(1.42)
    expect(v.medianAge).toBe(7)
    expect(v.maxAge).toBe(12)
    expect(v.heatLines).toHaveLength(1)
  })
})
