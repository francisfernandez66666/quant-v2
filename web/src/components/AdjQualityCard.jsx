// AdjQualityCard.jsx — §5.13 复权数据质量看板最小只读卡片（2026-12-26）
//
// 只读展示 GET /api/data_quality/adj 返回的 AdjQualitySnapshot：
// 历史版本 / 事件哈希前 8 / tail_seq / 最后日期、增量/全量审计 verdict 与偏差、
// 质量计数（missing/bad/unverified/bad_codes）、影子对账、交易日 lag、涨跌停覆盖率、
// 退市池统计、自动裁决摘要与最近演练记录。
//
// 展示纪律：
//  ① 纯只读：不提供任何修复/重跑/写入按钮，也不发任何 POST/PUT/DELETE 请求；
//  ② 缺失与 0 分开：没记录显示「无审计记录」/「未采集」/「未演练」，绝不用 0 冒充真实读数；
//  ③ 影子对账无记录（shadow 缺省）显示「未做影子对账」，不算失败，也不冒充 ok；
//  ④ 读取失败显式显示「读取失败」与原因，不隐藏。
// §ADJ-QUALITY-LATENCY：失败态提供只读重试按钮并重置 aliveRef，兼容 StrictMode 双挂载；
// 缺数仍走显式空态，缺影子记录仍显示「未做影子对账」，读取失败显式报错。
import React, { useCallback, useEffect, useRef, useState } from 'react'
import { Button, Card, Tag } from 'tdesign-react'
import * as api from '../api/index.js'

// 缺数占位：null/undefined/空串/NaN 一律「—」；0 是有效读数必须保留。
function shown(v) {
  if (v === null || v === undefined || v === '') return '—'
  if (typeof v === 'number' && !Number.isFinite(v)) return '—'
  return String(v)
}

// 浮点偏差：保留两位并附 pp；缺数不伪造 0。
function fmtPP(v) {
  if (v === null || v === undefined || v === '') return '—'
  const n = Number(v)
  if (!Number.isFinite(n)) return '—'
  return n.toFixed(2) + ' pp'
}

// 事件哈希只展示前 8 位（与动态 tag ev=<hash8> 同口径）。
function hash8(v) {
  const s = typeof v === 'string' ? v : ''
  return s ? s.slice(0, 8) : '—'
}

// verdict 保留后端原枚举（ok/warn/fail），映射主题仅作着色，不改文案取值。
function verdictTheme(v) {
  if (v === 'ok') return 'success'
  if (v === 'warn') return 'warning'
  if (v === 'fail') return 'danger'
  return 'default'
}

function AuditRunBlock({ title, run }) {
  if (!run) {
    return (
      <div style={{ margin: '4px 0', fontSize: 12 }}>
        <b>{title}</b>：<span data-testid={`dq-${title}-empty`}>无审计记录</span>
      </div>
    )
  }
  return (
    <div style={{ margin: '4px 0', fontSize: 12, lineHeight: 1.8 }}>
      <b>{title}</b>{' '}
      <Tag theme={verdictTheme(run.verdict)} variant="light-outline">{shown(run.verdict)}</Tag>{' '}
      <span>run={shown(run.run_id)}</span>{' · '}
      <span>版本 {shown(run.data_version)}</span>{' · '}
      <span>完成 {shown(run.finished_at || run.started_at)}</span>
      <div>
        缺失行 {shown(run.missing_rows)} · 坏行 {shown(run.bad_rows)} · 未验证行 {shown(run.unverified_rows)} ·
        坏代码 {shown(run.bad_codes)}
      </div>
      <div>
        偏差 P50 {fmtPP(run.p50_dev_pp)} · P95 {fmtPP(run.p95_dev_pp)} · Max {fmtPP(run.max_dev_pp)}
      </div>
    </div>
  )
}

