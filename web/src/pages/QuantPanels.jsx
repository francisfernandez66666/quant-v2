// ── 量化交易页渲染片段（自 Quant.jsx 拆出；保持 data-testid 与业务语义不变） ──
import React from 'react'
import { toggleShort } from '../api/index.js' // 静态具名导入：不再把整个 api 命名空间塞进 deps（避免打包整份命名空间对象）

export function renderExecForm(p) {
  const { ADMIN_ONLY_HINT, Button, Form, Input, MessagePlugin, Tag, ToggleSw, forbidden, forbiddenHintProps, form, loadErr, saveAutoSell, saveExec, saveGoldLive, saveMode, savePriceType, saveSwitches, saving, segBtn, segBtnForbiddenPatch, setFormUser, setShortEnabled, setTokenInput, shortEnabled, shortPoolOn, syncing, tokenInput } = p
    // 实盘总开关：启用/停用实盘链路
    const masterSwitch = (
      <Form.FormItem label="实盘总开关">
        {syncing ? (
          <span style={{ fontSize: 13, color: 'var(--app-muted-2)' }}>同步中…</span>
        ) : (
          <ToggleSw checked={form.enabled} disabled={forbidden} onChange={(v) => { setFormUser({ ...form, enabled: v }); saveSwitches(v) }} />
        )}
        {/* 同步状态指示：红=加载失败（当前展示本地缓存），绿=已同步服务器 */}
        <span style={{ color: loadErr ? 'var(--app-up)' : 'var(--app-down)', fontSize: 11, marginLeft: 10 }}>
          {loadErr ? '⚠ 未同步服务器（下方为本地缓存，非真实状态）' : '已同步服务器 ✓'}
        </span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10, display: 'block', marginTop: 4 }}>
          关闭后引擎不再向网关传递任何信号/建议（纸面盘不受影响）
        </span>
      </Form.FormItem>
    )
    // §GOLD-ACCOUNT-SWITCH：黄金 ETF 实盘开关（账号级）。
    // 关键：只回显开关不够——两把锁的与必须同时可见，否则运营者开了开关却以为已放行。
    // 白名单由平台运营者在 /api/config/runtime 写入，本页只读展示，绝不提供越权入口。
    const goldSwitch = (
      <Form.FormItem label="黄金 ETF 实盘">
        <ToggleSw
          checked={!!form.gold_live_enabled}
          disabled={forbidden || syncing}
          onChange={(v) => saveGoldLive(v)}
        />
        <Tag theme={form.gold_live_approved ? 'success' : 'default'} variant="light-outline" style={{ marginLeft: 10 }}>
          {form.gold_live_approved ? '平台白名单已批' : '平台白名单未批'}
        </Tag>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, display: 'block', marginTop: 4 }}>
          两把锁同时打开才放行黄金 ETF 实盘：本账号开关 + 平台白名单（后者仅平台运营者可改）。
          未放行时黄金信号只进模拟盘与消息，不进真实委托。
        </span>
      </Form.FormItem>
    )
    // 执行模式：手动确认（每单前端确认）或全自动（信号直接下单）
    const execMode = (
      <Form.FormItem label="执行模式">
        <span style={{ ...segBtn(form.mode === 'manual'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => saveMode('manual')}>手动确认</span>
        <span style={{ ...segBtn(form.mode === 'auto'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => saveMode('auto')}>全自动</span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>点击立即生效并保存；手动=每单前端确认；自动=信号直接下单</span>
      </Form.FormItem>
    )
    // 委托价格：对手价（市价）或限价
    const priceType = (
      <Form.FormItem label="委托价格">
        <span style={{ ...segBtn(form.price_type === 'market'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => savePriceType('market')}>对手价</span>
        <span style={{ ...segBtn(form.price_type === 'limit'), ...segBtnForbiddenPatch }} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => savePriceType('limit')}>限价</span>
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>点击立即生效并保存</span>
      </Form.FormItem>
    )
    // 自动卖出：自动模式下止损/清仓级建议自动全仓卖出
    const autoSell = (
      <Form.FormItem label="自动卖出">
        <ToggleSw checked={form.auto_sell} disabled={forbidden} onChange={(v) => { setFormUser({ ...form, auto_sell: v }); saveAutoSell(v) }} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>自动模式下止损/清仓级建议自动全仓卖出；止盈/减仓保持提醒</span>
      </Form.FormItem>
    )
    // §SHORT-4 做空战法自动卖出状态（决策②⑤）：开关与顶部全局做空开关同源；
    // 状态行提示触发条件（全自动+自动卖出）与模拟盘融券池开设情况。
    // English: §SHORT-4 bear-tactic auto-sell status — same source as the global short toggle;
    // shows the live execution gate (auto mode + auto_sell) and the paper margin-short pool state.
    const shortTactics = (
      <Form.FormItem label="做空战法">
        <ToggleSw checked={shortEnabled} onChange={async (v) => {
          try {
            const r = await toggleShort(v)
            setShortEnabled(!!r.short_enabled)
            MessagePlugin.success(r.short_enabled ? '做空已开启' : '做空已关闭')
          } catch (_) { MessagePlugin.error('做空开关切换失败') }
        }} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>
          持有个股命中做空战法（高位滞涨/放量破位/龙头断板/利好兑现砸盘）自动卖出
          {form.mode === 'auto' && form.auto_sell ? '（当前满足：全自动+自动卖出）' : '（需「全自动 + 自动卖出」才代执行，否则 P1 强提醒手动处理）'}
          {shortPoolOn ? '；模拟盘融券池已开设' : ''}
        </span>
      </Form.FormItem>
    )
    // 心跳超时：连续失联超过该值触发熔断暂停下单（30-3600秒）
    const heartbeat = (
      <Form.FormItem label="心跳超时(秒)">
        <Input style={{ width: 140 }} type="number" value={form.miss_heartbeat_sec} min={30} max={3600}
          onChange={(v) => setFormUser({ ...form, miss_heartbeat_sec: parseInt(v, 10) })} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>连续失联超过该值触发熔断暂停下单（30-3600）</span>
      </Form.FormItem>
    )
    // 网关地址配置
    const gatewayUrl = (
      <Form.FormItem label="网关地址">
        <Input style={{ flex: 1, minWidth: 240 }} value={form.gateway_url} placeholder="http://<网关主机>:8789"
          onChange={(v) => setFormUser({ ...form, gateway_url: v })} />
      </Form.FormItem>
    )
    // 鉴权Token配置：显示为脱敏形态，留空保持原值
    const tokenConfig = (
      <Form.FormItem label="鉴权Token">
        <Input style={{ flex: 1, minWidth: 240 }} type="password" value={tokenInput} placeholder={form.token_masked || '未设置'}
          onChange={(v) => setTokenInput(v)} />
        <span style={{ color: 'var(--app-text-2)', fontSize: 11, marginLeft: 10 }}>显示为脱敏形态；留空表示保持原值不变</span>
      </Form.FormItem>
    )
    // 保存按钮
    const saveBtn = (
      <Form.FormItem>
        <Button theme="primary" onClick={saveExec} loading={saving} {...forbiddenHintProps}>保存网关参数</Button>
      </Form.FormItem>
    )
    return (
      <Form labelWidth={120} labelAlign="right">
        {/* 表单字段：主开关/执行模式/价格类型/自动卖出/心跳/网关URL/Token/保存 */}
        {masterSwitch}
        {goldSwitch}
        {execMode}
        {priceType}
        {autoSell}
        {shortTactics}
        {heartbeat}
        {gatewayUrl}
        {tokenConfig}
        {saveBtn}
      </Form>
    )
  }

export function renderPositionDiscipline(p) {
  const { Input, form, setFormUser } = p
    // 最大持仓数：1-50，双端校验
    const maxPos = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>最大持仓数</label>
        <Input type="number" value={form.max_positions} min={1} max={50} onChange={(v) => setFormUser({ ...form, max_positions: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>1-50，双端校验；默认 budget_mode=dynamic 下不生效；把本账号口径切回 legacy 才生效</span>
      </div>
    )
    // 单票金额：每次买入投入金额
    const fixedAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单票金额(元)</label>
        <Input type="number" value={form.fixed_amount} min={0} step={500} onChange={(v) => setFormUser({ ...form, fixed_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>默认 budget_mode=dynamic 下由总资产×动态缩放决定；切回 legacy 才按固定金额</span>
      </div>
    )
    // 初始资金：用于仓位约束预检
    const initCap = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>初始资金(元)</label>
        <Input type="number" value={form.initial_capital} min={0} step={10000} onChange={(v) => setFormUser({ ...form, initial_capital: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>用于仓位约束预检</span>
      </div>
    )
    // 单日买入笔数上限：0=不设限，按当日【已成交】笔数计（2026-09-18 口径修正：未成交/被废的报单不占额度）
    const dailyBuys = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单日买入笔数上限</label>
        <Input type="number" value={form.daily_max_buys} min={0} onChange={(v) => setFormUser({ ...form, daily_max_buys: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=不设限，按当日已成交笔数计；默认 dynamic 下不生效；切回 legacy 才生效</span>
      </div>
    )
    // 单日买入预算：0=不设限，超出拒绝新买入
    const dailyBudget = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单日买入预算(元)</label>
        <Input type="number" value={form.daily_budget_amount} min={0} step={10000} onChange={(v) => setFormUser({ ...form, daily_budget_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=不设限；默认 dynamic 下不生效；切回 legacy 才生效</span>
      </div>
    )
    // §AUDIT-PM 2026-09-15 单笔金额绝对帽：0=关，手动/自动单统一封顶（保存即生效，不等开关队列）
    const maxOrderAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单笔金额绝对帽(元)</label>
        <Input type="number" value={form.max_order_amount} min={0} step={10000} onChange={(v) => setFormUser({ ...form, max_order_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=关；买卖双向封顶，防胖手误</span>
      </div>
    )
    // owner 2026-10-12 裁决：最低买入价闸——现价低于该值的杂毛股不做自动买入
    const minBuyPrice = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>最低买入价(元)</label>
        <Input type="number" value={form.min_buy_price} step={1} onChange={(v) => setFormUser({ ...form, min_buy_price: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认5元；负数=关闭本闸；杂毛低价股不买</span>
      </div>
    )
    // owner 2026-10-12 裁决：单笔最低成交额闸——股价×最终股数低于该值的碎单不做自动买入
    const minOrderAmt = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>单笔最低成交额(元)</label>
        <Input type="number" value={form.min_order_amount} step={500} onChange={(v) => setFormUser({ ...form, min_order_amount: parseFloat(v) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认5000元；负数=关闭；默认 dynamic 下不再拒买；切回 legacy 才恢复该闸</span>
      </div>
    )
    // owner 2026-10-12 裁决：卖出延持次数上限——止损触线后战法喊买最多延持这么多次
    const maxExtends = (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
        <label style={{ fontSize: 12, color: 'var(--app-faint)' }}>卖出延持上限(次)</label>
        <Input type="number" value={form.max_extends} min={-1} step={1} onChange={(v) => setFormUser({ ...form, max_extends: parseInt(v, 10) })} />
        <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>0=默认2次；负数=不设上限；超限按无信号处置</span>
      </div>
    )
    return (
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(200px, 1fr))', gap: 12 }}>
        {/* 仓位纪律字段：最大持仓/单票金额/初始资金/日买笔数/日预算/单笔绝对帽/两把买入闸/延持上限 */}
        {maxPos}
        {fixedAmt}
        {initCap}
        {dailyBuys}
        {dailyBudget}
        {maxOrderAmt}
        {minBuyPrice}
        {minOrderAmt}
        {maxExtends}
      </div>
    )
  }

export function renderStrategyGroups(p) {
  const { Input, ToggleSw, allocInput, amountsInput, markStrategyDirty, setAllocInput, setAmountsInput, setStrategyOn, strategyGroups, strategyOn } = p
    if (strategyGroups.length === 0) {
      return <div style={{ color: 'var(--app-text-2)', fontSize: 13, padding: '8px 2px' }}>暂无可用战法</div>
    }
    // 渲染单个战法组：标题 + 战法项列表
    function renderGroup(grp) {
      // 战法组标题：蓝色左边框 + 类型名称
      const groupTitle = (
        <div style={{ fontSize: 13, fontWeight: 700, color: 'var(--td-brand-color)', margin: '4px 0 6px', paddingLeft: 4, borderLeft: '3px solid #1d4ed8' }}>
          {grp.label}
        </div>
      )
      // 渲染单个战法项：名称+ID、自定义金额输入、日预算分配输入、准入开关
      function renderItem(s) {
        return (
          <div key={s.id} style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, padding: '9px 4px', borderBottom: '1px solid #ededed' }}>
            {/* 战法名称+ID */}
            <div>
              <div style={{ fontSize: 13, color: 'var(--app-text)' }}>
                {s.name}
                {s.carrier_supported === false && (
                  <span data-testid="strategy-carrier-unsupported"
                        title="载体（QMT 内置策略）未实现该战法：开关只影响云端模拟盘，盒上不会下单"
                        style={{ marginLeft: 6, fontSize: 10, padding: '1px 5px',
                                 borderRadius: 3, background: '#fff4e5', color: '#a15c00' }}>
                    载体未支持
                  </span>
                )}
              </div>
              <div style={{ fontFamily: 'monospace', fontSize: 11, color: 'var(--app-text-2)', marginTop: 2 }}>{s.id}</div>
            </div>
            {/* 金额输入+日预算分配输入+开关：单次金额、日预算上限、开关控制准入状态 */}
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, flex: 1, justifyContent: 'flex-end' }}>
              <Input style={{ width: 80 }} type="number" min={0} step={500} value={amountsInput[s.id] ?? ''} placeholder="全局"
                onChange={(v) => setAmountsInput({ ...amountsInput, [s.id]: v })} />
              <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>元/次</span>
              <Input style={{ width: 80 }} type="number" min={0} step={1000} value={allocInput[s.id] ?? ''} placeholder="不限"
                onChange={(v) => setAllocInput({ ...allocInput, [s.id]: v })} />
              <span style={{ fontSize: 10, color: 'var(--app-text-2)' }}>元/日</span>
              <ToggleSw checked={!!strategyOn[s.id]} onChange={(v) => { setStrategyOn({ ...strategyOn, [s.id]: v }); markStrategyDirty() }} />
            </div>
          </div>
        )
      }
      return (
        <div key={grp.kind} style={{ marginBottom: 14 }}>
          {groupTitle}
          {/* 渲染该分组下所有策略项（含开关/阈值/手续费配置） */}
          {grp.items.map(renderItem)}
        </div>
      )
    }
    return strategyGroups.map(renderGroup)
  }

export function renderSummaryCards(p) {
  const { fmtMoney, pnlColor, trades } = p
    // 总盈亏指标卡
    const totalPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.total_pnl) }}>{fmtMoney(trades.summary.total_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>总盈亏</div>
      </div>
    )
    // 已实现盈亏指标卡
    const realizedPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.realized_pnl) }}>{fmtMoney(trades.summary.realized_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>已实现</div>
      </div>
    )
    // 浮动盈亏指标卡
    const unrealizedPnl = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: pnlColor(trades.summary.unrealized_pnl) }}>{fmtMoney(trades.summary.unrealized_pnl)}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>浮动盈亏</div>
      </div>
    )
    // 成交笔数指标卡
    const tradeCount = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: 'var(--app-text)' }}>{trades.summary.trade_count}</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>成交笔数</div>
      </div>
    )
    // 卖出胜负统计卡
    const winLoss = (
      <div style={{ background: 'var(--app-surface-2)', borderRadius: 8, padding: 10, textAlign: 'center', border: '1px solid #eef0f3' }}>
        <div style={{ fontSize: 18, fontWeight: 700, fontFamily: 'monospace', color: 'var(--app-text)' }}>{trades.summary.wins}胜 / {trades.summary.losses}负</div>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 3 }}>卖出胜负</div>
      </div>
    )
    return (
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(120px, 1fr))', gap: 10, marginBottom: 12 }}>
        {totalPnl}
        {realizedPnl}
        {unrealizedPnl}
        {tradeCount}
        {winLoss}
      </div>
    )
  }

export function renderTCA(p) {
  const { trades } = p
    const tca = trades && trades.tca
    if (!tca) return null
    // 买卖滑点用带符号的 bp 文案；undefined/null 一律「—」。
    const bpCell = (v) => (v == null ? '—' : `${v >= 0 ? '+' : ''}${Number(v).toFixed(2)} bp`)
    const secCell = (v) => (v == null ? '—' : `${Number(v).toFixed(1)} s`)
    return (
      // TDesign Card 不透传 data-*，用原生 div 承载 testid（e2e/用例定位锚）。
      <div data-testid="qmt-tca" style={{ marginBottom: 12, padding: 10, borderRadius: 8, border: '1px solid #eef0f3', background: 'var(--app-surface-2)' }}>
        <div style={{ fontSize: 12, fontWeight: 600, marginBottom: 6 }}>
          今日成交质量（TCA）· 买 {tca.buys ?? 0} 笔 / 卖 {tca.sells ?? 0} 笔 · 参与 {tca.priced ?? 0} 笔{tca.skipped ? ` · 缺信号价跳过 ${tca.skipped} 笔` : ''}
        </div>
        {tca.priced ? (
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(130px, 1fr))', gap: 8, fontSize: 12 }}>
            <div>买入滑点中位：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.buy_med_bps)}</b></div>
            <div>买入滑点 P90：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.buy_p90_bps)}</b></div>
            <div>卖出滑点中位：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.sell_med_bps)}</b></div>
            <div>卖出滑点 P90：<b style={{ fontFamily: 'monospace' }}>{bpCell(tca.sell_p90_bps)}</b></div>
            <div>信号→成交延迟中位：<b style={{ fontFamily: 'monospace' }}>{secCell(tca.median_latency_s)}</b></div>
          </div>
        ) : (
          // 无可用样本：明确说是"没读数"而不是"0 滑点"（与后端指针缺席口径一致）。
          <div style={{ fontSize: 12, color: 'var(--app-text-2)' }}>今日无可用信号价样本——成交缺少信号价，TCA 暂不计算（不代表 0 滑点）</div>
        )}
      </div>
    )
  }

