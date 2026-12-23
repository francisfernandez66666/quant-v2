// ── 持仓管理页面弹窗组（自 Positions.jsx 拆出；保持 data-testid 与语义不变） ──
import React from 'react'

export default function PositionsDialogs(p) {
  const { Button, Dialog, Form, Input, InputNumber, Table, Tag, Textarea, advDetail, adviceSuggestQtyText, canFundsWrite, closeAdd, closeFormPrice, closePnlAmount, closePnlPct, closePreviewValid, closePriceInput, closeTarget, confirmAdd, confirmCloseHolding, confirmLot, confirmManualAdjust, confirmManualBatch, confirmManualEdit, confirmManualSetCash, confirmRealAction, confirmRealNew, confirmSetCost, costFormPrice, costTarget, editHolding, editingIdx, fareCalcDisabled, fillBatchFromSnapshot, formCode, formCost, formQty, formSl, formTp, klineOpen, lookupName, lookupPrice, lotCurrentPrice, lotDir, lotFormPrice, lotFormQty, lotOverSell, lotPreviewCost, lotPreviewQty, lotTarget, lotsTarget, manualAction, manualBatchBusy, manualBatchResult, manualBatchShow, manualBatchText, manualEditAnchor, manualEditCost, manualEditHigh, manualFormCode, manualFormCodeRef, manualFormPrice, manualFormQty, manualSetCashFlowKind, manualSetCashShow, manualSetCashVal, manualSetTotalVal, manualSubmitting, normalizeManualCode, onCodeInput, openAddLot, openCloseHolding, openManualAdjust, openSetCost, parseManualBatch, priceSourceLabel, realAction, realActionLabel, realFormCode, realFormCodeRef, realFormPrice, realFormQty, realFormStrategy, realPositions, realSubmitting, setAdvDetail, setCloseFormPrice, setCostFormPrice, setFormCode, setFormCost, setFormQty, setFormSl, setFormTp, setLotDir, setLotFormPrice, setLotFormQty, setManualAction, setManualBatchResult, setManualBatchShow, setManualBatchText, setManualEditAnchor, setManualEditCost, setManualEditHigh, setManualFormCode, setManualFormPrice, setManualFormQty, setManualSetCashFlowKind, setManualSetCashShow, setManualSetCashVal, setManualSetTotalVal, setRealAction, setRealFormCode, setRealFormPrice, setRealFormQty, setRealFormStrategy, setSheetHolding, setShowClose, setShowCost, setShowLot, setShowLots, sheetHolding, showAdd, showClose, showCost, showLot, showLots, showLotsFor, signalKindLabel, toggleKline } = p
  return (
    <>
      <Dialog
        visible={!!advDetail}
        header={advDetail ? `信号详情 ${advDetail.code} ${advDetail.name || ''}` : '信号详情'}
        onClose={() => setAdvDetail(null)}
        footer={false}
        width={520}
      >
        {advDetail ? (
          <div data-testid="advice-detail-dialog" style={{ lineHeight: 1.9, fontSize: 13 }}>
            <div><b>为什么：</b>{advDetail.reason || '—'}</div>
            <div><b>什么战法：</b>{(advDetail.strategy_name || advDetail.strategy || '—')}{advDetail.trigger_strategy ? `（触发：${advDetail.trigger_strategy}）` : ''}</div>
            <div><b>哪条腿：</b>{signalKindLabel(advDetail.signal_kind) || '—'}</div>
            {/* §ADVICE-COMPLETE：这一格必须走单点格式化（adviceSuggestQtyText）——
                以前裸写 '未计算'，于是行内说「300 股」、弹层说「未计算」，两处各算一次。 */}
            <div><b>做多少：</b>{adviceSuggestQtyText(advDetail) || '—'}</div>
            <div><b>什么价做：</b>{advDetail.signal_price > 0 ? `${Number(advDetail.signal_price).toFixed(2)}（${priceSourceLabel(advDetail.signal_price_source)}）` : '—'}</div>
            <div style={{ color: 'var(--app-muted)', fontSize: 12 }}>成交结果请到券商 App 核对；这里的价格是决策价，不是成交价。</div>
          </div>
        ) : null}
      </Dialog>

      <Dialog visible={!!sheetHolding} header={(sheetHolding ? sheetHolding.code : '') + ' ' + (sheetHolding ? sheetHolding.name : '')} onClose={() => setSheetHolding(null)} footer={false}>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
          <Button variant="outline" theme="primary" onClick={() => { if (sheetHolding) toggleKline(sheetHolding.code); setSheetHolding(null) }}>{sheetHolding && klineOpen.has(sheetHolding.code) ? '收起分时' : '展开分时'}</Button>
          {canFundsWrite && <Button variant="outline" theme="primary" onClick={() => { const h = sheetHolding; setSheetHolding(null); if (h) openAddLot(h) }}>加减仓</Button>}
          {canFundsWrite && <Button variant="outline" theme="warning" onClick={() => { const h = sheetHolding; setSheetHolding(null); if (h) openSetCost(h) }}>改成本</Button>}
          <Button variant="outline" theme="default" onClick={() => { const h = sheetHolding; setSheetHolding(null); if (h) showLotsFor(h) }}>加仓明细</Button>
          {canFundsWrite && <Button variant="outline" theme="default" onClick={() => { const h = sheetHolding; setSheetHolding(null); if (h) editHolding(h) }}>编辑持仓</Button>}
          {canFundsWrite && <Button variant="outline" theme="danger" onClick={() => { const h = sheetHolding; setSheetHolding(null); if (h) openCloseHolding(h) }}>清仓</Button>}
          <Button theme="default" onClick={() => setSheetHolding(null)}>取消</Button>
        </div>
      </Dialog>

      {/* 新增/编辑弹窗：代码查询/成本/数量/止盈止损 */}
      <Dialog visible={showAdd} header={editingIdx >= 0 ? '编辑持仓' : '新增持仓'} onClose={closeAdd} onConfirm={confirmAdd} confirmBtn="确定" cancelBtn="取消">
        <Form onSubmit={confirmAdd}>
          <Form.FormItem label="代码">
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
              <Input value={formCode} disabled={editingIdx >= 0} placeholder="输入代码" onChange={(v) => { setFormCode(v); onCodeInput(v) }} />
              {lookupName && <span className="muted">{lookupName} ¥{(lookupPrice || 0).toFixed(2)}</span>}
            </div>
          </Form.FormItem>
          <Form.FormItem label="成本价">
            <InputNumber value={formCost} min={0} step={0.001} placeholder="成本价" onChange={(v) => setFormCost(Number(v) || 0)} />
          </Form.FormItem>
          <Form.FormItem label="持股数">
            <InputNumber value={formQty} min={0} step={1} placeholder="持股数量" onChange={(v) => setFormQty(parseInt(v) || 0)} />
          </Form.FormItem>
          {/* 止盈止损参数：默认 +8%/-5%，用户可自定义 */}
          <Form.FormItem label="止盈%">
            <InputNumber value={formTp} step={0.1} placeholder="默认+8%" onChange={(v) => setFormTp(Number(v) || 0)} />
          </Form.FormItem>
          <Form.FormItem label="止损%">
            <InputNumber value={formSl} step={0.1} placeholder="默认-5%" onChange={(v) => setFormSl(Number(v) || 0)} />
          </Form.FormItem>
        </Form>
      </Dialog>

      {/* 加减仓弹窗：方向切换/当前持仓/现价/成交价/数量/预览加权成本 */}
      <Dialog visible={showLot} onClose={() => setShowLot(false)} confirmBtn={{ content: lotDir === 'add' ? '确定加仓' : '确定减仓', disabled: lotOverSell || fareCalcDisabled }} cancelBtn="取消" onConfirm={confirmLot}
        header={<span>加减仓 {lotTarget?.code} {lotTarget?.name}
          <span style={{ marginLeft: 12 }}>
            <Button size="small" variant={lotDir === 'add' ? 'outline' : 'outline'} theme={lotDir === 'add' ? 'danger' : 'default'} onClick={() => setLotDir('add')}>加仓</Button>
            <Button size="small" variant="outline" theme={lotDir === 'sell' ? 'danger' : 'default'} onClick={() => setLotDir('sell')} style={{ marginLeft: 4 }}>减仓</Button>
          </span>
        </span>}
      >
        <Form>
          {/* 当前持仓信息：数量/成本价 */}
          <Form.FormItem label="当前数量">
            <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
              <span>{lotTarget?.quantity}</span>
              <span className="muted">当前成本</span>
              <span>¥{lotTarget?.cost_price?.toFixed(2)}</span>
            </div>
          </Form.FormItem>
          {/* 现价展示与快捷填入按钮 */}
          <Form.FormItem label="现价">
            <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
              <span>{lotCurrentPrice > 0 ? '¥' + lotCurrentPrice.toFixed(2) : '—'}</span>
              {lotCurrentPrice > 0 && <Button size="small" variant="outline" theme="primary" onClick={() => setLotFormPrice(lotCurrentPrice)}>按现价</Button>}
            </div>
          </Form.FormItem>
          {/* 成交价与成交数量输入 */}
          <Form.FormItem label={lotDir === 'add' ? '加仓价' : '减仓价'}>
            <InputNumber value={lotFormPrice} min={0} step={0.001} placeholder="成交价格（默认现价）" onChange={(v) => setLotFormPrice(Number(v) || 0)} />
          </Form.FormItem>
          <Form.FormItem label={lotDir === 'add' ? '加仓数量' : '减仓数量'}>
            <InputNumber value={lotFormQty} min={0} step={1} placeholder="成交数量" onChange={(v) => setLotFormQty(parseInt(v) || 0)} />
          </Form.FormItem>
          {/* 加减仓后预览：总股数/加权平均成本/超卖警告 */}
          {lotPreviewQty > 0 && (
            <div className="muted">
              {lotDir === 'add'
                ? <>加仓后：共 {lotPreviewQty} 股 / 平均成本 ¥{lotPreviewCost.toFixed(3)}</>
                : <span style={{ color: lotOverSell ? 'var(--app-up)' : 'var(--app-muted)' }}>
                    {lotOverSell ? '减仓数量超过持仓！' : `减仓后：剩余 ${lotPreviewQty} 股 / 平均成本 ¥${lotPreviewCost.toFixed(3)}`}
                  </span>}
            </div>
          )}
        </Form>
      </Dialog>

      {/* 改成本弹窗：输入新的成本价并确认 */}
      <Dialog visible={showCost} header={`更新成本 ${costTarget?.code} ${costTarget?.name}`} onClose={() => setShowCost(false)} onConfirm={confirmSetCost} confirmBtn="确定" cancelBtn="取消">
        <Form onSubmit={confirmSetCost}>
          <Form.FormItem label="目标成本">
            <InputNumber value={costFormPrice} min={0} step={0.001} placeholder="新的成本价" onChange={(v) => setCostFormPrice(Number(v) || 0)} />
          </Form.FormItem>
        </Form>
      </Dialog>

      {/* 清仓弹窗：输入清仓价并实时预览盈亏金额/比例 */}
      <Dialog visible={showClose} header={`清仓 ${closeTarget?.code} ${closeTarget?.name}`} onClose={() => setShowClose(false)} onConfirm={confirmCloseHolding} confirmBtn="确认清仓" cancelBtn="取消">
        <Form onSubmit={confirmCloseHolding}>
          <Form.FormItem label="当前持仓">
            <span>{closeTarget?.quantity} 股 / 成本 ¥{closeTarget?.cost_price?.toFixed(2)}</span>
          </Form.FormItem>
          <Form.FormItem label="清仓价">
            <InputNumber value={closeFormPrice} min={0} step={0.001} placeholder="清仓价格" onChange={(v) => { setCloseFormPrice(Number(v) || 0); closePriceInput() }} />
          </Form.FormItem>
          {/* 清仓盈亏预览：金额与百分比 */}
          {closePreviewValid && (
            <div className="muted">
              清仓盈亏：<span style={{ color: closePnlAmount >= 0 ? 'var(--app-up)' : 'var(--app-down)' }}>{closePnlAmount >= 0 ? '+' : ''}¥{closePnlAmount.toFixed(2)}</span>
              （{closePnlPct >= 0 ? '+' : ''}{closePnlPct.toFixed(2)}%）
            </div>
          )}
        </Form>
      </Dialog>

      {/* 批次明细弹窗：展示该持仓历次加仓的时间/价格/数量/金额明细 */}
      <Dialog visible={showLots && !!lotsTarget} header={`加仓明细 ${lotsTarget?.code} ${lotsTarget?.name}`} onClose={() => setShowLots(false)} onConfirm={() => setShowLots(false)} confirmBtn="关闭" cancelBtn="">
        <div>
          {/* 表头：时间/价格/数量/金额 四列 */}
          <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr 1fr 1fr', gap: 4, fontWeight: 600, fontSize: 13 }}>
            <span>时间</span><span>价格</span><span>数量</span><span>金额</span>
          </div>

          {/* 各批次加仓明细行 */}
          {(lotsTarget?.lots || []).map((lot, i) => (
            <div key={i} style={{ display: 'grid', gridTemplateColumns: '1fr 1fr 1fr 1fr', gap: 4, fontSize: 13, borderBottom: '1px solid #e7e7e7', padding: '4px 0' }}>
              <span className="muted">{(lot.at || '').replace('T', ' ').slice(0, 19)}</span>
              <span>¥{lot.price?.toFixed(3)}</span>
              <span>{lot.quantity}</span>
              <span>¥{(lot.price * lot.quantity).toFixed(2)}</span>
            </div>
          ))}
          <div style={{ marginTop: 8, fontSize: 13 }}>合计：{lotsTarget?.quantity} 股 / 平均成本 ¥{lotsTarget?.cost_price?.toFixed(3)}</div>
        </div>
      </Dialog>

      {/* 实盘下单确认弹窗：参考价/数量/战法/预估金额，网关熔断时禁用。
          2026-11-17：「新增实盘持仓」复用同一张弹窗（dir='new'）——真单建仓只是标的还没在账上，
          其余校验链（整手/战法白名单/无现价二次确认/幂等键）与行内四动作完全同源；
          两套弹窗就会两套校验，而真钱路径上"少一道"从来不会报错。 */}
      <Dialog visible={!!realAction} header={`实盘${realAction ? (realAction.dir === 'new' ? '新增持仓' : realActionLabel(realAction.dir)) : ''} ${realAction?.dir === 'new' ? (normalizeManualCode(realFormCode || realFormCodeRef.current) || '（待填代码）') : (realAction?.pos?.ts_code || '')} ${realAction?.pos?.name || ''}`} onClose={() => setRealAction(null)} onConfirm={realAction?.dir === 'new' ? confirmRealNew : confirmRealAction} confirmBtn={realSubmitting ? '下单中…' : '确认下单'} cancelBtn="取消">
        <Form onSubmit={realAction?.dir === 'new' ? confirmRealNew : confirmRealAction}>
          {/* 新增建仓：代码可编辑（标的还没在账上）；行内四动作：显示当前持仓 */}
          {realAction?.dir === 'new' ? (
            <Form.FormItem label="代码">
              <Input value={realFormCode} placeholder="输入代码（如 601958 或 600000.SH）"
                onChange={(v) => { realFormCodeRef.current = String(v ?? ''); setRealFormCode(String(v ?? '')) }}
                onBlur={(v) => { if (v != null) { realFormCodeRef.current = String(v ?? ''); setRealFormCode(String(v ?? '')) } }} />
            </Form.FormItem>
          ) : (
            <Form.FormItem label="当前持仓">
              <span>{realAction?.pos.qty} 股 / 成本 ¥{realAction?.pos.cost_price?.toFixed(3)}</span>
            </Form.FormItem>
          )}
          {/* 参考价/数量/战法输入 */}
          <Form.FormItem label="参考价">
            <InputNumber value={realFormPrice} min={0} step={0.001} placeholder="成交参考价" onChange={(v) => setRealFormPrice(Number(v) || 0)} />
          </Form.FormItem>
           {/* §F16 卖出不支持零股：非清仓方向的卖出/减仓数量 min=100 强制一手起，
               与后端 qmt.go:317-327 校验同口径；清仓走 pos.qty 全量，输入框隐藏数量语义。
               新增建仓是买入侧，同样整手——A 股最小申购单位就是一手。 */}
           <Form.FormItem label={realAction?.dir === 'new' ? '买入数量' : realAction?.dir === 'add' ? '加仓数量' : realAction?.dir === 'close' ? '清仓数量' : '减仓数量'}>
             <InputNumber
               value={realFormQty}
               min={realAction?.dir === 'close' ? 0 : 100}
               step={100}
               disabled={realAction?.dir === 'close'}
               placeholder={realAction?.dir === 'new' || realAction?.dir === 'add' ? '股数（一手=100）' : realAction?.dir === 'close' ? '全部持仓 ' + (realAction?.pos?.qty || 0) + ' 股' : '股数（最少一手=100）'}
               onChange={(v) => setRealFormQty(parseInt(v) || 0)}
             />
           </Form.FormItem>
          <Form.FormItem label="战法">
            {/* §P3-UX 20260918：此字段是"归因战法"而非自由标签——买入侧若填写则必须是准入
                白名单内的战法（risk/gate.go checkWhitelist 兜底校验，填错会被拒单）；留空则
                不校验。原文案"（可选）"易被当作可随填的备注，误导成员。 */}
            <Input value={realFormStrategy} placeholder="归因战法（留空=不校验；买入须填准入白名单内战法，否则拒单）" onChange={(v) => setRealFormStrategy(v)} />
          </Form.FormItem>
          {/* 预估金额：数量×参考价 */}
          {realFormQty > 0 && realFormPrice > 0 && (
            <div className="muted">预估金额：¥{(realFormQty * realFormPrice).toFixed(2)}</div>
          )}
        </Form>
      </Dialog>

      {/* §MANUAL-BATCH-20261118 批量录入弹窗（改账态专用，一次 1..N 只票）。
          三个刻意的形状：
           ① 确认按钮同样带「不下单」，与真单弹窗不同形；
           ② 提交前把每一行回显成一张预览表（代码/数量/价格/金额 + 是否已存在将覆盖），
              粘贴错一行的代价是"按错了价记了账"，预览是唯一能当场发现它的地方；
           ③ 有任一行认不出来时**整批不提交**（一行错就退回，不替调用方决定跳过哪行）。 */}
      <Dialog
        visible={manualBatchShow}
        header="改账 · 批量录入（不下单）"
        width={720}
        onClose={() => setManualBatchShow(false)}
        onConfirm={confirmManualBatch}
        confirmBtn={manualBatchBusy ? '录入中…' : '确认录入 · 不下单'}
        cancelBtn="取消"
      >
        <div data-testid="manual-batch-dialog">
          <div className="muted" style={{ marginBottom: 8 }}>
            每行一只票，三列：<b>代码 数量 成交价</b>（空格 / 逗号 / Tab 分隔；<code>600000</code> 或
            <code>600000.SH</code> 都认）。只改量仔账本，不产生任何委托；同一只票重复提交＝按本次覆盖上一次。
            <br /><b>首买锚点默认取本行成交价</b>（买入价即开仓价）；最高价由云端按实时行情记录。
            要改历史行的锚点/最高价/成本价，用持仓行的「编辑」按钮直接维护。
          </div>
          <div style={{ display: 'flex', gap: 8, marginBottom: 8, flexWrap: 'wrap' }}>
            <Button data-testid="manual-batch-from-snapshot" size="small" variant="outline" theme="default"
              onClick={fillBatchFromSnapshot}>带入最近一次手动账</Button>
            <Button data-testid="manual-batch-clear" size="small" variant="outline" theme="default"
              onClick={() => { setManualBatchText(''); setManualBatchResult(null) }}>清空</Button>
          </div>
          <Textarea
            data-testid="manual-batch-text"
            value={manualBatchText}
            autosize={{ minRows: 6, maxRows: 16 }}
            placeholder={'600000 1000 8.50\n000001.SZ 500 11.20\n# 井号开头与空行会被忽略'}
            onChange={(v) => { setManualBatchText(String(v ?? '')); setManualBatchResult(null) }}
          />
          {(() => {
            const parsed = parseManualBatch(manualBatchText)
            const existing = new Set((realPositions || []).map((p) => p && p.ts_code).filter(Boolean))
            if (parsed.errors.length) {
              return (
                <div data-testid="manual-batch-errors" style={{ marginTop: 8, color: 'var(--td-error-color)', fontSize: 13 }}>
                  {parsed.errors.length} 行认不出来（整批不会提交）：
                  <ul style={{ margin: '4px 0 0 18px' }}>
                    {parsed.errors.map((e) => (
                      <li key={e.line}>第 {e.line} 行「{e.raw}」：{e.reason}</li>
                    ))}
                  </ul>
                </div>
              )
            }
            if (!parsed.rows.length) return null
            return (
              <div data-testid="manual-batch-preview" style={{ marginTop: 8, fontSize: 13 }}>
                <div className="muted" style={{ marginBottom: 4 }}>
                  将录入 {parsed.rows.length} 只，成交额合计 ¥
                  {parsed.rows.reduce((s, r) => s + r.qty * r.price, 0).toFixed(2)}
                </div>
                <Table
                  data={parsed.rows.map((r) => ({ ...r, rowKey: r.ts_code }))}
                  rowKey="rowKey"
                  size="small"
                  columns={[
                    { colKey: 'ts_code', title: '代码', width: 120 },
                    { colKey: 'qty', title: '数量', width: 100 },
                    { colKey: 'price', title: '成交价', width: 110, cell: ({ row }) => `¥${Number(row.price).toFixed(3)}` },
                    { colKey: 'amt', title: '金额', width: 120, cell: ({ row }) => `¥${(row.qty * row.price).toFixed(2)}` },
                    {
                      colKey: 'state', title: '状态', cell: ({ row }) => (
                        existing.has(row.ts_code)
                          ? <Tag theme="warning" size="small" variant="light">账上已有 · 本次覆盖</Tag>
                          : <Tag theme="success" size="small" variant="light">新建</Tag>
                      ),
                    },
                  ]}
                />
              </div>
            )
          })()}
          {manualBatchResult && manualBatchResult.failed?.length > 0 && (
            <div data-testid="manual-batch-failed" style={{ marginTop: 8, fontSize: 13 }}>
              <div>已成功 {manualBatchResult.ok.length} 笔；下面 {manualBatchResult.failed.length} 笔没写进去（已留在输入框里，修正后可再提交）：</div>
              <ul style={{ margin: '4px 0 0 18px', color: 'var(--td-error-color)' }}>
                {manualBatchResult.failed.map((f) => (
                  <li key={f.line}>{f.ts_code}：{f.reason}</li>
                ))}
              </ul>
            </div>
          )}
        </div>
      </Dialog>

      {/* §MANUAL-BOOK-UNIFY 改账弹窗（桥断态专用）：与上面真单弹窗**刻意不同形**。
          header 与确认按钮都带「改账 · 不下单」；两个态的确认按钮文案不同
          （真单＝「确认下单」，改账＝「确认改账 · 不下单」）——同形就是
          "以为下了单其实只改了账"最容易发生的那一处。战法/归因字段改账态没有，也不该有。
          English: the adjust dialog never shares its shape with the real-order dialog, precisely
          so an operator cannot mistake bookkeeping for placing a broker order. */}
      <Dialog
        visible={!!manualAction}
        header={'改账 · 不下单｜' + ({ add: '加仓', reduce: '减仓', tp: '止盈', close: '清仓', new: '改账新增', edit: '直接编辑三格' }[manualAction?.dir] || '改账')
          + ' ' + (manualAction?.pos?.ts_code || manualFormCode || '')}
        onClose={() => setManualAction(null)}
        onConfirm={manualAction?.dir === 'edit' ? confirmManualEdit : confirmManualAdjust}
        confirmBtn={manualSubmitting ? '改账中…' : '确认改账 · 不下单'}
        cancelBtn="取消"
      >
        <Form onSubmit={manualAction?.dir === 'edit' ? confirmManualEdit : confirmManualAdjust}>
          <div data-testid="manual-adjust-dialog" className="muted" style={{ marginBottom: 8 }}>
            本笔只改量仔账本，不产生任何委托；柜台恢复后以柜台回报为准。
          </div>
          {manualAction?.dir === 'edit' ? (
            <>
              <div className="muted" style={{ marginBottom: 10, lineHeight: 1.6 }}>
                三格都是这笔持仓的<b>事实存量</b>，可直接改对：锚点＝开仓价或你人工维护；
                最高价＝云端每轮按真实行情记录（这里改的是纠错/补录）；成本价＝当前账面成本。
                加减仓不会碰锚点与最高价，只按加权公式更新成本价。
              </div>
              <Form.FormItem label="首买锚点">
                <InputNumber data-testid="manual-edit-anchor" value={manualEditAnchor === '' ? undefined : Number(manualEditAnchor)}
                  min={0} step={0.001} placeholder="留空＝清空（显示「—」）"
                  onChange={(v) => setManualEditAnchor(v == null || v === '' ? '' : String(v))} />
              </Form.FormItem>
              <Form.FormItem label="期间最高价">
                <InputNumber data-testid="manual-edit-high" value={manualEditHigh === '' ? undefined : Number(manualEditHigh)}
                  min={0} step={0.01} placeholder="留空＝清空（云端下轮会重新记录）"
                  onChange={(v) => setManualEditHigh(v == null || v === '' ? '' : String(v))} />
              </Form.FormItem>
              <Form.FormItem label="当前成本价">
                <InputNumber data-testid="manual-edit-cost" value={manualEditCost === '' ? undefined : Number(manualEditCost)}
                  min={0.0001} step={0.001} placeholder="必须大于 0"
                  onChange={(v) => setManualEditCost(v == null || v === '' ? '' : String(v))} />
              </Form.FormItem>
              <div className="muted">原值：锚点 {manualAction?.pos?.anchor_price > 0 ? '¥' + Number(manualAction.pos.anchor_price).toFixed(3) : '—'}
                {' / '}最高 {Number(manualAction?.pos?.highest_price) > 0 ? '¥' + Number(manualAction.pos.highest_price).toFixed(2) : '—'}
                {' / '}成本 ¥{Number(manualAction?.pos?.cost_price || 0).toFixed(3)}</div>
            </>
          ) : manualAction?.dir === 'new' ? (
            <Form.FormItem label="代码">
              <Input value={manualFormCode} placeholder="输入代码（如 601958 或 600000.SH）"
                onChange={(v) => { manualFormCodeRef.current = String(v ?? ''); setManualFormCode(String(v ?? '')) }}
                onBlur={(v) => { if (v != null) { manualFormCodeRef.current = String(v ?? '') ; setManualFormCode(String(v ?? '')) } }} />
            </Form.FormItem>
          ) : (
            <>
              <Form.FormItem label="当前持仓">
                <span>{manualAction?.pos?.qty} 股 / 成本 ¥{manualAction?.pos?.cost_price?.toFixed(3)}</span>
              </Form.FormItem>
              {/* §MANUAL-ANCHOR-HIGH（owner 2026-12-04 定稿）：锚点与最高价对加减仓是**只读**——
                  加减仓只影响成本价。锚点＝开仓/人工维护，最高价＝云端每轮实时记录。
                  要改这两格（或成本价）请走「直接编辑」，不再有「按成交价设为锚点」这种
                  把一笔账面买入冒充成开仓事实的入口。 */}
              <Form.FormItem label="锚点 / 最高价">
                <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                  <span data-testid="manual-anchor-readout">
                    {manualAction?.pos?.anchor_price > 0 ? '¥' + Number(manualAction.pos.anchor_price).toFixed(3) : '—'}
                  </span>
                  <span className="muted">最高</span>
                  <span data-testid="manual-high-readout">
                    {(manualAction?.pos?.highest_price || 0) > 0 ? '¥' + Number(manualAction.pos.highest_price).toFixed(2) : '—'}
                  </span>
                  <Button size="small" variant="outline" theme="primary"
                    onClick={() => { setManualAction(null); openManualAdjust(manualAction.pos, 'edit') }}>
                    直接编辑三格
                  </Button>
                </div>
                <div className="muted" style={{ fontSize: 12 }}>加减仓只改成本价，不动锚点与最高价。</div>
              </Form.FormItem>
            </>
          )}
          {manualAction?.dir !== 'edit' && (
            <>
              <Form.FormItem label="成交价">
                <InputNumber value={manualFormPrice} min={0} step={0.001} placeholder="本笔成交价" onChange={(v) => setManualFormPrice(Number(v) || 0)} />
              </Form.FormItem>
              {manualAction?.dir !== 'close' && (
                <Form.FormItem label="数量">
                  <InputNumber value={manualFormQty} min={100} step={100} placeholder="股数（一手=100）" onChange={(v) => setManualFormQty(parseInt(v) || 0)} />
                </Form.FormItem>
              )}
              <div className="muted">资金联动：买扣卖加（数量×成交价）；手续费不建模，分红/出入金请用「直接改资金」。</div>
            </>
          )}
        </Form>
      </Dialog>

      {/* 「直接改资金」（裁决 3 的手续费/分红/出入金口子）：改的是**改后可用资金**整值。
          与改持仓拆成两张弹窗，免得预填值互相污染；真 0 是合法值，没填才是没填。 */}
      <Dialog visible={manualSetCashShow} header="直接改可用资金 · 改账（不下单）"
        onClose={() => setManualSetCashShow(false)} onConfirm={confirmManualSetCash}
        confirmBtn={manualSubmitting ? '改账中…' : '确认改账 · 不下单'} cancelBtn="取消">
        <Form onSubmit={confirmManualSetCash}>
          <div data-testid="manual-set-cash-dialog" className="muted" style={{ marginBottom: 8 }}>
            改的是改后可用资金的整值；手续费/分红/出入金不建模，用这个口子兜平。填 0 表示真的没有可用资金。
            <br />用途选择：未分类/手续费不调整历史业绩；出入金/人工调整与分红计入权益调整（不改写历史净值表）。
          </div>
          <Form.FormItem label="可用资金">
            <InputNumber value={Number(manualSetCashVal) || 0} min={0} step={0.01} placeholder="改后可用资金"
              onChange={(v) => setManualSetCashVal(String(v ?? ''))} />
          </Form.FormItem>
          {/* 原生 select 不放进 TDesign Form.FormItem：FormItem 会 clone 子节点并覆盖 value，
              受控 value 被重置为空，用途选择会静默失效（2026-12-23 测试捕获）。 */}
          <div style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4, fontSize: 13 }}>用途（flow_kind）</div>
            <select
              data-testid="manual-set-cash-flow-kind"
              value={manualSetCashFlowKind}
              onChange={(e) => setManualSetCashFlowKind(e.target.value)}
              style={{ minWidth: 320, padding: '6px 8px', borderRadius: 4, border: '1px solid var(--app-border, #ddd)', background: 'var(--app-bg, #fff)' }}
            >
              <option value="">未分类（缺省，不调整历史业绩）</option>
              <option value="external">出入金 / 人工资金调整（计入权益调整，历史业绩剔除）</option>
              <option value="dividend">分红（计入权益调整，历史业绩剔除）</option>
              <option value="fee">手续费 / 税费等交易成本（保留在权益内，不调整历史业绩）</option>
            </select>
            <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
              未分类/手续费不调整历史业绩；只有出入金/人工调整/分红从历史权益回撤读数中剔除。
            </div>
          </div>
          <Form.FormItem label="总资产（选填）">
            <InputNumber value={manualSetTotalVal === '' ? undefined : Number(manualSetTotalVal)} min={0} step={0.01}
              placeholder="留空＝不改；按券商 App 的总资产填" onChange={(v) => setManualSetTotalVal(v == null ? '' : String(v))} />
          </Form.FormItem>
        </Form>
      </Dialog>
    </>
  )
}
