#!/usr/bin/env node
/**
 * 注释覆盖度审计器（Go / TypeScript-JSX / Python 同一口径）
 *
 * 与 internal/commentcheck 的 Go 侧规则保持一致，但把扫描范围扩到：
 *   - 后端 Go（含 _test.go，commentcheck 只查非测试文件）
 *   - qmt_gateway Python（重连柜台的资金安全代码）
 *   - web/src 前端（JSX 逻辑块）
 *
 * 判定口径：连续的、既非注释也非空行、且含控制流的代码行达到阈值即算「一个逻辑块」；
 * 若块首之前 lookback 个非空行内没有任何注释行，则记为**缺口**。
 *
 * 中文要求：除 qmt_gateway/qmt_bridge_strategy.py（必须在 GBK 沙箱执行，**纯 ASCII 强制**，
 * 中文注释会乱码）外，其余文件要求注释行内含中日韩字符。该文件只要求「有注释」。
 *
 * 用法：
 *   node scripts/check_comments.js            # 输出缺口清单，有缺口退出码 1
 *   node scripts/check_comments.js --full     # 附带每个文件的覆盖率统计
 */
'use strict'

const fs = require('fs')
const path = require('path')

// ── 扫描范围与参数 ────────────────────────────────────────────────
// ROOTS：要扫描的目录（相对仓库根）；EXT：纳入的文件扩展名。
const ROOTS = ['internal', 'cmd', 'qmt_gateway', 'web/src']
const EXT = new Set(['.go', '.js', '.jsx', '.py'])
// SKIP_DIRS：构建产物与第三方目录，不参与审计。
const SKIP_DIRS = new Set(['node_modules', 'dist', 'build', '__pycache__', '.pytest_cache', 'vendor', 'testdata'])
// THRESHOLD / LOOKBACK：默认与 internal/commentcheck.DefaultOptions 对齐（15 行）；
// 支持 `--thr N` 临时收紧做全量审计（如 --thr 8），N 越小越严格。
// English: threshold defaults to 15 (aligned with internal/commentcheck); `--thr N` tightens the audit.
let THRESHOLD = 15
{
  const i = process.argv.indexOf('--thr')
  if (i >= 0 && Number(process.argv[i + 1]) > 0) THRESHOLD = Number(process.argv[i + 1])
}
const LOOKBACK = 3

