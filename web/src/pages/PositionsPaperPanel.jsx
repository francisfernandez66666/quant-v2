// ── 持仓管理页面纸面持仓面板内容（自 Positions.jsx 拆出；保持 data-testid 与语义不变） ──
import React from 'react'

export default function PositionsPaperPanel(p) {
  const { Button, Card, MinuteView, PagedTable, canFundsWrite, hasReal, holdings, klineOpen, paperColumns, paperPnlShown, resetPnl, setKlineOpen, totalPnl } = p
  return (
    <>
          {/* §E1 可达性补腿（2026-09-26）：实盘数据在位时页头被 §F1 回落让位给实盘盈亏，
              纸面「总盈亏+清零」若无此处则整页不可达——真实接了 QMT 的用户将永远点不到清零。
              仅 hasReal 时渲染（与页头回落形态互斥，页面无重复汇总）；数值仍是后端 total_pnl，
              算式与写端点都不另起炉灶。
              English: when real-account data is present the page header shows real PnL (§F1);
              this in-panel row keeps the paper summary and admin reset reachable in that state. */}
          {hasReal && (
            <div data-testid="paper-pnl-summary" style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 8 }}>
              <span className={totalPnl == null || totalPnl >= 0 ? 'up' : 'down'} style={{ fontWeight: 600 }}>
                <span className="muted" style={{ fontSize: 12, marginRight: 4 }}>纸面</span>
                总盈亏: {paperPnlShown}
              </span>
              {canFundsWrite && (
                <Button size="small" variant="outline" theme="default" onClick={resetPnl}
                  title="点击后按后端算式把纸面总盈亏校准为 0（偏移入库留痕）">清零</Button>
              )}
            </div>
          )}
          {/* 有持仓时渲染表格，无持仓时显示空态引导 */}
          {holdings.length > 0 ? (
            // 持仓表格：支持展开分时图、行点击打开操作面板
            <Card>
              {/* 持仓表格：数据绑定/列定义/行展开分时图 */}
              <div data-testid="paper-holdings-table">
              <PagedTable
                data={holdings}
                columns={paperColumns}
                rowKey="code"
                size="small"
                // §N-11e：客户主路径显式空态，不再用 TDesign 默认「暂无数据」混淆加载失败
                empty="暂无纸面持仓"
                // §F5 长持仓分页（默认 20/页，可选 20/50/100）
                pagination={{ defaultPageSize: 20, pageSizeOptions: [20, 50, 100], showJumper: true }}
                // §F1 长持仓列表固定表头
                fixedHeader
                maxHeight="calc(100vh - 320px)"
                expandOnRowClick={false}
                expandedRowKeys={Array.from(klineOpen)}
                onExpandChange={(keys) => setKlineOpen(new Set(keys))}
                //  行展开渲染分时图 
                expandedRow={({ row }) => (
                  <MinuteView code={row.code} name={row.name} />
                )}
              />
              </div>
            </Card>
          ) : (
            // 无持仓空态：引导用户新增持仓
            <Card>
              <div style={{ padding: 24, textAlign: 'center' }}>
                <p className="muted">暂无持仓</p>
                <p className="muted">点击右上角「新增持仓」手动添加，或通过信号页确认买入自动更新</p>
              </div>
            </Card>
          )}

          {/* 图例说明：涨跌颜色/信号标记/止盈止损/评分阈值 */}
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', fontSize: 12, color: 'var(--app-muted)', marginTop: 12 }}>
            <span>当日涨跌红涨绿跌</span>
            <span style={{ color: 'var(--app-text-2)' }}>|</span>
            <span>持仓盈亏红赚绿亏</span>
            <span style={{ color: 'var(--app-text-2)' }}>|</span>
            <span>⚡ 有策略信号</span>
            <span style={{ color: 'var(--app-text-2)' }}>|</span>
            <span>止盈+8% / 止损-5%</span>
            <span style={{ color: 'var(--app-text-2)' }}>|</span>
            <span>N≥60可买 龙≥60买 量≥50关注</span>
          </div>
    </>
  )
}
