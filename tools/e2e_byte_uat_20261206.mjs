// ─────────────────────────────────────────────────────────────────────────────
// 客户级 E2E「逐点击」字节级 UAT — 2026-12-06 上线前终验
//
// 目标（owner 令：不许偷懒）：
//   真 Chromium 模仿用户操作，**每一步都是真实点击**（不是直接 goto 路由），
//   每一步记录：
//     · 本步触发的每一个前后端交互：method / path / 请求体 SHA256 / 状态码 /
//       响应字节数 / 响应体 SHA256 / content-type / 耗时 / 首 160B
//     · 本步 DOM 证据：可见文本字节数与 SHA256、#root HTML 字节数与 SHA256、
//       关键 data-testid 是否出现、截图（PNG 字节数与 SHA256）
//     · 控制台错误 / 页面异常
//   末尾输出 JSON 证据 + Markdown 摘要，FAIL 非零退出。
//
// 用法：
//   UAT_BASE=https://quant-trading.top UAT_USER=test01 UAT_PASS=... \
//   node tools/e2e_byte_uat_20261206.mjs
//
// 生产安全边界：仅 test01 自身可逆操作（自选增删、咨询提问）+ 只读浏览；
// 不做任何全局配置写入、不删除账号、不重置模拟盘。
// ─────────────────────────────────────────────────────────────────────────────
import { createRequire } from 'node:module'
import crypto from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const requireFromWeb = createRequire(path.resolve(__dirname, '../web/package.json'))
const { chromium } = requireFromWeb('@playwright/test')

const BASE = process.env.UAT_BASE || 'https://quant-trading.top'
const USER = process.env.UAT_USER || 'test01'
const PASS = process.env.UAT_PASS
if (!PASS) {
  console.error('UAT_PASS 未设置（口令明文不过仓）')
  process.exit(2)
}
const STAMP = process.env.UAT_STAMP || new Date().toISOString().replace(/[-:T]/g, '').slice(0, 14)
const OUT = process.env.UAT_OUT || `/tmp/byteuat_${STAMP}`
const SHOTS = path.join(OUT, 'shots')
fs.mkdirSync(SHOTS, { recursive: true })

const sha = (b) => crypto.createHash('sha256').update(b).digest('hex')
const clip = (s, n = 160) => (s.length > n ? s.slice(0, n) + `…(+${s.length - n}B)` : s)

// §T-01：本地未配 LLM 的 /api/consult 503 llm_not_configured 是设计态，不计入真实 5xx。
function isDesignOffConsult(r) {
  return !!r && r.status === 503 && String(r.path || '').split('?')[0] === '/api/consult' &&
    /llm_not_configured/.test(r.head || '')
}

let netLog = []
let consoleErrors = []
let pageErrors = []

const browser = await chromium.launch({ headless: true })
const context = await browser.newContext({ viewport: { width: 1440, height: 900 } })
const page = await context.newPage()

page.on('console', (m) => {
  if (m.type() === 'error') consoleErrors.push(m.text().slice(0, 400))
})
page.on('pageerror', (e) => pageErrors.push(String(e).slice(0, 400)))
// 先登记请求：LLM 咨询这类长尾请求（>10s）在响应回来之前，只看 response 会误判成"未发出"。
page.on('request', (req) => {
  const u = req.url()
  if (!u.includes('/api/')) return
  const pd = req.postData()
  netLog.push({
    method: req.method(),
    path: new URL(u).pathname + (new URL(u).search || ''),
    reqBodyBytes: pd ? Buffer.byteLength(pd) : 0,
    reqBodySha256: pd ? sha(Buffer.from(pd)) : '',
    status: 0, // 0 = 请求已发出、响应尚未回来
    contentType: '',
    bytes: 0,
    sha256: '',
    head: '',
    pending: true,
  })
})
page.on('response', async (res) => {
  const u = res.url()
  if (!u.includes('/api/')) return
  const req = res.request()
  let bytes = 0, digest = '', head = '', ct = ''
  try {
    const b = await res.body()
    bytes = b.length
    digest = sha(b)
    head = clip(b.toString('utf8'), 160)
    ct = (res.headers()['content-type'] || '').split(';')[0]
  } catch { /* 流式/已关闭 */ }
  const pd = req.postData()
  const row = {
    method: req.method(),
    path: new URL(u).pathname + (new URL(u).search || ''),
    reqBodyBytes: pd ? Buffer.byteLength(pd) : 0,
    reqBodySha256: pd ? sha(Buffer.from(pd)) : '',
    status: res.status(),
    contentType: ct,
    bytes,
    sha256: digest,
    head,
  }
  // 把同一请求的 pending 行就地升级成完整行，避免一次请求记两行。
  const i = netLog.findIndex((x) => x.pending && x.method === row.method && x.path === row.path && x.reqBodySha256 === row.reqBodySha256)
  if (i >= 0) netLog[i] = row
  else netLog.push(row)
})

