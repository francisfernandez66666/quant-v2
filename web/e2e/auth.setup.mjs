// ── §F6 Playwright 登录态预置（setup project）──
// 全链路仅登录一次，把 localStorage(liangzai_token 等) 存为 storageState 供各用例复用，
// 规避后端匿名端点 IP 频控——每个用例各自登录会在连跑时触发 429 假失败。
// English: log in ONCE, persist localStorage as storageState for all specs; avoids the backend's
// anonymous-login IP limiter that made per-test logins spuriously fail on repeated runs.
import { test, expect } from '@playwright/test'

// §0926E2E-17c：凭据缺省不再回退空串——空串照样 fill+Enter，失败形态是"登录报错/会话没建起来"，
// 离根因（忘了传 E2E_USER/E2E_PASS）隔了一层；这里开局即显式失败，一句话指向缺的环境变量。
// English: §0926E2E-17c — no empty-string credential defaults; fail fast with a pointed message.
const USER = process.env.E2E_USER
const PASS = process.env.E2E_PASS

// ── §UAT-FIXES-20261206 T-4 续：setup 是全量 e2e 的总闸 ──
// 产品侧匿名登录频控是 10/min/IP（internal/server/server.go 的 limiter.allow，防爆破语义，**不削弱**）。
// setup 一旦撞上 429，整套用例连启动都起不来（dependencies: ['setup']）——所以这里也要退避重试：
// 等满一个频控窗口（61s）后重填重试一次。单测超时 120s 已在 playwright.config.mjs 里给足。
// English: setup is the whole suite's gate — a 429 here aborts everything, so retry once after the
// 61s rate-limit window (per-test timeout 120s is configured in playwright.config.mjs).
const LOGIN_429_BACKOFF_MS = 61000

test('预置登录态 storageState', async ({ page }) => {
  if (!USER || !PASS) {
    test.fail(true, '§0926E2E-17c：E2E_USER/E2E_PASS 未注入——Playwright 只准经 scripts/uat_bootstrap.sh 正规通道起（见记忆 uat-env-from-bootstrap）')
    return
  }
  await page.goto('/#/')
  // 已是登录态（复用旧 state）则先登出，确保本次用真实凭据建立干净的会话
  const acct = page.getByPlaceholder('输入账号')
  await acct.waitFor({ timeout: 15000 })
  // 首次登录；429（上一轮连跑把 IP 配额用完）退避一个窗口后重来一次。
  for (let attempt = 0; attempt < 2; attempt++) {
    await acct.fill(USER)
    await page.getByPlaceholder('输入密码').fill(PASS)
    const [resp] = await Promise.all([
      page.waitForResponse((r) => r.url().includes('/api/auth/login') && r.request().method() === 'POST').catch(() => null),
      page.getByPlaceholder('输入密码').press('Enter'),
    ])
    if (!resp || resp.status() !== 429) break
    await page.waitForTimeout(LOGIN_429_BACKOFF_MS)
  }
  await expect(page.locator('.app-shell')).toBeVisible({ timeout: 15000 })
  await page.context().storageState({ path: '.auth/state.json' })
})
