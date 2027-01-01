// research_backtest_queue_label.test.jsx — §ADJ-QUALITY-LATENCY A15：
// 跨日清理是 §QUEUE-DRAIN 设计内行为，不在列表里误报"失败"。
import { describe, it, expect } from 'vitest'
import { backtestStatusLabel, backtestProgressText, QUEUE_DRAIN_ERROR } from '../utils/backtestJobDisplay.js'

describe('§ADJ-QUALITY-LATENCY 回测任务展示消歧', () => {
  it('cancelled + §QUEUE-DRAIN 显示已清理(跨日)/跨日清理', () => {
    const row = { status: 'cancelled', error: '§QUEUE-DRAIN 历史夜间链过期清理（保留当日链）' }
    expect(QUEUE_DRAIN_ERROR).toBe('§QUEUE-DRAIN')
    expect(backtestStatusLabel(row)).toBe('已清理(跨日)')
    expect(backtestProgressText(row)).toBe('跨日清理')
  })

  it('其它 cancelled / error / queued 文案保持原样', () => {
    expect(backtestStatusLabel({ status: 'cancelled', error: '用户手动取消' })).toBe('cancelled')
    expect(backtestStatusLabel({ status: 'error', error: '单步超时' })).toBe('失败')
    expect(backtestProgressText({ status: 'error', error: '单步超时' })).toBe('失败')
    expect(backtestStatusLabel({ status: 'queued' })).toBe('排队中·盘后执行')
    expect(backtestProgressText({ status: 'queued' })).toBe('-')
  })
})
