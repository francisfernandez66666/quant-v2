// ── §PUB-UAT-20261019 会话与判据共享助手（B/C 段同用一份）──
// 为什么单独立一个文件而不是在每个 spec 里各抄一遍：
//   登录机制（填哪两个输入框、种哪四个 localStorage 键、退出后如何续会话）是 B 段与 C 段的
//   **同一套前置**。两处各持一份就等于"两处会各自漂"——某次修了 C 的登录忘了 B，
//   报告里会出现两套口径的登录证据，而读者看不出来。故登录/进页/收尾这三件事只有一份实现。
// 纪律（与 specs/b_auth.spec.mjs 头部注释同源，改动需同步）：
//   · 凭据只从环境变量进（PUB_USER/PUB_PASS、PUB_MEMBER_USER/PUB_MEMBER_PASS），
//     口令与 token 原文**绝不**写进文件、JSONL、注解或聊天；采集器脱敏闸见 harness.mjs。
//   · 会话态 STATE 只活在 worker 进程内存里；每条用例按需 addInitScript 种回 localStorage，
//     因此全段只需 1–3 次真实登录 POST（登录频控 10 次/分/IP，server.go:1233）。
//   · 缺凭据＝显式判红（throw），绝不 skip 冒充绿。
import { expect, test } from '@playwright/test'
import { watchNet, shot, domText } from './harness.mjs'

// 现网凭据（只读变量名，值永不打印；缺失由 assertCreds 判红）
export const CREDS = {
  admin: { user: process.env.PUB_USER || '', pass: process.env.PUB_PASS || '' },
  member: { user: process.env.PUB_MEMBER_USER || '', pass: process.env.PUB_MEMBER_PASS || '' },
}

// 内存态会话表：who → {token, account, role, perms}
// C 段会往里加临时账号（tmp_*）的会话，用例结束后由脚本自行丢弃（不落盘，进程退出即散）。
export const STATE = { admin: null, member: null }

// assertCreds：B/C 段共用的放行闸。缺哪几把就点名哪几把，不做「静默少跑几条」。
export function assertCreds(need) {
  const missing = []
  for (const k of need) {
    const c = CREDS[k]
    if (!c || !c.user || !c.pass) {
      missing.push(k === 'admin' ? 'PUB_USER/PUB_PASS' : 'PUB_MEMBER_USER/PUB_MEMBER_PASS')
    }
  }
  if (missing.length) {
    throw new Error('本段需要现网凭据，环境变量缺失：' + missing.join(' + ') + '（口令只走环境变量，不落文件）')
  }
}

// requireState：会话态没到手就判红，并点名「不能单条 --grep 复用」这条真实踩坑。
// ★2026-10-19 本机同构建跑测把这条打红了（B 段 34 条连坐红，报告 §五 M-9）：
//   Playwright 在**某条用例失败后会换新 worker**，而 STATE 是 worker 进程内存 ⇒ 内存会话被洗，
//   从那条之后每个 bootLogged/requireState 全抛「会话态未到手」。这不是被测站点的问题，
//   是采集器把自己的前置做成了「一次性、不可恢复」的东西，现网跑同样会炸。
//   ⇒ 改为 stateOrLogin()：会话缺失（或已被中途吊销）时，用 page.request 直拨一次
//     POST /api/auth/login 补回，并带频控预算与节流。requireState 保留给「用例显式要读
//     已在位的会话」的位置，但调用点一律先经 bootLogged/stateOrLogin（见各 spec 的调整）。
export function requireState(who) {
  if (!STATE[who] || !STATE[who].token) {
    throw new Error('会话态未到手（who=' + who + '）：请先经 bootLogged/stateOrLogin 建立会话，整套串行跑，不要单条 --grep 复用')
  }
  return STATE[who]
}

// ── §M-9 修法：懒补登（会话缺失/失效时自恢复，且不污染用例的网络台账）──
// 为什么走 page.request 而不是再真点一次表单：
//   1) 真点登录会经 page 发出 POST /api/auth/login，被 watchNet 记进**当条用例**的 netlog，
//      于是 C-03 的「前端预校验腿不得发出任何写请求」等值锁被采集器自己的补登打红（同一形态）；
//      page.request 是独立的 APIRequestContext，不落进 page 的请求事件里 ⇒ 用例台账只含业务流量。
//   2) 补登不是被测行为，真点登录的客户级证据由 B-01（以及 C-04 临时号）各自持有一份。
// 频控账：登录 10 次/分/IP（server.go:1233）。默认预算 8 次、两次补登之间至少隔 7s
//   （= 60/10 再加余量），这样即使出现「每条用例都换 worker」的病态循环，也不会把自己打进 429，
//   而是慢下来；预算耗尽则显式报「补登预算耗尽」，绝不静默少跑。
//   §T03-20261220：若仍撞 429，按 Retry-After 头 > body "1m0s"/"60s"/"1m" > 61s 退避
//   （apiLogin 与 oneShotSession 共用 retryAfterMs），跨过 60s 窗口后再试，最多 3 拨。
//   注：预算计数活在 worker 内存，换新 worker 会归零，因此**节流间隔才是硬闸**。
const RELOGIN_BUDGET = Number(process.env.PUB_RELOGIN_BUDGET || 8)
const RELOGIN_MIN_GAP_MS = Number(process.env.PUB_RELOGIN_GAP_MS || 7000)
let reloginUsed = 0
let lastReloginAt = 0

