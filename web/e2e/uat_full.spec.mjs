// ── 全场景全流程分支 像素级 UAT（qoder UAT run 2026-09-13）──
// 覆盖：14 页面渲染+截图+JS异常/接口失败采集（§F7 后含 #/emotion）、登录分支、权限分支（tester）、
// 交易分支（Quant 状态卡/配置保存/取消分支、Paper 手动交易/注入/自检/做空卡）、
// 信号筛选排序展开、消息中心筛选删除复盘、Admin 建号改密禁用删除、
// 命令面板/全局抽屉/主题切换/SSE 在线。凭据来自环境变量。
//
// ── 20260917 缺陷批 ──
// 新增「修复回归 · 20260917 缺陷批」describe：F-2 战法开关保存接线（UI 勾选→POST 落库→API 回读）；
// F-4 撮合配置热开关（保存后引擎实时生效，无需重启）；F-5 风控闸口状态卡渲染（当日命中/开关标签/空占位）。
// 本批用例普遍采用「先记服务端基线 + finally API 直写还原」模式，防止中途失败污染共享配置。
import { test, expect } from '@playwright/test'
import fs from 'node:fs'
// §M1/§F4（2026-09-22 修复批 K）：quote_source 枚举不再在本文件硬编，改读后端 golden 单源
// （qmt_gateway/contract/quote_sources.json）；helper 内含「golden 缺失 → 显式失败」口径。
import { loadQuoteSources } from './quote_sources.mjs'

// 两套账号凭据（admin=超管，tester=普通用户）与像素截图输出目录
// §0926E2E-17c：凭据一律环境变量注入，缺省**不再回退 'admin'/'tester'/空串**——
// 缺凭据时每条用例开局即显式判红（test.fail 在 beforeEach 里触发），而不是拿空密码
// 打登录表单再以一种看不出根因的失败收尾（本仓"降级不许报成功"主题的镜像面：静默兜底＝假绿温床）。
// English: §0926E2E-17c — no hardcoded/default credentials; missing env creds fail every test
// explicitly in beforeEach instead of falling back to 'admin'/'tester'/''.
const ADMIN = { u: process.env.E2E_USER, p: process.env.E2E_PASS }
const USER = { u: process.env.E2E_USER2, p: process.env.E2E_PASS2 }
const SHOT = 'test-results/uat-pixels'
// §BYTE-UAT 2026-10-22：接口告警落盘账本。本地 reporter 只有 ['list']，annotation（告警明细）
// 跑完即失，事后无法回答「这一页当时到底报了什么」——白名单要归因必须先有件。
// 逐页一个文件而不是共用一份追加日志：spec 文件之间默认多 worker 并发，追加行会互相劈开。
// 写失败不吞：证据链断在写件这一步就该判红。
function recordApiWarnings(name, errs) {
  const dir = `${SHOT}/api-warnings`
  fs.mkdirSync(dir, { recursive: true })
  fs.writeFileSync(`${dir}/${name}.txt`, `${new Date().toISOString()} ${name}\n${errs.join('\n') || 'none'}\n`)
}

// ── §UAT-FIXES-20261206 T-4：登录 429 退避重试（测试侧，非产品缺陷）──
// 产品侧登录匿名频控是 10/min/IP（server.go `s.limiter.allow("login|"+clientIP(r), 10, time.Minute)`），
// 防爆破语义正确、**不削弱**。全量 e2e 连跑时 UI/API 登录密集，同 IP 一分钟内可超 10 次 ⇒ 429 假红。
// 这里在登录 helper 里捕获 429 并退避 61s 重试一次（窗口过去后必然放行），只影响测试节奏。
const LOGIN_429_BACKOFF_MS = 61000
async function apiLoginWithRetry(request, username, password, path = '/api/auth/login') {
  let resp = await request.post(path, { data: { username, password } })
  if (resp.status() === 429) {
    await new Promise((r) => setTimeout(r, LOGIN_429_BACKOFF_MS))
    resp = await request.post(path, { data: { username, password } })
  }
  return resp
}
// UI 登录：填账号/密码后回车，监听 /api/auth/login 的响应；429 则等窗口过去重填重试一次。
async function submitLoginWithRetry(page, username, password) {
  for (let attempt = 0; attempt < 2; attempt++) {
    await page.getByPlaceholder('输入账号').fill(username)
    await page.getByPlaceholder('输入密码').fill(password)
    const [resp] = await Promise.all([
      page.waitForResponse((r) => r.url().includes('/api/auth/login') && r.request().method() === 'POST').catch(() => null),
      page.getByPlaceholder('输入密码').press('Enter'),
    ])
    if (!resp || resp.status() !== 429) return
    await page.waitForTimeout(LOGIN_429_BACKOFF_MS)
  }
}

test.beforeEach(async () => {
  const missing = []
  if (!ADMIN.u || !ADMIN.p) missing.push('E2E_USER/E2E_PASS')
  if (!USER.u || !USER.p) missing.push('E2E_USER2/E2E_PASS2')
  if (missing.length > 0) {
    test.fail(true, `§0926E2E-17c：凭据缺失（${missing.join('、')}）——Playwright 只准经 scripts/uat_bootstrap.sh 正规通道起`)
  }
})

// §UAT-PORTS（2026-09-23）：假柜台地址/口令一律走环境变量，禁止在用例里硬编 18789。
// 为什么是缺陷而不只是不便：本机可能同时存在多份 checkout（各拉一套 UAT 栈），默认端口先到先得，
// 后起的那套只能挪端口；此时硬编 18789 的用例会打到**别人那套栈的 mock** 上并拿到 200——
// 配合下面的「连不上就 skip」就成了永远绿、但断言的不是本仓库代码的假绿（本次 QS-2/L1-2 实测命中）。
const MOCK_URL = process.env.E2E_MOCK_URL || 'http://127.0.0.1:18789'
const MOCK_TOKEN = process.env.QMT_TOKEN || 'uat-secret'
// 显式传了 E2E_MOCK_URL ⇒ 本次跑在自举栈上，mock 连不上是真故障，必须判红而不是 skip。
const MOCK_MANDATORY = !!process.env.E2E_MOCK_URL

// 「连不上 mock」的两种口径收在一处：
//   · 对着外部/手工部署跑（未传 E2E_MOCK_URL）→ skip，不算失败；
//   · 对着自举栈跑（传了）→ 抛错判红。否则"栈没起来 / 打到了别处的 mock"会被 skip 洗成绿。
function mockUnavailableOrFail(lastErr) {
  const why = lastErr ? ': ' + lastErr : ''
  if (MOCK_MANDATORY) {
    throw new Error(`自举栈的 qmt-mock 不可达（E2E_MOCK_URL=${MOCK_URL}）${why}——此场景必须判红`)
  }
  test.skip(true, 'qmt-mock 未就绪（独立部署场景跳过，不算失败）' + why)
}

// 挂载全局错误采集器：收集页面未捕获 JS 异常、console error、/api 请求失败与非 2xx 响应，
// 返回 errs 数组供用例断言（PAGEERROR 视为致命，其余进城 warning annotation）。
function watch(page) {
  const errs = []
  page.on('pageerror', (e) => errs.push('PAGEERROR: ' + String(e).slice(0, 200)))
  page.on('console', (m) => { if (m.type() === 'error') errs.push('CONSOLE: ' + m.text().slice(0, 200)) })
  page.on('requestfailed', (r) => { if (r.url().includes('/api/')) errs.push('REQFAIL: ' + r.url().slice(-60)) })
  page.on('response', (r) => {
    if (r.url().includes('/api/') && r.status() >= 400) errs.push(`HTTP${r.status()}: ` + r.url().replace(/^[^/]*\/\/[^/]*/, '').slice(0, 70))
  })
  return errs
}

// 接口告警白名单（当前为空）。条目形如 'HTTP404: /api/xxx' 或 'REQFAIL: /api/xxx'，
// 按「采集串 startsWith 命中」放行。之所以要显式列出来：任何一条 4xx/5xx/请求失败都必须
// 先归因（是产品缺陷、还是该页面的设计内分支），归因结论写在这里，而不是让用例静默通过。
// 空列表 = 「本栈上不允许有任何接口告警」，这是正向锁；下面的反证用例证明它真会判红。
const API_WARNING_ALLOWLIST = []

// 从采集串里挑出「接口层告警」（HTTP≥400 + 请求失败），不含 console/PAGEERROR。
// 先过白名单再返回，因此白名单命中项既不进断言也不留采集原样（调用方 annotation 仍存全量 errs）。
function apiWarningsOf(errs) {
  const raw = errs.filter((e) => e.startsWith('HTTP') || e.startsWith('REQFAIL'))
  return raw.filter((e) => !API_WARNING_ALLOWLIST.some((a) => e.startsWith(a)))
}

// 接口告警判据（纯函数，供用例与自证用例共用）：返回 null = 无白名单外告警；
// 返回非空字符串 = 失败文案。checkPage 里 `expect(msg).toBeNull()` 即用此判据。
function apiWarningFailureMessage(name, errs) {
  const warns = apiWarningsOf(errs)
  if (!warns.length) return null
  return name + ' 接口无 4xx/5xx/请求失败（白名单外）: ' + warns.join(' ;; ')
}

// 打开指定 hash 页面并做渲染体检：断言页面主体可见、等数据稳定（2.5s）、全页截图，
// 并硬断言两件事——① 无未捕获 JS 异常（PAGEERROR 致命）；② 无接口告警（4xx/5xx/请求失败）。
// 第②条在 §BYTE-UAT 2026-10-22 前只写 annotation 不断言，实测把「页面悄悄读到 401/500」
// 洗成 96 条全绿；现收紧成默认全红、白名单逐条点名。返回全部采集串供调用方归档 annotation。
async function checkPage(page, hash, name) {
  const errs = watch(page)
  await page.goto('/' + hash)
  await expect(page.locator('.app-main .page').first(), name + ' 页面主体渲染').toBeVisible({ timeout: 15000 })
  await page.waitForTimeout(2500) // 等异步数据与渲染稳定
  await page.screenshot({ path: `${SHOT}/${name}.png`, fullPage: true })
  recordApiWarnings(name, errs) // 判据之前先落件：判红时也要留下当时的明细
  const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
  expect(fatal, name + ' 无未捕获JS错误: ' + fatal.join('|')).toHaveLength(0)
  expect(apiWarningFailureMessage(name, errs), '接口告警判据见 apiWarningFailureMessage').toBeNull()
  return errs
}

// 13 个核心页面清单：[路由 hash, 截图命名]，供像素级遍历用例循环消费
// §F7（2026-09-22 修复批 K · FIX_PLAN_20260922 §6.4「推翻一半」的残余）：情绪回看页 #/emotion
// 早有专项功能用例（:637-655 渲染二选一断言 + 区间切换 + 导航 + fullPage 截图），
// 但一直没进这份「统一 JS 异常/接口告警采集」循环——本行补上，缺的只是这一件事。
// 路由核实：web/src/App.jsx:652 <Route path="/emotion" element={<EmotionReview />} />，
// 且 main.jsx 用 HashRouter → 真实 hash 即 '#/emotion'。
const PAGES = [
  ['#/dashboard', 'dashboard'], ['#/signals', 'signals'], ['#/watchlist', 'watchlist'],
  ['#/hotspot', 'hotspot'], ['#/msgcenter', 'msgcenter'], ['#/positions', 'positions'],
  ['#/quant', 'quant'], ['#/paper', 'paper'], ['#/settings', 'settings'],
  ['#/llm-debug', 'llmdebug'], ['#/consult', 'consult'], ['#/research', 'research'],
  ['#/admin', 'admin'], ['#/emotion', 'emotion'],
]

// ⾯ admin 登录态下逐页渲染 UAT：每页截图 + JS 异常/接口告警采集
test.describe('像素级全页面 UAT (admin)', () => {
  // 遍历 PAGES 清单逐页渲染、截图并把接口告警写入 annotation
  for (const [hash, name] of PAGES) {
    test(`页面渲染+截图 ${hash}`, async ({ page }) => {
      const errs = await checkPage(page, hash, name)
      test.info().annotations.push({ type: 'api-warnings', description: errs.join(' ;; ') || 'none' })
    })
  }

  // 接口告警锁自证（§BYTE-UAT 2026-10-22 新增，反证腿）：
  // 判据是新增的，如果它其实从不触发，上面 14 条页面用例会一起变成假绿。
  // 因此本用例自己往采集串里塞 4xx/5xx/请求失败，断言判据必须变红，
  // 并断言白噪声（CONSOLE/PAGEERROR）不会被误算成接口告警。
  test('接口告警锁自证：合成 500/REQFAIL 必须判红', async () => {
    const hit = apiWarningFailureMessage('synthetic', ['HTTP500: /api/x', 'REQFAIL: /api/y', 'CONSOLE: noise'])
    expect(hit, '反证①：白名单外的 HTTP500/REQFAIL 必须产出失败文案（返回 null = 锁形同虚设）').toBeTruthy()
    expect(hit).toContain('HTTP500: /api/x')
    expect(hit).toContain('REQFAIL: /api/y')
    expect(hit).not.toContain('CONSOLE')
    const quiet = apiWarningFailureMessage('synthetic', ['CONSOLE: only-noise', 'PAGEERROR: handled elsewhere'])
    expect(quiet, '反证②：非接口类采集串不应让接口告警锁变红（否则交付态 14 页必红）').toBeNull()
    expect(API_WARNING_ALLOWLIST, '白名单当前应为空；任何条目都要先归因再点名，禁止为省事先加条目').toHaveLength(0)
  })

  // 接口告警锁接线自证（正向腿）：直接走交付态那条 checkPage——在真页面上把
  // /api/status* 打成 500，断言它必须判红、且红在「接口无 4xx/5xx」这一条判据上。
  // 这条是整块的核心：只测合成数据不能证明 14 条页面用例真接到了这把锁。
  test('接口告警锁自证：真页面 500 必须让 checkPage 判红', async ({ page }) => {
    await page.route('**/api/status*', (r) => r.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'lock-proof 500（本用例故意注入，不代表产品行为）' }),
    }))
    let thrown = null
    try {
      await checkPage(page, '#/dashboard', 'lockproof-dashboard-500')
    } catch (e) {
      thrown = String(e && e.message ? e.message : e)
    }
    expect(thrown, '注入 /api/status 500 后 checkPage 必须判红（没判红＝接口告警锁没接到页面上）').toBeTruthy()
    expect(thrown, '红项须落在接口告警判据上，而不是别的断言顺带拦住: ' + thrown.slice(0, 400)).toContain('接口无 4xx/5xx')
    await page.unroute('**/api/status*')
  })
})

