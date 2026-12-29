// ProtectiveDiagPanel.jsx — §PROTECTIVE-DIAG-UPLINK 保护诊断只读看板（2026-12-29）。
//
// 这块面板只读呈现 /api/qmt/state 的 protective_diag（盒子策略日志聚合上行）：
//  ① null / 空行且无有效计数 ⇒ 显示「暂无保护诊断」，绝不画 0（缺失 ≠ 零）；
//  ② 有数据时展示 day/at、counts 与 protective_rows 表格（最多 32 行）；
//  ③ 行内缺失字段一律显示 "-"，不重算/不猜测；成本/线/快照/实时可接受 number 或 "-" 字符串。
// 纯只读：不含按钮、不发任何请求。
import React from 'react'

// 行表格最多展示 32 行（与上报端 PROTECTIVE_DIAG_MAX_ROWS 对齐）
const MAX_ROWS = 32

// 文本字段归一：null/undefined/空串/占位 "-" 一律显示 "-"
export function diagText(v) {
  if (v === null || v === undefined) return '-'
  const s = String(v).trim()
  if (s === '' || s === '-') return '-'
  return s
}

// 数值端点归一：number 或 "-" 字符串；缺失/非有限数一律 "-"，绝不折成 0
export function diagNum(v) {
  if (typeof v === 'number') return Number.isFinite(v) ? String(v) : '-'
  if (typeof v === 'string') {
    const s = v.trim()
    if (s === '' || s === '-') return '-'
    return Number.isFinite(Number(s)) ? s : '-'
  }
  return '-'
}

// 计数端点：缺失/非数字显示 "-"；显式存在的 0 如实显示
function diagCount(v) {
  if (typeof v === 'number') return Number.isFinite(v) ? String(v) : '-'
  if (typeof v === 'string') {
    const s = v.trim()
    if (s === '' || s === '-') return '-'
    return Number.isFinite(Number(s)) ? s : '-'
  }
  return '-'
}

// 计数是否有"有意义"的正数（全缺/全 0 视为无有效计数）
function hasMeaningfulCounts(counts) {
  if (!counts || typeof counts !== 'object') return false
  return Object.keys(counts).some((key) => {
    const raw = counts[key]
    if (raw === null || raw === undefined || raw === '') return false
    const n = Number(raw)
    return Number.isFinite(n) && n > 0
  })
}

export default function ProtectiveDiagPanel({ diag }) {
  // ① 无快照/非对象时按"暂无保护诊断"渲染，不展示任何伪造计数
  if (!diag || typeof diag !== 'object') {
    return (
      <div className="protective-diag" data-testid="protective-diag">
        <span data-testid="protective-diag-empty">暂无保护诊断</span>
      </div>
    )
  }
  // 行数组与计数安全取值：结构缺失不崩、不补默认 0
  const rows = Array.isArray(diag.protective_rows) ? diag.protective_rows.slice(0, MAX_ROWS) : []
  const counts = diag.counts && typeof diag.counts === 'object' ? diag.counts : null
  // ② 无行且无有效正计数 ⇒ 与 null 同显"暂无保护诊断"
  if (rows.length === 0 && !hasMeaningfulCounts(counts)) {
    return (
      <div className="protective-diag" data-testid="protective-diag">
        <span data-testid="protective-diag-empty">暂无保护诊断</span>
      </div>
    )
  }
  // ③ 有数据：渲染头部 day/at 与四项计数
  return (
    <div className="protective-diag" data-testid="protective-diag">
      <div className="protective-diag-head" data-testid="protective-diag-head">
        保护诊断：日期 {diagText(diag.day)} / 上报 {diagText(diag.at)}
      </div>
      <div className="protective-diag-counts" data-testid="protective-diag-counts">
        计数：成本 cost={diagCount(counts && counts.cost)} 水位 waterline={diagCount(counts && counts.waterline)} 快照 fresh_check={diagCount(counts && counts.fresh_check)} 否决 veto={diagCount(counts && counts.veto)}
      </div>
      {rows.length > 0 ? (
        <table className="protective-diag-table" data-testid="protective-diag-table">
          <thead>
            <tr>
              <th>类型</th>
              <th>时间</th>
              <th>票</th>
              <th>来源</th>
              <th>成本</th>
              <th>线</th>
              <th>快照</th>
              <th>实时</th>
              <th>结果</th>
              <th>原因</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((row, idx) => {
              // 行内字段逐个归一，缺失一律 "-"（不猜测、不补零）
              const r = row && typeof row === 'object' ? row : {}
              return (
                <tr key={`${diagText(r.at)}-${diagText(r.sym)}-${idx}`} data-testid={`protective-diag-row-${idx}`}>
                  <td>{diagText(r.k)}</td>
                  <td>{diagText(r.at)}</td>
                  <td>{diagText(r.sym)}</td>
                  <td>{diagText(r.src)}</td>
                  <td>{diagNum(r.cost)}</td>
                  <td>{diagNum(r.line)}</td>
                  <td>{diagNum(r.last)}</td>
                  <td>{diagNum(r.fresh)}</td>
                  <td>{diagText(r.result)}</td>
                  <td>{diagText(r.reason)}</td>
                </tr>
              )
            })}
          </tbody>
        </table>
      ) : null}
    </div>
  )
}
