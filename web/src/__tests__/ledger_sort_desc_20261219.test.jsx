// ── §TRADE-LEDGER-DESC（2026-12-19）交易台账「时间倒序」 ──
//
// 需求：台账买入行 + 卖出腿拼成一张表后，按成交时间倒序（新→旧）混排，
//       而不是「买入块（倒序）+ 卖出块（正序）」两段割裂。
//
// 本文件锁三件事：
//   D1 买卖混排：D(12-07) > B(12-05) > C(12-03) > A(12-01)，不是买卖各站一队；
//   D2 时间源兜底：缺 traded_at 用 day 补零点，真·空值沉底；
//   D3 结构锁：排序发生在 ledgerDisplayRows 里（读源码），且分页 total 语义未动。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, cleanup } from '@testing-library/react'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const HERE = path.dirname(fileURLToPath(import.meta.url))

const { state } = vi.hoisted(() => ({
  state: { ledger: null },
}))

// 只替换页面真会拨的读面腿；其余走 importActual。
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
  }
})

import Positions from '../pages/Positions.jsx'
import { readPageSource } from './pageSource.js'

// 买入两笔 + 卖出腿两条，时间交错：期望 D>B>C>A（新→旧）。
const LEDGER = {
  rows: [
    { fill_id: 101, code: '000001', name: 'A早买', strategy: 'dragon', day: '2026-12-01', traded_at: '2026-12-01 09:30:00', price: 10, qty: 100, status: 'open' },
    { fill_id: 102, code: '000002', name: 'B晚买', strategy: 'dragon', day: '2026-12-05', traded_at: '2026-12-05 10:00:00', price: 11, qty: 100, status: 'open' },
  ],
  summary: [],
  total: 2,
  sell_rows: [
    { sell_fill_id: 501, buy_fill_id: 101, code: '000003', name: 'C中卖', strategy: 'dragon', day: '2026-12-03', traded_at: '2026-12-03 09:35:00', qty: 50, price: 12, close_type: 'take_profit' },
    { sell_fill_id: 502, buy_fill_id: 102, code: '000004', name: 'D晚卖', strategy: 'dragon', day: '2026-12-07', traded_at: '2026-12-07 14:00:00', qty: 50, price: 13, close_type: 'take_profit' },
  ],
  display_total: 4,
}

async function orderedCodes(n) {
  await waitFor(() => {
    expect(document.querySelectorAll('tbody tr.trade-ledger-row-buy, tbody tr.trade-ledger-row-sell').length).toBe(n)
  })
  return Array.from(document.querySelectorAll('tbody tr.trade-ledger-row-buy, tbody tr.trade-ledger-row-sell'))
    .map((tr) => (tr.textContent.match(/00000[1-4]/) || [])[0])
}

describe('§TRADE-LEDGER-DESC 时间倒序', () => {
  beforeEach(() => { state.ledger = LEDGER })
  afterEach(() => cleanup())

  it('D1 买卖混排按成交时间倒序：D>B>C>A', async () => {
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    expect(await orderedCodes(4)).toEqual(['000004', '000002', '000003', '000001'])
  })

  it('D2 缺 traded_at 用 day 兜底；真·空值沉底', async () => {
    state.ledger = {
      ...LEDGER,
      rows: [
        { fill_id: 201, code: '000001', name: 'A兜底', day: '2026-12-06', price: 10, qty: 100, status: 'open' },
        { fill_id: 202, code: '000002', name: 'B空值', price: 10, qty: 100, status: 'open' },
      ],
      sell_rows: [
        { sell_fill_id: 601, buy_fill_id: 201, code: '000003', name: 'C中', traded_at: '2026-12-07 09:35:00', close_type: 'take_profit' },
      ],
      total: 2, display_total: 3,
    }
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    // C(12-07) > A(12-06 兜底) > B(空沉底)
    expect(await orderedCodes(3)).toEqual(['000003', '000001', '000002'])
  })

  it('D2b 混合格式按真实时间排：空格 14:00 > ISO 09:35；纯时间历史行沉底', async () => {
    state.ledger = {
      ...LEDGER,
      rows: [
        { fill_id: 301, code: '000001', name: 'A晚', day: '2026-12-07', traded_at: '2026-12-07 14:00:00', price: 10, qty: 100, status: 'open' },
        { fill_id: 302, code: '000003', name: 'C纯时间', traded_at: '09:30:00', price: 10, qty: 100, status: 'open' },
      ],
      sell_rows: [
        { sell_fill_id: 701, buy_fill_id: 301, code: '000002', name: 'B早ISO', traded_at: '2026-12-07T09:35:00+08:00', close_type: 'take_profit' },
      ],
      total: 2, display_total: 3,
    }
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    expect(await orderedCodes(3)).toEqual(['000001', '000002', '000003'])
  })

  it('D3 结构锁：排序在 ledgerDisplayRows；成交时间列在位；分页 total 未动', () => {
    const src = readPageSource('Positions')
    expect(src).toMatch(/function ledgerSortTime/)
    expect(src).toMatch(/return \[\.\.\.buys, \.\.\.sells\]\.sort/)
    expect(src).toMatch(/title: '成交时间'/)
    expect(src).toMatch(/total:\s*realLedger\.displayTotal\s*\|\|\s*realLedger\.total/)
  })
})
