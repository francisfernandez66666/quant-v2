// ── §PUB-UAT-20261019 采集器：把「每一次点击 → 每一次前后端交互」落成字节级证据 ──
// 设计目标（客户级 UAT 的判据颗粒度）：
//   1) 每个请求都留一行 JSONL：方法/URL/资源类型/请求体字节/请求头子集 → 状态码/响应头全集/
//      响应体长度+sha256+可见前缀/耗时。报告里任何一句「实测」都能回到这一行复核。
//   2) 每个断言都留「期望串 vs 实际 DOM 串」两条读数（DOM 用 innerText，形态按浏览器渲染后取值，
//      不是按源码字面猜——§探针按运行时真实取值链）。
//   3) 页面侧异常单独记：未捕获 JS 异常（PAGEERROR）、console.error、请求失败（net::ERR_*）、
//      非 2xx 响应。客户视角里这四类都是「白屏/数据没到/报错弹窗」的直接成因。
//   4) SSE（/api/events）是长连接，response.text() 永不完成 ⇒ 只记头 + 标记 stream，绝不 await body
//      （await 会把用例挂到超时，这是采集器自己的坑，先钉住）。
import { createHash } from 'node:crypto'
import { mkdirSync, appendFileSync, writeFileSync } from 'node:fs'
import path from 'node:path'

// 本套件根目录 = tools/pub_uat（harness.mjs 位于 specs/lib/ 下，向上两级）
export const ROOT = path.resolve(import.meta.dirname, '..', '..')
// 证据轴可按轮次隔离：PUB_EVIDENCE_DIR / PUB_SHOTS_DIR 指向本轮独立目录，
// 不覆盖历史轮次的 netlog 与截图（同用例编号跨轮会重名，混写等于把两天的读数拼成一份）。
export const EV = path.resolve(process.env.PUB_EVIDENCE_DIR || path.join(ROOT, 'evidence'))
export const SHOTS = path.resolve(process.env.PUB_SHOTS_DIR || path.join(ROOT, 'shots'))
mkdirSync(path.join(EV, 'netlog'), { recursive: true })
mkdirSync(SHOTS, { recursive: true })

// 采集器自身的异常台账（截图失败/降级等）：与被测站点无关，但必须可见——
// 首轮 12 条用例的截图全被 .catch(()=>{}) 吞掉、目录空着却没人报警，就是缺这本账。
// English: harness's own issue ledger (screenshot failures/degrades) — must stay visible.
export const harnessIssues = []
// §2026-10-23：本机文件 broker 会**间歇**拒写（"Brokered file token refused: modify backup failed"，
//   现网 E 段 5 条连坐红的根因：拒写点散布在 watchNet 建账本/逐行落账/dumpAnnotations）。
//   证据落盘是**我方台账**，不是站点行为——它坏不该记成产品缺陷、更不该把用例炸红。
//   ⇒ 全部账本写入统一走 safeAppend/safeWrite：拒写只进 harness_issues 台账并打点，用例照走。
function safeAppend(p, s) {
  try { appendFileSync(p, s) } catch (e) {
    const m = 'evidence write refused: ' + String((e && e.message) || e).slice(0, 120)
    harnessIssues.push(m)
    console.log('[HARNESS] ' + m)
  }
}
function safeWrite(p, s) {
  try { writeFileSync(p, s) } catch (e) {
    const m = 'evidence write refused: ' + String((e && e.message) || e).slice(0, 120)
    harnessIssues.push(m)
    console.log('[HARNESS] ' + m)
  }
}
function errsNote(msg) {
  harnessIssues.push(msg)
  safeAppend(path.join(EV, 'harness_issues.log'), msg + '\n')
  console.log('[HARNESS] ' + msg)
}

