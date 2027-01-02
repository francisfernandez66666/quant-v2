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

// §516 §QUEUE-REASON-UI：调度任务类型中文标签（未知原样返回，不伪造）。
export function taskTypeLabel(type) {
  const m = {
    dataload: '数据装载', minute_sync: '分钟K同步', sector_rebuild: '板块重建', sector_quadrant: '板块象限',
    discover_factors: '因子发现', discover_patterns: '形态发现',
    backtest_candidate: '回测', backtest_strategy: '回测', backtest_nightly: '回测',
    paper_research: '纸面研究', lifecycle: '生命周期', list: '清单',
  }
  return m[type] || type
}

const LEGACY_QUEUE_HINT = '已加入队列，将在非交易时段自动执行（交易日盘后起 / 非交易日全天；绝不进入盘中）'

// queueHintText：排队原因文案唯一出口（纯函数，测试直接断言）。
// stale||!sched → 旧静态文案；busy 且非回测 → 点名占槽非回测任务 + reason；否则仅 reason。
export function queueHintText(job, sched, stale, busy) {
  if (!sched || stale) return LEGACY_QUEUE_HINT
  const reason = String(sched.reason || '').trim()
  if (busy && !busy.is_backtest) {
    const head = `排队中：槽位被非回测任务 #${busy.id}(${taskTypeLabel(busy.type || '')}) 占用`
    return reason ? `${head}；${reason}` : head
  }
  return reason ? `排队中：${reason}` : LEGACY_QUEUE_HINT
}
