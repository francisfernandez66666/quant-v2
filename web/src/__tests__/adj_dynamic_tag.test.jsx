// adj_dynamic_tag.test.jsx — §ADJ-DYN-BASIS（2026-12-26）前端动态口径展示测试。
//
// 断言：
//  ① 候选级动态 tag/dv/tail 优先于列表级 adjMeta；
//  ② 缺动态 tag 时 fail-closed 显示「口径未解析」，绝不用静态基线冒充完整 tag；
//  ③ 静态基线只做独立标签展示，完整 tag 原样上屏（含 :dv=:ev=）；
//  ④ 基线失效标记独立渲染。
import { describe, it, expect } from 'vitest'
import { render, screen } from '@testing-library/react'
import { adjBasisView, AdjBasisLine } from '../pages/ResearchPanels.jsx'
import { CURRENT_ADJ_BASELINE, isAdjBasisStale } from '../pages/ResearchHelpers.jsx'

const TAG = 'hfq-forward-fill-2:dv=dv-20261226:ev=01234567'

describe('§ADJ-DYN-BASIS 动态口径展示', () => {
  it('候选级字段优先于列表级 adjMeta', () => {
    const v = adjBasisView(
      { adj_basis_current: TAG, adj_data_version: 'dv-20261226', adj_tail_seq: 42 },
      { adj_basis_current: 'meta-tag:dv=old:ev=deadbeef', adj_data_version: 'old', adj_tail_seq: 1 },
    )
    expect(v.cur).toBe(TAG)
    expect(v.dv).toBe('dv-20261226')
    expect(v.tail).toBe(42)
    expect(v.unresolved).toBe(false)
  })

  it('候选缺字段回落 adjMeta；两者都缺按 fail-closed 标未解析', () => {
    const fromMeta = adjBasisView({}, { adj_basis_current: TAG, adj_data_version: 'dv-20261226', adj_tail_seq: 7 })
    expect(fromMeta.cur).toBe(TAG)
    expect(fromMeta.unresolved).toBe(false)

    const missing = adjBasisView({}, {})
    expect(missing.unresolved).toBe(true)
    expect(missing.cur).toBe('')
  })

  it('渲染完整动态 tag/dv/tail 与静态基线标签', () => {
    render(<AdjBasisLine candidate={{ adj_basis_current: TAG, adj_data_version: 'dv-20261226', adj_tail_seq: 9 }} adjMeta={{}} />)
    expect(screen.getByText(TAG)).toBeInTheDocument()
    expect(screen.getByText(/数据版本 dv-20261226/)).toBeInTheDocument()
    expect(screen.getByText(/tail_seq 9/)).toBeInTheDocument()
    expect(screen.getByText(new RegExp(`静态基线 ${CURRENT_ADJ_BASELINE}`))).toBeInTheDocument()
  })

  it('缺动态 tag 时渲染 fail-closed 提示与错误原因', () => {
    render(<AdjBasisLine candidate={{ basis_resolution_error: 'data_versions missing' }} adjMeta={{}} />)
    expect(screen.getByText(/口径未解析（fail-closed）/)).toBeInTheDocument()
    expect(screen.getByText(/data_versions missing/)).toBeInTheDocument()
  })

  it('stale 标记独立渲染；动态 tag 只按基线前缀判定回退', () => {
    render(<AdjBasisLine candidate={{ adj_basis_current: TAG, stale_adj_basis: true }} adjMeta={{}} />)
    expect(screen.getByText('基线口径已失效')).toBeInTheDocument()
    expect(CURRENT_ADJ_BASELINE).toBe('hfq-forward-fill-2')
    expect(isAdjBasisStale({ adj_basis: TAG })).toBe(false)
    expect(isAdjBasisStale({ adj_basis: 'hfq-forward-fill-1:dv=x:ev=00000000' })).toBe(true)
  })
})
