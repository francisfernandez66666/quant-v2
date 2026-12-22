// 页面源码聚合读取：2026-12-21 前端巨型页面按函数/片段拆分后，静态锁仍按「整页一份源」
// 语义判读（主文件 + 同页 helper/panel 片段按固定顺序拼接）。
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const HERE = path.dirname(fileURLToPath(import.meta.url))
const PAGES = path.join(HERE, '..', 'pages')

// 读取整页源码（主文件 + 拆分片段按固定顺序拼接），供静态锁按整页语义判读。
export function readPageSource(name) {
  const files = [
    `${name}.jsx`,
    `${name}Helpers.js`,
    `${name}Helpers.jsx`,
    `${name}Panels.jsx`,
    `${name}Dialogs.jsx`,
    `${name}PaperPanel.jsx`,
  ]
  return files
    .map((f) => path.join(PAGES, f))
    .filter((f) => fs.existsSync(f))
    .map((f) => fs.readFileSync(f, 'utf8'))
    .join('\n')
}
