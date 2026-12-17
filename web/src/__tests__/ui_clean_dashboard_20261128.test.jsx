// ── §UI-CLEAN 2026-11-28 首页改造行为锁 ──
// 锁定三件今天改出来的东西：① 焦点 Hero 的四个 KPI 只从已有 state 取数，缺数画「—」不编 0；
// ② 系统卡摘要行常驻（friend_leg / uat_full 的 e2e 可见性契约），明细默认收起但节点仍挂载；
// ③ 右下角固定浮层改成隐藏停靠点，组件和 dispatchCard 派发链一个没删。
// English: behavior locks for the 2026-11-28 dashboard redesign: Hero KPI data discipline,
// always-visible system summary with collapsible detail, and hidden-but-mounted signal dispatcher.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import React from 'react'
import { render, screen, cleanup, fireEvent, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { state } = vi.hoisted(() => ({ state: {} }))

// 用 fileURLToPath 解码路径，仓库目录含中文/空格时也不被百分号编码打挂。
const HERE = path.dirname(fileURLToPath(import.meta.url))

function okPayloads() {
  return {
    isAdmin: () => true,
    hasStrictPerm: () => true,
    getAccount: () => 'owner',
    connectSSE: () => {},
    fetchSignals: () => [
      { remind_level: 'strong', code: '600000' },
      { remind_level: 'observe', code: '000001' },
      { remind_level: 'mute', code: '000002' },
    ],
    fetchStatus: () => ({
      signal_count: 3, in_trade_time: false, active: false,
      quote_source: '东财', quote_age_sec: 5, uptime: '2小时',
      scan_stats: { total_stocks: 5120, hot_sector_count: 12 },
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
    fetchQMTState: () => ({ enabled: true, last_probe_ok: true, mode: 'auto', tripped: false }),
    fetchFundsToday: () => ({ live: { funds: { cash: 48260, total_asset: 125000, market_value: 76740 } } }),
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

const marketEnv = { emotion: '退潮', marketState: 'bear', maxPosPct: 0.4, riskTier: 'Yellow' }

describe('§UI-CLEAN 首页 Hero 与系统摘要（2026-11-28）', () => {
  beforeEach(() => {
    cleanup()
    localStorage.clear()
    localStorage.setItem('liangzai_role', 'admin')
    localStorage.setItem('liangzai_perms', JSON.stringify(['funds_admin', 'quant_trade']))
    state.impl = okPayloads()
  })
  afterEach(() => cleanup())

  it('H1 焦点 Hero 四格读已有 state：强信号/持仓市值/可用资金/建议仓位', async () => {
    render(<MemoryRouter><Dashboard marketEnv={marketEnv} /></MemoryRouter>)
    expect(await screen.findByText('今日焦点')).toBeInTheDocument()
    const hero = document.querySelector('.focus-hero')
    expect(hero).toBeTruthy()
    expect(within(hero).getByText('强信号')).toBeInTheDocument()
    expect(within(hero).getByText('持仓市值')).toBeInTheDocument()
    expect(within(hero).getByText('¥76,740')).toBeInTheDocument()
    expect(within(hero).getByText('可用资金')).toBeInTheDocument()
    expect(within(hero).getByText('¥48,260')).toBeInTheDocument()
    expect(within(hero).getByText('建议仓位')).toBeInTheDocument()
    expect(within(hero).getByText('≤ 40%')).toBeInTheDocument()
    // 市场相位来自 App 下发的 prop，不新开接口
    expect(within(hero).getByText('退潮')).toBeInTheDocument()
  })

  it('H2 资金帧缺数画「—」，不把没读到画成 ¥0', async () => {
    state.impl.fetchFundsToday = () => ({ live: { funds: {} } })
    render(<MemoryRouter><Dashboard marketEnv={{}} /></MemoryRouter>)
    expect(await screen.findByText('今日焦点')).toBeInTheDocument()
    const hero = document.querySelector('.focus-hero')
    const dashes = within(hero).queryAllByText('—')
    expect(dashes.length, '持仓市值/可用资金/建议仓位三处缺数都须弃权').toBeGreaterThanOrEqual(3)
    expect(within(hero).queryByText('¥0')).toBeNull()
  })

  it('H3 实盘链路摘要常驻可见；系统明细默认收起、点击可展开', async () => {
    render(<MemoryRouter><Dashboard marketEnv={marketEnv} /></MemoryRouter>)
    const line = await screen.findByText(/实盘链路：● 自动 正常/)
    expect(line).toBeInTheDocument()
    expect(line.closest('.system-summary')).toBeTruthy()
    const body = document.querySelector('.system-body')
    expect(body).toBeTruthy()
    expect(body.classList.contains('open')).toBe(false)
    // 明细节点没被卸载：n1_qmt_link 的行为锁在折叠后仍能查到文本
    expect(body.textContent).toContain('数据源')
    fireEvent.click(screen.getByRole('button', { name: /系统状态/ }))
    expect(document.querySelector('.system-body').classList.contains('open')).toBe(true)
  })

  it('H4 浮层改隐藏停靠点，但派发器仍挂载（通知不丢）', () => {
    const comp = fs.readFileSync(path.join(HERE, '..', 'components', 'SignalCardModal.jsx'), 'utf8')
    const app = fs.readFileSync(path.join(HERE, '..', 'App.jsx'), 'utf8')
    const css = fs.readFileSync(path.join(HERE, '..', 'styles.css'), 'utf8')
    expect(comp).not.toContain("position: 'fixed'")
    expect(comp).not.toContain('bottom: 16')
    expect(comp).toContain('signal-card-dock')
    expect(app).toContain('<SignalCardModal />')
    expect(css).toContain('.signal-card-dock { display: none; }')
    expect(comp).toContain('dispatchCard(')
  })
})
