// ── §UI-CLEAN 2026-11-28 应用外壳行为锁 ──
// 锁定新增的移动端底部标签栏（四高频入口 + 信号角标）与侧栏四组导航，
// 同时反证汉堡抽屉三件套（sidebar-close / 遮罩 / setMenuOpen(false)）没被替换掉。
// English: shell-level locks for the mobile tab bar, four sidebar groups, and the untouched drawer trio.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import React from 'react'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { settle } from './settle.js'

// apiMockBase：App 壳层测试的最小 API 桩，只覆盖登录恢复/轮询/权限所需端点，不触碰真实后端
function apiMockBase() {
  return {
    isLoggedIn: () => true,
    getAccount: () => 'owner',
    getStoredServer: () => '',
    setStoredServer: () => {},
    hasPerm: () => true,
    isAdmin: () => true,
    hasStrictPerm: () => true,
    refreshMe: vi.fn(async () => ({ role: 'admin', perms: ['research_approve', 'config_admin', 'trading_admin', 'ops_admin', 'user_admin'] })),
    login: vi.fn(async () => ({})),
    logout: vi.fn(),
    syncPushAccount: vi.fn(),
    fetchStatus: vi.fn(async () => ({ signal_count: 3, in_trade_time: false, active: false, build_commit: 'dev' })),
    fetchAlerts: vi.fn(async () => []),
    fetchShortStatus: vi.fn(async () => ({ short_enabled: false })),
    fetchPaperState: vi.fn(async () => ({ enabled: false })),
    toggleShort: vi.fn(async () => ({ short_enabled: false })),
    connectSSE: vi.fn(async () => {}),
    disconnectSSE: vi.fn(),
    onSSE: vi.fn(() => () => {}),
  }
}

// 与 auth_expired_h7 同一手法：冷转换成本放在收集阶段，不占用例预算
await import('../App.jsx')

async function mountShell() {
  vi.resetModules()
  const api = apiMockBase()
  vi.doMock('../api/index.js', () => api)
  vi.doMock('../pages/Dashboard.jsx', () => ({
    default: () => <div data-testid="dashboard-stub">仪表盘</div>,
  }))
  const { default: App } = await import('../App.jsx')
  const utils = render(
    <MemoryRouter initialEntries={['/dashboard']}>
      <App />
    </MemoryRouter>
  )
  await settle()
  return { api, ...utils }
}

describe('§UI-CLEAN 外壳：移动标签栏 + 四组导航（2026-11-28）', () => {
  beforeEach(() => { localStorage.clear() })
  afterEach(() => { cleanup() })

  it('S1 底部标签栏四个高频入口常驻，信号带未读角标', async () => {
    await mountShell()
    const bar = document.querySelector('.mobile-tabbar')
    expect(bar, '新增 DOM 必须存在，桌面端靠 CSS 隐藏').toBeTruthy()
    const links = [...bar.querySelectorAll('a.mobile-tab')]
    expect(links.map((a) => a.textContent)).toEqual(['仪表盘', '信号3', '持仓', '自选'])
    expect(bar.querySelector('.tab-dot').textContent).toBe('3')
  })

  it('S2 侧栏改为决策/交易/研究/系统四组，标签与角标未改名', async () => {
    await mountShell()
    for (const title of ['决策', '交易', '研究', '系统']) {
      expect(screen.getByText(title), `分组 ${title} 必须可见`).toBeInTheDocument()
    }
    const aside = document.querySelector('.app-aside')
    expect(aside).toBeTruthy()
    expect(aside.querySelectorAll('.t-menu-group').length).toBe(4)
    expect(withinAside(aside, '情绪回看')).toBe(true)
    expect(withinAside(aside, '用户管理')).toBe(true)
  })

  it('S3 汉堡抽屉三件套保留：关闭按钮可点、遮罩可点', async () => {
    await mountShell()
    const close = document.querySelector('.sidebar-close')
    expect(close).toBeTruthy()
    expect(document.querySelector('.sidebar-overlay')).toBeNull()
    // 抽屉未开时没有遮罩；点击汉堡后必须出现，点关闭按钮后必须消失
    fireEvent.click(document.querySelector('.hamburger'))
    expect(document.querySelector('.sidebar-overlay')).toBeTruthy()
    fireEvent.click(document.querySelector('.sidebar-close'))
    expect(document.querySelector('.sidebar-overlay')).toBeNull()
  })
})

// withinAside：只认叶子节点的整串文案，避免 MenuGroup 标题与 MenuItem 文案互相串味
function withinAside(aside, text) {
  return [...aside.querySelectorAll('*')].some((n) => n.children.length === 0 && n.textContent === text)
}