export function renderChainStatusCard(p) {
  const { ADMIN_ONLY_HINT, Button, Card, ExternalBrainTag, Tag, broker, forbidden, halted, killBusy, liveReadsAllowed, operatorHint, operatorOnly, state, switchBrokerTo, switchingBroker, toggleKillSwitch } = p
    // 首轮轮询未到达：state 为 null，显示占位避免读取未定义字段
    if (!state) {
      return (
        <Card title="链路状态" style={{ marginBottom: 14 }}>
          <span style={{ fontSize: 13, color: 'var(--app-muted-2)' }}>链路状态加载中…（§0926E2E-17A：SSE 事件驱动 + 60s 兜底轮询）</span>
        </Card>
      )
    }
    // 单行信息条目：固定宽标签 + 值（用函数返回 JSX，避免在渲染函数内定义组件导致子树反复重挂载）
    const row = (k, node) => (
      <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8, padding: '7px 0', borderBottom: '1px solid var(--app-border)', fontSize: 13 }}>
        <span style={{ width: 92, flexShrink: 0, color: 'var(--app-text-2)' }}>{k}</span>
        <span style={{ flex: 1, minWidth: 0, wordBreak: 'break-all' }}>{node}</span>
      </div>
    )
    // 运行模式中文标签（auto/manual，未知值原样展示）
    const modeLabel = state.mode === 'auto' ? '全自动' : (state.mode === 'manual' ? '手动确认' : (state.mode || '—'))
    // 熔断：已熔断展示红 Tag + 原因/时间，正常展示绿 Tag
    const breaker = state.tripped ? (
      <>
        <Tag theme="danger">已熔断</Tag>
        <span style={{ fontSize: 12, color: 'var(--app-up)', marginLeft: 8 }}>
          {state.trip_reason || '原因未知'}{state.trip_at ? `（${state.trip_at}）` : ''}
        </span>
      </>
    ) : <Tag theme="success">正常</Tag>
    // 下行探测（quant→gateway 连通性）：在线态 + 延迟 + 最近探测时间。
    // 零值时间戳（0001-…/缺失）= 引擎自启动还没探过测（探测只在连续竞价窗口跑，
    // 见 scoring_loop pushRealAdvice 的 IsContinuousTrade 门——桥心跳由 QMT tick 驱动，
    // 盘前/竞价/午休静默属正常，计入失联会每天误熔）——休市属正常，
    // 不能报"失联"（与真断线告警混淆）。
    const probeNever = !state.last_probe_at || String(state.last_probe_at).startsWith('0001-')
    const probe = (
      <span style={{ fontSize: 12 }}>
        {probeNever
          ? <Tag theme="default" title="下行探测仅在连续竞价时段（9:30-11:30 / 13:00-14:57）运行；休市/刚重启后无探测记录属正常">休市未探测</Tag>
          : (state.last_probe_ok ? <Tag theme="success">连通</Tag> : <Tag theme="danger">失联</Tag>)}
        {!probeNever && typeof state.last_latency_ms === 'number' ? <span style={{ marginLeft: 8 }}>延迟 {state.last_latency_ms}ms</span> : null}
        {!probeNever && state.last_probe_at ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>· {state.last_probe_at}</span> : null}
      </span>
    )
    // 上行回报（gateway→quant 心跳/成交回执）新鲜度
    const report = state.last_report_at ? (
      <span style={{ fontSize: 12 }}>
        最近 {state.last_report_at}
        {state.last_report_kind ? <span style={{ color: 'var(--app-text-2)' }}>（{state.last_report_kind}）</span> : null}
      </span>
    ) : <span style={{ fontSize: 12, color: 'var(--app-text-2)' }}>暂无回报（非交易时段属正常）</span>
    // §QMT-DUAL 执行路径：双通道在线态 + active 高亮 + 切换按钮（switchBrokerTo 内含二次确认，防误切）
    const active = broker && broker.broker === 'queued' ? 'queued' : 'xt'
    const path = (
      <span style={{ fontSize: 12, display: 'inline-flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
        <Tag theme={active === 'xt' ? 'primary' : 'default'}>miniQMT兼容{broker && broker.xt_connected ? ' ●' : ' ○'}</Tag>
        <Tag theme={active === 'queued' ? 'primary' : 'default'}>QMT桥兜底{broker && broker.queued_connected ? ' ●' : ' ○'}</Tag>
        <Button size="xs" variant="outline" theme="warning" loading={switchingBroker} disabled={active === 'xt' || forbidden || operatorOnly} title={forbidden ? ADMIN_ONLY_HINT : (operatorOnly ? operatorHint : undefined)} onClick={() => switchBrokerTo('xt')}>切到 miniQMT</Button>
        <Button size="xs" variant="outline" theme="warning" loading={switchingBroker} disabled={active === 'queued' || forbidden || operatorOnly} title={forbidden ? ADMIN_ONLY_HINT : (operatorOnly ? operatorHint : undefined)} onClick={() => switchBrokerTo('queued')}>切到 QMT桥</Button>
        <span style={{ color: 'var(--app-text-2)' }}>当前：{active === 'queued' ? 'QMT桥兜底' : 'miniQMT兼容'}</span>
        {/* §LEG-CONTRACT-GATE 读面上屏（11-03）：契约三读数是指纹门禁的"报"那一半——
            朋友只持 quant_trade 时，"我这台腿是不是只报不接单"只能从这里看见。
            三态必须各给一句：键缺席=这版网关没发这个字段（**不许**当成"契约没问题"，
            §0925EVE-W3-E 的"读不到不装已知"），false=只拒 /order /cancel 不碰健康线与熔断。 */}
        {broker && broker.ok === true && (broker.contract_ok === true
          ? <Tag theme="success">契约相符{broker.gateway_version ? `（${broker.gateway_version}）` : ''}</Tag>
          : broker.contract_ok === false
            ? <Tag theme="danger">契约不符：只报不接单，需升版后重启</Tag>
            : <Tag theme="default">契约未上报（该网关未发此字段）</Tag>)}
      </span>
    )
    return (
      <Card title="链路状态" style={{ marginBottom: 14 }}>
        {/* 实盘链路行：启用态 + 运行模式 */}
        {row('实盘链路', <>
          {state.enabled ? <Tag theme="success">已启用</Tag> : <Tag theme="default">未启用</Tag>}
          <span style={{ fontSize: 12, color: 'var(--app-text-2)', marginLeft: 8 }}>模式：{modeLabel}</span>
          {/* §EXT-BRAIN-1104：外脑档位贴在实盘链路行（紧跟上面的启用态与下面的熔断行）。
              它和熔断是两件事——熔断=钱的安全闸，外脑=引擎还有没有手——但值班要能一眼分开，
              所以不复用 breaker 那句。档 0/1（没配网关 / 通道正常）时组件返回 null，
              健康态一行字都不多，今天这条行的渲染形状不变。 */}
          <span style={{ marginLeft: 8 }}><ExternalBrainTag code={state.external_brain} /></span>
        </>)}
        {/* 网关地址行：广州单机网关 URL */}
        {row('网关地址', state.gateway_url || '—')}
        {/* 熔断行：健康探测触发的自动熔断（与 kill-switch 人工紧急停止相互独立） */}
        {row('熔断', breaker)}
        {/* §M12-A（2026-09-22）资金三态横幅：口径不可得（对账回报超30分钟/未接账本）时自动买入
            已 fail-close 暂停——不提示的话运维侧只会看到"没有买入"，容易误判成没有信号。
            English: §M12-A banner — auto-buy is fail-closed while the cash basis is stale/unknown. */}
        {/* §MANUAL-SYNC（2026-10-28）资金快照行：恒显示最近值与快照时刻——资金/持仓已 10s 一采，
            只给「过期」横幅会让「没变化」与「没更新」分不清；cash_at 为空（未接账本/读失败）时不出时刻。
            English: always render the cash basis with its snapshot timestamp so a static value is not
            mistaken for a stalled feed; cash_at is omitted when the ledger is unavailable. */}
        {row('可用资金', <span style={{ fontSize: 12 }}>
          {state.cash_stale ? <Tag theme="warning">口径不可得</Tag> : null}
          <span style={{ marginLeft: 8, color: 'var(--app-up)' }}>{Number(state.cash || 0).toFixed(2)}</span>
          {state.cash_stale
            ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>对账回报过期，自动买入已暂停（手动下单不受影响）</span>
            : null}
          {state.cash_at
            ? <span style={{ marginLeft: 8, color: 'var(--app-text-2)' }}>快照 {String(state.cash_at).slice(11, 19)}</span>
            : null}
        </span>)}
        {/* §U-2 kill-switch（人工紧急停止）状态与入口：置位=拒绝一切新单+撤销在途委托，立即生效 */}
        {row('紧急停止', <>
          {halted ? <Tag theme="danger">已置位</Tag> : <Tag theme="success">未启用</Tag>}
          <Button
            size="xs" variant="outline"
            theme={halted ? 'success' : 'danger'}
            loading={killBusy}
            disabled={forbidden}
            title={forbidden ? ADMIN_ONLY_HINT : undefined}
            onClick={toggleKillSwitch}
            style={{ marginLeft: 10, ...(forbidden ? { opacity: 0.5, cursor: 'not-allowed' } : {}) }}
          >
            {halted ? '解除停止' : '紧急停止'}
          </Button>
          <span style={{ fontSize: 11, color: 'var(--app-text-2)', marginLeft: 8 }}>
            {halted ? '当前拒绝一切下单（自动+手动）' : '立即拒绝一切新下单并对在途未成交委托发出撤单请求（待交易所确认）'}
          </span>
        </>)}
        {row('下行探测', probe)}
        {row('上行回报', report)}
        {/* §FRIEND-LEG-READ（11-03 owner 裁）：这一行改成**按 liveReadsAllowed 渲染**——
            GET /api/qmt/broker 已对 quant_trade 开放（它按请求者取自己那台网关），朋友需要看得见
            自己的通道态与契约读数。批5 那版整行隐藏是当时权限面下的正确取舍（读不到还画"○○"
            就是编造），不是缺陷。切换按钮仍锁 trading_admin：disabled + operatorHint。 */}
        {liveReadsAllowed() && row('执行路径', path)}
      </Card>
    )
  }

export function renderOrdersCard(p) {
  const { ADMIN_ONLY_HINT, Button, CANCELABLE, Card, PagedTable, Tag, cancelOrder, cancelTraceText, closeRecon, closeReconErr, forbidden, loadOrders, operatorOnly, orderTagTheme, orders, ordersError, qmtWindows } = p
    const cols = [
      { colKey: 'order_id', title: '委托号', width: 140, cell: ({ row }) => (
        <span style={{ fontSize: 12 }}>
          {row.order_id}
          {/* §MANUAL-SYNC：券商 App 手动单以 ext:<委托号> 落账（网关从柜台委托表同步），
              标记出来避免和系统单混淆；例行自动撤单不碰它们，紧急停止仍会全撤。 */}
          {/* §G-2（2026-12-16）：过渡口径——「手动」只标"ext: 且备注里反解不出战法标签"的行
              （载体单同样是 ext:，但 signal_label 非空时不再被误标成手动）；真判据是导出里的
              「委托来源」字段，留给下一批动信封契约时做。 */}
          {String(row.signal_id || '').startsWith('ext:') && !row.signal_label
            ? <Tag size="small" theme="warning" style={{ marginLeft: 4 }}>手动</Tag>
            : null}
          {/* §SUBSCRIPTION（2026-11-01 裁决 7）：申购类委托行**要能看见，不隐藏**，只标注。
              券商 App 里的新股/新债申购也会被列进当日委托表（qty/price 常为 0），
              标出来是为了"这行不是系统漏撤的在途单"，而不是把它藏起来。
              标注来自后端派生（订阅开关打开后才有该字段），前端不自己猜代码段。 */}
          {row.subscription
            ? <Tag size="small" theme="default" style={{ marginLeft: 4 }} title={`判定依据：${row.subscription_reason || 'only-segment'}`}>申购</Tag>
            : null}
        </span>
      ) },
      { colKey: 'code', title: '代码', width: 100 },
      { colKey: 'side', title: '方向', width: 70, cell: ({ row }) => <span style={{ color: row.side === '买入' ? 'var(--app-up)' : 'var(--app-down)' }}>{row.side}</span> },
      // §ORDER-ATTR（2026-12-16）：战法列——有标签直接显示；ext: 无标签＝备注里没有可反解短码
      // （显示「未捕获」）；其余（sys 占位键解析不出战法）显示「—」，不猜不伪造。
      { colKey: 'signal_label', title: '战法', width: 110, cell: ({ row }) => {
        const lbl = row.signal_label || ''
        if (lbl) return <span style={{ fontSize: 12 }}>{lbl}</span>
        return String(row.signal_id || '').startsWith('ext:')
          ? <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }} title="委托备注里没有可反解的战法短码">未捕获</span>
          : <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }}>—</span>
      } },
      { colKey: 'price', title: '价格', width: 80 },
      { colKey: 'qty', title: '数量', width: 70 },
      { colKey: 'status', title: '状态', width: 90, cell: ({ row }) => (
        // §CANCEL-STATE：撤单中/已报待撤/部成待撤带「撤单请求」留痕提示（title 属性）
        <Tag size="small" theme={orderTagTheme(row.status)} title={cancelTraceText(row) || undefined}>{row.status}</Tag>
      ) },
      { colKey: 'created_at', title: '时间', width: 130, cell: ({ row }) => <span style={{ fontSize: 12 }}>{(row.created_at || '').replace('T', ' ').slice(5, 19)}</span> },
      {
        // 操作列：仅在可撤状态（CANCELABLE）显示撤单按钮，终态显示占位"—"
        // §SUBSCRIPTION：申购登记行不显示撤单按钮——后端护栏（缺省关）本来就不会对它发撤单，
        // 按钮能点而请求必被柜台拒，那是"UI 承诺了后端不兑现"的形状。护栏开相关闭同源。
        colKey: 'op', title: '操作', width: 90,
        cell: ({ row }) => (row.subscription
          ? <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }} title="申购登记行不参与撤单（柜台不接受撤它）">—</span>
          : CANCELABLE.has(row.status)
            ? <Button size="xs" variant="outline" theme="danger" disabled={forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => cancelOrder(row.order_id)}>撤单</Button>
            : <span style={{ color: 'var(--app-muted-2)', fontSize: 12 }}>—</span>),
      },
    ]
    return (
      <Card title="当日委托" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>状态由网关回报单调推进（已报→部成/已成/已撤），并每 10s 与券商当日委托表对账（手动单标记「手动」）；撤单请求发出后显示「撤单中」，须等交易所确认才转已撤/部撤/已成（期间不可重复撤单）；10s 刷新。券商委托表里的新股/新债申购行标成「申购」并照常列出（不隐藏，但不参与撤单与成交对账）。</div>
        {/* §FIX-20261028-F05：把**生效的**禁撤/禁挂窗口摆到操作者眼前。
            此前窗口只在事后 409 文案里出现（14:57 点撤单才知道"这个时段不能撤"）。
            缺键（旧后端/未接实盘）时整段不渲染——不渲染 undefined，也不编造窗口。 */}
        {(qmtWindows.no_cancel_windows || qmtWindows.no_new_order_windows) ? (
          <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
            时段闸（北京时间）：禁撤窗口 {qmtWindows.no_cancel_windows || '—'}；禁挂窗口 {qmtWindows.no_new_order_windows || '—'}。窗口内的请求会被直接拒绝，不会送到交易所。
          </div>
        ) : null}
        {/* §M-9（2026-09-22 修复批）三态分离：loading（orders==null 且无错误）/
            error（可重试提示，不再无限「加载中」）/ 空（今日暂无委托）/ 有数据（表格）。 */}
        {orders == null && ordersError ? (
          <div style={{ color: 'var(--td-warning-color)', fontSize: 13, padding: '6px 2px' }}>
            ⚠ {ordersError}
            <Button size="xs" variant="outline" theme="warning" style={{ marginLeft: 10 }} onClick={loadOrders}>重试</Button>
          </div>
        ) : orders == null ? (
          <div style={{ color: 'var(--app-text-2)', fontSize: 13 }}>加载委托列表…</div>
        ) : orders.length ? (
          <PagedTable data={orders} columns={cols} rowKey="order_id" size="small"
            pagination={{ pageSize: 10, showJumper: true, total: orders.length }} />
        ) : (
          <div style={{ padding: '8px 2px', color: 'var(--app-text-2)', fontSize: 13 }}>今日暂无实盘委托</div>
        )}
        {/* §FIX-20261028-F06：收盘对账读数（透传网关 close_snapshot）。
            三态严格分开：失败（可见）／尚未产出（available:false）／读数在。
            任何一态都不允许渲染成 "orders=0"——"没读/没产出"与"0 笔"是两件事。 */}
        <div style={{ fontSize: 11, marginTop: 10, paddingTop: 8, borderTop: '1px solid var(--app-border-2, #e5e6eb)', color: 'var(--app-text-2)' }}>
          {/* §MULTI-ACCT-B 批5：只持 quant_trade 时 loader 直接早退（closeRecon 恒 null），
              若仍走 !closeRecon 分支就永远显示"读取中…"——那是**冒充在读**。这一态单独点名。 */}
          {operatorOnly ? (
            <span>收盘对账：当前权限（量化交易）不含该读数</span>
          ) : closeReconErr ? (
            <span style={{ color: 'var(--td-warning-color)' }}>⚠ 收盘对账：{closeReconErr}</span>
          ) : !closeRecon ? (
            <span>收盘对账：读取中…</span>
          ) : !closeRecon.available ? (
            <span>收盘对账：{closeRecon.reason || '尚未产出'}</span>
          ) : (
            <span>
              收盘对账：{closeRecon.snapshot?.day || '—'} {String(closeRecon.snapshot?.at || '').replace('T', ' ').slice(5, 19)}
              {' · '}委托 {closeRecon.snapshot?.orders_n ?? '—'}
              {' · '}持仓 {closeRecon.snapshot?.positions_n ?? '—'}
              {' · '}成交 {closeRecon.snapshot?.trades_n ?? '—'}
            </span>
          )}
        </div>
      </Card >
    )
  }

