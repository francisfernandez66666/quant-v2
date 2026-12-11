// cap_consistency_20261211.test.jsx — §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽只读自检的行为锁。
//
// 这块卡片的失效形态不是"少一行字"，而是**让同一个人误判三层数值**：
//  ① 未加载（caps=null）时必须整块不渲染——闪一张全是「—」的空表会被读成"三层都缺数"；
//  ② 载体层缺席（carrier_params_missing）必须明说「未烘焙」，且屏上**不许**把缺席画成 0%——
//     missing≠empty，0 是一个真实的帽值（"0 只关风险闸，预算层仍按 35%"正是本卡要暴露的陷阱）；
//  ③ 原值 → 生效值不同时要并排显示（用 fmtCap 的两位小数口径），这是读者唯一能看见 0 值语义的地方；
//  ④ 冲突为空时只能说「未发现明显矛盾」，**不许**说成"三层一致"——分层设计下数值本来就允许不同。
// English: behavior locks for the read-only cap-consistency card: null renders nothing, an absent
// carrier layer is never drawn as zero, and an empty conflict list is never worded as "consistent".
import { describe, it, expect } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import React from 'react'
import CapConsistencyCard from '../components/CapConsistencyCard.jsx'

cleanup()

const BASE = {
  uid: 'u_1',
  checked_at: '2026-12-11 10:00:00',
  carrier_params_missing: false,
  conflicts: [],
  rows: [
    { layer: 'risk_gate', key: 'single_stock_value_pct', value: 0, resolved: 35, on: true },
    { layer: 'carrier_cap', key: 'single_stock_cap_pct', value: 35, resolved: 35, on: true },
    { layer: 't_cap', key: 'intraday_cap_pct', value: 30, resolved: 30, on: true },
  ],
}

describe('§CAP-CONSISTENCY 仓位帽一致性卡', () => {
  it('未加载时整块不渲染（避免闪出空表被读成三层缺数）', () => {
    const { container } = render(<CapConsistencyCard caps={null} />)
    expect(container.innerHTML).toBe('')
  })

  it('渲染三层并翻译层名、格式化百分比、标出原值与生效值不同', () => {
    render(<CapConsistencyCard caps={BASE} />)
    expect(screen.getByTestId('cap-consistency')).toBeTruthy()
    expect(screen.getByText('账号风险闸')).toBeTruthy()
    expect(screen.getByText('载体占比帽')).toBeTruthy()
    expect(screen.getByText('T 帽')).toBeTruthy()
    // 原值 0% 与生效值 35% 都要出现：0 不能被吞成「—」
    expect(screen.getByText('0.00%')).toBeTruthy()
    // 生效值 35.00% 出现两处（risk_gate 与 carrier_cap 各一次），用 getAllByText 兜住
    expect(screen.getAllByText('35.00%').length).toBeGreaterThanOrEqual(2)
    expect(screen.getAllByText('30.00%').length).toBeGreaterThanOrEqual(2)
  })

  it('载体烘参缺失时明说「未烘焙」，不把缺席画成 0', () => {
    render(<CapConsistencyCard caps={{ ...BASE, carrier_params_missing: true, rows: [] }} />)
    expect(screen.getByTestId('cap-consistency-missing')).toBeTruthy()
    expect(screen.getByText(/未读到该账号的载体运行时烘参/)).toBeTruthy()
    // 屏上不许出现把缺席层画成 0% 的读数
    expect(screen.queryByText('0.00%')).toBeNull()
  })

  it('有冲突时逐条列出，空冲突只说「未发现明显矛盾」而非「三层一致」', () => {
    const { rerender } = render(<CapConsistencyCard caps={BASE} />)
    expect(screen.getByText(/未发现明显矛盾/)).toBeTruthy()
    expect(screen.queryByText(/三层一致/)).toBeNull()

    rerender(<CapConsistencyCard caps={{ ...BASE, conflicts: ['risk_gate.single_stock vs carrier.single_stock 差 10pp'] }} />)
    expect(screen.getByText('risk_gate.single_stock vs carrier.single_stock 差 10pp')).toBeTruthy()
    expect(screen.getByText('不一致')).toBeTruthy()
  })
})
