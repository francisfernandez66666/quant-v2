// ── §ADVICE-TACTICS（2026-11-05）实盘建议行的两条 owner 裁决在前端的表现锁 ──
//
// 被测缺陷（owner 原话的两条）：
//   ① 「持仓/交易的建议根本不管我在量化交易页切了哪些战法」——战法开关此前只在执行侧生效，
//      建议链一次都没问过它（Go 侧的过滤与 filtered_by_switch 读数在 internal/trading 那批锁里）；
//   ② 「建议行没有股数，屏上没有任何一个数是从我的持仓算出来的」——
//      旧 applyAdviceMap 只留 {action,label,ref_price,reason,level} 五个字段，
//      后端算好的定权结果在到达浏览器的那一刻又被前端丢了一次。
//
// 本文件三把尺子（页面级 + 文案级）：
//   F1 建议列带出「建议 300 股 ≈3,150 元（受限：target）」——数、金额、受限项三件都在；
//   F2 后端没带 suggest_qty 时**必须**显示「未计算」，屏上不许出现一个像测量值的 0；
//   F3 被战法开关滤掉的条数上屏（「另有 N 条因战法未启用被过滤」），
//      载荷没带这个键时整行不渲染（未知 ≠ 0）。
//   外加 utils/adviceFormat.js 的纯函数用例（文案单点，页面与用例判的是同一句）。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, cleanup, within } from '@testing-library/react'

const { state } = vi.hoisted(() => ({
  state: {
    // 实盘持仓夹具（建议列按 ts_code 挂到这一行上）
    positions: [{ ts_code: '600000.SH', name: '浦发银行', qty: 100, cost_price: 10, highest_price: 11 }],
    advice: { advices: [], filtered_by_switch: undefined },
  },
}))

// api 层替身：只把本页会拨的那几个函数换成受控夹具，其余走 importActual。
vi.mock('../api/index.js', async () => {
  const actual = await vi.importActual('../api/index.js')
  return {
    ...actual,
    isAdmin: vi.fn(() => true),
    fetchStatus: vi.fn(async () => ({ session: 'test' })),
    setLastSession: vi.fn(),
    fetchHoldings: vi.fn(async () => ({
      holdings: [], available_balance: 100, total_realized_pnl: 0, total_unrealized_pnl: 0,
      pnl_offset: 0, total_pnl: 0,
    })),
    resetPaperPnlOffset: vi.fn(async () => ({ status: 'ok', pnl_offset: 0 })),
    updateHoldingsBalance: vi.fn(async () => ({ status: 'ok' })),
    updateHoldings: vi.fn(async () => ({ status: 'ok' })),
    fetchQMTState: vi.fn(async () => ({ enabled: true, tripped: false })),
    fetchRealPositions: vi.fn(async () => ({ positions: state.positions })),
    fetchQMTTrades: vi.fn(async () => null),
    // §F-6 挂载 REST 回填就是本页建议的唯一来源（SSE 在测试里没有连接）
    fetchRealAdvice: vi.fn(async () => state.advice),
  }
})

import Positions from '../pages/Positions.jsx'
import { adviceSuggestText, adviceSuggestQtyText, adviceFilteredText } from '../utils/adviceFormat.js'

// openRealBook 等实盘面板渲染：纸面 tab 隐藏后默认落在实盘（见 §HIDE-PAPER-TAB）。
async function openRealBook() {
  // 空态文案「暂无实盘持仓」与导航标签同文，findByText(/实盘持仓/) 会命中多个节点；
  // 这里改等实盘面板内的锚点，语义仍是"这一页已进入实盘态"。
  await screen.findByText('持仓数据截至', { exact: false })
  await screen.findByText('600000.SH')
}