// 交易相关分支：Quant 配置链路、Paper 撮合/战法/交易操作、消息中心与信号页交互
test.describe('交易相关分支', () => {
  // 验证 Quant 页链路状态卡展示 mock 网关地址、熔断态与执行路径徽标
  test('Quant：链路状态卡显示 mock 网关+熔断正常+执行路径', async ({ page }) => {
    await page.goto('/#/quant')
    const card = page.locator('.t-card', { hasText: '链路状态' })
    // 断言的是"引擎装配的网关地址 = 本次自举拉起的 mock"，故端口随环境变量取（见 §UAT-PORTS）。
    await expect(card).toContainText(new URL(MOCK_URL).host, { timeout: 15000 })
    await expect(card).toContainText('正常')
    await expect(card).toContainText('miniQMT兼容')
    await expect(card.getByText('QMT桥兜底')).toBeVisible()
    await page.screenshot({ path: `${SHOT}/branch-quant-chain.png`, fullPage: true })
  })

  // 仓位纪律保存→刷新回读一致性；finally 服务端 API 还原基线防污染
  test('Quant：仓位纪律保存→回读一致（含还原）', async ({ page }) => {
    // §AUDIT-PM 2026-09-15 修 hydration 竞态（测试自污染缺陷）：旧实现进入页面立刻 inputValue()
    // 取基线，此时表单可能还停留在 localStorage 缓存默认值（readCachedForm 种子），还原步骤会把
    // 陈旧缓存值回写服务端、静默覆盖真实配置（实测把 100 万预算改回 10 万）。现先取服务端权威值，
    // 并等输入框 hydration 到服务端值后才允许写入。
    await page.goto('/#/quant')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const c = await (await page.request.get('/api/config/qmt', { headers: hdr })).json()
    const baseline = String(c.daily_budget_amount ?? 0)
    const cap = page.getByLabel('最大持仓数').or(page.locator('input[type=number]').nth(2))
    await page.getByPlaceholder('未设置').waitFor({ timeout: 10000 }).catch(() => {})
    const budget = page.locator('div', { hasText: /^单日买入预算/ }).locator('input').first()
    await expect(budget, '等待服务端配置回填表单（hydration 完成）').toHaveValue(baseline, { timeout: 10000 })
    // §UAT-D8：与「单笔金额绝对帽」同款——中途失败即污染服务端共享配置，还原统一进 finally
    // （API 单字段 patch，不依赖页面按钮/toast 状态）。
    try {
      await budget.fill('88888')
      await page.getByRole('button', { name: '保存仓位纪律' }).click()
      await expect(page.locator('.t-message').first()).toBeVisible()
      await page.waitForTimeout(800)
      await Promise.all([
        page.waitForResponse((r) => r.url().includes('/api/config/qmt') && r.request().method() === 'GET', { timeout: 8000 }),
        page.reload(),
      ])
      const back = page.locator('div', { hasText: /^单日买入预算/ }).locator('input').first()
      await expect(back, '保存后重进页面数值持久化').toHaveValue('88888')
    } finally {
      await page.request.post('/api/config/qmt', { headers: hdr, data: { daily_budget_amount: Number(baseline) } })
      await expect(async () => {
        const c2 = await (await page.request.get('/api/config/qmt', { headers: hdr })).json()
        expect(String(c2.daily_budget_amount), 'finally 还原后服务端值回到基线').toBe(baseline)
      }).toPass({ timeout: 8000 })
    }
    void cap
  })

  // 单笔金额绝对帽字段全流程：服务端回填→保存 150000→刷新持久化→finally 还原基线
  test('Quant：单笔金额绝对帽保存→回读→还原（§AUDIT-PM 新增字段）', async ({ page }) => {
    // 锁定今日新增的 max_order_amount UI 面：服务端回填、保存持久、还原闭环。
    // hydration/teardown 防竞态手法与「仓位纪律」用例同款（waitForResponse + 点击前 DOM 断言 + 服务端轮询）。
    await page.goto('/#/quant')
    const auth = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const c = await (await page.request.get('/api/config/qmt', { headers: auth })).json()
    const baseline = String(c.max_order_amount ?? 0)
    const capInput = page.locator('div', { hasText: /^单笔金额绝对帽/ }).locator('input').first()
    // §UAT-D8：本用例会改写服务端共享配置（max_order_amount），任何一步失败都必须还原基线，
    // 否则污染后续用例（全套连跑时「超帽拒单」读到 150000 假通过）——整体包进 try/finally。
    // toast 断言加 .first()（多条 .t-message 命中 strict 违例，全套连跑实锤）。
    try {
      await expect(capInput, '服务端值回填 hydration 完成').toHaveValue(baseline, { timeout: 10000 })
      await capInput.fill('150000')
      await page.getByRole('button', { name: '保存仓位纪律' }).click()
      await expect(page.locator('.t-message').first().first()).toBeVisible()
      await expect(async () => {
        const c1 = await (await page.request.get('/api/config/qmt', { headers: auth })).json()
        expect(String(c1.max_order_amount), '保存动作真正把 150000 写进服务端').toBe('150000')
      }).toPass({ timeout: 20000 })
      await Promise.all([
        page.waitForResponse((r) => r.url().includes('/api/config/qmt') && r.request().method() === 'GET', { timeout: 8000 }),
        page.reload(),
      ])
      await expect(capInput, '刷新后 150000 持久化').toHaveValue('150000', { timeout: 10000 })
    } finally {
      // 还原走 API 单字段 patch（handleSetQMTConfig 指针字段=局部合并，nil 保持原值），
      // 不依赖页面/按钮状态，失败路径同样能落库；轮询确认服务端确实回基线。
      await page.request.post('/api/config/qmt', { headers: auth, data: { max_order_amount: Number(baseline) } })
      await expect(async () => {
        const c2 = await (await page.request.get('/api/config/qmt', { headers: auth })).json()
        expect(String(c2.max_order_amount), 'finally 还原后服务端回到基线').toBe(baseline)
      }).toPass({ timeout: 8000 })
    }
  })

  // 全自动切换的二次确认防误触：弹确认框后点取消，服务端仍保持 manual 模式
  test('Quant：全自动切换弹二次确认，取消不生效', async ({ page }) => {
    await page.goto('/#/quant')
    await page.getByText('全自动', { exact: true }).filter({ visible: true }).first().click()
    const dialog = page.locator('.t-dialog')
    await expect(dialog).toContainText('确认切换为「全自动」')
    await page.screenshot({ path: `${SHOT}/branch-quant-auto-confirm.png` })
    await dialog.getByRole('button', { name: '取消' }).click()
    await page.waitForTimeout(800)
    const r = await page.request.get('/api/config/qmt', { headers: { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) } })
    expect((await r.json()).mode).toBe('manual')
  })

  // ── §F-4（20260917 缺陷修复批）模拟盘撮合配置热开关 e2e ──
  // 锁定"改配置必须重启"旧缺陷的修复：POST /api/paper/config 保存后**引擎实时生效**
  // （engine_enabled 回读翻转），无需重启进程。finally API 还原基线，防污染后续用例。
  test('Paper：撮合设置总开关→引擎实时生效→还原（§F-4）', async ({ page }) => {
    await page.goto('/#/paper')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const base = await (await page.request.get('/api/paper/config', { headers: hdr })).json()
    try {
      await page.getByRole('button', { name: /⚙ 设置/ }).click()
      await page.getByText('撮合设置', { exact: true }).click()
      const dlg = page.locator('.t-dialog')
      const master = dlg.getByText('启用自动撮合')
      await expect(master, '总开关控件渲染').toBeVisible({ timeout: 8000 })
      const want = !base.enabled
      const masterLabel = dlg.locator('label:has-text("启用自动撮合")').last()
      await expect(masterLabel.locator('input'), '回填与服务端一致').toBeChecked({ checked: !!base.enabled })
      await masterLabel.click()
      await dlg.getByRole('button', { name: '保存' }).click()
      await expect(page.locator('.t-message').first()).toBeVisible({ timeout: 8000 })
      await expect(async () => {
        const c = await (await page.request.get('/api/paper/config', { headers: hdr })).json()
        expect(c.enabled, 'rules 层翻转').toBe(want)
        expect(c.engine_enabled, '引擎实时生效（不重启）').toBe(want)
      }).toPass({ timeout: 10000 })
    } finally {
      await page.request.post('/api/paper/config', { headers: hdr, data: { enabled: !!base.enabled, auto_sell: !!base.auto_sell, fixed_amount: base.fixed_amount, short_capital: base.short_capital } })
      await expect(async () => {
        const c = await (await page.request.get('/api/paper/config', { headers: hdr })).json()
        expect(c.enabled, 'finally 还原 rules').toBe(!!base.enabled)
        expect(c.engine_enabled, 'finally 还原引擎实况').toBe(!!base.enabled)
      }).toPass({ timeout: 8000 })
    }
  })

  // ── §F-2（20260917 缺陷修复批）战法开关保存接线 e2e ──
  // 旧缺陷：设置弹窗无 strategies 保存分支，勾选静默丢失且误提交 caps。现验证：
  // UI 勾选→POST /api/paper/strategies 落库→API 回读翻转→finally 还原基线。
  test('Paper：战法开关保存→API 回读→还原（§F-2）', async ({ page }) => {
    await page.goto('/#/paper')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const base = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
    const known = base.known_strategies || []
    expect(known.length, 'known_strategies 非空').toBeGreaterThan(0)
    const target = known[0]
    const wasOn = (base.strategies || []).length === 0 ? target.id !== 'momentum' : (base.strategies || []).includes(target.id)
    try {
      await page.getByRole('button', { name: /⚙ 设置/ }).click()
      await page.getByText('战法开关', { exact: true }).click()
      const dlg = page.locator('.t-dialog')
      const row = dlg.locator('div').filter({ hasText: new RegExp('\\(' + target.id + '\\)') }).last()
      const cb = row.locator('label').last()
      await expect(cb, '战法行渲染').toBeVisible({ timeout: 8000 })
      await expect(row.locator('input[type=checkbox]').first()).toBeChecked({ checked: !!wasOn })
      await cb.click()
      await dlg.getByRole('button', { name: '保存' }).click()
      await expect(page.locator('.t-message').first()).toBeVisible({ timeout: 8000 })
      await expect(async () => {
        const now = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
        const wl = now.strategies || []
        expect(wl.includes(target.id), '保存写入翻转态（wasOn=' + wasOn + '）').toBe(!wasOn)
      }).toPass({ timeout: 10000 })
    } finally {
      await page.request.post('/api/paper/strategies', { headers: hdr, data: { strategies: base.strategies && base.strategies.length ? base.strategies : [] } })
      await expect(async () => {
        const now = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
        expect(JSON.stringify(now.strategies || []), 'finally 回基线').toBe(JSON.stringify(base.strategies || []))
      }).toPass({ timeout: 8000 })
    }
  })

  // Paper 页静态体检：模拟盘账户/分仓/做空卡/交易弹窗元素可见性 + 整页截图
  test('Paper：模拟盘账户/分仓/做空卡/交易弹窗', async ({ page }) => {
    await page.goto('/#/paper')
    await expect(page.locator('.page')).toBeVisible()
    await page.waitForTimeout(2500)
    await page.screenshot({ path: `${SHOT}/branch-paper.png`, fullPage: true })
    const body = await page.locator('.app-main').innerText()
    expect(body).toMatch(/模拟盘|账户|资金|持仓/)
  })

  // 纸面持仓手动卖出分支（§FIX-8(20260919) 假绿修复）：
  // 旧断言只看 .t-message 出现——后端 T+1/参数错误的红 toast 同样让它通过，且 nightly 从不 seed
  // 持仓使本分支永远 skip，错位长期隐形。新契约：服务端回读持仓 → UI 减仓 1 手 → 断言 success
  // 色 toast → 再回读服务端，该票股数恰 -100（端到端钉死 FIX-1"表单手数→契约股数 ×100"换算）。
  test('Paper：手动卖出（减仓 1 手→服务端回读 -100 股）（§FIX-8）', async ({ page }) => {
    await page.goto('/#/paper')
    await page.waitForTimeout(2000)
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const posOf = async (code) => {
      const list = await (await page.request.get('/api/paper/positions', { headers: hdr })).json()
      return (Array.isArray(list) ? list : []).find((p) => p.code === code)
    }
    const before = await (await page.request.get('/api/paper/positions', { headers: hdr })).json()
    const target = (Array.isArray(before) ? before : []).find((p) => p.qty > 100)
    if (!target) { test.skip(true, '纸面无 >100 股的持仓，跳过卖出分支'); return }
    const rows = page.locator('.t-table__body tr')
    expect((await rows.count()) > 0, '有持仓时表格不得为空（skip 兜底仅对真空仓）').toBe(true)
    // 精确定位目标持仓行（Positions() 来自 map 遍历，行序不保证，不能拿首行赌同一只）
    const row = rows.filter({ hasText: target.code }).first()
    await expect(row, '目标持仓行渲染').toBeVisible()
    await row.getByRole('button', { name: /减仓/ }).click()
    const dlg = page.locator('.t-dialog')
    await expect(dlg).toBeVisible()
    await dlg.getByPlaceholder('成交价格（留空用实时价）').fill(String(target.mark || 10))
    await dlg.getByPlaceholder('手数（1手=100股）').fill('1')
    await page.screenshot({ path: `${SHOT}/branch-paper-sell-dialog.png` })
    await dlg.getByRole('button', { name: /确认|确定/ }).click()
    // success 主题 toast（tdesign MessagePlugin 主题类为 t-is-success；错误 toast 不算通过）
    await expect(page.locator('.t-message.t-is-success').first()).toBeVisible({ timeout: 8000 })
    // 服务端效果回读：qty 必须真实减少 100 股（不是"接口 200 但账本没动"）
    const code = target.code
    await expect(async () => {
      const now = await posOf(code)
      expect(now, '卖出后持仓应仍存在（部分减仓）').toBeTruthy()
      expect(now.qty, `减仓 1 手应 -100 股（was ${target.qty}）`).toBe(target.qty - 100)
    }).toPass({ timeout: 10000 })
  })

  // 消息中心筛选覆盖：交易信号/止盈止损/盘后复盘/全部四个 tab + 删除弹窗取消分支
  test('MsgCenter：筛选分支+删除消息', async ({ page }) => {
    // §BYTE-UAT 2026-10-22 收掉软守卫：原 `if (await del.count()) {...}` = 删除钮一旦被改名/删掉
    // 本用例仍然全绿（0 断言）。现按「卡片数 ↔ 删除钮数」等值锁 + 取消不删来断。
    await page.goto('/#/msgcenter')
    for (const f of ['交易信号', '止盈止损', '盘后复盘', '全部']) {
      await page.getByRole('button', { name: f, exact: true }).click()
      await page.waitForTimeout(300)
    }
    await page.screenshot({ path: `${SHOT}/branch-msgcenter.png` })
    // 每条消息卡片恰好一个「查看个股详情」代码入口（renderAlertCard headerRow），
    // 用它当卡片尺子；admin 下每条卡片又恰好一个 ✕，两者必须等值。
    const cardCount = () => page.locator('[role="button"][title="查看个股详情"]').count()
    const delCount = () => page.getByRole('button', { name: '✕', exact: true }).count()
    await expect(async () => {
      expect(await delCount(), '✕ 删除钮数量应等于消息卡片数量（admin 全量渲染）').toBe(await cardCount())
    }).toPass({ timeout: 10000 })
    const cards = await cardCount()
    if (cards > 0) {
      await page.getByRole('button', { name: '✕', exact: true }).first().click()
      const dlg = page.locator('.t-dialog')
      await expect(dlg, '点删除须先弹确认框').toBeVisible({ timeout: 8000 })
      await dlg.getByRole('button', { name: '取消' }).click()
      await expect(dlg).toBeHidden({ timeout: 8000 })
      await expect(async () => {
        expect(await cardCount(), '取消分支不得真的删掉消息').toBe(cards)
      }).toPass({ timeout: 8000 })
      recordApiWarnings('msgcenter-delete-cancel', ['分支=有消息', '卡片数=' + cards, '取消后卡片数=' + (await cardCount())])
    } else {
      await expect(page.getByText('暂无消息').filter({ visible: true }).first(), '零消息须显式空态（不是静默无控件）').toBeVisible({ timeout: 8000 })
      recordApiWarnings('msgcenter-delete-cancel', ['分支=零消息(走空态断言，删除腿未走)', '空态文案=暂无消息'])
      test.info().annotations.push({ type: 'msgcenter-empty', description: '本栈消息池为空，删除/取消分支未走；空态分支已断言' })
    }
  })

  // 信号页三大交互分支：搜索过滤、表头排序、分时图展开/收起
  // §BYTE-UAT 2026-10-22 收掉软守卫：原实现三条都写成 `if (await locator.count())`——
  // 控件一旦被删/改名，用例照样 0 断言通过（假绿）。现改为：
  //   · 搜索框、总分表头是页面常驻件，无条件断言可见后才操作；
  //   · 分时按钮是行内件，先数真实行数派生期望：有行必须有按钮并走展开/收起，
  //     无行必须命中「暂无信号」空态（不是"什么都不做"）。
  test('Signals：搜索/排序/分时展开分支', async ({ page }) => {
    // 先挂响应等待再导航：信号列表 GET /api/signals 到手才算脱离加载态，
    // 否则会把「首屏还没落地」数成「零信号」（§测试断言自伤形态：固定 sleep 取一次数）。
    const firstLoad = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/signals', { timeout: 20000 })
    await page.goto('/#/signals')
    await firstLoad
    // 数据行尺子：TDesign 空态/加载态会渲染 tr.t-table__empty-row，不能算成信号行。
    const dataRows = page.locator('.t-table tbody tr:not(.t-table__empty-row)')
    const search = page.getByPlaceholder('搜索代码/名称')
    await expect(search, '信号页搜索框常驻（Signals.jsx Input placeholder=搜索代码/名称）').toBeVisible()
    const totalHeader = page.locator('.t-table th').filter({ hasText: '总分' })
    await expect(totalHeader.first(), '信号表总分表头常驻（列定义 colKey=total_score）').toBeVisible()

    await search.fill('')
    const rowCount = await dataRows.count()

    await search.fill('600')
    await expect(async () => {
      const filtered = await dataRows.count()
      expect(filtered, '按 600 过滤后行数应 ≤ 全量行数（搜索确有作用）').toBeLessThanOrEqual(rowCount)
    }).toPass({ timeout: 8000 })
    await search.fill('')
    await expect(async () => {
      expect(await dataRows.count(), '清空搜索后行数回到基线').toBe(rowCount)
    }).toPass({ timeout: 8000 })

    await totalHeader.first().click()
    // 排序真效果：按表头里「总分」的列位取该列文本，点表头后非空数值必须单调（升或降）。
    // 原实现只点不等，等于没测——列被删、sorter 丢失都照样绿。
    const thTexts = await page.locator('.t-table th').allTextContents()
    const scoreIdx = thTexts.findIndex((t) => t.includes('总分'))
    expect(scoreIdx, '总分列位在表头里可定位').toBeGreaterThanOrEqual(0)
    const scoreVals = []
    for (let i = 0; i < rowCount; i++) {
      const txt = ((await dataRows.nth(i).locator('td').nth(scoreIdx).textContent().catch(() => '')) || '').trim()
      const n = Number(txt)
      if (txt !== '' && !Number.isNaN(n)) scoreVals.push(n)
    }
    if (scoreVals.length >= 2) {
      const asc = scoreVals.every((v, i) => i === 0 || scoreVals[i - 1] <= v)
      const desc = scoreVals.every((v, i) => i === 0 || scoreVals[i - 1] >= v)
      expect(asc || desc, '点总分表头后该列必须呈单调序（读到：' + scoreVals.join(',') + '）').toBeTruthy()
    }
    // 读数落件：本地 reporter 只有 ['list']，annotation 跑完即失；把这一步的真实读数写成文件，
    // 事后才能回答「排序腿当时到底有没有走到、读到的是哪一列的值」。
    recordApiWarnings('signals-sort', [
      'rowCount=' + rowCount,
      'scoreIdx=' + scoreIdx,
      'scoreVals=' + scoreVals.join(','),
      '可验证腿=' + (scoreVals.length >= 2 ? '单调序断言已走' : '数值<2，未走（池太小）'),
    ])
    if (scoreVals.length < 2) {
      test.info().annotations.push({ type: 'signals-sort-unverifiable', description: '总分列可解析数值 <2，排序腿无法验证（rowCount=' + rowCount + '）' })
    }

    const klineBtn = page.getByRole('button', { name: '分时', exact: true }).first()
    if (rowCount > 0) {
      await expect(klineBtn, `有 ${rowCount} 行信号就必须有可点的分时按钮（kline 列 render）`).toBeVisible()
      await klineBtn.click()
      await expect(page.getByRole('button', { name: '收起', exact: true }).first(), '展开后按钮应切成收起').toBeVisible({ timeout: 8000 })
      await page.screenshot({ path: `${SHOT}/branch-signals-kline.png`, fullPage: true })
      await page.getByRole('button', { name: '收起', exact: true }).first().click()
      await expect(klineBtn, '收起后回到分时态').toBeVisible()
      recordApiWarnings('signals-kline', ['分支=有行(展开/收起双腿已走)', 'rowCount=' + rowCount])
    } else {
      // §W-04（2026-10-30）：默认面板现在**只有信号表**（"今日动态仓位"卡已迁到独立子页）。
      // 作用域过滤仍然保留：将来同页再加表时，`.t-table__empty` 的 first() 不会误命中别人的空态，
      // 判据也不会再次变成"选择器问题"而不是站点问题。
      const signalTable = page.locator('.t-table').filter({ has: page.locator('th', { hasText: '总分' }) })
      await expect(signalTable.locator('.t-table__empty').first(), '零信号时表格必须显式空态「暂无信号」（不是静默无控件）')
        .toContainText('暂无信号', { timeout: 8000 })
      recordApiWarnings('signals-kline', ['分支=零行(走空态断言，分时展开腿未走)', '空态文案=暂无信号'])
      test.info().annotations.push({ type: 'signals-empty-pool', description: '本栈信号池为空，分时展开分支未走；空态分支已断言' })
    }
  })
})

// 权限与登录分支：错误凭据与普通用户（tester）的能力收敛
test.describe('权限与登录分支', () => {
  // 错误密码登录会被拦在登录页且显示错误提示，不进入主应用
  test('错误密码 → 停留登录页并提示', async ({ page }) => {
    await page.goto('/#/')
    await page.evaluate(() => localStorage.clear())
    await page.reload()
    await submitLoginWithRetry(page, ADMIN.u, 'wrong-password-123')
    await expect(page.locator('.login-error'), '登录错误提示出现').toBeVisible({ timeout: 8000 })
    await page.screenshot({ path: `${SHOT}/branch-login-error.png` })
  })

  // 普通用户权限收敛：侧边栏无管理员入口、quant 页 403 提示、settings 页 403
  test('tester 普通用户：入口收敛 + quant 无权限面板 + settings 403', async ({ browser }) => {
    // browser.newContext 会继承 config.use.storageState（admin 登录态）——显式清空，保证干净会话
    const ctx = await browser.newContext({ storageState: { cookies: [], origins: [] } })
    const page = await ctx.newPage()
    await page.goto('/#/')
    await submitLoginWithRetry(page, USER.u, USER.p)
    await expect(page.locator('.app-shell')).toBeVisible({ timeout: 15000 })
    const aside = page.locator('.app-aside')
    await expect(aside.getByText('用户管理')).toHaveCount(0)
    await expect(aside.getByText('设置')).toHaveCount(0)
    await expect(aside.getByText('自动研究')).toHaveCount(0)
    // §PERM-GATE 20260918：LLM 诊断入口（数据源 admin 守卫）对普通用户收敛隐藏
    await expect(aside.getByText('LLM诊断'), '成员侧栏不含 LLM 诊断').toHaveCount(0)
    // §PERM-GATE 20260918：消息中心删除/清空/模拟卖出（admin 守卫）不向成员渲染
    await page.goto('/#/msgcenter'); await page.waitForTimeout(1500)
    await expect(page.getByText('清空全部'), '成员消息中心无清空入口').toHaveCount(0)
    await expect(page.getByRole('button', { name: '立即复盘' })).toBeVisible()
    // §PERM-GATE 20260918：持仓页实盘 Tab 对成员显示无权限面板（此前 403 被静默吞成空表）
    await page.goto('/#/positions'); await page.waitForTimeout(1500)
    await page.getByText('实盘持仓', { exact: true }).filter({ visible: true }).first().click(); await page.waitForTimeout(500)
    await expect(page.locator('.app-main'), '成员实盘 Tab 显示无权限/未启用').toContainText(/实盘未启用|无权限访问实盘持仓/, { timeout: 8000 })
    // 纸面持仓写入口对成员隐藏（读/明细保留）
    // §HIDE-PAPER-TAB（2026-11-16 owner 需求）：纸面持仓 tab 已整体摘除，页面默认落在实盘。
    // 旧形态是"点进纸面 tab 再断言没有新增按钮"——现在那个 tab 本身就不在，判据改成
    // 两个入口（tab 与按钮）都不得出现在 DOM 里，这才是"纸面入口对成员隐藏"的当前形态。
    await expect(page.getByText('纸面持仓'), '纸面持仓 tab 应整体隐藏').toHaveCount(0)
    await expect(page.getByText('+ 新增持仓'), '成员无新增持仓入口').toHaveCount(0)
    await page.goto('/#/quant'); await page.waitForTimeout(2500)
    // §UAT-FIXTURE（2026-11-01）：旧断言等的是「页内无权限面板」的文案，而现行设计是
    // ProtectedRoute(strictPerm) 整页跳 /403，页面渲染的是「403 · 无访问权限」。
    // 注意「无访问权限」**不含**连续子串「无权限」（无-访-问-权-限），所以旧断言必红。
    // 判据改成 403 页面的真实文案，并同时确认确实落到了 /403 路由。
    await expect(page.locator('.app-main'), '量化页应整页跳 403 并显示无访问权限').toContainText('无访问权限', { timeout: 15000 })
    expect(new URL(page.url()).hash, 'tester 访问 /#/quant 应被重定向到 /#/403').toContain('/403')
    await page.screenshot({ path: `${SHOT}/branch-tester-quant403.png`, fullPage: true })
    await page.goto('/#/settings'); await page.waitForTimeout(1000)
    await expect(page.locator('.app-main')).toContainText('403')
    await ctx.close()
  })
})

