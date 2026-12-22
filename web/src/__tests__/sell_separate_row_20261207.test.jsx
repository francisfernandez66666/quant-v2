// ── §HUANGTAI P5（2026-12-07）交易台账「卖出单独一行」 ──
//
// 事故形状：000995 在 09:35:35 被止盈腿以 16.53 卖出 1000 股（真实成本 ≈16.69，实亏 ≈−0.98%），
// 而改造前的台账口径是「一行 = 一笔买入成交」，卖出被 FIFO 摊进买入行、只留一个汇总列
// ⇒ 屏上看起来像「买入行少赚了一点」，**亏损卖出这条事实不在任何一行里**。
//
// 后端（P5/P6）已把卖出腿做成独立行（`sell_rows` + `display_total`）；本文件锁前端那一半：
//
//   A5-1a 买入行 + 两条分摊腿 ⇒ 屏上三行，rowKey 唯一，方向列分开；
//   A5-1b 卖出行的价/量/盈亏**只读 leg**（不做前端反算）；
//   A5-1c 买入行仍是「部分平」，分页 total 用后端 display_total；
//   A5-3  负锁：旧折叠语义（`data={realLedger.rows}` 直接铺表）不许回潮。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, cleanup } from '@testing-library/react'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const HERE = path.dirname(fileURLToPath(import.meta.url))

const { state } = vi.hoisted(() => ({
  state: {
    ledger: null,
  },
}))

// 只替换页面真会拨的读面腿；其余走 importActual（"替身没定义"不等于"页面不调用"）。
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
      positions: [{
        ts_code: '000995.SZ', name: '皇台酒业', qty: 3000, cost_price: 16.693438,
        cur_price: 16.53, amount: 49590, updated_at: '2026-12-07 09:36:00',
      }],
      account: { available_cash: 1000, total_asset: 50000, market_value: 49590, updated_at: '2026-12-07 09:36:00' },
      book_source: { cash: 'counter', positions: 'counter', cash_asof: '2026-12-07 09:36:00', positions_asof: '2026-12-07 09:36:00' },
      counter_frame_at: '',
      counter_frozen: false,
    })),
    fetchQMTTrades: vi.fn(async () => null),
    fetchRealAdvice: vi.fn(async () => ({ advices: [] })),
    // 台账夹具：1 笔买入（1000 股 / 已卖 400 / partial）+ 两条 FIFO 分摊腿（合计卖出 400）。
    // Σ 腿 realized_pnl = summary.realized_pnl = −64，读面必须能一眼看出"这笔卖出是亏的"。
    fetchTradeResults: vi.fn(async () => state.ledger),
  }
})

import Positions from '../pages/Positions.jsx'
import { readPageSource } from './pageSource.js'

// 夹具：买入行聚合列 + 两条腿；display_total 故意与 total 不同（3 = 1 买 + 2 卖），
// 分页只许认 display_total，否则屏上「共 1 条」却画了三行。
const LEDGER = {
  rows: [{
    fill_id: 101, code: '000995.SZ', name: '皇台酒业', strategy: 'dragon',
    day: '2026-12-03', price: 16.98, qty: 1000, limit_price: 16.97,
    sell_qty: 400, sell_avg_price: 16.53, realized_pnl: -64,
    matched_qty: 400, status: 'partial',
  }],
  summary: [{ strategy: 'dragon', buys: 16980, realized_pnl: -64 }],
  total: 1,
  sell_rows: [
    {
      sell_fill_id: 501, buy_fill_id: 101, code: '000995.SZ', name: '皇台酒业',
      strategy: 'dragon', day: '2026-12-07', traded_at: '2026-12-07 09:35:35',
      qty: 200, price: 16.53, basis_at_sell: 16.693438, fee: 5.87,
      realized_pnl: -38.56, signal_kind: 'sell_tp', close_type: 'take_profit',
    },
    {
      sell_fill_id: 502, buy_fill_id: 101, code: '000995.SZ', name: '皇台酒业',
      strategy: 'dragon', day: '2026-12-07', traded_at: '2026-12-07 09:36:10',
      qty: 200, price: 16.53, basis_at_sell: 16.693438, fee: 5.87,
      realized_pnl: -25.44, signal_kind: 'sell_tp', close_type: 'take_profit',
    },
  ],
  display_total: 3,
}

