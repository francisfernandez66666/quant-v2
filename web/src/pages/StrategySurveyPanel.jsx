// ── 战法基线排摸面板（strategy_survey.json 只读展示；§STRATEGY-SURVEY-UI 2026-12-28） ──
// 独立文件而非塞进 Research.jsx：避免主页面越过 §B01 行数基线；产物缺失/报错显式提示，不伪造。
import React, { useEffect, useState } from 'react'
import { Button, Card, Tag } from 'tdesign-react'
import PagedTable from '../components/PagedTable.jsx'
import * as api from '../api/index.js'
import { signColor } from './ResearchHelpers.jsx'

// 战法排摸只读面板：进入激活态时拉取最新产物；summary/verdict/kind 计数 + 分页表格。
// English: read-only strategy-survey panel with summary tags and paginated records table.
export default function StrategySurveyPanel({ active }) {
  const [survey, setSurvey] = useState(null)
  const [surveyLoading, setSurveyLoading] = useState(false)
  const [surveyError, setSurveyError] = useState('')

  // 进入「战法排摸」标签页时重拉一次：产物由盘后重跑生成，缓存不跨刷新。
  async function loadStrategySurvey() {
    setSurveyLoading(true)
    setSurveyError('')
    try {
      const res = await api.fetchResearchStrategySurvey()
      setSurvey(res && Array.isArray(res.records) ? res : null)
      if (!res || !Array.isArray(res.records)) setSurveyError('排摸产物缺少 records 数组')
    } catch (e) {
      setSurvey(null)
      setSurveyError((e && (e.message || e.toString())) || '未知错误')
    } finally {
      setSurveyLoading(false)
    }
  }

  // active 由父组件标签页切换驱动；仅进入时触发一次，不干扰其它面板轮询。
  useEffect(() => {
    if (active) loadStrategySurvey()
  }, [active])

  const recs = survey && Array.isArray(survey.records) ? survey.records : []
  // 汇总计数：按 verdict 与 kind 分桶，供顶部标签直读。
  const verdictCounts = {}
  const kindCounts = {}
  recs.forEach((r) => {
    const v = (r && r.verdict) || 'unknown'
    verdictCounts[v] = (verdictCounts[v] || 0) + 1
    const k = (r && r.kind) || 'unknown'
    kindCounts[k] = (kindCounts[k] || 0) + 1
  })
  const win = (survey && survey.window) || {}

  return (
    <div style={{ marginTop: 12 }}>
      <Card title={<span>战法排摸（strategy_survey.json）{survey && <Tag style={{ marginLeft: 8 }}>{survey.records.length} 条</Tag>}</span>}>
        <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 8, flexWrap: 'wrap' }}>
          <Button theme="default" variant="outline" size="small" loading={surveyLoading} onClick={loadStrategySurvey}>刷新</Button>
          {surveyError && <span style={{ color: 'var(--app-up)', fontSize: 12 }}>读取失败：{surveyError}</span>}
        </div>
        {!survey && surveyLoading && <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>加载中...</div>}
        {!survey && !surveyLoading && !surveyError && <div style={{ fontSize: 12, color: 'var(--app-muted)' }}>尚无排摸产物（盘后 strategy-survey 生成）。</div>}
        {survey && (
          <div>
            <div data-testid="strategy-survey-summary" style={{ display: 'flex', flexWrap: 'wrap', gap: 8, fontSize: 12, color: 'var(--app-muted)', marginBottom: 8 }}>
              <span>生成时间：{survey.generated_at || '—'}</span>
              <span>口径：<code>{survey.adj_basis_current || survey.adj_basis_tag || '—'}</code></span>
              <span>窗口：{win.start || '—'} ~ {win.end || '—'} · h={win.horizon ?? '—'}</span>
              <span>unhealthy：<b style={{ color: Number(survey.unhealthy) > 0 ? 'var(--app-up)' : 'var(--app-text-1)' }}>{survey.unhealthy ?? '—'}</b></span>
              <span>unsurveyable：{survey.unsurveyable ?? '—'}</span>
            </div>
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginBottom: 8 }}>
              {Object.entries(verdictCounts).map(([k, n]) => (
                <Tag key={'vc-' + k} theme={k === 'ok' ? 'success' : (k === 'flipped_sign' ? 'danger' : 'warning')}>{k} {n}</Tag>
              ))}
              {Object.entries(kindCounts).map(([k, n]) => (
                <Tag key={'kc-' + k} variant="outline">{k} {n}</Tag>
              ))}
            </div>
            <PagedTable
              data={recs}
              rowKey={(r) => (r.kind || '') + ':' + (r.id || '')}
              size="small"
              pagination={{ pageSize: 15, showJumper: true, total: recs.length }}
              columns={[
                { colKey: 'id', title: 'ID', cell: ({ row }) => row.id || '—' },
                { colKey: 'kind', title: '类型', width: 80 },
                { colKey: 'name', title: '名称', cell: ({ row }) => row.name || '—' },
                { colKey: 'enabled', title: '启用', width: 70, cell: ({ row }) => (row.enabled ? '是' : '否') },
                { colKey: 'verdict', title: '判读', cell: ({ row }) => <Tag theme={row.verdict === 'ok' ? 'success' : (row.verdict === 'flipped_sign' ? 'danger' : 'warning')}>{row.verdict || '—'}</Tag> },
                { colKey: 'stale_basis', title: '口径失效', width: 80, cell: ({ row }) => (row.stale_basis ? '是' : '否') },
                { colKey: 'signals', title: '信号', width: 70, cell: ({ row }) => (row.replay && row.replay.signals !== undefined ? row.replay.signals : '—') },
                { colKey: 'win_rate', title: '胜率%', width: 80, cell: ({ row }) => (row.replay && row.replay.win_rate_pct !== undefined ? Number(row.replay.win_rate_pct).toFixed(1) : '—') },
                { colKey: 'expectancy', title: '期望%', width: 90, cell: ({ row }) => (row.replay && row.replay.expectancy_pct !== undefined ? <span style={{ color: signColor(row.replay.expectancy_pct) }}>{(Number(row.replay.expectancy_pct) >= 0 ? '+' : '') + Number(row.replay.expectancy_pct).toFixed(2)}</span> : '—') },
              ]}
            />
          </div>
        )}
      </Card>
    </div>
  )
}
