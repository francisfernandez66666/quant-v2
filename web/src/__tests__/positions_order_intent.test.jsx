// positions_order_intent.test.jsx §TQ-ORDER-INTENT（2026-12-30）：解释票据折叠区。
import { describe, it, expect, afterEach } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { render, screen, cleanup } from '@testing-library/react'
import { OrderIntentPanel, orderIntentView } from '../pages/PositionsTopquant20261230.jsx'

const here = path.dirname(fileURLToPath(import.meta.url))
const adviceSrc = fs.readFileSync(path.join(here, '..', '..', '..', 'internal', 'trading', 'advice.go'), 'utf8')

afterEach(() => cleanup())

describe('§TQ-ORDER-INTENT 解释票据', () => {
  it('缺票据显示未生成·不补 0', () => {
    render(<OrderIntentPanel advice={{ action: '加仓', code: '600000' }} />)
    expect(screen.getByTestId('positions-order-intent').textContent).toContain('未生成·不补 0')
    expect(orderIntentView(null).netMarginalAlphaBps).toBe(null)
  })

  it('有票据渲染净边际 alpha/主要贡献/限价保护/过期策略；后端字段 omitempty', () => {
    render(<OrderIntentPanel advice={{ order_intent: {
      intent_id: 'abcdef0123456789', net_marginal_alpha_bps: 6.4,
      top_contributors: [{ factor: 'fac_160', contrib_bps: 7.2 }],
      limit_price_guard: { valid: true, max_buy_price: 10.8 },
      stale_alpha_policy: 'reject_when_stale', expires_at: '2026-12-30 15:00:00',
    } }} />)
    const txt = screen.getByTestId('positions-order-intent').textContent
    for (const s of ['abcdef0123456789', '6.400bp', 'fac_160', '有效', 'reject_when_stale']) {
      expect(txt).toContain(s)
    }
    expect(adviceSrc).toContain('OrderIntent *orderintent.OrderIntent `json:"order_intent,omitempty"`')
  })
})
