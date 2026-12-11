// carrier_params_diff_20261211.test.jsx — §PARAMS-AUDIT（2026-12-11 ITEM-①）烘参 diff 读面行为锁。
//
// 这一行是"这次烘焙到底动了哪几个 params 键"的唯一入口，所以三件事必须钉死：
//  ① `available=false`（没有 diff 文件）必须如实说「读数未知」，**绝不许折成「本版零变更」**
//     ——两者在钱路径上的含义完全不同：前者是没读数，后者是确认没动；
//  ② 有读数时只报计数与来源分布，逐键明细要点开才展开（400+ 键直接铺开会淹掉同卡的主读数）；
//  ③ 只读观测腿拉不到时整行空态，**不许弹窗、不许拖垮同卡的版本/回执读数**（§OBS-GUARD 同口径）。
// English: locks for the baked-params diff row; "no diff file" is a missing readout, never
// "zero changes", and the read-only leg degrades silently.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import CarrierUpdatePanel, { paramsDiffSummary } from '../components/CarrierUpdatePanel.jsx'

vi.mock('../api/index.js', () => ({
  requestCarrierUpdate: vi.fn(),
  requestCarrierForceReport: vi.fn(),
  fetchCarrierParamsDiff: vi.fn(),
}))
import { fetchCarrierParamsDiff } from '../api/index.js'

const CARRIER = {
  known: true,
  desired_ready: true,
  request_state: 'idle',
  strategy_version: 'v16-20261111',
  installed: { strategy_version: 'v16-20261111' },
  installed_matches_desired: true,
  last_ack: null,
}

const DIFF = {
  available: true,
  version: 'v7-20261211',
  from_version: 'v6-20261211',
  to_version: 'v7-20261211',
  changed: [
    { key: 'max_positions', old: 6, new: 0, source: 'base' },
    { key: 'sector_rps_strong', old: 70, new: 72, source: 'sector' },
  ],
  added: [{ key: 'sell_confirm_sec', new: 60 }],
  removed: [],
  changed_total: 2,
  changed_by_source: { base: 1, sector: 1 },
}

beforeEach(() => {
  vi.clearAllMocks()
  fetchCarrierParamsDiff.mockResolvedValue(DIFF)
})
afterEach(() => cleanup())

describe('paramsDiffSummary 三态', () => {
  it('available=false ⇒ 读数未知，且不出现「零变更」这种结论', () => {
    const text = paramsDiffSummary({ available: false })
    expect(text).toContain('读数未知')
    expect(text).not.toContain('零变更）') // 「不等于零变更」这半句是澄清，不能写成断言式的「本版零变更」
  })

  it('缺失 diff 对象同样读数未知（拉取失败与没有文件同形）', () => {
    expect(paramsDiffSummary(null)).toContain('读数未知')
  })

  it('有读数 ⇒ 报总键数与来源分布', () => {
    const text = paramsDiffSummary(DIFF)
    expect(text).toContain('本篇 2 键')
    expect(text).toContain('base=1')
    expect(text).toContain('sector=1')
  })
})

describe('载体卡 diff 读数行', () => {
  it('渲染读数行并可按需展开逐键明细', async () => {
    render(<CarrierUpdatePanel carrier={CARRIER} heartbeat={null} />)
    const row = await screen.findByTestId('carrier-params-diff')
    await waitFor(() => expect(row.textContent).toContain('本篇 2 键'))
    // 明细默认折叠，点「展开」才出现。
    expect(screen.queryByTestId('carrier-params-diff-detail')).toBeNull()
    fireEvent.click(screen.getByText('展开'))
    const detail = await screen.findByTestId('carrier-params-diff-detail')
    expect(detail.textContent).toContain('max_positions')
    expect(detail.textContent).toContain('6')
    expect(detail.textContent).toContain('0')
    expect(detail.textContent).toContain('新增 1 键')
  })

  it('无 diff 文件 ⇒ 行内读数未知，且没有「展开」按钮', async () => {
    fetchCarrierParamsDiff.mockResolvedValue({ available: false })
    render(<CarrierUpdatePanel carrier={CARRIER} heartbeat={null} />)
    const row = await screen.findByTestId('carrier-params-diff')
    await waitFor(() => expect(row.textContent).toContain('读数未知'))
    expect(screen.queryByText('展开')).toBeNull()
  })

  it('只读腿抛错 ⇒ 空态，不影响版本读数行', async () => {
    fetchCarrierParamsDiff.mockRejectedValue(new Error('403 forbidden'))
    render(<CarrierUpdatePanel carrier={CARRIER} heartbeat={null} />)
    expect(await screen.findByTestId('carrier-want')).toBeTruthy()
    const row = await screen.findByTestId('carrier-params-diff')
    await waitFor(() => expect(row.textContent).toContain('读数未知'))
  })
})
