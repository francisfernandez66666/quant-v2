// ── §W10 板块四象限「每日图形表」口径测试 sector_quadrant_matrix_20261208.test.jsx ──
// 图形表要把"每天的板块情况"都摆进四象限，因此两条口径必须锁住：
//  ① 分组只认四个合法象限；state 为空/未知词一律落 unknown，不猜进任何一格
//     （把未知画成退潮＝给一个假读数）；
//  ② obs 接口仍无查询串，且 `days` 逐日序列原样透传给前端（后端升级前后都兼容）。
// English: tests for the per-day quadrant matrix — grouping never guesses an unknown state into a
// quadrant, and the obs endpoint passes the per-day series through without a query string.
import { describe, it, expect, afterEach, vi } from 'vitest'
import * as api from '../api/index.js'
import { groupQuadrant, QUADRANT_KEYS } from '../utils/sectorQuadrant.js'

describe('groupQuadrant（每日四象限分组）', () => {
  it('四个合法象限各自归位，顺序与 QUADRANT_KEYS 一致', () => {
    const got = groupQuadrant([
      { sector: '半导体', state: 'offense' },
      { sector: '煤炭', state: 'overheat' },
      { sector: '银行', state: 'latent' },
      { sector: '医药', state: 'retreat' },
    ])
    expect(QUADRANT_KEYS).toEqual(['offense', 'overheat', 'latent', 'retreat'])
    expect(got.offense.map((x) => x.sector)).toEqual(['半导体'])
    expect(got.overheat.map((x) => x.sector)).toEqual(['煤炭'])
    expect(got.latent.map((x) => x.sector)).toEqual(['银行'])
    expect(got.retreat.map((x) => x.sector)).toEqual(['医药'])
    expect(got.unknown).toHaveLength(0)
  })

  it('空/未知 state 落 unknown，不折进任何象限', () => {
    const got = groupQuadrant([
      { sector: 'A', state: '' },
      { sector: 'B', state: 'mystery' },
      { sector: 'C' }, // 根本没有 state
      { sector: 'D', state: 'offense' },
    ])
    expect(got.offense.map((x) => x.sector)).toEqual(['D'])
    expect(got.unknown.map((x) => x.sector)).toEqual(['A', 'B', 'C'])
    expect(got.retreat).toHaveLength(0)
  })

  it('坏帧安全退化：null / 非数组 / 缺 sector 的行都不炸', () => {
    expect(groupQuadrant(null).offense).toEqual([])
    expect(groupQuadrant({}).unknown).toEqual([])
    const got = groupQuadrant([null, 42, { state: 'offense' }, { sector: 'X', state: 'offense' }])
    expect(got.offense.map((x) => x.sector)).toEqual(['X'])
  })
})

describe('obs 接口的逐日序列形状', () => {
  afterEach(() => { vi.restoreAllMocks(); delete global.fetch })

  it('无查询串，且 days 原样透传（升序、每天带 sectors）', async () => {
    const body = {
      ok: true,
      day: '2026-12-08',
      sectors: [{ sector: '半导体', state: 'offense' }],
      days: [
        { day: '2026-12-07', sectors: [{ sector: '半导体', state: 'latent' }] },
        { day: '2026-12-08', sectors: [{ sector: '半导体', state: 'offense' }] },
      ],
      effective: { rps_strong: 70 },
    }
    global.fetch = vi.fn().mockResolvedValue({ status: 200, ok: true, json: async () => body })
    const r = await api.fetchSectorQuadrantObs()
    expect(Array.isArray(r.days)).toBe(true)
    expect(r.days.map((d) => d.day)).toEqual(['2026-12-07', '2026-12-08'])
    const [url] = global.fetch.mock.calls[0]
    expect(String(url)).not.toContain('?')
  })
})
