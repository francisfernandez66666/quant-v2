// b4_primary_metric.test.jsx — §B4-PRIMARY（2026-12-26）候选卡顶部 B4 主指标强化。
//
// 断言：
//  ① 正/负/零/缺测四种值都在卡片顶部主块展示，正负着色；
//  ② 主块文案明确「自动裁决唯一依据」「发现期反推不冒充」；
//  ③ renderCandidate 在所有分支之前渲染 B4PrimaryMetric（因子/形态/其它都看得到）。
import { describe, it, expect, afterEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { render, screen, cleanup } from '@testing-library/react'
import { B4PrimaryMetric } from '../pages/ResearchPanels.jsx'
import { fmtExcess, signColor } from '../pages/ResearchHelpers.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const panels = fs.readFileSync(path.join(here, '..', 'pages', 'ResearchPanels.jsx'), 'utf8')

afterEach(() => cleanup())

function renderMetric(candidate, extra = {}) {
  return render(
    <B4PrimaryMetric
      candidate={candidate}
      p={{ fmtExcess, signColor, b4Excess: () => (extra.reasonB4 === undefined ? null : extra.reasonB4) }}
    />,
  )
}

describe('§B4-PRIMARY B4 主指标置顶主块', () => {
  it('正收益显示大号正数并提示自动通过', () => {
    renderMetric({ b4_status: 'ok', avg_excess: 0.042, b4_horizon: 5 })
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('B4 主指标')
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('自动裁决唯一依据')
    const val = screen.getByTestId('b4-primary-value')
    expect(val.textContent).toBe('+4.20%')
    expect(val.style.color).toBe('var(--app-up)')
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('B4 > 0 → 自动裁决通过')
  })

  it('负收益显示大号负数并提示自动驳回', () => {
    renderMetric({ b4_status: 'ok', avg_excess: -0.0134, b4_horizon: 5 })
    const val = screen.getByTestId('b4-primary-value')
    expect(val.textContent).toBe('-1.34%')
    expect(val.style.color).toBe('var(--app-down)')
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('B4 < 0 → 自动裁决驳回')
  })

  it('零与缺测：==0 不自动裁决；未测不冒充发现期反推', () => {
    renderMetric({ b4_status: 'ok', avg_excess: 0 })
    expect(screen.getByTestId('b4-primary-value').textContent).toBe('+0.00%')
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('B4 = 0 → 不自动裁决')
    cleanup()

    renderMetric({ avg_excess: 0 })
    expect(screen.getByTestId('b4-primary-value').textContent).toBe('未测')
    expect(screen.getByTestId('b4-primary-metric').textContent).toContain('未测（先跑 B4 全链路回测）')
  })

  it('reason 最后一次最新回测超额优先于 avg_excess', () => {
    renderMetric(
      { b4_status: 'ok', avg_excess: 0.01, b4_horizon: 5 },
      { reasonB4: 0.0557 },
    )
    expect(screen.getByTestId('b4-primary-value').textContent).toBe('+5.57%')
  })

  it('renderCandidate 所有分支之前统一渲染 B4PrimaryMetric', () => {
    const pos = panels.indexOf('<B4PrimaryMetric candidate={c} p={p} />')
    expect(pos).toBeGreaterThan(0)
    expect(pos).toBeLessThan(panels.indexOf("c.kind === 'factor' ? ("))
    expect(pos).toBeLessThan(panels.indexOf("c.kind === 'pattern' ? ("))
  })
})
