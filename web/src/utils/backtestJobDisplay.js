// backtestJobDisplay.js §ADJ-QUALITY-LATENCY P1-4：
// 回测列表展示消歧——跨日清理是 §QUEUE-DRAIN 设计内行为，不是"失败"。
export const QUEUE_DRAIN_ERROR = '§QUEUE-DRAIN'

export function backtestStatusLabel(row) {
  if (row.status === 'cancelled' && String(row.error || '').includes(QUEUE_DRAIN_ERROR)) {
    return '已清理(跨日)'
  }
  const m = { running: '运行中', paused: '已暂停', done: '已完成', error: '失败', interrupted: '已中断', queued: '排队中·盘后执行', preempted: '已中断' }
  return m[row.status] || row.status
}

export function backtestProgressText(row) {
  if (row.status === 'cancelled' && String(row.error || '').includes(QUEUE_DRAIN_ERROR)) {
    return '跨日清理'
  }
  return row.error ? '失败' : '-'
}
