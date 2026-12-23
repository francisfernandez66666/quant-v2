// market_factor_account_scale_20261223.test.jsx — §ACCOUNT-SCALE 三读数前端锁（2026-12-23）。
//
// 口径：
//   · 资金卡 / T 卡 / 决策卡展示 market_factor（纯市场因子，T 用）、account_scale（仅账户回撤读
//     数/诊断）、market_scale（有效动态缩放）；缺数/0/字段缺失一律显示「—」，绝不画成 0。
//   · T 卡明确 T 用纯 market_factor（区别于战略有效 market_scale），展示 T 池空间/剩余并保
//     留旧 t_quota 字段兼容。
//   · 历史决策缺 market_factor/account_scale 字段不崩、回落既有展示。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { settle } from './settle.js'

const mocks = vi.hoisted(() => ({
  fetchFundsToday: vi.fn(),
  fetchPaperTarget: vi.fn(async () => ({ available: false, reason: '模拟盘引擎未接入' })),
  fetchPaperTRounds: vi.fn(),
  fetchLiveTRounds: vi.fn(),
  fetchSignalDecisions: vi.fn(),
}))

vi.mock('../api/index.js', () => ({
  fetchFundsToday: mocks.fetchFundsToday,
  fetchPaperTarget: mocks.fetchPaperTarget,
  fetchPaperTRounds: mocks.fetchPaperTRounds,
  fetchLiveTRounds: mocks.fetchLiveTRounds,
  fetchSignalDecisions: mocks.fetchSignalDecisions,
  isForbidden: (e) => !!(e && e.status === 403),
}))

import FundsOverviewCard from '../components/FundsOverviewCard.jsx'
import TRoundsCard from '../components/TRoundsCard.jsx'
import SignalDecisionsCard from '../components/SignalDecisionsCard.jsx'

// 构造资金帧夹具：默认带三读数（market_scale/market_factor/account_scale）。
function fundsFrame(funds = {}) {
  return {
    day: '2026-12-23',
    at: '2026-12-23T10:30:00+08:00',
    live: {
      state: 'ok',
      day: '2026-12-23',
      funds: {
        day: '2026-12-23',
        at: '2026-12-23T10:30:00+08:00',
        t_at: '2026-12-23T10:30:00+08:00',
        cash: 40000, frozen_cash: 0, total_asset: 100000, market_value: 60000,
        cash_at: '2026-12-23 10:29:58', cash_ok: true,
        target: 35000, cur_strat: 60000, room: 0,
        market_scale: 0.8, market_factor: 0.6, account_scale: 0.75,
        missing_key_input: false,
        t_quota: 12000, cash_t: 40000, t_frozen_cash: 0,
        open_buy_legs: 0, open_sell_legs: 0, open_legs: 0, done_rounds: 1,
        pnl_net: 0, pnl_gross: 0,
        t_pool_room: 12345.67, t_pool_remain: 9000.5,
        ...funds,
      },
    },
    paper: { available: false, reason: '模拟盘引擎未接入' },
  }
}

// 构造模拟盘读数夹具：target 同时带三读数与 T 池额度。
function paperView(target = {}) {
  return {
    book: 'paper',
    day: '20261223',
    enabled: true,
    shadow: false,
    day_stats: null,
    rounds: [],
    extra: {
      target: {
        market_scale: 0.8, market_factor: 0.6, account_scale: 0.75,
        ratio_used: 0.8, target: 80000, cur_strat: 40000, room: 40000,
        t_quota: 20000, cash_t: 30000, frozen_cash: 0,
        t_pool_room: 25000, t_pool_remain: 18000,
        ...target,
      },
      sell_cap_pct: 0, sell_cap_value: 0, sell_cap_denominator: 0, sell_used_pct: 0,
    },
    block_steps: [],
    pnl: { net: 0, gross: 0, done_rounds: 0, fee_est_share: 0 },
  }
}

