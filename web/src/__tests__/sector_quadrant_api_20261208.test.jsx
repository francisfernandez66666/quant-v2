// ── §W10 板块四象限只读读面 API 客户端形状测试 sector_quadrant_api_20261208.test.jsx ──
// 验证 板块轮动 tab 的三个只读函数打到正确地址：obs（无参）/ evals（?limit=N）/ shadow。
// 直接走真实 api 模块 + 全局 fetch mock，避免整页 vi.mock 覆盖真实实现。
// English: client-shape tests for the three read-only sector-quadrant endpoints
// (obs / evals?limit=N / shadow). Uses the real api module + a global fetch mock so the
// actual request() shaping (path + query) is exercised, not a page-level stub.
import { describe, it, expect, afterEach, vi } from 'vitest'
import * as api from '../api/index.js'

function mockOk(body) {
  global.fetch = vi.fn().mockResolvedValue({
    status: 200, ok: true, json: async () => body,
  })
}

describe('§W10 板块四象限只读 API 形状', () => {
  afterEach(() => { vi.restoreAllMocks(); delete global.fetch })

  it('GET /api/research/sector-quadrant/obs（无查询串）回传 sectors', async () => {
    mockOk({ ok: true, day: '2026-12-08', sectors: [{ sector: '半导体', state: 'offense' }], effective: {} })
    const r = await api.fetchSectorQuadrantObs()
    expect(r.day).toBe('2026-12-08')
    expect(r.sectors).toHaveLength(1)
    const [url] = global.fetch.mock.calls[0]
    expect(String(url)).toContain('/api/research/sector-quadrant/obs')
    expect(String(url)).not.toContain('?')
  })

  it('GET /api/research/sector-quadrant/evals?limit=20 带上限查询串', async () => {
    mockOk({ ok: true, evals: [] })
    await api.fetchSectorQuadrantEvals()
    const [url] = global.fetch.mock.calls[0]
    expect(String(url)).toContain('/api/research/sector-quadrant/evals?limit=20')
  })

  it('GET /api/research/sector-quadrant/evals?limit=5 尊重入参', async () => {
    mockOk({ ok: true, evals: [] })
    await api.fetchSectorQuadrantEvals(5)
    const [url] = global.fetch.mock.calls[0]
    expect(String(url)).toContain('limit=5')
  })

  it('GET /api/research/sector-quadrant/shadow 无影子时回 exists=false', async () => {
    mockOk({ ok: true, exists: false })
    const r = await api.fetchSectorQuadrantShadow()
    expect(r.exists).toBe(false)
    const [url] = global.fetch.mock.calls[0]
    expect(String(url)).toContain('/api/research/sector-quadrant/shadow')
  })
})