// 需要整份留盘的响应体阈值：超过则只留前 4KB 可见片段（APK/大 JSON 不落全文，防证据目录爆掉）
// ★这个名字里带 "MAX" 的行就是 B-09 那条红的根（2026-10-19 本机实跑抓到）：`row.bodyFull` 这个名字
//   骗人——超过阈值时它存的是**前 4096 字节的截断片**，不是整份。现网/本机有整整一批接口天生超线
//   （实到读数：/api/dashboard 12.7–13.5KB、/api/minute 32.8KB、/api/news 27KB、/api/alerts 6.7KB、
//   /api/signalctl/verdicts 12.8KB、/api/signals 6.3KB），所以任何「对 bodyFull 做 JSON.parse /
//   正则找关键字」的判据都在**拿半截字符串当整份用**：parse 会在截断处抛异常（假红），
//   而正则更坏——它不报错，只是永远找不到落在 4096 之后的那个标记，于是那条分支静默永不触发（假绿）。
//   ⇒ 三条纪律：① 截断与否必须成为**行上的显式字段**（inlineTruncated），不许靠名字猜；
//     ② 需要整份内容的判据必须先过 bodyInlineComplete() 闸，超线就走全量通道（apiGet 直拨腿），
//        并在注解里并排留「页面腿 bytes / 直拨腿 bytes」两个读数；
//     ③ 阈值本身不抬：整份内联会把 vendor chunk（496KB）也拖进证据目录，字节级链路要的是
//        **可复核的读数**，不是把站点抄一遍。
export const BODY_INLINE_MAX = 4096
// 内联件是否等于整份：体已落地（bytes 有值）且未超阈值。假 ⇒ 只能按 bytes/sha 判存在与身份，
// 内容级判据必须改走全量通道；调用方拿它当**前置断言**，别拿它当分支（feedback「测量腿要先自证射程」）。
export function bodyInlineComplete(row) {
  return !!row && row.bytes !== undefined && row.bytes <= BODY_INLINE_MAX && !row.inlineTruncated
}
// 二进制类响应不尝试当文本读（图片/字体/APK）
const isBinary = (ct) => /image\/|font|octet-stream|video|audio/.test(String(ct || ''))

// sha256 前 16 位：报告里引用产物身份够用，且与仓库既有 verify 探针「只记前 8/16 位」的
// 口令不外发纪律一致（这里虽非口令，但保持同一读数风格便于人工比对）
const sha16 = (buf) => createHash('sha256').update(buf).digest('hex').slice(0, 16)

// ── §凭据脱敏闸（2026-10-19，B/C 段实跑的前置条件）──
// A 段跑的是匿名 GET 与空凭据 POST，原文写进证据文件没有风险；B/C 段一开始就出现四类敏感串：
//   ① `POST /api/auth/login` 的请求体（账号+口令原文）② 登录响应的 `token`
//   ③ `POST /api/events/ticket` 响应里的一次性 SSE 票据 ④ 临时账号建号/改密请求体的 `password`
// 纪律：证据文件、报告注解、聊天正文一律只出现**长度**，绝不出现原文（Authorization 头早就是
//   `Bearer <len=N>` 形态，这里把同一口径伸到请求体/响应体/URL 查询串）。
// 可读性保留：空串仍写字面 `""`，A-04 引用过的期望字节 `{"username":"","password":""}` 不变形；
//   只有非空值才替换成 `<len=N>`。真实字节数 `bytes` 仍按原始响应体计（判据要的是长度不是内容），
//   但 `sha` 改按**脱敏后**文本算——避免留下可用口令反查的原文指纹。
const SECRET_URL_RE = /\/api\/auth\/login|\/api\/events\/ticket|\/api\/admin\/users(\/[^/]+\/password)?|\/api\/config\/llm/
const SECRET_BODY_KEYS = ['password', 'token', 'ticket', 'api_key', 'api_keys', 'secret', 'sessions', 'token_exp', 'sse_query_token']

// 请求体脱敏：登录请求把 username/password 的非空值换成长度；其余写请求只换 password。
export function redactReqBody(url, post) {
  if (post === null || post === undefined) return post
  if (!SECRET_URL_RE.test(url)) return post
  let obj
  try {
    obj = JSON.parse(post)
  } catch {
    return '<redacted-unparsable ' + Buffer.byteLength(String(post), 'utf8') + 'B>'
  }
  if (!obj || typeof obj !== 'object') return post
  const isLogin = /\/api\/auth\/login/.test(url)
  const keys = isLogin ? ['username', 'password'] : ['password']
  const out = { ...obj }
  for (const k of keys) {
    if (out[k] === undefined) continue
    const s = String(out[k] ?? '')
    out[k] = s.length === 0 ? '' : '<len=' + s.length + '>'
  }
  return JSON.stringify(out)
}