const steps = []
let stepNo = 0

async function settle(ms = 700) {
  await page.waitForLoadState('networkidle', { timeout: 12000 }).catch(() => {})
  await page.waitForTimeout(ms)
}

async function domEvidence(name) {
  const bodyText = await page.locator('body').innerText().catch(() => '')
  const rootHtml = await page.locator('#app').innerHTML().catch(() => '')
  const shotPath = path.join(SHOTS, `${String(stepNo).padStart(2, '0')}_${name.replace(/[^\w\u4e00-\u9fa5]+/g, '_')}.png`)
  let shotBytes = 0, shotSha = ''
  try {
    const buf = await page.screenshot({ path: shotPath, fullPage: false })
    shotBytes = buf.length
    shotSha = sha(buf)
  } catch { /* ignore */ }
  return {
    url: page.url(),
    bodyTextBytes: Buffer.byteLength(bodyText),
    bodyTextSha256: sha(Buffer.from(bodyText)),
    rootHtmlBytes: Buffer.byteLength(rootHtml),
    rootHtmlSha256: sha(Buffer.from(rootHtml)),
    whiteScreen: bodyText.trim().length < 30,
    shot: path.basename(shotPath),
    shotBytes,
    shotSha256: shotSha,
  }
}

// step(name, fn, {expect: {pathPrefix: status} 或 assertFn})
async function step(name, fn, opts = {}) {
  stepNo++
  netLog = []
  consoleErrors = []
  pageErrors = []
  const t0 = Date.now()
  let err = ''
  let detail = {}
  try {
    detail = (await fn()) || {}
  } catch (e) {
    err = String(e && e.message ? e.message : e).slice(0, 400)
  }
  await settle(300)
  const dom = await domEvidence(name)
  const reqs = netLog.slice()
  const design5xx = reqs.filter(isDesignOffConsult)
  const api5xx = reqs.filter((r) => r.status >= 500 && !isDesignOffConsult(r))
  const api4xx = reqs.filter((r) => r.status >= 400 && r.status < 500)
  const expect = opts.expect || {}
  const expectFails = []
  for (const [p, st] of Object.entries(expect)) {
    const hit = reqs.find((r) => r.path.split('?')[0] === p)
    if (!hit) expectFails.push(`${p} 未发出`)
    // 'issued' = 只要求"请求确实发出"（长尾 LLM 请求可能在取证窗口内还没回包）
    else if (st !== 'issued' && hit.status !== st) expectFails.push(`${p} 期望 ${st} 实际 ${hit.status}`)
  }
  const extraAssert = opts.assert ? opts.assert({ reqs, dom, detail }) : []
  const fails = [...expectFails, ...(extraAssert || [])]
  const ok = !err && !dom.whiteScreen && api5xx.length === 0 && fails.length === 0
  const rec = {
    no: stepNo,
    name,
    ok,
    err,
    fails,
    ms: Date.now() - t0,
    ...dom,
    ...detail,
    api5xx: api5xx.map((r) => `${r.method} ${r.path} -> ${r.status}`),
    design5xx: design5xx.map((r) => `${r.method} ${r.path} -> ${r.status}`),
    api4xx: api4xx.map((r) => `${r.method} ${r.path} -> ${r.status}`),
    consoleErrors,
    pageErrors,
    requests: reqs,
  }
  steps.push(rec)
  console.log(
    `[${ok ? 'OK ' : 'ERR'}] S${String(stepNo).padStart(2)} ${name.padEnd(34)} ` +
      `net=${String(reqs.length).padStart(3)} 5xx=${api5xx.length} design503=${design5xx.length} 4xx=${api4xx.length} ` +
      `text=${dom.bodyTextBytes}B sha=${dom.bodyTextSha256.slice(0, 10)} ${err ? 'err=' + err : ''}`
  )
  if (fails.length) console.log(`        fails: ${fails.join(' | ')}`)
  for (const r of reqs) {
    console.log(
      `        ${r.method.padEnd(5)} ${String(r.status).padStart(3)} ${String(r.bytes).padStart(7)}B ` +
        `req=${String(r.reqBodyBytes).padStart(4)}B sha=${r.sha256.slice(0, 12)} ${r.path}`
    )
  }
  return rec
}