describe('§ADVICE-TACTICS 文案单点 adviceFormat', () => {
  it('F1 有定权读数：股数/金额/受限项三件都在同一句里', () => {
    const t = adviceSuggestText({
      action: '加仓', suggest_qty: 300, suggest_amount: 3150, capped_by: 'target',
    })
    expect(t).toBe('建议 300 股 ≈3,150 元（受限：target）')
  })

  it('F1b 金额缺席时只报股数（两个读数各自缺席，不互相冒充）', () => {
    expect(adviceSuggestText({ action: '加仓', suggest_qty: 200 })).toBe('建议 200 股')
  })

  it('F2 缺席不是 0：没有 suggest_qty ⇒「未计算」，被帽挡住时把帽名一并点名', () => {
    expect(adviceSuggestText({ action: '加仓' })).toBe('未计算')
    expect(adviceSuggestText({ action: '加仓', suggest_qty: 0, capped_by: 'per_trade' })).toBe('未计算（受限：per_trade）')
    // suggest_qty:0 与"字段不存在"必须走同一支（后端 omitempty 让 0 根本不出现）
    expect(adviceSuggestText({ action: '加仓', suggest_qty: 0 })).toBe('未计算')
  })

  // §ADVICE-COMPLETE（2026-12-04）改判：卖出方向**要**有建议量，但基座是持仓、
  // 不是 signal_decisions（后端 attachSuggestedSellSizing 算好，前端只显示）。
  // 逐字断言这四句——文案是本节点唯一可见的产出，"非空就算过"等于没锁。
  it('F2b 卖出方向的建议量文案（基座=持仓；逐字四句）', () => {
    expect(adviceSuggestText({ action: '止盈', suggest_qty: 300 })).toBe('建议卖 300 股')
    expect(adviceSuggestText({ action: '减仓', suggest_qty: 500 })).toBe('建议卖 500 股')
    expect(adviceSuggestText({ action: '止损', suggest_qty: 1200 })).toBe('建议卖 1200 股')
    expect(adviceSuggestText({ action: '清仓', suggest_qty: 800 })).toBe('建议卖 800 股')
    // 卖出不拼金额（SuggestAmount 是买入定权算出来的数，卖出侧没有同源金额）。
    expect(adviceSuggestText({ action: '减仓', suggest_qty: 300, suggest_amount: 3000 })).toBe('建议卖 300 股')
    // 缺量（老后端/零股行）⇒「未计算」，不许拼「建议卖 0 股」。
    expect(adviceSuggestText({ action: '减仓' })).toBe('未计算')
    expect(adviceSuggestText({ action: '减仓', suggest_qty: 0 })).toBe('未计算')
    // 没有"做多少"这一格的三个动作仍然不渲染。
    expect(adviceSuggestText({ action: '持有' })).toBeNull()
    expect(adviceSuggestText({ action: '格局' })).toBeNull()
    expect(adviceSuggestText({ action: '撤单' })).toBeNull()
    expect(adviceSuggestText(null)).toBeNull()
  })

  it('F2c 详情弹层那一格走同一套判据（行内与弹层不许各算一次）', () => {
    expect(adviceSuggestQtyText({ action: '加仓', suggest_qty: 200 })).toBe('200 股')
    expect(adviceSuggestQtyText({ action: '减仓', suggest_qty: 300 })).toBe('300 股')
    expect(adviceSuggestQtyText({ action: '减仓' })).toBe('未计算')
    expect(adviceSuggestQtyText({ action: '持有', suggest_qty: 100 })).toBe('')
  })

  it('F3 过滤条数：>0 才有一句，0 与"没带这个键"都不画数字', () => {
    expect(adviceFilteredText(3)).toBe('另有 3 条因战法未启用被过滤')
    expect(adviceFilteredText(0)).toBeNull()
    expect(adviceFilteredText(undefined)).toBeNull()
    expect(adviceFilteredText(null)).toBeNull()
  })
})

