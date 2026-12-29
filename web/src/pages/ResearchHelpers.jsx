// ── 自动研究页面辅助函数（自 Research.jsx 拆出；纯函数/导出组件，行为不变） ──
import React from 'react'
import { Tag } from 'tdesign-react'

// §ADJ-BASIS-2（2026-09-23）当前复权口径基线版本，与 Go 侧 internal/research/windowed.go 的
// AdjBaselineVersion 同源——**改复权取数口径时两边一起 bump**（后端条目带着旧戳就会被判 stale）。
// §ADJ-DYN-BASIS（2026-12-26）：这是**静态基线**常量，只用于历史条目戳前缀兜底与基线标签；
// 完整动态 tag（含 data_version/events_hash）由后端返回（adj_basis_current），前端绝不拿它冒充当前完整 tag。
export const CURRENT_ADJ_BASELINE = 'hfq-forward-fill-2'

// 失效判定：优先信任后端载入侧按完整动态 tag 算出的 stale_adj_basis；
// 老后端/缺字段时才退到"存储条目的 adj_basis 基线前缀是否等于静态基线"。
// 只取冒号前的基线部分比较，绝不要求前端知道动态 tag 的 dv/ev 值。
// §ADJ-BASIS-2P（2026-09-23）形态战法同样参与——其条件（AtrRatio14/Brk60 一类）取的就是
// CloseHfq 派生面板，口径一换历史依据一样作废，只标因子战法会留下半边盲区。
// English: trust the server-computed verdict; fall back to a stamp baseline-prefix mismatch only
// when the field is absent. Patterns are covered too — their conditions read the same Hfq-derived panels.
export function isAdjBasisStale(s) {
  if (!s) return false
  if (typeof s.stale_adj_basis === 'boolean') return s.stale_adj_basis
  const basis = typeof s.adj_basis === 'string' ? s.adj_basis : ''
  // 空戳（旧库缺字段）一律按失效（fail-closed）；动态 tag 仅比较基线前缀
  const base = basis.split(':')[0]
  return base !== CURRENT_ADJ_BASELINE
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

// §PATTERN-CAND-CARD 口径分家（2026-12-22）：以下三个纯函数提到模块作用域并导出，
// 供 Research.jsx 组件与 ResearchPanels 渲染片段共用，也供单测直接喂数值断言，
// 不触 §113「signColor / fmtExcess 单出口」锁（未新增任何百分比格式化出口）。

// 解析候选 reason 文本中的键值；缺键一律返回 null，绝不拿 0 冒充缺测。
export function parseReason(c, key) {
  const reason = c.reason || ''
  const pats = {
    '样本内IR': /样本内IR=(-?\d+\.?\d*)/,
    '样本外IR': /样本外IR=(-?\d+\.?\d*)/,
    反推超额: /反推超额=(-?\d+\.?\d*)/,
    // §PATTERN-CAND-CARD：形态发现期 reason 的四项证据；
    // 「发现超额」用 (?:^|\s) 锚定前缀，避免误匹配「样本外超额=」或「最新回测超额=」。
    '触发次数': /触发=(\d+)/,
    '发现超额': /(?:^|\s)超额=(-?\d+\.?\d*)/,
    '命中率': /命中率=(-?\d+\.?\d*)/,
    '样本外超额': /样本外超额=(-?\d+\.?\d*)/,
  }
  // §B4-FRESH-EXCESS（2026-11-28 owner）：B4 回测每次回填都会追加一个新的
  // `最新回测超额=`，reason 是追加式文本，因此必须取**最后一次**；取第一次会永远显示
  // 首次回测的老数字（现场「战法1 固定 16.4%」就是这么来的）。
  if (key === '最新回测超额') {
    const all = reason.match(/最新回测超额=(-?\d+\.?\d*)/g) || []
    if (!all.length) return null
    return parseFloat(all[all.length - 1].split('=')[1])
  }
  const m = reason.match(pats[key])
  return m ? parseFloat(m[1]) : null
}

// §EXCESS-DISPLAY（2026-12-26）：B4 回测超额与发现期反推超额彻底分家，
// 两个独立出口 b4Excess / genExcess 定义在 Research.jsx（页面入口导出）；
// 绝不再保留「无 B4 就回退反推」的混合 latestExcess，也不把反推数当回测事实展示。
// English: B4 and discovery-period excess are separate outlets (defined in Research.jsx); no fallback.

// §NONFACTOR-CORE-METRIC（2026-12-28）：读取非因子回放证据包（对象或 JSON 字符串）。
// 只有带 t_oos / dsr_oos 的对象才算证据包；旧摘要 text / 畸形 JSON / 串候选一律返回 null，
// 绝不伪造指标。English: returns the non-factor replay evidence object or null.
export function candidateEvidence(c) {
  const item = c || {}
  let ev = item.evidence || item.auto_evidence || item.backtest_evidence || null
  if (typeof ev === 'string' && ev) {
    try { ev = JSON.parse(ev) } catch (_) { ev = null }
  }
  if (!ev || typeof ev !== 'object' || Array.isArray(ev)) return null
  const hasT = ev.t_oos !== undefined && ev.t_oos !== null
  const hasDSR = ev.dsr_oos !== undefined && ev.dsr_oos !== null
  if (!hasT && !hasDSR && item.backtest_result_kind !== 'evidence') return null
  return ev
}

// §BACKTEST-JOB-T-OOS-LABEL：回测任务表结果单元格——非因子证据包只显示 t 统计量，
// 绝不走 fmtExcess 把 t_oos 当收益率百分比渲染（#208 t=0.8375 → +83.75% 事故）。
// English: backtest job result cell — evidence tasks render t statistic, never excess percent.
export function formatBacktestJobResult(row, signColor, fmtExcess) {
  const ev = row.result_num_kind === 't_oos' || row.result_num_kind === 'evidence_mismatch'
    ? { t_oos: row.t_oos, mismatch: row.result_num_kind === 'evidence_mismatch' }
    : candidateEvidence({ evidence: row.result_text })
  if (ev) {
    const t = ev.mismatch ? null : (ev.t_oos ?? row.t_oos)
    return <span style={{ color: 'var(--app-faint)' }}>{t === null || t === undefined ? '-' : 't=' + Number(t).toFixed(4)}</span>
  }
  return <span style={{ color: signColor(row.avg_excess) }}>{fmtExcess(row.avg_excess)}</span>
}

// 真实回测超额判定：「回测超额」标签只认真实回测证据——因子 B4 权威键
// `最新回测超额=`，或候选表回测完成且回放产出真数值（backtest_result_num）。
// 非因子证据包的 ResultNum 是 t_oos 而非超额：有证据包时绝不拿它冒充「回测超额」，
// 改由证据包专属读数（样本外净期望 / t_oos / DSR_oos）展示。
// 缺测返回 null 而非 0，防止 fmtExcess(0) 冒充「+0.00%」，也防止拿 metric / 发现期超额顶替。
export function realBacktestExcess(c) {
  const fresh = parseReason(c, '最新回测超额')       // 因子 B4 权威键
  if (fresh !== null) return fresh
  if (candidateEvidence(c) || c.backtest_result_kind === 'evidence') return null
  if (c.backtest_done && c.backtest_result_num) return c.backtest_result_num // 真回放数值（选项 B 或未来）
  return null                                       // 缺测 / 回放只出报告 → 「未测」
}

// 形态候选证据聚合：发现期前瞻超额取自 metric（优先）/ reason 的「超额=」，
// 与 avg_excess 彻底分家；缺数一律 null，不许 || 0 把缺测画成 0。
export function patternEvidence(c) {
  // 条件区间标签数组：候选 factors 存条件 JSON
  let conds = []
  try { conds = JSON.parse(c.factors || '[]') } catch (_) {}
  // 发现期前瞻超额：优先 metric（数值型），缺则解析 reason 的「发现超额」
  const metric = Number(c.metric)
  const excess = Number.isFinite(metric) && metric !== 0 ? metric : parseReason(c, '发现超额')
  const triggers = parseReason(c, '触发次数')
  const hitRate = parseReason(c, '命中率')
  const sampleOut = parseReason(c, '样本外超额')
  const irVal = Number(c.ir)
  const icVal = Number(c.ic_mean)
  // 形态是二值区间触发，无因子 IC/ICIR 口径；仅非零时显示真值，0 表示未计算
  const ir = Number.isFinite(irVal) && irVal !== 0 ? irVal : null
  const ic = Number.isFinite(icVal) && icVal !== 0 ? icVal : null
  // 样本外超额明显高于发现期均值时，提示超额主要来自后段行情（避免把发现期数字当稳健结论）
  const riskNote = (sampleOut !== null && excess !== null && sampleOut > excess * 2)
    ? '超额主要来自后段行情，样本外表现与发现期均值差异较大，需谨慎看待。' : null
  return { conds, triggers, excess, hitRate, sampleOut, ir, ic, riskNote }
}


// §SHADOW-ARM-TRANSITION（§460）：按战法库现有条目判断是否属于「已应用 legacy live」需显式转为 shadow。
// 纯函数便于单测；library 为空时返回 null/false，避免把首次审批误判成转换。
export function appliedFactorEntry(library, c) {
  if (!Array.isArray(library)) return null
  const id = 'fac_' + c.id
  return library.find((s) => s && (s.id === id || Number(s.candidate_id) === Number(c.id))) || null
}
// 是否显示「转为 shadow 观察」按钮：仅 applied + factor + 已存在且有效 arm 非 shadow 的条目。
export function needsArmTransition(library, c) {
  if (!c || c.kind !== 'factor' || c.status !== 'applied') return false
  const e = appliedFactorEntry(library, c)
  if (!e) return false
  const arm = e.rule_arm || (e.shadow ? 'shadow' : '')
  return arm !== 'shadow'
}
// 执行原地转 shadow：独立确认框说明保留运行统计并排载体同步；409 真冲突如实报错不吞。
export const runArmTransition = async ({ api, confirmDialog, showToast: toast, refetch, c }) => {
  const ok = await confirmDialog('将现有已应用条目原地改为 shadow（只观察不下单），保留运行统计并排载体同步；不改全局 rule_arm')
  if (!ok) return
  try {
    await api.transitionResearchArm(c.id, { data: { rule_arm: 'shadow', confirm_transition: true } })
    toast('候选 #' + c.id + ' 已原地转为 shadow 观察（保留运行统计）', 'success')
    await refetch()
  } catch (e) {
    const status = e && e.status
    const hint = status === 409 ? '（409 冲突）' : (status === 400 ? '（400 参数错误）' : '')
    toast('shadow 转换失败' + hint + ': ' + (e.message || e), 'error')
  }
}
