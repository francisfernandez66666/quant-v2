// position_flag_body_20261211.test.jsx — 锁仓标记请求体非空（2026-12-11）。
//
// 历史缺陷：setPositionFlag 误把请求体写在 `body:` 上，而 request/requestInner 只序列化
// `opts.data` ⇒ 请求体为空字符串 ⇒ 后端 json.Decode 报 `invalid json: EOF`
// （前端表现为「锁仓标记写入失败：invalid json: EOF」）。
// 本文件锁住：
//   ① PATCH 走 /api/positions/{code}/flags，方法为 PATCH；
//   ② 请求体是合法的非空 JSON（哪怕是空 patch 也必须是 `{}`，绝不能是 undefined/空串）；
//   ③ 传入的标记字段原样进请求体（不丢键）。
// English: locks the non-empty JSON body fix for the hold-only flag PATCH call.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { setPositionFlag } from '../api/index.js'

const okResponse = (body) => ({
  ok: true,
  status: 200,
  json: async () => body,
})

describe('setPositionFlag 请求体（§HOLD-ONLY 2026-12-11）', () => {
  let fetchMock

  beforeEach(() => {
    localStorage.clear()
    fetchMock = vi.fn(async () => okResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('带标记时 PATCH 体是非空 JSON，且键值原样保留', async () => {
    await setPositionFlag('000995', { hold_only: true, defensive: false })
    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [url, opts] = fetchMock.mock.calls[0]
    expect(url).toContain('/api/positions/000995/flags')
    expect(opts.method).toBe('PATCH')
    // 核心断言：body 必须是字符串且能解析出对象（旧实现是 undefined ⇒ 后端 EOF）
    expect(typeof opts.body).toBe('string')
    expect(JSON.parse(opts.body)).toEqual({ hold_only: true, defensive: false })
  })

  it('未传 patch 时也发 `{}`，绝不发空体（后端 json.Decode 不接受 EOF）', async () => {
    await setPositionFlag('000995')
    const [, opts] = fetchMock.mock.calls[0]
    expect(typeof opts.body).toBe('string')
    expect(opts.body).toBe('{}')
  })

  it('代码做 URL 编码，带特殊字符不会拼出错误路径', async () => {
    await setPositionFlag('600000.SH', { priority: 2 })
    const [url, opts] = fetchMock.mock.calls[0]
    expect(url).toContain('/api/positions/600000.SH/flags')
    expect(JSON.parse(opts.body)).toEqual({ priority: 2 })
  })
})