// 响应体脱敏：凡命中敏感键名一律换成长度形态（含数组元素，LLM key 列表在 api_keys 数组里）。
export function redactRespBody(url, txt) {
  if (!SECRET_URL_RE.test(url)) return txt
  let obj
  try {
    obj = JSON.parse(txt)
  } catch {
    return txt.length > 0 ? '<redacted-unparsable ' + Buffer.byteLength(txt, 'utf8') + 'B>' : txt
  }
  const scrub = (v) => {
    if (Array.isArray(v)) return v.map(scrub)
    if (v && typeof v === 'object') {
      const o = {}
      for (const k of Object.keys(v)) {
        if (SECRET_BODY_KEYS.includes(k)) {
          const raw = v[k]
          const n = Array.isArray(raw) ? raw.join(',').length : String(raw ?? '').length
          o[k] = n === 0 ? '' : '<len=' + n + '>'
        } else o[k] = scrub(v[k])
      }
      return o
    }
    return v
  }
  return JSON.stringify(scrub(obj))
}

// URL 脱敏：一次性票据/令牌出现在查询串里（`/api/events?ticket=…`），只留长度。
export function redactUrl(u) {
  const s = String(u || '')
  if (!/[?&](ticket|token)=/.test(s)) return s
  return s.replace(/([?&](?:ticket|token)=)([^&]*)/g, (m, p1, p2) => p1 + '<len=' + p2.length + '>')
}


/**
 * 给一个 page 挂上字节级采集器。
 * @param {import('@playwright/test').Page} page
 * @param {string} caseId 用例编号（决定证据文件名）
 * @returns {{recs: Array, errs: Array, apiFails: Array, requested: Array,
 *   outstanding: () => Array, requestedPaths: () => Set<string>, idleStats: () => object,
 *   dump: () => string, idle: (opts?: object) => Promise}}
 */