async function ledgerRows() {
  await waitFor(() => {
    expect(document.querySelectorAll('tbody tr.trade-ledger-row-sell').length).toBe(2)
  })
  return {
    buys: Array.from(document.querySelectorAll('tbody tr.trade-ledger-row-buy')),
    sells: Array.from(document.querySelectorAll('tbody tr.trade-ledger-row-sell')),
  }
}

describe('§HUANGTAI P5 卖出单独一行', () => {
  beforeEach(() => { state.ledger = LEDGER })
  afterEach(() => cleanup())

  it('A5-1a 买入行 + 两条分摊腿 ⇒ 三行，方向列分开', async () => {
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    const { buys, sells } = await ledgerRows()
    expect(buys).toHaveLength(1)
    expect(sells).toHaveLength(2)
    // 方向列：买入行写「买入」，卖出行写「卖出」——同一张表两种语义，不靠颜色区分。
    expect(buys[0].textContent).toContain('买入')
    expect(sells[0].textContent).toContain('卖出')
    // 卖出行不再是"藏在买入行里的汇总"：两行各自独立存在。
    expect(sells[0].textContent).not.toBe(sells[1].textContent)
  })

  it('A5-1b 卖出行的价/量/盈亏只读 leg（前端不反算）', async () => {
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    const { sells } = await ledgerRows()
    // 本腿分摊量 200（不是整笔卖出 400，也不是买入行 qty 1000）＋成交价 16.53。
    // §TRADE-LEDGER-DESC：数量按单元格精确断言，不用整行 textContent 裸匹配——
    // 新增成交时间列后 09:36:10 与代码 000995.SZ 相邻会拼出 "1000"，整行匹配会误报。
    const sellCells = Array.from(sells[0].querySelectorAll('td')).map((td) => td.textContent.trim())
    expect(sellCells).toContain('200')
    expect(sells[0].textContent).toContain('16.53')
    expect(sellCells).not.toContain('1000')
    // 止盈腿的 close_type 中文标签；盈亏直接是 leg 的 −38.56 / −25.44。
    // §TRADE-LEDGER-DESC：倒序后两腿行位反转（09:36:10 在前），故按集合断言、不绑固定行位。
    expect(sells[0].textContent).toContain('止盈')
    const sellText = sells.map((s) => s.textContent).join(' ')
    expect(sellText).toContain('-38.56')
    expect(sellText).toContain('-25.44')
    // 卖出腿的「已卖/卖出均价」两列留空（否则同一笔卖出在屏上出现两次）。
    expect(sells[0].textContent).not.toContain('¥16.53'.repeat(2))
  })

  it('A5-1c 买入行仍是部分平；Σ 腿盈亏 = summary.realized_pnl', async () => {
    render(<Positions />)
    await screen.findByText('交易台账', { exact: false })
    const { buys } = await ledgerRows()
    expect(buys[0].textContent).toContain('部分平')
    // 夹具自洽：两条腿的已实现盈亏之和 = summary 的已实现盈亏（读面同尺）。
    const legSum = LEDGER.sell_rows.reduce((a, l) => a + l.realized_pnl, 0)
    expect(Math.abs(legSum - LEDGER.summary[0].realized_pnl)).toBeLessThan(1e-6)
  })

  it('A5-3 结构锁：分页用 display_total；旧折叠语义不许回潮', () => {
    const src = readPageSource('Positions')
    // 分页 total 只认后端 display_total（前端不自行相加）。
    expect(src).toMatch(/total:\s*realLedger\.displayTotal\s*\|\|\s*realLedger\.total/)
    // 方向列与卖出行样式在位。
    expect(src).toMatch(/colKey:\s*'row_kind'/)
    expect(src).toMatch(/trade-ledger-row-sell/)
    // 负锁：不许把表直接铺在 realLedger.rows 上（那就是"卖出折叠进买入行"的旧语义）。
    expect(src).not.toMatch(/data=\{realLedger\.rows\}/)
  })
})
