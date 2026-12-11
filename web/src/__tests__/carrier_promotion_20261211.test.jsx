// carrier_promotion_20261211.test.jsx — §OPS-MATURITY ⑤ 灰度准入建议的展示锁（2026-12-11）。
//
// 这块读数是「要不要把一条影子腿翻成 live」的唯一屏上依据，所以失效形态同样是**让人翻错档**：
//  ① no_data（一条都没对照上）**不许显示成 0% 或 100%**——前者被读成"全不同意"，
//     后者被读成"全同意"，两样都是替载体编数；
//  ② ready 的文案只说"够格考虑上线"，**绝不说"已可上线/可以武装"**：翻档是 owner 改一个字节；
//  ③ 四档结论各写各的，不许折成一句（天数不足与同意率偏低，下一步查的东西完全不同）；
//  ④ 读数行必须带 data-testid="carrier-promotion"，门禁 §334 按它断言在册。
import { describe, it, expect } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import React from 'react'
import CarrierShadowPanel from '../components/CarrierShadowPanel.jsx'
import { promotionRow, promotionSummary, PROMOTION_VERDICT } from '../utils/carrierShadow.js'

cleanup()

// 一份带建议行的读数：一条 ready、一条 insufficient_days、一条 no_data。
const VIEW = {
  known: true,
  as_of_day: '20261211',
  window_days: 10,
  days_reported: 6,
  required_days: 5,
  kinds: [
    {
      kind: 'n_shape', days_with_data: 5, days_no_hits: 0, days_no_report: 5,
      carrier_rows: 100, engine_agreed: 94, required_days: 5, window_filled: true,
      days: [],
    },
  ],
  promotion: [
    { kind: 'n_shape', days_observed: 5, days_required: 5, agree: 94, compared: 100, agree_rate: 0.94, verdict: 'ready' },
    { kind: 'dragon_return', days_observed: 2, days_required: 5, agree: 3, compared: 4, agree_rate: 0.75, verdict: 'insufficient_days' },
    { kind: 'pattern_template', days_observed: 0, days_required: 5, agree: 0, compared: 0, agree_rate: 0, verdict: 'no_data' },
  ],
}

describe('promotionRow 四档文案', () => {
  it('ready 只说"够格考虑上线"，不替 owner 决定翻档', () => {
    const row = promotionRow(VIEW.promotion[0])
    expect(row.verdict).toBe(PROMOTION_VERDICT.READY)
    expect(row.text).toContain('96.0%'.slice(0, 0) + '94.0%')
    expect(row.text).toContain('5/5 天')
    expect(row.text).not.toMatch(/已可上线|可以武装|自动翻档/)
  })

  it('no_data 不许把 0/0 画成 0% 或 100%，只说"无可对照"', () => {
    const row = promotionRow(VIEW.promotion[2])
    expect(row.text).toContain('无可对照')
    expect(row.text).not.toContain('0.0%')
    expect(row.text).not.toContain('100.0%')
  })

  it('天数不足与低同意率各有一句下一步动作，互不共用', () => {
    const a = promotionRow({ kind: 'x', days_observed: 2, days_required: 5, agree: 1, compared: 1, agree_rate: 1, verdict: 'insufficient_days' })
    const b = promotionRow({ kind: 'x', days_observed: 5, days_required: 5, agree: 8, compared: 10, agree_rate: 0.8, verdict: 'low_agreement' })
    expect(a.action).toContain('继续跑')
    expect(b.action).toContain('阈值')
    expect(a.action).not.toBe(b.action)
  })

  it('未登记的 verdict 判读数未知，不挑一档冒充', () => {
    const row = promotionRow({ kind: 'x', verdict: 'whatever', days_observed: 1 })
    expect(row.action).toContain('未知')
  })
})

describe('promotionSummary 与面板渲染', () => {
  it('known=false 不给结算句（未知态不渲染建议块）', () => {
    expect(promotionSummary({ known: false, promotion: VIEW.promotion })).toBe('')
    expect(promotionSummary(null)).toBe('')
  })

  it('结算句只说"够格考虑上线"，不出现"可武装"', () => {
    const line = promotionSummary(VIEW)
    expect(line).toContain('1 类够格考虑上线')
    expect(line).not.toMatch(/可以武装|应当武装/)
  })

  it('建议行真的上屏，且带 data-testid="carrier-promotion"', () => {
    render(<CarrierShadowPanel shadow={VIEW} />)
    const block = screen.getByTestId('carrier-promotion')
    expect(block.textContent).toContain('n_shape')
    expect(block.textContent).toContain('ready')
    expect(block.textContent).toContain('dragon_return')
    expect(block.textContent).toContain('insufficient_days')
    // no_data 那行不许出现百分号数字（0% / 100% 都是编数）。
    expect(block.textContent).not.toMatch(/0\.0%|100\.0%/)
  })

  it('没有 promotion 字段时整块不渲染（旧后端兼容，空块会被读成全部够格）', () => {
    const { promotion, ...legacy } = VIEW
    render(<CarrierShadowPanel shadow={legacy} />)
    expect(screen.queryByTestId('carrier-promotion')).toBeNull()
  })
})
