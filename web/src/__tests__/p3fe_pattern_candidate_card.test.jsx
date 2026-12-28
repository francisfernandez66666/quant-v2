// ── §PATTERN-CAND-CARD（2026-12-22）形态候选卡展示与「回测超额」口径负锁 ──
//
// 核心裁决：「回测超额」只允许承载真实回测（B4 或战法回放）产生的超额；发现期的前瞻超额
// 另起名字「发现期前瞻超额」展示，绝不借 avg_excess 冒充回测超额。
// 用现场 #205/#208 的只读字段做 fixture，直接调 renderCandidate(c, deps)，
// 覆盖 §4.1 断言 1–8（含存量误填行 avg_excess!=0 仍必须显示「未测」的反证）。
//
// English: §PATTERN-CAND-CARD — pattern candidate card evidence chain and the hard boundary
// that discovery-period forward excess must never be rendered as "backtest excess".
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup, within } from '@testing-library/react'
import { renderCandidate } from '../pages/ResearchPanels.jsx'
import { parseReason, realBacktestExcess, patternEvidence, candidateEvidence } from '../pages/Research.jsx'
import { signColor, fmtExcess } from '../pages/ResearchHelpers.jsx'

afterEach(() => cleanup())

// ── 轻量 UI 桩：只保留测试需要的结构与文案，不引入 TDesign 的样式与副作用 ──
const Card = ({ title, children }) => <div data-testid="card"><div>{title}</div>{children}</div>
const Tag = ({ children }) => <span>{children}</span>
const Button = ({ children, onClick, loading, disabled }) => (
  <button type="button" onClick={onClick} disabled={!!(loading || disabled)}>{children}</button>
)

// 与 Research.jsx 一致的纯函数出口（测试直接喂真实现，不复制判据）
const FACTOR_NAMES = { Drawdown20: '20日回撤', VolShrink: '缩量', BullAlign: '多头排列' }
function condLabel(x) {
  return (FACTOR_NAMES[x.factor] || x.factor) + ' ∈ [' + x.min + ', ' + x.max + ')'
}
function fmt(v) {
  return v === null || v === undefined || isNaN(v) ? '-' : Number(v).toFixed(4)
}
function paramsLines(c) {
  let o = {}
  try { o = JSON.parse(c.params || '{}') } catch (_) {}
  return Object.entries(o).map(([k, v]) => ({ k, v: String(v) }))
}
function btTested(c) {
  if (typeof c.backtest_done === 'boolean') return c.backtest_done
  return c.avg_excess !== 0
}

// 组装 renderCandidate 的依赖集合（真实现 + 无副作用桩）
function deps(overrides = {}) {
  return {
    Button, Card, Tag,
    backtestLoading: {}, backtestManifest: {}, backtestProgress: {}, backtestResult: {},
    btPct: () => '0%', btTested, canApprove: true,
    condLabel, depthSummary: () => ({}),
    doApprove: () => {}, doBacktest: () => {}, doGrayscale: () => {}, doReject: () => {},
    factorRule: () => [], fmt, fmtExcess, fmtPct: fmt,
    guardMeta: () => ({ theme: 'default', label: 'standard' }),
    kindLabel: (k) => (k === 'pattern' ? '形态战法' : '因子战法'),
    latestExcess: () => null, paramsLines, parseReason, patternEvidence,
    plainLines: () => [], realBacktestExcess, signColor,
    statusLabel: (s) => s, verdict: () => ({ ok: true, text: '' }), weightList: () => [],
    ...overrides,
  }
}

// 现场 #205 只读字段：回调缩量多头三算子 AND，metric=发现期超额，avg_excess=订正后 0
const CAND205 = {
  id: 205, kind: 'pattern', status: 'proposed', guard: 'standard',
  factors: JSON.stringify([
    { factor: 'Drawdown20', min: 0.15, max: 0.30 },
    { factor: 'VolShrink', min: 0, max: 0.60 },
    { factor: 'BullAlign', min: 1, max: 1 },
  ]),
  weights: '{}', metric: 0.039236, avg_excess: 0, ic_mean: 0, ir: 0, horizon: 5,
  reason: '触发=62 超额=0.0392 命中率=0.50 样本外超额=0.1693',
  fidelity: '近似输入：日K回放',
  params: JSON.stringify({ start: '20230801', end: '20261222', h: 5, min_trigger: 20, min_excess: 0.01, split: 0.7 }),
  created_at: '2026-12-22 20:09:31',
}

// 按标签文字定位所在行（「回测超额」与「发现期前瞻超额」是两个不同标签）
function rowOf(label) {
  const el = screen.getByText(label)
  return el.parentElement
}

