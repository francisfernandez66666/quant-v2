// ── §EVAL07 完整 TOTP + httpOnly cookie 会话 前端接线测试（2026-12-21）──
// 锁：cookie 登录不落 token（本地只记非敏感状态）、MFA 二因子分码/提交、MFA 管理端点与卡片流程。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { settle } from './settle.js'

function jsonResponse(status, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    headers: { get: () => null },
  }
}

describe('§EVAL07 前端：cookie 登录与 MFA 二因子', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.spyOn(console, 'warn').mockImplementation(() => {})
  })
  afterEach(() => {
    vi.restoreAllMocks()
    cleanup()
  })

  it('login 走 X-Use-Cookie + credentials=include，响应无 token 时只落非敏感状态', async () => {
    const fetchMock = vi.fn(async () => jsonResponse(200, {
      id: 'u1', account: 'alice', role: 'user', perms: ['config_admin'], expires_at: '2027-01-01T00:00:00Z',
    }))
    vi.stubGlobal('fetch', fetchMock)
    const api = await import('../api/index.js')
    await api.login('alice', 'pw')
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toContain('/api/auth/login')
    expect(init.method).toBe('POST')
    expect(init.credentials).toBe('include')
    expect(init.headers['X-Use-Cookie']).toBe('1')
    expect(localStorage.getItem('liangzai_token')).toBeNull()
    expect(localStorage.getItem('liangzai_cookie_session')).toBe('1')
    expect(api.isLoggedIn()).toBe(true)
    expect(api.isCookieSession()).toBe(true)
    expect(api.getAccount()).toBe('alice')
    expect(api.getRole()).toBe('user')
    expect(api.getPerms()).toEqual(['config_admin'])

    // 登出：清本地并 POST logout（带 cookie 即可吊销服务端会话）
    const logoutMock = vi.fn(async () => jsonResponse(200, { revoked: true }))
    vi.stubGlobal('fetch', logoutMock)
    await api.logout()
    expect(logoutMock).toHaveBeenCalled()
    expect(logoutMock.mock.calls[0][1].credentials).toBe('include')
    expect(api.isLoggedIn()).toBe(false)
    expect(localStorage.getItem('liangzai_cookie_session')).toBeNull()
  })

  it('mfa_required 首轮抛可识别错误；带 code 二轮提交成功', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse(401, { error: 'mfa_required', message: '需要两步验证码', mfa_required: true }))
      .mockResolvedValueOnce(jsonResponse(200, { id: 'u1', account: 'alice', role: 'admin', perms: [], expires_at: '' }))
    vi.stubGlobal('fetch', fetchMock)
    const api = await import('../api/index.js')
    const err = await api.login('alice', 'pw').catch((e) => e)
    expect(err.mfa_required).toBe(true)
    expect(err.message).toBe('请输入两步验证码')
    await api.login('alice', 'pw', '123456')
    const secondBody = JSON.parse(fetchMock.mock.calls[1][1].body)
    expect(secondBody.code).toBe('123456')
    expect(api.isLoggedIn()).toBe(true)
  })

  it('MFA 管理端点：status/enroll/confirm/disable 路径与方法正确', async () => {
    const fetchMock = vi.fn(async () => jsonResponse(200, { ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const api = await import('../api/index.js')
    await api.fetchMFAStatus()
    await api.enrollMFA()
    await api.confirmMFA(' 654321 ')
    await api.disableMFA('ABCD-EFGH')
    const calls = fetchMock.mock.calls.map(([u, init]) => [u, init.method, init.body || ''])
    expect(calls[0][0]).toContain('/api/auth/mfa/status')
    expect(calls[0][1]).toBe('GET')
    expect(calls[1][0]).toContain('/api/auth/mfa/enroll')
    expect(calls[1][1]).toBe('POST')
    expect(calls[2][0]).toContain('/api/auth/mfa/confirm')
    expect(JSON.parse(calls[2][2]).code).toBe('654321')
    expect(calls[3][0]).toContain('/api/auth/mfa/disable')
    expect(JSON.parse(calls[3][2]).code).toBe('ABCD-EFGH')
  })

  it('MFAConfigCard：开启 → 展示一次性密钥 → 确认 → 展示恢复码', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse(200, { enabled: false, pending: false, recovery_codes_remaining: 0, global_required: false }))
      .mockResolvedValueOnce(jsonResponse(200, { secret: 'JBSWY3DPEHPK3PXP', otpauth_uri: 'otpauth://totp/Quant:a?secret=JBSWY3DPEHPK3PXP&issuer=Quant', issuer: 'Quant', account: 'a' }))
      .mockResolvedValueOnce(jsonResponse(200, { enabled: false, pending: true, recovery_codes_remaining: 0, global_required: false }))
      .mockResolvedValueOnce(jsonResponse(200, { enabled: true, recovery_codes: ['AAAA-BBBB-CCCC-DDDD', 'EEEE-FFFF-GGGG-HHHH'] }))
      .mockResolvedValueOnce(jsonResponse(200, { enabled: true, pending: false, recovery_codes_remaining: 2, global_required: false }))
    vi.stubGlobal('fetch', fetchMock)
    const { default: MFAConfigCard } = await import('../components/MFAConfigCard.jsx')
    render(<MFAConfigCard />)
    await settle()
    fireEvent.click(screen.getByRole('button', { name: '开启两步验证' }))
    await settle()
    expect(screen.getByTestId('mfa-secret').textContent).toBe('JBSWY3DPEHPK3PXP')
    fireEvent.change(screen.getByPlaceholderText('输入验证器 6 位动态码'), { target: { value: '123456' } })
    fireEvent.click(screen.getByRole('button', { name: '确认绑定' }))
    await settle()
    expect(screen.getByTestId('mfa-recovery-codes').textContent).toContain('AAAA-BBBB-CCCC-DDDD')
    expect(screen.getByText('已启用')).toBeInTheDocument()
  })
})
