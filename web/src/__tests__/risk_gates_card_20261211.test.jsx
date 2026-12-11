// risk_gates_card_20261211.test.jsx — §RISK-GATES-EXPLICIT（2026-12-11 ITEM-②）风控卡读数行行为锁。
//
// 这一行的失效形态不是"少一句话"，而是**把"今天没拦过"画成"拦了 0 次"**：
//  ① 后端给了 top_gate（当日命中次数最高的闸）时必须上屏，并带上次数与最后一次原因；
//  ② 后端没给（当日零命中 / 老版本后端 / 接口未返回）时**整行不渲染**——
//     空态画成 0 会让人以为"闸配了但从不生效"，与事实相反；
//  ③ 读数直接取后端聚合值，前端不许自己按 gates 数组再算一遍 top（两套口径必然漂）。
// English: behavior locks for the "which gate blocked most today" readout row — it must render
// the backend's aggregated top_gate verbatim and must be absent (not zero) when there is none.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import { settle } from './settle.js'

const baseConfig = {
  enabled: true, mode: 'auto', price_type: 'market', auto_sell: false, halted: false,
  gateway_url: 'http://127.0.0.1:8789', token_masked: '****',
  fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
  max_order_amount: 150000, daily_max_buys: 20, daily_budget_amount: 100000,
  miss_heartbeat_sec: 120, known_strategies: [], strategies: [], strategy_amounts: {},
}

// 风控卡夹具：一条命中记录 + 后端聚合出的 top_gate。
const gatesWithTop = {
  day: '2026-12-11', time: '14:30:00',
  gates: [{ user_id: 'admin', gate: 'stale_quote', hits: 7, last_reason: '行情 12s 未更新' }],
  switches: { any_enabled: true },
  disabled_gates: [], gates_config_unset: false,
  top_gate: { gate: 'stale_quote', hits: 7, reason: '行情 12s 未更新' },
  all_gates: ['side_unknown', 'st', 'stale_quote'],
}

// 同一张卡但当日零命中：后端不给 top_gate（不是给一个 hits=0 的对象）。
const gatesNoTop = {
  day: '2026-12-11', time: '14:30:00',
  gates: [], switches: { any_enabled: true },
  disabled_gates: [], gates_config_unset: false,
  top_gate: null, all_gates: ['side_unknown', 'st', 'stale_quote'],
}

let gatesPayload = gatesWithTop

// 只 mock 本页真正拨到的 api（Quant 页把风控卡挂在同一条轮询链上）：
// fetchRiskGates 返回的 payload 由每个用例改 `gatesPayload` 决定，其余接口给空壳，
// 让「有没有 top_gate」成为本文件唯一的变量。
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
  fetchRiskGates: vi.fn(async () => gatesPayload),
  fetchRiskCaps: vi.fn(async () => ({})),
  fetchCloseSnapshot: vi.fn(async () => ({})),
  fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
  fetchPaperState: vi.fn(async () => ({ short_book: { enabled: false } })),
  fetchQMTSettleHistory: vi.fn(async () => ({ ok: '1', diffs: [] })),
  qmtSettle: vi.fn(async () => ({})),
  switchQMTBroker: vi.fn(async () => ({})),
  updateQMTConfig: vi.fn(async () => ({})),
}))

import Quant from '../pages/Quant.jsx'
import { MemoryRouter } from 'react-router-dom'

describe('§RISK-GATES-EXPLICIT 风控卡「今日主要拦截」读数行', () => {
  beforeEach(() => {
    gatesPayload = gatesWithTop
  })

  it('后端给了 top_gate 时上屏闸名、次数与最后一次原因', async () => {
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    const row = screen.getByTestId('risk-top-gate')
    expect(row.textContent).toContain('stale_quote')
    expect(row.textContent).toContain('7')
    expect(row.textContent).toContain('行情 12s 未更新')
  })

  it('当日零命中（top_gate 为空）时整行不渲染，绝不画成 0 次', async () => {
    gatesPayload = gatesNoTop
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    expect(screen.queryByTestId('risk-top-gate')).toBeNull()
    // 负锁：空态不许出现"0 次"这种把"没拦过"说成"拦了 0 次"的文案
    expect(screen.queryByText(/× 0/)).toBeNull()
  })
})
