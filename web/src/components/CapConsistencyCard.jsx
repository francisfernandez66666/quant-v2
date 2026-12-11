// CapConsistencyCard.jsx — §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽三层一致性只读面板。
//
// 仓位上限在仓里独立存于三处：账号风险闸（`qmt.risk_gate`）、载体占比帽（烘参 `params.*_cap_pct`）、
// T 帽（云端 `rules.sizing.t` + 载体 `t_*`）。分层是**设计**（账号级可收紧、载体级可放宽），
// 所以「三层数值不同」本身不是缺陷；本面板只回答一件事：**哪两处出现了会让人误判的明显矛盾**。
// 判据与冲突规则全在 `internal/config/cap_consistency.go`，本文件只按后端给的 rows/conflicts 渲染，
// 前端**不重算任何一致性判定**（口径漂移先例：白名单显示名比对失配）。
//
// 三条边界：
//  ① 纯只读：不发请求、不含任何"去对齐/去同步"的动作——分层合法组合会被自动对齐抹掉，方向是错的；
//  ② `carrier_params_missing=true` ⇒ 载体层显示「未烘焙」而不是把缺席画成 0（missing≠empty）；
//  ③ `resolved ≠ value` 的行要把"原值 → 生效值"并排显示：这正是"0=关风险闸但预算层仍按 35%"那个陷阱。
// English: read-only three-layer cap consistency panel. It never recomputes the conflict rules and never
// offers an "align" action; an absent carrier param layer is shown as "not baked", never as zero.
import React from 'react'
import { Card, Table, Tag } from 'tdesign-react'

// layerLabel 把后端层名翻成中文：层名是稳定枚举（risk_gate / carrier_cap / t_cap），
// 只在这个映射里出现一次，别在表格里散着写条件。
function layerLabel(layer) {
  if (layer === 'risk_gate') return '账号风险闸'
  if (layer === 'carrier_cap') return '载体占比帽'
  if (layer === 't_cap') return 'T 帽'
  return layer || '—'
}

// fmtCap 保留两位小数；null/undefined/NaN 一律「—」，绝不画 0（0 是一个真实的帽值）。
function fmtCap(v) {
  if (v === null || v === undefined || v === '') return '—'
  const n = Number(v)
  if (!Number.isFinite(n)) return '—'
  return n.toFixed(2) + '%'
}

export default function CapConsistencyCard({ caps }) {
  // 未加载（null）＝父级还没拿到读数：整块不渲染，避免闪出一张全是「—」的空表。
  if (!caps) return null
  const rows = Array.isArray(caps.rows) ? caps.rows : []
  const conflicts = Array.isArray(caps.conflicts) ? caps.conflicts : []
  return (
    // TDesign `Card` 不透传 data-*（AGENTS §UAT-FIXES T-3 同一坑）：用原生 div 包一层承载 testid。
    <div data-testid="cap-consistency">
    <Card title="仓位帽一致性（只读自检）" style={{ marginBottom: 14 }}>
      <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 8 }}>
        仓位上限在三处独立存储：账号风险闸 / 载体占比帽 / T 帽。分层是设计（账号级可收紧、载体级可放宽），
        本卡只标出**明显矛盾**，绝不自动改值 · uid={caps.uid || '—'} · {caps.checked_at || '—'}
      </div>
      {/* 载体烘参缺失：整层读数是「没有」而不是「配成 0」，必须明说，否则读者会把 0 当成帽 */}
      {caps.carrier_params_missing && (
        <div
          data-testid="cap-consistency-missing"
          style={{ background: 'rgba(227,119,0,0.12)', border: '1px solid rgba(227,119,0,0.45)', color: 'var(--app-text-1)', borderRadius: 4, padding: '8px 10px', marginBottom: 8, fontSize: 12 }}
        >
          ⚠ 未读到该账号的载体运行时烘参——载体层按「未烘焙」显示（不是把它配成了 0）。先确认载体已投递并完成烘焙。
        </div>
      )}
      {/* 冲突清单：空 = 没发现明显矛盾（不是「三层相同」） */}
      <div style={{ marginBottom: 8 }} data-testid="cap-consistency-conflicts">
        {conflicts.length ? (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
            {conflicts.map((c, i) => (
              <div key={i} style={{ fontSize: 12 }}>
                <Tag theme="warning" variant="light-outline">不一致</Tag> <span>{c}</span>
              </div>
            ))}
          </div>
        ) : (
          <Tag theme="success" variant="light-outline">未发现明显矛盾（分层设计下的正常组合）</Tag>
        )}
      </div>
      <Table
        rowKey={(r) => `${r.layer}|${r.key}`}
        data={rows}
        size="small"
        pagination={false}
        columns={[
          { colKey: 'layer', title: '层', width: 110, cell: ({ row }) => layerLabel(row.layer) },
          { colKey: 'key', title: '配置键', width: 260 },
          // 原值：配置里写的数（0 也是一个真实值，不许显示成「—」）
          { colKey: 'value', title: '原值', width: 90, cell: ({ row }) => fmtCap(row.value) },
          // 生效值：应用 0 值语义后的数；与原值不同时高亮，这就是"0=关闸但预算层仍按 35%"的现场
          { colKey: 'resolved', title: '生效值', width: 100, cell: ({ row }) => (
            <span style={{ color: Number(row.resolved) !== Number(row.value) ? 'var(--td-warning-color, #e37318)' : undefined }}>
              {fmtCap(row.resolved)}
            </span>
          ) },
          { colKey: 'on', title: '是否生效', width: 90, cell: ({ row }) => (
            <Tag theme={row.on ? 'success' : 'default'} variant="light-outline">{row.on ? '生效' : '未生效'}</Tag>
          ) },
        ]}
      />
    </Card>
    </div>
  )
}
