// positions_tca_extended.test.jsx §TQ-TCA（2026-12-30）：扩展 TCA 缺数不画 0bp。
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { ExtendedTCAPanel, extendedTCAView } from '../pages/PositionsTopquant20261230.jsx'

afterEach(() => cleanup())

describe('§TQ-TCA 扩展 TCA 卡片', () => {
  it('Stage A 缺快照时显示样本不足，不显示 0bp', () => {
    render(<ExtendedTCAPanel tca={{ priced: 0, skipped: 3, extended: { stage: 'A', signal_price_bps: null } }} />)
    const txt = screen.getByTestId('positions-tca-extended').textContent
    expect(txt).toContain('样本不足')
    expect(txt).not.toMatch(/0bp/)
    expect(extendedTCAView({}).arrivalBps).toBe(null)
  })

  it('有快照字段时展示真实 bp 读数', () => {
    render(<ExtendedTCAPanel tca={{ priced: 2, skipped: 0, extended: { signal_price_bps: 3.5, markout_30s_bps: -1.2 } }} />)
    const txt = screen.getByTestId('positions-tca-extended').textContent
    expect(txt).toContain('3.500bp')
    expect(txt).toContain('-1.200bp')
  })
})
