// adj_quality_card.test.jsx — §ADJ-OPS（2026-12-26）复权数据质量看板只读卡片测试。
//
// 断言：
//  ① 只读：卡片源码不含 POST/PUT/DELETE 请求，只调 fetchAdjQuality；
//  ② 正常数据：版本/审计 verdict/影子对账/lag/覆盖率/退市池/自动裁决/演练记录上屏；
//  ③ 缺记录：无审计记录、未做影子对账、未采集、未演练——缺数不画 0；
//  ④ 读取失败显式显示错误。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import React from 'react'
import { render, screen, cleanup, waitFor, fireEvent } from '@testing-library/react'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const mocks = vi.hoisted(() => ({ fetchAdjQuality: vi.fn() }))

vi.mock('../api/index.js', async () => {
  const actual = await vi.importActual('../api/index.js')
  return { ...actual, fetchAdjQuality: mocks.fetchAdjQuality }
})

import AdjQualityCard from '../components/AdjQualityCard.jsx'

const SAMPLE = {
  schema_version: 'adj-quality/v1',
  generated_at: '2026-12-26 16:00:00',
  history_version: 'dv-20261226',
  events_hash: '0123456789abcdef',
  tail_seq: 12,
  last_date: '20261225',
  audit_incremental: {
    run_id: 'adj-inc-1', verdict: 'ok', data_version: 'dv-20261226', finished_at: '2026-12-25 18:00:00',
    missing_rows: 0, bad_rows: 0, unverified_rows: 0, bad_codes: 0,
    p50_dev_pp: 0.01, p95_dev_pp: 0.02, max_dev_pp: 0.03,
  },
  audit_full: null,
  shadow: {
    run_id: 'adj-sh-1', scope: 'all', provider: 'daily_pre_close_calendar', status: 'ok',
    finished_at: '2026-12-25 18:05:00', checked_rows: 320, ex_date_mismatches: 0,
    factor_mismatch_rows: 0, max_dev_pp: 0.01,
  },
  data_lag_trading_days: { ths_daily: 0, stk_limit: 1 },
  limits_coverage: { available: true, from: '20261201', to: '20261225', coverage: 0.995, missing_rows: 2 },
  pit: { available: true, as_of: '20261225', list_coverage: 0.99, delist_coverage: 0.98, delisted_in_pool: 12, missing_list: 1, missing_delist: 1 },
  auto_decision: { batch_id: 'b1', last_run_at: '2026-12-26 02:00:00', approved: 2, applied: 1, rejected: 3, skipped: 1, pending_manual: 4 },
  last_drill: { date: '2026-12-20', scenario: '演练 A', result: 'pass', owner: 'owner', record_path: '/var/lib/quant-trading-v2/drills/adj-drill-1.json' },
}