export function watchNet(page, caseId) {
  const file = path.join(EV, 'netlog', `${caseId}.jsonl`)
  safeWrite(file, '')
  const recs = []
  const errs = []
  const apiFails = []
  // 静默窗口判据的时钟：任何一次请求/响应/失败都刷新它（见下方 idle() 的注释）
  let lastActivity = Date.now()
  // idle() 的自证读数（等了多久、退出时还有几条在途、分别是哪条）：判据红时用它归因
  let idleStats = { ms: 0, inflight_at_first_break: 0, outstanding: [] }

  page.on('pageerror', (e) => errs.push('PAGEERROR: ' + String(e && e.message ? e.message : e).slice(0, 300)))
  page.on('console', (m) => {
    if (m.type() === 'error') errs.push('CONSOLE: ' + String(m.text()).slice(0, 300))
  })

  // 请求侧：先把请求体与关键请求头钉下来（response 事件里拿不到 postData 的可靠副本）
  const reqMeta = new Map()
  // ★在途账（2026-10-19 本机 B-07 抓到，属采集器自己的时序谎）：
  //   recs 只在「响应头到达」时才有行 ⇒ 一条**已经发出去但还没回**的请求在台账里是隐形的，
  //   于是 assertReads 把"发出去了、1263ms 后才回"读成"这个接口根本没发起"，
  //   报告里就会写成站点少调了一个接口（F-项级别的行为差异），而真相是我判早了。
  //   实测那一条：/api/data_source_health 服务端同步探三条上游行情源，ms=1263，
  //   同批的 news_source_health/engine_health 是 25/27ms ⇒ 静默窗 700ms 先闭合，慢的那条还没回头。
  //   ⇒ 请求发出即记一行 requested（不等响应），并用 inFlight 跟踪未答的；
  //     idle() 从此把"还有 /api/ 在途"当作未静默；判据侧能把「未发起」与「已发起未回」分开点名。
  const requested = []
  const inFlight = new Map()
  page.on('request', (r) => {
    let post = r.postData()
    if (post === null) {
      const pd = r.postDataBuffer && r.postDataBuffer()
      if (pd) post = `<binary ${pd.length}B>`
    }
    // §脱敏闸：请求体先过一道（口令/票据原文不进证据文件），URL 同理
    const safeUrl = redactUrl(r.url())
    const safePost = redactReqBody(safeUrl, post)
    reqMeta.set(r, {
      method: r.method(),
      url: safeUrl,
      type: r.resourceType(),
      postData: safePost === null ? null : String(safePost).slice(0, 2000),
      postBytes: post === null ? 0 : Buffer.byteLength(String(post), 'utf8'),
      headers: {
        // 只留 UAT 需要的三类：鉴权头**只记名字与长度**，绝不记值（口令/token 不进证据文件）
        authorization: r.headers()['authorization'] ? `Bearer <len=${r.headers()['authorization'].length}>` : undefined,
        'content-type': r.headers()['content-type'],
        accept: r.headers()['accept'],
      },
      t0: Date.now(),
    })
    // 在途账：/api/ 请求一发出就先记一行（phase=request），不等响应。
    // 这条行的用途是**归因**：判据红时要能指出"浏览器确实把这条请求送出去了"，
    // 而不是让采集器的静默窗把"慢"冒充成"没调"（见上方 ★ 注释）。
    if (/\/api\//.test(safeUrl)) {
      const rq = {
        phase: 'request',
        method: r.method(),
        url: safeUrl,
        path: safeUrl.replace(/^https?:\/\/[^/]+/, '').split('?')[0],
        t0: Date.now(),
      }
      requested.push(rq)
      inFlight.set(r, rq)
      safeAppend(file, JSON.stringify(rq) + '\n')
    }
    lastActivity = Date.now()
  })

  page.on('requestfailed', (r) => {
    const m = reqMeta.get(r) || { method: r.method(), url: redactUrl(r.url()), type: r.resourceType() }
    const f = (r.failure() && r.failure().errorText) || 'unknown'
    const row = { ...m, phase: 'requestfailed', failure: f, ms: Date.now() - (m.t0 || Date.now()) }
    // 在途账销账：失败也是"有结局"，不许它永远挂在 inFlight 上把 idle() 拖到上限
    const rq = inFlight.get(r)
    if (rq) { rq.ms = row.ms; rq.failed = f; inFlight.delete(r) }
    recs.push(row)
    apiFails.push(`${m.method} ${m.url} → net::${f}`)
    safeAppend(file, JSON.stringify(row) + '\n')
  })

  // 无响应也有"结束"（例如被 abort/重定向吞掉）：一律销在途账，否则 idle() 会等满上限
  page.on('requestfinished', (r) => {
    const rq = inFlight.get(r)
    if (rq) { if (rq.ms === undefined) rq.ms = Date.now() - rq.t0; inFlight.delete(r) }
  })

  page.on('response', async (res) => {
    const req = res.request()
    const m = reqMeta.get(req) || { method: req.method(), url: redactUrl(req.url()), type: req.resourceType() }
    // 在途账销账（响应头到达即算"已答"，体的读取另说——体不落地属采集器/应用侧，见 M-10 注释）
    const rq = inFlight.get(req)
    if (rq) { rq.ms = Date.now() - rq.t0; rq.status = res.status(); inFlight.delete(req) }
    const h = res.headers()
    const row = {
      ...m,
      status: res.status(),
      statusText: res.statusText(),
      respHeaders: h,
      contentType: h['content-type'] || '',
      cacheControl: h['cache-control'] || null,
      ms: Date.now() - (m.t0 || Date.now()),
      stream: /text\/event-stream/.test(h['content-type'] || ''),
    }
    // §采集器自伤修正（2026-10-19 首轮 12/12 timedOut 归因）：
    //   旧写法「await res.body() 之后才 appendFileSync」⇒ 头行也被体读取拖住，证据文件迟迟不落；
    //   且现网登录页那条挂载期 /api/paper/state（401）的体在浏览器侧始终不结束，
    //   await 直接把用例拖到 90s 超时（三档对照实验见 quic_probe.mjs / finish_probe.mjs / matrix22.mjs：
    //   同形补发的请求 41ms 落地、只有应用挂载期那条永不落地 ⇒ 站点侧缺陷，见报告 F 项）。
    //   修法：头行先落盘，体作为独立 phase=body 行带看门狗落盘，任何一条读不到都不许拖住用例。
    safeAppend(file, JSON.stringify({ ...row, phase: 'headers' }) + '\n')
    // §假绿修正（2026-10-19 第二轮）：recs 必须在「头到达」时就入表，之后原地补体字段。
    //   旧写法把 recs.push 放在体读取 await 之后 ⇒ 用例里 `w.recs.filter(...)` 会在这条
    //   尚未落地时先跑完，把「登录页确实拨了受保护接口」读成 0 条（假绿）。
    //   头行入表 = 判据不依赖体是否读完；体读不到只影响 body 字段，不影响「有没有这条请求」。
    recs.push(row)
    lastActivity = Date.now()
    // 长连接与二进制不进 body 采集：前者永不结束会让用例挂死，后者当文本读会得到乱码
    if (!row.stream && !isBinary(row.contentType)) {
      const read = res
        .body()
        .then((buf) => ({ ok: true, buf }))
        .catch((e) => ({ ok: false, err: String(e && e.message ? e.message : e) }))
      const settled = await Promise.race([
        read,
        new Promise((r) => setTimeout(() => r({ ok: false, err: 'WATCHDOG_2500ms（体在浏览器侧未结束）' }), 2500)),
      ])
      if (settled.ok) {
        const buf = settled.buf
        row.bytes = buf.length
        const raw = buf.toString('utf8')
        // §脱敏闸：命中登录/票据/建号/LLM 配置的响应体先洗一遍再落盘；
        //   sha 也按脱敏后文本计（原文指纹可被离线反查，脱敏后指纹只证形态稳定）
        const txt = redactRespBody(m.url, raw)
        row.sha = sha16(Buffer.from(txt, 'utf8'))
        if (txt !== raw) row.redacted = true
        row.bodyVisible = txt.slice(0, BODY_INLINE_MAX)
        row.bodyFull = txt.length <= BODY_INLINE_MAX ? txt : txt.slice(0, BODY_INLINE_MAX)
        // ★内联件是否被截断必须显式记下来（见文件头 BODY_INLINE_MAX 的三条纪律）：
        //   旧写法只留 bodyFull，名字读起来像整份，用例就敢对它 JSON.parse / 正则找关键字。
        row.inlineTruncated = txt.length > BODY_INLINE_MAX
        row.inlineBytes = Buffer.byteLength(row.bodyFull, 'utf8')
        // 非法 UTF-8 会被 toString 换成 U+FFFD：单独记数，字节级链路的经典病灶（按原文判）
        row.replacementChars = (raw.match(/\uFFFD/g) || []).length
      } else {
        row.bodyErr = String(settled.err).slice(0, 160)
        // §M-10 归因读数（2026-10-19 logout_probe.mjs 锤实的那一形态）：
        //   体取不到有两种完全不同的原因，台账必须能把它们分开，否则"采集器没读到"会一路冒充
        //   "站点没发完"（现网那条挂载期 /api/paper/state 401 就先被误判成了站点缺陷，见报告 F 项更正）：
        //     A) **应用从未消费该响应体**——例如 api/index.js:398 的 logout `await fetch()` 不读体、
        //        :666-675 的 401 分支在 throw 之前也不读体。Chromium 只在渲染进程取过体之后才把它留在
        //        CDP 的 getResponseBody 缓存里 ⇒ Playwright 这条 await 永不 settle（探针实测：同一接口
        //        由页面 JS 主动 .text() 时 1ms 落地，由应用 fire-and-forget 时 30s 看门狗到点）。
        //     B) 服务端/网关真的没发完（那是站点缺陷）。
        //   区分手段：服务端若已在响应头声明 content-length=N，字节数就是**服务端承诺的整份长度**，
        //   形态 A 成立（线是完整的，只是渲染进程没取）。这里把它单独记成 bodyClaimedBytes，
        //   用例据此把红项归到采集器/应用侧，而不是站点侧。
        const cl = Number(h['content-length'])
        if (Number.isFinite(cl) && cl >= 0) row.bodyClaimedBytes = cl
      }
      safeAppend(file, JSON.stringify({ ...row, phase: 'body' }) + '\n')
    } else if (row.stream) {
      row.bytes = null
      row.note = 'SSE 长连接：只记头，不读体'
    }
    if (res.status() >= 400 && /\/api\//.test(m.url)) {
      apiFails.push(`${row.method} ${m.url} → ${res.status()} ${String(row.bodyVisible || '').slice(0, 160)}${row.bodyErr ? ' [body:' + row.bodyErr + ']' : ''}`)
    }
    // 注意：row 已在头行阶段入 recs（原地补体字段），此处不得再 push 一次
    lastActivity = Date.now()
  })

  return {
    recs,
    errs,
    apiFails,
    file,
    // §M-10 采集器时序闸（2026-10-19 本机实跑 B-06 抓到，同日第二轮又抓到本函数自己假绿）：
    //   recs 在「头到达」时就入表（这是 §假绿修正 的故意设计），**响应体由异步任务原地补**；
    //   用例若在头落地后立刻读 `rec.bodyFull`，会看到 undefined ⇒ 把"体还没读到"误判成
    //   "站点回了空体"。idle() 数的是网络活动静默，不保证体的读取已结束（POST 之后没有新流量时尤其明显）。
    //   ★本函数的**旧实现把"读失败"也当"落地"**返回 true（条件是 `bytes 有值 或 bodyErr 有值`），
    //     于是 B-06 那条"体其实从没落地"的用例在它面前是绿的，红只出现在下一步 JSON.parse(undefined)
    //     冒充成"站点回了空 JSON"——时序闸自己撒了本轮唯一一个方向性错误的谎（假绿比假红坏，
    //     见 feedback「等值锁非单向锁」「测量腿要先自证射程」）。
    //   ⇒ 现在的口径：true ＝至少一条命中记录**真的有体**（bytes 有值）且没有仍在途的记录；
    //     false ＝要么还在读，要么读失败（失败原因在记录上的 bodyErr，报告按那条说话）。
    //   取不到体的两种原因（应用未消费 vs 站点真没发完）由 bodyClaimedBytes 区分，见响应体分支的注释。
    awaitBody: async (urlRe, timeout = 4000) => {
      const deadline = Date.now() + timeout
      for (;;) {
        const hit = recs.filter((r) => r.status && urlRe.test(r.url) && !r.stream)
        const pending = hit.filter((r) => r.bytes === undefined && !r.bodyErr)
        if (!pending.length) return hit.some((r) => r.bytes !== undefined)
        if (Date.now() >= deadline) return false
        await page.waitForTimeout(100)
      }
    },
    // 一轮渲染完成的判据：从「networkidle」改成「采集器自身看到的最后一条网络活动静默 ≥700ms」。
    // 原因（§采集器自伤，2026-10-19）：现网登录页有一条 401 请求的**体在采集器侧永不结束** ⇒ Playwright 的
    //   networkidle 永不满足 ⇒ 每条用例白等满 90s 超时；静默窗口判据不受那条悬挂记录影响。
    //   ★这条的归因当天修正过一次（探针 logout_probe.mjs）：不是"站点有一条永不结束的请求"，
    //     而是**应用不读 401 的响应体**（api/index.js:666-675 在 throw 之前没有任何 res.json()/text()，
    //     :398 的 logout 同样 await fetch 不读体）⇒ 渲染进程没取过体 ⇒ CDP getResponseBody 永不返回。
    //     线是完整的（响应头带 content-length，node 直拨同一接口毫秒级回全量字节）。
    //   ★2026-10-19 本机 B-07 又抓到同一静默窗的第二种自伤：**静默＝"没新活动"，不等于"没有活着的请求"**。
    //     /api/data_source_health 服务端同步探三条上游（internal/data/market.go:879-896 的
    //     HealthCheck 逐条 checkEastMoneyHealth/checkSinaHealth/checkTencentHealth），实测 ms=1263，
    //     而同批 news_source_health/engine_health 是 27/25ms ⇒ 700ms 静默窗先闭合、慢的那条还没回头，
    //     assertReads 于是把它判成"站点根本没发起"（假红＋错误归因）。
    //     ⇒ 静默判据加第二条腿：**没有任何 /api/ 请求在途**才算静默；
    //       在途销账要是有上限（inflightExtra，默认 4000ms），到点就带着读数返回，
    //       由判据侧自己区分"未发起"与"已发起未在窗口内回"（见 session.mjs 的 diffReads）。
    idle: async (opts = {}) => {
      const quiet = opts.quiet || 700
      const cap = opts.cap || 6000
      const inflightExtra = opts.inflightExtra === undefined ? 4000 : opts.inflightExtra
      const start = Date.now()
      while (Date.now() - start < cap) {
        if (Date.now() - lastActivity >= quiet && inFlight.size === 0) break
        await page.waitForTimeout(150)
      }
      // 静默窗已满足但仍有在途：再给一段有界的等待（超上限不硬等，红了由判据点名）
      const t1 = Date.now()
      while (inFlight.size > 0 && Date.now() - t1 < inflightExtra) {
        await page.waitForTimeout(150)
      }
      idleStats = {
        ms: Date.now() - start,
        inflight_at_first_break: inFlight.size,
        outstanding: [...inFlight.values()].map((x) => x.path),
      }
      await page.waitForTimeout(250)
      lastActivity = Date.now()
    },
    // 在途读数（红了要拿它点名，不许让"没回"冒充"没发"）
    outstanding: () => [...inFlight.values()].map((x) => ({ path: x.path, method: x.method, ms: Date.now() - x.t0 })),
    requestedPaths: () => new Set(requested.map((x) => x.path)),
    requested,
    idleStats: () => idleStats,
    dump: () => file,
  }
}