export function renderOrderReceiptCard(p) {
  const { Button, Card, Input, RECEIPT_STATUS_OPTIONS, receiptBusy, receiptForm, setReceiptForm, submitOrderReceipt } = p
    return (
      <Card title="人工回执（桥断后手敲单回填）" style={{ marginBottom: 14 }}>
        {/* 用途说明：把「不动资金、按账号归属、同键只收一次」三条边界摆到操作者眼前。 */}
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
          QMT 桥断后，券商 App 手工下的单、以及机器侧已发但无回报的单，用本表单把成交/部成/废单/已撤/未成交回填。
          只推进本账号委托与成交两本账，不动账户资金；归属按登录账号，别人的 signal_id 不收；同 signal_id 第二次回执一律拒（409）。
        </div>
        {/* 表单行：五个字段一个不多一个不少，均带中文 placeholder 便于定位与核对。 */}
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 10, alignItems: 'center' }}>
          <Input style={{ width: 260 }} value={receiptForm.signal_id} placeholder="signal_id（必填，来自当日委托）"
            onChange={(v) => setReceiptForm({ ...receiptForm, signal_id: v })} />
          {/* status 用原生下拉把取值钉死在后端五档，杜绝手敲拼错键名被后端 400。 */}
          <select data-testid="receipt-status" aria-label="回执状态" value={receiptForm.status}
            onChange={(e) => setReceiptForm({ ...receiptForm, status: e.target.value })}
            style={{ height: 32, padding: '0 8px', borderRadius: 3, border: '1px solid var(--app-border-2, #dcdcdc)' }}>
            {RECEIPT_STATUS_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>{o.label}</option>
            ))}
          </select>
          <Input style={{ width: 130 }} type="number" min={0} value={receiptForm.qty} placeholder="成交数量 qty"
            onChange={(v) => setReceiptForm({ ...receiptForm, qty: v })} />
          <Input style={{ width: 130 }} type="number" min={0} step={0.01} value={receiptForm.price} placeholder="成交价格 price"
            onChange={(v) => setReceiptForm({ ...receiptForm, price: v })} />
          <Input style={{ width: 220 }} value={receiptForm.note} placeholder="备注 note（可选）"
            onChange={(v) => setReceiptForm({ ...receiptForm, note: v })} />
          {/* 提交按钮：busy 时禁用防连点；成功/失败反馈统一走 MessagePlugin（与本页撤单/对账同款）。 */}
          <Button theme="primary" loading={receiptBusy} disabled={receiptBusy} onClick={submitOrderReceipt}>提交人工回执</Button>
        </div>
        {/* 量价提示：只有成交类回执才要求 qty>0/price>0，非成交类带上量价后端忽略但不拒。 */}
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginTop: 8 }}>
          filled/partial 必须带 qty&gt;0 与 price&gt;0（要落成交行）；rejected/cancelled/not_placed 可不带量价。qty/price 不许为负。
        </div>
      </Card>
    )
  }

