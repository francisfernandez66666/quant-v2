// protective_diag_20261229.test.jsx — §PROTECTIVE-DIAG-UPLINK 保护诊断看板行为锁（2026-12-29）。
//
// 三条边界：
//  ① null / 空行且无有效计数 ⇒ 显示「暂无保护诊断」，绝不伪造 0；
//  ② 有数据时渲染 day/at、counts 与 protective_rows 关键字段；
//  ③ 行内缺失字段一律显示 "-"，数值端点接受 number 或 "-" 字符串。
import React from 'react'
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import ProtectiveDiagPanel, { diagText, diagNum } from '../components/ProtectiveDiagPanel.jsx'

afterEach(() => cleanup())

describe('ProtectiveDiagPanel 空态', () => {
  it('null/undefined 显示暂无保护诊断且不画 0', () => {
    const { container } = render(<ProtectiveDiagPanel diag={null} />)
    expect(screen.getByTestId('protective-diag-empty').textContent).toBe('暂无保护诊断')
    expect(container.textContent).not.toContain('cost=')
    expect(screen.queryByTestId('protective-diag-table')).toBeNull()
  })

  it('空行且计数全 0/缺失显示暂无保护诊断，不画伪造 0', () => {
    render(<ProtectiveDiagPanel diag={{ day: '20261229', at: '2026-12-29T14:31:05+08:00', counts: { cost: 0, waterline: 0, fresh_check: 0, veto: 0 }, protective_rows: [] }} />)
    expect(screen.getByTestId('protective-diag-empty').textContent).toBe('暂无保护诊断')
    expect(screen.getByTestId('protective-diag').textContent).not.toContain('cost=0')
    expect(screen.queryByTestId('protective-diag-table')).toBeNull()
  })
})

describe('ProtectiveDiagPanel 有数据', () => {
  it('渲染 day/at、counts 与行关键字段', () => {
    render(<ProtectiveDiagPanel diag={{
      day: '20261229',
      at: '2026-12-29T14:31:05+08:00',
      counts: { cost: 2, waterline: 5, fresh_check: 8, veto: 3 },
      protective_rows: [{
        k: 'fresh', sym: '600721.SH', leg: 'stop_loss', src: 'tp_plan',
        cost: 9.17, line: 8.39, last: 8.55, fresh: 8.54,
        result: 'veto', reason: 'above_water', at: '09:41:18',
      }],
    }} />)
    // 头部与计数
    const head = screen.getByTestId('protective-diag-head').textContent
    expect(head).toContain('20261229')
    expect(head).toContain('2026-12-29T14:31:05+08:00')
    const counts = screen.getByTestId('protective-diag-counts').textContent
    expect(counts).toContain('cost=2')
    expect(counts).toContain('waterline=5')
    expect(counts).toContain('fresh_check=8')
    expect(counts).toContain('veto=3')
    // 行字段顺序：类型/时间/票/来源/成本/线/快照/实时/结果/原因
    const row = screen.getByTestId('protective-diag-row-0').textContent
    for (const field of ['fresh', '09:41:18', '600721.SH', 'tp_plan', '9.17', '8.39', '8.55', '8.54', 'veto', 'above_water']) {
      expect(row).toContain(field)
    }
  })

  it('缺字段/"-"/NaN 一律渲染 "-"，不补 0', () => {
    render(<ProtectiveDiagPanel diag={{
      at: null,
      counts: { cost: 1 },
      protective_rows: [{
        k: 'waterline', sym: '600721.SH', src: '-',
        cost: '-', line: '', last: Number.NaN, fresh: undefined,
        result: null, reason: '',
      }],
    }} />)
    // 计数缺失项显示 "-"（不是 0）
    const counts = screen.getByTestId('protective-diag-counts').textContent
    expect(counts).toContain('cost=1')
    expect(counts).toContain('waterline=-')
    expect(counts).not.toContain('waterline=0')
    expect(counts).not.toContain('veto=0')
    // 头部缺失 at 显示 "-"
    expect(screen.getByTestId('protective-diag-head').textContent).toContain('上报 -')
    // 行内各缺失单元格全部是 "-"
    const cells = Array.from(screen.getByTestId('protective-diag-row-0').querySelectorAll('td')).map((td) => td.textContent)
    expect(cells[0]).toBe('waterline')
    expect(cells[1]).toBe('-')
    expect(cells[2]).toBe('600721.SH')
    expect(cells[3]).toBe('-')
    expect(cells[4]).toBe('-')
    expect(cells[5]).toBe('-')
    expect(cells[6]).toBe('-')
    expect(cells[7]).toBe('-')
    expect(cells[8]).toBe('-')
    expect(cells[9]).toBe('-')
  })

  it('最多只渲染 32 行', () => {
    const rows = Array.from({ length: 40 }, (_, i) => ({ k: 'cost', sym: `60${i}.SH`, at: '09:30:00' }))
    render(<ProtectiveDiagPanel diag={{ day: '20261229', counts: { cost: 40 }, protective_rows: rows }} />)
    expect(screen.getByTestId('protective-diag-row-31')).toBeTruthy()
    expect(screen.queryByTestId('protective-diag-row-32')).toBeNull()
  })

  it('归一函数：缺失/占位/NaN 都返回 "-"', () => {
    expect(diagText(null)).toBe('-')
    expect(diagText('-')).toBe('-')
    expect(diagText('tp_plan')).toBe('tp_plan')
    expect(diagNum(9.17)).toBe('9.17')
    expect(diagNum('8.39')).toBe('8.39')
    expect(diagNum('-')).toBe('-')
    expect(diagNum(Number.NaN)).toBe('-')
    expect(diagNum(undefined)).toBe('-')
  })
})
