// CarrierUpdatePanel.jsx — §CARRIER-UPDATE（2026-11-04）「更新载体」读数与人工触发。
//
// 这块面板只回答一个问题：点了「更新载体」之后，那台物理机上**到底落下去没有**。
// 11-05 起 QMT 内置策略不能读文件、不能联网，载体文件结构上无法自更新，能替它干活的是
// 同机那个普通 Python 进程（qmt_gateway/carrier_updater.py）；云端这一侧只存"应该跑哪一版"
// 与盒子的回执。所以这里的三件事都是纯读数/纯请求，不含任何"云端去改别人机器"的动作。
//
// 三条不许被顺手优化掉的边界（都是本仓出过的缺陷形状）：
//  ① 读数缺失（carrier=null / known=false / request_state=unknown）一律显示「读数未知」，
//     **绝不折成「已是最新」**——§0925EVE-W3-E「读不到不装已知」、J0「零回包不算健康」；
//     文案里也**不许出现「已是最新」四个字**（哪怕前面带"不代表"）：这条读数是给探针/门禁
//     按子串判的，一句带否定前缀的"已是最新"和真绿在 grep 眼里没有区别（carrierStateText
//     的用例锁的就是这个子串）。
//  ② 点击成功只表示"置成了 pending，等盒子下一次轮询"，不表示"已装好"；
//     把 200 渲染成成功会造出「声称已做」那种静默失效；
//  ③ 期望段没填齐（desired_ready=false）时按钮禁用：那一格 pending 永远等不到答复。
//  ④ 触发按钮还受 **trading_admin 显式权限位**闸（§MULTI-ADMIN 前端同规，判据走 utils/perm
//     的单点 canStrict，不在页面里读角色缓存）：后端 POST /api/qmt/carrier/update 走
//     strictPermMiddleware(PermTradingAdmin)，quant_trade 的成员读得到读数、拨不动别人机器
//     的更新——入口按位禁用而不是隐藏，让"看得见但没权限"如实成一句可判读的话。
// English: read-only carrier manifest panel; unknown is never rendered (or even worded) as
// up-to-date, a successful click means "queued for the box", and the trigger is additionally
// gated on the explicit trading_admin permission bit (read stays open, the control does not).
import React, { useEffect, useState } from 'react'
import { Button, Tag } from 'tdesign-react'
import { requestCarrierUpdate, requestCarrierForceReport, fetchCarrierParamsDiff } from '../api/index.js'
import { canStrict } from '../utils/perm.js'

// §PARAMS-AUDIT（2026-12-11 ITEM-①）烘参变更一行的单点文案。
//
// 这一行回答的是"这次烘焙到底动了哪几个 params 键"，数据来自烘焙器在成功出口落的
// `<版本>.diff.json`。三条判读纪律：
//  ① 三态必须分开：`available=false`（没有 diff 文件）≠「本版零变更」，前者是"没读数"；
//  ② 版本缺省 = 最新一版（由后端按版本序号选，前端不排序）；
//  ③ 读数里只报计数与来源分布，逐键明细要用户点开才请求——把 400+ 键直接铺在卡片上会淹掉
//     同一张卡里的版本/回执读数（这块面板的主问题只有一个：装机到底落没落地）。
// English: one-line summary for the baked params diff. "No diff file" is a missing readout,
// never "zero changes"; the per-key detail is folded behind a toggle.
export function paramsDiffSummary(diff) {
  if (!diff || diff.available !== true) {
    return '参数变更：读数未知（本版没有 diff 文件；不等于「本版零变更」）'
  }
  const total = Number(diff.changed_total) || 0
  const head = '参数变更：本篇 ' + total + ' 键'
  const src = diff.changed_by_source || {}
  const parts = Object.keys(src).sort().map((k) => k + '=' + src[k])
  return parts.length ? head + '（' + parts.join(' / ') + '）' : head
}

// stateText 把五种请求态各指向一句不同的话（折成同一句就等于让人猜下一步做什么）。
// unknown 独立成档：它是"清单读不出来"，不是"没有待处理请求"。
// 未知档的措辞刻意绕开「已是最新」四个字（文件头边界 ①：子串出现即让 grep 判读写混账）。
export function carrierStateText(state, known) {
  if (!known || !state || state === 'unknown') return '读数未知（清单缺失或未填齐，不是「已一致」）'
  switch (state) {
    case 'pending': return '待更新：已置位，等物理机下一次轮询接住'
    case 'acked': return '已回执：盒子答话了（版本是否一致看下面两行）'
    case 'failed': return '更新失败：看最近回执的原因，必要时人工清停更标记'
    case 'idle': return '空闲：没有待处理的人工请求'
    default: return '读数未知（未登记的态）'
  }
}