/**
 * 全页截图（客户视角的形态证据）。文件名带用例编号，报告里按编号直引。
 * @param {import('@playwright/test').Page} page
 * @param {string} name
 * @param {boolean} full 是否整页（长页面首屏判据用视口，形态复核用整页）
 */
export async function shot(page, name, full = true) {
  const p = path.join(SHOTS, `${name}.png`)
  // §采集器自伤修正（首轮 shots/ 全空＝12 条用例截图无一落盘，却被 .catch(()=>{}) 吞成"没事发生"）：
  //   截图失败绝不允许静默——先按整页试，失败退视口图，仍失败则把原因记进 errs 并直接抛出，
  //   让「没有形态证据」本身是红的（降级不许报成功）。
  try {
    await page.screenshot({ path: p, fullPage: !!full, timeout: 15000 })
  } catch (e) {
    const why = String(e && e.message ? e.message : e).split('\n')[0].slice(0, 200)
    try {
      await page.screenshot({ path: p, fullPage: false, timeout: 15000 })
      errsNote(`SHOT_DEGRADED ${name}: 整页图失败(${why})，已退视口图`)
    } catch (e2) {
      errsNote(`SHOT_FAIL ${name}: ${why}`)
      throw new Error('截图失败（形态证据缺失）：' + name + ' / ' + why)
    }
  }
  return p
}

