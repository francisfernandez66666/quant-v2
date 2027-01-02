// research_queue_hint_20270102.test.jsx — §516 §QUEUE-REASON-UI 前端行为锁。
import { describe, it, expect } from 'vitest'
import { queueHintText, taskTypeLabel, backtestStatusLabel } from '../utils/backtestJobDisplay.js'

describe('§516 排队提示文案（queueHintText）', () => {
  it('queued 行展示 scheduler.reason 与 dataload 占槽提示', () => {
    const job = { status: 'queued' }
    const sched = { busy: true, reason: '内存不足等待释放' }
    const busy = { id: 42, type: 'dataload', is_backtest: false }
    const txt = queueHintText(job, sched, false, busy)
    expect(txt).toContain('槽位被非回测任务 #42(数据装载) 占用')
    expect(txt).toContain('内存不足等待释放')
  })

  it('scheduler_stale=true 回退静态文案', () => {
    const txt = queueHintText({ status: 'queued' }, { busy: true, reason: 'x' }, true, null)
    expect(txt).toBe('已加入队列，将在非交易时段自动执行（交易日盘后起 / 非交易日全天；绝不进入盘中）')
  })

  it('无 scheduler 字段旧响应不报错', () => {
    const txt = queueHintText({ status: 'queued' }, undefined, undefined, undefined)
    expect(typeof txt).toBe('string')
    expect(txt.length).toBeGreaterThan(0)
  })

  it('busy_task 为 null 只显示 reason', () => {
    const txt = queueHintText({ status: 'queued' }, { busy: true, reason: '等待盘后窗口' }, false, null)
    expect(txt).toBe('排队中：等待盘后窗口')
  })

  it('busy 为回测任务时不点名非回测占槽', () => {
    const busy = { id: 7, type: 'backtest_nightly', is_backtest: true }
    const txt = queueHintText({ status: 'queued' }, { busy: true, reason: '回测运行中' }, false, busy)
    expect(txt).toBe('排队中：回测运行中')
  })

  it('未知类型原样返回，不伪造标签', () => {
    expect(taskTypeLabel('weird_type')).toBe('weird_type')
    expect(taskTypeLabel('dataload')).toBe('数据装载')
  })

  it('既有 queued 状态标签不变', () => {
    expect(backtestStatusLabel({ status: 'queued' })).toBe('排队中·盘后执行')
  })
})
