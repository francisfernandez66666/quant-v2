// §BACKTEST-JOB-T-OOS-LABEL（2026-12-28）：回测任务表结果标签单测。
// 锁定非因子证据包只显示 t 统计量（绝不把 t_oos 经 fmtExcess 乘 100 当收益率），
// 真 B4 超额保留原路径，串候选 fail-closed，并静态守住 Research.jsx 行数不增长。
// English: backtest job result label tests — evidence t_oos must never render as excess percent.
import { describe, it, expect, afterEach } from 'vitest'
import { render, cleanup } from '@testing-library/react'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { formatBacktestJobResult, fmtExcess, signColor } from '../pages/ResearchHelpers.jsx'

afterEach(() => cleanup())

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const researchPath = path.resolve(__dirname, '../pages/Research.jsx')

// 渲染结果单元格并返回容器，供逐个用例断言文本内容。
function dump(row) {
  const { container } = render(formatBacktestJobResult(row, signColor, fmtExcess))
  const text = container.textContent
  cleanup()
  return text
}

describe('§BACKTEST-JOB-T-OOS-LABEL 回测任务结果分家', () => {
  it('W1 #208 现场：t=0.8375 不显示 +83.75% / +0.00%', () => {
    const text = dump({ status: 'done', kind: 'candidate', avg_excess: 0, result_num_kind: 't_oos', t_oos: 0.8375011764954872 })
    expect(text).toContain('t=0.8375')
    expect(text).not.toContain('+83.75%')
    expect(text).not.toContain('+0.00%')
  })

  it('W2 t_oos=0 存量：显示 t=0.0000 而非 +0.00%', () => {
    const text = dump({ avg_excess: 0, result_num_kind: 't_oos', t_oos: 0 })
    expect(text).toContain('t=0.0000')
    expect(text).not.toContain('+0.00%')
  })

  it('W3 前端兜底旧行（无 result_num_kind）：result_text 证据包仍只显示 t', () => {
    const text = dump({ avg_excess: 3.62, result_text: '{"t_oos":3.62,"dsr_oos":0.97}' })
    expect(text).toContain('t=3.6200')
    expect(text).not.toContain('+362.00%')
  })

  it('W4 factor 真实超额继续走 fmtExcess', () => {
    const text = dump({ avg_excess: 0.0312, result_text: '平均超额=0.0312' })
    expect(text).toBe('+3.12%')
  })

  it('W5 串候选 evidence_mismatch 显示 - 且不调用 fmtExcess', () => {
    const text = dump({ result_num_kind: 'evidence_mismatch', avg_excess: 0 })
    expect(text).toBe('-')
  })

  it('W6 静态负锁：任务表接 helper、轮询分家、行数不超基线', () => {
    const src = fs.readFileSync(researchPath, 'utf8')
    const cols = src.split('const btColumns = useMemo(() => [')[1].split('], [backtestJobs, canApprove])')[0]
    expect(cols).toContain('formatBacktestJobResult(row, signColor, fmtExcess)')
    expect(cols).not.toContain('fmtExcess(row.avg_excess)')
    expect(src).toContain('j.result_num_kind')
    const lineCount = src.replace(/\n$/, '').split('\n').length
    const basePath = path.resolve(__dirname, '../../../scripts/code_size_baseline.txt')
    const line = fs.readFileSync(basePath, 'utf8').split('\n').find((l) => l.startsWith('web/src/pages/Research.jsx '))
    const base = Number(line.trim().split(/\s+/).pop())
    expect(base).toBe(2110)
    expect(lineCount).toBeLessThanOrEqual(base)
  })
})