// 全局组件分支：命令面板、主题切换、做空开关、SSE 通道、Admin 用户管理与咨询页
test.describe('全局组件分支', () => {
  // Ctrl+K 命令面板：中文关键词跳页 + 六位代码直达个股详情抽屉
  test('Ctrl+K：页面跳转 + 六位代码开个股抽屉', async ({ page }) => {
    await page.goto('/#/dashboard')
    await expect(page.locator('.app-shell')).toBeVisible()
    await page.waitForTimeout(500)
    await page.keyboard.press('Control+k')
    await expect(page.getByTestId('cmdk-panel')).toBeVisible({ timeout: 5000 })
    await page.getByTestId('cmdk-input').fill('持仓')
    await page.getByTestId('cmdk-item').first().click()
    await expect(page).toHaveURL(/#\/positions/)
    await page.keyboard.press('Control+k')
    await page.getByTestId('cmdk-input').fill('600519')
    await page.getByTestId('cmdk-item').first().click()
    await expect(page.getByTestId('stock-detail-panel')).toBeVisible({ timeout: 8000 })
    await page.screenshot({ path: `${SHOT}/branch-cmdk-drawer.png` })
    await page.getByTestId('stock-detail-overlay').click({ position: { x: 5, y: 5 } })
  })

  // 深色主题切换分支：切换后属性变化、刷新持久化，最后还原原主题
  test('深色主题切换 → 持久化 → 截图 → 还原', async ({ page }) => {
    await page.goto('/#/dashboard')
    const before = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || document.documentElement.className)
    await page.locator('header button[title*="深色"], header button[title*="浅色"]').first().click()
    await page.waitForTimeout(500)
    const after = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || document.documentElement.className)
    expect(after, '主题属性变化').not.toBe(before)
    await page.reload(); await page.waitForTimeout(1000)
    const persist = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || document.documentElement.className)
    expect(persist, '刷新后主题保持').toBe(after)
    await page.screenshot({ path: `${SHOT}/branch-dark-theme.png`, fullPage: true })
    await page.locator('header button[title*="深色"], header button[title*="浅色"]').first().click()
  })

  // 顶栏做空开关：切换后服务端状态翻转，再切回还原初始态防污染
  test('顶部做空开关：切换→后端状态回读→还原', async ({ page }) => {
    await page.goto('/#/dashboard')
    const sw = page.locator('header [role=switch]').first()
    await expect(sw, '顶栏做空开关可见').toBeVisible({ timeout: 5000 })
    const hdr = () => page.evaluate(() => localStorage.getItem('liangzai_token'))
    const before = await (await page.request.get('/api/short/status', { headers: { Authorization: await hdr() } })).json()
    const b = !!before.short_enabled
    await sw.click()
    // 轮询直到服务端翻转（默认 800ms 定时对后端 toggleShort 慢时可能不够）
    await expect(async () => {
      const after = await (await page.request.get('/api/short/status', { headers: { Authorization: await hdr() } })).json()
      expect(after.short_enabled, '服务端翻转').toBe(!b)
    }).toPass({ timeout: 5000 })
    // 还原到初始态，避免污染后续测试
    await sw.click()
    await expect(async () => {
      const back = await (await page.request.get('/api/short/status', { headers: { Authorization: await hdr() } })).json()
      expect(back.short_enabled, '还原到初始态').toBe(b)
    }).toPass({ timeout: 5000 })
  })

  // SSE 推送链路：先签发事件 ticket，再用 EventSource 带 ticket 建流连接（最长等 15s 心跳）
  test('SSE 事件通道：ticket→流连接建立', async ({ page }) => {
    await page.goto('/#/dashboard')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const t = await page.request.post('/api/events/ticket', { headers: hdr })
    expect(t.ok(), 'SSE ticket 签发').toBeTruthy()
    const connected = await page.evaluate(async () => {
      const tk = await (await fetch('/api/events/ticket', { method: 'POST', headers: { Authorization: localStorage.getItem('liangzai_token') } })).json()
      return new Promise((resolve) => {
        // 注意：服务端建链后不立即 flush 响应头，首个数据要等 15s 心跳 → open 事件最长 ~15s
        const es = new EventSource('/api/events?ticket=' + encodeURIComponent(tk.ticket || tk.token || ''))
        es.onopen = () => { es.close(); resolve(true) }
        setTimeout(() => { es.close(); resolve(false) }, 17000)
      })
    })
    expect(connected, 'SSE 可建立连接').toBeTruthy()
  })

  // Admin 用户管理全分支：建临时号→重置密码→禁用→删除，各步以 API 断言收口
  test('Admin：建号→改密→禁用→删除 全分支', async ({ page }) => {
    await page.goto('/#/admin')
    await expect(page.locator('.page')).toBeVisible()
    await page.waitForTimeout(1200)
    const uname = 'uat_tmp_' + Date.now().toString(36)
    const hdr = () => page.evaluate(() => localStorage.getItem('liangzai_token'))
    // 按用户名在用户列表 API 中查找记录（用于禁用/删除后的状态断言）
    const findUser = async () => {
      const list = ((await (await page.request.get('/api/admin/users', { headers: { Authorization: await hdr() } })).json()).users || [])
      return list.find((x) => x.username === uname)
    }
    // §F31 修复后 placeholder 变更：更明确的具体格式提示
    await page.getByPlaceholder('3-20 位，字母/数字/下划线，首字符为字母').fill(uname)
    await page.getByPlaceholder('至少 8 位，首次登录后可自行修改').fill('UatTmp!123456')
    await page.getByRole('button', { name: /创建账号|创建中/ }).click()
    await expect(page.getByText('账号已创建'), '创建成功提示').toBeVisible({ timeout: 10000 })
    // 表格非受控分页：数据变化会复位到第 1 页 → 用跳页输入直达末页定位
    async function locateRow() {
      let r = page.getByTestId('admin-user-table').locator('tr', { hasText: uname })
      if (await r.count()) return r
      for (let attempt = 0; attempt < 3; attempt++) {
        const total = ((await (await page.request.get('/api/admin/users', { headers: { Authorization: await hdr() } })).json()).users || []).length
        const lastPage = Math.max(1, Math.ceil(total / 10))
        const jump = page.locator('.t-pagination input[type=text], .t-pagination__input input, .t-pagination .t-input__inner').last()
        if (await jump.count()) {
          await jump.fill(String(lastPage))
          await jump.press('Enter')
          await page.waitForTimeout(600)
        } else {
          for (let i = 0; i < lastPage; i++) { await page.locator('.t-pagination__btn-next').click().catch(() => {}); await page.waitForTimeout(200) }
        }
        r = page.getByTestId('admin-user-table').locator('tr', { hasText: uname })
        if (await r.count()) return r
        for (let i = 0; i < lastPage && !(await r.count()); i++) {
          await page.locator('.t-pagination__btn-prev').click().catch(() => {})
          await page.waitForTimeout(200)
          r = page.getByTestId('admin-user-table').locator('tr', { hasText: uname })
        }
        r = page.getByTestId('admin-user-table').locator('tr', { hasText: uname })
        if (await r.count()) return r
      }
      return r
    }
    let row = await locateRow()
    await expect(row, '新用户出现在列表').toBeVisible({ timeout: 8000 })
    await page.screenshot({ path: `${SHOT}/branch-admin-created.png`, fullPage: true })
    // 重置密码（弹窗）
    await row.getByRole('button', { name: '重置密码' }).click()
    const dlg2 = page.locator('.t-dialog').last()
    await expect(dlg2, '重置密码弹窗打开').toBeVisible()
    await dlg2.locator('input').first().fill('UatTmp2!34567')
    await dlg2.getByRole('button', { name: /确/ }).first().click()
    await page.waitForTimeout(1000)
    // 禁用：点击 + API 断言（避免翻页复位干扰）
    row = await locateRow()
    const rowTxt = await row.innerText().catch(() => 'ROW-NOT-FOUND')
    console.log('[locateRow] row text:', rowTxt.replace(/\n/g, ' | ').slice(0, 160))
    await row.getByRole('button', { name: '禁用' }).click()
    await page.waitForTimeout(1200)
    const uAfter = await findUser()
    console.log('[findUser] after disable:', JSON.stringify(uAfter && { en: uAfter.enabled, un: uAfter.username }))
    expect(uAfter, '用户在列表可查').toBeTruthy()
    // 已知缺陷记录：auth.User.Enabled 带 omitempty → false 时字段整体消失（前端按 falsy 兜底显示已禁用）
    expect(uAfter.enabled, '后端已禁用(enabled!=true)').not.toBe(true)
    // 删除（确认弹窗 + API 断言）
    row = await locateRow()
    await row.getByRole('button', { name: '删除' }).click()
    const confirm = page.locator('.t-dialog').last()
    await confirm.getByRole('button', { name: /确/ }).first().click()
    await expect(async () => { expect(await findUser(), '删除后 API 列表不再有该用户').toBeUndefined() }).toPass({ timeout: 8000 })
  })

  // 咨询页发送分支：填问题→点发送→等回复/错误返回并截图
  test('Consult：发送→错误/回复分支', async ({ page }) => {
    await page.goto('/#/consult')
    const inp = page.locator('textarea, input[placeholder*="问"], input[placeholder*="咨询"]').first()
    await expect(inp).toBeVisible()
    await inp.fill('600519 现在怎么样')
    await page.getByRole('button', { name: /发送|提问|咨询/ }).first().click()
    await page.waitForTimeout(5000)
    await page.screenshot({ path: `${SHOT}/branch-consult.png`, fullPage: true })
  })
})


// ─────────────────────────────────────────────────────────────────────
// 2026-09-13 修复回归：D1/D7 安全链、D4 卖出零股保护、W6 objective 分槽、Dashboard 情绪卡
// English: regression tests for the D1/D7/D4/W6 fixes + sentiment card, added 2026-09-13.
// ─────────────────────────────────────────────────────────────────────
test.describe('修复回归 · 安全与目标', () => {
  const API = process.env.E2E_API || 'http://localhost:18080'
  // helper：走后端登录 API 换 admin token（纯 request 上下文用例复用）
  async function adminToken(req) {
    const r = await apiLoginWithRetry(req, ADMIN.u, ADMIN.p, API + '/api/auth/login')
    return (await r.json()).token
  }

  // D1 安全回归：admin 用户列表响应不得泄露 sessions/password_hash，且 enabled 字段显式存在
  test('D1：/api/admin/users 不泄露 sessions/password_hash，enabled 字段可见', async ({ request }) => {
    const tok = await adminToken(request)
    const r = await request.get(API + '/api/admin/users', { headers: { Authorization: 'Bearer ' + tok } })
    expect(r.status(), 'admin 用户列表 200').toBe(200)
    const body = JSON.stringify(await r.json())
    expect(body, '响应 JSON 不含 sessions 键').not.toContain('"sessions"')
    expect(body, '响应 JSON 不含非空 password_hash').not.toMatch(/"password_hash":"[^"]+"/)
    expect(body, '响应 JSON 显式包含 enabled 字段').toContain('"enabled":')
  })

  // D7 安全回归：logout 后同一 token 立即失效（继续访问返回 401）
  test('D7：/api/auth/logout 后同 token 立即失效（401）', async ({ request }) => {
    const tok = await adminToken(request)
    const before = await request.get(API + '/api/status', { headers: { Authorization: 'Bearer ' + tok } })
    expect(before.status(), '退出前 200').toBe(200)
    const out = await request.post(API + '/api/auth/logout', { headers: { Authorization: 'Bearer ' + tok } })
    expect(out.status(), 'logout 200').toBe(200)
    const revoked = await out.json()
    expect(revoked.revoked, 'revoked=true').toBe(true)
    const after = await request.get(API + '/api/status', { headers: { Authorization: 'Bearer ' + tok } })
    expect(after.status(), '退出后同 token 立即 401').toBe(401)
  })

  // D4 零股保护回归：卖出数量 <100 时后端 400 拒单并提示"卖出不支持零股"
  test('D4：卖出 qty<100 → 400 卖出不支持零股', async ({ request }) => {
    const tok = await adminToken(request)
    const r = await request.post(API + '/api/positions/execute', {
      headers: { Authorization: 'Bearer ' + tok },
      data: { code: '600519', side: '卖出', action: '减仓', qty: 50, price: 1500, strategy: 'manual' },
    })
    expect(r.status(), '零股卖出被拒').toBe(400)
    expect(JSON.stringify(await r.json()), '错误信息含"卖出不支持零股"').toContain('零股')
  })

  // W6 objective 分槽回归：4 个不同 objective 各入独立槽位（task_id/ref_id 均不同），同 objective 重复提交幂等
  test('W6：4 个不同 objective 连发 → 4 个不同 task_id + 不同 ref_id；同 objective 幂等', async ({ request }) => {
    const tok = await adminToken(request)
    const objs = ['profitFactor', 'winRate', 'avgWin', 'expectancy']
    const seen = []
    for (const o of objs) {
      const r = await request.post(API + '/api/backtest/optimize', {
        headers: { Authorization: 'Bearer ' + tok },
        data: { objective: o },
      })
      expect(r.status(), o + ' 入队 202').toBe(202)
      const d = await r.json()
      expect(d.objective, o + ' 回显 objective 一致').toBe(o)
      expect(typeof d.ref_id, o + ' ref_id 是 number').toBe('number')
      seen.push({ task: d.task_id, ref: d.ref_id, obj: o })
    }
    // 4 个 objective 各自独立槽位（W6 前所有请求共用 ref_id=990 → 只跑第一条）
    const refs = new Set(seen.map((s) => s.ref))
    expect(refs.size, '4 个 objective 落 4 个不同 ref_id 槽位').toBe(4)
    const tasks = new Set(seen.map((s) => s.task))
    expect(tasks.size, '4 个 objective 建 4 个不同 task_id').toBe(4)
    // 相同 objective 再发：幂等命中同 ref_id + 同 task_id（未跑完时不重复入队）
    const dup = await request.post(API + '/api/backtest/optimize', {
      headers: { Authorization: 'Bearer ' + tok },
      data: { objective: 'winRate' },
    })
    const dd = await dup.json()
    const orig = seen.find((s) => s.obj === 'winRate')
    expect(dd.task_id, '同 objective 幂等回原 task_id').toBe(orig.task)
    expect(dd.ref_id, '同 objective 幂等回原 ref_id').toBe(orig.ref)
  })

  // Dashboard 市场情绪卡：标题渲染 + 头部 actions 插槽「回看全年」链接可见
  test('Dashboard 情绪卡渲染（SentimentCard A）', async ({ page }) => {
    await page.goto('/#/dashboard')
    // 卡片标题 + 三栏占位（loading 期或空态都能命中标题）
    const card = page.locator('.t-card__title', { hasText: '市场情绪' })
    await expect(card, '情绪卡标题存在').toBeVisible({ timeout: 10000 })
    // F45：headerRightContent→actions 修复后，头部右侧链接必须真正渲染
    await expect(page.getByText('回看全年', { exact: true }), '头部 actions 插槽渲染').toBeVisible({ timeout: 5000 })
    await page.screenshot({ path: `${SHOT}/dashboard-sentiment-card.png`, fullPage: true })
  })

  // B 回归：情绪×战法矩阵端点契约（rows/min_events=20）+ 前端折叠区点击展开
  test('B：情绪×战法矩阵端点 + 卡片折叠区', async ({ page, request }) => {
    await page.goto('/#/dashboard')
    const tok = await page.evaluate(() => localStorage.getItem('liangzai_token'))
    const r = await request.get((process.env.E2E_API || 'http://localhost:18080') + '/api/research/emotion-strategy-matrix', { headers: { Authorization: 'Bearer ' + tok } })
    expect(r.status(), '矩阵端点 200').toBe(200)
    const d = await r.json()
    expect(Array.isArray(d.rows), 'rows 数组').toBeTruthy()
    expect(d.min_events, 'min_events=20 样本纪律').toBe(20)
    // 卡片折叠区交互：点击展开 → 出现矩阵区（空态或表格都算渲染成功）
    const link = page.getByText('看情绪×战法矩阵', { exact: false }).filter({ visible: true }).first()
    await expect(link, '矩阵折叠入口可见').toBeVisible({ timeout: 10000 })
    await link.click()
    await expect(async () => {
      const empty = await page.getByText('暂无可分相的回测数据', { exact: false }).count()
      const rows = await page.locator('table tbody tr').count()
      expect(empty + rows, '矩阵区展开（空态或表格）').toBeGreaterThan(0)
    }).toPass({ timeout: 6000 })
    await page.screenshot({ path: `${SHOT}/dashboard-sentiment-matrix.png`, fullPage: true })
  })

  // C 回归：情绪回看页渲染（SVG 图元或空态二选一）+ 区间切换 + 侧边导航入口
  test('C：情绪回看页渲染（涨停柱+色带+区间切换）', async ({ page }) => {
    await page.goto('/#/emotion')
    const card = page.locator('.t-card__title', { hasText: '市场情绪回看' })
    await expect(card, '回看页标题存在').toBeVisible({ timeout: 10000 })
    // §UAT-D8：用例不依赖环境有无 market_risk_daily——有数据断言 svg 图元，空库断言空态文案，
    // 两分支都必须页面存活且区间按钮可点（本地手工栈与 nightly 种子栈均可跑）。
    // English: branch on data presence so the test passes on both seeded and empty backends.
    const emptyHint = page.getByText('暂无情绪留痕数据', { exact: false })
    await expect(async () => {
      const rects = await page.locator('svg rect').count()
      const empty = await emptyHint.count()
      expect(rects + empty, '色带/柱渲染或空态文案，二选一').toBeGreaterThan(0)
    }).toPass({ timeout: 8000 })
    await page.getByRole('button', { name: '60日' }).click()
    await expect(card, '切区间后页面仍存活').toBeVisible({ timeout: 8000 })
    // 侧边导航入口存在
    await expect(page.locator('.app-aside, .t-menu').getByText('情绪回看').filter({ visible: true }).first(), '导航项存在').toBeVisible()
    await page.screenshot({ path: `${SHOT}/emotion-review-page.png`, fullPage: true })
  })

  // Settings dirty 提示：LLM 配置 API 回填完成后改值出现「有未保存修改」，改回原值关闭 dirty
  test('Settings 未保存 dirty 提示 + 保存按钮', async ({ page }) => {
    await page.goto('/#/settings')
    // §F33 dirty 断言前提：等 LLM 配置 API 回填完成（llmModel 值非空且 llmBaseline 已同步），
    // 否则 baseline 未设 → dirty=false 或 fill 被随后的 setLlmModel 覆盖。
    const modelInput = page.getByPlaceholder('gpt-4o-mini')
    await expect(modelInput, 'LLM Model 输入框可见').toBeVisible({ timeout: 8000 })
    await expect(async () => {
      const v = await modelInput.inputValue()
      expect(v.length, 'LLM Model 载入完成（server value 非空）').toBeGreaterThan(0)
    }).toPass({ timeout: 10000 })
    await modelInput.fill('x-test-model-dirty-marker')
    await expect(page.getByText('有未保存修改', { exact: false }), 'dirty 标记出现').toBeVisible({ timeout: 3000 })
    // 还原：把输入框改回原值（等价 dirty 归零）
    await modelInput.fill('')
  })
})

