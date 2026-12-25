// ── §F-01（2026-12-25）自动研究页导入/导出契约锁 ──
// 背景：Research.jsx 曾具名导入 ResearchHelpers.jsx 未导出的 fmtPctGlobal（且全文件未使用）。
// Vite dev 下这是整页 SyntaxError（路由落入 ErrorBoundary），生产构建仅输出 warning 后
// tree-shake 掩盖。本契约测试直接扫描两份源码，锁定「导入名 ⊆ 导出名」且死定义不再回潮。
// English: §F-01 import/export contract lock — every named import from ResearchHelpers must be exported.
import { describe, it, expect } from 'vitest'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const HERE = path.dirname(fileURLToPath(import.meta.url))
const PAGES = path.join(HERE, '..', 'pages')
const researchSrc = fs.readFileSync(path.join(PAGES, 'Research.jsx'), 'utf8')
const helpersSrc = fs.readFileSync(path.join(PAGES, 'ResearchHelpers.jsx'), 'utf8')

describe('§F-01 自动研究页导入/导出契约', () => {
  it('Research.jsx 从 ResearchHelpers.jsx 的具名导入均已被导出', () => {
    // 仅匹配 import 语句（不匹配同文件的 export ... from re-export）
    const importMatch = researchSrc.match(
      /import\s*\{([^{}]*?)\}\s*from\s*['"]\.\/ResearchHelpers\.jsx['"]/
    )
    expect(importMatch, '未找到 Research.jsx 对 ResearchHelpers.jsx 的具名导入').toBeTruthy()
    const imported = importMatch[1]
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
      .map((s) => s.split(/\s+as\s+/)[0].trim())
      .filter(Boolean)
    const exported = new Set(
      [...helpersSrc.matchAll(/export\s+(?:function|const)\s+(\w+)/g)].map((m) => m[1])
    )
    expect(imported.length).toBeGreaterThan(0)
    for (const name of imported) {
      expect(exported.has(name), `ResearchHelpers.jsx 未导出 ${name}`).toBe(true)
    }
  })

  it('fmtPctGlobal 死定义与缺失导入不再回潮', () => {
    expect(researchSrc.includes('fmtPctGlobal')).toBe(false)
    expect(helpersSrc.includes('fmtPctGlobal')).toBe(false)
  })
})
