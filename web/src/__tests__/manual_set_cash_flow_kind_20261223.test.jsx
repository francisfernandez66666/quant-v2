// manual_set_cash_flow_kind_20261223.test.jsx — 「直接改资金」flow_kind 用途选择（2026-12-23）。
//
// 口径（§3.5.1 / §4.7）：
//   · 弹窗新增 flow_kind 用途选择：'' 未分类（缺省）、external 出入金/人工调整、dividend 分红、
//     fee 手续费/税费；请求 payload 必须带 flow_kind。
//   · 未分类/手续费不调整历史业绩；出入金/人工调整/分红计入权益调整。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react'

const { state } = vi.hoisted(() => ({
  state: {
    positions: [{ ts_code: '600000.SH', name: '浦发银行', qty: 1000, cost_price: 8.5 }],
    account: { available_cash: 88000, updated_at: '2026-12-23 09:30:00' },
  },
}))

// mock 持仓/资金/改账接口，让 Positions 弹窗在测试里走完整提交流程。
vi.mock('../api/index.js', async () => {
  const actual = await vi.importActual('../api/index.js')
  return {
    ...actual,
    isAdmin: vi.fn(() => true),
    hasStrictPerm: vi.fn(() => true),
    getAccount: vi.fn(() => 'admin'),
    fetchStatus: vi.fn(async () => ({ session: 'test' })),
    setLastSession: vi.fn(),
    fetchHoldings: vi.fn(async () => ({
      holdings: [], available_balance: 100,
      total_realized_pnl: 0, total_unrealized_pnl: 0, pnl_offset: 0, total_pnl: 0,
    })),
    resetPaperPnlOffset: vi.fn(async () => ({ status: 'ok', pnl_offset: 0 })),
    updateHoldingsBalance: vi.fn(async () => ({ status: 'ok' })),
    updateHoldings: vi.fn(async () => ({ status: 'ok' })),
    fetchQMTState: vi.fn(async () => ({ enabled: true, tripped: false })),
    fetchRealPositions: vi.fn(async () => ({
      positions: state.positions,
      account: state.account,
      book_source: {
        cash: 'manual', positions: 'manual',
        cash_asof: '2026-12-23 09:30:00', positions_asof: '2026-12-23 09:30:00', taken_over_at: '',
      },
    })),
    fetchQMTTrades: vi.fn(async () => null),
    fetchRealAdvice: vi.fn(async () => ({ advices: [] })),
    executeRealAction: vi.fn(async () => ({ status: 'ok' })),
    adjustManualBook: vi.fn(async () => ({ status: 'ok', adjust: { op: 'set_cash' } })),
  }
})

import * as api from '../api/index.js'
import Positions from '../pages/Positions.jsx'

async function openSetCashDialog() {
  await screen.findByText('持仓数据截至', { exact: false })
  await waitFor(() => expect(screen.getByTestId('real-book-source')).toBeInTheDocument())
  fireEvent.click(screen.getByTestId('manual-set-cash-entry'))
  await waitFor(() => expect(screen.getByTestId('manual-set-cash-flow-kind')).toBeInTheDocument())
}

function clickVisibleDialogButton(label) {
  const ctxs = [...document.querySelectorAll('.t-dialog__ctx')]
    .filter((n) => getComputedStyle(n).display !== 'none')
  expect(ctxs.length, '必须恰好一张可见弹窗').toBe(1)
  const btn = [...ctxs[0].querySelectorAll('button')].find((b) => (b.textContent || '').includes(label))
  expect(btn, '可见弹窗里没有按钮：' + label).toBeTruthy()
  fireEvent.click(btn)
}

describe('Positions 直接改资金 flow_kind 用途选择', () => {
  beforeEach(() => {
    cleanup()
    localStorage.clear()
    vi.clearAllMocks()
  })
  afterEach(() => cleanup())

  it('缺省用途为未分类（""）且提交 payload 带 flow_kind=""，弹窗提示不调整历史业绩', async () => {
    render(<Positions />)
    await openSetCashDialog()
    const sel = screen.getByTestId('manual-set-cash-flow-kind')
    expect(sel.value).toBe('')
    expect(screen.getByTestId('manual-set-cash-dialog').textContent).toContain('未分类/手续费不调整历史业绩')
    clickVisibleDialogButton('确认改账 · 不下单')
    await waitFor(() => expect(api.adjustManualBook).toHaveBeenCalledTimes(1))
    expect(api.adjustManualBook.mock.calls[0][0]).toEqual({
      op: 'set_cash', available_cash: 88000, flow_kind: '',
    })
  })

  it.each([
    ['external', '出入金'],
    ['dividend', '分红'],
    ['fee', '手续费'],
  ])('选择 %s 用途 → payload.flow_kind="%s"', async (kind) => {
    render(<Positions />)
    await openSetCashDialog()
    const sel = screen.getByTestId('manual-set-cash-flow-kind')
    fireEvent.change(sel, { target: { value: kind } })
    await waitFor(() => expect(screen.getByTestId('manual-set-cash-flow-kind').value).toBe(kind))
    clickVisibleDialogButton('确认改账 · 不下单')
    await waitFor(() => expect(api.adjustManualBook).toHaveBeenCalledTimes(1))
    expect(api.adjustManualBook.mock.calls[0][0].op).toBe('set_cash')
    expect(api.adjustManualBook.mock.calls[0][0].flow_kind).toBe(kind)
  })

  it('重开弹窗重置回未分类，旧调用方不受影响', async () => {
    render(<Positions />)
    await openSetCashDialog()
    const sel = screen.getByTestId('manual-set-cash-flow-kind')
    fireEvent.change(sel, { target: { value: 'external' } })
    await waitFor(() => expect(screen.getByTestId('manual-set-cash-flow-kind').value).toBe('external'))
    // 关闭弹窗再打开：缺省必须仍为未分类，不静默沿用上一次 external。
    const ctx = [...document.querySelectorAll('.t-dialog__ctx')]
      .find((n) => getComputedStyle(n).display !== 'none')
    const closeBtn = [...ctx.querySelectorAll('button')].find((b) => (b.textContent || '').includes('取消'))
    expect(closeBtn).toBeTruthy()
    fireEvent.click(closeBtn)
    await waitFor(() => {
      const visible = [...document.querySelectorAll('.t-dialog__ctx')]
        .filter((n) => getComputedStyle(n).display !== 'none')
      expect(visible.length, '取消后弹窗必须不可见').toBe(0)
    })
    fireEvent.click(screen.getByTestId('manual-set-cash-entry'))
    await waitFor(() => expect(screen.getByTestId('manual-set-cash-flow-kind').value).toBe(''))
  })
})
