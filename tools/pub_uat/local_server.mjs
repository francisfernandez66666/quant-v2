// ── §PUB-UAT-20261019 本机同构建站点服务（静态 dist + /api 反代到本机引擎）──
// 为什么要有这个文件：`uat_bootstrap.sh up` 的前端腿走 vite dev，而本机 `web/node_modules/.bin`
// 是空的（bin 符号链没了 ⇒ `vite: No such file or directory`，bootstrap 的 5173 腿起不来）。
// 但 `web/dist` 是**正规构建产物**，`dist/BUILD_COMMIT` 现读 ＝ `ce6ea98` ＝ 本仓 HEAD
// ＝ 现网前端入口 chunk 里那个 `const Jt="ce6ea98"`（报告 §2.2 的 A-P23 读数）。
// ⇒ 与其退到 dev 模式（无 chunk、无构建号、缓存头全是 vite 的，字节级判据会失真），
//   不如直接把**生产构建的静态件**伺服出来，再用一条最小反代把 /api 交给本机引擎（:18080）。
// 这只影响 UAT 的靶子选址，不改任何产品代码：dist 是既有产物，反代逻辑与 Caddy 规则分开算，
// 所以凡依赖 Caddy 的判据（F-01 深链 rewrite、F-05 immutable、F-06 APK、F-08 安全头）
// 在本机一律**不可比**，跑出来的红只能归到"靶子差异"，不能写进站点缺陷。
//
// 用法：node tools/pub_uat/local_server.mjs            # 默认 15173 → dist，/api → 127.0.0.1:18080
//       PUB_LOCAL_PORT=15173 UAT_ENGINE=http://127.0.0.1:18080 node tools/pub_uat/local_server.mjs
import http from 'node:http'
import { createReadStream, existsSync, statSync, readFileSync } from 'node:fs'
import path from 'node:path'

const HERE = import.meta.dirname
const ROOT = path.resolve(HERE, '..', '..')
const DIST = path.join(ROOT, 'web', 'dist')
const PORT = Number(process.env.PUB_LOCAL_PORT || 15173)
const UPSTREAM = process.env.UAT_ENGINE || 'http://127.0.0.1:18080'

const MIME = {
  '.html': 'text/html; charset=utf-8', '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8', '.json': 'application/json', '.png': 'image/png',
  '.svg': 'image/svg+xml', '.ico': 'image/x-icon', '.woff2': 'font/woff2', '.txt': 'text/plain; charset=utf-8',
}

const up = new URL(UPSTREAM)

function proxy(req, res) {
  // 最小反代：原样转发方法/路径/请求体与除逐跳头外的请求头；响应原样回吐（含 SSE 流式）。
  const h = {}
  for (const [k, v] of Object.entries(req.headers)) {
    if (['connection', 'keep-alive', 'transfer-encoding', 'host'].includes(k.toLowerCase())) continue
    h[k] = v
  }
  // §T-04：保留原始 Host 供后端 Origin 同源校验（忽略端口只比 hostname），上游连接仍用 up.hostname:up.port。
  h.host = req.headers.host || up.host
  const ur = http.request(
    { host: up.hostname, port: up.port, method: req.method, path: req.url, headers: h },
    (up_res) => {
      res.writeHead(up_res.statusCode || 502, up_res.headers)
      up_res.pipe(res)
    }
  )
  ur.on('error', (e) => {
    // 反代失败必须显式回 502 并在 stdout 留一行，不能让请求挂着——挂着的请求会把用例的 idle() 拖到超时，
    // 红的是我这个伺服器的腿，读起来却像站点那条"永不结束的请求"（F-02 同形），归因会错。
    console.log('PROXY_ERR ' + req.method + ' ' + req.url + ' :: ' + String(e.message).slice(0, 80))
    if (!res.headersSent) res.writeHead(502, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: 'local_server_proxy_failed' }))
  })
  req.pipe(ur)
}

const srv = http.createServer((req, res) => {
  const u = req.url || '/'
  const p = u.split('?')[0]
  if (p.startsWith('/api') || p === '/setup' || p.startsWith('/setup')) return proxy(req, res)
  let f = path.join(DIST, p === '/' ? 'index.html' : p)
  if (!existsSync(f) || !statSync(f).isFile()) {
    // 无扩展名 ⇒ 前端路由，交回 index.html（这是"假设 Caddy 那条 rewrite 存在"的本机替身）；
    // 带扩展名（.js/.css/图标）查不到就回真 404——不许把缺件兜成 index.html，
    // 否则 F-05 那类"资源 404"在本机会被静默洗掉（feedback：降级链会兜死分支）。
    if (/\.[a-z0-9]+$/i.test(p)) { res.writeHead(404, { 'content-type': 'text/plain' }); res.end('not found'); return }
    f = path.join(DIST, 'index.html')
  }
  const ext = path.extname(f).toLowerCase()
  const noCache = f.endsWith('index.html')
  res.writeHead(200, {
    'content-type': MIME[ext] || 'application/octet-stream',
    'cache-control': noCache ? 'no-store' : 'public, max-age=31536000, immutable',
    'content-length': statSync(f).size,
  })
  createReadStream(f).pipe(res)
})

// 自证：起门前先把靶子的身份读出来，避免"打到别人实例"（F2-b 同族的实例身份核验）
const commit = existsSync(path.join(DIST, 'BUILD_COMMIT')) ? readFileSync(path.join(DIST, 'BUILD_COMMIT'), 'utf8').trim() : '(none)'
console.log('LOCAL_SERVING dist=' + DIST + ' BUILD_COMMIT=' + commit + ' api_upstream=' + UPSTREAM + ' port=' + PORT)
srv.listen(PORT, '127.0.0.1', () => console.log('LOCAL_SERVER_READY http://127.0.0.1:' + PORT))