// §BOX-HEARTBEAT（2026-11-23）：盒子心跳一行的单点文案。
// 现场（owner）：「我怎么知道我开没开 qmt 并开启自动交易，有没有连云端。」
// 三件事按证据各说各的：进程三态 / 策略日志年龄 / 心跳年龄；读不到一律「读数未知」，
// 绝不把"没收到心跳"折成"客户端没在跑"（missing≠empty）。
export function boxHeartbeatText(hb) {
  if (!hb || !hb.known) return '盒子心跳：读数未知（上行心跳未送达或账号目录未装配）'
  const proc = hb.client_proc === 'running' ? '客户端 运行中'
    : hb.client_proc === 'stopped' ? '客户端 未运行（查 QMTF-Client-Start）'
      : '客户端 读数未知'
  const log = typeof hb.strategy_log_age_sec === 'number'
    ? '策略日志 ' + heartbeatAgeText(hb.strategy_log_age_sec)
    : '策略日志 无读数'
  const beat = typeof hb.age_sec === 'number'
    ? '心跳 ' + heartbeatAgeText(hb.age_sec) : ''
  return ['盒子心跳：' + proc, log, beat].filter(Boolean).join(' · ')
}

function heartbeatAgeText(sec) {
  const s = Math.max(0, Math.round(Number(sec) || 0))
  if (s < 120) return s + ' 秒前'
  const m = Math.round(s / 60)
  if (m < 120) return m + ' 分钟前'
  return Math.round(m / 60) + ' 小时前'
}

