// carrier_fleet_20261202.test.jsx — §POSITION-LAYER A4-5 花名册的行为锁。
//
// 三条边界（与组件文件头一一对应）：
//  ① 没有读数（null / 空表）⇒ 整块不渲染（不是"没有账号"）；
//  ② 单账号 known=false ⇒ 「读数未知」，绝不出现「已是最新/已一致」这种折叠；
//  ③ 期望版与回执版分两列，心跳年龄缺失也是「读数未知」而不是 0 秒。
import React from 'react'
import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import CarrierFleetPanel, { ackText, heartbeatText } from '../components/CarrierFleetPanel.jsx'

const row = (over = {}) => ({
  user_id: 'u_a',
  name: '甲账号',
  qmt_enabled: true,
  carrier: {
    known: true,
    strategy_version: 'v201-20261202',
    strategy_sha256: 'ab',
    last_ack: { version: 'v200-20261202', ok: true },
    ack_is_stale: true,
  },
  box_heartbeat: { known: true, age_sec: 120 },
  ...over,
})

describe('CarrierFleetPanel', () => {
  it('没有读数整块不渲染（null ≠ 空表）', () => {
    const { container: c1 } = render(<CarrierFleetPanel accounts={null} />)
    expect(c1.firstChild).toBeNull()
    const { container: c2 } = render(<CarrierFleetPanel accounts={[]} />)
    expect(c2.firstChild).toBeNull()
  })

  it('每账号一行：期望版与回执版分列，落后要标出来', () => {
    render(<CarrierFleetPanel accounts={[row()]} />)
    expect(screen.getByTestId('carrier-fleet-row-u_a')).toBeTruthy()
    expect(screen.getByText('v201-20261202')).toBeTruthy()
    expect(screen.getByText('v200-20261202')).toBeTruthy()
    expect(screen.getByText('（回执版本落后）')).toBeTruthy()
    expect(screen.getByText('2 分钟前')).toBeTruthy()
  })

  it('读不到就是读数未知，绝不折成已一致', () => {
    render(<CarrierFleetPanel accounts={[row({
      carrier: { known: false, unknown_reason: 'manifest_absent' },
      box_heartbeat: { known: false },
    })]} />)
    const text = screen.getByTestId('carrier-fleet-row-u_a').textContent
    expect(text).toContain('读数未知')
    expect(text).not.toContain('已是最新')
    expect(text).not.toContain('已一致')
  })

  it('文案函数：缺回执 / 缺心跳都不画 0', () => {
    expect(ackText({ known: true })).toBe('还没有回执')
    expect(ackText(null)).toBe('读数未知')
    expect(heartbeatText({ known: true })).toBe('读数未知')
    expect(heartbeatText({ known: true, age_sec: 0 })).toBe('刚刚')
  })
})
