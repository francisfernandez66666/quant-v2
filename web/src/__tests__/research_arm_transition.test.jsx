// research_arm_transition.test.jsx — §SHADOW-ARM-TRANSITION（§460）前端转换契约锁。
//
// 断言：
//  ① applied + legacy live 条目 → 显示「转为 shadow 观察」，确认后 POST /arm body 恰为
//     {"rule_arm":"shadow","confirm_transition":true}；
//  ② 确认框文案说明原地改 shadow / 保留运行统计 / 排载体同步；
//  ③ 取消不发请求；④ 真 409 仍报错且不弹成功 toast。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, fireEvent, cleanup } from '@testing-library/react'
import Research from '../pages/Research.jsx'

const mocks = vi.hoisted(() => ({
  confirmDialog: vi.fn(async () => true),
  showToast: vi.fn(),
  hasPerm: vi.fn(() => true),
  candidates: { items: [] },
  library: { items: [] },
}))

// 中文：mock 弹窗与 toast，捕获确认文案与失败提示。
vi.mock('../ui.jsx', async (orig) => {
  const actual = await orig()
  return { ...actual, showToast: mocks.showToast, confirmDialog: mocks.confirmDialog }
})

// 中文：mock 研究接口，锁定转换请求走 /arm 且只回传候选/战法库数据。
vi.mock('../api/index.js', async (orig) => {
  const actual = await orig()
  const empty = vi.fn(async () => ({}))
  return {
    ...actual,
    hasPerm: (...a) => mocks.hasPerm(...a),
    fetchResearchCandidates: vi.fn(async () => ({ candidates: mocks.candidates.items })),
    fetchResearchLibrary: vi.fn(async () => ({ library: mocks.library.items })),
    fetchResearchProgress: empty,
    fetchResearchFactors: empty,
    getSchedulerStatus: empty,
    fetchBacktestToggle: empty,
    fetchAllBacktests: empty,
    fetchRunningBacktests: empty,
    fetchResearchEventFactor: empty,
    fetchOptimizations: empty,
    fetchPaperState: empty,
    reloadResearchLibraries: empty,
  }
})

function appliedFactorCandidate() {
  return {
    id: 194, kind: 'factor', status: 'applied',
    factors: '["RDRatio"]',
    weights: '{"weights":{"RDRatio":1},"directions":{"RDRatio":1},"buy_threshold":70}',
    params: '{}', horizon: 5, ir: 0.3, avg_excess: 0.02, b4_status: 'ok',
  }
}

function mockFetchOnce(status, body) {
  const calls = []
  global.fetch = vi.fn(async (url, init) => {
    calls.push({ url: String(url), init })
    return {
      ok: status >= 200 && status < 300,
      status,
      json: async () => body,
      headers: new Headers(),
    }
  })
  return calls
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  delete global.fetch
})

beforeEach(() => {
  vi.clearAllMocks()
  mocks.hasPerm.mockReturnValue(true)
  mocks.confirmDialog.mockResolvedValue(true)
  mocks.candidates.items = [appliedFactorCandidate()]
  mocks.library.items = [{ id: 'fac_194', candidate_id: 194, kind: 'factor', enabled: true, name: 'legacy-live' }]
})

describe('§SHADOW-ARM-TRANSITION 前端转换契约', () => {
  it('applied legacy live 显示「转为 shadow 观察」并发送转换 body', async () => {
    const calls = mockFetchOnce(200, { status: 'ok', rule_arm: 'shadow', reload_error: '' })
    render(<Research />)
    const btn = await screen.findByTestId('transition-arm-btn')
    expect(screen.queryByTestId('approve-shadow-btn')).not.toBeInTheDocument()
    fireEvent.click(btn)
    await waitFor(() => expect(calls.length).toBeGreaterThanOrEqual(1))
    const armCall = calls.find((c) => c.url.includes('/api/research/candidates/194/arm'))
    expect(armCall).toBeTruthy()
    expect(armCall.init.method).toBe('POST')
    expect(armCall.init.body).toBe(JSON.stringify({ rule_arm: 'shadow', confirm_transition: true }))
    expect(mocks.confirmDialog).toHaveBeenCalledTimes(1)
    const msg = mocks.confirmDialog.mock.calls[0][0]
    expect(msg).toContain('原地改为 shadow')
    expect(msg).toContain('保留运行统计')
    expect(msg).toContain('载体同步')
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalledWith(expect.stringContaining('转为 shadow'), 'success'))
  }, 15000)

  it('已 shadow 条目仍显示「通过并 shadow 观察」不显示转换按钮', async () => {
    mocks.library.items = [{ id: 'fac_194', candidate_id: 194, kind: 'factor', enabled: true, shadow: true, rule_arm: 'shadow' }]
    global.fetch = vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ status: 'ok' }) }))
    render(<Research />)
    await screen.findByTestId('approve-shadow-btn')
    expect(screen.queryByTestId('transition-arm-btn')).not.toBeInTheDocument()
  }, 15000)

  it('取消确认不发请求', async () => {
    mocks.confirmDialog.mockResolvedValue(false)
    const calls = mockFetchOnce(200, { status: 'ok' })
    render(<Research />)
    const btn = await screen.findByTestId('transition-arm-btn')
    fireEvent.click(btn)
    await waitFor(() => expect(mocks.confirmDialog).toHaveBeenCalledTimes(1))
    expect(calls.some((c) => c.url.includes('/arm'))).toBe(false)
    expect(mocks.showToast).not.toHaveBeenCalled()
  }, 15000)

  it('真 409 仍报错且不弹成功 toast', async () => {
    mockFetchOnce(409, { error: 'research: rule_arm conflicts with existing applied factor entry' })
    render(<Research />)
    const btn = await screen.findByTestId('transition-arm-btn')
    fireEvent.click(btn)
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalled())
    const calls = mocks.showToast.mock.calls
    expect(calls.some((c) => String(c[0]).includes('409') && c[1] === 'error')).toBe(true)
    expect(calls.some((c) => c[1] === 'success')).toBe(false)
  }, 15000)
})