// 强制纯 ASCII 的文件（中文注释会导致 GBK 沙箱乱码）：只要求「有注释」，不要求「有中文」。
//
// §FRIEND-LOCAL 批 7 追加本地执行器那三件：它们要跑在 GBK 码页的物理 Windows 机上，
// 正文必须纯 ASCII（中文注释会变 '?'），所以走同一条例外口径，而不是在文件里写中文。
const ASCII_ONLY = new Set([
  'qmt_gateway/qmt_bridge_strategy.py',
  'qmt_gateway/local_executor.py',
  // 只读诊断探针会被整份贴进 QMT 策略沙箱跑（GBK 码页），与载体同一条 ASCII 铁律：
  // 注释一律英文、缺注释仍判红。2026-11-17 五步收口时登记（value/order-time 两枚）。
  'qmt_gateway/qmt_api_value_probe.py',
  'qmt_gateway/qmt_order_time_probe.py',
  // 2026-11-17 无头轮次三枚（headless value probe 1-3）：经 win_remote_exec
  // 在盒子内置 py3.6.8 直跑的只读探针，同样贴 GBK 码页环境，正文英文注释。
  'qmt_gateway/qmt_headless_value_probe.py',
  // 2026-11-17 21:3x 二轮：撤单探针 v2(3参阶梯) + 精简值探针 v3c，同 GBK 沙箱规。
  'qmt_gateway/qmt_value_probe_c.py',
  'qmt_gateway/qmt_headless_value_probe2.py',
  'qmt_gateway/qmt_headless_value_probe3.py',
  'qmt_gateway/tests/test_local_executor.py',
  'qmt_gateway/tests/test_local_executor_build_update.py',
  // §SANDBOX-CARRIER（11-04）：这两件要进 GBK 码页的物理机/沙箱，正文必须纯 ASCII
  // （中文注释会被撕成 '?'，11-02 那次假象就是同一成因）。它们仍必须"有注释"，
  // 只是注释一律英文——豁免的是中文要求，不是注释要求。
  'qmt_gateway/qmt_internal_strategy.py',
  // 五个移植模块会被构建器逐字内联进上面那份内置策略产物里，所以它们与产物同一条铁律：
  // 正文纯 ASCII（注释一律英文）。缺注释仍然判红，只是不要求中文。
  'qmt_gateway/rules_form.py',
  'qmt_gateway/rules_ladder.py',
  'qmt_gateway/rules_factor.py',
  'qmt_gateway/rules_t.py',
  'qmt_gateway/rules_sizing.py',
  // §CLOUD-BOX-UNIFY ITEM-10: the sixth ported module is inlined into the same
  // ASCII-only carrier artifact, so English comments are the rule here too.
  'qmt_gateway/rules_nshape.py',
  // 2026-12-16 五战法共用守卫模块：内联进同一 ASCII 载体产物，注释英文
  'qmt_gateway/rules_guards.py',
  'qmt_gateway/tests/test_update_qmt_strategy.py',
  // §FLOW-INGEST-PUSH（2026-12-19）：盒子端 Windows 资金流采集器，载体 Python 必须纯 ASCII
  //（GBK 终端会吃中文），注释一律英文；仍要求有注释覆盖。
  'qmt_gateway/flow_collector.py',
  // §B06-20261220 规则矩阵测试与载体同属纯 ASCII 纪律（英文注释覆盖，不写中文）。
  'qmt_gateway/tests/test_rule_matrix_default_off.py',
  // §VWAP-PULLBACK-DYNAMIC（2026-12-21）：新载体动态回踩校准测试与载体同属纯 ASCII 纪律
  //（英文注释覆盖，不写中文）。
  'qmt_gateway/tests/test_vwap_pullback_dynamic_20261221.py',
  // §VWAP-PULLBACK-SHARED / §MINUTE-K-BOX（2026-12-22）：同属纯 ASCII 测试文件。
  'qmt_gateway/tests/test_vwap_pullback_shared_20261222.py',
  'qmt_gateway/tests/test_minute_bars_upload_20261222.py',
  // §CONFIRM-WINDOW-MONOTONIC（2026-12-25）：本专题两份新测试与载体同属纯 ASCII 纪律（英文注释）。
  'qmt_gateway/tests/test_confirm_window_monotonic_20261225.py',
  'qmt_gateway/tests/test_exec_price_policy_20261225.py',
  // §DAILY-BARS-BOX（2026-12-28）：盒端普通进程跑在 Windows GBK 码页，box_daily_backup.py
  // 正文必须纯 ASCII（中文注释会被撕成 '?'），注释一律英文；仍要求有注释覆盖。
  'qmt_gateway/box_daily_backup.py',
  // §514 §BOX-KLINE-PRIMARY（2027-01-02）：盒端只读 K 线导出器在盒子 GBK 沙箱/普通进程
  // 执行，正文必须纯 ASCII（中文注释会被撕成 '?'），注释一律英文；仍要求有注释覆盖。
  'qmt_gateway/box_kline_export.py',
  // §MERGED-IDLE-EXIT-20261231：新纯决策 helper 与其三份测试内联/贴入同一 ASCII 载体沙箱，
  // 正文纯 ASCII（注释英文），缺注释同样判红。
  'qmt_gateway/rules_exec_guard.py',
  'qmt_gateway/tests/test_ported_sell_line_20261231.py',
  'qmt_gateway/tests/test_pretrade_single_egress_20261231.py',
  'qmt_gateway/tests/test_rules_exec_guard_20261231.py',
  // §2027-01-01 二次复核补口：盒端接线回归全部英文注释，与同一载体沙箱同口径。
  'qmt_gateway/tests/test_exec_legs_wiring_20270101.py',
])

