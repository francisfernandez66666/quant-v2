// research_mte_badges.test.jsx §TQ-MTE-CONTROL（2026-12-30）：多重检验证据徽标。
// 旧证据显示「未校验」，新证据显示三徽标，缺字段不画 0。
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { MTEEvidenceBadges, mteEvidenceView } from '../pages/ResearchPanels.jsx'

afterEach(() => cleanup())

describe('§TQ-MTE-CONTROL 证据徽标', () => {
  it('旧证据/缺字段显示未校验且不画 0', () => {
    render(<MTEEvidenceBadges evidence={null} />)
    expect(screen.getByTestId('mte-evidence-badges').textContent).toContain('未校验')
    expect(screen.getByTestId('mte-evidence-badges').textContent).not.toMatch(/N_eff=0(\.00)?$/)
    expect(mteEvidenceView({ n_eff: 0 }).mteChecked).toBe(false)
  })

  it('新证据三徽标与密封 OOS 读数', () => {
    const ev = { n_eff: 4.25, high_water_bar: 2.31, mte_checked: true, sealed_evaluated: true }
    render(<MTEEvidenceBadges evidence={JSON.stringify(ev)} />)
    const txt = screen.getByTestId('mte-evidence-badges').textContent
    expect(txt).toContain('多重检验已校验')
    expect(txt).toContain('N_eff=4.25')
    expect(txt).toContain('2.310')
    expect(mteEvidenceView(ev).sealedEvaluated).toBe(true)
  })
})