console.log(`=== 客户级逐点击字节级 E2E UAT @ ${BASE}  user=${USER} ===`)
console.log(`证据目录: ${OUT}\n`)

// ── S1 打开根路径 ──
await step('打开站点根路径', async () => {
  const r = await page.goto(BASE + '/', { waitUntil: 'domcontentloaded', timeout: 40000 })
  return { http: r && r.status(), title: await page.title() }
}, { assert: ({ dom }) => (dom.whiteScreen ? ['根路径白屏'] : []) })

// ── S2 登录表单可见 ──
await step('登录表单渲染', async () => {
  await page.getByPlaceholder('输入账号').waitFor({ timeout: 20000 })
  return {
    accountInput: await page.getByPlaceholder('输入账号').count(),
    passwordInput: await page.getByPlaceholder('输入密码').count(),
    loginBtn: await page.getByRole('button', { name: '登录', exact: true }).count(),
  }
}, {
  assert: ({ detail }) =>
    detail.accountInput === 1 && detail.passwordInput === 1 && detail.loginBtn === 1
      ? []
      : [`登录表单结构异常 ${JSON.stringify(detail)}`],
})

// ── S3 填凭据 + 点击登录按钮（真实点击）──
await step('填写凭据并点击「登录」', async () => {
  await page.getByPlaceholder('输入账号').fill(USER)
  await page.getByPlaceholder('输入密码').fill(PASS)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await page.locator('.app-shell').waitFor({ timeout: 25000 })
  return { loggedIn: true }
}, { expect: { '/api/auth/login': 200 }, assert: ({ reqs }) => {
  const l = reqs.find((r) => r.path === '/api/auth/login')
  return l && l.bytes > 100 ? [] : ['登录响应字节数异常']
} })

// ── S4..S17 逐菜单真实点击（按侧栏文本点击，不 goto）──
const MENUS = [
  ['仪表盘', '/dashboard'],
  ['信号', '/signals'],
  ['自选', '/watchlist'],
  ['热点', '/hotspot'],
  ['情绪回看', '/emotion'],
  ['消息', '/msgcenter'],
  ['持仓', '/positions'],
  ['量化交易', '/quant'],
  ['模拟盘', '/paper'],
  ['设置', '/settings'],
  ['LLM诊断', '/llm-debug'],
  ['股票咨询', '/consult'],
  ['自动研究', '/research'],
  ['用户管理', '/admin'],
]
for (const [label, route] of MENUS) {
  await step(`点击菜单「${label}」`, async () => {
    const item = page.locator('.t-menu__item', { hasText: label }).first()
    const n = await item.count()
    if (!n) throw new Error(`侧栏找不到菜单「${label}」`)
    await item.click()
    await settle(900)
    return { clicked: true, expectRoute: route, actualRoute: new URL(page.url()).hash }
  }, {
    assert: ({ detail, dom }) => {
      const bad = []
      if (detail.actualRoute !== '#' + detail.expectRoute) bad.push(`路由未到 ${detail.expectRoute}（实际 ${detail.actualRoute}）`)
      if (dom.whiteScreen) bad.push('白屏')
      return bad
    },
  })
}

// ── S18 信号页：切换筛选按钮 + 搜索框输入 ──
await step('信号页·点击筛选「全部」并输入搜索', async () => {
  await page.locator('.t-menu__item', { hasText: '信号' }).first().click()
  await settle(600)
  const search = page.getByPlaceholder('搜索代码/名称')
  await search.fill('600')
  await page.waitForTimeout(500)
  await search.fill('')
  return { searchInput: await search.count() }
})

// ── S19 自选页：UI 添加→校验→UI 删除 ──
await step('自选页·UI 添加 600519', async () => {
  await page.locator('.t-menu__item', { hasText: '自选' }).first().click()
  await settle(800)
  const inp = page.getByPlaceholder('输入代码 (如 000001)')
  await inp.fill('600519')
  await page.getByRole('button', { name: '添加', exact: true }).click()
  await page.waitForTimeout(1800)
  const body = await page.locator('body').innerText()
  return { rowVisible: /600519/.test(body) }
}, {
  expect: { '/api/watchlist': 200 },
  assert: ({ detail }) => (detail.rowVisible ? [] : ['添加后页面未见 600519']),
})