/**
 * 读某选择器的可见文本（按渲染后 innerText，不是 textContent：隐藏节点会污染判据）。
 * 返回 {count, text, texts}，让用例既能断「有且只有一处」也能断内容。
 */
export async function domText(page, selector) {
  const loc = page.locator(selector)
  const count = await loc.count()
  const texts = []
  for (let i = 0; i < Math.min(count, 20); i++) texts.push((await loc.nth(i).innerText().catch(() => '')).trim())
  const full = texts.join('\n')
  // §2026-10-24 判据自伤修正：旧实现把整段截到 4000 字符，消息中心整页 innerText 实测 7088 字符，
  //   分页文案「第 1 / 16 页 · 共 756 条」在尾部被切掉 ⇒ B-13 把「分页在场」读成「不在场」，
  //   与上一轮报告 D-1 的「暂无消息」症状混在一起。截断只允许作为显式读数，不许悄悄发生。
  const MAX_TEXT = 200000
  const truncated = full.length > MAX_TEXT
  return { count, text: truncated ? full.slice(0, MAX_TEXT) : full, texts, text_len: full.length, text_truncated: truncated }
}

/** 按可见文案定位（TDesign 多数控件无 data-testid，客户视角就是"看到的那句中文"） */
export function byText(page, text, role) {
  return role ? page.getByRole(role, { name: text, exact: false }) : page.getByText(text, { exact: false })
}