// 控制流/数据操作特征：出现即认为该行是「逻辑」而非纯声明。
const CTRL_RE = /\b(if|else|for|while|switch|case|catch|return|func |def |class |lambda|:=|await|yield)\b|[=!<>]=|\b(len|append|map|filter|forEach|reduce|push|concat|sort|split|join|slice|includes|parseInt|parseFloat|JSON\.|Object\.|Array\.|Math\.|Promise\.|String\.|Number\.|Boolean\.)\s*\(|\b(map|set|dict|list)\[|=>/

const HAN_RE = /[\u4e00-\u9fff]/

/** 是否是纯注释行或语法边界行（与 commentcheck.isCommentLine 同口径）。 */
function isCommentLine(s) {
  return s.startsWith('//') || s.startsWith('/*') || s.startsWith('*') ||
    s.startsWith('#') || s.startsWith('<!--')
}

/** 行内是否含注释片段（行尾注释也算该行带注释）。 */
function hasInlineComment(line, ext) {
  if (ext === '.py') return line.includes('#')
  // JS/Go：跳过字符串字面量里的 //（粗判即可，不追求完美词法分析）
  const noStr = line.replace(/(['"`])(?:\\.|(?!\1)[^\\])*\1/g, '')
  return noStr.includes('//') || noStr.includes('/*')
}

/** 判断块首上方是否有文档覆盖。返回 {found, han}：
 *  found — 上方存在注释 / docstring；han — 覆盖物（或紧邻的代码行）里含中文。
 *
 * 三个关键口径：
 *  1. 向上穿过**整段连续注释块**：本项目惯例是「中文行在前 + English: 行在后」，
 *     只看紧邻一行会把双语注释块误判成「注释无中文」。
 *  2. docstring 行与注释同权（传入 docLines 标记）。
 *  3. 强制 ASCII 文件（qmt_bridge_strategy.py，GBK 沙箱禁中文）里，**存在注释即覆盖**，
 *     不要求中文；其余文件要求覆盖物含中文。
 */
function prevComment(lines, start, docLines, asciiOnly) {
  let sawComment = false
  for (let i = start - 1; i >= 0; i--) {
    const s = lines[i].trim()
    if (s === '') continue
    if (isCommentLine(s) || docLines.has(i)) {
      sawComment = true
      if (HAN_RE.test(s)) return { found: true, han: true }
      continue // 是注释但无中文：继续向上找（可能是 English: 翻译行）
    }
    if (HAN_RE.test(s)) {
      // 紧邻块首的中文**代码行**（如调用参数里的中文文案）也算就近自述。
      return { found: true, han: true }
    }
    break // 碰到无中文的代码行，注释块结束
  }
  // 强制 ASCII 文件：有英文注释即达标（中文被硬约束禁止）。
  if (sawComment && asciiOnly) return { found: true, han: true }
  return { found: sawComment, han: false }
}

/** 扫描单个文件，返回缺口数组。 */
function scanFile(abs, rel) {
  const ext = path.extname(abs)
  const raw = fs.readFileSync(abs, 'utf8')
  const lines = raw.split('\n')
  const asciiOnly = ASCII_ONLY.has(rel)
  const gaps = []
  let run = 0, start = 0, ctrl = false

  // 预扫描：标记 Python docstring 覆盖的行号集合（与注释同权）。
  // 不识别的话，纯英文 docstring 的正文行会被当成代码，把明明写了文档的函数误报成缺口。
  const docLines = new Set()
  if (ext === '.py') {
    let inDoc = false
    let docQuote = ''
    for (let i = 0; i < lines.length; i++) {
      const s = lines[i].trim()
      if (inDoc) {
        docLines.add(i)
        if (s.includes(docQuote)) inDoc = false
        continue
      }
      const m = s.match(/^("""|''')/)
      if (m) {
        docQuote = m[1]
        docLines.add(i)
        // 同行即收尾（"""一行文档"""）不算进入多行文档串。
        const restAfterOpen = s.slice(3)
        if (!restAfterOpen.includes(docQuote)) inDoc = true
      }
    }
  }

  const flush = () => {
    if (run >= THRESHOLD && ctrl) {
      const cov = prevComment(lines, start, docLines, asciiOnly)
      // 缺口两种形态：上方无任何注释/docstring；或有覆盖但不含中文（强制 ASCII 文件除外）。
      if (!cov.found) {
        gaps.push({ line: start + 1, len: run, head: lines[start].trim().slice(0, 70), why: '缺注释' })
      } else if (!cov.han && !asciiOnly) {
        gaps.push({ line: start + 1, len: run, head: lines[start].trim().slice(0, 70), why: '注释无中文' })
      }
    }
    run = 0
    ctrl = false
  }

  // 主循环：注释/空行/docstring/含中文行打断连续块，其余按逻辑块累计。
  for (let i = 0; i < lines.length; i++) {
    const l = lines[i]
    const s = l.trim()
    if (s === '' || isCommentLine(s) || hasInlineComment(l, ext) || docLines.has(i)) {
      // 注释行、空行、行尾带注释的行、docstring 行都打断连续块。
      flush()
      continue
    }
    if (HAN_RE.test(l)) {
      // 含中文的行视为「已自述」（中文文案 / 中文注释），打断连续块——
      // 与 internal/commentcheck 对 Go 的口径一致。
      flush()
      continue
    }
    if (run === 0) {
      start = i
      ctrl = false
    }
    run++
    if (CTRL_RE.test(l)) ctrl = true
  }
  flush()
  return gaps
}

/** 递归收集 ROOTS 下所有待审计文件。 */
function collect(root, out) {
  let entries
  try {
    entries = fs.readdirSync(root, { withFileTypes: true })
  } catch {
    return out
  }
  for (const e of entries) {
    const p = path.join(root, e.name)
    if (e.isDirectory()) {
      if (SKIP_DIRS.has(e.name)) continue
      collect(p, out)
      continue
    }
    if (!EXT.has(path.extname(e.name))) continue
    // 跳过前端构建期生成的文件与压缩产物
    if (/\.min\.|\.bundle\./.test(e.name)) continue
    out.push(p)
  }
  return out
}

const full = process.argv.includes('--full')
const files = []
for (const r of ROOTS) collect(r, files)
files.sort()

let totalGaps = 0
let totalFiles = 0
let cleanFiles = 0
const perFile = []

for (const f of files) {
  const rel = path.relative(process.cwd(), f)
  const n = fs.readFileSync(f, 'utf8').split('\n').length
  const gaps = scanFile(f, rel)
  totalFiles++
  const han = (fs.readFileSync(f, 'utf8').match(/[\u4e00-\u9fff]/g) || []).length
  if (gaps.length === 0) cleanFiles++
  else {
    totalGaps += gaps.length
    perFile.push({ rel, n, han, gaps })
  }
}

// ── 输出 ────────────────────────────────────────────────────────
if (full) {
  console.log(`扫描文件 ${totalFiles} 个，其中无缺口 ${cleanFiles} 个，有缺口 ${perFile.length} 个，缺口总数 ${totalGaps}`)
}
if (perFile.length) {
  for (const pf of perFile) {
    console.log(`\n${pf.rel}  (${pf.n} 行, 含中文行 ${pf.han}, 缺口 ${pf.gaps.length})`)
    for (const g of pf.gaps.slice(0, 12)) {
      console.log(`  L${g.line} [${g.why}] ${g.len} 行: ${g.head}`)
    }
    if (pf.gaps.length > 12) console.log(`  … 其余 ${pf.gaps.length - 12} 处省略`)
  }
  console.log(`\n合计：${totalFiles} 个文件 / ${totalGaps} 处缺口（${perFile.length} 个文件待补）`)
  process.exit(1)
}
console.log(`注释审计通过：${totalFiles} 个文件全部覆盖（阈值 ${THRESHOLD} 行 / 回看 ${LOOKBACK} 行）`)