// §T03-20261220：统一 429 退避读数。
//   旧写法只从 body 里按 /(\d+)\s*s/gi 抓秒数：`请 1m0s 后再试` 只匹到 `0s` ⇒ backoff=1s，
//   两次重试 2.5s 内耗尽，实际没跨过 10 次/分/IP 的 60s 窗口。
//   新口径：① 优先标准响应头 `Retry-After`（秒）② 否则解析 body 的 `XmYs` / `Xs` / `Xm`
//   ③ 都读不到时回退 PUB_LOGIN_RATELIMIT_WAIT（缺省 61s，跨窗留 1s 余量）。
//   导出供 node --test 单测（retry_after.test.mjs），不依赖浏览器。
export function retryAfterMs(r, bodyTxt) {
  let h = 0
  try {
    const hdrs = r && typeof r.headers === 'function' ? r.headers() : {}
    h = Number((hdrs && hdrs['retry-after']) || 0)
  } catch { h = 0 }
  if (Number.isFinite(h) && h > 0) return h * 1000 + 1000
  const txt = String(bodyTxt || '')
  let best = 0
  const minSec = txt.match(/(\d+)\s*m\s*(\d+)\s*s/i)
  if (minSec) best = Math.max(best, Number(minSec[1]) * 60 + Number(minSec[2]))
  const minOnly = txt.match(/(\d+)\s*m\b/i)
  if (minOnly) best = Math.max(best, Number(minOnly[1]) * 60)
  const secOnly = txt.match(/(\d+)\s*s/gi) || []
  for (const s of secOnly) best = Math.max(best, Number(String(s).match(/\d+/)[0]))
  if (best > 0) return best * 1000 + 1000
  return Number(process.env.PUB_LOGIN_RATELIMIT_WAIT || 61000)
}

// 会话存活自检：GET /api/auth/me 是唯一「带 token 且不产生业务态」的对账接口（B-03 判的就是它）。
// 200 ⇒ 内存 token 服务端仍认；401 ⇒ 已被吊销（例如 B-06 退出后用例失败、没走到续登录），走补登；
// 其它码（429/5xx）不当猜测素材，直接点名状态码判红。
async function sessionAlive(page, token) {
  const r = await page.request.get('/api/auth/me', { headers: { Authorization: 'Bearer ' + token } })
  return r.status()
}

