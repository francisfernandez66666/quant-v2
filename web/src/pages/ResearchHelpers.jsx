// ── 自动研究页面辅助函数（自 Research.jsx 拆出；纯函数/导出组件，行为不变） ──
import React from 'react'
import { Tag } from 'tdesign-react'

// §ADJ-BASIS-2（2026-09-23）当前复权口径基线版本，与 Go 侧 internal/research/windowed.go 的
// AdjBaselineVersion 同源——**改复权取数口径时两边一起 bump**（后端条目带着旧戳就会被判 stale）。
const CURRENT_ADJ_BASELINE = 'hfq-forward-fill-1'

// 失效判定：以后端载入侧算出的 stale_adj_basis 为准；老后端/缺字段时退到"戳不等于当前基线"。
// §ADJ-BASIS-2P（2026-09-23）形态战法同样参与——其条件（AtrRatio14/Brk60 一类）取的就是
// CloseHfq 派生面板，口径一换历史依据一样作废，只标因子战法会留下半边盲区。
// English: trust the server-computed verdict; fall back to a stamp mismatch when the field is
// absent. Patterns are covered too — their conditions read the same Hfq-derived panels.
export function isAdjBasisStale(s) {
  if (!s) return false
  if (typeof s.stale_adj_basis === 'boolean') return s.stale_adj_basis
  return s.adj_basis !== CURRENT_ADJ_BASELINE
}

// §ADJ-BASIS-2 基线口径失效标记：该战法的 weights/buy_threshold 是在 §ADJ 修正前的
// 复权口径（HfqBars 未做前向填充 ≈ 不复权价）面板上拟合的，历史依据已失效。
// 后端字段：GET /api/research/library 每条带 adj_basis（落盘时的口径版本）+ stale_adj_basis（载入侧判定）。
// 导出供单测直接渲染（整页挂载 Research 需要 mock 十余个端点，与本断言无关）。
// English: badge for strategies whose fitted parameters were derived on the pre-fix price basis.
export function AdjBasisStaleTag({ strategy }) {
  if (!isAdjBasisStale(strategy)) return null
  return (
    <Tag theme="danger" title="参数是在修正前的复权口径上拟合的：这条战法的历史依据已失效，需重跑寻优+审批（缺省仅标记告警，不停投）">
      基线口径已失效
    </Tag>
  )
}

// §SIZING-EVO 灰度判定 → 标签文案/主题（导出供单测直接断言，免挂整页）。
// pending 必须显式说"观测中"：观察期未满/前向收益未回填都不是"没通过"，混成一种会误导审批。
// English: grayscale verdict → label/theme; "pending" is its own state, never folded into "rejected".
export function evoVerdictBadge(v) {
  const k = (v && v.verdict) || 'pending'
  if (k === 'promote') return { label: '达标待晋升', theme: 'success' }
  if (k === 'reject') return { label: '回拒', theme: 'danger' }
  return { label: '观测中', theme: 'warning' }
}

// §SIZING-EVO 运行报告 → 一行摘要（前端与运维日志同口径）。
// English: one-line summary for a persisted run report (same wording as the CLI log).
export function evoRunSummary(kind, rep) {
  const r = rep || {}
  if (kind === 'weekly') {
    if (r.entered) return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标，最优 ' + r.entered + ' 进灰度'
    if (r.skipped) return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标 · ' + r.skipped
    return '评估 ' + (r.evaluated || 0) + ' 候选 / ' + (r.passed || 0) + ' 达标'
  }
  return '晋升 ' + ((r.promoted || []).length) + ' / 待人工 ' + ((r.awaiting_human || []).length) +
    ' / 回拒 ' + ((r.rejected || []).length) + ' / 观测中 ' + ((r.pending || []).length) +
    (r.demoted ? ' · 已降级 ' + (r.demoted.rule_id || '') : '')
}

// 把开放持仓数（后端 open_positions）归一成正整数：缺字段/老后端按 0 计。
function heldPositionsOf(s) {
  const n = Number(s && s.open_positions)
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : 0
}