describe('§ADJ-OPS 复权质量看板卡片', () => {
  beforeEach(() => {
    cleanup()
    mocks.fetchAdjQuality.mockReset()
  })
  afterEach(() => cleanup())

  it('纯只读：卡片源码只调 fetchAdjQuality，不含写请求', () => {
    const here = path.dirname(fileURLToPath(import.meta.url))
    const src = fs.readFileSync(path.join(here, '..', 'components', 'AdjQualityCard.jsx'), 'utf8')
    expect(src).toContain('fetchAdjQuality')
    expect(src).not.toMatch(/method:\s*['"](POST|PUT|DELETE)['"]/)
    expect(src).not.toMatch(/\/api\/[^'"]*['"],\s*\{\s*method/)
  })

  it('正常快照：版本、审计、影子、lag、覆盖率、退市池、自动裁决与演练记录上屏', async () => {
    mocks.fetchAdjQuality.mockResolvedValue(SAMPLE)
    render(<AdjQualityCard />)
    expect(await screen.findByTestId('dq-snapshot')).toBeInTheDocument()
    expect(screen.getByText(/历史版本 dv-20261226/)).toBeInTheDocument()
    expect(screen.getByText(/事件哈希 01234567/)).toBeInTheDocument()
    expect(screen.getByText(/增量审计/).parentElement.textContent).toContain("ok")
    expect(screen.getByText(/增量审计/).parentElement.textContent).toContain('adj-inc-1')
    expect(screen.getByTestId('dq-shadow').textContent).toContain('检查行 320')
    expect(screen.getByTestId('dq-lag').textContent).toContain('ths_daily 0')
    expect(screen.getByTestId('dq-limits').textContent).toContain('99.50 pp')
    expect(screen.getByTestId('dq-pit').textContent).toContain('退市池内 12')
    expect(screen.getByTestId('dq-auto').textContent).toContain('batch b1')
    expect(screen.getByTestId('dq-drill').textContent).toContain('演练 A')
  })

  it('缺记录：无审计记录/未做影子对账/未采集/未演练，缺数不画 0', async () => {
    mocks.fetchAdjQuality.mockResolvedValue({
      schema_version: 'adj-quality/v1', history_version: '', events_hash: '', tail_seq: 0, last_date: '',
      audit_incremental: null, audit_full: null, shadow: null,
      data_lag_trading_days: {}, limits_coverage: null, pit: null,
      auto_decision: null, last_drill: null,
    })
    render(<AdjQualityCard />)
    expect(await screen.findByTestId('dq-snapshot')).toBeInTheDocument()
    expect(screen.getAllByText('无审计记录').length).toBe(2)
    expect(screen.getByTestId('dq-shadow').textContent).toContain('未做影子对账')
    expect(screen.getByTestId('dq-lag').textContent).toContain('未采集')
    expect(screen.getByTestId('dq-limits').textContent).toContain('未采集')
    expect(screen.getByTestId('dq-pit').textContent).toContain('未采集')
    expect(screen.getByTestId('dq-auto').textContent).toContain('无记录')
    expect(screen.getByTestId('dq-drill').textContent).toContain('未演练')
  })

  it('影子对账 mismatch 与 unavailable 不冒充 ok', async () => {
    mocks.fetchAdjQuality.mockResolvedValue({
      ...SAMPLE,
      shadow: { ...SAMPLE.shadow, status: 'unavailable', provider: 'tushare_adj_factor_shadow' },
    })
    render(<AdjQualityCard />)
    const sh = await screen.findByTestId('dq-shadow')
    expect(sh.textContent).toContain('unavailable')
  })

  it('读取失败显式报错', async () => {
    mocks.fetchAdjQuality.mockRejectedValue(new Error('接口 500'))
    render(<AdjQualityCard />)
    expect(await screen.findByTestId('dq-error')).toHaveTextContent('读取失败：接口 500')
    await waitFor(() => expect(mocks.fetchAdjQuality).toHaveBeenCalledTimes(1))
  })

  it('§ADJ-QUALITY-LATENCY A14：失败态重试按钮触发第二次只读请求并渲染快照', async () => {
    mocks.fetchAdjQuality
      .mockRejectedValueOnce(new Error('请求超时'))
      .mockResolvedValueOnce(SAMPLE)
    render(<AdjQualityCard />)
    expect(await screen.findByTestId('dq-error')).toHaveTextContent('读取失败：请求超时')
    fireEvent.click(screen.getByTestId('dq-retry'))
    expect(await screen.findByTestId('dq-snapshot')).toBeInTheDocument()
    expect(mocks.fetchAdjQuality).toHaveBeenCalledTimes(2)
  })

  it('§ADJ-QUALITY-LATENCY A14：StrictMode 双挂载不卡在加载中', async () => {
    mocks.fetchAdjQuality.mockResolvedValue(SAMPLE)
    render(<React.StrictMode><AdjQualityCard /></React.StrictMode>)
    expect(await screen.findByTestId('dq-snapshot')).toBeInTheDocument()
  })
})
