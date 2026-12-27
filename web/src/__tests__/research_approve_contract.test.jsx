// research_approve_contract.test.jsx — §FUYAO-S3-SHADOW-APPROVAL（§436）审批入口前端契约锁。
//
// 断言：
//  ① 点击「通过并 shadow 观察」确认后，请求体恰为 {"rule_arm":"shadow"} 走 data 序列化；
//  ② 取消确认不发请求；legacy「审批并应用」不发 rule_arm body；
//  ③ 非 factor 候选不显示 shadow 按钮；无 research_approve 权限不显示操作按钮；
//  ④ 409 冲突显示失败提示且不弹出成功 toast（不假成功）。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, fireEvent, cleanup } from '@testing-library/react'
import Research from '../pages/Research.jsx'
import { approveResearchCandidate } from '../api/research.js'

const mocks = vi.hoisted(() => ({
  confirmDialog: vi.fn(async () => true),
  showToast: vi.fn(),
  hasPerm: vi.fn(() => true),
  candidates: { items: [] },
}))

vi.mock('../ui.jsx', async (orig) => {
  const actual = await orig()
  return { ...actual, showToast: mocks.showToast, confirmDialog: mocks.confirmDialog }
})

// 中文：mock 审批接口与候选源，锁定请求只走 opts.data 且不改旧接口。
vi.mock('../api/index.js', async (orig) => {
  const actual = await orig()
  const empty = vi.fn(async () => ({}))
  return {
    ...actual,
    hasPerm: (...a) => mocks.hasPerm(...a),
    fetchResearchCandidates: vi.fn(async () => ({ candidates: mocks.candidates.items })),
    fetchResearchLibrary: vi.fn(async () => ({ library: [] })),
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

function factorCandidate(extra = {}) {
  return {
    id: 1, kind: 'factor', status: 'proposed',
    factors: '["RDRatio"]',
    weights: '{"weights":{"RDRatio":1},"directions":{"RDRatio":1},"buy_threshold":70}',
    params: '{}', horizon: 5, ir: 0.3, avg_excess: 0.02, b4_status: 'ok',
    ...extra,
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
  mocks.candidates.items = [factorCandidate()]
})

describe('§FUYAO-S3-SHADOW-APPROVAL 审批前端契约', () => {
  it('确认后请求体恰为 {"rule_arm":"shadow"} 且走 data 序列化', async () => {
    const calls = mockFetchOnce(200, { status: 'ok', reload_error: '', rule_arm: 'shadow' })
    render(<Research />)
    const btn = await screen.findByTestId('approve-shadow-btn')
    fireEvent.click(btn)
    await waitFor(() => expect(calls.length).toBeGreaterThanOrEqual(1))
    const approveCall = calls.find((c) => c.url.includes('/api/research/candidates/1/approve'))
    expect(approveCall).toBeTruthy()
    expect(approveCall.init.method).toBe('POST')
    expect(approveCall.init.body).toBe(JSON.stringify({ rule_arm: 'shadow' }))
    expect(mocks.confirmDialog).toHaveBeenCalledTimes(1)
    expect(mocks.confirmDialog.mock.calls[0][0]).toContain('只观察不下单')
    expect(mocks.confirmDialog.mock.calls[0][0]).toContain('不改全局 rule_arm')
    expect(mocks.confirmDialog.mock.calls[0][0]).toContain('量化 tab')
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalledWith(expect.stringContaining('shadow 观察条目'), 'success'))
  }, 15000)

  it('取消确认不发请求', async () => {
    mocks.confirmDialog.mockResolvedValue(false)
    const calls = mockFetchOnce(200, { status: 'ok' })
    render(<Research />)
    const btn = await screen.findByTestId('approve-shadow-btn')
    fireEvent.click(btn)
    await waitFor(() => expect(mocks.confirmDialog).toHaveBeenCalledTimes(1))
    expect(calls.some((c) => c.url.includes('/approve'))).toBe(false)
    expect(mocks.showToast).not.toHaveBeenCalled()
  }, 15000)

  it('legacy 审批不发送 rule_arm 请求体', async () => {
    const calls = mockFetchOnce(200, { status: 'ok', reload_error: '' })
    render(<Research />)
    const legacy = await screen.findByText('审批并应用')
    fireEvent.click(legacy)
    await waitFor(() => expect(calls.length).toBeGreaterThanOrEqual(1))
    const approveCall = calls.find((c) => c.url.includes('/api/research/candidates/1/approve'))
    expect(approveCall).toBeTruthy()
    expect(approveCall.init.body).toBeUndefined()
  }, 15000)

  it('非 factor 候选不显示 shadow 按钮', async () => {
    mocks.candidates.items = [factorCandidate({ id: 2, kind: 'pattern' })]
    global.fetch = vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ status: 'ok' }) }))
    render(<Research />)
    await screen.findByText('审批并应用')
    expect(screen.queryByTestId('approve-shadow-btn')).not.toBeInTheDocument()
  }, 15000)

  it('无 research_approve 权限不显示 shadow 按钮', async () => {
    mocks.hasPerm.mockReturnValue(false)
    global.fetch = vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ status: 'ok' }) }))
    render(<Research />)
    await waitFor(() => expect(screen.queryByText('审批并应用')).not.toBeInTheDocument())
    expect(screen.queryByTestId('approve-shadow-btn')).not.toBeInTheDocument()
  }, 15000)

  it('409 冲突显示失败提示，不弹成功 toast', async () => {
    mockFetchOnce(409, { error: 'rule_arm conflict' })
    render(<Research />)
    const btn = await screen.findByTestId('approve-shadow-btn')
    fireEvent.click(btn)
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalled())
    const calls = mocks.showToast.mock.calls
    expect(calls.some((c) => String(c[0]).includes('409') && c[1] === 'error')).toBe(true)
    expect(calls.some((c) => c[1] === 'success')).toBe(false)
  }, 15000)

  it('approveResearchCandidate 仅显式 opts.data 才发送 body（{{}} 原样序列化）', async () => {
    const calls = mockFetchOnce(200, { status: 'ok' })
    await approveResearchCandidate(9)
    expect(calls[0].init.body).toBeUndefined()
    calls.length = 0
    global.fetch = vi.fn(async (url, init) => {
      calls.push({ url: String(url), init })
      return { ok: true, status: 200, json: async () => ({ status: 'ok' }), headers: new Headers() }
    })
    await approveResearchCandidate(9, { data: { rule_arm: 'shadow' } })
    expect(calls[0].init.body).toBe(JSON.stringify({ rule_arm: 'shadow' }))
  })
})