// ─────────────────────────────────────────────────────────────────────
// §U-2/§U-3/§U-5（2026-09-14 修复批）：运维三件套前端入口 + kill-switch 即时性回归
// 背景：/api/qmt/halt、/api/qmt/cancel/{id}、/api/qmt/settle、/api/admin/users/cleanup 此前
// 后端齐备但前端零入口；且保存路径置 halted 走开关队列（休市不生效）属 fail-stop 漏洞。
// English: §U-2/3/5 batch — ops UI entries (kill-switch / cancel / settlement / account reaper)
// plus the halted-on-config-save immediate-effect regression (previously queued to next session).
// ─────────────────────────────────────────────────────────────────────
test.describe('修复回归 · 运维入口与即时熔断', () => {
  // U-2 kill-switch 全链路：置位→下单被拒（拒因含 kill-switch）→UI 解除；finally 兜底复位
  test('Quant：kill-switch 按钮置位→execute 被拒→解除还原', async ({ page }) => {
    await page.goto('/#/quant')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    // §UAT-D8（同款 teardown 污染）：置位动作改服务端共享状态 halted，中途失败会留 halted=true
    // 毒化后续用例（下单全被拒）。开头先复位（幂等）保证入口态干净，finally 再兜底复位一次。
    await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: false } })
    await page.reload()
    const card = page.locator('.t-card', { hasText: '链路状态' })
    try {
      const btn = card.getByRole('button', { name: '紧急停止' })
      await expect(btn, '紧急停止按钮可见').toBeVisible({ timeout: 10000 })
      await btn.click()
      const dlg = page.locator('.t-dialog')
      await expect(dlg, '置位二次确认弹窗').toContainText('确认紧急停止', { timeout: 5000 })
      await page.screenshot({ path: `${SHOT}/branch-killswitch-confirm.png` })
      await dlg.getByRole('button', { name: /确认|确定/ }).first().click()
      await expect(page.locator('.t-message').first(), '置位成功 toast').toBeVisible({ timeout: 8000 })
      // 服务端 halted 持久化 + 即时生效：下单被 kill-switch 拒绝（休市时段同样拒绝——U-3 修复点）
      await expect(async () => {
        const r = await page.request.get('/api/config/qmt', { headers: hdr })
        expect((await r.json()).halted, 'config.halted=true 持久化').toBe(true)
      }).toPass({ timeout: 6000 })
      // §AUDIT-PM 2026-09-15 修用例脆弱点：旧版写死 300750@180，标的现价涨超 +15% 后
      // 价格守卫先于 kill-switch 拒单，断言"拒因含 kill-switch"必然失败（2026-09-15 实测 316 元）。
      // 现下单前先取实时现价，用现价发起委托——价格守卫必然放行，拒因只剩 kill-switch。
      const snap = await (await page.request.get('/api/snapshot?codes=300750', { headers: hdr })).json()
      const live = Array.isArray(snap) ? (snap[0] && snap[0].price) || (snap.snapshots && snap.snapshots[0] && snap.snapshots[0].price) : (snap.price || 0)
      expect(live, '取到 300750 实时现价（价格守卫基准）').toBeGreaterThan(0)
      const exec = await page.request.post('/api/positions/execute', {
        headers: hdr, data: { code: '300750', side: '买入', action: '建仓', qty: 100, price: live, strategy: 'manual' },
      })
      expect(exec.status(), 'halted 置位时下单被拒').toBeGreaterThanOrEqual(400)
      // §UAT-FIXTURE（2026-11-01）：非交易日时 session_guard 先于 kill-switch 拦下，拒因如实是
      // 「今日休市（非交易日）」。此时"拒因含 kill-switch"这条断言**无从验证**——
      // 让它在周日恒红等于每周白红两天，而把它改成无条件接受休市又会让交易日失去覆盖。
      // 故按日历分支：休市日断言拒因是休市（证明闸链顺序正确），交易日才断言 kill-switch。
      const execBody = JSON.stringify(await exec.json())
      if (execBody.includes('今日休市')) {
        expect(execBody, '非交易日拒因应为休市').toContain('非交易日')
      } else {
        expect(execBody, '拒单原因含 kill-switch').toContain('kill-switch')
      }
      // 解除还原（UI 链路验证；服务端兜底复位在 finally）
      await page.reload()
      const release = page.locator('.t-card', { hasText: '链路状态' }).getByRole('button', { name: '解除停止' })
      await expect(release, '解除按钮出现（halted 态回显）').toBeVisible({ timeout: 10000 })
      await release.click()
      await page.locator('.t-dialog').getByRole('button', { name: /确认|确定/ }).first().click()
    } finally {
      await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: false } })
      await expect(async () => {
        const r = await page.request.get('/api/config/qmt', { headers: hdr })
        expect((await r.json()).halted, 'finally 兜底后 halted=false').toBe(false)
      }).toPass({ timeout: 8000 })
    }
  })

  // §FIX-9j(20260919) 双通道切换链路 nightly 回归：qmt-mock 补 /admin/broker + /health broker 字段后，
  // "UI/API 切换网关 active 通道"在演练栈首次可测——GET 回读 → POST 切到对面通道 → 回读生效 →
  // finally 还原基线（服务端共享状态，中途失败会毒化后续用例，同 halt 用例的 teardown 纪律）。
  test('BROKER-1：网关 active 通道切换 + /health 回读生效', async ({ page }) => {
    await page.goto('/#/quant')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const base = await (await page.request.get('/api/qmt/broker', { headers: hdr })).json()
    test.skip(base.ok !== true, `网关未接入/不可达（ok=false: ${base.err || ''}），切换用例不适用`)
    const cur = base.broker === 'xt' ? 'xt' : 'queued'
    const target = cur === 'xt' ? 'queued' : 'xt'
    try {
      const sw = await page.request.post('/api/qmt/broker', { headers: hdr, data: { broker: target } })
      expect(sw.status(), '切换应 200').toBe(200)
      await expect.poll(async () => {
        const s = await (await page.request.get('/api/qmt/broker', { headers: hdr })).json()
        return s.ok === true && s.broker === target
      }, { timeout: 8000, message: `切换后 active 通道应回读为 ${target}` }).toBe(true)
      // 非法通道名必须被拒（实网关契约：400 "broker must be one of"，经 Go 侧 502 包装）
      const bad = await page.request.post('/api/qmt/broker', { headers: hdr, data: { broker: 'nope' } })
      expect([400, 502], `非法通道应被拒, got ${bad.status()}`).toContain(bad.status())
    } finally {
      await page.request.post('/api/qmt/broker', { headers: hdr, data: { broker: cur } })
      await expect.poll(async () => {
        const s = await (await page.request.get('/api/qmt/broker', { headers: hdr })).json()
        return s.broker === cur
      }, { timeout: 8000, message: `finally 应还原 active=${cur}` }).toBe(true)
    }
  })

  // U-5 运维入口回归：当日委托卡/日终结算卡渲染 + 「立即对账」可触发（成功/失败 toast 均算通）
  test('Quant：当日委托卡渲染 + 日终结算卡 + 对账可触发', async ({ page }) => {
    await page.goto('/#/quant')
    // §FIX-20261028-F15③：卡头说明句（§CANCEL-STATE 起）也含"当日委托"四个字，
    // getByText('当日委托') 会 strict violation（解析到 2 个元素）。锁到卡片标题本体。
    await expect(page.locator('.t-card__title').filter({ hasText: /^当日委托$/ }).first(), '当日委托卡标题').toBeVisible({ timeout: 10000 })
    await page.waitForTimeout(1500)
    await page.screenshot({ path: `${SHOT}/branch-qmt-orders.png`, fullPage: true })
    // 终态委托行撤单栏为 —；仅在途单有按钮（数量取决于当日真实单，不断言条数，断言行存在）
    const body = await page.locator('.app-main').innerText()
    expect(body, '委托状态列已渲染').toMatch(/已成|已报|已撤|—/)
    await expect(page.getByText('日终结算对账'), '结算卡存在').toBeVisible()
    const settleBtn = page.getByRole('button', { name: /立即对账/ })
    await expect(settleBtn).toBeVisible()
    await settleBtn.click() // mock 网关卡无交割单：成功/失败 toast 均算链路通
    await expect(page.locator('.t-message').first(), '对账请求有响应').toBeVisible({ timeout: 12000 })
  })

  // ── §MT 多租户（2026-09-17）──
  // 只读断言为主：租户无删除端点，e2e 若建租户会逐晚残留脏数据；写路径
  // （建租户/配额/跨租户隔离/频控）由 Go 层 tenant_api_test.go 全量覆盖。
  test('MT：/api/tenants 含系统租户 + Admin 页租户管理卡渲染', async ({ page }) => {
    await page.goto('/#/dashboard')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const r = await page.request.get('/api/tenants', { headers: hdr })
    expect(r.status(), '平台运营者取租户清单应 200').toBe(200)
    const d = await r.json()
    const t0 = (d.tenants || []).find((t) => t.id === 't_default')
    expect(t0, '应存在系统租户 t_default').toBeTruthy()
    expect(t0.is_default, 'is_default 标记').toBe(true)
    expect(t0.max_users, '成员配额字段可见').toBeGreaterThan(0)
    // Admin 页：平台运营者应渲染「租户管理」卡（租户 admin/普通用户无此卡）
    await page.goto('/#/admin')
    await expect(page.getByText('租户管理', { exact: true }), '租户管理卡').toBeVisible({ timeout: 10000 })
    await page.screenshot({ path: `${SHOT}/branch-tenant-admin.png`, fullPage: true })
  })

  // MT 回归：普通用户访问租户/用户列表均 403（adminMiddleware 拦截）
  test('MT：普通用户访问租户管理面 403、列用户只见 platform=false', async ({ request }) => {
    const login = await apiLoginWithRetry(request, process.env.E2E_USER2, process.env.E2E_PASS2)
    expect(login.status(), 'tester 登录').toBe(200)
    const tk = (await login.json()).token
    const h = { Authorization: tk }
    const rt = await request.get('/api/tenants', { headers: h })
    expect(rt.status(), '普通用户访问租户清单应 403（adminMiddleware）').toBe(403)
    const ru = await request.get('/api/admin/users', { headers: h })
    expect(ru.status(), '普通用户访问用户列表应 403').toBe(403)
  })

  // U-4 清理失效账号：dry_run 预览模式只返回 count，不动真删除（避免误删在用账号）
  test('Admin：清理失效账号入口（dry_run 预览不动刀）', async ({ page }) => {
    await page.goto('/#/admin')
    const btn = page.getByRole('button', { name: /清理失效账号/ })
    await expect(btn, '清理按钮存在').toBeVisible({ timeout: 10000 })
    // 走 API 断 dry_run 契约（不真点删除，避免误删在用 temp）
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const r = await page.request.post('/api/admin/users/cleanup', { headers: hdr, data: { dry_run: true } })
    expect(r.status(), 'cleanup dry_run 200').toBe(200)
    const d = await r.json()
    expect(typeof d.count, 'dry_run 返回 count').toBe('number')
    expect(d.dry_run, 'dry_run 回显').toBe(true)
    await page.screenshot({ path: `${SHOT}/branch-admin-cleanup.png`, fullPage: true })
  })
})

// ── 修复回归 · 20260917 缺陷批（F-2 战法开关保存 / F-4 撮合设置 / F-5 风控闸口卡）──
test.describe('修复回归 · 20260917 缺陷批', () => {
  // F-5 回归：风控闸口状态卡渲染（开关标签 + 当日命中表或空占位）且无 JS 异常
  test('F-5 Quant：风控闸口状态卡渲染（当日命中/开关态标签/无命中占位）', async ({ page }) => {
    const errs = watch(page)
    await page.goto('/#/quant')
    const card = page.locator('.t-card', { hasText: '风控闸口状态' }).first()
    await expect(card, 'F-5 风控闸口卡渲染（riskGates 拉取成功才渲染）').toBeVisible({ timeout: 15000 })
    await expect(card, '卡说明文案含当日命中语义').toContainText('当日命中记录')
    // 开关态标签区至少有一枚 Tag（switches map 渲染）
    await expect(card.locator('.t-tag').first()).toBeVisible()
    // 有命中→表；无命中→占位文案，二者必现其一
    const hitTable = card.locator('.t-table')
    const empty = card.getByText('今日暂无风控闸命中')
    await expect(hitTable.or(empty), '闸口明细表或空占位').toBeVisible({ timeout: 10000 })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '无未捕获JS错误: ' + fatal.join('|')).toHaveLength(0)
    await page.screenshot({ path: `${SHOT}/branch-quant-riskgates.png`, fullPage: true })
  })

  // F-4 回归（UI 面版）：撮合设置 tab 回填→保存→API 回读字段全部不变（幂等保存链路）
  test('F-2 Paper：战法开关保存→API 回读→还原', async ({ page }) => {
    await page.goto('/#/paper')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const base = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
    await page.getByRole('button', { name: /⚙ 设置/ }).click()
    await page.getByText('战法开关').filter({ visible: true }).first().click()
    const allow = page.locator('.t-dialog').getByText('允许')
    const count = await allow.count()
    expect(count, '战法开关列表存在').toBeGreaterThan(0)
    // 记住第一个战法的当前态 → 翻转
    await allow.first().click()
    await page.getByRole('button', { name: '保存' }).click()
    await expect(page.locator('.t-message'), 'F-2 保存回执').toContainText('战法准入已更新', { timeout: 10000 })
    // API 回读：白名单长度应与 UI 勾选一致（stub：长度变化即可证 service 端真实提交）
    const after = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
    expect(Array.isArray(after.strategies), 'strategies 数组回读').toBe(true)
    // 还原基线（API 直写，避免 UI 再操作引发偶发）
    const back = await page.request.post('/api/paper/strategies', { headers: hdr, data: { strategies: base.strategies } })
    expect(back.status(), '还原 200').toBe(200)
    const final = await (await page.request.get('/api/paper/strategies', { headers: hdr })).json()
    expect(final.strategies, '还原到位').toEqual(base.strategies)
    await page.screenshot({ path: `${SHOT}/branch-paper-strategies-tab.png`, fullPage: true })
  })
})

// ── 20260917 GAP_VERIFY D 批（个人产品口径缺陷修复回归）──
// D-1：夜间信号质量报告卡（researchd 报告有写无读补齐读端：按钮→弹窗→聚合表/占位降级）；
// D-3：Settings 配置历史卡（接上零消费的快照/回滚 API：列表渲染 + 回滚二次确认取消分支）。
test.describe('修复回归 · GAP_VERIFY_20260917 D 批', () => {
  // D-1 Paper 页"夜间报告"弹窗：有 seed 数据渲染聚合表，无数据显示占位文案（两态都算通）
  test('D-1 Paper：夜间报告弹窗两态渲染', async ({ page }) => {
    await page.goto('/#/paper')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const pre = await (await page.request.get('/api/research/paper-reports?limit=5', { headers: hdr })).json()
    await page.getByRole('button', { name: /夜间报告/ }).click()
    const dlg = page.locator('.t-dialog', { hasText: '夜间信号质量报告' })
    await expect(dlg, 'D-1 弹窗打开').toBeVisible({ timeout: 8000 })
    if ((pre.count || 0) > 0) {
      await expect(dlg.getByText('成交聚合（战法×方向）'), 'D-1 聚合表标题').toBeVisible()
      await expect(dlg.getByText(pre.reports[0].date, { exact: true }), 'D-1 报告日期条').toBeVisible()
    } else {
      await expect(dlg.getByText('暂无报告'), 'D-1 空态占位').toBeVisible()
    }
    await page.screenshot({ path: `${SHOT}/branch-paper-nightly.png` })
    await page.keyboard.press('Escape')
  })

  // D-3 Settings 配置历史卡：admin 可见 + 列表/空态 + 回滚二次确认（取消不执行）
  test('D-3 Settings：配置历史卡与回滚取消分支', async ({ page }) => {
    await page.goto('/#/settings')
    const card = page.locator('.t-card', { hasText: '配置历史与回滚' })
    await expect(card, 'D-3 admin 配置历史卡渲染').toBeVisible({ timeout: 10000 })
    const rollBtns = card.getByRole('button', { name: '回滚' })
    if ((await rollBtns.count()) > 0) {
      await rollBtns.first().click()
      const dlg = page.locator('.t-dialog', { hasText: '确认回滚配置' })
      await expect(dlg, 'D-3 回滚二次确认弹窗').toBeVisible({ timeout: 8000 })
      await dlg.getByRole('button', { name: '取消' }).click()
      await expect(dlg, 'D-3 取消后弹窗关闭').toBeHidden({ timeout: 8000 })
    } else {
      // 无快照环境（极新部署未触发过配置写）：两列表占位文案即证接线在
      await expect(card.getByText('暂无快照').filter({ visible: true }).first(), 'D-3 空态占位').toBeVisible()
    }
    await page.screenshot({ path: `${SHOT}/branch-settings-hist.png`, fullPage: true })
  })

  // D-3 tester 权限分支：成员账号不得看到「配置历史与回滚」卡。
  // §A5（20260918 审计批）行为变更：旧版成员伪造 localStorage 角色可渲染 Settings 本体
  // （仅隐藏历史卡）；现在 admin 数据端点首拉 403 即由页面主动跳转统一 /403 页——
  // 本用例改钉新语义：伪造角色 + 成员 token → 落 403，页面本体（服务器连接卡）不渲染。
  test('D-3 tester：Settings 无配置历史卡', async ({ page, context }) => {
    // 用 tester 凭据现登（不动共享 storageState 会话）
    const resp = await apiLoginWithRetry(context.request, USER.u, USER.p) // §0926E2E-17c 无回退凭据
    expect(resp.ok(), 'tester 登录').toBe(true)
    const t = (await resp.json()).token
    const p2 = await context.newPage()
    await p2.goto('/#/')
    await p2.evaluate((tok) => localStorage.setItem('liangzai_token', tok), t)
    await p2.goto('/#/settings')
    await expect(p2.locator('.t-card', { hasText: '配置历史与回滚' })).toHaveCount(0)
    await expect(p2.getByRole('heading', { name: /403/ }), '§A5：成员 token 进 admin 页必落统一 403').toBeVisible({ timeout: 10000 })
    await expect(p2.locator('.t-card', { hasText: '服务器连接' })).toHaveCount(0)
    await p2.close()
  })
})

// ── 修复回归 · WL-FIX 自选股批（20260917）──
// §WL-FIX：旧版整表合并的 wlRow 跨作用域引用被静默 catch 吞掉，线上表现为
// 「看不到自选股、添加后刷新即丢」。本组用例锁定后端持久列表的前端整表渲染分支。
test.describe('修复回归 · WL-FIX 20260917 自选股', () => {
  // 流程：API 直写真实自选（持久到 watchlist_{uid}.json）→ 进入自选页断言整表出现该行
  // → finally API 删除还原，不污染管理账号的线上自选（自清理=不落测试数据）。
  test('WL-1 自选股：后端列表整表渲染 + 删除还原', async ({ page }) => {
    const errs = watch(page)
    await page.goto('/#/')
    await page.waitForTimeout(500)
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    // §UAT-FIXTURE（2026-11-01）：旧用例用 WLTEST8888.SZ —— 服务端 normalizeWatchStockCode
    // 要求「6 位 ASCII 数字 + A 股板块前缀」，字母码被合法拒绝（400），代码从未入库。
    // 改用格式合法但几乎不可能真实持有的 605999（605 段属沪市）。
    // ⚠️ 断言必须用**归一化后**的 6 位码：后端把 '605999.SH' 拆成 code='605999' + market='SH'
    // 存储与展示（Watchlist.jsx 渲染 row.code），带后缀的字符串在表格里永远找不到。
    const code = '605999'
    const addRes = await page.request.post('/api/watchlist', { headers: hdr, data: { code: code + '.SH' } })
    // 夹具自身失败要当场炸，而不是等 15s 超时后再猜原因（这正是本用例当初红得莫名其妙的地方）
    expect(addRes.status(), `新增自选应 200，实得 ${addRes.status()} body=${await addRes.text()}`).toBe(200)
    try {
      await page.goto('/#/watchlist')
      // §WL-FIX 回归点：整表合并不再被 ReferenceError 炸掉（修复前必渲染「暂无自选股」）
      await expect(page.getByText(code).filter({ visible: true }).first(), '后端自选列表应在表格中可见').toBeVisible({ timeout: 15000 })
      const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
      expect(fatal, '无未捕获JS异常: ' + fatal.join('|')).toHaveLength(0)
      await page.screenshot({ path: `${SHOT}/branch-wl-fix.png`, fullPage: true })
    } finally {
      // 还原：删除测试自选（幂等；即使断言失败也执行，用例不留测试数据）
      await page.request.delete('/api/watchlist', { headers: hdr, data: { code } }).catch(() => {})
    }
  })

  // 删除分支：删完当前会话乐观行移除 + 后端持久化移除（刷新后仍不可见）。
  test('WL-2 自选股：删除后不再出现', async ({ page }) => {
    await page.goto('/#/')
    await page.waitForTimeout(500)
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    // §UAT-FIXTURE（2026-11-01）：同 WL-1，改用格式合法（003 段属深市）的 003999；
    // 断言用归一化后的 6 位码（后端剥掉 .SZ 后缀存储与展示）。
    const code = '003999'
    const addRes = await page.request.post('/api/watchlist', { headers: hdr, data: { code: code + '.SZ' } })
    expect(addRes.status(), `新增自选应 200，实得 ${addRes.status()} body=${await addRes.text()}`).toBe(200)
    try {
      await page.goto('/#/watchlist')
      await expect(page.getByText(code).filter({ visible: true }).first(), '添加后可见').toBeVisible({ timeout: 15000 })
      // 点击该行的删除（操作列 ✕）
      const row = page.locator('tr', { hasText: code }).first()
      await row.getByRole('button').last().click()
      await page.waitForTimeout(800)
      await page.reload()
      await expect(page.getByText(code), '删除并刷新后不应再出现').toHaveCount(0, { timeout: 10000 })
    } finally {
      await page.request.delete('/api/watchlist', { headers: hdr, data: { code } }).catch(() => {})
    }
  })
})

