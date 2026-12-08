// ── §W10 板块四象限散点图口径测试 sector_quadrant_chart_20261208.test.jsx ──
// 每日四象限从「2×2 卡片 + …+N 折叠」改成真正的坐标系散点图，三条口径必须锁住：
//  ① 横轴自适应：有拥挤度用拥挤度（0–100，阈值 crowd_hot），没有就退到宽度（0–1，阈值
//     breadth_line）——旧版烘焙的 crowd_pct 是 NULL，硬用拥挤度当横轴会画出一张空图；
//  ② 缺任一维的行不进图（skipped 原样带回，页面在名单里列出），绝不把 NULL 画成 0；
//  ③ 图上只承载两维坐标，点的颜色由后端 `state` 决定，前端不重算象限；
//     图下名单完整列出全部板块（无 …+N 截断）。
// English: tests for the quadrant scatter chart — the X axis falls back from crowding to breadth,
// rows missing an axis are skipped instead of plotted as zero, colors follow the backend state, and
// the name list under the chart is never truncated.
import { describe, it, expect } from 'vitest'
import React from 'react'
import { render, fireEvent } from '@testing-library/react'
import SectorQuadrantChart from '../components/SectorQuadrantChart.jsx'
import { buildQuadrantPoints } from '../utils/sectorQuadrant.js'

const QUADS = [
  { key: 'offense', label: '进攻', color: 'var(--app-up)' },
  { key: 'overheat', label: '过热', color: '#ed7b2f' },
  { key: 'latent', label: '潜伏', color: '#0052d9' },
  { key: 'retreat', label: '退潮', color: 'var(--app-down)' },
]

describe('buildQuadrantPoints（散点图的坐标与轴选择）', () => {
  it('有拥挤度时横轴取 crowd_pct，阈值取 effective.crowd_hot', () => {
    const got = buildQuadrantPoints([
      { sector: '半导体', state: 'offense', rps20: 88, crowd_pct: 62, breadth: 0.72 },
      { sector: '煤炭', state: 'overheat', rps20: 80, crowd_pct: 92, breadth: 0.66 },
    ], { rps_strong: 70, crowd_hot: 80, breadth_line: 0.5 })
    expect(got.xKey).toBe('crowd_pct')
    expect(got.xMax).toBe(100)
    expect(got.xThreshold).toBe(80)
    expect(got.yKey).toBe('rps20')
    expect(got.yThreshold).toBe(70)
    expect(got.points.map((p) => p.sector)).toEqual(['半导体', '煤炭'])
    expect(got.points[0].x).toBe(62)
    expect(got.points[0].y).toBe(88)
    expect(got.skipped).toHaveLength(0)
  })

  it('拥挤度全为 NULL 时退化到宽度轴（0–1 量程 + breadth_line 阈值）', () => {
    const got = buildQuadrantPoints([
      { sector: '银行', state: 'latent', rps20: 55, crowd_pct: null, breadth: 0.61 },
      { sector: '医药', state: 'retreat', rps20: 20, crowd_pct: null, breadth: 0.23 },
    ], { rps_strong: 70, crowd_hot: 80, breadth_line: 0.5 })
    expect(got.xKey).toBe('breadth')
    expect(got.xMax).toBe(1)
    expect(got.xThreshold).toBe(0.5)
    expect(got.points).toHaveLength(2)
    expect(got.points[0].x).toBe(0.61)
  })

  it('缺 rps20 的行落 skipped，不画成 0；两维横轴都没有时整图退化为名单', () => {
    const one = buildQuadrantPoints([
      { sector: 'A', state: 'offense', rps20: 90, breadth: 0.7 },
      { sector: 'B', state: 'offense', rps20: null, breadth: 0.5 },
    ], {})
    expect(one.points.map((p) => p.sector)).toEqual(['A'])
    expect(one.skipped.map((p) => p.sector)).toEqual(['B'])

    const none = buildQuadrantPoints([
      { sector: 'C', state: 'latent', rps20: 40, crowd_pct: null, breadth: null },
    ], {})
    expect(none.xKey).toBeNull()
    expect(none.points).toHaveLength(0)
    expect(none.skipped.map((p) => p.sector)).toEqual(['C'])
  })

  it('effective 缺失时阈值走出厂档（70 / 80 / 0.5），不因缺配置而不画线', () => {
    const crowd = buildQuadrantPoints([{ sector: 'A', state: 'offense', rps20: 80, crowd_pct: 50 }], null)
    expect(crowd.xThreshold).toBe(80)
    expect(crowd.yThreshold).toBe(70)
    const breadth = buildQuadrantPoints([{ sector: 'A', state: 'latent', rps20: 50, breadth: 0.4 }], null)
    expect(breadth.xThreshold).toBe(0.5)
  })

  it('坏帧安全退化：null / 非数组 / 缺 sector 的行都不炸', () => {
    expect(buildQuadrantPoints(null, null).points).toEqual([])
    expect(buildQuadrantPoints({}, null).points).toEqual([])
    const got = buildQuadrantPoints([null, 42, { state: 'offense' }, { sector: 'X', rps20: 70, crowd_pct: 10 }], {})
    expect(got.points.map((p) => p.sector)).toEqual(['X'])
  })
})

