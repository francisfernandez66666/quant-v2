// ── 弃权原因分布卡 AbstainCodesCard.jsx ──（2026-12-11，§OPS-MATURITY ⑥ 展示面）
//
// 首页仪表盘上的一小块读数：**今天全天**因为缺哪些关键读数（市场状态 / 情绪相位 / 大盘指数）
// 被 `applyMissingKeyCap` 封顶半仓，各出现多少次。它回答的是"分布"，不是"此刻缺什么"——
// 后者是资金帧 missing_key_dims 的瞬时快照，两者刻意分家，别合并成一个读数。
//
// 数据来自 GET /api/status 的 `abstain` 键（不新开路由，Dashboard 本就每 60s 拉一次）：
//
//	{ available, day, total, codes:[{ code, label, count }] }
//
// 三条展示纪律（与后端 server/abstain_status.go 一一对应）：
//  1. 缺数不画 0：available=false（当天无决策快照 / 未接线）时显式写「今日无弃权读数」，
//     绝不把"没读过"画成"读过并且是 0 次"——那正是本方案要根治的假读数；
//  2. 计数只显示整数次，不格式化出小数点（0 次是有效读数：这条维度今天没缺过，与"没登记"分得开）；
//  3. 文案全用后端下发的中文标签 label，前端不再翻译一次（否则两处标签必然漂）。
// English: dashboard card showing the per-day blind-state abstain distribution. Missing readings
// render as an explicit "no readout" state, never as a zero count.
import React from 'react'
import { Card, Tag } from 'tdesign-react'

/**
 * 弃权原因分布卡。
 * @param {{abstain?: {available?: boolean, day?: string, total?: number,
 *           codes?: Array<{code: string, label: string, count: number}>}}} props
 *        abstain = GET /api/status 的 abstain 子对象。
 */
export default function AbstainCodesCard({ abstain }) {
  let body
  if (!abstain) {
    // 接口还没返回：与"服务端明确说没有"分开两句，省得把刷新延迟读成故障。
    body = (
      <div className="muted" data-testid="abstain-unavailable" style={{ fontSize: 13 }}>
        弃权读数尚未取到（接口未返回）
      </div>
    )
  } else if (abstain.available === false) {
    // 当天还没有任何决策快照（或读数库未接线）：显式说"无读数"，不画全 0 分布。
    body = (
      <div className="muted" data-testid="abstain-unavailable" style={{ fontSize: 13 }}>
        今日无弃权读数（当日暂无决策快照，或读数库未接线）
      </div>
    )
  } else {
    const codes = Array.isArray(abstain.codes) ? abstain.codes : []
    const total = Number.isFinite(Number(abstain.total)) ? Number(abstain.total) : null
    body = (
      <div data-testid="abstain-codes">
        <div style={{ display: 'flex', gap: 20, flexWrap: 'wrap', alignItems: 'baseline' }}>
          {codes.map((c) => {
            const cnt = Number.isFinite(Number(c.count)) ? Number(c.count) : 0
            // 0 次是有效读数（这条维度今天没缺过），用中性灰；>0 用警示色提示"今天被它压过仓"。
            const tone = cnt > 0 ? 'var(--td-warning-color, #e37318)' : 'var(--app-muted)'
            return (
              <div key={c.code} data-testid={`abstain-code-${c.code}`} style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                <span className="muted" style={{ fontSize: 12 }}>{c.label || c.code}</span>
                <span style={{ fontSize: 20, fontWeight: 700, color: tone }}>{cnt}</span>
                <span className="muted" style={{ fontSize: 11 }}>次</span>
              </div>
            )
          })}
        </div>
        <div className="muted" style={{ fontSize: 11, marginTop: 6 }}>
          今日封顶合计 {total === null ? '—' : total} 次 · 读数日 {abstain.day || '—'}
          {total === 0 ? '（今天没有因缺关键读数被封顶）' : ''}
        </div>
      </div>
    )
  }
  return (
    <Card
      title={<span>🧭 今日弃权分布 <Tag theme="default" size="small">关键读数缺失</Tag></span>}
    >
      {body}
    </Card>
  )
}