describe('§ADVICE-TACTICS Positions 页建议列与过滤条数', () => {
  beforeEach(() => {
    cleanup()
    document.querySelectorAll('.t-message').forEach((n) => n.remove())
    localStorage.clear()
    state.positions = [{ ts_code: '600000.SH', name: '浦发银行', qty: 100, cost_price: 10, highest_price: 11 }]
    state.advice = { advices: [], filtered_by_switch: undefined }
  })

  afterEach(() => {
    cleanup()
  })

  it('F1 页面上建议格带出「建议 300 股 ≈3,150 元（受限：target）」', async () => {
    state.advice = {
      advices: [{
        code: '600000', ts_code: '600000.SH', action: '加仓', label: '加仓', level: '高',
        reason: '信号活跃且回撤可控', ref_price: 10.5,
        suggest_qty: 300, suggest_amount: 3150, capped_by: 'target', sizing_at: '2026-11-05T10:31:00+08:00',
      }],
      filtered_by_switch: 0,
    }
    render(<Positions />)
    await openRealBook()
    const cell = await screen.findByTestId('advice-suggest')
    expect(cell.textContent).toBe('建议 300 股 ≈3,150 元（受限：target）')
    // 0 条被过滤 ⇒ 那一行不出现（不是"另有 0 条"）
    expect(screen.queryByTestId('advice-filtered')).not.toBeInTheDocument()
  })

  it('F2 后端没带 suggest_qty ⇒ 页面显示「未计算」，且整页不出现"0 股"这种冒充值', async () => {
    state.advice = {
      advices: [{
        code: '600000', ts_code: '600000.SH', action: '加仓', label: '加仓', level: '高',
        reason: '信号活跃且回撤可控', ref_price: 10.5,
      }],
      filtered_by_switch: 0,
    }
    render(<Positions />)
    await openRealBook()
    const cell = await screen.findByTestId('advice-suggest')
    expect(cell.textContent).toBe('未计算')
    expect(cell.textContent).not.toMatch(/0\s*股/)
  })

  it('F3 载荷带 filtered_by_switch ⇒ 条数上屏；不带这个键 ⇒ 整行不渲染（未知 ≠ 0）', async () => {
    state.advice = {
      advices: [{ code: '600000', ts_code: '600000.SH', action: '加仓', label: '加仓', reason: 'r', level: '高' }],
      filtered_by_switch: 2,
    }
    render(<Positions />)
    await openRealBook()
    const line = await screen.findByTestId('advice-filtered')
    expect(line.textContent).toBe('另有 2 条因战法未启用被过滤')
    // 换一份"根本没带这个键"的载荷（旧一轮广播的形状）：重新挂载后那一行必须消失，
    // 而不是留住上一次的 2、也不是折成「另有 0 条」。
    cleanup()
    state.advice = { advices: state.advice.advices }
    render(<Positions />)
    await openRealBook()
    await waitFor(() => expect(screen.queryByTestId('advice-filtered')).not.toBeInTheDocument())
  })
})

