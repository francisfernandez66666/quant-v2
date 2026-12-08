// §W10.6 影子象限归因的展示口径单测（2026-12-08）。
//
// 这个数就是"要不要切硬"的唯一证据，所以三条边界必须分别锁住：
//  ① 没有影子文件（整表都没有 shadow_state）⇒ hasShadow=false，页面整列不渲染；
//  ② 观察期外的行（shadow_state 缺）不参与分子也不参与分母——把缺值算成"不同"会虚high，
//     算成"相同"会把切换收益抹平，两种都是在编数；
//  ③ 生效象限缺失（state 为空）也不参与比较，但仍在 total 里（页面要知道有多少行）。
import { describe, it, expect } from 'vitest'
import { sectorShadowSummary } from '../utils/sectorQuadrant.js'

describe('sectorShadowSummary（§W10.6 影子象限归因）', () => {
  it('无影子列：hasShadow=false，差异数与分母都为 0（不画空表）', () => {
    const got = sectorShadowSummary([
      { sector: 'A', state: 'offense' },
      { sector: 'B', state: 'retreat' },
    ])
    expect(got).toEqual({ hasShadow: false, diff: 0, total: 2, compared: 0 })
  })

  it('有影子列：只统计同时有两套判定的行，缺值的行不进分母', () => {
    const got = sectorShadowSummary([
      { sector: 'A', state: 'offense', shadow_state: 'latent' }, // 不同
      { sector: 'B', state: 'retreat', shadow_state: 'retreat' }, // 相同
      { sector: 'C', state: 'latent' },                          // 观察期外：无影子
      { sector: 'D', shadow_state: 'offense' },                  // 生效缺失：不参与比较
    ])
    expect(got.hasShadow).toBe(true)
    expect(got.diff).toBe(1)
    expect(got.compared).toBe(2)
    expect(got.total).toBe(4)
  })

  it('入参不是数组时安全退化（后端返回坏帧不许把页面炸掉）', () => {
    expect(sectorShadowSummary(null)).toEqual({ hasShadow: false, diff: 0, total: 0, compared: 0 })
    expect(sectorShadowSummary(undefined).hasShadow).toBe(false)
    expect(sectorShadowSummary({}).hasShadow).toBe(false)
  })

  it('shadow_state 为 null 与缺失同义（都是"没有影子判定"，不是"未知象限"）', () => {
    const got = sectorShadowSummary([
      { sector: 'A', state: 'offense', shadow_state: null },
      { sector: 'B', state: 'offense', shadow_state: 'overheat' },
    ])
    expect(got.compared).toBe(1)
    expect(got.diff).toBe(1)
  })
})
