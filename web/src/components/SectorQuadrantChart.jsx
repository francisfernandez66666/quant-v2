// ── 板块四象限散点图 SectorQuadrantChart.jsx ──
// §W10「每日四象限分布」的可视化：把某一天的板块按「强度 × 拥挤度/宽度」摆进一张真正的
// 坐标系散点图，而不是 2×2 的等宽卡片列表。用 SVG 手绘（不引图表库，与 ParetoChart /
// KLineChart 风格一致）。
//
// 口径纪律（与页面/后端一致，改这里前先读）：
//  ① 点位坐标只来自后端给出的原始读数（rps20 与 crowd_pct/breadth），x/y 轴的选法由
//     utils/sectorQuadrant.buildQuadrantPoints 单点决定，本组件不另算一份；
//  ② 点的**颜色**只映射后端 `state`，前端绝不重算象限；
//  ③ 缺读数的行不入图（由页面名单列出），绝不把 NULL 画成 0；
//  ④ 阈值参考线取后端 `effective` 下的 crowd_hot/breadth_line 与 rps_strong，
//     它们就是烘参生效的那三个阈值，画出来才看得出"为什么这点判成这个象限"。
import React, { useState } from 'react'

// 布局常量（viewBox 逻辑像素）。比旧卡片大一圈，坐标轴/刻度才看得清。
const W = 820
const H = 460
const PAD_L = 58
const PAD_R = 22
const PAD_T = 22
const PAD_B = 54

// 缺失值一律「—」：`Number(null)` 是 0、`Number('')` 也是 0，只判 Number.isFinite 会把
// "没读数"显示成 0.00（0 是中性，不是缺失）。现网旧版烘焙的 crowd_pct/mom5 就是 NULL，
// 悬停条若画成 0.00 正好把这条纪律破在唯一的读数面上。
function fmt(v, d = 2) {
  if (v === null || v === undefined || v === '') return '—'
  const n = Number(v)
  return Number.isFinite(n) ? n.toFixed(d) : '—'
}

// 把值按 [0, max] 夹住再映射到画布（数据理论上就在量程内，夹一下防止越界点跑出框）。
function clamp01(t) {
  if (!Number.isFinite(t)) return 0
  if (t < 0) return 0
  if (t > 1) return 1
  return t
}

/**
 * @param {Object} props
 * @param {Object} props.data      buildQuadrantPoints 的返回值（points / skipped / 轴信息）
 * @param {Array}  props.quads     [{ key,label,color }]，颜色/文案单点来自页面 QUADS
 * @param {string} props.day       该图对应的观测日（YYYY-MM-DD）
 * @param {boolean} props.isLatest 是否为最新观测日
 */
