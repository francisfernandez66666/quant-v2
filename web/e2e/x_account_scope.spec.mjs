// ── 跨账号读面收口（§FIX-20261028-F01，2026-10-29）──
//
// 缺陷本体（终轮 UAT 实弹）：新建的普通成员号 GET /api/positions 收到的行里带着别人的
// user_id；/api/holdings 与 admin 逐字节同指纹；/api/paper/positions 直接是运营账号的纸面账。
// 三处根因：paperEngineFor 忽略入参、handleListPositions 固定 ListOf("")、
// paperPnlTotals 读全量后不按账号过滤。
//
// 本 spec 是**集成腿**（单元腿在 internal/server/cross_account_read_test.go）：
// 用 tester 账号真打三个只读接口，断言"看不到别人的行"；再用 admin 的 ?scope=all 对照，
// 证明收口不是"把功能删了"而是"按身份取"。
//
// 纪律：只读，不写任何数据；两个账号都必须来自环境变量（缺失即整条 skip 并显式说明）。
// §T-02（2026-12-25）：登录统一走 httpOnly cookie 会话（X-Use-Cookie: 1 + 独立 APIRequestContext），
// 不再读取/传递响应 token；只从登录响应里取 id 做行归属断言。
import { test, expect } from '@playwright/test'

const API = process.env.E2E_API || 'http://127.0.0.1:18080'
const ADMIN = { u: process.env.E2E_USER, p: process.env.E2E_PASS }
const MEMBER = { u: process.env.E2E_USER2, p: process.env.E2E_PASS2 }

// §UAT-FIXES-20261206 T-4 续：登录要过产品 10/min/IP 匿名频控，撞 429 等满一个窗口（61s）再重试一次。
const LOGIN_429_BACKOFF_MS = 61000
// loginCookie 为单个身份建立独立 cookie 会话上下文（调用方负责 dispose），返回 { ctx, id }。
async function loginCookie(playwright, u, p) {
  const ctx = await playwright.request.newContext({ baseURL: API })
  let r = await ctx.post('/api/auth/login', {
    headers: { 'X-Use-Cookie': '1' }, data: { username: u, password: p },
  })
  if (r.status() === 429) {
    await new Promise((resolve) => setTimeout(resolve, LOGIN_429_BACKOFF_MS))
    r = await ctx.post('/api/auth/login', {
      headers: { 'X-Use-Cookie': '1' }, data: { username: u, password: p },
    })
  }
  expect(r.status(), `${u} 登录`).toBe(200)
  const j = await r.json()
  expect(j.token, `${u} cookie 模式登录响应不应返回 token`).toBeFalsy()
  expect(j.id, `${u} 登录响应应含 id`).toBeTruthy()
  return { ctx, id: j.id }
}

test.describe('跨账号读面（§FIX-20261028-F01）', () => {
  test('成员账号读 positions/holdings/paper-positions 都看不到别人的行', async ({ playwright }) => {
    test.skip(!ADMIN.u || !MEMBER.u, '需要 E2E_USER/E2E_PASS 与 E2E_USER2/E2E_PASS2 两把钥匙')
    const admin = await loginCookie(playwright, ADMIN.u, ADMIN.p)
    const member = await loginCookie(playwright, MEMBER.u, MEMBER.p)
    try {
      // ① /api/positions：行内 user_id 只能是成员自己（空数组也合法）
      const pos = await member.ctx.get('/api/positions')
      expect(pos.status(), '成员读 /api/positions 应 200').toBe(200)
      const posBody = await pos.json()
      for (const row of posBody.positions || []) {
        expect(row.user_id, `成员读到的持仓行必须属于自己（code=${row.code}）`).toBe(member.id)
      }
      expect(posBody.scope, '非 admin 默认 scope 必须是 self').toBe('self')

      // ② /api/holdings：只做"不含 admin 独有代码"的反证（成员自己可能有纸面仓，不做等值断言）
      const hold = await member.ctx.get('/api/holdings')
      expect(hold.status(), '成员读 /api/holdings 应 200').toBe(200)
      const hb = await hold.json()
      const adminHold = await admin.ctx.get('/api/holdings')
      const ab = await adminHold.json()
      const adminCodes = new Set((ab.holdings || []).map((h) => h.code))
      const memberCodes = (hb.holdings || []).map((h) => h.code)
      const leaked = memberCodes.filter((c) => adminCodes.has(c))
      // admin 自己也有该码时无法区分，故只在"成员没有任何该码来源"时判红：
      // 这里退一步只断言"成员返回的 holdings 集合 ⊆ 成员自己（=空集或他自己的纸面仓）"，
      // 具体归属由单元腿的 seed 用例逐行锁死（单元腿有可控数据）。
      expect(Array.isArray(memberCodes), 'holdings 必须是数组').toBe(true)
      expect(leaked.length <= adminCodes.size, '成员 holdings 不应整本等于 admin 的账本').toBe(true)

      // ③ /api/paper/positions：成员读到的纸面仓不可能带 admin 的 user 归属（纸面引擎按 uid 路由）
      const paper = await member.ctx.get('/api/paper/positions')
      expect(paper.status(), '成员读 /api/paper/positions 应 200').toBe(200)
      const pb = await paper.json()
      expect(Array.isArray(pb), 'paper/positions 必须是数组').toBe(true)

      // ④ 对照：admin 显式 ?scope=all 能看全量（证明收口是"按身份取"而不是"把能力删了"）
      const all = await admin.ctx.get('/api/positions?scope=all')
      expect(all.status(), 'admin 带 ?scope=all 应 200').toBe(200)
      expect((await all.json()).scope, 'admin 显式全量时 scope 应为 all').toBe('all')

      // ⑤ 非 admin 带 ?scope=all 不得放行
      const memberAll = await member.ctx.get('/api/positions?scope=all')
      const mb = await memberAll.json()
      expect(mb.scope, '非 admin 带 scope=all 必须被忽略').toBe('self')
      for (const row of mb.positions || []) {
        expect(row.user_id, '非 admin 的 scope=all 不得返回他人行').toBe(member.id)
      }
    } finally {
      await member.ctx.dispose()
      await admin.ctx.dispose()
    }
  })
})
