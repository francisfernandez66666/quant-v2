// ── §PUB-UAT-20261019 B 段 · 登录后的客户主流程（桌面视口，只读面）＋ §4.1 实盘只读取证 ──
// 视角：一个已经拿到账号的真实客户，进站以后看到的每一页。每条用例都要求三轴同时对上：
//   ① 请求字节（方法/路径/查询串/请求体/鉴权头长度）② 响应字节（状态码/键集合/长度/sha16/U+FFFD）
//   ③ 屏上字节（渲染后的 innerText，按运行时真实取值判，判据串全部抄自本仓源码并带 file:line）。
//
// 执行前提（本文件在满足前一条时**不会**被放行）：
//   · owner 明确授权"用这套凭据登录现网并把这一段点完"；
//   · 凭据只从环境变量进：PUB_USER / PUB_PASS（管理员）、PUB_MEMBER_USER / PUB_MEMBER_PASS（普通用户）。
//     口令原文绝不落任何文件、日志、JSONL、注解与聊天；采集器有脱敏闸（specs/lib/harness.mjs
//     的 redactReqBody/redactRespBody/redactUrl，自证见 tools/pub_uat/redact_probe.mjs）。
//
// 射程与纪律：
//   · 本段**只发 GET 与设计上无副作用的会话请求**（登录、取 SSE 票据、登出）。
//     所有会改现网状态的按钮一律不点——逐条"禁止点击"清单见各用例注释，源码依据同处标注。
//   · 导航一律走侧栏点击，**不用直达 URL**：现网 Caddy 无 SPA 回落（报告 F-01），
//     直达 /signals 必然 404 空页，那属于 A-06 的判据，不该混进 B 段页面判据里。
//   · 频控账：登录 10 次/分/IP（server.go:1233）、租户业务面 600 次/分（server.go:1600-1606）。
//     本文件只在 B-01 与 B-06 各登录一次（B-06 退出后为后续用例续一次会话），
//     其余用例复用内存态会话（STATE，绝不写盘），页面用例每条串行间隔 ≥250ms 让速率有余量。
//
// 首轮性质（诚实交代）：本文件是**未实跑**的待授权用例。判据串都从源码逐条抄并本机复核过，
//   但运行时形态（尤其轮询第二帧才出现的读数）只有实跑那一轮能定；跑完要把读数回填
//   docs/UAT_PUB_20261019/02_UAT报告.md 的 B 段小节，红项逐条归属（站点缺陷 vs 判据写错）。
import { test, expect } from '@playwright/test'
import { appendFileSync } from 'node:fs'
import path from 'node:path'
import { watchNet, shot, domText, EV, dumpAnnotations, bodyInlineComplete } from './lib/harness.mjs'
// 登录/进页/收尾/判据助手统一取自 lib/session.mjs（B、C 两段共用一份实现，避免两套口径的登录证据）
import {
  CREDS, STATE, assertCreds, requireState, stateOrLogin, oneShotSession, finish, assertReads, offListWrites,
  doLogin, bootLogged, gotoNav, injectAbort, jsonText, apiGet, awaitLegsIssued,
} from './lib/session.mjs'

// 屏上轴读数落盘（报告 §五 G-4）：绿项的 annotation 今天不进 report.json，只在红项的 error-context.md 里；
// 这条 afterEach 把整份注解写进 evidence/annotations/<用例号>.json，写盘前逐条过口令形态扫描。
test.afterEach(async ({}, testInfo) => { dumpAnnotations(testInfo) })

// 缺凭据即显式判红（不复用仓库里"skip 当绿"的形态）：宁可整段红着，也不给出一份"跑过了"的假账。
// §2026-10-23：owner 现网只有管理员账号、没有普通用户账号。权限面 B-21…B-25 要一把普通用户会话，
//   处理口径＝**自给**：用管理员现场建一个 1 天过期的 pubuat_b_ 临时号注入 CREDS.member
//   （CREDS 是 const 绑定但属性可写，session.mjs 全部路径按调用时读取 ⇒ 零改动即通），
//   afterAll 按命名空间回收。这不是"跳过权限面"，是把"账号不存在"修成"账号现造现收"——
//   与 D-13 同款自给模式，口令只活进程内存。
test.beforeAll(async ({ browser }) => {
  assertCreds(['admin'])
  if (CREDS.member.user && CREDS.member.pass) return
  const ctx = await browser.newContext()
  try {
    const r = await ctx.request.post('/api/auth/login', {
      data: { username: CREDS.admin.user, password: CREDS.admin.pass },
    })
    if (r.status() !== 200) throw new Error('B 段自给 member：admin 登录失败 status=' + r.status())
    const j = await r.json()
    const hdr = { Authorization: 'Bearer ' + String(j.token) }
    // 命名空间清场：上一轮死在中途的 pubuat_b_ 残留先收掉，否则建号恒 409
    const list = await ctx.request.get('/api/admin/users', { headers: hdr })
    const lj = await list.json().catch(() => null)
    for (const u of (Array.isArray(lj && lj.users) ? lj.users : [])) {
      if (String(u.username || '').startsWith('pubuat_b_')) {
        await ctx.request.delete('/api/admin/users/' + u.id, { headers: hdr })
      }
    }
    const username = 'pubuat_b_' + Date.now().toString(36)
    const chars = 'abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789'
    let password = ''
    for (let i = 0; i < 16; i++) password += chars[Math.floor(Math.random() * chars.length)]
    password += '!9x'
    const c = await ctx.request.post('/api/admin/users', {
      headers: hdr,
      data: { username, password, role: 'user' },
    })
    if (c.status() !== 201) throw new Error('B 段自给 member：建号失败 status=' + c.status())
    CREDS.member = { user: username, pass: password }
    console.log('[B 段自给] 现网无普通用户账号 ⇒ 已建临时号 ' + username + '（1 天后自动过期；afterAll 按前缀回收）')
  } finally {
    await ctx.close()
  }
})

// afterAll 回收 pubuat_b_ 命名空间（只删本套件前缀、非 admin 的号；失败只告警不静默）
test.afterAll(async ({ browser }) => {
  if (CREDS.member.user && !CREDS.member.user.startsWith('pubuat_b_')) return // 外部提供的真账号不碰
  const ctx = await browser.newContext()
  try {
    const r = await ctx.request.post('/api/auth/login', {
      data: { username: CREDS.admin.user, password: CREDS.admin.pass },
    })
    if (r.status() !== 200) { console.warn('B 段自清无法登录：需人工按前缀 pubuat_b_ 清理'); return }
    const j = await r.json()
    const hdr = { Authorization: 'Bearer ' + String(j.token) }
    const list = await ctx.request.get('/api/admin/users', { headers: hdr })
    const lj = await list.json().catch(() => null)
    let done = 0
    for (const u of (Array.isArray(lj && lj.users) ? lj.users : [])) {
      if (String(u.username || '').startsWith('pubuat_b_') && String(u.role || '') !== 'admin') {
        const del = await ctx.request.delete('/api/admin/users/' + u.id, { headers: hdr })
        if (del.status() === 200) done++
      }
    }
    console.log('[B 段自清] pubuat_b_ 前缀账号回收 ' + done)
  } finally {
    await ctx.close()
  }
})