// API 补登：口令只在本次调用栈里存在，注解与台账只记长度。
async function apiLogin(page, who, creds) {
  const c = creds || CREDS[who]
  if (!c || !c.user || !c.pass) {
    assertCreds(who === 'member' ? ['member'] : ['admin'])
    throw new Error('无法补登（who=' + who + '）：凭据缺失')
  }
  if (reloginUsed >= RELOGIN_BUDGET) {
    throw new Error('补登预算耗尽（who=' + who + '，本轮已用 ' + reloginUsed + ' 次 / 预算 ' + RELOGIN_BUDGET +
      '，登录频控 10 次/分/IP server.go:1233）：请查上一条用例为何失败并把整套重跑，不要单条复用会话')
  }
  const wait = lastReloginAt + RELOGIN_MIN_GAP_MS - Date.now()
  if (wait > 0) await new Promise((r) => setTimeout(r, wait))
  reloginUsed++
  lastReloginAt = Date.now()
  // ★2026-10-19 本机 writes 档实跑抓到（C-05b/C-06… 连坐红）：登录频控是 **10 次/分/IP**
  //   （server.go:1233），回包 `{"error":"请求过于频繁，请 1m0s 后再试"}` + 429。
  //   B 段（真点 2 次 + 一次性会话 1 次）与 C 段（临时号复登、换 worker 的懒补登）挤在同一分钟里
  //   就会撞墙；旧写法把 429 直接 throw ⇒ 该用例红、会话没到手、后面每条再补一次登录，
  //   雪崩成"整段红"，看起来像 12 条缺陷，实际是一条频控被采集器自己的节奏踩爆。
  //   ⇒ 429 属**预期的可退避重试**：按响应里的秒数退避（缺省 61s，跨窗留 1s 余量），最多 3 次；
  //     每次退避都留一条注解（等待时长、第几次），红了也要能区分"站点拒绝登录"和"我们打得太密"。
  //     非 429 的失败（401 口令错、5xx）仍当场判红，不做重试——那是被测行为，不是我们的节奏。
  let attempt = 0
  let r = null
  let bodyTxt = ''
  for (;;) {
    attempt++
    r = await page.request.post('/api/auth/login', { data: { username: c.user, password: c.pass } })
    if (r.status() !== 429) break
    bodyTxt = await r.text().catch(() => '')
    // 优先读 Retry-After 头，其次解析 "1m0s"/"60s"/"1m"，读不到回退 61s 缺省档（见 retryAfterMs 注释）
    const backoff = retryAfterMs(r, bodyTxt)
    test.info().annotations.push({
      type: 'login-rate-limited',
      description: JSON.stringify({ who, attempt, status: 429, backoff_ms: backoff, body_len: Buffer.byteLength(bodyTxt, 'utf8'), source: 'retry-after-or-body' }),
    })
    if (attempt >= 3) {
      throw new Error('API 补登连续 3 次撞登录频控（who=' + who + '，10 次/分/IP server.go:1233，本轮累计登录 ' + reloginUsed + ' 次）：说明前面的用例在反复掉会话，请查那一条，不要把频控记成站点缺陷')
    }
    lastReloginAt = Date.now()
    await new Promise((x) => setTimeout(x, backoff))
    reloginUsed++
  }
  if (r.status() !== 200) {
    // 失败原文只取错误文案与长度（口令错那一类），成功回包绝不走到这里
    const t = await r.text().catch(() => '')
    throw new Error('API 补登失败（who=' + who + '，第 ' + reloginUsed + ' 次，第 ' + attempt + ' 拨）status=' + r.status() +
      ' 体长度=' + Buffer.byteLength(t, 'utf8') + 'B 摘要=' + t.slice(0, 80))
  }
  const j = await r.json().catch(() => null)
  if (!j || !j.token) throw new Error('API 补登回包无 token（who=' + who + '）：键集合=' + JSON.stringify(Object.keys(j || {})))
  // 与 localStorage 四键同形（api/index.js:319-321：perms 落盘就是 JSON 字符串）
  STATE[who] = {
    token: String(j.token),
    account: String(j.account || c.user),
    role: String(j.role || 'user'),
    perms: JSON.stringify(Array.isArray(j.perms) ? j.perms : []),
  }
  test.info().annotations.push({
    type: 'session-relogin',
    description: JSON.stringify({ who, via: 'api', seq: reloginUsed, budget: RELOGIN_BUDGET, token_len: STATE[who].token.length, role: STATE[who].role, perms_n: (Array.isArray(j.perms) ? j.perms.length : 0) }),
  })
  return STATE[who]
}

// 一次性会话（2026-10-19 为 B-06 的「全量字节腿」新增）：登录取一把 token，**不写 STATE**、用完即弃。
// 为什么不走 stateOrLogin/apiLogin：那两条是「把共享会话维持住」的通道，B-06 的字节腿要的是
//   一把**可以被立刻吊销掉**的独立会话（拨完 logout 就作废），若复用 STATE 就会把后续用例的会话顶掉，
//   表现成「B-06 之后每条都要补登」——预算被自己的判据吃掉，归因会错到 M-9 那条链上。
// 纪律同 apiLogin：预算闸 + 节流闸共用一套计数（登录频控 10 次/分/IP，server.go:1233）；
//   口令与 token 只在返回值与本次调用栈里，注解只记长度。
export async function oneShotSession(page, who = 'admin') {
  const c = CREDS[who]
  if (!c || !c.user || !c.pass) {
    assertCreds(who === 'member' ? ['member'] : ['admin'])
    throw new Error('一次性会话无法建立（who=' + who + '）：凭据缺失')
  }
  if (reloginUsed >= RELOGIN_BUDGET) {
    throw new Error('一次性会话把补登预算用尽（who=' + who + '，本轮已用 ' + reloginUsed + ' 次 / 预算 ' + RELOGIN_BUDGET +
      '，登录频控 10 次/分/IP）：说明本档登录次数已触顶，请查前面用例为何反复掉会话')
  }
  const wait = lastReloginAt + RELOGIN_MIN_GAP_MS - Date.now()
  if (wait > 0) await new Promise((r) => setTimeout(r, wait))
  reloginUsed++
  lastReloginAt = Date.now()
  // §T03：一次性会话同样要对 429 做退避（此前撞 429 直接抛，把频控记成站点红项）。
  //   最多 3 拨；退避时长走与 apiLogin 共用的 retryAfterMs（Retry-After 头 > body XmYs > 61s）。
  let attempt = 0
  let r = null
  let rateBody = ''
  for (;;) {
    attempt++
    r = await page.request.post('/api/auth/login', { data: { username: c.user, password: c.pass } })
    if (r.status() !== 429) break
    rateBody = await r.text().catch(() => '')
    const backoff = retryAfterMs(r, rateBody)
    test.info().annotations.push({
      type: 'login-rate-limited',
      description: JSON.stringify({ who, attempt, status: 429, backoff_ms: backoff, body_len: Buffer.byteLength(rateBody, 'utf8'), leg: 'one-shot' }),
    })
    if (attempt >= 3) {
      throw new Error('一次性会话连续 3 次撞登录频控（who=' + who + '，10 次/分/IP server.go:1233，本轮累计登录 ' + reloginUsed + ' 次）：说明前面的用例在反复掉会话')
    }
    lastReloginAt = Date.now()
    await new Promise((x) => setTimeout(x, backoff))
    reloginUsed++
  }
  if (r.status() !== 200) {
    const t = await r.text().catch(() => '')
    throw new Error('一次性会话登录失败（who=' + who + '，第 ' + reloginUsed + ' 次）status=' + r.status() + ' 体长度=' + Buffer.byteLength(t, 'utf8') + 'B')
  }
  const j = await r.json().catch(() => null)
  if (!j || !j.token) throw new Error('一次性会话回包无 token（who=' + who + '）：键集合=' + JSON.stringify(Object.keys(j || {})))
  const token = String(j.token)
  test.info().annotations.push({
    type: 'session-one-shot',
    description: JSON.stringify({ who, seq: reloginUsed, budget: RELOGIN_BUDGET, token_len: token.length, role: String(j.role || ''), write_state: false }),
  })
  return token
}