/**
 * 断言「这条记录里真的出现过某个接口」——防止用例只看了 UI 文案就判绿。
 * 返回命中的第一条记录，用例继续按字节断状态码/字段。
 */
export function findCall(w, urlPattern, method) {
  return w.recs.find((r) => urlPattern.test(r.url) && (!method || r.method === method))
}

// ── §注解落盘（2026-10-19 自查补，报告 §五 G-4）──
// 形态：`test.info().annotations.push(...)` 是"屏上轴"读数的去处（几何、路径台账、基线前后对比）。
// 但 Playwright 的 **json reporter 不序列化 annotations**（本轮现读 `report.json`：65 个 annotations
// 键全是空数组），只有**失败**用例会把它写进 `.pw-out/<用例>/error-context.md`。⇒ 绿项的屏上读数
// 今天只活在终端 list 输出里，跑完就没了，"字节级可复核"在屏上这一轴是断的。
// 这里补一条落盘：每个 spec 文件顶部 `test.afterEach` 调 `dumpAnnotations`，把整份注解写进
// `evidence/annotations/<用例号>.json`（网络轴有 netlog JSONL、像素轴有 PNG，屏上轴必须有件）。
// 纪律同脱敏闸：写盘前对**每一条**做口令形态扫描，命中就整条换成长度形态并记 harnessIssues——
// 注解里常抄屏上正文，而屏上正文理论上可能出现掩码外的密钥（宁可判"这条我不留"，也不留把手）。
const ANN_LEAK_RE = /(Bearer\s+[A-Za-z0-9._\-]{8,}|sk-[A-Za-z0-9]{12,}|password"\s*:\s*"[^"<])/i

export function dumpAnnotations(testInfo) {
  const dir = path.join(EV, 'annotations')
  mkdirSync(dir, { recursive: true })
  // 用例号＝标题开头的 A-01 / B-07b / C-03 / E-01 这一段；取不到就用安全的标题前缀，不拿原文当文件名。
  // 前缀按 [A-Z]+ 而不是 [A-Z]：判据文件名必须稳定，多字母编号（如 ZZ-99）若落不进正则就会退化成
  // 「标题截断＋下划线替换」，中文标题会全变成 `ZZ-99______` 这种没法和用例集对上的名字（10-19 探针实测抓到）。
  const m = String(testInfo.title || '').match(/^([A-Z]+-\d+[a-z]*)/)
  const caseId = m ? m[1] : String(testInfo.title || 'case').slice(0, 24).replace(/[^0-9A-Za-z_-]/g, '_')
  let scrubbed = 0
  const rows = (testInfo.annotations || []).map((a) => {
    const raw = typeof a.description === 'string' ? a.description : JSON.stringify(a.description ?? '')
    if (ANN_LEAK_RE.test(raw)) {
      scrubbed++
      // 命中形态**绝不打原文**（连片段都不打），只记类型与长度：feedback「探针与脱敏的自伤」。
      // errsNote 是采集器自己的账（append 语义），不能换成整份重写，否则会把别的降级记录盖掉。
      errsNote(`ANNOTATION_LEAK_SCRUBBED case=${caseId} type=${String(a.type)} len=${raw.length}`)
      return { type: a.type, redacted: `<len=${raw.length}>` }
    }
    // 未命中口令形态的也过一遍 URL 脱敏：注解里常抄接口串，而 ticket 就挂在查询串上
    return { type: a.type, description: redactUrl(raw) }
  })
  const out = {
    caseId,
    title: testInfo.title,
    project: testInfo.project && testInfo.project.name,
    status: testInfo.status,
    duration_ms: testInfo.duration,
    scrubbed_annotations: scrubbed,
    file: testInfo.file,
    line: testInfo.line,
    annotations: rows,
    // 失败信息里可能带完整 URL（含 ticket），同样先过 redactUrl 再截断
    error: testInfo.error
      ? redactUrl(String(testInfo.error.message || testInfo.error).replace(/\s+/g, ' ').slice(0, 600))
      : null,
  }
  safeWrite(path.join(dir, `${caseId}.json`), JSON.stringify(out, null, 2) + '\n')
  return out
}
