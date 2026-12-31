// fill_identity_and_side_color_20261231.test.jsx — §P1-UI-FILL-ORDER-KEY / §P2-UI-UNVERIFIED-SIDE-COLOR。
import { describe, it, expect } from 'vitest'
import { fillRowKey, fillSideColor } from '../pages/Quant.jsx'

describe('成交级行身份与方向三态配色', () => {
  it('同一委托多笔部分成交拥有不同行键，不再被 order_id 吞掉', () => {
    const a = { id: 11, trade_id: 'T-1', order_id: 'O-1', code: '600519.SH', traded_at: '2026-12-31T10:00:00', price: 10, qty: 100 }
    const b = { id: 12, trade_id: 'T-2', order_id: 'O-1', code: '600519.SH', traded_at: '2026-12-31T10:00:01', price: 10, qty: 100 }
    expect(fillRowKey(a)).toBe('trade:T-1')
    expect(fillRowKey(b)).toBe('trade:T-2')
    expect(fillRowKey(a)).not.toBe(fillRowKey(b))
    // 无 trade_id 时退到 fills.id，仍不按 order_id 合并。
    expect(fillRowKey({ id: 9, order_id: 'O-1' })).toBe('fill:9')
    expect(fillRowKey({ code: '600519.SH', traded_at: '2026-12-31T10:00:00', price: 10, qty: 100, order_id: 'O-1' }))
      .toContain('composite:')
    expect(fillRowKey(null)).toBe('')
  })

  it('待核对方向与买/卖配色分离', () => {
    expect(fillSideColor('买入')).toBe('var(--app-up)')
    expect(fillSideColor('卖出')).toBe('var(--app-down)')
    expect(fillSideColor('待核对')).not.toBe('var(--app-down)')
    expect(fillSideColor('待核对')).not.toBe('var(--app-up)')
  })
})