export function renderPendingReviewCard(p) {
  const { ADMIN_ONLY_HINT, Button, Card, PagedTable, Tag, confirmBusy, confirmPendingOrder, forbidden, loadPendingReview, pendingReview, pendingReviewError, pendingReviewMeta } = p
    const cols = [
      { colKey: 'signal_id', title: '信号锚点(signal_id)', width: 230, cell: ({ row }) => <span style={{ fontSize: 12, wordBreak: 'break-all' }} title={row.signal_id}>{row.signal_id}</span> },
      { colKey: 'code', title: '代码', width: 100 },
      { colKey: 'side', title: '方向', width: 70, cell: ({ row }) => <span style={{ color: row.side === '买入' ? 'var(--app-up)' : 'var(--app-down)' }}>{row.side}</span> },
      { colKey: 'qty', title: '数量', width: 70 },
      { colKey: 'created_at', title: '创建时间', width: 130, cell: ({ row }) => <span style={{ fontSize: 12 }}>{(row.created_at || '').replace('T', ' ').slice(5, 19)}</span> },
      {
        // 取证位：仍在派发队列 = 桥迟早回报、可能自动收敛；不在 = 只能人工核对柜台后改判
        colKey: 'dispatch_in_flight', title: '派发队列', width: 110,
        cell: ({ row }) => (row.dispatch_in_flight
          ? <Tag size="small" theme="warning">仍在队列</Tag>
          : <Tag size="small" theme="danger">已离队·须核柜台</Tag>),
      },
      {
        colKey: 'op', title: '人工处置', width: 220,
        cell: ({ row }) => (
          <div style={{ display: 'flex', gap: 6 }}>
            <Button size="xs" variant="outline" theme="danger" disabled={confirmBusy || forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => confirmPendingOrder(row, 'released')}>柜台无此单</Button>
            <Button size="xs" variant="outline" theme="primary" disabled={confirmBusy || forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => confirmPendingOrder(row, 'settled')}>柜台有此单</Button>
          </div>
        ),
      },
    ]
    return (
      <Card title="待核对委托（第三态人工收敛）" style={{ marginBottom: 14 }}>
        <div style={{ fontSize: 11, color: 'var(--app-text-2)', marginBottom: 10 }}>
          网关对「已交给通道、结算结果不明」的委托保留待核对占位（宁拒不双卖）；须先到券商柜台侧核实，
          再逐笔人工改判。改判不重发任何订单，每次尝试均记入审计日志。30s 刷新。
        </div>
        {pendingReview == null && pendingReviewError ? (
          // 失败态必须可见：查询失败 ≠ 没有待核对单——绝不空数组冒充（§M-9 委托卡同族教训）
          <div style={{ color: 'var(--td-warning-color)', fontSize: 13, padding: '6px 2px' }}>
            ⚠ 待核对清单查询失败：{pendingReviewError}
            <Button size="xs" variant="outline" theme="warning" style={{ marginLeft: 10 }} onClick={loadPendingReview}>重试</Button>
          </div>
        ) : pendingReview == null ? (
          <div style={{ color: 'var(--app-text-2)', fontSize: 13 }}>加载待核对清单…</div>
        ) : pendingReview.length ? (
          <>
            <PagedTable data={pendingReview} columns={cols} rowKey="signal_id" size="small"
              pagination={{ pageSize: 10, showJumper: true, total: pendingReview.length }} />
            {pendingReviewMeta && pendingReviewMeta.truncated && (
              // 网关单页最多回 20 条：计数>清单长度时明说"仍有未展示行"，防"页面空=风险小"误读
              <div style={{ marginTop: 6, fontSize: 12, color: 'var(--td-warning-color)' }}>
                ⚠ 全量待核对 {pendingReviewMeta.count} 笔，本清单仅前 {pendingReview.length} 条（网关单页上限 20），请用 curl /admin/status 核对余量或逐轮处置
              </div>
            )}
          </>
        ) : (
          // 空态只在「读成功且确实为 0」时渲染——与上面的失败态互斥
          <div style={{ padding: '8px 2px', color: 'var(--app-text-2)', fontSize: 13 }}>
            无待核对委托（网关确认 unresolved=0{pendingReviewMeta && pendingReviewMeta.gateway_ts ? ' · 网关采样 ' + pendingReviewMeta.gateway_ts : ''}）
          </div>
        )}
      </Card>
    )
  }