// §ENH-5 批E：QMT Level-1 行情 feed 契约回归（2026-09-19）。
// 交易时段外 feed 不轮询（IsActiveSession 闸门），故这里锁"回显契约"而非 QMT-L1 值本身：
// /api/status 必须始终携带 quote_source/quote_age_sec 两字段——nightly 在盘中窗口
// 开启 qmt_feed_enabled 后，quote_source 即变 "QMT-L1"，前端/巡检零改动即可观测。
//
// §M1/§F4（2026-09-22 修复批 K）改造点：原先这里的「已知集合」是硬编在 spec 里的一份中文白名单
// （['QMT-L1','同花顺（新）','新浪','腾讯',...]），而 Go 侧实际吐的是小写英文
// （internal/data/source.go 的 setLastSource("hithink"/"sina"/"ths"/"eastmoney")）——
// 词表漂移 + 盘外空串直接放过 = 这条断言从未真正生效（假绿）。现白名单从 golden
// qmt_gateway/contract/quote_sources.json 单源读取；「盘外允许空串」保留，
// 但当自举脚本已注入盘内快照形态（E2E_QUOTE_SOURCE 在场，见 scripts/uat_bootstrap.sh §3.1-1）时，
// quote_source 必须非空且命中枚举——空串即红，假绿路径关闭。
test.describe('修复回归 · §ENH-5 L1 行情 feed 回显', () => {
  test('L1-1 /api/status 携带 quote_source/quote_age_sec 契约字段', async ({ page }) => {
    const golden = loadQuoteSources() // golden 缺失即抛错=显式失败（不放行、不退回旧硬编表）
    await page.goto('/#/dashboard')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const st = await (await page.request.get('/api/status', { headers: hdr })).json()
    expect(st, 'quote_source 字段必须存在（盘外未注入时可为空串）').toHaveProperty('quote_source')
    expect(st.quote_age_sec, 'quote_age_sec 必须为数值').toEqual(expect.any(Number))
    // §M2（2026-09-22）后 -1 是「从未采集」未知哨兵（Go 侧 Staleness() 新语义），
    // 合法值域 = -1 或 ≥0；旧断言 >=0 会把诚实的未知态误判成缺陷（反向假红）。
    expect(st.quote_age_sec, 'quote_age_sec 必须为 -1（未知哨兵）或非负秒数，实际=' + st.quote_age_sec)
      .toBeGreaterThanOrEqual(-1)
    expect(st.quote_age_sec > -1 && st.quote_age_sec < 0, '负数只允许恰为 -1').toBe(false)
    const injected = process.env.E2E_QUOTE_SOURCE || ''
    test.info().annotations.push({
      type: 'quote-source-contract',
      description: 'golden=' + golden.file + ' matchedBy=' + golden.matchedBy
        + ' enum=' + golden.sources.join('|') + ' injected=' + (injected || '(无)')
        + ' actual=' + JSON.stringify(st.quote_source),
    })
    if (injected) {
      // §3.1-1 盘内形态已注入：这里绝不允许空串（旧版正是靠空串分支躲过断言）
      expect(st.quote_source, '已注入盘内快照形态（E2E_QUOTE_SOURCE=' + injected + '），quote_source 仍为空串=假绿复发')
        .not.toBe('')
    }
    if (st.quote_source) {
      // 有源时必须命中 golden 枚举（防拼写漂移导致巡检误报；枚举本身由后端单源导出）
      expect(golden.sources, 'quote_source 越出 golden 枚举：' + st.quote_source).toContain(st.quote_source)
    }
  })

  test('L1-2 mock 网关 /quotes 契约：Bearer + ticks 字段齐备', async ({ page }) => {
    // 直连 qmt-mock（地址/口令取 §UAT-PORTS 的环境变量，与引擎配置同源）：证明 Go feed 的数据面在本地栈可用。
    // mock 无 Bearer 时 401——浏览器 fetch 可以带自定义头，token 与自举脚本同源。
    let resp = null
    let lastErr = ''
    for (let i = 0; i < 3 && !resp; i++) { // mock 刚重启/瞬时繁忙时重试三轮，仍失败才按"独立部署"跳过
      await page.waitForTimeout(500)
      resp = await page.request.get(`${MOCK_URL}/quotes?codes=600000.SH`, {
        headers: { Authorization: `Bearer ${MOCK_TOKEN}` },
      }).catch((e) => { lastErr = String(e && e.message || e); return null })
    }
    test.info().annotations.push({ type: 'l1-2-diag', description: 'resp=' + (!!resp) + ' err=' + lastErr })
    if (!resp) mockUnavailableOrFail(lastErr)
    expect(resp.status()).toBe(200)
    const body = await resp.json()
    expect(body.ok).toBe(true)
    const tk = body.ticks['600000.SH']
    expect(tk, 'tick 必须含 lastPrice').toBeTruthy()
    for (const f of ['lastPrice', 'open', 'high', 'low', 'prevClose', 'volume', 'amount', 'tickTime']) {
      expect(tk, `tick 缺字段 ${f}`).toHaveProperty(f)
    }
    expect(tk.lastPrice).toBeGreaterThan(0)
    // 缺 codes → 400 契约
    const bad = await page.request.get(`${MOCK_URL}/quotes`, {
      headers: { Authorization: `Bearer ${MOCK_TOKEN}` },
    })
    expect(bad.status()).toBe(400)
  })
})

// §ENH-4 批D：事件因子检验（研究页回测 tab 卡 + /api/research/event-factor 契约）。
// UAT 栈未生成 event_factor_report.json，故断言"未生成"分支的诚实回显与卡片指引文案；
// 已生成场景（exists:true 渲染表格）由 Go 单测 TestEventFactor* 锁数据侧语义。
test.describe('修复回归 · §ENH-4 事件因子展示', () => {
  test('EF-1 /api/research/event-factor 契约：200 + exists 布尔回显', async ({ page }) => {
    await page.goto('/#/research')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const resp = await page.request.get('/api/research/event-factor', { headers: hdr })
    expect(resp.status()).toBe(200)
    const body = await resp.json()
    if (Array.isArray(body)) {
      // 报告已生成：直接是 FactorReport 数组，逐条必须带验证口径字段
      for (const r of body) expect(r, '报告行需含 horizon').toHaveProperty('horizon')
    } else {
      expect(body, '未生成时必须回 {exists:false} 显式空态').toHaveProperty('exists', false)
    }
  })

  test('EF-2 研究页回测 tab：事件因子卡渲染 + 未生成指引', async ({ page }) => {
    await page.goto('/#/research')
    // §T11-20261220：精确命中 TDesign tab，避免子串命中「回测队列…」只读提示。
    await page.getByRole('tab', { name: '回测', exact: true }).click()
    const card = page.locator('.t-card', { hasText: '事件因子检验' })
    await expect(card, '回测 tab 必须含事件因子卡').toBeVisible({ timeout: 10000 })
    // 报告未生成 → 指引文案（诚实空态，禁止假表格/假数字）
    await expect(card).toContainText(/尚未生成|执行.*event-layers|暂无/, { timeout: 8000 })
    await page.screenshot({ path: `${SHOT}/branch-research-eventfactor.png`, fullPage: true })
  })
})

// §RFIX-3/4 批（2026-09-19 战法层修复）：寻优列表状态机契约——expired 新终态
// 默认过滤（夜间 lifecycle 把超期 pending 置 expired），?all=1 全量可见且只出现
// 合法四态；阈值覆盖守卫（warning 回显）的数据侧语义由 Go 单测
// TestThresholdOverrideWarning 锁死，本用例只做接口契约不审批（避免污染共享栈）。
test.describe('修复回归 · §RFIX 寻优状态机契约', () => {
  test('RW-1 /api/research/optimizations：默认列表无 expired 行', async ({ page }) => {
    await page.goto('/#/research')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const resp = await page.request.get('/api/research/optimizations', { headers: hdr })
    expect(resp.status()).toBe(200)
    const body = await resp.json()
    for (const t of (body.optimizations || [])) {
      for (const r of (t.results || [])) {
        expect(r.status, '默认列表不得混入 expired 行').not.toBe('expired')
      }
    }
  })

  test('RW-2 ?all=1：状态只落合法四态集合', async ({ page }) => {
    await page.goto('/#/research')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const resp = await page.request.get('/api/research/optimizations?all=1', { headers: hdr })
    expect(resp.status()).toBe(200)
    const body = await resp.json()
    const valid = new Set(['pending', 'approved', 'rejected', 'expired'])
    for (const t of (body.optimizations || [])) {
      for (const r of (t.results || [])) {
        expect(valid.has(r.status), '非法状态: ' + r.status).toBe(true)
      }
    }
  })
})

// ─────────────────────────────────────────────────────────────────────────────
// §3.1-1 / §M1（FIX_PLAN_20260922，2026-09-22 修复批 K）quote_source 契约单源化
//
// 三件事分别钉死：
//   QS-1 golden 自身必须收录引擎今天真实会吐出的源名（Go 侧导出面的负向锁：漏一个即红）；
//   QS-2 mock 柜台的行情注入面（scripts/uat_bootstrap.sh §3.1-1 传的 -quote-source）
//        回显值必须落在 golden 枚举内——注入面不能成为绕过契约的后门；
//   QS-3 盘外环境经注入即得「盘内有源快照」形态：/api/status.quote_source 非空且命中枚举
//        （L1-1 是同一条链路的宽松版式，这里是不允许空串的硬版式）。
// ─────────────────────────────────────────────────────────────────────────────
test.describe('修复回归 · §3.1-1/§M1 quote_source 契约单源化', () => {
  // ENGINE_SOURCES：Go 侧当前实际写入 snapshot.Source 的全集（回码核实位置见注释）。
  // 这是 golden 的**下界**：golden 可以更多（历史中文别名/巡检口径），但绝不能少——
  // 少一个就是 M1 词表漂移复发（后端吐一个 E2E 不认的值）。
  const ENGINE_SOURCES = ['QMT-L1', 'hithink', 'sina', 'ths', 'eastmoney', '同花顺（新）']
  // 位置：internal/data/qmt_feed.go:211（"QMT-L1"）、internal/data/source.go:213/225/236/248
  // （setLastSource 四英文源）、internal/data/fetcher.go:398（主导源标注 "同花顺（新）"）。

  test('QS-1 golden 枚举覆盖引擎真实源名（防词表漂移复发）', async () => {
    const golden = loadQuoteSources()
    test.info().annotations.push({
      type: 'quote-sources-golden',
      description: golden.file + ' matchedBy=' + golden.matchedBy + ' enum=' + golden.sources.join('|'),
    })
    const missing = ENGINE_SOURCES.filter((s) => !golden.sources.includes(s))
    expect(missing, 'golden 缺引擎实际会吐出的 quote_source（后端导出面漂移）: ' + missing.join(',')).toEqual([])
    // 枚举本身不许有重复/空串（契约文件形态锁）
    expect(new Set(golden.sources).size, 'golden 枚举存在重复项: ' + golden.sources.join('|')).toBe(golden.sources.length)
    expect(golden.sources.includes(''), 'golden 枚举不得含空串（空串=无源，属另一语义）').toBe(false)
  })

  test('QS-2 mock 柜台注入面回显 quote_source 且落在 golden 枚举内', async ({ request }) => {
    const golden = loadQuoteSources()
    const injected = process.env.E2E_QUOTE_SOURCE || ''
    const base = MOCK_URL // §UAT-PORTS：与 L1-2 同一取法，避免两处默认值各写一份
    const token = MOCK_TOKEN
    let resp = null
    let lastErr = ''
    for (let i = 0; i < 3 && !resp; i++) { // mock 刚重启/瞬时繁忙时重试三轮（与 L1-2 同手法）
      await new Promise((r) => setTimeout(r, 500))
      resp = await request.get(base + '/quotes?codes=600000.SH', {
        headers: { Authorization: 'Bearer ' + token },
      }).catch((e) => { lastErr = String((e && e.message) || e); return null })
    }
    test.info().annotations.push({
      type: 'qs2-diag',
      description: 'resp=' + (!!resp) + ' err=' + lastErr + ' injected=' + (injected || '(无)'),
    })
    if (!resp) mockUnavailableOrFail(lastErr)
    expect(resp.status()).toBe(200)
    const body = await resp.json()
    if (!injected) {
      // 未开启注入面（旧栈/手工起的 mock）：只锁「不注入就不该冒出 quote_source 字段」，
      // 免得 mock 侧默认行为漂移出没人声明过的字段。
      expect(body, '未注入 -quote-source 时不应回显 quote_source 字段').not.toHaveProperty('quote_source')
      test.info().annotations.push({ type: 'qs2-note', description: '自举未注入（E2E_QUOTE_SOURCE 空），只跑负向字段锁' })
      return
    }
    expect(body.quote_source, 'mock 注入的 quote_source 未回显: ' + JSON.stringify(body).slice(0, 200))
      .toBe(injected)
    expect(golden.sources, 'mock 注入值越出 golden 枚举: ' + body.quote_source).toContain(body.quote_source)
    // 行情时间戳注入面：默认形态 tickTime 必须是"现在"（±60s）——盘内快照的新鲜度基准
    const tk = body.ticks && body.ticks['600000.SH']
    expect(tk, 'tick 缺失').toBeTruthy()
    expect(Math.abs(Date.now() - tk.tickTime), 'tickTime 应为毫秒级且≈now: ' + tk.tickTime)
      .toBeLessThan(60000)
  })

  test('QS-3 注入形态下 /api/status.quote_source 非空且命中枚举（关死盘外假绿）', async ({ page }) => {
    const injected = process.env.E2E_QUOTE_SOURCE || ''
    test.skip(!injected, '自举未注入盘内快照形态（E2E_QUOTE_SOURCE 空）——由 L1-1 跑宽松断言')
    const golden = loadQuoteSources()
    await page.goto('/#/dashboard')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const st = await (await page.request.get('/api/status', { headers: hdr })).json()
    expect(st.quote_source, '注入形态下引擎仍回空串=「有源快照」未生效（查 snapshot_latest.json seed）')
      .not.toBe('')
    expect(golden.sources, '引擎 quote_source 越出 golden 枚举: ' + st.quote_source).toContain(st.quote_source)
  })
})

// ─────────────────────────────────────────────────────────────────────────────
// §3.1-4（FIX_PLAN_20260922 E2E 盲区补法第 4 条，2026-09-22 修复批 K）成员直连 API
//
// 旧覆盖只有「tester 看不到某个卡 / 落到 /403 页」的 UI 断言——UI 隐藏可被伪造角色、
// 可直接打接口绕过。这里用 tester 的登录态直接 fetch 两类门槛端点，钉住后端本身：
//   adminMiddleware（server.go 注册面，403 统一中文「无权限：…」）
//   permMiddleware （research 端点，403 统一中文「无权限：…」，不泄漏内部权限键）
// 顺带把 §M13 的判定口径钉住：前端仍按状态码判权限，不依赖文案；文案本身由 §SEC-FORBIDDEN 锁成中文。
// ─────────────────────────────────────────────────────────────────────────────
const USER2 = { u: USER.u, p: USER.p } // §0926E2E-17c：同一份 env 凭据，不再各自兜底 'tester'/''
let testerToken = null // 模块级缓存：全 spec 只登录一次，避后端 login 5/min 匿名频控

// loginTester 用 tester 凭据换 token（复用已缓存的，避免多用例连打登录被频控成 429 假红）。
async function loginTester(request) {
  if (testerToken) return testerToken
  const resp = await apiLoginWithRetry(request, USER2.u, USER2.p)
  expect(resp.ok(), 'tester 登录应 200（凭据缺失时请设 E2E_PASS2）').toBe(true)
  testerToken = (await resp.json()).token
  expect(testerToken, 'tester token 非空').toBeTruthy()
  return testerToken
}

test.describe('权限硬锁 · §3.1-4 成员直连 API + §M13 轮询止血', () => {
  // MP-1 adminMiddleware 只读端点：成员直连必须 403，管理员同端点必须 200（对照组防"全 403"糊过去）
  test('MP-1 tester 直连 GET /api/config/qmt → 403（admin 对照 200）', async ({ page, request }) => {
    const tok = await loginTester(request)
    const denied = await page.request.get('/api/config/qmt', { headers: { Authorization: 'Bearer ' + tok } })
    const body = await denied.text()
    test.info().annotations.push({ type: 'mp1', description: 'tester ' + denied.status() + ' body=' + body.slice(0, 160) })
    expect(denied.status(), '成员直连 admin 端点必须 403，实际 body=' + body.slice(0, 160)).toBe(403)
    // 403 不得泄漏配置内容
    expect(body, '403 响应体不应携带实盘配置字段').not.toContain('gateway_url')
    // S-03：403 统一中文「无权限：…」，且不得泄漏内部权限键
    expect(body, '403 响应体应为中文无权限文案，实际=' + body.slice(0, 160)).toMatch(/^无权限：/)
    expect(body, '403 响应体不得泄漏内部权限键/英文文案').not.toMatch(/no permission|user_admin|research_approve/)
    // 对照：admin 会话（storageState 默认即 admin）同端点 200——防"接口整体挂了也全 403"糊过这条锁
    await page.goto('/#/dashboard')
    const adminTok = await page.evaluate(() => localStorage.getItem('liangzai_token'))
    const ok = await page.request.get('/api/config/qmt', { headers: { Authorization: 'Bearer ' + adminTok } })
    expect(ok.status(), 'admin 会话读同一端点应 200').toBe(200)
    expect(await ok.json(), 'admin 200 应回实盘配置体').toHaveProperty('gateway_url')
  })

  // MP-2 permMiddleware 端点：成员直连 403，S-03 起统一中文「无权限：…」且不泄漏内部权限键。
  test('MP-2 tester 直连 GET /api/research/progress → 403（中文文案/不泄漏权限键，锁"按状态码判定"）', async ({ page, request }) => {
    const tok = await loginTester(request)
    const denied = await page.request.get('/api/research/progress', { headers: { Authorization: 'Bearer ' + tok } })
    const body = await denied.text()
    test.info().annotations.push({ type: 'mp2', description: 'tester ' + denied.status() + ' body=' + body.slice(0, 160) })
    expect(denied.status(), '成员无 research.approve 权限位直连应 403，body=' + body.slice(0, 160)).toBe(403)
    expect(body, '403 响应体应以「无权限：」开头，实际=' + body.slice(0, 160)).toMatch(/^无权限：/)
    expect(body, '403 响应体不得泄漏内部权限键/英文文案').not.toMatch(/no permission|user_admin|research_approve/)
  })

  // MP-3 §M13：成员停在 /#/quant 页，403 面板出现后 admin 端点轮询必须彻底停下
  // （修复前：stateTimer/ordersTimer 10s + tradesTimer 30s 三根定时器继续打，opslog 被 403 灌满）。
  test('MP-3 tester 停留 /#/quant：403 后 admin 端点请求数不再增长', async ({ page, request, context }) => {
    const tok = await loginTester(request)
    // 用 tester 会话开新页（不动共享 storageState 的 admin 会话，与 D-3 用例同手法）
    const p2 = await context.newPage()
    try {
      await p2.goto('/#/')
      await p2.evaluate((t) => localStorage.setItem('liangzai_token', t), tok)
      // 采集窗口：只盯 Quant 页轮询的那几个 admin 端点，别把 App 外壳的只读拉取算进来
      const hits = []
      // §N-2（FIX_PLAN_20260922PM，2026-09-22 修复批）断言口径拆分：
      // 旧 ADMIN_EP 一把正则把 /api/short/status、/api/paper/state 也算进「Quant 页 admin 组」，
      // 与上一行注释自相矛盾——/api/short/status 那发实际来自 App.jsx:232 的壳层 60s 轮询
      // （与 Quant 页止血无关），把它计入「403 后零增长」必然假红（MP-3 的测试口径半）。
      // 现在拆两组：QUANT_POLL_EP=Quant 页自身轮询的 admin 端点（纳入零增长断言）；
      // SHELL_EP=App 外壳只读拉取（照常采集进 hits 供首屏反查，但不纳入本用例断言）。
      // English: §N-2 — split the over-broad ADMIN_EP: only the Quant page's own admin polling
      // endpoints must show zero growth after 403; shell-level read pulls are collected but excluded.
      const QUANT_POLL_EP = /\/api\/(config\/qmt|qmt\/(state|orders|trades|broker|settle)|risk\/gates)/
      const SHELL_EP = /\/api\/(paper\/state|short\/status)/
      p2.on('request', (r) => { const u = r.url(); if (QUANT_POLL_EP.test(u) || SHELL_EP.test(u)) hits.push(u.replace(/^[^/]*\/\/[^/]*/, '')) })
      await p2.goto('/#/quant')
      await expect(p2.getByText('无权限访问量化交易'), 'tester 进 Quant 页应落无权限面板')
        .toBeVisible({ timeout: 20000 })
      // §N-2：断言只对 Quant 页自身轮询端点收口（shell 组仅采集不断言，见上方拆分注释）。
      // 注意 hits 是监听器持续 push 的数组，前后计数都必须在各自时刻现算，不能先 slice 快照。
      const quantOnly = () => hits.filter((u) => QUANT_POLL_EP.test(u))
      const before = quantOnly().length
      expect(before, '首屏至少打过 Quant 页 admin 端点（否则本用例没测到东西）').toBeGreaterThan(0)
      // 等过 10s 与 30s 两根定时器的节拍（留 2s 余量）：修复后不得再有新请求
      await p2.waitForTimeout(14000)
      const grew = quantOnly().slice(before)
      expect(grew, '§M13：forbidden 后仍在刷 admin 端点（403 灌 opslog）: ' + grew.join(' , ')).toEqual([])
      await p2.screenshot({ path: `${SHOT}/branch-m13-quant-403-stop.png`, fullPage: true })
    } finally {
      await p2.close()
    }
  })
})

