// ── 量化交易页辅助常量与纯函数（自 Quant.jsx 拆出；行为不变） ──
import * as api from '../api/index.js'

// 战法分组标签：form=内置形态战法、factor=因子战法、pattern=形态自动发现战法。
// 后端 /api/config/qmt 的 known_strategies 为 [{id,name,kind}]；因子/形态战法审批注入后自动出现。
// 战法类型展示名映射：形态（内置）/因子/形态自动发现，用于标签渲染
const KIND_LABELS = {
  form: '形态战法（内置）',
  factor: '因子战法',
  pattern: '形态自动发现战法',
}
// 战法类型展示顺序：按 内置→因子→自动发现 排列 tab
const KIND_ORDER = ['form', 'factor', 'pattern']

// §4.2 人工回执状态五档：value 是后端 orderReceiptStatusMap 认的原值（照抄，不另造词），
// label 是给运维看的人话（括号里保留原值便于对照券商回单）。
// 改这张表必须同步 internal/server/handlers_qmt_receipt.go 的 orderReceiptStatusMap，
// 否则前端发出去的 status 会被后端 400 挡在门口。
const RECEIPT_STATUS_OPTIONS = [
  { value: 'filled', label: '已成 filled' },
  { value: 'partial', label: '部成 partial' },
  { value: 'rejected', label: '废单 rejected' },
  { value: 'cancelled', label: '已撤 cancelled' },
  { value: 'not_placed', label: '发送失败 not_placed' },
]

// 本地缓存键：切换 tab 时先显示上次成功加载的配置，避免开关/参数瞬间跳回默认值。
// 键含当前账号名（多账号隔离），防止 A 账号的表单缓存串给 B 账号显示。
const STORAGE_QMT_FORM_BASE = 'liangzai_qmt_form'

// cachedFormKey 返回当前账号专属的缓存键（多账号隔离：拼接账号名）。
function cachedFormKey() {
  const acc = (typeof api.getAccount === 'function' && api.getAccount()) || ''
  return acc ? STORAGE_QMT_FORM_BASE + ':' + acc : STORAGE_QMT_FORM_BASE
}

// readCachedForm 读取当前账号本地缓存的实盘表单配置。
// §F22 修复：不再回退到无账号后缀的旧全局键 —— 那会让切换账号时 B 账号看到 A 账号缓存的
// gateway_url/token（D5 漂移场景下的隐私/安全事故）。旧键仅一次性清理，读时不采纳。
// English: F22 — never fall back to the un-scoped legacy key; account B must not see A's cached
// gateway/token. The legacy global key is purged on read.
function readCachedForm() {
  try {
    // 一次性清理旧全局键（迁移遗留），避免下一个账号读到
    const legacy = localStorage.getItem(STORAGE_QMT_FORM_BASE)
    if (legacy) localStorage.removeItem(STORAGE_QMT_FORM_BASE)
    const raw = localStorage.getItem(cachedFormKey())
    if (raw) return JSON.parse(raw)
  } catch (_) {}
  return null
}

// writeCachedForm 把实盘表单配置写入本地缓存（当前账号专属键）。
function writeCachedForm(form) {
  try {
    localStorage.setItem(cachedFormKey(), JSON.stringify(form))
  } catch (_) {}
}

// 涨跌配色（红涨绿跌）：盈亏 >=0 用红色，<0 用绿色
function pnlColor(v) {
  return (v || 0) >= 0 ? 'var(--app-up)' : 'var(--app-down)'
}

// §0929FILL-NAME 成交流水名称列的两个常量（放模块作用域：负锁要能在不挂载组件的情况下读死口径）
// FILL_NAME_BATCH 单批问后端的代码数上限（后端 /api/stock/names 同值拒超限；
// 流水最多 100 笔去重后远小于此，留上限只为防"以后有人把别的清单也塞进来"）。
const FILL_NAME_BATCH = 200
// fillNameKey 名称映射的唯一键形态：去空白 + 大写归一。
// 写入侧（问完后端合并进 map）与读取侧（表格单元格取数）必须走同一个函数——
// 两处各写一份归一化，迟早一份大写一份小写，名称列就变成"有时有名有时没名"的哑故障。
// English: the single normalization used by both the write and read side of the name map;
// two hand-written variants would silently desynchronize and make the column flicker.
function fillNameKey(code) {
  return String(code || '').trim().toUpperCase()
}

export {
  KIND_LABELS, KIND_ORDER, RECEIPT_STATUS_OPTIONS, STORAGE_QMT_FORM_BASE,
  cachedFormKey, readCachedForm, writeCachedForm, pnlColor, FILL_NAME_BATCH, fillNameKey,
}
