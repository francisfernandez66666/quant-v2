// §STATUS-TOGGLE / §B4-FRESH-EXCESS / §EXCESS-DISPLAY（2026-12-26）前端契约锁：
//  ① 候选详情「B4 回测超额」必须优先取 B4 最新回测回填值，且 reason 是追加式文本，
//     必须取**最后一次**；旧实现恒取发现阶段的 `反推超额=`，现场长期卡在 16.4%。
//     2026-12-26 起 B4 回测与发现期反推彻底分家（b4Excess / genExcess 两个独立出口，
//     禁止无 B4 时回退反推的混合 latestExcess）。
//  ② 已通过/已驳回候选必须仍可互改状态，审批后还要同步刷新战法库，
//     否则新回测结果出来后既看不到也改不动。
import { describe, it, expect } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { readPageSource } from './pageSource.js'

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const src = readPageSource('Research')
const auto = fs.readFileSync(path.join(root, '../../cmd/research/auto.go'), 'utf8')

describe('B4 最新回测超额覆盖发现阶段反推值', () => {
  it('前端有 b4Excess / genExcess 分离出口并取 reason 最后一次最新回测超额', () => {
    expect(src).toContain('export function b4Excess(c)')
    expect(src).toContain('export function genExcess(c)')
    expect(src).toContain("parseReason(c, '最新回测超额')")
    expect(src).toContain("parseReason(c, '反推超额')")
    expect(src).toMatch(/all\[all\.length - 1\]/)
    // §EXCESS-DISPLAY：混合回退 latestExcess 已删除，绝不把反推数当回测事实
    expect(src).not.toContain('function latestExcess(c)')
    expect(src).toContain('B4 回测超额')
    expect(src).toContain('发现期反推超额')
  })
  it('B4 回测回填时写入权威键（负锁：不得只写旧的 B4事件 文案）', () => {
    expect(auto).toContain('最新回测超额=%.4f')
    expect(auto).toContain('rep.TotalEvents')
  })
})

describe('已审批战法状态互改', () => {
  it('审批按钮不再被 proposed 状态门控，且提供改通过/改驳回文案', () => {
    expect(src).not.toContain("canApprove && c.status === 'proposed' && (")
    expect(src).toContain('改通过并应用')
    expect(src).toContain('改驳回')
  })
  it('审批动作后同步刷新战法库', () => {
    const start = src.indexOf('async function refetchCandidatesAfterAction()')
    const body = src.slice(start, start + 400)
    expect(body).toContain('await loadLibrary()')
  })
})