// 拿到一份「服务端仍认」的会话态：内存里有且 /api/auth/me 回 200 就复用，
// 否则（缺失 / 401 已吊销）按上面的纪律补登一次。tmp_* 这类「口令只活在上一段内存里」的账号
// 无法在此补（换新 worker 连口令都已散），照旧点名让它回自己的建号/登录用例。
export async function stateOrLogin(page, who, creds) {
  const st = STATE[who]
  if (st && st.token) {
    const code = await sessionAlive(page, st.token)
    if (code === 200) return st
    if (code !== 401) {
      throw new Error('会话自检非 200/401（who=' + who + '）status=' + code + '：不当猜测素材，先查后端与网络')
    }
    test.info().annotations.push({ type: 'session-revoked-detected', description: 'who=' + who + ' 内存 token 已被服务端吊销（401），走补登' })
  }
  if (!CREDS[who]) {
    throw new Error('会话态未到手且不可 API 补登（who=' + who + '）：临时账号的口令只活在建号用例的内存里，' +
      'worker 一旦更换即不可恢复（M-9）——请把 C 段整套串行跑完，不要单条 --grep 复用')
  }
  return apiLogin(page, who, creds)
}

// ── 通用收尾：截图 + 网络账 + 异常账 ──
// 判据顺序固定：先落形态证据（截图），再判读数，保证红项一定带图（用例集 §0 G-6）。
export async function finish(page, w, name) {
  await w.idle()
  const p = await shot(page, name)
  test.info().annotations.push({ type: 'shot', description: p })
  test.info().annotations.push({ type: 'netlog', description: w.file })
  const api = w.recs.filter((r) => /\/api\//.test(r.url) && r.status)
  test.info().annotations.push({
    type: 'api-ledger',
    description: JSON.stringify(api.map((r) => ({ m: r.method, u: r.url.replace(/^https?:\/\/[^/]+/, ''), s: r.status, b: r.bytes === undefined ? null : r.bytes, sha: r.sha || null, err: r.bodyErr || null }))),
  })
  if (w.apiFails.length) test.info().annotations.push({ type: 'api-fails', description: w.apiFails.slice(0, 12).join(' ;; ') })
  expect(w.errs.filter((e) => e.startsWith('PAGEERROR')), '未捕获 JS 异常清单：\n' + w.errs.join('\n')).toHaveLength(0)
  return p
}

// 只读页面用例的共同判据：要求的 GET 全部到手且 2xx；写请求只准出现「会话握手」那一小撮；
// 把本轮见过的接口路径与非 GET 清单留成注解。
// C 段（含真写操作）不复用本函数，改调 assertWrites 并**逐条点名**允许的那几条（等值锁）。
//
// ★2026-10-19 口径修正（写码期自查发现，未跑现网前就该改掉，属"判据本身写错"族）：
//   旧写法把「零非 GET」当成只读纪律的机器判据，但**登录后的每一次页面加载都会发一次
//   POST /api/events/ticket** —— web/src/App.jsx:392 在 loggedIn 分支里调 api.connectSSE()，
//   而 api/index.js:1582 的 connectSSE 先 POST 取 60s 短时效票据、再带票据建 EventSource。
//   这条 POST 在设计上无业务态（票据短时效、不落库），把它判成"违反只读纪律"会让
//   B-07…B-20 整段结构性假红（每个用例都是一次新的页面加载）。
//   ⇒ 改为**白名单等值**：非 GET 只准是 ALLOWED_SESSION_WRITES 里点名的那几条，
//     多出一条（例如某页挂载时偷偷 POST 业务端点）照样红。纪律没松，只是不再冤枉会话握手。
export const ALLOWED_SESSION_WRITES = ['POST /api/events/ticket']

export async function assertReads(page, w, wantPaths, caseId, extraAllowed = []) {
  const { rows, seen, issued, outstanding } = collect(w)
  const { missing, bad, unanswered } = diffReads(seen, wantPaths, issued, outstanding)
  test.info().annotations.push({ type: 'api-paths-seen', description: JSON.stringify([...seen.keys()]) })
  // ★两条红分开（本机 B-07 的假红就是这么冒出来的）：
  //   missing＝采集器见过请求发出、但要求的路径连发起账都没有 ⇒ 站点行为与源码不符；
  //   unanswered＝发起了、idle 窗口内没回头（实测 /api/data_source_health 1263ms 撞 700ms 静默窗）。
  //   两者都判红（没拿到 2xx 就不能算数），但**归因文字必须不同**，否则报告会把采集器的
  //   时序谎写成"站点少调一个接口"（feedback「降级链会兜死分支」的同族：错了要能看出错在哪一层）。
  if (unanswered.length) {
    test.info().annotations.push({ type: 'api-inflight-unanswered', description: JSON.stringify({ unanswered, outstanding, idle: w.idleStats ? w.idleStats() : null }) })
  }
  expect(unanswered, caseId + ' 已发起但本轮窗口内未回的接口（不是"未发起"，见 api-inflight-unanswered 注解）: ' + JSON.stringify(unanswered)).toHaveLength(0)
  expect(missing, caseId + ' 未发起的接口: ' + JSON.stringify(missing)).toHaveLength(0)
  expect([...new Set(bad)], caseId + ' 非 2xx 的接口: ' + JSON.stringify(bad)).toHaveLength(0)
  const allowed = [...ALLOWED_SESSION_WRITES, ...extraAllowed]
  const nonGet = rows.filter((r) => r.method !== 'GET').map((r) => r.method + ' ' + r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0])
  const offList = nonGet.filter((x) => !allowed.includes(x))
  test.info().annotations.push({ type: 'api-paths-seen', description: JSON.stringify([...seen.keys()]) })
  test.info().annotations.push({ type: 'api-nonget-seen', description: JSON.stringify([...new Set(nonGet)]) })
  expect([...new Set(offList)], caseId + ' 出现只读纪律之外的写请求: ' + JSON.stringify(offList)).toHaveLength(0)
  return { rows, seen }
}

