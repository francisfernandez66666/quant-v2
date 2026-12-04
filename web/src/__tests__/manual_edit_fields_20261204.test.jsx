// §MANUAL-ANCHOR-HIGH（2026-12-04 owner 定稿）前端行为锁：
//   ① 历史手动持仓的锚点/最高价/成本价走 op=edit_fields 直接编辑（不是加减仓间接维护）；
//   ② 加减仓只改成本价，锚点/最高价对它们只读；
//   ③ api 层 edit_fields 校验：三格至少给一格、成本价必须 >0、锚点/最高价允许 0（清空）。
//
// 这里测 api 层的纯校验（抛错发生在 request 之前，不发真实请求），
// 组件形状与 op 名由门禁 §303 静态锁 + 后端 store 行为测试覆盖，两条腿互补。
import { describe, it, expect, beforeEach, vi } from 'vitest'
import * as api from '../api/index.js'

describe('§MANUAL-ANCHOR-HIGH edit_fields 载荷校验', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
  })

  it('三格全给（含锚点/最高价 0 清空）⇒ 不抛校验错，op 原样透传', async () => {
    // 发请求会走 request()，这里只验证"校验分支放行"：用 fetch 桩吞掉真实请求。
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue({
      ok: true, status: 200, json: async () => ({ status: 'ok', adjust: { op: 'edit_fields' } }),
    })
    try {
      // 关键：0 不能被当成"没填"——edit_fields 里锚点/最高价 0 是显式清空。
      await expect(api.adjustManualBook({
        op: 'edit_fields', ts_code: '600580.SH',
        anchor_price: 0, highest_price: 0, cost_price: 18.8,
      })).resolves.toBeTruthy()
    } finally {
      fetchSpy.mockRestore()
    }
  })

  it('一格未给 ⇒ 前端先拒，不发请求', async () => {
    await expect(api.adjustManualBook({
      op: 'edit_fields', ts_code: '600580.SH',
    })).rejects.toThrow(/至少要给一格/)
  })

  it('成本价 0/负数 ⇒ 拒（要清行请用清仓，不是把成本填 0）', async () => {
    await expect(api.adjustManualBook({
      op: 'edit_fields', ts_code: '600580.SH', cost_price: 0,
    })).rejects.toThrow(/成本价必须大于 0/)
    await expect(api.adjustManualBook({
      op: 'edit_fields', ts_code: '600580.SH', cost_price: -1,
    })).rejects.toThrow(/成本价必须大于 0/)
  })

  it('op 词表错误信息含 edit_fields（老错误信息会误导调用方以为没有这个动作）', async () => {
    await expect(api.adjustManualBook({ ts_code: '600580.SH' })).rejects.toThrow(/edit_fields/)
  })
})