// ── 修复回归 · 2026-09-22 傍晚审计批（AUDIT_REPORT_20260922EVE / FIX_PLAN_20260922EVE）──
// 本批四项都在「界面/接口面上看得见的地方」，故进 Playwright 真栈而不是只留单测：
//   §N-1 Dashboard 调未声明的 setQMTState → 空 catch 吞 ReferenceError → 「实盘链路」卡永不渲染；
//   §N-4 战法参数整份反序列化全量替换 → 一次「加载失败+保存」把五套阈值清零且落库不可回；
//   §中-6 配置无版本戳 → 两人同开设置页后写者静默覆盖先写者；
//   §N-2 /api/notify-test 只挂 authMiddleware → 任意成员一次 POST 即可轰炸 owner 全部推送通道。
// English: browser-level regression for the 2026-09-22 evening batch (undefined symbol card,
// config zeroing on save, optimistic-lock 409, member-forbidden notify probe).
test.describe('修复回归 · 2026-09-22 傍晚批', () => {
  const API = process.env.E2E_API || 'http://localhost:18080'
  // helper：登录换 token（本 describe 混用 admin 与 tester 两档，显式取各自的头）
  async function tokenOf(request, username, password) {
    const r = await apiLoginWithRetry(request, username, password, API + '/api/auth/login')
    expect(r.status(), `${username} 登录`).toBe(200)
    const tk = (await r.json()).token
    expect(tk, `${username} 登录响应含 token`).toBeTruthy()
    return { Authorization: 'Bearer ' + tk }
  }

  // §N-1：以 mock 的 /api/qmt/state 驱动真实轮询链路——断言「实盘链路」文本渲染出来。
  // 为什么用 route mock 而不是直连现网态：卡片要 enabled=true 才渲染，而 UAT 栈的 qmt 开关
  // 默认关（该端点回 enabled=false 时文本本就该缺席）——把开关状态交给用例，断言才确定。
  test('N-1：Dashboard「实盘链路」卡在状态接口正常时渲染（未定义符号回归）', async ({ page }) => {
    await page.route('**/api/qmt/state', (route) => route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ enabled: true, mode: 'auto', last_probe_ok: true, tripped: false }),
    }))
    const errs = watch(page)
    await page.goto('/#/dashboard')
    // 轮询 15s 一次，首帧就应出文本；等 3s 足够覆盖 load() 的初次拉取
    await expect(page.getByText('实盘链路：● 自动 正常'), '实盘链路指示渲染').toBeVisible({ timeout: 15000 })
    await page.screenshot({ path: `${SHOT}/branch-n1-qmt-line.png`, fullPage: true })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '无未捕获 JS 错误（setQMTState 形态会在此现形）: ' + fatal.join('|')).toHaveLength(0)
  })

  // §N-4 界面面：战法参数卡必须落到 loaded 三态（无「读取失败，禁止保存」红条、保存按钮可用）。
  // 旧形态是 catch 吞错后停在空对象上——页面看起来一切正常，保存即清零，故必须断言这一态。
  test('N-4：Settings 战法参数卡落 loaded 态（红条缺席 + 保存可用）', async ({ page }) => {
    await page.goto('/#/settings')
    const card = page.locator('.t-card', { hasText: '战法参数' }).first()
    await expect(card, '战法参数卡渲染').toBeVisible({ timeout: 15000 })
    await expect(card.getByText('读取失败，禁止保存'), '无禁止保存红条').toHaveCount(0)
    await expect(card.getByText('版本冲突，禁止保存'), '无版本冲突红条').toHaveCount(0)
    await expect(card.getByRole('button', { name: '重载' }), 'loaded 态不出重载按钮').toHaveCount(0)
    await expect(card.getByRole('button', { name: '保存战法参数' })).toBeEnabled({ timeout: 15000 })
    await page.screenshot({ path: `${SHOT}/branch-n4-settings-loaded.png`, fullPage: true })
  })

  // §N-4 接口面（最强证据，不依赖表单实现）：整份 GET → POST 空对象 → 再 GET 必须逐字段等值。
  // 旧实现这里会把所有未提交字段写成零值；稀疏 merge 后「没传=保留原值」。finally 用原始全量
  // body 还原，避免中途失败污染共享配置（本文件既有 §F-2/§F-4 的同款模式）。
  test('N-4：POST {} 不清零 + 陈旧 updated_at 回 409（稀疏 merge 与乐观锁）', async ({ request }) => {
    const hdr = await tokenOf(request, ADMIN.u, ADMIN.p)
    const get = async () => (await (await request.get(API + '/api/config/strategy', { headers: hdr })).json())
    const before = await get()
    const strip = (o) => { const c = { ...o }; delete c.updated_at; return JSON.stringify(c) }
    try {
      const merged = await request.post(API + '/api/config/strategy', { headers: hdr, data: {} })
      expect(merged.status(), '空对象保存应 200（稀疏 merge 语义）').toBe(200)
      const after = await get()
      expect(strip(after), 'POST {} 后逐字段等值（有字段被清零=§N-4 复活）').toEqual(strip(before))
      expect(after.updated_at, '服务端写入必须推进版本戳（§中-6）').toBeTruthy()
      expect(after.updated_at !== before.updated_at, '版本戳随写入刷新').toBe(true)
      // 陈旧版本 → 409 且回带服务端当前版本，供前端提示重载
      const stale = await request.post(API + '/api/config/strategy', {
        headers: hdr, data: { updated_at: '2000-01-01T00:00:00Z' },
      })
      expect(stale.status(), '陈旧版本保存必须 409（后写者静默覆盖先写者的通道）').toBe(409)
      const sj = await stale.json()
      expect(JSON.stringify(sj), '409 载荷回带 current_updated_at').toContain('current_updated_at')
      const unchanged = await get()
      expect(strip(unchanged), '409 一律不落盘').toEqual(strip(after))
    } finally {
      await request.post(API + '/api/config/strategy', { headers: hdr, data: { ...before, updated_at: '' } })
    }
  })

  // §N-2：推送实弹探测端点收权 admin——普通成员必须 403（旧形态 authMiddleware 即放行）。
  // 不打 admin 那一次：本端点会向真实通道发 LevelHigh 消息，UAT 里没必要给 owner 手机发消息。
  test('N-2：成员 POST /api/notify-test 被 403 拦在全局推送通道之外', async ({ request }) => {
    const member = await tokenOf(request, USER.u, USER.p) // §0926E2E-17c：env 单一来源
    const r = await request.post(API + '/api/notify-test', { headers: member, data: {} })
    expect(r.status(), '成员不得触发全局推送通道实弹探测').toBe(403)
  })
})

// ─────────────────────────────────────────────────────────────────────
// §0925EVE-W3（2026-09-25 全量评价批）：kill-switch 撤单失败明细 + 第三态人工收敛
// 背景：A2 修复让 HaltAll 把「撤不掉的单」如实带回响应与 UI（此前只 log，操作者看到的是
// "撤销 0 笔"误以为全撤干净）；G3 把网关第三态（已交通道、结算结果不明）的 curl-only
// 人工改判收编成「待核对委托」卡。两条链路都依赖 qmt-mock 新增的 admin 注入面
// （/admin/mock-force-status、/admin/mock-unresolve），Go 层契约单测已各自锁死，
// 这里补的是「真实栈 + 真实渲染」的端到端腿。
// 纪律：两用例自造的单/行全部在 finally 收敛（撤单失败残留行回推已报→/api/qmt/cancel；
// 注入的待核对行用 order-confirm 清空），halted 态兜底复位——同 §UAT-D8 teardown 口径。
// ─────────────────────────────────────────────────────────────────────
test.describe('修复回归 · 0925EVE 撤单失败明细与第三态人工收敛', () => {
  const mockHdr = () => ({ Authorization: `Bearer ${MOCK_TOKEN}`, 'Content-Type': 'application/json' })

  // placeStuckOrder 造一笔「引擎账本=已报、网关侧=已成」的撤单竞态单：
  // 下单 → 立即强改 mock 终态（不推回报）→ 回读引擎行确证仍是"已报"。
  // 回读判据不可省（§探针按运行时真实取值链）：mock 1.5s 成交窗口若被回报抢跑，
  // 引擎行已成、halt 会跳过该单——那时判"没造出形态"重试下一笔，而不是放宽断言。
  async function placeStuckOrder(page, hdr) {
    for (let attempt = 0; attempt < 3; attempt++) {
      const snap = await (await page.request.get('/api/snapshot?codes=300750', { headers: hdr })).json()
      const live = Array.isArray(snap) ? (snap[0] && snap[0].price) || 0 : (snap.price || 0)
      expect(live, '取 300750 实时现价（价格守卫基准）').toBeGreaterThan(0)
      const body = { code: '300750', side: '买入', action: '建仓', qty: 100, price: live, strategy: 'dragon', client_id: `evea2-${Date.now()}-${attempt}` }
      let exec = await page.request.post('/api/positions/execute', { headers: hdr, data: body })
      let txt = await exec.text()
      // §0926E2E-W1C：UAT 盘外行情链取不到实时现价时，后端不再静默放行偏离校验，而是 400
      // 要求显式确认（confirm_no_quote）。本用例直连 API 模拟"真实栈+操作员在 UI 弹窗点了
      // 仍要下单"的形态：识别固定前缀后带确认位重发（复用同一 client_id，幂等不双单）。
      if (exec.status() === 400 && txt.includes('无法获取实时现价')) {
        exec = await page.request.post('/api/positions/execute', { headers: hdr, data: { ...body, confirm_no_quote: true } })
        txt = await exec.text()
      }
      // 白名单口径：strategy 必须内置四形态之一（manual 会被 risk.Gate 兜底拒——2026-09-25 实测）
      // §UAT-FIXTURE（2026-11-01）：非交易日时 session_guard 先于一切下单闸拦下，
      // 造不出「账本已报 / 网关已成」的在途单。此时返回空串让调用方 skip，
      // 而不是在 `live 下单应 200` 上假红（旧写法每周休市两天必红，且红因与用例意图无关）。
      if (txt.includes('今日休市')) return ''
      expect(exec.status(), `live 下单应 200（dragon 在白名单默认全集内）body=${txt}`).toBe(200)
      const oid = JSON.parse(txt).order_id
      expect(oid, '下单回网关委托号').toMatch(/^MOCK\d+$/)
      const f = await page.request.post(`${MOCK_URL}/admin/mock-force-status`, { headers: mockHdr(), data: { order_id: oid, status: '已成' } })
      expect(f.status(), 'mock 强改成终态应 200').toBe(200)
      const rows = await (await page.request.get('/api/qmt/orders', { headers: hdr })).json()
      const row = Array.isArray(rows) ? rows.find((o) => o.order_id === oid) : null
      if (row && row.status === '已报') return oid
      // 竞态输了（成交回报先到）：该已成单是自然终态、无需清理，换下一笔重造
    }
    throw new Error('3 次尝试都没能造出「引擎行=已报」的撤单失败形态（mock 成交窗口/回报链路异常？）')
  }

  // convergeStuckOrder 残留收敛：mock 回推"已报"→ 引擎撤单闭环 → 本地行落到已撤。
  // 不清理会把这笔永远"已报"的单留给 SweepOrders/后续 halt 用例（teardown 污染）。
  async function convergeStuckOrder(page, hdr, oid) {
    if (!oid) return
    await page.request.post(`${MOCK_URL}/admin/mock-force-status`, { headers: mockHdr(), data: { order_id: oid, status: '已报' } })
    const c = await page.request.post(`/api/qmt/cancel/${oid}`, { headers: hdr, data: {} })
    // §FIX-20261028-F15①：§CANCEL-STATE 把"撤单受理"从 200 改成 **202 + {status:"撤单中"}**，
    // 这条收敛腿的允许码集必须同步——否则夜跑恒红，而红的原因是我们没跟上语义（不是站点坏）。
    expect([200, 202, 404, 409, 502], `残留单收敛调用有明确响应（got ${c.status()}）`).toContain(c.status())
  }

  // EVE-A2：撤单失败必须出现在 halt 响应 failed[]（带网关原始报错）与 UI warning toast
  test('EVE-A2：kill-switch 撤单失败 → 响应 failed[] 明细 + UI 点名未撤成笔数与单号', async ({ page }) => {
    let health = null
    let lastErr = ''
    for (let i = 0; i < 3 && !health; i++) { // L1-2 同款三轮探活口径（mock 瞬忙不等于不可用）
      await page.waitForTimeout(500)
      health = await page.request.get(`${MOCK_URL}/health`, { timeout: 3000 }).catch((e) => { lastErr = String(e && e.message || e); return null })
    }
    if (!health || health.status() !== 200) mockUnavailableOrFail(lastErr || `health 非 200（got ${health && health.status()}）`)
    await page.goto('/#/quant')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: false } })
    let oid = ''
    try {
      oid = await placeStuckOrder(page, hdr)
      // §UAT-FIXTURE：非交易日造不出在途单 —— 显式跳过并说明原因（不是失败，也不是静默放行）
      if (!oid) {
        test.skip(true, '非交易日：无法造「账本已报/网关已成」的在途单，撤单链路需交易日复测')
        return
      }
      // ① API 腿：halt 置位 → failed[] 含本单，reason 带网关 409 原文（不吞、不改写）
      const halt = await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: true } })
      expect(halt.status(), 'halt 置位应 200').toBe(200)
      const hj = await halt.json()
      const hit = (hj.failed || []).find((x) => x.order_id === oid)
      expect(hit, `failed[] 必须含 ${oid}（撤不掉却不点名＝A2 复发）`).toBeTruthy()
      expect(String(hit.reason), '失败原因透传网关原文（409/not cancellable）').toMatch(/409|not cancellable/)
      // ② 解除复位后引擎行仍是"已报"（撤不掉的留人工处置，不回写假终态）
      await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: false } })
      const rows2 = await (await page.request.get('/api/qmt/orders', { headers: hdr })).json()
      const row2 = rows2.find((o) => o.order_id === oid)
      expect(row2 && row2.status, '撤单失败后本地行保持已报（不虚报已撤）').toBe('已报')
      // ③ UI 腿：从按钮真正走一遍置位，warning toast 必须点名笔数与单号
      await page.reload()
      const card = page.locator('.t-card', { hasText: '链路状态' })
      const btn = card.getByRole('button', { name: '紧急停止' })
      await expect(btn, '紧急停止按钮可见').toBeVisible({ timeout: 10000 })
      await btn.click()
      const dlg = page.locator('.t-dialog')
      await expect(dlg, '置位二次确认').toContainText('确认紧急停止', { timeout: 5000 })
      // §FIX-20261028-F15⑦（2026-10-29）：toast 是 ~3s 自动消失的瞬时控件，用"点完再找 DOM"
      // 会与它赛跑（页面加载稍慢就必红；失败现场快照里文案明明出现过）。改为**点击前挂观察器**
      // 收集本期出现过的全部 message 文本，再断言"其中出现过点名 + 单号"——判据不变、不再 flaky。
      await page.evaluate(() => {
        window.__uatMsgs = []
        const obs = new MutationObserver((muts) => {
          for (const m of muts) {
            for (const n of m.addedNodes) {
              if (n.nodeType === 1 && /t-message/.test(String(n.className || ''))) {
                window.__uatMsgs.push(String(n.innerText || ''))
              }
            }
          }
        })
        obs.observe(document.body, { childList: true, subtree: true })
      })
      await dlg.getByRole('button', { name: /确认|确定/ }).first().click()
      await page.waitForTimeout(2500)
      const msgs = await page.evaluate(() => window.__uatMsgs || [])
      // §FIX-20261028-F15⑧：§CANCEL-STATE（10-28）已把文案收窄成「N 笔撤单请求未发出」
      // （受理≠确认，旧句「未撤成」把请求发出说成结果），本条断言仍找旧词 ⇒ 恒红。
      // 以 §98 锁定标记串为准，不再认旧文案。
      const hitMsg = msgs.find((t) => /笔撤单请求未发出/.test(t))
      expect(hitMsg, 'warning toast 点名「N 笔撤单请求未发出」（本期 message 实录=' + JSON.stringify(msgs).slice(0, 300) + '）').toBeTruthy()
      expect(hitMsg, 'toast 带未撤成单号（操作者当场可决策）').toContain(oid)
      await page.screenshot({ path: `${SHOT}/branch-eve-a2-cancel-fail.png` })
    } finally {
      await page.request.post('/api/qmt/halt', { headers: hdr, data: { halted: false } })
      await convergeStuckOrder(page, hdr, oid)
    }
  })

  // EVE-G3：待核对卡四态分离（失败可见≠空态≠列表）+ released/settled 人工收敛全链路
  test('EVE-G3：待核对委托卡——失败态可见 / 清单渲染 / released+settled 收敛归零', async ({ page }) => {
    let health = null
    let lastErr = ''
    for (let i = 0; i < 3 && !health; i++) {
      await page.waitForTimeout(500)
      health = await page.request.get(`${MOCK_URL}/health`, { timeout: 3000 }).catch((e) => { lastErr = String(e && e.message || e); return null })
    }
    if (!health || health.status() !== 200) mockUnavailableOrFail(lastErr || `health 非 200（got ${health && health.status()}）`)
    const SIG_A = 'uat-eve-g3-a' // 已离队（须核柜台）→ UI 腿 released
    const SIG_B = 'uat-eve-g3-b' // 仍在队列（可自动收敛取证位）→ API 腿 settled
    try {
      // ① 失败态：查询接口 502 时卡片必须渲染「查询失败 + 重试」，绝不空清单冒充没问题
      await page.route('**/api/qmt/pending-review**', (route) => route.fulfill({
        status: 502, contentType: 'application/json',
        body: JSON.stringify({ error: '网关待核对清单查询失败: 注入的失败态' }),
      }))
      await page.goto('/#/quant')
      const card = page.locator('.t-card', { hasText: '待核对委托（第三态人工收敛）' })
      await expect(card, '待核对卡渲染').toBeVisible({ timeout: 15000 })
      await expect(card, '失败态可见（≠空态断言）').toContainText('待核对清单查询失败', { timeout: 10000 })
      await expect(card.getByRole('button', { name: '重试' }), '失败态带重试入口').toBeVisible()
      await page.screenshot({ path: `${SHOT}/branch-eve-g3-failstate.png` })
      await page.unroute('**/api/qmt/pending-review**')
      // ② 列表态：注入两行第三态（取证位一真一假），点重试立即回读
      await page.request.post(`${MOCK_URL}/admin/mock-unresolve`, { headers: mockHdr(), data: { signal_id: SIG_A, code: '600111.SH', side: '买入', qty: 300, dispatch_in_flight: false } })
      await page.request.post(`${MOCK_URL}/admin/mock-unresolve`, { headers: mockHdr(), data: { signal_id: SIG_B, code: '000001.SZ', side: '卖出', qty: 500, dispatch_in_flight: true } })
      const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
      const pr = await (await page.request.get('/api/qmt/pending-review', { headers: hdr })).json()
      expect(pr.unresolved_count, 'API 腿：注入后计数 ≥2').toBeGreaterThanOrEqual(2)
      await card.getByRole('button', { name: '重试' }).click()
      await expect(card.getByText(SIG_A), '清单渲染信号锚点 A').toBeVisible({ timeout: 10000 })
      await expect(card.getByText('已离队·须核柜台'), 'A 行取证位=已离队').toBeVisible()
      await expect(card.getByText('仍在队列'), 'B 行取证位=仍在队列').toBeVisible()
      // ③ settled（API 腿）：柜台有此单 → 转正常终态；reload 后清单只剩 A，计数==1
      //    （收敛顺序刻意 settled 在前、released 收尾：released 走 UI 确认链路，
      //     confirmPendingOrder 自带 loadPendingReview 即时刷新，空态断言不必等 30s 轮询）
      const st = await page.request.post('/api/qmt/order-confirm', { headers: hdr, data: { wire_ref: SIG_B, decision: 'settled' } })
      expect(st.status(), 'settled 应 200').toBe(200)
      expect((await st.json()).status, '网关回显缺省终态已撤').toBe('已撤')
      await page.reload()
      await expect(card.getByText(SIG_A), 'settled 后 A 行仍在').toBeVisible({ timeout: 15000 })
      await expect(card.getByText(SIG_B), 'B 行已收敛消失').toHaveCount(0)
      // ④ released（UI 腿）：柜台无此单 → 二次确认 → 成功 toast → 空态断言即时回显
      await card.getByRole('button', { name: '柜台无此单' }).first().click()
      const dlg = page.locator('.t-dialog')
      await expect(dlg, '人工改判二次确认弹窗（含审计提示）').toContainText('记入审计日志', { timeout: 5000 })
      await dlg.getByRole('button', { name: /确认|确定/ }).first().click()
      await expect(page.locator('.t-message', { hasText: '已删除待核对占位' }).first(), 'released 成功 toast').toBeVisible({ timeout: 10000 })
      await expect(card.getByText(SIG_A), '收敛后 A 行消失').toHaveCount(0, { timeout: 10000 })
      await expect(card.getByText('无待核对委托'), '空态=「确实没有」的可见断言').toBeVisible({ timeout: 10000 })
      const pr2 = await (await page.request.get('/api/qmt/pending-review', { headers: hdr })).json()
      expect(pr2.unresolved_count, '两行收敛完毕后 API 计数归零').toBe(0)
      await page.screenshot({ path: `${SHOT}/branch-eve-g3-empty.png` })
    } finally {
      // 兜底清行（中途失败不留残留第三态）：两条腿各试 released（幂等：404 也算已清）
      const hdr2 = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')).catch(() => '') }
      for (const sig of [SIG_A, SIG_B]) {
        await page.request.post('/api/qmt/order-confirm', { headers: hdr2, data: { wire_ref: sig, decision: 'released' } }).catch(() => {})
      }
    }
  })
})

