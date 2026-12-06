// ── §UAT-FIXES-20261206 D-2：咨询页 Enter 发送失效修复 ──
//
// 缺陷：TDesign Textarea 的 onKeydown 回调签名是 (value, context)，原生 KeyboardEvent 在
// context.e 里；旧实现把第一个参数（value 字符串）当事件用，`e.key` 恒 undefined ⇒ Enter
// 永不发送（占位文案却写着「Enter 发送」，文案与行为不一致）。
//
// 本用例渲染真 TDesign Textarea（只 mock api），锁两件事：
//  1. Enter（不带 shiftKey）触发发送；
//  2. Shift+Enter 换行、不发送。
// 修复前必红（consultChat 0 次），修复后必绿。
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'

const h = vi.hoisted(() => ({
  isAdmin: vi.fn(() => true),
  fetchLLMConfig: vi.fn(async () => ({ api_url: 'https://p.example/v1', api_keys: ['sk-…1234'], model: 'm' })),
  fetchConsultHistory: vi.fn(async () => []),
  fetchConsultProMode: vi.fn(async () => ({ enabled: true })),
  setConsultProMode: vi.fn(async () => ({ enabled: true })),
  consultChat: vi.fn(async () => ({ reply: '好的' })),
  clearConsultHistory: vi.fn(async () => ({})),
  setLLMConfig: vi.fn(async () => ({ result: { applied: true } })),
}))

vi.mock('../api/index.js', () => ({
  isAdmin: h.isAdmin,
  isForbidden: (e) => !!(e && e.status === 403),
  fetchLLMConfig: (...a) => h.fetchLLMConfig(...a),
  fetchConsultHistory: (...a) => h.fetchConsultHistory(...a),
  fetchConsultProMode: (...a) => h.fetchConsultProMode(...a),
  setConsultProMode: (...a) => h.setConsultProMode(...a),
  consultChat: (...a) => h.consultChat(...a),
  clearConsultHistory: (...a) => h.clearConsultHistory(...a),
  setLLMConfig: (...a) => h.setLLMConfig(...a),
}))
vi.mock('../ui.jsx', () => ({ showToast: vi.fn() }))

import Consult from '../pages/Consult.jsx'

describe('咨询页 Enter 发送（§UAT-FIXES-20261206 D-2）', () => {
  beforeEach(() => {
    h.isAdmin.mockReset().mockReturnValue(true)
    h.fetchLLMConfig.mockReset().mockResolvedValue({ api_url: 'https://p.example/v1', api_keys: ['sk-…1234'], model: 'm' })
    h.fetchConsultHistory.mockReset().mockResolvedValue([])
    h.fetchConsultProMode.mockReset().mockResolvedValue({ enabled: true })
    h.consultChat.mockReset().mockResolvedValue({ reply: '好的' })
  })

  it('Enter 发送、Shift+Enter 换行（TDesign onKeydown 签名）', async () => {
    render(<Consult />)
    const ta = screen.getByPlaceholderText(/Enter 发送/)

    // Enter（不带 shiftKey）→ 发送
    fireEvent.change(ta, { target: { value: '你好' } })
    fireEvent.keyDown(ta, { key: 'Enter' })
    await waitFor(() => expect(h.consultChat).toHaveBeenCalledWith('你好'))

    // Shift+Enter → 换行，不发送（仍是 1 次）
    fireEvent.change(ta, { target: { value: '第二行' } })
    fireEvent.keyDown(ta, { key: 'Enter', shiftKey: true })
    await new Promise((r) => setTimeout(r, 30))
    expect(h.consultChat).toHaveBeenCalledTimes(1)
  })
})
