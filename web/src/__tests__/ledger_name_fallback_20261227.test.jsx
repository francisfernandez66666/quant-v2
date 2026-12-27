// ── §TRADE-LEDGER-NAME 交易台账名称列：行内名称优先，历史空名称走 /api/stock/names 只读旁证 ──
//
// 锁三件事：
//   N1 有 name 的台账行直接显示，不把该代码塞进旁证查询；
//   N2 历史空 name 的买入/卖出腿按代码批量问一次 /api/stock/names，命中显示名称；
//   N3 查不到的代码显示「—」，不显示空串/undefined；旁证失败不牵动台账主链路。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, cleanup } from '@testing-library/react'

const { state } = vi.hoisted(() => ({
  state: { ledger: null },
}))

// 中文：mock 台账依赖的只读 API，隔离旁证名称查询与持仓副作用。
vi.mock('../api/index.js', async () => {
  const actual = await vi.importActual('../api/index.js')
  return {
    ...actual,
    isAdmin: vi.fn(() => true),
    fetchStatus: vi.fn(async () => ({ session: 'test' })),
    setLastSession: vi.fn(),
    fetchHoldings: vi.fn(async () => ({
      holdings: [], available_balance: 100,
      total_realized_pnl: 0, total_unrealized_pnl: 0,
      pnl_offset: 0, total_pnl: 0,
    })),
    resetPaperPnlOffset: vi.fn(async () => ({ status: 'ok', pnl_offset: 0 })),
    updateHoldingsBalance: vi.fn(async () => ({ status: 'ok' })),
    updateHoldings: vi.fn(async () => ({ status: 'ok' })),
    fetchQMTState: vi.fn(async () => ({ enabled: true, tripped: false })),
    fetchRealPositions: vi.fn(async () => ({
      positions: [],
      account: { available_cash: 0, total_asset: 0, market_value: 0, updated_at: '' },
      book_source: { cash: 'counter', positions: 'counter' },
      counter_frame_at: '', counter_frozen: false,
    })),
    fetchQMTTrades: vi.fn(async () => null),
    fetchRealAdvice: vi.fn(async () => ({ advices: [] })),
    fetchTradeResults: vi.fn(async () => state.ledger),
    fetchStockNames: vi.fn(async (codes) => {
      const names = {}
      ;(codes || []).forEach((c) => {
        if (c === '600000.SH') names[c] = '浦发银行'
        if (c === '000001.SZ') names[c] = '平安银行'
      })
      return { names }
    }),
  }
})

import Positions from '../pages/Positions.jsx'
import * as api from '../api/index.js'

const LEDGER = {
  rows: [
    { fill_id: 101, code: '600519.SH', name: '贵州茅台', strategy: 'dragon', day: '2026-12-01', traded_at: '2026-12-01 09:30:00', price: 10, qty: 100, status: 'open' },
    { fill_id: 102, code: '600000.SH', name: '', strategy: 'dragon', day: '2026-12-02', traded_at: '2026-12-02 09:30:00', price: 9, qty: 100, status: 'open' },
    { fill_id: 103, code: '999999.SZ', name: '', strategy: 'dragon', day: '2026-12-03', traded_at: '2026-12-03 09:30:00', price: 8, qty: 100, status: 'open' },
  ],
  summary: [],
  total: 3,
  sell_rows: [
    { sell_fill_id: 501, buy_fill_id: 101, code: '000001.SZ', name: '', strategy: 'dragon', day: '2026-12-04', traded_at: '2026-12-04 09:35:00', qty: 50, price: 12, close_type: 'take_profit' },
  ],
  display_total: 4,
}

describe('§TRADE-LEDGER-NAME 台账名称列旁证兜底', () => {
  beforeEach(() => {
    state.ledger = LEDGER
    vi.clearAllMocks()
  })
  afterEach(() => cleanup())

  it('N1/N2/N3 行内名称优先，空名称按代码批量旁证，查不到显示「—」', async () => {
    render(<Positions />)
    await waitFor(() => {
      expect(document.querySelectorAll('tbody tr.trade-ledger-row-buy, tbody tr.trade-ledger-row-sell').length).toBe(4)
    })
    await waitFor(() => {
      expect(screen.getAllByText('浦发银行').length).toBeGreaterThan(0)
      expect(screen.getAllByText('平安银行').length).toBeGreaterThan(0)
    })
    expect(api.fetchStockNames).toHaveBeenCalledTimes(1)
    const codes = api.fetchStockNames.mock.calls[0][0]
    expect(Array.from(new Set(codes)).sort()).toEqual(['000001.SZ', '600000.SH', '999999.SZ'])
    expect(codes, '已有名称的代码不得再问旁证').not.toContain('600519.SH')
    const unknownRow = screen.getAllByText('999999.SZ')[0].closest('tr')
    expect(unknownRow.textContent).toContain('—')
    expect(unknownRow.textContent).not.toContain('undefined')
  })

  it('N3 旁证失败时台账照常渲染，名称列退化为「—」', async () => {
    api.fetchStockNames.mockRejectedValueOnce(new Error('boom'))
    render(<Positions />)
    await waitFor(() => {
      expect(document.querySelectorAll('tbody tr.trade-ledger-row-buy, tbody tr.trade-ledger-row-sell').length).toBe(4)
    })
    expect(screen.getAllByText('贵州茅台').length).toBeGreaterThan(0)
    expect(screen.getAllByText('600000.SH').length).toBeGreaterThan(0)
  })
})
