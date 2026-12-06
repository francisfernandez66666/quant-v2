// ── §F6 Playwright 冒烟测试配置 ──
// 复用已运行的前端（vite dev 或生产 preview 或广州部署实例），不做 webServer 自启，避免本地/CI 端口冲突。
// baseURL 走环境变量 E2E_BASE_URL，默认 http://localhost:5173（vite dev 端口）。仅跑 chromium，
// 关闭动画截图、失败重试 1 次、无头模式（CI）/有头（本地 PW_HEADED=1）。
// 首次需一次性下载浏览器内核：npx playwright install chromium
// English: §F6 Playwright smoke config — attaches to an already-running frontend (no self-managed
// webServer to avoid port clashes in local/CI). baseURL from E2E_BASE_URL (default vite dev 5173).
// Chromium only, headless by default (PW_HEADED=1 for headed), 1 retry. One-time `npx playwright install chromium`.
import { defineConfig, devices } from '@playwright/test'

const BASE = process.env.E2E_BASE_URL || 'http://localhost:5173'

export default defineConfig({
  testDir: './e2e',
  // ── §UAT-FIXES-20261206 T-4 续（2026-12-06 实测锤出）──
  // 登录 429 退避在 helper 里必须真等满 61s（产品匿名登录频控窗口是 1 分钟），
  // 而 Playwright 缺省单测超时只有 30s ⇒ 退避路径必然以 "Test timeout of 30000ms exceeded"
  // 收尾，等于重试从来没生效过（本轮全量 e2e 在「§AUDIT-UNIFY 权限」腿实测复现）。
  // 这里把单测超时抬到 120s：61s 退避 + 一次重试 + 用例本体都放得下。
  // 只影响测试节奏，不改任何产品判据与断言。
  // English: T-4 follow-up — the 61s 429 backoff cannot fit the default 30s test timeout,
  // so the retry path always died with a timeout; raise per-test budget to 120s.
  timeout: 120_000,
  fullyParallel: false,
  // §BYTE-UAT 2026-10-22：整套只对着一个 UAT 栈跑，而用例普遍会改写服务端共享配置
  // （/api/config/qmt 的预算/帽、战法开关、删除类操作）。fullyParallel:false 只串行化同一文件内，
  // 文件之间默认仍按 CPU 起多 worker ⇒ 两个文件同时改同一份配置就是互相污染（红项随调度漂移、
  // 且可能把别人刚改的值读成"通过"）。显式 workers:1，把"绝不并发跑 UAT"从口头纪律变成配置。
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI ? [['github'], ['html', { open: 'never' }]] : [['list']],
  use: {
    baseURL: BASE,
    trace: 'on-first-retry',
    screenshot: 'only-on-failure',
    headless: !process.env.PW_HEADED,
  },
  projects: [
    // setup：仅登录一次并落 storageState，规避后端匿名登录频控（避免多用例各自登录触发 429 假失败）
    // 频控真值是 10/min/IP（internal/server/server.go 的 limiter.allow），旧注释写 5/min 已过期。
    { name: 'setup', testMatch: /auth\.setup\.mjs/ },
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'], storageState: '.auth/state.json' },
      dependencies: ['setup'],
    },
  ],
})