export function renderSettleCard(p) {
  const { ADMIN_ONLY_HINT, Button, Card, Table, forbidden, pnlColor, runSettle, settle, settleBusy } = p
    const diff = settle && settle.result
    return (
      <Card title="日终结算对账" style={{ marginBottom: 14 }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 10, flexWrap: 'wrap' }}>
          <Button size="small" theme="primary" variant="outline" loading={settleBusy} disabled={forbidden} title={forbidden ? ADMIN_ONLY_HINT : undefined} onClick={() => runSettle('report_only')}>立即对账</Button>
          <span style={{ fontSize: 11, color: 'var(--app-text-2)' }}>拉券商交割单与本地委托/成交三方比对，差异自动 P1 告警（休市/盘后运行最佳）</span>
        </div>
        {/* §OPS-MATURITY ④：对账实质差异已触发自动停单——醒目横幅，提示 owner 先核差异再解除 halt。
            缺省只告警不停单（settle_diff_auto_halt 未开时恒不显示）。 */}
        {settle && settle.autoHalted && (
          <div data-testid="settle-auto-halt-banner" style={{ fontSize: 12, marginBottom: 10, padding: '8px 10px', borderRadius: 6, border: '1px solid var(--app-warn-border)', background: 'var(--app-warn-bg)', color: 'var(--app-warn-text)' }}>
            ⚠️ 对账差异触发自动停单：已暂停新开仓并撤销 {settle.autoCancelled || 0} 笔在途委托——请先核对差异，再在链路卡解除「紧急停止」。
          </div>
        )}
        {/* 最近一次对账结果摘要：本地缺失/多余/不符笔数 + 费用差与现金差 */}
        {diff && (
          <div style={{ fontSize: 12, marginBottom: 10, padding: '8px 10px', borderRadius: 6, border: '1px solid var(--app-border)', background: 'var(--app-bg-2, transparent)' }}>
            最近对账 {diff.day || '—'}：本地缺失 {(diff.missing_in_local || []).length} · 本地多余 {(diff.extra_in_local || []).length} · 不符 {(diff.mismatch || []).length} · 费用差 {(diff.fee_diff || 0).toFixed(2)} · 现金差 {(diff.cash_diff || 0).toFixed(2)}
          </div>
        )}
        {settle && Array.isArray(settle.history) && settle.history.length ? (
          <Table
            data={settle.history} rowKey={(r) => r.day + r.mode} size="small" pagination={false}
            columns={[
              { colKey: 'day', title: '交易日', width: 110 },
              { colKey: 'missing', title: '本地缺失', width: 90, cell: ({ row }) => (row.missing_in_local || []).length },
              { colKey: 'extra', title: '本地多余', width: 90, cell: ({ row }) => (row.extra_in_local || []).length },
              { colKey: 'mismatch', title: '不符', width: 70, cell: ({ row }) => (row.mismatch || []).length },
              { colKey: 'fee_diff', title: '费用差', width: 90, cell: ({ row }) => <span style={{ color: pnlColor(-(row.fee_diff || 0)) }}>{(row.fee_diff || 0).toFixed(2)}</span> },
              // §OPS-MATURITY ④：该日是否因实质差异自动停单（读库 auto_halted 独立列，非重算）。
              { colKey: 'auto_halted', title: '自动停单', width: 90, cell: ({ row }) => (row.auto_halted ? <span style={{ color: 'var(--td-warning-color)' }}>已停单</span> : <span style={{ color: 'var(--app-text-2)' }}>—</span>) },
              { colKey: 'mode', title: '模式', width: 110 },
            ]}
          />
        ) : (
          <div style={{ color: 'var(--app-text-2)', fontSize: 12 }}>暂无对账记录——收盘后点「立即对账」建立日结留痕</div>
        )}
      </Card>
    )
  }