// 写操作页的共同判据：要求的 GET 齐且 2xx；非 GET 必须**恰好等于**「本用例点名的写」∪「会话握手」，
// 多一条即红。这条等值锁是故意的：C 段会真的改现网状态，
// 「多点了一个 owner 没让点的按钮」必须能被机器抓到，而不是靠人回看日志。
export async function assertWrites(page, w, wantPaths, allowedWrites, caseId) {
  const { rows, seen, issued, outstanding } = collect(w)
  const { missing, bad, unanswered } = diffReads(seen, wantPaths, issued, outstanding)
  const writes = rows.filter((r) => r.method !== 'GET').map((r) => r.method + ' ' + r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0])
  test.info().annotations.push({ type: 'api-paths-seen', description: JSON.stringify([...seen.keys()]) })
  test.info().annotations.push({ type: 'api-writes', description: JSON.stringify(writes) })
  if (unanswered.length) {
    test.info().annotations.push({ type: 'api-inflight-unanswered', description: JSON.stringify({ unanswered, outstanding, idle: w.idleStats ? w.idleStats() : null }) })
  }
  expect(unanswered, caseId + ' 已发起但本轮窗口内未回的接口（不是"未发起"）: ' + JSON.stringify(unanswered)).toHaveLength(0)
  expect(missing, caseId + ' 未发起的接口: ' + JSON.stringify(missing)).toHaveLength(0)
  expect([...new Set(bad)], caseId + ' 非 2xx 的接口: ' + JSON.stringify(bad)).toHaveLength(0)
  // 逐条比集合（顺序不敏感），并把「多出来的」与「缺的」分开报，红了才知道是越界还是没点到
  const allowed = [...ALLOWED_SESSION_WRITES, ...allowedWrites]
  const extra = writes.filter((x) => !allowed.includes(x))
  const short = allowedWrites.filter((x) => !writes.includes(x))
  expect([...new Set(extra)], caseId + ' 出现**未授权**的写请求: ' + JSON.stringify(extra)).toHaveLength(0)
  expect(short, caseId + ' 授权的写请求没发生: ' + JSON.stringify(short)).toHaveLength(0)
  return { rows, seen, writes }
}

// §2026-10-23：等页面把数据腿**发出来**再进只读判据。现网引擎高负载时首帧明显变慢
//   （整段 B 从 6.7min 涨到 12.8min），旧写法在腿还在路上时判「未发起」——那不是站点
//   少调接口，是采集器读得太早（B-16/B-18 两处同族假红）。有界轮询，超时即返回，
//   由 assertReads 照常判红并带上「等过也没来」的归因。
export async function awaitLegsIssued(page, w, paths, timeoutMs = 15000) {
  const t0 = Date.now()
  while (Date.now() - t0 < timeoutMs) {
    const issued = w.requestedPaths ? w.requestedPaths() : new Set()
    if (paths.every((p) => issued.has(p))) return { ok: true, waited_ms: Date.now() - t0 }
    await page.waitForTimeout(250)
  }
  const issued = w.requestedPaths ? w.requestedPaths() : new Set()
  return { ok: false, waited_ms: Date.now() - t0, still_missing: paths.filter((p) => !issued.has(p)) }
}