describe('SectorQuadrantChart（图与名单不截断、缺数不画 0）', () => {
  const rows = Array.from({ length: 9 }).map((_, i) => ({
    sector: '板块' + i,
    state: i % 2 === 0 ? 'offense' : 'retreat',
    rps20: 50 + i,
    crowd_pct: 40 + i,
    breadth: 0.4 + i / 100,
    fwd5_pct: null,
  }))

  it('每个板块都画一个点且名字全部可见（无 …+N 截断）', () => {
    const data = buildQuadrantPoints(rows, {})
    const { container } = render(
      <SectorQuadrantChart data={data} quads={QUADS} day="2026-12-08" isLatest />,
    )
    expect(container.querySelectorAll('circle')).toHaveLength(9)
    const titles = Array.from(container.querySelectorAll('title')).map((t) => t.textContent).join('|')
    rows.forEach((r) => expect(titles).toContain(r.sector))
    expect(container.textContent).not.toContain('…+')
  })

  it('悬停给出全部读数；前瞻 5 日缺数显示「—」，绝不显示 0.00%', () => {
    const data = buildQuadrantPoints(rows, {})
    const { container, getByText } = render(
      <SectorQuadrantChart data={data} quads={QUADS} day="2026-12-08" isLatest />,
    )
    fireEvent.mouseEnter(container.querySelectorAll('circle')[0])
    expect(getByText(/前瞻5日/).textContent).toContain('—')
    expect(getByText(/前瞻5日/).textContent).not.toContain('0.00%')
  })

  // 现网形态：旧版烘焙只写 rps20/breadth，crowd_pct 与 mom5 全 NULL（横轴退化到宽度）。
  // 悬停条必须把这两列显示成「—」，`Number(null)===0` 会静默画成 0.00 / 0.00 —— 那是编数。
  it('悬停时缺失的拥挤度/动量显示「—」，不退化成 0.00', () => {
    const data = buildQuadrantPoints([
      { sector: 'A', state: 'offense', rps20: 72, crowd_pct: null, breadth: 0.62, mom5: null, fwd5_pct: null },
    ], {})
    const { container } = render(
      <SectorQuadrantChart data={data} quads={QUADS} day="2026-12-08" isLatest />,
    )
    expect(data.xKey).toBe('breadth')
    fireEvent.mouseEnter(container.querySelectorAll('circle')[0])
    const tip = container.querySelector('[data-testid="sector-quad-tooltip"]').textContent
    expect(tip).toContain('拥挤度 —')
    expect(tip).toContain('动量5 —')
    expect(tip).not.toContain('拥挤度 0.00')
    expect(tip).not.toContain('动量5 0.00')
    // 宽度是本例的横轴，必须有真值（0.62），证明「—」只贴给缺数列。
    expect(tip).toContain('0.62')
  })

  it('没有可入图的点时不渲染坐标系，只说明缺数（不画空轴冒充有读数）', () => {
    const data = buildQuadrantPoints([
      { sector: 'A', state: 'latent', rps20: 40, crowd_pct: null, breadth: null },
    ], {})
    const { container, getByTestId } = render(
      <SectorQuadrantChart data={data} quads={QUADS} day="2026-12-08" />,
    )
    expect(getByTestId('sector-quad-chart-empty')).toBeTruthy()
    expect(container.querySelectorAll('circle')).toHaveLength(0)
  })
})
