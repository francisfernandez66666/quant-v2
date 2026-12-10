// W3 2026-12-09（门禁 §326 ⑤）：实盘战法白名单里 carrier_supported=false 的
// 条目必须在「量化交易」页挂一枚「载体未支持」徽章；true 的条目不许挂。
// 这里同时锁 mapper（字段不被归一化吃掉）与 renderItem（徽章条件渲染）。
//
// §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：n_shape 的载体执行腿已落地
// （qmt_gateway/rules_nshape.py），后端把它翻成 carrier_supported=true，徽章随之消失。
// 用例因此拆成两段，两段都必须留着：
//   ① 现网白名单（n_shape 已支持）⇒ 一枚徽章都不许有（否则"接线完成"在屏上仍是坏的）；
//   ② 构造一条未支持条目 ⇒ 徽章必须出现（否则把徽章整块删掉，①照样绿 —— 假绿）。
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import { settle } from './settle.js'

const baseConfig = {
  enabled: true, mode: 'auto', price_type: 'market', auto_sell: false,
  gateway_url: 'http://127.0.0.1:8789', token_masked: '****',
  fixed_amount: 10000, max_positions: 10, initial_capital: 100000,
  max_order_amount: 150000, daily_max_buys: 20, daily_budget_amount: 100000,
  miss_heartbeat_sec: 120,
  known_strategies: [
    { id: 'n_shape', name: 'N形超短', kind: 'form', carrier_supported: true },
    { id: 'dragon', name: '龙头战法', kind: 'form', carrier_supported: true },
    { id: 'fac_118', name: '因子战法#118', kind: 'factor', carrier_supported: true },
  ],
  strategies: ['dragon'], strategy_amounts: {},
}

const fetchConfig = vi.fn(async () => baseConfig)

// API 桩：只给 Quant 页真正调用的那几个函数，其余返回稳定空值（不打真网络）。
vi.mock('../api/index.js', () => ({
  getAccount: () => 'admin',
  isAdmin: () => true,
  isForbidden: (e) => !!(e && e.status === 403),
  fetchQMTConfig: (...a) => fetchConfig(...a),
  fetchQMTState: vi.fn(async () => ({
    enabled: true, mode: 'auto', tripped: false,
    gateway_url: 'http://127.0.0.1:8789',
    last_probe_at: '-', last_probe_ok: true, last_latency_ms: 1,
    last_report_at: '-', last_report_kind: 'heartbeat',
  })),
  fetchQMTBroker: vi.fn(async () => ({ ok: true, broker: 'qmt', broker_connected: true, xt_connected: true })),
  fetchQMTTrades: vi.fn(async () => ({})),
  fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
  fetchPaperState: vi.fn(async () => ({ short_book: { enabled: false } })),
  switchQMTBroker: vi.fn(async () => ({})),
  updateQMTConfig: vi.fn(async () => ({})),
  toggleShort: vi.fn(async () => ({ short_enabled: true })),
}))

import Quant from '../pages/Quant.jsx'
import { MemoryRouter } from 'react-router-dom'

describe('实盘战法「载体未支持」徽章（W3 §326）', () => {
  beforeEach(() => {
    fetchConfig.mockClear()
    fetchConfig.mockImplementation(async () => baseConfig)
  })

  it('n_shape 已移植 ⇒ mapper 保留字段且一枚徽章都不挂', async () => {
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    await settle()
    expect(fetchConfig).toHaveBeenCalled()
    // 徽章条件渲染的是 `carrier_supported === false`：n_shape 现在为 true，必须没有徽章。
    expect(screen.queryAllByTestId('strategy-carrier-unsupported')).toHaveLength(0)
    // 战法行本身必须在（否则"没徽章"可能只是整块没渲染 —— 假绿）。
    expect(screen.getAllByText('n_shape').length).toBeGreaterThan(0)
  })

  it('仍有一条未支持战法时，徽章必须挂在它那一行', async () => {
    fetchConfig.mockImplementation(async () => ({
      ...baseConfig,
      known_strategies: [
        ...baseConfig.known_strategies,
        { id: 'legacy_probe', name: '未支持探针', kind: 'form', carrier_supported: false },
      ],
    }))
    render(<MemoryRouter><Quant /></MemoryRouter>)
    await settle()
    await settle()
    const badges = screen.queryAllByTestId('strategy-carrier-unsupported')
    expect(badges).toHaveLength(1)
    const row = badges[0].closest('div[style*="border-bottom"]')
    expect(row).not.toBeNull()
    expect(row.textContent).toContain('legacy_probe')
    expect(row.textContent).not.toContain('fac_118')
  })
})