// 取本轮出现过的、不在只读白名单里的写请求。页面用例用它自证「一个按钮都没点成」：
// 各页挂载时的 SSE 取票 POST 属会话握手（见 ALLOWED_SESSION_WRITES 注释），其余任何写请求即红。
export function offListWrites(w, extraAllowed = []) {
  const allowed = [...ALLOWED_SESSION_WRITES, ...extraAllowed]
  return w.recs
    .filter((r) => /\/api\//.test(r.url) && r.method !== 'GET' && r.status)
    .map((r) => r.method + ' ' + r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0])
    .filter((x) => !allowed.includes(x))
}

function collect(w) {
  const rows = w.recs.filter((r) => /\/api\//.test(r.url) && r.status)
  const seen = new Map()
  for (const r of rows) {
    const p = r.url.replace(/^https?:\/\/[^/]+/, '').split('?')[0]
    if (!seen.has(p)) seen.set(p, [])
    seen.get(p).push(r)
  }
  // ★2026-10-19（本机 B-07 假红归因）：seen 只收"响应头已到达"的记录 ⇒ 一条在途请求在这里是隐形的。
  //   补一份「发起账」：requested 是采集器在 request 事件当场记的（不等响应），
  //   outstanding 是此刻仍未答的（带 ms 读数）。判据据此把「未发起」与「已发起未回」分开点名。
  const issued = w.requestedPaths ? w.requestedPaths() : new Set()
  const outstanding = w.outstanding ? w.outstanding() : []
  return { rows, seen, issued, outstanding }
}

function diffReads(seen, wantPaths, issued, outstanding) {
  const missing = []    // 真的没发起：行为与源码不符，判据红且归因到站点
  const unanswered = [] // 发起了但窗口内没回：时序问题，另报且不冒充成"没调这个接口"
  const bad = []
  const outs = Array.isArray(outstanding) ? outstanding : []
  for (const p of wantPaths) {
    const hit = seen.get(p)
    if (!hit) {
      if (issued && issued.has(p)) {
        const o = outs.find((x) => x.path === p)
        unanswered.push(p + (o ? '=在途' + o.ms + 'ms' : '=在途'))
      } else missing.push(p)
      continue
    }
    for (const r of hit) if (r.status >= 400) bad.push(p + '=' + r.status)
  }
  return { missing, bad, unanswered }
}

// 真点登录：填账号/密码 → 点「登录」→ 等登录卡消失 → 把会话四键取进内存。
// 表单结构判据（A-01 已在现网复核）：三个域依次为 服务器地址/账号/密码，`.login-box input` nth(1)(2)。
// 这里收 user/pass 实参而不是直接读 CREDS，是因为 C 段要用**当场生成的临时账号**登录一次；
// 口令只在本函数栈里存活，既不入 STATE 也不写文件。
export async function doLogin(page, who, caseId, creds) {
  const c = creds || CREDS[who]
  const w = watchNet(page, caseId)
  await page.goto('/')
  await w.idle()
  // ★提示条必须"当场记"，不能"事后读"（2026-10-19 本机 writes 档 B-01 打红抓到的形态）：
  //   旧写法在登录成功后再 `domText(page, '.t-message')` 读屏，而 TDesign 的 MessagePlugin
  //   默认停留约 2s；本函数在这之间要等 .login-box 消失 + w.idle()（静默 700ms 且无在途，
  //   上限 4700ms），登录成功那条 toast 早已卸载 ⇒ 读到空串判红。红了不是站点没提示
  //   （App.jsx:207 确实调用了 MessagePlugin.success('登录成功')），是采集器把"瞬时 UI 证据"
  //   做成了"事后再看一眼"。⇒ 在**点登录之前**装一个页面侧 MutationObserver，凡 .t-message
  //   出现过就把原文收进 window.__uat_toasts；判据因此考的是"这条提示真出现过、字面是什么"，
  //   而不是"我看的时候它还在不在"。（与 feedback「emit() 在位≠重渲染」同族：快照要带
  //   「内容到了」那一维，而且要带在内容真在的那一瞬间。）
  await page.evaluate(() => {
    window.__uat_toasts = []
    const scan = () => {
      for (const n of document.querySelectorAll('.t-message')) {
        const t = String(n.textContent || '').replace(/\s+/g, ' ').trim()
        if (t && !window.__uat_toasts.includes(t)) window.__uat_toasts.push(t)
      }
    }
    window.__uat_toast_mo = new MutationObserver(scan)
    window.__uat_toast_mo.observe(document.body, { childList: true, subtree: true, characterData: true })
    scan()
  })
  // ★同 apiLogin 的频控退避（2026-10-19 本机 writes 档抓到 C-05b 在这条上白等 20s 超时）：
  //   真点表单这条腿撞 429 时，屏上是「请求过于频繁…」的错误文案且 .login-box 不消失，
  //   旧写法只会等满 20s 然后抛 waitForFunction 超时——红项读起来像"登录功能坏了"。
  //   ⇒ 先按屏上原文判"是没消失还是被频控挡了"，被挡就退一个窗口再试一次（最多 2 拨）；
  //     两次都进不去才抛，并把屏上文案带进错误信息（口令错那一类要当场看得见，不重试）。
  let attempt = 0
  for (;;) {
    attempt++
    await page.locator('.login-box input').nth(1).fill(c.user)
    await page.locator('.login-box input').nth(2).fill(c.pass)
    await page.locator('.login-box button').click()
    const gone = await page
      .waitForFunction(() => !document.querySelector('.login-box'), null, { timeout: 20000 })
      .then(() => true)
      .catch(() => false)
    if (gone) break
    const shown = await page.locator('.login-box').innerText().catch(() => '')
    const limited = /过于频繁|频繁/.test(shown)
    test.info().annotations.push({
      type: 'login-ui-attempt',
      description: JSON.stringify({ who, caseId, attempt, rate_limited: limited, screen_text_len: shown.length, screen_head: shown.slice(0, 60) }),
    })
    if (!limited || attempt >= 2) {
      throw new Error('真点登录未成功（who=' + who + '，第 ' + attempt + ' 拨）屏上文案=' + JSON.stringify(shown.slice(0, 120)))
    }
    await new Promise((r) => setTimeout(r, RATE_LIMIT_WAIT_MS))
    await w.idle()
  }
  await w.idle()
  const st = await page.evaluate(() => ({
    token: localStorage.getItem('liangzai_token') || '',
    account: localStorage.getItem('liangzai_account') || '',
    role: localStorage.getItem('liangzai_role') || '',
    perms: localStorage.getItem('liangzai_perms') || '[]',
    // 登录那一下出现过哪些提示条原文（见上面的观察器注释）；只留文案，本就不含口令/token
    toasts: Array.isArray(window.__uat_toasts) ? window.__uat_toasts.slice(0, 8) : [],
  }))
  STATE[who] = st
  return { w, st, toasts: st.toasts }
}

// 会话复用闸：内存里已有**且服务端仍认**的 token 就直接用，不再拨第二次登录 POST（省频控、
// 也让 B/C 同轮跑时共享会话）；缺失或已吊销时走 stateOrLogin 的 API 补登（见 M-9 注释），
// 补登走 page.request ⇒ 本用例的 netlog 里只有业务流量，不会多出一条登录 POST。
// ★2026-10-19 改前形态：冷启动时在这里真点一次登录表单，那条 POST 会被记进调用方的台账，
//   于是 C-03「前端预校验腿不得发出任何写请求」被采集器自己打红——同一用例是否冷启动取决于
//   worker 有没有换过，红绿不稳定，属"判据把采集器副作用当被测行为"族。
export async function ensureLogin(page, who, caseId, creds) {
  // reused＝「本用例没再拨登录 POST」：按补登计数器前后差判定，比读内存态准（内存态可能是已吊销的死 token）
  const usedBefore = reloginUsed
  const st = await stateOrLogin(page, who, creds)
  await seedSession(page, st)
  const w = watchNet(page, caseId)
  await page.goto('/')
  await w.idle()
  return { w, st, reused: reloginUsed === usedBefore }
}

// 把会话四键在应用脚本之前种进 localStorage（不落盘、不进日志）。
// 服务器地址显式清掉，避免上一轮的改道残留影响判据；本轮自己写入的残留另说（见 B-02 判据）。
async function seedSession(page, st) {
  await page.addInitScript((s) => {
    localStorage.setItem('liangzai_token', s.token)
    localStorage.setItem('liangzai_account', s.account)
    localStorage.setItem('liangzai_role', s.role)
    localStorage.setItem('liangzai_perms', s.perms)
    localStorage.removeItem('liangzai_server_url')
  }, st)
}

// 带着有效会话进页面：先确保会话到手（缺失/失效即补登，见 M-9），再种四键。
export async function bootLogged(page, who, caseId, creds) {
  const st = await stateOrLogin(page, who, creds)
  await seedSession(page, st)
  const w = watchNet(page, caseId)
  await page.goto('/')
  await w.idle()
  return w
}

// 侧栏导航点击（App.jsx:486-505 的 navItems；文案即判据靶子）。
// 用 .t-menu__item 的**整串文本相等**命中，避免 '信号' 同时匹到 '股票咨询'/'量化交易' 之类的子串误点。
export async function gotoNav(page, label) {
  const item = page.locator('.t-menu__item').filter({ hasText: label }).first()
  await item.click()
  await page.waitForTimeout(400)
}

// 浏览器侧故障注入（不触碰现网状态）：把某条 GET 拦成失败，验「降级不许被兜成空」。
export async function injectAbort(page, urlGlob) {
  await page.route(urlGlob, (r) => r.abort())
}

// §字节口径（2026-10-19 本机实跑 B-23/B-24 抓到，判据自伤族）：
//   后端所有 JSON 响应走 writeJSON（server.go:1164-1169）⇒ 内部用 Go 的 json.Encoder，
//   **输出末尾带一个换行符**。
//   A 段的 curl 级取证早就实录过这条（evidence/*.body 的字节数比 JSON 长度多 1），
//   但 B 段的「原文等值」判据是按"没有尾换行"写的，于是恒差一个 \n 判红——
//   红了不是站点缺陷，是判据没按运行时真实字节写（feedback：判据按运行时真实取值链）。
//   ⇒ 统一走本函数：剥掉**尾部**换行后比原文，原始字节数与"有没有尾换行"由用例另记注解，
//     这样"字节级"这条口径不因为换行而含糊（前置空格/缩进一律不动）。
export function jsonText(t) {
  return String(t === undefined || t === null ? '' : t).replace(/\n+$/, '')
}

// 直拨只读 GET（带会话令牌）：用于「屏上读不到但必须对账」的后端真值，
// 返回值里只带状态码/键集合/脱敏后的体长度，Authorization 头只在注解里记 `Bearer <len=N>`。
export async function apiGet(page, who, reqPath) {
  const st = await stateOrLogin(page, who)
  const r = await page.request.get(reqPath, { headers: { Authorization: 'Bearer ' + st.token } })
  const text = await r.text()
  let parsed = null
  try { parsed = JSON.parse(text) } catch { parsed = null }
  return { status: r.status(), headers: r.headers(), text, parsed, tokenLen: st.token.length }
}

// ── 授权范围内的"补前置数据"直拨（2026-10-19 本机 writes 档为 C-11b/C-11c 而加）──
// 为什么要有它：窄屏的行点击判据（C-11b 的底部面板、C-11c 的代码单元格）都得**有一行自选**才能点，
//   而 admin 账号在本机/现网的自选可能是空的 ⇒ 旧写法把"没数据"判成"页面坏了"（假红），
//   只能留 unexercised 不取证。owner 批的 writes 档里就含「自选增删」（run_b.sh:15），
//   所以正确做法是：用例自己按产品接口把前置数据补上、跑完对称删掉，并把两笔都记进台账。
// 授权写面（逐条点名，超出即 apiSend 自己拒发）：
//   · POST/DELETE /api/watchlist            —— owner 批的「自选增删」（run_b.sh:15）
//   · POST /api/admin/users                 —— 批的「临时账号建」；只建 pubuat_ 前缀、1 天过期的号
//   · POST /api/admin/users/{id}/password   —— 同一批临时号的生命周期一环（C-05 已真点过一次同接口）；
//     用途只是让依赖前一条用例内存态的复登腿能自给，不碰任何非本套件的账号
//   · DELETE /api/admin/users/{id}          —— 批的「临时账号删」；调用方须先回读确认该 id 的
//     用户名带 pubuat_ 前缀（这个前置检查在 c_write 的 dropTmp 里，不在这里，因为这里拿不到列表）
// id 形态用正则（u_ + 数字，auth.go:1401 的生成规则），避免把"任意路径"放进白名单。
const ALLOWED_API_WRITES = [
  'POST /api/watchlist',
  'DELETE /api/watchlist',
  'POST /api/admin/users',
  /^POST \/api\/admin\/users\/u_\d+\/password$/,
  /^DELETE \/api\/admin\/users\/u_\d+$/,
]

function writeAllowed(sig) {
  return ALLOWED_API_WRITES.some((x) => (typeof x === 'string' ? x === sig : x.test(sig)))
}

export async function apiSend(page, who, method, reqPath, data) {
  const sig = method + ' ' + String(reqPath).split('?')[0]
  if (process.env.PUB_AUTHORIZE !== 'writes') {
    throw new Error('apiSend 被拒（' + sig + '）：本档未给 writes 授权牌，补前置数据的写面一律不发')
  }
  if (!writeAllowed(sig)) {
    throw new Error('apiSend 被拒（' + sig + '）：不在授权写面名单内（名单见 lib/session.mjs 的 ALLOWED_API_WRITES）')
  }
  const st = await stateOrLogin(page, who)
  const r = await page.request[method.toLowerCase()](reqPath, {
    headers: { Authorization: 'Bearer ' + st.token },
    data: data === undefined ? undefined : data,
  })
  const text = await r.text()
  let parsed = null
  try { parsed = JSON.parse(text) } catch { parsed = null }
  // 只记长度与键集合：这条通道走的可能是含口令的接口（当前名单里没有，但口径统一留着）
  test.info().annotations.push({
    type: 'api-send',
    description: JSON.stringify({ sig, status: r.status(), keys: parsed && typeof parsed === 'object' ? Object.keys(parsed) : null, body_bytes: Buffer.byteLength(text, 'utf8'), who }),
  })
  return { status: r.status(), headers: r.headers(), text, parsed, tokenLen: st.token.length }
}