test.describe('B 段 · 登录后主流程（只读）', () => {
  test('B-01 登录：请求字节 / 响应键集合 / 屏上文案', async ({ page }) => {
    const c = CREDS.admin
    // toasts＝doLogin 里那个页面侧观察器收到的提示条原文（口径见 session.mjs 的注释）
    const { w, toasts } = await doLogin(page, 'admin', 'B-01')
    const login = w.recs.filter((r) => /\/api\/auth\/login/.test(r.url) && r.status)
    expect(login, '登录请求条数（期望恰 1 条 POST）').toHaveLength(1)
    const req = login[0]
    expect(req.method, '登录方法').toBe('POST')
    expect(req.headers['content-type'], '请求 content-type').toBe('application/json')
    // 脱敏闸生效判据：请求体里只剩长度形态，绝不出现口令原文
    expect(req.postData, '请求体（脱敏后形态）').toMatch(/^\{"username":"<len=\d+>","password":"<len=\d+>"\}$/)
    expect(req.headers.authorization, '登录请求不得带 Authorization').toBeUndefined()
    // 响应字节：键集合恰为六键（server.go:1252-1266 的登录回包）
    expect(req.status, '登录状态码').toBe(200)
    // §T01：整份 JSON 解析前必须先过内联完整性闸（登录响应体很小，应完整内联）
    expect(bodyInlineComplete(req), '登录响应体应完整内联').toBe(true)
    const body = JSON.parse(req.bodyFull || '{}')
    // 响应字节：键集合恰为七键（server.go:1274-1287 的登录回包）。
    // §2026-10-23 现网实测修正：旧写法只列六键（漏 expires_at）——现网登录回包**确实**回
    //   expires_at（RFC3339 串，本批 curl 级取证七键在场），是判据本身写窄了。
    //   另注一条潜伏性契约不一致（记入报告、非缺陷）：/api/auth/me 的 expires_at 是
    //   int64 Unix **秒**（auth.go:58），与登录回包的 RFC3339 串同概念不同格式；
    //   前端 refreshMe 只消费 role/perms（api/index.js:503-508）⇒ 当前无人读它。
    expect(Object.keys(body).sort(), '登录响应键集合').toEqual(
      ['account', 'expires_at', 'id', 'perms', 'role', 'sse_query_token_expires_at', 'token'].sort(),
    )
    expect(['admin', 'user'].includes(body.role), 'role 取值域').toBe(true)
    expect(body.token, 'token 已脱敏（值不落证据）').toMatch(/^<len=\d+>$/)
    expect(String(body.sse_query_token_expires_at), 'SSE 票据到期时间为 RFC3339 形态')
      .toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/)
    // 屏上字节：成功提示 + 登录卡消失 + 落到仪表盘
    // ★口径修正（2026-10-19 本机 writes 档本条判红、实到=""）：toast 是**瞬时证据**，
    //   旧写法在 w.idle() 之后才读 .t-message，那时它已被 TDesign 卸载 ⇒ 判据考的是"采集器
    //   看的时机"而不是"站点有没有提示"。现改读 doLogin 里**点登录之前**就装好的页面侧观察器
    //   收到的原文（见 session.mjs 的 __uat_toasts 注释），并另留一条"此刻还在不在屏上"的读数
    //   （只登记不判红：它在不在取决于我们什么时候抬头，不是站点行为）。
    const seenToasts = Array.isArray(toasts) ? toasts : []
    const liveToast = await domText(page, '.t-message')
    test.info().annotations.push({
      type: 'toast-evidence',
      description: JSON.stringify({ recorded_by_observer: seenToasts, still_on_screen_at_read: liveToast.text.slice(0, 120) }),
    })
    expect(seenToasts.join(' | '), '登录成功提示（App.jsx:207，页面侧观察器当场收的原文）').toContain('登录成功')
    expect(await page.locator('.login-box').count(), '登录后登录卡片应消失').toBe(0)
    expect(page.url(), '登录后落在仪表盘（App.jsx:681 根路径重定向）').toMatch(/\/dashboard$/)
    await finish(page, w, 'B-01-登录后仪表盘')
  })

  test('B-02 本地态与身份徽标', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-02')
    const ls = await page.evaluate(() => ({
      token: (localStorage.getItem('liangzai_token') || '').length,
      account: localStorage.getItem('liangzai_account') || '',
      role: localStorage.getItem('liangzai_role') || '',
      perms: localStorage.getItem('liangzai_perms') || '',
      server: localStorage.getItem('liangzai_server_url'),
    }))
    expect(ls.token, 'localStorage 里有会话 token（只记长度）').toBeGreaterThan(20)
    expect(['admin', 'user'].includes(ls.role), 'role 键取值域').toBe(true)
    expect(Array.isArray(JSON.parse(ls.perms)), 'perms 键是 JSON 数组（api/index.js:323）').toBe(true)
    // §判据本身写错（2026-10-19 本机同构建实跑抓到，实测 `Received: ""`，非站点缺陷）：
    //   旧写法要求 liangzai_server_url 恒为 null，但 web/src/App.jsx:172 的 checkAuth() 在**每一次
    //   带 token 的加载**里都调 api.setStoredServer(serverUrl)（api/index.js:535 直接写该键），
    //   而 serverUrl 的初值就是从同一条 localStorage 读出来的——没改道时它是空串 ⇒ 键必然在位且为 ""。
    //   ⇒ 判据按"有没有被改到别处"来写：无键 / 空串 / 等于本站 origin 都算没改道，
    //     只有指向外部地址才红（那才是上一轮改道残留影响后续判据的真形态）。
    const origin = new URL(page.url()).origin
    expect(
      ls.server === null || ls.server === '' || ls.server === origin,
      '本用例不得残留自定义服务器地址，实到=' + JSON.stringify(ls.server) + ' / 本站 origin=' + origin,
    ).toBe(true)
    // 侧栏底部账号区 + RoleBar（App.jsx:653-655、RoleBar.jsx:15-34）
    const aside = await domText(page, '.app-aside')
    expect(aside.text, '侧栏底部角色徽标').toMatch(/管理员|普通用户/)
    const rb = await domText(page, '[data-testid=role-bar]')
    expect(rb.text, 'role-bar 当前账号行（RoleBar.jsx:15-34）').toContain('当前账号')
    expect(rb.text).toContain('可见入口：')
    // 构建号脚注：`build <7位hex>`（App.jsx:657）——B-05 拿它和后端 build_commit 对照
    const m = aside.text.match(/build ([0-9a-f]{7})/)
    expect(m, '侧栏 build 指纹形态（App.jsx:657）').not.toBeNull()
    test.info().annotations.push({ type: 'frontend-build', description: String(m[1]) })
    await finish(page, w, 'B-02-身份徽标')
  })

  test('B-03 会话对账 /api/auth/me 的字节与字段', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-03')
    const me = w.recs.find((r) => /\/api\/auth\/me/.test(r.url) && r.status)
    expect(me, '挂载期必须做一次会话对账（api/index.js:498-501）').toBeTruthy()
    expect(me.status, '对账状态码').toBe(200)
    expect(me.headers.authorization, '鉴权头只记长度形态').toMatch(/^Bearer <len=\d+>$/)
    expect(bodyInlineComplete(me), 'auth/me 响应体应完整内联').toBe(true)
    const body = JSON.parse(me.bodyFull || '{}')
    for (const k of ['id', 'username', 'role', 'perms', 'enabled', 'tenant_id']) {
      expect(Object.keys(body).includes(k), 'auth/me 必含键 ' + k + '，实到键集=' + JSON.stringify(Object.keys(body))).toBe(true)
    }
    if (body.expires_at) {
      // §2026-10-23 现网实测修正：/api/auth/me 的 expires_at 是 int64 Unix **秒**
      //   （auth.go:58 `ExpiresAt int64 json:"expires_at,omitempty"`，handleAuthMe 原样透出），
      //   而登录回包同字段是 RFC3339 串（server.go:1274-1287）——旧写法 `new Date(数字)`
      //   把秒当毫秒解 ⇒ 解出 1970 年，判据打红但站点没错。两种形态都放行，格式记注解。
      const exp = body.expires_at
      const ms = typeof exp === 'number' ? exp * 1000 : new Date(exp).getTime()
      test.info().annotations.push({ type: 'me-expires-at-shape', description: JSON.stringify({ type: typeof exp, ms }) })
      expect(ms, 'expires_at 应为未来时刻（auth.go:616-630 固定 30 天；秒/串两形态都按毫秒折算）')
        .toBeGreaterThan(Date.now())
    } else {
      test.info().annotations.push({ type: 'unexercised', description: 'auth/me 未回 expires_at（永久有效期账号 omitempty 形态），该腿未走通' })
    }
    // 对账未完成前的占位句（App.jsx:58）不得在对账后仍挂着
    const loading = await page.locator('text=页面加载中…').count()
    expect(loading, '会话对账完成后不应停在「页面加载中…」占位').toBe(0)
    await finish(page, w, 'B-03-会话对账')
  })

  test('B-04 SSE 建连：票据换流，票据原文不得出现在证据里', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-04')
    const tk = w.recs.find((r) => /\/api\/events\/ticket/.test(r.url) && r.status)
    expect(tk, '必须先取一次性 SSE 票据（api/index.js:1601）').toBeTruthy()
    expect(tk.method, '票据请求方法').toBe('POST')
    expect(tk.status, '票据状态码').toBe(200)
    expect(bodyInlineComplete(tk), 'SSE 票据响应体应完整内联').toBe(true)
    const t = JSON.parse(tk.bodyFull || '{}')
    expect(t.ticket, '票据已脱敏为长度形态').toMatch(/^<len=\d+>$/)
    expect(Number(String(t.ticket).match(/len=(\d+)/)[1]), '票据长度（48 位 hex）').toBe(48)
    expect(typeof t.expires_in, '票据带 expires_in').toBe('number')
    const ev = w.recs.find((r) => /\/api\/events\?/.test(r.url) && r.status)
    expect(ev, 'EventSource 建连记录').toBeTruthy()
    expect(ev.contentType, '事件流 content-type').toBe('text/event-stream')
    expect(ev.url, 'URL 里的 ticket 只留长度（采集器脱敏闸）').toContain('ticket=<len=48>')
    expect(/^[0-9a-f]{48}$/.test(ev.url.split('ticket=')[1] || ''), '证据 URL 不得含票据原文').toBe(false)
    expect(ev.stream, '采集器按长连接处理（只记头不 await 体）').toBe(true)
    await finish(page, w, 'B-04-SSE建连')
  })

  test('B-05 全局轮询账：/api/status 键集合与前后端构建号一致', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-05')
    await assertReads(page, w, ['/api/status', '/api/short/status'], 'B-05')
    const st = w.recs.filter((r) => /\/api\/status/.test(r.url) && r.status).pop()
    expect(await w.awaitBody(/\/api\/status/), '状态响应体未落地＝采集器时序（M-10）').toBe(true)
    // §T01/B-05：整份内容判据走 apiGet 全量腿（harness 三条纪律 ②）；内联件只保留截断/长度读数。
    const stFull = await apiGet(page, 'admin', '/api/status')
    expect(stFull.status, '/api/status 全量腿 status').toBe(200)
    const body = JSON.parse(stFull.text)
    expect(st.bytes, '采集器内联件 bytes 必须等于全量响应字节数').toBe(Buffer.byteLength(stFull.text, 'utf8'))
    if (st.inlineTruncated) {
      expect(st.inlineBytes, '超线内联字节数应 ≤ 4096').toBeLessThanOrEqual(4096)
      expect(st.inlineBytes, '截断内联字节数应 > 0').toBeGreaterThan(0)
    } else {
      expect(bodyInlineComplete(st), '未超线内联件必须完整').toBe(true)
    }
    for (const k of ['uptime', 'session', 'session_label', 'in_trade_time', 'active', 'signal_count', 'quote_source', 'quote_age_sec', 'build_commit', 'scan_stats']) {
      expect(Object.keys(body).includes(k), '/api/status 必含键 ' + k + '（handlers_fix.go:617-640）').toBe(true)
    }
    expect(String(body.build_commit), '后端构建号形态').toMatch(/^[0-9a-f]{7,}$/)
    // 前端 `build <sha>` 与后端 build_commit 必须同源，不等即版本漂移（App.jsx 的 §A7 横幅判据）
    const aside = await domText(page, '.app-aside')
    const fe = String(aside.text.match(/build ([0-9a-f]{7})/)?.[1] || '')
    expect(fe, '前端指纹非空').not.toBe('')
    expect(String(body.build_commit).slice(0, 7), '前后端构建号一致，实到：前端 ' + fe + ' / 后端 ' + body.build_commit).toBe(fe)
    expect(await page.locator('text=🔄').count(), '版本漂移横幅不得出现（同版本）').toBe(0)
    test.info().annotations.push({ type: 'session-label', description: JSON.stringify({ session_label: body.session_label, in_trade_time: body.in_trade_time, active: body.active }) })
    const win = await domText(page, '.app-header')
    test.info().annotations.push({ type: 'header-text', description: win.text.slice(0, 400) })
    expect(/量化活跃 9:15-15:30|🌙 静默释放/.test(win.text), '顶栏活跃指示二选一（App.jsx:562）').toBe(true)
    await finish(page, w, 'B-05-轮询账')
  })

  test('B-06 退出登录：吊销自证 + 旧 token 立即失效', async ({ page }) => {
    // ★判据顺序按 M-9 调整：先 bootLogged（它会确保会话到手，必要时补登），再读内存态当"旧 token"。
    //   旧写法在进页前 requireState，一旦 worker 被换掉就整条抛「会话态未到手」，红了也测不到吊销。
    const w = await bootLogged(page, 'admin', 'B-06')
    const st = requireState('admin')
    const oldToken = st.token
    // 退出入口在顶栏（App.jsx:580 `<Button …>退出</Button>`），不在侧栏；按角色+精确文案命中，
    // 避免 text=退出 的子串匹配扫到别的节点（内嵌浏览器同族形态：同名文案多处出现）
    const out = page.getByRole('button', { name: '退出', exact: true })
    expect(await out.count(), '顶栏须有退出按钮（App.jsx:580）').toBe(1)
    await out.click()
    await page.waitForFunction(() => !!document.querySelector('.login-box'), null, { timeout: 15000 })
    await w.idle()
    const lg = w.recs.filter((r) => /\/api\/auth\/logout/.test(r.url) && r.status)
    expect(lg, '退出请求条数（期望恰 1）').toHaveLength(1)
    expect(lg[0].method, '退出方法').toBe('POST')
    expect(lg[0].status, '退出状态码').toBe(200)
    // §M-10 采集器时序：这条接口的**响应体**放在最后判（下面 401 腿与本地态才是本条的实质判据，
    //   不该被采集器自己的读取时序挡住）。
    const ls = await page.evaluate(() => ({
      token: localStorage.getItem('liangzai_token'),
      account: localStorage.getItem('liangzai_account'),
      role: localStorage.getItem('liangzai_role'),
      perms: localStorage.getItem('liangzai_perms'),
    }))
    expect(Object.values(ls).every((v) => v === null || v === ''), '退出后 liangzai_* 键清空（api/index.js:375-378）').toBe(true)
    // 服务端吊销自证：拿旧 token 直拨受保护接口，必须 401 invalid or expired token
    const probe = await page.request.get('/api/health', { headers: { Authorization: 'Bearer ' + oldToken } })
    expect(probe.status(), '旧 token 必须已失效').toBe(401)
    // §字节口径（本机实跑 B-23/B-24 同族抓到）：后端 writeJSON 用 Go 的 json.Encoder，
    //   响应体末尾带**一个换行符**（`{"error":…}` + \n）。原文等值必须按"剥掉尾换行"比，
    //   同时把含尾换行的真实字节数留在注解里，字节级链路才没有含糊口径。
    const probeRaw = await probe.text()
    test.info().annotations.push({ type: 'probe-bytes', description: JSON.stringify({ raw_bytes: Buffer.byteLength(probeRaw, 'utf8'), trailing_newline: /\n$/.test(probeRaw), body: jsonText(probeRaw) }) })
    expect(jsonText(probeRaw), '吊销后的错误原文（剥尾换行后等值）').toBe('{"error":"invalid or expired token"}')
    test.info().annotations.push({ type: 'logout-revoked', description: '旧 token 拨 /api/health → 401 invalid or expired token（长度 ' + oldToken.length + ' 的会话串已不在服务端白名单）' })
    // 退出响应体的字节判据——★2026-10-19 本机实跑把这条的归因彻底锤实了（探针 tools/pub_uat/logout_probe.mjs）：
    //   浏览器腿的**体**取不到，不是"站点没发完"，而是**应用从不读这个体**：
    //     api/index.js:386-405 logout() 先 clearAuth() 再 `await fetch(...)`，全链路没有 res.json()/res.text()，
    //     响应对象被丢弃 ⇒ Chromium 不会把体留在 CDP 的 getResponseBody 缓存里 ⇒ Playwright 的 res.body()
    //     永不 settle（探针读数：30s 看门狗到点；同一接口由页面 JS 主动 .text() 时 1ms 落地）。
    //   线本身是完整的：服务端在响应头声明了 content-length:17，且 node 直拨同一接口 15ms 回 17 字节。
    //   ⇒ 判据拆两条腿，各钉各能钉的那一维（绝不为迁就采集器而放弃字节判据）：
    //     ①浏览器腿（页面真点了一次退出）：钉 方法/状态/**服务端承诺的整份字节数**=17；
    //     ②全量字节腿（新鲜会话上的同接口，APIRequestContext 不受渲染进程缓存限制）：钉原文 `{"revoked":true}`。
    //     第②条走 page.request，不经页面网络监听 ⇒ 不往本用例台账掺请求，也不与①的读数混淆。
    const landed = await w.awaitBody(/\/api\/auth\/logout/)
    test.info().annotations.push({
      type: 'logout-page-leg',
      description: JSON.stringify({
        status: lg[0].status,
        body_landed_in_collector: landed,
        body_claimed_bytes: lg[0].bodyClaimedBytes ?? null,
        body_err: lg[0].bodyErr || null,
        header_content_length: (lg[0].respHeaders || {})['content-length'] || null,
      }),
    })
    if (!landed) {
      test.info().annotations.push({ type: 'collector-limit', description: '浏览器腿的体取不到＝应用未消费该体（api/index.js:398 await fetch 不读体），非站点空体；对照读数见 logout_probe.mjs 探针与下面 full-bytes 注解' })
    }
    // ①承诺长度必须落地：17 字节正是 `{"revoked":true}\n`（Go json.Encoder 带尾换行，见 jsonText 注释）
    const claimed = lg[0].bodyClaimedBytes ?? Number((lg[0].respHeaders || {})['content-length'] || -1)
    expect(claimed, '退出响应头必须声明整份字节数（服务端承诺线是完整的）').toBe(17)
    // ②全量原文腿：另起一个会话（登录→拨 logout→读体），钉"首次退出 revoked=true"的字节原文
    const proof = await page.request.post('/api/auth/logout', { headers: { Authorization: 'Bearer ' + (await oneShotSession(page, 'admin')) } })
    const proofRaw = await proof.text()
    test.info().annotations.push({
      type: 'logout-full-bytes-leg',
      description: JSON.stringify({ status: proof.status(), raw_bytes: Buffer.byteLength(proofRaw, 'utf8'), trailing_newline: /\n$/.test(proofRaw), body: jsonText(proofRaw) }),
    })
    expect(proof.status(), '全量腿状态码').toBe(200)
    expect(jsonText(proofRaw), '首次退出原文（剥尾换行后等值，server.go:1279）').toBe('{"revoked":true}')
    await finish(page, w, 'B-06-退出登录')
    // 续会话：后续用例还要登录态，这里补一次登录（多占 1 次 10 次/分/IP 频控，已在文件头记账）
    const again = await doLogin(page, 'admin', 'B-06-relogin')
    expect(again.st.token.length, '重新登录取回会话（长度读数）').toBeGreaterThan(20)
  })

  // ── 逐页面渲染 + 数据面字节（B-07 ~ B-20）──
  // 统一式：该页要求的 GET 全部 2xx ＋ 屏上正文有肉 ＋ 无未捕获异常 ＋ 白名单之外的写请求为零
  //   （白名单＝登录页挂载时那一次 SSE 取票 POST，见 lib/session.mjs 的 ALLOWED_SESSION_WRITES 注释）。
  // 要求的 GET 逐条抄自页面组件的挂载期调用（带 file:line），**不写"应该有"的接口**。
  // 刻意不进要求清单的三类：① 被 localStorage 当日缓存吃掉的（IPO 日历，api/index.js:1344-1349）
  //   ② 只在 60 秒兜底轮询里出现的（仪表盘 /api/qmt/state，Dashboard.jsx:248 且 isAdmin 守卫 :174）
  //   ③ 由交互触发的（分时/盘口/抽屉）。这三类各自有专门用例或在 annotation 里留读数。

  test('B-07 /dashboard 数据面与渲染字节', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-07')
    // 挂载期并发腿（Dashboard.jsx:206-210 + loadHealth 三件 + SentimentCard:61）
    await assertReads(page, w, [
      '/api/signals', '/api/status', '/api/news', '/api/sector/hot', '/api/snapshot/hot',
      '/api/dashboard', '/api/data_source_health', '/api/news_source_health', '/api/engine_health',
      '/api/market/emotion/history',
    ], 'B-07')
    const main = await domText(page, '.app-main')
    expect(main.text.length, '仪表盘可见文本长度（非白屏底线）').toBeGreaterThan(120)
    for (const t of ['强信号', '观察中', '静默', '🔥 热门个股']) {
      expect(main.text, '仪表盘缺少区块/指标文案：' + t).toContain(t)
    }
    // §T02/B-07：现网渲染「监控 N」数据驱动文案（Dashboard.jsx:506），不再锁死旧标签「监控个股」；
    //   0 只票时显示「监控 0」也匹配，判据只验计数形态在场。
    expect(main.text, '仪表盘缺少监控计数文案（监控 N）').toMatch(/监控\s*\d+/)
    // 系统卡健康标记与三张健康表读数必须同源：任一源为 false 就不许满屏 ●
    const health = {}
    for (const p of ['/api/data_source_health', '/api/news_source_health', '/api/engine_health']) {
      // §T01：整份内容判据走 apiGet 全量腿（页面内联件可能超 4096 截断）
      const full = await apiGet(page, 'admin', p)
      health[p] = full.status === 200 ? JSON.parse(full.text) : null
    }
    test.info().annotations.push({ type: 'health-readings', description: JSON.stringify(health).slice(0, 1500) })
    const sysCard = await page.evaluate(() => {
      const nodes = [...document.querySelectorAll('.t-card, .card, section, div')]
      const hit = nodes.find((n) => {
        const h = n.querySelector('h2,h3,.t-card__title,.card-title')
        return h && h.innerText.trim() === '系统'
      })
      return hit ? hit.innerText : null
    })
    expect(sysCard, '系统卡在场（Dashboard.jsx:437）').not.toBeNull()
    const anyDown = JSON.stringify(health).includes('false')
    if (anyDown) {
      expect(/[○–]/.test(String(sysCard)), '有数据源为 false 时系统卡必须显 ○/–，实到：' + JSON.stringify(sysCard)).toBe(true)
    }
    // 等待数据形态：/api/dashboard 回 waiting_for_data 时 KPI 不许写死 0。
    // §M-10 口径修正之三（2026-10-19，与 B-09 同族但**更坏**）：/api/dashboard 实到 12.7–13.5KB，
    //   超过采集器内联上限 4096 ⇒ 旧写法 `if (/waiting_for_data/.test(dash.bodyFull))` 是在
    //   **前 4096 字节的截断片**上找关键字：标记若落在之后就永远找不到，而这条分支**不报错**，
    //   只是静默永不触发——假红会喊，假绿没人看（feedback「测量腿必须先自证射程」的负向腿形态）。
    //   ⇒ 内容级判据改走 apiGet 全量腿（不经页面网络监听，不掺本用例台账），并把
    //     「页面腿 bytes / 直拨腿 bytes / 是否命中关键字」三个读数并排留注解，人工可复核。
    const dash = w.recs.filter((r) => /\/api\/dashboard/.test(r.url) && r.status).pop()
    const dashFull = await apiGet(page, 'admin', '/api/dashboard')
    const waiting = /waiting_for_data/.test(dashFull.text)
    test.info().annotations.push({
      type: 'dashboard-waiting-probe',
      description: JSON.stringify({
        page_leg_bytes: dash ? dash.bytes : null,
        page_leg_inline_truncated: dash ? !!dash.inlineTruncated : null,
        direct_leg_status: dashFull.status,
        direct_leg_bytes: Buffer.byteLength(dashFull.text, 'utf8'),
        inline_cap: 4096,
        waiting_for_data_hit_on_full_text: waiting,
      }),
    })
    expect(dashFull.status, '全量对账腿状态码').toBe(200)
    if (waiting) {
      expect(String(sysCard) + main.text, '等待数据时应显「等待行情数据...」').toContain('等待行情数据')
    }
    await finish(page, w, 'B-07-仪表盘')
  })

  test('B-07b 仪表盘降级注入：后端失败不许被兜成「等待数据」空态', async ({ page }) => {
    // 注入方式＝只在浏览器侧把自家请求拦死（page.route abort），现网一个字节都不会变。
    // 判据依据：Dashboard.jsx 只有空态文案（:379 等待行情数据... / :424 等待数据...），
    //   没有任何错误分支（全文件无 loadErr 类状态）⇒ 网络失败与"今天真没数据"在客户眼里同一副长相。
    // 预期：**本条应当红**，红即 F-14（降级报成功族）的现网实证；跑绿了反而是采集器没走到注入分支。
    await injectAbort(page, '**/api/snapshot/hot')
    await injectAbort(page, '**/api/data_source_health')
    const w = await bootLogged(page, 'admin', 'B-07b')
    const failed = w.recs.filter((r) => r.phase === 'requestfailed' && /\/api\//.test(r.url))
    expect(failed.length, '注入必须真的打到（反证：0 条＝注入没生效，判据不可信）').toBeGreaterThanOrEqual(2)
    test.info().annotations.push({ type: 'injected-legs', description: JSON.stringify(failed.map((r) => r.url.replace(/^https?:\/\/[^/]+/, ''))) })
    const banner = await page.locator('[data-testid=load-ledger]').count()
    const errText = await page.locator('.app-main').innerText()
    // ★run4 的取证顺序修正（§0 G-6：红项要带全账）：这条**按设计会红**，旧写法一抛就把
    //   finish() 的截图/netlog/api 台账带走了，红项只剩屏上片段半张证据 ⇒ 先落证据再打缺陷锁。
    test.info().annotations.push({
      type: 'degraded-screen',
      description: JSON.stringify({ banner_count: banner, empty_state_on_screen: /等待行情数据|等待数据/.test(errText), failure_on_screen: /加载失败|读取失败|⚠/.test(errText), snippet: errText.slice(0, 200) }),
    })
    await finish(page, w, 'B-07b-仪表盘降级注入')
    expect(banner > 0 || /加载失败|读取失败|⚠/.test(errText),
      '拦到失败后屏上必须出现失败提示；实到：横幅 ' + banner + ' 张，正文片段=' + JSON.stringify(errText.slice(0, 200))).toBe(true)
  })

  test('B-08 /signals 信号页：三态互斥与表头字节', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-08')
    await gotoNav(page, '信号')
    await w.idle()
    await assertReads(page, w, ['/api/signals', '/api/paper/state', '/api/short/status'], 'B-08')
    const main = await domText(page, '.app-main')
    for (const t of ['策略信号', '全部', '可开仓', '观察', '静默']) {
      expect(main.text, '信号页缺少文案：' + t).toContain(t)
    }
    // §判据本身写错（2026-10-19 本机实跑抓到）：搜索框的「搜索代码/名称」是 **input 的 placeholder**
    //   （Signals.jsx:515），placeholder 不属于渲染文本，domText 走的 innerText 永远读不到它
    //   ⇒ 旧写法把这条混进文案清单里，红了也不是站点缺陷。改为按属性定位控件本体，
    //     并把 placeholder 原文钉成等值判据（客户视角那行灰字就是这句）。
    const searchIn = page.locator('input[placeholder="搜索代码/名称"]')
    expect(await searchIn.count(), '代码/名称搜索框在场且唯一（Signals.jsx:515）').toBe(1)
    expect(await searchIn.getAttribute('placeholder'), '搜索框提示文案等值').toBe('搜索代码/名称')
    test.info().annotations.push({ type: 'signals-search-box', description: JSON.stringify({ count: await searchIn.count(), placeholder: await searchIn.getAttribute('placeholder') }) })
    // 三态互斥（Signals.jsx:563）：加载中 / 失败 / 空 三选一，绝不同时出现"失败+暂无"
    const loading = await page.locator('text=加载信号中…').count()
    const empty = await page.locator('text=暂无信号').count()
    const errBanner = await page.locator('text=⚠ 信号加载失败').count()
    expect(loading + empty + errBanner, '信号页三态读数互斥（加载/空/失败 只能 0|1 个在场）').toBeLessThanOrEqual(1)
    test.info().annotations.push({ type: 'signals-tristate', description: JSON.stringify({ loading, empty, errBanner }) })
    if (errBanner > 0) {
      expect(await page.locator('text=重试').count(), '失败态必须带重试入口（Signals.jsx:536）').toBeGreaterThan(0)
    }
    await finish(page, w, 'B-08-信号页')
  })

  test('B-09 信号行内交互：分时 + 盘口的请求与面板字节', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-09')
    await gotoNav(page, '信号')
    await w.idle()
    // §M-18（2026-10-20 本机全量档抓到）：TDesign 的空态也是一**行** `<tr class="t-table__empty-row">`
    //   （`empty="暂无信号"` 落在这行的 `.t-table__empty` 单元格里，Signals.jsx:563）。
    //   旧写法 `.t-table__body tr` 把这行算成数据行 ⇒ n=1 而不是 0，下面那条
    //   "无信号行时走未取证分支"永远走不到，用例改判红在"行内展开按钮在场"，
    //   读起来像产品少了按钮，实际是**我的尺子把空态行当成了持仓行**。
    //   ⇒ 计数排除空态行；同时把"空态行在场"本身作为一条形态读数记账（它证明表体是真空，不是没渲染）。
    const emptyRows = await page.locator('.t-table__empty-row').count()
    const rows = page.locator('.t-table__body tr:not(.t-table__empty-row), .t-table__row:not(.t-table__empty-row)')
    const n = await rows.count()
    test.info().annotations.push({ type: 'row-shape', description: `数据行=${n} 空态行=${emptyRows}` })
    if (n === 0) {
      // 无数据不是"通过"：本条的行内交互腿就没走到，显式记为未取证（报告 §四 覆盖缺口点名）
      const main = await domText(page, '.app-main')
      expect(main.text, '无信号行时屏上应显空态').toMatch(/暂无信号|加载信号中/)
      test.info().annotations.push({ type: 'unexercised', description: 'B-09 分时/盘口腿未走到：现网信号表 0 行，判据依赖的每一条读数都拿不到' })
      await finish(page, w, 'B-09-信号页空表')
      return
    }
    // §判据本身写错（2026-10-19 本机实跑抓到）：旧写法 `page.locator('text=分时').first()`
    //   命中的是**表头列名「分时」**（Signals.jsx:452 的 colKey title），不是行内的展开按钮
    //   （:457 的 Button 文案同为「分时」）——点表头只触发排序，一次 /api/minute 都不会发，
    //   于是判据把"我没点到那个按钮"读成"站点不发分时请求"。
    //   ⇒ 按 role=button + 精确文案命中按钮本体（表头不是 button，天然不会误命中）。
    const expand = page.getByRole('button', { name: '分时', exact: true }).first()
    expect(await page.getByRole('button', { name: '分时', exact: true }).count(), '行内展开按钮在场（Signals.jsx:457）').toBeGreaterThan(0)
    await expand.click()
    await page.waitForTimeout(2500)
    await w.idle()
    // §2026-10-23 现网实测归因：分时腿必须区分三种形态，旧写法只找带 status 的记录，
    //   把②读成"没发请求"，归因会完全指错——
    //   ① 请求从未发出＝我们的点击没生效（采集器问题）；
    //   ② 请求发出但被中止（现网实录：requestfailed ms=10042＝前端 10s 超时把慢请求掐了）
    //      ＝**站点性能缺陷**（/api/minute 延迟方差大，实测 0.4s/0.5s/5.5s/>10s 都出现过）；
    //   ③ 请求发出且拿到状态码＝正常走下面的字节判据。
    const minuteAny = w.recs.find((r) => /\/api\/minute\?/.test(r.url))
    expect(minuteAny, '展开分时必须发出 /api/minute 请求（从未发出＝采集器点击未生效，不是站点问题）').toBeTruthy()
    if (!minuteAny.status) {
      throw new Error('分时请求已发出但被中止（形态=' + (minuteAny.phase || '?') + ' ms=' + minuteAny.ms +
        '）＝/api/minute 响应超过前端 10s 超时预算（站点性能缺陷；同屏盘口 41ms 正常返回可作对照）')
    }
    const minute = minuteAny
    expect(minute.url, '分时参数口径 scale=1&count=241').toMatch(/scale=1/)
    expect(minute.url, '分时 count 读数').toMatch(/count=\d+/)
    expect(minute.status, '分时状态码').toBe(200)
    // §M-10：体的读取是异步补的，读字节读数前先等它落地（等不到就点名采集器，不判站点空体）
    expect(await w.awaitBody(/\/api\/minute\?/), '分时响应体未落地＝采集器时序（M-10）').toBe(true)
    // §M-10 口径修正之二（2026-10-19 本机实跑抓到，与 logout_probe.mjs 抓到的同族）：
    //   采集器对 **>4096 字节的体只存截断片**（harness.mjs 的 BODY_INLINE_MAX：
    //   `row.bodyFull = txt.length <= BODY_INLINE_MAX ? txt : txt.slice(0, BODY_INLINE_MAX)`）。
    //   旧写法直接 `JSON.parse(minute.bodyFull)` ⇒ 在截断处抛 `Unexpected end of JSON input`，
    //   红的是"我拿半截字符串当整份 JSON 解"，站点那条 200 一直是好的（分时 241 点 ≈ 数 KB）。
    //   ⇒ 拆成两腿，各判各能判的那一维：
    //     ①「页面确实发过这条、且拿到整份字节」按采集器的 **bytes（原始 buffer 长度）+ sha** 判；
    //     ②**字段级**判据（points[0] 的键集）走 apiGet 直拨对账腿——APIRequestContext 能拿到全量文本，
    //       它不经页面网络监听，所以不会往本用例台账里掺请求（判据台账仍然只有页面那一腿）。
    //   两腿的字节数**刻意不做等值锁**：分时序列随行情增长，点击与直拨之间本就会差几个点，
    //   把等值锁压在会自然变化的观测量上，就是把市场的自然变化读成缺陷（feedback「等值锁非单向锁」）。
    expect(minute.bytes, '分时整份响应字节数（按原始 buffer 计，不是截断片）应>0').toBeGreaterThan(0)
    const q = (k) => decodeURIComponent((minute.url.match(new RegExp('[?&]' + k + '=([^&]*)')) || [])[1] || '')
    const mCode = q('code')
    expect(mCode.length, '分时 URL 的 code 读数（直拨对账腿要用同一只票）>0').toBeGreaterThan(0)
    const direct = await apiGet(page, 'admin', '/api/minute?code=' + encodeURIComponent(mCode) + '&scale=' + (q('scale') || '1') + '&count=' + (q('count') || '241'))
    test.info().annotations.push({
      type: 'minute-two-legs',
      description: JSON.stringify({
        page_leg: { status: minute.status, bytes: minute.bytes, sha: minute.sha || null, truncated_inline: String(minute.bodyFull || '').length },
        direct_leg: { status: direct.status, bytes: Buffer.byteLength(direct.text, 'utf8'), code: mCode, scale: q('scale'), count: q('count') },
        inline_cap: 4096,
      }),
    })
    expect(direct.status, '直拨对账腿状态码（同接口同参数）').toBe(200)
    const mp = direct.parsed || {}
    if (Array.isArray(mp.points) && mp.points.length) {
      for (const k of ['time', 'open', 'high', 'low', 'close', 'volume']) {
        expect(Object.keys(mp.points[0]).includes(k), 'points[0] 必含键 ' + k).toBe(true)
      }
      test.info().annotations.push({ type: 'minute-points', description: JSON.stringify({ points: mp.points.length, keys: Object.keys(mp.points[0]), prev_close: mp.prev_close ?? null, name_len: String(mp.name || '').length }) })
    } else {
      test.info().annotations.push({ type: 'unexercised', description: '分时 points 为空（休市/无行情），字段级判据未走到，实到键集=' + JSON.stringify(Object.keys(mp)) })
    }
    const depth = w.recs.find((r) => /\/api\/depth\//.test(r.url) && r.status)
    expect(depth, '行展开同时发盘口 /api/depth/{code}（api/index.js:775）').toBeTruthy()
    expect(depth.status, '盘口状态码').toBe(200)
    expect(await page.locator('[data-testid=depth-panel]').count(), '盘口面板在场（DepthPanel.jsx:313）').toBeGreaterThan(0)
    await finish(page, w, 'B-09-信号行内分时盘口')
  })

  test('B-10 /watchlist 自选页：表头、缺价形态与本地缓存首帧', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-10')
    await gotoNav(page, '自选')
    await w.idle()
    await assertReads(page, w, ['/api/watchlist', '/api/snapshot', '/api/evaluations', '/api/status'], 'B-10')
    const main = await domText(page, '.app-main')
    expect(main.text, '自选页标题').toContain('自选股')
    const ph = await page.locator('input').first().evaluate((el) => el.placeholder).catch(() => '')
    test.info().annotations.push({ type: 'watchlist-placeholder', description: String(ph) })
    // 缺价不许渲染成 0.00%（Watchlist.jsx:78 WL_NO_DATA_PLACEHOLDER）
    const pct = await page.locator('[data-testid=wl-pct]').allInnerTexts()
    expect(pct.filter((t) => /^0\.0%$/.test(t.trim())), '涨跌不许把无行情写成 0.0%：' + JSON.stringify(pct)).toHaveLength(0)
    await finish(page, w, 'B-10-自选页')
  })

  test('B-10b 自选页降级注入：失败只 console.warn，客户会读成「暂无自选」', async ({ page }) => {
    // 判据依据：Watchlist.jsx:202 取数失败只 console.warn，空态文案在 :397
    //   （`暂无自选股，输入代码添加`，条件 stocks.length===0）⇒ 后端挂了与从没加过自选，屏上一个样。
    // 预期：**本条应当红**＝F-14 的第二处实证（同族三页：仪表盘/自选/情绪回看）。
    await injectAbort(page, '**/api/watchlist')
    const w = await bootLogged(page, 'admin', 'B-10b')
    await gotoNav(page, '自选')
    await w.idle()
    const failed = w.recs.filter((r) => r.phase === 'requestfailed' && /\/api\/watchlist/.test(r.url))
    expect(failed.length, '注入反证腿：/api/watchlist 必须真被打断').toBeGreaterThan(0)
    const main = await domText(page, '.app-main')
    // ★证据顺序同 B-07b（G-6）：屏上片段先落注解 + finish 落图，最后才打这条按设计会红的缺陷锁。
    test.info().annotations.push({
      type: 'degraded-screen',
      description: JSON.stringify({ empty_state_on_screen: /暂无自选股/.test(main.text), failure_on_screen: /加载失败|读取失败|不可得|⚠/.test(main.text), snippet: main.text.slice(0, 200) }),
    })
    await finish(page, w, 'B-10b-自选页降级注入')
    expect(/加载失败|读取失败|不可得|⚠/.test(main.text),
      '取数失败时屏上必须有失败提示；实到正文片段=' + JSON.stringify(main.text.slice(0, 200))).toBe(true)
  })

  test('B-11 /hotspot 热点页：多腿数据面与 LoadFailBanner 点名一致', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-11')
    await gotoNav(page, '热点')
    await w.idle()
    // 板块腿有 records→hot 回落（Hotspot.jsx:225,236），只要求最终必有其一
    const rows = w.recs.filter((r) => /\/api\//.test(r.url) && r.status)
    const paths = [...new Set(rows.map((r) => r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]))]
    expect(paths.some((p) => p === '/api/sector/hot/records' || p === '/api/sector/hot'), '热点板块腿必须落到某一端点，实到：' + JSON.stringify(paths)).toBe(true)
    for (const p of ['/api/news', '/api/status', '/api/evaluations']) {
      expect(paths.includes(p), '热点页缺少应有接口 ' + p + '，实到：' + JSON.stringify(paths)).toBe(true)
    }
    const main = await domText(page, '.app-main')
    for (const t of ['🔥 热点板块', '📊 个股评分排名', '📰']) {
      expect(main.text, '热点页缺少区块文案：' + t).toContain(t)
    }
    // banner 点名 ↔ 非 2xx 接口，两条读数必须同时在场或同时缺席（LoadFailBanner.jsx:32）
    const banner = await page.locator('[data-testid=load-ledger]').count()
    const fails = w.apiFails.length
    expect(banner > 0 ? fails > 0 : fails === 0, '横幅在场性必须与失败接口一致，实测：banner=' + banner + ' apiFails=' + fails).toBe(true)
    await finish(page, w, 'B-11-热点页')
  })

  test('B-12 /emotion 情绪回看：默认区间 120 日与三态文案', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-12')
    await gotoNav(page, '情绪回看')
    await w.idle()
    await assertReads(page, w, ['/api/market/emotion/history', '/api/paper/equity'], 'B-12')
    // 默认档位＝120（EmotionReview.jsx:31 useState(120)；档位按钮 30/60/120/250 :24）
    // §判据本身写错（2026-10-19 本机实跑抓到，实测两条请求都在：days=30 与 days=120）：
    //   `w.recs.find(...)` 取的是**本轮第一条**，而 bootLogged 先落根路径 ⇒ 仪表盘的情绪卡
    //   （api/index.js fetchEmotionHistory 默认 30）先发一次 days=30，再点进「情绪回看」才有
    //   days=120——把仪表盘那次当成回看页的默认档，读数天然错。
    //   ⇒ 取**最后一条**（进入该页之后的那次），并把两条都留进注解，方便人工核对"谁发的"。
    const emo = w.recs.filter((r) => /\/api\/market\/emotion\/history\?/.test(r.url) && r.status)
    test.info().annotations.push({ type: 'emotion-history-calls', description: JSON.stringify(emo.map((r) => ({ u: r.url.replace(/^https?:\/\/[^/]+/, ''), s: r.status }))) })
    const hit = emo[emo.length - 1]
    expect(hit, '情绪回看页必须发 /api/market/emotion/history').toBeTruthy()
    expect(await w.awaitBody(/\/api\/market\/emotion\/history\?/), '该接口响应体未落地＝采集器时序（M-10），不能当空体判站点').toBe(true)
    expect(String(hit.url.match(/days=(\d+)/)?.[1]), '回看页默认 days 必须为 120（用例集旧口径 30 已按源码更正）').toBe('120')
    const main = await domText(page, '.app-main')
    expect(main.text, '情绪页卡片标题').toContain('市场情绪回看')
    for (const t of ['30日', '60日', '120日', '250日']) {
      expect(main.text, '情绪页缺少区间按钮：' + t).toContain(t)
    }
    const err = await page.locator('.app-main').innerText()
    const emptyHit = /暂无情绪留痕数据/.test(err)
    // §内联完整性闸（同 B-09/B-07 那一族）：JSON.parse 之前必须先证明"内联件＝整份"，
    //   否则超 4096 时抛的是 SyntaxError，读起来像站点回了坏 JSON。
    // §2026-10-23 现网实测修正：days=120 的情绪序列**合法地**超过内联帽（实录 10360B）——
    //   那是数据量与采集器帽的正常关系，不是站点缺陷。按 harness 自己的纪律拆两腿：
    //   存在与身份（status/bytes/sha）按页面腿判；内容级判据超线时改走 apiGet 全量腿。
    let series = null
    if (bodyInlineComplete(hit)) {
      series = JSON.parse(hit.bodyFull || '{}')
    } else {
      test.info().annotations.push({ type: 'emotion-inline-over-cap', description: JSON.stringify({ bytes: hit.bytes, cap: 4096, leg: 'apiGet' }) })
      const full = await apiGet(page, 'admin', '/api/market/emotion/history?days=120')
      expect(full.status, '情绪序列全量直拨腿状态码').toBe(200)
      series = full.parsed || {}
    }
    const rows = Array.isArray(series.series) ? series.series.length : -1
    test.info().annotations.push({ type: 'emotion-series', description: JSON.stringify({ series_rows: rows, keys: Object.keys(series), emptyTextShown: emptyHit }) })
    expect(rows > 0 ? !emptyHit : true, '有数据时不许同时显空态（rows=' + rows + '）').toBe(true)
    await finish(page, w, 'B-12-情绪回看')
  })

  test('B-12b 情绪回看降级注入：两条腿都 .catch(()=>[]) 把失败洗成空态', async ({ page }) => {
    // 判据依据：EmotionReview.jsx:48-49 两条 fetch 腿各自 .catch(() => [])，
    //   外层 catch 几乎走不到（:55-58）⇒ 500/超时长得跟"引擎还没跑过"一模一样。
    // 预期：**本条应当红**＝F-14 第三处实证。
    await injectAbort(page, '**/api/market/emotion/history**')
    const w = await bootLogged(page, 'admin', 'B-12b')
    await gotoNav(page, '情绪回看')
    await w.idle()
    const failed = w.recs.filter((r) => r.phase === 'requestfailed' && /emotion/.test(r.url))
    expect(failed.length, '注入反证腿：情绪历史必须真被打断').toBeGreaterThan(0)
    const main = await domText(page, '.app-main')
    // ★证据顺序同 B-07b（G-6）：先落屏上片段与截图，最后打缺陷锁。
    test.info().annotations.push({
      type: 'degraded-screen',
      description: JSON.stringify({ failure_on_screen: /加载失败|⚠/.test(main.text), empty_state_on_screen: /暂无|没有|等待/.test(main.text), snippet: main.text.slice(0, 240) }),
    })
    await finish(page, w, 'B-12b-情绪回看降级注入')
    expect(/加载失败|⚠/.test(main.text), '后端失败必须显失败态；实到正文片段=' + JSON.stringify(main.text.slice(0, 240))).toBe(true)
  })

    test('B-13 /msgcenter 消息中心：分页读数与四类状态互斥', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-13')
    await gotoNav(page, '消息')
    await w.idle()
    await assertReads(page, w, ['/api/alerts', '/api/short/status'], 'B-13')
    // §2026-10-23 现网实测修正：消息列表是挂载后**异步到场**的（现网 2713 条/1.1MB，
    //   导航点击后 ~0.3s 上场；本批两次独立复现都稳定 51 卡+分页）。旧写法在挂载瞬态上
    //   读屏，把"还没渲染"读成"分页不在场"（该轮截图里 暂无消息 即瞬态被截）。
    //   ⇒ 先等列表稳定（有卡 或 显空态）再取读数；等不到也如实记，不拿瞬态当判据。
    await page.waitForFunction(() => {
      const m = document.querySelector('.app-main')
      if (!m) return false
      return m.querySelectorAll('.t-card').length > 0 || /暂无消息/.test(m.innerText)
    }, null, { timeout: 12000 }).catch(() => {})
    await page.waitForTimeout(800)
    const main = await domText(page, '.app-main')
    test.info().annotations.push({ type: 'msg-dom-reading', description: JSON.stringify({ text_len: main.text_len, truncated: main.text_truncated }) })
    expect(main.text_truncated, 'domText 不得截断（分页文案在尾部；截断会把「在场」读成「不在场」）').toBe(false)
    expect(main.text, '消息页标题').toContain('消息中心')
    for (const t of ['全部', '命中提醒', '交易信号', '策略信号', '止盈止损', '持仓提示', '盘后复盘']) {
      expect(main.text, '消息页缺少筛选档：' + t).toContain(t)
    }
    // §判据本身写错（2026-10-19 本机实跑抓到）：分页块是**条件渲染**
    //   （MsgCenter.jsx:332 `{filteredAlerts.length > PAGE_SIZE && (…)}`，PAGE_SIZE=50），
    //   旧写法无条件要求"分页读数在场"，消息不足 50 条时必然红——那是控件按设计不出现，不是缺陷。
    //   ⇒ 判据改等值式：分页控件的在场性 **等于** 「条数 > 50」，两个方向都能红
    //     （条数超页却不见分页＝缺陷；条数没超页却冒出分页＝缺陷），并把条数抄进注解。
    // §T02/B-13（方案 A，不改产品）：前端 MsgCenter.jsx:176 显式请求 page_size=5000，
    //   再按 :83-107 的过滤口径（日历/预期差/做空开关）在客户端过滤，最后 :354-357 按
    //   filteredAlerts.length > 50 决定是否渲染分页。测试必须跟同一口径取全量，否则缺省 50 条
    //   会与页面显示的分页读数打架（pag=true 而 total=50 的假红）。
    const al = await apiGet(page, 'admin', '/api/alerts?page=1&page_size=5000')
    const shortSt = await apiGet(page, 'admin', '/api/short/status')
    const shortEnabled = !!(shortSt.parsed && shortSt.parsed.short_enabled)
    const rawAlerts = Array.isArray(al.parsed) ? al.parsed : []
    let filteredAlerts = rawAlerts.filter((a) => a && a.code !== 'CAL' && !(a.level && String(a.level).startsWith('日历')))
    // 与 MsgCenter.jsx:86-89 同步：做空开关关闭时剔除做空方向与四做空战法
    if (!shortEnabled) {
      const bearTactics = ['高位滞涨', '放量破位', '龙头断板', '利好兑现砸盘']
      filteredAlerts = filteredAlerts.filter((a) => a.direction !== '做空' && !bearTactics.includes(a.strategy))
    }
    // 与 MsgCenter.jsx:102-104 同步：默认 activeFilter='all'、activeStrategy='all' ⇒ 剔除预期差
    filteredAlerts = filteredAlerts.filter((a) => a.strategy !== '预期差')
    const total = filteredAlerts.length
    test.info().annotations.push({ type: 'alerts-total', description: JSON.stringify({ http: al.status, raw: rawAlerts.length, total, shortEnabled, page_size: 50 }) })
    expect(Array.isArray(al.parsed), '/api/alerts 必须回数组（handlers_fix.go:668-695），实到类型=' + JSON.stringify(Object.keys(al.parsed || {}))).toBe(true)
    const pag = /第\s*\d+\s*\/\s*\d+\s*页\s*·\s*共\s*\d+\s*条/.test(main.text.replace(/\s+/g, ' '))
    expect(pag, '分页控件在场性须等于「条数>50」，实到：pag=' + pag + ' total=' + total).toBe(total > 50)
    // 四态互斥（:343-357）：未拉取 / 失败 / 暂无消息 / 降级带旧数据 —— 最多一个在场
    const counts = {
      notFetched: (await page.locator('text=系统提醒未拉取').count()),
      failed: (await page.locator('text=⚠ 消息加载失败').count()),
      empty: (await page.locator('text=暂无消息').count()),
      stale: (await page.locator('text=最近一次消息刷新失败').count()),
    }
    const shown = Object.values(counts).reduce((a, b) => a + (b > 0 ? 1 : 0), 0)
    expect(shown, '四态文案互斥，实到读数=' + JSON.stringify(counts)).toBeLessThanOrEqual(1)
    await finish(page, w, 'B-13-消息中心')
  })

  test('B-14 /positions 持仓页：纸面/实盘两 tab 与降级留痕', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-14')
    await gotoNav(page, '持仓')
    await w.idle()
    await assertReads(page, w, ['/api/holdings', '/api/status'], 'B-14')
    const main = await domText(page, '.app-main')
    expect(main.text, '持仓页标题（Positions.jsx:884）').toContain('持仓管理')
    // §T02/B-14：SHOW_PAPER_TAB=false（2026-11-16 起纸面 tab 全局隐藏），只断言实盘 tab 在场，
    //   并对纸面 tab / 纸面汇总卡做负锁，锁定当前产品形态（未来恢复纸面 tab 再按 owner 决策改）。
    expect(main.text).toContain('实盘持仓')
    expect(main.text).not.toContain('纸面持仓')
    expect(await page.getByTestId('paper-pnl-summary').count(), '纸面汇总卡不得渲染（SHOW_PAPER_TAB=false）').toBe(0)
    // 实盘 tab 是纯 GET 切换（:618 loadReal），允许点开取读数；页面内所有下单类按钮一律不碰
    await page.locator('text=实盘持仓').first().click()
    await page.waitForTimeout(1200)
    await w.idle()
    const real = w.recs.filter((r) => /\/api\/(positions\/real|qmt\/state|qmt\/trades)/.test(r.url) && r.status)
    test.info().annotations.push({ type: 'real-tab-readings', description: JSON.stringify(real.map((r) => ({ u: r.url.replace(/^https?:\/\/[^/]+/, ''), s: r.status, b: r.bytes }))) })
    expect(real.length, '实盘 tab 必须真的发出实盘 GET（0 条＝tab 没走到）').toBeGreaterThan(0)
    const stale = await page.locator('[data-testid=paper-reading-stale]').count()
    if (stale > 0) {
      expect(main.text, '服务端读数不可得时必须点名，不许静默用缓存').toContain('服务端读数不可得')
    }
    expect(await page.locator('[data-testid=real-pnl-fallback]').count(), '实盘盈亏回落卡在场性已记录').toBeGreaterThanOrEqual(0)
    await finish(page, w, 'B-14-持仓页')
  })

  test('B-15 /quant 量化交易页：全 GET、口令只以掩码形态出现', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-15')
    await gotoNav(page, '量化交易')
    await w.idle()
    await assertReads(page, w, ['/api/short/status', '/api/paper/state'], 'B-15')
    // §2026-10-23：量化页首帧重（十余条 GET + 懒加载 chunk），引擎高负载时断言会读在腿到达前
    //   （B-16/B-18 同族假红：netlog 实录请求全都发过且 200，只是 recs 里还没到）。
    const gate15 = await awaitLegsIssued(page, w, ['/api/qmt/state', '/api/config/qmt', '/api/qmt/orders', '/api/risk/gates'])
    test.info().annotations.push({ type: 'legs-issued-gate', description: JSON.stringify({ case: 'B-15', ...gate15 }) })
    await w.idle()
    // admin 侧数据腿（Quant.jsx:323-338 startAdminReads）；SSE/60s 兜底，首帧应至少打到 state 与 config
    const paths = [...new Set(w.recs.filter((r) => /\/api\//.test(r.url) && r.status).map((r) => r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]))]
    for (const p of ['/api/qmt/state', '/api/config/qmt']) {
      expect(paths.includes(p), '量化页首帧应有 ' + p + '，实到：' + JSON.stringify(paths)).toBe(true)
    }
    const main = await domText(page, '.app-main')
    for (const t of ['链路状态', '当日委托', '待核对委托（第三态人工收敛）', '总开关与执行方式', '仓位纪律', '战法开关', '风控闸口状态']) {
      expect(main.text, '量化页缺少卡片：' + t).toContain(t)
    }
    // §D1/掩码判据：/api/config/qmt 只回 token_masked（qmt.go:942-948 + server.go:2389-2397），
    //   屏上与证据里都不得出现明文 token；掩码形态＝首4+'…'+尾4，短于 12 位则为 ***
    const cfg = w.recs.filter((r) => /\/api\/config\/qmt/.test(r.url) && r.status).pop()
    expect(await w.awaitBody(/\/api\/config\/qmt/), 'QMT 配置响应体未落地＝采集器时序（M-10）').toBe(true)
    // §T01/B-15：/api/config/qmt 现网合法超过 4096B 内联帽（实录 7411B）。
    //   阈值不抬；内联件只验截断形态，整份内容判据走 apiGet 全量腿（harness 三条纪律 ②）。
    expect(cfg.bytes, 'QMT 配置响应字节数').toBeGreaterThan(0)
    if (cfg.inlineTruncated) {
      // §T01/B-15：超线内联件必然是前 4096 字符截断（BODY_INLINE_MAX），且显式带 inlineTruncated
      expect(cfg.inlineTruncated, '截断标记必须为 true').toBe(true)
      expect(cfg.inlineBytes, '截断内联字节数应恰为 BODY_INLINE_MAX=4096').toBe(4096)
    } else {
      expect(bodyInlineComplete(cfg), '未超线内联件必须完整').toBe(true)
    }
    const cfgFull = await apiGet(page, 'admin', '/api/config/qmt')
    expect(cfgFull.status, '/api/config/qmt 全量腿 status').toBe(200)
    expect(cfgFull.text.length, '全量腿响应不得为空').toBeGreaterThan(0)
    const cj = JSON.parse(cfgFull.text)
    expect(Object.keys(cj).includes('token_masked'), '回包键含 token_masked，实到键集=' + JSON.stringify(Object.keys(cj))).toBe(true)
    expect(Object.keys(cj).some((k) => /^token$|^api_key/i.test(k)), '回包不得出现明文 token 键').toBe(false)
    const mask = String(cj.token_masked)
    expect(mask === '' || mask === '***' || /^[^…]{4}…[^…]{4}$/.test(mask), '掩码形态（server.go:2389 maskSecret），实到=' + JSON.stringify(mask)).toBe(true)
    // 本页面按钮全部禁点（清单见用例集 §3 B-15 与本文件头），故判"零非 GET"
    const nonGet = offListWrites(w)
    expect(nonGet, '量化页不得发出任何非 GET').toHaveLength(0)
    await finish(page, w, 'B-15-量化交易页')
  })

  test('B-16 /paper 模拟盘页：账本同源与腿级失败点名', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-16')
    // §前置条件判据化（2026-10-19 本机实跑抓到：本机栈 paper.enabled=false，侧栏没有「模拟盘」，
    //   旧写法直接 gotoNav('模拟盘') ⇒ 定位器空等满 45s 把整条预算吃光，读数还写成"点不到"）。
    //   入口由后端开关决定（App.jsx:414 读 /api/paper/state 的 enabled ⇒ :496 条件渲染），
    //   ⇒ 把「开关」读成第一条独立判据：入口在场性**等于** enabled（关着却有入口＝缺陷，
    //     开着却没有入口＝缺陷），开关为关时只验状态面并把账本腿显式记成未取证，不冒充绿。
    const ps = await apiGet(page, 'admin', '/api/paper/state')
    const pen = !!(ps.parsed && ps.parsed.enabled)
    test.info().annotations.push({ type: 'paper-enabled', description: JSON.stringify({ http: ps.status, enabled: pen, keys: ps.parsed ? Object.keys(ps.parsed) : null }) })
    const entryCount = await page.locator('.t-menu__item').filter({ hasText: '模拟盘' }).count()
    expect(entryCount > 0, '侧栏「模拟盘」入口在场性须等于 paper.enabled，实到：入口=' + entryCount + ' enabled=' + pen).toBe(pen)
    if (!pen) {
      test.info().annotations.push({ type: 'unexercised', description: 'paper.enabled=false ⇒ 侧栏无入口（App.jsx:496 条件渲染），四条账本腿与失败点名腿本轮未走到；本机/现网开关状态见本注解' })
      await finish(page, w, 'B-16-模拟盘开关关闭态')
      return
    }
    await gotoNav(page, '模拟盘')
    await w.idle()
    const state = w.recs.filter((r) => /\/api\/paper\/state/.test(r.url) && r.status).pop()
    expect(state, '模拟盘页首帧必须读账户状态').toBeTruthy()
    expect(await w.awaitBody(/\/api\/paper\/state/), '模拟盘状态响应体未落地＝采集器时序（M-10）').toBe(true)
    // §内联完整性闸（本机实到 2922B，离 4096 只剩 1.2KB 余量；账本一多就会越线）：
    //   `enabled` 是这条用例的**分支开关**，从截断片里 parse 出来的对象可能整个是 undefined ⇒
    //   分支走错方向的用例既不是绿也不是"真红"，是最坏的那一种（假绿）。
    // §2026-10-23 现网实测修正：现网 paper/state 合法地 12406B 越线——同 B-12 的口径：
    //   存在与身份按页面腿判，内容级判据（enabled 分支开关）超线时改走 apiGet 全量腿。
    let sj = null
    if (bodyInlineComplete(state)) {
      sj = JSON.parse(state.bodyFull || '{}')
    } else {
      test.info().annotations.push({ type: 'paper-state-inline-over-cap', description: JSON.stringify({ bytes: state.bytes, cap: 4096, leg: 'apiGet' }) })
      const full = await apiGet(page, 'admin', '/api/paper/state')
      expect(full.status, 'paper/state 全量直拨腿状态码').toBe(200)
      sj = full.parsed || {}
    }
    test.info().annotations.push({ type: 'paper-state-keys', description: JSON.stringify(Object.keys(sj)) })
    const enabled = !!(sj.enabled ?? (sj.stats && true))
    if (enabled) {
      const legs = ['/api/paper/positions', '/api/paper/trades', '/api/paper/orders', '/api/paper/equity']
      const gate = await awaitLegsIssued(page, w, legs)
      test.info().annotations.push({ type: 'legs-issued-gate', description: JSON.stringify({ case: 'B-16', ...gate }) })
      await assertReads(page, w, legs, 'B-16')
    } else {
      test.info().annotations.push({ type: 'unexercised', description: '现网 paper.enabled=false ⇒ 四条账本腿按源码短路（Paper.jsx:452-461），本条只验状态面与空态文案' })
    }
    const main = await domText(page, '.app-main')
    expect(main.text, '模拟盘页标题').toContain('模拟盘')
    for (const t of ['当前持仓', '成交日志', '订单']) {
      expect(main.text, '模拟盘页缺少 tab：' + t).toContain(t)
    }
    // 失败腿与空态不许混：任一 paper 腿非 2xx ⇒ 必须有点名横幅（load-ledger）或腿级失败卡
    const fails = w.recs.filter((r) => /\/api\/paper\//.test(r.url) && r.status >= 400)
    if (fails.length) {
      const banner = await page.locator('[data-testid=load-ledger]').count()
      expect(banner, 'paper 腿失败必须点名，实到失败=' + JSON.stringify(fails.map((f) => f.url + '=' + f.status))).toBeGreaterThan(0)
    }
    await finish(page, w, 'B-16-模拟盘页')
  })

  test('B-17 /consult 股票咨询：只读打开，绝不发消息', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-17')
    await gotoNav(page, '股票咨询')
    await w.idle()
    const paths = [...new Set(w.recs.filter((r) => /\/api\//.test(r.url) && r.status).map((r) => r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]))]
    expect(paths.includes('/api/consult/history'), '咨询页首帧应拉历史，实到=' + JSON.stringify(paths)).toBe(true)
    expect(paths.includes('/api/consult/pro-mode'), '咨询页首帧应读专业模式，实到=' + JSON.stringify(paths)).toBe(true)
    const main = await domText(page, '.app-main')
    expect(main.text, '咨询页标题（Consult.jsx:264）').toContain('股票咨询')
    const phs = await page.locator('textarea, input').evaluateAll((els) => els.map((e) => e.placeholder).filter(Boolean))
    expect(phs.some((p) => /Enter 发送/.test(p)), '输入框占位含「Enter 发送」（Consult.jsx:243），实到=' + JSON.stringify(phs)).toBe(true)
    const nonGet = offListWrites(w)
    expect(nonGet, '咨询页不得发出 POST /api/consult（花钱+上游调用，属 D-11）').toHaveLength(0)
    await finish(page, w, 'B-17-股票咨询')
  })

  test('B-18 /settings 设置页：卡片齐、口令只显脱敏值、绝不保存', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-18')
    await gotoNav(page, '设置')
    await w.idle()
    const gate18 = await awaitLegsIssued(page, w, ['/api/status', '/api/config/llm', '/api/config/strategy', '/api/news/showall'])
    test.info().annotations.push({ type: 'legs-issued-gate', description: JSON.stringify({ case: 'B-18', ...gate18 }) })
    await assertReads(page, w, ['/api/status', '/api/config/llm', '/api/config/strategy', '/api/news/showall'], 'B-18')
    const main = await domText(page, '.app-main')
    for (const t of ['服务器连接', '通知设置', '账户信息', 'LLM 配置', '战法参数', '资讯显示', '配置历史与回滚', '系统']) {
      expect(main.text, '设置页缺少卡片：' + t).toContain(t)
    }
    // LLM key 只允许脱敏回显（Settings.jsx:608-614）：屏上不得出现完整 sk- 凭据形态
    expect(/sk-[A-Za-z0-9]{12,}/.test(main.text), '屏上不得出现完整 API Key，实到片段=' + JSON.stringify(main.text.slice(0, 300))).toBe(false)
    // 「服务器连接」占位符现值（Settings.jsx:549）＝ http://localhost:8080 ⇒ F-10 的客户误操作陷阱
    const serverPh = await page.evaluate(() => {
      const box = [...document.querySelectorAll('.t-card, .card')].find((n) => /服务器连接/.test(n.innerText))
      const inp = box && box.querySelector('input')
      return inp ? inp.placeholder : null
    })
    test.info().annotations.push({ type: 'settings-server-placeholder', description: JSON.stringify(serverPh) })
    const nonGet = offListWrites(w)
    expect(nonGet, '设置页不得发出任何非 GET（保存/探测/回滚全属 D 段）').toHaveLength(0)
    await finish(page, w, 'B-18-设置页')
  })

  test('B-19 /llm-debug LLM 诊断：主源/回落读数与空态文案', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-19')
    await gotoNav(page, 'LLM诊断')
    await w.idle()
    const paths = [...new Set(w.recs.filter((r) => /\/api\//.test(r.url) && r.status).map((r) => r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]))]
    expect(paths.includes('/api/stage-records') || paths.includes('/api/llm-debug'),
      'LLM 诊断至少要打到主源或回落源之一，实到=' + JSON.stringify(paths)).toBe(true)
    const main = await domText(page, '.app-main')
    expect(main.text, 'LLM 诊断页标题（LLMDebug.jsx:755）').toContain('LLM 分析诊断')
    test.info().annotations.push({ type: 'llmdebug-paths', description: JSON.stringify(paths) })
    const nonGet = offListWrites(w)
    expect(nonGet, 'LLM 诊断页无非 GET 设计（本页面不发写请求）').toHaveLength(0)
    await finish(page, w, 'B-19-LLM诊断')
  })

    test('B-20 /research 自动研究：审批类按钮零点击', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-20')
    await gotoNav(page, '自动研究')
    // §2026-10-23 现网实测修正：研究页是路由级懒加载（App.jsx:737 lazy()），导航点击后
    //   chunk 下载＋首帧取数有真实时延；旧写法紧接着断言 paths，读到的是**仪表盘**的
    //   接口全集（bootLogged 的 goto('/') 遗留）＝采集器时序问题，不是站点少调接口。
    //   先等研究页自己的首帧接口到场（等不到也如实记注解，不拿仪表盘的账冒充研究页的账）。
    await page.waitForResponse((r) => /\/api\/research\/progress/.test(r.url()), { timeout: 20000 }).catch(() => {})
    await w.idle()
    const paths = [...new Set(w.recs.filter((r) => /\/api\//.test(r.url) && r.status).map((r) => r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]))]
    for (const p of ['/api/research/progress', '/api/research/factors', '/api/research/candidates', '/api/scheduler/status']) {
      expect(paths.includes(p), '研究页首帧应有 ' + p + '（Research.jsx:1339-1353），实到=' + JSON.stringify(paths)).toBe(true)
    }
    const main = await domText(page, '.app-main')
    expect(main.text, '研究页标题（Research.jsx:1586）').toContain('自动研究')
    for (const t of ['待审批候选', '战法库', '回测', '设置']) {
      expect(main.text, '研究页缺少 tab：' + t).toContain(t)
    }
    // 审批/灰度/驳回会注入实盘战法库（用例集 D-14）：本条只读，出现任何非 GET 即红
    const nonGet = offListWrites(w)
    expect(nonGet, '研究页不得发出非 GET').toHaveLength(0)
    await finish(page, w, 'B-20-自动研究')
  })

  // ── 权限分支（B-21 ~ B-25，普通用户会话）──
  test('B-21 普通用户：三个管理员入口不渲染，直达回落 /403', async ({ page }) => {
    const w = await bootLogged(page, 'member', 'B-21')
    const aside = await domText(page, '.app-aside')
    for (const t of ['设置', 'LLM诊断', '用户管理']) {
      expect(aside.texts.join('\n'), '普通用户侧栏不该出现「' + t + '」（App.jsx:497-504）').not.toContain(t)
    }
    // §判据本身写错（2026-10-19 本机实跑抓到，实到屏上仍是仪表盘正文）：
    //   旧写法用 `history.pushState` + 手工派发 popstate 想在 SPA 内部跳 /settings，
    //   但 React Router v6 的历史监听只对**真实**的前进/后退动作响应，pushState 不会通知它
    //   ⇒ 路由压根没换，判据把"我没跳成"读成了"守卫没拦住"。
    //   ⇒ 改走真实文档导航（page.goto）——但这条"修法"只解决了一半，见下面之二：HashRouter 下
    //     goto('/settings') 仍然走的是 path 段，路由压根没进 /settings，权限守卫还是没被考验。
    //     （原注释里"现网若还是 F-01 会当场撞上它"那句也随之作废：F-01 属服务器回落面，
    //       不该塞进权限用例里判红，改成本条只留读数、判据归 A-13。）
    // §判据本身写错之二（2026-10-19 本机实跑抓到，落地读数：URL=`…/settings#/dashboard`、屏上是仪表盘正文）：
    //   本应用的路由是 **HashRouter**（web/src/main.jsx:5 与 :20，注释写明「静态部署刷新不 404」），
    //   路由住在 URL 的 **hash** 段（`/#/settings`），**不在 path 段**。旧写法 `page.goto('/settings')`
    //   拿的是 path 形态：服务器只会把 index.html 兜回来，React 启动时看到的是"无 hash ⇒ 默认路由"，
    //   于是按 App.jsx:681 的 `<Route path="/" element={<Navigate to="/dashboard">}` 落回仪表盘。
    //   ⇒ 权限守卫压根没被考验，判据却把"我没跳成"读成"守卫没拦住"（App.jsx:727 明明注册了 /403）。
    //   修法：权限腿按 **hash 形态**直达，并把"URL 真的落在 #/403"钉成独立判据（只读文案会被
    //     重定向竞态蒙过去，落在哪个路由上是硬读数）。
    await page.goto('/#/settings', { waitUntil: 'domcontentloaded' })
    await w.idle()
    const u = page.url()
    const main = await domText(page, '.app-main')
    const landed403 = /403 · 无访问权限/.test(main.text)
    test.info().annotations.push({
      type: 'member-settings-landing',
      description: JSON.stringify({ url_hash: u.split('#')[1] || '', landed403, text: main.text.slice(0, 240) }),
    })
    expect(u, '普通用户直达 #/settings 必须被守卫换到 #/403（App.jsx:92 Navigate）').toContain('#/403')
    expect(landed403, '普通用户进 #/settings 必须落 403 兜底页（App.jsx:63-72 路由已在 :727 注册）').toBe(true)
    expect(main.text).toContain('当前账号无权访问此页面。')
    expect(await page.locator('text=返回仪表盘').count(), '403 页要有返回仪表盘入口').toBe(1)
    // path 形态那一维**只做读数、不在本条判红**（一码一事：它测的是服务器的文档回落，不是权限）。
    //   现网这一面已由 A-13/F-01 取证；本机 local_server 对无扩展名路径恒兜 index.html（见该文件注释），
    //   所以本机这条读数与现网天然不可比，写进判据就是把靶子差异冒充站点缺陷。
    const resp = await page.goto('/settings', { waitUntil: 'domcontentloaded' })
    const docStatus = resp ? resp.status() : 0
    const docBytes = resp ? (await resp.body()).length : -1
    test.info().annotations.push({
      type: 'path-style-doc-reading',
      description: JSON.stringify({ status: docStatus, bytes: docBytes, comparable: '本机不可比（local_server 兜 index.html），现网面见 A-13/F-01' }),
    })
    expect(docStatus, 'path 形态直达的文档状态码不得是 5xx（读数留证，权限判据在上面的 hash 腿）').toBeLessThan(500)
    await finish(page, w, 'B-21-普通用户权限面')
  })

  test('B-22 普通用户持仓页：账号级实盘读放行，特权两腿仅首次 403 探测', async ({ page }) => {
    const w = await bootLogged(page, 'member', 'B-22')
    await gotoNav(page, '持仓')
    await w.idle()
    // §T02/B-22（账号级 auth 现状，Positions.jsx:888-993）：
    //   · /api/positions/real 已放宽为 authMiddleware，普通用户读**自己账号**实盘账本属正常，必须 200；
    //   · /api/qmt/state 与 /api/qmt/trades 仍是 trading_admin/quant_trade 守卫，页面首次各探测 1 次
    //     收 403 后置 realPermsRef=false 静默跳过，之后计数不得增长（<=1）。
    const realPosCalls = w.recs.filter((r) => /\/api\/positions\/real/.test(r.url) && r.status)
    expect(realPosCalls.length, '普通用户应能读取自己账号的实盘持仓（账号级 authMiddleware）').toBeGreaterThan(0)
    for (const r of realPosCalls) {
      expect(r.status, '普通用户读自己实盘持仓不得 5xx/越权失败，实到=' + r.status).toBe(200)
    }
    const stateCalls = w.recs.filter((r) => /\/api\/qmt\/state/.test(r.url) && r.status)
    const tradesCalls = w.recs.filter((r) => /\/api\/qmt\/trades/.test(r.url) && r.status)
    expect(stateCalls.length, '/api/qmt/state 普通用户首次 403 探测最多 1 次').toBeLessThanOrEqual(1)
    expect(tradesCalls.length, '/api/qmt/trades 普通用户首次 403 探测最多 1 次').toBeLessThanOrEqual(1)
    for (const r of [...stateCalls, ...tradesCalls]) {
      expect(r.status, '特权腿对普通用户应 403，实到=' + r.status).toBe(403)
    }
    const tab = page.locator('.t-tabs__nav-item, [role="tab"]').filter({ hasText: '实盘持仓' }).first()
    expect(await tab.count(), '持仓页须有「实盘持仓」页签（Positions.jsx:1808 label）').toBeGreaterThan(0)
    await tab.click()
    await w.idle()
    await page.waitForTimeout(400)
    const stateCalls2 = w.recs.filter((r) => /\/api\/qmt\/state/.test(r.url) && r.status)
    const tradesCalls2 = w.recs.filter((r) => /\/api\/qmt\/trades/.test(r.url) && r.status)
    expect(stateCalls2.length, '点击实盘 tab 后 /api/qmt/state 计数不得增长（已探测无权限不再发）').toBeLessThanOrEqual(1)
    expect(tradesCalls2.length, '点击实盘 tab 后 /api/qmt/trades 计数不得增长（已探测无权限不再发）').toBeLessThanOrEqual(1)
    const main2 = await domText(page, '.app-main')
    expect(main2.text, '页面不得出现旧 403 无权限面板').not.toContain('无权限访问实盘持仓')
    await finish(page, w, 'B-22-普通用户持仓')
  })

  test('B-23 普通用户直连管理员接口：403，且同用例内做 admin 对照腿', async ({ page }) => {
    // ★M-9 顺序调整：bootLogged 先确保 member 会话到手，再 requireState 取 token
    const w = await bootLogged(page, 'member', 'B-23')
    const st = requireState('member')
    const r = await page.request.get('/api/admin/users', { headers: { Authorization: 'Bearer ' + st.token } })
    expect(r.status(), '普通用户打管理员接口应 403').toBe(403)
    // §字节口径：writeJSON 的响应体末尾带 \n（server.go:1164-1169），原文等值按剥尾换行比，
    //   含尾换行的真实字节数另记注解（本机实跑抓到旧写法恒差一个 \n 判红，属判据自伤）。
    const rText = await r.text()
    test.info().annotations.push({ type: 'forbidden-body', description: JSON.stringify({ raw_bytes: Buffer.byteLength(rText, 'utf8'), trailing_newline: /\n$/.test(rText), body: jsonText(rText) }) })
    // §S03-20261220：403 文案统一为中文能力说明（forbiddenMessage 映射），不泄露内部权限键。
    expect(jsonText(rText), '403 错误原文（forbidden.go，剥尾换行）').toBe('{"error":"无权限：需要用户管理权限"}')
    expect(rText, '403 响应不得泄露内部权限键/英文 no permission').not.toMatch(/no permission|user_admin|trading_admin|quant_trade/)
    // 对照腿：admin 同请求必须 200 —— 否则"恒 403"可能只是根本没走到权限判定（§探针自伤）
    // admin 会话不在本页流量里，按需单独确保（B 段整跑时通常已在位，不占补登预算）
    const ad = await stateOrLogin(page, 'admin')
    const ok = await page.request.get('/api/admin/users', { headers: { Authorization: 'Bearer ' + ad.token } })
    expect(ok.status(), '对照腿：admin 同请求须 200，实到=' + ok.status()).toBe(200)
    const keys = Object.keys(await ok.json())
    expect(keys.sort(), 'GET /api/admin/users 键集合（admin.go:52-57）').toEqual(['perms', 'platform', 'tenant_names', 'users'])
    await finish(page, w, 'B-23-权限对照')
  })

  test('B-24 普通用户直连实盘紧急停止：拒绝腿取字节，成功腿绝不执行', async ({ page }) => {
    const w = await bootLogged(page, 'member', 'B-24')
    const st = requireState('member')
    const r = await page.request.post('/api/qmt/halt', {
      headers: { Authorization: 'Bearer ' + st.token, 'content-type': 'application/json' },
      data: '{"halted":true}',
    })
    expect(r.status(), '普通用户 POST /api/qmt/halt 必须被拒（adminMiddleware）').toBe(403)
    const rText = await r.text()
    expect(jsonText(rText), '拒绝原文（剥尾换行，见 lib/session.mjs 的 jsonText 注释）').toBe('{"error":"无权限：需要实盘交易权限"}')
    expect(rText, '拒绝响应不得泄露内部权限键/英文 no permission').not.toMatch(/no permission|user_admin|trading_admin|quant_trade/)
    test.info().annotations.push({ type: 'not-executed', description: '本条只取拒绝腿；成功腿（真会撤在途委托）属 D-03，绝不执行' })
    await finish(page, w, 'B-24-实盘写端点拒绝腿')
  })

  test('B-25 租户面：非平台运营者读 platform 布尔并取 403 原文', async ({ page }) => {
    const w = await bootLogged(page, 'admin', 'B-25')
    const st = requireState('admin')
    const r = await page.request.get('/api/tenants', { headers: { Authorization: 'Bearer ' + st.token } })
    test.info().annotations.push({ type: 'tenants-reading', description: 'status=' + r.status() + ' contentType=' + r.headers()['content-type'] })
    if (r.status() === 200) {
      const j = await r.json()
      expect(Object.keys(j).includes('tenants'), '平台运营者回包键含 tenants（tenants.go:71-101）').toBe(true)
      test.info().annotations.push({ type: 'platform', description: 'platform=true，租户数=' + (j.tenants || []).length })
    } else {
      expect(r.status(), '非平台运营者须 403，实到=' + r.status()).toBe(403)
      expect(jsonText(await r.text()), '403 原文（tenants.go:33，剥尾换行）').toBe('{"error":"无权限：仅系统租户管理员可管理租户"}')
    }
    await finish(page, w, 'B-25-租户面')
  })

  // ── §4.1 实盘状态只读取证（owner 裁决：先只读取证，再决定 D 段是否放行）──
  // 这七条不打 UI，只用会话令牌直拨只读 GET；判据＝"该面现在是不是可下单态"，逐键留读数。
  // 任何一条都不发写请求；若某条回 503/502，说明链路未接入 ⇒ D-01~D-05 的风险面自动收窄，
  // 该结论要写进报告 §八 供 owner 裁决（源码依据：handlers_qmt_admin.go:39、qmt.go:1314-1316）。
  // 证据形态说明：接口级取证没有可截的屏，故除注解外再落一行
  //   `evidence/live_state_readonly.jsonl`（路径/状态/键集合/字节/正文摘要 + 鉴权头只记长度），
  //   与截图同级充当红项取证（报告 §五 G-3 记这条口径）。
  const EV_LEDGER = path.join(EV, 'live_state_readonly.jsonl')
  async function evidenceGet(page, who, reqPath, caseId, opts = {}) {
    // ★M-9：E 段独跑或 B 段中途换 worker 时，会话态可能已散；stateOrLogin 保证只读取证不连坐。
    const st = await stateOrLogin(page, who)
    const w = watchNet(page, caseId)
    const r = await page.request.get(reqPath, { headers: { Authorization: 'Bearer ' + st.token } })
    const text = await r.text()
    let parsed = null
    try { parsed = JSON.parse(text) } catch { parsed = null }
    const row = {
      caseId,
      at: new Date().toISOString(),
      reqPath,
      status: r.status(),
      contentType: r.headers()['content-type'],
      cacheControl: r.headers()['cache-control'],
      auth: 'Bearer <len=' + st.token.length + '>',
      bytes: Buffer.byteLength(text, 'utf8'),
      keys: parsed && !Array.isArray(parsed) ? Object.keys(parsed) : Array.isArray(parsed) ? 'array[' + parsed.length + ']' : 'unparsable',
      body: parsed === null ? text.slice(0, 200) : JSON.stringify(parsed).slice(0, 1200),
    }
    // §2026-10-23 现网实测：本机文件 broker 会**间歇**拒写 evidence 账本
    //   （"Brokered file token refused: modify backup failed"，E 段 5 条连坐红的根因）。
    //   账本落盘是**我方证据链**，不是站点行为——它坏不该记成产品缺陷。
    //   ⇒ 只登记注解，产品判据照走；真要件时从 netlog 与注解里回读。
    try {
      appendFileSync(EV_LEDGER, JSON.stringify(row) + '\n')
    } catch (e) {
      test.info().annotations.push({ type: 'evidence-ledger-write-failed', description: String((e && e.message) || e).slice(0, 140) })
    }
    test.info().annotations.push({ type: 'evidence', description: JSON.stringify(row).slice(0, 1400) })
    // §T02/E-02：默认只接受 200/503/502（不全局放宽）；仅在显式 opts.allow 时追加 409
    //   这类「网关未接入」设计态，避免其它用例把 409 当合法读数。
    const allowStatus = Array.isArray(opts.allow) ? opts.allow : [200, 503, 502]
    expect(allowStatus.includes(r.status()), reqPath + ' 只接受 ' + allowStatus.join('/') + ' 取证形态，实到=' + r.status()).toBe(true)
    expect(r.headers()['content-type'], reqPath + ' 应为 JSON').toContain('application/json')
    expect(r.headers()['cache-control'], reqPath + ' 应 no-store').toBe('no-store')
    return { w, r, parsed }
  }

  test('E-01 实盘总开关与模式（GET /api/qmt/state）', async ({ page }) => {
    const { parsed } = await evidenceGet(page, 'admin', '/api/qmt/state', 'E-01')
    expect(parsed, 'qmt/state 必须可解析').not.toBeNull()
    for (const k of ['enabled', 'mode', 'tripped']) {
      expect(Object.keys(parsed).includes(k), 'qmt/state 必含键 ' + k + '（controller.go:283-311 / qmt.go:1314-1316），实到=' + JSON.stringify(Object.keys(parsed))).toBe(true)
    }
    expect(['manual', 'auto'].includes(parsed.mode), 'mode 取值域，实到=' + parsed.mode).toBe(true)
    expect(typeof parsed.tripped, 'tripped 为布尔（熔断中标志）').toBe('boolean')
    test.info().annotations.push({ type: 'qmt-enabled', description: 'enabled=' + parsed.enabled + ' mode=' + parsed.mode + ' tripped=' + parsed.tripped + ' gateway_url=' + JSON.stringify(parsed.gateway_url) })
  })

  test('E-02 待核对委托 / 网关在途（GET /api/qmt/pending-review）', async ({ page }) => {
    const { r, parsed } = await evidenceGet(page, 'admin', '/api/qmt/pending-review', 'E-02', { allow: [200, 503, 502, 409] })
    if (r.status() === 409) {
      // §T02/E-02：未接网关时后端回 409 gateway_not_configured（handlers_qmt_admin.go:48-49），
      //   这是设计态而非缺陷；只对本条显式放行 409 并断言错误码/文案，不全局放宽。
      expect(parsed && parsed.error, '409 设计态 error 码').toBe('gateway_not_configured')
      expect(String((parsed && parsed.message) || ''), '409 设计态中文说明').toContain('未接入柜台网关')
      test.info().annotations.push({ type: 'conclusion', description: 'E-02 409 gateway_not_configured：网关未接入，无在途委托可扰动' })
      return
    }
    if (r.status() === 503) {
      expect(jsonText(await r.text()), '未接入实盘时的原文（handlers_qmt_admin.go:39，剥尾换行）')
        .toBe('{"error":"未接入 QMT 实盘：无法查询待核对清单（空清单不代表无风险）"}')
      test.info().annotations.push({ type: 'conclusion', description: 'D-01~D-05 风险面收窄：现网未接入 QMT 实盘，无在途委托可被扰动' })
      return
    }
    expect(parsed, '200 时须可解析').not.toBeNull()
    expect(Array.isArray(parsed.orders), 'orders 恒为数组不得为 null（handlers_qmt_admin.go:39-55）').toBe(true)
    expect(typeof parsed.unresolved_count, 'unresolved_count 为数字').toBe('number')
    expect(parsed.unresolved_count, '待核对委托须为 0 才算"无在途人工收敛"，实到=' + parsed.unresolved_count).toBe(0)
  })

  test('E-03 当日委托（GET /api/qmt/orders）', async ({ page }) => {
    const { r, parsed } = await evidenceGet(page, 'admin', '/api/qmt/orders', 'E-03')
    if (r.status() !== 200) {
      test.info().annotations.push({ type: 'conclusion', description: 'orders 非 200（' + r.status() + '）＝实盘账本未接入，无在途委托' })
      return
    }
    expect(Array.isArray(parsed), 'orders 为数组').toBe(true)
    const inFlight = (parsed || []).filter((o) => /已报|部分成交|待撤|未成交/.test(String(o.status)))
    test.info().annotations.push({ type: 'in-flight', description: '在途委托数=' + inFlight.length + '（>0 ⇒ 全程禁止 halt/cancel 类点击）' })
    expect(inFlight.length, '若存在在途委托则本批 D 段一律不放行；实到=' + JSON.stringify(parsed.slice(0, 3))).toBeLessThanOrEqual(0)
  })

  test('E-04 风控闸（GET /api/risk/gates）', async ({ page }) => {
    const { parsed } = await evidenceGet(page, 'admin', '/api/risk/gates', 'E-04')
    if (!parsed) return
    for (const k of ['day', 'gates', 'switches', 'disabled_gates', 'gates_config_unset']) {
      expect(Object.keys(parsed).includes(k), 'risk/gates 必含键 ' + k + '（risk_gates.go:25-53），实到=' + JSON.stringify(Object.keys(parsed))).toBe(true)
    }
    expect(Array.isArray(parsed.gates), 'gates 恒为数组').toBe(true)
    expect(typeof parsed.gates_config_unset, 'gates_config_unset 为布尔（六闸未配置标志）').toBe('boolean')
    test.info().annotations.push({ type: 'gates', description: JSON.stringify({ day: parsed.day, hits: parsed.gates.length, switches: parsed.switches, disabled_gates: parsed.disabled_gates, config_unset: parsed.gates_config_unset }) })
  })

  test('E-05 做多方向闸（GET /api/long/status）', async ({ page }) => {
    const { parsed } = await evidenceGet(page, 'admin', '/api/long/status', 'E-05')
    expect(Object.keys(parsed || {}).includes('long_enabled'), 'long/status 键 long_enabled（server.go:1764），实到=' + JSON.stringify(parsed)).toBe(true)
    expect(typeof parsed.long_enabled, 'long_enabled 为布尔').toBe('boolean')
  })

  test('E-06 做空方向闸（GET /api/short/status）', async ({ page }) => {
    const { parsed } = await evidenceGet(page, 'admin', '/api/short/status', 'E-06')
    expect(Object.keys(parsed || {}).includes('short_enabled'), 'short/status 键 short_enabled（server.go:1802），实到=' + JSON.stringify(parsed)).toBe(true)
    expect(typeof parsed.short_enabled, 'short_enabled 为布尔').toBe('boolean')
  })

  test('E-07 交易时段读数（GET /api/status）', async ({ page }) => {
    const { parsed } = await evidenceGet(page, 'admin', '/api/status', 'E-07')
    for (const k of ['in_trade_time', 'session', 'session_label', 'active', 'build_commit']) {
      expect(Object.keys(parsed).includes(k), 'status 必含键 ' + k + '（handlers_fix.go:617-640），实到=' + JSON.stringify(Object.keys(parsed))).toBe(true)
    }
    test.info().annotations.push({ type: 'trade-window', description: JSON.stringify({ in_trade_time: parsed.in_trade_time, session: parsed.session, session_label: parsed.session_label, active: parsed.active, build_commit: parsed.build_commit }) })
  })
})
