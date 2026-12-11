// abstain_codes_20261211.test.jsx — §OPS-MATURITY ⑥ 弃权原因分布的展示锁（2026-12-11）。
//
// 这张卡的全部意义是"把缺数说清楚"，所以它的失效形态就是**替后端编数**：
//  ① available=false（当天没有决策快照 / 未接线）不许画成全 0 分布——"没读过"与"读过且是 0 次"
//     是两件事，画成 0 会被读成"今天维度齐全"，正好把这个方案要根治的假读数再造一份；
//  ② 计数只显示整数次，不许格式化出 `0.00` 这类小数点（0 次本身是有效读数）；
//  ③ 接口还没返回（abstain === undefined）与后端明确说没有（available=false）必须分成两句，
//     否则刷新延迟会被当成故障；
//  ④ 标签一律用后端下发的 label，前端不再翻译一次（两处标签必然漂）。
//  门禁 §335 按 data-testid="abstain-codes" / "abstain-unavailable" 断言在册与负锁。
import { describe, it, expect } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import React from 'react'
import AbstainCodesCard from '../components/AbstainCodesCard.jsx'

cleanup()

describe('AbstainCodesCard 缺数三态', () => {
  it('接口未返回时显示「尚未取到」，不画任何计数', () => {
    render(<AbstainCodesCard />)
    expect(screen.getByTestId('abstain-unavailable').textContent).toContain('尚未取到')
    // 负锁：这条路径不许冒出分布块，否则等于替后端编了一份全 0。
    expect(screen.queryByTestId('abstain-codes')).toBeNull()
  })

  it('available=false 显示「今日无弃权读数」，不画全 0 分布', () => {
    render(<AbstainCodesCard abstain={{ available: false, day: '20261211', total: 0, codes: [] }} />)
    const el = screen.getByTestId('abstain-unavailable')
    expect(el.textContent).toContain('今日无弃权读数')
    expect(screen.queryByTestId('abstain-codes')).toBeNull()
  })

  it('available=true 时逐条渲染维度与次数，0 次是有效读数', () => {
    render(<AbstainCodesCard abstain={{
      available: true, day: '20261211', total: 7,
      codes: [
        { code: 'market_state', label: '市场状态', count: 5 },
        { code: 'emotion_phase', label: '情绪相位', count: 2 },
        { code: 'index_change', label: '大盘指数', count: 0 },
      ],
    }} />)
    expect(screen.getByTestId('abstain-codes')).toBeTruthy()
    // 三个维度各自一行，标签用后端下发的中文
    expect(screen.getByTestId('abstain-code-market_state').textContent).toContain('市场状态')
    expect(screen.getByTestId('abstain-code-market_state').textContent).toContain('5')
    expect(screen.getByTestId('abstain-code-emotion_phase').textContent).toContain('2')
    // 0 次照样显示 0（不是「—」、不是隐藏），因为它是真实读数
    expect(screen.getByTestId('abstain-code-index_change').textContent).toContain('0')
  })

  it('计数不格式化出小数点（负锁：文案里不许出现 0.00）', () => {
    const { container } = render(<AbstainCodesCard abstain={{
      available: true, day: '20261211', total: 0,
      codes: [{ code: 'market_state', label: '市场状态', count: 0 }],
    }} />)
    expect(container.textContent).not.toMatch(/0\.00/)
  })

  it('total=0 时点明「今天没有因缺关键读数被封顶」', () => {
    render(<AbstainCodesCard abstain={{
      available: true, day: '20261211', total: 0, codes: [{ code: 'market_state', label: '市场状态', count: 0 }],
    }} />)
    expect(screen.getByTestId('abstain-codes').textContent).toContain('今天没有因缺关键读数被封顶')
  })
})
