// settle_auto_halt_20261211.test.jsx — §SETTLE-AUTOHALT（2026-12-11 ITEM-④）前端行为锁。
//
// 这块 UI 的失效形态不是"少一行字"，而是**让人错过一次已发生的停单**：
//  ① 后端本轮返回 auto_halted=true 时必须出现醒目横幅，并带上"撤销 N 笔在途"的具体读数——
//     owner 才知道新开仓已被摁住、要先核差异再解除 halt；
//  ② auto_halted=false（缺省、未开 settle_diff_auto_halt）时**不许**闪这张横幅，否则会把
//     "只告警没停单"误读成"已停单"，方向与事实相反；
//  ③ 历史表的「自动停单」列读的是库里的独立列 auto_halted（处置结论），true 显「已停单」、
//     false 显「—」，不许把缺席画成"已停单"。
// English: behavior locks for the settle auto-halt banner and the history auto_halted column —
// the banner must reflect the backend verdict (including the cancelled count) and must never
// appear for alert-only runs.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { settle } from './settle.js'

const baseConfig = {
  enabled: true, mode: 'auto', price_type: 'market', auto_sell: false, halted: false,
  gateway_url: 'http://127.0.0.1:8789', token_masked: '****',
  fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
  max_order_amount: 150000, daily_max_buys: 20, daily_budget_amount: 100000,
  miss_heartbeat_sec: 120, known_strategies: [], strategies: [], strategy_amounts: {},
}

// 历史行夹具：一天已停单、一天仅告警（auto_halted=false）。
const historyWithHalt = {
  ok: '1',
  diffs: [
    { day: '2026-12-10', mode: 'report_only', missing_in_local: [], extra_in_local: [], mismatch: [{ code: '600519.SH' }], fee_diff: 0, cash_diff: 88.8, auto_halted: true },
    { day: '2026-12-11', mode: 'report_only', missing_in_local: [], extra_in_local: [], mismatch: [], fee_diff: 0, cash_diff: 0, auto_halted: false },
  ],
}

const qmtSettle = vi.fn()
const fetchQMTSettleHistory = vi.fn(async () => historyWithHalt)

// 只 mock 本页真正拨到的 api：对账端点用可变实现（每个用例各自 mockImplementation），
// 其余读面给空壳，保证「横幅出不出现」只由后端返回值决定，不受别的接口波动影响。
vi.mock('../api/index.js', () => ({
  getAccount: () => 'admin',
  isAdmin: () => true,
  isForbidden: (e) => !!(e && e.status === 403),
  refreshMe: vi.fn(async () => ({ role: 'admin' })),
  fetchQMTConfig: vi.fn(async () => baseConfig),
  fetchQMTState: vi.fn(async () => ({
    enabled: true, mode: 'auto', tripped: false,
    gateway_url: 'http://127.0.0.1:8789',
    last_probe_at: '-', last_probe_ok: true, last_latency_ms: 1,
    last_report_at: '-', last_report_kind: 'heartbeat',
  })),
  fetchQMTBroker: vi.fn(async () => ({ ok: true, broker: 'qmt', broker_connected: true, xt_connected: true })),
  fetchQMTTrades: vi.fn(async () => ({})),
  fetchQMTOrders: vi.fn(async () => []),
  fetchSignalVerdicts: vi.fn(async () => ({})),
  fetchRiskGates: vi.fn(async () => ({})),
  fetchRiskCaps: vi.fn(async () => ({})),
  fetchCloseSnapshot: vi.fn(async () => ({})),
  fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
  fetchPaperState: vi.fn(async () => ({ short_book: { enabled: false } })),
  fetchQMTSettleHistory: (...a) => fetchQMTSettleHistory(...a),
  qmtSettle: (...a) => qmtSettle(...a),
  switchQMTBroker: vi.fn(async () => ({})),
  updateQMTConfig: vi.fn(async () => ({})),
}))

import Quant from '../pages/Quant.jsx'
import { MemoryRouter } from 'react-router-dom'

describe('§SETTLE-AUTOHALT 对账自动停单横幅与历史列', () => {
  beforeEach(() => {
    qmtSettle.mockReset()
    fetchQMTSettleHistory.mockClear()
    fetchQMTSettleHistory.mockImplementation(async () => historyWithHalt)
  })

  it('历史表按库内 auto_halted 列区分「已停单」与「—」', async () => {
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    // 一天已停单、一天仅告警：列上必须分别出现，且「已停单」只出现一次
    expect(screen.getAllByText('已停单').length).toBe(1)
    expect(screen.getByText('2026-12-10')).toBeTruthy()
    expect(screen.getByText('2026-12-11')).toBeTruthy()
  })

  it('本轮 auto_halted=true 时出现横幅并带上撤销笔数', async () => {
    qmtSettle.mockImplementation(async () => ({
      ok: '1', day: '2026-12-11', mode: 'report_only', verified: true, outcome: 'verified',
      diff: { day: '2026-12-11', missing_in_local: [{ code: '600519.SH' }], extra_in_local: [], mismatch: [], fee_diff: 0, cash_diff: 120 },
      auto_halted: true, auto_cancelled: 2,
    }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    fireEvent.click(screen.getByRole('button', { name: /立即对账/ }))
    await settle()

    const banner = screen.getByTestId('settle-auto-halt-banner')
    expect(banner.textContent).toMatch(/自动停单/)
    expect(banner.textContent).toMatch(/撤销 2 笔/)
  })

  it('本轮 auto_halted=false（仅告警）时不许出现横幅', async () => {
    qmtSettle.mockImplementation(async () => ({
      ok: '1', day: '2026-12-11', mode: 'report_only', verified: true, outcome: 'verified',
      diff: { day: '2026-12-11', missing_in_local: [], extra_in_local: [], mismatch: [], fee_diff: 0, cash_diff: 0 },
      auto_halted: false, auto_cancelled: 0,
    }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    fireEvent.click(screen.getByRole('button', { name: /立即对账/ }))
    await settle()

    expect(screen.queryByTestId('settle-auto-halt-banner')).toBeNull()
  })
})