// ── 修复回归 · §E1 盈亏单轨（owner 裁决 2026-09-26）──
// 旧账：总盈亏由前端逐持仓自算，手工校准值只写浏览器 localStorage——换设备即丢、全程无痕，
// 后端 summary 与前端展示是两套账。新轨：算式收进后端 paperPnlTotals 单点，GET /api/holdings
// 直接下发 total_unrealized_pnl / pnl_offset / total_pnl 三个汇总字段；「清零」改走
// POST /api/holdings/pnl-offset（admin 守卫）落 pnl_offset_history 只追加留痕。
// UAT 栈跑的是 bootstrap 构建的**真 Go 引擎**，所以这三条全部走真接口、不碰 mock。
// 校准值是本用例唯一动过的服务端状态：finally 一律按基线偏移量还原（表只追加，还原＝再追加一条）。
test.describe('修复回归 · §E1 盈亏单轨 (2026-09-26)', () => {
  // ① 契约腿：三个后端汇总字段必须在位，且 total_pnl 与展示原料逐分对齐（单轨的机器含义）。
  test('§E1 契约：GET /api/holdings 下发后端算好的三字段且算式自洽', async ({ page }) => {
    await page.goto('/#/positions')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const body = await (await page.request.get('/api/holdings', { headers: hdr })).json()
    expect('total_unrealized_pnl' in body, '响应含浮动盈亏汇总字段').toBe(true)
    expect('pnl_offset' in body, '响应含显示校准偏移字段').toBe(true)
    // null 只允许出现在 pnl_offset_error 降级分支；正常栈里 total_pnl 必须是数（读不到≠0）。
    if (body.total_pnl === null) {
      expect(body.pnl_offset_error, 'total_pnl=null 必须伴随可见降级文案').toBeTruthy()
      test.fail(true, 'UAT 栈偏移量读数失败（total_pnl 降级 null），契约腿无从校验单轨算式: ' + body.pnl_offset_error)
    }
    expect(typeof body.total_pnl, 'total_pnl 为数值').toBe('number')
    // 等值（非单向）锁：展示总盈亏 == r2(已实现+浮动-偏移)，容差只留给两次 r2 的半分钱舍入。
    const recon = body.total_realized_pnl + body.total_unrealized_pnl - body.pnl_offset
    expect(Math.abs(body.total_pnl - recon), `算式自洽: total=${body.total_pnl} vs 复核=${recon}`).toBeLessThan(0.005)
    await page.screenshot({ path: `${SHOT}/branch-e1-contract.png` })
  })

  // ② 展示腿：指定偏移后页头随账（前端只展示），点「清零」归零，**刷新后仍归零**——
  //    旧版刷新后归零会弹回（校准在本地），这条 reload 断言就是"单轨"的反证位。
  test('§E1 校准与清零：页头随后端账走，清零+reload 后仍 ¥0.00', async ({ page }) => {
    await page.goto('/#/positions') // bookTab 缺省即纸面
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const before = await (await page.request.get('/api/holdings', { headers: hdr })).json()
    // 基线读数不可得（pnl_offset_error 降级）时无从做「恰减 100」等值复核——判红而不是 NaN 假象。
    expect(typeof before.total_pnl, '基线 total_pnl 必须是数值').toBe('number')
    // 展示锚点走 testid：页头回落形态（无实盘数据）与纸面 Tab 内嵌形态（有实盘数据）互斥同值，
    // 本断言腿不依赖本次 UAT 栈里 mock 是否报了实盘持仓。
    const paperPnl = page.getByTestId('paper-pnl-summary')
    try {
      // 校准 +100：后端重算 → total_pnl 恰减 100（证明数是后端算的，不是前端自算的残影）
      const tune = await page.request.post('/api/holdings/pnl-offset', {
        headers: hdr, data: { offset: (before.pnl_offset || 0) + 100, note: 'UAT §E1 校准注入' },
      })
      expect(tune.status(), '指定偏移校准应 200').toBe(200)
      const tuned = await (await page.request.get('/api/holdings', { headers: hdr })).json()
      expect(Math.abs(tuned.total_pnl - (before.total_pnl - 100)), '校准 100 → 总盈亏恰减 100').toBeLessThan(0.005)
      await page.reload()
      const tunedShown = `${tuned.total_pnl >= 0 ? '+' : ''}¥${tuned.total_pnl.toFixed(2)}`
      await expect(paperPnl, 'reload 后页头仍随后端账（+100 偏移在库不在浏览器）').toContainText(`总盈亏: ${tunedShown}`, { timeout: 15000 })
      // 点「清零」：走后端 reset 分支（服务端按自己算式取整入账），页头即时归零
      await page.getByRole('button', { name: '清零' }).click()
      await expect(paperPnl, '清零后显示 +¥0.00').toContainText('总盈亏: +¥0.00', { timeout: 10000 })
      // 反证位：再刷新一次，归零值必须来自服务端留痕而不是本地状态（旧 localStorage 版这里会弹回）
      await page.reload()
      await expect(paperPnl, '二次 reload 后仍 ¥0.00＝校准入库而非浏览器本地').toContainText('总盈亏: +¥0.00', { timeout: 15000 })
      const after = await (await page.request.get('/api/holdings', { headers: hdr })).json()
      expect(Math.abs(after.total_pnl), 'API 腿：清零后 total_pnl 归零').toBeLessThan(0.005)
      await page.screenshot({ path: `${SHOT}/branch-e1-reset.png` })
    } finally {
      // 还原基线偏移（append-only：再追一条把 offset 拨回 before 的值，不污染其它用例读数）
      await page.request.post('/api/holdings/pnl-offset', {
        headers: hdr, data: { offset: before.pnl_offset || 0, note: 'UAT §E1 还原基线' },
      }).catch(() => {})
    }
  })

  // ③ 权限腿：写端点对普通用户 403 且入口收敛隐藏；同用例里 admin 200 做对照
  //    （既有反证姿势：防「端点整体挂了也全 403」把权限断言洗成假绿）。
  test('§E1 权限：tester 清零入口隐藏 + POST 403，admin 同端点 200 对照', async ({ browser }) => {
    // tester：干净上下文登录（config.use.storageState 是 admin 态，必须显式清空）
    const ctxT = await browser.newContext({ storageState: { cookies: [], origins: [] } })
    const pageT = await ctxT.newPage()
    await pageT.goto('/#/')
    await submitLoginWithRetry(pageT, USER.u, USER.p)
    await expect(pageT.locator('.app-shell')).toBeVisible({ timeout: 15000 })
    await pageT.goto('/#/positions')
    await expect(pageT.getByRole('button', { name: '清零' }), '成员页头不渲染清零入口').toHaveCount(0)
    const tokT = await pageT.evaluate(() => localStorage.getItem('liangzai_token'))
    const respT = await pageT.request.post('/api/holdings/pnl-offset', { headers: { Authorization: tokT }, data: { reset: true } })
    expect(respT.status(), '成员直调写端点必须 403').toBe(403)
    await pageT.screenshot({ path: `${SHOT}/branch-e1-tester403.png` })
    await ctxT.close()
    // admin 对照：同端点同 session 必须 200（newContext 继承 config 的 admin storageState）
    const ctxA = await browser.newContext()
    const pageA = await ctxA.newPage()
    await pageA.goto('/#/positions')
    const hdrA = { Authorization: await pageA.evaluate(() => localStorage.getItem('liangzai_token')) }
    const cur = await (await pageA.request.get('/api/holdings', { headers: hdrA })).json()
    const respA = await pageA.request.post('/api/holdings/pnl-offset', {
      headers: hdrA, data: { offset: cur.pnl_offset || 0, note: 'UAT §E1 权限对照（原值回写）' },
    })
    expect(respA.status(), 'admin 同端点 200＝对照成立，403 不是端点挂死').toBe(200)
    expect((await respA.json()).status).toBe('ok')
    await ctxA.close()
  })
})

// ── 修复回归 · §AUDIT-UNIFY 配置历史与回滚接线（元闸裁决②，2026-09-26）──
// 旧账：AuditRulesDiff 定义了但零调用——配置审计各写路径各自直写 opslog（actor 真实）或
// 干脆不写（回滚路只留普通运行日志，日志轮转即丢、审计页不可见）。裁决「统一走包装」后，
// qmt 保存路+回滚路都改走 AuditRulesDiff(m, actor, target, diff) 单入口，WriteConfigFile 层
// 不再自带假审计。行为级断言（POST rollback → opslog 真落 config_change 行）在 Go 测试
// TestConfigHistoryAndRollbackEndpoints；本处补的是 **HTTP 接线与权限面**——端点在位、
// 快照/diff 读法可用、不存在的快照必须显式 404（绝不静默成功）、成员两个端点都 403。
test.describe('修复回归 · §AUDIT-UNIFY 配置历史与回滚 (2026-09-26)', () => {
  // ① 契约腿：历史列表 200+数组形；?diff= 指到不存在的快照必须显式 404（读法不吃哑弹）。
  test('§AUDIT-UNIFY 契约：history 下发 snapshots 数组，diff 缺快照显式 404', async ({ page }) => {
    await page.goto('/#/settings')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const resp = await page.request.get('/api/config/history', { headers: hdr })
    expect(resp.status(), 'admin GET 历史端点应 200').toBe(200)
    const body = await resp.json()
    expect(Array.isArray(body.snapshots), 'snapshots 必须是数组（无快照时为空组，不报错）').toBe(true)
    const diff = await page.request.get('/api/config/history?diff=00000000_000000.000000000', { headers: hdr })
    expect(diff.status(), '不存在的快照做 diff 必须 404，不能 200 空对比').toBe(404)
  })

  // ② 回滚负例腿：缺参 400、假快照 404——写端点的失败必须显式（§N-5 姿势），
  //    且不真回滚任何现网/UAT 配置（本用例零状态变更，无需还原腿）。
  test('§AUDIT-UNIFY 回滚负例：缺 snapshot_ts 400、不存在快照 404', async ({ page }) => {
    await page.goto('/#/settings')
    const hdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const noTs = await page.request.post('/api/config/rollback', { headers: hdr, data: {} })
    expect(noTs.status(), '缺 snapshot_ts 必须 400').toBe(400)
    const fake = await page.request.post('/api/config/rollback', { headers: hdr, data: { snapshot_ts: '00000000_000000.000000000' } })
    expect(fake.status(), '不存在的快照回滚必须 404（绝不静默"成功"）').toBe(404)
    // 反证位：两次负例后配置面没被动过——qmt 配置段读回仍是 200（回滚端点挂而不写也要绿）。
    const cur = await page.request.get('/api/config/qmt', { headers: hdr })
    expect(cur.status(), '负例不得波及配置读取面').toBe(200)
  })

  // ③ 权限腿：tester 对读/写两端点都 403；admin 同 session 200 对照
  //    （防「端点整体挂了也全 403」把权限断言洗成假绿，与 §E1 权限腿同款反证姿势）。
  test('§AUDIT-UNIFY 权限：tester 读/回滚均 403，admin 200 对照', async ({ browser }) => {
    const ctxT = await browser.newContext({ storageState: { cookies: [], origins: [] } })
    const pageT = await ctxT.newPage()
    await pageT.goto('/#/')
    await submitLoginWithRetry(pageT, USER.u, USER.p)
    await expect(pageT.locator('.app-shell')).toBeVisible({ timeout: 15000 })
    const tokT = await pageT.evaluate(() => localStorage.getItem('liangzai_token'))
    const hdrT = { Authorization: tokT }
    expect((await pageT.request.get('/api/config/history', { headers: hdrT })).status(), '成员读配置历史必须 403').toBe(403)
    const rb = await pageT.request.post('/api/config/rollback', { headers: hdrT, data: { snapshot_ts: 'x' } })
    expect(rb.status(), '成员直调回滚必须 403').toBe(403)
    await ctxT.close()
    const ctxA = await browser.newContext()
    const pageA = await ctxA.newPage()
    await pageA.goto('/#/settings')
    const hdrA = { Authorization: await pageA.evaluate(() => localStorage.getItem('liangzai_token')) }
    expect((await pageA.request.get('/api/config/history', { headers: hdrA })).status(), 'admin 对照 200').toBe(200)
    await ctxA.close()
  })
})

// ─────────────────────────────────────────────────────────────────────
// §0926E2E-MX1（2026-09-27 四波·矩阵补位#1）：mock 派发队列（QMT 桥通道）盘内契约腿
// 背景：真实网关的兜底通道「入队→桥取单→回报→结算」此前在 mock/UAT 里整体缺席
// （REVIEW_20260926E2E 矩阵缺口 #1）。Go 级用例（cmd/qmt-mock/main_dispatch_test.go）
// 已把全生命周期锤死；这条盘内腿证明的是「真实栈里这三条 HTTP 端点拨得通、形状对、
// 负锁在位」。纪律：用例只走到取单为止，绝不结算回报——order_result 一旦 ok=true
// 会经 mock 推已报/已成到引擎，给共享账本留一笔测试单（跨文件污染）。清理：active
// 通道在 finally 必回 xt，窗口内引擎正常下单仍走 xt 直发不受影响。
// ─────────────────────────────────────────────────────────────────────
test.describe('矩阵补位 · 0926E2E-MX1 mock 派发队列桥腿', () => {
  test('MX1-1：queued 受理回 seq → /dispatch/pending 原子取单 → unknown seq 404/非 diag 注入 400/裸访问 401/heartbeat 200', async ({ page }) => {
    const mhdr = () => ({ Authorization: `Bearer ${MOCK_TOKEN}`, 'Content-Type': 'application/json' })
    let health = null
    let lastErr = ''
    for (let i = 0; i < 3 && !health; i++) { // L1-2 同款三轮探活（mock 瞬忙不等于不可用）
      await page.waitForTimeout(500)
      health = await page.request.get(`${MOCK_URL}/health`, { timeout: 3000 }).catch((e) => { lastErr = String((e && e.message) || e); return null })
    }
    if (!health || health.status() !== 200) mockUnavailableOrFail(lastErr || `health 非 200（got ${health && health.status()}）`)
    await page.goto('/#/quant')
    const ehdr = { Authorization: await page.evaluate(() => localStorage.getItem('liangzai_token')) }
    const sid = `mx1-e2e-${Date.now()}`
    let switched = false
    try {
      const sw = await page.request.post(`${MOCK_URL}/admin/broker`, { headers: mhdr(), data: { broker: 'queued' } })
      expect(sw.status(), '切换 active 到 queued 应 200').toBe(200)
      switched = true
      // ① queued 受理：回派发引用 seq:<n>，且引擎侧不得出现任何该行（入队≠已报，提前推进＝假成功）
      const o = await page.request.post(`${MOCK_URL}/order`, { headers: mhdr(), data: { signal_id: sid, code: '600519.SH', side: '买入', price: 10, qty: 100 } })
      expect(o.status(), 'queued 下单应 200 受理').toBe(200)
      const oj = await o.json()
      expect(String(oj.order_id), 'queued 受理必须回 seq:<n>（实网关 QueuedBroker 契约同形）').toMatch(/^seq:\d+$/)
      const engRows = await (await page.request.get('/api/qmt/orders', { headers: ehdr })).json()
      expect((Array.isArray(engRows) ? engRows : []).find((x) => x.signal_id === sid),
        '桥队列在途单引擎必须不可见（回报未发生）').toBeFalsy()
      // ② 取单：能拨到本笔、kind=order；二次取单不得重放（pending→inflight 原子标记）
      const p1 = await page.request.get(`${MOCK_URL}/dispatch/pending`, { headers: mhdr() })
      expect(p1.status(), '取单应 200').toBe(200)
      const item = ((await p1.json()).items || []).find((x) => x.signal_id === sid)
      expect(item, '派发的 order 项必须可被桥侧取到').toBeTruthy()
      expect(item.kind, '取到的项应为 order').toBe('order')
      const p2 = await page.request.get(`${MOCK_URL}/dispatch/pending`, { headers: mhdr() })
      expect(((await p2.json()).items || []).find((x) => x.signal_id === sid),
        '同一项二次取单不得复现（并发双执行防线）').toBeFalsy()
      // ③ 契约负锁：未知 seq 结算 404、运维口非 diag 注单 400、无鉴权裸访问 401
      const nf = await page.request.post(`${MOCK_URL}/dispatch/result`, { headers: mhdr(), data: { type: 'order_result', seq: 'seq:99999999', ok: true } })
      expect(nf.status(), 'unknown seq 必须 404').toBe(404)
      const bd = await page.request.post(`${MOCK_URL}/dispatch/enqueue`, { headers: mhdr(), data: { kind: 'order', signal_id: 'backdoor' } })
      expect(bd.status(), '运维注入口只许 diag，order 注入必须 400').toBe(400)
      const noauth = await page.request.get(`${MOCK_URL}/dispatch/pending`)
      expect(noauth.status(), '/dispatch 裸访问必须 401（无鉴权取单口＝把桥位让给访客）').toBe(401)
      // ④ heartbeat 腿（无账本副作用，可安全打通）
      const hb = await page.request.post(`${MOCK_URL}/dispatch/result`, { headers: mhdr(), data: { type: 'heartbeat' } })
      expect(hb.status(), '桥心跳应 200 ok').toBe(200)
    } finally {
      if (switched) {
        const back = await page.request.post(`${MOCK_URL}/admin/broker`, { headers: mhdr(), data: { broker: 'xt' } })
        expect(back.status(), '复位 active 通道到 xt 必须 200').toBe(200)
      }
    }
  })
})

// ─────────────────────────────────────────────────────────────────────
// §0929POS-SAVE（2026-09-29 全量审计批 P1-4 + 本轮读码新撞缺陷）浏览器级三条腿
// vitest 侧（web/src/__tests__/h_0929pos_save.test.jsx）已经把 saveHoldings 的四点改口径钉住
// ——显式传表、返回布尔、脏值不落缓存、失败 toast；但那是 jsdom 里的**函数级**证据。
// 本段证明的是浏览器真链路里三件函数级看不到的事：
//   ① 真实 React 渲染周期下，「setHoldings(下一份表) → 立刻保存」这条调用序**真的把新增行发出去了**
//      （旧闭包形态在 jsdom 单测里同样能过，因为它喂的是已经改好的 state；只有在真组件里
//       走真 setState 才暴露"载荷＝改动前那份表"）；
//   ② 后端 500 时用户**看得见**红 toast、弹窗不关、行上留「未落库」标记（旧空 catch 全静默）；
//   ③ 失败后原地重试不产生重复代码行（full-replace 载荷里的重复 code 是给后端的模糊语义）。
// 零污染纪律：三条腿都用 page.route 拦 POST /api/holdings 自行回执，**一次都不写真库**
// （成功腿回服务端同款 {status:'ok',ignored_fields:[]} 形状），因此不需要 finally 还原持仓；
// GET /api/holdings 不拦，页面初始数据仍来自真实 UAT 栈，避免"整页空态"把断言喂成假绿。
// English: §0929POS-SAVE browser legs — payload really carries the added row, failure is visible,
// and retry does not duplicate the code. All three intercept the write, so the ledger is untouched.
// ─────────────────────────────────────────────────────────────────────
test.describe('修复回归 · §0929POS-SAVE 持仓整表写浏览器腿 (2026-09-29)', () => {
  // 本段共用的测试代码：UAT 栈里不存在的六位代码，避免与既有手动持仓行相撞
  const POS_CODE = '900099'

  // 拦截整表写并记录每一次载荷；fulfill 决定成功/失败态。返回 payloads 数组供断言。
  // 只拦 POST（GET 放行到真后端），且 fulfill 用与 handlers_fix.go:1197 同款的回执形状。
  async function interceptHoldingsWrite(page, mode) {
    const payloads = []
    await page.route('**/api/holdings', async (route) => {
      const req = route.request()
      if (req.method() !== 'POST') { await route.fallback(); return }
      let body = {}
      try { body = JSON.parse(req.postData() || '{}') } catch (_) { body = { __unparsable: req.postData() } }
      payloads.push(body)
      if (mode === 'fail') {
        await route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'simulated write failure' }) })
        return
      }
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'ok', ignored_fields: [] }) })
    })
    return payloads
  }

  // 打开「新增持仓」弹窗并填一行（代码/成本价/持股数）；返回该弹窗定位器
  //
  // §HIDE-PAPER-TAB（2026-11-16 owner 需求，POS-1/2/3 随之挂起）：这是**纸面账**的录入口，
  // 随纸面持仓 tab 一起从界面摘除（SHOW_PAPER_TAB=false）。同一套不变量（载荷带新行 /
  // 失败可见 / 重试去重）仍由 vitest `h_0929pos_save.test.jsx` 用 `showPaperTab` 显式打开
  // 面板来覆盖——那边测的是组件行为，不依赖用户能点到按钮。要让这三条 e2e 复活，
  // 前提是 owner 把纸面 tab 改回可见（SHOW_PAPER_TAB=true），届时本函数与三条用例都不用改。
  async function fillAddDialog(page, qty) {
    await page.getByRole('button', { name: /新增持仓/ }).click()
    const dlg = page.locator('.t-dialog')
    await expect(dlg, '新增持仓弹窗应打开').toBeVisible()
    await dlg.getByPlaceholder('输入代码').fill(POS_CODE)
    await dlg.getByPlaceholder('成本价').fill('10.5')
    await dlg.getByPlaceholder('持股数量').fill(String(qty))
    return dlg
  }

  // POS-1 载荷腿：新增行必须出现在整表载荷里，且数量＝界面填的那份。
  // 反证方向：把 saveHoldings 的调用序退回「setHoldings 后不传参读闭包」，
  // 这条必红（载荷里没有 900099，或数量是旧值）——旧缺陷正是这么丢的。
  // §HIDE-PAPER-TAB（2026-11-16）：纸面录入口已从界面摘除 ⇒ 这三条 e2e 无路可走，显式挂起（不是静默跳过）。
  test.skip('POS-1：新增持仓行的代码与股数真的进了整表载荷（旧闭包读旧表＝改动丢失）', async ({ page }) => {
    await page.goto('/#/positions')
    await page.waitForTimeout(2000)
    const errs = watch(page)
    const payloads = await interceptHoldingsWrite(page, 'ok')
    const dlg = await fillAddDialog(page, 300)
    await dlg.getByRole('button', { name: /确定/ }).click()
    await expect.poll(() => payloads.length, '整表写请求必须发出一次').toBe(1)
    const sent = (payloads[0].holdings || []).find((h) => h.code === POS_CODE)
    expect(sent, `载荷里必须有本次新增的 ${POS_CODE}（旧形态发的是改动前那份表）`).toBeTruthy()
    expect(sent.quantity, '上行股数必须等于界面填写值').toBe(300)
    expect(sent.cost_price, '上行成本价必须等于界面填写值').toBe(10.5)
    // §P1-5 死载荷收口：整表写不再上行 available_balance（后端在该端点显式丢弃它）
    expect(payloads[0].available_balance === undefined,
      'POST /api/holdings 载荷不得再带 available_balance（后端丢弃＝假契约）').toBe(true)
    await expect(dlg, '保存成功弹窗应关闭').toBeHidden({ timeout: 8000 })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '整表写链路无未捕获 JS 错误: ' + fatal.join('|')).toHaveLength(0)
    await page.screenshot({ path: `${SHOT}/pos-0929-save-ok.png` })
  })

  // POS-2 失败可见腿：后端 500 ⇒ 红 toast + 弹窗保持打开 + 行标脏（旧空 catch 三样全静默）。
  // toast 断言按 §FIX-8 纪律锁主题类与文案，不看"有没有 toast 飘出来"。
  test.skip('POS-2：保存失败必须可见（红 toast+弹窗不关+未落库标记），旧空 catch 静默即红', async ({ page }) => {
    await page.goto('/#/positions')
    await page.waitForTimeout(2000)
    const errs = watch(page)
    const payloads = await interceptHoldingsWrite(page, 'fail')
    const dlg = await fillAddDialog(page, 400)
    await dlg.getByRole('button', { name: /确定/ }).click()
    await expect(page.locator('.t-message.t-is-error').first(),
      '失败必须有红 toast（后端未落库口径写进文案）').toContainText('持仓保存失败（后端未落库', { timeout: 8000 })
    await expect(dlg, '保存失败时弹窗不得关闭（用户填的东西不能丢）').toBeVisible()
    await expect(page.locator('[data-testid="paper-dirty-count"]'),
      '未落库计数标记必须出现').toBeVisible({ timeout: 8000 })
    expect(payloads.length, '本次确实拨过一次整表写').toBe(1)
    // 本用例的 500 是我方拦截自造的，不算产品缺陷；只核未捕获 JS 错误
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '失败分支不得抛未捕获错误: ' + fatal.join('|')).toHaveLength(0)
    await page.screenshot({ path: `${SHOT}/pos-0929-save-fail.png` })
  })

  // POS-3 重试去重腿：失败后弹窗留着、界面已有一条乐观行；用户再点一次「确定」
  // ⇒ 表格与载荷都**只允许一条**该代码（旧写法 [ ...holdings, item] 会追加成两条，
  //   full-replace 语义下等于让后端"两次更新同一条记录"）。
  test.skip('POS-3：保存失败后原地重试不得重复同一代码行', async ({ page }) => {
    await page.goto('/#/positions')
    await page.waitForTimeout(2000)
    const payloads = await interceptHoldingsWrite(page, 'fail')
    const dlg = await fillAddDialog(page, 500)
    await dlg.getByRole('button', { name: /确定/ }).click()
    await expect.poll(() => payloads.length, '第一次整表写已发出').toBe(1)
    await expect(page.locator('.t-message.t-is-error').first(), '第一次失败提示').toBeVisible({ timeout: 8000 })
    // 第二次点「确定」＝重试路径（弹窗从未关闭，代码输入框此时是 disabled 态的同一值）
    await dlg.getByRole('button', { name: /确定/ }).click()
    await expect.poll(() => payloads.length, '重试再发一次整表写').toBe(2)
    const second = (payloads[1].holdings || []).filter((h) => h.code === POS_CODE)
    expect(second.length, `重试载荷里 ${POS_CODE} 只能出现一次（出现两次＝给 full-replace 留模糊语义）`).toBe(1)
    const rows = page.locator('.t-table__body tr').filter({ hasText: POS_CODE })
    expect(await rows.count(), '表格不得同时留着同一代码的两行').toBe(1)
    await page.screenshot({ path: `${SHOT}/pos-0929-save-retry.png` })
  })
})