export default function AdjQualityCard() {
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [snap, setSnap] = useState(null)

  const aliveRef = useRef(false)
  // 只读重试：不发任何写请求；aliveRef 每次挂载重置，避免 StrictMode 双挂载卡在加载中。
  const load = useCallback(() => {
    setLoading(true)
    api.fetchAdjQuality()
      .then((d) => {
        if (!aliveRef.current) return
        setSnap(d && typeof d === 'object' ? d : null)
        setError('')
      })
      .catch((e) => {
        if (!aliveRef.current) return
        setSnap(null)
        setError((e && (e.message || String(e))) || '未知错误')
      })
      .finally(() => { if (aliveRef.current) setLoading(false) })
  }, [])
  useEffect(() => {
    aliveRef.current = true
    load()
    return () => { aliveRef.current = false }
  }, [load])

  let body
  if (loading) {
    body = <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>质量看板加载中…</div>
  } else if (error) {
    // 读取失败显式报错，不伪装成「无审计记录」也不画 0
    body = (
      <div data-testid="dq-error" style={{ fontSize: 12, color: 'var(--app-up)' }}>
        读取失败：{error}{' '}
        <Button size="small" variant="outline" data-testid="dq-retry" onClick={load}>重试</Button>
      </div>
    )
  } else if (!snap || Object.keys(snap).length === 0) {
    body = (
      <div data-testid="dq-empty" style={{ fontSize: 12, color: 'var(--app-muted)' }}>
        无审计记录（接口未返回质量快照）
      </div>
    )
  } else {
    const lag = snap.data_lag_trading_days && typeof snap.data_lag_trading_days === 'object'
      ? Object.entries(snap.data_lag_trading_days)
      : []
    const shadow = snap.shadow
    const pit = snap.pit
    const limits = snap.limits_coverage
    const auto = snap.auto_decision
    const drill = snap.last_drill
    body = (
      <div data-testid="dq-snapshot" style={{ fontSize: 12, lineHeight: 1.8 }}>
        {/* 版本与时间锚点 */}
        <div>
          历史版本 {shown(snap.history_version)} · 事件哈希 {hash8(snap.events_hash)} ·
          tail_seq {shown(snap.tail_seq)} · 最后日期 {shown(snap.last_date)} ·
          生成于 {shown(snap.generated_at)} · schema {shown(snap.schema_version)}
        </div>

        {/* 增量 / 全量审计 */}
        <AuditRunBlock title="增量审计" run={snap.audit_incremental} />
        <AuditRunBlock title="全量审计" run={snap.audit_full} />

        {/* 影子对账：无记录=未做影子对账（不是失败，也不是 ok） */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-shadow">
          <b>影子对账</b>：
          {!shadow ? (
            <span>未做影子对账</span>
          ) : (
            <>
              <Tag theme={shadow.status === 'ok' ? 'success' : shadow.status === 'mismatch' ? 'danger' : 'warning'} variant="light-outline">
                {shown(shadow.status)}
              </Tag>{' '}
              <span>scope={shown(shadow.scope)}</span>{' · '}
              <span>run={shown(shadow.run_id)}</span>{' · '}
              <span>检查行 {shown(shadow.checked_rows)}</span>{' · '}
              <span>除权日不一致 {shown(shadow.ex_date_mismatches)}</span>{' · '}
              <span>因子不一致 {shown(shadow.factor_mismatch_rows)}</span>{' · '}
              <span>Max 偏差 {fmtPP(shadow.max_dev_pp)}</span>
            </>
          )}
        </div>

        {/* 交易日 lag */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-lag">
          <b>交易日 lag</b>：
          {lag.length ? lag.map(([k, v]) => (
            <span key={k} style={{ marginRight: 10 }}>{k} {shown(v)}</span>
          )) : <span>—（未采集）</span>}
        </div>

        {/* 涨跌停覆盖率 */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-limits">
          <b>涨跌停覆盖率</b>：
          {!limits ? (
            <span>未采集</span>
          ) : limits.available === false ? (
            <span>不可用：{shown(limits.reason)}</span>
          ) : (
            <span>
              {shown(limits.from)} ~ {shown(limits.to)} · 覆盖率 {fmtPP(Number.isFinite(Number(limits.coverage)) ? Number(limits.coverage) * 100 : null)} ·
              缺失行 {shown(limits.missing_rows)}
            </span>
          )}
        </div>

        {/* 退市池 / 股票池 PIT */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-pit">
          <b>退市池 / 股票池 PIT</b>：
          {!pit ? (
            <span>未采集</span>
          ) : pit.available === false ? (
            <span>不可用：{shown(pit.reason)}</span>
          ) : (
            <span>
              as_of {shown(pit.as_of)} · list 覆盖 {shown(pit.list_coverage)} · delist 覆盖 {shown(pit.delist_coverage)} ·
              退市池内 {shown(pit.delisted_in_pool)} · 缺 list {shown(pit.missing_list)} · 缺 delist {shown(pit.missing_delist)}
            </span>
          )}
        </div>

        {/* 自动裁决摘要 */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-auto">
          <b>自动裁决摘要</b>：
          {!auto ? (
            <span>无记录</span>
          ) : (
            <span>
              batch {shown(auto.batch_id)} · 最近 {shown(auto.last_run_at)} ·
              通过 {shown(auto.approved)} · 已应用 {shown(auto.applied)} · 驳回 {shown(auto.rejected)} ·
              跳过 {shown(auto.skipped)} · 待人工 {shown(auto.pending_manual)}
            </span>
          )}
        </div>

        {/* 最近演练 */}
        <div style={{ margin: '4px 0', fontSize: 12 }} data-testid="dq-drill">
          <b>最近演练</b>：
          {!drill ? (
            <span>未演练</span>
          ) : (
            <span>
              {shown(drill.date)} · {shown(drill.scenario)} · {shown(drill.result)} · owner {shown(drill.owner)} ·
              记录 {shown(drill.record_path)}
            </span>
          )}
        </div>
      </div>
    )
  }

  return (
    <div data-testid="adj-quality-card" style={{ marginBottom: 12 }}>
      <Card title={<span>复权数据质量看板（只读）<Tag size="small" theme="default" style={{ marginLeft: 6 }}>GET /api/data_quality/adj</Tag></span>}>
        {body}
      </Card>
    </div>
  )
}