export default function SectorQuadrantChart({ data, quads = [], day, isLatest }) {
  const [hover, setHover] = useState(null) // 悬停点索引（tooltip）
  const points = (data && data.points) || []
  const skipped = (data && data.skipped) || []
  const colorMap = {}
  quads.forEach((q) => { colorMap[q.key] = q.color })
  const labelMap = {}
  quads.forEach((q) => { labelMap[q.key] = q.label })
  const colorOf = (state) => colorMap[state] || '#909399'
  const labelOf = (state) => labelMap[state] || '未知'

  // 轴刻度的显示格式：宽度轴是 0–1，拥挤度/强度轴是 0–100。
  const xMax = data && Number.isFinite(data.xMax) ? data.xMax : 100
  const yMax = data && Number.isFinite(data.yMax) ? data.yMax : 100
  const xFmt = (v) => (xMax <= 1 ? v.toFixed(2) : v.toFixed(0))
  const px = (v) => PAD_L + clamp01(v / xMax) * (W - PAD_L - PAD_R)
  const py = (v) => H - PAD_B - clamp01(v / yMax) * (H - PAD_B - PAD_T)

  // 四象限角标只在横轴是拥挤度时贴（此时四格与 state 一一对应）；退到宽度轴时
  // bottom-left 会同时混进潜伏/退潮，贴象限名会撒谎，所以那种情况不贴角标。
  const quadLabelsOn = data && data.xKey === 'crowd_pct'
  const xT = data && Number.isFinite(data.xThreshold) ? data.xThreshold : null
  const yT = data && Number.isFinite(data.yThreshold) ? data.yThreshold : null

  const xTicks = [0, 1, 2, 3, 4].map((i) => (xMax / 4) * i)
  const yTicks = [0, 1, 2, 3, 4].map((i) => (yMax / 4) * i)

  if (!points.length) {
    return (
      <div style={{ border: '1px dashed var(--app-border)', borderRadius: 8, padding: 16, fontSize: 12, color: 'var(--app-muted)', background: 'var(--app-surface-2)' }} data-testid="sector-quad-chart-empty">
        {day ? `${day} ` : ''}该日暂无可入图的板块读数（缺 RPS20 或横轴读数）。
        {skipped.length > 0 ? ` 下方名单仍列出全部 ${skipped.length} 个板块（含缺数行）。` : ''}
      </div>
    )
  }

  return (
    <div style={{ position: 'relative' }} data-testid="sector-quad-chart">
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, marginBottom: 4 }}>
        <span style={{ fontSize: 13, fontWeight: 600 }}>{day || '观测日'}</span>
        {isLatest ? <span style={{ fontSize: 11, color: 'var(--app-up)' }}>最新</span> : null}
        <span style={{ fontSize: 11, color: 'var(--app-faint)' }}>{points.length} 个板块入图{skipped.length > 0 ? ` · ${skipped.length} 个缺数未入图` : ''}</span>
      </div>
      <svg viewBox={`0 0 ${W} ${H}`} style={{ width: '100%', maxWidth: W, display: 'block' }} role="img" aria-label={`${day || ''} 板块四象限散点图`}>
        {/* 横轴网格 + 刻度 */}
        {xTicks.map((v, i) => (
          <g key={'xg' + i}>
            <line x1={px(v)} x2={px(v)} y1={PAD_T} y2={H - PAD_B} stroke="var(--app-divider)" strokeWidth="1" strokeOpacity="0.5" />
            <text x={px(v)} y={H - PAD_B + 16} fontSize="10" fill="var(--app-faint)" textAnchor="middle">{xFmt(v)}</text>
          </g>
        ))}
        {/* 纵轴网格 + 刻度 */}
        {yTicks.map((v, i) => (
          <g key={'yg' + i}>
            <line x1={PAD_L} x2={W - PAD_R} y1={py(v)} y2={py(v)} stroke="var(--app-divider)" strokeWidth="1" strokeOpacity="0.5" />
            <text x={PAD_L - 8} y={py(v) + 3} fontSize="10" fill="var(--app-faint)" textAnchor="end">{v.toFixed(0)}</text>
          </g>
        ))}
        {/* 坐标轴 */}
        <line x1={PAD_L} x2={PAD_L} y1={PAD_T} y2={H - PAD_B} stroke="var(--app-muted)" />
        <line x1={PAD_L} x2={W - PAD_R} y1={H - PAD_B} y2={H - PAD_B} stroke="var(--app-muted)" />
        {/* 阈值参考线（= 烘参生效阈值，画出来才解释得清分类） */}
        {xT != null && xT >= 0 && xT <= xMax && (
          <>
            <line x1={px(xT)} x2={px(xT)} y1={PAD_T} y2={H - PAD_B} stroke="var(--app-muted)" strokeDasharray="5 4" strokeOpacity="0.7" />
            <text x={px(xT) + 4} y={PAD_T + 12} fontSize="10" fill="var(--app-faint)">{data.xKey === 'crowd_pct' ? '拥挤过热线' : '宽度线'} {xFmt(xT)}</text>
          </>
        )}
        {yT != null && yT >= 0 && yT <= yMax && (
          <>
            <line x1={PAD_L} x2={W - PAD_R} y1={py(yT)} y2={py(yT)} stroke="var(--app-muted)" strokeDasharray="5 4" strokeOpacity="0.7" />
            <text x={W - PAD_R - 4} y={py(yT) - 5} fontSize="10" fill="var(--app-faint)" textAnchor="end">强度线 {yT.toFixed(0)}</text>
          </>
        )}
        {/* 四象限角标（仅拥挤度横轴时贴，且 bottom-left 如实标成"潜伏/退潮"） */}
        {quadLabelsOn && (
          <>
            <text x={PAD_L + 8} y={PAD_T + 26} fontSize="11" fill={colorOf('offense')} opacity="0.8">进攻</text>
            <text x={W - PAD_R - 8} y={PAD_T + 26} fontSize="11" fill={colorOf('overheat')} opacity="0.8" textAnchor="end">过热</text>
            <text x={PAD_L + 8} y={H - PAD_B - 10} fontSize="11" fill={colorOf('latent')} opacity="0.8">潜伏 / 退潮</text>
            <text x={W - PAD_R - 8} y={H - PAD_B - 10} fontSize="11" fill={colorOf('retreat')} opacity="0.8" textAnchor="end">退潮</text>
          </>
        )}
        {/* 轴标题 */}
        <text x={(PAD_L + W - PAD_R) / 2} y={H - 8} fontSize="11" fill="var(--app-muted)" textAnchor="middle">{data.xLabel}</text>
        <text x={14} y={(PAD_T + H - PAD_B) / 2} fontSize="11" fill="var(--app-muted)" textAnchor="middle" transform={`rotate(-90 14 ${(PAD_T + H - PAD_B) / 2})`}>{data.yLabel}</text>
        {/* 散点：颜色=后端 state；半径随悬停放大 */}
        {points.map((p, i) => {
          const cx = px(p.x)
          const cy = py(p.y)
          const active = hover === i
          return (
            <circle
              key={p.sector + '|' + i}
              cx={cx}
              cy={cy}
              r={active ? 8 : 5.5}
              fill={colorOf(p.state)}
              fillOpacity={active ? 1 : 0.75}
              stroke="var(--app-surface)"
              strokeWidth="1"
              style={{ cursor: 'pointer' }}
              onMouseEnter={() => setHover(i)}
              onMouseLeave={() => setHover(null)}
            >
              <title>{`${p.sector}（${labelOf(p.state)}）RPS20 ${fmt(p.raw.rps20, 1)} · ${data.xKey === 'crowd_pct' ? '拥挤度' : '宽度'} ${data.xKey === 'crowd_pct' ? fmt(p.raw.crowd_pct, 1) : fmt(p.raw.breadth, 2)}`}</title>
            </circle>
          )
        })}
      </svg>
      {/* 悬停信息条：交所选板块的全部读数（缺数显示「—」） */}
      {hover != null && points[hover] && (
        <div data-testid="sector-quad-tooltip" style={{ position: 'absolute', left: 8, top: 26, fontSize: 11, background: 'var(--app-surface)', border: '1px solid var(--app-border)', borderRadius: 4, padding: '4px 8px', pointerEvents: 'none', boxShadow: '0 2px 8px rgba(0,0,0,.12)' }}>
          <b>{points[hover].sector}</b>
          <span style={{ marginLeft: 6, color: colorOf(points[hover].state) }}>{labelOf(points[hover].state)}</span>
          <span style={{ marginLeft: 8 }}>RPS20 {fmt(points[hover].raw.rps20, 1)}</span>
          <span style={{ marginLeft: 8 }}>拥挤度 {fmt(points[hover].raw.crowd_pct, 1)}</span>
          <span style={{ marginLeft: 8 }}>宽度 {fmt(points[hover].raw.breadth, 2)}</span>
          <span style={{ marginLeft: 8 }}>动量5 {fmt(points[hover].raw.mom5, 2)}</span>
          <span style={{ marginLeft: 8 }}>前瞻5日 {points[hover].raw.fwd5_pct == null ? '—' : fmt(points[hover].raw.fwd5_pct, 2) + '%'}</span>
        </div>
      )}
    </div>
  )
}