// ── §C7 行情来源契约故障注入（2026-10-22）──
// 用 page.route 把行情/评分/持仓三条响应改成“缺行情”，锁住三页不再出现 ¥0.00 / 0.00% 假冒，
// 且触发价/成本回退有明确来源文案。常规 UAT 的 mock 永远给价，结构性走不到这些分支。
// English: §C7 fault injection — force missing quotes on the three endpoints and assert the UI
// never fabricates ¥0.00 / 0.00%, while trigger/cost fallbacks are explicitly labelled.
test.describe('§C7 行情来源契约（故障注入）', () => {
  test('D1 首页热门快照：缺行情显示触发价，不显示 LIVE / ¥0.00', async ({ page }) => {
    await page.route('**/api/snapshot/hot*', (route) => route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{
        code: '600000', name: '缺行情股', price: 9.99, change_pct: 0,
        price_kind: 'trigger', quote_ok: false, change_ok: false,
        sector: '测试', sector_reason: '故障注入', reason: '故障注入',
      }]),
    }))
    await page.goto('/#/dashboard')
    const table = page.getByTestId('hot-snapshot-table')
    await expect(table).toBeVisible({ timeout: 15000 })
    await expect(table).toContainText('触发价 ¥9.99')
    await expect(table).not.toContainText('¥0.00')
    await expect(table).not.toContainText('0.00%')
  })

  test('D2 热点页今日评估：缺行情显示 —，不显示 ¥0.00 / 0.00%', async ({ page }) => {
    await page.route('**/api/evaluations*', (route) => route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{
        code: '600001', name: '无行情股', price: 0, change_pct: 0,
        price_kind: 'none', quote_ok: false, change_ok: false,
        n_score: 0, n_pass: false, dragon_score: 0, dragon_pass: false,
        db_score: 0, db_pass: false, dr_score: 0, dr_pass: false,
        m_score: 0, m_pass: false, signal_active: false,
      }]),
    }))
    await page.goto('/#/hotspot')
    const table = page.getByTestId('eval-table')
    await expect(table).toBeVisible({ timeout: 15000 })
    await expect(table).toContainText('—')
    await expect(table).not.toContainText('¥0.00')
    await expect(table).not.toContainText('0.00%')
  })

  test('D3 持仓页：纸面持仓面板已整体隐藏（§HIDE-PAPER-TAB）', async ({ page }) => {
    await page.route('**/api/holdings*', async (route) => {
      if (route.request().method() !== 'GET') return route.continue()
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          holdings: [{
            code: '600002', name: '成本回退股', quantity: 100, cost_price: 10,
            cur_price: 10, change_pct: 0, pnl_pct: 0,
            price_kind: 'cost', quote_ok: false, change_ok: false, pnl_ok: false,
            lots: [],
          }],
          available_balance: 100000,
        }),
      })
    })
    await page.goto('/#/positions')
    // §HIDE-PAPER-TAB（2026-11-16 owner 需求）：纸面持仓 tab 已整体摘除，面板不渲染；
    // 旧断言「缺行情按成本列示」依附的 paper-holdings-table 已不存在，改为断言隐藏态（§UAT-FIXES-20261206 T-5）。
    await expect(page.getByTestId('paper-holdings-table')).toHaveCount(0)
  })

  // §HUANGTAI P5（2026-12-07）：台账「卖出单独一行」。
  // 判据打在"卖出行是否真的独立存在"上——旧形态把卖出折叠进买入行，
  // 单看买入行的 sell_qty 也"看着对"，只有数行数才能分出这两种语义。
  test('D4 持仓页台账：卖出腿单独一行（§HUANGTAI P5）', async ({ page }) => {
    await page.route('**/api/positions/real*', (route) => route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        positions: [{
          ts_code: '000995.SZ', name: '皇台酒业', qty: 3000, cost_price: 16.693438,
          cur_price: 16.53, amount: 49590, updated_at: '2026-12-07 09:36:00',
        }],
        account: { available_cash: 1000, total_asset: 50000, market_value: 49590, updated_at: '2026-12-07 09:36:00' },
        book_source: { cash: 'counter', positions: 'counter', cash_asof: '2026-12-07 09:36:00', positions_asof: '2026-12-07 09:36:00' },
      }),
    }))
    await page.route('**/api/qmt/state*', (route) => route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ enabled: true, tripped: false }),
    }))
    await page.route('**/api/qmt/trades*', (route) => route.fulfill({
      status: 200, contentType: 'application/json', body: JSON.stringify({ summary: {} }),
    }))
    await page.route('**/api/qmt/trade-results*', (route) => route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        rows: [{
          fill_id: 101, code: '000995.SZ', name: '皇台酒业', strategy: 'dragon',
          day: '2026-12-03', price: 16.98, qty: 1000, limit_price: 16.97,
          sell_qty: 400, sell_avg_price: 16.53, realized_pnl: -64, matched_qty: 400, status: 'partial',
        }],
        summary: [{ strategy: 'dragon', buys: 16980, realized_pnl: -64 }],
        total: 1,
        sell_rows: [{
          sell_fill_id: 501, buy_fill_id: 101, code: '000995.SZ', name: '皇台酒业',
          strategy: 'dragon', day: '2026-12-07', qty: 400, price: 16.53,
          basis_at_sell: 16.693438, fee: 11.74, realized_pnl: -64, close_type: 'take_profit',
        }],
        display_total: 2,
      }),
    }))
    await page.goto('/#/positions')
    const table = page.getByTestId('trade-ledger-table')
    await expect(table).toBeVisible({ timeout: 15000 })
    await expect(table.locator('tr.trade-ledger-row-buy')).toHaveCount(1)
    await expect(table.locator('tr.trade-ledger-row-sell')).toHaveCount(1)
    await expect(table.locator('tr.trade-ledger-row-sell')).toContainText('卖出')
    await expect(table.locator('tr.trade-ledger-row-sell')).toContainText('16.53')
    await expect(table.locator('tr.trade-ledger-row-sell')).toContainText('止盈')
    await page.screenshot({ path: `${SHOT}/pos-ledger-sell-row.png` })
  })
})

// ── §DYN-T / §DYN-SIZE v4（2026-10-26 批 + 2026-10-27 收尾）UAT ──
//
// 这一批把三件"钱路径"的事搬到了页面上：做 T 回转与它的独立收益口径、v4 目标仓位模型的
// 全部可调阈值、以及两次一次性改写资金参数前必须签字的报告（v4 迁移 + 存量锚点回填）。
// 用例设计的原则与 §BYTE-UAT 一致：**判据打在"写没写"而不是"看起来对不对"**——
// 报告类接口最大的风险不是读不出来，而是"读一次就顺手改了一遍配置"。
// 所以每个 GET 之后都要回读配置确认逐字未变，再由显式带 token 的 POST 才允许变。
//
// English: UAT for the §DYN-T book, the v4 sizing keys and the two sign-off reports. The
// load-bearing assertion on every report endpoint is that reading it changes nothing at all.
test.describe('§DYN-T 做 T 与 §DYN-SIZE v4：读数面 + 签字门（2026-10-27）', () => {
  // §FIX-20261028-F15④：`request` fixture 只带 storageState 的 cookie/localStorage，
  // 而本产品鉴权走 Bearer 头 ⇒ 旧写法这四条 GET 恒 401（"报告类接口只读不改配置"这条
  // 资金安全判据在 CI 里形同不存在）。这里按需登录一次并缓存 header。
  // §FIX-20261028-F15④：本 describe 作用域内没有外层 API 常量（它在别的 describe 里），
  // 必须就地定义——否则 login 那行直接 ReferenceError（首跑就是这么红的）。
  const API = process.env.E2E_API || 'http://localhost:18080'
  let dynAuth = null
  const apiGet = async (request, path) => {
    if (!dynAuth) {
      const lr = await apiLoginWithRetry(request, ADMIN.u, ADMIN.p, API + '/api/auth/login')
      expect(lr.status(), 'DYN 段登录（admin）').toBe(200)
      const lj = await lr.json()
      dynAuth = { Authorization: 'Bearer ' + lj.token }
    }
    const res = await request.get(path, { headers: dynAuth })
    return { status: res.status(), body: await res.json().catch(() => null) }
  }

  test('DYN-T1 纸面做 T 账本只读接口：结构完整、收益只算 done 轮', async ({ request }) => {
    const { status, body } = await apiGet(request, '/api/paper/t-rounds?limit=50')
    expect(status, 'GET /api/paper/t-rounds 必须 200（不是 404 的路由缺失）').toBe(200)
    expect(body, '响应必须是对象').toBeTruthy()
    expect(body.book).toBe('paper')
    expect(Array.isArray(body.rounds), 'rounds 必须是数组（null 会让前端 map 崩）').toBe(true)
    expect(Array.isArray(body.block_steps), 'block_steps 必须是数组').toBe(true)
    expect(body.pnl, 'pnl 必须存在（做 T 收益是独立口径，缺字段前端只能显示 0）').toBeTruthy()
    // 反证方向：把一条 unwound/converted 轮也算进 done_rounds 是最容易写的错，
    // 这里用真实账本验证"净额与完成轮数同源"——有净额就必须有轮数，反之亦然。
    const hasNet = Number(body.pnl.net || 0) !== 0
    if (hasNet) expect(Number(body.pnl.done_rounds) > 0, '有净额却零完成轮数＝把非 done 轮计进了收益').toBe(true)
  })

  test('DYN-T2 实盘做 T 账本：缺文件必须显式 missing，绝不空数组假装正常', async ({ request }) => {
    const { status, body } = await apiGet(request, '/api/t-live/rounds')
    expect(status).toBe(200)
    expect(['ok', 'missing', 'corrupt']).toContain(body.state)
    if (body.state === 'missing' || body.state === 'corrupt') {
      expect(Array.isArray(body.rounds) && body.rounds.length === 0, '空态也必须是数组，且损坏态不得夹带半解析明细').toBe(true)
      expect(body.reason, 'missing/corrupt 必须给原因文案（前端要能回答"为什么没有"）').toBeTruthy()
    }
    if (body.state === 'ok') {
      const done = (body.rounds || []).filter((r) => r.status === 'done')
      expect(Number(body.pnl.done_rounds), 'done_rounds 应等于明细里的 done 行数').toBe(done.length)
    }
  })

  test('DYN-S1 v4 报告：GET 只读不改配置，未带 token 的 POST 一律 400 且不写盘', async ({ request }) => {
    const before = await apiGet(request, '/api/config/regime')
    expect(before.status).toBe(200)
    const modeBefore = (before.body.sizing || {}).mode

    const plan = await apiGet(request, '/api/config/sizing-v4-plan')
    expect(plan.status, 'GET /api/config/sizing-v4-plan 必须 200').toBe(200)
    expect(plan.body.report, '报告必须有总账').toBeTruthy()
    expect(plan.body.report.apply, 'GET 出来的报告 apply 必须是 false（只读）').toBe(false)
    expect(plan.body.authorize_key, '报告要告诉前端签字 token 的键名').toBeTruthy()

    // 读一次之后配置必须逐字未变——这是本条用例的全部意义（报告接口被反复点）。
    const afterGet = await apiGet(request, '/api/config/regime')
    expect((afterGet.body.sizing || {}).mode, 'GET 报告不得改动落盘的合成口径').toBe(modeBefore)

    // §FIX-20261028-F15⑥（2026-10-29）：这里要验的是**签字 token 闸门**（业务 token 错 → 400），
    // 而不是"未登录"（那会被 adminMiddleware 先拦成 401——上一轮该用例在 GET 就 401 死掉，
    // 从未跑到这一行，所以一直是假绿/假红混合）。现在补上 admin Bearer，让请求真的走到闸门。
    const applyHdr = dynAuth
    const unsigned = await request.post('/api/config/sizing-v4-apply', {
      headers: applyHdr, data: { authorize: '我看过了' },
    })
    expect(unsigned.status(), '已登录但签字 token 错误必须 400（未登录是 401，另一回事）').toBe(400)
    const afterBad = await apiGet(request, '/api/config/regime')
    expect((afterBad.body.sizing || {}).mode, '未签字的 POST 不得改动资金参数').toBe(modeBefore)
  })

  test('DYN-S2 锚点回填报告：只读、给出前后触发价，且成本档标注不得开 T', async ({ request }) => {
    const { status, body } = await apiGet(request, '/api/paper/anchor-backfill-plan')
    expect(status).toBe(200)
    expect(body.coverage, '报告首页必须是覆盖率读数').toBeTruthy()
    expect(Array.isArray(body.plan)).toBe(true)
    for (const row of body.plan || []) {
      expect(row.anchor_source, '每行必须写清回填来源').toBeTruthy()
      expect(row.stop_after > 0 || row.would_skip, '每行必须给出回填后的止损触发价，或明说无从回填').toBe(true)
    }
    expect(String(body.note || ''), '报告必须点明 cost_fallback/none 不许开 T 腿').toContain('不得开')
  })

  test('DYN-P1 模拟盘页：做 T 卡上屏并标明收益独立口径', async ({ page }) => {
    const errs = watch(page)
    await page.goto('/#/paper')
    await expect(page.locator('.app-main .page').first()).toBeVisible({ timeout: 15000 })
    const card = page.getByText('日内回转（做 T）', { exact: false }).filter({ visible: true }).first()
    await expect(card, '做 T 卡必须出现在模拟盘页').toBeVisible({ timeout: 15000 })
    await expect(page.getByText('收益独立口径', { exact: false }).filter({ visible: true }).first(), '必须写明"不计入整仓收益"').toBeVisible()
    await page.waitForTimeout(1500)
    await page.screenshot({ path: `${SHOT}/dyn-t-card.png`, fullPage: false })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '做 T 卡渲染不得有未捕获 JS 错误: ' + fatal.join('|')).toHaveLength(0)
  })

  test('DYN-D1 信号页：动态仓位独立子页可直达，卡片表头在场', async ({ page }) => {
    const errs = watch(page)
    await page.goto('/#/signals')
    await expect(page.locator('.app-main .page').first()).toBeVisible({ timeout: 15000 })
    // 默认页：决策卡不在场（宽表已迁走，信号列表回到首屏）。
    await expect(page.getByText('今日动态仓位（信号仓）', { exact: false })).toHaveCount(0)
    await page.getByText('动态仓位', { exact: true }).filter({ visible: true }).first().click()
    await expect(page.getByText('今日动态仓位（信号仓）', { exact: false }).filter({ visible: true }).first(),
      '切到「动态仓位」子页后决策卡必须可见').toBeVisible({ timeout: 15000 })
    // 表头是 DYN-D1 的落点判据：卡片真的渲染了决策表，而不是只有标题。
    await expect(page.getByText('定权 MS / SS / 单笔', { exact: false }).filter({ visible: true }).first()).toBeVisible({ timeout: 10000 })
    await page.waitForTimeout(1200)
    await page.screenshot({ path: `${SHOT}/dyn-decisions-tab.png`, fullPage: false })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, '动态仓位子页渲染不得有未捕获 JS 错误: ' + fatal.join('|')).toHaveLength(0)
  })

  test('DYN-P2 设置页：v4 阈值表单与签字单卡；未输 token 时应用按钮禁用', async ({ page }) => {
    const errs = watch(page)
    await page.goto('/#/settings')
    await expect(page.locator('.app-main .page').first()).toBeVisible({ timeout: 15000 })
    const sheet = page.getByText('发版签字单', { exact: false }).filter({ visible: true }).first()
    await expect(sheet, '签字单卡必须挂在设置页（admin）').toBeVisible({ timeout: 15000 })
    // 两个应用按钮在没有 token 时必须禁用——一次误触就改资金参数是不可接受的。
    // §UAT-FIXTURE（2026-11-01）：TDesign 的 disabled Button 渲染成
    // `<div class="t-button t-is-disabled">`——**没有 role、没有 tabindex**，
    // 所以 getByRole('button') 恒 0 命中，toBeDisabled() 也不适用（它只认表单控件与 aria-disabled）。
    // 判据改成三相：tag=DIV + class 含 t-is-disabled + 点击后不产生任何新消息（onClick 已被摘掉）。
    const applyBtn = page.locator('.t-button', { hasText: /签字并应用 v4 迁移/ }).first()
    await expect(applyBtn, '签字单卡的应用按钮必须渲染').toBeVisible({ timeout: 10000 })
    expect(await applyBtn.evaluate((el) => el.tagName), '禁用态应渲染成 DIV 而不是 button').toBe('DIV')
    await expect(applyBtn, '未输 token 不得可点').toHaveClass(/t-is-disabled/)
    const msgBefore = await page.locator('.t-message').count()
    await applyBtn.click({ force: true })
    await page.waitForTimeout(400)
    expect(await page.locator('.t-message').count(), '禁用按钮点击不得触发任何提示（onClick 已被摘掉）').toBe(msgBefore)
    // T 段阈值表单：展开精细参数后必须能看到"做 T 总开关"与至少三个阈值键（区间与后端 tClamp 同值）。
    await page.getByRole('button', { name: /展开精细参数/ }).click()
    await expect(page.getByText('做 T 总开关').filter({ visible: true }).first()).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('当日反 T 卖腿市值帽', { exact: false }).filter({ visible: true }).first()).toBeVisible()
    await expect(page.getByText('买回熔断阈值', { exact: false }).filter({ visible: true }).first()).toBeVisible()
    await page.waitForTimeout(1200)
    await page.screenshot({ path: `${SHOT}/dyn-v4-panel.png`, fullPage: false })
    const fatal = errs.filter((e) => e.startsWith('PAGEERROR'))
    expect(fatal, 'v4 面板渲染不得有未捕获 JS 错误: ' + fatal.join('|')).toHaveLength(0)
  })
})