export default function CarrierUpdatePanel({ carrier, heartbeat }) {
  const [busy, setBusy] = useState(false)
  const [msg, setMsg] = useState('')
  const [failed, setFailed] = useState(false)
  // §PARAMS-AUDIT：烘参 diff 是纯只读观测腿——拉不到就整行显示「读数未知」，
  // 绝不弹错、绝不停轮询、绝不拖累同卡的版本/回执读数（§OBS-GUARD 同口径）。
  const [paramsDiff, setParamsDiff] = useState(null)
  const [diffOpen, setDiffOpen] = useState(false)
  // §WIRING-C 强制刷新实盘账的独立态：它不依赖载体版本 ready（强刷与换版互不相干），
  // 也不许复用更新载体的 busy/msg（否则一次点击的结论会被另一次覆盖）。
  const [forceBusy, setForceBusy] = useState(false)
  const [forceMsg, setForceMsg] = useState('')
  const [forceFailed, setForceFailed] = useState(false)

  // §PARAMS-AUDIT：挂载时拉一次（只读；失败静默降级为空态）。
  // 不跟随 60s 轮询是因为这块面板只在 Dashboard 打开时渲染，重开即重拉，够新鲜。
  useEffect(() => {
    let alive = true
    fetchCarrierParamsDiff()
      .then((d) => { if (alive) setParamsDiff(d || null) })
      .catch(() => { if (alive) setParamsDiff(null) })
    return () => { alive = false }
  }, [])

  const known = !!(carrier && carrier.known)
  const state = carrier && carrier.request_state ? carrier.request_state : 'unknown'
  const ready = !!(carrier && carrier.desired_ready)
  const want = (carrier && carrier.strategy_version) || ''
  const installed = carrier && carrier.installed ? carrier.installed.strategy_version : ''
  const matches = carrier ? carrier.installed_matches_desired : null
  const lastAck = carrier && carrier.last_ack ? carrier.last_ack.strategy_version : ''

  // 只有"清单读得出 + 期望段填齐 + 当前不是 pending + 显式持 trading_admin 位"才允许再点一次。
  // pending 期间重复点击只会把 requested_at 刷成新时刻，回执归因反而变模糊；
  // 权限那一闸与后端 strictPermMiddleware(PermTradingAdmin) 同源——读面开着、控制面按位关着。
  const canTrade = canStrict('trading_admin')
  const canClick = known && ready && state !== 'pending' && !busy && canTrade

  async function onClick() {
    if (!canClick) return
    setBusy(true)
    setMsg('')
    setFailed(false)
    try {
      await requestCarrierUpdate()
      // 只报"已排队"，不报"已更新"：真正落盘在物理机那一侧，见文件头边界 ②。
      setMsg('已置为待更新，等物理机下一次轮询；装机结果看最近回执')
    } catch (err) {
      setFailed(true)
      setMsg('触发失败：' + (err && err.message ? err.message : '请求未成功'))
    } finally {
      setBusy(false)
    }
  }

  // 强制刷新实盘账：与"更新载体"不同，它不需要清单 desired_ready（强发当前账与装哪版无关），
  // 只要求登录者持 trading_admin（与后端 strictPermMiddleware 同源）。点一次登记一次意图，
  // 盒子下次轮询读到即跑 report_uplink --force 把当前持仓/可用余额再报一次。
  const canForce = canTrade && !forceBusy
  async function onForce() {
    if (!canForce) return
    setForceBusy(true)
    setForceMsg('')
    setForceFailed(false)
    try {
      await requestCarrierForceReport()
      setForceMsg('已登记强制刷新，等物理机下一次轮询把当前账再报一次（不是此刻已刷新）')
    } catch (err) {
      setForceFailed(true)
      setForceMsg('强刷登记失败：' + (err && err.message ? err.message : '请求未成功'))
    } finally {
      setForceBusy(false)
    }
  }

  return (
    <div data-testid="carrier-panel" style={{ marginTop: 8 }}>
      <span>载体更新：</span>
      <Tag size="small" theme={failed ? 'danger' : (state === 'acked' ? 'success' : 'default')}>
        {carrierStateText(state, known)}
      </Tag>
      <span data-testid="carrier-want" style={{ marginLeft: 8 }}>
        期望版 {want || '未提供'}
      </span>
      <span data-testid="carrier-installed" style={{ marginLeft: 8 }}>
        在跑 {installed || '暂无回报'}
      </span>
      {matches === false && (
        <span data-testid="carrier-mismatch" style={{ marginLeft: 8, color: '#d54941' }}>
          装的不等于跑的：等盒子回执或人工核版本
        </span>
      )}
      {!!lastAck && <span style={{ marginLeft: 8 }}>最近回执版 {lastAck}</span>}
      {/* §BOX-HEARTBEAT：盒子活没活的一行只读读数（进程三态 / 策略日志年龄 / 心跳年龄）。 */}
      <div data-testid="box-heartbeat" style={{ marginTop: 4 }}>{boxHeartbeatText(heartbeat)}</div>
      {/* §PARAMS-AUDIT（ITEM-①）：本次烘焙动了哪几个 params 键。三态如实（unknown ≠ 零变更），
          逐键明细折叠在「展开」后面——同卡的主问题只有一个：装机到底落没落地。 */}
      <div data-testid="carrier-params-diff" style={{ marginTop: 4 }}>
        <span>{paramsDiffSummary(paramsDiff)}</span>
        {paramsDiff && paramsDiff.available === true && (
          <Button tag="button" size="small" variant="text" style={{ marginLeft: 6 }}
            onClick={() => setDiffOpen((v) => !v)}>
            {diffOpen ? '收起' : '展开'}
          </Button>
        )}
        {diffOpen && paramsDiff && paramsDiff.available === true && (
          <div data-testid="carrier-params-diff-detail" style={{ marginTop: 4, fontSize: 12, color: 'var(--app-text-2)' }}>
            {(paramsDiff.changed || []).length === 0 ? (
              <div>本版没有改动已有键（只有新增/删除，见下方计数）</div>
            ) : (
              (paramsDiff.changed || []).map((c, i) => (
                <div key={(c && c.key) || i}>
                  {(c && c.key) || '—'}：{String((c && c.old))} → {String((c && c.new))}
                  {(c && c.source) ? '（' + c.source + '）' : ''}
                </div>
              ))
            )}
            <div>新增 {Number(paramsDiff.added && paramsDiff.added.length) || 0} 键 / 删除 {Number(paramsDiff.removed && paramsDiff.removed.length) || 0} 键</div>
          </div>
        )}
      </div>
      {/* tag="button" 是刻意的：TDesign 的 Button 在 disabled 时默认降级成 <div>——
          禁用的触发器就查无此钮（role 缺失），既骗过探针也骗过读屏用户。
          禁用态必须是**真实可发现的 disabled <button>**（用例锁的就是 getByRole('button').disabled）。 */}
      <Button tag="button" size="small" disabled={!canClick} loading={busy} onClick={onClick} style={{ marginLeft: 8 }}>
        更新载体
      </Button>
      {/* §WIRING-C 强制刷新实盘账：手动 App 卖出后盒端不触发回报，点它逼物理机把当前
          持仓/可用余额再发一次覆盖云端。禁用态同样要真实可发现的 disabled <button>。 */}
      <Button tag="button" size="small" variant="outline" data-testid="carrier-force-report"
        disabled={!canForce} loading={forceBusy} onClick={onForce} style={{ marginLeft: 8 }}>
        强制刷新实盘账
      </Button>
      {!!forceMsg && (
        <div data-testid="carrier-force-msg" style={{ marginTop: 4, color: forceFailed ? '#d54941' : undefined }}>{forceMsg}</div>
      )}
      {!!msg && (
        <div data-testid="carrier-msg" style={{ marginTop: 4, color: failed ? '#d54941' : undefined }}>{msg}</div>
      )}
    </div>
  )
}
