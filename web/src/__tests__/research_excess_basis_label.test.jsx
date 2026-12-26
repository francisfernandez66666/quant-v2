// research_excess_basis_label.test.jsx — §EXCESS-DISPLAY（2026-12-26）B4 回测超额与发现期反推分标签展示。
//
// 锁定四件事：
//  ① parseReason 对「最新回测超额」取追加式 reason 的**最后一次**出现；
//  ② b4Excess 只认 B4 权威键，缺测返回 null（绝不用反推/0 冒充）；
//  ③ genExcess 只认发现期「反推超额=」，与 B4 完全分离；
//  ④ ResearchPanels 渲染两个独立标签，且不存在混合回退逻辑。
import { describe, it, expect } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { readPageSource } from './pageSource.js'
import { parseReason, b4Excess, genExcess } from '../pages/Research.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const panels = fs.readFileSync(path.join(here, '..', 'pages', 'ResearchPanels.jsx'), 'utf8')
const research = readPageSource('Research')
const helpers = readPageSource('ResearchHelpers')

describe('§EXCESS-DISPLAY B4 与发现期反推分标签', () => {
  it('parseReason 对最新回测超额取最后一次出现', () => {
    const c = {
      reason: '样本内IR=1.20 反推超额=0.1640 最新回测超额=0.0420 反推超额=0.1640 最新回测超额=0.0557',
    }
    expect(parseReason(c, '最新回测超额')).toBeCloseTo(0.0557, 6)
    expect(b4Excess(c)).toBeCloseTo(0.0557, 6)
    expect(genExcess(c)).toBeCloseTo(0.164, 6)
  })

  it('b4Excess 缺 B4 时返回 null，绝不回退发现期反推值', () => {
    const c = { reason: '反推超额=0.1640', avg_excess: 0.164 }
    expect(b4Excess(c)).toBeNull()
    expect(genExcess(c)).toBeCloseTo(0.164, 6)
    expect(b4Excess({ reason: '' })).toBeNull()
    expect(genExcess({ reason: '' })).toBeNull()
  })

  it('前端同时展示「B4 回测超额」与「发现期反推超额」两个标签', () => {
    expect(panels).toContain('B4 回测超额')
    expect(panels).toContain('发现期反推超额')
    expect(panels).toContain('b4Excess(c)')
    expect(panels).toContain('genExcess(c)')
  })

  it('负锁：混合回退逻辑不得回潮', () => {
    const all = panels + research + helpers
    expect(all).not.toMatch(/fresh === null \? parseReason\(c, '反推超额'\)/)
    expect(all).not.toMatch(/latestExcess\(c\).*反推超额/)
    expect(research).not.toContain('function latestExcess(c)')
  })
})
