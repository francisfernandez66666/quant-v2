// tca_row_20261211.test.jsx — §REAL-TCA（2026-12-11 ITEM-③）成交质量读数行的行为锁。
//
// 这里的缺陷形态不是"少一行字"，而是**把没读数画成完美读数**：
//  ① 有样本：买/卖滑点中位、P90、延迟中位都要按带符号 bp / 秒渲染（买贵为正、卖便宜为正）；
//  ② priced=0（今日无可用信号价样本）：屏上**不许**出现任何 "0.00 bp"，必须明说"暂不计算"；
//  ③ tca 缺席（读库失败）：整行不渲染，不许闪一张全 "—" 的空卡被读成"0 滑点"。
// English: behavior locks for the real TCA row — signed bp rendering, no fake 0.00 bp when priced=0,
// and nothing rendered when the TCA payload is absent.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import { settle } from './settle.js'

const baseConfig = {
  enabled: true, mode: 'auto', price_type: 'market', auto_sell: false,
  gateway_url: 'http://127.0.0.1:8789', token_masked: '****',
  fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
  max_order_amount: 150000, daily_max_buys: 20, daily_budget_amount: 100000,
  miss_heartbeat_sec: 120, known_strategies: [], strategies: [], strategy_amounts: {},
}

const summary = {
  realized_pnl: 0, unrealized_pnl: 0, total_pnl: 0, trade_count: 2, wins: 1, losses: 1,
}

const fetchTrades = vi.fn(async () => ({}))

// 只 mock 本页真正拨到的 api：成交读面用可变实现（每个用例改 tca 形状），
// 其余给空壳，让「TCA 那一行渲不渲染」成为本文件唯一的变量。
vi.mock('../api/index.js', () => ({
  getAccount: () => 'admin',
  isAdmin: () => true,
  isForbidden: (e) => !!(e && e.status === 403),
  fetchQMTConfig: vi.fn(async () => baseConfig),
  fetchQMTState: vi.fn(async () => ({
    enabled: true, mode: 'auto', tripped: false,
    gateway_url: 'http://127.0.0.1:8789',
    last_probe_at: '-', last_probe_ok: true, last_latency_ms: 1,
    last_report_at: '-', last_report_kind: 'heartbeat',
  })),
  fetchQMTBroker: vi.fn(async () => ({ ok: true, broker: 'qmt', broker_connected: true, xt_connected: true })),
  fetchQMTTrades: (...a) => fetchTrades(...a),
  fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
  fetchPaperState: vi.fn(async () => ({ short_book: { enabled: false } })),
  switchQMTBroker: vi.fn(async () => ({})),
  updateQMTConfig: vi.fn(async () => ({})),
  toggleShort: vi.fn(async () => ({ short_enabled: true })),
}))

import Quant from '../pages/Quant.jsx'
import { MemoryRouter } from 'react-router-dom'

describe('§REAL-TCA 今日成交质量读数行', () => {
  beforeEach(() => {
    fetchTrades.mockReset()
  })

  it('有样本时按带符号 bp / 秒渲染买卖滑点与延迟', async () => {
    fetchTrades.mockImplementation(async () => ({
      summary,
      tca: {
        day: '2026-12-11', buys: 1, sells: 1, priced: 2, skipped: 0,
        buy_med_bps: 100, buy_p90_bps: 100, sell_med_bps: 100, sell_p90_bps: 100,
        median_latency_s: 6.5,
      },
    }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    await settle()
    expect(screen.getByTestId('qmt-tca')).toBeTruthy()
    // 买贵/卖便宜均为正 ⇒ 带 + 号、两位小数、bp 单位
    expect(screen.getAllByText('+100.00 bp').length).toBeGreaterThanOrEqual(1)
    expect(screen.getByText('6.5 s')).toBeTruthy()
  })

  it('priced=0 时不许出现 0.00 bp，必须明说暂不计算', async () => {
    fetchTrades.mockImplementation(async () => ({
      summary,
      tca: { day: '2026-12-11', buys: 0, sells: 0, priced: 0, skipped: 3 },
    }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    await settle()
    expect(screen.getByTestId('qmt-tca')).toBeTruthy()
    // 无样本：绝不能把缺席画成 0.00 bp（那是"完美成交"的假读数）
    expect(screen.queryByText(/0\.00 bp/)).toBeNull()
    expect(screen.getByText(/今日无可用信号价样本/)).toBeTruthy()
  })

  it('tca 缺席（读库失败）时整行不渲染', async () => {
    fetchTrades.mockImplementation(async () => ({ summary, tca: null }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    await settle()
    // 汇总卡照常渲染，但 TCA 行整块缺席
    expect(screen.queryByTestId('qmt-tca')).toBeNull()
  })
})
