// CarrierFleetPanel.jsx — §POSITION-LAYER A4-5（2026-12-02）运营者的「账号花名册」。
//
// 这块面板只回答一个问题：**每台盒子**各自拿着哪一版载体、最近一次答话是什么时候。
// 1:N 之后"某台盒子一直在拉 404"在云端没有任何症状——引擎照常出力、`/api/qmt/state`
// 只报请求者自己那一份，所以这一屏是把"谁掉队"变成一眼可见的读数。
//
// 三条边界（与 CarrierUpdatePanel 同族，都是本仓出过的缺陷形状）：
//  ① 没有花名册（非平台运营者 / 后端未装配）⇒ **不渲染**（返回 null）。空表与
//     "没有这块读数"是两件事，渲染成"没有账号"会让人以为账号被删了。
//  ② 单个账号读不到 manifest（carrier.known=false）⇒ 那一格写「读数未知」+ 原因，
//     **绝不**折成「已一致/已是最新」（§0925EVE-W3-E「读不到不装已知」）。
//  ③ 期望版与回执版**分两列**：两者不一致是正常 churn（云端发过、盒子还没拉），
//     折成一列会让人分不清"没发"与"没拉"。
//
// 纯只读：不含任何按钮，不发任何写请求（触发更新仍由 CarrierUpdatePanel 负责）。
import React from 'react'
import { Tag } from 'tdesign-react'

// ackText 把"最近回执"折成一句可判读的话；缺失必须是「还没有回执」，不是「已一致」。
export function ackText(carrier) {
  if (!carrier || !carrier.known) return '读数未知'
  const ack = carrier.last_ack
  if (!ack || !ack.version) return '还没有回执'
  return ack.version
}

// heartbeatText 心跳年龄：读不到就是「读数未知」，绝不画 0 秒（那会被读成"刚刚还在"）。
export function heartbeatText(hb) {
  if (!hb || !hb.known) return '读数未知'
  if (hb.age_sec == null) return '读数未知'
  const sec = Number(hb.age_sec)
  if (!Number.isFinite(sec) || sec < 0) return '读数未知'
  if (sec < 90) return '刚刚'
  if (sec < 3600) return `${Math.round(sec / 60)} 分钟前`
  return `${(sec / 3600).toFixed(1)} 小时前`
}

export default function CarrierFleetPanel({ accounts }) {
  // ① 没有这块读数就整块不渲染（null 而非空表，见文件头）。
  if (!Array.isArray(accounts) || accounts.length === 0) return null
  return (
    <div className="carrier-fleet" data-testid="carrier-fleet">
      <div className="carrier-fleet-head">
        账号花名册（{accounts.length}）：每台盒子拿的是哪一版载体
      </div>
      <table className="carrier-fleet-table">
        <thead>
          <tr>
            <th>账号</th>
            <th>实盘</th>
            <th>期望版</th>
            <th>最近回执</th>
            <th>盒子心跳</th>
          </tr>
        </thead>
        <tbody>
          {accounts.map((row) => {
            const carrier = row && row.carrier
            const known = !!(carrier && carrier.known)
            const ver = known && carrier.strategy_version ? carrier.strategy_version : '读数未知'
            const stale = !!(carrier && carrier.ack_is_stale)
            return (
              <tr key={row.user_id} data-testid={`carrier-fleet-row-${row.user_id}`}>
                <td>{row.name || row.user_id}</td>
                <td>{row.qmt_enabled ? <Tag theme="success" variant="light">开启</Tag> : <Tag variant="light">关闭</Tag>}</td>
                <td>{ver}</td>
                <td>
                  {ackText(carrier)}
                  {stale ? <span className="carrier-fleet-stale">（回执版本落后）</span> : null}
                </td>
                <td>{heartbeatText(row.box_heartbeat)}</td>
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}
