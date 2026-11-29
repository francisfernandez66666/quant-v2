// ── 自选代码校验（2026-10-24）──
// 与服务端 internal/server/handlers_fix.go::normalizeWatchStockCode 同源：
// 当前只开放 A 股股票；指数/基金/可转债先明确拒绝，避免被当股票写入自选。
import { describe, it, expect } from 'vitest'
import { normalizeStockCode } from '../utils/stockCode.js'

describe('自选股票代码校验', () => {
    const ok = [
      ['600519', '600519', 'SH'],
      ['600519.SH', '600519', 'SH'],
      ['sh600519', '600519', 'SH'],
      ['000001', '000001', 'SZ'],
      ['000001.SZ', '000001', 'SZ'],
      ['430047', '430047', 'BJ'],
      ['920001', '920001', 'BJ'],
      // 黄金相关ETF精确 20 只 + 后缀归一（与服务端 assetclass 同源）。
      ['518600', '518600', 'SH'], ['518660', '518660', 'SH'],
      ['518680', '518680', 'SH'], ['518800', '518800', 'SH'],
      ['518850', '518850', 'SH'], ['518860', '518860', 'SH'],
      ['518880', '518880', 'SH'], ['518890', '518890', 'SH'],
      ['159812', '159812', 'SZ'], ['159830', '159830', 'SZ'],
      ['159831', '159831', 'SZ'], ['159834', '159834', 'SZ'],
      ['159934', '159934', 'SZ'], ['159937', '159937', 'SZ'],
      ['517400', '517400', 'SH'], ['517520', '517520', 'SH'],
      ['159321', '159321', 'SZ'], ['159315', '159315', 'SZ'],
      ['159322', '159322', 'SZ'], ['159562', '159562', 'SZ'],
      ['518880.SH', '518880', 'SH'], ['159562.SZ', '159562', 'SZ'],
    ]
    const bad = ['ZZZZZZ', '399001', '510300', '110043', '123456', '600519.SZ', '60051', '', '518880.SZ']

  it('合法股票/后缀归一', () => {
    for (const [input, code, market] of ok) {
      const r = normalizeStockCode(input)
      expect(r.error, input).toBe('')
      expect(r.code, input).toBe(code)
      expect(r.market, input).toBe(market)
    }
  })

  it('非法/未开放资产类型拒绝', () => {
    for (const input of bad) {
      const r = normalizeStockCode(input)
      expect(r.error, input).not.toBe('')
    }
  })
})