describe('§PATTERN-CAND-CARD 形态候选卡与口径分家', () => {
  it('断言 1/2/3：IR/IC 不适用、三条条件标签、发现期证据与两个独立标签', () => {
    render(renderCandidate(CAND205, deps()))
    const text = document.body.textContent
    expect(text).not.toContain('0.0000')
    expect(text).toContain('不适用')
    // 条件标签落在「这条战法在做什么」区块
    const section = screen.getByText('这条战法在做什么').parentElement
    expect(within(section).getByText('20日回撤 ∈ [0.15, 0.3)')).toBeTruthy()
    expect(within(section).getByText('缩量 ∈ [0, 0.6)')).toBeTruthy()
    expect(within(section).getByText('多头排列 ∈ [1, 1)')).toBeTruthy()
    // 触发 62 / 发现期前瞻超额 +3.92% / 样本外超额 +16.93% / 命中率 50%（toFixed(0)）
    expect(text).toContain('触发次数：62')
    expect(rowOf('发现期前瞻超额').textContent).toContain('+3.92%')
    expect(text).toContain('+16.93%')
    expect(text).toContain('50%')
    expect(screen.getByText('发现期前瞻超额')).not.toBe(screen.getByText('回测超额'))
    // 后段行情偏重提示（sampleOut 0.1693 > excess 0.0392 * 2）
    expect(text).toContain('超额主要来自后段行情')
  })

  it('断言 4：+3.92% 不出现在「回测超额」栏；存量误填 avg_excess 也不被骗', () => {
    render(renderCandidate(CAND205, deps()))
    expect(rowOf('回测超额').textContent).toContain('未测')
    expect(rowOf('回测超额').textContent).not.toContain('+3.92%')
    cleanup()
    // 模拟云端存量误填行：avg_excess=0.0392 但 backtest_done 缺失 → 仍必须「未测」
    render(renderCandidate({ ...CAND205, avg_excess: 0.0392 }, deps()))
    expect(rowOf('回测超额').textContent).toContain('未测')
    expect(rowOf('回测超额').textContent).not.toContain('+3.92%')
    expect(realBacktestExcess({ ...CAND205, avg_excess: 0.0392 })).toBeNull()
  })

  it('断言 5：输入保真水印与参数快照可见', () => {
    render(renderCandidate(CAND205, deps()))
    expect(document.body.textContent).toContain('近似输入：日K回放')
    expect(document.body.textContent).toContain('20230801')
  })

  it('断言 6：回放只出报告时「回测超额」仍「未测」，报告与回测按钮可点', () => {
    const cand = {
      ...CAND205, backtest_done: true, backtest_result_num: 0,
      backtest_result_text: '胜率 55.2%',
    }
    render(renderCandidate(cand, deps()))
    expect(rowOf('回测超额').textContent).toContain('未测')
    expect(document.body.textContent).toContain('胜率 55.2%')
    const btn = screen.getByRole('button', { name: '全量回测' })
    expect(btn.disabled).toBe(false)
    expect(realBacktestExcess(cand)).toBeNull()
  })

  it('断言 7：回放产出真超额数值时「回测超额」显示真实百分比', () => {
    const cand = { ...CAND205, backtest_done: true, backtest_result_num: 0.0211 }
    render(renderCandidate(cand, deps()))
    expect(rowOf('回测超额').textContent).toContain('+2.11%')
    expect(realBacktestExcess(cand)).toBe(0.0211)
  })

  it('断言 8：负锁——形态分支不内联百分比格式化，缺证据返回 null 而非 0', () => {
    const src = renderCandidate.toString()
    expect(src).not.toContain('avg_excess * 100')
    expect(src).not.toContain('* 100).toFixed(2)')
    expect(realBacktestExcess(CAND205)).toBeNull()
    expect(realBacktestExcess({ ...CAND205, avg_excess: 0.0392 })).toBeNull()
    expect(parseReason(CAND205, '发现超额')).toBe(0.0392)
    expect(parseReason(CAND205, '样本外超额')).toBe(0.1693)
    expect(patternEvidence(CAND205).conds.length).toBe(3)
  })

  it('§NONFACTOR-CORE-METRIC 证据包：主指标/详情显示真实 t/DSR/净期望，不把 t_oos 当回测超额，不再显示未测', () => {
    const evidence = {
      t_oos: 3.62, dsr_oos: 0.971, n_oos: 80,
      expectancy_oos_pct: 1.234, expectancy_2x_cost_pct: 0.456, wfe: 0.78,
      tested_combos: 12, oos_start: '2025-01-02', oos_end: '2026-12-01',
    }
    const cand = { ...CAND205, backtest_done: true, backtest_result_num: 3.62, backtest_result_kind: 'evidence', evidence }
    expect(candidateEvidence(cand)).toBeTruthy()
    expect(candidateEvidence({ ...CAND205, backtest_result_text: '胜率 55%' })).toBeNull()
    // 证据包 ResultNum=t_oos 绝不是「回测超额」
    expect(realBacktestExcess(cand)).toBeNull()
    render(renderCandidate(cand, deps()))
    const text = document.body.textContent
    expect(screen.getByTestId('nonfactor-primary-value').textContent).toContain('t=3.62')
    expect(screen.getByTestId('nonfactor-primary-metric').textContent).toContain('DSR_oos 0.97')
    expect(screen.getByTestId('nonfactor-primary-metric').textContent).toContain('N_oos 80')
    expect(text).toContain('样本外净期望')
    expect(text).toContain('+1.23%')
    expect(text).toContain('+0.46%')
    expect(text).not.toContain('回测超额')
    expect(text).not.toContain('"t_oos":3.62')
  })
})