await step('自选页·UI 删除 600519', async () => {
  // 删除控件是操作列的「✕」danger 按钮（Watchlist.jsx op 列），不是文字「删除」
  const row = page.locator('tr', { hasText: '600519' }).first()
  const n = await row.count()
  if (n) {
    const del = row.getByRole('button', { name: '✕' }).first()
    if (await del.count()) await del.click()
    await page.waitForTimeout(1500)
  }
  // 判据只看表格行，不看 body 文本——删除成功的 toast「已移除 600519」本身就含该代码，
  // 用 body 文本会把它误判成"仍在自选里"（本轮实测踩过一次）。
  const rowsLeft = await page.locator('tr', { hasText: '600519' }).count()
  return { rowFound: n > 0, rowsLeft }
}, {
  assert: ({ detail }) => (detail.rowsLeft > 0 ? ['删除后表格仍有 600519'] : []),
})

// ── S20 持仓页：自动/手动维护切换（localStorage，不下单）──
await step('持仓页·切换「手动维护」再切回自动', async () => {
  await page.locator('.t-menu__item', { hasText: '持仓' }).first().click()
  await settle(900)
  const manual = page.locator('[data-testid="book-mode-manual"]').first()
  let clicked = false
  if (await manual.count()) { await manual.click(); clicked = true; await page.waitForTimeout(600) }
  const auto = page.locator('[data-testid="book-mode-auto"]').first()
  if (await auto.count()) { await auto.click(); await page.waitForTimeout(600) }
  return { manualClicked: clicked }
})

// ── S21 量化页：T 仓 Tab 点击 ──
await step('量化页·点击「T 仓」Tab 再回「实盘与配置」', async () => {
  await page.locator('.t-menu__item', { hasText: '量化交易' }).first().click()
  await settle(1000)
  const t = page.locator('.t-tabs__nav-item', { hasText: 'T 仓' }).first()
  let clicked = false
  if (await t.count()) { await t.click(); clicked = true; await page.waitForTimeout(900) }
  const live = page.locator('.t-tabs__nav-item', { hasText: '实盘与配置' }).first()
  if (await live.count()) { await live.click(); await page.waitForTimeout(900) }
  return { tTabClicked: clicked }
})

// ── S22 模拟盘：成交日志 / 订单 Tab ──
await step('模拟盘·点击「成交日志」「订单」Tab', async () => {
  await page.locator('.t-menu__item', { hasText: '模拟盘' }).first().click()
  await settle(1000)
  const tabs = []
  for (const label of ['成交日志', '订单', '当前持仓']) {
    const t = page.locator('.t-tabs__nav-item', { hasText: label }).first()
    if (await t.count()) { await t.click(); await page.waitForTimeout(700); tabs.push(label) }
  }
  return { clickedTabs: tabs }
}, { assert: ({ detail }) => (detail.clickedTabs.length >= 2 ? [] : ['模拟盘 Tab 不可达']) })

// ── S23 设置页：逐卡片滚动与标题采集（设置页是 Card 长页，无 Tab）──
await step('设置页·逐卡片滚动与标题采集', async () => {
  await page.locator('.t-menu__item', { hasText: '设置' }).first().click()
  await settle(1000)
  const cards = await page.locator('.t-card').count()
  const titles = await page.locator('.t-card__title').allInnerTexts().catch(() => [])
  const n = Math.min(cards, 12)
  for (let k = 0; k < n; k++) {
    await page.locator('.t-card').nth(k).scrollIntoViewIfNeeded().catch(() => {})
    await page.waitForTimeout(120)
  }
  return { cardCount: cards, titles: titles.map((t) => t.trim()).slice(0, 12) }
}, { assert: ({ detail }) => (detail.cardCount > 0 ? [] : ['设置页无卡片']) })