function liveView(funds) {
  return {
    book: 'live',
    state: 'ok',
    rounds: [],
    pnl: { net: 0, gross: 0, done_rounds: 0, fee_est_share: 0 },
    ...(funds ? { funds } : {}),
  }
}

describe('§ACCOUNT-SCALE 资金卡 / T 卡 / 决策卡三读数', () => {
  beforeEach(() => {
    cleanup()
    vi.clearAllMocks()
    mocks.fetchPaperTarget.mockResolvedValue({ available: false, reason: '模拟盘引擎未接入' })
  })
  afterEach(() => cleanup())

  it('资金卡三读数 market_factor/account_scale/market_scale 存在时展示，T 池空间/剩余同屏', async () => {
    mocks.fetchFundsToday.mockResolvedValue(fundsFrame())
    render(<FundsOverviewCard />)
    await settle()
    expect(screen.getByTestId('funds-market-factor').textContent).toBe('0.600')
    expect(screen.getByTestId('funds-account-scale').textContent).toBe('0.750')
    expect(screen.getByTestId('funds-market-scale').textContent).toBe('0.800')
    expect(screen.getByTestId('funds-t-market-factor').textContent).toBe('0.600')
    expect(screen.getByTestId('funds-t-pool-room').textContent).toBe('12,345.67')
    expect(screen.getByTestId('funds-t-pool-remain').textContent).toBe('9,000.50')
    const text = document.body.textContent
    expect(text).toContain('T 可动用额度')
    expect(text).toContain('T 用市场因子')
  })

  it('资金卡缺数/0/字段缺失一律显示「—」，不画 0.000', async () => {
    mocks.fetchFundsToday.mockResolvedValue(fundsFrame({
      market_factor: undefined, account_scale: 0, market_scale: 0,
      t_pool_room: undefined, t_pool_remain: undefined, t_quota: undefined,
    }))
    render(<FundsOverviewCard />)
    await settle()
    for (const id of ['funds-market-factor', 'funds-account-scale', 'funds-market-scale', 'funds-t-market-factor', 'funds-t-pool-remain']) {
      expect(screen.getByTestId(id).textContent, `${id} 缺数/0 必须显示 —`).toBe('—')
    }
    expect(screen.getByTestId('funds-t-pool-room').textContent).toBe('—')
    expect(screen.getByTestId('funds-market-scale').textContent).not.toBe('0.000')
  })

  it('T 卡纸面三读数展示并明确 T 用纯 market_factor，T 池空间/剩余与旧 t_quota 兼容', async () => {
    mocks.fetchPaperTRounds.mockResolvedValue(paperView())
    mocks.fetchLiveTRounds.mockResolvedValue(liveView(null))
    render(<TRoundsCard />)
    await settle()
    const text = document.body.textContent
    expect(text).toContain('市场因子 MF（T 用纯市场因子）0.600')
    expect(text).toContain('账户上限 AS（account_scale）0.750')
    expect(text).toContain('市场缩放 MS 0.800')
    expect(text).toContain('T 池空间 25000.00')
    expect(text).toContain('T 池剩余 18000.00')
    expect(text).toContain('T 额度 20000.00')
  })

  it('T 卡缺数/0/字段缺失显示「—」且不回落中性 1.00', async () => {
    mocks.fetchPaperTRounds.mockResolvedValue(paperView({
      market_scale: 0, market_factor: 0, account_scale: 0,
      t_pool_room: undefined, t_pool_remain: undefined,
    }))
    mocks.fetchLiveTRounds.mockResolvedValue(liveView(null))
    render(<TRoundsCard />)
    await settle()
    const text = document.body.textContent
    expect(text).toContain('本轮尚未定权')
    expect(text).toContain('市场因子 MF（T 用纯市场因子）—')
    expect(text).toContain('账户上限 AS（account_scale）—')
    expect(text).not.toContain('市场缩放 MS 1.000')
    expect(text).not.toContain('0.000')
  })

  it('T 卡实盘 funds 三读数：market_factor 展示、account_scale=0 显示 —', async () => {
    mocks.fetchPaperTRounds.mockResolvedValue(paperView())
    mocks.fetchLiveTRounds.mockResolvedValue(liveView({
      cash_t: 1000, t_frozen_cash: 0, open_buy_legs: 0, open_sell_legs: 0,
      market_factor: 0.6, account_scale: 0, market_scale: 0.8,
      t_pool_room: 12000, t_pool_remain: 9000, t_quota: 11000,
      day: '2026-12-23',
    }))
    render(<TRoundsCard defaultTab="live" />)
    await settle()
    const text = document.body.textContent
    expect(text).toContain('市场因子 MF（T 用纯 market_factor）0.600')
    expect(text).toContain('账户上限 AS（account_scale）—')
    expect(text).toContain('有效缩放 MS（战略 market_scale）0.800')
    expect(text).toContain('T 池空间 12000.00')
    expect(text).toContain('T 池剩余 9000.00')
  })

  it('决策卡新字段存在时展示 MF/AS，旧决策缺字段不崩并回落既有展示', async () => {
    mocks.fetchSignalDecisions.mockResolvedValue({
      day: '20261223',
      items: [{
        at: '2026-12-23T10:30:00+08:00', channel: 'live', code: '600000',
        strategy_key: 'dragon', stage: 'evaluated',
        market_scale: 0.6, stock_scale: 1, per_trade_pct: 0.2,
        market_factor: 0.5, account_scale: 0.75,
        total: 100000, cash: 20000, target: 60000, cur_strat: 40000, room: 20000,
        industry_room: 30000, stock_room: 50000, cluster_room: 0,
        qty: 1000, notional: 10000,
      }],
    })
    render(<SignalDecisionsCard />)
    await settle()
    const text = document.body.textContent
    expect(text).toContain('0.600 / 1.000 / 20.0%')
    expect(text).toContain('MF 0.500')
    expect(text).toContain('AS 0.750')

    // 清理上一渲：历史决策缺 market_factor/account_scale 时回落旧展示。
    cleanup()
    mocks.fetchSignalDecisions.mockResolvedValue({
      day: '20261223',
      items: [{
        at: '2026-12-23T10:30:00+08:00', channel: 'live', code: '600000',
        strategy_key: 'dragon', stage: 'evaluated',
        market_scale: 0.6, stock_scale: 1, per_trade_pct: 0.2,
        total: 100000, cash: 20000, target: 60000, cur_strat: 40000, room: 20000,
        industry_room: 30000, stock_room: 50000, cluster_room: 0,
        qty: 1000, notional: 10000,
      }],
    })
    render(<SignalDecisionsCard />)
    await settle()
    const old = document.body.textContent
    expect(old).toContain('0.600 / 1.000 / 20.0%')
    expect(old).not.toContain('MF ')

    // 再清理一次：三读数为 0/缺数时必须显示 —，绝不画 0.000。
    cleanup()
    mocks.fetchSignalDecisions.mockResolvedValue({
      day: '20261223',
      items: [{
        at: '2026-12-23T10:30:00+08:00', channel: 'live', code: '600000',
        strategy_key: 'dragon', stage: 'evaluated',
        market_scale: 0, stock_scale: 1, per_trade_pct: 0.2,
        market_factor: 0, account_scale: 0,
        total: 100000, cash: 20000, target: 60000, cur_strat: 40000, room: 20000,
        industry_room: 30000, stock_room: 50000, cluster_room: 0,
        qty: 1000, notional: 10000,
      }],
    })
    render(<SignalDecisionsCard />)
    await settle()
    const zero = document.body.textContent
    expect(zero).toContain('MF —')
    expect(zero).toContain('AS —')
    expect(zero).not.toContain('0.000')
  })
})