// §EXIT-RETAIN（2026-09-23）停用确认文案。**出场参数覆盖跟着持仓走，不跟着启停开关走**：
// 后端 internal/combat_agent/rule_exit_overrides.go 只要还有开放持仓是在这条战法下开的，
// 它的移动止盈/最长持有就继续对这些持仓生效，停用只切断新的买入信号。
// 有持仓时文案必须把两件事说明白：①停用只停新买入；②已有持仓仍按本战法的出场参数离场、
// 不会掉回全局默认（8%/15 天）。open_positions 由 GET /api/research/library 逐条下发
// （命中本条 ID 或显示名的开放持仓数，实盘全账户 + 全部模拟盘账户）。
// 导出供单测直接断言（整页挂载 Research 需 mock 十余个端点，与本断言无关）。
// English: exit-parameter overrides follow the position, not the enable flag — the confirmation
// must state that disabling cuts new buys only while held positions keep this rule's exit params.
export function libraryDisableConfirmBody(s) {
  const held = heldPositionsOf(s)
  const name = (s && s.name) || ''
  if (held > 0) {
    return '确定停用战法 ' + name + ' ？停用只切断新的买入信号；该战法名下仍有 ' + held
      + ' 笔开放持仓，这些持仓会继续按本战法的出场参数（移动止盈/最长持有）离场，不会改按全局默认。'
      + '若要立即撤销该出场覆盖，只能平掉这些持仓或删除本战法。'
  }
  return '确定停用战法 ' + name + ' ？停用后不再产生新的买入信号（当前没有开放持仓挂在该战法下）。'
}

// §EXIT-RETAIN 持仓挂靠在标记：>0 时展示，让"停用了但出场覆盖仍在生效"这件事在卡片上可见。
// 沿用本文件既有 Tag 写法（同 AdjBasisStaleTag），不做额外样式。
export function LibraryHeldTag({ strategy }) {
  const held = heldPositionsOf(strategy)
  if (held <= 0) return null
  return (
    <Tag theme="warning" title="有开放持仓按本战法的出场参数（移动止盈/最长持有）离场；即使停用，这些持仓的出场覆盖依然生效">
      持仓 {held}
    </Tag>
  )
}

// 将小数格式化为带百分号的字符串（如 12.34%）
function fmtPctGlobal(v) {
  if (v === null || v === undefined || isNaN(v)) return '-'
  return Number(v).toFixed(2) + '%'
}

// §P3-FE（20261006 修复批）着色函数唯一化：本页原先并存两个正负着色入口——
// signColor（旧 :210 起，正→--app-up 红）与 signClass（旧 :205 起，返回 pos/neg 类名再由调用点
// 自己翻译成颜色）。两个出口对同一事实各翻一次，翻错一次就没人发现：任务表（旧 :1181）与候选卡
// （旧 :1405）正是把 signClass 的 'pos' 手动配成了 --app-down（绿），于是「跑赢基准」显示成跌色、
// 「跑输」显示成涨色，同页旧 :1348 的 signColor 却是正确的「正→红」，一屏之内两套语义自相矛盾。
// 现删掉 signClass，全页正负数值只准走本函数一个出口（门禁 §113 P3 负锁：同页出现第二个
// 着色函数即红）。语义真值来自 styles.css:114-115：--app-up=#e34d59（A股涨红）、
// --app-down=#00a870（A股跌绿）。
// 提到模块作用域并 export 是给单测直接喂数值做等值断言用（整页挂载要 mock 十余端点，与本条断言无关，
// 与本页 isAdjBasisStale/AdjBasisStaleTag 的同款做法一致）；组件内不另留一份，仍只有一个定义。
// English: §P3-FE — the single sign→color outlet for the whole page; hoisted to module scope and
// exported so unit tests can assert the mapping equal to the CSS token names without mounting the page.
export function signColor(v) {
// 根据正负返回红/绿颜色（红涨绿跌），全页唯一正负着色出口
  if (v === null || v === undefined || isNaN(v)) return 'var(--app-faint)'
  return Number(v) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

// §P3-FE 回测超额唯一格式化出口（对应断言 P6/P7）：后端 avg_excess 是「净收益 − 基准」的**小数比率**
// （internal/backtest/chain.go:452-458 由 CloseHfq/Open 比差得出，0.0523 即 5.23%），旧实现两处
// 各写各的：完成 toast（旧 :1033）自己乘 100 取两位加百分号，任务表（旧 :1181）、候选卡（旧 :1348/:1405）
// 与战法库（旧 :1326）却直接 fmt(v) 把 0.0523 当裸数字显示——同一候选「弹窗说 5.23%、表里说 0.0523」，
// 用户无法判断单位。现全页 avg_excess 只走本函数（门禁 §113 P6 等值锁：toast 与表格串完全相等）。
// English: §P3-FE — one formatter for the ratio-valued backtest excess, shared by the toast and the
// tables so the same candidate can no longer read "5.23%" in one place and "0.0523" in another.
export function fmtExcess(v) {
// 将回测超额（小数比率）统一渲染为带符号百分比（两位小数），空值/非数回退占位符
  if (v === null || v === undefined || isNaN(v)) return '-'
  const n = Number(v)
  // 常量 n：局部定义
  return (n >= 0 ? '+' : '') + (n * 100).toFixed(2) + '%'
}