// ── §SIGNAL-ATTRIBUTION（2026-12-03）四问落屏 ─────────────────────────────────
//
// 被测缺陷：`applyAdviceMap` 的白名单只留了旧的五列 + 定权四列 + 交易卡四列，
// 新加的战法/腿/信号价三组字段全被丢掉 ⇒ 后端算好了「龙头·减仓｜信号价 10.56（按触发线推导）」，
// 屏上仍是「—｜信号价 —」（本批 UAT 实测就是这一句）。
// 两把尺子：
//   A1 有信号价：行内摘要与弹层四问都要读出 10.56/按触发线推导，不许显示现价；
//   A2 缺信号价（止盈依赖当日烘参阶段、做空清仓无成本线）：显示「—」，绝不画 0.00。
describe('§SIGNAL-ATTRIBUTION Positions 页四问落屏', () => {
  beforeEach(() => {
    cleanup()
    localStorage.clear()
    state.positions = [{ ts_code: '600000.SH', name: '浦发银行', qty: 1000, cost_price: 11, highest_price: 11.2 }]
    state.advice = { advices: [], filtered_by_switch: 0 }
  })

  afterEach(() => {
    cleanup()
  })

  it('A1 行内摘要与弹层都读出「龙头·减仓｜信号价 10.56（按触发线推导）」', async () => {
    state.advice.advices = [{
      code: '600000', ts_code: '600000.SH', action: '减仓', label: '减仓', level: '高',
      reason: '[统一裁决] 减仓线首触未清仓，减半仓', ref_price: 10.27,
      strategy_type: 'dragon', strategy_name: '龙头', signal_kind: 'sell_reduce',
      signal_price: 10.56, signal_price_source: 'line',
    }]
    render(<Positions />)
    await openRealBook()
    fireEvent.click(await screen.findByTestId('advice-expand'))
    const inline = await screen.findByTestId('advice-detail-inline')
    expect(inline.textContent).toContain('龙头·减仓｜信号价 10.56（按触发线推导）')
    // 现价 10.27 只许出现在"现价"列，不许被贴成信号价
    expect(inline.textContent).not.toContain('10.27')

    fireEvent.click(within(inline).getByText('详情'))
    const dialog = await screen.findByTestId('advice-detail-dialog')
    // 弹层标题读 code/name：白名单漏了这两列就是「信号详情 undefined」（UAT 实测抓到过）
    expect(document.body.textContent).toContain('信号详情 600000')
    expect(document.body.textContent).not.toContain('undefined')
    expect(dialog.textContent).toContain('什么战法：龙头')
    expect(dialog.textContent).toContain('哪条腿：减仓')
    expect(dialog.textContent).toContain('什么价做：10.56（按触发线推导）')
  })

  it('A2 缺信号价 ⇒ 行内与弹层都显示「—」，不出现 0.00', async () => {
    state.advice.advices = [{
      code: '600000', ts_code: '600000.SH', action: '止盈', label: '止盈', level: '高',
      reason: '[统一裁决] 止盈线', ref_price: 10.27,
      strategy_type: 'dragon', strategy_name: '龙头', signal_kind: 'sell_tp',
      signal_price_source: 'missing',
    }]
    render(<Positions />)
    await openRealBook()
    fireEvent.click(await screen.findByTestId('advice-expand'))
    const inline = await screen.findByTestId('advice-detail-inline')
    expect(inline.textContent).toContain('信号价 —')
    expect(inline.textContent).not.toContain('0.00')

    fireEvent.click(within(inline).getByText('详情'))
    const dialog = await screen.findByTestId('advice-detail-dialog')
    expect(dialog.textContent).toContain('什么价做：—')
    expect(dialog.textContent).not.toContain('0.00')
  })
})

describe('§SIGNAL-ATTRIBUTION 做 T 行摘要', () => {
  it('A3 只有腿、没有战法时行内不出现「—·」前缀（做 T 不属于任何战法）', async () => {
    cleanup()
    localStorage.clear()
    state.positions = [{ ts_code: '600000.SH', name: '浦发银行', qty: 1000, cost_price: 11, highest_price: 11 }]
    state.advice = {
      advices: [{
        code: '600000', ts_code: '600000.SH', action: '留', label: '留', level: '低',
        reason: '做T·反T（先卖底仓，计划回补） 状态=已收口', ref_price: 0,
        signal_kind: 't_sell', signal_price: 12.1, signal_price_source: 'decision',
        trade_kind: 'intraday_t',
      }],
      filtered_by_switch: 0,
    }
    render(<Positions />)
    await openRealBook()
    fireEvent.click(await screen.findByTestId('advice-expand'))
    const inline = await screen.findByTestId('advice-detail-inline')
    expect(inline.textContent).toContain('做T卖出腿｜信号价 12.10（T 开腿价）')
    expect(inline.textContent).not.toContain('—·')
    cleanup()
  })
})
