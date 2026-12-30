// positions_risk_report.test.jsx §TQ-RISKMODEL（2026-12-30）：账号级只读风险日报。
import { describe, it, expect, afterEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { render, screen, cleanup } from '@testing-library/react'
import { PortfolioRiskPanel, portfolioRiskView } from '../pages/PositionsTopquant20261230.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const positions = fs.readFileSync(path.join(here, '..', 'pages', 'Positions.jsx'), 'utf8')
const apiResearch = fs.readFileSync(path.join(here, '..', 'api', 'research.js'), 'utf8')

afterEach(() => cleanup())

describe('§TQ-RISKMODEL 组合风险日报', () => {
  it('缺样本显示样本不足·未评估，不画 0', () => {
    render(<PortfolioRiskPanel report={{ available: false, scope: 'account', as_of: '20261230' }} />)
    const txt = screen.getByTestId('positions-risk-report').textContent
    expect(txt).toContain('样本不足·未评估')
    expect(txt).not.toMatch(/pred_vol|CVaR95 0/)
    expect(portfolioRiskView(null).predVol).toBe(null)
  })

  it('展示 scope/as-of/input hash、预测波动/TE/CVaR95/三情景与暴露；前端仅只读接口', () => {
    const rep = {
      available: true, scope: 'account', as_of: '20261230', input_hash: 'abc123',
      pred_vol: 0.18, pred_te: 0.06, cvar95: -0.032,
      scenario_loss_2024_2: -0.08, scenario_loss_2026_7: -0.05, scenario_loss_2024_8_5: -0.09,
      nonlinear_size_exposure: 0.4, liquidity_exposure: -0.2, coverage: 0.75,
    }
    render(<PortfolioRiskPanel report={rep} />)
    const txt = screen.getByTestId('positions-risk-report').textContent
    for (const s of ['account', '20261230', 'abc123', '0.180', '0.060', '-0.032', '-0.080', '-0.050', '-0.090', '0.400', '-0.200', '75%']) {
      expect(txt).toContain(s)
    }
    expect(apiResearch).toContain("request('/api/research/portfolio-risk')")
    expect(positions).toContain('fetchPortfolioRisk()')
    expect(positions).toContain('<PortfolioRiskPanel')
  })
})