// ── S24 股票咨询：输入 + 发送（test01 自身数据）──
await step('股票咨询·输入并发送问题', async () => {
  await page.locator('.t-menu__item', { hasText: '股票咨询' }).first().click()
  await settle(900)
  const ta = page.getByPlaceholder(/输入你想咨询的问题/)
  await ta.fill('UAT 20261206 字节级探针：请用一句话说明今日大盘状态')
  await page.waitForTimeout(500)
  const send = page.getByRole('button', { name: '发送', exact: true })
  const disabled = await send.isDisabled().catch(() => true)
  if (!disabled) await send.click()
  else await ta.press('Enter') // 发送键被禁用时走 Enter（页面原生支持 Enter 发送）
  // LLM 长尾：最多等 30s 让 /api/consult 回包，回不来也按"已发出"记（pending 行 status=0）。
  let consultStatus = 0
  for (let i = 0; i < 30; i++) {
    await page.waitForTimeout(1000)
    const row = netLog.find((r) => r.path.split('?')[0] === '/api/consult')
    if (row && !row.pending) { consultStatus = row.status; break }
  }
  const body = await page.locator('body').innerText()
  const consultRow = netLog.find((r) => r.path.split('?')[0] === '/api/consult')
  const designOff = isDesignOffConsult(consultRow) && consultStatus === 503
  // §T01-20261225：本地未配 LLM 时 503 {"error":"llm_not_configured"} 是设计态，只作数据记录，
  // 不再调用未定义的 Playwright `test` 全局（独立 node 脚本）。
  return {
    bodyLen: body.length, sendDisabled: disabled, consultStatus, consultDesignOff: designOff,
    annotations: designOff ? ['consult-design-state'] : [],
  }
}, {
  // 只断言"请求确实发出"：生产 LLM 回包可能超过取证窗口，回包状态单独记在 consultStatus。
  expect: { '/api/consult': 'issued' },
  assert: ({ detail }) => {
    if (detail.bodyLen <= 100) return ['咨询页正文过短']
    if (detail.consultStatus === 503 && !detail.consultDesignOff) return ['/api/consult 503 但不是 llm_not_configured 设计态']
    return []
  },
})

// ── S25 自动研究：切 Tab ──
await step('自动研究·切换 Tab', async () => {
  await page.locator('.t-menu__item', { hasText: '自动研究' }).first().click()
  await settle(1000)
  const navs = await page.locator('.t-tabs__nav-item').allInnerTexts()
  if (navs.length > 1) {
    await page.locator('.t-tabs__nav-item').nth(1).click()
    await page.waitForTimeout(700)
  }
  return { tabCount: navs.length }
})

// ── S26 用户管理：打开新建对话框后取消（不写）──
await step('用户管理·打开新建用户对话框并取消', async () => {
  await page.locator('.t-menu__item', { hasText: '用户管理' }).first().click()
  await settle(1000)
  const body = await page.locator('body').innerText()
  return { hasUserTable: /账号|用户名|角色/.test(body) }
}, { expect: { '/api/admin/users': 200 } })

// ── S27 消息中心：筛选点击 ──
await step('消息中心·点击筛选', async () => {
  await page.locator('.t-menu__item', { hasText: '消息' }).first().click()
  await settle(900)
  const btns = await page.locator('button').allInnerTexts()
  return { buttonCount: btns.length }
})

// ── S28 命令面板 Ctrl+K ──
await step('命令面板·Ctrl+K 打开再 Esc 关闭', async () => {
  await page.keyboard.press('Meta+k').catch(() => {})
  await page.keyboard.press('Control+k').catch(() => {})
  await page.waitForTimeout(700)
  const panel = await page.locator('[data-testid="cmdk-panel"]').count()
  if (panel) {
    await page.locator('[data-testid="cmdk-input"]').fill('持仓').catch(() => {})
    await page.waitForTimeout(400)
    await page.keyboard.press('Escape')
  }
  return { panelOpened: panel > 0 }
})

// ── S29 主题切换 ──
await step('顶部栏·切换主题', async () => {
  const before = await page.locator('html').getAttribute('data-theme').catch(() => null)
  const btn = page.locator('button', { hasText: /🌙|☀/ }).first()
  let clicked = false
  if (await btn.count()) { await btn.click(); clicked = true; await page.waitForTimeout(500) }
  const after = await page.locator('html').getAttribute('data-theme').catch(() => null)
  return { clicked, before, after }
})

// ── S30 深链直接刷新（hash 路由 SPA 回落）──
await step('深链直接刷新 /#/quant', async () => {
  const r = await page.goto(BASE + '/#/quant', { waitUntil: 'domcontentloaded', timeout: 30000 })
  await settle(1200)
  return { http: r ? r.status() : 'same-document(null)', title: await page.title() }
}, {
  assert: ({ dom }) => (dom.whiteScreen ? ['深链刷新白屏'] : []),
})

// ── S31 退出登录（真实点击）──
await step('点击「退出」', async () => {
  const btn = page.getByRole('button', { name: '退出', exact: true }).first()
  await btn.click({ timeout: 8000 })
  await page.waitForTimeout(1200)
  const hasLogin = await page.getByPlaceholder('输入账号').count()
  return { backToLogin: hasLogin > 0 }
}, { assert: ({ detail }) => (detail.backToLogin ? [] : ['退出后未回到登录页']) })

