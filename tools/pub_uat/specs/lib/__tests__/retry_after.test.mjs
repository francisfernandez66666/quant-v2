// §T03-20261220 登录频控退避单测（node --test，无需浏览器）。
// 为什么必须测 `1m0s`：旧实现只解析 `(\d+)\s*s`，会把 Go duration 的 `1m0s` 读成 0s，
// 导致 3 拨重试挤在 2.5s 内全部撞 429，把有效频控伪装成整段 UAT 红项。
import test from 'node:test'
import assert from 'node:assert/strict'
import { retryAfterMs } from '../session.mjs'

const fakeResp = (headers) => ({ headers: () => headers || {} })

test('Retry-After 头优先：60s 响应头 => 61000ms', () => {
  assert.equal(retryAfterMs(fakeResp({ 'retry-after': '60' }), ''), 61000)
})

test('body Go duration 1m0s => 61000ms（旧实现误算 1000ms）', () => {
  assert.equal(retryAfterMs(fakeResp({}), '请求过于频繁，请 1m0s 后再试'), 61000)
})

test('body 纯秒数 45s => 46000ms', () => {
  assert.equal(retryAfterMs(fakeResp({}), '请 45s 后再试'), 46000)
})

test('body 纯分钟 2m => 121000ms', () => {
  assert.equal(retryAfterMs(fakeResp({}), '请 2m 后再试'), 121000)
})

test('空 body 与缺头回退 61s 缺省档', () => {
  assert.equal(retryAfterMs(fakeResp({}), ''), 61000)
  assert.equal(retryAfterMs(null, ''), 61000)
  assert.equal(retryAfterMs(fakeResp({ 'retry-after': '0' }), ''), 61000)
})

test('头与 body 同时存在时以头为准（不被 body 更长/更短值覆盖）', () => {
  assert.equal(retryAfterMs(fakeResp({ 'retry-after': '30' }), '请 1m0s 后再试'), 31000)
})

test('PUB_LOGIN_RATELIMIT_WAIT 可覆盖空响应缺省档', () => {
  const old = process.env.PUB_LOGIN_RATELIMIT_WAIT
  process.env.PUB_LOGIN_RATELIMIT_WAIT = '12345'
  try {
    assert.equal(retryAfterMs(fakeResp({}), ''), 12345)
  } finally {
    if (old === undefined) delete process.env.PUB_LOGIN_RATELIMIT_WAIT
    else process.env.PUB_LOGIN_RATELIMIT_WAIT = old
  }
})
