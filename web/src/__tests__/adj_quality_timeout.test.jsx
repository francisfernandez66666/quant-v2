// adj_quality_timeout.test.jsx — §ADJ-QUALITY-LATENCY A11–A13：
// 复权质量看板专用长超时与邻座超时契约（不改通用 REQUEST_TIMEOUT）。
import { describe, it, expect, afterEach, vi } from 'vitest'
import * as api from '../api/index.js'

const GENERIC_DEFAULT_MS = 10000
const BACKEND_MEASURED_MS = 53130

function captureTimeout() {
  const delays = []
  const orig = globalThis.setTimeout
  vi.stubGlobal('setTimeout', (fn, ms) => {
    delays.push(ms)
    return orig(fn, ms)
  })
  return delays
}

describe('api - 复权质量看板长超时（§ADJ-QUALITY-LATENCY）', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('A11 ADJ_QUALITY_TIMEOUT_MS ≥ 云端实测 53.13s 且 > 10s', () => {
    expect(api.ADJ_QUALITY_TIMEOUT_MS).toBeGreaterThanOrEqual(BACKEND_MEASURED_MS)
    expect(api.ADJ_QUALITY_TIMEOUT_MS).toBeGreaterThan(GENERIC_DEFAULT_MS)
  })

  it('A12 fetchAdjQuality() 显式带专用长超时，不吃通用 10s', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ schema_version: 'adj-quality/v1' }), { status: 200 }))
    vi.stubGlobal('fetch', f)
    const delays = captureTimeout()
    await api.fetchAdjQuality()
    expect(f).toHaveBeenCalledTimes(1)
    expect(delays).toContain(api.ADJ_QUALITY_TIMEOUT_MS)
    expect(delays).not.toContain(GENERIC_DEFAULT_MS)
  })

  it('A13 邻座超时契约不回退；普通接口仍用 10s', async () => {
    expect(api.REVIEW_TIMEOUT_MS).toBeGreaterThanOrEqual(41500)
    expect(api.LLM_PROBE_TIMEOUT_MS).toBeGreaterThanOrEqual(90000)
    const f = vi.fn(async () => new Response(JSON.stringify({}), { status: 200 }))
    vi.stubGlobal('fetch', f)
    const delays = captureTimeout()
    await api.fetchStrategyConfig()
    expect(delays).toEqual([GENERIC_DEFAULT_MS])
  })
})