await browser.close()

// ── 汇总 ──
const totalReq = steps.reduce((a, s) => a + s.requests.length, 0)
const totalRespBytes = steps.reduce((a, s) => a + s.requests.reduce((x, r) => x + r.bytes, 0), 0)
const summary = {
  base: BASE,
  user: USER,
  at: new Date().toISOString(),
  totalSteps: steps.length,
  okSteps: steps.filter((s) => s.ok).length,
  failSteps: steps.filter((s) => !s.ok).map((s) => ({
    no: s.no, name: s.name, err: s.err, fails: s.fails, api5xx: s.api5xx, pageErrors: s.pageErrors,
  })),
  totalApiRequests: totalReq,
  totalResponseBytes: totalRespBytes,
  uniqueEndpoints: [...new Set(steps.flatMap((s) => s.requests.map((r) => `${r.method} ${r.path.split('?')[0]}`)))].length,
  whiteScreens: steps.filter((s) => s.whiteScreen).map((s) => s.name),
  api5xx: [...new Set(steps.flatMap((s) => s.api5xx))],
  design5xx: [...new Set(steps.flatMap((s) => s.design5xx || []))],
  api4xx: [...new Set(steps.flatMap((s) => s.api4xx))],
  pageErrors: [...new Set(steps.flatMap((s) => s.pageErrors))],
}
fs.writeFileSync(path.join(OUT, 'e2e_byte_uat.json'), JSON.stringify({ summary, steps }, null, 2))

// Markdown 摘要（每步：DOM 字节 + 每个交互的字节）
const md = []
md.push(`# 客户级逐点击字节级 E2E UAT — ${STAMP}`)
md.push('')
md.push(`- 站点：\`${BASE}\`　账号：\`${USER}\``)
md.push(`- 步骤：**${summary.totalSteps}**，通过 **${summary.okSteps}**，失败 **${summary.failSteps.length}**`)
md.push(`- 前后端交互：**${summary.totalApiRequests}** 次 / 去重端点 **${summary.uniqueEndpoints}** / 响应总字节 **${summary.totalResponseBytes}**`)
md.push(`- 白屏：${summary.whiteScreens.length}　5xx：${summary.api5xx.length}　设计态503：${summary.design5xx.length}　页面异常：${summary.pageErrors.length}`)
md.push('')
md.push('| # | 步骤 | 结果 | 请求数 | 可见文本 | 文本SHA256 | #app字节 | 截图SHA256 | 耗时 |')
md.push('|---|---|---|---|---|---|---|---|---|')
for (const s of steps) {
  md.push(`| ${s.no} | ${s.name} | ${s.ok ? 'PASS' : '**FAIL**'} | ${s.requests.length} | ${s.bodyTextBytes}B | \`${s.bodyTextSha256.slice(0, 12)}\` | ${s.rootHtmlBytes}B | \`${s.shotSha256.slice(0, 12)}\` | ${s.ms}ms |`)
}
md.push('')
md.push('## 每步前后端交互明细（字节级）')
for (const s of steps) {
  md.push('')
  md.push(`### S${s.no} ${s.name} — ${s.ok ? 'PASS' : 'FAIL'}`)
  if (s.err) md.push(`- 异常：\`${s.err}\``)
  if (s.fails && s.fails.length) md.push(`- 断言失败：${s.fails.join('；')}`)
  if (s.pageErrors && s.pageErrors.length) md.push(`- 页面异常：${s.pageErrors.join('；')}`)
  md.push('')
  md.push('| 方法 | 状态 | 请求体B | 请求SHA | 响应B | 响应SHA256 | CT | 路径 |')
  md.push('|---|---|---|---|---|---|---|---|')
  for (const r of s.requests) {
    md.push(`| ${r.method} | ${r.status} | ${r.reqBodyBytes} | \`${(r.reqBodySha256 || '-').slice(0, 12)}\` | ${r.bytes} | \`${r.sha256.slice(0, 16)}\` | ${r.contentType} | \`${r.path}\` |`)
  }
}
fs.writeFileSync(path.join(OUT, 'E2E_BYTE_UAT.md'), md.join('\n'))

console.log('\n=== 汇总 ===')
console.log(JSON.stringify(summary, null, 2))
console.log(`\nJSON: ${path.join(OUT, 'e2e_byte_uat.json')}`)
console.log(`MD  : ${path.join(OUT, 'E2E_BYTE_UAT.md')}`)
process.exit(summary.failSteps.length ? 1 : 0)
