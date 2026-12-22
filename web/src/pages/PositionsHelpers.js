// ── 持仓管理页面辅助函数（自 Positions.jsx 拆出；纯函数/缓存工具，行为不变） ──
// 2026-11-11 owner 需求：手动/自动维护改为前端显式开关，不再硬等系统判冻结/熔断。
// 自动＝跟随 book_source（柜台帧冻结时仍自动放开改账，避免按钮全灰）；手动＝强制改账态。
// English: explicit bookkeeping mode; "manual" always forces the adjust path, "auto"
// follows the server book source (with the frozen-frame safety fallback).
export const BOOK_MODE_KEY = 'positions_book_mode'

// 2026-11-11 owner 实锤：改账新增在手机上「明明填了代码却报请输入代码」——受控 Input 在
// 移动端 IME/自动填充下 onChange 可能不触发，confirm 读到空串。修复两件：确认时优先读
// ref（不受闭包/渲染时序影响），并接受 6 位纯数字码按板块自动补后缀（60→SH，00/30→SZ，4/8→BJ）。
// English: ref-backed read + suffix normalization for bare 6-digit codes.
export function normalizeManualCode(raw) {
  const c = String(raw || '').trim().toUpperCase()
  if (/^\d{6}\.(SH|SZ|BJ)$/.test(c)) return c
  if (/^\d{6}$/.test(c)) {
    if (c.startsWith('6')) return c + '.SH'
    if (c.startsWith('0') || c.startsWith('3')) return c + '.SZ'
    if (c.startsWith('4') || c.startsWith('8')) return c + '.BJ'
  }
  return c
}
export function resolveBookMode(bookMode, cashManual, posManual, counterFrozen) {
  return bookMode === 'manual' || !!(cashManual || posManual || counterFrozen)
}

// §MANUAL-BATCH-20261118：批量录入文本 → 逐笔 op=new 请求（纯函数，行为锁直测这一支）。
//
// 为什么是"每行一只票"的文本而不是一张可编辑表格：一次要录十来只票时，点十次「加一行」
// 再填三个框，比直接粘贴快一个数量级；而粘贴的代价是错行——所以下面每条非法行都
// **带行号点名原因**，且整批不提交（一行错就整批退回，不猜调用方想不想跳过）。
//
// 接受的形状（三列，顺序固定 代码 数量 成交价）：空白/逗号/制表符分隔都行；
// 代码可写 600000、600000.SH、sz000001；`#` 开头与空行忽略（方便从别处粘表格带表头）。
// 返回 { rows:[{ts_code,qty,price,line,raw}], errors:[{line,raw,reason}] }。
export function parseManualBatch(text) {
  const rows = []
  const errors = []
  const lines = String(text || '').split(/\r?\n/)
  const seen = new Map() // 同一批里重复的代码：重复即为错（后一条会静默覆盖前一条＝账上少一只）
  for (let i = 0; i < lines.length; i += 1) {
    const raw = lines[i].trim()
    if (!raw || raw.startsWith('#')) continue
    const cols = raw.split(/[,，\t ]+/).filter(Boolean)
    if (cols.length !== 3) {
      errors.push({ line: i + 1, raw, reason: `应有 3 列（代码 数量 成交价），实际 ${cols.length} 列` })
      continue
    }
    const code = normalizeManualCode(cols[0].replace(/^(SH|SZ|BJ)/i, ''))
    if (!/^\d{6}\.(SH|SZ|BJ)$/.test(code)) {
      errors.push({ line: i + 1, raw, reason: `代码「${cols[0]}」认不出来（要 6 位数字或带 .SH/.SZ/.BJ 后缀）` })
      continue
    }
    const qty = Number(cols[1])
    if (!Number.isInteger(qty) || qty <= 0) {
      errors.push({ line: i + 1, raw, reason: `数量「${cols[1]}」必须是正整数股数` })
      continue
    }
    const price = Number(cols[2])
    if (!Number.isFinite(price) || price <= 0) {
      errors.push({ line: i + 1, raw, reason: `成交价「${cols[2]}」必须是大于 0 的数字` })
      continue
    }
    if (seen.has(code)) {
      errors.push({ line: i + 1, raw, reason: `与第 ${seen.get(code)} 行重复（同一只票一批只许出现一次，否则前一条会被覆盖）` })
      continue
    }
    seen.set(code, i + 1)
    rows.push({ ts_code: code, qty, price, line: i + 1, raw })
  }
  return { rows, errors }
}

// 持仓与资金数据的 localStorage 缓存键
const CACHE_KEY = 'pos_cache_v1'

// 将持仓与资金缓存到 localStorage
export function persistCache(holdings, balance) {
  // §P2-J 可吞：本地缓存写入失败（配额满/隐私模式）不影响主流程，下一次成功写入即覆盖。
  // 但仍留一行 console 诊断——静默吞错与"已知可吞"是两件事（§113 空吞负锁要求此处不得为空块）。
  try { localStorage.setItem(CACHE_KEY, JSON.stringify({ holdings, balance })) } catch (e) { console.warn('[positions] 缓存写入失败（可吞）:', e) }
}
// 从 localStorage 读取持仓与资金缓存
export function loadCache() {
  try {
    const raw = localStorage.getItem(CACHE_KEY)
    const d = raw ? JSON.parse(raw) : null
    if (d) {
      return { holdings: Array.isArray(d.holdings) ? d.holdings : [], balance: d.balance || 0 }
    }
  } catch (e) { console.warn('[positions] 缓存解析失败（按无缓存处理）:', e) } // §P2-J 可吞：随后回源取数，不打扰用户
  return { holdings: [], balance: 0 }
}
