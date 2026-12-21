// ── §EVAL07 两步验证（TOTP / MFA）管理卡 ──
// 状态读取 → 绑定（enroll 一次性给密钥/URI → confirm 校验并展示一次性恢复码）→ 停用。
// 种子与恢复码只展示不落本地；接口能力探测用静态属性访问以便 Rollup 摇掉命名空间对象。
import React, { useEffect, useState } from 'react'
import { Card, Button, Input, Tag } from 'tdesign-react'
import * as api from '../api/index.js'

const flex = { display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }
const hint = { fontSize: 12 }

function hasFetchMFAStatus() {
  try { return typeof api.fetchMFAStatus === 'function' } catch (_) { return false }
}

export default function MFAConfigCard() {
  const supported = hasFetchMFAStatus()
  const [status, setStatus] = useState({ enabled: false, pending: false, recovery_codes_remaining: 0, global_required: false })
  const [enroll, setEnroll] = useState(null)
  const [code, setCode] = useState('')
  const [recoveryCodes, setRecoveryCodes] = useState([])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  // 刷新 MFA 状态（启用/待确认/恢复码余量/全局强制），失败展示后端中文错误。
  async function refreshStatus() {
    if (!supported) return
    try {
      const st = await api.fetchMFAStatus()
      setStatus({
        enabled: !!(st && st.enabled),
        pending: !!(st && st.pending),
        recovery_codes_remaining: (st && st.recovery_codes_remaining) || 0,
        global_required: !!(st && st.global_required),
      })
    } catch (e) {
      setError((e && e.message) || '状态读取失败')
    }
  }

  useEffect(() => { refreshStatus() }, []) // eslint-disable-line react-hooks/exhaustive-deps

  // 发起绑定：申请新密钥并展示 otpauth URI。
  async function handleEnroll() {
    setBusy(true); setError(''); setRecoveryCodes([])
    try {
      const res = await api.enrollMFA()
      setEnroll({ secret: res.secret || '', uri: res.otpauth_uri || '' })
      setCode('')
      await refreshStatus()
    } catch (e) {
      setError((e && e.message) || '绑定失败')
    } finally {
      setBusy(false)
    }
  }

  // 确认绑定：校验 6 位动态码并一次性展示恢复码。
  async function handleConfirm() {
    if (!String(code).trim()) { setError('请输入动态码'); return }
    setBusy(true); setError('')
    try {
      const res = await api.confirmMFA(code)
      setRecoveryCodes(Array.isArray(res && res.recovery_codes) ? res.recovery_codes : [])
      setEnroll(null); setCode('')
      await refreshStatus()
    } catch (e) {
      setError((e && e.message) || '确认失败')
    } finally {
      setBusy(false)
    }
  }

  // 停用：校验当前动态码或一枚恢复码后清空密钥材料。
  async function handleDisable() {
    if (!String(code).trim()) { setError('请输入动态码或恢复码'); return }
    setBusy(true); setError('')
    try {
      await api.disableMFA(code)
      setCode(''); setRecoveryCodes([])
      await refreshStatus()
    } catch (e) {
      setError((e && e.message) || '停用失败')
    } finally {
      setBusy(false)
    }
  }

  if (!supported) return null

  return (
    <Card title="两步验证（MFA）">
      <div style={{ ...flex, marginBottom: 8 }}>
        <Tag theme={status.enabled ? 'success' : 'default'} variant="light">{status.enabled ? '已启用' : '未启用'}</Tag>
        {status.enabled && <span style={hint}>恢复码 {status.recovery_codes_remaining}</span>}
        {status.pending && !status.enabled && <Tag theme="warning" variant="light">待确认</Tag>}
        {status.global_required && !status.enabled && <Tag theme="danger" variant="light">需先绑定</Tag>}
      </div>

      {!status.enabled && !enroll && (
        <Button theme="primary" loading={busy} onClick={handleEnroll}>{status.pending ? '重新生成' : '开启两步验证'}</Button>
      )}

      {!status.enabled && enroll && (
        <div>
          <div style={{ marginBottom: 8 }}>密钥：<code data-testid="mfa-secret">{enroll.secret}</code></div>
          <div style={{ ...hint, marginBottom: 8 }}>URI：<span data-testid="mfa-otpauth-uri">{enroll.uri}</span></div>
          <div style={flex}>
            <Input name="mfa_confirm_code" value={code} onChange={setCode} placeholder="输入验证器 6 位动态码" />
            <Button theme="primary" loading={busy} onClick={handleConfirm}>确认绑定</Button>
            <Button variant="outline" onClick={() => { setEnroll(null); setCode(''); setError('') }}>取消</Button>
          </div>
        </div>
      )}

      {status.enabled && (
        <div style={flex}>
          <Input name="mfa_disable_code" value={code} onChange={setCode} placeholder="动态码或恢复码" />
          <Button theme="danger" variant="outline" loading={busy} onClick={handleDisable}>停用两步验证</Button>
        </div>
      )}

      {recoveryCodes.length > 0 && (
        <div data-testid="mfa-recovery-codes">
          <p>恢复码：</p>
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(150px, 1fr))', gap: 4 }}>
            {recoveryCodes.map((c) => <code key={c}>{c}</code>)}
          </div>
        </div>
      )}

      {error && <p className="login-error">{error}</p>}
    </Card>
  )
}
