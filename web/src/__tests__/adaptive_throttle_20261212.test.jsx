// ── §ADAPTIVE-THROTTLE 2026-12-12 首页节流读数行为锁 ──
//
// 只锁"这一行怎么读"，不锁节流器算法（那在 Go 侧 §338 有行为腿）。四件事：
//  ① 旧后端没有 `throttle` 键 ⇒ 整行不渲染（绝不画成「节流：正常」——那是编读数）；
//  ② 全档正常 ⇒ 文案只说正常，且**不出现**「限速中」（把健康说成被压会让人去查不存在的限速）；
//  ③ 慢档/地板有票 ⇒ 报数字 + 挑最慢那一格（冷却秒数向上取整展示）；
//  ④ 负锁：`rate == base_rate` 时哪怕 `cooldown_ms > 0` 也不算「限速中」——故障 1–2 次
//     只进冷却窗、不改速率（plan §3.3.2 的 transition table），两件事不许折成一个读数。
// English: locks the dashboard throttle readout only: absent key = no row, healthy = "normal"
// with no "rate limited" badge, slow/floor tiers reported with the worst scope, and the
// negative lock that a cooldown window alone (rate still at base_rate) must not be reported
// as rate limiting.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import React from 'react'
import { render, screen, cleanup } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'

const { state } = vi.hoisted(() => ({ state: {} }))

// 造一套「健康空仪表盘」的 api mock：status 只带节流读数所需字段，
// 让 T1–T4 只观察节流行本身，不被其它卡片的缺字段报错干扰。
function okPayloads() {
  return {
    isAdmin: () => false,
    hasStrictPerm: () => false,
    getAccount: () => 'owner',
    connectSSE: () => {},
    fetchSignals: () => [],
    fetchStatus: () => ({
      signal_count: 0,
      in_trade_time: false,
      active: false,
      quote_source: '东财',
      quote_age_sec: 5,
      uptime: '1小时',
      scan_stats: { total_stocks: 0, hot_sector_count: 0 },
      flow: {},
    }),
    fetchNews: () => [],
    fetchSectorHot: () => [],
    fetchHotSnapshot: () => [],
    fetchIPOCalendar: () => [],
    fetchDashboard: () => ({ report_stats: {}, short_enabled: false }),
    fetchDataSourceHealth: () => ({}),
    fetchNewsSourceHealth: () => ({}),
    fetchEngineHealth: () => ({ engine: {} }),
    fetchUsage: () => ({ llm: { available: false } }),
    fetchQMTState: () => ({ enabled: false }),
    fetchFundsToday: () => ({ live: { funds: {} } }),
    fetchEmotionHistory: () => ({ series: [] }),
    fetchEmotionStrategyMatrix: () => ({ rows: [] }),
  }
}

vi.mock('../api/index.js', async () => {
  const actual = await vi.importActual('../api/index.js')
  const stubs = {}
  for (const name of Object.keys(okPayloads())) {
    stubs[name] = vi.fn(async (...args) => state.impl[name](...args))
  }
  return { ...actual, ...stubs }
})

import Dashboard from '../pages/Dashboard.jsx'

// healthyThrottle 造一份"全档正常"的 Snapshot 形状（tier 名 + 数字两栏都在）。
function healthyThrottle() {
  return {
    enabled: true,
    fast_factor: 0.5,
    tiers: { fast: 0, normal: 4, slow: 0, floor: 0 },
    scopes: [
      { scope: 'em:flow', tier: 'normal', rate: 3, base_rate: 3, cooldown_ms: 0 },
      { scope: 'quote:feed', tier: 'normal', rate: 0.2, base_rate: 0.2, cooldown_ms: 0 },
    ],
  }
}

describe('§ADAPTIVE-THROTTLE 首页节流读数（2026-12-12）', () => {
  beforeEach(() => {
    cleanup()
    localStorage.clear()
    state.impl = okPayloads()
  })
  afterEach(() => cleanup())

  it('T1 旧后端缺 throttle 键 ⇒ 整行不渲染（不编「正常」）', async () => {
    render(<MemoryRouter><Dashboard marketEnv={{}} /></MemoryRouter>)
    // 等首页真正挂载完成（节气行是常驻节点，用它当锚）
    expect(await screen.findByText(/新闻：财联社/)).toBeInTheDocument()
    expect(screen.queryByTestId('throttle-readout')).toBeNull()
  })

  it('T2 全档正常 ⇒ 只说正常，且不出现「限速中」', async () => {
    state.impl.fetchStatus = () => ({
      ...okPayloads().fetchStatus(),
      throttle: healthyThrottle(),
    })
    render(<MemoryRouter><Dashboard marketEnv={{}} /></MemoryRouter>)
    const row = await screen.findByTestId('throttle-readout')
    expect(row.textContent).toContain('节流：正常')
    expect(row.textContent).toContain('正常 4')
    expect(row.textContent).not.toContain('限速中')
    expect(row.textContent).not.toContain('最慢')
  })

  it('T3 慢档/地板非零 ⇒ 报数字 + 最慢那一格带冷却秒数', async () => {
    const t = healthyThrottle()
    t.tiers = { fast: 1, normal: 1, slow: 2, floor: 1 }
    t.scopes = [
      { scope: 'cls:news', tier: 'slow', rate: 1.5, base_rate: 3, cooldown_ms: 4000 },
      { scope: 'em:flow', tier: 'floor', rate: 0.75, base_rate: 3, cooldown_ms: 30000 },
      { scope: 'quote:feed', tier: 'fast', rate: 0.4, base_rate: 0.2, cooldown_ms: 0 },
    ]
    state.impl.fetchStatus = () => ({
      ...okPayloads().fetchStatus(),
      throttle: t,
    })
    render(<MemoryRouter><Dashboard marketEnv={{}} /></MemoryRouter>)
    const row = await screen.findByTestId('throttle-readout')
    expect(row.textContent).toContain('慢档 3')
    // 最慢 = 地板那格（rank 最高），冷却按毫秒向上取整成秒展示
    expect(row.textContent).toContain('最慢：em:flow 冷却 30s')
    // 两个 scope 的 rate < base_rate
    expect(row.textContent).toContain('限速中 2 个上游')
  })

  it('T4 负锁：只有冷却窗、rate 仍等于 base_rate ⇒ 不算限速中', async () => {
    const t = healthyThrottle()
    t.tiers = { fast: 0, normal: 3, slow: 1, floor: 0 }
    t.scopes = [
      // 故障 1 次：tier 降 normal、进 30s 冷却，但速率一个字没改（plan §3.3.2）
      { scope: 'sina:news', tier: 'normal', rate: 3, base_rate: 3, cooldown_ms: 30000 },
      { scope: 'em:news', tier: 'normal', rate: 3, base_rate: 3, cooldown_ms: 0 },
      { scope: 'ths:news', tier: 'slow', rate: 1.5, base_rate: 3, cooldown_ms: 0 },
    ]
    state.impl.fetchStatus = () => ({
      ...okPayloads().fetchStatus(),
      throttle: t,
    })
    render(<MemoryRouter><Dashboard marketEnv={{}} /></MemoryRouter>)
    const row = await screen.findByTestId('throttle-readout')
    // 只有 ths:news 一个 scope 真被压了速率
    expect(row.textContent).toContain('限速中 1 个上游')
    // 冷却窗本身不改变速率，所以它不该出现在"限速中"的计数里
    expect(row.textContent).not.toContain('限速中 2 个上游')
  })
})
