// ── §ORDER-ATTR / §G-2（2026-12-16）委托卡「战法」列与「手动」标签判据 ──
// 本用例钉住三件事：
//   1. 有 signal_label 的行（sys 云端派生 / 载体备注反解）在「战法」列直接显示标签；
//   2. ext: 且无标签的行＝备注里反解不出战法短码：仍标「手动」，战法列显示「未捕获」；
//   3. 载体单（ext:）一旦有标签就不再被误标成「手动」——旧判据裸 startsWith('ext:')
//      会把自动载体单全标成手动，这正是本批 G-2 修掉的形状。
// English: order card shows the strategy label column; "manual" tag is only for ext: rows
// without a derived/decoded label, never for carrier ext: rows that carry signal_label.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'

const mocks = vi.hoisted(() => ({
  message: { success: vi.fn(), warning: vi.fn(), error: vi.fn(), info: vi.fn() },
}))
vi.mock('tdesign-react', async (importOriginal) => {
  const real = await importOriginal()
  return { ...real, MessagePlugin: mocks.message }
})
vi.mock('../ui.jsx', async (importOriginal) => {
  const real = await importOriginal()
  return { ...real, confirmDialog: async () => true }
})

const carrierRow = {
  order_id: 'EX-1253', signal_id: 'ext:20261216:1253', signal_label: '双响炮·买入',
  code: '000034.SZ', side: '买入', price: 21.89, qty: 900, status: '已成',
  created_at: '2026-12-16T10:05:00+08:00',
}
const manualRow = {
  order_id: 'EX-9999', signal_id: 'ext:20261216:9999', signal_label: '',
  code: '600000.SH', side: '买入', price: 10, qty: 100, status: '已报',
  created_at: '2026-12-16T10:06:00+08:00',
}
const sysRow = {
  order_id: 'SYS-1', signal_id: 'buy:600000.SH:dragon:20261216', signal_label: '龙头·买入',
  code: '600000.SH', side: '买入', price: 10, qty: 100, status: '已报',
  created_at: '2026-12-16T10:07:00+08:00',
}

// 统一 mock 后端接口：三个夹具行覆盖载体单（有标签）、手动单（ext 无标签）、sys 行（后端派生标签）。
vi.mock('../api/index.js', () => ({
  getAccount: () => 'admin',
  isAdmin: () => true,
  isForbidden: (e) => !!(e && e.status === 403),
  fetchQMTConfig: vi.fn(async () => ({
    enabled: true, mode: 'manual', price_type: 'market', auto_sell: false, halted: false,
    gateway_url: 'http://127.0.0.1:18789', token_masked: '****',
    fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
    daily_max_buys: 20, daily_budget_amount: 100000, miss_heartbeat_sec: 120,
    known_strategies: [], strategies: [], strategy_amounts: {},
  })),
  fetchQMTState: vi.fn(async () => ({ enabled: true, mode: 'manual', tripped: false, gateway_url: 'http://127.0.0.1:18789' })),
  fetchQMTBroker: vi.fn(async () => ({ ok: true, broker: 'xt', xt_connected: true, queued_connected: false })),
  fetchQMTTrades: vi.fn(async () => ({})),
  fetchQMTOrders: vi.fn(async () => ([{ ...carrierRow }, { ...manualRow }, { ...sysRow }])),
  fetchQMTSettleHistory: vi.fn(async () => ({ ok: '1', diffs: [] })),
  fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
  fetchPaperState: vi.fn(async () => ({ short_book: { enabled: false } })),
  switchQMTBroker: vi.fn(async () => ({})),
  updateQMTConfig: vi.fn(async () => ({})),
  qmtCancel: vi.fn(async () => ({ ok: '1', status: '撤单中', order_id: 'EX-9999' })),
}))

import Quant from '../pages/Quant.jsx'
import { MemoryRouter } from 'react-router-dom'

describe('Quant 页委托卡「战法」列与「手动」判据（§ORDER-ATTR / §G-2）', () => {
  beforeEach(() => {
    mocks.message.success.mockClear()
  })

  it('战法列显示标签，且只给无标签的 ext: 行标「手动」/「未捕获」', async () => {
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await waitFor(() => expect(screen.getByText('当日委托')).toBeInTheDocument())

    expect(await screen.findByText('EX-1253')).toBeInTheDocument()
    expect(screen.getByText('EX-9999')).toBeInTheDocument()
    expect(screen.getByText('SYS-1')).toBeInTheDocument()

    // 表头「战法」列存在
    expect(screen.getByText('战法')).toBeInTheDocument()
    // 两类有标签的行都显示标签；载体单有标签时不得再被标成「手动」
    expect(screen.getByText('双响炮·买入')).toBeInTheDocument()
    expect(screen.getByText('龙头·买入')).toBeInTheDocument()
    // 唯一一枚「手动」只属于无标签的 ext: 行；它同时在战法列显示「未捕获」
    expect(screen.getAllByText('手动').length).toBe(1)
    expect(screen.getAllByText('未捕获').length).toBe(1)
  })
})
